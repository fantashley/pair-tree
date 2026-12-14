package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/store"
)

// autoBoth gives each of the projects the same automatic mapping to
// "shared" on m.
func autoBoth(t *testing.T, m *machine, opts AutoOptions, projects ...string) {
	t.Helper()
	for _, p := range projects {
		o := opts
		o.Project, o.Remote = p, "shared"
		if _, err := m.e.AutoConfigure(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
}

// askPull queues a pull of project, as a fetch seen by a sync would,
// due now, and returns the request.
func askPull(t *testing.T, m *machine, project string) AutoRequest {
	t.Helper()
	mp, err := m.e.AutoMappingOf(project)
	if err != nil || mp == nil {
		t.Fatalf("mapping of %s: %v", project, err)
	}
	now := m.e.now()
	req := AutoRequest{Mapping: mp.ID, Refs: []string{"refs/remotes/origin/main"}, Asked: now, Next: now, Until: now.Add(autoPullWindow)}
	if err := m.e.updateAutoState(context.Background(), project, func(_ *AutoMapping, st *AutoState) (bool, error) {
		r := req
		st.Pull = &r
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	return req
}

func autoStateOf(t *testing.T, m *machine, project string) *AutoState {
	t.Helper()
	st, err := m.e.autoState(project)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// publishedScene: a joined old into canon and published it; b holds
// both projects, each with the same mapping.
func publishedScene(t *testing.T, opts AutoOptions) (a, b *machine, sa *dupScene) {
	t.Helper()
	a, b, _ = twoMachines(t)
	sa = joinedScene(t, a, b, nil)
	a.publishJoin(t, sa.old, sa.canon)
	// History the join's pull brings in.
	a.work(t, sa.tOld, sa.coOld, "later.txt", "later\n")
	a.push(t)
	autoBoth(t, b, opts, sa.old, sa.canon)
	return a, b, sa
}

// checkAutoJoined checks that b joined old into canon by itself and
// then pulled, under one new mapping, with the request carried over.
func checkAutoJoined(t *testing.T, a, b *machine, sa *dupScene, req AutoRequest) {
	t.Helper()
	if ps := b.liveProjects(t); !slices.Equal(ps, []string{sa.canon}) {
		t.Fatalf("b's projects: %v", ps)
	}
	if d, _, err := b.e.PendingJoin(); err != nil || d != "" {
		t.Fatalf("pending join %q %v", d, err)
	}
	if to, _, err := b.e.ResolveProject(sa.old); err != nil || to != sa.canon {
		t.Fatalf("%s leads to %s on b (%v)", sa.old, to, err)
	}
	mp, err := b.e.AutoMappingOf(sa.canon)
	if err != nil || mp == nil || mp.ID == req.Mapping || !mp.Pull {
		t.Fatalf("the survivor's mapping: %+v %v", mp, err)
	}
	if old, err := b.e.AutoMappingOf(sa.old); err != nil || old != nil {
		t.Fatalf("the dropped project's mapping: %+v %v", old, err)
	}
	st := autoStateOf(t, b, sa.canon)
	if st.Push != nil {
		t.Fatalf("a push was queued: %+v", st.Push)
	}
	if st.LastPull == nil || st.LastPull.Outcome != AutoOK || st.LastPull.Gen == 0 {
		t.Fatalf("the pull after the join: %+v", st.LastPull)
	}
	// The one request, still polling through its window.
	if st.Pull == nil || st.Pull.Mapping != mp.ID || !st.Pull.Asked.Equal(req.Asked) || !st.Pull.Until.Equal(req.Until) || st.Pull.Polls != 1 || !slices.Equal(st.Pull.Refs, req.Refs) {
		t.Fatalf("the request carried over: %+v", st.Pull)
	}
	sameHistory(t, a, b)
}

// TestAutoJoin: a fetch's pull of either project applies the join the
// remote published, where both have the same mapping, and then pulls.
func TestAutoJoin(t *testing.T) {
	ctx := context.Background()
	for _, which := range []string{"dropped", "survivor"} {
		t.Run(which, func(t *testing.T) {
			a, b, sa := publishedScene(t, AutoOptions{Push: true, Pull: true})
			p := sa.canon
			if which == "dropped" {
				p = sa.old
			}
			req := askPull(t, b, p)
			if err := b.e.AutoRun(ctx); err != nil {
				t.Fatal(err)
			}
			checkAutoJoined(t, a, b, sa, req)
			// Nothing was pushed: the remote is where a left it.
			if got, want := b.view(t).Gen, a.view(t).Gen; got != want {
				t.Fatalf("the remote moved to %d (a left it at %d)", got, want)
			}
		})
	}
}

// TestAutoJoinChain: two joins into one project are applied one per
// pull, the request carried from each to the next, whichever of the
// three projects the fetch's pull is for: a dropped project's pull
// meets the other join too (the remote holds its worktrees under the
// survivor), and passes over it.
func TestAutoJoinChain(t *testing.T) {
	ctx := context.Background()
	for _, which := range []string{"survivor", "old", "other"} {
		t.Run(which, func(t *testing.T) {
			a, b, _ := twoMachines(t)
			sa, other := threeSpellings(t, a, b, nil)
			if _, err := a.e.RemotePublishJoins(ctx, "shared", []JoinPair{{sa.old, sa.canon}, {other, sa.canon}}, RemotePublishJoinOptions{}); err != nil {
				t.Fatal(err)
			}
			autoBoth(t, b, AutoOptions{Pull: true}, sa.old, other, sa.canon)
			p := map[string]string{"survivor": sa.canon, "old": sa.old, "other": other}[which]
			req := askPull(t, b, p)
			if err := b.e.AutoRun(ctx); err != nil {
				t.Fatal(err)
			}
			if ps := b.liveProjects(t); !slices.Equal(ps, []string{sa.canon}) {
				t.Fatalf("b's projects: %v", ps)
			}
			st := autoStateOf(t, b, sa.canon)
			if st.LastPull == nil || st.LastPull.Outcome != AutoOK || st.Pull == nil || !st.Pull.Asked.Equal(req.Asked) {
				t.Fatalf("after the chain: %+v %+v", st.LastPull, st.Pull)
			}
			sameHistory(t, a, b)
		})
	}
}

// TestAutoJoinNot: where the mappings don't already consent, the worker
// applies nothing: a join a manual pull would apply is skipped, one
// that needs settings changed fails with the reason.
func TestAutoJoinNot(t *testing.T) {
	ctx := context.Background()
	unchanged := func(t *testing.T, b *machine, sa *dupScene) {
		t.Helper()
		if _, err := b.e.Project(sa.old); err != nil {
			t.Fatalf("the worker changed b: %v", err)
		}
		if rs, err := b.e.redirects(); err != nil || len(rs) != 0 {
			t.Fatalf("redirects on b: %v %v", rs, err)
		}
		if d, _, err := b.e.PendingJoin(); err != nil || d != "" {
			t.Fatalf("pending join %q %v", d, err)
		}
	}
	t.Run("one mapping", func(t *testing.T) {
		_, b, sa := publishedScene(t, AutoOptions{Pull: true})
		if _, err := b.e.AutoConfigure(ctx, AutoOptions{Project: sa.old, Off: true}); err != nil {
			t.Fatal(err)
		}
		askPull(t, b, sa.canon)
		if err := b.e.AutoRun(ctx); err != nil {
			t.Fatal(err)
		}
		st := autoStateOf(t, b, sa.canon)
		if st.Pull != nil || st.LastPull == nil || st.LastPull.Outcome != AutoFailed || !strings.Contains(st.LastPull.Message, "set up the same mapping for both") {
			t.Fatalf("with one mapping: %+v %+v", st.Pull, st.LastPull)
		}
		unchanged(t, b, sa)
	})
	t.Run("mappings differ", func(t *testing.T) {
		_, b, sa := publishedScene(t, AutoOptions{Pull: true})
		autoBoth(t, b, AutoOptions{Pull: true, Push: true}, sa.old)
		askPull(t, b, sa.canon)
		if err := b.e.AutoRun(ctx); err != nil {
			t.Fatal(err)
		}
		st := autoStateOf(t, b, sa.canon)
		if st.Pull != nil || st.LastPull == nil || st.LastPull.Outcome != AutoFailed || !strings.Contains(st.LastPull.Message, "mappings of") {
			t.Fatalf("with different mappings: %+v %+v", st.Pull, st.LastPull)
		}
		unchanged(t, b, sa)
	})
	t.Run("a list holding one", func(t *testing.T) {
		_, b, sa := publishedScene(t, AutoOptions{Pull: true})
		if _, err := b.e.RemoteAdd(ctx, "narrow", t.TempDir()+"/narrow"); err != nil {
			t.Fatal(err)
		}
		if _, err := b.e.RemoteProjects(ctx, "narrow", RemoteProjectsOptions{Projects: []string{sa.canon}}); err != nil {
			t.Fatal(err)
		}
		askPull(t, b, sa.old)
		if err := b.e.AutoRun(ctx); err != nil {
			t.Fatal(err)
		}
		st := autoStateOf(t, b, sa.old)
		if st.Pull != nil || st.LastPull == nil || st.LastPull.Outcome != AutoFailed || !strings.Contains(st.LastPull.Message, "remote projects narrow") {
			t.Fatalf("with a list holding one: %+v %+v", st.Pull, st.LastPull)
		}
		unchanged(t, b, sa)
	})
	t.Run("pull all", func(t *testing.T) {
		_, b, sa := publishedScene(t, AutoOptions{Pull: true, PullAll: true})
		askPull(t, b, sa.canon)
		if err := b.e.AutoRun(ctx); err != nil {
			t.Fatal(err)
		}
		st := autoStateOf(t, b, sa.canon)
		if st.Pull == nil || st.Pull.Attempts != 1 || st.LastPull == nil || st.LastPull.Outcome != AutoSkipped || !strings.Contains(st.LastPull.Message, "pair-tree remote pull shared") {
			t.Fatalf("with --pull-all: %+v %+v", st.Pull, st.LastPull)
		}
		unchanged(t, b, sa)
	})
	t.Run("a push", func(t *testing.T) {
		_, b, sa := publishedScene(t, AutoOptions{Push: true, Pull: true})
		mp, _ := b.e.AutoMappingOf(sa.canon)
		now := b.e.now()
		if err := b.e.updateAutoState(ctx, sa.canon, func(_ *AutoMapping, st *AutoState) (bool, error) {
			st.Push = &AutoRequest{Mapping: mp.ID, Asked: now, Next: now}
			return true, nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := b.e.AutoRun(ctx); err != nil {
			t.Fatal(err)
		}
		st := autoStateOf(t, b, sa.canon)
		if st.Push == nil || st.LastPush == nil || st.LastPush.Outcome != AutoSkipped {
			t.Fatalf("a push over the join: %+v %+v", st.Push, st.LastPush)
		}
		unchanged(t, b, sa)
	})
	t.Run("the dropped project isn't here", func(t *testing.T) {
		a, b, dir := twoMachines(t)
		sa := joinedScene(t, a, b, nil)
		c := newMachineOn(t, dir, a.repo)
		if _, err := c.e.RemotePull(ctx, "shared", PullOptions{Select: PushSelection{Projects: []string{sa.canon}}}); err != nil {
			t.Fatal(err)
		}
		a.publishJoin(t, sa.old, sa.canon)
		autoBoth(t, c, AutoOptions{Pull: true}, sa.canon)
		askPull(t, c, sa.canon)
		if err := c.e.AutoRun(ctx); err != nil {
			t.Fatal(err)
		}
		// A project that isn't here has no mapping: refused, as a
		// person's pull is, with what to change.
		st := autoStateOf(t, c, sa.canon)
		if st.Pull != nil || st.LastPull == nil || st.LastPull.Outcome != AutoFailed || !strings.Contains(st.LastPull.Message, "set up the same mapping for both") {
			t.Fatalf("without the dropped project: %+v %+v", st.Pull, st.LastPull)
		}
		if rs, err := c.e.redirects(); err != nil || len(rs) != 0 {
			t.Fatalf("redirects on c: %v %v", rs, err)
		}
		if _, err := c.e.RemotePull(ctx, "shared", PullOptions{}); !errors.Is(err, ErrJoinRefused) {
			t.Fatalf("the manual pull: %v", err)
		}
	})
	t.Run("a mapping changed since", func(t *testing.T) {
		_, b, sa := publishedScene(t, AutoOptions{Pull: true})
		// The pull's own consent passes (as if checked just before the
		// mapping changed); the join's check, under its locks, doesn't.
		req := askPull(t, b, sa.canon)
		consent := &AutoConsent{Project: sa.canon, Mapping: req.Mapping, Check: func() error { return nil }}
		req.Mapping = "am_0000000000000000"
		consent.join = &autoJoin{project: sa.canon, req: req}
		_, err := b.e.RemotePull(ctx, "shared", PullOptions{Select: PushSelection{Projects: []string{sa.canon}}, Allow: []string{sa.canon}, Auto: consent})
		if !errors.Is(err, ErrAutoStale) {
			t.Fatalf("under another mapping's request: %v", err)
		}
		unchanged(t, b, sa)
	})
	t.Run("a conflict", func(t *testing.T) {
		// b says the reverse of what the remote says.
		_, b, sa := publishedScene(t, AutoOptions{Pull: true})
		writeRedirect(t, b, sa.canon, sa.old)
		askPull(t, b, sa.old)
		if err := b.e.AutoRun(ctx); err != nil {
			t.Fatal(err)
		}
		st := autoStateOf(t, b, sa.old)
		if st.Pull != nil || st.LastPull == nil || st.LastPull.Outcome != AutoFailed || !strings.Contains(st.LastPull.Message, ErrJoinConflict.Error()) {
			t.Fatalf("with a contradicting redirect: %+v %+v", st.Pull, st.LastPull)
		}
		if d, _, err := b.e.PendingJoin(); err != nil || d != "" {
			t.Fatalf("pending join %q %v", d, err)
		}
		// An unfinished push the join's refusal names is settled by a
		// push or a pull: skipped, not failed.
		busy := fmt.Errorf("%w: remote shared: %w", ErrJoinRefused, ErrPushIntentHere)
		if out := classifyOutcome(busy); out != AutoSkipped || !retryable(busy) || retryable(ErrJoinRefused) || retryable(ErrJoinConflict) {
			t.Fatalf("a refusal for an unfinished push is %s", out)
		}
	})
}

// TestAutoJoinInterrupted: the worker's join stopped at each step is
// finished by the next worker, or by any command that takes locks, and
// the pull that met it then runs once, under the new mapping.
func TestAutoJoinInterrupted(t *testing.T) {
	ctx := context.Background()
	type stop struct {
		step string
		n    int
	}
	stops := []stop{{"join-journal", 1}, {"join-aliases", 1}, {"join-redirect", 1}, {"join-worktree", 1}, {"join-records", 1},
		{"join-index", 1}, {"join-remotes", 1}, {"join-auto", 1}, {"join-auto-state", 1}, {"join-remove", 1}, {"join-clear", 1},
		// After the journal is gone, before the pull is claimed.
		{"auto-claim", 2}}
	for _, st := range stops {
		for _, by := range []string{"worker", "lock"} {
			t.Run(st.step+"/"+by, func(t *testing.T) {
				a, b, sa := publishedScene(t, AutoOptions{Push: true, Pull: true})
				req := askPull(t, b, sa.old)
				b.e.step = stepAt(st.step, st.n)
				if err := b.e.AutoRun(ctx); err == nil {
					t.Fatal("the worker wasn't stopped")
				}
				b.e.step = nil
				d, _, err := b.e.PendingJoin()
				if err != nil {
					t.Fatal(err)
				}
				if want := st.step != "join-journal" && st.step != "auto-claim"; (d != "") != want {
					t.Fatalf("a journal left: %q", d)
				}
				// Another process, as a hook's sync would be.
				other := New(mustOpen(t, b.e.s.Root()))
				if by == "lock" {
					held, err := other.s.Lock(ctx)
					if err != nil {
						t.Fatalf("a lock set over the worker's journal: %v", err)
					}
					held.Release()
					if d, _, err := other.PendingJoin(); err != nil || d != "" {
						t.Fatalf("the journal after a lock was taken: %q %v", d, err)
					}
					if st.step == "join-journal" {
						// Nothing was joined: the request is still the
						// old mapping's.
						if ps := b.liveProjects(t); len(ps) != 2 {
							t.Fatalf("b's projects: %v", ps)
						}
					} else {
						// Joined, the pull queued once and not yet run.
						if ps := b.liveProjects(t); !slices.Equal(ps, []string{sa.canon}) {
							t.Fatalf("b's projects: %v", ps)
						}
						st := autoStateOf(t, b, sa.canon)
						mp, _ := b.e.AutoMappingOf(sa.canon)
						if st.Pull == nil || mp == nil || st.Pull.Mapping != mp.ID || st.Pull.Polls != 0 || st.Push != nil || st.LastPull == nil || st.LastPull.Outcome != AutoJoined {
							t.Fatalf("the state the join left: %+v %+v", st.Pull, st.LastPull)
						}
					}
				}
				if err := other.AutoRun(ctx); err != nil {
					t.Fatalf("the next worker: %v", err)
				}
				checkAutoJoined(t, a, b, sa, req)
			})
		}
	}
}

// TestAutoJoinStillRunning: a command that meets the journal of a join
// the worker is applying right now waits for it, and refuses if the
// worker is still at it after the wait.
func TestAutoJoinStillRunning(t *testing.T) {
	ctx := context.Background()
	_, b, sa := publishedScene(t, AutoOptions{Pull: true})
	askPull(t, b, sa.canon)
	b.e.step = stepAt("join-worktree", 1)
	if err := b.e.AutoRun(ctx); err == nil {
		t.Fatal("the worker wasn't stopped")
	}
	b.e.step = nil
	// A worker's lock, as held by the worker mid-join.
	w := mustOpen(t, b.e.s.Root())
	w.SetJoining(true)
	unlock, err := w.LockAuto(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func(d time.Duration) { autoJoinWait = d }(autoJoinWait)
	autoJoinWait = 150 * time.Millisecond
	other := New(mustOpen(t, b.e.s.Root()))
	if _, err := other.s.Lock(ctx); !errors.Is(err, store.ErrJoinPending) || !strings.Contains(err.Error(), "is applying the join") {
		t.Fatalf("a lock set while the worker joins: %v", err)
	}
	// The worker finishes within the wait.
	autoJoinWait = 30 * time.Second
	go func() {
		time.Sleep(200 * time.Millisecond)
		unlock()
	}()
	held, err := other.s.Lock(ctx)
	if err != nil {
		t.Fatalf("a lock set once the worker's lock is free: %v", err)
	}
	held.Release()
	if d, _, err := other.PendingJoin(); err != nil || d != "" {
		t.Fatalf("the journal: %q %v", d, err)
	}
}

// TestAutoJoinLeavesManualJournal: a join a person started and left
// interrupted is finished by nothing automatic.
func TestAutoJoinLeavesManualJournal(t *testing.T) {
	ctx := context.Background()
	_, b, sa := publishedScene(t, AutoOptions{Pull: true})
	askPull(t, b, sa.canon)
	b.e.step = stepAt("join-worktree", 1)
	if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); err == nil {
		t.Fatal("the manual pull wasn't stopped")
	}
	b.e.step = nil
	other := New(mustOpen(t, b.e.s.Root()))
	if _, err := other.s.Lock(ctx); !errors.Is(err, store.ErrJoinPending) {
		t.Fatalf("a lock set over a manual pull's journal: %v", err)
	}
	if err := other.AutoRun(ctx); !errors.Is(err, store.ErrJoinPending) {
		t.Fatalf("the worker over a manual pull's journal: %v", err)
	}
	if d, _, err := b.e.PendingJoin(); err != nil || d != sa.old {
		t.Fatalf("the journal: %q %v", d, err)
	}
	// The manual pull finishes it, as before.
	if res := b.pull(t); len(res.Joined) != 1 {
		t.Fatalf("the manual pull again: %+v", res)
	}
}
