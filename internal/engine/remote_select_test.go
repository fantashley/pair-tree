package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/store"
)

func (m *machine) pushSel(t *testing.T, sel PushSelection) *PushResult {
	t.Helper()
	res, err := m.e.RemotePush(context.Background(), "shared", PushOptions{Select: sel})
	if err != nil {
		t.Fatalf("push %+v: %v", sel, err)
	}
	return res
}

// included returns a push's selection as key → why.
func included(res *PushResult) map[string]string {
	out := map[string]string{}
	for _, in := range res.Included {
		out[in.Key] = in.Why
	}
	return out
}

// wantIncluded checks that a selection published exactly keys.
func wantIncluded(t *testing.T, res *PushResult, keys ...string) map[string]string {
	t.Helper()
	got := included(res)
	if !slices.Equal(slices.Sorted(mapsKeys(got)), slices.Sorted(slices.Values(keys))) {
		t.Fatalf("included %v, want %v", got, keys)
	}
	return got
}

// otherProject makes a second project (another origin) and returns a
// worktree recorded from it.
func otherProject(t *testing.T, m *machine) *Created {
	t.Helper()
	r := gittest.Init(t)
	r.Write("other.txt", "other\n", 0o644)
	r.Commit("other")
	r.Git("remote", "add", "origin", "https://example.com/team/other.git")
	return create(t, m.e, CreateOptions{Repo: r.Dir})
}

func threadOn(t *testing.T, m *machine, prompt, wt string) string {
	t.Helper()
	tc, err := m.e.CreateThread(context.Background(), ThreadOptions{Prompt: prompt, Author: "ashley", Worktree: wt})
	if err != nil {
		t.Fatal(err)
	}
	return tc.Thread.ID
}

// TestRemotePushThread pushes one thread: its worktree and project come
// along, another thread stays here until --all.
func TestRemotePushThread(t *testing.T) {
	a, b, _ := twoMachines(t)
	wt1, t1, co1 := a.start(t)
	a.work(t, t1, co1, "one.txt", "one\n")
	wt2, t2, co2 := a.start(t)
	a.work(t, t2, co2, "two.txt", "two\n")
	w1, _ := a.e.Worktree(wt1)
	proj := w1.Project

	res := a.pushSel(t, PushSelection{Threads: []string{t1}})
	got := wantIncluded(t, res, threadKey(t1), worktreeKey(wt1), projectKey(proj))
	if got[threadKey(t1)] != "selected" || got[worktreeKey(wt1)] != "selected" || !strings.Contains(got[projectKey(proj)], "the project of") {
		t.Fatalf("why: %v", got)
	}
	wantStates(t, a, map[string]string{
		threadKey(t1): RemoteInSync, worktreeKey(wt1): RemoteInSync, projectKey(proj): RemoteInSync,
		threadKey(t2): RemoteLocalOnly, worktreeKey(wt2): RemoteLocalOnly,
	})
	b.pull(t)
	if _, err := b.e.Thread(t2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("b has the private thread: %v", err)
	}
	if _, ok := headOf(t, b.e, wt1).Manifest["one.txt"]; !ok {
		t.Fatal("b lacks the pushed worktree's edit")
	}
	wantStates(t, b, map[string]string{threadKey(t1): RemoteInSync, worktreeKey(wt1): RemoteInSync})

	// Selecting again publishes nothing new; --all publishes the rest.
	if res := a.pushSel(t, PushSelection{Threads: []string{t1}}); !res.UpToDate {
		t.Fatalf("again: %+v", res)
	}
	if res := a.pushSel(t, PushSelection{All: true}); res.UpToDate || res.Included != nil {
		t.Fatalf("--all: %+v", res)
	}
	b.pull(t)
	sameHistory(t, a, b)
}

// TestRemotePushProject pushes a project: its worktrees, the threads
// that own or owned them, its aliases; not another project's.
func TestRemotePushProject(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt, t1, co := a.start(t)
	a.work(t, t1, co, "a.txt", "a\n")
	w, _ := a.e.Worktree(wt)
	// The worktree passes to a new conversation.
	if _, _, err := a.e.Detach(ctx, wt, t1); err != nil {
		t.Fatal(err)
	}
	t2 := threadOn(t, a, "carry on", wt)
	a.work(t, t2, co, "b.txt", "b\n")
	// A private thread with nothing in the project, and another
	// project's.
	private := threadOn(t, a, "notes", "")
	q := otherProject(t, a)
	tq := threadOn(t, a, "other work", q.Worktree.ID)

	res := a.pushSel(t, PushSelection{Projects: []string{w.Project}})
	got := wantIncluded(t, res, projectKey(w.Project), worktreeKey(wt), threadKey(t1), threadKey(t2))
	for k, why := range got {
		if why != "selected" {
			t.Errorf("%s: %s", k, why)
		}
	}
	b.pull(t)
	for _, id := range []string{private, tq} {
		if _, err := b.e.Thread(id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("b has %s: %v", id, err)
		}
	}
	if _, err := b.e.Worktree(q.Worktree.ID); err == nil {
		t.Fatal("b has the other project's worktree")
	}
	if tb, err := b.e.Thread(t1); err != nil || tb == nil {
		t.Fatalf("b lacks the earlier conversation: %v", err)
	}
	wantStates(t, a, map[string]string{threadKey(private): RemoteLocalOnly, threadKey(tq): RemoteLocalOnly, projectKey(q.Project.ID): RemoteLocalOnly})
}

// TestRemotePushCrossProject: a thread owning worktrees of two projects
// takes the other project's worktree only when the selection names it.
func TestRemotePushCrossProject(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt, th, _ := a.start(t)
	q := otherProject(t, a)
	if _, _, err := a.e.Attach(ctx, q.Worktree.ID, th); err != nil {
		t.Fatal(err)
	}
	_, err := a.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Worktrees: []string{wt}}})
	var ref *RemoteRefusal
	if !errors.As(err, &ref) || len(ref.Crossing) != 1 {
		t.Fatalf("push across projects: %v", err)
	}
	for _, want := range []string{worktreeKey(q.Worktree.ID), q.Project.ID, threadKey(th), worktreeKey(wt)} {
		if !strings.Contains(ref.Crossing[0], want) {
			t.Errorf("crossing %q doesn't name %q", ref.Crossing[0], want)
		}
	}
	if st, _ := a.e.RemoteStatus(ctx, "shared"); st.Gen != 0 {
		t.Fatal("the refused push published something")
	}
	// Naming the other project lets it through.
	res := a.pushSel(t, PushSelection{Worktrees: []string{wt}, Projects: []string{q.Project.ID}})
	if _, ok := included(res)[worktreeKey(q.Worktree.ID)]; !ok {
		t.Fatalf("included %v", res.Included)
	}
	b.pull(t)
	sameHistory(t, a, b)
}

// TestRemotePushReferences: a fork brings its origin, a merge its
// source, each with its owner; the remote's prefix covers what it holds.
func TestRemotePushReferences(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt1, t1, co1 := a.start(t)
	a.work(t, t1, co1, "base.txt", "base\n")
	fk, err := a.e.ForkThread(ctx, t1, ForkOptions{Author: "ashley"})
	if err != nil {
		t.Fatal(err)
	}
	t2, wt2 := fk.Thread.ID, fk.Worktrees[0].Worktree
	res := a.pushSel(t, PushSelection{Threads: []string{t2}})
	got := wantIncluded(t, res, threadKey(t2), worktreeKey(wt2), worktreeKey(wt1), threadKey(t1), projectKey(mustProject(t, a, wt1)))
	if !strings.Contains(got[worktreeKey(wt1)], "the fork origin of") || got[threadKey(t1)] == "" {
		t.Fatalf("why: %v", got)
	}
	b.pull(t)

	// A merge from a new worktree brings it; t1, on the remote with
	// nothing new, doesn't come again.
	wt3, t3, co3 := a.start(t)
	a.work(t, t3, co3, "merged.txt", "merged\n")
	if _, err := a.e.MergeWorktrees(ctx, wt3, wt2, MergeOptions{Author: "ashley"}); err != nil {
		t.Fatal(err)
	}
	res = a.pushSel(t, PushSelection{Worktrees: []string{wt2}})
	got = included(res)
	if !strings.Contains(got[worktreeKey(wt3)], "a source in") || got[threadKey(t3)] == "" {
		t.Fatalf("merge: %v", got)
	}
	if _, ok := got[threadKey(t1)]; ok {
		t.Fatalf("t1 came again: %v", got)
	}
	b.pull(t)
	if _, ok := headOf(t, b.e, wt2).Manifest["merged.txt"]; !ok {
		t.Fatal("b lacks the merge")
	}
}

func mustProject(t *testing.T, m *machine, wt string) string {
	t.Helper()
	w, err := m.e.Worktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	return w.Project
}

// TestRemotePushOwnershipTies: A → B → A leaves the owner as it was, and
// still brings B, whose events changed it.
func TestRemotePushOwnershipTies(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt, ta, _ := a.start(t)
	tb := threadOn(t, a, "b", "")
	a.push(t)
	b.pull(t)
	for _, step := range []struct {
		attach bool
		thread string
	}{{false, ta}, {true, tb}, {false, tb}, {true, ta}} {
		var err error
		if step.attach {
			_, _, err = a.e.Attach(ctx, wt, step.thread)
		} else {
			_, _, err = a.e.Detach(ctx, wt, step.thread)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	res := a.pushSel(t, PushSelection{Worktrees: []string{wt}})
	got := included(res)
	if !strings.Contains(got[threadKey(tb)], "an ownership change of") || got[threadKey(ta)] == "" {
		t.Fatalf("included %v", got)
	}
	b.pull(t)
	sameHistory(t, a, b)
}

// TestRemotePushRevertTies: a worktree's revert edits bring the revert
// event and epoch.
func TestRemotePushRevertTies(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt, th, co := a.start(t)
	evs, _ := a.e.Events(th)
	target := evs[len(evs)-1].Seq
	a.work(t, th, co, "r.txt", "to be reverted\n")
	a.push(t)
	b.pull(t)
	if _, err := a.e.Revert(ctx, th, RevertOptions{To: &target}); err != nil {
		t.Fatal(err)
	}
	res := a.pushSel(t, PushSelection{Worktrees: []string{wt}})
	if why := included(res)[threadKey(th)]; !strings.Contains(why, "a revert in") {
		t.Fatalf("included %v", res.Included)
	}
	b.pull(t)
	tb, _ := b.e.Thread(th)
	ta, _ := a.e.Thread(th)
	if tb.Epoch != ta.Epoch || tb.Epoch == 0 {
		t.Fatalf("epoch %d here, %d there", ta.Epoch, tb.Epoch)
	}
}

// TestRemotePushSelectionScoped: an unfinished operation outside the
// selection doesn't stop it; inside, it refuses.
func TestRemotePushSelectionScoped(t *testing.T) {
	a, _, _ := twoMachines(t)
	ctx := context.Background()
	_, t1, _ := a.start(t)
	_, t2, _ := a.start(t)
	p, err := a.e.threadPath(t2, RevertFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	a.pushSel(t, PushSelection{Threads: []string{t1}})
	_, err = a.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Threads: []string{t2}}})
	var ref *RemoteRefusal
	if !errors.As(err, &ref) || len(ref.Busy) == 0 {
		t.Fatalf("push of the busy thread: %v", err)
	}
	if _, err := a.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Threads: []string{"thread_nosuchthread"}}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown thread: %v", err)
	}
}

// TestRemotePushCoveredByRemote: a credit the remote holds brings
// nothing; a thread with newer events stays ahead.
func TestRemotePushCoveredByRemote(t *testing.T) {
	a, _, _ := twoMachines(t)
	ctx := context.Background()
	_, t1, _ := a.start(t)
	wt2, t2, co2 := a.start(t)
	a.push(t)
	if _, err := a.e.AppendMessage(ctx, t1, MessageOptions{Role: RoleUser, Author: "ashley", Text: "later"}); err != nil {
		t.Fatal(err)
	}
	write(t, co2, "c.txt", "c\n", 0o644)
	doSync(t, a.e, co2, SyncOptions{Agent: "claude-code"})
	res := a.pushSel(t, PushSelection{Worktrees: []string{wt2}})
	wantIncluded(t, res, worktreeKey(wt2))
	wantStates(t, a, map[string]string{threadKey(t1): RemoteAhead, threadKey(t2): RemoteInSync, worktreeKey(wt2): RemoteInSync})
}

// TestRemotePushSelectionInterrupted stops a selection's push at each
// step; a push of another selection finishes what was saved, and the
// first selection is published by running it again.
func TestRemotePushSelectionInterrupted(t *testing.T) {
	for _, step := range []string{"remote-push-blobs", "remote-push-objects", "remote-push-intent", "remote-push-gen", "remote-push-receipt"} {
		t.Run(step, func(t *testing.T) {
			a, b, _ := twoMachines(t)
			ctx := context.Background()
			wt1, t1, co1 := a.start(t)
			a.work(t, t1, co1, "one.txt", "one\n")
			_, t2, _ := a.start(t)
			a.e.step = func(name string) error {
				if name == step {
					return errors.New("stop")
				}
				return nil
			}
			if _, err := a.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Threads: []string{t1}}}); err == nil {
				t.Fatal("push didn't stop")
			}
			a.e.step = nil
			a.pushSel(t, PushSelection{Threads: []string{t2}})
			res := a.pushSel(t, PushSelection{Threads: []string{t1}})
			saved := step != "remote-push-blobs" && step != "remote-push-objects"
			if saved != res.UpToDate {
				t.Fatalf("after %s, pushing t1 again: %+v", step, res)
			}
			b.pull(t)
			sameHistory(t, a, b)
			if _, ok := headOf(t, b.e, wt1).Manifest["one.txt"]; !ok {
				t.Fatal("b lacks t1's worktree")
			}
		})
	}
}

// TestRemotePushSelectionGCS pushes a selection to a GCS remote.
func TestRemotePushSelectionGCS(t *testing.T) {
	a, b, _ := twoMachinesGCS(t)
	wt1, t1, co1 := a.start(t)
	a.work(t, t1, co1, "one.txt", "one\n")
	_, t2, _ := a.start(t)
	a.pushSel(t, PushSelection{Projects: []string{mustProject(t, a, wt1)}, Threads: []string{t1}})
	b.pull(t)
	if _, err := b.e.Thread(t1); err != nil {
		t.Fatal(err)
	}
	// t2 owns a worktree of the project: the project selection took it.
	if _, err := b.e.Thread(t2); err != nil {
		t.Fatal(err)
	}
	sameHistory(t, a, b)
}

// TestSplitMapsHandover: a handover event moving into a fork names the
// other thread's fork.
func TestSplitMapsHandover(t *testing.T) {
	sp := &split{th: map[string]string{"thread_a": "thread_af"}, wt: map[string]splitWT{}, members: map[string]bool{}, follow: map[string]bool{}}
	head := int64(3)
	ev := sp.mapEvent(Event{Kind: EventDetach, Worktree: "wt_x", Head: &head, To: "thread_a", From: "thread_b"}, false)
	if ev.To != "thread_af" || ev.From != "thread_b" {
		data, _ := json.Marshal(ev)
		t.Fatalf("mapped %s", data)
	}
}

// TestRemotePushHeadlessHandover: a copied handover event without a
// head (thread fork's copy) brings neither its worktree nor its other
// thread.
func TestRemotePushHeadlessHandover(t *testing.T) {
	a, _, _ := twoMachines(t)
	ctx := context.Background()
	wt, _, _ := a.start(t)
	other := threadOn(t, a, "other", "")
	a.push(t)
	if _, err := a.e.AppendMessage(ctx, other, MessageOptions{Role: RoleUser, Author: "ashley", Text: "private"}); err != nil {
		t.Fatal(err)
	}
	f := threadOn(t, a, "fork-like", "")
	held, err := a.e.s.Lock(ctx, store.ThreadLock(f))
	if err != nil {
		t.Fatal(err)
	}
	ev := Event{Kind: EventDetach, Worktree: wt, To: other}
	err = a.e.AppendEventHeld(held, f, &ev)
	held.Release()
	if err != nil {
		t.Fatal(err)
	}
	res := a.pushSel(t, PushSelection{Threads: []string{f}})
	wantIncluded(t, res, threadKey(f))
	wantStates(t, a, map[string]string{threadKey(other): RemoteAhead})
}
