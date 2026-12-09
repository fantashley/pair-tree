package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/store"
)

// A release planned from a never-bound record, racing the session's
// first binding, plans again and clears the new lease only holding the
// thread's lock.
func TestReleaseRacesFirstBind(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	th := newThread(t, e)
	if err := e.SaveSession(&Session{ID: "s1", Agent: "claude-code", Started: e.now()}); err != nil {
		t.Fatal(err)
	}
	reads, lockedAtWrite := 0, false
	e.step = func(name string) error {
		if name != "release-read" {
			return nil
		}
		reads++
		if reads == 1 {
			// A SessionStart binds it now, holding the thread's lock.
			held, err := e.s.Lock(ctx, store.ThreadLock(th))
			if err != nil {
				return err
			}
			defer held.Release()
			return e.SaveSession(&Session{ID: "s1", Agent: "claude-code", Thread: th, Bound: e.now(),
				Lease: e.NewLease(nil), Started: e.now()})
		}
		// The release holds the thread's lock now: no one else can take it.
		lctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		held, err := e.s.Lock(lctx, store.ThreadLock(th))
		if err == nil {
			held.Release()
			return nil
		}
		lockedAtWrite = errors.Is(err, context.DeadlineExceeded)
		return nil
	}
	s, changed, err := e.ReleaseSession(ctx, "claude-code", "s1")
	if err != nil {
		t.Fatal(err)
	}
	if reads != 2 || !lockedAtWrite {
		t.Fatalf("read %d times; thread locked at the write: %v", reads, lockedAtWrite)
	}
	if !changed || s.Thread != th || s.Lease != nil {
		t.Fatalf("released %+v, changed %v", s, changed)
	}
	cur, err := e.Session("claude-code", "s1")
	if err != nil || cur.Thread != th || cur.Lease != nil {
		t.Fatalf("record %+v %v", cur, err)
	}

	// A never-bound record is left as it is.
	e.step = nil
	if err := e.SaveSession(&Session{ID: "s2", Agent: "claude-code", Started: e.now()}); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := e.ReleaseSession(ctx, "claude-code", "s2"); err != nil || changed {
		t.Fatalf("release of an unbound session: %v %v", changed, err)
	}
}
