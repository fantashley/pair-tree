package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/store"
)

// machine is one PairDB with a clone of the shared project.
type machine struct {
	e    *Engine
	repo string // the clone the project's worktrees are recorded from
}

const testOrigin = "https://example.com/team/proj.git"

// twoMachines sets up two PairDBs, each with its own clone of one
// project (same origin URL, so the same project), and a folder remote
// both use, named "shared".
func twoMachines(t *testing.T) (a, b *machine, dir string) {
	t.Helper()
	gittest.Setup(t)
	r := gittest.Init(t)
	r.Write("README.md", "hello\n", 0o644)
	r.Write("src/main.go", "package main\n", 0o644)
	r.Commit("first")
	r.Git("remote", "add", "origin", testOrigin)
	clone := filepath.Join(t.TempDir(), "clone")
	if out, err := exec.Command("git", "clone", "-q", r.Dir, clone).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", clone, "remote", "set-url", "origin", testOrigin).CombinedOutput(); err != nil {
		t.Fatalf("set-url: %v\n%s", err, out)
	}
	dir = filepath.Join(t.TempDir(), "remote")
	newMachine := func(repo string) *machine {
		s, err := store.Open(filepath.Join(t.TempDir(), "pairdb"))
		if err != nil {
			t.Fatal(err)
		}
		m := &machine{e: New(s), repo: repo}
		if _, err := m.e.RemoteAdd(context.Background(), "shared", dir); err != nil {
			t.Fatal(err)
		}
		return m
	}
	return newMachine(r.Dir), newMachine(clone), dir
}

func (m *machine) push(t *testing.T) *PushResult {
	t.Helper()
	res, err := m.e.RemotePush(context.Background(), "shared", PushOptions{})
	if err != nil {
		t.Fatalf("push: %v", err)
	}
	return res
}

func (m *machine) pull(t *testing.T) *PullResult {
	t.Helper()
	res, err := m.e.RemotePull(context.Background(), "shared", PullOptions{})
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	return res
}

// start records a worktree from the clone's HEAD, mounts it and makes a
// thread owning it, with a first prompt.
func (m *machine) start(t *testing.T) (wt, thread, dir string) {
	t.Helper()
	c := create(t, m.e, CreateOptions{Repo: m.repo})
	dir = mount(t, m.e, MountOptions{Worktree: c.Worktree.ID, Dir: filepath.Join(t.TempDir(), "co")}).Path
	tc, err := m.e.CreateThread(context.Background(), ThreadOptions{Prompt: "add a feature", Author: "ashley", Worktree: c.Worktree.ID})
	if err != nil {
		t.Fatal(err)
	}
	return c.Worktree.ID, tc.Thread.ID, dir
}

// work writes a file in a checkout and records it as an agent's, then a
// reply.
func (m *machine) work(t *testing.T, thread, dir, p, data string) {
	t.Helper()
	write(t, dir, p, data, 0o644)
	doSync(t, m.e, dir, SyncOptions{Agent: "claude-code"})
	if _, err := m.e.AppendMessage(context.Background(), thread, MessageOptions{Role: RoleAgent, Author: "claude-code", Text: "wrote " + p}); err != nil {
		t.Fatal(err)
	}
}

// sameHistory checks that two machines hold the same logs and portable
// fields for every object they share.
func sameHistory(t *testing.T, a, b *machine) {
	t.Helper()
	da, err := a.e.readLocal()
	if err != nil {
		t.Fatal(err)
	}
	db, err := b.e.readLocal()
	if err != nil {
		t.Fatal(err)
	}
	for k, la := range da.logs {
		lb := db.logs[k]
		if len(la) != len(lb) {
			t.Errorf("%s: %d batches here, %d there", k, len(la), len(lb))
			continue
		}
		for i := range la {
			if la[i].ID != lb[i].ID || la[i].SHA != lb[i].SHA {
				t.Errorf("%s: batch %d differs", k, i)
			}
		}
	}
	for id := range da.threads {
		ta, _ := threadDoc(da.threads[id])
		if db.threads[id] == nil {
			t.Errorf("thread %s missing", id)
			continue
		}
		tb, _ := threadDoc(db.threads[id])
		if !docEqual(ta, tb) {
			t.Errorf("thread %s: %v vs %v", id, ta, tb)
		}
	}
	for id := range da.worktrees {
		if db.worktrees[id] == nil {
			t.Errorf("worktree %s missing", id)
			continue
		}
		wa, _ := worktreeDoc(da.worktrees[id])
		wb, _ := worktreeDoc(db.worktrees[id])
		if !docEqual(wa, wb) {
			t.Errorf("worktree %s: %v vs %v", id, wa, wb)
		}
		ha, hb := headOf(t, a.e, id), headOf(t, b.e, id)
		if ha.Seq != hb.Seq || !manifestsEqual(ha.Manifest, hb.Manifest) {
			t.Errorf("worktree %s: heads differ", id)
		}
	}
}

func wantStates(t *testing.T, m *machine, want map[string]string) {
	t.Helper()
	st, err := m.e.RemoteStatus(context.Background(), "shared")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, o := range st.Objects {
		got[o.Key] = o.State
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("status of %s = %q, want %q (all: %v)", k, got[k], w, got)
		}
	}
}

func TestRemoteRoundTrip(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt, thread, coA := a.start(t)
	a.work(t, thread, coA, "src/feature.go", "package main\n\nfunc feature() {}\n")

	wantStates(t, a, map[string]string{worktreeKey(wt): RemoteLocalOnly, threadKey(thread): RemoteLocalOnly})
	res := a.push(t)
	if res.Gen != 1 || res.Blobs == 0 {
		t.Fatalf("push: %+v", res)
	}
	if again := a.push(t); !again.UpToDate {
		t.Fatalf("second push: %+v", again)
	}
	wantStates(t, a, map[string]string{worktreeKey(wt): RemoteInSync, threadKey(thread): RemoteInSync})
	wantStates(t, b, map[string]string{worktreeKey(wt): RemoteBehind, threadKey(thread): RemoteBehind})

	pr := b.pull(t)
	if !slices.Contains(pr.Imported, threadKey(thread)) || !slices.Contains(pr.Imported, worktreeKey(wt)) {
		t.Fatalf("pull imported %v", pr.Imported)
	}
	sameHistory(t, a, b)
	wantStates(t, b, map[string]string{worktreeKey(wt): RemoteInSync, threadKey(thread): RemoteInSync})
	evA, _ := a.e.Events(thread)
	evB, err := b.e.Events(thread)
	if err != nil || len(evA) != len(evB) {
		t.Fatalf("events: %d here, %d there (%v)", len(evA), len(evB), err)
	}
	// The pulled worktree names no local folder, and has no checkouts.
	wb, err := b.e.Worktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	if wb.Repo != "" || len(wb.Checkouts) != 0 || wb.Owner != thread {
		t.Fatalf("pulled worktree: %+v", wb)
	}
	// The project came with its identity (a network URL) and no folder.
	p, err := b.e.Project(wb.Project)
	if err != nil {
		t.Fatal(err)
	}
	if p.Identity != testOrigin || p.Root != "" {
		t.Fatalf("pulled project: %+v", p)
	}

	// Machine B records a worktree in its clone (giving the project its
	// folder), then mounts the pulled one and works in it.
	create(t, b.e, CreateOptions{Repo: b.repo})
	coB := mount(t, b.e, MountOptions{Worktree: wt, Dir: filepath.Join(t.TempDir(), "cob")}).Path
	if data, err := os.ReadFile(filepath.Join(coB, "src", "feature.go")); err != nil || string(data) != "package main\n\nfunc feature() {}\n" {
		t.Fatalf("mounted file: %q, %v", data, err)
	}
	b.work(t, thread, coB, "src/feature.go", "package main\n\nfunc feature() int { return 1 }\n")
	b.push(t)
	pr = a.pull(t)
	if pr.Appended[worktreeKey(wt)] == 0 || pr.Appended[threadKey(thread)] == 0 {
		t.Fatalf("pull appended %v", pr.Appended)
	}
	sameHistory(t, a, b)
	// A's checkout gets B's edit at its next sync.
	doSync(t, a.e, coA, SyncOptions{})
	if data, err := os.ReadFile(filepath.Join(coA, "src", "feature.go")); err != nil || string(data) != "package main\n\nfunc feature() int { return 1 }\n" {
		t.Fatalf("written back: %q, %v", data, err)
	}
	// Blame on A credits B's line to the agent.
	bl, err := a.e.Blame(ctx, filepath.Join(coA, "src", "feature.go"), BlameOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if l := bl.Lines[2]; l.Edit == nil || l.Edit.Author.Name != "claude-code" || l.Edit.Thread != thread {
		t.Fatalf("blame of line 3: %+v", l)
	}
	if again := a.pull(t); !again.UpToDate {
		t.Fatalf("second pull: %+v", again)
	}
}

func TestRemoteDivergenceRefused(t *testing.T) {
	a, b, _ := twoMachines(t)
	wt, thread, coA := a.start(t)
	a.push(t)
	b.pull(t)
	create(t, b.e, CreateOptions{Repo: b.repo})
	coB := mount(t, b.e, MountOptions{Worktree: wt, Dir: filepath.Join(t.TempDir(), "cob")}).Path

	a.work(t, thread, coA, "a.txt", "from a\n")
	a.push(t)
	b.work(t, thread, coB, "b.txt", "from b\n")

	if _, err := b.e.RemotePush(context.Background(), "shared", PushOptions{}); !errors.Is(err, ErrRemoteAhead) {
		t.Fatalf("push from b: %v", err)
	}
	before, _ := b.e.readLocal()
	rec0, _ := b.e.readReceipt("shared")
	_, err := b.e.RemotePull(context.Background(), "shared", PullOptions{})
	var ref *RemoteRefusal
	if !errors.As(err, &ref) || !slices.Contains(ref.Diverged, worktreeKey(wt)) || !slices.Contains(ref.Diverged, threadKey(thread)) {
		t.Fatalf("pull into b: %v", err)
	}
	after, _ := b.e.readLocal()
	for k := range before.logs {
		if len(before.logs[k]) != len(after.logs[k]) {
			t.Errorf("%s changed under a refused pull", k)
		}
	}
	rec1, _ := b.e.readReceipt("shared")
	if rec0.Gen != rec1.Gen {
		t.Errorf("a refused pull moved the receipt from %d to %d", rec0.Gen, rec1.Gen)
	}
	wantStates(t, b, map[string]string{worktreeKey(wt): RemoteDiverged, threadKey(thread): RemoteDiverged})
	// B's own work goes on.
	b.work(t, thread, coB, "c.txt", "more\n")
}

func TestRemoteFieldsMerge(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	_, thread, _ := a.start(t)
	a.push(t)
	b.pull(t)
	// Different fields on each side merge.
	if _, _, err := a.e.SetArchived(ctx, thread, true); err != nil {
		t.Fatal(err)
	}
	a.push(t)
	if _, err := b.e.RenameThread(ctx, thread, "renamed on b"); err != nil {
		t.Fatal(err)
	}
	// The rename appended an event on b: that is a divergence of the
	// thread's log, unless a's archive appended none. It doesn't.
	b.pull(t)
	tb, _ := b.e.Thread(thread)
	if !tb.Archived || tb.Title != "renamed on b" {
		t.Fatalf("merged thread: %+v", tb)
	}
	b.push(t)
	a.pull(t)
	ta, _ := a.e.Thread(thread)
	if !ta.Archived || ta.Title != "renamed on b" {
		t.Fatalf("a's thread: %+v", ta)
	}
	sameHistory(t, a, b)

	// The same field changed differently is a conflict.
	if _, _, err := a.e.SetArchived(ctx, thread, false); err != nil {
		t.Fatal(err)
	}
	a.push(t)
	tt, _ := b.e.Thread(thread)
	tt.Archived = false
	tt.Title = "x"
	if err := b.e.saveThread(tt); err != nil {
		t.Fatal(err)
	}
	tt.Archived = true
	if err := b.e.saveThread(tt); err != nil {
		t.Fatal(err)
	}
	// b: title changed to "x" (a didn't), archived unchanged: merges.
	b.pull(t)
	if tb, _ := b.e.Thread(thread); tb.Title != "x" || tb.Archived {
		t.Fatalf("merged: %+v", tb)
	}
	b.push(t)
	a.pull(t)
	// Now both change the title.
	ta, _ = a.e.Thread(thread)
	ta.Title = "from a"
	a.e.saveThread(ta)
	a.push(t)
	tb, _ = b.e.Thread(thread)
	tb.Title = "from b"
	b.e.saveThread(tb)
	_, err := b.e.RemotePull(ctx, "shared", PullOptions{})
	var ref *RemoteRefusal
	if !errors.As(err, &ref) || !slices.Contains(ref.Conflicts, threadKey(thread)+".title") {
		t.Fatalf("pull with a conflict: %v", err)
	}
}

// TestRemotePullGuestJoin: a live session of another thread that joined
// a worktree the pull changes refuses it as busy; once a revert revoked
// the session (its lease still fresh), the pull goes on.
func TestRemotePullGuestJoin(t *testing.T) {
	a, b, _ := twoMachines(t)
	wt, thread, coA := a.start(t)
	a.push(t)
	b.pull(t)
	_, other, _ := b.start(t)
	a.work(t, thread, coA, "x.txt", "x\n")
	a.push(t)
	now := b.e.now()
	sess := &Session{ID: "s1", Agent: "codex", Thread: other, Bound: now, Started: now,
		Lease:  &Lease{ID: "l1", Seen: now},
		Guests: []GuestJoin{{Checkout: "co_x", Worktree: wt, Lease: "l1", Joined: now}}}
	if err := b.e.SaveSession(sess); err != nil {
		t.Fatal(err)
	}
	_, err := b.e.RemotePull(context.Background(), "shared", PullOptions{})
	var ref *RemoteRefusal
	if !errors.As(err, &ref) || !slices.ContainsFunc(ref.Busy, func(s string) bool { return strings.Contains(s, "session s1 joined it") }) {
		t.Fatalf("pull under a live guest join: %v", err)
	}
	th, err := b.e.Thread(other)
	if err != nil {
		t.Fatal(err)
	}
	th.Epoch = sess.Epoch + 1
	if err := b.e.saveThread(th); err != nil {
		t.Fatal(err)
	}
	b.pull(t)
	sameHistory(t, a, b)
}

func TestRemotePullRefusesBusy(t *testing.T) {
	a, b, _ := twoMachines(t)
	_, thread, coA := a.start(t)
	a.push(t)
	b.pull(t)
	a.work(t, thread, coA, "x.txt", "x\n")
	a.push(t)
	// An open turn on b's copy of the thread.
	p, _ := b.e.threadPath(thread, TurnFile)
	if err := os.WriteFile(p, []byte(`{"open":{"session":"s","agent":"claude-code","started":"2026-12-10T00:00:00Z","event":1}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := b.e.RemotePull(context.Background(), "shared", PullOptions{})
	var ref *RemoteRefusal
	if !errors.As(err, &ref) || len(ref.Busy) == 0 {
		t.Fatalf("pull under an open turn: %v", err)
	}
	os.Remove(p)
	b.pull(t)
	sameHistory(t, a, b)
}

func TestRemoteLocalDeleteNotResurrected(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt, thread, coA := a.start(t)
	a.push(t)
	b.pull(t)
	if _, err := b.e.DeleteThread(ctx, thread, true); err != nil {
		t.Fatal(err)
	}
	a.work(t, thread, coA, "more.txt", "more\n")
	a.push(t)
	pr := b.pull(t)
	if !slices.Contains(pr.Skipped, threadKey(thread)) || !slices.Contains(pr.Skipped, worktreeKey(wt)) {
		t.Fatalf("pull: %+v", pr)
	}
	if _, err := b.e.Thread(thread); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted thread came back: %v", err)
	}
	wantStates(t, b, map[string]string{threadKey(thread): RemoteDeletedHere})

	// A fork of the deleted thread's worktree needs it: it comes back
	// whole.
	f, err := a.e.ForkThread(ctx, thread, ForkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	a.push(t)
	// The fork's worktree has a fork origin: read back from the receipt,
	// it is still the same field.
	if res := a.push(t); !res.UpToDate {
		t.Fatalf("push again: %+v", res)
	}
	pr = b.pull(t)
	if !slices.Contains(pr.Imported, worktreeKey(wt)) || !slices.Contains(pr.Imported, threadKey(f.Thread.ID)) {
		t.Fatalf("pull of a fork: %+v", pr)
	}
	sameHistory(t, a, b)
	if res := b.push(t); !res.UpToDate {
		t.Fatalf("push from b: %+v", res)
	}
}

func TestRemotePushRace(t *testing.T) {
	a, b, _ := twoMachines(t)
	a.start(t)
	b.start(t)
	a.push(t)
	if _, err := b.e.RemotePush(context.Background(), "shared", PushOptions{}); !errors.Is(err, ErrRemoteAhead) {
		t.Fatalf("push behind: %v", err)
	}
	b.pull(t)
	b.push(t)
	a.pull(t)
	sameHistory(t, a, b)
	sameHistory(t, b, a)
}

// TestRemotePushInterrupted stops a push at each step; running it again
// finishes it. A field changed here after the interruption is pushed, not
// lost to the generation the interrupted push created.
func TestRemotePushInterrupted(t *testing.T) {
	for _, step := range []string{"remote-push-blobs", "remote-push-objects", "remote-push-intent", "remote-push-gen", "remote-push-receipt"} {
		t.Run(step, func(t *testing.T) {
			a, b, _ := twoMachines(t)
			ctx := context.Background()
			_, thread, coA := a.start(t)
			a.push(t)
			b.pull(t)
			a.work(t, thread, coA, "f.txt", "f\n")
			if _, _, err := a.e.SetArchived(ctx, thread, true); err != nil {
				t.Fatal(err)
			}
			a.e.step = func(name string) error {
				if name == step {
					return errors.New("stop")
				}
				return nil
			}
			if _, err := a.e.RemotePush(ctx, "shared", PushOptions{}); err == nil {
				t.Fatal("push didn't stop")
			}
			a.e.step = nil
			if _, _, err := a.e.SetArchived(ctx, thread, false); err != nil {
				t.Fatal(err)
			}
			a.push(t)
			if res := a.push(t); !res.UpToDate {
				t.Fatalf("push again: %+v", res)
			}
			if ta, _ := a.e.Thread(thread); ta.Archived {
				t.Fatal("the interrupted push's field came back")
			}
			b.pull(t)
			sameHistory(t, a, b)
			if tb, _ := b.e.Thread(thread); tb.Archived {
				t.Fatal("b got the interrupted push's field")
			}
			if _, err := os.Stat(filepath.Join(a.e.s.Root(), "remotes", "shared", remotePushIntentFile)); err == nil {
				t.Fatal("intent left")
			}
		})
	}
	// An interrupted push whose number another machine took leaves
	// nothing to finish.
	t.Run("lost", func(t *testing.T) {
		a, b, _ := twoMachines(t)
		a.start(t)
		b.start(t)
		a.e.step = func(name string) error {
			if name == "remote-push-intent" {
				return errors.New("stop")
			}
			return nil
		}
		if _, err := a.e.RemotePush(context.Background(), "shared", PushOptions{}); err == nil {
			t.Fatal("push didn't stop")
		}
		a.e.step = nil
		b.push(t)
		if _, err := a.e.RemotePush(context.Background(), "shared", PushOptions{}); !errors.Is(err, ErrRemoteAhead) {
			t.Fatalf("push behind: %v", err)
		}
		a.pull(t)
		a.push(t)
		b.pull(t)
		sameHistory(t, a, b)
	})
}

// TestRemotePullInterrupted stops a pull at each step: until it is
// finished, every locking command refuses; the next pull finishes it.
func TestRemotePullInterrupted(t *testing.T) {
	for _, step := range []string{"remote-pull-blobs", "remote-pull-journal", "remote-pull-append", "remote-pull-docs", "remote-pull-receipt", "remote-pull-clear"} {
		t.Run(step, func(t *testing.T) {
			a, b, _ := twoMachines(t)
			ctx := context.Background()
			wt, thread, coA := a.start(t)
			a.push(t)
			b.pull(t)
			create(t, b.e, CreateOptions{Repo: b.repo})
			coB := mount(t, b.e, MountOptions{Worktree: wt, Dir: filepath.Join(t.TempDir(), "cob")}).Path
			a.work(t, thread, coA, "g.txt", "g\n")
			if _, _, err := a.e.SetArchived(ctx, thread, true); err != nil {
				t.Fatal(err)
			}
			a.push(t)

			b.e.step = func(name string) error {
				if name == step {
					return errors.New("stop")
				}
				return nil
			}
			if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); err == nil {
				t.Fatal("pull didn't stop")
			}
			b.e.step = nil
			if _, err := os.Stat(b.e.s.PullPendingPath()); err == nil {
				// Gated: a sync, a message, gc and a push refuse.
				if _, err := b.e.Sync(ctx, coB, SyncOptions{}); !errors.Is(err, store.ErrPullPending) {
					t.Errorf("sync during a pending pull: %v", err)
				}
				if _, err := b.e.AppendMessage(ctx, thread, MessageOptions{Role: RoleUser, Author: "x", Text: "hi"}); !errors.Is(err, store.ErrPullPending) {
					t.Errorf("append during a pending pull: %v", err)
				}
				if _, err := b.e.GC(ctx, GCOptions{}); !errors.Is(err, store.ErrPullPending) {
					t.Errorf("gc during a pending pull: %v", err)
				}
				if _, err := b.e.RemotePush(ctx, "shared", PushOptions{}); !errors.Is(err, store.ErrPullPending) && !errors.Is(err, ErrRemoteAhead) {
					t.Errorf("push during a pending pull: %v", err)
				}
				if err := b.e.RemoteRemove(ctx, "shared"); !errors.Is(err, ErrPullPendingHere) {
					t.Errorf("remove during a pending pull: %v", err)
				}
			} else if step != "remote-pull-blobs" {
				t.Fatalf("no journal after stopping at %s", step)
			}
			pr := b.pull(t)
			if step != "remote-pull-blobs" && pr.Recovered != "shared" {
				t.Errorf("pull didn't say it finished the interrupted one: %+v", pr)
			}
			if _, err := os.Stat(b.e.s.PullPendingPath()); err == nil {
				t.Fatal("journal left")
			}
			sameHistory(t, a, b)
			if tb, _ := b.e.Thread(thread); !tb.Archived {
				t.Error("archived didn't come")
			}
			doSync(t, b.e, coB, SyncOptions{})
			if data, err := os.ReadFile(filepath.Join(coB, "g.txt")); err != nil || string(data) != "g\n" {
				t.Errorf("g.txt: %q, %v", data, err)
			}
			if again := b.pull(t); !again.UpToDate {
				t.Errorf("pull again: %+v", again)
			}
		})
	}
}

// TestRemoteRevertTravelsWhole pushes a revert and pulls it on the other
// machine: its events, edits and epoch together.
func TestRemoteRevertTravelsWhole(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt, thread, coA := a.start(t)
	evs, _ := a.e.Events(thread)
	target := evs[len(evs)-1].Seq
	a.work(t, thread, coA, "r.txt", "to be reverted\n")
	a.push(t)
	b.pull(t)
	if _, err := a.e.Revert(ctx, thread, RevertOptions{To: &target}); err != nil {
		t.Fatal(err)
	}
	a.push(t)
	b.pull(t)
	sameHistory(t, a, b)
	tb, _ := b.e.Thread(thread)
	ta, _ := a.e.Thread(thread)
	if tb.Epoch != ta.Epoch || tb.Epoch == 0 {
		t.Fatalf("epoch %d here, %d there", tb.Epoch, ta.Epoch)
	}
	if _, ok := headOf(t, b.e, wt).Manifest["r.txt"]; ok {
		t.Fatal("the reverted file is still in b's head")
	}
}

func TestRemoteFormatAndRemove(t *testing.T) {
	gittest.Setup(t)
	s, err := store.Open(filepath.Join(t.TempDir(), "pairdb"))
	if err != nil {
		t.Fatal(err)
	}
	e := New(s)
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "r")
	if _, err := e.RemoteAdd(ctx, "one", dir); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RemoteAdd(ctx, "one", dir); !errors.Is(err, ErrRemoteExists) {
		t.Fatalf("adding twice: %v", err)
	}
	// Another machine's folder remote is used as it is.
	if _, err := e.RemoteAdd(ctx, "two", dir); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RemoteName(""); !errors.Is(err, ErrNoRemote) {
		t.Fatalf("no name with two remotes: %v", err)
	}
	// A folder with other files isn't a remote.
	other := t.TempDir()
	os.WriteFile(filepath.Join(other, "x"), nil, 0o644)
	if _, err := e.RemoteAdd(ctx, "three", other); !errors.Is(err, remote.ErrNotRemote) {
		t.Fatalf("adding a foreign folder: %v", err)
	}
	// A remote in an unknown format is refused.
	f, _ := remote.OpenFolder(dir)
	os.Remove(filepath.Join(dir, "o", "format.json"))
	f.PutIfAbsent(ctx, "format.json", bytesReader(`{"format":99}`))
	if _, err := e.RemotePull(ctx, "one", PullOptions{}); err == nil {
		t.Fatal("pull from an unknown format")
	}
	if err := e.RemoteRemove(ctx, "two"); err != nil {
		t.Fatal(err)
	}
	all, _ := e.Remotes()
	if len(all) != 1 || all[0].Name != "one" {
		t.Fatalf("remotes: %+v", all)
	}
	if _, err := os.Stat(filepath.Join(dir, "o")); err != nil {
		t.Fatal("remove touched the remote")
	}
}

func TestRemoteRemoteChangedRefused(t *testing.T) {
	a, b, dir := twoMachines(t)
	a.start(t)
	a.push(t)
	b.pull(t)
	// Someone replaces generation 1 on the remote.
	p := filepath.Join(dir, "o", "gen", "000000000001")
	data, _ := os.ReadFile(p)
	var g generation
	json.Unmarshal(data, &g)
	g.Time = g.Time.Add(1)
	data, _ = json.Marshal(g)
	os.Chmod(p, 0o600)
	os.WriteFile(p, data, 0o600)
	os.Remove(filepath.Join(b.e.s.Root(), "remotes", "shared", remoteViewFile))
	if _, err := b.e.RemotePull(context.Background(), "shared", PullOptions{}); !errors.Is(err, ErrRemoteChanged) {
		t.Fatalf("pull from a rewritten remote: %v", err)
	}
}

func TestPortableIdentity(t *testing.T) {
	for id, want := range map[string]bool{
		"https://example.com/a.git":                true,
		"ssh://git@host/a.git":                     true,
		"git@github.com:o/r.git":                   true,
		"github.com:o/r.git":                       true,
		"[::1]:o/r.git":                            true,
		"host:r":                                   true,
		"ext::git upload-pack /private/mirror.git": false,
		"2helper::/private/mirror.git":             false,
		"foo::https://example.com/r":               false,
		"github.com:":                              false,
		"-oProxyCommand=x:o/r":                     false,
		"host name:o/r":                            false,
		"C:/repo":                                  false, // a drive letter on Windows
		"c:repo":                                   false,
		"/home/me/mirror.git":                      false,
		"file:///srv/a.git":                        false,
		"":                                         false,
		"relative/path":                            false,
	} {
		if got := portableIdentity(IdentityRemote, id); got != want {
			t.Errorf("portableIdentity(%q) = %v", id, got)
		}
	}
	if portableIdentity(IdentityPath, "https://example.com/a.git") {
		t.Error("a path identity is portable")
	}
}

func TestMerge3(t *testing.T) {
	j := func(s string) json.RawMessage { return json.RawMessage(s) }
	base := doc{"title": j(`"a"`), "archived": j(`false`)}
	local := doc{"title": j(`"b"`), "archived": j(`false`)}
	rem := doc{"title": j(`"a"`), "archived": j(`true`)}
	merged, conflicts, agreed := merge3(base, local, rem)
	if len(conflicts) != 0 || string(merged["title"]) != `"b"` || string(merged["archived"]) != "true" {
		t.Fatalf("merged %v, conflicts %v", merged, conflicts)
	}
	// The title is local only: its agreed value stays the base's.
	if string(agreed["title"]) != `"a"` || string(agreed["archived"]) != "true" {
		t.Fatalf("agreed %v", agreed)
	}
	_, conflicts, _ = merge3(base, doc{"title": j(`"x"`)}, doc{"title": j(`"y"`)})
	if !slices.Contains(conflicts, "title") {
		t.Fatalf("conflicts %v", conflicts)
	}
	// No base: equal sides agree, different ones conflict.
	if _, c, _ := merge3(nil, doc{"x": j(`1`)}, doc{"x": j(`1`)}); len(c) != 0 {
		t.Fatalf("conflicts %v", c)
	}
}

func bytesReader(s string) *strings.Reader { return strings.NewReader(s) }

// TestRemoteTombstoneKeepsDeletedOwner: a worktree tombstoned here (its
// thread deleted, a fork still coming from it) takes the remote's new
// edits without bringing the deleted thread back.
func TestRemoteTombstoneKeepsDeletedOwner(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt, thread, coA := a.start(t)
	a.push(t)
	b.pull(t)
	if _, err := b.e.ForkThread(ctx, thread, ForkOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.DeleteThread(ctx, thread, true); err != nil {
		t.Fatal(err)
	}
	if w, err := b.e.Worktree(wt); err != nil || !w.Tombstone {
		t.Fatalf("not tombstoned: %+v, %v", w, err)
	}
	a.work(t, thread, coA, "later.txt", "later\n")
	a.push(t)
	b.pull(t)
	if _, err := b.e.Thread(thread); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the deleted thread came back: %v", err)
	}
	if w, _ := b.e.Worktree(wt); w.Owner != "" || !w.Tombstone {
		t.Fatalf("worktree: %+v", w)
	}
}

// TestRemoteReplacedFolderRefused: a folder remote replaced by a fresh one
// isn't taken for the remote this machine pushed to, cache or not.
func TestRemoteReplacedFolderRefused(t *testing.T) {
	a, _, dir := twoMachines(t)
	_, thread, coA := a.start(t)
	a.push(t)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	f, err := remote.CreateFolder(dir)
	if err != nil {
		t.Fatal(err)
	}
	f.PutIfAbsent(context.Background(), "format.json", bytesReader(string(formatObject())))
	a.work(t, thread, coA, "n.txt", "n\n")
	if _, err := a.e.RemotePull(context.Background(), "shared", PullOptions{}); !errors.Is(err, ErrRemoteChanged) {
		t.Fatalf("pull: %v", err)
	}
	if _, err := a.e.RemotePush(context.Background(), "shared", PushOptions{}); !errors.Is(err, ErrRemoteChanged) {
		t.Fatalf("push: %v", err)
	}
}

// TestRemoteAppliedJournalNotReplayed: a journal a crash brought back
// after its pull finished (its receipt saved) is dropped, not applied
// over later changes.
func TestRemoteAppliedJournalNotReplayed(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	_, thread, _ := a.start(t)
	a.push(t)
	if _, _, err := a.e.SetArchived(ctx, thread, true); err != nil {
		t.Fatal(err)
	}
	a.push(t)
	b.pull(t)
	// Keep the journal of the next pull, as if its removal were undone.
	if _, _, err := a.e.SetArchived(ctx, thread, false); err != nil {
		t.Fatal(err)
	}
	a.push(t)
	var journal []byte
	b.e.step = func(name string) error {
		if name == "remote-pull-clear" {
			journal, _ = os.ReadFile(b.e.s.PullPendingPath())
		}
		return nil
	}
	b.pull(t)
	b.e.step = nil
	if journal == nil {
		t.Fatal("no journal seen")
	}
	if _, _, err := b.e.SetArchived(ctx, thread, true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b.e.s.PullPendingPath(), journal, 0o600); err != nil {
		t.Fatal(err)
	}
	pr := b.pull(t)
	if pr.Recovered != "shared" {
		t.Fatalf("pull: %+v", pr)
	}
	if tb, _ := b.e.Thread(thread); !tb.Archived {
		t.Fatal("the old journal was applied over a later change")
	}
}

// TestRemoteAddAfterLeftover: a remote folder left without its
// configuration holds nothing a new remote of that name takes on.
func TestRemoteAddAfterLeftover(t *testing.T) {
	a, _, _ := twoMachines(t)
	a.start(t)
	a.push(t)
	dir, _ := a.e.s.RemoteDir("shared")
	if err := os.Remove(filepath.Join(dir, remoteConfigFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.e.RemoteAdd(context.Background(), "shared", filepath.Join(t.TempDir(), "fresh")); err != nil {
		t.Fatal(err)
	}
	rec, err := a.e.readReceipt("shared")
	if err != nil || rec.Gen != 0 {
		t.Fatalf("receipt %+v, %v", rec, err)
	}
	if res := a.push(t); res.Gen != 1 {
		t.Fatalf("push: %+v", res)
	}
}

func TestFieldEqualIgnoresSpacing(t *testing.T) {
	if !fieldEqual(json.RawMessage(`{"worktree":"wt_a","seq":3}`), json.RawMessage("{\n  \"worktree\": \"wt_a\",\n  \"seq\": 3\n}")) {
		t.Fatal("indented value differs")
	}
	if fieldEqual(json.RawMessage(`["a"]`), json.RawMessage(`["b"]`)) {
		t.Fatal("different values equal")
	}
}

// TestRemoteIntentOnReplacedFolder: an interrupted push's intent is
// never settled on a folder replaced by a fresh remote. With a
// generation acknowledged, the push refuses and writes nothing there;
// with none, a fresh push uploads everything again.
func TestRemoteIntentOnReplacedFolder(t *testing.T) {
	stopAt := func(e *Engine, step string) {
		e.step = func(name string) error {
			if name == step {
				return errors.New("stop")
			}
			return nil
		}
	}
	replace := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		f, err := remote.CreateFolder(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.PutIfAbsent(context.Background(), "format.json", bytesReader(string(formatObject()))); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("acknowledged", func(t *testing.T) {
		a, _, dir := twoMachines(t)
		_, thread, coA := a.start(t)
		a.push(t)
		a.work(t, thread, coA, "x.txt", "x\n")
		stopAt(a.e, "remote-push-intent")
		if _, err := a.e.RemotePush(context.Background(), "shared", PushOptions{}); err == nil {
			t.Fatal("push didn't stop")
		}
		a.e.step = nil
		replace(t, dir)
		if _, err := a.e.RemotePush(context.Background(), "shared", PushOptions{}); !errors.Is(err, ErrRemoteChanged) {
			t.Fatalf("push: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "o", "gen")); err == nil {
			t.Fatal("a generation was written to the replacement")
		}
	})
	t.Run("none", func(t *testing.T) {
		a, b, dir := twoMachines(t)
		a.start(t)
		stopAt(a.e, "remote-push-intent")
		if _, err := a.e.RemotePush(context.Background(), "shared", PushOptions{}); err == nil {
			t.Fatal("push didn't stop")
		}
		a.e.step = nil
		replace(t, dir)
		if res := a.push(t); res.Gen != 1 || res.Blobs == 0 {
			t.Fatalf("push: %+v", res)
		}
		b.pull(t)
		sameHistory(t, a, b)
	})
}

// TestRemotePullOwnerMerged: a worktree detached here from a thread
// deleted here keeps no owner when another machine's edits to it are
// pulled, and the deleted thread stays deleted: the remote document
// still naming it as owner isn't what the pull keeps.
func TestRemotePullOwnerMerged(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt, thread, coA := a.start(t)
	a.push(t)
	b.pull(t)
	if _, _, err := b.e.Detach(ctx, wt, thread); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.DeleteThread(ctx, thread, true); err != nil {
		t.Fatal(err)
	}
	a.work(t, thread, coA, "x.txt", "x\n")
	a.push(t)
	b.pull(t)
	if _, err := b.e.Thread(thread); !errors.Is(err, ErrNotFound) {
		t.Errorf("the thread deleted here came back: %v", err)
	}
	w, err := b.e.Worktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	if w.Owner != "" {
		t.Errorf("owner %q", w.Owner)
	}
	if h, err := b.e.Head(wt); err != nil || h.Manifest["x.txt"].Type == "" {
		t.Errorf("the edit wasn't pulled: %v", err)
	}
}

// TestRemoteIdentityPublishedLater: a machine that pulled a project
// before its identity was published (no identity here, none agreed)
// never pushes it away, and its next pull fills it in.
func TestRemoteIdentityPublishedLater(t *testing.T) {
	a, b, _ := twoMachines(t)
	wt, _, _ := a.start(t)
	a.push(t)
	b.pull(t)
	w, err := a.e.Worktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	pid := w.Project
	p, err := b.e.Project(pid)
	if err != nil || p.Identity != testOrigin {
		t.Fatalf("pulled project: %+v %v", p, err)
	}
	// As if pulled before identities were published.
	p.Identity = ""
	if err := b.e.writeProject(p); err != nil {
		t.Fatal(err)
	}
	rec := b.receipt(t)
	delete(rec.Agreed[projectKey(pid)], "identity")
	if err := b.e.saveReceipt("shared", rec); err != nil {
		t.Fatal(err)
	}
	remoteIdentity := func() string {
		t.Helper()
		return docString(b.view(t).Docs[projectKey(pid)], "identity")
	}
	if _, err := b.e.RemotePush(context.Background(), "shared", PushOptions{}); err != nil && !errors.Is(err, ErrRemoteAhead) {
		t.Fatalf("push: %v", err)
	}
	if got := remoteIdentity(); got != testOrigin {
		t.Fatalf("the push took the identity away: %q", got)
	}
	b.pull(t)
	if p, err := b.e.Project(pid); err != nil || p.Identity != testOrigin {
		t.Fatalf("after the pull: %+v %v", p, err)
	}
	b.push(t)
	if got := remoteIdentity(); got != testOrigin {
		t.Fatalf("after the pull's push: %q", got)
	}
	// Already agreed (an older binary pulled it, and wrote none here): a
	// pull with nothing else to bring still fills it in.
	p.Identity = ""
	if err := b.e.writeProject(p); err != nil {
		t.Fatal(err)
	}
	if docString(b.receipt(t).Agreed[projectKey(pid)], "identity") != testOrigin {
		t.Fatal("the identity isn't agreed")
	}
	b.pull(t)
	if p, err := b.e.Project(pid); err != nil || p.Identity != testOrigin {
		t.Fatalf("after the pull with it agreed: %+v %v", p, err)
	}
}
