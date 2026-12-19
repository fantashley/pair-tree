package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/store"
)

func (m *machine) pullSel(t *testing.T, sel PushSelection) *PullResult {
	t.Helper()
	res, err := m.e.RemotePull(context.Background(), "shared", PullOptions{Select: sel})
	if err != nil {
		t.Fatalf("pull %+v: %v", sel, err)
	}
	return res
}

func pulledKeys(res *PullResult) []string {
	var out []string
	for _, in := range res.Included {
		out = append(out, in.Key)
	}
	slices.Sort(out)
	return out
}

func (m *machine) receipt(t *testing.T) *receipt {
	t.Helper()
	rec, err := m.e.readReceipt("shared")
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

// twoProjects records, on a, a project P (worktree wp owned by tp, which
// it passed to from an earlier thread t0) and a project Q (worktree wq
// owned by tq), and pushes everything.
type twoProjectScene struct {
	a, b       *machine
	p, q       string
	wp, wq     string
	t0, tp, tq string
	coP        string
	remoteDir  string
}

func newTwoProjects(t *testing.T) *twoProjectScene {
	t.Helper()
	a, b, dir := twoMachines(t)
	return setupTwoProjects(t, a, b, dir)
}

func setupTwoProjects(t *testing.T, a, b *machine, dir string) *twoProjectScene {
	t.Helper()
	ctx := context.Background()
	s := &twoProjectScene{a: a, b: b, remoteDir: dir}
	s.wp, s.t0, s.coP = a.start(t)
	a.work(t, s.t0, s.coP, "a.txt", "a\n")
	if _, _, err := a.e.Detach(ctx, s.wp, s.t0); err != nil {
		t.Fatal(err)
	}
	s.tp = threadOn(t, a, "carry on", s.wp)
	a.work(t, s.tp, s.coP, "b.txt", "b\n")
	s.p = mustProject(t, a, s.wp)
	q := otherProject(t, a)
	s.wq, s.q = q.Worktree.ID, q.Worktree.Project
	s.tq = threadOn(t, a, "other work", s.wq)
	a.push(t)
	return s
}

// TestRemotePullProject pulls one project of a remote shared by two: its
// worktree, the threads that own and owned it; the other project's stay
// on the remote, and status and the receipt say so, until a whole pull.
func TestRemotePullProject(t *testing.T) {
	s := newTwoProjects(t)
	a, b := s.a, s.b
	res := b.pullSel(t, PushSelection{Projects: []string{s.p}})
	want := []string{projectKey(s.p), threadKey(s.t0), threadKey(s.tp), worktreeKey(s.wp)}
	slices.Sort(want)
	if got := pulledKeys(res); !slices.Equal(got, want) {
		t.Fatalf("included %v, want %v", got, want)
	}
	if b.e.has(s.wq) {
		t.Fatal("b has the other project's worktree")
	}
	if _, err := b.e.Thread(s.tq); !errors.Is(err, ErrNotFound) {
		t.Fatalf("b has the other project's thread: %v", err)
	}
	if _, ok := headOf(t, b.e, s.wp).Manifest["b.txt"]; !ok {
		t.Fatal("b lacks the project's edits")
	}
	rec := b.receipt(t)
	if read, _ := rec.readTo(); rec.Gen != 0 || read != 1 {
		t.Fatalf("receipt after a selected pull: gen %d, read %d", rec.Gen, read)
	}
	wantStates(t, b, map[string]string{
		worktreeKey(s.wp): RemoteInSync, threadKey(s.tp): RemoteInSync, threadKey(s.t0): RemoteInSync,
		worktreeKey(s.wq): RemoteBehind, threadKey(s.tq): RemoteBehind,
	})
	if again := b.pullSel(t, PushSelection{Projects: []string{s.p}}); !again.UpToDate {
		t.Fatalf("selected pull again: %+v", again)
	}

	// b works in P: a selected push goes out; everything doesn't (Q is
	// behind here).
	ctx := context.Background()
	create(t, b.e, CreateOptions{Repo: b.repo})
	coB := mount(t, b.e, MountOptions{Worktree: s.wp, Dir: filepath.Join(t.TempDir(), "cob")}).Path
	b.work(t, s.tp, coB, "c.txt", "c\n")
	_, err := b.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{All: true}})
	var behind *RemoteBehindError
	if !errors.As(err, &behind) || !slices.Contains(behind.Keys, worktreeKey(s.wq)) || !errors.Is(err, ErrRemoteAhead) {
		t.Fatalf("push --all with Q unpulled: %v", err)
	}
	b.pushSel(t, PushSelection{Projects: []string{s.p}})
	if rec := b.receipt(t); rec.Gen != 0 {
		t.Fatalf("a push moved gen past what b pulled: %d", rec.Gen)
	}

	// a, which pulled nothing since, is behind in P: a push of P
	// refuses naming it; one of Q goes out.
	if _, err := a.e.AppendMessage(ctx, s.tq, MessageOptions{Role: RoleAgent, Author: "claude-code", Text: "more in Q"}); err != nil {
		t.Fatal(err)
	}
	_, err = a.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Projects: []string{s.p}}})
	if !errors.As(err, &behind) || !slices.Contains(behind.Keys, worktreeKey(s.wp)) {
		t.Fatalf("a's push of P behind the remote: %v", err)
	}
	a.pushSel(t, PushSelection{Projects: []string{s.q}})
	a.pull(t)

	// A whole pull brings in the rest, and moves gen to the remote's.
	pr := b.pull(t)
	if pr.UpToDate || !b.e.has(s.wq) {
		t.Fatalf("whole pull after a selected one: %+v", pr)
	}
	rec = b.receipt(t)
	if read, _ := rec.readTo(); rec.Gen != pr.Gen || read != pr.Gen || rec.Read != 0 {
		t.Fatalf("receipt after a whole pull: %+v, want gen %d", rec, pr.Gen)
	}
	if again := b.pull(t); !again.UpToDate {
		t.Fatalf("whole pull again: %+v", again)
	}
	b.push(t)
	if res := a.push(t); !res.UpToDate {
		t.Fatalf("a's push after pulling: %+v", res)
	}
	a.pull(t)
	sameHistory(t, a, b)
	sameHistory(t, b, a)
	for _, m := range []*machine{a, b} {
		st, err := m.e.RemoteStatus(ctx, "shared")
		if err != nil {
			t.Fatal(err)
		}
		if c := st.Counts(); len(c) != 0 {
			t.Fatalf("status after all: %v", c)
		}
	}
}

// TestRemotePullWorktreeOwnership: a worktree pulled alone brings every
// thread whose events changed its ownership, though only the last owns
// it.
func TestRemotePullWorktreeOwnership(t *testing.T) {
	s := newTwoProjects(t)
	res := s.b.pullSel(t, PushSelection{Worktrees: []string{s.wp}})
	got := pulledKeys(res)
	for _, k := range []string{worktreeKey(s.wp), threadKey(s.t0), threadKey(s.tp)} {
		if !slices.Contains(got, k) {
			t.Fatalf("included %v, want %s", got, k)
		}
	}
	if slices.Contains(got, worktreeKey(s.wq)) {
		t.Fatalf("included %v", got)
	}
	// The index is cached and used again.
	if _, err := os.Stat(filepath.Join(s.b.e.s.Root(), "remotes", "shared", remoteOwnersFile)); err != nil {
		t.Fatal(err)
	}
	// An ownership change on the remote alone brings the thread.
	ctx := context.Background()
	if _, _, err := s.a.e.Detach(ctx, s.wp, s.tp); err != nil {
		t.Fatal(err)
	}
	t3 := threadOn(t, s.a, "third", s.wp)
	s.a.push(t)
	res = s.b.pullSel(t, PushSelection{Worktrees: []string{s.wp}})
	if !slices.Contains(pulledKeys(res), threadKey(t3)) {
		t.Fatalf("included %v, want %s", pulledKeys(res), t3)
	}
}

// TestRemotePullCrossing: a selected thread whose events reach another
// project's worktree refuses, naming the chain, until that project is
// selected too.
func TestRemotePullCrossing(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wp, th, co := a.start(t)
	a.work(t, th, co, "a.txt", "a\n")
	p := mustProject(t, a, wp)
	q := otherProject(t, a)
	if _, _, err := a.e.Attach(ctx, q.Worktree.ID, th); err != nil {
		t.Fatal(err)
	}
	a.push(t)
	_, err := b.e.RemotePull(ctx, "shared", PullOptions{Select: PushSelection{Projects: []string{p}}})
	var ref *RemoteRefusal
	if !errors.As(err, &ref) || len(ref.Crossing) == 0 || !strings.Contains(ref.Crossing[0], worktreeKey(q.Worktree.ID)) {
		t.Fatalf("pull of P reaching Q: %v", err)
	}
	if b.e.has(wp) {
		t.Fatal("a refused pull wrote")
	}
	b.pullSel(t, PushSelection{Projects: []string{p, q.Worktree.Project}})
	if !b.e.has(wp) || !b.e.has(q.Worktree.ID) {
		t.Fatal("pull of both projects")
	}
	// Allow (an automatic pull's) refuses a selected root of another
	// project too.
	a.work(t, th, co, "b.txt", "b\n")
	a.push(t)
	_, err = b.e.RemotePull(ctx, "shared", PullOptions{Select: PushSelection{Worktrees: []string{q.Worktree.ID}}, Allow: []string{p}})
	if !errors.As(err, &ref) || len(ref.Crossing) == 0 {
		t.Fatalf("allowed only P, selecting Q's worktree: %v", err)
	}
}

// TestRemotePullSelectionDryRun lists what would come, writing nothing.
func TestRemotePullSelectionDryRun(t *testing.T) {
	s := newTwoProjects(t)
	res, err := s.b.e.RemotePull(context.Background(), "shared", PullOptions{DryRun: true, Select: PushSelection{Threads: []string{s.tq}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := pulledKeys(res); !slices.Contains(got, worktreeKey(s.wq)) || slices.Contains(got, worktreeKey(s.wp)) {
		t.Fatalf("included %v", got)
	}
	if s.b.e.has(s.wq) {
		t.Fatal("a dry run wrote")
	}
	if rec := s.b.receipt(t); rec.Read != 0 || rec.Gen != 0 {
		t.Fatalf("a dry run saved the receipt: %+v", rec)
	}
}

// TestRemotePullSelectionInterrupted stops a selected pull at each step;
// the next selected pull finishes it, the other project stays out.
func TestRemotePullSelectionInterrupted(t *testing.T) {
	for _, step := range []string{"remote-pull-blobs", "remote-pull-journal", "remote-pull-append", "remote-pull-docs", "remote-pull-receipt", "remote-pull-clear"} {
		t.Run(step, func(t *testing.T) {
			s := newTwoProjects(t)
			b := s.b
			ctx := context.Background()
			sel := PushSelection{Projects: []string{s.p}}
			b.e.step = func(name string) error {
				if name == step {
					return errors.New("stop")
				}
				return nil
			}
			if _, err := b.e.RemotePull(ctx, "shared", PullOptions{Select: sel}); err == nil {
				t.Fatal("pull didn't stop")
			}
			b.e.step = nil
			if _, err := os.Stat(b.e.s.PullPendingPath()); err == nil {
				if _, err := b.e.RemotePush(ctx, "shared", PushOptions{Select: sel}); !errors.Is(err, store.ErrPullPending) && !errors.Is(err, ErrRemoteAhead) {
					t.Errorf("push during a pending pull: %v", err)
				}
			} else if step != "remote-pull-blobs" {
				t.Fatalf("no journal after stopping at %s", step)
			}
			pr := b.pullSel(t, sel)
			if step != "remote-pull-blobs" && pr.Recovered != "shared" {
				t.Errorf("pull didn't say it finished the interrupted one: %+v", pr)
			}
			if _, err := os.Stat(b.e.s.PullPendingPath()); err == nil {
				t.Fatal("journal left")
			}
			if !b.e.has(s.wp) || b.e.has(s.wq) {
				t.Fatalf("after recovery: has P %v, Q %v", b.e.has(s.wp), b.e.has(s.wq))
			}
			if again := b.pullSel(t, sel); !again.UpToDate {
				t.Errorf("pull again: %+v", again)
			}
			if rec := b.receipt(t); rec.Gen != 0 {
				t.Errorf("a selected pull moved gen: %+v", rec)
			}
			b.pull(t)
			sameHistory(t, s.a, b)
		})
	}
}

// TestRemotePullSelectionGCS: a selected pull over the GCS fake.
func TestRemotePullSelectionGCS(t *testing.T) {
	a, b, _ := twoMachinesGCS(t)
	s := setupTwoProjects(t, a, b, "")
	res := b.pullSel(t, PushSelection{Projects: []string{s.q}})
	if got := pulledKeys(res); !slices.Contains(got, worktreeKey(s.wq)) || slices.Contains(got, worktreeKey(s.wp)) {
		t.Fatalf("included %v", got)
	}
	if b.e.has(s.wp) || !b.e.has(s.wq) {
		t.Fatal("wrong project pulled")
	}
	b.pull(t)
	sameHistory(t, a, b)
}

// TestRemotePullSelectionSplit: a diverged thread in the selection
// splits; nothing of the other project is touched.
func TestRemotePullSelectionSplit(t *testing.T) {
	s := newTwoProjects(t)
	a, b := s.a, s.b
	ctx := context.Background()
	b.pull(t)
	// Both machines rename P's thread; a also works in Q.
	if _, err := a.e.RenameThread(ctx, s.tp, "a's name"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.e.AppendMessage(ctx, s.tq, MessageOptions{Role: RoleAgent, Author: "claude-code", Text: "on a"}); err != nil {
		t.Fatal(err)
	}
	a.push(t)
	if _, err := b.e.AppendMessage(ctx, s.tp, MessageOptions{Role: RoleAgent, Author: "claude-code", Text: "on b"}); err != nil {
		t.Fatal(err)
	}
	sel := PushSelection{Projects: []string{s.p}}
	_, err := b.e.RemotePull(ctx, "shared", PullOptions{Select: sel})
	var ref *RemoteRefusal
	if !errors.As(err, &ref) || !slices.Contains(ref.Diverged, threadKey(s.tp)) {
		t.Fatalf("diverged thread: %v", err)
	}
	res, err := b.e.RemotePull(ctx, "shared", PullOptions{Select: sel, Fork: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Forked) == 0 {
		t.Fatalf("no fork: %+v", res)
	}
	for _, f := range res.Forked {
		if f.Object == threadKey(s.tq) || f.Object == worktreeKey(s.wq) {
			t.Fatalf("the split reached Q: %+v", f)
		}
	}
	evs, err := b.e.Events(s.tq)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.Text == "on a" {
			t.Fatal("Q's thread was pulled")
		}
	}
}

// TestRemotePullSelectionSplitAliases: a worktree's split under a
// selection combines its project's diverged alias log, so this machine's
// spans naming the worktree's local line name the fork.
func TestRemotePullSelectionSplitAliases(t *testing.T) {
	a, b, wt, _, _, _ := diverge(t)
	project := worktreeProject(t, b, wt)
	addAlias(t, a, project, alias("c1", "a"))
	a.push(t)
	pb := headOf(t, b.e, wt).Seq
	rec := alias("c1", "b")
	rec.Paths = map[string][]AliasSpan{"b.txt": {{Line: 1, N: 1, Commit: "x", Path: "b.txt", SrcLine: 1, Hash: "h", Worktree: wt, Seq: pb}}}
	addAlias(t, b, project, rec)

	res := b.pullWith(t, PullOptions{Fork: true, Select: PushSelection{Worktrees: []string{wt}}})
	fork := forkOf(t, res, worktreeKey(wt))
	var p int64
	for _, f := range res.Forked {
		if f.Fork == fork {
			p = f.At
		}
	}
	live, err := b.e.liveAliases(project)
	if err != nil {
		t.Fatal(err)
	}
	al := live["c1"]
	if al == nil || al.Author != "b" {
		t.Fatalf("live c1: %+v", al)
	}
	if sp := al.Paths["b.txt"]; len(sp) != 1 || sp[0].Worktree != fork || sp[0].Seq != pb-p {
		t.Fatalf("span: %+v, want %s at %d", sp, fork, pb-p)
	}
	if !slices.Contains(pulledKeys(res), projectKey(project)) {
		t.Fatalf("included %v", pulledKeys(res))
	}
	b.push(t)
	a.pull(t)
	sameHistory(t, a, b)
}

// TestRemotePullSelectionDeletedOwner: a former owner pulled, then
// deleted here, stays deleted through selected and whole pulls, and
// doesn't hold up a push of the project.
func TestRemotePullSelectionDeletedOwner(t *testing.T) {
	s := newTwoProjects(t)
	b := s.b
	ctx := context.Background()
	b.pullSel(t, PushSelection{Projects: []string{s.p}})
	if _, err := b.e.DeleteThread(ctx, s.t0, true); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.Thread(s.t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted thread: %v", err)
	}
	if res := b.pullSel(t, PushSelection{Projects: []string{s.p}}); !res.UpToDate {
		t.Fatalf("selected pull after the delete: %+v", res)
	}
	if res, err := b.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Projects: []string{s.p}}}); err != nil {
		t.Fatalf("push of the project after the delete: %v", err)
	} else if !res.UpToDate {
		t.Fatalf("push of the project: %+v", res)
	}
	b.pull(t)
	if _, err := b.e.Thread(s.t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a whole pull brought the deleted thread back: %v", err)
	}
	wantStates(t, b, map[string]string{threadKey(s.t0): RemoteDeletedHere, worktreeKey(s.wp): RemoteInSync})
}

// TestRemoteStatusUnagreed: a project both machines made on their own,
// with the same fields, is behind on the machine that hasn't pulled it
// (as push's check says) until a pull agrees on them.
func TestRemoteStatusUnagreed(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wa, _, _ := a.start(t)
	a.push(t)
	p := mustProject(t, a, wa)
	create(t, b.e, CreateOptions{Repo: b.repo})
	if mustProject(t, b, mustWorktreeOf(t, b, p)) != p {
		t.Fatal("not the same project")
	}
	wantStates(t, b, map[string]string{projectKey(p): RemoteBehind})
	_, err := b.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Projects: []string{p}}})
	if !errors.Is(err, ErrRemoteAhead) {
		t.Fatalf("push of the project: %v", err)
	}
	b.pullSel(t, PushSelection{Projects: []string{p}})
	wantStates(t, b, map[string]string{projectKey(p): RemoteInSync})
	b.pushSel(t, PushSelection{Projects: []string{p}})
}

// mustWorktreeOf returns a worktree of project p on m.
func mustWorktreeOf(t *testing.T, m *machine, p string) string {
	t.Helper()
	db, err := m.e.readLocal()
	if err != nil {
		t.Fatal(err)
	}
	for id, w := range db.worktrees {
		if w.Project == p {
			return id
		}
	}
	t.Fatalf("no worktree of %s", p)
	return ""
}

// TestRemotePullDryRunNoIndex: a dry run builds the ownership index in
// memory only.
func TestRemotePullDryRunNoIndex(t *testing.T) {
	s := newTwoProjects(t)
	if _, err := s.b.e.RemotePull(context.Background(), "shared", PullOptions{DryRun: true, Select: PushSelection{Projects: []string{s.p}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.b.e.s.Root(), "remotes", "shared", remoteOwnersFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owners.json after a dry run: %v", err)
	}
}

// TestRemotePullSelectionDeletedRoot: a thread deleted here that owned a
// worktree of the selected project, and that the remote has since tied
// to another project, stays deleted: the pull neither follows it into
// the other project (refusing as crossing) nor lists it.
func TestRemotePullSelectionDeletedRoot(t *testing.T) {
	s := newTwoProjects(t)
	a, b := s.a, s.b
	ctx := context.Background()
	b.pull(t)
	if _, err := b.e.DeleteThread(ctx, s.tp, true); err != nil {
		t.Fatal(err)
	}
	other := otherProject(t, a).Worktree.ID
	if _, _, err := a.e.Attach(ctx, other, s.tp); err != nil {
		t.Fatal(err)
	}
	a.work(t, s.t0, s.coP, "c.txt", "c\n")
	a.push(t)
	// On a remote restricted to P too: it isn't refused as out of scope.
	for _, restricted := range []bool{true, false} {
		if restricted {
			if _, err := b.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{s.p}}); err != nil {
				t.Fatal(err)
			}
		} else if _, err := b.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Unrestricted: true}); err != nil {
			t.Fatal(err)
		}
		res, err := b.e.RemotePull(ctx, "shared", PullOptions{Select: PushSelection{Projects: []string{s.p}}, DryRun: restricted})
		if err != nil {
			t.Fatalf("restricted %v: %v", restricted, err)
		}
		if slices.Contains(pulledKeys(res), threadKey(s.tp)) {
			t.Errorf("restricted %v: the deleted thread was pulled: %v", restricted, pulledKeys(res))
		}
	}
	if _, err := b.e.Thread(s.tp); !errors.Is(err, ErrNotFound) {
		t.Errorf("the deleted thread: %v", err)
	}
}

// TestRemotePullSelectionJoinedBack: a project joined away here, which
// a remote brings back with only a new alias under it, is a root of a
// selected pull of its survivor, not a deleted one: its alias log is
// followed and it is pulled.
func TestRemotePullSelectionJoinedBack(t *testing.T) {
	ctx := context.Background()
	a, b, _ := twoMachines(t)
	sa := duplicate(t, a)
	a.push(t)
	b.pull(t)
	a.join(t, sa.old, sa.canon)
	addAlias(t, b, sa.old, alias("c7", "b"))
	b.push(t)
	res, err := a.e.RemotePull(ctx, "shared", PullOptions{Select: PushSelection{Projects: []string{sa.canon}}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pulledKeys(res), projectKey(sa.old)) {
		t.Errorf("the project back isn't among the pull's: %v", pulledKeys(res))
	}
	if got := liveAuthors(t, a, sa.old); got["c7"] != "b" {
		t.Errorf("the alias under the dropped ID: %v", got)
	}
}
