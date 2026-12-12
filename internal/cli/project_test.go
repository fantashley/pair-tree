package cli

import (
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
