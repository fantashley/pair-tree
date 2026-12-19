package engine

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/store"
)

// scopeScene is a machine whose PairDB records a personal project P
// (worktree wp, owned by tp) and a work project Q (worktree wq, owned by
// tq), whose session edited P as a guest; and a second, empty machine.
// Both have a folder remote "personal" limited to P (docs/DESIGN.md,
// "Restricted remotes"), besides the unrestricted "shared".
type scopeScene struct {
	a, b   *machine
	p, q   string
	wp, wq string
	tp, tq string
	coP    string
	dir    string // the personal remote's folder
}

func newScopeScene(t *testing.T) *scopeScene {
	t.Helper()
	a, b, _ := twoMachines(t)
	s := &scopeScene{a: a, b: b, dir: filepath.Join(t.TempDir(), "personal")}
	s.wp, s.tp, s.coP = a.start(t)
	a.work(t, s.tp, s.coP, "dotfile", "set -o vi\n")
	s.p = mustProject(t, a, s.wp)
	q := otherProject(t, a)
	s.wq, s.q = q.Worktree.ID, q.Worktree.Project
	s.tq = threadOn(t, a, "work on the service", s.wq)
	guestEdit(t, a.e, s.wp, s.tq, "work-alias", "alias deploy=...\n")
	for _, m := range []*machine{a, b} {
		if _, err := m.e.RemoteAdd(context.Background(), "personal", s.dir, s.p); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// guestEdit records a write of path in worktree wt credited to thread
// (event 1) as a guest's, as a guest session's sync would.
func guestEdit(t *testing.T, e *Engine, wt, thread, path, data string) {
	t.Helper()
	ctx := context.Background()
	held, err := e.s.Lock(ctx, store.WorktreeLock(wt))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	h, err := e.Head(wt)
	if err != nil {
		t.Fatal(err)
	}
	blobs := e.s.NewBlobBatch(held)
	hash, err := blobs.Put([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if err := blobs.Commit(); err != nil {
		t.Fatal(err)
	}
	ev := int64(1)
	ent := File(ModeFile, hash)
	batch := store.NewID(store.PrefixBatch)
	ed := Edit{Seq: h.Seq + 1, Batch: batch, Time: e.now(), Op: OpWrite, Path: path, Thread: thread, Event: &ev, Guest: true,
		Author: Author{Kind: AuthorAgent, Name: "claude-code"}, Origin: OriginSync, Before: entryAt(h.Manifest, path), After: &ent}
	log, err := e.s.WorktreeLog(wt, EditsLog)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(held, batch, []any{&ed}); err != nil {
		t.Fatal(err)
	}
}

func refusal(t *testing.T, err error) *RemoteRefusal {
	t.Helper()
	var ref *RemoteRefusal
	if !errors.As(err, &ref) {
		t.Fatalf("want a refusal, got %v", err)
	}
	return ref
}

func outOfScope(t *testing.T, err error, want ...string) {
	t.Helper()
	ref := refusal(t, err)
	all := strings.Join(ref.OutOfScope, "\n")
	if len(ref.OutOfScope) == 0 {
		t.Fatalf("refused, but nothing out of scope: %v", err)
	}
	for _, w := range want {
		if !strings.Contains(all, w) {
			t.Errorf("out of scope %q doesn't name %q", all, w)
		}
	}
}

func remoteKeys(t *testing.T, m *machine, name string) map[string]bool {
	t.Helper()
	st, err := m.e.RemoteStatus(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, o := range st.Objects {
		if o.State != RemoteLocalOnly {
			out[o.Key] = true
		}
	}
	return out
}

// TestRestrictedPush: --all on a remote limited to P publishes P's
// history, leaving the work thread credited by a guest edit as an ID;
// the work project's objects never go, and naming them refuses.
func TestRestrictedPush(t *testing.T) {
	s := newScopeScene(t)
	a, b := s.a, s.b
	ctx := context.Background()
	for _, sel := range []PushSelection{{Projects: []string{s.q}}, {Threads: []string{s.tq}}, {Worktrees: []string{s.wq}}} {
		_, err := a.e.RemotePush(ctx, "personal", PushOptions{Select: sel})
		outOfScope(t, err, s.q)
	}
	res, err := a.e.RemotePush(ctx, "personal", PushOptions{Select: PushSelection{All: true}})
	if err != nil {
		t.Fatal(err)
	}
	wantIncluded(t, res, projectKey(s.p), worktreeKey(s.wp), threadKey(s.tp))
	if len(res.Withheld) != 1 || res.Withheld[0].Key != threadKey(s.tq) || !strings.Contains(res.Withheld[0].Why, "a credit in "+worktreeKey(s.wp)) {
		t.Fatalf("withheld %+v", res.Withheld)
	}
	// What the remote holds, as an unrestricted view of it shows.
	if _, err := b.e.RemoteAdd(ctx, "all", s.dir); err != nil {
		t.Fatal(err)
	}
	got := remoteKeys(t, b, "all")
	for _, k := range []string{worktreeKey(s.wq), threadKey(s.tq), projectKey(s.q)} {
		if got[k] {
			t.Errorf("the remote holds %s", k)
		}
	}
	if !got[worktreeKey(s.wp)] || !got[threadKey(s.tp)] {
		t.Fatalf("the remote lacks P: %v", got)
	}
	// b pulls P: the credit names a thread the remote doesn't have,
	// which stays an ID as any absent one does.
	pr, err := b.e.RemotePull(ctx, "personal", PullOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pr.Withheld) != 0 {
		t.Fatalf("pull withheld %+v", pr.Withheld)
	}
	if !b.e.has(s.wp) || b.e.has(s.wq) {
		t.Fatal("b's worktrees")
	}
	if _, err := b.e.Thread(s.tq); !errors.Is(err, ErrNotFound) {
		t.Fatalf("b has the work thread: %v", err)
	}
	if _, ok := headOf(t, b.e, s.wp).Manifest["work-alias"]; !ok {
		t.Fatal("b lacks the guest edit")
	}
	// The unrestricted remote still takes everything.
	a.push(t)
	if st, _ := a.e.RemoteStatus(ctx, "shared"); len(st.Projects) != 0 || st.LeftOut != 0 {
		t.Fatalf("unrestricted status: %+v", st)
	}
	wantStates(t, a, map[string]string{worktreeKey(s.wq): RemoteInSync, threadKey(s.tq): RemoteInSync})
}

// TestRestrictedPushSpanningThread: a P worktree whose owner also owned
// a Q worktree can't go: ownership travels whole.
func TestRestrictedPushSpanningThread(t *testing.T) {
	s := newScopeScene(t)
	ctx := context.Background()
	if _, _, err := s.a.e.Attach(ctx, s.wq, s.tp); err == nil {
		t.Fatal("attach of an owned worktree")
	}
	q2 := otherProject(t, s.a)
	if _, _, err := s.a.e.Attach(ctx, q2.Worktree.ID, s.tp); err != nil {
		t.Fatal(err)
	}
	_, err := s.a.e.RemotePush(ctx, "personal", PushOptions{})
	outOfScope(t, err, threadKey(s.tp), s.q)
	if st, _ := s.a.e.RemoteStatus(ctx, "personal"); st.Gen != 0 {
		t.Fatal("the refused push published something")
	}
}

// TestRestrictedCreditDiverged: a credit to an out-of-scope thread the
// remote holds with less of its history can't stay an ID there.
func TestRestrictedCreditDiverged(t *testing.T) {
	s := newScopeScene(t)
	ctx := context.Background()
	// The work thread reaches the remote (an unrestricted machine's
	// push, here a's through another name), then goes on here.
	if _, err := s.a.e.RemoteAdd(ctx, "everything", s.dir); err != nil {
		t.Fatal(err)
	}
	if _, err := s.a.e.RemotePush(ctx, "everything", PushOptions{Select: PushSelection{Threads: []string{s.tq}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.a.e.AppendMessage(ctx, s.tq, MessageOptions{Role: RoleUser, Author: "ashley", Text: "and the dotfiles"}); err != nil {
		t.Fatal(err)
	}
	ev := lastEvent(t, s.a.e, s.tq)
	guestEditAt(t, s.a.e, s.wp, s.tq, ev, "later", "x\n")
	_, err := s.a.e.RemotePush(ctx, "personal", PushOptions{})
	outOfScope(t, err, threadKey(s.tq), "another history")
}

func lastEvent(t *testing.T, e *Engine, thread string) int64 {
	t.Helper()
	evs, err := e.Events(thread)
	if err != nil {
		t.Fatal(err)
	}
	return evs[len(evs)-1].Seq
}

// guestEditAt is guestEdit crediting event ev.
func guestEditAt(t *testing.T, e *Engine, wt, thread string, ev int64, path, data string) {
	t.Helper()
	guestEdit(t, e, wt, thread, path, data)
	// Rewrite the credit's event: append a second edit at ev instead.
	ctx := context.Background()
	held, err := e.s.Lock(ctx, store.WorktreeLock(wt))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	h, err := e.Head(wt)
	if err != nil {
		t.Fatal(err)
	}
	ed := Edit{Seq: h.Seq + 1, Batch: store.NewID(store.PrefixBatch), Time: e.now(), Op: OpDelete, Path: path, Thread: thread, Event: &ev, Guest: true,
		Author: Author{Kind: AuthorAgent, Name: "claude-code"}, Origin: OriginSync, Before: entryAt(h.Manifest, path)}
	log, err := e.s.WorktreeLog(wt, EditsLog)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(held, ed.Batch, []any{&ed}); err != nil {
		t.Fatal(err)
	}
}

// TestRestrictedForks: a shared fork of P's thread comes with --all, a
// shared fork of the work thread doesn't; a fork of a thread tied to
// nothing is out of scope, so its worktree can't go; an in-scope fork
// and what places it reach a fresh PairDB through a restricted pull.
func TestRestrictedForks(t *testing.T) {
	s := newScopeScene(t)
	a, b := s.a, s.b
	ctx := context.Background()
	shP, err := a.e.ForkThread(ctx, s.tp, ForkOptions{Author: "ashley", Share: true})
	if err != nil {
		t.Fatal(err)
	}
	shQ, err := a.e.ForkThread(ctx, s.tq, ForkOptions{Author: "ashley", Share: true})
	if err != nil {
		t.Fatal(err)
	}
	fk, err := a.e.ForkThread(ctx, s.tp, ForkOptions{Author: "ashley"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := a.e.RemotePush(ctx, "personal", PushOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := included(res)
	for _, k := range []string{threadKey(shP.Thread.ID), threadKey(fk.Thread.ID), worktreeKey(fk.Worktrees[0].Worktree)} {
		if _, ok := got[k]; !ok {
			t.Errorf("%s not published: %v", k, got)
		}
	}
	if _, ok := got[threadKey(shQ.Thread.ID)]; ok {
		t.Errorf("the work thread's shared fork was published")
	}
	pr, err := b.e.RemotePull(ctx, "personal", PullOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{shP.Thread.ID, fk.Thread.ID, s.tp} {
		if _, err := b.e.Thread(id); err != nil {
			t.Errorf("b lacks %s: %v (pulled %v)", id, err, pr.Included)
		}
	}
	if !b.e.has(fk.Worktrees[0].Worktree) {
		t.Error("b lacks the fork's worktree")
	}

	// A fork of a thread tied to no project.
	loose := threadOn(t, a, "musings", "")
	lf, err := a.e.ForkThread(ctx, loose, ForkOptions{Author: "ashley"})
	if err != nil {
		t.Fatal(err)
	}
	w2 := create(t, a.e, CreateOptions{Repo: a.repo}).Worktree.ID
	if _, _, err := a.e.Attach(ctx, w2, lf.Thread.ID); err != nil {
		t.Fatal(err)
	}
	_, err = a.e.RemotePush(ctx, "personal", PushOptions{})
	outOfScope(t, err, threadKey(lf.Thread.ID), "parent")
	_, err = a.e.RemotePush(ctx, "personal", PushOptions{Select: PushSelection{Threads: []string{loose}}})
	outOfScope(t, err, "tied to no project")
}

// TestRestrictedPull: a remote holding both projects (an unrestricted
// push) gives a restricted machine P's history only; status lists only
// P's objects and counts the rest; a selection of Q refuses.
func TestRestrictedPull(t *testing.T) {
	s := newScopeScene(t)
	a, b := s.a, s.b
	ctx := context.Background()
	a.push(t) // "shared", everything
	if _, err := b.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{s.p}}); err != nil {
		t.Fatal(err)
	}
	_, err := b.e.RemotePull(ctx, "shared", PullOptions{Select: PushSelection{Projects: []string{s.q}}})
	outOfScope(t, err, s.q)
	pr := b.pull(t)
	if len(pr.Withheld) != 1 || pr.Withheld[0].Key != threadKey(s.tq) {
		t.Fatalf("withheld %+v", pr.Withheld)
	}
	if !b.e.has(s.wp) || b.e.has(s.wq) {
		t.Fatal("b's worktrees")
	}
	if rec := b.receipt(t); rec.Gen != 0 {
		t.Fatalf("a restricted pull moved gen: %d", rec.Gen)
	}
	st, err := b.e.RemoteStatus(ctx, "shared")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(st.Projects, []string{s.p}) || st.LeftOut != 3 {
		t.Fatalf("status projects %v, left out %d", st.Projects, st.LeftOut)
	}
	for _, o := range st.Objects {
		if o.Key == worktreeKey(s.wq) || o.Key == threadKey(s.tq) || o.Key == projectKey(s.q) {
			t.Errorf("status lists %s", o.Key)
		}
	}
	// Unrestricted again: a whole pull brings in the rest.
	if _, err := b.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Unrestricted: true}); err != nil {
		t.Fatal(err)
	}
	b.pull(t)
	sameHistory(t, a, b)
}

// TestRemoteProjectsChange: the list can't change under an interrupted
// pull or push; --discard-intent drops an unpublished push, or records
// one the remote has; narrowing turns off dropped projects' automatic
// mappings, and each step can be interrupted.
func TestRemoteProjectsChange(t *testing.T) {
	ctx := context.Background()
	for _, stop := range []string{"", "remote-projects-intent", "remote-projects-auto"} {
		t.Run("stop="+stop, func(t *testing.T) {
			s := newScopeScene(t)
			a := s.a
			// An interrupted push, its generation never created.
			a.e.step = stepStop("remote-push-intent")
			if _, err := a.e.RemotePush(ctx, "shared", PushOptions{}); err == nil {
				t.Fatal("push didn't stop")
			}
			a.e.step = nil
			if _, err := a.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{s.p}}); !errors.Is(err, ErrPushIntentHere) {
				t.Fatalf("change with an intent: %v", err)
			}
			if _, err := a.e.AutoConfigure(ctx, AutoOptions{Project: s.q, Remote: "shared", Push: true}); err != nil {
				t.Fatal(err)
			}
			a.e.step = stepStop(stop)
			res, err := a.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{s.p}, DiscardIntent: true})
			if stop != "" {
				if err == nil {
					t.Fatal("didn't stop")
				}
				a.e.step = nil
				if c, _ := a.e.Remote("shared"); len(c.Projects) != 0 {
					t.Fatalf("the list changed before the step: %v", c.Projects)
				}
				if res, err = a.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{s.p}, DiscardIntent: true}); err != nil {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			a.e.step = nil
			if stop == "" && res.Intent != "discarded" {
				t.Fatalf("intent %q", res.Intent)
			}
			if m, _ := a.e.AutoMappingOf(s.q); m != nil {
				t.Fatal("the dropped project's mapping stayed")
			}
			if stop != "remote-projects-auto" && !slices.Equal(res.AutoOff, []string{s.q}) {
				t.Fatalf("auto off %v", res.AutoOff)
			}
			if c, _ := a.e.Remote("shared"); !slices.Equal(c.Projects, []string{s.p}) {
				t.Fatalf("list %v", c.Projects)
			}
			if st, _ := a.e.RemoteStatus(ctx, "shared"); st.Gen != 0 {
				t.Fatalf("the discarded push was published: generation %d", st.Gen)
			}
			if _, err := a.e.AutoConfigure(ctx, AutoOptions{Project: s.q, Remote: "shared", Push: true}); !errors.Is(err, ErrNotAllowed) {
				t.Fatalf("auto for a project off the list: %v", err)
			}
			if _, err := a.e.RemotePush(ctx, "shared", PushOptions{Auto: &AutoConsent{Project: s.q, Mapping: "am_x", Check: func() error { return nil }}}); !errors.Is(err, ErrAutoStale) {
				t.Fatalf("automatic push of a project off the list: %v", err)
			}
			res2 := a.push(t)
			if res2.Gen != 1 {
				t.Fatalf("push after: %+v", res2)
			}
		})
	}
}

// TestRemoteProjectsPublishedIntent: an intent whose generation is on
// the remote is recorded, not dropped; an interrupted pull refuses the
// change.
func TestRemoteProjectsPublishedIntent(t *testing.T) {
	s := newScopeScene(t)
	a, b := s.a, s.b
	ctx := context.Background()
	a.e.step = stepStop("remote-push-gen")
	if _, err := a.e.RemotePush(ctx, "shared", PushOptions{}); err == nil {
		t.Fatal("push didn't stop")
	}
	a.e.step = nil
	res, err := a.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{s.p}, DiscardIntent: true})
	if err != nil || res.Intent != "published" || res.Gen != 1 {
		t.Fatalf("change: %+v, %v", res, err)
	}
	if rec, _ := a.e.readReceipt("shared"); rec.Gen != 1 {
		t.Fatalf("receipt %d", rec.Gen)
	}

	b.e.step = stepStop("remote-pull-append")
	if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); err == nil {
		t.Fatal("pull didn't stop")
	}
	b.e.step = nil
	if _, err := b.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{s.p}}); !errors.Is(err, ErrPullPendingHere) {
		t.Fatalf("change under a pull journal: %v", err)
	}
}

func stepStop(name string) func(string) error {
	if name == "" {
		return nil
	}
	return func(n string) error {
		if n == name {
			return errors.New("stop")
		}
		return nil
	}
}

// TestRestrictedGCS: on the GCS fake, a restricted push uploads none of
// the other project's objects, and a restricted pull brings P in.
func TestRestrictedGCS(t *testing.T) {
	a, b, srv := twoMachinesGCS(t)
	ctx := context.Background()
	wp, tp, co := a.start(t)
	a.work(t, tp, co, "dotfile", "x\n")
	q := otherProject(t, a)
	tq := threadOn(t, a, "work", q.Worktree.ID)
	p := mustProject(t, a, wp)
	for _, m := range []*machine{a, b} {
		if _, err := m.e.RemoteAdd(ctx, "personal", "gs://"+gcsTestBucket+"/personal", p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.e.RemotePush(ctx, "personal", PushOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, n := range srv.Names(gcsTestBucket) {
		if strings.Contains(n, q.Worktree.ID) || strings.Contains(n, tq) || strings.Contains(n, q.Project.ID) {
			t.Errorf("uploaded %s", n)
		}
	}
	if _, err := b.e.RemotePull(ctx, "personal", PullOptions{}); err != nil {
		t.Fatal(err)
	}
	if !b.e.has(wp) || b.e.has(q.Worktree.ID) {
		t.Fatal("b's worktrees")
	}
}

// TestRestrictedPushRemoteEvents: push downloads no events, so a thread
// whose remote events aren't all here (another machine tied it to Q
// there) can't be placed: a fork of it refuses, and so does --all.
func TestRestrictedPushRemoteEvents(t *testing.T) {
	s := newScopeScene(t)
	a, b := s.a, s.b
	ctx := context.Background()
	if _, err := a.e.RemotePush(ctx, "personal", PushOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.RemotePull(ctx, "personal", PullOptions{}); err != nil {
		t.Fatal(err)
	}
	// b ties tp to Q and back, and publishes that through an
	// unrestricted name for the same folder.
	wq := otherProject(t, b).Worktree.ID
	if _, _, err := b.e.Attach(ctx, wq, s.tp); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.e.Detach(ctx, wq, s.tp); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.RemoteAdd(ctx, "everything", s.dir); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.RemotePull(ctx, "everything", PullOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.RemotePush(ctx, "everything", PushOptions{Select: PushSelection{Threads: []string{s.tp}, Worktrees: []string{wq}}}); err != nil {
		t.Fatal(err)
	}
	// a, not having pulled, forks tp and pushes only the fork.
	sh, err := a.e.ForkThread(ctx, s.tp, ForkOptions{Author: "ashley", Share: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.e.RemotePush(ctx, "personal", PushOptions{Select: PushSelection{Threads: []string{sh.Thread.ID}}})
	outOfScope(t, err, threadKey(s.tp), "pull it first")
	_, err = a.e.RemotePush(ctx, "personal", PushOptions{})
	outOfScope(t, err, threadKey(s.tp), "pull it first")
}

// TestRestrictedPullDeferred: a credit to a remote thread whose scope
// needs its events downloaded isn't followed before they are: a shared
// fork of the work thread, credited by a guest edit in P, stays an ID
// instead of refusing the pull through its share of Q's worktree.
func TestRestrictedPullDeferred(t *testing.T) {
	s := newScopeScene(t)
	a, b := s.a, s.b
	ctx := context.Background()
	sh, err := a.e.ForkThread(ctx, s.tq, ForkOptions{Author: "ashley", Share: true})
	if err != nil {
		t.Fatal(err)
	}
	a.push(t)
	if _, err := b.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{s.p}}); err != nil {
		t.Fatal(err)
	}
	b.pull(t)
	// The next pull reuses the ownership index: the fork's events, which
	// nothing changed, aren't staged when the credit names it.
	guestEdit(t, a.e, s.wp, sh.Thread.ID, "fork-alias", "y\n")
	a.push(t)
	pr := b.pull(t)
	got := map[string]bool{}
	for _, w := range pr.Withheld {
		got[w.Key] = true
	}
	if !got[threadKey(sh.Thread.ID)] {
		t.Fatalf("withheld %+v", pr.Withheld)
	}
	if b.e.has(s.wq) {
		t.Fatal("b has Q's worktree")
	}
}

// TestRestrictedPullCaps: the list caps a selection's allowed projects
// without widening them: a thread owning worktrees of P and Q crosses
// into Q from --project=P even on a remote allowing both; and a named
// object off the list refuses even when the remote doesn't have it.
func TestRestrictedPullCaps(t *testing.T) {
	s := newScopeScene(t)
	a, b := s.a, s.b
	ctx := context.Background()
	q2 := otherProject(t, a).Worktree.ID
	if _, _, err := a.e.Attach(ctx, q2, s.tp); err != nil {
		t.Fatal(err)
	}
	a.push(t)
	if _, err := b.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{s.p, s.q}}); err != nil {
		t.Fatal(err)
	}
	_, err := b.e.RemotePull(ctx, "shared", PullOptions{Select: PushSelection{Projects: []string{s.p}}})
	if ref := refusal(t, err); len(ref.Crossing) == 0 || !strings.Contains(strings.Join(ref.Crossing, "\n"), q2) {
		t.Fatalf("pull --project=P: %v", err)
	}
	if b.e.has(q2) {
		t.Fatal("b has Q's worktree")
	}

	if _, err := b.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{s.p}}); err != nil {
		t.Fatal(err)
	}
	wb := otherProject(t, b).Worktree.ID
	tb := threadOn(t, b, "b's work", wb)
	for _, sel := range []PushSelection{{Worktrees: []string{wb}}, {Threads: []string{tb}}} {
		_, err := b.e.RemotePull(ctx, "shared", PullOptions{Select: sel})
		outOfScope(t, err, s.q)
	}
}

// TestRestrictedPullOptionalGone: a thread here sharing a listed
// project's worktree, deleted while a restricted remote's whole pull
// downloads, is left out of the pull, not refused as not found.
func TestRestrictedPullOptionalGone(t *testing.T) {
	s := newScopeScene(t)
	a, b := s.a, s.b
	ctx := context.Background()
	a.push(t)
	if _, err := b.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{s.p}}); err != nil {
		t.Fatal(err)
	}
	b.pull(t)
	mine, err := b.e.ForkThread(ctx, s.tp, ForkOptions{Author: "ashley", Share: true})
	if err != nil {
		t.Fatal(err)
	}
	a.work(t, s.tp, s.coP, "dotfile", "set -o emacs\n")
	a.push(t)
	r := remoteOf(t, b)
	deleted := false
	b.e.remoteOpener = func(*RemoteConfig) (remote.Remote, error) {
		return &keyHook{Remote: r, match: func(k string) bool { return strings.HasPrefix(k, threadKey(s.tp)+"/") && strings.Contains(k, "/b/") },
			hook: func() {
				deleted = true
				if _, err := b.e.DeleteThread(ctx, mine.Thread.ID, true); err != nil {
					t.Error(err)
				}
			}}, nil
	}
	b.pull(t)
	b.e.remoteOpener = nil
	if !deleted {
		t.Fatal("the pull downloaded no batch of " + s.tp)
	}
	if _, err := b.e.Thread(mine.Thread.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("the deleted fork: %v", err)
	}
}

// TestRestrictedSplitRefusals: a split that must rewrite a worktree of
// another project is refused as crossing when the remote's list allows
// that project (a wider selection takes it), and as out of scope when
// it doesn't (no selection does).
func TestRestrictedSplitRefusals(t *testing.T) {
	s := newTwoProjects(t)
	a, b := s.a, s.b
	ctx := context.Background()
	b.pull(t)
	// P's thread diverges; b's own event of it is credited in Q's
	// worktree, so splitting it rewrites that worktree.
	if _, err := a.e.AppendMessage(ctx, s.tp, MessageOptions{Role: RoleAgent, Author: "claude-code", Text: "on a"}); err != nil {
		t.Fatal(err)
	}
	a.push(t)
	if _, err := b.e.AppendMessage(ctx, s.tp, MessageOptions{Role: RoleUser, Author: "ashley", Text: "on b"}); err != nil {
		t.Fatal(err)
	}
	guestEditAt(t, b.e, s.wq, s.tp, lastEvent(t, b.e, s.tp), "q-note", "x\n")

	if _, err := b.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{s.p, s.q}}); err != nil {
		t.Fatal(err)
	}
	_, err := b.e.RemotePull(ctx, "shared", PullOptions{Select: PushSelection{Projects: []string{s.p}}, Fork: true})
	ref := refusal(t, err)
	if len(ref.OutOfScope) > 0 || !strings.Contains(strings.Join(ref.Crossing, "\n"), worktreeKey(s.wq)) {
		t.Errorf("a remote listing both: crossing %q, out of scope %q", ref.Crossing, ref.OutOfScope)
	}

	if _, err := b.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{s.p}}); err != nil {
		t.Fatal(err)
	}
	_, err = b.e.RemotePull(ctx, "shared", PullOptions{Fork: true})
	ref = refusal(t, err)
	if len(ref.Crossing) > 0 || !strings.Contains(strings.Join(ref.OutOfScope, "\n"), worktreeKey(s.wq)) {
		t.Errorf("a remote listing P only: crossing %q, out of scope %q", ref.Crossing, ref.OutOfScope)
	}
}

// TestRestrictedPullOwnerOutOfScope: a shared fork that also owns a
// listed project's worktree, tied here to another project's, is out of
// scope; a restricted whole pull refuses it as that worktree's owner,
// not leaving it out as a shared fork it needn't bring.
func TestRestrictedPullOwnerOutOfScope(t *testing.T) {
	s := newScopeScene(t)
	a, b := s.a, s.b
	ctx := context.Background()
	fk, err := a.e.ForkThread(ctx, s.tp, ForkOptions{Author: "ashley", Share: true})
	if err != nil {
		t.Fatal(err)
	}
	w3 := create(t, a.e, CreateOptions{Repo: a.repo}).Worktree.ID
	if _, _, err := a.e.Attach(ctx, w3, fk.Thread.ID); err != nil {
		t.Fatal(err)
	}
	a.push(t)
	if _, err := b.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{s.p}}); err != nil {
		t.Fatal(err)
	}
	b.pull(t)
	if _, _, err := b.e.Attach(ctx, otherProject(t, b).Worktree.ID, fk.Thread.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.e.AppendMessage(ctx, fk.Thread.ID, MessageOptions{Role: RoleUser, Author: "ashley", Text: "more"}); err != nil {
		t.Fatal(err)
	}
	a.push(t)
	_, err = b.e.RemotePull(ctx, "shared", PullOptions{})
	outOfScope(t, err, threadKey(fk.Thread.ID))
}
