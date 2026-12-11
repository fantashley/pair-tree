package engine

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// leftKeys returns the keys of a push's left-out list.
func leftKeys(res *PushResult) []string {
	var out []string
	for _, l := range res.LeftOut {
		out = append(out, l.Key)
	}
	return out
}

func wantLeft(t *testing.T, res *PushResult, keys ...string) {
	t.Helper()
	got := leftKeys(res)
	slices.Sort(keys)
	if !slices.Equal(got, keys) {
		t.Fatalf("left out %v, want %v (%+v)", got, keys, res.LeftOut)
	}
	for _, l := range res.LeftOut {
		if !strings.HasSuffix(l.Why, "deleted on the remote") {
			t.Errorf("%s: chain %q doesn't reach a deleted object", l.Key, l.Why)
		}
	}
}

func leftOutOf(t *testing.T, m *machine, k string) string {
	t.Helper()
	st, err := m.e.RemoteStatus(context.Background(), "shared")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range st.Objects {
		if o.Key == k {
			return o.LeftOut
		}
	}
	t.Fatalf("%s isn't in the status", k)
	return ""
}

// TestRemotePushLeavesOutFork: a fork of a deleted thread can never be
// published; whole and project pushes leave it (and its worktree) out,
// listed, and publish the rest; naming it refuses.
func TestRemotePushLeavesOutFork(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	ctx := context.Background()
	a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
	f, err := a.e.ForkThread(ctx, d.t1, ForkOptions{Author: "ashley"})
	if err != nil {
		t.Fatal(err)
	}
	fk, fw := threadKey(f.Thread.ID), worktreeKey(f.Worktrees[0].Worktree)
	sh, err := a.e.ForkThread(ctx, d.t1, ForkOptions{Share: true})
	if err != nil {
		t.Fatal(err)
	}
	shk := threadKey(sh.Thread.ID)
	a.work(t, d.t2, d.co2, "more.txt", "more\n")

	// A dry run lists them too.
	dry, err := a.e.RemotePush(ctx, "shared", PushOptions{DryRun: true})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	wantLeft(t, dry, fk, fw, shk)
	pr := a.push(t)
	wantLeft(t, pr, fk, fw, shk)
	if pr.Logs[threadKey(d.t2)] == 0 || pr.Logs[fk] > 0 || pr.Logs[fw] > 0 || pr.Logs[shk] > 0 {
		t.Fatalf("published %v", pr.Logs)
	}
	if !slices.Contains(pr.DeletedRemote, threadKey(d.t1)) || slices.Contains(pr.DeletedRemote, fk) {
		t.Fatalf("deleted on the remote: %v", pr.DeletedRemote)
	}
	if why := leftOutOf(t, a, fk); !strings.Contains(why, threadKey(d.t1)) {
		t.Fatalf("status of the fork: %q", why)
	}
	if s := statusOf(t, a, fk); s != RemoteLocalOnly {
		t.Fatalf("the fork's state: %s", s)
	}
	// Nothing else to publish: still listed.
	pr = a.push(t)
	if !pr.UpToDate {
		t.Fatalf("second push: %+v", pr)
	}
	wantLeft(t, pr, fk, fw, shk)

	// A project selection (what an automatic push runs) leaves them out
	// too.
	a.work(t, d.t2, d.co2, "again.txt", "again\n")
	proj := a.project(t, d.wt2)
	pr, err = a.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Projects: []string{proj}}})
	if err != nil {
		t.Fatalf("project push: %v", err)
	}
	wantLeft(t, pr, fk, fw)
	if pr.Logs[threadKey(d.t2)] == 0 {
		t.Fatalf("published %v", pr.Logs)
	}

	// Naming one refuses, alone or with others.
	for _, sel := range []PushSelection{{Threads: []string{f.Thread.ID}}, {Worktrees: []string{d.wt2, f.Worktrees[0].Worktree}}, {Threads: []string{sh.Thread.ID}}} {
		_, err := a.e.RemotePush(ctx, "shared", PushOptions{Select: sel})
		ref := refusal(t, err)
		if len(ref.DeletedRemote) == 0 || !strings.Contains(ref.DeletedRemote[0], "selected; it needs") {
			t.Fatalf("push %+v: %v", sel, err)
		}
	}
	checkRemote(t, a, false)
	b.pull(t)
	if _, err := b.e.Thread(f.Thread.ID); err == nil {
		t.Fatal("the fork reached the other machine")
	}
}

func (m *machine) project(t *testing.T, wt string) string {
	t.Helper()
	w, err := m.e.Worktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	return w.Project
}

// TestRemotePushLeftOutCascade: a merge from a deleted worktree leaves
// out the worktree merged into and its thread; a fork of that thread at
// an event the remote holds is covered there and goes; a credit to the
// left-out thread in a third worktree stays an ID, withheld, when the
// remote holds a shorter prefix of the same history.
func TestRemotePushLeftOutCascade(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	ctx := context.Background()
	wt3, t3, co3 := a.start(t)
	a.work(t, t3, co3, "three.txt", "three\n")
	a.push(t)
	before := lastEvent(t, a.e, d.t2) // the remote holds t2 to here
	a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})

	if _, err := a.e.MergeWorktrees(ctx, d.wt1, d.wt2, MergeOptions{Author: "ashley"}); err != nil {
		t.Fatal(err)
	}
	a.work(t, d.t2, d.co2, "after.txt", "after the merge\n")
	g, err := a.e.ForkThread(ctx, d.t2, ForkOptions{At: &before, Author: "ashley"})
	if err != nil {
		t.Fatal(err)
	}
	// A guest edit in wt3 credited to t2 at an event the remote lacks.
	guestEditAt(t, a.e, wt3, d.t2, lastEvent(t, a.e, d.t2), "guest.txt", "a guest's\n")
	a.work(t, t3, co3, "four.txt", "four\n")

	pr := a.push(t)
	wantLeft(t, pr, threadKey(d.t2), worktreeKey(d.wt2))
	for _, k := range []string{threadKey(g.Thread.ID), worktreeKey(g.Worktrees[0].Worktree), worktreeKey(wt3), threadKey(t3)} {
		if pr.Logs[k] == 0 && !slices.Contains(pr.Docs, k) {
			t.Errorf("%s wasn't published: %v %v", k, pr.Logs, pr.Docs)
		}
	}
	if !slices.ContainsFunc(pr.Withheld, func(w PushInclusion) bool { return w.Key == threadKey(d.t2) }) {
		t.Fatalf("withheld: %+v", pr.Withheld)
	}
	if why := leftOutOf(t, a, worktreeKey(d.wt2)); !strings.Contains(why, worktreeKey(d.wt1)) {
		t.Fatalf("status of wt2: %q", why)
	}
	checkRemote(t, a, false)
	// The other machine takes what was published.
	b.pull(t)
	if _, err := b.e.Thread(g.Thread.ID); err != nil {
		t.Fatalf("the covered fork didn't arrive: %v", err)
	}
}

// TestRemotePushLeftOutDiverged: a left-out thread the remote holds with
// another history: it is left out without a divergence refusal, and a
// credit to it can't stay an ID, so the worktree holding the credit (and
// its thread) are left out too.
func TestRemotePushLeftOutDiverged(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	ctx := context.Background()
	wt3, t3, co3 := a.start(t)
	a.work(t, t3, co3, "three.txt", "three\n")
	wt4, t4, co4 := a.start(t)
	a.work(t, t4, co4, "four.txt", "four\n")
	a.push(t)
	b.pull(t)
	a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
	// The other machine adds to t2.
	b.pull(t)
	if _, err := b.e.AppendMessage(ctx, d.t2, MessageOptions{Role: RoleUser, Author: "ashley", Text: "from b"}); err != nil {
		t.Fatal(err)
	}
	b.push(t)
	// This one merges the deleted worktree into wt2, diverging t2.
	if _, err := a.e.MergeWorktrees(ctx, d.wt1, d.wt2, MergeOptions{Author: "ashley"}); err != nil {
		t.Fatal(err)
	}
	a.work(t, d.t2, d.co2, "after.txt", "after\n")
	guestEdit(t, a.e, wt3, d.t2, "guest.txt", "a guest's\n")
	a.work(t, t3, co3, "more.txt", "more\n")
	a.work(t, t4, co4, "more.txt", "more\n")

	pr := a.push(t)
	wantLeft(t, pr, threadKey(d.t2), worktreeKey(d.wt2), threadKey(t3), worktreeKey(wt3))
	if pr.Logs[threadKey(t4)] == 0 || pr.Logs[worktreeKey(wt4)] == 0 {
		t.Fatalf("published %v", pr.Logs)
	}
	if slices.ContainsFunc(pr.Withheld, func(w PushInclusion) bool { return w.Key == threadKey(d.t2) }) {
		t.Fatalf("withheld a diverged thread: %+v", pr.Withheld)
	}
}

// TestRemotePushLeftOutRestricted: on a restricted remote, the list's
// implicit thread roots that need deleted history are left out.
func TestRemotePushLeftOutRestricted(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	ctx := context.Background()
	a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
	sh, err := a.e.ForkThread(ctx, d.t1, ForkOptions{Share: true})
	if err != nil {
		t.Fatal(err)
	}
	proj := a.project(t, d.wt2)
	if _, err := a.e.RemoteAdd(ctx, "only", dir, proj); err != nil {
		t.Fatal(err)
	}
	if _, err := a.e.RemotePull(ctx, "only", PullOptions{}); err != nil {
		t.Fatalf("restricted pull: %v", err)
	}
	a.work(t, d.t2, d.co2, "more.txt", "more\n")
	pr, err := a.e.RemotePush(ctx, "only", PushOptions{})
	if err != nil {
		t.Fatalf("restricted push: %v", err)
	}
	if !slices.Contains(leftKeys(pr), threadKey(sh.Thread.ID)) || pr.Logs[threadKey(d.t2)] == 0 {
		t.Fatalf("left out %v, published %v", pr.LeftOut, pr.Logs)
	}
}

// TestRemotePushLeftOutAliases: a commit-alias span naming a left-out
// worktree stays an ID (withheld) while the remote holds a prefix of its
// history; once the remote holds it diverged, the project's alias-log
// append is left out, and its document and the rest still go.
func TestRemotePushLeftOutAliases(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	ctx := context.Background()
	proj := a.project(t, d.wt2)
	a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
	if _, err := a.e.MergeWorktrees(ctx, d.wt1, d.wt2, MergeOptions{Author: "ashley"}); err != nil {
		t.Fatal(err)
	}
	span := func(to string) CommitAlias {
		h, err := a.e.Head(d.wt2)
		if err != nil {
			t.Fatal(err)
		}
		al := alias(to, "ashley")
		al.Paths = map[string][]AliasSpan{"one.txt": {{Line: 1, N: 1, Commit: to, Path: "one.txt", SrcLine: 1, Worktree: d.wt2, Seq: h.Seq}}}
		return al
	}
	addAlias(t, a, proj, span(strings.Repeat("a", 40)))
	pr := a.push(t)
	if pr.Logs[aliasesKey(proj)] == 0 || !slices.ContainsFunc(pr.Withheld, func(w PushInclusion) bool { return w.Key == worktreeKey(d.wt2) }) {
		t.Fatalf("published %v, withheld %+v", pr.Logs, pr.Withheld)
	}
	wantLeft(t, pr, worktreeKey(d.wt2)) // a merge adds no event to t2

	// The other machine adds to wt2: the remote holds it diverged.
	b.pull(t)
	guestEdit(t, b.e, d.wt2, d.t2, "b.txt", "b's\n")
	b.push(t)
	// (A pull here would refuse wt2 as diverged; a push needn't pull
	// what it leaves out.)
	addAlias(t, a, proj, span(strings.Repeat("b", 40)))
	wt3, t3, co3 := a.start(t)
	a.work(t, t3, co3, "three.txt", "three\n")
	pr = a.push(t)
	if pr.Logs[aliasesKey(proj)] > 0 || pr.Logs[worktreeKey(wt3)] == 0 {
		t.Fatalf("published %v", pr.Logs)
	}
	if !slices.Contains(leftKeys(pr), aliasesKey(proj)) {
		t.Fatalf("left out %+v", pr.LeftOut)
	}
	if why := leftOutOf(t, a, projectKey(proj)); why == "" {
		t.Fatal("the project's status doesn't say its alias log is left out")
	}

	// The other machine appends an alias too: the remote's alias log
	// goes past what this one has, but its own append is left out, so
	// the log isn't behind for a push; the rest still publishes.
	b.pull(t)
	addAlias(t, b, proj, alias(strings.Repeat("c", 40), "bea"))
	b.push(t)
	a.work(t, t3, co3, "four.txt", "four\n")
	pr = a.push(t)
	if pr.Logs[threadKey(t3)] == 0 || pr.Logs[aliasesKey(proj)] > 0 {
		t.Fatalf("published %v", pr.Logs)
	}
}

// TestRemotePushLeftOutOwnership: another machine's ownership change of
// a surviving worktree in a thread this one leaves out doesn't make that
// thread behind for a project push.
func TestRemotePushLeftOutOwnership(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	ctx := context.Background()
	c := create(t, a.e, CreateOptions{Repo: a.repo}) // owned by no thread
	wt3 := c.Worktree.ID
	a.push(t)
	b.pull(t)
	a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})

	// t2 takes a fork of the deleted thread's worktree: it is left out.
	f, err := a.e.ForkThread(ctx, d.t1, ForkOptions{Author: "ashley"})
	if err != nil {
		t.Fatal(err)
	}
	fw := f.Worktrees[0].Worktree
	if _, _, err := a.e.Detach(ctx, fw, f.Thread.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.e.Attach(ctx, fw, d.t2); err != nil {
		t.Fatal(err)
	}

	// The other machine attaches wt3 to t2 and detaches it again.
	b.pull(t)
	if _, _, err := b.e.Attach(ctx, wt3, d.t2); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.e.Detach(ctx, wt3, d.t2); err != nil {
		t.Fatal(err)
	}
	b.push(t)

	proj := a.project(t, d.wt2)
	pr, err := a.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Projects: []string{proj}}})
	if err != nil {
		t.Fatalf("project push: %v", err)
	}
	if !slices.Contains(leftKeys(pr), threadKey(d.t2)) {
		t.Fatalf("left out %+v", pr.LeftOut)
	}
}

// TestAutoPushLeavesOut: an automatic push succeeds past a fork of a
// deleted thread, and its outcome lists what it left out.
func TestAutoPushLeavesOut(t *testing.T) {
	a, _, _, _ := autoScene(t)
	ctx := context.Background()
	c := create(t, a.e, CreateOptions{Repo: a.dir})
	tc, err := a.e.CreateThread(ctx, ThreadOptions{Prompt: "a side thread", Author: "ashley", Worktree: c.Worktree.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.e.RemotePush(ctx, "shared", PushOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.e.RemoteDelete(ctx, "shared", RemoteDeleteOptions{Threads: []string{tc.Thread.ID}}); err != nil {
		t.Fatal(err)
	}
	f, err := a.e.ForkThread(ctx, tc.Thread.ID, ForkOptions{Author: "ashley"})
	if err != nil {
		t.Fatal(err)
	}
	a.configure(AutoOptions{Push: true})
	a.change("one.txt", "one\n")
	git(t, a.dir, "push", "-q", "origin", "main")
	a.sync()
	st := a.state()
	if st.LastPush == nil || st.LastPush.Outcome != AutoOK || !slices.Contains(st.LastPush.LeftOut, threadKey(f.Thread.ID)) {
		t.Fatalf("last push: %+v", st.LastPush)
	}
	if st.Push != nil {
		t.Fatalf("the push is still requested: %+v", st.Push)
	}
}
