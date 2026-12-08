// Package engine implements Pairtree's operations on PairDB: projects and
// worktrees now; checkouts, sync, merge, revert, fork and blame as they
// land.
package engine

import (
	"errors"
	"time"

	"github.com/fantashley/pair-tree/internal/proc"
	"github.com/fantashley/pair-tree/internal/store"
)

// ErrNotFound is returned for a project or worktree that doesn't exist.
var ErrNotFound = errors.New("not found")

// Engine runs Pairtree's operations against one store.
type Engine struct {
	s *store.Store
	// Now returns the current time. Tests may replace it.
	Now func() time.Time
	// ProcessAlive reports whether a session lease's process is running;
	// nil means proc.Alive. Tests may replace it.
	ProcessAlive func(proc.Process) (bool, error)
	// step, if set, is called before each durable step of a multi-step
	// operation, by name; an error stops the operation there, as a crash
	// would. Tests use it.
	step func(name string) error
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
	return &Engine{s: s, Now: time.Now}
}

// Store returns the engine's store.
func (e *Engine) Store() *store.Store { return e.s }

func (e *Engine) now() time.Time { return e.Now().UTC() }
