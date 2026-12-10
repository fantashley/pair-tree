package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/jjx"
	"github.com/fantashley/pair-tree/internal/store"
)

// jjProject builds a Git repository with one commit, a remote-tracking
// branch on origin, and makes it a colocated jj repository with a
// bookmark feat on that commit.
func jjProject(t *testing.T) *gittest.Repo {
	t.Helper()
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Commit("first")
	r.Git("remote", "add", "origin", "https://example.com/proj.git")
	r.Git("update-ref", "refs/remotes/origin/main", "HEAD")
	gittest.JJ(t, r.Dir, "git", "init", "--colocate")
	gittest.JJ(t, r.Dir, "bookmark", "create", "feat", "-r", "@-")
	return r
}

func hasWarning(res *Mounted, sub string) bool {
	return slices.ContainsFunc(res.Warnings, func(w string) bool { return strings.Contains(w, sub) })
}

func TestMountJJ(t *testing.T) {
	e := newEngine(t)
	gittest.RequireJJ(t)
	r := jjProject(t)
	// Repository config the checkout must carry, one value with quotes
	// and spaces, and one setting it must not.
	gittest.JJ(t, r.Dir, "config", "set", "--repo", "user.name", jjx.TOMLString(`O'Brien "Q" Name`))
	gittest.JJ(t, r.Dir, "config", "set", "--repo", "user.email", "proj@example.com")
	gittest.JJ(t, r.Dir, "config", "set", "--repo", `revset-aliases."trunk()"`, "feat")
	gittest.JJ(t, r.Dir, "config", "set", "--repo", "ui.default-command", "log")
	r.Write("a.txt", "changed\n", 0o644)
	r.Write("new.txt", "new\n", 0o644)
	r.Write(".pairtree/prepare", "#!/bin/sh\ntest -d .jj && touch .jj-ready.log\n", 0o755)
	r.Write(".gitignore", "*.log\n", 0o644)
	w := create(t, e, CreateOptions{Repo: r.Dir, FromWorkingCopy: true}).Worktree
	head, _ := e.Head(w.ID)
	for p := range head.Manifest {
		if IsJJ(p) {
			t.Errorf("recorded %s", p)
		}
	}

	res := mount(t, e, MountOptions{Worktree: w.ID})
	if !res.JJ || hasWarning(res, "jj") {
		t.Fatalf("mount: %+v", res)
	}
	co := res.Path
	if _, err := os.Stat(filepath.Join(co, ".jj-ready.log")); err != nil {
		t.Errorf("prepare didn't see .jj: %v", err)
	}
	if got := gittest.JJ(t, co, "log", "--no-graph", "-r", "@-", "-T", "commit_id"); got != w.BaseCommit {
		t.Errorf("@- = %s, want the base commit %s", got, w.BaseCommit)
	}
	if got := gittest.JJ(t, co, "diff", "--name-only"); got != ".gitignore\n.pairtree/prepare\na.txt\nnew.txt" {
		t.Errorf("@'s changes: %q", got)
	}
	if got := gittest.JJ(t, co, "log", "--no-graph", "-r", "@", "-T", `author.name() ++ " <" ++ author.email() ++ ">"`); got != `O'Brien "Q" Name <proj@example.com>` {
		t.Errorf("@'s author: %q", got)
	}
	bookmarks := gittest.JJ(t, co, "bookmark", "list", "--all-remotes", "-T", `name ++ if(remote, "@" ++ remote) ++ if(tracked, " tracked") ++ "\n"`)
	for _, want := range []string{"feat\n", "feat@local tracked", "main@origin"} {
		if !strings.Contains(bookmarks, want) {
			t.Errorf("bookmarks: no %q in\n%s", want, bookmarks)
		}
	}
	if got := gittest.JJ(t, co, "log", "--no-graph", "-r", "trunk()", "-T", "commit_id"); got != w.BaseCommit {
		t.Errorf("trunk() = %s", got)
	}
	cfg := gittest.JJ(t, co, "config", "list", "--repo")
	for _, want := range []string{"user.name", "user.email", `revset-aliases."trunk()"`} {
		if !strings.Contains(cfg, want) {
			t.Errorf("repo config: no %s in\n%s", want, cfg)
		}
	}
	if strings.Contains(cfg, "ui.") {
		t.Errorf("repo config copied too much:\n%s", cfg)
	}
	exclude, err := os.ReadFile(filepath.Join(co, ".git", "info", "exclude"))
	if err != nil || !strings.Contains(string(exclude), "\n/.jj/\n") {
		t.Errorf("exclude: %q %v", exclude, err)
	}

	// A commit made with jj is recorded; nothing of .jj ever is.
	gittest.JJ(t, co, "commit", "-m", "work")
	commit := gittest.JJ(t, co, "log", "--no-graph", "-r", "@-", "-T", "commit_id")
	if _, err := e.Sync(context.Background(), co, SyncOptions{Author: "me"}); err != nil {
		t.Fatal(err)
	}
	head, _ = e.Head(w.ID)
	for p := range head.Manifest {
		if IsJJ(p) {
			t.Errorf("recorded %s", p)
		}
	}
	c, err := e.Checkout(res.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c.Commit != commit {
		t.Errorf("checkout commit %s, want %s", c.Commit, commit)
	}
}

// The project's settings are carried wherever they come from (here the
// user's config, and a rule scoped to the project's folder), and win over
// a rule scoped to the checkout's folder; built-in defaults aren't.
func TestMountJJUserConfig(t *testing.T) {
	e := newEngine(t)
	cfgPath := gittest.RequireJJ(t)
	r := jjProject(t)
	dir := tempDir(t)
	scope := func(path, email string) string {
		return fmt.Sprintf("\n[[--scope]]\n--when.repositories = [%s]\n[--scope.user]\nemail = %s\n", jjx.TOMLString(path), jjx.TOMLString(email))
	}
	cfg := gittest.JJConfig + scope(r.Dir, "scoped@example.com") + scope(dir, "elsewhere@example.com")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	res := mount(t, e, MountOptions{Worktree: w.ID, Dir: dir})
	if !res.JJ {
		t.Fatalf("mount: %+v", res)
	}
	want := "user.name = \"Test JJ\"\nuser.email = \"scoped@example.com\""
	if got := gittest.JJ(t, res.Path, "config", "list", "--repo"); got != want {
		t.Errorf("repo config: %q, want %q", got, want)
	}
	if got := gittest.JJ(t, res.Path, "log", "--no-graph", "-r", "@", "-T", `author.email()`); got != "scoped@example.com" {
		t.Errorf("@'s author: %q", got)
	}
}

// trunk() resolves in every checkout: the project's isn't carried where
// it doesn't (it calls another of the project's aliases, or names a
// bookmark the checkout lacks), and a user's that doesn't either is
// replaced by root().
func TestMountJJTrunkFallback(t *testing.T) {
	e := newEngine(t)
	cfgPath := gittest.RequireJJ(t)
	r := jjProject(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	gittest.JJ(t, r.Dir, "config", "set", "--repo", `revset-aliases."base()"`, "feat")
	for _, c := range []struct {
		trunk, user, warning, want string
	}{
		{"base()", "", "the project's trunk() doesn't resolve", ""},
		{"nosuch", "", "the project's trunk() doesn't resolve", ""},
		{"", "base()", "so it is root() there", "root()"},
		{"base()", "base()", "so it is root() there", "root()"},
	} {
		if c.trunk != "" {
			gittest.JJ(t, r.Dir, "config", "set", "--repo", jjTrunk, jjx.TOMLString(c.trunk))
		} else {
			gittest.JJ(t, r.Dir, "config", "unset", "--repo", jjTrunk)
		}
		user := gittest.JJConfig
		if c.user != "" {
			user += "[revset-aliases]\n\"trunk()\" = " + jjx.TOMLString(c.user) + "\n"
		}
		if err := os.WriteFile(cfgPath, []byte(user), 0o644); err != nil {
			t.Fatal(err)
		}
		res := mount(t, e, MountOptions{Worktree: w.ID, Dir: tempDir(t)})
		if !res.JJ || !hasWarning(res, c.warning) {
			t.Fatalf("%+v: mount: %+v", c, res)
		}
		got, _, err := mustFindJJ(t).ConfigGet(context.Background(), res.Path, jjTrunk)
		if err != nil {
			t.Fatal(err)
		}
		listed := gittest.JJ(t, res.Path, "config", "list", "--repo")
		if c.want == "" && strings.Contains(listed, "trunk") || c.want != "" && got != c.want {
			t.Errorf("%+v: trunk() %q, repo config %q", c, got, listed)
		}
		gittest.JJ(t, res.Path, "log") // jj works there
	}
}

// A user's trunk() scoped to the checkout's folder applies only once the
// checkout is in place, and is checked there.
func TestMountJJTrunkScopedToCheckout(t *testing.T) {
	e := newEngine(t)
	cfgPath := gittest.RequireJJ(t)
	r := jjProject(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	dir := tempDir(t)
	scope := fmt.Sprintf("\n[[--scope]]\n--when.repositories = [%s]\n[--scope.revset-aliases]\n\"trunk()\" = \"missing_alias()\"\n", jjx.TOMLString(dir))
	if err := os.WriteFile(cfgPath, []byte(gittest.JJConfig+scope), 0o644); err != nil {
		t.Fatal(err)
	}
	res := mount(t, e, MountOptions{Worktree: w.ID, Dir: dir})
	if !res.JJ || !hasWarning(res, "so it is root() there") {
		t.Fatalf("mount: %+v", res)
	}
	gittest.JJ(t, res.Path, "log")
}

func mustFindJJ(t *testing.T) *jjx.JJ {
	t.Helper()
	j, err := jjx.Find(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// Bookmarks come from the project's alone: a user's setting that tracks
// another remote (one whose name has a dot) doesn't move them; jj's snapshot warnings are passed on.
func TestMountJJTracksOnlyLocal(t *testing.T) {
	e := newEngine(t)
	cfgPath := gittest.RequireJJ(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	old := r.Commit("first")
	r.Write("a.txt", "b\n", 0o644)
	r.Commit("second")
	r.Git("remote", "add", "corp.origin", "https://example.com/proj.git")
	r.Git("update-ref", "refs/remotes/corp.origin/main", old)
	gittest.JJ(t, r.Dir, "git", "init", "--colocate")
	if err := os.WriteFile(cfgPath, []byte(gittest.JJConfig+"[remotes.\"corp.origin\"]\nauto-track-bookmarks = \"*\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A valid trunk() survives jj's unrelated warnings.
	gittest.JJ(t, r.Dir, "config", "set", "--repo", jjTrunk, "main")
	r.Write("big.bin", strings.Repeat("x", 2<<20), 0o644)
	w := create(t, e, CreateOptions{Repo: r.Dir, FromWorkingCopy: true}).Worktree
	res := mount(t, e, MountOptions{Worktree: w.ID})
	if !res.JJ || !hasWarning(res, "jj: ") || !hasWarning(res, "big.bin") {
		t.Fatalf("mount: %+v", res)
	}
	if hasWarning(res, "trunk()") || !strings.Contains(gittest.JJ(t, res.Path, "config", "list", "--repo"), `"trunk()" = "main"`) {
		t.Errorf("trunk() not carried: %+v", res)
	}
	main := gittest.JJ(t, res.Path, "log", "--no-graph", "-r", "main", "-T", "commit_id")
	if main != w.BaseCommit {
		t.Errorf("main = %s, want the project's %s", main, w.BaseCommit)
	}
	bookmarks := gittest.JJ(t, res.Path, "bookmark", "list", "--all-remotes", "-T", `name ++ if(remote, "@" ++ remote) ++ if(tracked, " tracked") ++ "\n"`)
	lines := strings.Split(bookmarks, "\n")
	if !slices.Contains(lines, "main@corp.origin") || !slices.Contains(lines, "main@local tracked") {
		t.Errorf("bookmarks:\n%s", bookmarks)
	}
}

func TestMountJJUnborn(t *testing.T) {
	e := newEngine(t)
	gittest.RequireJJ(t)
	r := gittest.Init(t)
	gittest.JJ(t, r.Dir, "git", "init", "--colocate")
	r.Write("a.txt", "a\n", 0o644)
	w := create(t, e, CreateOptions{Repo: r.Dir, FromWorkingCopy: true}).Worktree
	if w.BaseCommit != "" {
		t.Fatalf("base %s", w.BaseCommit)
	}
	res := mount(t, e, MountOptions{Worktree: w.ID})
	if !res.JJ {
		t.Fatalf("mount: %+v", res)
	}
	if got := gittest.JJ(t, res.Path, "log", "--no-graph", "-r", "@-", "-T", "commit_id"); strings.Trim(got, "0") != "" {
		t.Errorf("@- = %s, want root()", got)
	}
	if got := gittest.JJ(t, res.Path, "diff", "--name-only"); got != "a.txt" {
		t.Errorf("@'s changes: %q", got)
	}
}

// A project with a remote named local of its own: the checkout has no
// remote for the project folder, so nothing is tracked through it.
func TestMountJJProjectHasLocalRemote(t *testing.T) {
	e := newEngine(t)
	gittest.RequireJJ(t)
	r := jjProject(t)
	r.Git("remote", "add", "local", "https://example.com/other.git")
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	res := mount(t, e, MountOptions{Worktree: w.ID})
	if !res.JJ {
		t.Fatalf("mount: %+v", res)
	}
	bookmarks := gittest.JJ(t, res.Path, "bookmark", "list", "--all-remotes", "-T", `name ++ if(remote, "@" ++ remote) ++ "\n"`)
	if strings.Contains(bookmarks, "feat") {
		t.Errorf("bookmarks:\n%s", bookmarks)
	}
}

// Every step of the jj setup happens before placing: a failure there
// leaves nothing behind.
func TestMountJJInterrupted(t *testing.T) {
	e := newEngine(t)
	gittest.RequireJJ(t)
	r := jjProject(t)
	gittest.JJ(t, r.Dir, "config", "set", "--repo", "user.email", "proj@example.com")
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	stop := errors.New("stopped")
	for _, step := range []string{"jj", "jj-config"} {
		e.step = func(name string) error {
			if name == step {
				return stop
			}
			return nil
		}
		if _, err := e.Mount(context.Background(), MountOptions{Worktree: w.ID}); !errors.Is(err, stop) {
			t.Fatalf("%s: %v", step, err)
		}
		wantNothingMounted(t, e, r, w.ID)
	}
	e.step = nil
	if res := mount(t, e, MountOptions{Worktree: w.ID}); !res.JJ {
		t.Errorf("mount: %+v", res)
	}
}

func wantNothingMounted(t *testing.T, e *Engine, r *gittest.Repo, wt string) {
	t.Helper()
	w, err := e.Worktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	if len(w.Checkouts) != 0 {
		t.Errorf("checkouts %+v", w.Checkouts)
	}
	for _, d := range []string{r.Path(".pairtree/worktrees"), r.Path(".pairtree/staging"), filepath.Join(e.s.Root(), "checkouts")} {
		if ents, _ := os.ReadDir(d); len(ents) != 0 {
			t.Errorf("left behind in %s: %v", d, ents)
		}
	}
}

// fakeJJProject is a Git repository with a .jj folder that jj never
// made, for tests that don't run a real jj.
func fakeJJProject(t *testing.T) *gittest.Repo {
	t.Helper()
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Write(".jj/.gitignore", "/*\n", 0o644)
	r.Commit("first")
	return r
}

// onlyGitOnPath sets PATH to a folder holding git and, if script isn't
// empty, a jj that runs it.
func onlyGitOnPath(t *testing.T, script string) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.Symlink(git, filepath.Join(bin, "git")); err != nil {
		t.Fatal(err)
	}
	if script != "" {
		if err := os.WriteFile(filepath.Join(bin, "jj"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
}

func TestMountJJMissing(t *testing.T) {
	e := newEngine(t)
	r := fakeJJProject(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	onlyGitOnPath(t, "")
	res := mount(t, e, MountOptions{Worktree: w.ID})
	if res.JJ || !hasWarning(res, "jj is not on PATH") {
		t.Errorf("mount: %+v", res)
	}
	if _, err := os.Lstat(filepath.Join(res.Path, ".jj")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf(".jj in the checkout: %v", err)
	}
}

// stubJJ is a jj that logs its arguments to $STUB_LOG, prints
// $STUB_VERSION for --version and $STUB_ROOT for git root, finds no
// config, and fails git init.
const stubJJ = `echo "$*" >> "$STUB_LOG"
case "$*" in
*--version*) echo "$STUB_VERSION" ;;
*"git root"*) echo "$STUB_ROOT" ;;
*"config list"*) ;;
*"config get"*) echo "Config error: Value not found for x" >&2; exit 1 ;;
*"git init"*) echo "init failed" >&2; exit 1 ;;
*) exit 1 ;;
esac
`

func TestMountJJStub(t *testing.T) {
	e := newEngine(t)
	r := fakeJJProject(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	log := filepath.Join(t.TempDir(), "log")
	t.Setenv("STUB_LOG", log)
	onlyGitOnPath(t, stubJJ)
	for _, c := range []struct{ version, root, warning string }{
		{"jj 0.37.9", r.Path(".git"), "found 0.37.9, need 0.38.0 or later"},
		{"jj nightly", r.Path(".git"), `can't read its version from "jj nightly"`},
		{"jj 0.40.0", "/elsewhere/.git", "not colocated"},
	} {
		t.Setenv("STUB_VERSION", c.version)
		t.Setenv("STUB_ROOT", c.root)
		res := mount(t, e, MountOptions{Worktree: w.ID, Dir: tempDir(t)})
		if res.JJ || !hasWarning(res, c.warning) {
			t.Errorf("%s: %+v", c.version, res)
		}
	}

	// A jj new enough, whose init fails: the mount fails, leaving nothing.
	os.Remove(log)
	t.Setenv("STUB_VERSION", "jj 0.40.0-abc")
	t.Setenv("STUB_ROOT", r.Path(".git"))
	if _, err := e.Mount(context.Background(), MountOptions{Worktree: w.ID}); err == nil || !strings.Contains(err.Error(), "init failed") {
		t.Fatalf("mount: %v", err)
	}
	if ents, _ := os.ReadDir(r.Path(".pairtree/staging")); len(ents) != 0 {
		t.Errorf("staging left behind: %v", ents)
	}
	data, _ := os.ReadFile(log)
	want := `--no-pager --color=never --config remotes."local".auto-track-bookmarks="*" --config git.auto-local-bookmark=false --config revset-aliases."trunk()"="root()" git init --colocate`
	if !strings.Contains(string(data), want) {
		t.Errorf("jj ran:\n%s\nwant %s", data, want)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if !strings.Contains(line, "git init") && !strings.Contains(line, "--version") && !strings.Contains(line, "--ignore-working-copy") {
			t.Errorf("snapshots: %s", line)
		}
	}
}

// A head that records something in .jj (from an older Pairtree) mounts
// without jj.
func TestJJForRecordedJJ(t *testing.T) {
	gittest.Setup(t)
	r := fakeJJProject(t)
	findJJ = func(context.Context) (*jjx.JJ, error) { return &jjx.JJ{Path: "/nonexistent/jj"}, nil }
	t.Cleanup(func() { findJJ = jjx.Find })
	proj, err := gitx.Open(context.Background(), r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	j, warn, err := jjFor(context.Background(), proj, Manifest{".jj/x": File("100644", "h")}, "", false)
	if j != nil || err != nil || !strings.Contains(warn, "records .jj/x") {
		t.Errorf("%v %q %v", j, warn, err)
	}
	// A base commit that tracks something in .jj.
	r.Write(".JJ/tracked", "t\n", 0o644)
	r.Git("add", "-f", ".JJ/tracked")
	base := r.Commit("tracks .jj")
	j, warn, err = jjFor(context.Background(), proj, Manifest{}, base, false)
	if j != nil || err != nil || !strings.Contains(warn, "jj's folder, in its tree") {
		t.Errorf("%v %q %v", j, warn, err)
	}
}

// A head whose conflict on a .jj path has no ours side (nothing of it
// on disk) mounts without jj too, and the warning names the first such
// path in sorted order.
func TestMountJJRecordedConflict(t *testing.T) {
	e := newEngine(t)
	r := fakeJJProject(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	hash, err := testPutBlob(e, []byte("theirs\n"))
	if err != nil {
		t.Fatal(err)
	}
	ent := File(ModeFile, hash)
	held, err := e.s.Lock(context.Background(), store.WorktreeLock(w.ID))
	if err != nil {
		t.Fatal(err)
	}
	log, err := e.s.WorktreeLog(w.ID, EditsLog)
	if err != nil {
		t.Fatal(err)
	}
	var recs []any
	// One spelling only: a file system that ignores case would refuse
	// .jj and .JJ side by side before the .jj check runs.
	for i, p := range []string{".JJ/z", ".JJ/c", ".JJ/d"} {
		md := Entry{Type: TypeConflict, Kind: ConflictModifyDelete, Base: &ent, Theirs: &ent}
		recs = append(recs, &Edit{Seq: int64(i + 1), Time: time.Now().UTC(), Op: OpWrite, Path: p, After: &md,
			Author: Author{Kind: AuthorHuman, Name: "test"}, Origin: OriginConflict})
	}
	if _, err := log.Append(held, store.NewID(store.PrefixBatch), recs); err != nil {
		t.Fatal(err)
	}
	held.Release()
	// Their disk form has nothing in .jj.
	if files, _ := diskFiles(headOf(t, e, w.ID).Manifest); slices.ContainsFunc(slices.Collect(maps.Keys(files)), IsJJ) {
		t.Fatalf("disk form holds a .jj path: %v", files)
	}
	findJJ = func(context.Context) (*jjx.JJ, error) { return &jjx.JJ{Path: "/nonexistent/jj"}, nil }
	t.Cleanup(func() { findJJ = jjx.Find })
	for range 3 {
		res := mount(t, e, MountOptions{Worktree: w.ID, Dir: tempDir(t)})
		if res.JJ || !hasWarning(res, "records .JJ/c, in jj's folder") {
			t.Fatalf("mount: %+v", res)
		}
	}
}

// fixTrunk sets trunk() to root() once: if even that doesn't resolve,
// it fails rather than setting it again.
func TestFixTrunkRootFails(t *testing.T) {
	log := filepath.Join(t.TempDir(), "log")
	t.Setenv("STUB_LOG", log)
	stub := filepath.Join(t.TempDir(), "jj")
	script := "#!/bin/sh\n" + `echo "$*" >> "$STUB_LOG"
case "$*" in
*"config set"*|*"config unset"*) ;;
*) echo "Config error: broken" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	j := &jjx.JJ{Path: stub}
	for _, carried := range []bool{false, true} {
		os.Remove(log)
		warnings, err := fixTrunk(context.Background(), j, t.TempDir(), carried)
		if err == nil || !strings.Contains(err.Error(), "trunk() doesn't resolve in the checkout") {
			t.Errorf("carried %v: %v", carried, err)
		}
		want := 1
		if carried {
			want = 2
		}
		if len(warnings) != 0 {
			t.Errorf("carried %v: warnings %q returned with an error", carried, warnings)
		}
		data, _ := os.ReadFile(log)
		if n := strings.Count(string(data), "config set"); n != 1 {
			t.Errorf("carried %v: root() set %d times:\n%s", carried, n, data)
		}
		if n := strings.Count(string(data), " log "); n != want+1 {
			t.Errorf("carried %v: trunk() checked %d times:\n%s", carried, n, data)
		}
	}
}

func TestJJReserved(t *testing.T) {
	for p, want := range map[string]bool{
		".jj": true, ".jj/repo/store": true, ".JJ/x": true, "a/.jj": false, ".jjx": false, ".jj-ready": false,
	} {
		if IsJJ(p) != want || IsGenerated(p) != want {
			t.Errorf("%s: IsJJ %v IsGenerated %v", p, IsJJ(p), IsGenerated(p))
		}
	}
	if _, err := parseLinked([]byte(".jj/repo\n")); !errors.Is(err, ErrBadLinked) {
		t.Errorf("linked .jj: %v", err)
	}

	// Never recorded from a commit or the working copy, even where Git
	// lists it, and never added.
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Write(".jj/tracked", "t\n", 0o644)
	r.Commit("first")
	r.Write(".jj/untracked", "u\n", 0o644)
	for _, opts := range []CreateOptions{{Repo: r.Dir}, {Repo: r.Dir, FromWorkingCopy: true}} {
		res := create(t, e, opts)
		head, _ := e.Head(res.Worktree.ID)
		for p := range head.Manifest {
			if IsJJ(p) {
				t.Errorf("%+v: recorded %s", opts, p)
			}
		}
		if !slices.Contains(res.Skipped, Skipped{".jj/tracked", SkipJJ}) {
			t.Errorf("%+v: skipped %v", opts, res.Skipped)
		}
	}
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	if _, err := e.Mount(context.Background(), MountOptions{Worktree: w.ID, Dir: r.Dir, Existing: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Include(context.Background(), r.Dir, []string{".jj/untracked"}, true); err == nil || !strings.Contains(err.Error(), "jj's .jj folder") {
		t.Errorf("include: %v", err)
	}
	if _, err := e.Sync(context.Background(), r.Dir, SyncOptions{Author: "me"}); err != nil {
		t.Fatal(err)
	}
	head, _ := e.Head(w.ID)
	for p := range head.Manifest {
		if IsJJ(p) {
			t.Errorf("synced %s", p)
		}
	}
}
