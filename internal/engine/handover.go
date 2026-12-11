package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/fantashley/pair-tree/internal/store"
)

// Handover is a committed handover of a worktree from one thread to
// another: a new conversation's thread taking over the checkout's
// worktree at its first prompt. It is written in worktree.json with the
// new owner, in one write that commits it; whoever next finds it
// finishes it (finishHandover). See docs/DESIGN.md, "New conversations".
type Handover struct {
	// From is the thread that owned the worktree, To the one that owns
	// it now.
	From string `json:"from"`
	To   string `json:"to"`
	// Head is the worktree's head at the handover: both events name it.
	Head int64     `json:"head"`
	Time time.Time `json:"time"`
	// Detach and Attach are the batch IDs of From's detach and To's
	// attach events.
	Detach string `json:"detach"`
	Attach string `json:"attach"`
	// Agent and Session name the session whose first prompt runs the
	// handover: its record moves to To.
	Agent   string `json:"agent"`
	Session string `json:"session"`
	// Prompt is that prompt, To's first message.
	Prompt HandoverPrompt `json:"prompt"`
}

// HandoverPrompt is the prompt that starts a new conversation's thread.
type HandoverPrompt struct {
	Text   string    `json:"text"`
	Author string    `json:"author,omitempty"`
	Model  string    `json:"model,omitempty"`
	Time   time.Time `json:"time"`
	// PromptID is the agent's own ID for the prompt (OpenTurn.PromptID).
	PromptID string `json:"prompt_id,omitempty"`
	// Batch is the batch ID of its message.
	Batch string `json:"batch"`
}

// ErrHandoverPending says a sync found a committed handover it couldn't
// finish, not holding its threads' locks.
var ErrHandoverPending = errors.New("a handover is being finished")

// ErrHandoverBlocked says a handover can't happen yet: a tool is running,
// another session holds the old thread, or the boundary sync failed.
var ErrHandoverBlocked = errors.New("the worktree can't be handed over yet")

// ownerEventThreads returns the threads whose locks finishing w's
// pending owner event and handover needs.
func (w *Worktree) ownerEventThreads() []string {
	var out []string
	if pe := w.PendingEvent; pe != nil && CheckThreadID(pe.Thread) == nil {
		out = append(out, pe.Thread)
	}
	if h := w.Handover; h != nil {
		for _, t := range []string{h.From, h.To} {
			if CheckThreadID(t) == nil {
				out = append(out, t)
			}
		}
	}
	return out
}

// ownerEventLocks returns the locks finishing w's pending owner event
// and handover needs: w's and those threads'.
func (w *Worktree) ownerEventLocks() []store.LockKey {
	keys := []store.LockKey{store.WorktreeLock(w.ID)}
	for _, t := range w.ownerEventThreads() {
		keys = append(keys, store.ThreadLock(t))
	}
	return keys
}

// OwnerEventLocks returns the locks a writer of the thread needs to
// finish the pending owner events and handovers that name it: those of
// the worktrees it owns, and of the worktrees it handed over or detached
// whose event is still pending (pendingElsewhere). See finishOwnerEvent.
func (e *Engine) OwnerEventLocks(thread string) ([]store.LockKey, error) {
	owned, err := e.ListWorktrees(thread)
	if err != nil {
		return nil, err
	}
	others, err := e.pendingElsewhere(thread)
	if err != nil {
		return nil, err
	}
	var keys []store.LockKey
	for _, w := range append(owned, others...) {
		if w.PendingEvent != nil || w.Handover != nil {
			keys = append(keys, w.ownerEventLocks()...)
		}
	}
	return keys, nil
}

// FinishOwnerEventsHeld finishes the pending owner events and handovers
// that name the thread (see OwnerEventLocks), each whose locks are held;
// the others are left for a writer that holds them.
func (e *Engine) FinishOwnerEventsHeld(held *store.Locks, thread string) error {
	owned, err := e.ListWorktrees(thread)
	if err != nil {
		return err
	}
	others, err := e.pendingElsewhere(thread)
	if err != nil {
		return err
	}
	for _, w := range append(owned, others...) {
		if w.PendingEvent == nil && w.Handover == nil {
			continue
		}
		if e.checkHeld(held, "", w.ownerEventLocks()) != nil {
			continue
		}
		if err := e.finishOwnerEvent(held, &w); err != nil {
			return err
		}
	}
	return nil
}

// FinishOwnerEvents finishes the worktree's pending owner event and
// committed handover, if it has one, under the locks that needs: a
// session starting in its checkout does, before it reads the owner.
func (e *Engine) FinishOwnerEvents(ctx context.Context, wt string) error {
	return e.s.WithLocks(ctx, func() ([]store.LockKey, error) {
		w, err := e.Worktree(wt)
		if err != nil {
			return nil, err
		}
		return w.ownerEventLocks(), nil
	}, func(held *store.Locks) error {
		w, err := e.Worktree(wt)
		if err != nil || w.PendingEvent == nil && w.Handover == nil {
			return err
		}
		return e.finishOwnerEvent(held, w)
	})
}

// HandoverOptions say what HandOverHeld hands over.
type HandoverOptions struct {
	// Worktree goes from thread From to thread To, a new thread (or one
	// an interrupted handover left without thread.json).
	Worktree string
	From     string
	To       string
	// Agent and Session name the pending session whose first prompt
	// runs it.
	Agent   string
	Session string
	Prompt  HandoverPrompt
}

// HandOverHeld hands the worktree over from opts.From to a new thread,
// opts.To, at a new conversation's first prompt: docs/DESIGN.md, "New
// conversations". It closes From's abandoned windows, syncs the
// worktree's checkouts as the person, checks that nothing else can
// write, then commits the handover in one write of worktree.json and
// finishes it: From's detach, To's attach and first message, To's
// thread.json, the session's move to To, its turn. A check or sync that
// fails returns an error wrapping ErrHandoverBlocked, having changed
// nothing but what the sync recorded. The caller holds ThreadLocks(From),
// To's lock and the locks of the worktree's pending owner event.
func (e *Engine) HandOverHeld(ctx context.Context, held *store.Locks, opts HandoverOptions) (*Handover, error) {
	want, err := e.ThreadLocks(opts.From)
	if err != nil {
		return nil, err
	}
	if err := CheckThreadID(opts.To); err != nil {
		return nil, err
	}
	if err := e.checkHeld(held, "handing over worktree "+opts.Worktree, append(want, store.ThreadLock(opts.To))); err != nil {
		return nil, err
	}
	w, err := e.Worktree(opts.Worktree)
	if err != nil {
		return nil, err
	}
	if w.PendingEvent != nil || w.Handover != nil {
		if err := e.checkHeld(held, "handing over worktree "+w.ID, w.ownerEventLocks()); err != nil {
			return nil, err
		}
		if err := e.finishOwnerEvent(held, w); err != nil {
			return nil, err
		}
	}
	if w.Tombstone || w.Owner != opts.From {
		return nil, fmt.Errorf("worktree %s is no longer thread %s's: %w", w.ID, opts.From, ErrOwned)
	}
	if _, err := e.Thread(opts.To); err == nil {
		return nil, fmt.Errorf("thread %s exists already", opts.To)
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if err := e.CheckThreadSettled(opts.From); err != nil {
		return nil, err
	}
	if err := CheckNotReserved(w); err != nil {
		return nil, err
	}
	if _, _, err := e.CloseAbandonedHeld(ctx, held, opts.From, ""); err != nil {
		return nil, err
	}
	turn, err := e.Turn(opts.From)
	if err != nil {
		return nil, err
	}
	if len(turn.Windows) > 0 || turn.Closing != nil {
		return nil, fmt.Errorf("%w: a tool is running in thread %s", ErrHandoverBlocked, opts.From)
	}
	th, err := e.Thread(opts.From)
	if err != nil {
		return nil, err
	}
	sessions, err := e.ThreadSessions(opts.From)
	if err != nil {
		return nil, err
	}
	for _, s := range sessions {
		if s.Agent == opts.Agent && s.ID == opts.Session {
			continue
		}
		state, err := e.LeaseState(&s, th)
		if err != nil {
			return nil, err
		}
		if state == LeaseLive {
			return nil, fmt.Errorf("%w: the live %s session %s records thread %s", ErrHandoverBlocked, s.Agent, s.ID, opts.From)
		}
	}
	// Abandoned guest windows are closed; a live one blocks.
	if err := e.checkNoGuestsHeld(held, w); err != nil {
		if errors.Is(err, ErrToolRunning) {
			return nil, fmt.Errorf("%w: %w", ErrHandoverBlocked, err)
		}
		return nil, err
	}
	// The boundary: what changed on disk until now is the old thread's,
	// the person's.
	p := opts.Prompt
	for _, ref := range w.Checkouts {
		sr, err := e.SyncHeld(ctx, held, ref.ID, SyncOptions{Author: p.Author, IfChanged: true})
		if err != nil {
			if ctx.Err() != nil || isStopped(err) {
				return nil, err
			}
			return nil, fmt.Errorf("%w: syncing checkout %s at %s: %w", ErrHandoverBlocked, ref.ID, ref.Path, err)
		}
		if p.Author == "" && sr.Author.Kind == AuthorHuman {
			p.Author = sr.Author.Name
		}
	}
	if p.Author == "" {
		p.Author = defaultUserName(ctx)
	}
	if w, err = e.Worktree(opts.Worktree); err != nil {
		return nil, err
	}
	head, err := e.Head(w.ID)
	if err != nil {
		return nil, err
	}
	if p.Time.IsZero() {
		p.Time = e.now()
	}
	if p.Batch == "" {
		p.Batch = store.NewID(store.PrefixBatch)
	}
	h := &Handover{From: opts.From, To: opts.To, Head: head.Seq, Time: p.Time,
		Detach: store.NewID(store.PrefixBatch), Attach: store.NewID(store.PrefixBatch),
		Agent: opts.Agent, Session: opts.Session, Prompt: p}
	w.Owner, w.Handover = opts.To, h
	path, err := e.worktreePath(w.ID, WorktreeFile)
	if err != nil {
		return nil, err
	}
	if err := e.s.WriteJSON(path, w); err != nil {
		return nil, err
	}
	if err := e.handoverStep("handover-commit"); err != nil {
		return h, err
	}
	return h, e.finishHandover(held, w)
}

// finishHandover finishes w's committed handover, each step skipped when
// done: From's detach, To's attach and first message, To's thread.json,
// the pending session's move to To, its turn; then clears the record.
// The caller holds w's lock and both threads'.
func (e *Engine) finishHandover(held *store.Locks, w *Worktree) error {
	h := w.Handover
	if h == nil {
		return nil
	}
	if err := e.checkHeld(held, "finishing the handover of "+w.ID, w.ownerEventLocks()); err != nil {
		return err
	}
	head := h.Head
	// The old thread's detach (unless the thread is gone).
	if _, err := e.Thread(h.From); err == nil {
		ev := Event{Kind: EventDetach, Worktree: w.ID, Head: &head, Time: h.Time, Batch: h.Detach, To: h.To}
		if err := e.appendOnce(held, h.From, true, &ev); err != nil {
			return err
		}
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	if err := e.handoverStep("handover-detach"); err != nil {
		return err
	}
	// The new thread, unless a delete took the worktree from it since.
	_, terr := e.Thread(h.To)
	if terr != nil && !errors.Is(terr, ErrNotFound) {
		return terr
	}
	exists := terr == nil
	if exists || w.Owner == h.To && !w.Tombstone {
		ev := Event{Kind: EventAttach, Worktree: w.ID, Head: &head, Time: h.Time, Batch: h.Attach, From: h.From}
		if err := e.appendOnce(held, h.To, false, &ev); err != nil {
			return err
		}
		if err := e.handoverStep("handover-attach"); err != nil {
			return err
		}
		msg := Event{Kind: EventMessage, Role: RoleUser, Author: h.Prompt.Author, Text: h.Prompt.Text,
			Heads: Heads{w.ID: head}, Time: h.Prompt.Time, Batch: h.Prompt.Batch, Model: h.Prompt.Model, PromptID: h.Prompt.PromptID}
		if err := e.appendOnce(held, h.To, false, &msg); err != nil {
			return err
		}
		if err := e.handoverStep("handover-prompt"); err != nil {
			return err
		}
		if !exists {
			// Publishes the thread, with its first events in.
			t := &Thread{ID: h.To, Title: titleFrom(h.Prompt.Text), Created: h.Time}
			if err := e.saveThread(t); err != nil {
				return err
			}
			exists = true
		}
		if err := e.handoverStep("handover-thread"); err != nil {
			return err
		}
	}
	// The pending session moves to the new thread, keeping its lease.
	s, err := e.Session(h.Agent, h.Session)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if err == nil && exists && s.Thread == h.From && s.Handover == h.To {
		t, err := e.Thread(h.To)
		if err != nil {
			return err
		}
		s.Thread, s.Epoch, s.Bound, s.Handover, s.Unbound = h.To, t.Epoch, e.now(), "", ""
		if s.Label == "" {
			s.Label = titleFrom(h.Prompt.Text)
		}
		s.LabelNext = false
		if err := e.SaveSession(s); err != nil {
			return err
		}
		if err := e.handoverStep("handover-session"); err != nil {
			return err
		}
	}
	// Its turn opens on the prompt (the session records nothing in its
	// new thread before the record is cleared: its hooks finish it
	// first).
	if err == nil && exists && s.Thread == h.To {
		turn, err := e.Turn(h.To)
		if err != nil {
			return err
		}
		if turn.Open == nil {
			seq, err := e.eventSeq(h.To, h.Prompt.Batch)
			if err != nil {
				return err
			}
			turn.Open = &OpenTurn{Session: s.ID, Agent: s.Agent, Started: h.Prompt.Time, Prompt: seq, PromptID: h.Prompt.PromptID}
			if err := e.SaveTurnHeld(held, h.To, turn); err != nil {
				return err
			}
		}
		if err := e.handoverStep("handover-turn"); err != nil {
			return err
		}
	}
	w.Handover = nil
	path, err := e.worktreePath(w.ID, WorktreeFile)
	if err != nil {
		return err
	}
	if err := e.s.WriteJSON(path, w); err != nil {
		return err
	}
	return e.handoverStep("handover-clear")
}

// handoverStep is a handover's crash point for tests: a step (stopped
// as by a crash), or a failure Fail injects by the same name (as a hook
// in another package sees an interrupted handover).
func (e *Engine) handoverStep(name string) error {
	if err := e.atStep(name); err != nil {
		return err
	}
	return e.failAt(name)
}

// appendOnce appends the event, in its batch, unless the thread's log has
// that batch already (then it makes the log durable). mustExist says the
// thread must have its thread.json; a new thread's first events are
// appended before it.
func (e *Engine) appendOnce(held *store.Locks, thread string, mustExist bool, ev *Event) error {
	if err := e.checkHeld(held, "appending to thread "+thread, []store.LockKey{store.ThreadLock(thread)}); err != nil {
		return err
	}
	log, err := e.eventsLog(thread)
	if err != nil {
		return err
	}
	has, err := log.HasBatch(ev.Batch)
	if err != nil {
		return err
	}
	if has {
		return log.Sync(held)
	}
	return e.appendEvents(held, thread, mustExist, ev)
}

// eventSeq returns the number of the first event of the batch in the
// thread's log, or 0.
func (e *Engine) eventSeq(thread, batch string) (int64, error) {
	evs, err := e.Events(thread)
	if err != nil {
		return 0, err
	}
	i := slices.IndexFunc(evs, func(ev Event) bool { return ev.Batch == batch })
	if i < 0 {
		return 0, nil
	}
	return evs[i].Seq, nil
}

// WaitingForConversation reports whether the thread is waiting for its
// conversation: it has no user message since it was created, forked (the
// copied events don't count) or last reverted. A new conversation
// started in its checkout continues it rather than starting a thread of
// its own. See docs/DESIGN.md, "New conversations".
func (e *Engine) WaitingForConversation(thread string) (bool, error) {
	t, err := e.Thread(thread)
	if err != nil {
		return false, err
	}
	events, err := e.Events(thread)
	if err != nil {
		return false, err
	}
	var from int64
	if t.Parent != nil {
		from = t.Parent.Event
	}
	for _, ev := range events {
		if ev.Kind == EventRevert && ev.Seq > from {
			from = ev.Seq
		}
	}
	for _, ev := range events {
		if ev.Seq > from && ev.Kind == EventMessage && ev.Role == RoleUser {
			return false, nil
		}
	}
	return true, nil
}
