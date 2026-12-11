package hooks

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
)

// TestHookAutoPush: a hook's sync notices the code push an agent's Bash
// tool made, and the history is pushed once the hook's locks are
// released.
func TestHookAutoPush(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	origin := filepath.Join(t.TempDir(), "origin.git")
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "--bare", origin)
	e.repo.Git("remote", "add", "origin", origin)
	e.repo.Git("push", "-q", "-u", "origin", "HEAD:refs/heads/main")
	if _, err := e.eng.RemoteAdd(ctx, "shared", filepath.Join(t.TempDir(), "shared")); err != nil {
		t.Fatal(err)
	}
	w, err := e.eng.Worktree(e.wt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.eng.AutoConfigure(ctx, engine.AutoOptions{Project: w.Project, Dir: e.repo.Dir, Remote: "shared", Push: true}); err != nil {
		t.Fatal(err)
	}
	ran := 0
	e.eng.StartAuto = func() error {
		ran++
		return e.eng.AutoRun(ctx)
	}
	e.start("s1")
	e.prompt("s1", "push it")
	e.pre("s1", "t1", "Bash")
	e.repo.Write("b.txt", "b\n", 0o644)
	e.repo.Commit("two")
	e.repo.Git("push", "-q", "origin", "HEAD:refs/heads/main")
	e.post("s1", "t1", "Bash")
	st, err := e.eng.ProjectAutoStatus(ctx, w.Project)
	if err != nil {
		t.Fatal(err)
	}
	if ran == 0 || st == nil || st.LastPush == nil || st.LastPush.Outcome != engine.AutoOK {
		t.Fatalf("after the hook: worker ran %d times, status %+v", ran, st)
	}
}
