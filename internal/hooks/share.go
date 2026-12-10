package hooks

import (
	"context"
	"errors"
	"fmt"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/proc"
	"github.com/fantashley/pair-tree/internal/store"
)

// sharedThread returns the shared fork a session binding in the checkout
// binds to instead of the worktree's owner, or "": the thread of an
// unexpired claim on the checkout (claim is true), else, for a session
// that continues another in the same agent process (after /clear or
// /compact), the shared fork that session was bound to there. An expired claim is
// removed.
func (h *handler) sharedThread(w *engine.Worktree, ref *engine.CheckoutRef, p *proc.Process) (thread string, claim bool, err error) {
	c, err := h.eng.ClaimAt(ref.ID)
	if err != nil {
		return "", false, err
	}
	if c != nil {
		if !c.Expired(h.now()) {
			return c.Thread, true, nil
		}
		if err := h.dropClaim(ref.ID, c); err != nil {
			h.warn("removing the expired claim on checkout %s: %v", ref.ID, err)
		}
	}
	// Only a session that continues another (after /clear or /compact)
	// follows it: an agent process may run unrelated sessions too.
	if p == nil || h.ev.Source != "clear" && h.ev.Source != "compact" || !h.replaces(true) {
		return "", false, nil
	}
	all, err := h.eng.Sessions()
	if err != nil {
		return "", false, err
	}
	for _, o := range all {
		if o.Agent != h.agentName() || o.ID == h.ev.Session || o.Lease == nil || o.Lease.PID != p.PID || o.Lease.Start != p.Start ||
			o.Checkout != ref.ID || o.Thread == "" || o.Thread == w.Owner || o.Unbound != "" {
			continue
		}
		t, err := h.eng.Thread(o.Thread)
		if errors.Is(err, engine.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", false, err
		}
		if ok, err := h.eng.Shares(t, w.ID); err != nil {
			return "", false, err
		} else if ok {
			return o.Thread, false, nil
		}
	}
	return "", false, nil
}

// dropClaim removes the claim c on the checkout, if it is still there.
func (h *handler) dropClaim(checkout string, c *engine.Claim) error {
	lctx, cancel := context.WithTimeout(h.ctx, h.lockWait())
	defer cancel()
	return h.eng.Store().WithLocks(lctx, func() ([]store.LockKey, error) {
		return []store.LockKey{store.CheckoutLock(checkout)}, nil
	}, func(held *store.Locks) error {
		cur, err := h.eng.ClaimAt(checkout)
		if err != nil || cur == nil || *cur != *c {
			return err
		}
		return h.eng.RemoveClaimHeld(held, checkout)
	})
}

// bindShared binds the session to a shared fork of the checkout's
// worktree, if a claim or the session's agent process says so
// (sharedThread): docs/DESIGN.md, "Sharing worktrees". done is false if
// the session is to bind as usual, to the owner. A claim that can't be
// used stays, with a warning; one that is used is removed before the
// binding is saved.
func (h *handler) bindShared(w *engine.Worktree, ref *engine.CheckoutRef, cwd string) (done bool, err error) {
	p := h.findAgent()
	// A claim replaced between reading it and taking the locks is
	// read again.
	for attempt := 0; attempt < 3; attempt++ {
		thread, claim, err := h.sharedThread(w, ref, p)
		if err != nil || thread == "" {
			return false, err
		}
		done, again, err := h.bindSharedTo(w, ref, cwd, p, thread, claim)
		if err != nil || !again {
			return done, err
		}
	}
	return false, nil
}

// bindSharedTo is bindShared's binding to thread; again says the claim
// read before changed meanwhile.
func (h *handler) bindSharedTo(w *engine.Worktree, ref *engine.CheckoutRef, cwd string, p *proc.Process, thread string, claim bool) (done, again bool, err error) {
	notUsed := func(format string, a ...any) {
		if claim {
			msg := fmt.Sprintf("Pairtree: the claim on this checkout for thread %s wasn't used: ", thread) + fmt.Sprintf(format, a...)
			h.warn("%s", msg)
			h.res.Warning = msg
		}
	}
	lctx, cancel := context.WithTimeout(h.ctx, h.lockWait())
	defer cancel()
	err = h.eng.Store().WithLocks(lctx, func() ([]store.LockKey, error) {
		keys := []store.LockKey{store.CheckoutLock(ref.ID), store.ThreadLock(thread)}
		s, err := h.session()
		if err != nil {
			return nil, err
		}
		if s != nil && s.Thread != "" && s.Thread != thread {
			keys = append(keys, store.ThreadLock(s.Thread))
		}
		return store.SortLockKeys(keys), nil
	}, func(held *store.Locks) error {
		if claim {
			c, err := h.eng.ClaimAt(ref.ID)
			if err != nil {
				return err
			}
			if c == nil || c.Thread != thread || c.Expired(h.now()) {
				again = c != nil // taken, or replaced meanwhile
				return nil
			}
		}
		t, err := h.eng.Thread(thread)
		if errors.Is(err, engine.ErrNotFound) {
			if claim {
				// The fork was deleted: its claim goes.
				return h.eng.RemoveClaimHeld(held, ref.ID)
			}
			return nil
		}
		if err != nil {
			return err
		}
		if err := h.eng.CheckThreadSettled(thread); err != nil {
			notUsed("%v", err)
			return nil
		}
		if ok, err := h.eng.Shares(t, w.ID); err != nil {
			return err
		} else if !ok {
			notUsed("thread %s doesn't share worktree %s", thread, w.ID)
			return nil
		}
		s, err := h.session()
		if err != nil {
			return err
		}
		if s == nil {
			s = &engine.Session{ID: h.ev.Session, Agent: h.agentName(), Started: h.now(), Model: h.ev.Model}
		}
		if revoked, err := h.revokedBefore(s); err != nil || revoked {
			done = revoked
			return err
		}
		other, _, err := h.liveHolder(held, t, s.ID, p, true)
		if err != nil {
			return err
		}
		if other != nil {
			notUsed("another live session (%s, %s) is recording it", other.ID, other.Agent)
			return nil
		}
		if claim {
			if err := h.eng.RemoveClaimHeld(held, ref.ID); err != nil {
				return err
			}
		}
		s.Dir = startDir(cwd)
		if h.ev.Model != "" {
			s.Model = h.ev.Model
		}
		if h.ev.Transcript != "" {
			s.Transcript = h.ev.Transcript
		}
		s.Thread, s.Epoch, s.Checkout, s.Bound = thread, t.Epoch, ref.ID, h.now()
		s.Lease, s.Unbound = h.eng.NewLease(p), ""
		if err := h.eng.SaveSession(s); err != nil {
			return err
		}
		done = true
		if claim {
			ctxText, err := h.sharedContext(t)
			if err != nil {
				return err
			}
			h.res.Context = ctxText
		}
		return nil
	})
	return done, again, err
}

// claimedHere reports whether the checkout around the event's folder has
// an unexpired claim.
func (h *handler) claimedHere() bool {
	_, ref := h.checkoutAround()
	if ref == nil {
		return false
	}
	c, err := h.eng.ClaimAt(ref.ID)
	return err == nil && c != nil && !c.Expired(h.now())
}

// revokedBefore reports whether a revert of the thread the session was
// bound to revoked it, giving the agent the revoked context if so: such
// a session never records again, wherever it starts. The caller holds
// that thread's lock, or doesn't need to (a revoked session stays so).
func (h *handler) revokedBefore(s *engine.Session) (bool, error) {
	if s == nil || s.Thread == "" {
		return false, nil
	}
	t, err := h.eng.Thread(s.Thread)
	if errors.Is(err, engine.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !engine.Revoked(s, t) {
		return false, nil
	}
	h.revokedContext(s.Thread)
	return true, nil
}

// revokedQuietly reports whether the session is revoked by its thread
// (or can't be told), without saying so: resume says it.
func (h *handler) revokedQuietly(s *engine.Session) bool {
	t, err := h.eng.Thread(s.Thread)
	if errors.Is(err, engine.ErrNotFound) {
		return false
	}
	return err != nil || engine.Revoked(s, t)
}
