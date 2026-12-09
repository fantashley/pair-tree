package engine

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// revertScene is a thread with worktrees in every situation a revert
// meets, and the event it reverts to:
//
//   - w1 and w2, owned at the target and now, edited since (w1 also has
//     edits on disk not synced yet);
//   - w3, attached after the target, with edits of its own;
//   - w4, owned at the target and detached since.
type revertScene struct {
	e              *Engine
	thread         string
	w1, w2, w3, w4 string
	d1, d2, d3, d4 string
	target         int64
	targetHeads    Heads
}

func newRevertScene(t *testing.T) *revertScene {
	t.Helper()
	ctx := context.Background()
	e := newEngine(t)
	sc := &revertScene{e: e}
	repo := syncRepo(t).Dir
	mk := func() (string, string) {
		w := create(t, e, CreateOptions{Repo: repo}).Worktree
		return w.ID, mount(t, e, MountOptions{Worktree: w.ID}).Path
	}
	sc.w1, sc.d1 = mk()
	sc.w2, sc.d2 = mk()
	sc.w3, sc.d3 = mk()
	sc.w4, sc.d4 = mk()
	res, err := e.CreateThread(ctx, ThreadOptions{Title: "revert me", Worktree: sc.w1}) // #1
	if err != nil {
		t.Fatal(err)
	}
	sc.thread = res.Thread.ID
	for _, w := range []string{sc.w2, sc.w4} { // #2, #3
		if _, _, err := e.Attach(ctx, w, sc.thread); err != nil {
			t.Fatal(err)
		}
	}
	write(t, sc.d1, "mod.txt", "at the target\n", 0o644)
	write(t, sc.d2, "keep.txt", "w2 at the target\n", 0o644)
	ap := appendMsg(t, e, sc.thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: "the target", Sync: true}) // #4
	sc.target, sc.targetHeads = ap.Event.Seq, ap.Event.Heads

	write(t, sc.d1, "mod.txt", "later\n", 0o644)
	write(t, sc.d1, "new/later.txt", "added later\n", 0o644)
	remove(t, sc.d1, "del.txt")
	remove(t, sc.d2, "keep.txt")
	symlink(t, sc.d2, "mod.txt", "keep.txt")
	appendMsg(t, e, sc.thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: "hidden prompt", Sync: true}) // #5
	appendMsg(t, e, sc.thread, MessageOptions{Role: RoleAgent, Author: "claude-code", Text: "hidden reply"})     // #6
	if _, _, err := e.Detach(ctx, sc.w4, sc.thread); err != nil {                                                // #7
		t.Fatal(err)
	}
	if _, _, err := e.Attach(ctx, sc.w3, sc.thread); err != nil { // #8
		t.Fatal(err)
	}
	write(t, sc.d3, "mod.txt", "w3 after the target\n", 0o644)
	appendMsg(t, e, sc.thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: "w3 prompt", Sync: true}) // #9
	// Not synced yet: the revert captures them.
	write(t, sc.d1, "unsynced.txt", "not synced\n", 0o644)
	write(t, sc.d1, "mod.txt", "edited, not synced\n", 0o644)
	write(t, sc.d3, "w3-unsynced.txt", "w3, not synced\n", 0o644)
	return sc
}

func (sc *revertScene) revert(t *testing.T, to *int64) *RevertResult {
	t.Helper()
	res, err := sc.e.Revert(context.Background(), sc.thread, RevertOptions{To: to, Author: "Ann"})
	if err != nil {
		t.Fatalf("revert: %v", err)
	}
	return res
}

// check checks the state a finished revert leaves.
func (sc *revertScene) check(t *testing.T) {
	t.Helper()
	e := sc.e
	if r, err := e.Reverting(sc.thread); err != nil || r {
		t.Fatalf("still reverting: %v %v", r, err)
	}
	th, err := e.Thread(sc.thread)
	if err != nil || th.Epoch != 1 {
		t.Fatalf("thread %+v %v", th, err)
	}
	// w1 and w2 are as they were at the target, on disk too.
	for _, x := range []struct{ w, d string }{{sc.w1, sc.d1}, {sc.w2, sc.d2}} {
		want, err := e.StateAt(x.w, sc.targetHeads[x.w])
		if err != nil {
			t.Fatal(err)
		}
		head := headOf(t, e, x.w)
		if !maps.EqualFunc(head.Manifest, want.Manifest, func(a, b Entry) bool { return a.Equal(&b) }) {
			t.Errorf("%s isn't at its target", x.w)
		}
		wantSynced(t, e, x.w, x.d)
		wantTree(t, e, x.d, want.Manifest)
		w, _ := e.Worktree(x.w)
		if w.Owner != sc.thread || w.ReservedBy != "" {
			t.Errorf("%s: owner %q, reserved %q", x.w, w.Owner, w.ReservedBy)
		}
	}
	if got := read(t, sc.d1, "mod.txt"); got != "at the target\n" {
		t.Errorf("mod.txt: %q", got)
	}
	if _, err := os.Lstat(filepath.Join(sc.d1, "unsynced.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unsynced.txt is still there: %v", err)
	}
	// The unsynced edits were captured once, before the revert edits,
	// so they can be recovered.
	var captured, reverted int
	for _, ed := range allEdits(t, e, sc.w1) {
		switch {
		case ed.Path == "unsynced.txt" && ed.Origin == OriginSync:
			captured++
			if reverted > 0 {
				t.Error("unsynced.txt captured after the revert")
			}
			if blob(t, e, *ed.After) != "not synced\n" {
				t.Errorf("captured %+v", ed)
			}
		case ed.Origin == OriginRevert:
			reverted++
			if ed.Thread != sc.thread || ed.Author != (Author{Kind: AuthorHuman, Name: "Ann"}) {
				t.Errorf("revert edit %+v", ed)
			}
		}
	}
	if captured != 1 || reverted != 4 {
		t.Errorf("w1: %d captures of unsynced.txt, %d revert edits", captured, reverted)
	}
	// w3, attached after the target, is detached with its files left
	// alone, its unsynced edit captured first.
	w3, _ := e.Worktree(sc.w3)
	if w3.Owner != "" || w3.ReservedBy != "" {
		t.Errorf("w3: owner %q, reserved %q", w3.Owner, w3.ReservedBy)
	}
	if got := read(t, sc.d3, "mod.txt"); got != "w3 after the target\n" {
		t.Errorf("w3's mod.txt: %q", got)
	}
	wantSynced(t, e, sc.w3, sc.d3)
	wantFile(t, e, headOf(t, e, sc.w3).Manifest, "w3-unsynced.txt", ModeFile, "w3, not synced\n")
	for _, ed := range allEdits(t, e, sc.w3) {
		if ed.Origin == OriginRevert {
			t.Errorf("w3 has a revert edit %+v", ed)
		}
	}
	// w4, detached since, is left alone.
	w4, _ := e.Worktree(sc.w4)
	if w4.Owner != "" || w4.ReservedBy != "" || len(allEdits(t, e, sc.w4)) != 0 {
		t.Errorf("w4 changed: %+v", w4)
	}
	// One revert event, which hides the events after the target.
	evs := events(t, e, sc.thread)
	var reverts []Event
	for _, ev := range evs {
		if ev.Kind == EventRevert {
			reverts = append(reverts, ev)
		}
	}
	if len(reverts) != 1 {
		t.Fatalf("%d revert events", len(reverts))
	}
	rv := reverts[0]
	if rv.Target != sc.target || !strings.HasPrefix(rv.Op, "op_") || !slices.Equal(rv.Detached, []string{sc.w3}) ||
		!slices.Equal(rv.Left, []string{sc.w4}) || len(rv.Heads) != 2 ||
		rv.Heads[sc.w1] != headOf(t, e, sc.w1).Seq || rv.Heads[sc.w2] != headOf(t, e, sc.w2).Seq {
		t.Errorf("revert event %+v", rv)
	}
	var vis []int64
	for _, ev := range Visible(evs) {
		vis = append(vis, ev.Seq)
	}
	if want := []int64{1, 2, 3, 4, rv.Seq}; !slices.Equal(vis, want) {
		t.Errorf("visible %v, want %v", vis, want)
	}
	if owned := OwnedAt(evs, rv.Seq); len(owned) != 2 || owned[sc.w1] != rv.Heads[sc.w1] {
		t.Errorf("owned after the revert: %v", owned)
	}
	if got, _ := e.ListWorktrees(sc.thread); len(got) != 2 {
		t.Errorf("thread owns %d worktrees", len(got))
	}
}

func TestRevert(t *testing.T) {
	sc := newRevertScene(t)
	res := sc.revert(t, &sc.target)
	if res.Resumed || res.Edits[sc.w1] != 4 || res.Edits[sc.w2] != 1 || len(res.Failed) != 0 || len(res.Captured) != 3 {
		t.Errorf("result %+v", res)
	}
	sc.check(t)
	// Resuming now finds nothing to resume.
	if _, err := sc.e.Revert(context.Background(), sc.thread, RevertOptions{}); !errors.Is(err, ErrNoRevert) {
		t.Errorf("resume without a revert: %v", err)
	}
}

func TestRevertBadTarget(t *testing.T) {
	sc := newRevertScene(t)
	for _, to := range []int64{-1, 100} {
		if _, err := sc.e.Revert(context.Background(), sc.thread, RevertOptions{To: &to}); err == nil || !strings.Contains(err.Error(), "no event") {
			t.Errorf("revert to %d: %v", to, err)
		}
	}
	if r, _ := sc.e.Reverting(sc.thread); r {
		t.Error("a refused revert left a plan")
	}
}

// crashAtStep is crashAt counting only the revert's own steps, owner
// changes, and the steps of its syncs that leave a transaction to
// recover (the syncs' other steps have tests of their own).
func crashAtStep(n int) (func(string) error, *int, *string) {
	return crashAtSome(n, true)
}

// crashAtSome is crashAtStep, leaving out the syncs' steps unless syncs.
func crashAtSome(n int, syncs bool) (func(string) error, *int, *string) {
	hook, seen, at := crashAt(n)
	return func(name string) error {
		switch {
		case strings.HasPrefix(name, "revert-"), strings.HasPrefix(name, "owner-"),
			syncs && (name == "pending" || name == "head" || name == "install"):
			return hook(name)
		}
		return nil
	}, seen, at
}

// TestRevertInterrupted stops the revert before each of its steps in
// turn (its syncs' steps included), then resumes it: it must finish as
// an uninterrupted one does.
func TestRevertInterrupted(t *testing.T) {
	for k := 1; ; k++ {
		done := false
		t.Run(strconv.Itoa(k), func(t *testing.T) {
			sc := newRevertScene(t)
			hook, seen, at := crashAtStep(k)
			sc.e.step = hook
			_, err := sc.e.Revert(context.Background(), sc.thread, RevertOptions{To: &sc.target, Author: "Ann"})
			sc.e.step = nil
			if *seen < k {
				done = true
				if err != nil {
					t.Fatal(err)
				}
				sc.check(t)
				return
			}
			if !errors.Is(err, errCrash) {
				t.Fatalf("stopped at %s: %v", *at, err)
			}
			t.Logf("stopped before %s", *at)
			planned, err := sc.e.Reverting(sc.thread)
			if err != nil {
				t.Fatal(err)
			}
			if !planned {
				// Stopped before the plan: nothing to resume.
				if _, err := sc.e.Revert(context.Background(), sc.thread, RevertOptions{}); !errors.Is(err, ErrNoRevert) {
					t.Fatalf("resume: %v", err)
				}
				sc.revert(t, &sc.target)
			} else {
				// Another target is refused while it is unfinished.
				other := sc.target - 1
				if _, err := sc.e.Revert(context.Background(), sc.thread, RevertOptions{To: &other}); !errors.Is(err, ErrReverting) {
					t.Fatalf("another revert: %v", err)
				}
				res := sc.revert(t, nil)
				if !res.Resumed || res.Target != sc.target {
					t.Errorf("resumed %+v", res)
				}
			}
			sc.check(t)
		})
		if done || k > 300 {
			break
		}
	}
}

// TestRevertResumeTwice stops the revert at a step, then stops the
// resumed one at each of its own steps in turn.
func TestRevertResumeTwice(t *testing.T) {
	for _, first := range []string{"revert-restore", "revert-writeback"} {
		for k := 1; ; k++ {
			done := false
			t.Run(first+"/"+strconv.Itoa(k), func(t *testing.T) {
				sc := newRevertScene(t)
				sc.e.step = func(name string) error {
					if name == first {
						return errCrash
					}
					return nil
				}
				if _, err := sc.e.Revert(context.Background(), sc.thread, RevertOptions{To: &sc.target, Author: "Ann"}); !errors.Is(err, errCrash) {
					t.Fatalf("first: %v", err)
				}
				hook, seen, _ := crashAtSome(k, false)
				sc.e.step = hook
				_, err := sc.e.Revert(context.Background(), sc.thread, RevertOptions{})
				sc.e.step = nil
				if *seen < k {
					done = true
					if err != nil {
						t.Fatal(err)
					}
				} else {
					if !errors.Is(err, errCrash) {
						t.Fatal(err)
					}
					sc.revert(t, nil)
				}
				sc.check(t)
			})
			if done || k > 300 {
				break
			}
		}
	}
}

// While revert.json exists, nothing else changes the thread, and its
// reserved worktrees can't change hands.
func TestRevertRefusalsWhileUnfinished(t *testing.T) {
	sc := newRevertScene(t)
	e, ctx := sc.e, context.Background()
	sc.e.step = func(name string) error {
		if name == "revert-record" {
			return errCrash
		}
		return nil
	}
	if _, err := e.Revert(ctx, sc.thread, RevertOptions{To: &sc.target, Author: "Ann"}); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	sc.e.step = nil
	// w3 is detached by now, but still reserved.
	w3, _ := e.Worktree(sc.w3)
	if w3.Owner != "" || !strings.HasPrefix(w3.ReservedBy, "op_") {
		t.Fatalf("w3 %+v", w3)
	}
	other := newThread(t, e)
	for name, f := range map[string]func() error{
		"append": func() error {
			_, err := e.AppendMessage(ctx, sc.thread, MessageOptions{Role: RoleUser, Text: "x", Sync: true})
			return err
		},
		"attach": func() error { _, _, err := e.Attach(ctx, sc.w4, sc.thread); return err },
		"detach": func() error { _, _, err := e.Detach(ctx, sc.w1, sc.thread); return err },
		"delete": func() error { _, err := e.DeleteThread(ctx, sc.thread, true); return err },
		"archive": func() error {
			_, _, err := e.SetArchived(ctx, sc.thread, true)
			return err
		},
	} {
		if err := f(); !errors.Is(err, ErrReverting) {
			t.Errorf("%s while reverting: %v", name, err)
		}
	}
	// Issue 8's fork must refuse too: it checks CheckNotReverting.
	if err := e.CheckNotReverting(sc.thread); !errors.Is(err, ErrReverting) {
		t.Errorf("fork check: %v", err)
	}
	// Reserved worktrees: another thread can't take w3 (detached) or w1.
	for _, w := range []string{sc.w3, sc.w1} {
		if _, _, err := e.Attach(ctx, w, other); !errors.Is(err, ErrReserved) {
			t.Errorf("attach %s elsewhere: %v", w, err)
		}
	}
	n := len(must(e.ListThreads(false)))
	if _, err := e.CreateThread(ctx, ThreadOptions{Worktree: sc.w3}); !errors.Is(err, ErrReserved) {
		t.Errorf("create with w3: %v", err)
	}
	if got := len(must(e.ListThreads(false))); got != n {
		t.Errorf("a refused create made a thread: %d threads, had %d", got, n)
	}
	st, err := e.Status(ctx, sc.d3)
	if err != nil || st.ReservedBy != w3.ReservedBy {
		t.Errorf("status of w3's checkout: %+v %v", st, err)
	}
	if len(events(t, e, sc.thread)) != 9 {
		t.Error("the thread changed")
	}
	sc.revert(t, nil)
	sc.check(t)
	// Settled: w3 can be attached elsewhere now.
	if _, _, err := e.Attach(ctx, sc.w3, other); err != nil {
		t.Errorf("attach w3 after the revert: %v", err)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// TestRevertRefusesInterruptedWindow: a window left running after the
// person interrupted its turn is explained as such, pointing at its limit
// and at releasing its session, not at interrupting the agent again;
// once the session is released, the revert goes on.
func TestRevertRefusesInterruptedWindow(t *testing.T) {
	sc := newRevertScene(t)
	e, ctx := sc.e, context.Background()
	sess := &Session{ID: "s1", Agent: "codex", Thread: sc.thread, Bound: e.now(), Lease: &Lease{ID: "l1", Seen: e.now()}, Started: e.now()}
	if err := e.SaveSession(sess); err != nil {
		t.Fatal(err)
	}
	saveTurn(t, e, sc.thread, &Turn{Windows: map[string]Window{
		"exec-1": {Session: "s1", Agent: "codex", Tool: "Bash", Opened: e.now(), Lease: "l1", Interrupted: true},
	}})
	_, err := e.Revert(ctx, sc.thread, RevertOptions{To: &sc.target})
	if !errors.Is(err, ErrToolWindowOpen) {
		t.Fatalf("revert with an interrupted command running: %v", err)
	}
	msg := err.Error()
	for _, want := range []string{"exec-1", "left running after its turn was interrupted", "tool window limit", "pair-tree session release s1"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "what it writes later is recorded as unknown") || !strings.Contains(msg, "found when the window is closed are recorded as unknown") {
		t.Errorf("message %q misstates what a release records as unknown", msg)
	}
	if strings.Contains(msg, "stop the agent") {
		t.Errorf("message %q tells the person to interrupt again", msg)
	}
	// A window still in its turn alongside: both are explained.
	saveTurn(t, e, sc.thread, &Turn{Windows: map[string]Window{
		"exec-1": {Session: "s1", Agent: "codex", Tool: "Bash", Opened: e.now(), Lease: "l1", Interrupted: true},
		"exec-2": {Session: "s1", Agent: "codex", Tool: "Bash", Opened: e.now(), Lease: "l1"},
	}})
	_, err = e.Revert(ctx, sc.thread, RevertOptions{To: &sc.target})
	if !errors.Is(err, ErrToolWindowOpen) || !strings.Contains(err.Error(), "stop the agent") || !strings.Contains(err.Error(), "session release s1") {
		t.Fatalf("revert with both kinds open: %v", err)
	}
	saveTurn(t, e, sc.thread, &Turn{Windows: map[string]Window{
		"exec-1": {Session: "s1", Agent: "codex", Tool: "Bash", Opened: e.now(), Lease: "l1", Interrupted: true},
	}})
	if _, _, err := e.ReleaseSession(ctx, "codex", "s1"); err != nil {
		t.Fatal(err)
	}
	res := sc.revert(t, &sc.target)
	if res.Abandoned == nil || len(res.Abandoned.Closed) != 1 {
		t.Fatalf("abandoned %+v", res.Abandoned)
	}
}

func TestRevertRefusesOpenToolWindow(t *testing.T) {
	sc := newRevertScene(t)
	e, ctx := sc.e, context.Background()
	sess := &Session{ID: "s1", Agent: "claude-code", Thread: sc.thread, Bound: e.now(), Lease: &Lease{ID: "l1", Seen: e.now()}, Started: e.now()}
	if err := e.SaveSession(sess); err != nil {
		t.Fatal(err)
	}
	saveTurn(t, e, sc.thread, &Turn{Windows: map[string]Window{
		"toolu_live": {Session: "s1", Agent: "claude-code", Tool: "Edit", Opened: e.now(), Lease: "l1"},
	}})
	before := allEdits(t, e, sc.w1)
	_, err := e.Revert(ctx, sc.thread, RevertOptions{To: &sc.target})
	if !errors.Is(err, ErrToolWindowOpen) || !strings.Contains(err.Error(), "toolu_live") {
		t.Fatalf("revert with a tool running: %v", err)
	}
	if r, _ := e.Reverting(sc.thread); r {
		t.Fatal("a refused revert left a plan")
	}
	if th, _ := e.Thread(sc.thread); th.Epoch != 0 {
		t.Fatal("a refused revert revoked sessions")
	}
	if len(allEdits(t, e, sc.w1)) != len(before) {
		t.Fatal("a refused revert recorded edits")
	}
	// Abandoned (over its limit): closed, its changes captured as
	// unknown, and the revert goes on.
	saveTurn(t, e, sc.thread, &Turn{Windows: map[string]Window{
		"toolu_old": {Session: "s1", Agent: "claude-code", Tool: "Edit", Opened: e.now().Add(-time.Hour), Lease: "l1"},
	}})
	res := sc.revert(t, &sc.target)
	if res.Abandoned == nil || len(res.Abandoned.Closed) != 1 {
		t.Fatalf("abandoned %+v", res.Abandoned)
	}
	if got := lastEdit(t, e, sc.w1, "unsynced.txt"); got.Origin != OriginRevert {
		t.Errorf("unsynced.txt: %+v", got)
	}
	for _, ed := range allEdits(t, e, sc.w1) {
		if ed.Path == "unsynced.txt" && ed.Origin == OriginSync && ed.Author.Kind != AuthorUnknown {
			t.Errorf("captured as %+v", ed.Author)
		}
	}
	if turn, _ := e.Turn(sc.thread); len(turn.Windows) != 0 || turn.Open != nil {
		t.Errorf("turn %+v", turn)
	}
}

func TestRevertRefusesUnrecordedConflictWork(t *testing.T) {
	e, wt, a, b := conflictPair(t, "from a\n", "from b\n")
	ctx := context.Background()
	res, err := e.CreateThread(ctx, ThreadOptions{Worktree: wt}) // #1
	if err != nil {
		t.Fatal(err)
	}
	thread := res.Thread.ID
	appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Text: "before the conflict"}) // #2
	// B's sync makes a text conflict; A shows it too.
	appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Text: "conflicted", Sync: true}) // #3
	doSync(t, e, a, SyncOptions{})
	marked := read(t, a, "mod.txt")
	if !strings.Contains(marked, "<<<<<<<") {
		t.Fatalf("no conflict in A: %q", marked)
	}
	// Work in progress on the conflict, with its markers: unrecorded.
	write(t, b, "mod.txt", marked+"half resolved\n", 0o644)
	to := int64(2)
	if _, err := e.Revert(ctx, thread, RevertOptions{To: &to}); !errors.Is(err, ErrUnrecordedConflictWork) ||
		!strings.Contains(err.Error(), "mod.txt") {
		t.Fatalf("revert over unrecorded conflict work: %v", err)
	}
	if r, _ := e.Reverting(thread); r {
		t.Fatal("a refused revert left a plan")
	}
	if got := read(t, b, "mod.txt"); got != marked+"half resolved\n" {
		t.Fatalf("the work changed: %q", got)
	}
	// Resolved: the revert goes on, and the conflict and its resolution
	// stay in history.
	write(t, b, "mod.txt", "resolved\n", 0o644)
	r := must(e.Revert(ctx, thread, RevertOptions{To: &to}))
	if len(r.Failed) != 0 {
		t.Fatalf("failed %v", r.Failed)
	}
	for _, d := range []string{a, b} {
		if got := read(t, d, "mod.txt"); got != "from a\n" {
			t.Errorf("%s: mod.txt %q", d, got)
		}
	}
	var origins []string
	for _, ed := range allEdits(t, e, wt) {
		if ed.Path == "mod.txt" {
			origins = append(origins, ed.Origin)
		}
	}
	if want := []string{OriginSync, OriginConflict, OriginResolve, OriginRevert}; !slices.Equal(origins, want) {
		t.Errorf("mod.txt's edits: %v, want %v", origins, want)
	}
}

// A revert whose syncs fail still finishes, and says so in a system
// event recorded with it.
func TestRevertRecordsFailedSyncs(t *testing.T) {
	sc := newRevertScene(t)
	// w1's checkout is no repository any more: it can't be captured or
	// written back.
	if err := os.RemoveAll(filepath.Join(sc.d1, ".git")); err != nil {
		t.Fatal(err)
	}
	// Stopped after its edits are appended: the capture's failure is
	// still reported once it finishes.
	stopAt(sc.e, "revert-writeback")
	if _, err := sc.e.Revert(context.Background(), sc.thread, RevertOptions{To: &sc.target, Author: "Ann"}); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	sc.e.step = nil
	res := sc.revert(t, nil)
	if !strings.Contains(res.System.Text, "capturing checkout") {
		t.Errorf("system event %q", res.System.Text)
	}
	if len(res.Failed) != 2 || res.System == nil || res.System.Seq != res.Event.Seq+1 || res.System.Batch != res.Event.Batch {
		t.Fatalf("result %+v", res)
	}
	if r, _ := sc.e.Reverting(sc.thread); r {
		t.Fatal("still reverting")
	}
}

func TestOwnedAt(t *testing.T) {
	h := func(n int64) *int64 { return &n }
	evs := []Event{
		{Seq: 1, Kind: EventAttach, Worktree: "wt_a", Head: h(0)},
		{Seq: 2, Kind: EventMessage, Heads: Heads{"wt_a": 3}},
		{Seq: 3, Kind: EventAttach, Worktree: "wt_b", Head: h(5)},
		{Seq: 4, Kind: EventDetach, Worktree: "wt_a", Head: h(4)},
		{Seq: 5, Kind: EventMessage, Heads: Heads{"wt_b": 6}},
		{Seq: 6, Kind: EventRevert, Target: 2, Heads: Heads{"wt_a": 9}, Left: []string{"wt_b"}},
		{Seq: 7, Kind: EventMessage},
	}
	for _, tc := range []struct {
		at   int64
		want Heads
	}{
		{0, Heads{}}, {1, Heads{"wt_a": 0}}, {2, Heads{"wt_a": 3}}, {3, Heads{"wt_a": 3, "wt_b": 5}},
		{4, Heads{"wt_b": 5}}, {5, Heads{"wt_b": 6}}, {6, Heads{"wt_a": 9}}, {7, Heads{}},
	} {
		if got := OwnedAt(evs, tc.at); !maps.Equal(got, tc.want) {
			t.Errorf("at %d: %v, want %v", tc.at, got, tc.want)
		}
	}
}

func TestStateAt(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	dir := mount(t, e, MountOptions{Worktree: w.ID}).Path
	start := headOf(t, e, w.ID).Manifest
	write(t, dir, "mod.txt", "two\n", 0o644)
	doSync(t, e, dir, SyncOptions{})
	write(t, dir, "mod.txt", "three\n", 0o644)
	doSync(t, e, dir, SyncOptions{})
	st0, err := e.StateAt(w.ID, 0)
	if err != nil || st0.Seq != 0 || !maps.EqualFunc(st0.Manifest, start, func(a, b Entry) bool { return a.Equal(&b) }) {
		t.Fatalf("state 0: %+v %v", st0, err)
	}
	st1, err := e.StateAt(w.ID, 1)
	if err != nil || st1.Seq != 1 {
		t.Fatal(err)
	}
	wantFile(t, e, st1.Manifest, "mod.txt", ModeFile, "two\n")
	if _, err := e.StateAt(w.ID, 3); err == nil {
		t.Error("state after the head")
	}
}

// stopAt makes the engine stop before the first step named name.
func stopAt(e *Engine, name string) {
	e.step = func(n string) error {
		if n == name {
			return errCrash
		}
		return nil
	}
}

// While a revert is unfinished, no other sync changes its worktrees,
// even after its edits are appended.
func TestRevertBlocksOtherSyncs(t *testing.T) {
	sc := newRevertScene(t)
	e, ctx := sc.e, context.Background()
	stopAt(e, "revert-writeback")
	if _, err := e.Revert(ctx, sc.thread, RevertOptions{To: &sc.target, Author: "Ann"}); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	e.step = nil
	write(t, sc.d1, "keep.txt", "edited meanwhile\n", 0o644)
	n := len(allEdits(t, e, sc.w1))
	if _, err := e.Sync(ctx, sc.d1, SyncOptions{}); !errors.Is(err, ErrReserved) {
		t.Fatalf("sync while reverting: %v", err)
	}
	if _, err := e.Resolve(ctx, sc.d1, map[string]string{"keep.txt": ResolveDisk}, SyncOptions{}); !errors.Is(err, ErrReserved) {
		t.Fatalf("resolve while reverting: %v", err)
	}
	if got := len(allEdits(t, e, sc.w1)); got != n {
		t.Fatalf("%d edits recorded while reverting", got-n)
	}
	res := sc.revert(t, nil)
	// The write-back recorded the edit after the revert's: it stays.
	if res.Heads[sc.w1] != headOf(t, e, sc.w1).Seq || read(t, sc.d1, "keep.txt") != "edited meanwhile\n" {
		t.Fatalf("heads %v, keep.txt %q", res.Heads, read(t, sc.d1, "keep.txt"))
	}
	doSync(t, e, sc.d1, SyncOptions{})
}

// A revert stopped after releasing its worktrees, one of which another
// thread then takes and deletes, still finishes.
func TestRevertResumeAfterRelease(t *testing.T) {
	sc := newRevertScene(t)
	e, ctx := sc.e, context.Background()
	stopAt(e, "revert-clear")
	if _, err := e.Revert(ctx, sc.thread, RevertOptions{To: &sc.target, Author: "Ann"}); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	e.step = nil
	other := newThread(t, e)
	if _, _, err := e.Attach(ctx, sc.w3, other); err != nil {
		t.Fatal(err)
	}
	if _, err := e.DeleteThread(ctx, other, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Worktree(sc.w3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("w3: %v", err)
	}
	res := sc.revert(t, nil)
	if !res.Resumed || res.Event == nil {
		t.Fatalf("resumed %+v", res)
	}
	if r, _ := e.Reverting(sc.thread); r {
		t.Fatal("still reverting")
	}
}

// Owner events still pending are recorded before the plan reads the
// events, so none lands after the revert.
func TestRevertRecordsPendingOwnerEvents(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	dir := mount(t, e, MountOptions{Worktree: w.ID}).Path
	thread := newThread(t, e)
	appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Text: "before"}) // #1
	stopAt(e, "owner-event")
	if _, _, err := e.Attach(ctx, w.ID, thread); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	e.step = nil
	write(t, dir, "mod.txt", "attached\n", 0o644)
	ap := appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: "owned", Sync: true}) // #2
	write(t, dir, "mod.txt", "later\n", 0o644)
	appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: "later", Sync: true}) // #3
	res := must(e.Revert(ctx, thread, RevertOptions{To: &ap.Event.Seq}))
	if got, _ := e.Worktree(w.ID); got.PendingEvent != nil || got.Owner != thread {
		t.Fatalf("worktree %+v", got)
	}
	evs := events(t, e, thread)
	if last := evs[len(evs)-1]; last.Kind != EventRevert || last.Seq != res.Event.Seq {
		t.Fatalf("last event %+v", last)
	}
	if read(t, dir, "mod.txt") != "attached\n" {
		t.Fatalf("mod.txt %q", read(t, dir, "mod.txt"))
	}
	// A later owner change appends nothing stale.
	n := len(evs)
	if _, _, err := e.Detach(ctx, w.ID, thread); err != nil {
		t.Fatal(err)
	}
	if evs = events(t, e, thread); len(evs) != n+1 || evs[n].Kind != EventDetach {
		t.Fatalf("events after detach %+v", evs[n:])
	}
}

// A sync interrupted after writing a conflict's marker file isn't taken
// for unrecorded work: the revert finishes it first.
func TestRevertFinishesInterruptedSync(t *testing.T) {
	e, wt, a, b := conflictPair(t, "from a\n", "from b\n")
	ctx := context.Background()
	res, err := e.CreateThread(ctx, ThreadOptions{Worktree: wt}) // #1
	if err != nil {
		t.Fatal(err)
	}
	thread := res.Thread.ID
	appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Text: "before"}) // #2
	stopAt(e, "finish")
	if _, err := e.Sync(ctx, b, SyncOptions{}); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	e.step = nil
	if co := checkoutAt(t, e, b); co.Pending == nil || !strings.Contains(read(t, b, "mod.txt"), "<<<<<<<") {
		t.Fatal("no interrupted sync with a marker file")
	}
	to := int64(2)
	if _, err := e.Revert(ctx, thread, RevertOptions{To: &to}); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{a, b} {
		if got := read(t, d, "mod.txt"); got != "from a\n" {
			t.Errorf("%s: %q", d, got)
		}
	}
}

// A detach still pending is recorded before the plan reads the events.
func TestRevertRecordsPendingDetach(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	w := create(t, e, CreateOptions{Repo: syncRepo(t).Dir}).Worktree
	res, err := e.CreateThread(ctx, ThreadOptions{Worktree: w.ID}) // #1
	if err != nil {
		t.Fatal(err)
	}
	thread := res.Thread.ID
	appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Text: "owned"}) // #2
	stopAt(e, "owner-event")
	if _, _, err := e.Detach(ctx, w.ID, thread); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	e.step = nil
	to := int64(2)
	rv := must(e.Revert(ctx, thread, RevertOptions{To: &to}))
	evs := events(t, e, thread)
	if len(evs) != 4 || evs[2].Kind != EventDetach || evs[3].Seq != rv.Event.Seq || !slices.Equal(rv.Left, []string{w.ID}) {
		t.Fatalf("events %+v, revert %+v", evs, rv)
	}
	if got, _ := e.Worktree(w.ID); got.PendingEvent != nil || got.Owner != "" || got.ReservedBy != "" {
		t.Fatalf("worktree %+v", got)
	}
}

// A checkout with no conflict and an interrupted sync whose folder is
// gone doesn't block a revert: its capture fails and is reported.
func TestRevertUnavailableCheckout(t *testing.T) {
	sc := newRevertScene(t)
	e, ctx := sc.e, context.Background()
	stopAt(e, "append")
	if _, err := e.Sync(ctx, sc.d3, SyncOptions{}); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	e.step = nil
	if err := os.Rename(sc.d3, sc.d3+".moved"); err != nil {
		t.Fatal(err)
	}
	res := sc.revert(t, &sc.target)
	if len(res.Failed) != 1 || !strings.Contains(res.Failed[0], sc.d3) || res.System == nil || !slices.Equal(res.Detached, []string{sc.w3}) {
		t.Fatalf("result %+v", res)
	}
}
