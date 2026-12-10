package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
)

func TestSharedForkCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	dir := filepath.Join(t.TempDir(), "co")
	mustRun(t, "worktree", "mount", wt, dir)
	out, _ = mustRun(t, "thread", "create", "--title", "main", "--worktree", wt)
	thread := strings.TrimSpace(out)

	mustFail(t, "", "thread", "fork", thread, "--share", "--at", "1")
	out, errs := mustRun(t, "thread", "fork", thread, "--share")
	fork := strings.TrimSpace(out)
	if !strings.HasPrefix(fork, "thread_") || !strings.Contains(errs, "it shares "+wt) || !strings.Contains(errs, "nothing claimed here") {
		t.Fatalf("fork: %q %q", out, errs)
	}
	out, _ = mustRun(t, "thread", "show", fork)
	if !strings.Contains(out, "a shared fork: it works in "+wt) {
		t.Fatalf("show: %q", out)
	}
	mustFail(t, "isn't shared", "thread", "claim", thread, dir)
	out, errs = mustRun(t, "thread", "claim", fork, dir)
	if real, _ := filepath.EvalSymlinks(dir); strings.TrimSpace(out) != real || !strings.Contains(errs, "records thread "+fork) {
		t.Fatalf("claim: %q %q", out, errs)
	}
	out, _ = mustRun(t, "status", dir)
	if !strings.Contains(out, "claimed for thread "+fork) {
		t.Fatalf("status: %q", out)
	}
	out, _ = mustRun(t, "thread", "undo", fork)
	if !strings.Contains(out, "has no guest edits") {
		t.Fatalf("undo: %q", out)
	}
	mustFail(t, "--edit needs --worktree", "thread", "undo", fork, "--edit", "1")
}
