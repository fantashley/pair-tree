package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/store"
)

// undoScene is a worktree with a checkout, owned by one thread, and a
// second thread that records guest edits there.
type undoScene struct {
	e            *Engine
	wt, dir      string
	owner, guest string
}

func newUndoScene(t *testing.T) *undoScene {
	t.Helper()
	ctx := context.Background()
	e := newEngine(t)
	r := syncRepo(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	sc := &undoScene{e: e, wt: w.ID, dir: mount(t, e, MountOptions{Worktree: w.ID}).Path}
	o, err := e.CreateThread(ctx, ThreadOptions{Title: "owner", Worktree: w.ID})
	if err != nil {
		t.Fatal(err)
	}
	g, err := e.CreateThread(ctx, ThreadOptions{Title: "guest", Prompt: "guest prompt", Author: "Ann"})
	if err != nil {
		t.Fatal(err)
	}
	sc.owner, sc.guest = o.Thread.ID, g.Thread.ID
	return sc
}

// guestOp is one change of a guest edit batch: a write of data (nil:
// a delete) at path, or with from a rename of from to path.
type guestOp struct {
	path, from string
	data       *string
	entry      *Entry // written as it is, instead of data
	owner      bool   // the owner's edit, not the guest's
}

func text(s string) *string { return &s }

// guestEdits records the ops as one batch of guest edits of the guest
// thread, as a guest session's sync would, then syncs the checkout so
// it shows them.
func (sc *undoScene) guestEdits(t *testing.T, ops ...guestOp) {
	t.Helper()
	ctx := context.Background()
	e := sc.e
	held, err := e.s.Lock(ctx, store.WorktreeLock(sc.wt))
	if err != nil {
		t.Fatal(err)
	}
	h, err := e.Head(sc.wt)
	if err != nil {
		t.Fatal(err)
	}
	m := h.Manifest.Clone()
	blobs := e.s.NewBlobBatch(held)
	batch := store.NewID(store.PrefixBatch)
	now := e.now()
	ev := int64(1)
	seq := h.Seq
	var records []any
	for _, op := range ops {
		seq++
		ed := Edit{Seq: seq, Batch: batch, Time: now, Op: OpWrite, Path: op.path, Thread: sc.guest, Event: &ev, Guest: true,
			Author: Author{Kind: AuthorAgent, Name: "claude-code"}, Origin: OriginSync}
		if op.owner {
			ed.Thread, ed.Guest, ed.Author = sc.owner, false, Author{Kind: AuthorHuman, Name: "Ann"}
		}
		switch {
		case op.entry != nil:
			ed.Before, ed.After = entryAt(m, op.path), op.entry
		case op.from != "":
			ed.Op, ed.From = OpRename, op.from
			ed.Before = entryAt(m, op.from)
			ed.After = entryAt(m, op.from)
		case op.data == nil:
			ed.Op = OpDelete
			ed.Before = entryAt(m, op.path)
		default:
			hash, err := blobs.Put([]byte(*op.data))
			if err != nil {
				t.Fatal(err)
			}
			ent := File(ModeFile, hash)
			ed.Before, ed.After = entryAt(m, op.path), &ent
		}
		if err := m.Apply(ed); err != nil {
			t.Fatal(err)
		}
		records = append(records, &ed)
	}
	if err := blobs.Commit(); err != nil {
		t.Fatal(err)
	}
	log, err := e.s.WorktreeLog(sc.wt, EditsLog)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(held, batch, records); err != nil {
		t.Fatal(err)
	}
	held.Release()
	doSync(t, e, sc.dir, SyncOptions{Author: "Ann"})
}

func (sc *undoScene) undo(t *testing.T, opts UndoOptions) *WorktreeUndo {
	t.Helper()
	opts.Author = "Ann"
	res, err := sc.e.UndoGuestEdits(context.Background(), sc.guest, opts)
	if err != nil {
		t.Fatalf("undo: %v", err)
	}
	if len(res.Worktrees) != 1 {
		t.Fatalf("undo: %+v", res)
	}
	return &res.Worktrees[0]
}

func (sc *undoScene) seq(t *testing.T) int64 {
	t.Helper()
	h, err := sc.e.Head(sc.wt)
	if err != nil {
		t.Fatal(err)
	}
	return h.Seq
}

func onDisk(dir, p string) bool {
	_, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(p)))
	return err == nil
}

// TestUndoGuestEdits: a thread's guest edits are undone, path by path,
// leaving the owner's own edits; blame credits the restored lines to
// their first authors; running it again does nothing.
func TestUndoGuestEdits(t *testing.T) {
	sc := newUndoScene(t)
	e := sc.e
	sc.guestEdits(t, guestOp{path: "new.txt", data: text("new\n")}, guestOp{path: "mod.txt", data: text("guest\n")},
		guestOp{path: "del.txt"}, guestOp{path: "moved.txt", from: "keep.txt"})
	sc.guestEdits(t, guestOp{path: "mod.txt", data: text("guest again\n")})
	write(t, sc.dir, "dir/a", "owner\n", 0o644)
	doSync(t, e, sc.dir, SyncOptions{Author: "Ann"})

	u := sc.undo(t, UndoOptions{})
	if len(u.Refused) > 0 || u.Batch == "" || len(u.Edits) != 5 {
		t.Fatalf("undo: %+v", u)
	}
	for _, ed := range u.Edits {
		if ed.Thread != sc.guest || !ed.Guest || ed.Origin != OriginRevert || len(ed.Undo) == 0 || ed.Src == nil || ed.Author.Name != "Ann" {
			t.Fatalf("undo edit %+v", ed)
		}
	}
	if onDisk(sc.dir, "new.txt") || onDisk(sc.dir, "moved.txt") || read(t, sc.dir, "mod.txt") != "one\n" ||
		read(t, sc.dir, "del.txt") != "doomed\n" || read(t, sc.dir, "keep.txt") != "keep\n" || read(t, sc.dir, "dir/a") != "owner\n" {
		t.Fatal("the checkout doesn't show the undo")
	}
	b, err := e.Blame(context.Background(), filepath.Join(sc.dir, "mod.txt"), BlameOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Lines) != 1 || b.Lines[0].Status != BlameGitOnly {
		t.Fatalf("blame of a restored file: %+v", b.Lines)
	}

	// Again: nothing to do.
	seq := sc.seq(t)
	again := sc.undo(t, UndoOptions{})
	if len(again.Refused) > 0 || again.Batch != "" || sc.seq(t) != seq {
		t.Fatalf("again: %+v", again)
	}
}

// TestUndoRefusesLaterChange: a path someone else changed after the
// guest did isn't undone, and nothing is recorded in that worktree.
func TestUndoRefusesLaterChange(t *testing.T) {
	sc := newUndoScene(t)
	sc.guestEdits(t, guestOp{path: "mod.txt", data: text("guest\n")}, guestOp{path: "new.txt", data: text("new\n")})
	write(t, sc.dir, "mod.txt", "guest\nowner\n", 0o644)
	doSync(t, sc.e, sc.dir, SyncOptions{Author: "Ann"})
	seq := sc.seq(t)
	u := sc.undo(t, UndoOptions{})
	if len(u.Refused) != 1 || u.Refused[0].Path != "mod.txt" || u.Batch != "" || sc.seq(t) != seq || !onDisk(sc.dir, "new.txt") {
		t.Fatalf("undo: %+v", u)
	}
	res, err := sc.e.UndoGuestEdits(context.Background(), sc.guest, UndoOptions{})
	if err != nil || !res.Refused() {
		t.Fatalf("refused: %+v %v", res, err)
	}
}

// TestUndoAfterUndo: an edit undone before stays undone when the owner
// changes the path afterwards, so the guest's newer edits can be undone.
func TestUndoAfterUndo(t *testing.T) {
	sc := newUndoScene(t)
	sc.guestEdits(t, guestOp{path: "mod.txt", data: text("guest\n")})
	sc.undo(t, UndoOptions{})
	write(t, sc.dir, "mod.txt", "owner\n", 0o644)
	doSync(t, sc.e, sc.dir, SyncOptions{Author: "Ann"})
	sc.guestEdits(t, guestOp{path: "new.txt", data: text("new\n")})
	u := sc.undo(t, UndoOptions{})
	if len(u.Refused) > 0 || len(u.Edits) != 1 || onDisk(sc.dir, "new.txt") || read(t, sc.dir, "mod.txt") != "owner\n" {
		t.Fatalf("undo: %+v", u)
	}
	// Writing and undoing again passes over the undone pair.
	sc.guestEdits(t, guestOp{path: "new.txt", data: text("newer\n")})
	if u := sc.undo(t, UndoOptions{}); len(u.Refused) > 0 || len(u.Edits) != 1 || onDisk(sc.dir, "new.txt") {
		t.Fatalf("undo again: %+v", u)
	}
}

// TestUndoRewoundByRevert: an undo a later revert may have rewound is
// refused, not taken as done.
func TestUndoRewoundByRevert(t *testing.T) {
	sc := newUndoScene(t)
	ctx := context.Background()
	sc.guestEdits(t, guestOp{path: "mod.txt", data: text("guest\n")})
	ap := appendMsg(t, sc.e, sc.owner, MessageOptions{Role: RoleUser, Author: "Ann", Text: "with the guest's", Sync: true})
	sc.undo(t, UndoOptions{})
	if _, err := sc.e.Revert(ctx, sc.owner, RevertOptions{To: &ap.Event.Seq, Author: "Ann"}); err != nil {
		t.Fatal(err)
	}
	if read(t, sc.dir, "mod.txt") != "guest\n" {
		t.Fatal("the revert didn't bring the guest's edit back")
	}
	u := sc.undo(t, UndoOptions{})
	if len(u.Refused) != 1 || !strings.Contains(u.Refused[0].Reason, "revert") {
		t.Fatalf("undo: %+v", u)
	}
}

// TestUndoRenameEnds: a rename whose two ends can't both be undone is
// refused.
func TestUndoRenameEnds(t *testing.T) {
	sc := newUndoScene(t)
	sc.guestEdits(t, guestOp{path: "moved.txt", from: "keep.txt"})
	sc.guestEdits(t, guestOp{path: "keep.txt", data: text("keep\n")})
	u := sc.undo(t, UndoOptions{})
	if len(u.Refused) == 0 || u.Batch != "" || !onDisk(sc.dir, "moved.txt") {
		t.Fatalf("undo: %+v", u)
	}
}

// TestUndoNoOp: a path the guest put back records nothing.
func TestUndoNoOp(t *testing.T) {
	sc := newUndoScene(t)
	sc.guestEdits(t, guestOp{path: "mod.txt", data: text("guest\n")})
	sc.guestEdits(t, guestOp{path: "mod.txt", data: text("one\n")})
	seq := sc.seq(t)
	if u := sc.undo(t, UndoOptions{}); len(u.Refused) > 0 || u.Batch != "" || sc.seq(t) != seq {
		t.Fatalf("undo: %+v", u)
	}
}

// TestUndoCollisions: a result a checkout couldn't hold is refused.
func TestUndoCollisions(t *testing.T) {
	t.Run("folder", func(t *testing.T) {
		sc := newUndoScene(t)
		sc.guestEdits(t, guestOp{path: "del.txt"})
		write(t, sc.dir, "del.txt/inside", "owner\n", 0o644)
		doSync(t, sc.e, sc.dir, SyncOptions{Author: "Ann"})
		if u := sc.undo(t, UndoOptions{}); len(u.Refused) == 0 || u.Batch != "" {
			t.Fatalf("undo: %+v", u)
		}
	})
	t.Run("case", func(t *testing.T) {
		sc := newUndoScene(t)
		sc.guestEdits(t, guestOp{path: "mod.txt"})
		write(t, sc.dir, "MOD.txt", "owner\n", 0o644)
		doSync(t, sc.e, sc.dir, SyncOptions{Author: "Ann"})
		if u := sc.undo(t, UndoOptions{}); len(u.Refused) == 0 || u.Batch != "" {
			t.Fatalf("undo: %+v", u)
		}
	})
	t.Run("case the head had", func(t *testing.T) {
		sc := newUndoScene(t)
		if caseInsensitive(sc.dir) {
			t.Skip("the test folder's file system ignores letter case")
		}
		write(t, sc.dir, "Dir/a.txt", "a\n", 0o644)
		write(t, sc.dir, "dir/b.txt", "b\n", 0o644)
		doSync(t, sc.e, sc.dir, SyncOptions{Author: "Ann"})
		sc.guestEdits(t, guestOp{path: "Dir/a.txt", data: text("guest\n")})
		if u := sc.undo(t, UndoOptions{}); len(u.Refused) > 0 || u.Batch == "" {
			t.Fatalf("undo: %+v", u)
		}
		if got := read(t, sc.dir, "Dir/a.txt"); got != "a\n" {
			t.Errorf("Dir/a.txt: %q", got)
		}
	})
	t.Run("nested", func(t *testing.T) {
		sc := newUndoScene(t)
		sc.guestEdits(t, guestOp{path: "dir/sub/b"})
		if err := os.MkdirAll(filepath.Join(sc.dir, "dir", "sub", ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if u := sc.undo(t, UndoOptions{}); len(u.Refused) == 0 || u.Batch != "" {
			t.Fatalf("undo: %+v", u)
		}
	})
}

// TestUndoSelection: --since, --edit, and the refusals.
func TestUndoSelection(t *testing.T) {
	sc := newUndoScene(t)
	ctx := context.Background()
	sc.guestEdits(t, guestOp{path: "first.txt", data: text("1\n")})
	ap := appendMsg(t, sc.e, sc.guest, MessageOptions{Role: RoleUser, Author: "Ann", Text: "later"})
	sc.guestEdits(t, guestOp{path: "second.txt", data: text("2\n")})
	u := sc.undo(t, UndoOptions{Since: &ap.Event.Seq})
	if len(u.Edits) != 1 || u.Edits[0].Path != "second.txt" || !onDisk(sc.dir, "first.txt") {
		t.Fatalf("--since: %+v", u)
	}
	first := sc.e.lastEditOf(t, sc.wt, "first.txt")
	u = sc.undo(t, UndoOptions{Worktree: sc.wt, Edits: []int64{first}})
	if len(u.Edits) != 1 || onDisk(sc.dir, "first.txt") {
		t.Fatalf("--edit: %+v", u)
	}
	if _, err := sc.e.UndoGuestEdits(ctx, sc.guest, UndoOptions{Edits: []int64{1}}); err == nil {
		t.Fatal("--edit without --worktree")
	}
	if _, err := sc.e.UndoGuestEdits(ctx, sc.guest, UndoOptions{Worktree: sc.wt, Edits: []int64{1}, Since: &ap.Event.Seq}); err == nil || !strings.Contains(err.Error(), "--since and --edit") {
		t.Fatalf("--since with --edit: %v", err)
	}
	if _, err := sc.e.UndoGuestEdits(ctx, sc.guest, UndoOptions{Worktree: sc.wt, Edits: []int64{u.Edits[0].Seq}}); err == nil {
		t.Fatal("undid an undo edit")
	}
	if _, err := sc.e.UndoGuestEdits(ctx, sc.owner, UndoOptions{Worktree: sc.wt}); !errors.Is(err, ErrOwnWorktree) {
		t.Fatalf("own worktree: %v", err)
	}
}

// lastEditOf returns the sequence of the last edit of path in wt.
func (e *Engine) lastEditOf(t *testing.T, wt, path string) int64 {
	t.Helper()
	lg, err := e.readWorktreeLog(wt)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(lg.recs) - 1; i >= 0; i-- {
		if ed := lg.recs[i].edit; ed != nil && ed.Path == path {
			return int64(i) + 1
		}
	}
	t.Fatalf("no edit of %s", path)
	return 0
}

// TestUndoInterrupted stops the undo before each of its steps in turn
// (its syncs' included), then runs it again: it must end as an
// uninterrupted one does, with one undo batch.
func TestUndoInterrupted(t *testing.T) {
	for k := 1; ; k++ {
		done := false
		t.Run(strconv.Itoa(k), func(t *testing.T) {
			sc := newUndoScene(t)
			sc.guestEdits(t, guestOp{path: "new.txt", data: text("new\n")}, guestOp{path: "mod.txt", data: text("guest\n")})
			write(t, sc.dir, "unsynced.txt", "owner, not synced\n", 0o644)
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
				sc.undo(t, UndoOptions{})
			}
			if onDisk(sc.dir, "new.txt") || read(t, sc.dir, "mod.txt") != "one\n" || read(t, sc.dir, "unsynced.txt") != "owner, not synced\n" {
				t.Fatal("the checkout doesn't show the undo")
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
			if undos != 2 {
				t.Fatalf("%d undo edits, want 2", undos)
			}
		})
		if done || k > 100 {
			break
		}
	}
}

// TestSharedFork: a shared fork copies the conversation and no
// worktree, shares the parent's, and its revert leaves them alone.
func TestSharedFork(t *testing.T) {
	sc := newUndoScene(t)
	ctx := context.Background()
	e := sc.e
	appendMsg(t, e, sc.owner, MessageOptions{Role: RoleUser, Author: "Ann", Text: "owner's", Sync: true})
	f, err := e.ForkThread(ctx, sc.owner, ForkOptions{Share: true, Author: "Ann"})
	if err != nil {
		t.Fatal(err)
	}
	fork := f.Thread
	if len(f.Worktrees) != 0 || len(fork.Shares) != 1 || fork.Shares[0] != sc.wt || !strings.Contains(fork.Title, "shared fork") {
		t.Fatalf("fork: %+v %+v", f, fork)
	}
	events, err := e.Events(fork.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 {
		t.Fatal("no events copied")
	}
	for _, ev := range events {
		if len(ev.Heads) != 0 || ev.Head != nil {
			t.Fatalf("a copied event gives the fork a claim: %+v", ev)
		}
	}
	if owned, err := e.ListWorktrees(fork.ID); err != nil || len(owned) != 0 {
		t.Fatalf("the fork owns %+v %v", owned, err)
	}
	// A fork of the fork shares what it shares.
	ff, err := e.ForkThread(ctx, fork.ID, ForkOptions{Share: true})
	if err != nil || len(ff.Thread.Shares) != 1 || ff.Thread.Shares[0] != sc.wt {
		t.Fatalf("fork of the fork: %+v %v", ff, err)
	}

	// Claims.
	c, err := e.ClaimCheckout(ctx, fork.ID, sc.dir)
	if err != nil || c.Claim.Thread != fork.ID || c.Path != sc.dir {
		t.Fatalf("claim: %+v %v", c, err)
	}
	if got, err := e.ClaimAt(c.Claim.Checkout); err != nil || got == nil || got.Thread != fork.ID {
		t.Fatalf("claim at: %+v %v", got, err)
	}
	if _, err := e.ClaimCheckout(ctx, sc.guest, sc.dir); !errors.Is(err, ErrNotShared) {
		t.Fatalf("claim by a thread that doesn't share: %v", err)
	}
	// A checkout unregistered while the claim waited for its locks
	// (the unregister stopped before deleting its record) isn't
	// claimed.
	w, err := e.Worktree(sc.wt)
	if err != nil {
		t.Fatal(err)
	}
	wtPath, err := e.worktreePath(sc.wt, WorktreeFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.RemoveFile(mustClaimPath(t, e, c.Claim.Checkout)); err != nil {
		t.Fatal(err)
	}
	e.step = func(name string) error {
		if name == "claim-lock" {
			unlisted := *w
			unlisted.Checkouts = nil
			return e.s.WriteJSON(wtPath, &unlisted)
		}
		return nil
	}
	_, err = e.ClaimCheckout(ctx, fork.ID, sc.dir)
	e.step = nil
	if err == nil || !strings.Contains(err.Error(), "any more") {
		t.Fatalf("claim of an unlisted checkout: %v", err)
	}
	if got, err := e.ClaimAt(c.Claim.Checkout); err != nil || got != nil {
		t.Fatalf("an unlisted checkout's claim: %+v %v", got, err)
	}
	if err := e.s.WriteJSON(wtPath, w); err != nil {
		t.Fatal(err)
	}

	// Its revert leaves the shared worktree alone.
	sc.guest = fork.ID
	sc.guestEdits(t, guestOp{path: "new.txt", data: text("new\n")})
	zero := int64(0)
	res, err := e.Revert(ctx, fork.ID, RevertOptions{To: &zero, Author: "Ann"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Heads) != 0 || len(res.Guests) != 1 || !onDisk(sc.dir, "new.txt") {
		t.Fatalf("revert: %+v", res)
	}
	if o, err := e.Worktree(sc.wt); err != nil || o.Owner != sc.owner {
		t.Fatalf("owner: %+v %v", o, err)
	}
}

// TestUndoRefusals: an undo is refused while an agent's tool runs in a
// checkout, below a nested repository even for a deletion, and where it
// would bring back a conflict.
func TestUndoRefusals(t *testing.T) {
	t.Run("window", func(t *testing.T) {
		sc := newUndoScene(t)
		e := sc.e
		sc.guestEdits(t, guestOp{path: "new.txt", data: text("new\n")})
		sess := &Session{ID: "s1", Agent: "claude-code", Thread: sc.owner, Bound: e.now(), Lease: &Lease{ID: "l1", Seen: e.now()}, Started: e.now()}
		if err := e.SaveSession(sess); err != nil {
			t.Fatal(err)
		}
		saveTurn(t, e, sc.owner, &Turn{Windows: map[string]Window{
			"toolu_live": {Session: "s1", Agent: "claude-code", Tool: "Edit", Opened: e.now(), Lease: "l1"},
		}})
		seq := sc.seq(t)
		if u := sc.undo(t, UndoOptions{}); len(u.Refused) == 0 || !strings.Contains(u.Refused[0].Reason, "synced first") || u.Batch != "" || sc.seq(t) != seq || !onDisk(sc.dir, "new.txt") {
			t.Fatalf("undo: %+v", u)
		}
	})
	t.Run("nested delete", func(t *testing.T) {
		sc := newUndoScene(t)
		sc.guestEdits(t, guestOp{path: "dir/sub/guest.txt", data: text("g\n")})
		if err := os.MkdirAll(filepath.Join(sc.dir, "dir", "sub", ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if u := sc.undo(t, UndoOptions{}); len(u.Refused) == 0 || !strings.Contains(u.Refused[0].Reason, "nested") || u.Batch != "" {
			t.Fatalf("undo: %+v", u)
		}
	})
	t.Run("conflict", func(t *testing.T) {
		sc := newUndoScene(t)
		h, err := sc.e.Head(sc.wt)
		if err != nil {
			t.Fatal(err)
		}
		cur := h.Manifest["del.txt"]
		c := Entry{Type: TypeConflict, Kind: ConflictModifyDelete, Base: &cur, Ours: &cur}
		sc.guestEdits(t, guestOp{path: "del.txt", entry: &c, owner: true})
		sc.guestEdits(t, guestOp{path: "del.txt", entry: &cur})
		seq := sc.seq(t)
		if u := sc.undo(t, UndoOptions{}); len(u.Refused) == 0 || !strings.Contains(u.Refused[0].Reason, "conflict") || u.Batch != "" || sc.seq(t) != seq {
			t.Fatalf("undo: %+v", u)
		}
	})
}

// TestUndoSkipsOwnWorktree: a thread that attached a worktree after
// editing it as a guest undoes its guest edits elsewhere: that one is
// its own (reverted, not undone), unless --worktree names it.
func TestUndoSkipsOwnWorktree(t *testing.T) {
	sc := newUndoScene(t)
	e, ctx := sc.e, context.Background()
	sc.guestEdits(t, guestOp{path: "new.txt", data: text("new\n")})
	if _, _, err := e.Detach(ctx, sc.wt, sc.owner); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.Attach(ctx, sc.wt, sc.guest); err != nil {
		t.Fatal(err)
	}
	res, err := e.UndoGuestEdits(ctx, sc.guest, UndoOptions{Author: "Ann"})
	if err != nil || len(res.Worktrees) != 0 {
		t.Fatalf("undo: %+v %v", res, err)
	}
	if _, err := e.UndoGuestEdits(ctx, sc.guest, UndoOptions{Author: "Ann", Worktree: sc.wt}); !errors.Is(err, ErrOwnWorktree) {
		t.Fatalf("undo --worktree of its own: %v", err)
	}
}

func mustClaimPath(t *testing.T, e *Engine, co string) string {
	t.Helper()
	p, err := e.s.ClaimPath(co)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
