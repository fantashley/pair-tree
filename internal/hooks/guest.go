package hooks

import (
	"errors"
	"fmt"
	"slices"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// Guest checkouts: a session records what its tools write in checkouts
// of worktrees its thread doesn't own. See docs/DESIGN.md, "Guest
// checkouts".

// toolPaths are the paths the event's tool may write in: its paths, and
// for a tool not scoped to them, its folder.
func (h *handler) toolPaths() []string {
	var paths []string
	for _, p := range h.ev.Paths {
		// Relative paths are relative to cwd.
		paths = append(paths, absPath(h.ev.Cwd, p))
	}
	if !h.ev.Scoped && h.ev.Cwd != "" {
		paths = append(paths, h.ev.Cwd)
	}
	return paths
}

// prepareTargets finds the checkouts the event's tool may write in as a
// guest of the session s: the checkouts its paths resolve to, and for a
// tool not scoped to them, the checkouts s joined (with joins: a
// tool.end's fallback leaves them out, since they may have changed). Checkouts of
// worktrees s's thread owns aren't guests. With adopt, a Git
// repository with "adopt": true in its settings is adopted first; the
// others are kept in h.unadopted.
func (h *handler) prepareTargets(s *engine.Session, adopt, joins bool) error {
	h.targets, h.unadopted, h.joined = nil, nil, map[engine.GuestRef]bool{}
	if s == nil || s.Thread == "" {
		return nil
	}
	targets, none, err := h.eng.ResolveTargets(h.toolPaths(), h.ev.Cwd)
	if err != nil {
		return err
	}
	for _, dir := range none {
		top, err := gitx.TopLevel(h.ctx, dir)
		if err != nil {
			continue // not in a Git repository: nothing to record
		}
		if adopt {
			w, ref, err := h.adopt(top)
			if err != nil {
				h.warn("%v", err)
			} else if w != nil {
				targets = append(targets, engine.Target{GuestRef: engine.GuestRef{Worktree: w.ID, Checkout: ref.ID}, Owner: w.Owner, ReservedBy: w.ReservedBy})
				continue
			}
		}
		if !slices.Contains(h.unadopted, top) {
			h.unadopted = append(h.unadopted, top)
		}
	}
	fromEvent := map[engine.GuestRef]bool{}
	for _, t := range targets {
		fromEvent[t.GuestRef] = true
	}
	if !h.ev.Scoped && joins {
		for _, ref := range s.JoinedGuests() {
			if fromEvent[ref] {
				continue
			}
			w, err := h.eng.Worktree(ref.Worktree)
			if errors.Is(err, engine.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(w.Checkouts, func(c engine.CheckoutRef) bool { return c.ID == ref.Checkout }) {
				continue
			}
			targets = append(targets, engine.Target{GuestRef: ref, Owner: w.Owner, ReservedBy: w.ReservedBy})
			h.joined[ref] = true
		}
	}
	seen := map[string]bool{}
	for _, t := range targets {
		if t.Owner == s.Thread || seen[t.Checkout] {
			continue
		}
		seen[t.Checkout] = true
		h.targets = append(h.targets, t)
	}
	return nil
}

// guestKeys returns the locks the hook takes for its guest checkouts,
// besides its thread's: those its event targets, those its thread's
// windows and suspects list, and those its call's earlier end left
// unsettled.
func (h *handler) guestKeys(thread string, s *engine.Session) ([]store.LockKey, error) {
	refs := map[engine.GuestRef]bool{}
	for _, t := range h.targets {
		refs[t.GuestRef] = true
	}
	turn, err := h.eng.Turn(thread)
	if err != nil {
		return nil, err
	}
	for _, w := range turn.Windows {
		for _, ref := range w.Guests {
			refs[ref] = true
		}
	}
	for _, su := range turn.Suspects {
		for _, ref := range su.Guests {
			refs[ref] = true
		}
	}
	// Those an earlier end of its call failed to settle, which its
	// retried end settles.
	if s != nil && h.ev.Call != "" {
		key := s.Agent + "/" + s.ID + "/" + h.ev.Call
		for _, u := range turn.Unsettled {
			if u.Call == key {
				for _, ref := range u.Guests {
					refs[ref] = true
				}
			}
		}
	}
	var keys []store.LockKey
	for ref := range refs {
		k, err := h.eng.GuestLocks(thread, ref)
		if err != nil {
			return nil, err
		}
		keys = append(keys, k...)
	}
	return keys, nil
}

// targetsReverting returns why a tool is denied because a checkout its
// paths resolve to is held by a revert, or "": whatever the session.
func (h *handler) targetsReverting() string {
	if len(h.ev.Paths) == 0 {
		return ""
	}
	var paths []string
	for _, p := range h.ev.Paths {
		paths = append(paths, absPath(h.ev.Cwd, p))
	}
	targets, _, err := h.eng.ResolveTargets(paths, h.ev.Cwd)
	if err != nil {
		return ""
	}
	for _, t := range targets {
		w, err := h.eng.Worktree(t.Worktree)
		if err != nil {
			continue
		}
		if reason := h.revertReason(w); reason != "" {
			return reason
		}
	}
	return ""
}

// warnUnadopted warns once per session about the repositories its tool
// may write in that aren't checkouts.
func (h *handler) warnUnadopted(s *engine.Session) error {
	changed := false
	for _, top := range h.unadopted {
		if slices.Contains(s.GuestWarned, top) {
			continue
		}
		h.warn("%s isn't recorded by Pairtree: it isn't a checkout. `pair-tree adopt %s` adopts it; then this session's edits there are recorded (for shell commands, `pair-tree session join %s` too)", top, top, top)
		s.GuestWarned, changed = append(s.GuestWarned, top), true
	}
	if !changed {
		return nil
	}
	return h.eng.SaveSession(s)
}

// openGuests opens guest windows for the tool's targets: it syncs each
// first (crediting whoever writes there now), then records the guest
// windows, after the caller saved the session's own window w (key)
// listing them. It returns a reason to deny the tool in strict mode.
func (h *handler) openGuests(held *store.Locks, s *engine.Session, thread string, key string, w engine.Window) string {
	self := s.Agent + "/" + s.ID
	for _, t := range h.targets {
		if reason := h.strictOther(self, t); reason != "" {
			return reason
		}
		// Credited as the windows already open there say: the
		// incoming call hasn't run yet.
		res, err := h.eng.SyncHeld(h.ctx, held, t.Checkout, engine.SyncOptions{
			Hook: true, IfChanged: true, GuestThread: thread, Session: self,
		})
		if err != nil {
			h.warn("syncing checkout %s before the tool: %v", t.Checkout, err)
		}
		h.synced(res)
	}
	return ""
}

// strictOther returns why the tool is blocked in target t's checkout: in
// strict mode there, another agent session writes in it. self is the
// session's agent/ID.
func (h *handler) strictOther(self string, t engine.Target) string {
	if h.ev.human() || !h.strictIn(t.Checkout) {
		return ""
	}
	other, err := h.eng.OtherWriters(t.Worktree, t.Checkout, self)
	if err != nil {
		h.warn("%v", err)
	}
	if other || err != nil {
		return fmt.Sprintf("Pairtree: another agent session is writing in checkout %s, so this tool is blocked (\"shared_checkout\": \"deny\" there). Wait for it to finish, or work in a folder of your own (`pair-tree workspace add`).", t.Checkout)
	}
	return ""
}

// strictOthers checks every target of the tool as strictOther does,
// without locks: for a pending session, which records no window.
func (h *handler) strictOthers(s *engine.Session) string {
	for _, t := range h.targets {
		if reason := h.strictOther(s.Agent+"/"+s.ID, t); reason != "" {
			return reason
		}
	}
	return ""
}

// recordGuests records the guest windows of the session's window w
// (key), once it is saved. A failure is a warning, or in strict mode a
// denial.
func (h *handler) recordGuests(held *store.Locks, s *engine.Session, thread, key string, w engine.Window) string {
	for _, ref := range w.Guests {
		lease := *s.Lease
		lease.Seen = w.Opened
		gw := engine.GuestWindow{Checkout: ref.Checkout, Thread: thread, Session: s.ID, Agent: w.Agent, Call: key,
			Lease: &lease, Actor: w.Actor, Model: w.Model, Turn: w.Turn, Opened: w.Opened}
		if err := h.eng.AddGuestWindowHeld(held, ref.Worktree, gw); err != nil {
			h.warn("recording the tool's window in checkout %s: %v", ref.Checkout, err)
			for _, t := range h.targets {
				if t.Checkout == ref.Checkout && !h.ev.human() && h.strictIn(t.Checkout) {
					return fmt.Sprintf("Pairtree: this tool's window in checkout %s couldn't be recorded, so it is blocked (\"shared_checkout\": \"deny\" there): %v", ref.Checkout, err)
				}
			}
		}
	}
	return ""
}

// settleGuests syncs each guest checkout the tool call (its window w,
// if it is still open, and the event's own targets) may have written
// in, crediting the session where its guest window is still recorded,
// and removes those windows, keeps them, or replaces them with suspects
// as mode says. It fails only if, closing, it couldn't record the
// targets it failed to settle: then the call's window and suspect,
// which list them, must stay.
func (h *handler) settleGuests(held *store.Locks, s *engine.Session, thread, call string, w *engine.Window, opts engine.SyncOptions, mode engine.SettleMode) error {
	refs := map[engine.GuestRef]bool{}
	var order []engine.GuestRef
	add := func(ref engine.GuestRef) {
		if !refs[ref] {
			refs[ref] = true
			order = append(order, ref)
		}
	}
	// Its targets: those its start recorded on its window, else (its
	// window was captured) its suspect's, else (its start recorded
	// nothing) its own event's.
	switch {
	case w != nil:
		for _, ref := range w.Guests {
			add(ref)
		}
	case call == h.ev.Call:
		// A repeated end of a settled call syncs none of its targets.
		if done, err := h.eng.GuestSettled(thread, s.Agent, s.ID, call); err != nil {
			h.warn("%v", err)
		} else if done {
			return nil
		}
		// An end that failed to settle some targets: those, now that its
		// window and suspect are gone.
		left, unsettled, err := h.eng.GuestUnsettled(thread, s.Agent, s.ID, call)
		if err != nil {
			h.warn("%v", err)
		}
		su, err := h.eng.SuspectOf(thread, s.Agent, s.ID, call)
		if err != nil {
			h.warn("%v", err)
		}
		if unsettled {
			for _, ref := range left {
				add(ref)
			}
		} else if su != nil {
			for _, ref := range su.Guests {
				add(ref)
			}
		} else {
			for _, t := range h.targets {
				add(t.GuestRef)
			}
		}
	}
	lease := ""
	if s.Lease != nil {
		lease = s.Lease.ID
	}
	opts.InTurn = true
	var failed []engine.GuestRef
	for _, ref := range order {
		res, err := h.eng.SettleGuestHeld(h.ctx, held, thread, ref, s.Agent, s.ID, call, lease, opts, mode)
		if err != nil {
			h.warn("syncing checkout %s after the tool: %v", ref.Checkout, err)
			failed = append(failed, ref)
			continue
		}
		if res == nil {
			continue
		}
		h.synced(res)
		if made := res.NewConflicts(); len(made) > 0 {
			h.warn("the sync of %s made conflicts on %v: they are written in the files (pair-tree status lists them), and pair-tree resolve resolves them", res.Path, made)
		}
	}
	if mode == engine.SettleClose && len(order) > 0 {
		// Those it failed to settle are kept for a retried end, as its
		// window and suspect go: if they can't be, its caller keeps
		// those instead.
		if err := h.eng.MarkGuestSettledHeld(held, thread, s.Agent, s.ID, call, failed, s.Lease); err != nil {
			if len(failed) > 0 {
				return fmt.Errorf("keeping the guest checkouts the tool's end failed to sync: %w", err)
			}
			h.warn("%v", err)
		}
	}
	return nil
}

// dropGuests removes the guest windows of the session's window w (call)
// without a sync: its tool never ran.
func (h *handler) dropGuests(held *store.Locks, s *engine.Session, call string, w engine.Window) {
	for _, ref := range w.Guests {
		if err := h.eng.RemoveGuestHeld(held, ref.Worktree, engine.GuestKey(ref.Checkout, w.Agent, w.Session, call)); err != nil {
			h.warn("%v", err)
		}
	}
}

// denyGuestsOpen denies, in strict mode, the owner's tool while another
// session's guest window is open on one of its thread's checkouts, and
// reports whether it did.
func (h *handler) denyGuestsOpen(s *engine.Session) (bool, error) {
	if h.ev.human() || s.Thread == "" || s.Checkout == "" || !h.strictIn(s.Checkout) {
		return false, nil
	}
	open, err := h.eng.GuestsOfOthers(s.Thread, s.Agent+"/"+s.ID)
	if err != nil || len(open) == 0 {
		return false, err
	}
	gs := open[0]
	h.deny(fmt.Sprintf("Pairtree: a %s session of thread %s is writing in checkout %s as a guest, so this tool is blocked (\"shared_checkout\": \"deny\"). Wait for its tool to finish.", gs.Agent, gs.Thread, gs.Checkout))
	return true, nil
}

// revalidateTargets reads the tool's targets again under the hook's
// locks: a checkout no longer registered, or now of a worktree the
// session's thread owns, is dropped; one a revert holds denies the
// tool (the reason is returned).
func (h *handler) revalidateTargets(s *engine.Session) (string, error) {
	var keep []engine.Target
	for _, t := range h.targets {
		w, err := h.eng.Worktree(t.Worktree)
		if errors.Is(err, engine.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", err
		}
		if !slices.ContainsFunc(w.Checkouts, func(c engine.CheckoutRef) bool { return c.ID == t.Checkout }) || w.Owner == s.Thread {
			continue
		}
		// A join applies only under the lease the tool runs under.
		if h.joined[t.GuestRef] && !slices.Contains(s.JoinedGuests(), t.GuestRef) {
			continue
		}
		if reason := h.revertReason(w); reason != "" {
			return reason, nil
		}
		t.Owner, t.ReservedBy = w.Owner, w.ReservedBy
		keep = append(keep, t)
	}
	h.targets = keep
	return "", nil
}

// strictUnrecorded returns why an agent's tool is denied when its guest
// windows weren't recorded and a target checkout is in strict mode, or
// "".
func (h *handler) strictUnrecorded() string {
	if h.ev.human() {
		return ""
	}
	for _, t := range h.targets {
		if h.strictIn(t.Checkout) {
			return fmt.Sprintf("Pairtree: this tool's window in checkout %s couldn't be recorded, so it is blocked (\"shared_checkout\": \"deny\" there). Try again.", t.Checkout)
		}
	}
	return ""
}
