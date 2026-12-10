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
	"github.com/fantashley/pair-tree/internal/jjx"
	"github.com/fantashley/pair-tree/internal/store"
)

// wsRepo is a repository with a commit on main and an uncommitted
// change, for workspace tests.
func wsRepo(t *testing.T) (*Engine, *gittest.Repo) {
	t.Helper()
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Write(".gitignore", "*.env\n", 0o644)
	r.Commit("one")
	r.Write("dirty.txt", "uncommitted\n", 0o644)
	return e, r
}

// checkGone checks that the workspace at dir is removed: no folder, no
// staged leftover beside it, no Git registration, no record, and no
// checkout there, while its worktree stays.
func checkGone(t *testing.T, e *Engine, main, dir, worktree string) {
	t.Helper()
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s is still there: %v", dir, err)
	}
	entries, err := os.ReadDir(filepath.Dir(dir))
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if strings.Contains(ent.Name(), ".pairtree-removed-") {
			t.Errorf("left %s", ent.Name())
		}
	}
	if list := gitOut(t, main, "worktree", "list", "--porcelain"); strings.Contains(list, dir+"\n") {
		t.Errorf("Git still lists %s:\n%s", dir, list)
	}
	if left, err := os.ReadDir(filepath.Join(e.s.Root(), "workspaces")); err != nil || len(left) != 0 {
		t.Errorf("records left: %v %v", left, err)
	}
	if _, _, err := e.CheckoutAt(dir); !errors.Is(err, ErrNotFound) {
		t.Errorf("checkout at %s: %v", dir, err)
	}

	if worktree != "" {
		w, err := e.Worktree(worktree)
		if err != nil {
			t.Fatal(err)
		}
		if len(w.Checkouts) != 0 {
			t.Errorf("worktree %s still lists %v", w.ID, w.Checkouts)
		}
	}
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func TestWorkspaceAddRemoveGit(t *testing.T) {
	e, r := wsRepo(t)
	ctx := context.Background()
	head := strings.TrimSpace(gitOut(t, r.Dir, "rev-parse", "HEAD"))
	var told string
	add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, OnPath: func(p string) { told = p }})
	if err != nil {
		t.Fatal(err)
	}
	want := r.Dir + "-2"
	if add.Path != want || told != want || add.Name != "2" || add.VCS != WorkspaceGit || add.Base != head || add.Resumed {
		t.Fatalf("added %+v (told %s)", add, told)
	}
	if len(add.Warnings) != 1 || !strings.Contains(add.Warnings[0], "uncommitted changes") {
		t.Errorf("warnings %q", add.Warnings)
	}
	if _, err := os.Lstat(filepath.Join(want, "dirty.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the uncommitted change was carried: %v", err)
	}
	if read(t, want, "a.txt") != "a\n" {
		t.Error("a.txt")
	}
	w, ref, err := e.CheckoutAt(want)
	if err != nil || w.ID != add.Worktree || ref.ID != add.Checkout || w.BaseCommit != head || w.Owner != "" {
		t.Fatalf("checkout %+v %+v %v", w, ref, err)
	}
	// One project with the main working copy, whose folder it keeps.
	p, err := e.Project(w.Project)
	if err != nil {
		t.Fatal(err)
	}
	if p.Root != r.Dir || p.IdentityKind != IdentityPath || p.Identity != r.Dir {
		t.Errorf("project %+v", p)
	}
	main, err := e.AdoptFolder(ctx, r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if main.Worktree.Project != w.Project {
		t.Errorf("projects %s and %s", main.Worktree.Project, w.Project)
	}

	// The next one, from the workspace, goes beside the main one too.
	add3, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: want})
	if err != nil {
		t.Fatal(err)
	}
	if add3.Path != r.Dir+"-3" || len(add3.Warnings) != 0 {
		t.Errorf("third %+v", add3)
	}
	named, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "feat"})
	if err != nil || named.Path != r.Dir+"-feat" {
		t.Fatalf("named %+v %v", named, err)
	}
	if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "feat"}); err == nil || !strings.Contains(err.Error(), "already") {
		t.Errorf("a second add of feat: %v", err)
	}
	if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "Feat"}); err == nil {
		t.Error("an upper-case name")
	}

	// Remove refuses what isn't kept, one thing at a time.
	opts := WorkspaceRemoveOptions{Cwd: r.Dir}
	refused := func(what string) {
		t.Helper()
		if _, err := e.WorkspaceRemove(ctx, want, opts); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), what) {
			t.Fatalf("remove: %v, want a refusal about %q", err, what)
		}
		if _, _, err := e.CheckoutAt(want); err != nil {
			t.Fatalf("refused, but: %v", err)
		}
	}
	write(t, want, "a.txt", "edited\n", 0o644)
	refused("not synced")
	if _, err := e.Sync(ctx, want, SyncOptions{Agent: "claude-code"}); err != nil {
		t.Fatal(err)
	}
	refused("uncommitted change")
	gitOut(t, want, "commit", "-qam", "edit")
	refused("commits not recorded")
	if _, err := e.Sync(ctx, want, SyncOptions{}); err != nil {
		t.Fatal(err)
	}
	refused("no branch or other ref")
	gitOut(t, want, "branch", "edit")
	write(t, want, "local.env", "SECRET=1\n", 0o644)
	refused("Git ignores")
	if _, err := e.WorkspaceRemove(ctx, want, WorkspaceRemoveOptions{Cwd: filepath.Join(want, ".")}); err == nil || !strings.Contains(err.Error(), "runs in it") {
		t.Errorf("removing the folder it runs in: %v", err)
	}
	if _, err := e.WorkspaceRemove(ctx, r.Dir, opts); !errors.Is(err, ErrWorkspaceRefused) {
		t.Errorf("removing the main working copy: %v", err)
	}
	rm, err := e.WorkspaceRemove(ctx, want, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if rm.Path != want || rm.Worktree != add.Worktree || rm.Checkout != add.Checkout || len(rm.Dropped) != 1 || !strings.Contains(rm.Dropped[0], "local.env") {
		t.Errorf("removed %+v", rm)
	}
	checkGone(t, e, r.Dir, want, add.Worktree)
	// The history stays.
	if st, err := e.Head(add.Worktree); err != nil || st.Seq == 0 {
		t.Errorf("head %+v %v", st, err)
	}

	// By name, from anywhere in the repository.
	p3, err := e.ResolveWorkspace(ctx, "3", r.Dir)
	if err != nil || p3 != add3.Path {
		t.Fatalf("resolve 3: %s %v", p3, err)
	}
	if _, err := e.WorkspaceRemove(ctx, p3, opts); err != nil {
		t.Fatal(err)
	}
	checkGone(t, e, r.Dir, p3, add3.Worktree)
}

func TestWorkspaceRemoveLockedAndManaged(t *testing.T) {
	e, r := wsRepo(t)
	ctx := context.Background()
	add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
	if err != nil {
		t.Fatal(err)
	}
	gitOut(t, r.Dir, "worktree", "lock", add.Path)
	opts := WorkspaceRemoveOptions{Cwd: r.Dir, Force: true}
	if _, err := e.WorkspaceRemove(ctx, add.Path, opts); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "unlock") {
		t.Fatalf("a locked worktree: %v", err)
	}
	gitOut(t, r.Dir, "worktree", "unlock", add.Path)
	if _, err := e.WorkspaceRemove(ctx, add.Path, opts); err != nil {
		t.Fatal(err)
	}
	checkGone(t, e, r.Dir, add.Path, add.Worktree)

	m, err := e.Mount(ctx, MountOptions{Worktree: add.Worktree})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.WorkspaceRemove(ctx, m.Path, opts); !errors.Is(err, ErrWorkspaceRefused) {
		t.Errorf("a managed checkout: %v", err)
	}
}

func TestWorkspaceAddInterrupted(t *testing.T) {
	steps := []string{"workspace-record", "workspace-create", "workspace-created", "workspace-adopt",
		"adopt-intent", "adopt-mount", "register", "adopt-done", "workspace-done"}
	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			e, r := wsRepo(t)
			ctx := context.Background()
			stopAt(e, step)
			opts := WorkspaceAddOptions{Dir: r.Dir, Name: "w"}
			if _, err := e.WorkspaceAdd(ctx, opts); !errors.Is(err, errCrash) {
				t.Fatalf("stopped at %s: %v", step, err)
			}
			e.step = nil
			// The source moves on meanwhile: the rerun keeps the base.
			base := strings.TrimSpace(gitOut(t, r.Dir, "rev-parse", "HEAD"))
			r.Commit("two")
			if step == "workspace-created" {
				// Git may have left it half made: nothing adopts it, and
				// the rerun is refused until remove --force cancels it.
				dir := r.Dir + "-w"
				if _, err := e.AdoptFolder(ctx, dir); !errors.Is(err, ErrWorkspaceHalfMade) {
					t.Fatalf("adopt: %v", err)
				}
				if _, err := e.WorkspaceAdd(ctx, opts); !errors.Is(err, ErrWorkspaceHalfMade) {
					t.Fatalf("rerun: %v", err)
				}
				if _, err := e.WorkspaceRemove(ctx, dir, WorkspaceRemoveOptions{Cwd: r.Dir}); !errors.Is(err, ErrWorkspaceRefused) {
					t.Fatalf("remove without --force: %v", err)
				}
				// Nothing proves Git finished it as the add's: the folder
				// is left for the person to remove.
				rm, err := e.WorkspaceRemove(ctx, dir, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true})
				if err != nil || len(rm.Warnings) != 1 || !strings.Contains(rm.Warnings[0], "git worktree remove --force") {
					t.Fatalf("cancel: %+v %v", rm, err)
				}
				gitOut(t, r.Dir, "worktree", "remove", "--force", dir)
				checkGone(t, e, r.Dir, dir, "")
				base = strings.TrimSpace(gitOut(t, r.Dir, "rev-parse", "HEAD"))
			}
			add, err := e.WorkspaceAdd(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			if add.Path != r.Dir+"-w" || add.Resumed != (step != "workspace-record" && step != "workspace-created") {
				t.Errorf("added %+v", add)
			}
			if step != "workspace-record" && add.Base != base {
				t.Errorf("base %s, want %s", add.Base, base)
			}
			w, ref, err := e.CheckoutAt(add.Path)
			if err != nil || ref.ID != add.Checkout || w.ID != add.Worktree {
				t.Fatalf("checkout %+v %v", ref, err)
			}
			if left, err := os.ReadDir(filepath.Join(e.s.Root(), "workspaces")); err != nil || len(left) != 0 {
				t.Errorf("records left: %v %v", left, err)
			}
			if left, err := os.ReadDir(filepath.Join(e.s.Root(), "adopt")); err != nil || len(left) != 0 {
				t.Errorf("adopts left: %v %v", left, err)
			}
			if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); err != nil {
				t.Fatal(err)
			}
			checkGone(t, e, r.Dir, add.Path, add.Worktree)
		})
	}
}

// An add whose creation stopped with a registration but no folder is
// refused until the registration is dropped (nothing proves it is the
// add's), then makes it again; one whose folder isn't the workspace is
// refused, and remove --force cancels it.
func TestWorkspaceAddLeftovers(t *testing.T) {
	e, r := wsRepo(t)
	ctx := context.Background()
	opts := WorkspaceAddOptions{Dir: r.Dir, Name: "w"}
	dir := r.Dir + "-w"
	stopAt(e, "workspace-create")
	if _, err := e.WorkspaceAdd(ctx, opts); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	e.step = nil
	gitOut(t, r.Dir, "worktree", "add", "--detach", dir, "HEAD")
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := e.WorkspaceAdd(ctx, opts); !errors.Is(err, ErrWorkspaceHalfMade) {
		t.Fatalf("retry with a registration left: %v", err)
	}
	gitOut(t, r.Dir, "worktree", "prune")
	add, err := e.WorkspaceAdd(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); err != nil {
		t.Fatal(err)
	}
	checkGone(t, e, r.Dir, dir, add.Worktree)

	// A folder no one registered.
	stopAt(e, "workspace-create")
	if _, err := e.WorkspaceAdd(ctx, opts); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	e.step = nil
	write(t, dir, "stray.txt", "x\n", 0o644)
	if _, err := e.WorkspaceAdd(ctx, opts); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("a stray folder: %v", err)
	}
	if _, err := e.WorkspaceRemove(ctx, dir, WorkspaceRemoveOptions{Cwd: r.Dir}); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("cancel without --force: %v", err)
	}
	// Nothing registers it as the add's: the folder is kept, the add
	// cancelled.
	rm, err := e.WorkspaceRemove(ctx, dir, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true})
	if err != nil || !rm.Resumed || len(rm.Warnings) != 1 || !strings.Contains(rm.Warnings[0], "left as it is") {
		t.Fatalf("cancel: %+v %v", rm, err)
	}
	if read(t, dir, "stray.txt") != "x\n" {
		t.Error("the stray folder was touched")
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	checkGone(t, e, r.Dir, dir, "")

	// An add stopped before it made anything is cancelled without
	// --force.
	stopAt(e, "workspace-create")
	if _, err := e.WorkspaceAdd(ctx, opts); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	e.step = nil
	p, err := e.ResolveWorkspace(ctx, "w", r.Dir)
	if err != nil || p != dir {
		t.Fatalf("resolve: %s %v", p, err)
	}
	if _, err := e.WorkspaceRemove(ctx, dir, WorkspaceRemoveOptions{Cwd: r.Dir}); err != nil {
		t.Fatal(err)
	}
	checkGone(t, e, r.Dir, dir, "")
}

func TestWorkspaceRemoveInterrupted(t *testing.T) {
	steps := []string{"workspace-token", "workspace-remove-record", "workspace-unlist", "workspace-unrecord",
		"workspace-forget", "workspace-forgot", "workspace-stage", "workspace-staged", "workspace-delete", "workspace-removed"}
	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			e, r := wsRepo(t)
			ctx := context.Background()
			add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
			if err != nil {
				t.Fatal(err)
			}
			opts := WorkspaceRemoveOptions{Cwd: r.Dir}
			stopAt(e, step)
			if _, err := e.WorkspaceRemove(ctx, add.Path, opts); !errors.Is(err, errCrash) {
				t.Fatalf("stopped at %s: %v", step, err)
			}
			e.step = nil
			recorded := step != "workspace-token" && step != "workspace-remove-record"
			if recorded {
				// Nothing adopts the folder meanwhile.
				if _, err := e.AdoptFolder(ctx, add.Path); err == nil && step != "workspace-unlist" {
					t.Error("adopted a folder being removed")
				}
			}
			p, err := e.ResolveWorkspace(ctx, add.Path, r.Dir)
			if err != nil {
				t.Fatal(err)
			}
			if step == "workspace-forgot" || step == "workspace-stage" {
				// Git no longer knows it: only --force finishes it.
				if _, err := e.WorkspaceRemove(ctx, p, opts); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "--force") {
					t.Fatalf("retry without --force: %v", err)
				}
				opts.Force = true
			}
			rm, err := e.WorkspaceRemove(ctx, p, opts)
			if err != nil {
				t.Fatal(err)
			}
			if rm.Resumed != recorded {
				t.Errorf("removed %+v", rm)
			}
			checkGone(t, e, r.Dir, add.Path, add.Worktree)
			if p, err := e.s.CheckoutPath(add.Checkout); err != nil {
				t.Fatal(err)
			} else if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("checkout record left: %v", err)
			}
			if left, err := os.ReadDir(filepath.Join(e.s.Root(), "adopt")); err == nil && len(left) != 0 {
				t.Errorf("adopt intents left: %v", left)
			}
		})
	}
}

// A folder made at the workspace's path after a remove was interrupted
// is left alone.
func TestWorkspaceRemoveReplaced(t *testing.T) {
	e, r := wsRepo(t)
	ctx := context.Background()
	add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
	if err != nil {
		t.Fatal(err)
	}
	stopAt(e, "workspace-forget")
	if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	e.step = nil
	gitOut(t, r.Dir, "worktree", "remove", "--force", add.Path)
	gitOut(t, r.Dir, "worktree", "add", "--detach", add.Path, "HEAD")
	rm, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir})
	if err != nil {
		t.Fatal(err)
	}
	if len(rm.Warnings) != 1 || !strings.Contains(rm.Warnings[0], "lacks its token") {
		t.Errorf("warnings %q", rm.Warnings)
	}
	if read(t, add.Path, "a.txt") != "a\n" {
		t.Error("the new folder was touched")
	}
	if list := gitOut(t, r.Dir, "worktree", "list", "--porcelain"); !strings.Contains(list, add.Path+"\n") {
		t.Errorf("its registration went:\n%s", list)
	}
}

// A bare repository's worktrees have no main working copy to go beside.
func TestWorkspaceAddBare(t *testing.T) {
	e, r := wsRepo(t)
	ctx := context.Background()
	bare := filepath.Join(t.TempDir(), "bare.git")
	gitOut(t, r.Dir, "clone", "-q", "--bare", r.Dir, bare)
	wt := filepath.Join(filepath.Dir(bare), "wt")
	gitOut(t, bare, "worktree", "add", "-q", "--detach", wt, "HEAD")
	if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: wt}); err == nil || !strings.Contains(err.Error(), "bare") {
		t.Errorf("add in a bare repository's worktree: %v", err)
	}
}

func jjRepo(t *testing.T) (*Engine, *gittest.Repo) {
	t.Helper()
	e, r := wsRepo(t)
	gittest.RequireJJ(t)
	gittest.JJ(t, r.Dir, "git", "init", "--colocate")
	return e, r
}

func TestWorkspaceAddRemoveJJ(t *testing.T) {
	e, r := jjRepo(t)
	ctx := context.Background()
	parent := gittest.JJ(t, r.Dir, "log", "--no-graph", "-r", "@-", "-T", "commit_id")
	add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "agent"})
	if err != nil {
		t.Fatal(err)
	}
	if add.VCS != WorkspaceJJ || add.Base != parent || add.Path != r.Dir+"-agent" {
		t.Fatalf("added %+v", add)
	}
	if len(add.Warnings) != 1 || !strings.Contains(add.Warnings[0], "uncommitted changes") {
		t.Errorf("warnings %q", add.Warnings)
	}
	if fi, err := os.Lstat(filepath.Join(add.Path, ".jj")); err != nil || !fi.IsDir() {
		t.Fatalf(".jj: %v", err)
	}
	if got := gittest.JJ(t, add.Path, "log", "--no-graph", "-r", "@-", "-T", "commit_id"); got != parent {
		t.Errorf("the workspace's @- is %s", got)
	}
	if list := gittest.JJ(t, r.Dir, "workspace", "list"); !strings.Contains(list, "agent:") {
		t.Errorf("jj workspaces:\n%s", list)
	}
	if _, _, err := e.CheckoutAt(add.Path); err != nil {
		t.Fatal(err)
	}
	st, err := e.Status(ctx, add.Path)
	if err != nil || len(st.Local) != 0 {
		t.Fatalf("status %+v %v", st, err)
	}
	// Work jj hasn't committed is refused.
	write(t, add.Path, "new.txt", "new\n", 0o644)
	if _, err := e.Sync(ctx, add.Path, SyncOptions{Agent: "claude-code"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "jj new") {
		t.Fatalf("remove: %v", err)
	}
	gittest.JJ(t, add.Path, "commit", "-m", "new")
	if _, err := e.Sync(ctx, add.Path, SyncOptions{}); err != nil {
		t.Fatal(err)
	}
	stopAt(e, "workspace-forgot") // jj has forgotten it: only --force finishes it
	if _, err := e.WorkspaceRemove(ctx, "agent", WorkspaceRemoveOptions{Cwd: r.Dir}); err == nil {
		t.Fatal("a name, not a folder")
	}
	p, err := e.ResolveWorkspace(ctx, "agent", r.Dir)
	if err != nil || p != add.Path {
		t.Fatalf("resolve: %s %v", p, err)
	}
	if _, err := e.WorkspaceRemove(ctx, p, WorkspaceRemoveOptions{Cwd: r.Dir}); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	e.step = nil
	if _, err := e.WorkspaceRemove(ctx, p, WorkspaceRemoveOptions{Cwd: r.Dir}); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("retry without --force: %v", err)
	}
	if _, err := e.WorkspaceRemove(ctx, p, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true}); err != nil {
		t.Fatal(err)
	}
	checkGone(t, e, r.Dir, add.Path, add.Worktree)
	if list := gittest.JJ(t, r.Dir, "workspace", "list"); strings.Contains(list, "agent:") {
		t.Errorf("jj still lists it:\n%s", list)
	}
	// Its commit stays in the repository.
	if got := gittest.JJ(t, r.Dir, "log", "--no-graph", "-r", `description(exact:"new\n")`, "-T", "description"); got != "new" {
		t.Errorf("the workspace's commit: %q", got)
	}
}

func TestWorkspaceAddJJTooOld(t *testing.T) {
	e, r := jjRepo(t)
	ctx := context.Background()
	real := findJJ
	t.Cleanup(func() { findJJ = real })
	findJJ = func(ctx context.Context) (*jjx.JJ, error) {
		j, err := real(ctx)
		if err != nil {
			return nil, err
		}
		j.Version = jjx.Version{0, 45, 0}
		return j, nil
	}
	if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir}); err == nil || !strings.Contains(err.Error(), "--git") {
		t.Fatalf("old jj: %v", err)
	}
	add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Git: true})
	if err != nil {
		t.Fatal(err)
	}
	if add.VCS != WorkspaceGit {
		t.Errorf("added %+v", add)
	}
	if _, err := os.Lstat(filepath.Join(add.Path, ".jj")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf(".jj in a Git worktree: %v", err)
	}
}

// A retry that finds the folder renamed aside before the phase was
// saved finishes from there, leaving a folder made at the path since.
func TestWorkspaceRemoveStagedReplaced(t *testing.T) {
	e, r := wsRepo(t)
	ctx := context.Background()
	add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
	if err != nil {
		t.Fatal(err)
	}
	stopAt(e, "workspace-staged")
	if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	e.step = nil
	if err := os.MkdirAll(add.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(add.Path, "mine"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	rm, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir})
	if err != nil {
		t.Fatal(err)
	}
	if len(rm.Warnings) != 0 {
		t.Errorf("warnings %q", rm.Warnings)
	}
	if read(t, add.Path, "mine") != "x" {
		t.Error("the new folder was touched")
	}
	entries, err := os.ReadDir(filepath.Dir(add.Path))
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if strings.Contains(ent.Name(), ".pairtree-removed-") {
			t.Errorf("left %s", ent.Name())
		}
	}
}

// Remove refuses, even with --force, a folder another checkout is in,
// and, without it, saves to conflicted paths kept in rescue slots.
func TestWorkspaceRemoveNestedAndKept(t *testing.T) {
	e, r := wsRepo(t)
	ctx := context.Background()
	add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
	if err != nil {
		t.Fatal(err)
	}
	// A managed mount of its worktree goes in the main working copy.
	m, err := e.Mount(ctx, MountOptions{Worktree: add.Worktree})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(m.Path, r.Dir+string(filepath.Separator)) {
		t.Errorf("mounted at %s", m.Path)
	}
	nested := filepath.Join(add.Path, "nested")
	if _, err := e.Mount(ctx, MountOptions{Worktree: add.Worktree, Dir: nested}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true}); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "inside it") {
		t.Fatalf("remove with a checkout inside: %v", err)
	}
	if _, err := os.Stat(filepath.Join(nested, "a.txt")); err != nil {
		t.Fatal(err)
	}
	w, err := e.Worktree(add.Worktree)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range w.Checkouts {
		if c.Path == nested {
			if err := e.unregister(w, &c); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.RemoveAll(nested); err != nil {
		t.Fatal(err)
	}
	slot := filepath.Join(add.Path, PairtreeDir, "rescued", "b_1", "0")
	if err := os.MkdirAll(slot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slot, keptFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "b_1/0") {
		t.Fatalf("remove with a kept save: %v", err)
	}
	rm, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(rm.Dropped, "\n"), "b_1/0") {
		t.Errorf("dropped %q", rm.Dropped)
	}
}

// A generated name skips numbers a Git registration or a pending
// record takes, though no folder is there.
func TestWorkspaceAddNameTaken(t *testing.T) {
	e, r := wsRepo(t)
	ctx := context.Background()
	gitOut(t, r.Dir, "worktree", "add", "--detach", r.Dir+"-2", "HEAD")
	if err := os.RemoveAll(r.Dir + "-2"); err != nil {
		t.Fatal(err)
	}
	stopAt(e, "workspace-create")
	if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "3"}); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	e.step = nil
	add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
	if err != nil {
		t.Fatal(err)
	}
	if add.Name != "4" || add.Path != r.Dir+"-4" {
		t.Errorf("added %+v", add)
	}
}

// A workspace of a repository without remotes is one project with its
// main working copy, whose folder project.json keeps.
func TestWorkspaceSameProject(t *testing.T) {
	e, r := wsRepo(t)
	ctx := context.Background()
	add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
	if err != nil {
		t.Fatal(err)
	}
	main, err := e.CreateWorktree(ctx, CreateOptions{Repo: r.Dir})
	if err != nil {
		t.Fatal(err)
	}
	w, err := e.Worktree(add.Worktree)
	if err != nil {
		t.Fatal(err)
	}
	if w.Project != main.Worktree.Project || main.Project.Root != r.Dir {
		t.Errorf("projects %s, %s (root %s)", w.Project, main.Worktree.Project, main.Project.Root)
	}
}

// A checked-out submodule may hold commits and work nothing else has:
// remove refuses it without --force, whatever its ignore setting.
func TestWorkspaceRemoveSubmodule(t *testing.T) {
	e, r := wsRepo(t)
	ctx := context.Background()
	sub := gittest.Init(t)
	sub.Write("s.txt", "s\n", 0o644)
	sub.Commit("sub")
	gitOut(t, r.Dir, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub.Dir, "nested")
	gitOut(t, r.Dir, "config", "-f", ".gitmodules", "submodule.nested.ignore", "all")
	gitOut(t, r.Dir, "add", ".gitmodules", "nested")
	gitOut(t, r.Dir, "commit", "-q", "-m", "submodule")
	add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
	if err != nil {
		t.Fatal(err)
	}
	gitOut(t, add.Path, "-c", "protocol.file.allow=always", "submodule", "update", "-q", "--init")
	if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "submodule") {
		t.Fatalf("remove: %v", err)
	}
	if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true}); err != nil {
		t.Fatal(err)
	}
	checkGone(t, e, r.Dir, add.Path, add.Worktree)
}

// Neither cancel nor forget touches a registration made at the path by
// someone else since: an add's half made folder isn't proof, and a Git
// registration that reuses the recorded one's name isn't the same
// folder.
func TestWorkspaceNotOurs(t *testing.T) {
	e, r := wsRepo(t)
	ctx := context.Background()
	dir := r.Dir + "-w"
	stopAt(e, "workspace-create")
	if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "w"}); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	e.step = nil
	gitOut(t, r.Dir, "worktree", "add", "--detach", dir, "HEAD")
	write(t, dir, "theirs.txt", "x\n", 0o644)
	rm, err := e.WorkspaceRemove(ctx, dir, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true})
	if err != nil || len(rm.Warnings) != 1 {
		t.Fatalf("cancel: %+v %v", rm, err)
	}
	if read(t, dir, "theirs.txt") != "x\n" {
		t.Fatal("their folder was touched")
	}

	gitDir, err := gitRegistration(dir, "ours")
	if err != nil || gitDir == "" {
		t.Fatalf("registration %s %v", gitDir, err)
	}
	gitOut(t, r.Dir, "worktree", "remove", "--force", dir)
	gitOut(t, r.Dir, "worktree", "add", "--detach", dir, "HEAD")
	if again, err := gitRegistration(dir, ""); err != nil || again != gitDir {
		t.Fatalf("Git named the new registration %s (was %s): %v", again, gitDir, err)
	}
	if w, err := removeGitAdmin(gitDir, "op", "ours", dir); err != nil || w != "" {
		t.Fatal(w, err)
	}
	if list := gitOut(t, r.Dir, "worktree", "list", "--porcelain"); !strings.Contains(list, dir+"\n") {
		t.Errorf("their registration went:\n%s", list)
	}
	if got, _ := gitRegistration(dir, ""); got != gitDir {
		t.Errorf("their registration moved: %s", got)
	}
}

// A registration left aside by a forget that stopped is settled by the
// retry: deleted if it is the workspace's (even one partly deleted when
// it stopped), else moved back. One an older version left aside under
// the name every operation used is deleted if it is the workspace's,
// else left.
func TestWorkspaceForgetAside(t *testing.T) {
	for _, mode := range []string{"aside", "deleting", "legacy"} {
		legacy := mode == "legacy"
		t.Run(mode, func(t *testing.T) {
			e, r := wsRepo(t)
			ctx := context.Background()
			add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
			if err != nil {
				t.Fatal(err)
			}
			gitDir, _, err := gitx.GitDirFile(add.Path)
			if err != nil {
				t.Fatal(err)
			}
			stopAt(e, "workspace-forget")
			if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); !errors.Is(err, errCrash) {
				t.Fatal(err)
			}
			e.step = nil
			// Stopped between moving the registration aside and deciding
			// on it.
			rec, _, err := e.readWorkspaceRecord(add.Path)
			if err != nil || rec == nil || rec.Token == "" {
				t.Fatalf("record %+v %v", rec, err)
			}
			aside := gitAside(gitDir, rec.Token)
			if legacy {
				aside = filepath.Join(filepath.Dir(gitDir), gitLegacyAsidePrefix+filepath.Base(gitDir))
			}
			if err := os.Rename(gitDir, aside); err != nil {
				t.Fatal(err)
			}
			if mode == "deleting" {
				// Proved and partly deleted, the files that proved it
				// first, before another aside of the name: the retry
				// finishes deleting it.
				deleting := gitDeleting(gitDir, rec.Token)
				if err := os.Rename(aside, deleting); err != nil {
					t.Fatal(err)
				}
				for _, f := range []string{gitAdminMark, "gitdir"} {
					if err := os.Remove(filepath.Join(deleting, f)); err != nil {
						t.Fatal(err)
					}
				}
				aside = deleting
			}
			if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true}); err != nil {
				t.Fatal(err)
			}
			checkGone(t, e, r.Dir, add.Path, add.Worktree)
			if _, err := os.Lstat(aside); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("aside: %v", err)
			}

			// Someone else's, left aside: moved back.
			other := filepath.Join(tempDir(t), "other")
			gitOut(t, r.Dir, "worktree", "add", "--detach", other, "HEAD")
			theirs, _, err := gitx.GitDirFile(other)
			if err != nil {
				t.Fatal(err)
			}
			theirsAside := gitAside(theirs, "op")
			if legacy {
				theirsAside = filepath.Join(filepath.Dir(theirs), gitLegacyAsidePrefix+filepath.Base(theirs))
			}
			if err := os.Rename(theirs, theirsAside); err != nil {
				t.Fatal(err)
			}
			if w, err := removeGitAdmin(theirs, "op", "ours", other); err != nil || w != "" {
				t.Fatal(w, err)
			}
			if legacy {
				// An older version's, maybe in flight: left as it is.
				if _, err := os.Lstat(theirsAside); err != nil {
					t.Fatalf("their registration left aside went: %v", err)
				}
				return
			}
			if st := gitOut(t, other, "status", "--porcelain"); st != "" {
				t.Errorf("their worktree: %q", st)
			}
		})
	}
}

// A registration an earlier operation left aside (another took its name
// meanwhile) doesn't stop a later remove of the workspace Git gave that
// name: its registration goes, and the one left aside stays (another
// operation's, which may still be using it).
func TestWorkspaceStaleAside(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{false: "per-operation", true: "legacy"}[legacy], func(t *testing.T) {
			e, r := wsRepo(t)
			ctx := context.Background()
			// Someone else's worktree, left aside by an earlier operation.
			other := filepath.Join(tempDir(t), filepath.Base(r.Dir)+"-w")
			gitOut(t, r.Dir, "worktree", "add", "--detach", other, "HEAD")
			theirs, _, err := gitx.GitDirFile(other)
			if err != nil {
				t.Fatal(err)
			}
			stale := gitAside(theirs, "earlier")
			if legacy {
				stale = filepath.Join(filepath.Dir(theirs), gitLegacyAsidePrefix+filepath.Base(theirs))
			}
			if err := os.Rename(theirs, stale); err != nil {
				t.Fatal(err)
			}
			// Git reuses the name for the workspace.
			add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "w"})
			if err != nil {
				t.Fatal(err)
			}
			if gitDir, _, err := gitx.GitDirFile(add.Path); err != nil || gitDir != theirs {
				t.Fatalf("Git named the workspace's registration %s, not %s: %v", gitDir, theirs, err)
			}
			rm, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir})
			if err != nil || len(rm.Warnings) != 0 {
				t.Fatalf("remove %+v %v", rm, err)
			}
			checkGone(t, e, r.Dir, add.Path, add.Worktree)
			if _, err := os.Lstat(stale); err != nil {
				t.Errorf("the registration left aside: %v", err)
			}
		})
	}
}

// Cases from review: registrations, retention and retries.
func TestWorkspaceGitCases(t *testing.T) {
	ctx := context.Background()
	t.Run("locked registration", func(t *testing.T) {
		e, r := wsRepo(t)
		dir := r.Dir + "-x"
		gitOut(t, r.Dir, "worktree", "add", "--detach", "--lock", dir, "HEAD")
		if err := os.Rename(dir, filepath.Join(tempDir(t), "offline")); err != nil {
			t.Fatal(err)
		}
		if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "x"}); err == nil || !strings.Contains(err.Error(), "registers a worktree") {
			t.Fatalf("add over a registration: %v", err)
		}
		if list := gitOut(t, r.Dir, "worktree", "list", "--porcelain"); !strings.Contains(list, dir+"\n") || !strings.Contains(list, "locked") {
			t.Errorf("the registration changed:\n%s", list)
		}
	})
	t.Run("relative paths", func(t *testing.T) {
		e, r := wsRepo(t)
		gitOut(t, r.Dir, "config", "worktree.useRelativePaths", "true")
		add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); err != nil {
			t.Fatal(err)
		}
		checkGone(t, e, r.Dir, add.Path, add.Worktree)
	})
	t.Run("worktree ref", func(t *testing.T) {
		e, r := wsRepo(t)
		add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
		if err != nil {
			t.Fatal(err)
		}
		gitOut(t, add.Path, "commit", "-q", "--allow-empty", "-m", "only here")
		gitOut(t, add.Path, "update-ref", "refs/worktree/keep", "HEAD")
		if _, err := e.Sync(ctx, add.Path, SyncOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "keeps") {
			t.Fatalf("remove: %v", err)
		}
	})
	t.Run("forced retry", func(t *testing.T) {
		e, r := wsRepo(t)
		add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
		if err != nil {
			t.Fatal(err)
		}
		write(t, add.Path, "x.env", "secret\n", 0o644)
		stopAt(e, "workspace-forget")
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true}); !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		e.step = nil
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "began with --force") {
			t.Fatalf("retry without --force: %v", err)
		}
		// No checkout is mounted inside meanwhile.
		nested := filepath.Join(add.Path, "nested")
		if _, err := e.Mount(ctx, MountOptions{Worktree: add.Worktree, Dir: nested}); !errors.Is(err, ErrWorkspaceRemoving) {
			t.Fatalf("mount inside: %v", err)
		}
		if w, err := e.Worktree(add.Worktree); err != nil || len(w.Checkouts) != 0 {
			t.Fatalf("worktree %+v %v", w, err)
		}
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true}); err != nil {
			t.Fatal(err)
		}
		checkGone(t, e, r.Dir, add.Path, add.Worktree)
	})
	// A mount inside while the remove runs is refused; a checkout
	// registered inside anyway (by a mount that checked before the
	// record) stops the remove before it deletes anything.
	t.Run("mount during remove", func(t *testing.T) {
		e, r := wsRepo(t)
		add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
		if err != nil {
			t.Fatal(err)
		}
		other, err := e.CreateWorktree(ctx, CreateOptions{Repo: r.Dir, Rev: "HEAD"})
		if err != nil {
			t.Fatal(err)
		}
		nested := filepath.Join(add.Path, "nested")
		var mountErr error
		e.step = func(n string) error {
			if n == "workspace-stage" {
				e.step = nil
				_, mountErr = e.Mount(ctx, MountOptions{Worktree: other.Worktree.ID, Dir: nested})
			}
			return nil
		}
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); err != nil {
			t.Fatal(err)
		}
		if !errors.Is(mountErr, ErrWorkspaceRemoving) {
			t.Fatalf("mount during the remove: %v", mountErr)
		}
		checkGone(t, e, r.Dir, add.Path, add.Worktree)

		add, err = e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
		if err != nil {
			t.Fatal(err)
		}
		e.step = func(n string) error {
			if n == "workspace-stage" {
				e.step = nil
				w, err := e.Worktree(other.Worktree.ID)
				if err != nil {
					return err
				}
				w.Checkouts = append(w.Checkouts, CheckoutRef{ID: "co_slippedin00", Path: nested})
				p, err := e.worktreePath(w.ID, WorktreeFile)
				if err != nil {
					return err
				}
				return e.s.WriteJSON(p, w)
			}
			return nil
		}
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true}); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "inside it") {
			t.Fatalf("remove with a checkout registered inside: %v", err)
		}
		rec, _, err := e.readWorkspaceRecord(add.Path)
		if err != nil || rec == nil {
			t.Fatal(rec, err)
		}
		if _, err := os.Stat(filepath.Join(rec.Staged, "a.txt")); err != nil {
			t.Errorf("the staged folder was deleted: %v", err)
		}
	})
	t.Run("staged replaced", func(t *testing.T) {
		e, r := wsRepo(t)
		add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
		if err != nil {
			t.Fatal(err)
		}
		recPath, err := e.s.WorkspacePath(store.FolderKey(add.Path))
		if err != nil {
			t.Fatal(err)
		}
		var staged string
		e.step = func(name string) error {
			if name == "workspace-removed" {
				var rec workspaceRecord
				if err := store.ReadJSON(recPath, &rec); err != nil {
					t.Fatal(err)
				}
				staged = rec.Staged
				return errCrash
			}
			return nil
		}
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		e.step = nil
		write(t, staged, "theirs.txt", "x\n", 0o644)
		rm, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir})
		if err != nil {
			t.Fatal(err)
		}
		if read(t, staged, "theirs.txt") != "x\n" || len(rm.Warnings) != 1 {
			t.Errorf("the folder at the staging path: %+v", rm)
		}
	})
	t.Run("stale checkout", func(t *testing.T) {
		e, r := wsRepo(t)
		add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "s"})
		if err != nil {
			t.Fatal(err)
		}
		gitOut(t, r.Dir, "worktree", "remove", "--force", add.Path)
		if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "s"}); err == nil || !strings.Contains(err.Error(), "already") {
			t.Fatalf("add over a stale checkout: %v", err)
		}
	})
	t.Run("legacy project", func(t *testing.T) {
		e, r := wsRepo(t)
		add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
		if err != nil {
			t.Fatal(err)
		}
		w, err := e.Worktree(add.Worktree)
		if err != nil {
			t.Fatal(err)
		}
		w.Project = ProjectID(ProjectIdentity(add.Path, nil))
		wtPath, err := e.worktreePath(w.ID, WorktreeFile)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.s.WriteJSON(wtPath, w); err != nil {
			t.Fatal(err)
		}
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true}); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "own") {
			t.Fatalf("remove: %v", err)
		}
	})
}

func TestWorkspaceJJCases(t *testing.T) {
	ctx := context.Background()
	t.Run("custom folder by name", func(t *testing.T) {
		e, r := jjRepo(t)
		custom := filepath.Join(tempDir(t), "custom")
		add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "hello", Target: custom})
		if err != nil {
			t.Fatal(err)
		}
		if p, err := e.ResolveWorkspace(ctx, "hello", r.Dir); err != nil || p != add.Path {
			t.Fatalf("resolve: %s %v", p, err)
		}
	})
	// A remove by name stopped after jj forgot the workspace is found by
	// its name again, through its record.
	for _, step := range []string{"workspace-forgot", "workspace-stage", "workspace-staged", "workspace-delete", "workspace-removed"} {
		t.Run("custom folder by name, stopped at "+step, func(t *testing.T) {
			e, r := jjRepo(t)
			custom := filepath.Join(tempDir(t), "custom")
			add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "hello", Target: custom})
			if err != nil {
				t.Fatal(err)
			}
			stopAt(e, step)
			if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); !errors.Is(err, errCrash) {
				t.Fatal(err)
			}
			e.step = nil
			p, err := e.ResolveWorkspace(ctx, "hello", r.Dir)
			if err != nil || p != add.Path {
				t.Fatalf("resolve: %s %v", p, err)
			}
			if _, err := e.WorkspaceRemove(ctx, p, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true}); err != nil {
				t.Fatal(err)
			}
			checkGone(t, e, r.Dir, add.Path, add.Worktree)
		})
	}
	// A jj workspace made again under the add's name and folder after it
	// stopped isn't the add's: the cancel leaves it.
	t.Run("replaced after an add stopped", func(t *testing.T) {
		e, r := jjRepo(t)
		stopAt(e, "workspace-adopt")
		if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "w"}); !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		e.step = nil
		dir := r.Dir + "-w"
		gittest.JJ(t, r.Dir, "workspace", "forget", "w")
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		gittest.JJ(t, r.Dir, "workspace", "add", "--colocate", "--name", "w", dir)
		if err := os.Rename(dir, filepath.Join(tempDir(t), "offline")); err != nil {
			t.Fatal(err)
		}
		rm, err := e.WorkspaceRemove(ctx, dir, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(rm.Warnings) != 1 || !strings.Contains(rm.Warnings[0], "nothing proves") {
			t.Errorf("warnings %q", rm.Warnings)
		}
		if list := gittest.JJ(t, r.Dir, "workspace", "list"); !strings.Contains(list, "w:") {
			t.Errorf("jj forgot the replacement:\n%s", list)
		}
	})
	t.Run("unnamed --dir retry", func(t *testing.T) {
		e, r := jjRepo(t)
		custom := filepath.Join(tempDir(t), "w9")
		stopAt(e, "workspace-created")
		if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Target: custom}); !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		e.step = nil
		if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Target: custom}); !errors.Is(err, ErrWorkspaceHalfMade) {
			t.Fatalf("retry: %v", err)
		}
	})
	t.Run("jj missing", func(t *testing.T) {
		e, r := jjRepo(t)
		add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
		if err != nil {
			t.Fatal(err)
		}
		findJJ = func(context.Context) (*jjx.JJ, error) { return nil, errors.New("no jj on PATH") }
		t.Cleanup(func() { findJJ = jjx.Find })
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true}); !errors.Is(err, ErrWorkspaceRefused) {
			t.Fatalf("remove without jj: %v", err)
		}
		if _, err := os.Stat(add.Path); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("commit jj doesn't keep", func(t *testing.T) {
		e, r := jjRepo(t)
		add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
		if err != nil {
			t.Fatal(err)
		}
		gitOut(t, add.Path, "commit", "-q", "--allow-empty", "-m", "git only")
		if _, err := e.Sync(ctx, add.Path, SyncOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "keeps") {
			t.Fatalf("remove: %v", err)
		}
	})
}

// A remove stopped before its checkout was unregistered checks
// everything again on a retry before unregistering it; a forced retry
// makes later retries need --force too.
func TestWorkspaceRemoveRetryChecks(t *testing.T) {
	ctx := context.Background()
	stopped := func(t *testing.T, step string, force bool) (*Engine, *gittest.Repo, *WorkspaceAdded) {
		t.Helper()
		e, r := wsRepo(t)
		add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
		if err != nil {
			t.Fatal(err)
		}
		stopAt(e, step)
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir, Force: force}); !errors.Is(err, errCrash) {
			t.Fatalf("stopped at %s: %v", step, err)
		}
		e.step = nil
		return e, r, add
	}
	registered := func(t *testing.T, e *Engine, dir string) bool {
		t.Helper()
		_, _, err := e.CheckoutAt(dir)
		if err != nil && !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		return err == nil
	}
	t.Run("work appeared", func(t *testing.T) {
		e, r, add := stopped(t, "workspace-unlist", false)
		write(t, add.Path, "x.env", "secret\n", 0o644)
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "ignores") {
			t.Fatalf("retry: %v", err)
		}
		if !registered(t, e, add.Path) {
			t.Error("the refused retry unregistered the checkout")
		}
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true}); err != nil {
			t.Fatal(err)
		}
		checkGone(t, e, r.Dir, add.Path, add.Worktree)
	})
	t.Run("folder deleted", func(t *testing.T) {
		e, r, add := stopped(t, "workspace-unlist", false)
		if err := os.RemoveAll(add.Path); err != nil {
			t.Fatal(err)
		}
		rm, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir})
		if err != nil {
			t.Fatal(err)
		}
		if len(rm.Warnings) != 1 || !strings.Contains(rm.Warnings[0], "was deleted") {
			t.Errorf("warnings %q", rm.Warnings)
		}
		if registered(t, e, add.Path) {
			t.Error("the checkout of a deleted folder is still registered")
		}
		if left, err := os.ReadDir(filepath.Join(e.s.Root(), "workspaces")); err != nil || len(left) != 0 {
			t.Errorf("records left: %v %v", left, err)
		}
	})
	t.Run("folder replaced", func(t *testing.T) {
		e, r, add := stopped(t, "workspace-unlist", false)
		if err := os.RemoveAll(add.Path); err != nil {
			t.Fatal(err)
		}
		write(t, add.Path, "mine", "x", 0o644)
		rm, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir})
		if err != nil {
			t.Fatal(err)
		}
		if len(rm.Warnings) != 1 || !strings.Contains(rm.Warnings[0], "lacks its token") {
			t.Errorf("warnings %q", rm.Warnings)
		}
		if !registered(t, e, add.Path) {
			t.Error("the checkout was unregistered")
		}
		if read(t, add.Path, "mine") != "x" {
			t.Error("the new folder was touched")
		}
	})
	t.Run("forced retry stays forced", func(t *testing.T) {
		e, r, add := stopped(t, "workspace-forget", false)
		stopAt(e, "workspace-stage")
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true}); !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		e.step = nil
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "began with --force") {
			t.Fatalf("retry without --force: %v", err)
		}
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true}); err != nil {
			t.Fatal(err)
		}
		checkGone(t, e, r.Dir, add.Path, add.Worktree)
	})
}

// Remove follows no symbolic link in the folder: a .pairtree that is a
// link stops it before it writes anything, a token reached through a
// link doesn't count, and deleting the staged folder removes links, not
// what they point at.
func TestWorkspaceRemoveLinks(t *testing.T) {
	ctx := context.Background()
	t.Run(".pairtree link", func(t *testing.T) {
		e, r := wsRepo(t)
		add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
		if err != nil {
			t.Fatal(err)
		}
		outside := tempDir(t)
		if err := os.RemoveAll(filepath.Join(add.Path, PairtreeDir)); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(add.Path, PairtreeDir)); err != nil {
			t.Fatal(err)
		}
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true}); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "isn't a folder") {
			t.Fatalf("remove: %v", err)
		}
		if left, err := os.ReadDir(outside); err != nil || len(left) != 0 {
			t.Errorf("wrote outside the folder: %v %v", left, err)
		}
		if _, err := os.Stat(filepath.Join(add.Path, "a.txt")); err != nil {
			t.Error(err)
		}
	})
	t.Run("token through a link", func(t *testing.T) {
		dir := tempDir(t)
		outside := tempDir(t)
		write(t, outside, "staging/remove-tok", "tok\n", 0o644)
		if err := os.Symlink(outside, filepath.Join(dir, PairtreeDir)); err != nil {
			t.Fatal(err)
		}
		if ok, err := hasRemoveToken(dir, "tok"); err != nil || ok {
			t.Errorf("through a link: %v %v", ok, err)
		}
		file := filepath.Join(tempDir(t), "file")
		if err := os.WriteFile(file, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if ok, err := hasRemoveToken(file, "tok"); err != nil || ok {
			t.Errorf("a file: %v %v", ok, err)
		}
	})
	t.Run("links in the staged folder", func(t *testing.T) {
		e, r := wsRepo(t)
		add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
		if err != nil {
			t.Fatal(err)
		}
		stopAt(e, "workspace-staged")
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		e.step = nil
		rec, _, err := e.readWorkspaceRecord(add.Path)
		if err != nil || rec == nil {
			t.Fatal(rec, err)
		}
		outside := tempDir(t)
		write(t, outside, "keep", "x", 0o644)
		if err := os.Symlink(outside, filepath.Join(rec.Staged, "link")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(rec.Staged, PairtreeDir, "linked-dir")); err != nil {
			t.Fatal(err)
		}
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); err != nil {
			t.Fatal(err)
		}
		checkGone(t, e, r.Dir, add.Path, add.Worktree)
		if read(t, outside, "keep") != "x" {
			t.Error("deleted through a link")
		}
	})
}

// A Git worktree made through a symbolic link to its folder's parent is
// registered under the link's path: remove still drops the
// registration, and add still sees it.
func TestWorkspaceLinkedParent(t *testing.T) {
	ctx := context.Background()
	e, r := wsRepo(t)
	link := filepath.Join(tempDir(t), "link")
	if err := os.Symlink(filepath.Dir(r.Dir), link); err != nil {
		t.Fatal(err)
	}
	name := filepath.Base(r.Dir) + "-x"
	// Git writes the resolved path; another tool (or an older Git) may
	// not.
	viaLink := func() {
		gitdir := filepath.Join(r.Dir, ".git", "worktrees", name, "gitdir")
		if err := os.WriteFile(gitdir, []byte(filepath.Join(link, name, ".git")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitOut(t, r.Dir, "worktree", "add", "--detach", filepath.Join(link, name), "HEAD")
	viaLink()
	real := filepath.Join(filepath.Dir(r.Dir), name)
	p, err := e.ResolveWorkspace(ctx, real, r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.WorkspaceRemove(ctx, p, WorkspaceRemoveOptions{Cwd: r.Dir}); err != nil {
		t.Fatal(err)
	}
	if list := gitOut(t, r.Dir, "worktree", "list", "--porcelain"); strings.Contains(list, name) {
		t.Errorf("Git still lists it:\n%s", list)
	}

	// Offline: add refuses the path its registration names.
	gitOut(t, r.Dir, "worktree", "add", "--detach", "--lock", filepath.Join(link, name), "HEAD")
	viaLink()
	if err := os.Rename(real, filepath.Join(tempDir(t), "offline")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "x"}); err == nil || !strings.Contains(err.Error(), "registers a worktree") {
		t.Fatalf("add over a registration: %v", err)
	}
}

// Fixes from the third review round: a staged folder replaced by a link
// isn't followed; a retry refuses a worktree Git locked meanwhile; an
// add never cleans up a registration it can't show is its own.
func TestWorkspaceRaces(t *testing.T) {
	ctx := context.Background()
	t.Run("staged replaced by a link", func(t *testing.T) {
		e, r := wsRepo(t)
		add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
		if err != nil {
			t.Fatal(err)
		}
		outside := tempDir(t)
		var staged string
		e.step = func(n string) error {
			if n != "workspace-delete" {
				return nil
			}
			e.step = nil
			rec, _, err := e.readWorkspaceRecord(add.Path)
			if err != nil {
				return err
			}
			staged = rec.Staged
			// The token's folders, and a file, behind a link.
			if err := os.Rename(staged, filepath.Join(outside, "moved")); err != nil {
				return err
			}
			write(t, outside, "keep", "x", 0o644)
			return os.Symlink(filepath.Join(outside, "moved"), staged)
		}
		rm, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir})
		if err != nil {
			t.Fatal(err)
		}
		if len(rm.Warnings) != 1 || !strings.Contains(rm.Warnings[0], "lacks its token") {
			t.Errorf("warnings %q", rm.Warnings)
		}
		if read(t, outside, "keep") != "x" || read(t, filepath.Join(outside, "moved"), "a.txt") != "a\n" {
			t.Error("deleted through the link")
		}
		if fi, err := os.Lstat(staged); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("the link: %v %v", fi, err)
		}
	})
	t.Run("mount in the staged folder", func(t *testing.T) {
		e, r := wsRepo(t)
		add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
		if err != nil {
			t.Fatal(err)
		}
		other, err := e.CreateWorktree(ctx, CreateOptions{Repo: r.Dir, Rev: "HEAD"})
		if err != nil {
			t.Fatal(err)
		}
		var mountErr error
		e.step = func(n string) error {
			if n != "workspace-delete" {
				return nil
			}
			e.step = nil
			rec, _, err := e.readWorkspaceRecord(add.Path)
			if err != nil {
				return err
			}
			_, mountErr = e.Mount(ctx, MountOptions{Worktree: other.Worktree.ID, Dir: filepath.Join(rec.Staged, "nested")})
			return nil
		}
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); err != nil {
			t.Fatal(err)
		}
		if !errors.Is(mountErr, ErrWorkspaceRemoving) {
			t.Fatalf("mount in the staged folder: %v", mountErr)
		}
		checkGone(t, e, r.Dir, add.Path, add.Worktree)
		if w, err := e.Worktree(other.Worktree.ID); err != nil || len(w.Checkouts) != 0 {
			t.Errorf("worktree %+v %v", w, err)
		}
	})
	t.Run("locked before a retry", func(t *testing.T) {
		e, r := wsRepo(t)
		add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
		if err != nil {
			t.Fatal(err)
		}
		stopAt(e, "workspace-unlist")
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		e.step = nil
		gitOut(t, r.Dir, "worktree", "lock", add.Path)
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir, Force: true}); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "locked") {
			t.Fatalf("retry: %v", err)
		}
		if _, _, err := e.CheckoutAt(add.Path); err != nil {
			t.Errorf("unregistered: %v", err)
		}
		if _, err := os.Stat(filepath.Join(add.Path, "a.txt")); err != nil {
			t.Error(err)
		}
	})
	t.Run("locked before the forget", func(t *testing.T) {
		e, r := wsRepo(t)
		add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
		if err != nil {
			t.Fatal(err)
		}
		e.step = func(n string) error {
			if n == "workspace-forget" {
				e.step = nil
				gitOut(t, r.Dir, "worktree", "lock", add.Path)
			}
			return nil
		}
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "locked") {
			t.Fatalf("remove: %v", err)
		}
		if list := gitOut(t, r.Dir, "worktree", "list", "--porcelain"); !strings.Contains(list, add.Path+"\n") || !strings.Contains(list, "locked") {
			t.Errorf("the registration changed:\n%s", list)
		}
		gitOut(t, r.Dir, "worktree", "unlock", add.Path)
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); err != nil {
			t.Fatal(err)
		}
		checkGone(t, e, r.Dir, add.Path, add.Worktree)
	})
	// A registration of the target made after the add listed them (or
	// after an interrupted add began) is someone else's.
	offline := func(t *testing.T, r *gittest.Repo, dir string) {
		t.Helper()
		gitOut(t, r.Dir, "worktree", "add", "--detach", dir, "HEAD")
		gitOut(t, dir, "commit", "-q", "--allow-empty", "-m", "only here")
		if err := os.Rename(dir, filepath.Join(tempDir(t), "offline")); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("registered after the listing", func(t *testing.T) {
		e, r := wsRepo(t)
		_, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "x", OnPath: func(p string) { offline(t, r, p) }})
		if err == nil || !strings.Contains(err.Error(), "registers a worktree") {
			t.Fatalf("add: %v", err)
		}
		if list := gitOut(t, r.Dir, "worktree", "list", "--porcelain"); !strings.Contains(list, r.Dir+"-x\n") {
			t.Errorf("the registration went:\n%s", list)
		}
	})
	for _, step := range []string{"workspace-record", "workspace-create", "workspace-created"} {
		t.Run("registered after an add stopped at "+step, func(t *testing.T) {
			e, r := wsRepo(t)
			stopAt(e, step)
			if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "x"}); !errors.Is(err, errCrash) {
				t.Fatal(err)
			}
			e.step = nil
			dir := r.Dir + "-x"
			if step == "workspace-created" {
				// The add's own registration (Git made it, then the
				// add stopped): its folder taken away.
				if err := os.Rename(dir, filepath.Join(tempDir(t), "gone")); err != nil {
					t.Fatal(err)
				}
			} else {
				// Someone else's, made since the add stopped.
				offline(t, r, dir)
			}
			add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "x"})
			if step == "workspace-record" {
				// It never began making it: the registration isn't its.
				if err == nil {
					t.Fatalf("added %+v", add)
				}
				if list := gitOut(t, r.Dir, "worktree", "list", "--porcelain"); !strings.Contains(list, dir+"\n") {
					t.Errorf("the registration went:\n%s", list)
				}
				return
			}
			// Nothing proves the registration is the add's: refused,
			// and left.
			if !errors.Is(err, ErrWorkspaceHalfMade) || !strings.Contains(err.Error(), "git worktree prune") {
				t.Fatalf("add: %v", err)
			}
			if list := gitOut(t, r.Dir, "worktree", "list", "--porcelain"); !strings.Contains(list, dir+"\n") {
				t.Errorf("the registration went:\n%s", list)
			}
			// Cancelling the add leaves it too, with a warning.
			rm, err := e.WorkspaceRemove(ctx, dir, WorkspaceRemoveOptions{Cwd: r.Dir})
			if err != nil {
				t.Fatal(err)
			}
			if len(rm.Warnings) != 1 || !strings.Contains(rm.Warnings[0], "nothing proves") {
				t.Errorf("warnings %q", rm.Warnings)
			}
			if list := gitOut(t, r.Dir, "worktree", "list", "--porcelain"); !strings.Contains(list, dir+"\n") {
				t.Errorf("the registration went:\n%s", list)
			}
		})
	}
	// In phase created the recorded registration holds the add's token:
	// with the folder gone, a retry drops it and makes the workspace.
	t.Run("own registration, folder gone", func(t *testing.T) {
		e, r := wsRepo(t)
		stopAt(e, "workspace-adopt")
		if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "x"}); !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		e.step = nil
		dir := r.Dir + "-x"
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "x"})
		if err != nil {
			t.Fatal(err)
		}
		if read(t, add.Path, "a.txt") != "a\n" {
			t.Error("not made again")
		}
	})
}

// removeSkeleton removes only empty folders, never through a link.
func TestWorkspaceRemoveSkeleton(t *testing.T) {
	dir := tempDir(t)
	staged := filepath.Join(dir, ".w.pairtree-removed-x")
	if err := os.MkdirAll(filepath.Join(staged, PairtreeDir, "staging"), 0o755); err != nil {
		t.Fatal(err)
	}
	if gone, err := removeSkeleton(staged); err != nil || !gone {
		t.Fatalf("empty skeleton: %v %v", gone, err)
	}
	if _, err := os.Lstat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Error(err)
	}
	outside := tempDir(t)
	if err := os.MkdirAll(filepath.Join(outside, PairtreeDir, "staging"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, staged); err != nil {
		t.Fatal(err)
	}
	if gone, err := removeSkeleton(staged); err != nil || gone {
		t.Fatalf("a link: %v %v", gone, err)
	}
	if _, err := os.Stat(filepath.Join(outside, PairtreeDir, "staging")); err != nil {
		t.Error("removed through the link")
	}
	if err := os.Remove(staged); err != nil {
		t.Fatal(err)
	}
	write(t, staged, PairtreeDir+"/staging/mine", "x", 0o644)
	if gone, err := removeSkeleton(staged); err != nil || gone {
		t.Fatalf("not empty: %v %v", gone, err)
	}
	if read(t, staged, PairtreeDir+"/staging/mine") != "x" {
		t.Error("removed a file")
	}
}

// A project recorded from a linked worktree before projects were rooted
// at the main working copy names the workspace as its folder: removing
// the workspace moves the root to the main working copy, so its
// worktrees still mount, even when the remove stopped and was retried.
func TestWorkspaceRemoveLegacyRoot(t *testing.T) {
	steps := []string{"", "workspace-project", "workspace-unlist", "workspace-unrecord", "workspace-forget",
		"workspace-stage", "workspace-delete", "workspace-removed"}
	for _, step := range steps {
		t.Run(cmpOr(step, "whole"), func(t *testing.T) {
			e, r := wsRepo(t)
			ctx := context.Background()
			gitOut(t, r.Dir, "remote", "add", "origin", "https://example.com/project.git")
			add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir})
			if err != nil {
				t.Fatal(err)
			}
			// As an older version recorded it.
			w, err := e.Worktree(add.Worktree)
			if err != nil {
				t.Fatal(err)
			}
			p, err := e.Project(w.Project)
			if err != nil {
				t.Fatal(err)
			}
			if w.Repo != add.Path || p.Root != r.Dir {
				t.Fatalf("worktree folder %s, project root %s", w.Repo, p.Root)
			}
			p.Root = add.Path
			if err := e.writeProject(p); err != nil {
				t.Fatal(err)
			}
			opts := WorkspaceRemoveOptions{Cwd: r.Dir}
			if step != "" {
				stopAt(e, step)
				if _, err := e.WorkspaceRemove(ctx, add.Path, opts); !errors.Is(err, errCrash) {
					t.Fatalf("stopped at %s: %v", step, err)
				}
				e.step = nil
				opts.Force = step == "workspace-stage"
			}
			if _, err := e.WorkspaceRemove(ctx, add.Path, opts); err != nil {
				t.Fatal(err)
			}
			checkGone(t, e, r.Dir, add.Path, add.Worktree)
			if p, err := e.Project(w.Project); err != nil || p.Root != r.Dir {
				t.Fatalf("project %+v %v", p, err)
			}
			m := mount(t, e, MountOptions{Worktree: add.Worktree, Dir: filepath.Join(tempDir(t), "co")})
			if read(t, m.Path, "a.txt") != "a\n" {
				t.Error("mounted the wrong files")
			}
		})
	}
}

// An interrupted add resumes from any working copy of the repository,
// as it began: a jj add from a Git worktree (where jj doesn't work),
// with jj resolving --revision in the main working copy; a Git add in
// a jj repository with Git resolving it.
func TestWorkspaceAddResumeElsewhere(t *testing.T) {
	for _, tc := range []struct{ step, revision string }{
		{"workspace-create", ""}, {"workspace-adopt", ""}, {"workspace-create", "@-"}, {"workspace-adopt", "@-"},
	} {
		step := tc.step
		t.Run("jj from git/"+step+"/"+tc.revision, func(t *testing.T) {
			e, r := jjRepo(t)
			ctx := context.Background()
			gitWT := filepath.Join(tempDir(t), "git-wt")
			gitOut(t, r.Dir, "worktree", "add", "--detach", gitWT, "HEAD")
			parent := gittest.JJ(t, r.Dir, "log", "--no-graph", "-r", "@-", "-T", "commit_id")
			stopAt(e, step)
			if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "w"}); !errors.Is(err, errCrash) {
				t.Fatalf("stopped at %s: %v", step, err)
			}
			e.step = nil
			add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: gitWT, Name: "w", Revision: tc.revision})
			if err != nil {
				t.Fatal(err)
			}
			if !add.Resumed || add.VCS != WorkspaceJJ || add.Base != parent || add.Path != r.Dir+"-w" {
				t.Errorf("added %+v", add)
			}
			if list := gittest.JJ(t, r.Dir, "workspace", "list"); !strings.Contains(list, "w:") {
				t.Errorf("jj workspaces:\n%s", list)
			}
			if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); err != nil {
				t.Fatal(err)
			}
			checkGone(t, e, r.Dir, add.Path, add.Worktree)
		})
	}
	t.Run("jj from a jj workspace", func(t *testing.T) {
		// Its @- isn't main's: the retry resolves --revision as the
		// add did, in the folder it runs in.
		e, r := jjRepo(t)
		ctx := context.Background()
		ws, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "src"})
		if err != nil {
			t.Fatal(err)
		}
		write(t, ws.Path, "src.txt", "src\n", 0o644)
		gittest.JJ(t, ws.Path, "commit", "-m", "src")
		parent := gittest.JJ(t, ws.Path, "log", "--no-graph", "-r", "@-", "-T", "commit_id")
		if parent == gittest.JJ(t, r.Dir, "log", "--no-graph", "-r", "@-", "-T", "commit_id") {
			t.Fatal("the same parent")
		}
		opts := WorkspaceAddOptions{Dir: ws.Path, Name: "w", Revision: "@-"}
		stopAt(e, "workspace-create")
		if _, err := e.WorkspaceAdd(ctx, opts); !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		e.step = nil
		add, err := e.WorkspaceAdd(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		if !add.Resumed || add.VCS != WorkspaceJJ || add.Base != parent {
			t.Errorf("added %+v, want base %s", add, parent)
		}
	})
	t.Run("git in jj", func(t *testing.T) {
		e, r := jjRepo(t)
		ctx := context.Background()
		head := strings.TrimSpace(gitOut(t, r.Dir, "rev-parse", "HEAD"))
		stopAt(e, "workspace-create")
		if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "w", Git: true, Revision: "HEAD"}); !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		e.step = nil
		// HEAD is a Git revision jj doesn't know.
		add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "w", Revision: "HEAD"})
		if err != nil {
			t.Fatal(err)
		}
		if !add.Resumed || add.VCS != WorkspaceGit || add.Base != head {
			t.Errorf("added %+v", add)
		}
		if _, err := os.Lstat(filepath.Join(add.Path, ".jj")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a jj workspace: %v", err)
		}
		if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: r.Dir}); err != nil {
			t.Fatal(err)
		}
		checkGone(t, e, r.Dir, add.Path, add.Worktree)
	})
}
