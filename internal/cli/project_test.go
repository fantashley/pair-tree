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
