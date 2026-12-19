package hooks

import (
	"errors"
	"fmt"
	"strings"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/store"
)

// Returns: a session bound before, resumed after its thread lost its
// checkout's worktree only by handovers, is returning; its first prompt
// hands the worktree back to its thread. See docs/DESIGN.md, "New
// conversations".

// returnable says whether the session s, bound to thread, whose
// checkout's worktree its thread no longer owns, may return: it starts
// in that checkout, the worktree is another thread's, isn't reserved,
// and left thread only by handovers. Otherwise it gives the reason it
// can't, for the displaced warning ("" when nothing better than the
// owner's name can be said). The caller holds the thread's locks.
func (h *handler) returnable(s *engine.Session, thread string) (*engine.Return, string, error) {
	if s.Handover != "" || s.Checkout == "" {
		return nil, "", nil
	}
	if err := h.eng.CheckThreadSettled(thread); err != nil {
		return nil, "", nil
	}
	co, err := h.eng.Checkout(s.Checkout)
	if errors.Is(err, engine.ErrNotFound) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	if _, ref := h.checkoutAround(); ref == nil || ref.ID != co.ID {
		return nil, "it was resumed outside its checkout " + co.Path, nil
	}
	w, err := h.eng.Worktree(co.Worktree)
	if errors.Is(err, engine.ErrNotFound) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	if w.Handover != nil || w.PendingEvent != nil {
		// Changing hands, unfinished: judged again at its prompt, once
		// that is finished.
		return h.returnHere(w), "", nil
	}
	if w.Tombstone || w.Owner == "" || w.Owner == thread {
		return nil, "", nil
	}
	if engine.CheckNotReserved(w) != nil {
		return nil, "a revert holds the checkout", nil
	}
	ok, err := h.eng.LeftByHandovers(w, thread)
	if err != nil {
		return nil, "", err
	}
	if !ok {
		return nil, "the checkout's worktree changed hands by other means than a new conversation (detached or attached by hand, or by a revert)", nil
	}
	return h.returnHere(w), "", nil
}

// returnHere returns a return to w from this hook's process.
func (h *handler) returnHere(w *engine.Worktree) *engine.Return {
	r := &engine.Return{Worktree: w.ID}
	if p := h.findAgent(); p != nil {
		r.PID, r.Start = p.PID, p.Start
	}
	return r
}

// markReturning makes s returning with r: unbound, holding no lease,
// marked shared while a live session records the checkout; it saves
// the record and warns. The caller holds the thread's locks.
func (h *handler) markReturning(s *engine.Session, thread string, r *engine.Return) error {
	s.Lease, s.Return, s.Handover = nil, r, ""
	owner := ""
	if w, err := h.eng.Worktree(r.Worktree); err == nil {
		owner = w.Owner
	}
	s.Unbound = fmt.Sprintf("returning: its first prompt hands checkout %s back to thread %s", s.Checkout, thread)
	holder, err := h.returnShared(s)
	if err != nil {
		return err
	}
	s.Shared = holder
	if err := h.eng.SaveSession(s); err != nil {
		return err
	}
	msg := fmt.Sprintf("Pairtree: this session's thread %s no longer owns this checkout: thread %s, another conversation, took it over. "+
		"This session isn't recorded until its first prompt, which hands the checkout back to thread %s.", thread, owner, thread)
	if holder != nil {
		msg += fmt.Sprintf(" Session %s (%s) records the checkout now: end it first, or that prompt isn't recorded.", holder.With, holder.Agent)
	}
	h.warn("%s", msg)
	h.res.Warning = msg
	h.returnSaid.warning, h.returnSaid.context = msg, ""
	if holder != nil && h.sharedDenied(holder) {
		h.res.Context = msg + " Pairtree blocks this session's tools until then (the project's .pairtree/settings.json sets \"shared_checkout\": \"deny\"). Tell the user this before doing anything else."
		h.returnSaid.context = h.res.Context
	}
	return nil
}

// returnShared returns the shared mark of a returning session: the live
// session of the thread that owns the worktree it returns to, if any,
// with the process the session was resumed in; nil if none.
func (h *handler) returnShared(s *engine.Session) (*engine.Shared, error) {
	r := s.Return
	if r == nil {
		return nil, nil
	}
	w, err := h.eng.Worktree(r.Worktree)
	if errors.Is(err, engine.ErrNotFound) {
		return nil, nil
	}
	if err != nil || w.Owner == "" || w.Owner == s.Thread {
		return nil, err
	}
	t, err := h.eng.Thread(w.Owner)
	if errors.Is(err, engine.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sessions, err := h.eng.ThreadSessions(w.Owner)
	if err != nil {
		return nil, err
	}
	for _, o := range sessions {
		state, err := h.eng.LeaseState(&o, t)
		if err != nil {
			return nil, err
		}
		if state != engine.LeaseLive {
			continue
		}
		sh := &engine.Shared{With: o.ID, Agent: o.Agent, Thread: w.Owner, Checkout: s.Checkout, PID: r.PID, Start: r.Start, Time: h.now()}
		if s.Shared != nil && s.Shared.With == o.ID && s.Shared.Agent == o.Agent && s.Shared.Thread == w.Owner {
			sh.Time = s.Shared.Time
		}
		return sh, nil
	}
	return nil, nil
}

// returnProcess reports whether this hook runs in the process the
// returning session was resumed in (or neither can be found).
func (h *handler) returnProcess(r *engine.Return) bool {
	p := h.findAgent()
	if r.PID == 0 || p == nil {
		return r.PID == 0 && p == nil
	}
	return p.PID == r.PID && p.Start == r.Start
}

// returning handles any event of a returning session s, bound to t,
// holding t's locks and those of the thread that owns the worktree it
// returns to. It refreshes the session's shared mark, and runs the
// return at its first user prompt from its process. done is false if
// the worktree is t's again (another session of t returned it): s
// returns no longer, and the event goes on as any.
func (h *handler) returning(held *store.Locks, s *engine.Session, t *engine.Thread) (done bool, err error) {
	w, err := h.eng.Worktree(s.Return.Worktree)
	if err != nil && !errors.Is(err, engine.ErrNotFound) {
		return true, err
	}
	if err == nil && (w.Handover != nil || w.PendingEvent != nil) {
		// Another owner change of the worktree, committed, unfinished:
		// finished first (its locks are among the hook's: returnLocks),
		// so the history the return walks is whole.
		ok, err := h.eng.FinishOwnerEventHeld(held, w)
		if err != nil {
			return true, err
		}
		if !ok {
			return true, errSessionMoved // again, with its locks
		}
		if w, err = h.eng.Worktree(s.Return.Worktree); err != nil {
			return true, err
		}
		if w.Handover != nil || w.PendingEvent != nil {
			return true, errSessionMoved
		}
	}
	if err == nil && w.Owner == t.ID && !w.Tombstone {
		// Handed back meanwhile: recorded as usual, and what an earlier
		// attempt of this hook said about returning no longer holds.
		s.Return, s.Unbound, s.Shared = nil, "", nil
		if h.res.Warning == h.returnSaid.warning {
			h.res.Warning = ""
		}
		if h.res.Context == h.returnSaid.context {
			h.res.Context = ""
		}
		return false, h.eng.SaveSession(s)
	}
	sh, err := h.returnShared(s)
	if err != nil {
		return true, err
	}
	if !sameShared(sh, s.Shared) {
		s.Shared = sh
		if err := h.eng.SaveSession(s); err != nil {
			return true, err
		}
	}
	if !h.returnPrompting(s) {
		return true, nil
	}
	h.returnPrompt = true
	return true, h.returnCheckout(held, s, t, w)
}

// returnPrompting reports whether this event is a returning session's
// user prompt from the process it was resumed in: the one that runs its
// return.
func (h *handler) returnPrompting(s *engine.Session) bool {
	return s.Return != nil && h.ev.Event == EventPrompt && strings.TrimSpace(h.ev.Text) != "" && h.returnProcess(s.Return)
}

func sameShared(a, b *engine.Shared) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.With == b.With && a.Agent == b.Agent && a.Thread == b.Thread && a.Checkout == b.Checkout && a.PID == b.PID && a.Start == b.Start
}

// returnCheckout runs the return at the returning session's first
// prompt: the worktree goes back from its owner to t, and the prompt is
// recorded in t. A return that can't happen yet returns an error
// wrapping engine.ErrHandoverBlocked, having changed nothing; one that
// can't happen at all leaves the session displaced.
func (h *handler) returnCheckout(held *store.Locks, s *engine.Session, t *engine.Thread, w *engine.Worktree) error {
	if w != nil && !w.Tombstone {
		// A revert's reservation passes (an interrupted one may have left
		// the worktree ownerless meanwhile).
		if err := engine.CheckNotReserved(w); err != nil {
			return fmt.Errorf("%w: %w", engine.ErrHandoverBlocked, err)
		}
	}
	ok := w != nil && !w.Tombstone && w.Owner != ""
	if ok {
		var err error
		if ok, err = h.eng.LeftByHandovers(w, t.ID); err != nil {
			return err
		}
	}
	if !ok {
		s.Return, s.Shared = nil, nil
		s.Lease, s.Unbound = nil, fmt.Sprintf("its checkout %s no longer belongs to thread %s", s.Checkout, t.ID)
		if err := h.eng.SaveSession(s); err != nil {
			return err
		}
		advice := "Start a new session to record a new conversation."
		if n := h.lastOwnedEvent(t.ID); n > 0 {
			advice = fmt.Sprintf("To go on recorded, run `pair-tree thread fork %s --at %d` and `pair-tree worktree mount` with the fork's worktree, "+
				"then start a new session in that folder: it gets the conversation as context.", t.ID, n)
		}
		msg := fmt.Sprintf("Pairtree: this prompt wasn't recorded: this session's checkout can't be handed back to its thread %s any more "+
			"(it was detached, deleted or attached by hand meanwhile). %s", t.ID, advice)
		h.warn("%s", msg)
		// What a returning mark said this hook (its tools blocked until
		// the return) no longer holds.
		h.res.Warning, h.res.Context = msg, ""
		return nil
	}
	from := w.Owner
	p := h.findAgent()
	var takeover []engine.SessionRef
	for _, id := range []string{t.ID, from} {
		th, err := h.eng.Thread(id)
		if err != nil {
			return err
		}
		sessions, err := h.eng.ThreadSessions(id)
		if err != nil {
			return err
		}
		for _, o := range sessions {
			if o.ID == s.ID && o.Agent == s.Agent {
				continue
			}
			state, err := h.eng.LeaseState(&o, th)
			if err != nil {
				return err
			}
			if id == t.ID && o.ID == s.Continues && o.Agent == s.Agent {
				// The session this one continues: the return retires
				// it, its lease too if it is this process's; a live one
				// of another process blocks, as it blocks any
				// continuation.
				if state == engine.LeaseLive && (p == nil || o.Lease == nil || o.Lease.PID != p.PID || o.Lease.Start != p.Start) {
					return fmt.Errorf("%w: the session %s it continues records thread %s in another process", engine.ErrHandoverBlocked, o.ID, id)
				}
				takeover = append(takeover, engine.SessionRef{Agent: o.Agent, Session: o.ID})
				continue
			}
			if state != engine.LeaseLive {
				continue
			}
			can, err := h.canTakeOver(id, &o)
			if err != nil {
				return err
			}
			if !can {
				return fmt.Errorf("%w: the live %s session %s records thread %s", engine.ErrHandoverBlocked, o.Agent, o.ID, id)
			}
			takeover = append(takeover, engine.SessionRef{Agent: o.Agent, Session: o.ID})
		}
	}
	if h.ev.Model != "" && s.Model != h.ev.Model {
		s.Model = h.ev.Model
		if err := h.eng.SaveSession(s); err != nil {
			return err
		}
	}
	_, err := h.eng.HandOverHeld(h.ctx, held, engine.HandoverOptions{
		Worktree: w.ID, From: from, To: t.ID, Agent: s.Agent, Session: s.ID,
		Prompt: engine.HandoverPrompt{Text: h.ev.Text, Model: h.ev.Model, Time: h.now(), PromptID: h.ev.Turn},
		Back:   true, Lease: h.eng.NewLease(p), Takeover: takeover,
	})
	if err != nil {
		return err
	}
	h.recording = true
	msg := fmt.Sprintf("Pairtree: this checkout went back to this session's thread %s from thread %s (another conversation).", t.ID, from)
	h.warn("%s", msg)
	// A returning mark made by this hook (an agent that says nothing
	// when it resumes is marked at its prompt) told the agent it isn't
	// recorded: it is now.
	h.res.Warning, h.res.Context = msg, ""
	return nil
}

// canTakeOver reports whether a return from this hook's process may take
// over the live session o of thread: the adapter's rules let a new
// session of the same process take its lease over, it is that process's,
// and none of its subagents runs (with ReplacesAny alone: it is idle).
func (h *handler) canTakeOver(thread string, o *engine.Session) (bool, error) {
	p := h.findAgent()
	if o.Agent != h.agentName() || p == nil || o.Lease == nil || o.Lease.PID != p.PID || o.Lease.Start != p.Start ||
		!h.ad.AnyReplacement && !h.ad.ReplacesAny {
		return false, nil
	}
	if !h.ad.AnyReplacement {
		// Only an idle session (no open turn, no running subagent, no
		// live window) is taken over.
		busy, err := h.sessionBusy(thread, o)
		return !busy, err
	}
	turn, err := h.eng.Turn(thread)
	if err != nil {
		return false, err
	}
	for id := range turn.Subagents {
		if sa := turn.Subagent(id, o); sa != nil && sa.Running() {
			return false, nil
		}
	}
	return true, nil
}

// returnLocks returns the locks a returning session's hooks take besides
// its thread's: those of the thread that owns the worktree it returns
// to, and of that thread's pending owner events.
func (h *handler) returnLocks(s *engine.Session) ([]store.LockKey, error) {
	w, err := h.eng.Worktree(s.Return.Worktree)
	if errors.Is(err, engine.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// The worktree's own (its reservation, an ownerless one's history),
	// and its pending owner change's.
	keys, err := h.eng.WorktreeLocks(w.ID)
	if err != nil {
		return nil, err
	}
	keys = append(keys, w.PendingOwnerLocks()...)
	if w.Owner == "" || w.Owner == s.Thread || engine.CheckThreadID(w.Owner) != nil {
		return keys, nil
	}
	more0, err := h.eng.ThreadLocks(w.Owner)
	if err != nil {
		return nil, err
	}
	keys = append(keys, more0...)
	more, err := h.eng.OwnerEventLocks(w.Owner)
	if err != nil {
		return nil, err
	}
	return append(keys, more...), nil
}
