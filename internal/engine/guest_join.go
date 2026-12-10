package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/fantashley/pair-tree/internal/proc"
	"github.com/fantashley/pair-tree/internal/store"
)

// ErrSessionAmbiguous is wrapped by the error JoinGuest returns when
// several live sessions share the process it was run from.
var ErrSessionAmbiguous = errors.New("several live sessions run in this process")

// ErrNoSession is wrapped by the error JoinGuest returns when no live
// session runs the command.
var ErrNoSession = errors.New("no live agent session runs this command")

// JoinOptions say what JoinGuest does.
type JoinOptions struct {
	// Session is the session's ID; "" finds the live session whose lease
	// names an ancestor of PID.
	Session string
	// PID is the process to start the search from (0: this one).
	PID int
	// Leave leaves the checkout instead.
	Leave bool
}

// Joined is what JoinGuest did.
type Joined struct {
	Session  string `json:"session"`
	Agent    string `json:"agent"`
	Thread   string `json:"thread"`
	Checkout string `json:"checkout"`
	Worktree string `json:"worktree"`
	Path     string `json:"path"`
	// Own says the checkout is of a worktree the session's thread owns:
	// its edits are recorded there anyway.
	Own     bool `json:"own,omitempty"`
	Changed bool `json:"changed"`
}

// JoinSession finds the session a join names: by ID, else the live
// session whose lease's process is an ancestor of pid.
func (e *Engine) JoinSession(id string, pid int) (*Session, error) {
	if id != "" {
		return e.FindSession(id)
	}
	all, err := e.Sessions()
	if err != nil {
		return nil, err
	}
	if pid == 0 {
		pid = os.Getpid()
	}
	ancestors := map[proc.Process]bool{}
	proc.FindAncestor(pid, func(info *proc.Info) bool {
		ancestors[info.Process] = true
		return false
	})
	var found []Session
	for _, s := range all {
		if s.Lease == nil || s.Thread == "" || s.Unbound != "" || s.Lease.PID == 0 || !ancestors[s.Lease.Process()] {
			continue
		}
		t, err := e.Thread(s.Thread)
		if err != nil {
			continue
		}
		if state, err := e.LeaseState(&s, t); err != nil || state != LeaseLive {
			continue
		}
		found = append(found, s)
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("%w: give --session ID (pair-tree session list shows them)", ErrNoSession)
	case 1:
		return &found[0], nil
	}
	var ids []string
	for _, s := range found {
		ids = append(ids, s.Agent+" "+s.ID)
	}
	return nil, fmt.Errorf("%w (%v): give --session ID", ErrSessionAmbiguous, ids)
}

// JoinGuest joins (or leaves) the checkout around dir for the session:
// its tools that aren't scoped to paths are recorded there as a guest's
// from its next tool call (see docs/DESIGN.md, "Guest checkouts"). The
// join lasts as long as the session's current lease.
func (e *Engine) JoinGuest(ctx context.Context, dir string, opts JoinOptions) (*Joined, error) {
	s, err := e.JoinSession(opts.Session, opts.PID)
	if err != nil {
		return nil, err
	}
	_, ref, err := e.FindCheckout(dir)
	if err != nil {
		return nil, err
	}
	co, err := e.Checkout(ref.ID)
	if err != nil {
		return nil, err
	}
	var out *Joined
	err = e.s.WithLocks(ctx, func() ([]store.LockKey, error) {
		cur, err := e.Session(s.Agent, s.ID)
		if err != nil {
			return nil, err
		}
		if cur.Thread == "" {
			return nil, fmt.Errorf("session %s %w", s.ID, ErrNoSession)
		}
		return []store.LockKey{store.ThreadLock(cur.Thread)}, nil
	}, func(held *store.Locks) error {
		cur, err := e.Session(s.Agent, s.ID)
		if err != nil {
			return err
		}
		if cur.Lease == nil || cur.Thread == "" {
			return fmt.Errorf("session %s holds no lease: %w", s.ID, ErrNoSession)
		}
		w, err := e.Worktree(co.Worktree)
		if err != nil {
			return err
		}
		out = &Joined{Session: cur.ID, Agent: cur.Agent, Thread: cur.Thread, Checkout: co.ID,
			Worktree: w.ID, Path: co.Path, Own: w.Owner == cur.Thread}
		has := func(j GuestJoin) bool { return j.Checkout == co.ID && j.Lease == cur.Lease.ID }
		// Joins under an older lease are dropped as they are rewritten.
		kept := slices.DeleteFunc(slices.Clone(cur.Guests), func(j GuestJoin) bool { return j.Lease != cur.Lease.ID })
		switch {
		case opts.Leave:
			n := len(kept)
			kept = slices.DeleteFunc(kept, has)
			out.Changed = len(kept) != n
		case !slices.ContainsFunc(kept, has):
			kept = append(kept, GuestJoin{Checkout: co.ID, Worktree: w.ID, Lease: cur.Lease.ID, Joined: e.now()})
			out.Changed = true
		}
		if !out.Changed && len(kept) == len(cur.Guests) {
			return nil
		}
		cur.Guests = kept
		return e.SaveSession(cur)
	})
	return out, err
}
