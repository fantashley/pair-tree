package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/proc"
	"github.com/fantashley/pair-tree/internal/store"
)

// guestRepo is a second project, adopted as a checkout of a worktree
// another thread owns (unless detached).
type guestRepo struct {
	repo   *gittest.Repo
	wt, co string
	owner  string
}

func (e *env) guestRepo(detached bool) *guestRepo {
	e.t.Helper()
	ctx := context.Background()
	r := gittest.Init(e.t)
	r.Write("b.txt", "b\n", 0o644)
	r.Commit("one")
	r.Git("config", "user.name", "Test Author")
	c, err := e.eng.CreateWorktree(ctx, engine.CreateOptions{Repo: r.Dir, FromWorkingCopy: true})
	if err != nil {
		e.t.Fatal(err)
	}
	m, err := e.eng.Mount(ctx, engine.MountOptions{Worktree: c.Worktree.ID, Dir: r.Dir, Existing: true})
	if err != nil {
		e.t.Fatal(err)
	}
	g := &guestRepo{repo: r, wt: c.Worktree.ID, co: m.ID}
	if !detached {
		tc, err := e.eng.CreateThread(ctx, engine.ThreadOptions{Title: "B's own", Worktree: g.wt})
		if err != nil {
			e.t.Fatal(err)
		}
		g.owner = tc.Thread.ID
	}
	return g
}

// guestEdits returns the edits of the worktree wt, by path.
func (e *env) editsOf(wt string) map[string][]engine.Edit {
	e.t.Helper()
	log, err := e.eng.Store().WorktreeLog(wt, "edits.jsonl")
	if err != nil {
		e.t.Fatal(err)
	}
	batches, err := log.ReadAll()
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string][]engine.Edit{}
	for _, b := range batches {
		for _, raw := range b.Records {
			var h struct {
				Kind string `json:"kind"`
			}
			if err := json.Unmarshal(raw, &h); err != nil {
				e.t.Fatal(err)
			}
			if h.Kind != engine.KindEdit {
				continue
			}
			var ed engine.Edit
			if err := json.Unmarshal(raw, &ed); err != nil {
				e.t.Fatal(err)
			}
			out[ed.Path] = append(out[ed.Path], ed)
		}
	}
	return out
}

func (e *env) lastEdit(wt, path string) engine.Edit {
	e.t.Helper()
	eds := e.editsOf(wt)[path]
	if len(eds) == 0 {
		e.t.Fatalf("no edit of %s in %s", path, wt)
	}
	return eds[len(eds)-1]
}

func (e *env) ownerOf(wt string) string {
	e.t.Helper()
	w, err := e.eng.Worktree(wt)
	if err != nil {
		e.t.Fatal(err)
	}
	return w.Owner
}

// TestGuestScopedWrite: a file-writing tool's edit in another thread's
// checkout is recorded there, credited to the session's thread and
// turn, and the worktree keeps its owner.
func TestGuestScopedWrite(t *testing.T) {
	for _, detached := range []bool{false, true} {
		e := newEnv(t)
		g := e.guestRepo(detached)
		thread := e.bindContract("s1")
		e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
		seq := promptSeq(t, e, thread, "go")
		path := g.repo.Path("new.txt")
		e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "write",
			"paths": []string{path}, "scoped": true})
		if gs, err := e.eng.Guests(g.wt); err != nil || len(gs.Windows) != 1 {
			t.Fatalf("guest windows: %+v %v", gs, err)
		}
		g.repo.Write("new.txt", "x\n", 0o644)
		e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "write",
			"outcome": OutcomeCompleted, "paths": []string{path}, "scoped": true})
		ed := e.lastEdit(g.wt, "new.txt")
		if ed.Thread != thread || !ed.Guest || ed.Author != piAuthor("") || ed.Event == nil || *ed.Event != seq {
			t.Fatalf("detached %v: guest edit %+v (thread %s, turn %d)", detached, ed, thread, seq)
		}
		if o := e.ownerOf(g.wt); o != g.owner {
			t.Fatalf("owner %q, want %q", o, g.owner)
		}
		if gs, _ := e.eng.Guests(g.wt); len(gs.Windows) != 0 {
			t.Fatalf("guest windows left: %+v", gs.Windows)
		}
		// A repeated end syncs nothing there.
		g.repo.Write("later.txt", "x\n", 0o644)
		e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "write",
			"outcome": OutcomeCompleted, "paths": []string{path}, "scoped": true})
		if eds := e.editsOf(g.wt)["later.txt"]; len(eds) != 0 {
			t.Fatalf("a repeated end synced the guest checkout: %+v", eds)
		}
		// thread show's guest edits, and repo: search.
		ge, err := e.eng.GuestEditsOf(thread, ed.Time.Add(-1))
		if err != nil || len(ge) != 1 || ge[0].Worktree != g.wt || ge[0].Event != seq {
			t.Fatalf("guest edits: %+v %v", ge, err)
		}
		q, err := engine.ParseQuery("repo:" + g.repo.Dir)
		if err != nil {
			t.Fatal(err)
		}
		found, err := e.eng.SearchThreads(q)
		if err != nil {
			t.Fatal(err)
		}
		hit := false
		for _, f := range found {
			hit = hit || f.Thread.ID == thread
		}
		if !hit {
			t.Fatalf("repo: search didn't find the guest thread: %+v", found)
		}
	}
}

// TestGuestJoinShell: a shell tool records in the checkouts its session
// joined, from its next call.
func TestGuestJoinShell(t *testing.T) {
	e := newEnv(t)
	g := e.guestRepo(false)
	thread := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	g.repo.Write("before.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "bash"})
	g.repo.Write("unjoined.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "bash", "outcome": OutcomeCompleted})
	if eds := e.editsOf(g.wt)["unjoined.txt"]; len(eds) != 0 {
		t.Fatalf("an unjoined checkout was synced: %+v", eds)
	}
	j, err := e.eng.JoinGuest(context.Background(), g.repo.Dir, engine.JoinOptions{Session: "s1"})
	if err != nil || !j.Changed || j.Thread != thread {
		t.Fatalf("join: %+v %v", j, err)
	}
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c2", "tool": "bash"})
	// The start's sync took what was there before, as the person's.
	if ed := e.lastEdit(g.wt, "unjoined.txt"); ed.Author != personAuthor || ed.Guest {
		t.Fatalf("before the window: %+v", ed)
	}
	g.repo.Write("joined.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c2", "tool": "bash", "outcome": OutcomeCompleted})
	if ed := e.lastEdit(g.wt, "joined.txt"); ed.Thread != thread || !ed.Guest || ed.Author != piAuthor("") {
		t.Fatalf("joined: %+v", ed)
	}
	if _, err := e.eng.JoinGuest(context.Background(), g.repo.Dir, engine.JoinOptions{Session: "s1", Leave: true}); err != nil {
		t.Fatal(err)
	}
	if s := e.contractSession("s1"); len(s.JoinedGuests()) != 0 {
		t.Fatalf("still joined: %+v", s.Guests)
	}
}

// TestGuestTwoWriters: while the owner's own session runs a tool in its
// checkout, a guest's write there is no one's; each session's writes
// alone are its own.
func TestGuestTwoWriters(t *testing.T) {
	e := newEnv(t)
	g := e.guestRepo(false)
	guest := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})

	// The owner's session, in its own process.
	p2 := proc2
	e.agent = &p2
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s2", "source": "startup", "cwd": g.repo.Dir})
	if s := e.contractSession("s2"); s.Thread != g.owner {
		t.Fatalf("s2 bound to %q, want B's owner %q", s.Thread, g.owner)
	}
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s2", "turn": "q1", "text": "own work", "cwd": g.repo.Dir})
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s2", "call": "d1", "tool": "bash", "cwd": g.repo.Dir})

	p1 := proc1
	e.agent = &p1
	path := g.repo.Path("both.txt")
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "write",
		"paths": []string{path}, "scoped": true})
	g.repo.Write("both.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "write",
		"outcome": OutcomeCompleted, "paths": []string{path}, "scoped": true})
	if ed := e.lastEdit(g.wt, "both.txt"); ed.Author != unknownAuthor || ed.Thread != "" {
		t.Fatalf("two writers: %+v", ed)
	}

	// The owner's alone.
	e.agent = &p2
	g.repo.Write("own.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s2", "call": "d1", "tool": "bash",
		"outcome": OutcomeCompleted, "cwd": g.repo.Dir})
	if ed := e.lastEdit(g.wt, "own.txt"); ed.Author != piAuthor("") || ed.Thread != g.owner || ed.Guest {
		t.Fatalf("owner alone: %+v", ed)
	}
	if o := e.ownerOf(g.wt); o != g.owner {
		t.Fatalf("owner %q", o)
	}
	_ = guest
}

// TestGuestRevert: reverting the guest thread leaves its guest edits
// where they are, and names the worktree; reverting the owner refuses
// while a guest window is open.
func TestGuestRevert(t *testing.T) {
	e := newEnv(t)
	g := e.guestRepo(false)
	thread := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	path := g.repo.Path("new.txt")
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "write",
		"paths": []string{path}, "scoped": true})

	ctx := context.Background()
	zero := int64(0)
	if _, err := e.eng.Revert(ctx, g.owner, engine.RevertOptions{To: &zero, Author: "Test Author"}); err == nil {
		t.Fatal("the owner's revert ran while a guest window was open")
	}
	g.repo.Write("new.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "write",
		"outcome": OutcomeCompleted, "paths": []string{path}, "scoped": true})
	e.mustEvent(map[string]any{"event": EventTurnEnd, "session": "s1", "reply": "done"})

	res, err := e.eng.Revert(ctx, thread, engine.RevertOptions{To: &zero, Author: "Test Author"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Guests) != 1 || res.Guests[0] != g.wt || res.Event == nil || len(res.Event.Guests) != 1 {
		t.Fatalf("revert guests: %+v, event %+v", res.Guests, res.Event)
	}
	if _, ok := res.Heads[g.wt]; ok {
		t.Fatalf("the revert restored the guest worktree: %+v", res.Heads)
	}
	if ed := e.lastEdit(g.wt, "new.txt"); ed.Op != engine.OpWrite || ed.Thread != thread {
		t.Fatalf("guest edit after the revert: %+v", ed)
	}
}

// TestGuestAbandoned: a guest window whose session's window is gone is
// abandoned; the sync that removes it records what is there as unknown,
// and, while its process runs, leaves a suspect that keeps the next
// syncs unknown until the process is gone.
func TestGuestAbandoned(t *testing.T) {
	e := newEnv(t)
	g := e.guestRepo(false)
	thread := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	path := g.repo.Path("new.txt")
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "write",
		"paths": []string{path}, "scoped": true})
	// Its own window goes as if captured elsewhere: drop it by hand.
	turn := e.turn(thread)
	delete(turn.Windows, "c1")
	saveTurn(t, e, thread, turn)

	ctx := context.Background()
	g.repo.Write("new.txt", "x\n", 0o644)
	if _, err := e.eng.Sync(ctx, g.repo.Dir, engine.SyncOptions{Author: "Test Author"}); err != nil {
		t.Fatal(err)
	}
	if ed := e.lastEdit(g.wt, "new.txt"); ed.Author != unknownAuthor {
		t.Fatalf("abandoned guest's write: %+v", ed)
	}
	gs, err := e.eng.Guests(g.wt)
	if err != nil || len(gs.Windows) != 0 || len(gs.Suspects) != 1 {
		t.Fatalf("guests after: %+v %v", gs, err)
	}
	g.repo.Write("more.txt", "x\n", 0o644)
	if _, err := e.eng.Sync(ctx, g.repo.Dir, engine.SyncOptions{Author: "Test Author"}); err != nil {
		t.Fatal(err)
	}
	if ed := e.lastEdit(g.wt, "more.txt"); ed.Author != unknownAuthor {
		t.Fatalf("while the suspect runs: %+v", ed)
	}
	// Its process gone: the suspect is replaced by the dirty mark, whose
	// sync is unknown; the next is the person's.
	e.setAlive(proc1, false)
	// Status, before the sync that retires it, shows the checkout dirty.
	if st, err := e.eng.Status(ctx, g.repo.Dir); err != nil || len(st.Suspects) != 0 || !st.Dirty {
		t.Fatalf("status with a dead suspect: %+v %v", st, err)
	}
	g.repo.Write("last.txt", "x\n", 0o644)
	if _, err := e.eng.Sync(ctx, g.repo.Dir, engine.SyncOptions{Author: "Test Author"}); err != nil {
		t.Fatal(err)
	}
	if ed := e.lastEdit(g.wt, "last.txt"); ed.Author != unknownAuthor {
		t.Fatalf("after it stopped, before a clean sync: %+v", ed)
	}
	g.repo.Write("person.txt", "x\n", 0o644)
	if _, err := e.eng.Sync(ctx, g.repo.Dir, engine.SyncOptions{Author: "Test Author"}); err != nil {
		t.Fatal(err)
	}
	if ed := e.lastEdit(g.wt, "person.txt"); ed.Author != personAuthor {
		t.Fatalf("after: %+v", ed)
	}
	if gs, _ := e.eng.Guests(g.wt); len(gs.Suspects) != 0 || len(gs.Dirty) != 0 {
		t.Fatalf("guests left: %+v", gs)
	}
}

var _ = proc.Process{}

func saveTurn(t *testing.T, e *env, thread string, turn *engine.Turn) {
	t.Helper()
	held, err := e.eng.Store().Lock(context.Background(), store.ThreadLock(thread))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	if err := e.eng.SaveTurnHeld(held, thread, turn); err != nil {
		t.Fatal(err)
	}
}

// TestGuestPartialStart: a start interrupted after its own window was
// saved but before its guest window was: its end credits nothing in
// that checkout.
func TestGuestPartialStart(t *testing.T) {
	e := newEnv(t)
	g := e.guestRepo(false)
	e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	path := g.repo.Path("new.txt")
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "write",
		"paths": []string{path}, "scoped": true})
	// The guest window never written.
	dir, err := e.eng.Store().WorktreeDir(g.wt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, engine.GuestsFile)); err != nil {
		t.Fatal(err)
	}
	g.repo.Write("new.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "write",
		"outcome": OutcomeCompleted, "paths": []string{path}, "scoped": true})
	if ed := e.lastEdit(g.wt, "new.txt"); ed.Author != unknownAuthor || ed.Thread != "" {
		t.Fatalf("after a partial start: %+v", ed)
	}
}

// TestGuestBlocksOwnerChanges: detaching, deleting or merging into a
// worktree waits while a guest window is open on it; strict mode denies
// a guest's tool while the owner's session writes there.
func TestGuestBlocksOwnerChanges(t *testing.T) {
	e := newEnv(t)
	g := e.guestRepo(false)
	e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	path := g.repo.Path("new.txt")
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "write",
		"paths": []string{path}, "scoped": true})
	ctx := context.Background()
	if _, _, err := e.eng.Detach(ctx, g.wt, g.owner); !errors.Is(err, engine.ErrToolRunning) {
		t.Fatalf("detach: %v", err)
	}
	if _, err := e.eng.DeleteThread(ctx, g.owner, false); !errors.Is(err, engine.ErrToolRunning) {
		t.Fatalf("delete: %v", err)
	}
	if _, err := e.eng.Sync(ctx, g.repo.Dir, engine.SyncOptions{Author: "Test Author"}); !errors.Is(err, engine.ErrToolRunning) {
		t.Fatalf("sync: %v", err)
	}
	st, err := e.eng.Status(ctx, g.repo.Dir)
	if err != nil || !st.ToolRunning() || len(st.Guests) != 1 {
		t.Fatalf("status: %+v %v", st, err)
	}
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "write",
		"outcome": OutcomeCompleted, "paths": []string{path}, "scoped": true})
	if _, _, err := e.eng.Detach(ctx, g.wt, g.owner); err != nil {
		t.Fatalf("detach after: %v", err)
	}
}

// TestGuestStrict: with shared_checkout deny in the target checkout, a
// guest's tool is denied while another session writes there.
func TestGuestStrict(t *testing.T) {
	e := newEnv(t)
	g := e.guestRepo(false)
	g.repo.Write(".pairtree/settings.json", `{"shared_checkout": "deny"}`+"\n", 0o644)
	e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})

	p2 := proc2
	e.agent = &p2
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s2", "source": "startup", "cwd": g.repo.Dir})
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s2", "turn": "q1", "text": "own", "cwd": g.repo.Dir})
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s2", "call": "d1", "tool": "bash", "cwd": g.repo.Dir})

	p1 := proc1
	e.agent = &p1
	path := g.repo.Path("new.txt")
	res, _ := e.event(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "write",
		"paths": []string{path}, "scoped": true})
	if res.Deny == "" {
		t.Fatalf("strict: not denied: %+v", res)
	}
}

// TestGuestOwnCredit: a guest edit takes its model and turn from its
// own guest window, not from the session's other windows; a relative
// path resolves against cwd.
func TestGuestOwnCredit(t *testing.T) {
	e := newEnv(t)
	g := e.guestRepo(false)
	thread := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c0", "tool": "bash", "model": "local"})
	rel, err := filepath.Rel(e.repo.Dir, g.repo.Path("new.txt"))
	if err != nil {
		t.Fatal(err)
	}
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "write", "model": "guest",
		"paths": []string{rel}, "scoped": true})
	g.repo.Write("new.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "write", "model": "guest",
		"outcome": OutcomeCompleted, "paths": []string{rel}, "scoped": true})
	ed := e.lastEdit(g.wt, "new.txt")
	if ed.Thread != thread || !ed.Guest || ed.Author.Model != "guest" {
		t.Fatalf("guest edit: %+v", ed)
	}
}

// TestGuestResumedEnd: an end interrupted after it settled a target (so
// its own thread never remembered the call) syncs nothing there again.
func TestGuestResumedEnd(t *testing.T) {
	e := newEnv(t)
	g := e.guestRepo(false)
	thread := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	path := g.repo.Path("new.txt")
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "write",
		"paths": []string{path}, "scoped": true})
	g.repo.Write("new.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "write",
		"outcome": OutcomeCompleted, "paths": []string{path}, "scoped": true})
	turn := e.turn(thread)
	turn.Settled = nil
	saveTurn(t, e, thread, turn)
	g.repo.Write("later.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "write",
		"outcome": OutcomeCompleted, "paths": []string{path}, "scoped": true})
	if eds := e.editsOf(g.wt)["later.txt"]; len(eds) != 0 {
		t.Fatalf("a resumed end synced the settled checkout: %+v", eds)
	}
}

// TestGuestRunningNotKept: a tool.end saying the tool runs on, whose
// window can't stay open (a subagent's), leaves a suspect in the guest
// checkout, so what changes there next is no one's.
func TestGuestRunningNotKept(t *testing.T) {
	e := newEnv(t)
	g := e.guestRepo(false)
	e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	e.mustEvent(map[string]any{"event": EventSubagentStart, "session": "s1", "subagent": "a1", "type": "general"})
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "subagent": "a1", "call": "c1", "tool": "bash",
		"cwd": g.repo.Dir})
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "subagent": "a1", "call": "c1", "tool": "bash",
		"outcome": OutcomeCompleted, "running": true, "cwd": g.repo.Dir})
	gs, err := e.eng.Guests(g.wt)
	if err != nil || len(gs.Windows) != 0 || len(gs.Suspects) != 1 {
		t.Fatalf("guests: %+v %v", gs, err)
	}
	g.repo.Write("bg.txt", "x\n", 0o644)
	if _, err := e.eng.Sync(context.Background(), g.repo.Dir, engine.SyncOptions{Author: "Test Author"}); err != nil {
		t.Fatal(err)
	}
	if ed := e.lastEdit(g.wt, "bg.txt"); ed.Author != unknownAuthor {
		t.Fatalf("while it runs on: %+v", ed)
	}
}

// TestGuestAfterRelease: the first tool after the session's lease was
// released (which takes a lease again) records its guest window too.
func TestGuestAfterRelease(t *testing.T) {
	e := newEnv(t)
	g := e.guestRepo(false)
	thread := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	if _, _, err := e.eng.ReleaseSession(context.Background(), testAgent, "s1"); err != nil {
		t.Fatal(err)
	}
	path := g.repo.Path("new.txt")
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "write",
		"paths": []string{path}, "scoped": true})
	if gs, err := e.eng.Guests(g.wt); err != nil || len(gs.Windows) != 1 {
		t.Fatalf("guest windows after a release: %+v %v", gs, err)
	}
	g.repo.Write("new.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "write",
		"outcome": OutcomeCompleted, "paths": []string{path}, "scoped": true})
	if ed := e.lastEdit(g.wt, "new.txt"); ed.Thread != thread || !ed.Guest {
		t.Fatalf("guest edit: %+v", ed)
	}
}

// TestGuestStrictLockTimeout: in strict mode, a guest tool whose hook
// can't take its locks is denied.
func TestGuestStrictLockTimeout(t *testing.T) {
	e := newEnv(t)
	g := e.guestRepo(false)
	g.repo.Write(".pairtree/settings.json", `{"shared_checkout": "deny"}`+"\n", 0o644)
	e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	held, err := e.eng.Store().Lock(context.Background(), store.WorktreeLock(g.wt))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	data, _ := json.Marshal(map[string]any{"v": ContractVersion, "agent": testAgent, "cwd": e.repo.Dir,
		"event": EventToolStart, "session": "s1", "call": "c1", "tool": "write",
		"paths": []string{g.repo.Path("new.txt")}, "scoped": true})
	var out, errb bytes.Buffer
	agent := e.agent
	RunEvent(context.Background(), e.eng, bytes.NewReader(data), &out, &errb, Options{
		FindAgent: func() *proc.Process { return agent }, LockWait: 100 * time.Millisecond,
	})
	var res Result
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("%q: %v", out.String(), err)
	}
	if res.Deny == "" {
		t.Fatalf("not denied: %+v (stderr %q)", res, errb.String())
	}
}

// TestGuestPreSyncCredit: a start's sync credits what is there to the
// windows already open, not to the call about to run.
func TestGuestPreSyncCredit(t *testing.T) {
	e := newEnv(t)
	g := e.guestRepo(false)
	e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "a", "tool": "write", "model": "first",
		"paths": []string{g.repo.Path("a.txt")}, "scoped": true})
	g.repo.Write("a.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "b", "tool": "write", "model": "second",
		"paths": []string{g.repo.Path("b.txt")}, "scoped": true})
	if ed := e.lastEdit(g.wt, "a.txt"); ed.Author.Model != "first" {
		t.Fatalf("a.txt: %+v", ed)
	}
}

// TestGuestRunningThenLateEnd: a running end whose window can't stay
// leaves the session's own suspect with its targets (a join's
// included), so its late end settles them even after a leave.
func TestGuestRunningThenLateEnd(t *testing.T) {
	e := newEnv(t)
	g := e.guestRepo(false)
	thread := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	if _, err := e.eng.JoinGuest(context.Background(), g.repo.Dir, engine.JoinOptions{Session: "s1"}); err != nil {
		t.Fatal(err)
	}
	e.mustEvent(map[string]any{"event": EventSubagentStart, "session": "s1", "subagent": "a1", "type": "general"})
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "subagent": "a1", "call": "c1", "tool": "bash"})
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "subagent": "a1", "call": "c1", "tool": "bash",
		"outcome": OutcomeCompleted, "running": true})
	if su, err := e.eng.SuspectOf(thread, testAgent, "s1", "c1"); err != nil || su == nil || len(su.Guests) != 1 {
		t.Fatalf("own suspect: %+v %v", su, err)
	}
	if _, err := e.eng.JoinGuest(context.Background(), g.repo.Dir, engine.JoinOptions{Session: "s1", Leave: true}); err != nil {
		t.Fatal(err)
	}
	g.repo.Write("late.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "subagent": "a1", "call": "c1", "tool": "bash",
		"outcome": OutcomeCompleted})
	if ed := e.lastEdit(g.wt, "late.txt"); ed.Author != unknownAuthor {
		t.Fatalf("late.txt: %+v", ed)
	}
	if gs, _ := e.eng.Guests(g.wt); len(gs.Suspects) != 0 || len(gs.Dirty) != 0 {
		t.Fatalf("guest suspect or dirty mark left: %+v", gs)
	}
	// Its late end synced what it wrote: the next edit is the person's.
	g.repo.Write("person.txt", "x\n", 0o644)
	if _, err := e.eng.Sync(context.Background(), g.repo.Dir, engine.SyncOptions{Author: "Test Author"}); err != nil {
		t.Fatal(err)
	}
	if ed := e.lastEdit(g.wt, "person.txt"); ed.Author != personAuthor {
		t.Fatalf("after the late end: %+v", ed)
	}
}

// TestGuestSettleInterrupted: an end stopped between its guest sync and
// the window's settlement, retried after the person edited there,
// credits that edit to no one.
func TestGuestSettleInterrupted(t *testing.T) {
	e := newEnv(t)
	g := e.guestRepo(false)
	thread := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	path := g.repo.Path("new.txt")
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "write",
		"paths": []string{path}, "scoped": true})
	g.repo.Write("new.txt", "x\n", 0o644)
	before := e.turn(thread)
	e.eng.Fail = func(name string) error {
		if name == "guest-settle" {
			return errors.New("injected")
		}
		return nil
	}
	e.event(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "write",
		"outcome": OutcomeCompleted, "paths": []string{path}, "scoped": true})
	e.eng.Fail = nil
	if ed := e.lastEdit(g.wt, "new.txt"); ed.Thread != thread || !ed.Guest {
		t.Fatalf("the tool's own edit: %+v", ed)
	}
	// As if it stopped there: its window still open, its thread never
	// remembering the call.
	saveTurn(t, e, thread, before)
	g.repo.Write("person.txt", "x\n", 0o644)
	e.event(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "write",
		"outcome": OutcomeCompleted, "paths": []string{path}, "scoped": true})
	if ed := e.lastEdit(g.wt, "person.txt"); ed.Guest || ed.Thread == thread {
		t.Fatalf("person.txt credited to the finished call: %+v", ed)
	}
}

// TestGuestSettleFailedRetried: an end that failed to settle a target
// known only from its start (a shell's folder) keeps it, though its
// window and suspect go; its retried end, naming no paths, settles it.
func TestGuestSettleFailedRetried(t *testing.T) {
	e := newEnv(t)
	g := e.guestRepo(false)
	thread := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "bash", "cwd": g.repo.Dir})
	g.repo.Write("new.txt", "x\n", 0o644)
	e.eng.Fail = func(name string) error {
		if name == "guest-settle" {
			return errors.New("injected")
		}
		return nil
	}
	e.event(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "bash", "outcome": OutcomeCompleted})
	e.eng.Fail = nil
	tu := e.turn(thread)
	if _, open := tu.Windows["c1"]; open || len(tu.Unsettled) != 1 || len(tu.Unsettled[0].Guests) != 1 ||
		slices.Contains(tu.Settled, testAgent+"/s1/c1") {
		t.Fatalf("after the failed end: windows %v, unsettled %+v, settled %v", tu.Windows, tu.Unsettled, tu.Settled)
	}
	if gs, _ := e.eng.Guests(g.wt); len(gs.Windows) != 1 || len(gs.Settled) != 0 {
		t.Fatalf("the failed target: %+v", gs)
	}
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "bash", "outcome": OutcomeCompleted})
	tu = e.turn(thread)
	if len(tu.Unsettled) != 0 || !slices.Contains(tu.Settled, testAgent+"/s1/c1") {
		t.Fatalf("after the retry: unsettled %+v, settled %v", tu.Unsettled, tu.Settled)
	}
	if gs, _ := e.eng.Guests(g.wt); len(gs.Windows) != 0 || len(gs.Settled) != 1 {
		t.Fatalf("the retried target: %+v", gs)
	}
	// Settled: a repeated end syncs nothing there, and the next edit is
	// the person's.
	g.repo.Write("person.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "bash", "outcome": OutcomeCompleted})
	if _, err := e.eng.Sync(context.Background(), g.repo.Dir, engine.SyncOptions{Author: "Test Author"}); err != nil {
		t.Fatal(err)
	}
	if ed := e.lastEdit(g.wt, "person.txt"); ed.Author != personAuthor {
		t.Fatalf("person.txt: %+v", ed)
	}
}

// TestGuestSettleUnrecorded: an end that failed to settle a target and
// then to record it keeps its window, which lists it, so its retried
// pathless end still settles it.
func TestGuestSettleUnrecorded(t *testing.T) {
	e := newEnv(t)
	g := e.guestRepo(false)
	thread := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "bash", "cwd": g.repo.Dir})
	g.repo.Write("new.txt", "x\n", 0o644)
	e.eng.Fail = func(name string) error {
		if name == "guest-settle" || name == "guest-unsettled" {
			return errors.New("injected")
		}
		return nil
	}
	e.event(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "bash", "outcome": OutcomeCompleted})
	e.eng.Fail = nil
	if tu := e.turn(thread); len(tu.Windows["c1"].Guests) != 1 || len(tu.Unsettled) != 0 {
		t.Fatalf("after the unrecorded failure: windows %v, unsettled %+v", tu.Windows, tu.Unsettled)
	}
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "bash", "outcome": OutcomeCompleted})
	tu := e.turn(thread)
	if _, open := tu.Windows["c1"]; open || len(tu.Unsettled) != 0 || !slices.Contains(tu.Settled, testAgent+"/s1/c1") {
		t.Fatalf("after the retry: windows %v, unsettled %+v, settled %v", tu.Windows, tu.Unsettled, tu.Settled)
	}
	if gs, _ := e.eng.Guests(g.wt); len(gs.Windows) != 0 || len(gs.Settled) != 1 {
		t.Fatalf("the retried target: %+v", gs)
	}
}

// TestGuestSettleInterruptedOtherHook: after an end stopped between its
// sync and the settlement, another hook's sync there credits what
// changed since to no one.
func TestGuestSettleInterruptedOtherHook(t *testing.T) {
	e := newEnv(t)
	g := e.guestRepo(false)
	thread := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	path := g.repo.Path("new.txt")
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "write",
		"paths": []string{path}, "scoped": true})
	g.repo.Write("new.txt", "x\n", 0o644)
	before := e.turn(thread)
	e.eng.Fail = func(name string) error {
		if name == "guest-settle" {
			return errors.New("injected")
		}
		return nil
	}
	e.event(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "write",
		"outcome": OutcomeCompleted, "paths": []string{path}, "scoped": true})
	e.eng.Fail = nil
	saveTurn(t, e, thread, before)
	g.repo.Write("person.txt", "x\n", 0o644)
	e.event(map[string]any{"event": EventToolStart, "session": "s1", "call": "c2", "tool": "write",
		"paths": []string{g.repo.Path("other.txt")}, "scoped": true})
	if ed := e.lastEdit(g.wt, "person.txt"); ed.Author != unknownAuthor {
		t.Fatalf("person.txt: %+v", ed)
	}
}

// TestGuestEndSharedWindows: a tool's end in a guest checkout where
// another window of the same session is open credits the session as
// its windows there say: their common model and the turn they share.
func TestGuestEndSharedWindows(t *testing.T) {
	e := newEnv(t)
	g := e.guestRepo(false)
	thread := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c0", "tool": "bash", "model": "local",
		"cwd": g.repo.Dir})
	rel, err := filepath.Rel(e.repo.Dir, g.repo.Path("new.txt"))
	if err != nil {
		t.Fatal(err)
	}
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "write", "model": "guest",
		"paths": []string{rel}, "scoped": true})
	g.repo.Write("new.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "write", "model": "guest",
		"outcome": OutcomeCompleted, "paths": []string{rel}, "scoped": true})
	ed := e.lastEdit(g.wt, "new.txt")
	if ed.Thread != thread || !ed.Guest || ed.Author.Model != engine.CommonModel([]string{"local", "guest"}) {
		t.Fatalf("guest edit: %+v", ed)
	}
}

// TestGuestFallbackEndAfterRelease: an end whose start recorded nothing,
// arriving after the session's lease was released, still finds its
// guest targets and syncs them, as it does while the lease is held (the
// lease is taken again for its sync).
func TestGuestFallbackEndAfterRelease(t *testing.T) {
	for _, release := range []bool{false, true} {
		t.Run(fmt.Sprintf("release=%v", release), func(t *testing.T) {
			e := newEnv(t)
			g := e.guestRepo(false)
			e.bindContract("s1")
			e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
			if release {
				s := e.contractSession("s1")
				s.Lease = nil
				if err := e.eng.SaveSession(s); err != nil {
					t.Fatal(err)
				}
			}
			path := g.repo.Path("new.txt")
			g.repo.Write("new.txt", "x\n", 0o644)
			e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "write",
				"outcome": OutcomeCompleted, "paths": []string{path}, "scoped": true})
			if len(e.editsOf(g.wt)["new.txt"]) == 0 {
				t.Fatal("the end didn't sync its guest checkout")
			}
		})
	}
}
