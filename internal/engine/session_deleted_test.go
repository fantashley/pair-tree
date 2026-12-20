package engine

import (
	"context"
	"errors"
	"testing"
)

// bindSessions saves sessions bound to thread at the given epochs, as a
// SessionStart would have.
func bindSessions(t *testing.T, e *Engine, thread string, epochs map[string]int64) {
	t.Helper()
	for id, epoch := range epochs {
		if err := e.SaveSession(&Session{ID: id, Agent: "claude-code", Thread: thread, Epoch: epoch, Handover: "thread_next"}); err != nil {
			t.Fatal(err)
		}
	}
}

// setThreadEpoch raises a thread's revert epoch, as a revert does.
func setThreadEpoch(t *testing.T, e *Engine, thread string, epoch int64) {
	t.Helper()
	th, err := e.Thread(thread)
	if err != nil {
		t.Fatal(err)
	}
	th.Epoch = epoch
	p, err := e.threadPath(thread, ThreadFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.WriteJSON(p, th); err != nil {
		t.Fatal(err)
	}
}

// wantDeleted checks what a session kept of its deleted thread, and
// whether it counts as revoked now the thread is gone.
func wantDeleted(t *testing.T, e *Engine, id, thread string, epoch int64, revoked bool) {
	t.Helper()
	s, err := e.Session("claude-code", id)
	if err != nil {
		t.Fatal(err)
	}
	if s.Deleted == nil || s.Deleted.Thread != thread || s.Deleted.Epoch != epoch {
		t.Fatalf("%s kept %+v, want %s at %d", id, s.Deleted, thread, epoch)
	}
	if Revoked(s, nil) != revoked || DeletedCurrent(s) == revoked {
		t.Fatalf("%s: revoked %v, current %v, want revoked %v", id, Revoked(s, nil), DeletedCurrent(s), revoked)
	}
	state, err := e.LeaseState(s, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[bool]string{true: LeaseRevoked, false: LeaseUnbound}[revoked]; state != want {
		t.Fatalf("%s: lease state %s, want %s", id, state, want)
	}
}

// TestDeleteThreadMarksSessions: a delete records the thread's epoch on
// every session still bound to it before the thread goes, so a revoked
// one stays revoked, and a retry after any interruption records it all.
func TestDeleteThreadMarksSessions(t *testing.T) {
	for _, stop := range []int{0, 1, 2} {
		t.Run(map[int]string{0: "whole", 1: "first save", 2: "second save"}[stop], func(t *testing.T) {
			e := newEngine(t)
			ctx := context.Background()
			th, _, _ := threadWith(t, e, syncRepo(t).Dir)
			bindSessions(t, e, th, map[string]int64{"old": 0, "new": 3})
			setThreadEpoch(t, e, th, 3)
			if stop > 0 {
				n := 0
				e.step = func(name string) error {
					if name == "delete-session" {
						if n++; n == stop {
							return errors.New("interrupted")
						}
					}
					return nil
				}
				if _, err := e.DeleteThread(ctx, th, true); err == nil {
					t.Fatal("the delete didn't stop")
				}
				e.step = nil
				if _, err := e.Thread(th); err != nil {
					t.Fatalf("the thread went with a session unsaved: %v", err)
				}
			}
			// The retry saves every session again, marked or not, so no
			// mark an interrupted save left undurable is trusted.
			saves := 0
			e.step = func(name string) error {
				if name == "delete-session" {
					saves++
				}
				return nil
			}
			if _, err := e.DeleteThread(ctx, th, true); err != nil {
				t.Fatal(err)
			}
			e.step = nil
			if saves != 2 {
				t.Fatalf("%d sessions saved, want 2", saves)
			}
			if _, err := e.Thread(th); !errors.Is(err, ErrNotFound) {
				t.Fatalf("thread: %v", err)
			}
			wantDeleted(t, e, "old", th, 3, true)
			wantDeleted(t, e, "new", th, 3, false)
		})
	}
}

// TestRevokedOutlivesPulledCopy: a copy of the thread from before the
// revert, brought back after the delete, revives no session it revoked.
func TestRevokedOutlivesPulledCopy(t *testing.T) {
	s := &Session{ID: "s", Thread: "thread_a", Epoch: 0, Deleted: &DeletedBinding{Thread: "thread_a", Epoch: 2}}
	if !Revoked(s, &Thread{ID: "thread_a", Epoch: 0}) {
		t.Fatal("the old copy revived it")
	}
	// What it kept of another binding counts for nothing.
	s.Thread = "thread_b"
	if Revoked(s, nil) || DeletedCurrent(s) {
		t.Fatal("another thread's record counted")
	}
}

// TestRemoteApplyDeletesMarksSessions: --apply-deletes records the
// removed thread's epoch on its sessions too, also after an interruption
// at that step or at the removal.
func TestRemoteApplyDeletesMarksSessions(t *testing.T) {
	for _, step := range []string{"", "remote-apply-sessions", "delete-session", "remote-apply-remove"} {
		t.Run("stop at "+step, func(t *testing.T) {
			a, b, dir := twoMachines(t)
			d := newDeleteScene(t, a, b, dir)
			ctx := context.Background()
			// The thread was reverted (epoch 1) where it was made; this
			// machine has that copy, and one session from before it.
			setThreadEpoch(t, a.e, d.t1, 1)
			a.push(t)
			b.pull(t)
			bindSessions(t, b.e, d.t1, map[string]int64{"old": 0, "new": 1})
			a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
			b.pull(t)
			if step != "" {
				stopAtStep(b, step)
				if _, err := b.e.RemotePull(ctx, "shared", PullOptions{ApplyDeletes: true}); err == nil {
					t.Fatal("the apply didn't stop")
				}
				b.e.step = nil
				b.pull(t)
			} else {
				b.applyDeletes(t, false)
			}
			gone(t, b, d.t1, d.wt1)
			wantDeleted(t, b.e, "old", d.t1, 1, true)
			wantDeleted(t, b.e, "new", d.t1, 1, false)
		})
	}
}
