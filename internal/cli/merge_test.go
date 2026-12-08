package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
)

func TestForkDiffMergeCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	r.Write("lines.txt", "1\n2\n3\n", 0o644)
	r.Commit("lines")
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	dir := filepath.Join(t.TempDir(), "co")
	mustRun(t, "worktree", "mount", wt, dir)
	out, _ = mustRun(t, "thread", "create", "--title", "main", "--worktree", wt)
	thread := strings.TrimSpace(out)

	out, errs := mustRun(t, "thread", "fork", thread, "--name", "side")
	fork := strings.TrimSpace(out)
	if !strings.HasPrefix(fork, "thread_") || !strings.Contains(errs, "forked "+wt) {
		t.Fatalf("fork: %q %q", out, errs)
	}
	out, _ = mustRun(t, "worktree", "list", "--thread", fork, "--json")
	var wts []engine.Worktree
	if err := json.Unmarshal([]byte(out), &wts); err != nil || len(wts) != 1 {
		t.Fatalf("fork's worktrees %s: %v", out, err)
	}
	side := wts[0].ID
	sideDir := filepath.Join(t.TempDir(), "side")
	mustRun(t, "worktree", "mount", side, sideDir)
	if err := os.WriteFile(filepath.Join(sideDir, "lines.txt"), []byte("1\nside\n3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "sync", sideDir, "--author", "Ann")

	// The fork's diff against its base commit.
	out, _ = mustRun(t, "worktree", "diff", side)
	if !strings.Contains(out, "diff --git a/lines.txt b/lines.txt\n--- a/lines.txt\n+++ b/lines.txt\n@@ -1,3 +1,3 @@\n 1\n-2\n+side\n 3\n") {
		t.Errorf("diff:\n%s", out)
	}
	out, _ = mustRun(t, "worktree", "diff", side, "--since", "0", "--json")
	var d engine.WorktreeDiff
	if err := json.Unmarshal([]byte(out), &d); err != nil || len(d.Files) != 1 || d.Files[0].Status != engine.DiffModified {
		t.Errorf("diff --json %s: %v", out, err)
	}

	// A conflicting change in the main worktree: the preview shows it,
	// the merge makes it and exits 1.
	if err := os.WriteFile(filepath.Join(dir, "lines.txt"), []byte("1\nmain\n3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "sync", dir, "--author", "Ann")
	out, _ = mustRun(t, "worktree", "diff", wt, "--merge", side)
	if !strings.Contains(out, "conflict (text): lines.txt") || !strings.Contains(out, "+<<<<<<< ") {
		t.Errorf("preview:\n%s", out)
	}
	code, out, errs := run(t, "worktree", "merge", side, "--into", wt, "--author", "Ann")
	if code != 1 || !strings.Contains(out, "C lines.txt") || !strings.Contains(errs, "1 conflict: lines.txt") {
		t.Errorf("merge: exit %d\n%s\n%s", code, out, errs)
	}
	data, err := os.ReadFile(filepath.Join(dir, "lines.txt"))
	if err != nil || !strings.Contains(string(data), "<<<<<<< ") {
		t.Errorf("conflict on disk: %q %v", data, err)
	}
	mustFail(t, "unresolved conflicts", "worktree", "merge", wt, "--into", side)
	mustFail(t, "--into", "worktree", "merge", side)

	// Resolved, then merged back the other way.
	if err := os.WriteFile(filepath.Join(dir, "lines.txt"), []byte("1\nboth\n3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "sync", dir, "--author", "Ann")
	out, _ = mustRun(t, "worktree", "merge", wt, "--into", side, "--json")
	var m engine.WorktreeMerge
	if err := json.Unmarshal([]byte(out), &m); err != nil || len(m.Conflicts) != 0 || m.Base.Kind != engine.MergeBaseState {
		t.Errorf("merge back %s: %v", out, err)
	}
	if data, _ := os.ReadFile(filepath.Join(sideDir, "lines.txt")); string(data) != "1\nboth\n3\n" {
		t.Errorf("side after merging back: %q", data)
	}
	out, _ = mustRun(t, "worktree", "merge", wt, "--into", side)
	if !strings.Contains(out, "nothing to merge") {
		t.Errorf("merge again: %s", out)
	}
}
