package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/store"
)

// TestRemoteAutoCLI turns automatic push on for an adopted clone, pushes
// its code, and checks that a sync pushes the history and status says so.
func TestRemoteAutoCLI(t *testing.T) {
	gittest.Setup(t)
	seed := repo(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	origin := filepath.Join(base, "origin.git")
	clone := filepath.Join(base, "clone")
	for _, args := range [][]string{{"clone", "-q", "--bare", seed.Dir, origin}, {"clone", "-q", origin, clone}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	// The worker runs in this process instead of a detached one.
	old := spawnAuto
	spawnAuto = func(root string) error {
		s, err := store.Open(root)
		if err != nil {
			return err
		}
		return engine.New(s).AutoRun(context.Background())
	}
	t.Cleanup(func() { spawnAuto = old })

	shared := filepath.Join(base, "shared")
	mustRun(t, "adopt", clone)
	mustRun(t, "remote", "add", "shared", shared)
	t.Chdir(clone)
	out, _ := mustRun(t, "remote", "auto")
	if !strings.Contains(out, "is off") {
		t.Fatalf("auto before setting up: %s", out)
	}
	mustFail(t, "give --push", "remote", "auto", "shared")
	mustFail(t, "--off takes", "remote", "auto", "--off", "--push")
	out, _ = mustRun(t, "remote", "auto", "shared", "--push")
	if !strings.Contains(out, "automatic push with remote shared") || !strings.Contains(out, "whole recorded history") {
		t.Fatalf("auto --push: %s", out)
	}
	if err := os.WriteFile(filepath.Join(clone, "new.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-q", "-m", "new"}, {"push", "-q", "origin", "HEAD:refs/heads/main"}} {
		if out, err := exec.Command("git", append([]string{"-C", clone}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	mustRun(t, "sync")
	out, _ = mustRun(t, "status")
	if !strings.Contains(out, "last push: ok") || !strings.Contains(out, "generation 1") {
		t.Fatalf("status after the push:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "status", "shared")
	if strings.Contains(out, "local only") {
		t.Fatalf("remote status after the automatic push:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "auto", "--off")
	if !strings.Contains(out, "is off") {
		t.Fatalf("auto --off: %s", out)
	}
	out, _ = mustRun(t, "status")
	if strings.Contains(out, "automatic") {
		t.Fatalf("status after --off:\n%s", out)
	}
}
