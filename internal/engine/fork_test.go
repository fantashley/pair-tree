package engine

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
)

func sameManifest(a, b Manifest) bool {
	return maps.EqualFunc(a, b, func(x, y Entry) bool { return x.Equal(&y) })
}

func fork(t *testing.T, e *Engine, thread string, opts ForkOptions) *Forked {
	t.Helper()
	res, err := e.ForkThread(context.Background(), thread, opts)
	if err != nil {
		t.Fatalf("fork %s: %v", thread, err)
	}
	return res
}

func merge(t *testing.T, e *Engine, src, dest string) *WorktreeMerge {
	t.Helper()
	res, err := e.MergeWorktrees(context.Background(), src, dest, MergeOptions{Author: "Ann"})
	if err != nil {
		t.Fatalf("merge %s into %s: %v", src, dest, err)
	}
	return res
}

// threadWith makes a thread owning a new worktree of repo, mounted.
func threadWith(t *testing.T, e *Engine, repo string) (thread, wt, dir string) {
	t.Helper()
	w := create(t, e, CreateOptions{Repo: repo}).Worktree
	dir = mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(tempDir(t), "co")}).Path
	res, err := e.CreateThread(context.Background(), ThreadOptions{Title: "work", Worktree: w.ID})
	if err != nil {
		t.Fatal(err)
	}
	return res.Thread.ID, w.ID, dir
}

// forkedWorktree returns the fork's only worktree, mounted.
func forkedWorktree(t *testing.T, e *Engine, f *Forked) (wt, dir string) {
	t.Helper()
	if len(f.Worktrees) != 1 {
		t.Fatalf("forked worktrees: %+v", f.Worktrees)
	}
	wt = f.Worktrees[0].Worktree
	return wt, mount(t, e, MountOptions{Worktree: wt, Dir: filepath.Join(tempDir(t), "fork")}).Path
}

func TestForkAtEarlierEvent(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	thread, wt, dir := threadWith(t, e, r.Dir) // #1 attach
	write(t, dir, "build/out", "built\n", 0o644)
	if _, err := e.Include(ctx, dir, []string{"build"}, true); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "mod.txt", "at the fork\n", 0o644)
	at := appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: "fork here", Sync: true}) // #2
	appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Author: "claude-code", Text: "reply"})              // #3
	write(t, dir, "mod.txt", "after the fork\n", 0o644)
	appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: "later", Sync: true}) // #4

	f := fork(t, e, thread, ForkOptions{At: &at.Event.Seq})
	if f.Thread.Parent == nil || *f.Thread.Parent != (ThreadParent{Thread: thread, Event: at.Event.Seq}) || f.Thread.Title != "work (fork)" {
		t.Errorf("fork thread %+v", f.Thread)
	}
	if f.Events != 2 {
		t.Errorf("copied %d events", f.Events)
	}
	fw := f.Worktrees[0].Worktree
	nw, err := e.Worktree(fw)
	if err != nil {
		t.Fatal(err)
	}
	parent, _ := e.Worktree(wt)
	origin := StateRef{Worktree: wt, Seq: at.Event.Heads[wt]}
	if nw.Owner != f.Thread.ID || *nw.ForkOrigin != origin || nw.BaseCommit != parent.BaseCommit ||
		!slices.Equal(nw.Included, []string{"build"}) || nw.Project != parent.Project || len(nw.Checkouts) != 0 {
		t.Errorf("forked worktree %+v", nw)
	}
	// start.json is the parent's state at the event, in full.
	want, err := e.StateAt(wt, origin.Seq)
	if err != nil {
		t.Fatal(err)
	}
	if !sameManifest(readStart(t, e, fw), want.Manifest) || !sameManifest(headOf(t, e, fw).Manifest, want.Manifest) {
		t.Error("the fork doesn't start at the parent's state at the event")
	}
	wantFile(t, e, headOf(t, e, fw).Manifest, "mod.txt", ModeFile, "at the fork\n")
	// The conversation up to the event, its worktree replaced by the fork's at its start.
	evs := events(t, e, f.Thread.ID)
	if len(evs) != 2 || evs[0].Kind != EventAttach || evs[0].Worktree != fw || *evs[0].Head != 0 ||
		evs[1].Text != "fork here" || !reflect.DeepEqual(evs[1].Heads, Heads{fw: 0}) {
		t.Errorf("fork events %+v", evs)
	}
	// The parent is untouched.
	if n := len(events(t, e, thread)); n != 4 {
		t.Errorf("parent has %d events", n)
	}
	wantFile(t, e, headOf(t, e, wt).Manifest, "mod.txt", ModeFile, "after the fork\n")

	// The fork evolves on its own: mount it, edit, and revert it to its
	// last copied event, which restores its start.
	fdir := mount(t, e, MountOptions{Worktree: fw, Dir: filepath.Join(tempDir(t), "fork")}).Path
	write(t, fdir, "mod.txt", "in the fork\n", 0o644)
	appendMsg(t, e, f.Thread.ID, MessageOptions{Role: RoleUser, Author: "Ann", Text: "fork work", Sync: true})
	two := int64(2)
	if _, err := e.Revert(ctx, f.Thread.ID, RevertOptions{To: &two, Author: "Ann"}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, fdir, "mod.txt"); got != "at the fork\n" {
		t.Errorf("reverted fork: %q", got)
	}
	if read(t, dir, "mod.txt") != "after the fork\n" {
		t.Error("reverting the fork touched the parent")
	}

	// Bad events.
	for _, bad := range []int64{-1, 5} {
		if _, err := e.ForkThread(ctx, thread, ForkOptions{At: &bad}); err == nil {
			t.Errorf("fork at #%d succeeded", bad)
		}
	}
}

func TestForkOfFork(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	thread, wt, dir := threadWith(t, e, r.Dir)
	// Not synced: forking now syncs first.
	write(t, dir, "mod.txt", "parent\n", 0o644)
	f1 := fork(t, e, thread, ForkOptions{Name: "first"})
	if len(f1.Synced) != 1 || f1.Thread.Title != "first" {
		t.Errorf("fork synced %d, title %q", len(f1.Synced), f1.Thread.Title)
	}
	w1, d1 := forkedWorktree(t, e, f1)
	if read(t, d1, "mod.txt") != "parent\n" {
		t.Error("the fork lacks the unsynced edit")
	}
	write(t, d1, "f1.txt", "from the first fork\n", 0o644)
	f2 := fork(t, e, f1.Thread.ID, ForkOptions{})
	w2, d2 := forkedWorktree(t, e, f2)
	n2, _ := e.Worktree(w2)
	if *n2.ForkOrigin != (StateRef{Worktree: w1, Seq: headOf(t, e, w1).Seq}) || f2.Thread.Parent.Thread != f1.Thread.ID {
		t.Errorf("fork of fork: origin %+v, parent %+v", n2.ForkOrigin, f2.Thread.Parent)
	}
	if read(t, d2, "f1.txt") != "from the first fork\n" || read(t, d2, "mod.txt") != "parent\n" {
		t.Error("the second fork lacks the first's files")
	}
	// The second fork's work merges straight back into the first
	// parent: the base is found through both fork origins.
	write(t, d2, "f2.txt", "from the second fork\n", 0o644)
	write(t, dir, "keep.txt", "parent's change\n", 0o644)
	res := merge(t, e, w2, wt)
	if res.Base.Kind != MergeBaseState || res.Base.State.Worktree != wt {
		t.Errorf("base %+v", res.Base)
	}
	if len(res.Conflicts) != 0 {
		t.Errorf("conflicts %+v", res.Conflicts)
	}
	for p, want := range map[string]string{"f1.txt": "from the first fork\n", "f2.txt": "from the second fork\n", "keep.txt": "parent's change\n", "mod.txt": "parent\n"} {
		if got := read(t, dir, p); got != want {
			t.Errorf("%s: %q", p, got)
		}
	}
	wantSynced(t, e, wt, dir)
}

// TestForkDropsDetachedWorktrees forks a thread that had detached a
// worktree: the copies name it as history only, so neither a revert of
// the fork nor a fork of it at an earlier event claims it.
func TestForkDropsDetachedWorktrees(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	thread, wt, dir := threadWith(t, e, r.Dir)                                          // #1 attach wt
	appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: "one"}) // #2
	w2 := create(t, e, CreateOptions{Repo: r.Dir}).Worktree.ID
	if _, _, err := e.Attach(ctx, w2, thread); err != nil { // #3
		t.Fatal(err)
	}
	appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: "two"}) // #4
	if _, _, err := e.Detach(ctx, wt, thread); err != nil {                             // #5
		t.Fatal(err)
	}
	f := fork(t, e, thread, ForkOptions{})
	if len(f.Worktrees) != 1 || f.Worktrees[0].From.Worktree != w2 {
		t.Fatalf("forked %+v", f.Worktrees)
	}
	fw := f.Worktrees[0].Worktree
	evs := events(t, e, f.Thread.ID)
	if len(evs) != 5 || evs[0].Worktree != wt || evs[0].Head != nil || len(evs[1].Heads) != 0 ||
		evs[2].Worktree != fw || evs[2].Head == nil || !reflect.DeepEqual(evs[3].Heads, Heads{fw: 0}) ||
		evs[4].Worktree != wt || evs[4].Head != nil {
		t.Errorf("fork events %+v", evs)
	}
	for seq, want := range map[int64]Heads{1: {}, 2: {}, 4: {fw: 0}, 5: {fw: 0}} {
		if got := OwnedAt(evs, seq); !reflect.DeepEqual(got, want) {
			t.Errorf("owned at #%d: %v, want %v", seq, got, want)
		}
	}
	two := int64(2)
	if g := fork(t, e, f.Thread.ID, ForkOptions{At: &two}); len(g.Worktrees) != 0 {
		t.Errorf("a fork of the fork at #2 forked %+v", g.Worktrees)
	}
	write(t, dir, "mod.txt", "still the parent's\n", 0o644)
	if _, err := e.Revert(ctx, f.Thread.ID, RevertOptions{To: &two, Author: "Ann"}); err != nil {
		t.Fatal(err)
	}
	if w, _ := e.Worktree(wt); w.Owner != "" {
		t.Errorf("the detached worktree's owner is %q", w.Owner)
	}
	if read(t, dir, "mod.txt") != "still the parent's\n" {
		t.Error("the fork's revert touched the detached worktree")
	}
}

func TestForkRefusals(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	thread, _, _ := threadWith(t, e, r.Dir)
	startReverting(t, e, thread)
	if _, err := e.ForkThread(context.Background(), thread, ForkOptions{}); !errors.Is(err, ErrReverting) {
		t.Errorf("fork while reverting: %v", err)
	}
}

func TestForkCopiesConflicts(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	thread, wt, dir := threadWith(t, e, r.Dir)
	other := mount(t, e, MountOptions{Worktree: wt, Dir: filepath.Join(tempDir(t), "other")}).Path
	write(t, dir, "mod.txt", "this\n", 0o644)
	doSync(t, e, dir, SyncOptions{Author: "Ann"})
	write(t, other, "mod.txt", "that\n", 0o644)
	doSync(t, e, other, SyncOptions{Author: "Ann"})
	if c := conflictPaths(headOf(t, e, wt).Manifest); !slices.Equal(c, []string{"mod.txt"}) {
		t.Fatalf("conflicts %v", c)
	}
	f := fork(t, e, thread, ForkOptions{})
	fw := f.Worktrees[0].Worktree
	if !sameManifest(readStart(t, e, fw), headOf(t, e, wt).Manifest) {
		t.Error("the fork's start isn't the conflicted state")
	}
	_, fdir := forkedWorktree(t, e, f)
	if !HasConflictMarkers([]byte(read(t, fdir, "mod.txt"))) {
		t.Error("the fork's checkout doesn't show the conflict")
	}
}

// mergeScene is a thread's worktree and a fork of it, both mounted.
type mergeScene struct {
	e                *Engine
	thread, fork     string
	main, side       string // worktrees
	mainDir, sideDir string
}

func newMergeScene(t *testing.T, files map[string]string) *mergeScene {
	t.Helper()
	e := newEngine(t)
	r := gittest.Init(t)
	for p, data := range files {
		r.Write(p, data, 0o644)
	}
	r.Commit("first")
	sc := &mergeScene{e: e}
	sc.thread, sc.main, sc.mainDir = threadWith(t, e, r.Dir)
	f := fork(t, e, sc.thread, ForkOptions{})
	sc.fork = f.Thread.ID
	sc.side, sc.sideDir = forkedWorktree(t, e, f)
	return sc
}

func TestMergeBack(t *testing.T) {
	sc := newMergeScene(t, map[string]string{"a.txt": "1\n2\n3\n4\n5\n6\n7\n", "b.txt": "b\n", "c.txt": "c\n"})
	e := sc.e
	forkSeq := headOf(t, e, sc.main).Seq
	write(t, sc.sideDir, "a.txt", "1\n2\n3\n4\n5\n6\nseven\n", 0o644)
	write(t, sc.sideDir, "new.txt", "new\n", 0o755)
	remove(t, sc.sideDir, "c.txt")
	doSync(t, e, sc.sideDir, SyncOptions{Agent: "claude-code"})
	write(t, sc.mainDir, "a.txt", "one\n2\n3\n4\n5\n6\n7\n", 0o644)
	doSync(t, e, sc.mainDir, SyncOptions{Author: "Ann"})

	res := merge(t, e, sc.side, sc.main)
	if res.Base.Kind != MergeBaseState || *res.Base.State != (StateRef{Worktree: sc.main, Seq: forkSeq}) {
		t.Errorf("base %+v", res.Base)
	}
	if len(res.Conflicts) != 0 || res.UpToDate || len(res.Failed) != 0 {
		t.Fatalf("merge %+v", res)
	}
	head := headOf(t, e, sc.main)
	wantFile(t, e, head.Manifest, "a.txt", ModeFile, "one\n2\n3\n4\n5\n6\nseven\n")
	wantFile(t, e, head.Manifest, "new.txt", ModeExecutable, "new\n")
	wantAbsent(t, head.Manifest, "c.txt")
	wantSynced(t, e, sc.main, sc.mainDir)
	// One batch: the merge edits with src, then the merge record.
	last := batchEdits(t, e, sc.main, res.Batch)
	if len(last) != 3 {
		t.Fatalf("merge batch %+v", last)
	}
	for _, ed := range last {
		if ed.Origin != OriginMerge || ed.Src == nil || *ed.Src != res.Src || ed.Thread != sc.thread ||
			ed.Author != (Author{Kind: AuthorHuman, Name: "Ann"}) {
			t.Errorf("merge edit %+v", ed)
		}
	}
	recs := mergeRecords(t, e, sc.main)
	if len(recs) != 1 || recs[0].Src != res.Src || recs[0].Seq != res.Record || recs[0].Seq != head.Seq ||
		recs[0].Base == nil || recs[0].Base.Kind != MergeBaseState {
		t.Errorf("merge records %+v (head %d)", recs, head.Seq)
	}
	// Merging again changes nothing.
	again := merge(t, e, sc.side, sc.main)
	if !again.UpToDate || headOf(t, e, sc.main).Seq != head.Seq {
		t.Errorf("merging again %+v", again)
	}
	// Merging back the other way fast-forwards the fork.
	back := merge(t, e, sc.main, sc.side)
	if len(back.Conflicts) != 0 || !sameManifest(headOf(t, e, sc.side).Manifest, head.Manifest) {
		t.Errorf("merging back %+v", back)
	}
	wantSynced(t, e, sc.side, sc.sideDir)
}

// batchEdits returns the edits of a batch, without its other records.
func batchEdits(t *testing.T, e *Engine, wt, batch string) []Edit {
	t.Helper()
	var out []Edit
	for _, ed := range allEdits(t, e, wt) {
		if ed.Batch == batch && ed.Path != "" {
			out = append(out, ed)
		}
	}
	if len(out) == 0 {
		t.Fatalf("no edits in batch %s", batch)
	}
	return out
}

// mergeRecords returns the merge records of a worktree's log.
func mergeRecords(t *testing.T, e *Engine, wt string) []MergeRecord {
	t.Helper()
	d := e.newDAG()
	n, err := d.node(wt)
	if err != nil {
		t.Fatal(err)
	}
	return n.merges
}

func TestMergeConflicts(t *testing.T) {
	bin := func(s string) string { return "\x00" + s }
	sc := newMergeScene(t, map[string]string{"a.txt": "1\n2\n3\n", "bin": bin("base")})
	e := sc.e
	write(t, sc.sideDir, "a.txt", "1\nside\n3\n", 0o644)
	write(t, sc.sideDir, "bin", bin("side"), 0o644)
	doSync(t, e, sc.sideDir, SyncOptions{Author: "Ann"})
	write(t, sc.mainDir, "a.txt", "1\nmain\n3\n", 0o644)
	write(t, sc.mainDir, "bin", bin("main"), 0o644)
	doSync(t, e, sc.mainDir, SyncOptions{Author: "Ann"})

	res := merge(t, e, sc.side, sc.main)
	got := map[string]string{}
	for _, c := range res.Conflicts {
		got[c.Path] = c.Kind
	}
	if !reflect.DeepEqual(got, map[string]string{"a.txt": ConflictText, "bin": ConflictBinary}) {
		t.Fatalf("conflicts %+v", res.Conflicts)
	}
	// The record is written even so, after the conflict edits.
	last := batchEdits(t, e, sc.main, res.Batch)
	if len(last) != 2 {
		t.Errorf("batch %+v", last)
	}
	for _, ed := range last {
		if ed.Origin != OriginConflict || ed.After.Type != TypeConflict {
			t.Errorf("edit %+v", ed)
		}
	}
	if recs := mergeRecords(t, e, sc.main); len(recs) != 1 || recs[0].Src != res.Src {
		t.Errorf("records %+v", recs)
	}
	text := read(t, sc.mainDir, "a.txt")
	if !strings.Contains(text, "<<<<<<< "+sc.main) || !strings.Contains(text, ">>>>>>> "+sc.side) {
		t.Errorf("conflict file %q", text)
	}
	if read(t, sc.mainDir, "bin") != bin("main") || read(t, sc.mainDir, TheirsPath("bin")) != bin("side") {
		t.Error("binary conflict's sides")
	}
	// Merging the same source again has nothing to do; a new merge
	// over the open conflicts refuses, either way.
	if again := merge(t, e, sc.side, sc.main); !again.UpToDate {
		t.Errorf("again %+v", again)
	}
	// The preview agrees: nothing to merge, despite the conflicts.
	if d, err := e.DiffWorktree(context.Background(), sc.main, DiffOptions{Merge: sc.side}); err != nil || !d.Merge.UpToDate || len(d.Files) != 0 || len(d.Conflicts) != 2 {
		t.Errorf("preview of a merged source: %+v %v", d, err)
	}
	write(t, sc.sideDir, "more.txt", "more\n", 0o644)
	doSync(t, e, sc.sideDir, SyncOptions{Author: "Ann"})
	if _, err := e.MergeWorktrees(context.Background(), sc.side, sc.main, MergeOptions{}); !errors.Is(err, ErrMergeConflicted) {
		t.Errorf("merge into a conflicted worktree: %v", err)
	}
	if _, err := e.MergeWorktrees(context.Background(), sc.main, sc.side, MergeOptions{}); !errors.Is(err, ErrMergeConflicted) {
		t.Errorf("merge from a conflicted worktree: %v", err)
	}
	if _, err := e.DiffWorktree(context.Background(), sc.side, DiffOptions{Merge: sc.main}); !errors.Is(err, ErrMergeConflicted) {
		t.Errorf("preview from a conflicted worktree: %v", err)
	}
}

func TestMergeRefusesReservedDest(t *testing.T) {
	sc := newMergeScene(t, map[string]string{"a.txt": "a\n"})
	e := sc.e
	w, _ := e.Worktree(sc.main)
	w.ReservedBy = "op_0000000000aa"
	writeWorktree(t, e, w)
	if _, err := e.MergeWorktrees(context.Background(), sc.side, sc.main, MergeOptions{}); !errors.Is(err, ErrReserved) {
		t.Errorf("merge into a reserved worktree: %v", err)
	}
	if _, err := e.MergeWorktrees(context.Background(), sc.main, sc.main, MergeOptions{}); err == nil {
		t.Error("merge into itself")
	}
}

func TestMergeRepeatedUsesPreviousMerge(t *testing.T) {
	sc := newMergeScene(t, map[string]string{"a.txt": "1\nx\n3\n4\n5\n6\n7\n"})
	e := sc.e
	write(t, sc.sideDir, "a.txt", "1\ny\n3\n4\n5\n6\n7\n", 0o644)
	doSync(t, e, sc.sideDir, SyncOptions{Author: "Ann"})
	first := merge(t, e, sc.side, sc.main)
	// Both go on: the main changes another line; the side changes its
	// line again. Against the fork point, line 2 would conflict (x→y in
	// main, x→z in the side); against the first merge it doesn't.
	write(t, sc.mainDir, "a.txt", "1\ny\n3\n4\n5\n6\nseven\n", 0o644)
	doSync(t, e, sc.mainDir, SyncOptions{Author: "Ann"})
	write(t, sc.sideDir, "a.txt", "1\nz\n3\n4\n5\n6\n7\n", 0o644)
	doSync(t, e, sc.sideDir, SyncOptions{Author: "Ann"})
	second := merge(t, e, sc.side, sc.main)
	if second.Base.Kind != MergeBaseState || *second.Base.State != first.Src {
		t.Errorf("second base %+v, want %+v", second.Base, first.Src)
	}
	if len(second.Conflicts) != 0 {
		t.Fatalf("conflicts %+v", second.Conflicts)
	}
	if got := read(t, sc.mainDir, "a.txt"); got != "1\nz\n3\n4\n5\n6\nseven\n" {
		t.Errorf("a.txt %q", got)
	}
}

func TestMergeCrissCross(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\n12\n", 0o644)
	r.Commit("first")
	root, _, _ := threadWith(t, e, r.Dir)
	fa := fork(t, e, root, ForkOptions{Name: "a"})
	a, da := forkedWorktree(t, e, fa)
	fb := fork(t, e, root, ForkOptions{Name: "b"})
	b, db := forkedWorktree(t, e, fb)
	write(t, da, "f.txt", "one\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\n12\n", 0o644)
	doSync(t, e, da, SyncOptions{Author: "Ann"})
	write(t, db, "f.txt", "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\ntwelve\n", 0o644)
	doSync(t, e, db, SyncOptions{Author: "Ann"}) // b1, newer than a1
	a1 := StateRef{Worktree: a, Seq: headOf(t, e, a).Seq}
	b1 := StateRef{Worktree: b, Seq: headOf(t, e, b).Seq}
	// Snapshots of a1 and b1, by forking, then merged across.
	c, _ := forkedWorktree(t, e, fork(t, e, fa.Thread.ID, ForkOptions{}))
	d, _ := forkedWorktree(t, e, fork(t, e, fb.Thread.ID, ForkOptions{}))
	merge(t, e, d, a) // a2 = a1 + b1
	merge(t, e, c, b) // b2 = b1 + a1
	// Both a1 and b1 are common ancestors of a2 and b2, neither of the
	// other: the newer, b1, is the base.
	ca, ok, err := e.newDAG().commonAncestor(StateRef{Worktree: a, Seq: headOf(t, e, a).Seq}, StateRef{Worktree: b, Seq: headOf(t, e, b).Seq})
	if err != nil || !ok || ca != b1 {
		t.Errorf("common ancestor %+v %v %v, want %+v (not %+v)", ca, ok, err, b1, a1)
	}
	write(t, db, "f.txt", "1\n2\n3\n4\n5\n6\nseven\n8\n9\n10\n11\ntwelve\n", 0o644)
	res := merge(t, e, b, a)
	if *res.Base.State != b1 || len(res.Conflicts) != 0 {
		t.Errorf("merge %+v base %+v", res, res.Base)
	}
	if got := read(t, da, "f.txt"); got != "one\n2\n3\n4\n5\n6\nseven\n8\n9\n10\n11\ntwelve\n" {
		t.Errorf("f.txt %q", got)
	}
}

func TestMergeUnrelatedSameProject(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Write("b.txt", "b\n", 0o644)
	base := r.Commit("base")
	r.Git("checkout", "-q", "-b", "side")
	r.Write("b.txt", "b on side\n", 0o644)
	side := r.Commit("side")
	r.Git("checkout", "-q", "main")
	r.Write("a.txt", "a on main\n", 0o644)
	r.Commit("main")
	wm := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	ws := create(t, e, CreateOptions{Repo: r.Dir, Rev: side}).Worktree
	res := merge(t, e, ws.ID, wm.ID)
	if res.Base.Kind != MergeBaseCommit || res.Base.Commit != base || len(res.Conflicts) != 0 {
		t.Fatalf("merge %+v base %+v", res, res.Base)
	}
	head := headOf(t, e, wm.ID).Manifest
	wantFile(t, e, head, "a.txt", ModeFile, "a on main\n")
	wantFile(t, e, head, "b.txt", ModeFile, "b on side\n")
	// Now they are related: the next merge's base is that merge's source.
	again := merge(t, e, ws.ID, wm.ID)
	if !again.UpToDate {
		t.Errorf("again %+v", again)
	}
}

// TestMergeShallowRepository merges worktrees recorded from a shallow
// clone, whose history stops before their base commits' merge base: it
// warns and uses the empty base, until a repository with full history
// is known, which finds the real one.
func TestMergeShallowRepository(t *testing.T) {
	e := newEngine(t)
	up := gittest.Init(t)
	up.Write("a.txt", "a\n", 0o644)
	up.Write("b.txt", "b\n", 0o644)
	up.Commit("first")
	up.Write("c.txt", "c\n", 0o644)
	base := up.Commit("base")
	up.Git("checkout", "-q", "-b", "side")
	up.Write("b.txt", "b on side\n", 0o644)
	side := up.Commit("side")
	up.Git("checkout", "-q", "main")
	up.Write("a.txt", "a on main\n", 0o644)
	main := up.Commit("main")
	root := tempDir(t)
	shallow, full := filepath.Join(root, "shallow"), filepath.Join(root, "full")
	for _, args := range [][]string{
		{"clone", "-q", "--depth", "1", "--no-single-branch", "file://" + up.Dir, shallow},
		{"-C", shallow, "remote", "set-url", "origin", up.Dir},
		{"clone", "-q", up.Dir, full},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	wm := create(t, e, CreateOptions{Repo: shallow, Rev: main}).Worktree
	ws := create(t, e, CreateOptions{Repo: shallow, Rev: side}).Worktree
	if wm.Project != ws.Project {
		t.Fatal("two projects")
	}
	res := merge(t, e, ws.ID, wm.ID)
	if res.Base.Kind != MergeBaseEmpty || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "shallow") {
		t.Errorf("shallow merge: base %+v, warnings %q", res.Base, res.Warnings)
	}
	// Fresh worktrees from the shallow clone: once the full clone is
	// the project's root (set by hand: the shallow clone, still a
	// working copy of the project, keeps the root otherwise), their
	// merge finds the real base there, though the shallow clone comes
	// first.
	wm2 := create(t, e, CreateOptions{Repo: shallow, Rev: main}).Worktree
	ws2 := create(t, e, CreateOptions{Repo: shallow, Rev: side}).Worktree
	if create(t, e, CreateOptions{Repo: full}).Worktree.Project != wm.Project {
		t.Fatal("the full clone is another project")
	}
	if p, err := e.Project(wm.Project); err != nil || p.Root != shallow {
		t.Fatalf("project root %+v (%v)", p, err)
	}
	if set, err := e.SetProjectRoot(context.Background(), full); err != nil || set.Root != full || set.Previous != shallow {
		t.Fatalf("set the root: %+v (%v)", set, err)
	}
	res = merge(t, e, ws2.ID, wm2.ID)
	if res.Base.Kind != MergeBaseCommit || res.Base.Commit != base || len(res.Warnings) != 0 || len(res.Conflicts) != 0 {
		t.Errorf("merge with full history: base %+v, warnings %q, conflicts %+v", res.Base, res.Warnings, res.Conflicts)
	}
	head := headOf(t, e, wm2.ID).Manifest
	wantFile(t, e, head, "a.txt", ModeFile, "a on main\n")
	wantFile(t, e, head, "b.txt", ModeFile, "b on side\n")
}

func TestMergeDifferentProjects(t *testing.T) {
	e := newEngine(t)
	r1, r2 := gittest.Init(t), gittest.Init(t)
	for _, r := range []*gittest.Repo{r1, r2} {
		r.Write("same.txt", "same\n", 0o644)
	}
	r1.Write("a.txt", "one\n", 0o644)
	r2.Write("a.txt", "two\n", 0o644)
	r2.Write("only2.txt", "2\n", 0o644)
	r1.Commit("one")
	r2.Commit("two")
	w1 := create(t, e, CreateOptions{Repo: r1.Dir}).Worktree
	w2 := create(t, e, CreateOptions{Repo: r2.Dir}).Worktree
	if w1.Project == w2.Project {
		t.Fatal("one project")
	}
	res := merge(t, e, w2.ID, w1.ID)
	if res.Base.Kind != MergeBaseEmpty {
		t.Errorf("base %+v", res.Base)
	}
	if len(res.Conflicts) != 1 || res.Conflicts[0].Path != "a.txt" || res.Conflicts[0].Kind != ConflictText {
		t.Errorf("conflicts %+v", res.Conflicts)
	}
	head := headOf(t, e, w1.ID).Manifest
	wantFile(t, e, head, "same.txt", ModeFile, "same\n")
	wantFile(t, e, head, "only2.txt", ModeFile, "2\n")
}

func TestMergeSyncsDestFirst(t *testing.T) {
	sc := newMergeScene(t, map[string]string{"a.txt": "1\n2\n3\n4\n5\n6\n7\n"})
	e := sc.e
	write(t, sc.sideDir, "a.txt", "1\n2\n3\n4\n5\n6\nseven\n", 0o644)
	doSync(t, e, sc.sideDir, SyncOptions{Author: "Ann"})
	// Unsynced, in both.
	write(t, sc.mainDir, "a.txt", "one\n2\n3\n4\n5\n6\n7\n", 0o644)
	write(t, sc.mainDir, "unsynced.txt", "main\n", 0o644)
	write(t, sc.sideDir, "side-unsynced.txt", "side\n", 0o644)
	res := merge(t, e, sc.side, sc.main)
	if len(res.Synced) != 2 || len(res.Conflicts) != 0 {
		t.Fatalf("merge %+v", res)
	}
	if got := read(t, sc.mainDir, "a.txt"); got != "one\n2\n3\n4\n5\n6\nseven\n" {
		t.Errorf("a.txt %q", got)
	}
	head := headOf(t, e, sc.main).Manifest
	wantFile(t, e, head, "unsynced.txt", ModeFile, "main\n")
	wantFile(t, e, head, "side-unsynced.txt", ModeFile, "side\n")
	wantSynced(t, e, sc.main, sc.mainDir)
	// The local edits were recorded as the person's sync, before the merge.
	var origins []string
	for _, ed := range allEdits(t, e, sc.main) {
		if ed.Path == "unsynced.txt" || ed.Path == "side-unsynced.txt" {
			origins = append(origins, ed.Path+":"+ed.Origin)
		}
	}
	if !slices.Equal(origins, []string{"unsynced.txt:sync", "side-unsynced.txt:merge"}) {
		t.Errorf("origins %v", origins)
	}
}

func TestMergePreview(t *testing.T) {
	sc := newMergeScene(t, map[string]string{"a.txt": "1\n2\n3\n", "b.txt": "b\n"})
	e := sc.e
	write(t, sc.sideDir, "a.txt", "1\nside\n3\n", 0o644)
	write(t, sc.sideDir, "b.txt", "b2\n", 0o644)
	doSync(t, e, sc.sideDir, SyncOptions{Author: "Ann"})
	write(t, sc.mainDir, "a.txt", "1\nmain\n3\n", 0o644)
	doSync(t, e, sc.mainDir, SyncOptions{Author: "Ann"})
	before := headOf(t, e, sc.main).Seq
	d, err := e.DiffWorktree(context.Background(), sc.main, DiffOptions{Merge: sc.side})
	if err != nil {
		t.Fatal(err)
	}
	if headOf(t, e, sc.main).Seq != before {
		t.Error("the preview recorded something")
	}
	if len(d.Conflicts) != 1 || d.Conflicts[0].Path != "a.txt" || d.Merge.Base.Kind != MergeBaseState {
		t.Errorf("preview %+v", d)
	}
	var paths []string
	for _, f := range d.Files {
		paths = append(paths, f.Path+":"+f.Conflict)
	}
	if !slices.Equal(paths, []string{"a.txt:a.txt", "b.txt:"}) {
		t.Errorf("files %v", paths)
	}
	var text strings.Builder
	if err := d.WriteText(&text); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"conflict (text): a.txt\n", "+<<<<<<< ", "-b\n+b2\n", "base " + sc.main} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("preview text lacks %q:\n%s", want, text.String())
		}
	}
}

// TestDiffMatchesGit compares worktree diff with git diff of the same
// change in the checkout.
func TestDiffMatchesGit(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("mod.txt", "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n", 0o644)
	r.Write("del.txt", "doomed\n", 0o644)
	r.Write("moved.txt", "moving\n", 0o644)
	r.Write("mode.sh", "#!/bin/sh\n", 0o644)
	r.Write("nonl.txt", "no newline", 0o644)
	r.Write("bin.dat", "\x00one", 0o644)
	r.Write("type", "was a file\n", 0o644)
	r.Write("dir/sp ace.txt", "space\n", 0o644)
	r.Symlink("mod.txt", "link")
	r.Commit("first")
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	dir := mount(t, e, MountOptions{Worktree: w.ID}).Path
	write(t, dir, "mod.txt", "1\n2\nthree\n4\n5\n6\n7\n8\n9\nten\n", 0o644)
	remove(t, dir, "del.txt")
	remove(t, dir, "moved.txt")
	write(t, dir, "sub/moved.txt", "moving\n", 0o644)
	write(t, dir, "mode.sh", "#!/bin/sh\n", 0o755)
	write(t, dir, "nonl.txt", "still no newline", 0o644)
	write(t, dir, "bin.dat", "\x00two", 0o644)
	remove(t, dir, "type")
	symlink(t, dir, "mod.txt", "type")
	remove(t, dir, "link")
	symlink(t, dir, "nonl.txt", "link")
	write(t, dir, "added.txt", "new\nfile\n", 0o644)
	write(t, dir, "dir/sp ace.txt", "spaced\n", 0o644)
	write(t, dir, "empty", "", 0o644)
	doSync(t, e, dir, SyncOptions{Author: "Ann"})

	d, err := e.DiffWorktree(context.Background(), w.ID, DiffOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if d.From.Kind != DiffCommit || d.From.Commit != w.BaseCommit {
		t.Errorf("from %+v", d.From)
	}
	var got strings.Builder
	if err := d.WriteText(&got); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "-A")
	cmd := exec.Command("git", "diff", "--cached", "--no-color", "--no-ext-diff", "--no-indent-heuristic",
		"--diff-algorithm=myers", "-M100%", "--full-index")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, l := range strings.SplitAfter(string(out), "\n") {
		if !strings.HasPrefix(l, "index ") {
			want = append(want, l)
		}
	}
	if got.String() != strings.Join(want, "") {
		t.Errorf("worktree diff:\n%s\ngit diff:\n%s", got.String(), strings.Join(want, ""))
	}

	// --since: the sync's changes again, from the start (seq 0).
	zero := int64(0)
	since, err := e.DiffWorktree(context.Background(), w.ID, DiffOptions{Since: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(since.Files, d.Files) {
		t.Error("--since 0 differs from the base commit's diff")
	}
	last := headOf(t, e, w.ID).Seq
	none, err := e.DiffWorktree(context.Background(), w.ID, DiffOptions{Since: &last})
	if err != nil || len(none.Files) != 0 {
		t.Errorf("--since head: %+v %v", none, err)
	}
}

func TestDeleteKeepsForkOriginTombstoned(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	thread, wt, _ := threadWith(t, e, r.Dir)
	f := fork(t, e, thread, ForkOptions{})
	fw, fdir := forkedWorktree(t, e, f)
	plan, err := e.DeleteThread(ctx, thread, true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(plan.Tombstoned, []string{wt}) || len(plan.Deleted) != 0 {
		t.Errorf("plan %+v", plan)
	}
	if w, err := e.Worktree(wt); err != nil || !w.Tombstone {
		t.Errorf("origin %+v %v", w, err)
	}
	// The fork still works, and diffs against its base commit.
	write(t, fdir, "mod.txt", "after the delete\n", 0o644)
	doSync(t, e, fdir, SyncOptions{Author: "Ann"})
	if _, err := e.DiffWorktree(ctx, fw, DiffOptions{}); err != nil {
		t.Error(err)
	}
	// Once the fork goes too, the tombstone does.
	plan, err = e.DeleteThread(ctx, f.Thread.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(plan.Deleted, []string{fw}) || !slices.Equal(plan.Removed, []string{wt}) {
		t.Errorf("second plan %+v", plan)
	}
	if _, err := os.Stat(filepath.Join(e.s.Root(), "worktrees", wt)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("tombstone left: %v", err)
	}
}

func TestMergeInterrupted(t *testing.T) {
	sc := newMergeScene(t, map[string]string{"a.txt": "a\n"})
	e := sc.e
	ctx := context.Background()
	write(t, sc.sideDir, "a.txt", "side\n", 0o644)
	doSync(t, e, sc.sideDir, SyncOptions{Author: "Ann"})
	before := headOf(t, e, sc.main).Seq
	stop := func(at string) {
		e.step = func(name string) error {
			if name == at {
				return errors.New("crash")
			}
			return nil
		}
	}
	// Stopped before its batch: nothing is recorded.
	stop("merge-append")
	if _, err := e.MergeWorktrees(ctx, sc.side, sc.main, MergeOptions{Author: "Ann"}); err == nil {
		t.Fatal("not stopped")
	}
	if headOf(t, e, sc.main).Seq != before || len(mergeRecords(t, e, sc.main)) != 0 {
		t.Error("an interrupted merge recorded something")
	}
	// Stopped before the writeback: the merge is recorded whole, and the
	// checkout's next sync writes it.
	stop("merge-writeback")
	if _, err := e.MergeWorktrees(ctx, sc.side, sc.main, MergeOptions{Author: "Ann"}); err == nil {
		t.Fatal("not stopped")
	}
	e.step = nil
	if recs := mergeRecords(t, e, sc.main); len(recs) != 1 {
		t.Fatalf("records %+v", recs)
	}
	if read(t, sc.mainDir, "a.txt") != "a\n" {
		t.Error("written back before the writeback step")
	}
	doSync(t, e, sc.mainDir, SyncOptions{Author: "Ann"})
	if read(t, sc.mainDir, "a.txt") != "side\n" {
		t.Error("the next sync didn't write the merge")
	}
	wantSynced(t, e, sc.main, sc.mainDir)
	if again := merge(t, e, sc.side, sc.main); !again.UpToDate {
		t.Errorf("again %+v", again)
	}
}

// TestMergeIncludedRetried stops a merge after its batch, before it adds
// the source's included paths: running it again adds them.
func TestMergeIncludedRetried(t *testing.T) {
	sc := newMergeScene(t, map[string]string{"a.txt": "a\n"})
	e := sc.e
	ctx := context.Background()
	write(t, sc.sideDir, "build/out", "built\n", 0o644)
	if _, err := e.Include(ctx, sc.sideDir, []string{"build"}, true); err != nil {
		t.Fatal(err)
	}
	doSync(t, e, sc.sideDir, SyncOptions{Author: "Ann"})
	e.step = func(name string) error {
		if name == "merge-included" {
			return errors.New("crash")
		}
		return nil
	}
	if _, err := e.MergeWorktrees(ctx, sc.side, sc.main, MergeOptions{Author: "Ann"}); err == nil {
		t.Fatal("not stopped")
	}
	e.step = nil
	if w, _ := e.Worktree(sc.main); len(w.Included) != 0 {
		t.Fatalf("included %v before the step", w.Included)
	}
	if again := merge(t, e, sc.side, sc.main); !again.UpToDate {
		t.Errorf("again %+v", again)
	}
	if w, _ := e.Worktree(sc.main); !slices.Equal(w.Included, []string{"build"}) {
		t.Errorf("included %v after the retry", w.Included)
	}

	// The same over a conflict the merge made: the retry still adds
	// the included paths, and a new merge is still refused.
	sc = newMergeScene(t, map[string]string{"a.txt": "a\n"})
	e = sc.e
	write(t, sc.sideDir, "build/out", "built\n", 0o644)
	if _, err := e.Include(ctx, sc.sideDir, []string{"build"}, true); err != nil {
		t.Fatal(err)
	}
	write(t, sc.sideDir, "a.txt", "side\n", 0o644)
	doSync(t, e, sc.sideDir, SyncOptions{Author: "Ann"})
	write(t, sc.mainDir, "a.txt", "main\n", 0o644)
	doSync(t, e, sc.mainDir, SyncOptions{Author: "Ann"})
	e.step = func(name string) error {
		if name == "merge-included" {
			return errors.New("crash")
		}
		return nil
	}
	if _, err := e.MergeWorktrees(ctx, sc.side, sc.main, MergeOptions{Author: "Ann"}); err == nil {
		t.Fatal("not stopped")
	}
	e.step = nil
	if again := merge(t, e, sc.side, sc.main); !again.UpToDate {
		t.Errorf("again over the conflict %+v", again)
	}
	if w, _ := e.Worktree(sc.main); !slices.Equal(w.Included, []string{"build"}) {
		t.Errorf("included %v after the retry over the conflict", w.Included)
	}
	write(t, sc.sideDir, "b.txt", "new\n", 0o644)
	doSync(t, e, sc.sideDir, SyncOptions{Author: "Ann"})
	if _, err := e.MergeWorktrees(ctx, sc.side, sc.main, MergeOptions{Author: "Ann"}); !errors.Is(err, ErrMergeConflicted) {
		t.Errorf("a new merge over the conflict: %v", err)
	}
}

// TestMergeWritebackConflict edits a checkout of the destination after
// the merge's first sync: writing the result back conflicts with it, and
// the merge reports the conflict.
func TestMergeWritebackConflict(t *testing.T) {
	sc := newMergeScene(t, map[string]string{"a.txt": "a\n"})
	e := sc.e
	write(t, sc.sideDir, "a.txt", "side\n", 0o644)
	doSync(t, e, sc.sideDir, SyncOptions{Author: "Ann"})
	e.step = func(name string) error {
		if name == "merge-writeback" {
			write(t, sc.mainDir, "a.txt", "late local edit\n", 0o644)
		}
		return nil
	}
	res := merge(t, e, sc.side, sc.main)
	e.step = nil
	if len(res.Edits) == 0 || len(res.Conflicts) != 1 || res.Conflicts[0].Path != "a.txt" {
		t.Errorf("merge %+v", res)
	}
}

func TestForkInterrupted(t *testing.T) {
	for _, at := range []string{"fork-start", "fork-thread", "fork-worktree", "fork-events"} {
		t.Run(at, func(t *testing.T) {
			e := newEngine(t)
			ctx := context.Background()
			r := syncRepo(t)
			thread, wt, _ := threadWith(t, e, r.Dir)
			e.step = func(name string) error {
				if name == at {
					return errors.New("crash")
				}
				return nil
			}
			res, err := e.ForkThread(ctx, thread, ForkOptions{})
			if err == nil {
				t.Fatal("not stopped")
			}
			e.step = nil
			// What is left is readable, and deleting it removes it.
			all, err := e.ListThreads(false)
			if err != nil {
				t.Fatal(err)
			}
			for _, th := range all {
				if th.ID == thread {
					continue
				}
				if res == nil || res.Thread == nil || th.ID != res.Thread.ID {
					t.Errorf("thread %s left", th.ID)
				}
				if _, err := e.DeleteThread(ctx, th.ID, true); err != nil {
					t.Fatal(err)
				}
			}
			wts, err := e.ListWorktrees("")
			if err != nil {
				t.Fatal(err)
			}
			if len(wts) != 1 || wts[0].ID != wt {
				t.Errorf("worktrees left: %+v", wts)
			}
			// The thread forks fine afterwards.
			fork(t, e, thread, ForkOptions{})
		})
	}
}

func TestMergeFoldsPrefixCollision(t *testing.T) {
	sc := newMergeScene(t, map[string]string{"p": "file\n"})
	e := sc.e
	// The main worktree makes p a folder; the side edits the file.
	remove(t, sc.mainDir, "p")
	write(t, sc.mainDir, "p/x", "in the folder\n", 0o644)
	doSync(t, e, sc.mainDir, SyncOptions{Author: "Ann"})
	write(t, sc.sideDir, "p", "edited\n", 0o644)
	doSync(t, e, sc.sideDir, SyncOptions{Author: "Ann"})
	res := merge(t, e, sc.side, sc.main)
	if len(res.Conflicts) != 1 || res.Conflicts[0].Path != "p" || res.Conflicts[0].Kind != ConflictType {
		t.Fatalf("conflicts %+v", res.Conflicts)
	}
	var got []string
	for _, ed := range res.Edits {
		got = append(got, ed.Op+" "+ed.Path+" "+ed.Origin)
	}
	if !slices.Equal(got, []string{"write p conflict", "delete p/x conflict"}) {
		t.Errorf("edits %v", got)
	}
	c := headOf(t, e, sc.main).Manifest["p"]
	if c.Ours == nil || c.Ours.Type != TypeTree || c.Theirs == nil || c.Theirs.Type != TypeFile {
		t.Errorf("conflict %+v", c)
	}
	if read(t, sc.mainDir, "p/x") != "in the folder\n" || read(t, sc.mainDir, TheirsPath("p")) != "edited\n" {
		t.Error("the conflict's disk form")
	}
}
