package hooks

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/proc"
	"github.com/fantashley/pair-tree/internal/store"
)

// sessionStart binds the session. A session already bound keeps its
// binding (on resume, /clear or /compact), unless it was revoked, which
// it never recovers from; otherwise the session is bound to the owner
// thread of the checkout it starts in (see bind).
func (h *handler) sessionStart() error {
	s, err := h.session()
	if err != nil {
		return err
	}
	if s != nil && s.Thread != "" {
		done, err := h.resume(s.Thread)
		if err != nil || done {
			return err
		}
	}
	return h.bind()
}

// resume handles SessionStart for a session bound to thread. done is
// false if the session must be bound afresh: its thread is gone, or its
// checkout no longer belongs to it.
func (h *handler) resume(thread string) (done bool, err error) {
	if _, err := h.eng.Thread(thread); errors.Is(err, engine.ErrNotFound) {
		return false, nil
	}
	p := h.findAgent()
	err = h.withThreadLocks(thread, func(held *store.Locks) error {
		s, err := h.session()
		if err != nil || s == nil || s.Thread != thread {
			return err
		}
		t, err := h.eng.Thread(thread)
		if errors.Is(err, engine.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		done = true
		if engine.Revoked(s, t) {
			h.revokedContext(thread)
			return nil
		}
		if r, err := h.eng.Reverting(thread); err != nil || r {
			if r {
				h.res.Warning = h.revertingReason(thread)
			}
			return err
		}
		owned, err := h.checkoutOwned(s, thread)
		if err != nil {
			return err
		}
		if !owned {
			// The worktree was detached or moved while the session was
			// away: bind it afresh where it starts now.
			done = false
			s.Lease, s.Unbound = nil, fmt.Sprintf("its checkout %s no longer belongs to thread %s", s.Checkout, thread)
			return h.eng.SaveSession(s)
		}
		if h.ev.Model != "" {
			s.Model = h.ev.Model
		}
		if h.ev.Transcript != "" {
			s.Transcript = h.ev.Transcript
		}
		state, err := h.eng.LeaseState(s, t)
		if err != nil {
			return err
		}
		if state == engine.LeaseLive && h.ownsLease(s.Lease) && s.Unbound == "" {
			// Keep the lease (resume in the same process, /clear,
			// /compact).
			if s.Lease.PID == 0 && h.ev.Source == "resume" {
				// Without a process, a copy of this session still
				// running elsewhere can't be told from this one.
				msg := "Pairtree can't find " + h.displayName() + "'s process, so it can't tell whether this session is still open " +
					"in another window: if it is, close that one, or both are recorded as one session."
				h.warn("%s", msg)
				h.res.Warning = "Pairtree: " + msg
			}
			s.Lease.Seen = h.now()
			return h.eng.SaveSession(s)
		}
		// The lease ended, or another process holds it: the session was
		// resumed elsewhere, and this process takes it over, as a new
		// lease, so the other process's hooks and windows stop counting.
		other, takeover, err := h.liveHolder(held, t, s.ID, p, true)
		if err != nil {
			return err
		}
		if other != nil && !takeover {
			return h.refuse(s, t, other)
		}
		s.Lease, s.Unbound = h.eng.NewLease(p), ""
		return h.eng.SaveSession(s)
	})
	return done, err
}

// replaces reports whether this session.start may take over the lease
// of a live session the same process ran before (found says whether the
// process was found): see Adapter.AnyReplacement and ReplacesAny.
func (h *handler) replaces(found bool) bool {
	switch {
	case h.ad.AnyReplacement && found:
		return true
	case h.ad.AnyReplacement:
		return h.ev.Source == "clear" || h.ev.Source == "compact"
	case h.ad.ReplacesAny && found:
		return true
	}
	return found && (h.ev.Source == "clear" || h.ev.Source == "compact" || h.ev.Source == "new")
}

// liveHolder looks at the other sessions bound to the thread with a
// lease. It releases the stale and revoked ones. If sameProcess is
// allowed, a live one run by the same process p (a new session in the
// same agent process, as after /clear) loses its lease and its open
// turn: takeover is true. Otherwise it returns the first other live
// session. The caller holds ThreadLocks(t.ID).
func (h *handler) liveHolder(held *store.Locks, t *engine.Thread, self string, p *proc.Process, allowTakeover bool) (other *engine.Session, takeover bool, err error) {
	sessions, err := h.eng.ThreadSessions(t.ID)
	if err != nil {
		return nil, false, err
	}
	for _, o := range sessions {
		if o.ID == self && o.Agent == h.agentName() || o.Lease == nil {
			continue
		}
		state, err := h.eng.LeaseState(&o, t)
		if err != nil {
			return nil, false, err
		}
		// After /clear or /compact the new session runs in the same
		// process, even if neither could be found. Only a session of the
		// same agent is replaced.
		sameProcess := allowTakeover && o.Agent == h.agentName() && h.replaces(p != nil) && (p != nil && o.Lease.PID == p.PID && o.Lease.Start == p.Start ||
			p == nil && o.Lease.PID == 0)
		if sameProcess && state == engine.LeaseLive && h.ad.ReplacesAny && !h.ad.AnyReplacement {
			// The process runs other sessions too: only an idle one is
			// replaced, not one still working for another client.
			busy, err := h.sessionBusy(t.ID, &o)
			if err != nil {
				return nil, false, err
			}
			sameProcess = !busy
		}
		if state == engine.LeaseLive && !sameProcess {
			if other == nil {
				other = &o
			}
			continue
		}
		takeover = takeover || state == engine.LeaseLive
		o.Lease = nil
		if err := h.eng.SaveSession(&o); err != nil {
			return nil, false, err
		}
		turn, err := h.eng.Turn(t.ID)
		if err != nil {
			return nil, false, err
		}
		if turn.Open != nil && turn.Open.Session == o.ID {
			turn.Open = nil
			if err := h.eng.SaveTurnHeld(held, t.ID, turn); err != nil {
				return nil, false, err
			}
		}
	}
	return other, takeover && other == nil, nil
}

// sessionBusy reports whether the session is working on the thread: it
// has a turn open, a subagent running, or a tool window that isn't
// abandoned (one left running after the person interrupted its turn
// included: its tool may still write).
func (h *handler) sessionBusy(thread string, o *engine.Session) (bool, error) {
	turn, err := h.eng.Turn(thread)
	if err != nil {
		return false, err
	}
	if turn.Open != nil && turn.Open.Session == o.ID && turn.Open.Agent == o.Agent {
		return true, nil
	}
	for id := range turn.Subagents {
		if sa := turn.Subagent(id, o); sa != nil && sa.Running() {
			return true, nil
		}
	}
	ws, _, err := h.eng.Windows(thread, "")
	if err != nil {
		return false, err
	}
	for _, w := range ws {
		if w.Session == o.ID && w.Agent == o.Agent && w.Abandoned == "" {
			return true, nil
		}
	}
	return false, nil
}

// refuse leaves the session unbound because another live session holds
// the thread, and warns. A session bound before keeps its thread and
// epoch, so a revert of that thread still revokes it.
func (h *handler) refuse(s *engine.Session, t *engine.Thread, other *engine.Session) error {
	s.Lease = nil
	s.Unbound = fmt.Sprintf("session %s holds thread %s", other.ID, t.ID)
	if err := h.eng.SaveSession(s); err != nil {
		return err
	}
	msg := fmt.Sprintf("Pairtree: another live session (%s) is recording thread %s, so this session isn't recorded. "+
		"Use `pair-tree thread fork` for a parallel agent, or end the other session and start this one again.", other.ID, t.ID)
	h.warn("%s", msg)
	h.res.Warning = msg
	return nil
}

func (h *handler) revokedContext(thread string) {
	msg := h.revokedReason(thread)
	h.res.Warning = msg
	h.res.Context = msg + " Pairtree records nothing from this session. Tell the user this before doing anything else."
}

// bind binds the session to the owner thread of the checkout around
// its folder, creating a thread if the worktree is detached. In a
// project folder that isn't a checkout, it does nothing unless the
// project's .pairtree/settings.json says "adopt": true: then it records
// a worktree from the working copy and adopts the folder first.
func (h *handler) bind() error {
	cwd := h.ev.Cwd
	if cwd == "" {
		var err error
		if cwd, err = os.Getwd(); err != nil {
			return err
		}
	}
	w, ref, err := h.eng.FindCheckout(cwd)
	if errors.Is(err, engine.ErrNotFound) {
		if w, ref, err = h.adopt(cwd); err != nil || w == nil {
			return err
		}
	} else if err != nil {
		return err
	} else if err := h.eng.SettleAdopt(h.ctx, ref.Path); err != nil {
		// An adopt of this folder was interrupted after it registered
		// the checkout; the next SessionStart tries again.
		h.warn("finishing the adopt of %s: %v", ref.Path, err)
	}
	thread := w.Owner
	for attempt := 0; thread == "" && attempt < 3; attempt++ {
		res, err := h.eng.CreateThread(h.ctx, engine.ThreadOptions{Worktree: w.ID})
		if errors.Is(err, engine.ErrReserved) {
			// A revert detached it and hasn't finished.
			h.res.Warning = fmt.Sprintf("Pairtree: this session isn't recorded: %v", err)
			return nil
		}
		if errors.Is(err, engine.ErrOwned) {
			if w, err = h.eng.Worktree(w.ID); err != nil {
				return err
			}
			thread = w.Owner
			continue
		}
		if err != nil {
			return fmt.Errorf("making a thread for worktree %s: %w", w.ID, err)
		}
		thread = res.Thread.ID
	}
	if thread == "" {
		return fmt.Errorf("worktree %s kept changing owner; not bound", w.ID)
	}
	p := h.findAgent()
	return h.withThreadLocks(thread, func(held *store.Locks) error {
		cur, err := h.eng.Worktree(w.ID)
		if err != nil {
			return err
		}
		if cur.Owner != thread {
			h.warn("worktree %s changed owner while this session started; it isn't recorded", w.ID)
			return nil
		}
		t, err := h.eng.Thread(thread)
		if err != nil {
			return err
		}
		if err := h.eng.CheckThreadSettled(thread); err != nil {
			h.res.Warning = fmt.Sprintf("Pairtree: this session isn't recorded: %v", err)
			return nil
		}
		s, err := h.session()
		if err != nil {
			return err
		}
		if s == nil {
			s = &engine.Session{ID: h.ev.Session, Agent: h.agentName(), Started: h.now(), Model: h.ev.Model}
		}
		if engine.Revoked(s, t) {
			// It was bound to this thread before a revert: never again.
			h.revokedContext(thread)
			return nil
		}
		if h.ev.Model != "" {
			s.Model = h.ev.Model
		}
		if h.ev.Transcript != "" {
			s.Transcript = h.ev.Transcript
		}
		other, _, err := h.liveHolder(held, t, s.ID, p, true)
		if err != nil {
			return err
		}
		if other != nil {
			return h.refuse(s, t, other)
		}
		s.Thread, s.Epoch, s.Checkout, s.Bound = thread, t.Epoch, ref.ID, h.now()
		s.Lease, s.Unbound = h.eng.NewLease(p), ""
		if err := h.eng.SaveSession(s); err != nil {
			return err
		}
		if t.Epoch > 0 {
			ctxText, err := h.transcriptContext(t)
			if err != nil {
				return err
			}
			h.res.Context = ctxText
		}
		return nil
	})
}

// adopt adopts the project folder around dir as a checkout, if its
// .pairtree/settings.json says "adopt": true, recording a worktree from
// its working copy. It returns nil if the folder isn't to be adopted.
func (h *handler) adopt(dir string) (*engine.Worktree, *engine.CheckoutRef, error) {
	top, err := gitx.TopLevel(h.ctx, dir)
	if err != nil {
		return nil, nil, nil // not a Git project: nothing to record
	}
	settings, err := engine.ReadSettings(top)
	if err != nil {
		return nil, nil, err
	}
	if !settings.Adopt {
		return nil, nil, nil
	}
	// The engine adopts it under the folder's lock: if another session
	// adopted it first, this returns that checkout.
	a, err := h.eng.AdoptFolder(h.ctx, top)
	if err != nil {
		return nil, nil, fmt.Errorf("adopting %s: %w", top, err)
	}
	for _, w := range a.Warnings {
		h.warn("%s", w)
	}
	return &a.Worktree, &a.Checkout, nil
}

// maxContext bounds the transcript given as context, in bytes: the
// latest messages are kept.
const maxContext = 200 << 10

// transcriptContext describes the thread's conversation as it stands,
// for a session that starts after a revert.
func (h *handler) transcriptContext(t *engine.Thread) (string, error) {
	events, err := h.eng.Events(t.ID)
	if err != nil {
		return "", err
	}
	var parts []string
	for _, ev := range engine.Visible(events) {
		switch ev.Kind {
		case engine.EventMessage:
			who := ev.Role
			if ev.Author != "" {
				who += " (" + ev.Author + ")"
			}
			parts = append(parts, fmt.Sprintf("[#%d %s]\n%s", ev.Seq, who, strings.TrimRight(ev.Text, "\n")))
		case engine.EventRevert:
			parts = append(parts, fmt.Sprintf("[#%d the thread was reverted to #%d]", ev.Seq, ev.Target))
		}
	}
	size, keep := 0, len(parts)
	for keep > 0 && size+len(parts[keep-1]) < maxContext {
		keep--
		size += len(parts[keep]) + 2
	}
	var b strings.Builder
	title := ""
	if t.Title != "" {
		title = fmt.Sprintf(" (%q)", t.Title)
	}
	fmt.Fprintf(&b, "Pairtree: this session continues thread %s%s, which was reverted to an earlier point. "+
		"The files in this checkout are as they were then. Earlier sessions of this thread may remember "+
		"more; this is the conversation as it stands now, and you continue from it.\n", t.ID, title)
	if keep > 0 {
		fmt.Fprintf(&b, "(%d earlier entries are left out; `pair-tree thread show %s` shows them.)\n", keep, t.ID)
	}
	for _, p := range parts[keep:] {
		b.WriteString("\n")
		b.WriteString(p)
		b.WriteString("\n")
	}
	return b.String(), nil
}
