package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
)

// seqsOf returns, for each line of a blamed version, the record that
// wrote it (0 for a line no edit wrote).
func seqsOf(fb *fileBlame) []int64 {
	out := make([]int64, len(fb.attrs))
	for i, a := range fb.attrs {
		if a.o != nil && a.o.edit != nil {
			out[i] = a.o.edit.Seq
		}
	}
	return out
}

// sameBlame reports whether two blames of a version credit the same
// lines to the same records.
func sameBlame(a, b *fileBlame) bool {
	return slices.Equal(seqsOf(a), seqsOf(b)) && slices.Equal(a.lines, b.lines)
}

// TestBlameKeepsFewVersions: a walk through a long history keeps the
// blame of one version in memoEvery and of the last, and the lines of
// no version it has passed, so what it holds doesn't grow with the
// history. Everything kept is within the budget, whatever is asked
// for afterwards: a small budget thins what is kept, none keeps
// nothing, and the blame of any state is the same.
func TestBlameKeepsFewVersions(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := gittest.Init(t)
	r.Write("f.txt", "x\n", 0o644)
	r.Commit("first")
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	const edits = 500
	lines := manyEdits(t, e, w.ID, "f.txt", edits)
	head := lastSeq(t, e, w.ID)

	b := e.newBlamer(ctx)
	fb, err := b.at(w.ID, head, "f.txt")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(fb.lines, "") != strings.Join(lines, "") {
		t.Fatal("blamed text differs")
	}
	// One in memoEvery, and the last (its record's key; the key asked
	// for is the same here).
	if got, most := len(b.memo), edits/memoEvery+2; got > most || got < edits/memoEvery {
		t.Errorf("%d versions kept, want about %d", got, most)
	}
	if len(b.lines) > 0 || len(b.need) > 0 {
		t.Errorf("the lines of %d versions kept after the walk, %d still counted", len(b.lines), len(b.need))
	}
	if b.kept <= 0 || b.kept > b.keepBudget || len(b.order) != len(b.memo) || b.kept != heldBy(b) {
		t.Errorf("kept %d bytes of a budget of %d, %d keys for %d versions", b.kept, b.keepBudget, len(b.order), len(b.memo))
	}
	if got := b.reads.Load(); got > edits+1 {
		t.Errorf("%d versions read for %d edits", got, edits)
	}

	// A small budget, and none: the same blame, of the head and of
	// many states partway asked one after another (as a history of
	// undos or merges asks for its sources), latest first so that no
	// walk ends where the next starts; what is kept stays within the
	// budget, and with a budget no walk starts over from the file's
	// first version.
	one := blameSize(fb) + memoKeyBytes
	small := e.newBlamer(ctx)
	small.keepBudget = 4 * one
	none := e.newBlamer(ctx)
	none.keepBudget = 0
	for name, bl := range map[string]*blamer{"kept": b, "small budget": small, "no budget": none} {
		got, err := bl.at(w.ID, head, "f.txt")
		if err != nil {
			t.Fatal(err)
		}
		if !sameBlame(got, fb) {
			t.Errorf("%s: the head's blame differs", name)
		}
		bl.reads.Store(0)
		asked := 0
		for mid := head - 3; mid > 0; mid -= 11 {
			want, err := e.newBlamer(ctx).at(w.ID, mid, "f.txt")
			if err != nil {
				t.Fatal(err)
			}
			got, err := bl.at(w.ID, mid, "f.txt")
			if err != nil {
				t.Fatal(err)
			}
			if !sameBlame(got, want) {
				t.Errorf("%s: record %d's blame differs from a fresh one", name, mid)
			}
			if bl.kept > bl.keepBudget && len(bl.memo) > memoKeep {
				t.Fatalf("%s: %d bytes kept in %d versions, of a budget of %d", name, bl.kept, len(bl.memo), bl.keepBudget)
			}
			if sum := heldBy(bl); sum != bl.kept || len(bl.order) != len(bl.memo) {
				t.Fatalf("%s: %d bytes counted, %d held; %d keys for %d versions", name, bl.kept, sum, len(bl.order), len(bl.memo))
			}
			asked++
		}
		// Versions read ahead aren't held past their walks.
		if len(bl.lines) > 0 || len(bl.need) > 0 {
			t.Errorf("%s: the lines of %d versions held after the walks, %d still counted", name, len(bl.lines), len(bl.need))
		}
		reads := bl.reads.Load()
		t.Logf("%s: %d versions kept, %d read for %d states", name, len(bl.memo), reads, asked)
		switch name {
		case "no budget":
			if len(bl.memo) != memoKeep {
				t.Errorf("no budget: %d versions kept", len(bl.memo))
			}
			fallthrough
		case "small budget":
			if len(bl.memo) == 0 || len(bl.memo) > 5 {
				t.Errorf("%s: %d versions kept", name, len(bl.memo))
			}
			// Every walk from the first version would read about
			// half the history each time.
			if reads > int64(asked)*edits/4 {
				t.Errorf("%s: %d versions read for %d states", name, reads, asked)
			}
		case "kept":
			if reads > int64(asked)*memoEvery {
				t.Errorf("%d versions read for %d states", reads, asked)
			}
		}
	}
}

// heldBy is what a blamer's kept versions and their keys count for.
func heldBy(b *blamer) int64 {
	sum := int64(len(b.memo)) * memoKeyBytes
	seen := map[*fileBlame]bool{}
	for _, v := range b.memo {
		if v != nil && !seen[v] {
			seen[v] = true
			sum += blameSize(v)
		}
	}
	return sum
}

// TestBlameKeepsWhereItStarted: with versions so large that the budget
// holds one, a walk still leaves the version it started from beside
// the one it ended at: states asked for one after another, each
// earlier than the last (undos of ever older targets), start from the
// version kept below them, not from the file's first version each
// time. So too when the states asked for are records between the
// file's edits (another file's edits), where the version a walk ends
// at is kept under two keys.
func TestBlameKeepsWhereItStarted(t *testing.T) {
	for _, between := range []bool{false, true} {
		name := "the file's edits"
		if between {
			name = "records between them"
		}
		t.Run(name, func(t *testing.T) {
			e := newEngine(t)
			ctx := context.Background()
			r := gittest.Init(t)
			r.Write("f.txt", "x\n", 0o644)
			r.Write("g.txt", "y\n", 0o644)
			r.Commit("first")
			_, wt, dir := threadWith(t, e, r.Dir)
			w := struct{ ID string }{wt}
			// With between, f.txt's edits are the odd records and
			// g.txt's the even ones: 100 edits of f.txt either way,
			// each a version of its own.
			step := int64(1)
			if between {
				step = 2
			}
			var text strings.Builder
			for i := range 100 {
				fmt.Fprintf(&text, "line %d\n", i)
				write(t, dir, "f.txt", text.String(), 0o644)
				doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
				if between {
					write(t, dir, "g.txt", fmt.Sprintf("y %d\n", i), 0o644)
					doSync(t, e, dir, SyncOptions{Agent: "codex"})
				}
			}
			if head := lastSeq(t, e, wt); head != 100*step {
				t.Fatalf("head %d, want %d", head, 100*step)
			}
			b := e.newBlamer(ctx)
			top, err := b.at(w.ID, 96*step, "f.txt")
			if err != nil {
				t.Fatal(err)
			}
			b = e.newBlamer(ctx)
			b.keepBudget = blameSize(top) + 2*memoKeyBytes // one version
			var total, naive int64
			for n := int64(96); n >= 8; n -= 8 {
				// The state after f.txt's n-th edit: with between,
				// the record of g.txt's edit after it.
				seq := n * step
				b.reads.Store(0)
				got, err := b.at(w.ID, seq, "f.txt")
				if err != nil {
					t.Fatal(err)
				}
				want, err := e.newBlamer(ctx).at(w.ID, seq, "f.txt")
				if err != nil {
					t.Fatal(err)
				}
				if !sameBlame(got, want) {
					t.Errorf("record %d's blame differs from a fresh one", seq)
				}
				versions := map[*fileBlame]bool{}
				for _, v := range b.memo {
					versions[v] = true
				}
				// Earlier versions are smaller: more than memoKeep
				// stay only within the budget.
				if len(versions) > memoKeep && b.kept > b.keepBudget || len(b.order) != len(b.memo) || b.kept != heldBy(b) {
					t.Fatalf("record %d: %d versions kept, %d keys for %d, %d bytes counted for %d", seq, len(versions), len(b.order), len(b.memo), b.kept, heldBy(b))
				}
				reads := b.reads.Load()
				// Between two kept versions the walk starts from the
				// lower one; only a state below every kept version
				// starts over.
				if n < 96 && n%memoEvery != memoEvery-8 && reads > memoEvery {
					t.Errorf("record %d: %d versions read", seq, reads)
				}
				total, naive = total+reads, naive+n
			}
			t.Logf("%d versions read; %d starting over each time", total, naive)
			if total > naive/2 {
				t.Errorf("%d versions read, %d when each walk starts over", total, naive)
			}
		})
	}
}

// TestBlameSameContentAgain: a file that goes back and forth between
// the same contents has each read once per window of the walk, not
// once per edit.
func TestBlameSameContentAgain(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := gittest.Init(t)
	r.Write("f.txt", "start\n", 0o644)
	r.Commit("first")
	_, wt, dir := threadWith(t, e, r.Dir)
	const flips = 2*prefetchWindow + 6
	for i := range flips {
		write(t, dir, "f.txt", fmt.Sprintf("start\nside %d\n", i%2), 0o644)
		doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	}
	head := lastSeq(t, e, wt)
	b := e.newBlamer(ctx)
	fb, err := b.at(wt, head, "f.txt")
	if err != nil || len(fb.lines) != 2 {
		t.Fatalf("blame: %+v %v", fb, err)
	}
	if got := seqsOf(fb); got[0] != 0 || got[1] != head {
		t.Errorf("credited to %v, want the start and record %d", got, head)
	}
	// The start, and the two contents; a few more at most where a
	// window ends.
	if got, most := b.reads.Load(), int64(3+2*(flips/prefetchWindow+1)); got > most {
		t.Errorf("%d versions read for two contents over %d edits, want at most %d", got, flips, most)
	}
}

// TestStateShows: StateShows answers as StateFiles does, state by
// state, from one replay; shows agrees with diskFiles on conflicts.
func TestStateShows(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := gittest.Init(t)
	r.Write("dir/file", "one\n", 0o644)
	r.Write("keep.txt", "k\n", 0o644)
	r.Commit("first")
	_, wt, dir := threadWith(t, e, r.Dir)
	step := func(f func()) {
		f()
		doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	}
	step(func() { write(t, dir, "dir/file", "two\n", 0o644) })
	step(func() { os.Remove(filepath.Join(dir, "dir/file")) })
	step(func() { write(t, dir, "dir/file", "three\n", 0o644) })
	step(func() { os.Rename(filepath.Join(dir, "dir/file"), filepath.Join(dir, "dir/moved")) })
	step(func() {
		os.RemoveAll(filepath.Join(dir, "dir"))
		write(t, dir, "dir", "a file now\n", 0o644)
	})
	head := lastSeq(t, e, wt)
	if head < 5 {
		t.Fatalf("head %d", head)
	}
	var all []int64
	for i := int64(0); i <= head; i++ {
		all = append(all, i, i) // repeats are allowed
	}
	for _, p := range []string{"dir/file", "dir/moved", "dir", "keep.txt", "nope", "keep.txt/below"} {
		got, err := e.StateShows(ctx, wt, p, all)
		if err != nil {
			t.Fatal(err)
		}
		changes := 0
		for k, seq := range all {
			files, _, err := e.StateFiles(StateRef{Worktree: wt, Seq: seq})
			if err != nil {
				t.Fatal(err)
			}
			if _, want := files[p]; got[k] != want {
				t.Errorf("%s at record %d: shown %v, want %v", p, seq, got[k], want)
			}
			if k > 0 && got[k] != got[k-1] {
				changes++
			}
		}
		if p == "dir/file" && changes < 3 {
			t.Errorf("dir/file came and went %d times", changes)
		}
	}
	// A subset, and the edges.
	if got, err := e.StateShows(ctx, wt, "dir/file", []int64{1, head}); err != nil || !slices.Equal(got, []bool{true, false}) {
		t.Errorf("a subset: %v %v", got, err)
	}
	if got, err := e.StateShows(ctx, wt, "dir/file", nil); err != nil || len(got) != 0 {
		t.Errorf("no records: %v %v", got, err)
	}
	if _, err := e.StateShows(ctx, wt, "dir/file", []int64{head + 1}); err == nil {
		t.Error("a record past the head didn't fail")
	}
	if _, err := e.StateShows(ctx, wt, "dir/file", []int64{2, 1}); err == nil {
		t.Error("records out of order didn't fail")
	}
	done, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := e.StateShows(done, wt, "dir/file", []int64{head}); err == nil {
		t.Error("a context that is done didn't stop it")
	}

	// Conflicts: the disk form of the one at or above the path.
	f := func(h string) *Entry { ent := File(ModeFile, h); return &ent }
	tree := Tree(Manifest{"a": *f("h1"), "sub/b": *f("h2")})
	m := Manifest{
		"plain":     *f("h0"),
		"text":      {Type: TypeConflict, Kind: ConflictText, Base: f("b"), Ours: f("o"), Theirs: f("t"), Merged: "m"},
		"gone":      {Type: TypeConflict, Kind: ConflictModifyDelete, Base: f("b"), Theirs: f("t")},
		"folder":    {Type: TypeConflict, Kind: ConflictType, Ours: &tree, Theirs: f("t")},
		"theirtree": {Type: TypeConflict, Kind: ConflictType, Ours: f("o"), Theirs: &tree},
	}
	files, _ := diskFiles(m)
	for _, p := range []string{"plain", "plain/x", "text", "text/x", "gone", "folder", "folder/a", "folder/sub", "folder/sub/b", "folder/c",
		"theirtree", "theirtree/a", "none", ".pairtree/conflicts/theirtree/a"} {
		if _, want := files[p]; shows(m, p) != want {
			t.Errorf("shows(%q) = %v, want %v", p, !want, want)
		}
	}
	if !shows(m, "folder/sub/b") || shows(m, "folder") || !shows(m, "theirtree") || shows(m, "gone") {
		t.Error(fmt.Sprint("the conflicts' disk forms aren't what the test expects: ", files))
	}
}

// TestBlameForkChainReadsOnce: a file no fork of a chain changed is read
// once for the chain, and not held after the blame.
func TestBlameForkChainReadsOnce(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := gittest.Init(t)
	r.Write("f.txt", "x\n", 0o644)
	r.Commit("first")
	thread, wt, dir := threadWith(t, e, r.Dir)
	write(t, dir, "f.txt", "x\ny\n", 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	for range 6 {
		f := fork(t, e, thread, ForkOptions{})
		thread = f.Thread.ID
		wt, _ = forkedWorktree(t, e, f)
	}
	b := e.newBlamer(ctx)
	fb, err := b.at(wt, 0, "f.txt")
	if err != nil || fb == nil || len(fb.lines) != 2 || fb.attrs[1].o.edit == nil {
		t.Fatalf("the last fork's blame: %+v, %v", fb, err)
	}
	if n := b.reads.Load(); n > 2 {
		t.Errorf("%d versions read for a file two versions long", n)
	}
	if len(b.lines) > 0 || len(b.need) > 0 {
		t.Errorf("%d versions' lines held after the blame, %d counted", len(b.lines), len(b.need))
	}
}
