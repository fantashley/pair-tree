package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/store"
)

// Remote deletes and remote garbage collection: see docs/DESIGN.md,
// "Deleting on a remote" and "Remote garbage collection".

// RemoteFormat2 is the format of a generation that deletes objects or
// retires locations; every other generation is RemoteFormat.
const RemoteFormat2 = 2

// DefaultRemoteGCGrace is how long remote gc keeps a location after the
// generation that retired it.
const DefaultRemoteGCGrace = 24 * time.Hour

// maxStale bounds how many times a pull, push, delete or gc reads the
// remote again after finding an object a later generation moved.
const maxStale = 3

var (
	// ErrDeletedOnRemote is returned by a push that names an object a
	// remote delete removed from the remote.
	ErrDeletedOnRemote = errors.New("deleted on the remote")
	// ErrRemoteRestricted is returned by remote delete and remote gc on
	// a remote this machine restricts to some projects.
	ErrRemoteRestricted = errors.New("this machine restricts the remote to some projects, and this reads every project's history: run it where the remote isn't restricted")
)

// deletedObject is an object a format-2 generation deleted: the position
// of each of its logs on the remote then, and a worktree's start.
type deletedObject struct {
	Gen   int64             `json:"gen,omitempty"` // the generation that deleted it (in the view)
	Logs  map[string]logPos `json:"logs,omitempty"`
	Start string            `json:"start,omitempty"`
	// Proof is the object as the view held it just before the delete
	// (in the view only; a generation's is ignored): what a copy here
	// must equal for a pull to apply the delete (docs/DESIGN.md,
	// "Applying a delete here").
	Proof *deletedProof `json:"proof,omitempty"`
	// Forgot is the latest time of the retirements of its keys that
	// compactions forgot (in the view only): gc counts an object it
	// finds under one of its keys as retired then.
	Forgot *time.Time `json:"forgot,omitempty"`
	// Placed is format 7's, for a thread a kept thread was forked
	// from: the projects the remote's history tied it to, with its
	// parents', sorted (docs/DESIGN.md, "Placing a deleted parent").
	Placed []string `json:"placed,omitempty"`
}

// deletedProof is a deleted object's state on the remote just before its
// delete. OK is false when that state disagrees with the delete's own
// positions: then nothing proves a copy is what was deleted.
type deletedProof struct {
	OK    bool                   `json:"ok"`
	Logs  map[string][]viewBatch `json:"logs,omitempty"`
	Start string                 `json:"start,omitempty"`
	Doc   doc                    `json:"doc,omitempty"`
}

// logPos is a log's position: how many batches, and the last one's
// digest.
type logPos struct {
	Batches int    `json:"batches"`
	SHA     string `json:"sha256,omitempty"`
}

const rehomePrefix = "rehome/"

// rehomeKey is where key lives once generation gen retired it.
func rehomeKey(gen int64, key string) string {
	return fmt.Sprintf("%s%012d/%s", rehomePrefix, gen, key)
}

// parseRehome splits a rehome location into its generation and key.
func parseRehome(loc string) (int64, string, bool) {
	rest, ok := strings.CutPrefix(loc, rehomePrefix)
	if !ok {
		return 0, "", false
	}
	n, key, ok := strings.Cut(rest, "/")
	if !ok || len(n) != 12 {
		return 0, "", false
	}
	gen, err := strconv.ParseInt(n, 10, 64)
	if err != nil || gen <= 0 {
		return 0, "", false
	}
	return gen, key, true
}

// ParseRehome splits a rehome location into its generation and key.
func ParseRehome(loc string) (int64, string, bool) { return parseRehome(loc) }

// payloadKind returns what a payload key names ("blob", "start",
// "batch"), or "" if it isn't one.
func payloadKind(key string) string {
	if h, ok := strings.CutPrefix(key, "blobs/"); ok {
		if validHash(h) {
			return "blob"
		}
		return ""
	}
	if w, ok := strings.CutSuffix(key, "/start"); ok {
		if kind, _, err := parseObjectKey(w); err == nil && kind == objWorktree {
			return "start"
		}
		return ""
	}
	i := strings.LastIndex(key, "/b/")
	if i < 0 {
		return ""
	}
	if _, _, err := parseLogKey(key[:i]); err != nil || remote.CheckKey(key[i+3:]) != nil || strings.Contains(key[i+3:], "/") {
		return ""
	}
	return "batch"
}

// loc returns where the payload key lives in the remote's state: the key
// itself, or its rehome location after the latest generation that
// retired it.
func (v *remoteView) loc(key string) string {
	if rs := v.Retired[key]; len(rs) > 0 {
		return rehomeKey(rs[len(rs)-1], key)
	}
	return key
}

// isDeleted reports whether a generation deleted the object k.
func (v *remoteView) isDeleted(k string) bool {
	_, ok := v.Deleted[k]
	return ok
}

// format2 reports whether the view holds state only format 2 has.
func (v *remoteView) format2() bool {
	return len(v.Deleted)+len(v.Retired)+len(v.Tombstoned) > 0
}

// retiredBy returns the generation that retired the location loc of
// key, or 0 if none did (loc was never a location, or still is).
func (v *remoteView) retiredBy(key, loc string) int64 {
	rs := v.Retired[key]
	if loc == key {
		if len(rs) > 0 {
			return rs[0]
		}
		return 0
	}
	gen, _, _ := parseRehome(loc)
	for i, r := range rs {
		if r == gen && i+1 < len(rs) {
			return rs[i+1]
		}
	}
	return 0
}

// applyDeleted removes the objects g deletes from v.
func (v *remoteView) applyDeleted(g *generation) error {
	for _, k := range slices.Sorted(mapsKeys(g.Deleted)) {
		kind, id, err := parseObjectKey(k)
		if err != nil || kind == objProject {
			return fmt.Errorf("%w: generation %d deletes %q", ErrRemoteChanged, g.Gen, k)
		}
		d := g.Deleted[k]
		for lk, p := range d.Logs {
			if objectOfLog(lk) != k || p.Batches < 0 || p.SHA != "" && !validSHA(p.SHA) {
				return fmt.Errorf("%w: generation %d deletes %s at %q", ErrRemoteChanged, g.Gen, k, lk)
			}
		}
		if d.Start != "" && !validSHA(d.Start) {
			return fmt.Errorf("%w: generation %d deletes %s with start %q", ErrRemoteChanged, g.Gen, k, d.Start)
		}
		if len(d.Placed) > 0 && (g.Format != RemoteFormat7 || kind != objThread || !validPlaced(d.Placed)) {
			return fmt.Errorf("%w: generation %d deletes %s placed in %q", ErrRemoteChanged, g.Gen, k, d.Placed)
		}
		if d.Placed != nil && len(d.Placed) == 0 {
			d.Placed = nil
		}
		if v.isDeleted(k) {
			continue
		}
		// A tombstone nothing needs any more goes like any object.
		v.revive(k)
		if v.Deleted == nil {
			v.Deleted = map[string]deletedObject{}
		}
		d.Gen = g.Gen
		d.Forgot = nil
		d.Proof = v.proofOf(k, kind, id, d)
		v.Deleted[k] = d
		delete(v.Docs, k)
		for _, lk := range logsOf(k) {
			delete(v.Logs, lk)
		}
		if kind == objWorktree {
			delete(v.Starts, id)
		}
	}
	return nil
}

// proofOf records the object k as the view holds it, before the delete
// d drops it, checked against d's positions.
func (v *remoteView) proofOf(k, kind, id string, d deletedObject) *deletedProof {
	p := &deletedProof{OK: true, Logs: map[string][]viewBatch{}, Doc: v.Docs[k]}
	for _, lk := range logsOf(k) {
		bs := slices.Clone(v.Logs[lk])
		if len(bs) > 0 {
			p.Logs[lk] = bs
		}
		pos := d.Logs[lk]
		if len(bs) != pos.Batches || len(bs) > 0 && bs[len(bs)-1].SHA != pos.SHA {
			p.OK = false
		}
	}
	for lk := range d.Logs {
		if objectOfLog(lk) != k || !slices.Contains(logsOf(k), lk) {
			p.OK = false
		}
	}
	if kind == objWorktree {
		p.Start = v.Starts[id]
		if p.Start == "" || p.Start != d.Start {
			p.OK = false
		}
	}
	if p.Doc == nil {
		p.OK = false
	}
	return p
}

// proved reports whether every deletion the view holds carries its
// proof (a view cached by an older version doesn't).
func (v *remoteView) proved() bool {
	for _, d := range v.Deleted {
		if d.Proof == nil {
			return false
		}
	}
	return true
}

// applyRetire records the locations g retires.
func (v *remoteView) applyRetire(g *generation) error {
	seen := map[string]bool{}
	for _, loc := range g.Retire {
		key := loc
		if strings.HasPrefix(loc, rehomePrefix) {
			_, k, ok := parseRehome(loc)
			if !ok {
				return fmt.Errorf("%w: generation %d retires %q", ErrRemoteChanged, g.Gen, loc)
			}
			key = k
		}
		if payloadKind(key) == "" || seen[key] || v.loc(key) != loc {
			return fmt.Errorf("%w: generation %d retires %q, not a location", ErrRemoteChanged, g.Gen, loc)
		}
		seen[key] = true
	}
	if len(g.Retire) == 0 {
		return nil
	}
	if v.Retired == nil {
		v.Retired = map[string][]int64{}
	}
	if v.RetireTimes == nil {
		v.RetireTimes = map[int64]time.Time{}
	}
	for key := range seen {
		v.Retired[key] = append(v.Retired[key], g.Gen)
	}
	v.RetireTimes[g.Gen] = g.Time
	return nil
}

// staleError is a payload missing from its location: a remote gc may
// have removed it after a later generation moved its key.
type staleError struct {
	key, loc string
	err      error
}

func (e *staleError) Error() string { return e.err.Error() }
func (e *staleError) Unwrap() error { return e.err }

// notFound wraps a read's error as a staleError when the object wasn't
// there.
func notFound(key, loc string, err error) error {
	if errors.Is(err, remote.ErrNotFound) {
		return &staleError{key: key, loc: loc, err: err}
	}
	return err
}

// movedError is a staleError movedOn confirmed: the caller starts
// again.
type movedError struct{ err error }

func (e *movedError) Error() string { return e.err.Error() }
func (e *movedError) Unwrap() error { return e.err }

// movedOn reports whether err is a staleError whose key a generation
// after rec's read moved: the caller reads the remote again.
func (e *Engine) movedOn(ctx context.Context, name string, r remote.Remote, rec *receipt, err error) bool {
	var se *staleError
	if !errors.As(err, &se) {
		return false
	}
	v, lerr := e.loadView(ctx, name, r, rec)
	if lerr != nil {
		return false
	}
	if _, lerr := fetchGens(ctx, r, v); lerr != nil {
		return false
	}
	if _, ok := v.forgotten(se.key); ok {
		// A compaction forgot the key's retirements (its object deleted,
		// or its project joined): loc says the key again, but it moved.
		return true
	}
	return v.loc(se.key) != se.loc
}

// remoteReader reads the records of logs on the remote: from PairDB
// where it holds the same batch, else downloaded into the remote's
// staging folder.
type remoteReader struct {
	e    *Engine
	r    remote.Remote
	view *remoteView
	db   *localDB
	st   *pullStage
	jobs int
	// local maps a log's batches here by ID.
	local map[string]map[string]localBatch
}

func (e *Engine) newRemoteReader(name string, r remote.Remote, view *remoteView, jobs int) (*remoteReader, error) {
	db, err := e.readLocal()
	if err != nil {
		return nil, err
	}
	st, err := e.openStage(name)
	if err != nil {
		return nil, err
	}
	rr := &remoteReader{e: e, r: r, view: view, db: db, st: st, jobs: jobs, local: map[string]map[string]localBatch{}}
	for lk, bs := range db.logs {
		m := map[string]localBatch{}
		for _, b := range bs {
			m[b.ID] = b
		}
		rr.local[lk] = m
	}
	return rr, nil
}

// fetch stages the batches of logs and the starts of worktrees that
// PairDB doesn't hold.
func (rr *remoteReader) fetch(ctx context.Context, logs []string, starts []string) error {
	need := &pullNeed{batches: map[string]string{}, starts: map[string]string{}, blobs: map[string]bool{}}
	for _, lk := range logs {
		for _, b := range rr.view.heldLog(lk) {
			if lb, ok := rr.local[lk][b.ID]; ok && lb.SHA == b.SHA {
				continue
			}
			need.batches[batchKey(lk, b.ID)] = b.SHA
		}
	}
	for _, wt := range starts {
		d := rr.view.heldStart(wt)
		if data, err := rr.localStart(wt); err == nil && sha(data) == d {
			continue
		}
		need.starts[wt] = d
	}
	if need.empty() {
		return nil
	}
	return rr.e.download(ctx, rr.r, need, rr.st, rr.jobs, rr.view.loc)
}

// localStart returns this PairDB's start.json of wt.
func (rr *remoteReader) localStart(wt string) ([]byte, error) {
	if rr.db.worktrees[wt] == nil {
		return nil, ErrNotFound
	}
	p, err := rr.e.worktreePath(wt, StartFile)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(p)
}

// each calls fn with every record of the remote's log lk, in order.
// fetch must have staged what PairDB lacks.
func (rr *remoteReader) each(lk string, fn func(json.RawMessage) error) error {
	return rr.eachOf(lk, rr.view.heldLog(lk), fn)
}

// eachOf is each for the batches bs of the log lk.
func (rr *remoteReader) eachOf(lk string, bs []viewBatch, fn func(json.RawMessage) error) error {
	for _, b := range bs {
		var recs []json.RawMessage
		if lb, ok := rr.local[lk][b.ID]; ok && lb.SHA == b.SHA {
			if err := readBatches([]localBatch{lb}, func(_ int, rs []json.RawMessage) error {
				recs = rs
				return nil
			}); err != nil {
				return err
			}
		} else {
			var err error
			if recs, err = rr.st.records(journalBatch{ID: b.ID, SHA: b.SHA}); err != nil {
				return err
			}
		}
		for _, raw := range recs {
			if err := fn(raw); err != nil {
				return err
			}
		}
	}
	return nil
}

// start returns the remote's start object of wt.
func (rr *remoteReader) start(wt string) ([]byte, error) {
	d := rr.view.heldStart(wt)
	if data, err := rr.localStart(wt); err == nil && sha(data) == d {
		return data, nil
	}
	return rr.st.start(d)
}

// RemoteDeleteOptions are RemoteDelete's options.
type RemoteDeleteOptions struct {
	Threads   []string
	Worktrees []string
	// Tombstone keeps, frozen and ownerless, the worktrees of the set
	// that kept history needs, and lets a kept thread's parent go
	// (docs/DESIGN.md, "Remote tombstones").
	Tombstone bool
	DryRun    bool
	Jobs      int
}

// RemoteDeleted is an object a remote delete removes from the remote,
// or tombstones there.
type RemoteDeleted struct {
	Key string `json:"key"`
	// Batches counts each of its logs' batches on the remote.
	Batches map[string]int `json:"batches,omitempty"`
	// Here says whether this machine holds it: "" no, "same" with the
	// remote's history, "more" with history the remote doesn't have
	// (which stays here), "other" with another history.
	Here string `json:"here,omitempty"`
	// WasTombstone marks an earlier tombstone nothing kept needs any
	// more.
	WasTombstone bool `json:"was_tombstone,omitempty"`
	// Placed lists, for a thread a kept thread was forked from, the
	// projects the delete records it was placed in.
	Placed []string `json:"placed,omitempty"`
}

// RemoteDescendant is a kept thread that descends from a deleted one:
// it may hold copies of its messages up to the first fork point on the
// chain.
type RemoteDescendant struct {
	Key string `json:"key"`
	// Chain lists its ancestors from its parent to the deleted thread.
	Chain []string `json:"chain"`
}

// RemoteDeleteResult is what RemoteDelete did, or with DryRun would do.
type RemoteDeleteResult struct {
	Remote string `json:"remote"`
	// Read is the generation read; Gen the one the delete created.
	Read   int64           `json:"read"`
	Gen    int64           `json:"gen,omitempty"`
	DryRun bool            `json:"dry_run,omitempty"`
	Objs   []RemoteDeleted `json:"deleted"`
	// Tombstoned are the worktrees it keeps as tombstones.
	Tombstoned []RemoteDeleted `json:"tombstoned,omitempty"`
	// Descendants are the kept threads that descend from a deleted
	// thread.
	Descendants []RemoteDescendant `json:"descendants,omitempty"`
	// PushPending says a dry run found an interrupted push it didn't
	// settle.
	PushPending bool `json:"push_pending,omitempty"`
}

// RemoteDeleteRefusal is a remote delete refused: what the remote keeps
// would need what it deletes.
type RemoteDeleteRefusal struct {
	Needed []string `json:"needed"`
	// Tombstone says --tombstone would let some of it through.
	Tombstone bool `json:"tombstone,omitempty"`
}

func (r *RemoteDeleteRefusal) Error() string {
	hint := ""
	if r.Tombstone {
		hint = " (--tombstone keeps the worktrees kept history needs, and lets a kept fork's parent go)"
	}
	return fmt.Sprintf("remote delete %s: what the remote keeps needs what it would delete: %s%s", ErrRemoteRefused, strings.Join(r.Needed, "; "), hint)
}

func (r *RemoteDeleteRefusal) Unwrap() error { return ErrRemoteRefused }

// remoteMaintenance opens the remote named name for a delete or gc: its
// lock, an unrestricted configuration, no pull journal, an interrupted
// push settled (or, with dryRun, reported), and the remote's state.
//
// With auto (the automatic worker's run) it waits only so long for the
// lock, checks the setting again under it, refuses a restricted remote
// whatever the operation, and leaves an interrupted push's intent
// alone (ErrPushIntentPending) instead of settling it.
func (e *Engine) remoteMaintenance(ctx context.Context, name string, dryRun bool, jobs int, restricted bool, auto *maintainRun) (r remote.Remote, rec *receipt, unlock func() error, pending bool, err error) {
	c, r, unlock, err := e.maintainSession(ctx, name, auto)
	if err != nil {
		return nil, nil, nil, false, err
	}
	fail := func(err error) (remote.Remote, *receipt, func() error, bool, error) {
		unlock()
		return nil, nil, nil, false, err
	}
	if len(c.Projects) > 0 && (!restricted || auto != nil) {
		return fail(fmt.Errorf("%s: %w", name, ErrRemoteRestricted))
	}
	if j, err := e.readJournal(); err != nil {
		return fail(err)
	} else if j != nil {
		return fail(store.ErrPullPending)
	}
	if rec, err = e.readReceipt(name); err != nil {
		return fail(err)
	}
	if dryRun {
		in, err := e.livePushIntent(name, rec)
		if err != nil {
			return fail(err)
		}
		pending = in != nil
	} else if auto != nil {
		// Whoever was interrupted settles it: a manual push or pull.
		if in, err := e.livePushIntent(name, rec); err != nil {
			return fail(err)
		} else if in != nil {
			return fail(ErrPushIntentPending)
		}
	} else if rec, err = e.finishPush(ctx, name, r, rec, jobs); err != nil {
		return fail(err)
	}
	return r, rec, unlock, pending, nil
}

// RemoteDelete deletes threads (with the worktrees the remote says they
// own) and worktrees from the remote named name, not from PairDB: see
// docs/DESIGN.md, "Deleting on a remote".
func (e *Engine) RemoteDelete(ctx context.Context, name string, opts RemoteDeleteOptions) (*RemoteDeleteResult, error) {
	if len(opts.Threads)+len(opts.Worktrees) == 0 {
		return nil, errors.New("name a thread or worktree to delete")
	}
	r, rec, unlock, pending, err := e.remoteMaintenance(ctx, name, opts.DryRun, opts.Jobs, false, nil)
	if err != nil {
		return nil, err
	}
	defer unlock()
	for stale := 0; ; stale++ {
		res, err := e.remoteDelete(ctx, name, r, rec, opts)
		if err != nil && stale < maxStale && e.movedOn(ctx, name, r, rec, err) {
			continue
		}
		if res != nil {
			res.PushPending = pending
		}
		return res, err
	}
}

func (e *Engine) remoteDelete(ctx context.Context, name string, r remote.Remote, rec *receipt, opts RemoteDeleteOptions) (*RemoteDeleteResult, error) {
	view, err := e.loadView(ctx, name, r, rec)
	if err != nil {
		return nil, err
	}
	if _, err := fetchGens(ctx, r, view); err != nil {
		return nil, err
	}
	res := &RemoteDeleteResult{Remote: name, Read: view.Gen, DryRun: opts.DryRun, Objs: []RemoteDeleted{}}
	// The set: the named objects, and the worktrees the named threads
	// own on the remote.
	set := map[string]bool{}
	threads := map[string]bool{}
	name1 := func(k, what string) error {
		if view.isDeleted(k) {
			return fmt.Errorf("%s is %w already", what, ErrDeletedOnRemote)
		}
		if view.isTombstoned(k) {
			return fmt.Errorf("%s is %w: it goes with a remote delete once nothing the remote keeps needs it", what, ErrTombstonedOnRemote)
		}
		if _, ok := view.Docs[k]; !ok {
			return fmt.Errorf("%w: %s isn't on the remote", ErrNotFound, what)
		}
		set[k] = true
		return nil
	}
	for _, t := range opts.Threads {
		if err := name1(threadKey(t), "thread "+t); err != nil {
			return nil, err
		}
		threads[t] = true
	}
	for _, w := range opts.Worktrees {
		if err := name1(worktreeKey(w), "worktree "+w); err != nil {
			return nil, err
		}
	}
	for k, d := range view.Docs {
		if kind, _, _ := parseObjectKey(k); kind == objWorktree && threads[docString(d, "owner")] {
			set[k] = true
		}
	}
	// Read every log of the remote, tombstones' included: what's kept
	// refers to the set, and what's deleted to what's kept.
	rr, err := e.newRemoteReader(name, r, view, opts.Jobs)
	if err != nil {
		return nil, err
	}
	readLogs := view.heldLogs()
	if err := rr.fetch(ctx, readLogs, nil); err != nil {
		return nil, err
	}
	type edge struct {
		from, to string
		kind     needKind
		why      string
	}
	var edges []edge
	emit := func(from, to string, kind needKind, why string) {
		edges = append(edges, edge{from, to, kind, why})
	}
	for _, k := range slices.Sorted(mapsKeys(view.Docs)) {
		docNeeds(k, view.Docs[k], emit)
	}
	for _, k := range slices.Sorted(mapsKeys(view.Tombstoned)) {
		docNeeds(k, view.Tombstoned[k].Doc, emit)
	}
	for _, lk := range readLogs {
		err := logNeeds(lk, func(fn func(json.RawMessage) error) error { return rr.each(lk, fn) }, emit)
		if err != nil {
			return nil, err
		}
	}
	// The closure: from what the remote keeps live, the worktrees of
	// the set (with --tombstone) and the earlier tombstones that kept
	// history needs for replay or names, through tombstones' own replay
	// needs (docs/DESIGN.md, "Remote tombstones").
	live := func(k string) bool {
		_, ok := view.Docs[k]
		return ok && !set[k]
	}
	candidate := func(k string) bool {
		if kind, _, _ := parseObjectKey(k); kind != objWorktree {
			return false
		}
		return view.isTombstoned(k) || opts.Tombstone && set[k]
	}
	reached := map[string]bool{}
	var queue []string
	reach := func(k string) {
		if candidate(k) && !reached[k] {
			reached[k] = true
			queue = append(queue, k)
		}
	}
	for _, ed := range edges {
		if !live(ed.from) {
			continue
		}
		// A share published since keeps an earlier tombstone; it never
		// makes one (it refuses, below).
		if ed.kind == needReplay || ed.kind == needName || ed.kind == needShare && view.isTombstoned(ed.to) {
			reach(ed.to)
		}
	}
	replayFrom := map[string][]string{}
	for _, ed := range edges {
		if ed.kind == needReplay {
			replayFrom[ed.from] = append(replayFrom[ed.from], ed.to)
		}
	}
	for len(queue) > 0 {
		k := queue[0]
		queue = queue[1:]
		for _, to := range replayFrom[k] {
			reach(to)
		}
	}
	// A tombstone nothing reaches any more goes with this delete.
	for k := range view.Tombstoned {
		if !reached[k] {
			set[k] = true
		}
	}
	kept := func(k string) bool { return live(k) || reached[k] }
	refuse := &RemoteDeleteRefusal{}
	for _, ed := range edges {
		if !set[ed.to] || !kept(ed.from) {
			continue
		}
		switch ed.kind {
		case needReplay, needName:
			if reached[ed.to] {
				continue // kept as a tombstone
			}
			if kind, _, _ := parseObjectKey(ed.to); kind == objWorktree && !opts.Tombstone {
				refuse.Tombstone = true
			}
		case needParent:
			if opts.Tombstone {
				continue // it stays an ID
			}
			refuse.Tombstone = true
		case needOwnership, needRevert:
			if reached[ed.from] {
				continue // a tombstone needs no event of the owner it lost
			}
		}
		refuse.Needed = append(refuse.Needed, ed.why)
	}
	if len(refuse.Needed) > 0 {
		slices.Sort(refuse.Needed)
		refuse.Needed = slices.Compact(refuse.Needed)
		return nil, refuse
	}
	// The kept threads that descend from a deleted one, through kept
	// threads and threads deleted earlier.
	parentOf := func(k string) string {
		d, ok := view.Docs[k]
		if !ok {
			if del, gone := view.Deleted[k]; gone && del.Proof != nil {
				d = del.Proof.Doc
			}
		}
		var p *ThreadParent
		if raw, ok := d["parent"]; ok && !isNull(raw) {
			if err := json.Unmarshal(raw, &p); err == nil && p != nil && p.Thread != "" {
				return threadKey(p.Thread)
			}
		}
		return ""
	}
	orphans := false
	// forked: the threads of the set a kept thread was forked from.
	forked := map[string]bool{}
	for _, k := range slices.Sorted(mapsKeys(view.Docs)) {
		if kind, _, _ := parseObjectKey(k); kind != objThread || set[k] {
			continue
		}
		if p := parentOf(k); set[p] {
			forked[p] = true
		}
		var chain []string
		seen := map[string]bool{k: true}
		for p := parentOf(k); p != "" && !seen[p]; p = parentOf(p) {
			seen[p] = true
			chain = append(chain, p)
			if set[p] {
				res.Descendants = append(res.Descendants, RemoteDescendant{Key: k, Chain: slices.Clone(chain)})
				orphans = orphans || len(chain) == 1
				break
			}
		}
	}
	// The generation: each object at its position.
	placing := false
	g := &generation{Format: RemoteFormat2, Gen: view.Gen + 1, Prev: view.Digest, Time: e.now(), Deleted: map[string]deletedObject{}}
	for _, k := range slices.Sorted(mapsKeys(set)) {
		d := deletedObject{Logs: map[string]logPos{}}
		o := RemoteDeleted{Key: k, Batches: map[string]int{}, WasTombstone: view.isTombstoned(k)}
		for _, lk := range logsOf(k) {
			bs := view.heldLog(lk)
			p := logPos{Batches: len(bs)}
			if len(bs) > 0 {
				p.SHA = bs[len(bs)-1].SHA
			}
			d.Logs[lk] = p
			o.Batches[lk] = len(bs)
		}
		kind, id, _ := parseObjectKey(k)
		if kind == objWorktree {
			d.Start = view.heldStart(id)
		}
		if forked[k] {
			// Where the remote's history placed it, for the forks it
			// keeps (a restricted remote places them by it).
			ps, err := placeDeleted(view, rr, id)
			if err != nil {
				return nil, err
			}
			d.Placed, o.Placed = ps, ps
			placing = placing || len(ps) > 0
		}
		if rr.db.has(k) {
			o.Here = "same"
			for _, lk := range logsOf(k) {
				l, rl := rr.db.logs[lk], view.heldLog(lk)
				switch {
				case !batchPrefix(rl, l):
					o.Here = "other"
				case len(l) > len(rl) && o.Here == "same":
					o.Here = "more"
				}
			}
		}
		if reached[k] && !view.isTombstoned(k) {
			if g.Tombstoned == nil {
				g.Tombstoned = map[string]genTombstone{}
			}
			g.Tombstoned[k] = genTombstone{Logs: d.Logs, Start: d.Start}
			res.Tombstoned = append(res.Tombstoned, o)
			continue
		}
		g.Deleted[k] = d
		res.Objs = append(res.Objs, o)
	}
	if len(g.Tombstoned) > 0 || orphans {
		g.Format = RemoteFormat4
	}
	if placing {
		g.Format = RemoteFormat7
	}
	if opts.DryRun {
		return res, nil
	}
	data, err := json.Marshal(g)
	if err != nil {
		return nil, err
	}
	created, err := createGen(ctx, r, g.Gen, data)
	if err != nil {
		return nil, err
	}
	if !created {
		return nil, fmt.Errorf("%w: another machine wrote generation %d meanwhile; review what would go (--dry-run) and run remote delete again", ErrRemoteAhead, g.Gen)
	}
	if err := e.atStep("remote-delete-gen"); err != nil {
		return nil, err
	}
	if err := view.apply(g, sha(data)); err != nil {
		return nil, err
	}
	next := rec.clone()
	next.setRead(g.Gen, view.Digest, rec.Gen == g.Gen-1)
	if err := e.saveReceipt(name, next); err != nil {
		return nil, err
	}
	e.saveView(name, view)
	res.Gen = g.Gen
	return res, nil
}

func hasKey[K comparable, V any](m map[K]V, k K) bool {
	_, ok := m[k]
	return ok
}

// RemoteGCOptions are RemoteGC's options.
type RemoteGCOptions struct {
	// Grace keeps a retired location this long after the generation
	// that retired it.
	Grace  time.Duration
	DryRun bool
	Jobs   int
	// auto is set for the automatic worker's run.
	auto *maintainRun
}

// RemoteGCKept is a dead object the grace keeps.
type RemoteGCKept struct {
	Key   string    `json:"key"`
	Until time.Time `json:"until"`
}

// RemoteGCResult is what RemoteGC did, or with DryRun would do.
type RemoteGCResult struct {
	Remote string `json:"remote"`
	// Read is the generation read; Gen the one gc created to retire
	// locations (0 if none).
	Read   int64 `json:"read"`
	Gen    int64 `json:"gen,omitempty"`
	DryRun bool  `json:"dry_run,omitempty"`
	// Reachable counts the objects the generations reach (generations
	// and format.json left out).
	Reachable int `json:"reachable"`
	// Retired are the locations gc retired (or would).
	Retired []string `json:"retired,omitempty"`
	// Deleted are the objects it deleted (or would).
	Deleted []string `json:"deleted,omitempty"`
	// Kept are dead objects the grace keeps, and until when.
	Kept []RemoteGCKept `json:"kept,omitempty"`
	// Unknown are keys gc left alone: no known shape, or a location of
	// a generation it didn't read.
	Unknown     []string `json:"unknown,omitempty"`
	PushPending bool     `json:"push_pending,omitempty"`
}

// RemoteGC removes from the remote named name what no generation can
// name any more: see docs/DESIGN.md, "Remote garbage collection".
func (e *Engine) RemoteGC(ctx context.Context, name string, opts RemoteGCOptions) (*RemoteGCResult, error) {
	if opts.Grace < 0 {
		return nil, errors.New("the grace can't be negative")
	}
	r, rec, unlock, pending, err := e.remoteMaintenance(ctx, name, opts.DryRun, opts.Jobs, false, opts.auto)
	if err != nil {
		return nil, err
	}
	defer unlock()
	stale := 0
	for range 8 {
		res, retry, err := e.remoteGC(ctx, name, r, rec, opts)
		if err != nil && stale < maxStale && e.movedOn(ctx, name, r, rec, err) {
			stale++
			continue
		}
		if err != nil {
			return nil, err
		}
		if retry {
			continue
		}
		res.PushPending = pending
		return res, nil
	}
	return nil, fmt.Errorf("remote gc of %s: other machines kept writing generations; try again", name)
}

// remoteGC runs one gc pass; retry is true if another machine took the
// generation number it was about to create.
func (e *Engine) remoteGC(ctx context.Context, name string, r remote.Remote, rec *receipt, opts RemoteGCOptions) (*RemoteGCResult, bool, error) {
	// 1. The remote's state, and what it reaches.
	view, err := e.loadView(ctx, name, r, rec)
	if err != nil {
		return nil, false, err
	}
	if _, err := fetchGens(ctx, r, view); err != nil {
		return nil, false, err
	}
	res := &RemoteGCResult{Remote: name, Read: view.Gen, DryRun: opts.DryRun}
	reach, err := e.remoteReachable(ctx, name, r, view, opts.Jobs)
	if err != nil {
		return nil, false, err
	}
	res.Reachable = len(reach)
	// 2. What the remote holds that it doesn't reach.
	var listed []string
	for _, p := range []string{"blobs", "w", "t", "p", "rehome"} {
		keys, err := r.List(ctx, p)
		if err != nil {
			return nil, false, err
		}
		listed = append(listed, keys...)
	}
	slices.Sort(listed)
	type deadObj struct {
		loc string
		gen int64 // the generation that retired it, 0 if none
		// at is when it counts as retired, for a key whose retirements
		// a compaction forgot.
		at *time.Time
	}
	var retire []string
	var dead []deadObj
	for _, loc := range listed {
		if reach[loc] {
			continue
		}
		key := loc
		if strings.HasPrefix(loc, rehomePrefix) {
			gen, k, ok := parseRehome(loc)
			if !ok || gen > view.Gen {
				res.Unknown = append(res.Unknown, loc)
				continue
			}
			key = k
		}
		if payloadKind(key) == "" {
			res.Unknown = append(res.Unknown, loc)
			continue
		}
		if view.loc(key) == loc {
			// Its key's current location (the key itself, or where a
			// kept retirement moved it), which no generation retired: a
			// payload a delete or join left, or an aborted push's, even
			// beside a sibling whose retirement a compaction forgot. It
			// is retired from now, with its grace.
			retire = append(retire, loc)
			continue
		}
		if at, ok := view.forgotAt(key); ok && view.retiredBy(key, loc) == 0 {
			// A rehomed location of a deleted object's key or a joined
			// project's alias batch whose retirement a compaction
			// forgot: retired then (also once the key itself was
			// retired again since, which leaves it no retirement on
			// record).
			dead = append(dead, deadObj{loc: loc, at: &at})
			continue
		}
		dead = append(dead, deadObj{loc: loc, gen: view.retiredBy(key, loc)})
	}
	now := e.now()
	// 3. Retire the unreachable locations.
	if len(retire) > 0 {
		res.Retired = retire
		gen := view.Gen + 1
		if !opts.DryRun {
			g := &generation{Format: RemoteFormat2, Gen: gen, Prev: view.Digest, Time: now, Retire: retire}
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
			if err := e.atStep("remote-gc-retire"); err != nil {
				return nil, false, err
			}
			if err := view.apply(g, sha(data)); err != nil {
				return nil, false, err
			}
			next := rec.clone()
			next.setRead(g.Gen, view.Digest, rec.Gen == g.Gen-1)
			if err := e.saveReceipt(name, next); err != nil {
				return nil, false, err
			}
			*rec = *next
			e.saveView(name, view)
			res.Gen = g.Gen
		}
		for _, loc := range retire {
			dead = append(dead, deadObj{loc: loc, gen: -1})
		}
	}
	// 4. Sweep what the grace doesn't keep.
	var sweep []string
	for _, d := range dead {
		var at time.Time
		switch {
		case d.at != nil:
			at = *d.at
		case d.gen < 0:
			at = now
		case d.gen > 0:
			at = view.RetireTimes[d.gen]
		}
		if (d.gen != 0 || d.at != nil) && now.Sub(at) < opts.Grace {
			res.Kept = append(res.Kept, RemoteGCKept{Key: d.loc, Until: at.Add(opts.Grace)})
			continue
		}
		sweep = append(sweep, d.loc)
	}
	slices.Sort(sweep)
	res.Deleted = sweep
	if opts.DryRun {
		return res, false, nil
	}
	var mu sync.Mutex
	err = transfer(ctx, remoteJobs(opts.Jobs), sweep, func(ctx context.Context, loc string) error {
		if err := r.Delete(ctx, loc); err != nil {
			return fmt.Errorf("deleting %s: %w", loc, err)
		}
		mu.Lock()
		defer mu.Unlock()
		return e.atStep("remote-gc-delete")
	})
	if err != nil {
		return nil, false, err
	}
	return res, false, nil
}

// remoteReachable returns the locations of every payload the remote's
// state reaches: its logs' batches, its starts, and the blobs those
// name.
func (e *Engine) remoteReachable(ctx context.Context, name string, r remote.Remote, view *remoteView, jobs int) (map[string]bool, error) {
	reach := map[string]bool{}
	var wlogs []string
	for _, lk := range slices.Sorted(mapsKeys(view.Logs)) {
		for _, b := range view.Logs[lk] {
			reach[view.loc(batchKey(lk, b.ID))] = true
		}
		if kind, _, _ := parseLogKey(lk); kind == objWorktree {
			wlogs = append(wlogs, lk)
		}
	}
	starts := slices.Collect(mapsKeys(view.Starts))
	// A tombstone's history is held like any object's.
	for k, t := range view.Tombstoned {
		_, id, _ := parseObjectKey(k)
		starts = append(starts, id)
		for lk, bs := range t.Logs {
			for _, b := range bs {
				reach[view.loc(batchKey(lk, b.ID))] = true
			}
			wlogs = append(wlogs, lk)
		}
	}
	slices.Sort(wlogs)
	slices.Sort(starts)
	for _, wt := range starts {
		reach[view.loc(startKey(wt))] = true
	}
	rr, err := e.newRemoteReader(name, r, view, jobs)
	if err != nil {
		return nil, err
	}
	if err := rr.fetch(ctx, wlogs, starts); err != nil {
		return nil, err
	}
	blobs := map[string]bool{}
	for _, lk := range wlogs {
		var recs []json.RawMessage
		if err := rr.each(lk, func(raw json.RawMessage) error {
			recs = append(recs, raw)
			if len(recs) == 256 {
				err := recordHashes(recs, blobs)
				recs = recs[:0]
				return err
			}
			return nil
		}); err != nil {
			return nil, err
		}
		if err := recordHashes(recs, blobs); err != nil {
			return nil, fmt.Errorf("%s: %w", lk, err)
		}
	}
	for _, wt := range starts {
		data, err := rr.start(wt)
		if err != nil {
			return nil, err
		}
		var st Start
		if err := json.Unmarshal(data, &st); err != nil {
			return nil, fmt.Errorf("%w: the start of %s: %v", ErrRemoteChanged, wt, err)
		}
		for _, ent := range st.Manifest {
			entryHashes(&ent, blobs)
		}
	}
	for h := range blobs {
		reach[view.loc(blobKey(h))] = true
	}
	return reach, nil
}

// needKind is how one object needs another (docNeeds, logNeeds).
type needKind int

const (
	needReplay    needKind = iota // a fork origin, a merge source or base
	needName                      // a thread's event names a worktree
	needShare                     // a thread shares a worktree
	needOwner                     // a thread owns a worktree
	needParent                    // a thread's parent
	needOwnership                 // a worktree's ownership change or restore, in a thread's event
	needRevert                    // a worktree's revert edit, of a thread
)

// docNeeds emits what an object's portable fields make it need, and
// what needs it: emit(from, to, why) says from needs to (docs/DESIGN.md,
// "Deleting on a remote", step 3).
func docNeeds(k string, d doc, emit func(from, to string, kind needKind, why string)) {
	kind, _, _ := parseObjectKey(k)
	switch kind {
	case objWorktree:
		if owner := docString(d, "owner"); owner != "" {
			emit(threadKey(owner), k, needOwner, fmt.Sprintf("%s is owned by %s", k, threadKey(owner)))
		}
		var fo *StateRef
		if raw, ok := d["fork_origin"]; ok && !isNull(raw) {
			if err := json.Unmarshal(raw, &fo); err == nil && fo != nil && fo.Worktree != "" {
				emit(k, worktreeKey(fo.Worktree), needReplay, fmt.Sprintf("%s is forked from %s", k, worktreeKey(fo.Worktree)))
			}
		}
	case objThread:
		var p *ThreadParent
		if raw, ok := d["parent"]; ok && !isNull(raw) {
			if err := json.Unmarshal(raw, &p); err == nil && p != nil && p.Thread != "" {
				emit(k, threadKey(p.Thread), needParent, fmt.Sprintf("%s is a fork of %s", k, threadKey(p.Thread)))
			}
		}
		var shares []string
		if raw, ok := d["shares"]; ok && !isNull(raw) {
			_ = json.Unmarshal(raw, &shares)
		}
		for _, w := range shares {
			if w != "" {
				emit(k, worktreeKey(w), needShare, fmt.Sprintf("%s shares %s", k, worktreeKey(w)))
			}
		}
	}
}

// logNeeds emits, as docNeeds does, what a worktree's or thread's log
// (its records, through each) makes it need, and what needs it.
func logNeeds(lk string, each func(func(json.RawMessage) error) error, emit func(from, to string, kind needKind, why string)) error {
	kind, id, err := parseLogKey(lk)
	if err != nil {
		return err
	}
	switch kind {
	case objWorktree:
		return each(func(raw json.RawMessage) error {
			var rec struct {
				Seq    int64      `json:"seq"`
				Thread string     `json:"thread"`
				Src    *StateRef  `json:"src"`
				Base   *MergeBase `json:"base"`
				Origin string     `json:"origin"`
				Undo   []int64    `json:"undo"`
			}
			if err := json.Unmarshal(raw, &rec); err != nil {
				return fmt.Errorf("%s: %w", lk, err)
			}
			if rec.Src != nil && rec.Src.Worktree != "" && rec.Src.Worktree != id {
				emit(lk, worktreeKey(rec.Src.Worktree), needReplay, fmt.Sprintf("%s seq %d takes from %s", lk, rec.Seq, worktreeKey(rec.Src.Worktree)))
			}
			if rec.Base != nil && rec.Base.State != nil && rec.Base.State.Worktree != "" {
				emit(lk, worktreeKey(rec.Base.State.Worktree), needReplay, fmt.Sprintf("%s seq %d merged with a base in %s", lk, rec.Seq, worktreeKey(rec.Base.State.Worktree)))
			}
			if rec.Origin == OriginRevert && len(rec.Undo) == 0 && rec.Thread != "" {
				emit(lk, threadKey(rec.Thread), needRevert, fmt.Sprintf("%s seq %d was restored by a revert of %s", lk, rec.Seq, threadKey(rec.Thread)))
			}
			return nil
		})
	case objThread:
		return each(func(raw json.RawMessage) error {
			var ev Event
			if err := json.Unmarshal(raw, &ev); err != nil {
				return fmt.Errorf("%s: %w", lk, err)
			}
			at := fmt.Sprintf("%s event %d", lk, ev.Seq)
			named := slices.Collect(mapsKeys(ev.Heads))
			if ev.Worktree != "" {
				named = append(named, ev.Worktree)
			}
			named = append(named, ev.Detached...)
			named = append(named, ev.Left...)
			slices.Sort(named)
			for _, w := range slices.Compact(named) {
				if w == "" {
					continue
				}
				wk := worktreeKey(w)
				if ev.Heads != nil && hasKey(ev.Heads, w) || w == ev.Worktree && ev.Head != nil || slices.Contains(ev.Detached, w) {
					emit(wk, lk, needOwnership, fmt.Sprintf("%s, which the delete removes, changed the ownership of %s", at, wk))
				}
				emit(lk, wk, needName, fmt.Sprintf("%s names %s", at, wk))
			}
			return nil
		})
	}
	return nil
}
