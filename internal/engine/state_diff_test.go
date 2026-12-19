package engine

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/store"
)

// TestDiffStates: two recorded states are compared by their entries
// alone, one path's line diff on request, within the reader's limits,
// from a read-only store.
func TestDiffStates(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := gittest.Init(t)
	r.Write("a.txt", "1\n2\n3\n", 0o644)
	r.Write("old.txt", "moved\n", 0o644)
	r.Write("gone.txt", "gone\n", 0o644)
	r.Commit("first")
	_, wt, dir := threadWith(t, e, r.Dir)
	write(t, dir, "a.txt", "1\ntwo\n3\n", 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	mid := lastSeq(t, e, wt)
	git(t, dir, "mv", "old.txt", "new.txt")
	git(t, dir, "rm", "-q", "gone.txt")
	write(t, dir, "big.txt", strings.Repeat("x\n", 600), 0o644)
	write(t, dir, "bin.dat", "a\x00b", 0o644)
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	head := lastSeq(t, e, wt)
	ro := readOnly(t, e)
	ref := func(seq int64) StateRef { return StateRef{Worktree: wt, Seq: seq} }

	d, err := ro.DiffStates(ctx, ref(0), ref(head), StateDiffOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range d.Files {
		if len(f.Hunks) > 0 {
			t.Errorf("the list holds %s's line diff", f.Path)
		}
		got = append(got, f.Status+" "+f.From+">"+f.Path)
	}
	want := []string{"modified >a.txt", "added >big.txt", "added >bin.dat", "deleted >gone.txt", "renamed old.txt>new.txt"}
	if !slices.Equal(got, want) {
		t.Errorf("changes %v, want %v", got, want)
	}
	if d.From.State.Seq != 0 || d.To.State.Seq != head {
		t.Errorf("sides %v, %v", d.From, d.To)
	}
	// The same as the command's diff since a record, file by file.
	since, err := e.DiffWorktree(ctx, wt, DiffOptions{Since: &mid})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range since.Files {
		one, err := ro.DiffStates(ctx, ref(mid), ref(head), StateDiffOptions{Path: f.Path, MaxBytes: 1 << 20})
		if err != nil {
			t.Fatal(err)
		}
		if len(one.Files) != 1 || !reflect.DeepEqual(one.Files[0].Hunks, f.Hunks) || one.Files[0].Status != f.Status || one.Files[0].Binary != f.Binary {
			t.Errorf("%s: %+v, the command's %+v", f.Path, one.Files, f)
		}
	}
	// One path between two states, either way round.
	one, err := ro.DiffStates(ctx, ref(head), ref(0), StateDiffOptions{Path: "a.txt"})
	if err != nil || len(one.Files) != 1 || len(one.Files[0].Hunks) != 1 {
		t.Fatalf("a.txt backwards: %+v, %v", one, err)
	}
	if _, err := ro.DiffStates(ctx, ref(mid), ref(head), StateDiffOptions{Path: "a.txt"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("a path that didn't change: %v", err)
	}
	if _, err := ro.DiffStates(ctx, ref(0), ref(head), StateDiffOptions{Path: "big.txt", MaxBytes: 1000}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a version over the limit: %v", err)
	}
	if _, err := ro.DiffStates(ctx, ref(0), ref(head), StateDiffOptions{Path: "a.txt", MaxBytes: 1000}); err != nil {
		t.Errorf("a small file beside a large one: %v", err)
	}
	if _, err := ro.DiffStates(ctx, ref(0), ref(head+1), StateDiffOptions{}); err == nil {
		t.Error("a state the worktree doesn't have was compared")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ro.DiffStates(cctx, ref(0), ref(head), StateDiffOptions{}); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled comparison: %v", err)
	}
}

// TestDiffMergeStates: the preview of merging one state into another is
// the command's, bounded for a reader that must be: so many paths
// merged by their contents, no version over the size limit.
func TestDiffMergeStates(t *testing.T) {
	sc := newMergeScene(t, map[string]string{"a.txt": "1\n2\n3\n", "b.txt": "b\n", "c.txt": "1\n2\n3\n4\n5\n6\n7\n"})
	e := sc.e
	ctx := context.Background()
	write(t, sc.sideDir, "a.txt", "1\nside\n3\n", 0o644)
	write(t, sc.sideDir, "b.txt", "b2\n", 0o644)
	write(t, sc.sideDir, "c.txt", "one\n2\n3\n4\n5\n6\n7\n", 0o644)
	doSync(t, e, sc.sideDir, SyncOptions{Author: "Ann"})
	write(t, sc.mainDir, "a.txt", "1\nmain\n3\n", 0o644)
	write(t, sc.mainDir, "c.txt", "1\n2\n3\n4\n5\n6\nseven\n", 0o644)
	doSync(t, e, sc.mainDir, SyncOptions{Author: "Ann"})
	want, err := e.DiffWorktree(ctx, sc.main, DiffOptions{Merge: sc.side})
	if err != nil {
		t.Fatal(err)
	}
	ro := readOnly(t, e)
	dest := StateRef{Worktree: sc.main, Seq: headOf(t, e, sc.main).Seq}
	src := StateRef{Worktree: sc.side, Seq: headOf(t, e, sc.side).Seq}
	lim := StateDiffOptions{MaxBytes: 1 << 20, MaxMerges: 10}
	d, err := ro.DiffMergeStates(ctx, dest, src, lim)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(d.Conflicts, want.Conflicts) || !reflect.DeepEqual(d.Merge.Base, want.Merge.Base) || len(d.Files) != len(want.Files) || len(d.Files) != 3 {
		t.Fatalf("preview %+v, the command's %+v", d, want)
	}
	for i, f := range want.Files {
		if g := d.Files[i]; g.Path != f.Path || g.Status != f.Status || g.Conflict != f.Conflict || len(g.Hunks) != 0 {
			t.Errorf("file %+v, the command's %+v", g, f)
		}
		opts := lim
		opts.Path = f.Path
		one, err := ro.DiffMergeStates(ctx, dest, src, opts)
		if err != nil || len(one.Files) != 1 || !reflect.DeepEqual(one.Files[0].Hunks, f.Hunks) {
			t.Errorf("%s: %+v, %v; the command's %+v", f.Path, one, err, f)
		}
	}
	// Two paths are merged by their contents (a.txt, c.txt): one is
	// over a limit of one; and neither is read past a size limit.
	if _, err := ro.DiffMergeStates(ctx, dest, src, StateDiffOptions{MaxBytes: 1 << 20, MaxMerges: 1}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("more merges than the limit: %v", err)
	}
	if _, err := ro.DiffMergeStates(ctx, dest, src, StateDiffOptions{MaxBytes: 4, MaxMerges: 10}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a version over the size limit: %v", err)
	}
	// A state the destination already holds: the one the side was
	// forked at, merged into the side.
	sw, err := e.Worktree(sc.side)
	if err != nil || sw.ForkOrigin == nil {
		t.Fatalf("the side isn't a fork: %+v, %v", sw, err)
	}
	up, err := ro.DiffMergeStates(ctx, src, *sw.ForkOrigin, lim)
	if err != nil || !up.Merge.UpToDate || len(up.Files) != 0 {
		t.Errorf("a state the destination holds: %+v, %v", up, err)
	}
	if _, err := ro.DiffMergeStates(ctx, dest, dest, lim); err == nil {
		t.Error("a worktree was merged into itself")
	}
	// A conflict on either side refuses, as the merge does.
	if _, err := e.MergeWorktrees(ctx, sc.side, sc.main, MergeOptions{Author: "Ann"}); err != nil {
		t.Fatal(err)
	}
	write(t, sc.sideDir, "b.txt", "b3\n", 0o644)
	doSync(t, e, sc.sideDir, SyncOptions{Author: "Ann"})
	dest.Seq, src.Seq = headOf(t, e, sc.main).Seq, headOf(t, e, sc.side).Seq
	if _, err := ro.DiffMergeStates(ctx, dest, src, lim); !errors.Is(err, ErrMergeConflicted) {
		t.Errorf("a conflicted destination: %v", err)
	}
}

// TestBlameStateVersionLimit: a blame with a size limit reads no
// recorded version over it, an earlier one included: the file's two
// small versions on either side of a large one aren't blamed through
// it.
func TestBlameStateVersionLimit(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	r.Commit("first")
	_, wt, dir := threadWith(t, e, r.Dir)
	write(t, dir, "f.txt", strings.Repeat("0123456789abcde\n", 4096), 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	write(t, dir, "f.txt", "one\ntwo\n", 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	ro := readOnly(t, e)
	ref := StateRef{Worktree: wt, Seq: lastSeq(t, e, wt)}
	if res, err := ro.BlameState(ctx, ref, "f.txt", 1<<20); err != nil || len(res.Lines) != 2 {
		t.Fatalf("within the limit: %+v, %v", res, err)
	}
	if _, err := ro.BlameState(ctx, ref, "f.txt", 1024); !errors.Is(err, ErrTooLarge) {
		t.Errorf("an earlier version over the limit: %v", err)
	}
	// The comparison of the two small states is still made.
	d, err := ro.DiffStates(ctx, StateRef{Worktree: wt}, ref, StateDiffOptions{Path: "f.txt", MaxBytes: 1024})
	if err != nil || len(d.Files) != 1 || len(d.Files[0].Hunks) != 1 {
		t.Errorf("the small states' diff: %+v, %v", d, err)
	}
}

// TestDAGContext: reading ancestry stops with its context.
func TestDAGContext(t *testing.T) {
	sc := newMergeScene(t, map[string]string{"a.txt": "1\n"})
	write(t, sc.sideDir, "a.txt", "2\n", 0o644)
	doSync(t, sc.e, sc.sideDir, SyncOptions{Author: "Ann"})
	a, b := StateRef{Worktree: sc.side, Seq: 1}, StateRef{Worktree: sc.main}
	if up, err := sc.e.newDAGContext(context.Background()).isAncestor(b, a); err != nil || !up {
		t.Fatalf("ancestry: %v, %v", up, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := sc.e.newDAGContext(ctx).isAncestor(b, a); !errors.Is(err, context.Canceled) {
		t.Errorf("ancestry under a cancelled context: %v", err)
	}
	// A DAG read already stops as well: its walks over cached nodes
	// and its choice among the common ancestors.
	warm := sc.e.newDAGContext(context.Background())
	if _, ok, err := warm.commonAncestor(a, b); err != nil || !ok {
		t.Fatalf("a common ancestor: %v, %v", ok, err)
	}
	warm.ctx = ctx
	if _, err := warm.ancestors(a); !errors.Is(err, context.Canceled) {
		t.Errorf("a cached walk under a cancelled context: %v", err)
	}
	if _, _, err := warm.commonAncestor(a, b); !errors.Is(err, context.Canceled) {
		t.Errorf("a cached common ancestor under a cancelled context: %v", err)
	}
	if _, err := warm.isAncestor(b, a); !errors.Is(err, context.Canceled) {
		t.Errorf("cached ancestry under a cancelled context: %v", err)
	}
	if _, _, _, err := sc.e.FindMergeBase(ctx, b, a, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("a merge base under a cancelled context: %v", err)
	}
}

// TestChangedFilesRenames: renames are paired as before (the first
// deleted path, in path order, with the added one's contents and name,
// else the first with its contents), in time that grows with the
// paths, not with their square; and the scan stops with its context.
func TestChangedFilesRenames(t *testing.T) {
	// The pairing rule, as a search of every candidate.
	slow := func(a, b Manifest) map[string]string {
		var added, deleted []string
		for _, p := range manifestPaths(a, b) {
			switch before, after := entryAt(a, p), entryAt(b, p); {
			case before == nil && after != nil:
				added = append(added, p)
			case before != nil && after == nil:
				deleted = append(deleted, p)
			}
		}
		used, out := map[string]bool{}, map[string]string{}
		for _, p := range added {
			pick := ""
			for _, c := range deleted {
				if used[c] || a[c].Type != b[p].Type || a[c].Hash != b[p].Hash {
					continue
				}
				if pick == "" || path.Base(c) == path.Base(p) && path.Base(pick) != path.Base(p) {
					pick = c
				}
			}
			if pick != "" {
				used[pick], out[p] = true, pick
			}
		}
		return out
	}
	ctx := context.Background()
	rnd := rand.New(rand.NewPCG(1, 2))
	hash := func(n int) string { return fmt.Sprintf("%064x", n) }
	for round := range 200 {
		a, b := Manifest{}, Manifest{}
		for i := range 2 + rnd.IntN(40) {
			m := a
			if rnd.IntN(2) == 0 {
				m = b
			}
			p := fmt.Sprintf("d%d/f%d", rnd.IntN(6), rnd.IntN(5))
			if rnd.IntN(8) == 0 {
				p = fmt.Sprintf("top%d", i)
			}
			m[p] = File("100644", hash(rnd.IntN(3)))
		}
		want := slow(a, b)
		fds, err := changedFiles(ctx, a, b)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, fd := range fds {
			if fd.Status == DiffRenamed {
				got[fd.Path] = fd.From
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("round %d: renames %v, want %v\nfrom %v\nto %v", round, got, want, a, b)
		}
	}
	// Many files with the same contents moved to another folder: each
	// keeps its name.
	const n = 30000
	a, b := Manifest{}, Manifest{}
	for i := range n {
		a[fmt.Sprintf("old/f%05d", i)] = File("100644", hash(0))
		b[fmt.Sprintf("new/f%05d", i)] = File("100644", hash(0))
	}
	start := time.Now()
	fds, err := changedFiles(ctx, a, b)
	if err != nil || len(fds) != n {
		t.Fatalf("%d changes, %v", len(fds), err)
	}
	for _, fd := range fds {
		if fd.Status != DiffRenamed || path.Base(fd.From) != path.Base(fd.Path) {
			t.Fatalf("%+v", fd)
		}
	}
	// A search of every candidate for every path is 900 million steps
	// here: minutes under the race detector.
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("pairing %d renames took %v", n, took)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := changedFiles(cctx, a, b); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled scan: %v", err)
	}
}

// TestBlameStateLongHistory: a file with enough versions to be read
// ahead, several at a time (blamer.prefetch), is blamed as one read
// version by version: every line by the edit that wrote it, a version
// over the size limit anywhere in the history still refuses, and a
// context that is done still stops it.
func TestBlameStateLongHistory(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := gittest.Init(t)
	r.Write("f.txt", "start\n", 0o644)
	r.Commit("first")
	_, wt, dir := threadWith(t, e, r.Dir)
	const versions = 3 * prefetchMin
	var text strings.Builder
	text.WriteString("start\n")
	for i := range versions {
		fmt.Fprintf(&text, "line %d\n", i)
		write(t, dir, "f.txt", text.String(), 0o644)
		doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	}
	ro := readOnly(t, e)
	ref := StateRef{Worktree: wt, Seq: lastSeq(t, e, wt)}
	res, err := ro.BlameState(ctx, ref, "f.txt", 1<<20)
	if err != nil || len(res.Lines) != versions+1 {
		t.Fatalf("blame: %+v, %v", res, err)
	}
	for i, l := range res.Lines[1:] {
		if l.Edit == nil || l.Edit.Seq != int64(i)+1 || l.Text != fmt.Sprintf("line %d", i) {
			t.Fatalf("line %d: %q by %+v", i+2, l.Text, l.Edit)
		}
	}
	if res.Lines[0].Status != BlameGitOnly {
		t.Errorf("the first line: %+v", res.Lines[0])
	}
	// Every limit below the largest version refuses, wherever the
	// first version over it is in the history.
	for _, limit := range []int{len("start\nline 0\n"), text.Len() / 2, text.Len() - 1} {
		if _, err := ro.BlameState(ctx, ref, "f.txt", limit); !errors.Is(err, ErrTooLarge) {
			t.Errorf("a version over %d bytes: %v", limit, err)
		}
	}
	done, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ro.BlameState(done, ref, "f.txt", 1<<20); !errors.Is(err, context.Canceled) {
		t.Errorf("a context that is done: %v", err)
	}
	// A version that can't be read is the error it was.
	st, err := e.StateAt(wt, 5)
	if err != nil {
		t.Fatal(err)
	}
	h := st.Manifest["f.txt"].Hash
	if err := os.Remove(filepath.Join(e.s.Root(), "blobs", h[:2], h[2:])); err != nil {
		t.Fatal(err)
	}
	if _, err := ro.BlameState(ctx, ref, "f.txt", 1<<20); !errors.Is(err, store.ErrBlobNotFound) {
		t.Errorf("a missing version: %v", err)
	}
}

// TestBlamePrefetchWindow: versions are read ahead of the walk a window
// at a time, in the walk's order: a version the walk can't have near
// the start of a long history fails it with that version's error,
// having read no more than a window of the versions after it.
func TestBlamePrefetchWindow(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := gittest.Init(t)
	r.Write("f.txt", "start\n", 0o644)
	r.Commit("first")
	_, wt, dir := threadWith(t, e, r.Dir)
	const versions = 3*prefetchWindow + 5
	var text strings.Builder
	text.WriteString("start\n")
	for i := range versions {
		fmt.Fprintf(&text, "line %d\n", i)
		write(t, dir, "f.txt", text.String(), 0o644)
		doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	}
	head := lastSeq(t, e, wt)
	// Whole: the lines credited, and the lines of no version still held
	// once the walk is done.
	b := e.newBlamer(ctx)
	fb, err := b.at(wt, head, "f.txt")
	if err != nil || len(fb.lines) != versions+1 || len(b.lines) != 0 {
		t.Fatalf("the whole history: %v, %d versions' lines held", err, len(b.lines))
	}
	for i, a := range fb.attrs[1:] {
		if a.o.edit == nil || a.o.edit.Seq != int64(i)+1 {
			t.Fatalf("line %d: %+v", i+2, a.o)
		}
	}
	// The third version is over the limit.
	st, err := e.StateAt(wt, 3)
	if err != nil {
		t.Fatal(err)
	}
	third := st.Manifest["f.txt"].Hash
	data, err := e.s.GetBlob(third)
	if err != nil {
		t.Fatal(err)
	}
	b = e.newBlamer(ctx)
	b.maxBlob = len(data) - 1
	if _, err := b.at(wt, head, "f.txt"); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a version over the limit: %v", err)
	}
	if n := b.reads.Load(); n > prefetchWindow {
		t.Errorf("%d versions were read before the walk failed on the third", n)
	}
	if len(b.lines) > 0 || len(b.need) > 0 {
		t.Errorf("a failed walk left %d versions' lines held, %d counted", len(b.lines), len(b.need))
	}
	// It is missing.
	if err := os.Remove(filepath.Join(e.s.Root(), "blobs", third[:2], third[2:])); err != nil {
		t.Fatal(err)
	}
	b = e.newBlamer(ctx)
	if _, err := b.at(wt, head, "f.txt"); !errors.Is(err, store.ErrBlobNotFound) {
		t.Errorf("a missing version: %v", err)
	}
	if n := b.reads.Load(); n > prefetchWindow {
		t.Errorf("%d versions were read before the walk failed on the third", n)
	}
}
