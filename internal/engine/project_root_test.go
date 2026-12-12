package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/gitx"
)

func rootOf(t *testing.T, e *Engine, id string) *Project {
	t.Helper()
	p, err := e.Project(id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A clone made after the main one, in a temporary folder, doesn't take
// the project's root; a root that no longer holds moves at the next
// create.
func TestProjectRootLasts(t *testing.T) {
	e := newEngine(t)
	main := spelled(t, ghURL)
	first := create(t, e, CreateOptions{Repo: main.Dir})
	id := first.Project.ID

	temp := spelled(t, "git@github.com:o/r.git")
	temp.Git("remote", "add", "fork", "https://github.com/me/r")
	res := create(t, e, CreateOptions{Repo: temp.Dir})
	if res.ProjectCreated || res.Project.ID != id || len(res.Warnings) != 0 {
		t.Fatalf("second create: %+v", res)
	}
	if p := rootOf(t, e, id); p.Root != main.Dir || len(p.Remotes) != 1 || res.Project.Root != main.Dir {
		t.Fatalf("a later clone took the root: %+v", p)
	}

	// The root's remotes are read again from its own Git config.
	main.Git("remote", "add", "upstream", "https://github.com/up/r")
	create(t, e, CreateOptions{Repo: temp.Dir})
	if p := rootOf(t, e, id); p.Root != main.Dir || len(p.Remotes) != 2 || p.Remotes[1].Name != "upstream" {
		t.Fatalf("remotes not refreshed from the root: %+v", p)
	}

	// The root removed: the next create's folder takes its place.
	if err := os.RemoveAll(main.Dir); err != nil {
		t.Fatal(err)
	}
	create(t, e, CreateOptions{Repo: temp.Dir})
	if p := rootOf(t, e, id); p.Root != temp.Dir || len(p.Remotes) != 2 || p.Remotes[0].Name != "fork" {
		t.Fatalf("a removed root stayed: %+v", p)
	}

	// The root is another repository's clone now.
	temp.Git("remote", "set-url", "origin", "https://github.com/o/other")
	third := spelled(t, ghURL)
	create(t, e, CreateOptions{Repo: third.Dir})
	if p := rootOf(t, e, id); p.Root != third.Dir || len(p.Remotes) != 1 {
		t.Fatalf("a root of another repository stayed: %+v", p)
	}

	// The root is no longer a repository.
	if err := os.RemoveAll(filepath.Join(third.Dir, ".git")); err != nil {
		t.Fatal(err)
	}
	fourth := spelled(t, ghURL)
	create(t, e, CreateOptions{Repo: fourth.Dir})
	if p := rootOf(t, e, id); p.Root != fourth.Dir {
		t.Fatalf("a root that isn't a repository stayed: %+v", p)
	}

	// A linked worktree recorded as the root (before projects were
	// rooted at the main working copy) doesn't hold.
	linked := filepath.Join(t.TempDir(), "linked")
	fourth.Git("worktree", "add", "--detach", linked)
	p := rootOf(t, e, id)
	p.Root = linked
	if err := e.writeProject(p); err != nil {
		t.Fatal(err)
	}
	fifth := spelled(t, ghURL)
	create(t, e, CreateOptions{Repo: fifth.Dir})
	if p := rootOf(t, e, id); p.Root != fifth.Dir {
		t.Fatalf("a linked worktree stayed the root: %+v", p)
	}

	// A project without remotes: a linked worktree's create keeps the
	// main working copy.
	plain := gittest.Init(t)
	plain.Write("a.txt", "a\n", 0o644)
	plain.Commit("one")
	pc := create(t, e, CreateOptions{Repo: plain.Dir})
	lw := filepath.Join(t.TempDir(), "lw")
	plain.Git("worktree", "add", "--detach", lw)
	lc := create(t, e, CreateOptions{Repo: lw})
	if lc.Project.ID != pc.Project.ID || rootOf(t, e, pc.Project.ID).Root != plain.Dir {
		t.Fatalf("linked worktree: %+v", lc.Project)
	}
}

func TestProjectNames(t *testing.T) {
	for _, c := range []struct {
		p           Project
		name, short string
	}{
		{Project{ID: "proj_a", IdentityKind: IdentityRemote, Identity: "git@github.com:fantashley/pair-tree.git", Root: "/tmp/renovate.x"}, "fantashley/pair-tree", "pair-tree"},
		{Project{ID: "proj_a", IdentityKind: IdentityRemote, Identity: "https://gitlab.com/group/sub/app", Root: "/src/app"}, "group/sub/app", "app"},
		{Project{ID: "proj_a", IdentityKind: IdentityRemote, Identity: "ssh://me@host.example/srv/git/team/app.git", Root: "/src/x"}, "team/app", "app"},
		{Project{ID: "proj_a", IdentityKind: IdentityRemote, Identity: "https://host.example/app.git/"}, "app", "app"},
		// No canonical form: the root folder's name.
		{Project{ID: "proj_a", IdentityKind: IdentityRemote, Identity: "github-personal:o/r", Root: "/src/dotfiles"}, "dotfiles", "dotfiles"},
		{Project{ID: "proj_a", IdentityKind: IdentityRemote, Identity: "/srv/git/app.git", Root: "/src/app"}, "app", "app"},
		{Project{ID: "proj_a", IdentityKind: IdentityPath, Identity: "/src/scratch", Root: "/src/scratch"}, "scratch", "scratch"},
		// A path identity that looks like a URL is still a path.
		{Project{ID: "proj_a", IdentityKind: IdentityPath, Identity: "https://github.com/o/r", Root: "/src/odd"}, "odd", "odd"},
		// Pulled, with no root here.
		{Project{ID: "proj_a", IdentityKind: IdentityRemote, Identity: "github-personal:o/r"}, "github-personal:o/r", "github-personal:o/r"},
		{Project{ID: "proj_a", IdentityKind: IdentityPath}, "proj_a", "proj_a"},
	} {
		if n, s := c.p.Name(), c.p.ShortName(); n != c.name || s != c.short {
			t.Errorf("%s %q at %q: %q, %q; want %q, %q", c.p.IdentityKind, c.p.Identity, c.p.Root, n, s, c.name, c.short)
		}
	}
	e := newEngine(t)
	c := create(t, e, CreateOptions{Repo: spelled(t, "git@github.com:o/r.git").Dir})
	l, err := e.ListProjects()
	if err != nil || len(l.Projects) != 1 || l.Projects[0].Name != "o/r" || l.Projects[0].ShortName != "r" || l.Projects[0].Root != c.Project.Root {
		t.Fatalf("list: %+v %v", l, err)
	}
}

func TestSetProjectRoot(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	main := spelled(t, ghURL)
	first := create(t, e, CreateOptions{Repo: main.Dir})
	id := first.Project.ID
	second := spelled(t, "git@github.com:o/r.git")
	second.Git("remote", "add", "fork", "https://user:secret@github.com/me/r")
	create(t, e, CreateOptions{Repo: second.Dir})

	show, err := e.ProjectRootOf(ctx, second.Dir)
	if err != nil || show.Project != id || show.Root != main.Dir || show.Problem != "" || show.Name != "o/r" || len(show.Remotes) != 1 {
		t.Fatalf("show: %+v %v", show, err)
	}

	// Interrupted before the write: nothing changed.
	crash := errors.New("crash")
	e.step = func(name string) error {
		if name == "project-root" {
			return crash
		}
		return nil
	}
	_, err = e.SetProjectRoot(ctx, second.Dir)
	e.step = nil
	if !errors.Is(err, crash) || rootOf(t, e, id).Root != main.Dir {
		t.Fatalf("interrupted set: %v, %+v", err, rootOf(t, e, id))
	}

	set, err := e.SetProjectRoot(ctx, second.Dir)
	if err != nil || set.Project != id || set.Root != second.Dir || set.Previous != main.Dir || !set.Changed {
		t.Fatalf("set: %+v %v", set, err)
	}
	p := rootOf(t, e, id)
	want := []gitx.Remote{{Name: "fork", URL: "https://github.com/me/r"}, {Name: "origin", URL: "git@github.com:o/r.git"}}
	if p.Root != second.Dir || len(p.Remotes) != 2 || p.Remotes[0] != want[0] || p.Remotes[1] != want[1] {
		t.Fatalf("project.json: %+v", p)
	}
	if !p.Created.Equal(first.Project.Created) || p.Identity != first.Project.Identity {
		t.Errorf("set changed more than the root: %+v", p)
	}
	// Again: nothing to write.
	if set, err = e.SetProjectRoot(ctx, second.Dir); err != nil || set.Changed || set.Previous != "" || set.Root != second.Dir {
		t.Fatalf("set again: %+v %v", set, err)
	}
	// A later create leaves the chosen root.
	create(t, e, CreateOptions{Repo: main.Dir})
	if p := rootOf(t, e, id); p.Root != second.Dir {
		t.Fatalf("create moved a set root: %+v", p)
	}
	// An adopted checkout names its worktree's project.
	if _, err := e.AdoptFolder(ctx, main.Dir); err != nil {
		t.Fatal(err)
	}
	if set, err = e.SetProjectRoot(ctx, main.Dir); err != nil || set.Root != main.Dir || set.Previous != second.Dir || set.Project != id {
		t.Fatalf("set to a checkout: %+v %v", set, err)
	}

	refused := func(name, dir, text string) {
		t.Helper()
		before := rootOf(t, e, id)
		_, err := e.SetProjectRoot(ctx, dir)
		if err == nil || !strings.Contains(err.Error(), text) {
			t.Errorf("%s: %v, want %q", name, err, text)
		}
		if after := rootOf(t, e, id); after.Root != before.Root || len(after.Remotes) != len(before.Remotes) {
			t.Errorf("%s: project changed: %+v", name, after)
		}
	}
	refused("missing", filepath.Join(t.TempDir(), "none"), "no such file")
	refused("not a repository", t.TempDir(), ErrNotProjectFolder.Error())
	sub := filepath.Join(second.Dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	refused("a subfolder", sub, ErrNotProjectFolder.Error())
	linked := filepath.Join(t.TempDir(), "linked")
	second.Git("worktree", "add", "--detach", linked)
	refused("a linked worktree", linked, "linked worktree of "+second.Dir)
	refused("no project", spelled(t, "https://github.com/o/unrecorded").Dir, "no project is recorded")
	managed := filepath.Join(t.TempDir(), "co")
	if _, err := e.Mount(ctx, MountOptions{Worktree: first.Worktree.ID, Dir: managed}); err != nil {
		t.Fatal(err)
	}
	refused("a managed checkout", managed, "managed checkout")
	// A checkout whose clone now names another repository.
	main.Git("remote", "set-url", "origin", "https://github.com/o/other")
	refused("another repository's clone", main.Dir, "isn't a working copy of project "+id)
	// Without the checkout, such a clone is another project's (none
	// here). Its create moves the root, which is main, no longer the
	// project's.
	moved := spelled(t, ghURL)
	create(t, e, CreateOptions{Repo: moved.Dir})
	if p := rootOf(t, e, id); p.Root != moved.Dir {
		t.Fatalf("root %s, want %s", p.Root, moved.Dir)
	}
	moved.Git("remote", "set-url", "origin", "https://github.com/o/other")
	refused("a clone moved elsewhere", moved.Dir, "no project is recorded")

	// The root shown once it no longer holds.
	if show, err = e.ProjectRootOf(ctx, second.Dir); err != nil || show.Root != moved.Dir || !strings.Contains(show.Problem, "no longer a repository of the project") {
		t.Fatalf("show a root of another repository: %+v %v", show, err)
	}
	if _, err := e.SetProjectRoot(ctx, second.Dir); err != nil {
		t.Fatal(err)
	}
	third := spelled(t, ghURL)
	if err := os.RemoveAll(second.Dir); err != nil {
		t.Fatal(err)
	}
	if show, err = e.ProjectRootOf(ctx, third.Dir); err != nil || show.Root != second.Dir || show.Problem != "the folder is gone" {
		t.Fatalf("show a removed root: %+v %v", show, err)
	}

	// Another project's clone sets its own project's root.
	other := spelled(t, "https://github.com/o/two")
	oc := create(t, e, CreateOptions{Repo: other.Dir})
	other2 := spelled(t, "https://github.com/o/two")
	if set, err = e.SetProjectRoot(ctx, other2.Dir); err != nil || set.Project != oc.Project.ID || set.Root != other2.Dir {
		t.Fatalf("another project: %+v %v", set, err)
	}
	if p := rootOf(t, e, id); p.Root != second.Dir {
		t.Errorf("another project's set changed this one: %+v", p)
	}
}

// A root that can't be judged is kept: only a root known not to hold is
// replaced.
func TestProjectRootInconclusive(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	main := spelled(t, ghURL)
	first := create(t, e, CreateOptions{Repo: main.Dir})
	id := first.Project.ID
	temp := spelled(t, ghURL)
	temp.Git("remote", "add", "fork", "https://github.com/me/r")

	// Git can't read the root's configuration for now.
	config := filepath.Join(main.Dir, ".git", "config")
	good, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("[core\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := e.CreateWorktree(ctx, CreateOptions{Repo: temp.Dir})
	if err != nil || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "can't be checked") {
		t.Fatalf("create beside an unreadable root: %+v %v", res, err)
	}
	if p := rootOf(t, e, id); p.Root != main.Dir || len(p.Remotes) != 1 || res.Project.Root != main.Dir {
		t.Fatalf("an unreadable root was replaced: %+v", p)
	}
	show, err := e.ProjectRootOf(ctx, temp.Dir)
	if err != nil || show.Root != main.Dir || show.Problem != "" || show.Unchecked == "" {
		t.Fatalf("show: %+v %v", show, err)
	}
	if err := os.WriteFile(config, good, 0o644); err != nil {
		t.Fatal(err)
	}
	if res, err = e.CreateWorktree(ctx, CreateOptions{Repo: temp.Dir}); err != nil || len(res.Warnings) != 0 || rootOf(t, e, id).Root != main.Dir {
		t.Fatalf("create once it reads again: %+v %v", res, err)
	}

	// The root's .git can't be read: Git calls it no repository, which
	// isn't known while a .git is there.
	if os.Getuid() != 0 {
		dotgit := filepath.Join(main.Dir, ".git")
		if err := os.Chmod(dotgit, 0); err != nil {
			t.Fatal(err)
		}
		res, err := e.CreateWorktree(ctx, CreateOptions{Repo: temp.Dir})
		os.Chmod(dotgit, 0o755)
		if err != nil || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "can't be checked") || rootOf(t, e, id).Root != main.Dir {
			t.Fatalf("create beside a root with an unreadable .git: %+v %v, root %s", res, err, rootOf(t, e, id).Root)
		}
	}

	// The root's parent can't be searched.
	if os.Getuid() != 0 {
		parent := filepath.Join(t.TempDir(), "parent")
		if err := os.Mkdir(parent, 0o755); err != nil {
			t.Fatal(err)
		}
		inner := filepath.Join(parent, "clone")
		if out, err := exec.Command("git", "clone", "-q", main.Dir, inner).CombinedOutput(); err != nil {
			t.Fatalf("clone: %v\n%s", err, out)
		}
		setOrigin(t, inner, ghURL)
		// t.TempDir is under /var on macOS, a link to /private/var: roots
		// are stored with links resolved.
		if inner, err = filepath.EvalSymlinks(inner); err != nil {
			t.Fatal(err)
		}
		if _, err := e.SetProjectRoot(ctx, inner); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(parent, 0); err != nil {
			t.Fatal(err)
		}
		res, err := e.CreateWorktree(ctx, CreateOptions{Repo: temp.Dir})
		os.Chmod(parent, 0o755)
		if err != nil || len(res.Warnings) != 1 || rootOf(t, e, id).Root != inner {
			t.Fatalf("create beside an unreachable root: %+v %v, root %s", res, err, rootOf(t, e, id).Root)
		}
	}

	// A file where the root was: known not to hold.
	if _, err := e.SetProjectRoot(ctx, main.Dir); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(main.Dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(main.Dir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	create(t, e, CreateOptions{Repo: temp.Dir})
	if p := rootOf(t, e, id); p.Root != temp.Dir {
		t.Fatalf("a file stayed the root: %+v", p)
	}
}

// The setter records the folder as it is under the project's lock.
func TestSetProjectRootRereads(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	main := spelled(t, ghURL)
	id := create(t, e, CreateOptions{Repo: main.Dir}).Project.ID
	second := spelled(t, ghURL)
	create(t, e, CreateOptions{Repo: second.Dir})
	during := func(f func()) {
		e.step = func(name string) error {
			if name == "project-root-locked" {
				f()
			}
			return nil
		}
		t.Cleanup(func() { e.step = nil })
	}

	// A remote added while it waited for the lock is recorded.
	during(func() { second.Git("remote", "add", "late", "https://github.com/late/r") })
	set, err := e.SetProjectRoot(ctx, second.Dir)
	if err != nil || len(set.Remotes) != 2 || set.Remotes[0].Name != "late" || len(rootOf(t, e, id).Remotes) != 2 {
		t.Fatalf("set: %+v %v", set, err)
	}
	// The clone pointed at another repository meanwhile: refused.
	third := spelled(t, ghURL)
	create(t, e, CreateOptions{Repo: third.Dir})
	during(func() { third.Git("remote", "set-url", "origin", "https://github.com/o/other") })
	if _, err := e.SetProjectRoot(ctx, third.Dir); err == nil || !strings.Contains(err.Error(), "no project is recorded") {
		t.Fatalf("set a clone that moved meanwhile: %v", err)
	}
	// The folder removed meanwhile: refused.
	fourth := spelled(t, ghURL)
	during(func() { os.RemoveAll(fourth.Dir) })
	if _, err := e.SetProjectRoot(ctx, fourth.Dir); err == nil {
		t.Fatal("set a folder removed meanwhile")
	}
	e.step = nil
	if p := rootOf(t, e, id); p.Root != second.Dir {
		t.Fatalf("a refused set changed the root: %+v", p)
	}

	// PairDB can't say whether the folder is a checkout: refused, not
	// taken for an ordinary clone.
	managed := filepath.Join(t.TempDir(), "co")
	w := create(t, e, CreateOptions{Repo: main.Dir}).Worktree
	mount(t, e, MountOptions{Worktree: w.ID, Dir: managed})
	other := create(t, e, CreateOptions{Repo: second.Dir}).Worktree
	doc, err := e.worktreePath(other.ID, WorktreeFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(doc, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SetProjectRoot(ctx, managed); err == nil || errors.Is(err, ErrNotProjectFolder) {
		t.Fatalf("set a managed checkout with an unreadable worktree record: %v", err)
	}
	if p := rootOf(t, e, id); p.Root != second.Dir {
		t.Fatalf("root %s", p.Root)
	}
}

// The recorded remotes are the root's own, not those of the linked
// worktree a create ran in.
func TestProjectRootRemotesOfMain(t *testing.T) {
	e := newEngine(t)
	main := spelled(t, ghURL)
	main.Git("config", "extensions.worktreeConfig", "true")
	linked := filepath.Join(t.TempDir(), "linked")
	main.Git("worktree", "add", "--detach", linked)
	git := func(dir string, args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git(linked, "config", "--worktree", "remote.only-here.url", "https://github.com/x/y")
	// The first create, from the linked worktree.
	c := create(t, e, CreateOptions{Repo: linked})
	p := rootOf(t, e, c.Project.ID)
	if p.Root != main.Dir || len(p.Remotes) != 1 || p.Remotes[0].Name != "origin" {
		t.Fatalf("first create in a linked worktree: %+v", p)
	}
	// And a later one, the root being its main working copy.
	main.Git("remote", "add", "upstream", "https://github.com/up/r")
	create(t, e, CreateOptions{Repo: linked})
	if p := rootOf(t, e, c.Project.ID); p.Root != main.Dir || len(p.Remotes) != 2 || p.Remotes[1].Name != "upstream" {
		t.Fatalf("later create in a linked worktree: %+v", p)
	}
}

// A linked worktree's remotes never stand in for a main working copy
// that can't be read, and a candidate that isn't needed doesn't stop a
// create.
func TestProjectRootCandidateUnreadable(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	git := func(dir string, args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	// withLinked makes a clone with a linked worktree that has a remote
	// of its own.
	withLinked := func(url string) (*gittest.Repo, string) {
		main := spelled(t, url)
		main.Git("config", "extensions.worktreeConfig", "true")
		linked := filepath.Join(t.TempDir(), "linked")
		main.Git("worktree", "add", "--detach", linked)
		git(linked, "config", "--worktree", "remote.only-here.url", "https://github.com/x/y")
		return main, linked
	}
	breakMain := func(main *gittest.Repo) {
		t.Helper()
		// Its own worktree-specific configuration sends Git elsewhere;
		// the linked worktree still works.
		git(main.Dir, "config", "--worktree", "core.worktree", filepath.Join(main.Dir, "missing"))
	}

	// An existing project whose root is the main working copy: its
	// document stays.
	main, linked := withLinked(ghURL)
	id := create(t, e, CreateOptions{Repo: main.Dir}).Project.ID
	before := rootOf(t, e, id)
	breakMain(main)
	res, err := e.CreateWorktree(ctx, CreateOptions{Repo: linked})
	if err != nil || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "main working copy") {
		t.Fatalf("create in a linked worktree of an unreadable main: %+v %v", res, err)
	}
	if p := rootOf(t, e, id); p.Root != before.Root || len(p.Remotes) != 1 || p.Remotes[0] != before.Remotes[0] {
		t.Fatalf("project.json changed: %+v", p)
	}

	// A new project: recorded without a root, never with the linked
	// worktree's remotes; a later create gives it one.
	main2, linked2 := withLinked("https://github.com/o/second")
	breakMain(main2)
	res, err = e.CreateWorktree(ctx, CreateOptions{Repo: linked2})
	if err != nil || !res.ProjectCreated || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "without a root") {
		t.Fatalf("first create in a linked worktree of an unreadable main: %+v %v", res, err)
	}
	if p := rootOf(t, e, res.Project.ID); p.Root != "" || len(p.Remotes) != 0 {
		t.Fatalf("project.json: %+v", p)
	}
	clone := spelled(t, "https://github.com/o/second")
	create(t, e, CreateOptions{Repo: clone.Dir})
	if p := rootOf(t, e, res.Project.ID); p.Root != clone.Dir || len(p.Remotes) != 1 {
		t.Fatalf("a later create gave no root: %+v", p)
	}

	// A healthy root elsewhere: a candidate that couldn't be recorded
	// isn't needed, so the create neither fails nor warns.
	main3, linked3 := withLinked("https://github.com/o/second")
	git(main3.Dir, "config", "--worktree", "remote.odd.url", "https://example.com/\xff")
	res, err = e.CreateWorktree(ctx, CreateOptions{Repo: linked3})
	if err != nil || len(res.Warnings) != 0 || rootOf(t, e, res.Project.ID).Root != clone.Dir {
		t.Fatalf("create with an unrecordable candidate beside a healthy root: %+v %v", res, err)
	}
}

// A path or remote that isn't valid UTF-8 is never written.
func TestProjectRootInvalidUTF8(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	main := spelled(t, ghURL)
	id := create(t, e, CreateOptions{Repo: main.Dir}).Project.ID
	before := rootOf(t, e, id)

	bad := filepath.Join(t.TempDir(), "bad\xffname")
	if out, err := exec.Command("git", "clone", "-q", main.Dir, bad).CombinedOutput(); err != nil {
		t.Skipf("this file system refuses the name: %v\n%s", err, out)
	}
	setOrigin(t, bad, ghURL)
	if _, err := e.SetProjectRoot(ctx, bad); err == nil || !strings.Contains(err.Error(), "valid UTF-8") {
		t.Fatalf("set a folder with an invalid name: %v", err)
	}
	// The retained root gains a remote whose URL isn't UTF-8.
	main.Git("remote", "add", "odd", "https://example.com/\xff")
	temp := spelled(t, ghURL)
	res, err := e.CreateWorktree(ctx, CreateOptions{Repo: temp.Dir})
	if err != nil || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "valid UTF-8") {
		t.Fatalf("create: %+v %v", res, err)
	}
	if p := rootOf(t, e, id); p.Root != before.Root || len(p.Remotes) != 1 || p.Remotes[0] != before.Remotes[0] {
		t.Fatalf("project.json changed: %+v", p)
	}
}

// A checkout whose worktree still names a dropped project shows the
// survivor's root.
func TestProjectRootAfterJoin(t *testing.T) {
	ctx := context.Background()
	m, _, _ := twoMachines(t)
	sc := duplicate(t, m)
	m.join(t, sc.old, sc.canon)
	w, err := m.e.Worktree(sc.wOld)
	if err != nil {
		t.Fatal(err)
	}
	// As a worktree pulled after the join would be.
	w.Project = sc.old
	doc, err := m.e.worktreePath(w.ID, WorktreeFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.e.s.WriteJSON(doc, w); err != nil {
		t.Fatal(err)
	}
	show, err := m.e.ProjectRootOf(ctx, sc.coOld)
	if err != nil || show.Project != sc.canon || show.Root != rootOf(t, m.e, sc.canon).Root {
		t.Fatalf("show: %+v %v", show, err)
	}
}

// A linked worktree whose main working copy's path isn't UTF-8 is
// refused before any project is written: the path would be the
// project's identity.
func TestCreateMainPathInvalidUTF8(t *testing.T) {
	e := newEngine(t)
	src := gittest.Init(t)
	src.Write("a.txt", "a\n", 0o644)
	src.Commit("one")
	bad := filepath.Join(t.TempDir(), "bad\xffname")
	if out, err := exec.Command("git", "clone", "-q", src.Dir, bad).CombinedOutput(); err != nil {
		t.Skipf("this file system refuses the name: %v\n%s", err, out)
	}
	linked := filepath.Join(t.TempDir(), "linked")
	for _, args := range [][]string{{"remote", "remove", "origin"}, {"worktree", "add", "--detach", linked}} {
		if out, err := exec.Command("git", append([]string{"-C", bad}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	_, err := e.CreateWorktree(context.Background(), CreateOptions{Repo: linked})
	if err == nil || !strings.Contains(err.Error(), "valid UTF-8") {
		t.Fatalf("create: %v", err)
	}
	if ps, err := e.projects(); err != nil || len(ps) != 0 {
		t.Fatalf("projects after a refused create: %+v %v", ps, err)
	}
	if ents, _ := os.ReadDir(filepath.Join(e.s.Root(), "projects")); len(ents) != 0 {
		t.Fatalf("project folders after a refused create: %v", ents)
	}
	if wts, err := e.ListWorktrees(""); err != nil || len(wts) != 0 {
		t.Fatalf("worktrees after a refused create: %+v %v", wts, err)
	}

	// Identified by a URL, with a healthy root elsewhere: the main
	// working copy's path is neither the identity nor recorded, so the
	// create goes through and the root stays.
	healthy := spelled(t, ghURL)
	id := create(t, e, CreateOptions{Repo: healthy.Dir}).Project.ID
	if out, err := exec.Command("git", "-C", bad, "remote", "add", "origin", ghURL).CombinedOutput(); err != nil {
		t.Fatalf("remote add: %v\n%s", err, out)
	}
	res, err := e.CreateWorktree(context.Background(), CreateOptions{Repo: linked})
	if err != nil || res.Project.ID != id || len(res.Warnings) != 0 {
		t.Fatalf("create with a URL identity: %+v %v", res, err)
	}
	if p := rootOf(t, e, id); p.Root != healthy.Dir || len(p.Remotes) != 1 {
		t.Fatalf("root: %+v", p)
	}
	// Once that root is gone, the candidate is needed and can't be
	// recorded: the document stays, with a warning.
	if err := os.RemoveAll(healthy.Dir); err != nil {
		t.Fatal(err)
	}
	res, err = e.CreateWorktree(context.Background(), CreateOptions{Repo: linked})
	if err != nil || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "valid UTF-8") || rootOf(t, e, id).Root != healthy.Dir {
		t.Fatalf("create needing an unrecordable candidate: %+v %v", res, err)
	}
}
