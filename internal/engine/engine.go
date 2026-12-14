// Package engine implements Pairtree's operations on PairDB: projects and
// worktrees now; checkouts, sync, merge, revert, fork and blame as they
// land.
package engine

import (
	"errors"
	"sync"
	"time"

	"github.com/fantashley/pair-tree/internal/ghx"
	"github.com/fantashley/pair-tree/internal/proc"
	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/store"
)

// ErrNotFound is returned for a project or worktree that doesn't exist.
var ErrNotFound = errors.New("not found")

// Engine runs Pairtree's operations against one store.
type Engine struct {
	s *store.Store
	// Now returns the current time. Tests may replace it.
	Now func() time.Time
	// maintainSaid holds the maintenance warnings this process gave
	// that nothing on disk can mark as given.
	maintainSaid sync.Map
	// ProcessAlive reports whether a session lease's process is running;
	// nil means proc.Alive. Tests may replace it.
	ProcessAlive func(proc.Process) (bool, error)
	// step, if set, is called before each durable step of a multi-step
	// operation, by name; an error stops the operation there, as a crash
	// would. Tests use it.
	step func(name string) error
	// Fail, if set, is called at points where an operation can fail
	// without stopping, by name; an error it returns is that failure,
	// handled as the operation handles a real one (unlike step's, which
	// stop it as a crash would). Tests set it. Names: "commits" (recording
	// the commits made in a checkout, once HEAD has moved), and a
	// handover's steps ("handover-commit" … "handover-clear"), which
	// leave it interrupted. At "owners-local" (before the ownership index
	// reads this machine's copies of a thread's batches) a test may change
	// the log instead, returning nil.
	Fail func(name string) error
	// clone, if set, replaces the system's file cloning in mounts (see
	// cloneFunc). Tests set it.
	clone cloneFunc
	// remoteOpener, if set, opens remotes instead of their backends.
	// Tests set it.
	remoteOpener func(*RemoteConfig) (remote.Remote, error)
	// gcsOptions, if set, adjusts a GCS remote's options before it is
	// opened (tests point it at a fake server). Never set from outside.
	gcsOptions func(*remote.GCSOptions)
	// StartAuto, if set, starts the automatic push and pull worker in the
	// background (the CLI starts a detached pair-tree remote auto-run;
	// tests run it in process). Nil starts nothing.
	StartAuto func() error
	// gh, if set, runs the GitHub CLI instead of ghx.Exec (tests answer
	// for GitHub).
	gh ghx.Runner
}

// failAt returns the failure Fail injects at name, if any.
func (e *Engine) failAt(name string) error {
	if e.Fail == nil {
		return nil
	}
	return e.Fail(name)
}

func (e *Engine) atStep(name string) error {
	if e.step == nil {
		return nil
	}
	if err := e.step(name); err != nil {
		return &stopped{err}
	}
	return nil
}

// stopped is the error of an operation a test stopped at a step, as a
// crash would: callers that carry on past a failed sync (a revert's)
// must stop on it instead.
type stopped struct{ err error }

func (s *stopped) Error() string { return s.err.Error() }
func (s *stopped) Unwrap() error { return s.err }

// isStopped reports whether err is a test's stop (see stopped).
func isStopped(err error) bool {
	var s *stopped
	return errors.As(err, &s)
}

// New returns an engine for s.
func New(s *store.Store) *Engine {
	e := &Engine{s: s, Now: time.Now}
	// Taking locks finishes an automatic pull's journal, and a join's
	// the automatic worker started, instead of refusing
	// (docs/DESIGN.md, "Automatic push and pull"). Not for a read-only
	// handle, which must write nothing: it refuses as for any journal.
	if !s.ReadOnly() {
		s.SetPullRecovery(e.recoverAuto)
	}
	return e
}

// Store returns the engine's store.
func (e *Engine) Store() *store.Store { return e.s }

func (e *Engine) now() time.Time { return e.Now().UTC() }
