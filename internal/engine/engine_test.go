package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

func newEngine(t testing.TB) *Engine {
	t.Helper()
	gittest.Setup(t)
	s, err := store.OpenDefault()
	if err != nil {
		t.Fatal(err)
	}
	return New(s)
}

// blob returns the contents of the blob named by a manifest entry.
func blob(t *testing.T, e *Engine, ent Entry) string {
	t.Helper()
	data, err := e.s.GetBlob(ent.Hash)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func wantFile(t *testing.T, e *Engine, m Manifest, p, mode, contents string) {
	t.Helper()
	ent, ok := m[p]
	if !ok {
		t.Errorf("%s: missing", p)
		return
	}
	if ent.Type != TypeFile || ent.Mode != mode {
		t.Errorf("%s: %+v, want a file with mode %s", p, ent, mode)
		return
	}
	if got := blob(t, e, ent); got != contents {
		t.Errorf("%s: contents %q, want %q", p, got, contents)
	}
}

func wantSymlink(t *testing.T, e *Engine, m Manifest, p, target string) {
	t.Helper()
	ent, ok := m[p]
	if !ok {
		t.Errorf("%s: missing", p)
		return
	}
	if ent.Type != TypeSymlink {
		t.Errorf("%s: %+v, want a symlink", p, ent)
		return
	}
	if got := blob(t, e, ent); got != target {
		t.Errorf("%s: target %q, want %q", p, got, target)
	}
}

func wantAbsent(t *testing.T, m Manifest, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if ent, ok := m[p]; ok {
			t.Errorf("%s: recorded as %+v, want absent", p, ent)
		}
	}
}

func readStart(t *testing.T, e *Engine, id string) Manifest {
	t.Helper()
	dir, err := e.s.WorktreeDir(id)
	if err != nil {
		t.Fatal(err)
	}
	var st Start
	if err := store.ReadJSON(filepath.Join(dir, StartFile), &st); err != nil {
		t.Fatal(err)
	}
	return st.Manifest
}

func create(t *testing.T, e *Engine, opts CreateOptions) *Created {
	t.Helper()
	res, err := e.CreateWorktree(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// sampleRepo builds a repository with a plain file, an executable, a
// symlink inside the repo, a dangling one, one pointing outside, a
// force-added ignored file and a submodule.
func sampleRepo(t *testing.T) *gittest.Repo {
	t.Helper()
	r := gittest.Init(t)
	r.Write("README.md", "hello\r\n", 0o644)
	r.Write("bin/run.sh", "#!/bin/sh\necho hi\n", 0o755)
	r.Write(".gitignore", "*.log\nbuild/\n", 0o644)
	r.Write("forced.log", "tracked though ignored\n", 0o644)
	r.Symlink("README.md", "link-in")
	r.Symlink("missing/target", "dangling")
	r.Symlink("../../outside/secret", "docs/outside")
	r.Symlink("/etc/passwd", "abs")
	r.Git("add", "-A")
	r.Git("add", "-f", "forced.log")

	sub := gittest.Init(t)
	sub.Write("inner.txt", "inner\n", 0o644)
	subCommit := sub.Commit("sub")
	// Put a clone of the submodule in place, as a checked-out submodule.
	if out, err := exec.Command("git", "clone", "-q", sub.Dir, r.Path("vendor/sub")).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}
	r.Git("update-index", "--add", "--cacheinfo", "160000,"+subCommit+",vendor/sub")
	r.Commit("first")
	return r
}

func TestCreateFromCommit(t *testing.T) {
	e := newEngine(t)
	r := sampleRepo(t)
	head := r.Git("rev-parse", "HEAD")
	// Changes on disk after the commit are not recorded.
	r.Write("README.md", "changed on disk\n", 0o644)
	r.Write("untracked.txt", "new\n", 0o644)

	res := create(t, e, CreateOptions{Repo: r.Dir})
	w := res.Worktree
	if w.Source != SourceCommit || w.Rev != "HEAD" || w.BaseCommit != head || w.Owner != "" || w.Repo != r.Dir {
		t.Errorf("worktree: %+v", w)
	}
	if !res.ProjectCreated || res.Project.IdentityKind != IdentityPath || res.Project.Identity != r.Dir {
		t.Errorf("project: %+v", res.Project)
	}
	m := readStart(t, e, w.ID)
	wantFile(t, e, m, "README.md", ModeFile, "hello\r\n")
	wantFile(t, e, m, "bin/run.sh", ModeExecutable, "#!/bin/sh\necho hi\n")
	wantFile(t, e, m, "forced.log", ModeFile, "tracked though ignored\n")
	wantSymlink(t, e, m, "link-in", "README.md")
	wantSymlink(t, e, m, "dangling", "missing/target")
	wantSymlink(t, e, m, "docs/outside", "../../outside/secret")
	wantSymlink(t, e, m, "abs", "/etc/passwd")
	wantAbsent(t, m, "vendor/sub/inner.txt", "untracked.txt")
	if g := m["vendor/sub"]; g.Type != TypeGitlink || !ValidOID(g.OID) || !w.Gitlinks {
		t.Errorf("vendor/sub: %+v (worktree records gitlinks: %v)", g, w.Gitlinks)
	}
	if len(m) != 9 || res.Files != 4 || res.Symlinks != 4 || res.Gitlinks != 1 {
		t.Errorf("recorded %d paths (%d files, %d symlinks, %d gitlinks): %v", len(m), res.Files, res.Symlinks, res.Gitlinks, m)
	}
	if len(res.Skipped) != 0 {
		t.Errorf("skipped: %+v", res.Skipped)
	}

	// head.json starts as start.json, at sequence 0.
	st, err := e.Head(w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Seq != 0 || st.Offset != 0 || len(st.Manifest) != len(m) {
		t.Errorf("head: seq %d offset %d, %d paths", st.Seq, st.Offset, len(st.Manifest))
	}
	// No log yet.
	dir, _ := e.s.WorktreeDir(w.ID)
	if _, err := os.Stat(filepath.Join(dir, EditsLog)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("edits.jsonl: %v", err)
	}
	got, err := e.Worktree(w.ID)
	if err != nil || !reflect.DeepEqual(*got, w) {
		t.Errorf("Worktree(%s) = %+v, %v", w.ID, got, err)
	}
}

func TestCreateFromRev(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("a.txt", "one\n", 0o644)
	first := r.Commit("one")
	r.Write("a.txt", "two\n", 0o755)
	r.Write("b.txt", "b\n", 0o644)
	r.Commit("two")
	r.Git("tag", "v1", first)

	for _, rev := range []string{first, first[:10], "v1", "HEAD~1", "main~1"} {
		res := create(t, e, CreateOptions{Repo: r.Dir, Rev: rev})
		if res.Worktree.BaseCommit != first || res.Worktree.Rev != rev {
			t.Errorf("%s: %+v", rev, res.Worktree)
		}
		m := readStart(t, e, res.Worktree.ID)
		wantFile(t, e, m, "a.txt", ModeFile, "one\n")
		wantAbsent(t, m, "b.txt")
	}
	for _, rev := range []string{"nope", "--all", first + "^{tree}"} {
		if _, err := e.CreateWorktree(context.Background(), CreateOptions{Repo: r.Dir, Rev: rev}); err == nil {
			t.Errorf("rev %q: no error", rev)
		}
	}
}

func TestCreateFromWorkingCopy(t *testing.T) {
	e := newEngine(t)
	r := sampleRepo(t)
	head := r.Git("rev-parse", "HEAD")
	r.Write("README.md", "changed on disk\n", 0o644)
	if err := os.Chmod(r.Path("bin/run.sh"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.Write("new/tool", "untracked executable\n", 0o755)
	r.Symlink("../README.md", "new/link")
	r.Write("debug.log", "ignored\n", 0o644)
	r.Write("build/out.o", "ignored\n", 0o644)
	if err := os.Remove(r.Path("abs")); err != nil { // deleted on disk
		t.Fatal(err)
	}
	// An untracked nested repository is left alone.
	nested := filepath.Join(r.Dir, "nested")
	if out, err := exec.Command("git", "-c", "init.defaultBranch=main", "init", "-q", nested).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(nested, "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	res := create(t, e, CreateOptions{Repo: r.Dir, FromWorkingCopy: true})
	w := res.Worktree
	if w.Source != SourceWorkingCopy || w.Rev != "" || w.BaseCommit != head {
		t.Errorf("worktree: %+v", w)
	}
	m := readStart(t, e, w.ID)
	wantFile(t, e, m, "README.md", ModeFile, "changed on disk\n")
	wantFile(t, e, m, "bin/run.sh", ModeFile, "#!/bin/sh\necho hi\n")
	wantFile(t, e, m, "new/tool", ModeExecutable, "untracked executable\n")
	wantFile(t, e, m, "forced.log", ModeFile, "tracked though ignored\n")
	wantFile(t, e, m, ".gitignore", ModeFile, "*.log\nbuild/\n")
	wantSymlink(t, e, m, "new/link", "../README.md")
	wantSymlink(t, e, m, "link-in", "README.md")
	wantSymlink(t, e, m, "dangling", "missing/target")
	wantSymlink(t, e, m, "docs/outside", "../../outside/secret")
	wantAbsent(t, m, "abs", "debug.log", "build/out.o", "vendor/sub/inner.txt", "nested", "nested/x")
	if g := m["vendor/sub"]; g.Type != TypeGitlink || !ValidOID(g.OID) {
		t.Errorf("vendor/sub: %+v", g)
	}
	if len(m) != 10 {
		t.Errorf("recorded %d paths: %v", len(m), m)
	}
	skipped := map[string]string{}
	for _, s := range res.Skipped {
		skipped[s.Path] = s.Reason
	}
	if skipped["nested"] != SkipNested || len(skipped) != 1 {
		t.Errorf("skipped: %+v", res.Skipped)
	}
}

func TestWorkingCopyNeverFollowsLinkedFolders(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("d/f.txt", "inside\n", 0o644)
	r.Write("keep.txt", "keep\n", 0o644)
	r.Commit("one")
	// Replace the tracked folder d with a link to a folder outside the
	// repository holding a file of the same name.
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "f.txt"), []byte("outside secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(r.Path("d")); err != nil {
		t.Fatal(err)
	}
	r.Symlink(outside, "d")

	res := create(t, e, CreateOptions{Repo: r.Dir, FromWorkingCopy: true})
	m := readStart(t, e, res.Worktree.ID)
	if ent, ok := m["d/f.txt"]; ok {
		t.Fatalf("followed the linked folder: d/f.txt = %q", blob(t, e, ent))
	}
	wantFile(t, e, m, "keep.txt", ModeFile, "keep\n")
	wantSymlink(t, e, m, "d", outside)
}

func TestCreateEmptyRepository(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	_, err := e.CreateWorktree(context.Background(), CreateOptions{Repo: r.Dir})
	if !errors.Is(err, ErrNoCommits) {
		t.Fatalf("HEAD of an empty repository: %v", err)
	}
	if _, err := e.CreateWorktree(context.Background(), CreateOptions{Repo: r.Dir, Rev: "HEAD"}); err == nil {
		t.Fatal("explicit HEAD of an empty repository: no error")
	}
	// Nothing was left behind.
	if wts, err := e.ListWorktrees(""); err != nil || len(wts) != 0 {
		t.Fatalf("list: %v, %v", wts, err)
	}

	res := create(t, e, CreateOptions{Repo: r.Dir, FromWorkingCopy: true})
	if res.Worktree.BaseCommit != "" || len(readStart(t, e, res.Worktree.ID)) != 0 {
		t.Errorf("empty working copy: %+v", res)
	}
	r.Write("a.txt", "a\n", 0o644)
	res = create(t, e, CreateOptions{Repo: r.Dir, FromWorkingCopy: true})
	if res.Worktree.BaseCommit != "" {
		t.Errorf("base commit %q", res.Worktree.BaseCommit)
	}
	wantFile(t, e, readStart(t, e, res.Worktree.ID), "a.txt", ModeFile, "a\n")
}

func TestCreateRefusesNonTopLevel(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("sub/a.txt", "a\n", 0o644)
	r.Commit("one")

	for _, wc := range []bool{false, true} {
		_, err := e.CreateWorktree(context.Background(), CreateOptions{Repo: r.Path("sub"), FromWorkingCopy: wc})
		if !errors.Is(err, gitx.ErrNotTopLevel) {
			t.Errorf("subfolder (working copy %v): %v", wc, err)
		}
	}
	if _, err := e.CreateWorktree(context.Background(), CreateOptions{Repo: t.TempDir()}); !errors.Is(err, gitx.ErrNotRepo) {
		t.Errorf("plain folder: %v", err)
	}
	if _, err := e.CreateWorktree(context.Background(), CreateOptions{Repo: r.Path(".git")}); err == nil {
		t.Error(".git folder: no error")
	}
	if _, err := e.CreateWorktree(context.Background(), CreateOptions{Repo: r.Dir, Rev: "HEAD", FromWorkingCopy: true}); err == nil {
		t.Error("--from-working-copy with a revision: no error")
	}
	// A link to the top level is the top level.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(r.Dir, link); err != nil {
		t.Fatal(err)
	}
	res := create(t, e, CreateOptions{Repo: link})
	if res.Worktree.Repo != r.Dir {
		t.Errorf("repo through a link: %s", res.Worktree.Repo)
	}
	if wts, _ := e.ListWorktrees(""); len(wts) != 1 {
		t.Errorf("%d worktrees", len(wts))
	}
}

func TestCreateRunsFromCurrentFolder(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Commit("one")
	t.Chdir(r.Dir)
	res := create(t, e, CreateOptions{})
	if res.Worktree.Repo != r.Dir {
		t.Errorf("repo %s", res.Worktree.Repo)
	}
}

func TestProjectFoundAgain(t *testing.T) {
	e := newEngine(t)

	// Without a remote, the path identifies the project.
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Commit("one")
	a := create(t, e, CreateOptions{Repo: r.Dir})
	b := create(t, e, CreateOptions{Repo: r.Dir, FromWorkingCopy: true})
	if !a.ProjectCreated || b.ProjectCreated || a.Project.ID != b.Project.ID || a.Worktree.ID == b.Worktree.ID {
		t.Errorf("same path: %+v / %+v", a, b)
	}
	other := gittest.Init(t)
	other.Write("a.txt", "a\n", 0o644)
	other.Commit("one")
	c := create(t, e, CreateOptions{Repo: other.Dir})
	if !c.ProjectCreated || c.Project.ID == a.Project.ID {
		t.Errorf("other path joined project %s", c.Project.ID)
	}

	// With origin, two clones are one project; the first create's folder
	// stays the root while it is a working copy of the project, with
	// its own remotes (TestProjectRootLasts).
	const url = "https://example.com/team/app.git"
	r.Git("remote", "add", "origin", url)
	other.Git("remote", "add", "origin", url)
	other.Git("remote", "add", "fork", "https://example.com/me/app.git")
	d := create(t, e, CreateOptions{Repo: r.Dir})
	f := create(t, e, CreateOptions{Repo: other.Dir})
	if !d.ProjectCreated || f.ProjectCreated || d.Project.ID != f.Project.ID || d.Project.ID == a.Project.ID {
		t.Errorf("same origin: %+v / %+v", d.Project, f.Project)
	}
	if d.Project.IdentityKind != IdentityRemote || d.Project.Identity != url {
		t.Errorf("identity: %+v", d.Project)
	}
	p, err := e.Project(d.Project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if p.Root != r.Dir || len(p.Remotes) != 1 || p.Remotes[0] != (gitx.Remote{Name: "origin", URL: url}) {
		t.Errorf("project.json: %+v", p)
	}
	if !p.Created.Equal(d.Project.Created) {
		t.Errorf("created changed: %v, %v", p.Created, d.Project.Created)
	}

	// A single remote not named origin identifies the project; with
	// several and no origin, the path does.
	solo := gittest.Init(t)
	solo.Commit("empty")
	solo.Git("remote", "add", "upstream", "https://example.com/solo.git")
	if k, id := ProjectIdentity(solo.Dir, []gitx.Remote{{Name: "upstream", URL: "u"}}); k != IdentityRemote || id != "u" {
		t.Errorf("one remote: %s %s", k, id)
	}
	if k, id := ProjectIdentity("/p", []gitx.Remote{{Name: "a", URL: "u"}, {Name: "b", URL: "v"}}); k != IdentityPath || id != "/p" {
		t.Errorf("two remotes without origin: %s %s", k, id)
	}
	g := create(t, e, CreateOptions{Repo: solo.Dir})
	if g.Project.Identity != "https://example.com/solo.git" {
		t.Errorf("solo: %+v", g.Project)
	}

	// Project IDs are well formed and differ by kind.
	for _, id := range []string{a.Project.ID, d.Project.ID, g.Project.ID} {
		if !store.HasPrefix(id, store.PrefixProject) {
			t.Errorf("bad project ID %q", id)
		}
	}
	if ProjectID(IdentityPath, "x") == ProjectID(IdentityRemote, "x") {
		t.Error("identity kinds share an ID")
	}
}

func TestAttachDetach(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Commit("one")
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	w2 := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	t1, t2 := newThread(t, e), newThread(t, e)

	if _, _, err := e.Attach(ctx, w.ID, store.NewID(store.PrefixThread)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("attach to a thread that doesn't exist: %v", err)
	}
	if _, changed, err := e.Attach(ctx, w.ID, t1); err != nil || !changed {
		t.Fatalf("attach: %v %v", changed, err)
	}
	if got, changed, err := e.Attach(ctx, w.ID, t1); err != nil || changed || got.Owner != t1 {
		t.Fatalf("attach again: %+v %v %v", got, changed, err)
	}
	if _, _, err := e.Attach(ctx, w.ID, t2); !errors.Is(err, ErrOwned) {
		t.Fatalf("attach owned worktree: %v", err)
	}
	if _, _, err := e.Detach(ctx, w.ID, t2); !errors.Is(err, ErrOwned) {
		t.Fatalf("detach by a thread that doesn't own it: %v", err)
	}
	if got, _ := e.Worktree(w.ID); got.Owner != t1 {
		t.Fatalf("owner after refusals: %q", got.Owner)
	}
	// One thread can own several worktrees.
	if _, _, err := e.Attach(ctx, w2.ID, t1); err != nil {
		t.Fatal(err)
	}
	if wts, err := e.ListWorktrees(t1); err != nil || len(wts) != 2 {
		t.Fatalf("list --thread: %v %v", wts, err)
	}
	if wts, err := e.ListWorktrees(t2); err != nil || len(wts) != 0 {
		t.Fatalf("list --thread other: %v %v", wts, err)
	}
	if _, changed, err := e.Detach(ctx, w.ID, t1); err != nil || !changed {
		t.Fatalf("detach: %v %v", changed, err)
	}
	if _, changed, err := e.Detach(ctx, w.ID, t2); err != nil || changed {
		t.Fatalf("detach a detached worktree: %v %v", changed, err)
	}
	if got, changed, err := e.Attach(ctx, w.ID, t2); err != nil || !changed || got.Owner != t2 {
		t.Fatalf("attach after detach: %+v %v %v", got, changed, err)
	}

	for _, bad := range []string{"", "thread_", "Thread_7k2m9q4x1c0p", "thread_7k2m9q4x1c0", "wt_7k2m9q4x1c0p", "../x"} {
		if _, _, err := e.Attach(ctx, w2.ID, bad); err == nil {
			t.Errorf("attach thread %q: no error", bad)
		}
	}
	for _, bad := range []string{"", "wt_", "../wt_7k2m9q4x1c0p", t1} {
		if _, _, err := e.Attach(ctx, bad, t1); err == nil {
			t.Errorf("attach worktree %q: no error", bad)
		}
	}
	if _, _, err := e.Attach(ctx, store.NewID(store.PrefixWorktree), t1); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown worktree: %v", err)
	}
}

func TestAttachConcurrent(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Commit("one")
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree

	const n = 8
	errs := make(chan error, n)
	for range n {
		th := newThread(t, e)
		go func() {
			_, _, err := e.Attach(context.Background(), w.ID, th)
			errs <- err
		}()
	}
	won := 0
	for range n {
		err := <-errs
		switch {
		case err == nil:
			won++
		case !errors.Is(err, ErrOwned):
			t.Errorf("attach: %v", err)
		}
	}
	if won != 1 {
		t.Errorf("%d threads attached", won)
	}
}

func TestListSkipsUnfinishedAndTombstoned(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Commit("one")
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	gone := create(t, e, CreateOptions{Repo: r.Dir}).Worktree

	// A create interrupted before worktree.json.
	dir, _ := e.s.WorktreeDir(store.NewID(store.PrefixWorktree))
	if err := e.s.WriteJSON(filepath.Join(dir, StartFile), Start{Manifest: Manifest{}}); err != nil {
		t.Fatal(err)
	}
	gone.Tombstone = true
	gdir, _ := e.s.WorktreeDir(gone.ID)
	if err := e.s.WriteJSON(filepath.Join(gdir, WorktreeFile), gone); err != nil {
		t.Fatal(err)
	}
	wts, err := e.ListWorktrees("")
	if err != nil || len(wts) != 1 || wts[0].ID != w.ID {
		t.Fatalf("list: %+v %v", wts, err)
	}
	if _, _, err := e.Attach(context.Background(), gone.ID, newThread(t, e)); !errors.Is(err, ErrNotFound) {
		t.Errorf("attach tombstoned: %v", err)
	}
}

func TestHeadRebuiltFromLog(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Write("b.txt", "b\n", 0o644)
	r.Commit("one")
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	start := readStart(t, e, w.ID)
	dir, _ := e.s.WorktreeDir(w.ID)
	headPath := filepath.Join(dir, HeadFile)

	// Missing head.json is rebuilt.
	if err := os.Remove(headPath); err != nil {
		t.Fatal(err)
	}
	st, err := e.Head(w.ID)
	if err != nil || st.Seq != 0 || len(st.Manifest) != 2 {
		t.Fatalf("rebuilt head: %+v %v", st, err)
	}
	if _, err := os.Stat(headPath); err != nil {
		t.Fatalf("head.json not saved: %v", err)
	}

	// A head.json behind the log is rebuilt.
	h, err := testPutBlob(e, []byte("c\n"))
	if err != nil {
		t.Fatal(err)
	}
	a := start["a.txt"]
	b := start["b.txt"]
	c := File(ModeExecutable, h)
	now := e.now()
	author := Author{Kind: AuthorHuman}
	log, err := e.s.WorktreeLog(w.ID, EditsLog)
	if err != nil {
		t.Fatal(err)
	}
	held, err := e.s.Lock(ctx, log.Lock())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	if _, err := log.Append(held, store.NewID(store.PrefixBatch), []any{
		Edit{Seq: 1, Time: now, Op: OpWrite, Path: "c.txt", After: &c, Author: author, Origin: OriginSync},
		Edit{Seq: 2, Time: now, Op: OpDelete, Path: "a.txt", Before: &a, Author: author, Origin: OriginSync},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(held, store.NewID(store.PrefixBatch), []any{
		Edit{Seq: 3, Time: now, Op: OpRename, From: "b.txt", Path: "d/b.txt", Before: &b, After: &b, Author: author, Origin: OriginSync},
		map[string]any{"seq": 4, "kind": KindCommit, "commit": "abc"},
	}); err != nil {
		t.Fatal(err)
	}
	end, _ := log.End()
	st, err = e.Head(w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Seq != 4 || st.Offset != end || len(st.Manifest) != 2 {
		t.Fatalf("head after edits: seq %d offset %d/%d %v", st.Seq, st.Offset, end, st.Manifest)
	}
	wantFile(t, e, st.Manifest, "c.txt", ModeExecutable, "c\n")
	wantFile(t, e, st.Manifest, "d/b.txt", ModeFile, "b\n")
	var saved State
	if err := store.ReadJSON(headPath, &saved); err != nil || saved.Seq != 4 || saved.Offset != end {
		t.Fatalf("saved head: %+v %v", saved, err)
	}
	// start.json is untouched.
	if got := readStart(t, e, w.ID); len(got) != 2 || !entryAt(got, "a.txt").Equal(&a) {
		t.Errorf("start changed: %v", got)
	}

	// A record that doesn't fit is reported.
	if _, err := log.Append(held, store.NewID(store.PrefixBatch), []any{
		Edit{Seq: 5, Time: now, Op: OpDelete, Path: "a.txt", Before: &a, Author: author, Origin: OriginSync},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Head(w.ID); err == nil || !strings.Contains(err.Error(), "a.txt") {
		t.Errorf("bad edit: %v", err)
	}
}

func TestManifestJSON(t *testing.T) {
	h := strings.Repeat("ab", 32)
	file := File(ModeExecutable, h)
	link := Symlink(h)
	conflict := Entry{Type: TypeConflict, Kind: "binary", Ours: &file, Theirs: &link}
	m := Manifest{"a": file, "b/l": link, "c": conflict}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"a":{"type":"file","mode":"100755","hash":"` + h + `"},` +
		`"b/l":{"type":"symlink","hash":"` + h + `"},` +
		`"c":{"type":"conflict","kind":"binary","base":null,"ours":{"type":"file","mode":"100755","hash":"` + h + `"},"theirs":{"type":"symlink","hash":"` + h + `"}}}`
	if string(data) != want {
		t.Fatalf("got  %s\nwant %s", data, want)
	}
	var back Manifest
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	for p, ent := range m {
		got := back[p]
		if !(&got).Equal(&ent) {
			t.Errorf("%s: %+v != %+v", p, got, ent)
		}
	}

	for _, bad := range []string{
		`{"a":{"type":"file","mode":"100664","hash":"` + h + `"}}`,
		`{"a":{"type":"file","mode":"100644","hash":"xyz"}}`,
		`{"a":{"type":"symlink","mode":"100644","hash":"` + h + `"}}`,
		`{"a":{"type":"dir"}}`,
		`{"a":{"type":"file","mode":"100644","hash":"` + h + `","extra":1}}`,
		`{"../a":{"type":"symlink","hash":"` + h + `"}}`,
		`{".git/config":{"type":"symlink","hash":"` + h + `"}}`,
	} {
		if err := json.Unmarshal([]byte(bad), &back); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestCheckPath(t *testing.T) {
	for _, ok := range []string{"a", "a/b", ".github/x", "a/.gitignore", "a b/c", "..a", ".git-x"} {
		if err := CheckPath(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "/a", "a/", "a//b", "./a", "a/../b", "..", ".git", "x/.GIT/y", "a\\b", "a\x00b"} {
		if err := CheckPath(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// A gitlink in the index is recorded whatever is on disk: the index's
// commit where no submodule is checked out. An unmerged one is skipped.
func TestWorkingCopyRecordsIndexedGitlinks(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	c := r.Commit("one")
	for _, p := range []string{"as-file", "as-link", "as-dir", "staged"} {
		r.Git("update-index", "--add", "--cacheinfo", "160000,"+c+","+p)
	}
	r.Git("commit", "-q", "-m", "gitlinks")
	// An unmerged path whose last stage is a gitlink.
	blob := strings.TrimSpace(gitStdin(t, r.Dir, "x\n", "hash-object", "-w", "--stdin"))
	gitStdin(t, r.Dir, "100644 "+blob+" 1\tmixed\x00100644 "+blob+" 2\tmixed\x00160000 "+c+" 3\tmixed\x00",
		"update-index", "-z", "--index-info")
	r.Write("mixed", "conflicted file\n", 0o644)
	// The submodules' folders are replaced on disk by a file, a link and
	// a folder; "staged" is replaced by a file and that is staged.
	r.Write("as-file", "not a submodule\n", 0o644)
	r.Symlink("a.txt", "as-link")
	r.Write("as-dir/x", "x\n", 0o644)
	r.Write("staged", "now a file\n", 0o644)
	r.Git("rm", "-q", "--cached", "staged")
	r.Git("add", "staged")

	res := create(t, e, CreateOptions{Repo: r.Dir, FromWorkingCopy: true})
	m := readStart(t, e, res.Worktree.ID)
	wantAbsent(t, m, "as-dir/x", "mixed")
	wantFile(t, e, m, "staged", ModeFile, "now a file\n")
	for _, p := range []string{"as-file", "as-link", "as-dir"} {
		if g := m[p]; !g.Equal(&Entry{Type: TypeGitlink, OID: c}) {
			t.Errorf("%s: recorded as %+v, want the index's gitlink", p, g)
		}
	}
	if len(res.Skipped) != 1 || res.Skipped[0] != (Skipped{"mixed", SkipUnmerged}) {
		t.Errorf("skipped: %+v", res.Skipped)
	}
}

func TestRelativeRemoteIdentity(t *testing.T) {
	e := newEngine(t)
	mk := func(parent, name, remote string) *gittest.Repo {
		dir := filepath.Join(parent, name)
		if out, err := exec.Command("git", "-c", "init.defaultBranch=main", "init", "-q", dir).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		r := &gittest.Repo{Dir: dir}
		if out, err := exec.Command("git", "-C", dir, "commit", "-q", "--allow-empty", "-m", "x").CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if out, err := exec.Command("git", "-C", dir, "remote", "add", "origin", remote).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return r
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The same spelling in different folders names different upstreams.
	a := mk(filepath.Join(base, "one"), "app", "../upstream.git")
	b := mk(filepath.Join(base, "two"), "app", "../upstream.git")
	// Different spellings of the same upstream.
	c := mk(filepath.Join(base, "one", "deeper"), "app", "../../upstream.git")

	for _, up := range []string{"one/upstream.git", "two/upstream.git", "three/upstream.git", "one/app/upstream.git"} {
		if err := os.MkdirAll(filepath.Join(base, up), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	pa := create(t, e, CreateOptions{Repo: a.Dir}).Project
	pb := create(t, e, CreateOptions{Repo: b.Dir}).Project
	pc := create(t, e, CreateOptions{Repo: c.Dir}).Project
	if pa.ID == pb.ID {
		t.Errorf("different upstreams share project %s", pa.ID)
	}
	if pa.ID != pc.ID || pa.Identity != filepath.Join(base, "one", "upstream.git") {
		t.Errorf("same upstream: %+v / %+v", pa, pc)
	}

	// A ".." after a symbolic link applies to the link's target, as it
	// does for git: link/../upstream.git is three/upstream.git, not the
	// upstream.git inside the repository.
	if err := os.MkdirAll(filepath.Join(base, "three", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "three", "sub"), filepath.Join(a.Dir, "link")); err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{"link/../upstream.git", filepath.Join(a.Dir, "link") + "/../upstream.git"} {
		if out, err := exec.Command("git", "-C", a.Dir, "remote", "set-url", "origin", url).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		p := create(t, e, CreateOptions{Repo: a.Dir}).Project
		if p.Identity != filepath.Join(base, "three", "upstream.git") {
			t.Errorf("%s: identity %s", url, p.Identity)
		}
	}
	// A path that doesn't exist is kept as written, not cleaned.
	if out, err := exec.Command("git", "-C", a.Dir, "remote", "set-url", "origin", "gone/../x.git").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if p := create(t, e, CreateOptions{Repo: a.Dir}).Project; p.Identity != a.Dir+"/gone/../x.git" {
		t.Errorf("missing path: identity %s", p.Identity)
	}
}

func TestCreateRefusesNonUTF8Paths(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("ok.txt", "ok\n", 0o644)
	r.Commit("one")
	// Build a commit holding a name that isn't UTF-8 from Git objects,
	// which works whatever the file system allows.
	blob := strings.TrimSpace(gitStdin(t, r.Dir, "x\n", "hash-object", "-w", "--stdin"))
	tree := strings.TrimSpace(gitStdin(t, r.Dir, "100644 blob "+blob+"\tbad\xffname\x00", "mktree", "-z"))
	commit := r.Git("commit-tree", tree, "-m", "bad")
	_, err := e.CreateWorktree(context.Background(), CreateOptions{Repo: r.Dir, Rev: commit})
	if !errors.Is(err, ErrBadPath) {
		t.Errorf("commit with a non-UTF-8 name: %v", err)
	}
	if err := os.WriteFile(r.Path("bad\xffname"), []byte("x"), 0o644); err != nil {
		t.Logf("file system refuses non-UTF-8 names: %v", err)
	} else if _, err := e.CreateWorktree(context.Background(), CreateOptions{Repo: r.Dir, FromWorkingCopy: true}); !errors.Is(err, ErrBadPath) {
		t.Errorf("working copy with a non-UTF-8 name: %v", err)
	}
	if wts, _ := e.ListWorktrees(""); len(wts) != 0 {
		t.Errorf("%d worktrees published", len(wts))
	}
}

func gitStdin(t *testing.T, dir, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return string(out)
}

// TestCreateInterrupted stops a create before each durable step, as a
// crash would, and checks that nothing unfinished is visible and that the
// project's metadata changes only once the worktree is published.
func TestCreateInterrupted(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	const url = "https://example.com/app.git"
	first := gittest.Init(t)
	first.Write("a.txt", "a\n", 0o644)
	first.Commit("one")
	first.Git("remote", "add", "origin", url)
	orig := create(t, e, CreateOptions{Repo: first.Dir})
	// The first folder is gone, so the project's root no longer holds
	// and a later create's folder takes its place.
	if err := os.RemoveAll(first.Dir); err != nil {
		t.Fatal(err)
	}

	second := gittest.Init(t)
	second.Write("a.txt", "a\n", 0o644)
	second.Commit("one")
	second.Git("remote", "add", "origin", url)
	second.Git("remote", "add", "extra", "https://example.com/extra.git")

	crash := errors.New("crash")
	for _, step := range []string{"blobs", "project", "start", "head", "worktree"} {
		var id string
		e.step = func(name string) error {
			if name == step {
				return crash
			}
			return nil
		}
		_, err := e.CreateWorktree(ctx, CreateOptions{Repo: second.Dir})
		e.step = nil
		if !errors.Is(err, crash) {
			t.Fatalf("%s: %v", step, err)
		}
		wts, err := e.ListWorktrees("")
		if err != nil || len(wts) != 1 || wts[0].ID != orig.Worktree.ID {
			t.Fatalf("%s: list %+v %v", step, wts, err)
		}
		// Any folder the create left is invisible to every reader.
		ents, _ := os.ReadDir(filepath.Join(e.s.Root(), "worktrees"))
		for _, ent := range ents {
			if ent.Name() != orig.Worktree.ID {
				id = ent.Name()
			}
		}
		if id != "" {
			for name, f := range map[string]func() error{
				"Worktree": func() error { _, err := e.Worktree(id); return err },
				"Head":     func() error { _, err := e.Head(id); return err },
				"Replay":   func() error { _, err := e.Replay(id); return err },
				"Attach": func() error {
					_, _, err := e.Attach(ctx, id, store.NewID(store.PrefixThread))
					return err
				},
			} {
				if err := f(); !errors.Is(err, ErrNotFound) {
					t.Errorf("%s: %s of the unfinished worktree: %v", step, name, err)
				}
			}
			dir, _ := e.s.WorktreeDir(id)
			if _, err := os.Stat(filepath.Join(dir, HeadFile)); step != "head" && step != "worktree" && err == nil {
				t.Errorf("%s: Head saved a cache for the unfinished worktree", step)
			}
			os.RemoveAll(dir)
		}
		p, err := e.Project(orig.Project.ID)
		if err != nil || p.Root != first.Dir || len(p.Remotes) != 1 {
			t.Errorf("%s: project changed by an unpublished create: %+v %v", step, p, err)
		}
	}

	// Interrupted after publishing, before the project update: the
	// worktree is there and the project keeps its old metadata until the
	// next create.
	e.step = func(name string) error {
		if name == "update-project" {
			return crash
		}
		return nil
	}
	res, err := e.CreateWorktree(ctx, CreateOptions{Repo: second.Dir})
	e.step = nil
	if err != nil || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "crash") {
		t.Fatalf("failed project update: %+v %v", res, err)
	}
	if wts, _ := e.ListWorktrees(""); len(wts) != 2 {
		t.Fatalf("%d worktrees", len(wts))
	}
	if p, _ := e.Project(orig.Project.ID); p.Root != first.Dir {
		t.Errorf("project updated: %+v", p)
	}
	// A failed save of the update: the result shows the project as it is
	// on disk, not the values that weren't saved.
	if os.Getuid() != 0 {
		dir, _ := e.s.ProjectDir(orig.Project.ID)
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		res, err := e.CreateWorktree(ctx, CreateOptions{Repo: second.Dir})
		os.Chmod(dir, 0o755)
		if err != nil || len(res.Warnings) != 1 {
			t.Fatalf("failed project save: %+v %v", res, err)
		}
		if res.Project.Root != first.Dir || len(res.Project.Remotes) != 1 {
			t.Errorf("result shows an unsaved project: %+v", res.Project)
		}
		if p, _ := e.Project(orig.Project.ID); p.Root != first.Dir {
			t.Errorf("project updated: %+v", p)
		}
	}
	create(t, e, CreateOptions{Repo: second.Dir})
	if p, _ := e.Project(orig.Project.ID); p.Root != second.Dir || len(p.Remotes) != 2 {
		t.Errorf("project not updated: %+v", p)
	}
}

func TestCreateCanceled(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Commit("one")
	for _, wc := range []bool{false, true} {
		// Canceled before anything runs.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := e.CreateWorktree(ctx, CreateOptions{Repo: r.Dir, FromWorkingCopy: wc}); !errors.Is(err, context.Canceled) {
			t.Errorf("working copy %v, canceled: %v", wc, err)
		}
		// Canceled once the import is done, before publishing.
		ctx, cancel = context.WithCancel(context.Background())
		e.step = func(name string) error {
			if name == "blobs" {
				cancel()
			}
			return nil
		}
		_, err := e.CreateWorktree(ctx, CreateOptions{Repo: r.Dir, FromWorkingCopy: wc})
		e.step = nil
		if !errors.Is(err, context.Canceled) {
			t.Errorf("working copy %v, canceled during the import: %v", wc, err)
		}
	}
	// Not even the project was written.
	if ents, err := os.ReadDir(filepath.Join(e.s.Root(), "projects")); err != nil || len(ents) != 0 {
		t.Errorf("projects after canceled creates: %v %v", ents, err)
	}
	if wts, _ := e.ListWorktrees(""); len(wts) != 0 {
		t.Errorf("%d worktrees published", len(wts))
	}
}

func TestWorkingCopyUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("ok.txt", "ok\n", 0o644)
	r.Write("secret.txt", "s\n", 0o644)
	r.Write("locked/inner.txt", "i\n", 0o644)
	r.Commit("one")

	if err := os.Chmod(r.Path("secret.txt"), 0); err != nil {
		t.Fatal(err)
	}
	_, err := e.CreateWorktree(context.Background(), CreateOptions{Repo: r.Dir, FromWorkingCopy: true})
	if !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), "secret.txt") {
		t.Errorf("unreadable file: %v", err)
	}
	os.Chmod(r.Path("secret.txt"), 0o644)

	if err := os.Chmod(r.Path("locked"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(r.Path("locked"), 0o755) })
	_, err = e.CreateWorktree(context.Background(), CreateOptions{Repo: r.Dir, FromWorkingCopy: true})
	if !errors.Is(err, os.ErrPermission) {
		t.Errorf("unreadable folder: %v", err)
	}
	if wts, _ := e.ListWorktrees(""); len(wts) != 0 {
		t.Errorf("%d worktrees published", len(wts))
	}
}

func TestConflictSidesValidated(t *testing.T) {
	bad := Entry{Type: TypeFile, Mode: "100664", Hash: strings.Repeat("a", 64)}
	c := Entry{Type: TypeConflict, Kind: "content", Ours: &bad}
	if err := c.Validate(); err == nil {
		t.Error("conflict with a bad side validated")
	}
	if err := (Manifest{}).Apply(Edit{Seq: 1, Op: OpWrite, Path: "a", After: &c}); err == nil {
		t.Error("applied a conflict with a bad side")
	}
}

// testPutBlob stores data under the blob guard, as a writer does.
func testPutBlob(e *Engine, data []byte) (string, error) {
	held, err := e.s.Lock(context.Background())
	if err != nil {
		return "", err
	}
	defer held.Release()
	return e.s.PutBlob(held, data)
}

// TestSettleGuestKeyFailed: a guest key whose sync failed is removed
// but not remembered settled, so a retried end syncs the checkout again;
// one that synced is remembered.
func TestSettleGuestKeyFailed(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Commit("one")
	wt := create(t, e, CreateOptions{Repo: r.Dir}).Worktree.ID
	held, err := e.s.Lock(context.Background(), store.WorktreeLock(wt))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	g := &Guests{Windows: map[string]GuestWindow{
		"k1": {Checkout: "co_1", Call: "c1"},
		"k2": {Checkout: "co_1", Call: "c2"},
	}}
	if err := e.saveGuestsHeld(held, wt, g); err != nil {
		t.Fatal(err)
	}
	if err := e.settleGuestKeyHeld(held, wt, "k1", false); err != nil {
		t.Fatal(err)
	}
	if err := e.settleGuestKeyHeld(held, wt, "k2", true); err != nil {
		t.Fatal(err)
	}
	got, err := e.Guests(wt)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Windows) != 0 || !slices.Equal(got.Settled, []string{"k2"}) {
		t.Fatalf("guests %+v", got)
	}
}

// TestUnsettledCalls: a call's end that failed some guest targets keeps
// them, however many such calls there are, until its retry settles them
// or its session's process is gone.
func TestUnsettledCalls(t *testing.T) {
	e := newEngine(t)
	thread := newThread(t, e)
	held, err := e.s.Lock(context.Background(), store.ThreadLock(thread))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	ref := GuestRef{Worktree: "wt_1", Checkout: "co_1"}
	live := &Lease{ID: "l1", Seen: e.now()}
	for i := range maxSettled + 6 {
		if err := e.MarkGuestSettledHeld(held, thread, "a", "s1", fmt.Sprintf("c%d", i), []GuestRef{ref}, live); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.MarkGuestSettledHeld(held, thread, "a", "s2", "x", []GuestRef{ref}, &Lease{ID: "l2", Seen: e.now().Add(-2 * LeaseFallback)}); err != nil {
		t.Fatal(err)
	}
	tu, err := e.Turn(thread)
	if err != nil {
		t.Fatal(err)
	}
	if len(tu.Unsettled) != maxSettled+7 || len(tu.Settled) != 0 {
		t.Fatalf("kept %d, settled %v", len(tu.Unsettled), tu.Settled)
	}
	// The stopped session's goes; the live one's stay.
	if pruned, err := e.pruneSuspects(tu); err != nil || !pruned || len(tu.Unsettled) != maxSettled+6 ||
		slices.ContainsFunc(tu.Unsettled, func(u UnsettledCall) bool { return u.Call == "a/s2/x" }) {
		t.Fatalf("pruned %v %v: %d left", pruned, err, len(tu.Unsettled))
	}
	// A PID-less session whose lease later hooks renewed keeps its call,
	// though the copy kept with it went stale.
	old := Lease{ID: "l3", Seen: e.now().Add(-2 * LeaseFallback)}
	if err := e.MarkGuestSettledHeld(held, thread, "a", "s3", "y", []GuestRef{ref}, &old); err != nil {
		t.Fatal(err)
	}
	if err := e.SaveSession(&Session{ID: "s3", Agent: "a", Lease: &Lease{ID: "l3", Seen: e.now()}}); err != nil {
		t.Fatal(err)
	}
	if tu, err = e.Turn(thread); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pruneSuspects(tu); err != nil || !slices.ContainsFunc(tu.Unsettled, func(u UnsettledCall) bool { return u.Call == "a/s3/y" }) {
		t.Fatalf("a renewed session's call pruned: %v", err)
	}
	// A retry that settles them moves the call to Settled.
	if err := e.MarkGuestSettledHeld(held, thread, "a", "s1", "c0", nil, live); err != nil {
		t.Fatal(err)
	}
	if left, ok, err := e.GuestUnsettled(thread, "a", "s1", "c0"); err != nil || ok || left != nil {
		t.Fatalf("c0 still unsettled: %v %v %v", left, ok, err)
	}
	if ok, err := e.GuestSettled(thread, "a", "s1", "c0"); err != nil || !ok {
		t.Fatalf("c0 not settled: %v %v", ok, err)
	}
}
