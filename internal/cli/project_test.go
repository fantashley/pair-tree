package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
)

func TestProjectEndpointCLI(t *testing.T) {
	gittest.Setup(t)
	t.Setenv("PAIRTREE_HOME", filepath.Join(t.TempDir(), "pairdb"))
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Commit("one")
	r.Git("remote", "add", "origin", "github-personal:o/r")
	out, _ := mustRun(t, "project", "endpoint", r.Dir)
	if !strings.Contains(out, "identity: remote github-personal:o/r") || strings.Contains(out, "canonical:") || !strings.Contains(out, "(new)") {
		t.Fatalf("show: %q", out)
	}
	out, _ = mustRun(t, "project", "endpoint", r.Dir, "--url", "git@github.com:o/r.git")
	if !strings.Contains(out, "endpoint: https://github.com/o/r (url)") || !strings.Contains(out, "canonical: https://github.com/o/r") {
		t.Fatalf("set: %q", out)
	}
	if code, _, stderr := run(t, "project", "endpoint", r.Dir, "--url", ""); code == 0 || !strings.Contains(stderr, "--url is empty") {
		t.Fatalf("an empty --url: %d %q", code, stderr)
	}
	if code, _, stderr := run(t, "project", "endpoint", r.Dir, "--url", "x", "--remove"); code == 0 || !strings.Contains(stderr, "none of the others") && !strings.Contains(stderr, "were all set") {
		t.Fatalf("two flags: %d %q", code, stderr)
	}
	mustRun(t, "adopt", r.Dir)
	out, _ = mustRun(t, "worktree", "list")
	if !strings.Contains(out, r.Dir) {
		t.Fatalf("list: %q", out)
	}
	out, _ = mustRun(t, "project", "endpoint", r.Dir, "--remove")
	if strings.Contains(out, "endpoint:") {
		t.Fatalf("remove: %q", out)
	}
}

func TestProjectJoinCLI(t *testing.T) {
	gittest.Setup(t)
	t.Setenv("PAIRTREE_HOME", filepath.Join(t.TempDir(), "pairdb"))
	clone := func(url string) string {
		r := gittest.Init(t)
		r.Write("a.txt", "a\n", 0o644)
		r.Commit("one")
		r.Git("remote", "add", "origin", url)
		return r.Dir
	}
	// Two projects of one repository: the alias's, made before it had
	// an endpoint, and the canonical URL's.
	aliased := clone("github-personal:o/r")
	mustRun(t, "adopt", aliased)
	canon := clone("https://github.com/o/r")
	mustRun(t, "adopt", canon)
	out, _ := mustRun(t, "project", "list")
	if strings.Count(out, "worktrees") != 2 || !strings.Contains(out, "remote github-personal:o/r") {
		t.Fatalf("list: %q", out)
	}
	mustFail(t, "nothing shows these are one repository", "project", "join", aliased, canon)
	mustFail(t, "two projects", "project", "join", aliased)
	mustFail(t, "no interrupted join", "project", "join")
	mustRun(t, "project", "endpoint", aliased, "--url", "git@github.com:o/r.git")
	out, _ = mustRun(t, "project", "join", aliased, canon, "--clone", aliased, "--dry-run")
	if !strings.Contains(out, "would join") || !strings.Contains(out, "worktrees moved: 1") {
		t.Fatalf("dry run: %q", out)
	}
	out, _ = mustRun(t, "project", "join", canon, aliased, "--clone", aliased)
	if !strings.HasPrefix(out, "joined proj_") || !strings.Contains(out, "the clone's endpoint connects them") {
		t.Fatalf("join: %q", out)
	}
	out, _ = mustRun(t, "project", "list")
	if strings.Count(out, "worktrees") != 1 || !strings.Contains(out, "2 worktrees") || !strings.Contains(out, "joined into proj_") {
		t.Fatalf("list after: %q", out)
	}
	// Both checkouts still record.
	for _, dir := range []string{aliased, canon} {
		mustRun(t, "sync", dir, "--agent", "claude-code")
	}
}

func TestProjectRootCLI(t *testing.T) {
	gittest.Setup(t)
	t.Setenv("PAIRTREE_HOME", filepath.Join(t.TempDir(), "pairdb"))
	clone := func(url string) *gittest.Repo {
		r := gittest.Init(t)
		r.Write("a.txt", "a\n", 0o644)
		r.Commit("one")
		r.Git("remote", "add", "origin", url)
		return r
	}
	main := clone("git@github.com:o/r.git")
	mustRun(t, "adopt", main.Dir)
	// A clone made later, as a check in a temporary folder would.
	temp := clone("https://github.com/o/r")
	mustRun(t, "adopt", temp.Dir)

	out, _ := mustRun(t, "project", "list")
	if strings.Count(out, "worktrees") != 1 || !strings.Contains(out, "  o/r  remote https://github.com/o/r  2 worktrees\n  root: "+main.Dir+"\n") {
		t.Fatalf("list: %q", out)
	}
	var list struct {
		Projects []struct {
			ID, Name, Root string
			ShortName      string `json:"short_name"`
		}
	}
	jsonOut := func(v any, args ...string) {
		t.Helper()
		out, _ := mustRun(t, args...)
		if err := json.Unmarshal([]byte(out), v); err != nil {
			t.Fatalf("%v: %v: %q", args, err, out)
		}
	}
	jsonOut(&list, "project", "list", "--json")
	if len(list.Projects) != 1 || list.Projects[0].Name != "o/r" || list.Projects[0].ShortName != "r" || list.Projects[0].Root != main.Dir {
		t.Fatalf("list --json: %+v", list)
	}
	id := list.Projects[0].ID

	t.Chdir(temp.Dir)
	out, _ = mustRun(t, "project", "root")
	if out != "project: "+id+" (o/r)\nroot: "+main.Dir+"\nremote origin: git@github.com:o/r.git\n" {
		t.Fatalf("show: %q", out)
	}
	out, _ = mustRun(t, "project", "root", ".")
	if out != "project: "+id+" (o/r)\nroot: "+temp.Dir+" (was "+main.Dir+")\nremote origin: https://github.com/o/r\n" {
		t.Fatalf("set: %q", out)
	}
	type rootOut struct {
		Project, Root, Previous, Problem string
		Changed                          bool
	}
	var set rootOut
	jsonOut(&set, "project", "root", main.Dir, "--json")
	if set.Project != id || set.Root != main.Dir || set.Previous != temp.Dir || !set.Changed {
		t.Fatalf("set --json: %+v", set)
	}

	mustFail(t, "can't be the project's root", "project", "root", t.TempDir())
	other := clone("https://github.com/o/unrecorded")
	mustFail(t, "no project is recorded", "project", "root", other.Dir)
	mustFail(t, "accepts at most 1 arg", "project", "root", main.Dir, temp.Dir)
	set = rootOut{}
	jsonOut(&set, "project", "root", "--json")
	if set.Root != main.Dir || set.Changed {
		t.Fatalf("refusals changed the root: %+v", set)
	}

	// The root gone: shown as such.
	t.Chdir(temp.Dir)
	if err := os.RemoveAll(main.Dir); err != nil {
		t.Fatal(err)
	}
	out, _ = mustRun(t, "project", "root")
	if !strings.Contains(out, "root: "+main.Dir+"\n  the folder is gone: the next adopt or worktree create moves it") {
		t.Fatalf("show a removed root: %q", out)
	}
	set = rootOut{}
	jsonOut(&set, "project", "root", "--json")
	if set.Problem != "the folder is gone" {
		t.Fatalf("show --json: %+v", set)
	}
}
