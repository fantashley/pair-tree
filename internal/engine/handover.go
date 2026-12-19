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
	// Back says it is a return: the worktree goes back to To, an existing
	// thread, at the first prompt of a returning session of To's
	// (Session). Lease is the lease that session takes, and Takeover the
	// sessions whose leases it takes over (the same process runs it now).
	Back     bool         `json:"back,omitempty"`
	Lease    *Lease       `json:"lease,omitempty"`
	Takeover []SessionRef `json:"takeover,omitempty"`
}

// SessionRef names a session record.
type SessionRef struct {
	Agent   string `json:"agent"`
	Session string `json:"session"`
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
	// Heads are the message's heads: a return's, every worktree its
	// thread owns after it; a handover's (none recorded), the worktree
	// alone.
	Heads Heads `json:"heads,omitempty"`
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

// PendingOwnerLocks returns the locks finishing the worktree's pending
// owner event or committed handover needs; none if it has neither.
func (w *Worktree) PendingOwnerLocks() []store.LockKey {
	if w.PendingEvent == nil && w.Handover == nil {
		return nil
	}
	return w.ownerEventLocks()
}

// FinishOwnerEventHeld finishes the worktree's pending owner event and
// committed handover, if it has one and held has the locks that needs
// (PendingOwnerLocks); ok is false if it doesn't.
func (e *Engine) FinishOwnerEventHeld(held *store.Locks, w *Worktree) (ok bool, err error) {
	if w.PendingEvent == nil && w.Handover == nil {
		return true, nil
	}
	if e.checkHeld(held, "", w.ownerEventLocks()) != nil {
		return false, nil
	}
	return true, e.finishOwnerEvent(held, w)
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
	// Back makes it a return (To exists: see Handover.Back), Lease the
	// lease the session takes, Takeover the live sessions of From or To
	// whose leases it takes over.
	Back     bool
	Lease    *Lease
	Takeover []SessionRef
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
	if opts.Back {
		more, err := e.ThreadLocks(opts.To)
		if err != nil {
			return nil, err
		}
		want = append(want, more...)
	} else {
		want = append(want, store.ThreadLock(opts.To))
	}
	if err := e.checkHeld(held, "handing over worktree "+opts.Worktree, want); err != nil {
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
	threads := []string{opts.From}
	if opts.Back {
		// A return: To is the returning session's own thread.
		if _, err := e.Thread(opts.To); err != nil {
			return nil, err
		}
		threads = append(threads, opts.To)
	} else if _, err := e.Thread(opts.To); err == nil {
		return nil, fmt.Errorf("thread %s exists already", opts.To)
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	for _, t := range threads {
		if err := e.CheckThreadSettled(t); err != nil {
			if opts.Back {
				// It passes: the return tries again later.
				return nil, fmt.Errorf("%w: %w", ErrHandoverBlocked, err)
			}
			return nil, err
		}
	}
	if err := CheckNotReserved(w); err != nil {
		if opts.Back {
			return nil, fmt.Errorf("%w: %w", ErrHandoverBlocked, err)
		}
		return nil, err
	}
	if opts.Back {
		// Nothing is captured before both threads are known to be free
		// of running tools.
		for _, t := range threads {
			ws, _, err := e.Windows(t, "")
			if err != nil {
				return nil, err
			}
			for _, w := range ws {
				if w.Abandoned == "" {
					return nil, fmt.Errorf("%w: a tool is running in thread %s", ErrHandoverBlocked, t)
				}
			}
			turn, err := e.Turn(t)
			if err != nil {
				return nil, err
			}
			if turn.Closing != nil {
				return nil, fmt.Errorf("%w: thread %s's tools that ended unseen are being recorded", ErrHandoverBlocked, t)
			}
		}
	}
	for _, t := range threads {
		if _, _, err := e.CloseAbandonedHeld(ctx, held, t, ""); err != nil {
			return nil, err
		}
		turn, err := e.Turn(t)
		if err != nil {
			return nil, err
		}
		if len(turn.Windows) > 0 || turn.Closing != nil {
			return nil, fmt.Errorf("%w: a tool is running in thread %s", ErrHandoverBlocked, t)
		}
		th, err := e.Thread(t)
		if err != nil {
			return nil, err
		}
		sessions, err := e.ThreadSessions(t)
		if err != nil {
			return nil, err
		}
		for _, s := range sessions {
			ref := SessionRef{Agent: s.Agent, Session: s.ID}
			if ref == (SessionRef{Agent: opts.Agent, Session: opts.Session}) || slices.Contains(opts.Takeover, ref) {
				continue
			}
			state, err := e.LeaseState(&s, th)
			if err != nil {
				return nil, err
			}
			if state == LeaseLive {
				return nil, fmt.Errorf("%w: the live %s session %s records thread %s", ErrHandoverBlocked, s.Agent, s.ID, t)
			}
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
	var others []Worktree
	if opts.Back {
		// The prompt's own sync: the returning thread's other checkouts,
		// as the person, into it.
		if others, err = e.ListWorktrees(opts.To); err != nil {
			return nil, err
		}
		for _, o := range others {
			for _, ref := range o.Checkouts {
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
	if opts.Back {
		// Every worktree the thread owns once it has this one back.
		p.Heads = Heads{w.ID: head.Seq}
		for _, o := range others {
			oh, err := e.Head(o.ID)
			if err != nil {
				return nil, err
			}
			p.Heads[o.ID] = oh.Seq
		}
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
	if opts.Back {
		h.Back, h.Lease, h.Takeover = true, opts.Lease, opts.Takeover
	}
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
	if h.Back {
		// A return takes over the leases its check allowed, only now
		// that it is committed.
		if err := e.takeOverHeld(held, h); err != nil {
			return err
		}
		if err := e.handoverStep("handover-leases"); err != nil {
			return err
		}
	}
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
		heads := h.Prompt.Heads
		if len(heads) == 0 {
			heads = Heads{w.ID: head}
		}
		msg := Event{Kind: EventMessage, Role: RoleUser, Author: h.Prompt.Author, Text: h.Prompt.Text,
			Heads: heads, Time: h.Prompt.Time, Batch: h.Prompt.Batch, Model: h.Prompt.Model, PromptID: h.Prompt.PromptID, OpensTurn: OpensTurn(true)}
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
	// The pending session moves to the new thread, keeping its lease; a
	// returning one takes the lease the return recorded.
	s, err := e.Session(h.Agent, h.Session)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if err == nil && h.Back && s.Thread == h.To && s.Return != nil && s.Return.Worktree == w.ID {
		// A continuation retires the session it continues as it takes
		// the lease (before it is saved, so a finish after a crash
		// does it again); its open turn gives way to the prompt's.
		if s.Continues != "" {
			c, err := e.Session(s.Agent, s.Continues)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			if err == nil && c.Thread == h.To && (c.Lease != nil || c.Unbound == "" || c.Return != nil || c.Shared != nil) {
				// Returning itself or not, it records nothing again.
				c.Lease, c.Unbound, c.Return, c.Shared = nil, fmt.Sprintf("session %s continues it", s.ID), nil, nil
				if err := e.SaveSession(c); err != nil {
					return err
				}
			}
		}
		s.Return, s.Unbound, s.Shared, s.Lease, s.Bound = nil, "", nil, h.Lease, e.now()
		if s.LabelNext {
			if s.Label == "" {
				s.Label = titleFrom(h.Prompt.Text)
			}
			s.LabelNext = false
		}
		if err := e.SaveSession(s); err != nil {
			return err
		}
		if err := e.handoverStep("handover-session"); err != nil {
			return err
		}
	}
	if err == nil && !h.Back && exists && s.Thread == h.From && s.Handover == h.To {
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
	// first), unless its lease was released meanwhile: nothing would
	// close that turn.
	if err == nil && exists && s.Thread == h.To && s.Lease != nil {
		turn, err := e.Turn(h.To)
		if err != nil {
			return err
		}
		seq, err := e.eventSeq(h.To, h.Prompt.Batch)
		if err != nil {
			return err
		}
		// A return's thread may have a turn open still, left by a
		// session whose lease is gone by now: the prompt's replaces it.
		own := turn.Open != nil && turn.Open.Session == s.ID && turn.Open.Agent == s.Agent && turn.Open.Prompt == seq
		if turn.Open == nil || h.Back && !own {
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

// takeOverHeld clears the leases of the sessions a committed return
// takes over, and closes their open turns. The caller holds both
// threads' locks.
func (e *Engine) takeOverHeld(held *store.Locks, h *Handover) error {
	for _, ref := range h.Takeover {
		s, err := e.Session(ref.Agent, ref.Session)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if s.Thread != h.From && s.Thread != h.To {
			continue // moved since: none of the return's business
		}
		if s.Lease != nil {
			s.Lease = nil
			if err := e.SaveSession(s); err != nil {
				return err
			}
		}
		turn, err := e.Turn(s.Thread)
		if err != nil {
			return err
		}
		if turn.Open != nil && turn.Open.Session == s.ID && turn.Open.Agent == s.Agent {
			turn.Open = nil
			if err := e.SaveTurnHeld(held, s.Thread, turn); err != nil {
				return err
			}
		}
	}
	return nil
}

// maxReturnSteps bounds the walk LeftByHandovers makes.
const maxReturnSteps = 64

// LeftByHandovers reports whether the worktree left the thread only by
// handovers: walking back through time from its owner, each owner got it
// by an attach whose `from` thread's paired detach (to that owner, at
// the same head) is that thread's last ownership event of it before the
// walk's point there, until the thread is reached. A thread may come up
// more than once; a manual attach or detach, a revert's detach, or a
// thread that is gone breaks the walk. See docs/DESIGN.md, "New
// conversations".
func (e *Engine) LeftByHandovers(w *Worktree, thread string) (bool, error) {
	if w.Owner == "" || w.Owner == thread || w.Tombstone {
		return false, nil
	}
	logs := map[string][]Event{}
	points := map[string]int{} // per thread: events before this index
	read := func(t string) ([]Event, error) {
		if evs, ok := logs[t]; ok {
			return evs, nil
		}
		if _, err := e.Thread(t); err != nil {
			return nil, err
		}
		evs, err := e.Events(t)
		if err != nil {
			return nil, err
		}
		logs[t], points[t] = evs, len(evs)
		return evs, nil
	}
	// last returns the index of t's last ownership event of w before its
	// point, or -1.
	last := func(t string) (int, error) {
		evs, err := read(t)
		if err != nil {
			return -1, err
		}
		for i := points[t] - 1; i >= 0; i-- {
			ev := evs[i]
			switch {
			case (ev.Kind == EventAttach || ev.Kind == EventDetach) && ev.Worktree == w.ID,
				ev.Kind == EventRevert && slices.Contains(ev.Detached, w.ID):
				return i, nil
			}
		}
		return -1, nil
	}
	y := w.Owner
	for step := 0; step < maxReturnSteps; step++ {
		i, err := last(y)
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		if err != nil || i < 0 {
			return false, err
		}
		att := logs[y][i]
		if att.Kind != EventAttach || att.From == "" || att.Head == nil {
			return false, nil
		}
		x := att.From
		points[y] = i
		j, err := last(x)
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		if err != nil || j < 0 {
			return false, err
		}
		det := logs[x][j]
		if det.Kind != EventDetach || det.To != y || det.Head == nil || *det.Head != *att.Head {
			return false, nil
		}
		points[x] = j
		if x == thread {
			return true, nil
		}
		y = x
	}
	return false, nil
}
