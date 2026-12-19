package engine

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/remote"
)

func (m *machine) trim(t *testing.T, dry bool) *RemoteTrimResult {
	t.Helper()
	res, err := m.e.RemoteTrim(context.Background(), "shared", RemoteTrimOptions{DryRun: dry, Jobs: 2})
	if err != nil {
		t.Fatalf("trim: %v", err)
	}
	return res
}

// trimScene is tombScene with work recorded in the thread's worktree
// after the fork, pushed, pulled by b, and the thread tombstoned: the
// remote freezes history nothing kept refers to.
func trimScene(t *testing.T, a, b *machine) (*tombScene, int) {
	t.Helper()
	s := newTombScene(t, a, b)
	a.work(t, s.t, s.co, "three.txt", "three\n")
	a.work(t, s.t, s.co, "four.txt", "four\n")
	a.push(t)
	b.pull(t)
	s.tombstone(t)
	return s, len(freshViewAt(t, a).Tombstoned[s.wk].Logs[s.wk])
}

func localBatches(t *testing.T, m *machine, k string) int {
	t.Helper()
	db, err := m.e.readLocal()
	if err != nil {
		t.Fatal(err)
	}
	return len(db.logs[k])
}

// TestRemoteTrim: a tombstone's log is cut after the batch its fork
// starts from; gc reclaims the rest, every machine goes on, and a copy
// that holds all of what was frozen still becomes a tombstone here.
func TestRemoteTrim(t *testing.T) {
	onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
		ctx := context.Background()
		s, whole := trimScene(t, a, b)
		r := remoteOf(t, a)
		before := freshViewAt(t, a).Tombstoned[s.wk]
		fw, err := a.e.Worktree(s.fw)
		if err != nil {
			t.Fatal(err)
		}

		dry := a.trim(t, true)
		if len(dry.Trimmed) != 1 || dry.Trimmed[0].Key != s.wk || dry.Trimmed[0].Was != whole || dry.Trimmed[0].Batches >= whole || dry.Trimmed[0].Batches == 0 ||
			dry.Trimmed[0].Seq < fw.ForkOrigin.Seq || dry.Gen != 0 || dry.Tombstones != 1 {
			t.Fatalf("dry run: %+v (the fork's origin is %d)", dry, fw.ForkOrigin.Seq)
		}
		if v := freshViewAt(t, a); v.Format6 != 0 || len(v.Tombstoned[s.wk].Logs[s.wk]) != whole {
			t.Fatal("the dry run wrote")
		}
		res := a.trim(t, false)
		kept := res.Trimmed[0].Batches
		if res.Gen == 0 || kept != dry.Trimmed[0].Batches {
			t.Fatalf("trim: %+v", res)
		}
		g, _, err := readGen(ctx, r, res.Gen)
		if err != nil || g.Format != RemoteFormat6 || len(g.Trimmed) != 1 {
			t.Fatalf("the generation: %+v, %v", g, err)
		}
		v := freshViewAt(t, a)
		tb := v.Tombstoned[s.wk]
		if v.Format6 != res.Gen || len(tb.Logs[s.wk]) != kept || tb.Whole[s.wk] != wholeDigest(before.Logs[s.wk]) || tb.Start != before.Start {
			t.Fatalf("the state: format6 %d, %d batches, whole %v", v.Format6, len(tb.Logs[s.wk]), tb.Whole)
		}
		// Nothing more to trim, and nothing written for it.
		if again := a.trim(t, false); len(again.Trimmed) != 0 || again.Gen != 0 {
			t.Fatalf("again: %+v", again)
		}
		// gc removes the batches that were cut.
		a.remoteGC(t, RemoteGCOptions{})
		for _, key := range payloads(t, r) {
			for _, cut := range before.Logs[s.wk][kept:] {
				if strings.Contains(key, cut.ID) {
					t.Errorf("the cut batch %s is left", key)
				}
			}
		}
		checkRemote(t, a, true)

		// A new machine holds the short tombstone, and the fork replays.
		c := fresh()
		c.pull(t)
		if w, err := c.e.Worktree(s.w); err != nil || !w.Tombstone {
			t.Fatalf("the tombstone on a new machine: %+v, %v", w, err)
		}
		if n := localBatches(t, c, s.wk); n != kept {
			t.Fatalf("a new machine holds %d batches of the tombstone, want %d", n, kept)
		}
		if want, got := headOf(t, a.e, s.fw), headOf(t, c.e, s.fw); want.Seq != got.Seq || !manifestsEqual(want.Manifest, got.Manifest) {
			t.Fatalf("the fork's head there: seq %d, want %d", got.Seq, want.Seq)
		}
		if _, err := c.e.StateAt(s.w, fw.ForkOrigin.Seq); err != nil {
			t.Fatalf("the fork's origin doesn't replay there: %v", err)
		}

		// b holds everything the remote froze: its copy is left alone by
		// a pull, shown as longer, and still becomes a tombstone, whole.
		b.pull(t)
		if o := statusObject(t, b, s.wk); o.State != RemoteTombstonedRemote || !o.LocalMore || *o.Frozen != kept {
			t.Fatalf("status on the machine with the whole copy: %+v", o)
		}
		ap := b.applyDeletes(t, false)
		if got, want := frozenUnits(ap.Applied), []string{s.t + "~" + s.w}; !slices.Equal(got, want) {
			t.Fatalf("applied: %v, want %v (kept %+v)", got, want, ap.Kept)
		}
		gone(t, b, s.t)
		isLocalTombstone(t, b, s.w, a)
		if n := localBatches(t, b, s.wk); n != whole {
			t.Fatalf("the whole copy has %d batches after the apply, want %d", n, whole)
		}
		// Work goes on from every machine.
		if _, err := b.e.AppendMessage(ctx, s.f, MessageOptions{Role: RoleUser, Author: "bea", Text: "on"}); err != nil {
			t.Fatal(err)
		}
		b.push(t)
		a.pull(t)
		a.work(t, s.f, s.cof, "more.txt", "more\n")
		a.push(t)
		c.pull(t)
		b.pull(t)

		// A checkpoint after a trim carries it, in the newest format the
		// remote has seen (7: the scene's delete placed its thread).
		cres := a.compact(t, RemoteCompactOptions{})
		cg, _, err := readGen(ctx, r, cres.Checkpoint)
		if err != nil || cg.Format != RemoteFormat7 {
			t.Fatalf("the compaction generation: %+v, %v", cg, err)
		}
		nv := freshViewAt(t, b)
		if nt := nv.Tombstoned[s.wk]; nv.Format6 != res.Gen || nt == nil || nt.Whole[s.wk] != tb.Whole[s.wk] || len(nt.Logs[s.wk]) != kept {
			t.Fatalf("the checkpoint's state: format6 %d, %+v", nv.Format6, nt)
		}
		d := fresh()
		d.pull(t)
		if n := localBatches(t, d, s.wk); n != kept {
			t.Fatalf("from the checkpoint: %d batches, want %d", n, kept)
		}
		// The fork deleted: the tombstone goes, as any does.
		out := a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{s.f}})
		if !slices.Contains(deletedKeys(out.Objs), s.wk) {
			t.Fatalf("the tombstone stayed: %+v", out.Objs)
		}
		a.remoteGC(t, RemoteGCOptions{})
		checkRemote(t, a, true)
	})
}

// TestRemoteTrimWhole: a tombstone whose history is all referred to
// isn't cut, and no generation is written for it.
func TestRemoteTrimWhole(t *testing.T) {
	a, b, _ := twoMachines(t)
	s := newTombScene(t, a, b)
	s.tombstone(t)
	// The fork was made at the worktree's head: nothing to cut.
	if res := a.trim(t, false); len(res.Trimmed) != 0 || res.Gen != 0 || res.Tombstones != 1 {
		t.Fatalf("trim: %+v", res)
	}
	if v := freshViewAt(t, a); v.Format6 != 0 {
		t.Fatal("a trim that cut nothing wrote a generation")
	}
}

// TestRemoteTrimChain: a tombstone's kept batches refer into another
// tombstone, which keeps what they need and no more.
func TestRemoteTrimChain(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	w0, t0, co0 := a.start(t)
	a.work(t, t0, co0, "one.txt", "one\n")
	f1, err := a.e.ForkThread(ctx, t0, ForkOptions{Author: "ashley"})
	if err != nil {
		t.Fatal(err)
	}
	w1 := f1.Worktrees[0].Worktree
	co1 := mount(t, a.e, MountOptions{Worktree: w1, Dir: filepath.Join(t.TempDir(), "co1")}).Path
	a.work(t, f1.Thread.ID, co1, "mid.txt", "mid\n")
	f2, err := a.e.ForkThread(ctx, f1.Thread.ID, ForkOptions{Author: "ashley"})
	if err != nil {
		t.Fatal(err)
	}
	w2 := f2.Worktrees[0].Worktree
	// Work after each fork, which nothing refers to.
	a.work(t, t0, co0, "late0.txt", "late\n")
	a.work(t, t0, co0, "later0.txt", "later\n")
	a.work(t, f1.Thread.ID, co1, "late1.txt", "late\n")
	a.work(t, f1.Thread.ID, co1, "later1.txt", "later\n")
	a.push(t)
	del := a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{t0, f1.Thread.ID}, Tombstone: true})
	k0, k1 := worktreeKey(w0), worktreeKey(w1)
	if got := deletedKeys(del.Tombstoned); !slices.Equal(got, slices.Sorted(slices.Values([]string{k0, k1}))) {
		t.Fatalf("tombstoned: %v", got)
	}
	res := a.trim(t, false)
	cut := map[string]RemoteTrimmed{}
	for _, x := range res.Trimmed {
		cut[x.Key] = x
	}
	wt1, _ := a.e.Worktree(w1)
	wt2, _ := a.e.Worktree(w2)
	if len(cut) != 2 || cut[k0].Batches == 0 || cut[k1].Batches == 0 || cut[k0].Seq < wt1.ForkOrigin.Seq || cut[k1].Seq < wt2.ForkOrigin.Seq {
		t.Fatalf("trim: %+v", res.Trimmed)
	}
	a.remoteGC(t, RemoteGCOptions{})
	checkRemote(t, a, true)
	// The leaf replays on a new machine, through both tombstones.
	b.pull(t)
	if want, got := headOf(t, a.e, w2), headOf(t, b.e, w2); want.Seq != got.Seq || !manifestsEqual(want.Manifest, got.Manifest) {
		t.Fatalf("the leaf's head: seq %d, want %d", got.Seq, want.Seq)
	}
	st, err := b.e.StateAt(w1, wt2.ForkOrigin.Seq)
	if err != nil {
		t.Fatalf("the leaf's origin doesn't replay: %v", err)
	}
	if _, ok := st.Manifest["one.txt"]; !ok {
		t.Fatal("the origin's state lacks the first worktree's work")
	}
	if n := localBatches(t, b, k0); n != cut[k0].Batches {
		t.Fatalf("the first tombstone here: %d batches, want %d", n, cut[k0].Batches)
	}
}

// TestRemoteTrimInterrupted: a trim stopped after its generation is
// finished by reading the remote; one that loses its number plans again.
func TestRemoteTrimInterrupted(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	s, whole := trimScene(t, a, b)
	// b pushes as a is about to write: a plans again, and trims.
	done := false
	a.e.step = func(name string) error {
		if name == "remote-trim-plan" && !done {
			done = true
			if _, err := b.e.AppendMessage(ctx, s.f, MessageOptions{Role: RoleUser, Author: "bea", Text: "meanwhile"}); err != nil {
				t.Fatal(err)
			}
			b.pull(t)
			b.push(t)
		}
		if name == "remote-trim-gen" {
			return errors.New("stop")
		}
		return nil
	}
	_, err := a.e.RemoteTrim(ctx, "shared", RemoteTrimOptions{Jobs: 2})
	a.e.step = nil
	if err == nil || !done {
		t.Fatalf("the trim wasn't stopped: %v", err)
	}
	v := freshViewAt(t, a)
	kept := len(v.Tombstoned[s.wk].Logs[s.wk])
	if v.Format6 == 0 || kept >= whole {
		t.Fatalf("the generation wasn't written: format6 %d, %d of %d batches", v.Format6, kept, whole)
	}
	// The machine that stopped reads it, and goes on.
	if res := a.trim(t, false); len(res.Trimmed) != 0 || res.Read != v.Gen {
		t.Fatalf("after: %+v", res)
	}
	a.pull(t)
	a.work(t, s.f, s.cof, "on.txt", "on\n")
	a.push(t)
	b.pull(t)
	checkRemote(t, a, false)
}

// TestRemoteTrimRefusals: a restricted remote, and a state whose kept
// history refers past a tombstone's end.
func TestRemoteTrimRefusals(t *testing.T) {
	a, b, dir := twoMachines(t)
	ctx := context.Background()
	s, _ := trimScene(t, a, b)
	if _, err := a.e.RemoteAdd(ctx, "only", dir, a.project(t, s.fw)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.e.RemoteTrim(ctx, "only", RemoteTrimOptions{Jobs: 2}); !errors.Is(err, ErrRemoteRestricted) {
		t.Fatalf("trim on a restricted remote: %v", err)
	}
	// A hand-made trim that cuts before the fork's origin: the next
	// trim refuses instead of publishing on top of it.
	r := remoteOf(t, a)
	v := freshViewAt(t, a)
	bs := v.Tombstoned[s.wk].Logs[s.wk]
	g := &generation{Format: RemoteFormat6, Gen: v.Gen + 1, Prev: v.Digest, Time: a.e.now(), Trimmed: map[string]genTrim{
		s.wk: {Logs: map[string]trimPos{s.wk: {Was: logPos{Batches: len(bs), SHA: bs[len(bs)-1].SHA}}}},
	}}
	data, _ := json.Marshal(g)
	if created, err := createGen(ctx, r, g.Gen, data); err != nil || !created {
		t.Fatalf("writing the generation: %v, %v", created, err)
	}
	if _, err := a.e.RemoteTrim(ctx, "shared", RemoteTrimOptions{DryRun: true, Jobs: 2}); !errors.Is(err, ErrTrimMissing) {
		t.Fatalf("trim over missing history: %v", err)
	}
}

// TestTrimGenerationRules: what the state accepts of a format-6
// generation.
func TestTrimGenerationRules(t *testing.T) {
	a, b, _ := twoMachines(t)
	s, whole := trimScene(t, a, b)
	base := freshViewAt(t, a)
	bs := base.Tombstoned[s.wk].Logs[s.wk]
	was := logPos{Batches: whole, SHA: bs[whole-1].SHA}
	good := trimPos{Was: was, Batches: 1, SHA: bs[0].SHA}
	gen := func(edit func(g *generation)) error {
		v := base.clone()
		g := &generation{Format: RemoteFormat6, Gen: v.Gen + 1, Prev: v.Digest, Time: a.e.now(), Trimmed: map[string]genTrim{s.wk: {Logs: map[string]trimPos{s.wk: good}}}}
		edit(g)
		return v.apply(g, strings.Repeat("a", 64))
	}
	if err := gen(func(*generation) {}); err != nil {
		t.Fatalf("a sound trim: %v", err)
	}
	// A tombstone nothing refers into keeps no log, and can't be
	// trimmed again.
	v0 := base.clone()
	g0 := &generation{Format: RemoteFormat6, Gen: v0.Gen + 1, Prev: v0.Digest, Time: a.e.now(), Trimmed: map[string]genTrim{s.wk: {Logs: map[string]trimPos{s.wk: {Was: was}}}}}
	if err := v0.apply(g0, strings.Repeat("a", 64)); err != nil || len(v0.Tombstoned[s.wk].Logs[s.wk]) != 0 || v0.Tombstoned[s.wk].Logs[s.wk] == nil {
		t.Fatalf("a cut to nothing: %v, %v", err, v0.Tombstoned[s.wk].Logs)
	}
	g0.Gen, g0.Prev = v0.Gen+1, v0.Digest
	if err := v0.apply(g0, strings.Repeat("b", 64)); !errors.Is(err, ErrRemoteChanged) {
		t.Fatalf("a second cut of an empty log: %v", err)
	}
	// A checkpoint can't hold a null tombstone, nor a trimmed one
	// without the format's mark.
	for name, bad := range map[string]*remoteView{
		"a null tombstone":   {Format4: 1, Tombstoned: map[string]*viewTombstone{s.wk: nil}},
		"trimmed, no format": {Format4: 1, Tombstoned: map[string]*viewTombstone{s.wk: v0.Tombstoned[s.wk]}},
	} {
		if bad.trimSound() {
			t.Errorf("%s passes", name)
		}
	}
	if !v0.trimSound() || !base.trimSound() {
		t.Error("a sound state doesn't pass")
	}
	if data, err := ckptBytes(func() *remoteView { c := v0.clone(); c.Fence = 1; return c }(), make([]string, v0.Gen-1)); err != nil || !strings.Contains(string(data), `"whole":{`) || !strings.Contains(string(data), `"format6":`) {
		t.Fatalf("the checkpoint of a trimmed state: %v", err)
	}
	// The view a trim was applied to shares nothing with its source.
	if len(base.Tombstoned[s.wk].Logs[s.wk]) != whole || base.Tombstoned[s.wk].Whole != nil {
		t.Fatal("applying a trim changed the state it was cloned from")
	}
	set := func(p trimPos) func(*generation) {
		return func(g *generation) { g.Trimmed[s.wk] = genTrim{Logs: map[string]trimPos{s.wk: p}} }
	}
	for name, edit := range map[string]func(*generation){
		"nothing trimmed":       func(g *generation) { g.Trimmed = nil },
		"no log":                func(g *generation) { g.Trimmed[s.wk] = genTrim{} },
		"a live worktree":       func(g *generation) { g.Trimmed[s.fwk] = g.Trimmed[s.wk] },
		"another object's log":  func(g *generation) { g.Trimmed[s.wk].Logs[s.fwk] = good },
		"another position":      set(trimPos{Was: logPos{Batches: whole - 1, SHA: bs[whole-2].SHA}, Batches: 1, SHA: bs[0].SHA}),
		"another digest":        set(trimPos{Was: logPos{Batches: whole, SHA: bs[0].SHA}, Batches: 1, SHA: bs[0].SHA}),
		"not a cut":             set(trimPos{Was: was, Batches: whole, SHA: bs[whole-1].SHA}),
		"longer":                set(trimPos{Was: was, Batches: whole + 1, SHA: bs[whole-1].SHA}),
		"a batch it lacks":      set(trimPos{Was: was, Batches: 1, SHA: bs[1].SHA}),
		"an empty cut's digest": set(trimPos{Was: was, Batches: 0, SHA: bs[0].SHA}),
		"with a delete":         func(g *generation) { g.Deleted = map[string]deletedObject{s.fk: {}} },
		"with a document":       func(g *generation) { g.Docs = map[string]doc{s.fk: {}} },
		"of format 4":           func(g *generation) { g.Format = RemoteFormat4 },
	} {
		if err := gen(edit); !errors.Is(err, ErrRemoteChanged) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestRemoteTrimMovedOn: a batch the trim reads is cut and collected
// by another machine's trim meanwhile: the remote is read again, and
// nothing is left to trim.
func TestRemoteTrimMovedOn(t *testing.T) {
	a, b, dir := twoMachines(t)
	ctx := context.Background()
	s, whole := trimScene(t, a, b)
	before := freshViewAt(t, a).Tombstoned[s.wk]
	last := batchKey(s.wk, before.Logs[s.wk][whole-1].ID)
	// c holds nothing, so it reads every batch from the remote.
	c := newMachineLike(t, a, dir, nil)
	hooked := &getHook{Remote: remoteOf(t, c), key: last, hook: func() {
		if res, err := a.e.RemoteTrim(ctx, "shared", RemoteTrimOptions{}); err != nil || len(res.Trimmed) != 1 {
			t.Errorf("the other trim: %+v, %v", res, err)
		}
		if _, err := a.e.RemoteGC(ctx, "shared", RemoteGCOptions{}); err != nil {
			t.Errorf("the other gc: %v", err)
		}
	}}
	c.e.remoteOpener = func(*RemoteConfig) (remote.Remote, error) { return hooked, nil }
	res, err := c.e.RemoteTrim(ctx, "shared", RemoteTrimOptions{Jobs: 2})
	if hooked.hook != nil {
		t.Fatal("the trim never read the last batch")
	}
	if err != nil || len(res.Trimmed) != 0 || res.Gen != 0 {
		t.Fatalf("a trim across another: %+v, %v", res, err)
	}
	if _, err := remote.ReadAll(ctx, remoteOf(t, a), last); !errors.Is(err, remote.ErrNotFound) {
		t.Fatalf("the cut batch is still there: %v", err)
	}
	checkRemote(t, a, true)
}
