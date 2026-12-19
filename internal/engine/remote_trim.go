package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/fantashley/pair-tree/internal/remote"
)

// Trimming a remote's tombstones: each tombstone's log is cut after the
// last batch kept history refers into, so remote gc can reclaim the
// rest. See docs/DESIGN.md, "Trimming tombstones".

// RemoteFormat6 is the format of a generation that trims tombstones. A
// version that doesn't know it refuses the remote there.
const RemoteFormat6 = 6

// ErrTrimMissing is returned by a trim that finds kept history
// referring past a tombstone's frozen end.
var ErrTrimMissing = errors.New("kept history refers past a tombstone's frozen end")

// genTrim is a tombstone a format-6 generation trims: each log it cuts.
type genTrim struct {
	Logs map[string]trimPos `json:"logs"`
}

// trimPos is a log's cut: where it was, and where it ends now.
type trimPos struct {
	Was     logPos `json:"was"`
	Batches int    `json:"batches"`
	SHA     string `json:"sha256,omitempty"`
}

// wholeDigest names a log's ordered batch list: what a tombstone's log
// was when it was frozen, kept once it is trimmed (docs/DESIGN.md,
// "Trimming tombstones").
func wholeDigest(bs []viewBatch) string {
	var b strings.Builder
	for _, x := range bs {
		b.WriteString(x.ID)
		b.WriteByte(' ')
		b.WriteString(x.SHA)
		b.WriteByte('\n')
	}
	return sha([]byte(b.String()))
}

// applyTrimmed cuts the logs of the tombstones g trims: each must be at
// the position g says it was, and hold the batch g cuts it to.
func (v *remoteView) applyTrimmed(g *generation) error {
	for _, k := range slices.Sorted(maps.Keys(g.Trimmed)) {
		bad := func(what string) error {
			return fmt.Errorf("%w: generation %d trims %q: %s", ErrRemoteChanged, g.Gen, k, what)
		}
		t := v.Tombstoned[k]
		if t == nil {
			return bad("the remote doesn't hold it as a tombstone")
		}
		tr := g.Trimmed[k]
		if len(tr.Logs) == 0 {
			return bad("it cuts no log")
		}
		// A copy: views share their tombstones.
		nt := &viewTombstone{Doc: t.Doc, Gen: t.Gen, Logs: maps.Clone(t.Logs), Start: t.Start, Whole: maps.Clone(t.Whole)}
		for _, lk := range slices.Sorted(maps.Keys(tr.Logs)) {
			if !slices.Contains(logsOf(k), lk) {
				return bad("a log of another object")
			}
			bs, p := t.Logs[lk], tr.Logs[lk]
			if len(bs) != p.Was.Batches || len(bs) == 0 || bs[len(bs)-1].SHA != p.Was.SHA {
				return bad("its log isn't at the position it is cut from")
			}
			if p.Batches < 0 || p.Batches >= len(bs) || p.Batches == 0 && p.SHA != "" || p.Batches > 0 && bs[p.Batches-1].SHA != p.SHA {
				return bad("its log doesn't hold the batch it is cut to")
			}
			if _, ok := nt.Whole[lk]; !ok {
				if nt.Whole == nil {
					nt.Whole = map[string]string{}
				}
				nt.Whole[lk] = wholeDigest(bs)
			}
			nt.Logs[lk] = slices.Clone(bs[:p.Batches])
		}
		v.Tombstoned[k] = nt
	}
	return nil
}

// RemoteTrimOptions are RemoteTrim's options.
type RemoteTrimOptions struct {
	DryRun bool
	Jobs   int
}

// RemoteTrimmed is one tombstone's log a trim cuts (or would).
type RemoteTrimmed struct {
	Key string `json:"key"`
	Log string `json:"log"`
	// Was and Batches are the log's batches before and after; Seq is
	// the highest sequence kept history refers to (0: none), and By
	// what refers to it.
	Was     int    `json:"was"`
	Batches int    `json:"batches"`
	Seq     int64  `json:"seq"`
	By      string `json:"by,omitempty"`
}

// RemoteTrimResult is what RemoteTrim did, or with DryRun would do.
type RemoteTrimResult struct {
	Remote string `json:"remote"`
	Read   int64  `json:"read"`
	Gen    int64  `json:"gen,omitempty"`
	DryRun bool   `json:"dry_run,omitempty"`
	// Tombstones counts the remote's tombstones; Trimmed are the logs
	// cut.
	Tombstones  int             `json:"tombstones"`
	Trimmed     []RemoteTrimmed `json:"trimmed"`
	PushPending bool            `json:"push_pending,omitempty"`
}

// RemoteTrim cuts the log of each tombstone of the remote named name
// after the last batch kept history refers into: see docs/DESIGN.md,
// "Trimming tombstones".
func (e *Engine) RemoteTrim(ctx context.Context, name string, opts RemoteTrimOptions) (*RemoteTrimResult, error) {
	r, rec, unlock, pending, err := e.remoteMaintenance(ctx, name, opts.DryRun, opts.Jobs, false, nil)
	if err != nil {
		return nil, err
	}
	defer unlock()
	stale := 0
	for range maxRelist + maxStale {
		res, retry, err := e.remoteTrim(ctx, name, r, rec, opts)
		if err != nil && stale < maxStale && e.movedOn(ctx, name, r, rec, err) {
			// A batch it read was replaced or collected meanwhile: the
			// remote is read again.
			stale++
			continue
		}
		if err != nil {
			return nil, err
		}
		if retry {
			// Another writer took the number: what it published may
			// refer further in, so the plan is made again.
			continue
		}
		res.PushPending = pending
		return res, nil
	}
	return nil, fmt.Errorf("remote trim-tombstones of %s: other machines kept writing generations; try again", name)
}

// posRef is a reference into a worktree's history at a sequence.
type posRef struct {
	to  string // the worktree's key
	seq int64
	why string
}

// docRefs emits the positional reference a worktree's document makes:
// its fork origin.
func docRefs(k string, d doc, emit func(posRef)) {
	if kind, _, _ := parseObjectKey(k); kind != objWorktree {
		return
	}
	var fo *StateRef
	if raw, ok := d["fork_origin"]; ok && !isNull(raw) {
		if err := json.Unmarshal(raw, &fo); err == nil && fo != nil && fo.Worktree != "" {
			emit(posRef{worktreeKey(fo.Worktree), fo.Seq, fmt.Sprintf("the fork origin of %s", k)})
		}
	}
}

// recordRefs emits the positional references one record of log lk
// makes: an edit's or merge record's source, a merge base, an event's
// numbered heads. It returns the record's own sequence.
func recordRefs(lk string, raw json.RawMessage, emit func(posRef)) (int64, error) {
	kind, id, err := parseLogKey(lk)
	if err != nil {
		return 0, err
	}
	switch kind {
	case objWorktree:
		var rec struct {
			Seq  int64      `json:"seq"`
			Src  *StateRef  `json:"src"`
			Base *MergeBase `json:"base"`
		}
		if err := json.Unmarshal(raw, &rec); err != nil {
			return 0, fmt.Errorf("%s: %w", lk, err)
		}
		if rec.Src != nil && rec.Src.Worktree != "" && rec.Src.Worktree != id {
			emit(posRef{worktreeKey(rec.Src.Worktree), rec.Src.Seq, fmt.Sprintf("a source in %s seq %d", lk, rec.Seq)})
		}
		if rec.Base != nil && rec.Base.State != nil && rec.Base.State.Worktree != "" && rec.Base.State.Worktree != id {
			emit(posRef{worktreeKey(rec.Base.State.Worktree), rec.Base.State.Seq, fmt.Sprintf("a merge base in %s seq %d", lk, rec.Seq)})
		}
		return rec.Seq, nil
	case objThread:
		var ev Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			return 0, fmt.Errorf("%s: %w", lk, err)
		}
		for _, w := range slices.Sorted(maps.Keys(ev.Heads)) {
			emit(posRef{worktreeKey(w), ev.Heads[w], fmt.Sprintf("the heads of %s event %d", lk, ev.Seq)})
		}
		if ev.Worktree != "" && ev.Head != nil {
			emit(posRef{worktreeKey(ev.Worktree), *ev.Head, fmt.Sprintf("the head of %s event %d", lk, ev.Seq)})
		}
		return ev.Seq, nil
	}
	return 0, nil
}

// remoteTrim plans and publishes one trim; retry is true if another
// machine took the generation number it was about to create.
func (e *Engine) remoteTrim(ctx context.Context, name string, r remote.Remote, rec *receipt, opts RemoteTrimOptions) (*RemoteTrimResult, bool, error) {
	view, err := e.loadView(ctx, name, r, rec)
	if err != nil {
		return nil, false, err
	}
	if _, err := fetchGens(ctx, r, view); err != nil {
		return nil, false, err
	}
	res := &RemoteTrimResult{Remote: name, Read: view.Gen, DryRun: opts.DryRun, Tombstones: len(view.Tombstoned), Trimmed: []RemoteTrimmed{}}
	if len(view.Tombstoned) == 0 {
		return res, false, nil
	}
	// Every log of the remote, tombstones' included: what is kept
	// refers into the tombstones, and they into each other.
	rr, err := e.newRemoteReader(name, r, view, opts.Jobs)
	if err != nil {
		return nil, false, err
	}
	if err := rr.fetch(ctx, view.heldLogs(), nil); err != nil {
		return nil, false, err
	}
	// need is the highest sequence required of each tombstone, and by
	// what.
	type needed struct {
		seq int64
		why string
	}
	need := map[string]*needed{}
	for k := range view.Tombstoned {
		need[k] = &needed{}
	}
	changed := false
	want := func(p posRef) {
		if n := need[p.to]; n != nil && p.seq > n.seq {
			n.seq, n.why, changed = p.seq, p.why, true
		}
	}
	// What the remote keeps live.
	for _, k := range slices.Sorted(mapsKeys(view.Docs)) {
		docRefs(k, view.Docs[k], want)
	}
	// In order: of two referrers at the same sequence, the first named
	// is the one shown.
	for _, lk := range slices.Sorted(mapsKeys(view.Logs)) {
		kind, _, err := parseLogKey(lk)
		if err != nil {
			return nil, false, err
		}
		if kind != objWorktree && kind != objThread {
			continue
		}
		if err := rr.each(lk, func(raw json.RawMessage) error {
			_, err := recordRefs(lk, raw, want)
			return err
		}); err != nil {
			return nil, false, err
		}
	}
	// Each tombstone's batches: the highest sequence through each, and
	// what its records refer to.
	type tombBatch struct {
		through int64
		refs    []posRef
	}
	batches := map[string][]tombBatch{}
	for _, k := range slices.Sorted(mapsKeys(view.Tombstoned)) {
		t := view.Tombstoned[k]
		// A tombstone needs its own origin whatever is kept of its log.
		docRefs(k, t.Doc, want)
		var through int64
		for _, b := range t.Logs[k] {
			var tb tombBatch
			if err := rr.eachOf(k, []viewBatch{b}, func(raw json.RawMessage) error {
				seq, err := recordRefs(k, raw, func(p posRef) { tb.refs = append(tb.refs, p) })
				through = max(through, seq)
				return err
			}); err != nil {
				return nil, false, err
			}
			tb.through = through
			batches[k] = append(batches[k], tb)
		}
	}
	// keep returns how many batches of tombstone k hold everything
	// through its needed sequence.
	keep := func(k string) (int, error) {
		n, bs := need[k], batches[k]
		if n.seq <= 0 {
			return 0, nil
		}
		for i, b := range bs {
			if b.through >= n.seq {
				return i + 1, nil
			}
		}
		return 0, fmt.Errorf("%w: %s refers to %s at sequence %d, and the remote holds it through %d", ErrTrimMissing, n.why, k, n.seq, func() int64 {
			if len(bs) == 0 {
				return 0
			}
			return bs[len(bs)-1].through
		}())
	}
	// To a fixed point: what a tombstone's kept batches refer to is
	// kept in turn (the records a batch boundary keeps count too).
	for changed = true; changed; {
		changed = false
		for _, k := range slices.Sorted(mapsKeys(view.Tombstoned)) {
			c, err := keep(k)
			if err != nil {
				return nil, false, err
			}
			for _, b := range batches[k][:c] {
				for _, p := range b.refs {
					want(p)
				}
			}
		}
	}
	g := &generation{Format: RemoteFormat6, Gen: view.Gen + 1, Prev: view.Digest, Time: e.now(), Trimmed: map[string]genTrim{}}
	for _, k := range slices.Sorted(mapsKeys(view.Tombstoned)) {
		c, err := keep(k)
		if err != nil {
			return nil, false, err
		}
		bs := view.Tombstoned[k].Logs[k]
		if c >= len(bs) {
			continue
		}
		p := trimPos{Was: logPos{Batches: len(bs), SHA: bs[len(bs)-1].SHA}, Batches: c}
		if c > 0 {
			p.SHA = bs[c-1].SHA
		}
		g.Trimmed[k] = genTrim{Logs: map[string]trimPos{k: p}}
		res.Trimmed = append(res.Trimmed, RemoteTrimmed{Key: k, Log: k, Was: len(bs), Batches: c, Seq: need[k].seq, By: need[k].why})
	}
	if opts.DryRun || len(g.Trimmed) == 0 {
		return res, false, nil
	}
	data, err := json.Marshal(g)
	if err != nil {
		return nil, false, err
	}
	if err := e.atStep("remote-trim-plan"); err != nil {
		return nil, false, err
	}
	created, err := createGen(ctx, r, g.Gen, data)
	if err != nil {
		return nil, false, err
	}
	if !created {
		return nil, true, nil
	}
	if err := e.atStep("remote-trim-gen"); err != nil {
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
	e.saveView(name, view)
	res.Gen = g.Gen
	return res, false, nil
}

// trimSound reports whether the tombstones of a state read from a
// checkpoint are whole entries, and trimmed only past a format-6
// generation.
func (v *remoteView) trimSound() bool {
	for _, t := range v.Tombstoned {
		if t == nil || len(t.Whole) > 0 && v.Format6 <= 0 {
			return false
		}
	}
	return true
}
