package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/proc"
	"github.com/fantashley/pair-tree/internal/store"
)

// handoverEnv is a worktree with two checkouts owned by a thread that
// holds a conversation, and a pending session bound to it.
type handoverEnv struct {
	e        *Engine
	w        Worktree
	a, b     string
	from, to string
	co       string
}

const handoverAgent = "test-agent"

func newHandoverEnv(t *testing.T) *handoverEnv {
	t.Helper()
	e := newEngine(t)
	e.ProcessAlive = func(proc.Process) (bool, error) { return true, nil }
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	tc, err := e.CreateThread(context.Background(), ThreadOptions{Prompt: "the first conversation", Author: "Person", Worktree: w.ID})
	if err != nil {
		t.Fatal(err)
	}
	_, ref, err := e.CheckoutAt(a)
	if err != nil {
		t.Fatal(err)
	}
	h := &handoverEnv{e: e, w: w, a: a, b: b, from: tc.Thread.ID, to: store.NewID(store.PrefixThread), co: ref.ID}
	s := &Session{ID: "s1", Agent: handoverAgent, Thread: h.from, Checkout: ref.ID, Bound: e.now(), Started: e.now(),
		Lease: &Lease{ID: "l1", PID: 4242, Start: "1", Seen: e.now()}, Handover: h.to}
	if err := e.SaveSession(s); err != nil {
		t.Fatal(err)
	}
	return h
}

// handOver runs the handover with the locks the hooks take.
func (h *handoverEnv) handOver(ctx context.Context) error {
	return h.e.s.WithLocks(ctx, func() ([]store.LockKey, error) {
		keys, err := h.e.ThreadLocks(h.from)
		if err != nil {
			return nil, err
		}
		more, err := h.e.OwnerEventLocks(h.from)
		if err != nil {
			return nil, err
		}
		return append(append(keys, more...), store.ThreadLock(h.to)), nil
	}, func(held *store.Locks) error {
		_, err := h.e.HandOverHeld(ctx, held, HandoverOptions{Worktree: h.w.ID, From: h.from, To: h.to,
			Agent: handoverAgent, Session: "s1", Prompt: HandoverPrompt{Text: "A new conversation\nwith more", PromptID: "p1"}})
		return err
	})
}

// check verifies a finished handover: the owner, both threads' events,
// the new thread, the session and its turn.
func (h *handoverEnv) check(t *testing.T, fromGone bool) {
	t.Helper()
	e := h.e
	w, err := e.Worktree(h.w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if w.Owner != h.to || w.Handover != nil || w.PendingEvent != nil {
		t.Fatalf("worktree after the handover: owner %s, handover %+v, pending %+v", w.Owner, w.Handover, w.PendingEvent)
	}
	var head int64
	if !fromGone {
		evs := events(t, e, h.from)
		var detaches []Event
		for _, ev := range evs {
			if ev.Kind == EventDetach {
				detaches = append(detaches, ev)
			}
		}
		if len(detaches) != 1 || detaches[0].To != h.to || detaches[0].Worktree != h.w.ID {
			t.Fatalf("old thread's detaches %+v", detaches)
		}
		head = *detaches[0].Head
	}
	evs := events(t, e, h.to)
	if len(evs) != 2 || evs[0].Kind != EventAttach || evs[0].From != h.from || evs[1].Kind != EventMessage ||
		evs[1].Role != RoleUser || evs[1].Text != "A new conversation\nwith more" || evs[1].Heads[h.w.ID] != *evs[0].Head {
		t.Fatalf("new thread's events %+v", evs)
	}
	if !fromGone && *evs[0].Head != head {
		t.Fatalf("attach at %d, detach at %d", *evs[0].Head, head)
	}
	th, err := e.Thread(h.to)
	if err != nil || th.Title != "A new conversation" {
		t.Fatalf("new thread %+v %v", th, err)
	}
	s, err := e.Session(handoverAgent, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if s.Thread != h.to || s.Handover != "" || s.Lease == nil || s.Label != "A new conversation" {
		t.Fatalf("session %+v", s)
	}
	turn, err := e.Turn(h.to)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Open == nil || turn.Open.Prompt != evs[1].Seq || turn.Open.Session != "s1" || turn.Open.PromptID != "p1" {
		t.Fatalf("turn %+v", turn)
	}
	if waiting, err := e.WaitingForConversation(h.to); err != nil || waiting {
		t.Fatalf("the new thread waits: %v %v", waiting, err)
	}
}

func TestHandover(t *testing.T) {
	h := newHandoverEnv(t)
	e := h.e
	if waiting, err := e.WaitingForConversation(h.from); err != nil || waiting {
		t.Fatalf("a thread with a prompt waits: %v %v", waiting, err)
	}
	// The person's edit before the prompt is the old thread's.
	write(t, h.a, "mod.txt", "before\n", 0o644)
	if err := h.handOver(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.check(t, false)
	edits := allEdits(t, e, h.w.ID)
	last := edits[len(edits)-1]
	if last.Path != "mod.txt" || last.Thread != h.from || last.Author.Kind != AuthorHuman {
		t.Fatalf("the boundary edit %+v", last)
	}
	// A second handover of the same worktree from the old thread is
	// refused: it no longer owns it.
	h2 := *h
	h2.to = store.NewID(store.PrefixThread)
	if err := h2.handOver(context.Background()); !errors.Is(err, ErrOwned) {
		t.Fatalf("handover from a former owner: %v", err)
	}
}

// TestHandoverBlocked: a window open in the old thread, or another live
// session on it, blocks the handover, changing nothing.
func TestHandoverBlocked(t *testing.T) {
	h := newHandoverEnv(t)
	e := h.e
	other := &Session{ID: "s0", Agent: handoverAgent, Thread: h.from, Checkout: h.co, Bound: e.now(),
		Lease: &Lease{ID: "l0", PID: 4243, Start: "1", Seen: e.now()}}
	if err := e.SaveSession(other); err != nil {
		t.Fatal(err)
	}
	if err := h.handOver(context.Background()); !errors.Is(err, ErrHandoverBlocked) {
		t.Fatalf("with another live session: %v", err)
	}
	if w, _ := e.Worktree(h.w.ID); w.Owner != h.from || w.Handover != nil {
		t.Fatalf("worktree %+v", w)
	}
	if _, err := e.Thread(h.to); !errors.Is(err, ErrNotFound) {
		t.Fatalf("new thread: %v", err)
	}
	other.Lease = nil
	if err := e.SaveSession(other); err != nil {
		t.Fatal(err)
	}
	turn := &Turn{Windows: map[string]Window{"call": {Session: "s0", Agent: handoverAgent, Tool: "bash", Opened: e.now(),
		Limit: int64(time.Hour / time.Second), Lease: "l0"}}}
	if err := e.s.WithLocks(context.Background(), func() ([]store.LockKey, error) { return e.ThreadLocks(h.from) },
		func(held *store.Locks) error { return e.SaveTurnHeld(held, h.from, turn) }); err != nil {
		t.Fatal(err)
	}
	// s0's window is abandoned (its lease is gone): closed, not blocking.
	if err := h.handOver(context.Background()); err != nil {
		t.Fatalf("with an abandoned window: %v", err)
	}
	h.check(t, false)
}

// TestHandoverInterrupted stops the handover at each of its steps, then
// lets each kind of writer that finds it finish it: a sync of either
// checkout, a message appended to the old thread, the old thread's
// revert, its delete.
func TestHandoverInterrupted(t *testing.T) {
	steps := []string{"handover-commit", "handover-detach", "handover-attach", "handover-prompt", "handover-thread",
		"handover-session", "handover-turn", "handover-clear"}
	finishers := map[string]func(t *testing.T, h *handoverEnv) bool{
		"sync": func(t *testing.T, h *handoverEnv) bool {
			doSync(t, h.e, h.b, SyncOptions{})
			return false
		},
		"append": func(t *testing.T, h *handoverEnv) bool {
			appendMsg(t, h.e, h.from, MessageOptions{Role: RoleAgent, Author: "agent", Text: "late reply"})
			return false
		},
		"revert": func(t *testing.T, h *handoverEnv) bool {
			// After the thread's attach: it owned the worktree then.
			to := events(t, h.e, h.from)[0].Seq
			res, err := h.e.Revert(context.Background(), h.from, RevertOptions{To: &to, Author: "Person"})
			if err != nil {
				t.Fatal(err)
			}
			// Detached after the target: left alone.
			if len(res.Left) != 1 || res.Left[0] != h.w.ID || len(res.Detached) != 0 {
				t.Fatalf("revert %+v", res)
			}
			return false
		},
		"delete": func(t *testing.T, h *handoverEnv) bool {
			if _, err := h.e.DeleteThread(context.Background(), h.from, true); err != nil {
				t.Fatal(err)
			}
			return true
		},
	}
	for _, step := range steps {
		for name, finish := range finishers {
			t.Run(step+"/"+name, func(t *testing.T) {
				h := newHandoverEnv(t)
				crash := errors.New("crash")
				h.e.step = func(n string) error {
					if n == step {
						return crash
					}
					return nil
				}
				if err := h.handOver(context.Background()); !errors.Is(err, crash) {
					t.Fatalf("handover: %v", err)
				}
				h.e.step = nil
				gone := finish(t, h)
				h.check(t, gone)
			})
		}
	}
}

// TestRevertLeavesDetachedSince: a worktree the thread detached after
// the target is left alone even though the thread owns it again, and
// its current head stays in the revert's heads.
func TestRevertLeavesDetachedSince(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	w, a, _ := twoCheckouts(t, e, r)
	tc, err := e.CreateThread(ctx, ThreadOptions{Prompt: "one", Author: "Person", Worktree: w.ID})
	if err != nil {
		t.Fatal(err)
	}
	thread := tc.Thread.ID
	target := events(t, e, thread)[len(events(t, e, thread))-1].Seq
	write(t, a, "mod.txt", "the thread's\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	if _, _, err := e.Detach(ctx, w.ID, thread); err != nil {
		t.Fatal(err)
	}
	write(t, a, "mod.txt", "someone else's\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	if _, _, err := e.Attach(ctx, w.ID, thread); err != nil {
		t.Fatal(err)
	}
	head := headOf(t, e, w.ID).Seq
	res, err := e.Revert(ctx, thread, RevertOptions{To: &target, Author: "Person"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Left) != 1 || res.Left[0] != w.ID || len(res.Detached) != 0 {
		t.Fatalf("revert %+v", res)
	}
	if got, err := os.ReadFile(filepath.Join(a, "mod.txt")); err != nil || string(got) != "someone else's\n" {
		t.Fatalf("mod.txt %q %v", got, err)
	}
	if res.Heads[w.ID] != head {
		t.Fatalf("heads %+v, want %s at %d", res.Heads, w.ID, head)
	}
	if got, _ := e.Worktree(w.ID); got.Owner != thread {
		t.Fatalf("owner %s", got.Owner)
	}
}

// TestHandoverDeleteKeepsHistory: deleting the new conversation's thread
// keeps (tombstones) the worktree the old thread handed over, so the old
// thread can still be forked from before its handover; a preview of the
// delete writes nothing, an unfinished handover included.
func TestHandoverDeleteKeepsHistory(t *testing.T) {
	h := newHandoverEnv(t)
	e := h.e
	ctx := context.Background()
	crash := errors.New("crash")
	e.step = func(n string) error {
		if n == "handover-thread" {
			return crash
		}
		return nil
	}
	if err := h.handOver(ctx); !errors.Is(err, crash) {
		t.Fatalf("handover: %v", err)
	}
	e.step = nil
	// The new thread isn't published yet: deleting the old one previews.
	before := len(events(t, e, h.from))
	if _, err := e.DeleteThread(ctx, h.from, false); err != nil {
		t.Fatal(err)
	}
	if w, _ := e.Worktree(h.w.ID); w.Handover == nil || len(events(t, e, h.from)) != before {
		t.Fatalf("the preview wrote: %+v", w)
	}
	doSync(t, e, h.a, SyncOptions{})
	h.check(t, false)
	p, err := e.DeleteThread(ctx, h.to, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Deleted) != 0 || len(p.Tombstoned) != 1 || p.Tombstoned[0] != h.w.ID {
		t.Fatalf("delete %+v", p)
	}
	evs := events(t, e, h.from)
	at := evs[len(evs)-1].Seq - 1
	f, err := e.ForkThread(ctx, h.from, ForkOptions{At: &at})
	if err != nil || len(f.Worktrees) != 1 {
		t.Fatalf("fork before the handover: %+v %v", f, err)
	}
}

// TestHandoverPendingSync: a sync that can't finish a committed handover
// (it lacks the old thread's lock) refuses rather than record edits for
// a thread that may not exist yet; a guest's locks include them.
func TestHandoverPendingSync(t *testing.T) {
	h := newHandoverEnv(t)
	e := h.e
	ctx := context.Background()
	crash := errors.New("crash")
	e.step = func(n string) error {
		if n == "handover-commit" {
			return crash
		}
		return nil
	}
	if err := h.handOver(ctx); !errors.Is(err, crash) {
		t.Fatalf("handover: %v", err)
	}
	e.step = nil
	write(t, h.a, "mod.txt", "meanwhile\n", 0o644)
	keys, err := e.SyncLocks(h.w.ID, h.co)
	if err != nil {
		t.Fatal(err)
	}
	err = e.s.WithLocks(ctx, func() ([]store.LockKey, error) { return keys, nil }, func(held *store.Locks) error {
		_, err := e.SyncHeld(ctx, held, h.co, SyncOptions{Hook: true})
		return err
	})
	if !errors.Is(err, ErrHandoverPending) {
		t.Fatalf("sync without the old thread's lock: %v", err)
	}
	gk, err := e.GuestLocks(store.NewID(store.PrefixThread), GuestRef{Worktree: h.w.ID, Checkout: h.co})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(gk, store.ThreadLock(h.from)) || !slices.Contains(gk, store.ThreadLock(h.to)) {
		t.Fatalf("guest locks %v", gk)
	}
	doSync(t, e, h.a, SyncOptions{})
	h.check(t, false)
}

// TestHandoverFinishedAfterRelease: a committed handover whose session's
// lease was released before it was finished (the agent gone, its lease
// released as stale) opens no turn for it: nothing would ever close it.
func TestHandoverFinishedAfterRelease(t *testing.T) {
	h := newHandoverEnv(t)
	e := h.e
	ctx := context.Background()
	crash := errors.New("crash")
	e.step = func(n string) error {
		if n == "handover-commit" {
			return crash
		}
		return nil
	}
	if err := h.handOver(ctx); !errors.Is(err, crash) {
		t.Fatalf("handover: %v", err)
	}
	e.step = nil
	s, err := e.Session(handoverAgent, "s1")
	if err != nil {
		t.Fatal(err)
	}
	s.Lease = nil
	if err := e.SaveSession(s); err != nil {
		t.Fatal(err)
	}
	if err := e.FinishOwnerEvents(ctx, h.w.ID); err != nil {
		t.Fatal(err)
	}
	if s, _ := e.Session(handoverAgent, "s1"); s.Thread != h.to {
		t.Errorf("session on %q, want %s", s.Thread, h.to)
	}
	turn, err := e.Turn(h.to)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Open != nil {
		t.Errorf("turn opened for a released session: %+v", turn.Open)
	}
}
