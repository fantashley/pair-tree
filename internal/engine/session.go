package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/proc"
	"github.com/fantashley/pair-tree/internal/store"
)

// LeaseFallback is how long a lease whose agent process couldn't be
// found stays live after its last hook.
const LeaseFallback = 12 * time.Hour

// Session is an agent session's record: sessions/<agent>/<id>.json. It
// is never deleted, so a revert can still revoke it. See docs/DESIGN.md,
// "Session leases" and "Revert and agent sessions".
type Session struct {
	ID    string `json:"id"`
	Agent string `json:"agent"`
	// Thread is the thread the session is bound to, and Epoch the
	// thread's revert epoch when it was bound; "" if it never was. A
	// session unbound since (Unbound says why) keeps them, so a revert
	// of that thread still revokes it.
	Thread string `json:"thread,omitempty"`
	Epoch  int64  `json:"epoch"`
	// Checkout is the checkout it was bound in.
	Checkout string    `json:"checkout,omitempty"`
	Bound    time.Time `json:"bound,omitempty"`
	// Lease is the binding's lease, nil once released. Only a session
	// with a live lease records anything.
	Lease *Lease `json:"lease,omitempty"`
	// Unbound says why the session isn't bound, if it isn't: it records
	// nothing until a SessionStart binds it again.
	Unbound string `json:"unbound,omitempty"`
	// Transcript is the agent's own transcript file, if it said.
	Transcript string    `json:"transcript,omitempty"`
	Started    time.Time `json:"started"`
	// Model is the last model an event of the session's own (not a
	// subagent's, not the person's tool) reported, if any.
	Model string `json:"model,omitempty"`
	// Shared is set while the session isn't recorded because another
	// session's live lease holds the thread: in strict mode its tools
	// are denied. Taking a lease clears it.
	Shared *Shared `json:"shared,omitempty"`
	// Guests are the checkouts the session joined (pair-tree session
	// join): its shell commands may write there, so they are recorded
	// as a guest's. A join lasts while the lease it was made under does.
	Guests []GuestJoin `json:"guests,omitempty"`
	// GuestWarned are the repositories (top-level folders) the session
	// wrote in without their being checkouts, already warned about.
	GuestWarned []string `json:"guest_warned,omitempty"`
}

// GuestJoin is a checkout a session joined, under the lease Lease.
type GuestJoin struct {
	Checkout string    `json:"checkout"`
	Worktree string    `json:"worktree"`
	Lease    string    `json:"lease"`
	Joined   time.Time `json:"joined"`
}

// JoinedGuests returns the checkouts the session joined under its
// current lease.
func (s *Session) JoinedGuests() []GuestRef {
	if s.Lease == nil {
		return nil
	}
	var out []GuestRef
	for _, j := range s.Guests {
		if j.Lease == s.Lease.ID {
			out = append(out, GuestRef{Worktree: j.Worktree, Checkout: j.Checkout})
		}
	}
	return out
}

// Shared says why a session isn't recorded when another live session
// holds its thread (see docs/DESIGN.md, "Session leases"): the holder
// (With, Agent), the thread, the checkout the session was refused in,
// and the refused process (PID and Start as a lease names one; none if
// it couldn't be found).
type Shared struct {
	With     string `json:"with"`
	Agent    string `json:"agent"`
	Thread   string `json:"thread"`
	Checkout string `json:"checkout,omitempty"`
	PID      int    `json:"pid,omitempty"`
	Start    string `json:"start,omitempty"`
	// Time is when it was refused.
	Time time.Time `json:"time"`
}

// SharedLive reports whether the shared session's refused process is
// still running (for one that couldn't be found, whether it was refused
// less than LeaseFallback ago).
func (e *Engine) SharedLive(sh *Shared) (bool, error) {
	return e.leaseLive(&Lease{PID: sh.PID, Start: sh.Start, Seen: sh.Time})
}

// Lease names the agent's process: its PID and start time. A lease
// without a process (PID 0) is live until LeaseFallback after Seen, the
// time of its last hook.
type Lease struct {
	// ID is new at each lease the session takes, so the tool windows it
	// opened under an earlier one are abandoned. Leases written before it
	// existed have none.
	ID    string    `json:"id,omitempty"`
	PID   int       `json:"pid,omitempty"`
	Start string    `json:"start,omitempty"`
	Seen  time.Time `json:"seen"`
}

// NewLease returns a new lease on the process p, or one without a
// process if p is nil.
func (e *Engine) NewLease(p *proc.Process) *Lease {
	l := &Lease{ID: store.NewID(store.PrefixLease), Seen: e.now()}
	if p != nil {
		l.PID, l.Start = p.PID, p.Start
	}
	return l
}

// Process returns the lease's process.
func (l *Lease) Process() proc.Process { return proc.Process{PID: l.PID, Start: l.Start} }

// Lease states, as Engine.LeaseState reports them.
const (
	LeaseLive     = "live"
	LeaseStale    = "stale"
	LeaseReleased = "released"
	LeaseRevoked  = "revoked"
	LeaseUnbound  = "unbound"
)

// ErrRevoked is wrapped by errors about a session bound to its thread
// at an older revert epoch: the thread was reverted since, and the
// session can't record or write anything again.
var ErrRevoked = errors.New("was revoked by a revert of its thread")

func (e *Engine) sessionPath(agent, id string) (string, error) {
	return e.s.SessionPath(agent, id)
}

// Session reads the session record, or returns ErrNotFound.
func (e *Engine) Session(agent, id string) (*Session, error) {
	p, err := e.sessionPath(agent, id)
	if err != nil {
		return nil, err
	}
	var s Session
	if err := store.ReadJSON(p, &s); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("session %s: %w", id, ErrNotFound)
		}
		return nil, err
	}
	if s.ID != id || s.Agent != agent {
		return nil, fmt.Errorf("%s names session %s/%s", p, s.Agent, s.ID)
	}
	return &s, nil
}

// SaveSession replaces the session's record. A record bound to a thread
// is written holding that thread's lock; an unbound one by its own
// session's hooks.
func (e *Engine) SaveSession(s *Session) error {
	if s.Lease != nil {
		s.Shared = nil
	}
	p, err := e.sessionPath(s.Agent, s.ID)
	if err != nil {
		return err
	}
	return e.s.WriteJSON(p, s)
}

// Sessions returns every session record, of every agent, oldest first.
func (e *Engine) Sessions() ([]Session, error) {
	root := filepath.Join(e.s.Root(), "sessions")
	agents, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var out []Session
	for _, a := range agents {
		if !a.IsDir() || store.CheckObjectID(a.Name()) != nil {
			continue
		}
		ents, err := os.ReadDir(filepath.Join(root, a.Name()))
		if err != nil {
			return nil, err
		}
		for _, ent := range ents {
			id, ok := strings.CutSuffix(ent.Name(), ".json")
			if !ok || ent.IsDir() || store.IsTemp(ent.Name()) || store.CheckID(id) != nil {
				continue
			}
			s, err := e.Session(a.Name(), id)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			out = append(out, *s)
		}
	}
	slices.SortFunc(out, func(a, b Session) int {
		return cmp.Or(a.Started.Compare(b.Started), cmp.Compare(a.Agent, b.Agent), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}

// ThreadSessions returns the sessions bound to the thread, oldest first.
func (e *Engine) ThreadSessions(thread string) ([]Session, error) {
	all, err := e.Sessions()
	if err != nil {
		return nil, err
	}
	var out []Session
	for _, s := range all {
		if s.Thread == thread {
			out = append(out, s)
		}
	}
	return out, nil
}

// Revoked reports whether the session is bound at an older revert epoch
// than its thread's. t is the session's thread.
func Revoked(s *Session, t *Thread) bool {
	return s.Thread != "" && t != nil && t.ID == s.Thread && s.Epoch < t.Epoch
}

// LeaseState says whether the session's lease is live, stale (its
// process is gone, or its fallback time ran out), released, or whether
// the session is revoked or unbound. t is the session's thread, or nil
// if it doesn't exist.
func (e *Engine) LeaseState(s *Session, t *Thread) (string, error) {
	switch {
	case s.Thread == "" || t == nil:
		return LeaseUnbound, nil
	case Revoked(s, t):
		return LeaseRevoked, nil
	case s.Unbound != "":
		return LeaseUnbound, nil
	case s.Lease == nil:
		return LeaseReleased, nil
	}
	live, err := e.leaseLive(s.Lease)
	if err != nil {
		return "", err
	}
	if live {
		return LeaseLive, nil
	}
	return LeaseStale, nil
}

func (e *Engine) leaseLive(l *Lease) (bool, error) {
	if l.PID == 0 {
		return e.now().Sub(l.Seen) < LeaseFallback, nil
	}
	alive := e.ProcessAlive
	if alive == nil {
		alive = proc.Alive
	}
	return alive(l.Process())
}

// sessionThread reads the session's thread, or nil if it has none or it
// is gone.
func (e *Engine) sessionThread(s *Session) (*Thread, error) {
	if s.Thread == "" {
		return nil, nil
	}
	t, err := e.Thread(s.Thread)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return t, err
}

// releaseStaleHeld releases the leases of the given sessions bound to
// thread that are stale or revoked, holding the thread's lock, and
// returns their IDs.
func (e *Engine) releaseStaleHeld(held *store.Locks, thread string, sessions []Session) ([]string, error) {
	if err := e.checkHeld(held, "releasing leases of thread "+thread, []store.LockKey{store.ThreadLock(thread)}); err != nil {
		return nil, err
	}
	t, err := e.Thread(thread)
	if err != nil {
		return nil, err
	}
	var released []string
	for _, s := range sessions {
		cur, err := e.Session(s.Agent, s.ID)
		if err != nil {
			return released, err
		}
		if cur.Thread != thread || cur.Lease == nil {
			continue
		}
		state, err := e.LeaseState(cur, t)
		if err != nil {
			return released, err
		}
		if state != LeaseStale && state != LeaseRevoked {
			continue
		}
		cur.Lease = nil
		if err := e.SaveSession(cur); err != nil {
			return released, err
		}
		released = append(released, cur.ID)
	}
	return released, nil
}

// ReleaseSession releases the session's lease by hand (pair-tree session
// release), holding its thread's lock. Its record stays, so a revert can
// still revoke it; its tool windows are abandoned. changed reports
// whether it held a lease.
//
// The locks are planned from the record. If the record names a thread
// whose lock isn't held when it is read again under them (a SessionStart
// bound it, for the first time or to another thread, in between), it
// plans again: a lease is never cleared without its thread's lock.
func (e *Engine) ReleaseSession(ctx context.Context, agent, id string) (s *Session, changed bool, err error) {
	if _, err := e.Session(agent, id); err != nil {
		return nil, false, err
	}
	plan := func() ([]store.LockKey, error) {
		cur, err := e.Session(agent, id)
		if err != nil || cur.Thread == "" {
			return nil, err
		}
		return []store.LockKey{store.ThreadLock(cur.Thread)}, nil
	}
	for range maxReleaseAttempts {
		replan := false
		err = e.s.WithLocks(ctx, plan, func(held *store.Locks) error {
			if err := e.atStep("release-read"); err != nil {
				return err
			}
			if s, err = e.Session(agent, id); err != nil {
				return err
			}
			if s.Thread != "" && !held.HoldsIn(e.s, store.ThreadLock(s.Thread)) {
				replan = true
				return nil
			}
			if s.Lease == nil {
				return nil
			}
			s.Lease, changed = nil, true
			return e.SaveSession(s)
		})
		if err != nil {
			return nil, false, err
		}
		if !replan {
			return s, changed, nil
		}
	}
	return nil, false, store.ErrLockSetUnstable
}

// maxReleaseAttempts bounds ReleaseSession's plans.
const maxReleaseAttempts = 16

// FindSession finds a session by ID among every agent's sessions.
func (e *Engine) FindSession(id string) (*Session, error) {
	if err := store.CheckID(id); err != nil {
		return nil, err
	}
	all, err := e.Sessions()
	if err != nil {
		return nil, err
	}
	var found []Session
	for _, s := range all {
		if s.ID == id {
			found = append(found, s)
		}
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("session %s: %w", id, ErrNotFound)
	case 1:
		return &found[0], nil
	}
	return nil, fmt.Errorf("session %s exists for several agents", id)
}

// SessionStatus is a session with its lease's state.
type SessionStatus struct {
	Session
	State string `json:"state"`
}

// ListSessions returns every session with its lease's state, oldest
// first.
func (e *Engine) ListSessions() ([]SessionStatus, error) {
	all, err := e.Sessions()
	if err != nil {
		return nil, err
	}
	out := make([]SessionStatus, 0, len(all))
	threads := map[string]*Thread{}
	for _, s := range all {
		t, ok := threads[s.Thread]
		if !ok {
			if t, err = e.sessionThread(&s); err != nil {
				return nil, err
			}
			threads[s.Thread] = t
		}
		state, err := e.LeaseState(&s, t)
		if err != nil {
			return nil, err
		}
		out = append(out, SessionStatus{s, state})
	}
	return out, nil
}
