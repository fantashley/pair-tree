package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ownerWrite writes a file in the scene's checkout and syncs it, as the
// owner's edit, and returns its record.
func (sc *undoScene) ownerWrite(t *testing.T, p, data string) int64 {
	t.Helper()
	write(t, sc.dir, p, data, 0o644)
	doSync(t, sc.e, sc.dir, SyncOptions{Author: "Ann"})
	return sc.e.lastEditOf(t, sc.wt, p)
}

// blameEdits returns, per line of the file, the record that wrote it (0
// for a line without one).
func (sc *undoScene) blameEdits(t *testing.T, p string) []int64 {
	t.Helper()
	b, err := sc.e.Blame(context.Background(), sc.dir+"/"+p, BlameOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var out []int64
	for _, l := range b.Lines {
		if l.Edit == nil {
			out = append(out, 0)
		} else {
			out = append(out, l.Edit.Seq)
		}
	}
	return out
}

// TestUndoReplaysLaterChange: a later change by the owner to another
// part of the file is kept, the guest's undone; blame credits each line
// to its writer; running it again does nothing.
func TestUndoReplaysLaterChange(t *testing.T) {
	sc := newUndoScene(t)
	created := sc.ownerWrite(t, "f.txt", "a\nb\nc\nd\ne\nf\ng\n")
	sc.guestEdits(t, guestOp{path: "f.txt", data: text("A\nb\nc\nd\ne\nf\ng\n")})
	owner := sc.ownerWrite(t, "f.txt", "A\nb\nc\nd\ne\nf\nG\n")

	u := sc.undo(t, UndoOptions{})
	if len(u.Refused) > 0 || len(u.Edits) != 1 || !slices.Equal(u.Replayed, []string{"f.txt"}) {
		t.Fatalf("undo: %+v", u)
	}
	if got := read(t, sc.dir, "f.txt"); got != "a\nb\nc\nd\ne\nf\nG\n" {
		t.Fatalf("f.txt: %q", got)
	}
	want := []int64{created, created, created, created, created, created, owner}
	if got := sc.blameEdits(t, "f.txt"); !slices.Equal(got, want) {
		t.Fatalf("blame %v, want %v", got, want)
	}

	seq := sc.seq(t)
	if again := sc.undo(t, UndoOptions{}); len(again.Refused) > 0 || again.Batch != "" || sc.seq(t) != seq {
		t.Fatalf("again: %+v", again)
	}
}

// TestUndoReplayKeepsLaterWrites: the owner wrote the file back and then
// to the guest's version again: replaying both keeps the owner's last
// write, so nothing is undone; and interleaved guest edits are all
// skipped in one replay.
func TestUndoReplayKeepsLaterWrites(t *testing.T) {
	t.Run("same result", func(t *testing.T) {
		sc := newUndoScene(t)
		sc.guestEdits(t, guestOp{path: "mod.txt", data: text("guest\n")})
		sc.ownerWrite(t, "mod.txt", "one\n")
		sc.ownerWrite(t, "mod.txt", "guest\n")
		seq := sc.seq(t)
		if u := sc.undo(t, UndoOptions{}); len(u.Refused) > 0 || u.Batch != "" || sc.seq(t) != seq {
			t.Fatalf("undo: %+v", u)
		}
		if got := read(t, sc.dir, "mod.txt"); got != "guest\n" {
			t.Fatalf("mod.txt: %q", got)
		}
	})
	t.Run("interleaved", func(t *testing.T) {
		sc := newUndoScene(t)
		sc.ownerWrite(t, "f.txt", "a\nb\nc\nd\ne\nf\ng\nh\ni\n")
		sc.guestEdits(t, guestOp{path: "f.txt", data: text("A\nb\nc\nd\ne\nf\ng\nh\ni\n")})
		sc.ownerWrite(t, "f.txt", "A\nb\nc\nd\ne\nf\ng\nh\nI\n")
		sc.guestEdits(t, guestOp{path: "f.txt", data: text("A\nb\nc\nd\nE\nf\ng\nh\nI\n")})
		u := sc.undo(t, UndoOptions{})
		if len(u.Refused) > 0 || len(u.Undone) != 2 || len(u.Edits) != 1 {
			t.Fatalf("undo: %+v", u)
		}
		if got := read(t, sc.dir, "f.txt"); got != "a\nb\nc\nd\ne\nf\ng\nh\nI\n" {
			t.Fatalf("f.txt: %q", got)
		}
	})
}

// TestUndoReplayRefused: a later change that can't be kept without the
// guest's (overlapping lines, a delete of the file, a mode the owner set
// differently) refuses, recording nothing in the worktree.
func TestUndoReplayRefused(t *testing.T) {
	for _, c := range []struct {
		name string
		then func(sc *undoScene, t *testing.T)
	}{
		{"overlap", func(sc *undoScene, t *testing.T) { sc.ownerWrite(t, "mod.txt", "guest, then owner\n") }},
		{"delete", func(sc *undoScene, t *testing.T) {
			remove(t, sc.dir, "mod.txt")
			doSync(t, sc.e, sc.dir, SyncOptions{Author: "Ann"})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			sc := newUndoScene(t)
			sc.guestEdits(t, guestOp{path: "mod.txt", data: text("guest\n")}, guestOp{path: "new.txt", data: text("new\n")})
			c.then(sc, t)
			seq := sc.seq(t)
			u := sc.undo(t, UndoOptions{})
			if len(u.Refused) != 1 || u.Refused[0].Path != "mod.txt" || !strings.Contains(u.Refused[0].Reason, "can't be kept") ||
				u.Batch != "" || sc.seq(t) != seq || !onDisk(sc.dir, "new.txt") {
				t.Fatalf("undo: %+v", u)
			}
		})
	}
}

// TestUndoReplayBlameIndependentRestore: the guest deleted two lines and
// the owner put one back; the undo's result is the file as it was, but
// the line the owner put back stays the owner's.
func TestUndoReplayBlameIndependentRestore(t *testing.T) {
	sc := newUndoScene(t)
	created := sc.ownerWrite(t, "f.txt", "a\nb\nc\nd\ne\n")
	sc.guestEdits(t, guestOp{path: "f.txt", data: text("a\nc\ne\n")})
	owner := sc.ownerWrite(t, "f.txt", "a\nb\nc\ne\n")
	u := sc.undo(t, UndoOptions{})
	if len(u.Refused) > 0 || len(u.Edits) != 1 || u.Edits[0].Src == nil {
		t.Fatalf("undo: %+v", u)
	}
	if got := read(t, sc.dir, "f.txt"); got != "a\nb\nc\nd\ne\n" {
		t.Fatalf("f.txt: %q", got)
	}
	want := []int64{created, owner, created, created, created}
	if got := sc.blameEdits(t, "f.txt"); !slices.Equal(got, want) {
		t.Fatalf("blame %v, want %v", got, want)
	}
}

// TestUndoReplayAfterUndo: an earlier undo pair inside the replayed
// range is history like any other edit.
func TestUndoReplayAfterUndo(t *testing.T) {
	sc := newUndoScene(t)
	ctx := context.Background()
	sc.ownerWrite(t, "f.txt", "a\nb\nc\nd\ne\nf\ng\n")
	sc.guestEdits(t, guestOp{path: "f.txt", data: text("A\nb\nc\nd\ne\nf\ng\n")})
	first := sc.e.lastEditOf(t, sc.wt, "f.txt")
	sc.guestEdits(t, guestOp{path: "f.txt", data: text("A\nb\nc\nd\ne\nf\nG\n")})
	second := sc.e.lastEditOf(t, sc.wt, "f.txt")
	// Undo the second only, then the first.
	if u := sc.undo(t, UndoOptions{Worktree: sc.wt, Edits: []int64{second}}); len(u.Refused) > 0 || len(u.Edits) != 1 {
		t.Fatalf("undo second: %+v", u)
	}
	if got := read(t, sc.dir, "f.txt"); got != "A\nb\nc\nd\ne\nf\ng\n" {
		t.Fatalf("after the first undo: %q", got)
	}
	res, err := sc.e.UndoGuestEdits(ctx, sc.guest, UndoOptions{Worktree: sc.wt, Edits: []int64{first}, Author: "Ann"})
	if err != nil || res.Refused() {
		t.Fatalf("undo first: %+v %v", res, err)
	}
	if got := read(t, sc.dir, "f.txt"); got != "a\nb\nc\nd\ne\nf\ng\n" {
		t.Fatalf("after both: %q", got)
	}
}

// TestUndoReplayInterrupted stops a replaying undo before each of its
// steps in turn (its syncs' included), then runs it again: it ends as an
// uninterrupted one does, with one undo edit and the owner's change.
func TestUndoReplayInterrupted(t *testing.T) {
	for k := 1; ; k++ {
		done := false
		t.Run(strconv.Itoa(k), func(t *testing.T) {
			sc := newUndoScene(t)
			sc.ownerWrite(t, "f.txt", "a\nb\nc\nd\ne\nf\ng\n")
			sc.guestEdits(t, guestOp{path: "f.txt", data: text("A\nb\nc\nd\ne\nf\ng\n")})
			sc.ownerWrite(t, "f.txt", "A\nb\nc\nd\ne\nf\nG\n")
			hook, seen, at := crashAt(k)
			sc.e.step = func(name string) error {
				if strings.HasPrefix(name, "undo-") || name == "pending" || name == "head" || name == "install" {
					return hook(name)
				}
				return nil
			}
			_, err := sc.e.UndoGuestEdits(context.Background(), sc.guest, UndoOptions{Author: "Ann"})
			sc.e.step = nil
			if *seen < k {
				done = true
				if err != nil {
					t.Fatal(err)
				}
			} else {
				if !errors.Is(err, errCrash) {
					t.Fatalf("stopped at %s: %v", *at, err)
				}
				t.Logf("stopped before %s", *at)
				if u := sc.undo(t, UndoOptions{}); len(u.Refused) > 0 {
					t.Fatalf("again: %+v", u)
				}
			}
			if got := read(t, sc.dir, "f.txt"); got != "a\nb\nc\nd\ne\nf\nG\n" {
				t.Fatalf("f.txt: %q", got)
			}
			lg, err := sc.e.readWorktreeLog(sc.wt)
			if err != nil {
				t.Fatal(err)
			}
			undos := 0
			for _, r := range lg.recs {
				if r.edit != nil && len(r.edit.Undo) > 0 {
					undos++
				}
			}
			if undos != 1 {
				t.Fatalf("%d undo edits, want 1", undos)
			}
		})
		if done || k > 100 {
			break
		}
	}
}

// TestSharedForkAt: a shared fork at an earlier event copies the
// conversation up to it, shares the files as they are now, and ends its
// copies with a note listing what changed since; at the last event it
// adds none.
func TestSharedForkAt(t *testing.T) {
	sc := newUndoScene(t)
	ctx := context.Background()
	e := sc.e
	first := appendMsg(t, e, sc.owner, MessageOptions{Role: RoleUser, Author: "Ann", Text: "first", Sync: true}).Event.Seq
	write(t, sc.dir, "later.txt", "later\n", 0o644)
	last := appendMsg(t, e, sc.owner, MessageOptions{Role: RoleUser, Author: "Ann", Text: "second", Sync: true}).Event.Seq

	f, err := e.ForkThread(ctx, sc.owner, ForkOptions{Share: true, At: &first, Author: "Ann"})
	if err != nil {
		t.Fatal(err)
	}
	if f.Thread.Parent.Event != first || !slices.Equal(f.Thread.Shares, []string{sc.wt}) || len(f.Worktrees) != 0 {
		t.Fatalf("fork: %+v %+v", f, f.Thread)
	}
	events, err := e.Events(f.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(events)) != first+1 {
		t.Fatalf("%d events, want %d", len(events), first+1)
	}
	note := events[len(events)-1]
	if note.Seq != first+1 || note.Role != RoleSystem || note.Author != "pair-tree" || len(note.Heads) != 0 ||
		!strings.Contains(note.Text, "later.txt") || !strings.Contains(note.Text, "#"+strconv.FormatInt(first, 10)) {
		t.Fatalf("note %+v", note)
	}
	for _, ev := range events[:len(events)-1] {
		if len(ev.Heads) != 0 || ev.Head != nil || ev.Seq > first {
			t.Fatalf("copied event %+v", ev)
		}
	}
	// The fork's sessions work on today's files: a claim works.
	if _, err := e.ClaimCheckout(ctx, f.Thread.ID, sc.dir); err != nil {
		t.Fatal(err)
	}

	g, err := e.ForkThread(ctx, sc.owner, ForkOptions{Share: true, At: &last})
	if err != nil {
		t.Fatal(err)
	}
	if events, err := e.Events(g.Thread.ID); err != nil || int64(len(events)) != last || events[len(events)-1].Role == RoleSystem {
		t.Fatalf("at the last event: %+v %v", events, err)
	}
	// A share the thread didn't own then is named, without reading its
	// head: one deleted meanwhile doesn't fail the fork.
	owned, err := e.Events(sc.owner)
	if err != nil {
		t.Fatal(err)
	}
	gone := "wt_aaaaaaaaaaaa"
	if note, err := e.sharedForkNote(sc.owner, first, owned, []string{gone}); err != nil || !strings.Contains(note, "Worktree "+gone+" wasn't") {
		t.Fatalf("note for a share not owned then: %q %v", note, err)
	}
}

// TestSharedForkAtInterrupted stops a shared fork at an earlier event
// before each of its steps in turn: before its thread.json nothing is
// made; after it, a thread without its events, which delete removes;
// then forking again makes it whole.
func TestSharedForkAtInterrupted(t *testing.T) {
	for k := 1; ; k++ {
		done := false
		t.Run(strconv.Itoa(k), func(t *testing.T) {
			sc := newUndoScene(t)
			ctx := context.Background()
			e := sc.e
			first := appendMsg(t, e, sc.owner, MessageOptions{Role: RoleUser, Author: "Ann", Text: "first", Sync: true}).Event.Seq
			write(t, sc.dir, "later.txt", "later\n", 0o644)
			appendMsg(t, e, sc.owner, MessageOptions{Role: RoleUser, Author: "Ann", Text: "second"})
			before, err := e.ListThreads(false)
			if err != nil {
				t.Fatal(err)
			}
			hook, seen, at := crashAt(k)
			e.step = func(name string) error {
				// The syncs before it report failures, not stop it:
				// TestSyncInterrupted covers them.
				if strings.HasPrefix(name, "fork-") {
					return hook(name)
				}
				return nil
			}
			f, err := e.ForkThread(ctx, sc.owner, ForkOptions{Share: true, At: &first, Author: "Ann"})
			e.step = nil
			if *seen < k {
				done = true
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, errCrash) {
				t.Fatalf("stopped at %s: %v", *at, err)
			}
			t.Logf("stopped before %s", *at)
			after, err := e.ListThreads(false)
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case len(after) == len(before):
			case len(after) == len(before)+1 && f != nil && f.Thread != nil:
				if events, err := e.Events(f.Thread.ID); err != nil || len(events) != 0 {
					t.Fatalf("an interrupted fork with events: %+v %v", events, err)
				}
				if _, err := e.DeleteThread(ctx, f.Thread.ID, true); err != nil {
					t.Fatal(err)
				}
			default:
				t.Fatalf("threads before %d, after %d, fork %+v", len(before), len(after), f)
			}
			g, err := e.ForkThread(ctx, sc.owner, ForkOptions{Share: true, At: &first, Author: "Ann"})
			if err != nil {
				t.Fatal(err)
			}
			events, err := e.Events(g.Thread.ID)
			if err != nil || int64(len(events)) != first+1 || !strings.Contains(events[len(events)-1].Text, "later.txt") {
				t.Fatalf("forked again: %+v %v", events, err)
			}
		})
		if done || k > 100 {
			break
		}
	}
}

// TestUndoReplaySkipsPairs: an undo pair wholly inside the replayed
// range cancels out and is skipped whole; one undoing edits on both
// sides of the range's start is refused.
func TestUndoReplaySkipsPairs(t *testing.T) {
	t.Run("inside", func(t *testing.T) {
		sc := newUndoScene(t)
		sc.guestEdits(t, guestOp{path: "mod.txt", data: text("B\n")})
		first := sc.e.lastEditOf(t, sc.wt, "mod.txt")
		sc.guestEdits(t, guestOp{path: "mod.txt", data: text("one\n")})
		second := sc.e.lastEditOf(t, sc.wt, "mod.txt")
		if u := sc.undo(t, UndoOptions{Worktree: sc.wt, Edits: []int64{second}}); len(u.Refused) > 0 || len(u.Edits) != 1 {
			t.Fatalf("undo second: %+v", u)
		}
		if got := read(t, sc.dir, "mod.txt"); got != "B\n" {
			t.Fatalf("after undoing the second: %q", got)
		}
		if u := sc.undo(t, UndoOptions{Worktree: sc.wt, Edits: []int64{first}}); len(u.Refused) > 0 || len(u.Edits) != 1 {
			t.Fatalf("undo first: %+v", u)
		}
		if got := read(t, sc.dir, "mod.txt"); got != "one\n" {
			t.Fatalf("after undoing both: %q", got)
		}
	})
	t.Run("straddling", func(t *testing.T) {
		sc := newUndoScene(t)
		sc.ownerWrite(t, "f.txt", "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\n")
		var seqs []int64
		for _, data := range []string{"A\nb\nc\nd\ne\nf\ng\nh\ni\nj\n", "A\nb\nc\nd\nE\nf\ng\nh\ni\nj\n", "A\nb\nc\nd\nE\nf\ng\nh\ni\nJ\n"} {
			sc.guestEdits(t, guestOp{path: "f.txt", data: text(data)})
			seqs = append(seqs, sc.e.lastEditOf(t, sc.wt, "f.txt"))
		}
		if u := sc.undo(t, UndoOptions{Worktree: sc.wt, Edits: []int64{seqs[0], seqs[2]}}); len(u.Refused) > 0 || !slices.Equal(u.Replayed, []string{"f.txt"}) {
			t.Fatalf("undo first and last: %+v", u)
		}
		if got := read(t, sc.dir, "f.txt"); got != "a\nb\nc\nd\nE\nf\ng\nh\ni\nj\n" {
			t.Fatalf("f.txt: %q", got)
		}
		u := sc.undo(t, UndoOptions{Worktree: sc.wt, Edits: []int64{seqs[1]}})
		if len(u.Refused) != 1 || !strings.Contains(u.Refused[0].Reason, "both before and after") || u.Batch != "" {
			t.Fatalf("undo the middle: %+v", u)
		}
	})
}

// TestUndoReplayRefusesRename: a later rename of the path could carry
// the guest's content elsewhere: refused.
func TestUndoReplayRefusesRename(t *testing.T) {
	sc := newUndoScene(t)
	sc.guestEdits(t, guestOp{path: "made.txt", data: text("made by the guest\n")})
	if err := os.Rename(filepath.Join(sc.dir, "made.txt"), filepath.Join(sc.dir, "moved.txt")); err != nil {
		t.Fatal(err)
	}
	doSync(t, sc.e, sc.dir, SyncOptions{Author: "Ann"})
	u := sc.undo(t, UndoOptions{})
	if len(u.Refused) != 1 || !strings.Contains(u.Refused[0].Reason, "rename") || u.Batch != "" || read(t, sc.dir, "moved.txt") != "made by the guest\n" {
		t.Fatalf("undo: %+v", u)
	}
}

// TestUndoReplayBlameSkipped: a line the replaced version credits to an
// edit the undo skipped (the guest wrote it back) is credited to its
// first author, not to that edit.
func TestUndoReplayBlameSkipped(t *testing.T) {
	sc := newUndoScene(t)
	created := sc.ownerWrite(t, "f.txt", "x\n1\n2\n3\n4\n5\n6\ny\n")
	sc.guestEdits(t, guestOp{path: "f.txt", data: text("X\n1\n2\n3\n4\n5\n6\nY\n")})
	owner := sc.ownerWrite(t, "f.txt", "X\n1\n2\n3\nz\n4\n5\n6\nY\n")
	sc.guestEdits(t, guestOp{path: "f.txt", data: text("x\n1\n2\n3\nz\n4\n5\n6\nY\n")})
	u := sc.undo(t, UndoOptions{})
	if len(u.Refused) > 0 || len(u.Undone) != 2 || len(u.Edits) != 1 {
		t.Fatalf("undo: %+v", u)
	}
	if got := read(t, sc.dir, "f.txt"); got != "x\n1\n2\n3\nz\n4\n5\n6\ny\n" {
		t.Fatalf("f.txt: %q", got)
	}
	want := []int64{created, created, created, created, owner, created, created, created, created}
	if got := sc.blameEdits(t, "f.txt"); !slices.Equal(got, want) {
		t.Fatalf("blame %v, want %v", got, want)
	}
}

// TestUndoReplayOtherGuestPair: another guest's undo pair inside the
// range is skipped whole too.
func TestUndoReplayOtherGuestPair(t *testing.T) {
	sc := newUndoScene(t)
	ctx := context.Background()
	sc.guestEdits(t, guestOp{path: "mod.txt", data: text("B\n")})
	other, err := sc.e.CreateThread(ctx, ThreadOptions{Title: "other guest", Prompt: "other", Author: "Ann"})
	if err != nil {
		t.Fatal(err)
	}
	mine := sc.guest
	sc.guest = other.Thread.ID
	sc.guestEdits(t, guestOp{path: "mod.txt", data: text("one\n")})
	if u := sc.undo(t, UndoOptions{}); len(u.Refused) > 0 || len(u.Edits) != 1 || read(t, sc.dir, "mod.txt") != "B\n" {
		t.Fatalf("the other guest's undo: %+v", u)
	}
	sc.guest = mine
	if u := sc.undo(t, UndoOptions{}); len(u.Refused) > 0 || len(u.Edits) != 1 {
		t.Fatalf("undo: %+v", u)
	}
	if got := read(t, sc.dir, "mod.txt"); got != "one\n" {
		t.Fatalf("mod.txt: %q", got)
	}
}

// TestUndoReplayRevert: a revert of the worktree after the guest's
// edit refuses a replay, whether it wrote the path, another path, or
// nothing at all.
func TestUndoReplayRevert(t *testing.T) {
	cases := []struct {
		name   string
		other  bool // the owner changes another file between
		write  bool // the owner changes the guest's file between
		former bool // the reverting owner hands the worktree on after
	}{
		{"this path", false, true, false},
		{"another path", true, false, false},
		{"nothing written", false, false, false},
		{"former owner", false, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sc := newUndoScene(t)
			ctx := context.Background()
			sc.ownerWrite(t, "f.txt", "x\n1\n2\n3\n4\n5\n6\ny\n")
			sc.guestEdits(t, guestOp{path: "f.txt", data: text("X\n1\n2\n3\n4\n5\n6\nY\n")})
			ap := appendMsg(t, sc.e, sc.owner, MessageOptions{Role: RoleUser, Author: "Ann", Text: "with the guest's", Sync: true})
			if c.write {
				sc.ownerWrite(t, "f.txt", "x\n1\n2\n3\n4\n5\n6\nY\n")
			}
			if c.other {
				sc.ownerWrite(t, "other.txt", "other\n")
			}
			appendMsg(t, sc.e, sc.owner, MessageOptions{Role: RoleUser, Author: "Ann", Text: "owner's", Sync: true})
			if _, err := sc.e.Revert(ctx, sc.owner, RevertOptions{To: &ap.Event.Seq, Author: "Ann"}); err != nil {
				t.Fatal(err)
			}
			if c.former {
				if _, _, err := sc.e.Detach(ctx, sc.wt, sc.owner); err != nil {
					t.Fatal(err)
				}
				next, err := sc.e.CreateThread(ctx, ThreadOptions{Title: "next", Prompt: "next", Author: "Ann", Worktree: sc.wt})
				if err != nil {
					t.Fatal(err)
				}
				sc.owner = next.Thread.ID
			}
			// A later owner change makes the undo a replay.
			sc.ownerWrite(t, "f.txt", "X\n1\n2\n3\nz\n4\n5\n6\nY\n")
			u := sc.undo(t, UndoOptions{})
			if len(u.Refused) != 1 || !strings.Contains(u.Refused[0].Reason, "revert") || u.Batch != "" {
				t.Fatalf("undo: %+v", u)
			}
			if got := read(t, sc.dir, "f.txt"); got != "X\n1\n2\n3\nz\n4\n5\n6\nY\n" {
				t.Fatalf("f.txt: %q", got)
			}
		})
	}
}

// TestUndoRevertedDirect: a revert that wrote nothing can still mean
// the path's state without the guest's edit isn't its state before it,
// so even an undo with nothing to replay is refused.
func TestUndoRevertedDirect(t *testing.T) {
	sc := newUndoScene(t)
	ctx := context.Background()
	sc.ownerWrite(t, "f.txt", "B\n")
	ap := appendMsg(t, sc.e, sc.owner, MessageOptions{Role: RoleUser, Author: "Ann", Text: "B", Sync: true})
	sc.ownerWrite(t, "f.txt", "C\n")
	sc.guestEdits(t, guestOp{path: "f.txt", data: text("B\n")})
	appendMsg(t, sc.e, sc.owner, MessageOptions{Role: RoleUser, Author: "Ann", Text: "after", Sync: true})
	r, err := sc.e.Revert(ctx, sc.owner, RevertOptions{To: &ap.Event.Seq, Author: "Ann"})
	if err != nil {
		t.Fatal(err)
	}
	if n := r.Edits[sc.wt]; n != 0 {
		t.Fatalf("the revert wrote %d edits", n)
	}
	if w, err := sc.e.Worktree(sc.wt); err != nil || len(w.Reverts) != 1 {
		t.Fatalf("worktree after the revert: %+v, %v", w, err)
	}
	// The reverting thread hands the worktree on and is deleted: the
	// worktree still knows.
	if _, _, err := sc.e.Detach(ctx, sc.wt, sc.owner); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.e.CreateThread(ctx, ThreadOptions{Title: "next", Prompt: "next", Author: "Ann", Worktree: sc.wt}); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.e.DeleteThread(ctx, sc.owner, true); err != nil {
		t.Fatal(err)
	}
	u := sc.undo(t, UndoOptions{})
	if len(u.Refused) != 1 || !strings.Contains(u.Refused[0].Reason, "reverted") || u.Batch != "" || read(t, sc.dir, "f.txt") != "B\n" {
		t.Fatalf("undo: %+v", u)
	}
}

// TestRevertRecordsReverted: a revert marks the worktrees it restored
// (with or without edits), also when it is interrupted and resumed.
func TestRevertRecordsReverted(t *testing.T) {
	for _, step := range []string{"revert-unreserve", "revert-clear"} {
		t.Run(step, func(t *testing.T) {
			sc := newUndoScene(t)
			ctx := context.Background()
			ap := appendMsg(t, sc.e, sc.owner, MessageOptions{Role: RoleUser, Author: "Ann", Text: "here", Sync: true})
			sc.guestEdits(t, guestOp{path: "mod.txt", data: text("B\n")})
			sc.e.step = func(name string) error {
				if name == step {
					return errCrash
				}
				return nil
			}
			if _, err := sc.e.Revert(ctx, sc.owner, RevertOptions{To: &ap.Event.Seq, Author: "Ann"}); !errors.Is(err, errCrash) {
				t.Fatalf("revert: %v", err)
			}
			sc.e.step = nil
			if _, err := sc.e.Revert(ctx, sc.owner, RevertOptions{Author: "Ann"}); err != nil {
				t.Fatal(err)
			}
			head, err := sc.e.Head(sc.wt)
			if err != nil {
				t.Fatal(err)
			}
			w, err := sc.e.Worktree(sc.wt)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(w.Reverts, []int64{head.Seq}) || w.ReservedBy != "" {
				t.Fatalf("reverts %v (head %d), reserved by %q", w.Reverts, head.Seq, w.ReservedBy)
			}
			u := sc.undo(t, UndoOptions{})
			if len(u.Refused) != 1 || !strings.Contains(u.Refused[0].Reason, "reverted") {
				t.Fatalf("undo: %+v", u)
			}
		})
	}
}

// TestSharedForkAtBadEvent: an event the thread doesn't have is refused
// before anything is synced.
func TestSharedForkAtBadEvent(t *testing.T) {
	sc := newUndoScene(t)
	ctx := context.Background()
	before, err := sc.e.Head(sc.wt)
	if err != nil {
		t.Fatal(err)
	}
	write(t, sc.dir, "pending.txt", "pending\n", 0o644)
	for _, bad := range []int64{-1, 1000} {
		if _, err := sc.e.ForkThread(ctx, sc.owner, ForkOptions{Share: true, At: &bad, Author: "Ann"}); err == nil || !strings.Contains(err.Error(), "has no event") {
			t.Fatalf("fork --at %d: %v", bad, err)
		}
	}
	after, err := sc.e.Head(sc.wt)
	if err != nil {
		t.Fatal(err)
	}
	if after.Seq != before.Seq {
		t.Fatalf("head moved from %d to %d", before.Seq, after.Seq)
	}
}

// TestUndoReplayBlameNoOp: a later change that only put back what the
// guest removed is a no-op without the guest's edits, so the lines are
// credited to their first author, not to it.
func TestUndoReplayBlameNoOp(t *testing.T) {
	sc := newUndoScene(t)
	created := sc.ownerWrite(t, "f.txt", "a\nb\n1\n2\n3\n4\n5\n6\nc\nd\ne\n")
	sc.guestEdits(t, guestOp{path: "f.txt", data: text("a\n1\n2\n3\n4\n5\n6\nc\ne\n")})
	sc.ownerWrite(t, "f.txt", "a\nb\n1\n2\n3\n4\n5\n6\nc\ne\n")
	sc.guestEdits(t, guestOp{path: "f.txt", data: text("a\n1\n2\n3\n4\n5\n6\nc\ne\n")})
	u := sc.undo(t, UndoOptions{})
	if len(u.Refused) > 0 || len(u.Edits) != 1 {
		t.Fatalf("undo: %+v", u)
	}
	if got := read(t, sc.dir, "f.txt"); got != "a\nb\n1\n2\n3\n4\n5\n6\nc\nd\ne\n" {
		t.Fatalf("f.txt: %q", got)
	}
	for i, got := range sc.blameEdits(t, "f.txt") {
		if got != created {
			t.Fatalf("line %d credited to record %d, want %d", i+1, got, created)
		}
	}
}

// TestUndoRevertedByEvent: without Worktree.Reverts (a revert recorded
// before it, or on another machine), the revert event's head for the
// worktree places the revert in its log, whatever the clocks say.
func TestUndoRevertedByEvent(t *testing.T) {
	sc := newUndoScene(t)
	ctx := context.Background()
	sc.ownerWrite(t, "f.txt", "B\n")
	ap := appendMsg(t, sc.e, sc.owner, MessageOptions{Role: RoleUser, Author: "Ann", Text: "B", Sync: true})
	sc.ownerWrite(t, "f.txt", "C\n")
	// The guest's edit is stamped an hour in the future.
	now := sc.e.Now
	sc.e.Now = func() time.Time { return time.Now().Add(time.Hour) }
	sc.guestEdits(t, guestOp{path: "f.txt", data: text("B\n")})
	sc.e.Now = now
	appendMsg(t, sc.e, sc.owner, MessageOptions{Role: RoleUser, Author: "Ann", Text: "after", Sync: true})
	if _, err := sc.e.Revert(ctx, sc.owner, RevertOptions{To: &ap.Event.Seq, Author: "Ann"}); err != nil {
		t.Fatal(err)
	}
	w, err := sc.e.Worktree(sc.wt)
	if err != nil {
		t.Fatal(err)
	}
	w.Reverts = nil
	path, err := sc.e.worktreePath(sc.wt, WorktreeFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := sc.e.s.WriteJSON(path, w); err != nil {
		t.Fatal(err)
	}
	u := sc.undo(t, UndoOptions{})
	if len(u.Refused) != 1 || !strings.Contains(u.Refused[0].Reason, "reverted") || u.Batch != "" {
		t.Fatalf("undo: %+v", u)
	}
}
