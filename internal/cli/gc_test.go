package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
)

func TestGCCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	r.Write("f.txt", "one\n", 0o644)
	r.Commit("first")
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	out, _ = mustRun(t, "thread", "create", "--title", "doomed", "--worktree", wt)
	thread := strings.TrimSpace(out)
	dir := filepath.Join(t.TempDir(), "co")
	mustRun(t, "worktree", "mount", wt, dir)
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("only here\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "sync", dir)
	mustRun(t, "thread", "delete", thread, "--force")

	out, _ = mustRun(t, "gc", "--dry-run", "--json")
	var dry engine.GCResult
	if err := json.Unmarshal([]byte(out), &dry); err != nil {
		t.Fatalf("--json %s: %v", out, err)
	}
	// The only worktree is gone: nothing is referenced.
	if !dry.DryRun || dry.Removed == 0 || dry.Removed != dry.Blobs || dry.Worktrees != 0 {
		t.Fatalf("dry run %s", out)
	}
	out, _ = mustRun(t, "gc")
	if !strings.HasPrefix(out, "removed "+strconv.Itoa(dry.Removed)+" blobs") || !strings.Contains(out, "held the blob guard") {
		t.Fatalf("gc:\n%s", out)
	}
	out, _ = mustRun(t, "gc")
	if !strings.HasPrefix(out, "removed 0 blobs") {
		t.Fatalf("second gc:\n%s", out)
	}
}
