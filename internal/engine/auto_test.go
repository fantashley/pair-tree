package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/remote/gcsfake"
	"github.com/fantashley/pair-tree/internal/store"
)

// autoMachine is one machine of an automatic push and pull scene: its
// own PairDB, and a clone of the shared origin adopted as a checkout.
type autoMachine struct {
	t       *testing.T
	e       *Engine
	dir     string // the clone
	wt      string // its adopted worktree
	project string
	now     time.Time
}

// autoScene makes a bare origin with one commit, and two machines, each
// with a clone adopted and the folder remote "shared".
func autoScene(t *testing.T) (a, b *autoMachine, origin, remoteDir string) {
	t.Helper()
	gittest.Setup(t)
	seed := gittest.Init(t)
	seed.Write("README.md", "hello\n", 0o644)
	seed.Commit("first")
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	origin = filepath.Join(base, "origin.git")
	git(t, base, "clone", "-q", "--bare", seed.Dir, origin)
	remoteDir = filepath.Join(base, "remote")
	newMachine := func(name string) *autoMachine {
		dir := filepath.Join(base, name)
		git(t, base, "clone", "-q", origin, dir)
		s, err := store.Open(filepath.Join(base, name+"-pairdb"))
		if err != nil {
			t.Fatal(err)
		}
		m := &autoMachine{t: t, e: New(s), dir: dir, now: time.Now().UTC()}
		m.e.Now = func() time.Time { return m.now }
		m.e.StartAuto = func() error { return m.e.AutoRun(context.Background()) }
		ctx := context.Background()
		if _, err := m.e.RemoteAdd(ctx, "shared", remoteDir); err != nil {
			t.Fatal(err)
		}
		ad, err := m.e.AdoptFolder(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		m.wt, m.project = ad.Worktree.ID, ad.Worktree.Project
		return m
	}
	a, b = newMachine("a"), newMachine("b")
	if a.project != b.project {
		t.Fatalf("the clones are different projects: %s, %s", a.project, b.project)
	}
	return a, b, origin, remoteDir
}

func (m *autoMachine) configure(opts AutoOptions) *AutoMapping {
	m.t.Helper()
	opts.Project, opts.Dir = m.project, m.dir
	if opts.Remote == "" && !opts.Off {
		opts.Remote = "shared"
	}
	am, err := m.e.AutoConfigure(context.Background(), opts)
	if err != nil {
		m.t.Fatal(err)
	}
	return am
}

// change writes a file and commits it.
func (m *autoMachine) change(p, data string) {
	m.t.Helper()
	if err := os.WriteFile(filepath.Join(m.dir, p), []byte(data), 0o644); err != nil {
		m.t.Fatal(err)
	}
	git(m.t, m.dir, "add", "-A")
	git(m.t, m.dir, "commit", "-q", "-m", "change "+p)
}

// sync syncs the clone, which dispatches, and returns its warnings.
func (m *autoMachine) sync() []string {
	m.t.Helper()
	res, err := m.e.Sync(context.Background(), m.dir, SyncOptions{Author: "ashley"})
	if err != nil {
		m.t.Fatal(err)
	}
	return res.Warnings
}

func (m *autoMachine) state() *AutoState {
	m.t.Helper()
	st, err := m.e.autoState(m.project)
	if err != nil {
		m.t.Fatal(err)
	}
	return st
}

func (m *autoMachine) has(wt string) bool {
	_, err := m.e.Worktree(wt)
	return err == nil
}

// remoteGen returns the remote's newest generation.
func remoteGen(t *testing.T, dir string) int {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(dir, "o", "gen"))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(ents)
}

func TestAutoPushAndPullGit(t *testing.T) {
	a, b, _, remoteDir := autoScene(t)
	a.configure(AutoOptions{Push: true, Pull: true})
	b.configure(AutoOptions{Push: true, Pull: true})

	// A sync with nothing moved does nothing.
	a.change("one.txt", "one\n")
	if w := a.sync(); len(w) > 0 {
		t.Fatalf("warnings: %v", w)
	}
	if g := remoteGen(t, remoteDir); g != 0 {
		t.Fatalf("pushed without a code push: generation %d", g)
	}
	// A code push: the next sync pushes the project's history.
	git(t, a.dir, "push", "-q", "origin", "main")
	if w := a.sync(); len(w) > 0 {
		t.Fatalf("warnings: %v", w)
	}
	if g := remoteGen(t, remoteDir); g != 1 {
		data, _ := os.ReadFile(filepath.Join(a.e.s.Root(), "projects", a.project, autoStateFile))
		t.Fatalf("after the code push: %d generations, want 1; state %s", g, data)
	}
	st := a.state()
	if st.Push != nil || st.LastPush == nil || st.LastPush.Outcome != AutoOK || st.LastPush.Gen != 1 {
		t.Fatalf("push state: %+v %+v", st.Push, st.LastPush)
	}
	if st.Pull != nil {
		t.Fatalf("a push requested a pull: %+v", st.Pull)
	}

	// The other machine fetches: its next sync pulls A's history.
	if b.has(a.wt) {
		t.Fatal("B has A's worktree before pulling")
	}
	git(t, b.dir, "fetch", "-q")
	b.sync()
	if !b.has(a.wt) {
		t.Fatalf("B's pull didn't bring A's worktree; state %+v", b.state().LastPull)
	}
	if g := remoteGen(t, remoteDir); g != 1 {
		t.Fatalf("a fetch pushed: %d generations", g)
	}
	// The pull keeps polling through its window.
	st = b.state()
	if st.Pull == nil || st.Pull.Polls != 1 {
		t.Fatalf("pull request after the first pull: %+v", st.Pull)
	}
	for range autoPollDelays {
		b.now = b.now.Add(9 * time.Minute)
		b.sync()
	}
	if st := b.state(); st.Pull != nil {
		t.Fatalf("pull request after its window: %+v", st.Pull)
	}
}

// TestAutoOffByDefault: a project without a mapping costs nothing: no
// Git call (a folder that doesn't exist gives no warning), no state.
func TestAutoOffByDefault(t *testing.T) {
	a, _, _, remoteDir := autoScene(t)
	if w := a.e.AutoDispatch(context.Background(), a.project, "/nonexistent/folder"); w != nil {
		t.Fatalf("warnings: %v", w)
	}
	a.change("one.txt", "one\n")
	git(t, a.dir, "push", "-q", "origin", "main")
	a.sync()
	if g := remoteGen(t, remoteDir); g != 0 {
		t.Fatalf("pushed with no mapping: %d", g)
	}
	if _, err := os.Stat(filepath.Join(a.e.s.Root(), "projects", a.project, autoStateFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state written with no mapping: %v", err)
	}
}

// TestAutoPushOnlyAfterPush: a fetch doesn't push; a pull switch off
// doesn't pull.
func TestAutoDirections(t *testing.T) {
	a, b, _, remoteDir := autoScene(t)
	a.configure(AutoOptions{Push: true})
	b.configure(AutoOptions{Push: true})
	a.change("one.txt", "one\n")
	git(t, a.dir, "push", "-q", "origin", "main")
	a.sync()
	if g := remoteGen(t, remoteDir); g != 1 {
		t.Fatalf("generations %d, want 1", g)
	}
	git(t, b.dir, "fetch", "-q")
	b.sync()
	if b.has(a.wt) {
		t.Fatal("B pulled with its pull switch off")
	}
	if g := remoteGen(t, remoteDir); g != 1 {
		t.Fatalf("B's fetch pushed: %d generations", g)
	}
	if st := b.state(); st.Push != nil || st.Pull != nil {
		t.Fatalf("B requested transfers after a fetch: %+v %+v", st.Push, st.Pull)
	}
}

// TestAutoRemoteAheadPullsFirst: a push refused because the remote is
// ahead pulls (with the pull switch on) and pushes again; with it off,
// the failure is a warning, given once.
func TestAutoRemoteAhead(t *testing.T) {
	a, b, _, remoteDir := autoScene(t)
	a.configure(AutoOptions{Push: true})
	b.configure(AutoOptions{Push: true, Pull: true})
	a.change("one.txt", "one\n")
	git(t, a.dir, "push", "-q", "origin", "main")
	a.sync()
	// B pushes code on top: its history push meets A's generation.
	git(t, b.dir, "pull", "-q", "--no-rebase", "origin", "main")
	b.change("two.txt", "two\n")
	git(t, b.dir, "push", "-q", "origin", "main")
	if w := b.sync(); len(w) > 0 {
		t.Fatalf("warnings: %v", w)
	}
	if g := remoteGen(t, remoteDir); g != 2 {
		t.Fatalf("generations %d, want 2 (B pulled, then pushed)", g)
	}
	// A, push only: its next push is refused, reported once.
	git(t, a.dir, "pull", "-q", "--no-rebase", "origin", "main")
	a.change("three.txt", "three\n")
	git(t, a.dir, "push", "-q", "origin", "main")
	a.sync()
	st := a.state()
	if st.LastPush == nil || st.LastPush.Outcome != AutoFailed || !strings.Contains(st.LastPush.Message, "pull") {
		t.Fatalf("A's push: %+v", st.LastPush)
	}
	if st.Push != nil {
		t.Fatalf("a failure needing the person stays requested: %+v", st.Push)
	}
	w := a.sync()
	if len(w) != 1 || !strings.Contains(w[0], "automatic push") {
		t.Fatalf("warnings %v, want the failure once", w)
	}
	if w := a.sync(); len(w) != 0 {
		t.Fatalf("the failure reported again: %v", w)
	}
}

// TestAutoClassify checks the reflog reading: positions tell repeated
// same-second entries apart, a reflog that doesn't continue from the
// anchor is a gap, and a move nothing explains is a gap once old.
func TestAutoClassify(t *testing.T) {
	e := &Engine{Now: time.Now}
	now := time.Now().UTC().Truncate(time.Second)
	old := now.Add(-time.Hour)
	ref := "refs/remotes/origin/main"
	A, B := strings.Repeat("a", 40), strings.Repeat("b", 40)
	zero := strings.Repeat("0", 40)
	fetchBA := gitx.RefLogEntry{Old: B, New: A, Time: old, Message: "fetch: forced-update"}
	pushAB := gitx.RefLogEntry{Old: A, New: B, Time: old, Message: "update by push"}
	created := gitx.RefLogEntry{Old: zero, New: B, Time: old.Add(-time.Hour), Message: "fetch: storing head"}
	cur := &AutoCursor{Refs: map[string]RefAnchor{ref: {Tip: A, Count: 2, Entry: &fetchBA}}}
	obs := func(tip string, logs ...gitx.RefLogEntry) *autoObservation {
		return &autoObservation{refs: map[string]string{ref: tip}, logs: map[string][]gitx.RefLogEntry{ref: logs}}
	}
	// B → A (cursor), then A → B by push and B → A by fetch in the same
	// second: the tip and the newest entry are as before, but the reflog
	// is two longer.
	mv := e.classify(context.Background(), cur, obs(A, fetchBA, pushAB, fetchBA, created), "")
	if len(mv.push) != 1 || len(mv.pull) != 1 || len(mv.gaps) != 0 {
		t.Fatalf("round trip: %+v", mv)
	}
	// Unchanged.
	if mv := e.classify(context.Background(), cur, obs(A, fetchBA, created), ""); len(mv.push)+len(mv.pull)+len(mv.gaps) != 0 {
		t.Fatalf("unchanged: %+v", mv)
	}
	// Expired: the anchor isn't where it should be.
	if mv := e.classify(context.Background(), cur, obs(B, pushAB, fetchBA), ""); len(mv.gaps) != 1 || len(mv.push) != 0 {
		t.Fatalf("expired: %+v", mv)
	}
	// A move nothing explains: young, it waits; old, a gap.
	manual := gitx.RefLogEntry{Old: A, New: B, Time: now, Message: "update-ref"}
	if mv := e.classify(context.Background(), cur, obs(B, manual, fetchBA, created), ""); !mv.young || len(mv.gaps) != 0 {
		t.Fatalf("young: %+v", mv)
	}
	manual.Time = old
	if mv := e.classify(context.Background(), cur, obs(B, manual, fetchBA, created), ""); mv.young || len(mv.gaps) != 1 || len(mv.push)+len(mv.pull) != 0 {
		t.Fatalf("old unexplained: %+v", mv)
	}
	// A new ref, pushed: its whole reflog, from its creation.
	cur2 := &AutoCursor{Refs: map[string]RefAnchor{}}
	pushNew := gitx.RefLogEntry{Old: zero, New: B, Time: old, Message: "update by push"}
	if mv := e.classify(context.Background(), cur2, obs(B, pushNew), ""); len(mv.push) != 1 {
		t.Fatalf("new ref: %+v", mv)
	}
	// A new ref whose reflog doesn't start at its creation: a gap.
	if mv := e.classify(context.Background(), cur2, obs(B, pushAB), ""); len(mv.gaps) != 1 || len(mv.push) != 0 {
		t.Fatalf("new ref, reflog started late: %+v", mv)
	}
	// Entries without old values (reftables): a gap.
	noOld := pushNew
	noOld.Old = ""
	if mv := e.classify(context.Background(), cur2, obs(B, noOld), ""); len(mv.gaps) != 1 || len(mv.push) != 0 {
		t.Fatalf("no old values: %+v", mv)
	}
}

// TestAutoRoundTrip: a ref pushed and then fetched back to where it was
// between two looks leaves its tip as it was, but its reflog longer: the
// signature notices, and both moves are acted on.
func TestAutoRoundTrip(t *testing.T) {
	a, _, origin, remoteDir := autoScene(t)
	a.configure(AutoOptions{Push: true, Pull: true})
	before := git(t, a.dir, "rev-parse", "refs/remotes/origin/main")
	a.change("one.txt", "one\n")
	git(t, a.dir, "push", "-q", "origin", "main")
	// The origin's main goes back; the fetch follows it.
	git(t, origin, "update-ref", "refs/heads/main", before)
	git(t, a.dir, "fetch", "-q", "origin", "+refs/heads/main:refs/remotes/origin/main")
	if got := git(t, a.dir, "rev-parse", "refs/remotes/origin/main"); got != before {
		t.Fatalf("origin/main is %s, want %s", got, before)
	}
	a.sync()
	st := a.state()
	if st.LastPush == nil || st.LastPush.Outcome != AutoOK || st.LastPull == nil || st.LastPull.Outcome != AutoOK {
		t.Fatalf("round trip: push %+v, pull %+v, gaps %+v", st.LastPush, st.LastPull, st.Gaps)
	}
	if g := remoteGen(t, remoteDir); g != 1 {
		t.Fatalf("generations %d, want 1", g)
	}
}

// TestAutoJJ: in jj-colocated clones, jj's pushes and fetches (whose
// reflog entries all say "export from jj") are told apart by jj's
// operation log.
func TestAutoJJ(t *testing.T) {
	a, b, _, remoteDir := autoScene(t)
	gittest.RequireJJ(t)
	for _, m := range []*autoMachine{a, b} {
		gittest.JJ(t, m.dir, "git", "init", "--colocate")
		gittest.JJ(t, m.dir, "bookmark", "track", "main", "--remote", "origin")
		m.configure(AutoOptions{Push: true, Pull: true})
	}
	jjPush := func(m *autoMachine, p string) {
		t.Helper()
		// On top of main as last fetched, so the bookmark moves forward
		// (jj leaves the working copy where it was on a fetch).
		gittest.JJ(t, m.dir, "new", "main")
		if err := os.WriteFile(filepath.Join(m.dir, p), []byte(p+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gittest.JJ(t, m.dir, "commit", "-m", "add "+p)
		gittest.JJ(t, m.dir, "bookmark", "set", "main", "-r", "@-")
		gittest.JJ(t, m.dir, "git", "push")
	}
	jjPush(a, "one.txt")
	if w := a.sync(); len(w) > 0 {
		t.Fatalf("warnings: %v", w)
	}
	st := a.state()
	if g := remoteGen(t, remoteDir); g != 1 || st.LastPush == nil || st.LastPush.Outcome != AutoOK {
		t.Fatalf("after jj git push: %d generations; push %+v, gaps %+v", g, st.LastPush, st.Gaps)
	}
	if st.Pull != nil {
		t.Fatalf("jj git push requested a pull: %+v", st.Pull)
	}
	// B fetches with jj: a pull, not a push.
	gittest.JJ(t, b.dir, "git", "fetch")
	b.sync()
	st = b.state()
	if !b.has(a.wt) || st.LastPush != nil {
		t.Fatalf("after jj git fetch: has A's worktree %v; push %+v, pull %+v, gaps %+v", b.has(a.wt), st.LastPush, st.LastPull, st.Gaps)
	}
	if g := remoteGen(t, remoteDir); g != 1 {
		t.Fatalf("a jj fetch pushed: %d generations", g)
	}
	// An operation that moved no bookmark (a push with nothing to push)
	// explains nothing; a later push is still tied to its own operation.
	gittest.JJ(t, a.dir, "git", "push")
	jjPush(a, "two.txt")
	a.sync()
	if st := a.state(); st.LastPush == nil || st.LastPush.Gen != 2 || len(st.Gaps) != 0 {
		t.Fatalf("second push: %+v, gaps %+v", st.LastPush, st.Gaps)
	}
	// B pushes; A pushes only a tag, then fetches B's bookmark: one
	// interval holds a push operation and a fetch, but only the fetch
	// moved a remote bookmark, so A pulls and doesn't push.
	gittest.JJ(t, b.dir, "git", "fetch")
	jjPush(b, "three.txt")
	b.sync()
	if g := remoteGen(t, remoteDir); g != 3 {
		t.Fatalf("after B's push: %d generations, want 3", g)
	}
	gittest.JJ(t, a.dir, "tag", "set", "v1", "-r", "@-")
	gittest.JJ(t, a.dir, "git", "push", "--tag", "v1")
	gittest.JJ(t, a.dir, "git", "fetch")
	a.sync()
	st = a.state()
	if !a.has(b.wt) || st.LastPull == nil || st.LastPull.Outcome != AutoOK {
		t.Fatalf("A after the fetch: has B's worktree %v, pull %+v, gaps %+v", a.has(b.wt), st.LastPull, st.Gaps)
	}
	if st.LastPush.Gen != 2 || st.Push != nil {
		t.Fatalf("a tag push and a fetch pushed: %+v %+v", st.LastPush, st.Push)
	}
}

// pushCode commits a file in m's clone and pushes it to the origin,
// after bringing the clone up to date.
func (m *autoMachine) pushCode(p string) {
	m.t.Helper()
	git(m.t, m.dir, "pull", "-q", "--no-rebase", "origin", "main")
	m.change(p, p+"\n")
	git(m.t, m.dir, "push", "-q", "origin", "main")
}

// run runs the worker, as a dispatch would have started it.
func (m *autoMachine) run() error {
	return m.e.AutoRun(context.Background())
}

// TestAutoConsent: an observation made under a mapping since replaced
// is only a baseline, and a request whose mapping was replaced or turned
// off is dropped, publishing nothing.
func TestAutoConsent(t *testing.T) {
	a, _, _, remoteDir := autoScene(t)
	a.configure(AutoOptions{Push: true})
	start := a.e.StartAuto
	a.e.StartAuto = nil // dispatches ask, nothing runs
	a.pushCode("one.txt")
	a.sync()
	if st := a.state(); len(st.Inspect) != 1 {
		t.Fatalf("inspection not requested: %+v", st.Inspect)
	}
	// The mapping is replaced before the worker looks: what it sees is a
	// baseline under the new one.
	m2 := a.configure(AutoOptions{Push: true})
	if err := a.run(); err != nil {
		t.Fatal(err)
	}
	st := a.state()
	if g := remoteGen(t, remoteDir); g != 0 || st.Push != nil {
		t.Fatalf("a move seen under the old mapping pushed: %d generations, request %+v", g, st.Push)
	}
	for _, c := range st.Repos {
		if c.Mapping != m2.ID {
			t.Fatalf("cursor under %s, want %s", c.Mapping, m2.ID)
		}
	}
	// A request claimed, then the mapping turned off: dropped.
	a.pushCode("two.txt")
	a.sync()
	a.e.step = func(name string) error {
		if name == "auto-claim" {
			return errors.New("crash")
		}
		return nil
	}
	if err := a.run(); err == nil {
		t.Fatal("the worker didn't stop at auto-claim")
	}
	a.e.step = nil
	if st := a.state(); st.Push == nil || st.Push.Claimed == nil {
		t.Fatalf("claimed request: %+v", st.Push)
	}
	a.configure(AutoOptions{Off: true})
	a.e.StartAuto = start
	if err := a.run(); err != nil {
		t.Fatal(err)
	}
	if g := remoteGen(t, remoteDir); g != 0 {
		t.Fatalf("pushed after the mapping was turned off: %d generations", g)
	}
	if st := a.state(); st.Push != nil {
		t.Fatalf("stale request kept: %+v", st.Push)
	}
}

// TestAutoInterrupted interrupts the worker at each of its steps: the
// next worker finishes the work.
func TestAutoInterrupted(t *testing.T) {
	for _, step := range []string{"auto-inspect", "auto-claim", "auto-record"} {
		t.Run(step, func(t *testing.T) {
			a, _, _, remoteDir := autoScene(t)
			a.configure(AutoOptions{Push: true})
			a.pushCode("one.txt")
			a.e.step = func(name string) error {
				if name == step {
					return errors.New("crash")
				}
				return nil
			}
			a.sync() // the dispatch's worker stops
			a.e.step = nil
			if err := a.run(); err != nil {
				t.Fatal(err)
			}
			st := a.state()
			if g := remoteGen(t, remoteDir); g != 1 || st.Push != nil || st.LastPush == nil || st.LastPush.Outcome != AutoOK {
				t.Fatalf("after the rerun: %d generations, request %+v, last %+v", g, st.Push, st.LastPush)
			}
		})
	}
}

// TestAutoIntents: an automatic push finishes only its own interrupted
// push; an automatic pull none.
func TestAutoIntents(t *testing.T) {
	a, b, _, remoteDir := autoScene(t)
	a.configure(AutoOptions{Push: true, Pull: true})
	// A's own automatic push, interrupted after its intent: the request
	// stays claimed, and the next worker finishes that intent.
	a.pushCode("one.txt")
	a.e.step = func(name string) error {
		if name == "remote-push-intent" {
			return errors.New("crash")
		}
		return nil
	}
	a.sync()
	a.e.step = nil
	if g := remoteGen(t, remoteDir); g != 0 {
		t.Fatalf("generations %d before the rerun", g)
	}
	if err := a.run(); err != nil {
		t.Fatal(err)
	}
	if st := a.state(); remoteGen(t, remoteDir) != 1 || st.LastPush == nil || st.LastPush.Outcome != AutoOK {
		t.Fatalf("own intent: %+v", st.LastPush)
	}
	// A manual push interrupted after its intent: an automatic push
	// fails on it, an automatic pull is skipped, and both publish
	// nothing.
	a.change("two.txt", "two\n")
	a.sync()
	a.e.step = func(name string) error {
		if name == "remote-push-intent" {
			return errors.New("crash")
		}
		return nil
	}
	if _, err := a.e.RemotePush(context.Background(), "shared", PushOptions{}); err == nil {
		t.Fatal("the manual push didn't stop")
	}
	a.e.step = nil
	b.configure(AutoOptions{Push: true, Pull: true}) // the remote is ahead of B
	b.pushCode("three.txt")
	b.sync()
	if g := remoteGen(t, remoteDir); g != 2 {
		t.Fatalf("B's push: %d generations, want 2", g)
	}
	git(t, a.dir, "fetch", "-q")
	a.sync()
	st := a.state()
	if st.LastPull == nil || st.LastPull.Outcome != AutoSkipped || !strings.Contains(st.LastPull.Message, "interrupted push") {
		t.Fatalf("automatic pull with a manual intent: %+v", st.LastPull)
	}
	a.pushCode("four.txt")
	a.sync()
	st = a.state()
	if st.LastPush == nil || st.LastPush.Outcome != AutoFailed || !strings.Contains(st.LastPush.Message, "interrupted push") {
		t.Fatalf("automatic push with a manual intent: %+v", st.LastPush)
	}
	if g := remoteGen(t, remoteDir); g != 2 {
		t.Fatalf("published another push's intent: %d generations", g)
	}
}

// TestAutoScope: an automatic pull brings in its project's history only
// (a selection), leaving another project's on the remote, unless the
// mapping allows everything.
func TestAutoScope(t *testing.T) {
	a, b, _, _ := autoScene(t)
	a.configure(AutoOptions{Pull: true})
	other := gittest.Init(t)
	other.Write("x.txt", "x\n", 0o644)
	other.Commit("x")
	ow := create(t, b.e, CreateOptions{Repo: other.Dir})
	b.pushCode("one.txt")
	if _, err := b.e.RemotePush(context.Background(), "shared", PushOptions{}); err != nil {
		t.Fatal(err)
	}
	git(t, a.dir, "fetch", "-q")
	a.sync()
	st := a.state()
	if a.has(ow.Worktree.ID) || !a.has(b.wt) || st.LastPull == nil || st.LastPull.Outcome != AutoOK {
		t.Fatalf("scoped pull: has the other project %v, its own %v, %+v", a.has(ow.Worktree.ID), a.has(b.wt), st.LastPull)
	}
	a.configure(AutoOptions{Pull: true, PullAll: true})
	b.pushCode("two.txt")
	git(t, a.dir, "fetch", "-q")
	a.sync()
	if st := a.state(); !a.has(ow.Worktree.ID) || !a.has(b.wt) {
		t.Fatalf("--pull-all: %+v", st.LastPull)
	}
}

// TestAutoSharedRemote: on a remote another project's history is pushed
// to, an automatic push of this project isn't refused for it, and an
// automatic pull leaves it there; this project's own new history is
// pulled first when the push meets it.
func TestAutoSharedRemote(t *testing.T) {
	a, b, _, remoteDir := autoScene(t)
	ctx := context.Background()
	a.configure(AutoOptions{Push: true, Pull: true})
	other := gittest.Init(t)
	other.Write("x.txt", "x\n", 0o644)
	other.Commit("x")
	other.Git("remote", "add", "origin", "https://example.com/team/x.git")
	ow := create(t, b.e, CreateOptions{Repo: other.Dir})
	if _, err := b.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Projects: []string{ow.Worktree.Project}}}); err != nil {
		t.Fatal(err)
	}
	a.pushCode("one.txt")
	if w := a.sync(); len(w) > 0 {
		t.Fatalf("warnings: %v", w)
	}
	st := a.state()
	if st.LastPush == nil || st.LastPush.Outcome != AutoOK || a.has(ow.Worktree.ID) {
		t.Fatalf("push beside another project: %+v, has it %v", st.LastPush, a.has(ow.Worktree.ID))
	}
	if g := remoteGen(t, remoteDir); g != 2 {
		t.Fatalf("generations %d, want 2", g)
	}
	// b pushes this project's history; a's next push pulls it (the
	// project only) and pushes again.
	if _, err := b.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Projects: []string{b.project}}}); !errors.Is(err, ErrRemoteAhead) {
		t.Fatalf("b's push behind a's: %v", err)
	}
	if _, err := b.e.RemotePull(ctx, "shared", PullOptions{Select: PushSelection{Projects: []string{b.project}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Projects: []string{b.project}}}); err != nil {
		t.Fatal(err)
	}
	a.pushCode("two.txt")
	if w := a.sync(); len(w) > 0 {
		t.Fatalf("warnings: %v", w)
	}
	st = a.state()
	if st.LastPush == nil || st.LastPush.Outcome != AutoOK || !a.has(b.wt) || a.has(ow.Worktree.ID) {
		t.Fatalf("push after b's: %+v, has b's %v, the other %v", st.LastPush, a.has(b.wt), a.has(ow.Worktree.ID))
	}
}

// TestAutoBusy: a transfer that can't take the guard is skipped and
// retried later; a worker already running makes another return at once.
func TestAutoBusy(t *testing.T) {
	a, b, _, _ := autoScene(t)
	a.configure(AutoOptions{Pull: true})
	b.configure(AutoOptions{Push: true})
	b.pushCode("one.txt")
	b.sync()
	other, err := store.Open(a.e.s.Root())
	if err != nil {
		t.Fatal(err)
	}
	held, err := other.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	git(t, a.dir, "fetch", "-q")
	a.sync()
	st := a.state()
	if st.LastPull == nil || st.LastPull.Outcome != AutoSkipped || st.Pull == nil || st.Pull.Attempts != 1 || !st.Pull.Next.After(a.now) {
		t.Fatalf("busy pull: %+v, request %+v", st.LastPull, st.Pull)
	}
	held.Release()
	// Not due yet: nothing happens.
	a.sync()
	if a.has(b.wt) {
		t.Fatal("pulled before the retry was due")
	}
	// Another worker holds the lock: this one returns, doing nothing.
	a.now = a.now.Add(2 * time.Minute)
	unlock, err := other.LockAuto(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.run(); err != nil {
		t.Fatal(err)
	}
	if a.has(b.wt) {
		t.Fatal("a second worker ran")
	}
	unlock()
	a.sync()
	if !a.has(b.wt) {
		t.Fatalf("the retry didn't pull: %+v", a.state().LastPull)
	}
}

// TestAutoJournalRecovered: an automatic pull that died after writing its
// journal is finished by the next command that takes locks; a manual
// pull's journal still refuses.
func TestAutoJournalRecovered(t *testing.T) {
	a, b, _, _ := autoScene(t)
	a.configure(AutoOptions{Pull: true})
	b.configure(AutoOptions{Push: true})
	b.pushCode("one.txt")
	b.sync()
	git(t, a.dir, "fetch", "-q")
	a.e.step = func(name string) error {
		if name == "remote-pull-journal" {
			return errors.New("crash")
		}
		return nil
	}
	a.sync()
	a.e.step = nil
	if _, err := os.Stat(a.e.s.PullPendingPath()); err != nil {
		t.Fatalf("no journal left: %v", err)
	}
	// A plain sync (as a hook's) finishes it instead of refusing.
	other := New(mustOpen(t, a.e.s.Root()))
	if _, err := other.Sync(context.Background(), a.dir, SyncOptions{Author: "ashley"}); err != nil {
		t.Fatalf("sync with an automatic journal: %v", err)
	}
	if !other.has(b.wt) {
		t.Fatal("the journal wasn't finished")
	}
	// A manual pull's journal refuses as before.
	b.pushCode("two.txt")
	b.sync()
	a.e.step = func(name string) error {
		if name == "remote-pull-journal" {
			return errors.New("crash")
		}
		return nil
	}
	if _, err := a.e.RemotePull(context.Background(), "shared", PullOptions{}); err == nil {
		t.Fatal("the manual pull didn't stop")
	}
	a.e.step = nil
	if _, err := other.Sync(context.Background(), a.dir, SyncOptions{Author: "ashley"}); !errors.Is(err, store.ErrPullPending) {
		t.Fatalf("sync with a manual journal: %v", err)
	}
}

func mustOpen(t *testing.T, root string) *store.Store {
	t.Helper()
	s, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (e *Engine) has(wt string) bool {
	_, err := e.Worktree(wt)
	return err == nil
}

// TestAutoGCS: the same over a GCS remote (the fake).
func TestAutoGCS(t *testing.T) {
	a, b, _, _ := autoScene(t)
	srv := gcsfake.New(t)
	for _, m := range []*autoMachine{a, b} {
		ctx := context.Background()
		if err := m.e.RemoteRemove(ctx, "shared"); err != nil {
			t.Fatal(err)
		}
		useGCSFake(m.e, srv)
		if _, err := m.e.RemoteAdd(ctx, "shared", "gs://"+gcsTestBucket+"/auto"); err != nil {
			t.Fatal(err)
		}
		m.configure(AutoOptions{Push: true, Pull: true})
	}
	a.pushCode("one.txt")
	a.sync()
	if st := a.state(); st.LastPush == nil || st.LastPush.Outcome != AutoOK || st.LastPush.Gen != 1 {
		t.Fatalf("push to GCS: %+v", st.LastPush)
	}
	git(t, b.dir, "fetch", "-q")
	b.sync()
	if !b.has(a.wt) {
		t.Fatalf("pull from GCS: %+v", b.state().LastPull)
	}
}

// crashAt makes m's engine stop at step name.
func (m *autoMachine) crashAt(name string) {
	m.e.step = func(s string) error {
		if s == name {
			return errors.New("crash")
		}
		return nil
	}
}

// TestAutoGCRecoversJournal: gc, which takes the guard exclusive first,
// finishes an automatic pull's journal too.
func TestAutoGCRecoversJournal(t *testing.T) {
	a, b, _, _ := autoScene(t)
	a.configure(AutoOptions{Pull: true})
	b.configure(AutoOptions{Push: true})
	b.pushCode("one.txt")
	b.sync()
	git(t, a.dir, "fetch", "-q")
	a.crashAt("remote-pull-journal")
	a.sync()
	a.e.step = nil
	other := New(mustOpen(t, a.e.s.Root()))
	if _, err := other.GC(context.Background(), GCOptions{}); err != nil {
		t.Fatalf("gc with an automatic journal: %v", err)
	}
	if !other.has(b.wt) {
		t.Fatal("gc didn't finish the journal")
	}
}

// TestAutoPullLeavesManualJournal: an automatic pull never applies a
// manual pull's journal: it is skipped, and the journal stays.
func TestAutoPullLeavesManualJournal(t *testing.T) {
	a, b, _, _ := autoScene(t)
	a.configure(AutoOptions{Pull: true})
	b.configure(AutoOptions{Push: true})
	b.pushCode("one.txt")
	b.sync()
	start := a.e.StartAuto
	a.e.StartAuto = nil
	git(t, a.dir, "fetch", "-q")
	a.sync() // the inspection is requested
	a.crashAt("remote-pull-journal")
	if _, err := a.e.RemotePull(context.Background(), "shared", PullOptions{}); err == nil {
		t.Fatal("the manual pull didn't stop")
	}
	a.e.step = nil
	a.e.StartAuto = start
	if err := a.run(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a.e.s.PullPendingPath()); err != nil {
		t.Fatalf("the manual journal is gone: %v", err)
	}
	if a.has(b.wt) {
		t.Fatal("the automatic pull applied the manual journal")
	}
	if st := a.state(); st.LastPull == nil || st.LastPull.Outcome != AutoSkipped {
		t.Fatalf("automatic pull: %+v", st.LastPull)
	}
}

// TestAutoFilterChange: an inspection made under a mapping watching one
// Git remote isn't the baseline of one watching all: the new mapping's
// first look is, so an old push to the other remote publishes nothing.
func TestAutoFilterChange(t *testing.T) {
	a, _, origin, remoteDir := autoScene(t)
	backup := filepath.Join(filepath.Dir(origin), "backup.git")
	git(t, a.dir, "init", "-q", "--bare", backup)
	git(t, a.dir, "remote", "add", "backup", backup)
	a.change("one.txt", "one\n")
	git(t, a.dir, "push", "-q", "backup", "HEAD:refs/heads/main") // before any consent
	a.configure(AutoOptions{Push: true, GitRemotes: []string{"origin"}})
	start := a.e.StartAuto
	a.e.StartAuto = nil
	// The origin moves (a fetch of a new branch): an inspection under the
	// origin-only mapping is requested.
	git(t, origin, "branch", "other", "main")
	git(t, a.dir, "fetch", "-q", "origin")
	a.sync()
	// Reconfigured from outside the clone (no baseline) to watch all.
	opts := AutoOptions{Project: a.project, Remote: "shared", Push: true}
	if _, err := a.e.AutoConfigure(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	a.e.StartAuto = start
	if err := a.run(); err != nil {
		t.Fatal(err)
	}
	a.sync()
	if err := a.run(); err != nil {
		t.Fatal(err)
	}
	if g := remoteGen(t, remoteDir); g != 0 {
		t.Fatalf("a push from before the consent published: %d generations; state %+v", g, a.state().LastPush)
	}
}

// TestAutoReflogGap: a move made with reflogs off breaks the chain the
// cursor anchors: the next push's entry doesn't continue from the
// anchor's tip, so it is a gap, not a push.
func TestAutoReflogGap(t *testing.T) {
	a, _, _, remoteDir := autoScene(t)
	a.configure(AutoOptions{Push: true})
	a.change("one.txt", "one\n")
	b := git(t, a.dir, "rev-parse", "HEAD")
	git(t, a.dir, "-c", "core.logAllRefUpdates=false", "update-ref", "refs/remotes/origin/main", b)
	a.change("two.txt", "two\n")
	git(t, a.dir, "push", "-q", "origin", "main")
	a.sync()
	st := a.state()
	if g := remoteGen(t, remoteDir); g != 0 || len(st.Gaps) != 1 {
		t.Fatalf("a broken chain: %d generations, gaps %+v, push %+v", g, st.Gaps, st.LastPush)
	}
}

// TestAutoStaleBeforeOpen: a request whose remote was replaced is
// dropped before the new remote is contacted.
func TestAutoStaleBeforeOpen(t *testing.T) {
	a, _, _, _ := autoScene(t)
	a.configure(AutoOptions{Push: true})
	a.pushCode("one.txt")
	a.crashAt("auto-claim")
	a.sync()
	a.e.step = nil
	if st := a.state(); st.Push == nil || st.Push.Claimed == nil {
		t.Fatalf("claimed request: %+v", st.Push)
	}
	ctx := context.Background()
	if err := a.e.RemoteRemove(ctx, "shared"); err != nil {
		t.Fatal(err)
	}
	srv := gcsfake.New(t)
	useGCSFake(a.e, srv)
	if _, err := a.e.RemoteAdd(ctx, "shared", "gs://"+gcsTestBucket+"/other"); err != nil {
		t.Fatal(err)
	}
	before := 0
	for _, op := range []gcsfake.Op{gcsfake.OpUpload, gcsfake.OpStat, gcsfake.OpMedia, gcsfake.OpList} {
		before += srv.Count(op)
	}
	// The mapping's remote is no longer what it was set up for: the
	// request is dropped without a call.
	if _, err := a.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Projects: []string{a.project}}, Auto: &AutoConsent{
		Project: a.project, Mapping: a.state().Push.Mapping, Check: func() error {
			m, err := a.e.AutoMappingOf(a.project)
			if err != nil {
				return err
			}
			if why := a.e.AutoUsable(m); why != "" {
				return fmt.Errorf("%w: %s", ErrAutoStale, why)
			}
			return nil
		},
	}}); !errors.Is(err, ErrAutoStale) {
		t.Fatalf("push: %v", err)
	}
	if err := a.run(); err != nil {
		t.Fatal(err)
	}
	after := 0
	for _, op := range []gcsfake.Op{gcsfake.OpUpload, gcsfake.OpStat, gcsfake.OpMedia, gcsfake.OpList} {
		after += srv.Count(op)
	}
	if after != before {
		t.Fatalf("the replaced remote was contacted: %d calls", after-before)
	}
	if st := a.state(); st.Push != nil {
		t.Fatalf("stale request kept: %+v", st.Push)
	}
}

// TestAutoJJRepeatedPair: jj pushes main from A to B, then fetches it
// back to A and again to B: two transitions from A to B, one a push and
// one a fetch, each matched to its own operation in order.
func TestAutoJJRepeatedPair(t *testing.T) {
	a, _, origin, remoteDir := autoScene(t)
	gittest.RequireJJ(t)
	gittest.JJ(t, a.dir, "git", "init", "--colocate")
	gittest.JJ(t, a.dir, "bookmark", "track", "main", "--remote", "origin")
	a.configure(AutoOptions{Push: true, Pull: true})
	start := a.e.StartAuto
	a.e.StartAuto = nil
	commitA := git(t, origin, "rev-parse", "refs/heads/main")
	if err := os.WriteFile(filepath.Join(a.dir, "one.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.JJ(t, a.dir, "commit", "-m", "one")
	gittest.JJ(t, a.dir, "bookmark", "set", "main", "-r", "@-")
	gittest.JJ(t, a.dir, "git", "push")
	commitB := git(t, origin, "rev-parse", "refs/heads/main")
	git(t, origin, "update-ref", "refs/heads/main", commitA)
	gittest.JJ(t, a.dir, "git", "fetch")
	git(t, origin, "update-ref", "refs/heads/main", commitB)
	gittest.JJ(t, a.dir, "git", "fetch")
	a.e.StartAuto = start
	a.sync()
	st := a.state()
	if st.LastPush == nil || st.LastPush.Outcome != AutoOK || st.LastPull == nil || len(st.Gaps) != 0 {
		t.Fatalf("push %+v, pull %+v, gaps %+v", st.LastPush, st.LastPull, st.Gaps)
	}
	if g := remoteGen(t, remoteDir); g != 1 {
		t.Fatalf("generations %d, want 1", g)
	}
}

// TestAutoJJNewBookmark: jj pushing a bookmark the remote didn't have
// creates its tracking ref (old value zeros), tied to the push.
func TestAutoJJNewBookmark(t *testing.T) {
	a, _, _, remoteDir := autoScene(t)
	gittest.RequireJJ(t)
	gittest.JJ(t, a.dir, "git", "init", "--colocate")
	a.configure(AutoOptions{Push: true})
	if err := os.WriteFile(filepath.Join(a.dir, "topic.txt"), []byte("topic\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.JJ(t, a.dir, "commit", "-m", "topic")
	gittest.JJ(t, a.dir, "bookmark", "create", "topic", "-r", "@-")
	gittest.JJ(t, a.dir, "git", "push", "--bookmark", "topic")
	a.sync()
	st := a.state()
	if g := remoteGen(t, remoteDir); g != 1 || len(st.Gaps) != 0 {
		t.Fatalf("a new bookmark's push: %d generations, push %+v, gaps %+v", g, st.LastPush, st.Gaps)
	}
}

// TestAutoReftable: a reftable reflog gives no old values, so no move
// can be proved continuous: a push is a gap, and nothing is published.
func TestAutoReftable(t *testing.T) {
	a, _, origin, remoteDir := autoScene(t)
	dir := filepath.Join(filepath.Dir(origin), "reftable")
	if out, err := exec.Command("git", "clone", "-q", "--ref-format=reftable", origin, dir).CombinedOutput(); err != nil {
		t.Skipf("git can't clone with reftables: %v\n%s", err, out)
	}
	ad, err := a.e.AdoptFolder(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	a.dir = dir
	if ad.Worktree.Project != a.project {
		t.Fatalf("project %s, want %s", ad.Worktree.Project, a.project)
	}
	a.configure(AutoOptions{Push: true})
	a.change("one.txt", "one\n")
	git(t, dir, "push", "-q", "origin", "main")
	a.sync()
	st := a.state()
	if g := remoteGen(t, remoteDir); g != 0 || len(st.Gaps) != 1 || !strings.Contains(st.Gaps[0].Why, "reftable") {
		t.Fatalf("reftable push: %d generations, gaps %+v", g, st.Gaps)
	}
}

// TestAutoInspectNewerRequest: a sync that asks, while the worker looks,
// for a state the look didn't see keeps its request: the worker looks
// again.
func TestAutoInspectNewerRequest(t *testing.T) {
	a, _, _, _ := autoScene(t)
	a.configure(AutoOptions{Push: true})
	a.pushCode("one.txt")
	looks := 0
	a.e.step = func(name string) error {
		if name != "auto-inspect" {
			return nil
		}
		looks++
		if looks > 1 {
			return nil
		}
		return a.e.updateAutoState(context.Background(), a.project, func(_ *AutoMapping, st *AutoState) (bool, error) {
			for _, i := range st.Inspect {
				i.Signature = "newer"
			}
			return true, nil
		})
	}
	a.sync()
	a.e.step = nil
	if st := a.state(); looks != 2 || len(st.Inspect) != 0 || len(st.Repos) != 1 {
		t.Fatalf("%d looks; inspect %+v, repos %+v", looks, st.Inspect, st.Repos)
	}
}

// TestAutoInspectGoneFolder: a request whose folder is gone, unchanged
// since the worker read it, is dropped.
func TestAutoInspectGoneFolder(t *testing.T) {
	a, _, _, _ := autoScene(t)
	a.configure(AutoOptions{Push: true})
	gone := filepath.Join(t.TempDir(), "gone")
	err := a.e.updateAutoState(context.Background(), a.project, func(_ *AutoMapping, st *AutoState) (bool, error) {
		common, err := gitCommonDir(a.dir)
		if err != nil {
			return false, err
		}
		m, err := a.e.AutoMappingOf(a.project)
		if err != nil {
			return false, err
		}
		st.Inspect = map[string]*AutoInspect{common: {Dir: gone, Signature: "s", Mapping: m.ID, Asked: a.e.now()}}
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.run(); err != nil {
		t.Fatal(err)
	}
	if st := a.state(); len(st.Inspect) != 0 {
		t.Fatalf("request kept: %+v", st.Inspect)
	}
}

// TestAutoStaleAfterRefusedPush: a push refused because the remote is
// ahead pulls with the pull switch on; when the mapping changes between
// the refusal and that pull (the pull switch turned off, or automatic
// transfers off altogether), the request is dropped as stale, recording
// no failure, and a request made meanwhile stands.
func TestAutoStaleAfterRefusedPush(t *testing.T) {
	for _, tc := range []struct {
		name         string
		opts         AutoOptions
		newer, crash bool
	}{
		{"pull off", AutoOptions{Push: true}, false, false},
		{"off", AutoOptions{Off: true}, false, false},
		{"pull off, asked again", AutoOptions{Push: true}, true, false},
		{"pull off, stopped before the record", AutoOptions{Push: true}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b, _, remoteDir := autoScene(t)
			ctx := context.Background()
			// B's history reaches the remote by hand, its code nowhere:
			// A's code push needs no fetch, so A asks for a push alone.
			b.change("one.txt", "one\n")
			b.sync()
			if _, err := b.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Projects: []string{b.project}}}); err != nil {
				t.Fatal(err)
			}
			a.configure(AutoOptions{Push: true, Pull: true})
			a.e.StartAuto = nil
			a.change("two.txt", "two\n")
			git(t, a.dir, "push", "-q", "origin", "main")
			a.sync()
			var newer *AutoRequest
			pulled := false
			a.e.step = func(name string) error {
				if name == "auto-record" && tc.crash {
					return errors.New("interrupted")
				}
				if name != "auto-pull-after-push" || pulled {
					return nil
				}
				pulled = true
				m := a.configure(tc.opts)
				if tc.newer {
					now := a.now.Add(time.Second)
					newer = &AutoRequest{Mapping: m.ID, Refs: []string{"refs/remotes/origin/main"}, Asked: now, Next: now}
					if err := a.e.updateAutoState(ctx, a.project, func(_ *AutoMapping, st *AutoState) (bool, error) {
						st.Push = newer
						return true, nil
					}); err != nil {
						return err
					}
				}
				return nil
			}
			a.now = a.now.Add(time.Second)
			if err := a.run(); err != nil && !tc.crash {
				t.Fatal(err)
			}
			if !pulled {
				t.Fatal("the push wasn't refused")
			}
			a.e.step = nil
			if tc.crash {
				// The next worker finds the claimed request stale.
				a.now = a.now.Add(time.Minute)
				if err := a.run(); err != nil {
					t.Fatal(err)
				}
			}
			st := a.state()
			if st.LastPush != nil {
				t.Fatalf("a stale push recorded: %+v", st.LastPush)
			}
			switch {
			case newer == nil && st.Push != nil:
				t.Fatalf("the stale request stays: %+v", st.Push)
			case newer != nil && (st.Push == nil || st.Push.Mapping != newer.Mapping || st.Push.Claimed != nil):
				t.Fatalf("the newer request: %+v", st.Push)
			}
			if g := remoteGen(t, remoteDir); g != 1 {
				t.Fatalf("A pushed: %d generations", g)
			}
			if w := a.sync(); len(w) != 0 {
				t.Fatalf("warnings %v", w)
			}
		})
	}
}
