package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fantashley/pair-tree/internal/remote"
)

// Compacting the generations: see docs/DESIGN.md, "Compacting the
// generations".

// RemoteFormat3 is the format of a compaction generation and of a
// checkpoint.
const RemoteFormat3 = 3

// maxRelist bounds how many times a reader starts over because the
// remote's newest checkpoint changed under it.
const maxRelist = 8

const ckptPrefix = "ckpt/"

func ckptKey(n int64) string { return fmt.Sprintf("%s%012d", ckptPrefix, n) }

// parseNumbered returns the number of a key "<prefix><12 digits>".
func parseNumbered(key, prefix string) (int64, bool) {
	rest, ok := strings.CutPrefix(key, prefix)
	if !ok || len(rest) != 12 {
		return 0, false
	}
	n, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// genCompact is what a compaction generation carries.
type genCompact struct {
	// ForgetBefore: retirements of deleted objects' keys whose
	// generations are all older leave the state.
	ForgetBefore time.Time `json:"forget_before"`
	// Checkpoint is the SHA-256 of the bytes of the generation's
	// checkpoint object.
	Checkpoint string `json:"checkpoint"`
}

// The checkpoint's canonical encoding: every struct lists its members
// in ascending byte order of their names, maps are written in key
// order, times in UTC, and a document's field values as the generations
// wrote them, less whitespace (ckptBytes).

type ckptObject struct {
	Format  int        `json:"format"`
	Gen     int64      `json:"gen"`
	History []string   `json:"history"`
	State   *ckptState `json:"state"`
}

type ckptState struct {
	Deleted     map[string]ckptDeleted `json:"deleted,omitempty"`
	Docs        map[string]ckptDoc     `json:"docs"`
	Fence       int64                  `json:"fence,omitempty"`
	Format4     int64                  `json:"format4,omitempty"`
	Format5     int64                  `json:"format5,omitempty"`
	Format6     int64                  `json:"format6,omitempty"`
	Format7     int64                  `json:"format7,omitempty"`
	Gen         int64                  `json:"gen"`
	Joined      map[string]ckptJoin    `json:"joined,omitempty"`
	Logs        map[string][]viewBatch `json:"logs"`
	RetireTimes map[string]time.Time   `json:"retire_times,omitempty"`
	Retired     map[string][]int64     `json:"retired,omitempty"`
	Starts      map[string]string      `json:"starts"`
	Tombstoned  map[string]ckptTomb    `json:"tombstoned,omitempty"`
}

// ckptJoin is a joined project in a format-5 checkpoint.
type ckptJoin struct {
	Forgot       *time.Time `json:"forgot,omitempty"`
	Gen          int64      `json:"gen"`
	Identity     string     `json:"identity,omitempty"`
	IdentityKind string     `json:"identity_kind,omitempty"`
	Into         string     `json:"into"`
}

// ckptTomb is a tombstoned worktree in a format-4 checkpoint.
type ckptTomb struct {
	Doc   ckptDoc                `json:"doc"`
	Gen   int64                  `json:"gen"`
	Logs  map[string][]viewBatch `json:"logs"`
	Start string                 `json:"start"`
	Whole map[string]string      `json:"whole,omitempty"`
}

type ckptDoc map[string]json.RawMessage

type ckptDeleted struct {
	Forgot *time.Time         `json:"forgot,omitempty"`
	Gen    int64              `json:"gen,omitempty"`
	Logs   map[string]ckptPos `json:"logs,omitempty"`
	Placed []string           `json:"placed,omitempty"`
	Proof  *ckptProof         `json:"proof,omitempty"`
	Start  string             `json:"start,omitempty"`
}

type ckptPos struct {
	Batches int    `json:"batches"`
	SHA     string `json:"sha256,omitempty"`
}

type ckptProof struct {
	Doc   ckptDoc                `json:"doc,omitempty"`
	Logs  map[string][]viewBatch `json:"logs,omitempty"`
	OK    bool                   `json:"ok"`
	Start string                 `json:"start,omitempty"`
}

func ckptDocOf(d doc) ckptDoc {
	if d == nil {
		return nil
	}
	out := ckptDoc{}
	for k, raw := range d {
		out[k] = compactJSON(raw)
	}
	return out
}

func nonEmptyLogs(m map[string][]viewBatch) map[string][]viewBatch {
	out := map[string][]viewBatch{}
	for k, bs := range m {
		if bs == nil {
			bs = []viewBatch{}
		}
		out[k] = bs
	}
	return out
}

// ckptBytes returns the canonical bytes of the checkpoint of the state
// v (just after its compaction generation, v.Gen) with history, the
// digests of generations 1 to v.Gen-1.
func ckptBytes(v *remoteView, history []string) ([]byte, error) {
	if int64(len(history)) != v.Gen-1 {
		return nil, fmt.Errorf("a checkpoint at generation %d needs %d digests, not %d", v.Gen, v.Gen-1, len(history))
	}
	st := &ckptState{Gen: v.Gen, Fence: v.Fence, Format4: v.Format4, Format5: v.Format5, Format6: v.Format6, Format7: v.Format7, Docs: map[string]ckptDoc{}, Logs: nonEmptyLogs(v.Logs), Starts: map[string]string{}, Retired: v.Retired}
	for k, d := range v.Docs {
		st.Docs[k] = ckptDocOf(d)
		if st.Docs[k] == nil {
			st.Docs[k] = ckptDoc{}
		}
	}
	for k, s := range v.Starts {
		st.Starts[k] = s
	}
	if len(v.RetireTimes) > 0 {
		st.RetireTimes = map[string]time.Time{}
		for g, t := range v.RetireTimes {
			st.RetireTimes[strconv.FormatInt(g, 10)] = t.UTC()
		}
	}
	if len(v.Deleted) > 0 {
		st.Deleted = map[string]ckptDeleted{}
		for k, d := range v.Deleted {
			cd := ckptDeleted{Gen: d.Gen, Start: d.Start, Placed: d.Placed}
			if d.Forgot != nil {
				t := d.Forgot.UTC()
				cd.Forgot = &t
			}
			if len(d.Logs) > 0 {
				cd.Logs = map[string]ckptPos{}
				for lk, p := range d.Logs {
					cd.Logs[lk] = ckptPos{Batches: p.Batches, SHA: p.SHA}
				}
			}
			if p := d.Proof; p != nil {
				cd.Proof = &ckptProof{OK: p.OK, Start: p.Start, Doc: ckptDocOf(p.Doc)}
				if len(p.Logs) > 0 {
					cd.Proof.Logs = nonEmptyLogs(p.Logs)
				}
			}
			st.Deleted[k] = cd
		}
	}
	if len(v.Tombstoned) > 0 {
		st.Tombstoned = map[string]ckptTomb{}
		for k, t := range v.Tombstoned {
			ct := ckptTomb{Doc: ckptDocOf(t.Doc), Gen: t.Gen, Logs: nonEmptyLogs(t.Logs), Start: t.Start}
			if len(t.Whole) > 0 {
				ct.Whole = t.Whole
			}
			if ct.Doc == nil {
				ct.Doc = ckptDoc{}
			}
			st.Tombstoned[k] = ct
		}
	}
	if len(v.Joined) > 0 {
		st.Joined = map[string]ckptJoin{}
		for id, j := range v.Joined {
			cj := ckptJoin{Gen: j.Gen, Identity: j.Identity, IdentityKind: j.IdentityKind, Into: j.Into}
			if j.Forgot != nil {
				t := j.Forgot.UTC()
				cj.Forgot = &t
			}
			st.Joined[id] = cj
		}
	}
	if history == nil {
		history = []string{}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(&ckptObject{Format: v.ckptFormat(), Gen: v.Gen, History: history, State: st}); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// ckptFormat is the format of a compaction generation applied to v, and
// of its checkpoint: 6 once the state has seen a trim of tombstones,
// else 5 once it has seen a published join, else 4 once it has seen a
// format-4 delete.
func (v *remoteView) ckptFormat() int {
	if v.Format7 > 0 {
		return RemoteFormat7
	}
	if v.Format6 > 0 {
		return RemoteFormat6
	}
	if v.Format5 > 0 {
		return RemoteFormat5
	}
	if v.Format4 > 0 {
		return RemoteFormat4
	}
	return RemoteFormat3
}

// checkpoint is a checkpoint read from the remote and checked against
// its generation.
type checkpoint struct {
	Gen int64
	// History holds the digests of generations 1 to Gen-1.
	History []string
	// State is the remote's state at Gen, its digest included.
	State *remoteView
}

// digestOf returns the digest the checkpoint gives generation n (at
// most its own).
func (c *checkpoint) digestOf(n int64) string {
	switch {
	case n == c.Gen:
		return c.State.Digest
	case n >= 1 && n < c.Gen:
		return c.History[n-1]
	}
	return ""
}

// newestCheckpoint lists the remote's checkpoints and returns the number
// of the newest, 0 without one.
func newestCheckpoint(ctx context.Context, r remote.Remote) (int64, error) {
	keys, err := r.List(ctx, strings.TrimSuffix(ckptPrefix, "/"))
	if err != nil {
		return 0, err
	}
	var newest int64
	for _, k := range keys {
		if n, ok := parseNumbered(k, ckptPrefix); ok && n > newest {
			newest = n
		}
	}
	return newest, nil
}

// loadCheckpoint reads checkpoint k, the newest one listed, and checks
// it against generation k. It returns nil when the checkpoint or its
// generation is gone because a newer checkpoint replaced it (the caller
// lists again); the same checkpoint still the newest without either is
// damage.
func loadCheckpoint(ctx context.Context, r remote.Remote, k int64) (*checkpoint, error) {
	data, err := remote.ReadAll(ctx, r, ckptKey(k))
	var gdata []byte
	if err == nil {
		gdata, err = remote.ReadAll(ctx, r, genKey(k))
	}
	if errors.Is(err, remote.ErrNotFound) {
		k2, lerr := newestCheckpoint(ctx, r)
		if lerr != nil {
			return nil, lerr
		}
		if k2 > k {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: checkpoint %d has lost its object or its generation", ErrRemoteChanged, k)
	}
	if err != nil {
		return nil, err
	}
	cp, err := parseCheckpoint(k, data, gdata)
	if err != nil {
		// Read in two requests: between them a newer compaction may
		// have removed generation k and a stalled writer put a stray
		// at its number.
		if k2, lerr := newestCheckpoint(ctx, r); lerr == nil && k2 > k {
			return nil, nil
		}
		return nil, err
	}
	return cp, nil
}

// parseCheckpoint checks the bytes of checkpoint k against the bytes of
// generation k, and returns it.
func parseCheckpoint(k int64, data, gdata []byte) (*checkpoint, error) {
	var g generation
	if err := json.Unmarshal(gdata, &g); err != nil || g.Format != RemoteFormat3 && g.Format != RemoteFormat4 && g.Format != RemoteFormat5 && g.Format != RemoteFormat6 && g.Format != RemoteFormat7 || g.Gen != k || g.Compact == nil {
		return nil, fmt.Errorf("%w: generation %d isn't the compaction generation of checkpoint %d", ErrRemoteChanged, k, k)
	}
	if sha(data) != g.Compact.Checkpoint {
		return nil, fmt.Errorf("%w: checkpoint %d isn't the one generation %d names", ErrRemoteChanged, k, k)
	}
	var o struct {
		Format  int         `json:"format"`
		Gen     int64       `json:"gen"`
		History []string    `json:"history"`
		State   *remoteView `json:"state"`
	}
	if err := json.Unmarshal(data, &o); err != nil {
		return nil, fmt.Errorf("%w: checkpoint %d: %v", ErrRemoteChanged, k, err)
	}
	if o.Format != g.Format || o.Gen != k || o.State == nil || o.State.Gen != k || int64(len(o.History)) != k-1 || o.State.Fence < 1 || o.State.Fence > k ||
		o.State.ckptFormat() != o.Format || o.State.Format4 >= k || o.State.Format4 == 0 && len(o.State.Tombstoned) > 0 ||
		o.State.Format5 >= k || o.State.Format5 == 0 && len(o.State.Joined) > 0 || !o.State.joinedSound() ||
		o.State.Format6 > k || o.State.Format6 == k && o.Format != RemoteFormat6 || !o.State.trimSound() ||
		o.State.Format7 >= k || !o.State.placedSound() ||
		o.State.Format4 < 0 || o.State.Format5 < 0 || o.State.Format6 < 0 || o.State.Format7 < 0 {
		return nil, fmt.Errorf("%w: checkpoint %d is malformed", ErrRemoteChanged, k)
	}
	for _, h := range o.History {
		if !validSHA(h) {
			return nil, fmt.Errorf("%w: checkpoint %d is malformed", ErrRemoteChanged, k)
		}
	}
	st := o.State
	if st.Logs == nil {
		st.Logs = map[string][]viewBatch{}
	}
	if st.Docs == nil {
		st.Docs = map[string]doc{}
	}
	if st.Starts == nil {
		st.Starts = map[string]string{}
	}
	st.Digest = sha(gdata)
	return &checkpoint{Gen: k, History: o.History, State: st}, nil
}

// payloadOwner returns the object a batch or start key belongs to
// ("w/<id>", "t/<id>", "p/<id>"), or "" for any other key.
func payloadOwner(key string) string {
	switch payloadKind(key) {
	case "start":
		return strings.TrimSuffix(key, "/start")
	case "batch":
		return objectOfLog(key[:strings.LastIndex(key, "/b/")])
	}
	return ""
}

// applyCompact applies the compaction generation g: the first one is
// the fence, and the retirements of keys that can never be named again
// whose generations are all older than its cutoff leave the state: a
// deleted object's, and, for a compaction generation of format 6, the
// alias batches of a project joined into another (versions that write
// earlier formats replay those by the first rule alone).
func (v *remoteView) applyCompact(g *generation) {
	if v.Fence == 0 {
		v.Fence = g.Gen
	}
	cut := g.Compact.ForgetBefore
	for _, key := range slices.Sorted(mapsKeys(v.Retired)) {
		owner := payloadOwner(key)
		d, deleted := v.Deleted[owner]
		var joined *viewJoin
		if g.Format >= RemoteFormat6 {
			joined = v.joinedOwner(owner)
		}
		if owner == "" || !deleted && joined == nil {
			continue
		}
		var latest time.Time
		old := true
		for _, r := range v.Retired[key] {
			t, ok := v.RetireTimes[r]
			if !ok || !t.Before(cut) {
				old = false
				break
			}
			if t.After(latest) {
				latest = t
			}
		}
		if !old {
			continue
		}
		if deleted && (d.Forgot == nil || latest.After(*d.Forgot)) {
			t := latest.UTC()
			d.Forgot = &t
			v.Deleted[owner] = d
		}
		if joined != nil && (joined.Forgot == nil || latest.After(*joined.Forgot)) {
			// A copy: clones of a view share their joins.
			t := latest.UTC()
			j := *joined
			j.Forgot = &t
			_, id, _ := parseObjectKey(owner)
			v.Joined[id] = &j
		}
		delete(v.Retired, key)
	}
	used := map[int64]bool{}
	for _, rs := range v.Retired {
		for _, r := range rs {
			used[r] = true
		}
	}
	for r := range v.RetireTimes {
		if !used[r] {
			delete(v.RetireTimes, r)
		}
	}
	if len(v.Retired) == 0 {
		v.Retired, v.RetireTimes = nil, nil
	}
}

// forgotten returns, for a location gc listed under the payload key
// key, the time it counts as retired at when a compaction forgot the
// key's retirements: its deleted owner's, or its joined project's.
func (v *remoteView) forgotten(key string) (time.Time, bool) {
	if len(v.Retired[key]) > 0 {
		return time.Time{}, false
	}
	owner := payloadOwner(key)
	if d, ok := v.Deleted[owner]; ok && d.Forgot != nil {
		return *d.Forgot, true
	}
	if j := v.joinedOwner(owner); j != nil && j.Forgot != nil {
		return *j.Forgot, true
	}
	return time.Time{}, false
}

// forgotAt returns the time a compaction kept for the key's forgotten
// retirements (its deleted owner's, or its joined project's), whether or
// not the key was retired again since.
func (v *remoteView) forgotAt(key string) (time.Time, bool) {
	owner := payloadOwner(key)
	if d, ok := v.Deleted[owner]; ok && d.Forgot != nil {
		return *d.Forgot, true
	}
	if j := v.joinedOwner(owner); j != nil && j.Forgot != nil {
		return *j.Forgot, true
	}
	return time.Time{}, false
}

// joinedOwner returns the join of the project owner names ("p/<id>"),
// if a generation joined it into another: nothing can name a key under
// it again.
func (v *remoteView) joinedOwner(owner string) *viewJoin {
	if len(v.Joined) == 0 {
		return nil
	}
	kind, id, err := parseObjectKey(owner)
	if err != nil || kind != objProject {
		return nil
	}
	return v.Joined[id]
}

// createGen creates generation n with data, and reports whether the
// number is this writer's. After a create that succeeded it lists the
// checkpoints: with one past n, the real generation n was removed before
// this create, and what it wrote is a stray, unless the checkpoint's
// history gives it that very digest. The stray is removed here if this
// machine may delete on the remote; the next compaction removes it
// otherwise.
func createGen(ctx context.Context, r remote.Remote, n int64, data []byte) (bool, error) {
	created, err := r.PutIfAbsent(ctx, genKey(n), bytes.NewReader(data))
	if err != nil || !created {
		return false, err
	}
	covered, won, err := coveredGen(ctx, r, n, sha(data))
	if err != nil {
		return false, err
	}
	if !covered || won {
		return true, nil
	}
	_ = r.Delete(ctx, genKey(n))
	return false, nil
}

// coveredGen reports whether a checkpoint past generation n exists, and
// if so whether its history gives n the digest.
func coveredGen(ctx context.Context, r remote.Remote, n int64, digest string) (covered, won bool, err error) {
	for range maxRelist {
		k, err := newestCheckpoint(ctx, r)
		if err != nil {
			return false, false, err
		}
		if k <= n {
			return false, false, nil
		}
		cp, err := loadCheckpoint(ctx, r, k)
		if err != nil {
			return false, false, err
		}
		if cp != nil {
			return true, cp.digestOf(n) == digest, nil
		}
	}
	return false, false, fmt.Errorf("%w: its checkpoints kept changing; try again", ErrRemoteChanged)
}

// RemoteCompactOptions are RemoteCompact's options.
type RemoteCompactOptions struct {
	// Grace: the compaction forgets the retirements of deleted objects'
	// keys older than this.
	Grace  time.Duration
	DryRun bool
	Jobs   int
	// Format, if not 0, is the format to write the compaction
	// generation in when the remote's history asks for an earlier one:
	// RemoteFormat6, whose compactions also forget the retirements of
	// joined projects' alias batches. Older versions then refuse the
	// remote. Never the automatic worker's.
	Format int
	// auto is set for the automatic worker's run, which makes no
	// remote's first compaction (ErrNoFence).
	auto *maintainRun
}

// RemoteCompactResult is what RemoteCompact did, or with DryRun would
// do.
type RemoteCompactResult struct {
	Remote string `json:"remote"`
	// Read is the last generation read.
	Read   int64 `json:"read"`
	DryRun bool  `json:"dry_run,omitempty"`
	// Gen is the compaction generation created (0 if none).
	Gen int64 `json:"gen,omitempty"`
	// Checkpoint is the generation of the checkpoint written, finished
	// or found (0 without one); Written says this run wrote its object.
	Checkpoint int64 `json:"checkpoint,omitempty"`
	Written    bool  `json:"written,omitempty"`
	// Fence is the remote's first compaction generation.
	Fence int64 `json:"fence,omitempty"`
	// Forgot counts the keys whose retirements the compaction forgets.
	Forgot int `json:"forgot,omitempty"`
	// Deleted are the generations and checkpoints removed (or, dry,
	// that would be).
	Deleted []string `json:"deleted,omitempty"`
	// Unknown are keys under gen/ and ckpt/ of no known shape, left
	// alone.
	Unknown     []string `json:"unknown,omitempty"`
	PushPending bool     `json:"push_pending,omitempty"`
}

// RemoteCompact writes a checkpoint of the remote named name and
// removes the generations behind it: see docs/DESIGN.md, "Compacting
// the generations".
func (e *Engine) RemoteCompact(ctx context.Context, name string, opts RemoteCompactOptions) (*RemoteCompactResult, error) {
	if opts.Grace < 0 {
		return nil, errors.New("the grace can't be negative")
	}
	if opts.Format != 0 && (opts.Format != RemoteFormat6 || opts.auto != nil) {
		return nil, fmt.Errorf("a compaction can be asked for format %d only, not %d", RemoteFormat6, opts.Format)
	}
	r, rec, unlock, pending, err := e.remoteMaintenance(ctx, name, opts.DryRun, opts.Jobs, true, opts.auto)
	if err != nil {
		return nil, err
	}
	defer unlock()
	for range maxRelist {
		res, retry, err := e.remoteCompact(ctx, name, r, rec, opts)
		if err != nil {
			return nil, err
		}
		if retry {
			continue
		}
		res.PushPending = pending
		return res, nil
	}
	return nil, fmt.Errorf("remote compact of %s: other machines kept writing generations; try again", name)
}

// replayed is the remote's chain read for a compaction.
type replayed struct {
	view *remoteView
	// history holds the digest of every generation up to view.Gen.
	history []string
	// newest is the newest checkpoint (0 without one).
	newest int64
	// open is the last compaction generation after newest, which has no
	// checkpoint yet (0 if none), and ckpt the bytes computed for it,
	// nil when they don't have the digest it pins.
	open int64
	ckpt []byte
}

// replay reads the chain from the newest checkpoint (from generation 1
// without one) to its end, keeping the digests.
func replay(ctx context.Context, r remote.Remote) (*replayed, error) {
	for range maxRelist {
		k, err := newestCheckpoint(ctx, r)
		if err != nil {
			return nil, err
		}
		rp := &replayed{view: newView(), newest: k}
		if k > 0 {
			cp, err := loadCheckpoint(ctx, r, k)
			if err != nil {
				return nil, err
			}
			if cp == nil {
				continue
			}
			rp.view = cp.State
			rp.history = append(slices.Clone(cp.History), cp.State.Digest)
		}
		moved := false
		for {
			g, digest, err := readGen(ctx, r, rp.view.Gen+1)
			if err != nil {
				return nil, err
			}
			var aerr error
			if g != nil {
				before := rp.history
				if aerr = rp.view.apply(g, digest); aerr == nil {
					if g.Compact != nil {
						rp.open, rp.ckpt = g.Gen, nil
						data, err := ckptBytes(rp.view, before)
						if err != nil {
							return nil, err
						}
						if sha(data) == g.Compact.Checkpoint {
							rp.ckpt = data
						}
					}
					rp.history = append(rp.history, digest)
					continue
				}
			}
			k2, err := newestCheckpoint(ctx, r)
			if err != nil {
				return nil, err
			}
			if k2 > k {
				moved = true
				break
			}
			if aerr != nil {
				return nil, aerr
			}
			// Nothing behind a lost checkpoint is compacted over.
			if again, err := chainGoesOn(ctx, r, rp.view); err != nil {
				return nil, err
			} else if again {
				moved = true
			}
			break
		}
		if !moved {
			return rp, nil
		}
	}
	return nil, fmt.Errorf("%w: its checkpoints kept changing; try again", ErrRemoteChanged)
}

// remoteCompact runs one compaction pass; retry is true if another
// machine took the generation number it was about to create.
func (e *Engine) remoteCompact(ctx context.Context, name string, r remote.Remote, rec *receipt, opts RemoteCompactOptions) (*RemoteCompactResult, bool, error) {
	// The receipt must recognize the remote before anything is written.
	if _, err := e.loadView(ctx, name, r, rec); err != nil {
		return nil, false, err
	}
	// 1. The chain, from the newest checkpoint.
	rp, err := replay(ctx, r)
	if err != nil {
		return nil, false, err
	}
	view := rp.view
	if opts.auto != nil && view.Fence == 0 {
		// The chain as just read and checked holds no compaction
		// generation: the first is a person's to make. (One whose
		// checkpoint was never written is a fence all the same, and
		// is finished below.)
		return nil, false, ErrNoFence
	}
	res := &RemoteCompactResult{Remote: name, Read: view.Gen, DryRun: opts.DryRun, Checkpoint: rp.newest, Fence: view.Fence}
	// 2. The compaction generation: an interrupted one to finish, else
	// a new one when generations follow the newest checkpoint, or when
	// a format is asked for that the newest checkpoint isn't of.
	var ckpt []byte
	// again: the interrupted compaction this pass finishes isn't of the
	// format asked for, so another pass follows it.
	again := false
	switch {
	case rp.open > 0 && rp.ckpt != nil:
		res.Checkpoint, ckpt = rp.open, rp.ckpt
		again = !opts.DryRun && opts.Format > view.ckptFormat()
	case view.Gen > rp.newest || opts.Format > view.ckptFormat():
		g := &generation{Format: max(view.ckptFormat(), opts.Format), Gen: view.Gen + 1, Prev: view.Digest, Time: e.now().UTC(),
			Compact: &genCompact{ForgetBefore: e.now().Add(-opts.Grace).UTC()}}
		next := view.clone()
		if g.Format == RemoteFormat6 && next.Format6 == 0 {
			next.Format6 = g.Gen
		}
		retired := len(next.Retired)
		next.applyCompact(g)
		next.Gen = g.Gen
		res.Forgot = retired - len(next.Retired)
		if ckpt, err = ckptBytes(next, rp.history); err != nil {
			return nil, false, err
		}
		g.Compact.Checkpoint = sha(ckpt)
		res.Gen, res.Checkpoint, res.Fence = g.Gen, g.Gen, next.Fence
		if !opts.DryRun {
			data, err := json.Marshal(g)
			if err != nil {
				return nil, false, err
			}
			created, err := createGen(ctx, r, g.Gen, data)
			if err != nil {
				return nil, false, err
			}
			if !created {
				return nil, true, nil
			}
			if err := e.atStep("remote-compact-gen"); err != nil {
				return nil, false, err
			}
			if err := view.apply(g, sha(data)); err != nil {
				return nil, false, err
			}
		}
	}
	if opts.DryRun {
		res.Written = ckpt != nil
		if res.Checkpoint > 0 {
			var err error
			if res.Deleted, res.Unknown, err = behindCheckpoint(ctx, r, res.Checkpoint, res.Fence); err != nil {
				return nil, false, err
			}
		}
		return res, false, nil
	}
	// 3. Its checkpoint.
	if ckpt != nil {
		created, err := r.PutIfAbsent(ctx, ckptKey(res.Checkpoint), bytes.NewReader(ckpt))
		if err != nil {
			return nil, false, err
		}
		if !created {
			have, err := remote.ReadAll(ctx, r, ckptKey(res.Checkpoint))
			if err != nil {
				return nil, false, err
			}
			if !bytes.Equal(have, ckpt) {
				return nil, false, fmt.Errorf("%w: checkpoint %d isn't the one generation %d names; nothing was removed", ErrRemoteChanged, res.Checkpoint, res.Checkpoint)
			}
		}
		res.Written = created
		if err := e.atStep("remote-compact-ckpt"); err != nil {
			return nil, false, err
		}
	}
	// 4. The receipt reads to the generation created, and the view.
	if res.Gen > 0 {
		next := rec.clone()
		next.setRead(view.Gen, view.Digest, rec.Gen == res.Gen-1)
		if err := e.saveReceipt(name, next); err != nil {
			return nil, false, err
		}
		*rec = *next
		e.saveView(name, view)
		if err := e.atStep("remote-compact-receipt"); err != nil {
			return nil, false, err
		}
	}
	if res.Checkpoint == 0 {
		return res, false, nil
	}
	// 5. What the checkpoint replaces. It must be on the remote, and the
	// one its generation names, before anything behind it goes.
	if cp, err := loadCheckpoint(ctx, r, res.Checkpoint); err != nil {
		return nil, false, err
	} else if cp == nil {
		return res, again, nil // a newer checkpoint: its compaction removes
	}
	dead, unknown, err := behindCheckpoint(ctx, r, res.Checkpoint, view.Fence)
	if err != nil {
		return nil, false, err
	}
	res.Unknown = unknown
	var mu sync.Mutex
	err = transfer(ctx, remoteJobs(opts.Jobs), dead, func(ctx context.Context, key string) error {
		if err := r.Delete(ctx, key); err != nil {
			return fmt.Errorf("deleting %s: %w", key, err)
		}
		mu.Lock()
		defer mu.Unlock()
		res.Deleted = append(res.Deleted, key)
		return e.atStep("remote-compact-delete")
	})
	slices.Sort(res.Deleted)
	if err != nil {
		return nil, false, err
	}
	return res, again, nil
}

// behindCheckpoint lists what checkpoint k replaces: the generations
// after the fence and before k, and the older checkpoints; and the keys
// of no known shape under gen/ and ckpt/.
func behindCheckpoint(ctx context.Context, r remote.Remote, k, fence int64) (dead, unknown []string, err error) {
	if fence < 1 || fence > k {
		return nil, nil, fmt.Errorf("%w: checkpoint %d has no fence", ErrRemoteChanged, k)
	}
	for _, prefix := range []string{"gen/", ckptPrefix} {
		keys, err := r.List(ctx, strings.TrimSuffix(prefix, "/"))
		if err != nil {
			return nil, nil, err
		}
		for _, key := range keys {
			n, ok := parseNumbered(key, prefix)
			switch {
			case !ok:
				unknown = append(unknown, key)
			case prefix == ckptPrefix && n < k, prefix != ckptPrefix && n > fence && n < k:
				dead = append(dead, key)
			}
		}
	}
	slices.Sort(dead)
	slices.Sort(unknown)
	return dead, unknown, nil
}
