package hooks

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/store"
)

// TestWorkspaceForkSession: the first session started in a `workspace
// add --fork` folder binds to the fork, which owns it, and gets its
// conversation; a later one doesn't. The first session in a regular
// fork's mounted worktree gets the conversation too.
func TestWorkspaceForkSession(t *testing.T) {
	e := newEnv(t)
	owner := e.bindContract("s0")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s0", "turn": "p0", "text": "owner's prompt"})
	e.mustEvent(map[string]any{"event": EventTurnEnd, "session": "s0", "reply": "owner's reply"})
	e.repo.Write("dirty.txt", "uncommitted\n", 0o644)
	ctx := context.Background()

	add, err := e.eng.WorkspaceAdd(ctx, engine.WorkspaceAddOptions{Dir: e.repo.Dir, Name: "f", Fork: true})
	if err != nil {
		t.Fatal(err)
	}
	res, errs := e.event(map[string]any{"event": EventSessionStart, "session": "s1", "source": "startup", "cwd": add.Path})
	if errs != "" || !strings.Contains(res.Context, "a fork of thread "+owner) || !strings.Contains(res.Context, "owner's prompt") ||
		!strings.Contains(res.Context, "starts at commit "+add.Base) || !strings.Contains(res.Context, "dirty.txt") {
		t.Fatalf("start: %+v %q", res, errs)
	}
	if s := e.contractSession("s1"); s.Thread != add.Thread || s.Lease == nil {
		t.Fatalf("s1: %+v", s)
	}
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s1"})
	res, errs = e.event(map[string]any{"event": EventSessionStart, "session": "s2", "source": "startup", "cwd": add.Path})
	if errs != "" || res.Context != "" {
		t.Fatalf("second start: %+v %q", res, errs)
	}
	if s := e.contractSession("s2"); s.Thread != add.Thread {
		t.Fatalf("s2: %+v", s)
	}
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s2"})

	// A regular fork, mounted.
	f, err := e.eng.ForkThread(ctx, owner, engine.ForkOptions{Author: "Test Author"})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "fork")
	if _, err := e.eng.Mount(ctx, engine.MountOptions{Worktree: f.Worktrees[0].Worktree, Dir: dir}); err != nil {
		t.Fatal(err)
	}
	res, errs = e.event(map[string]any{"event": EventSessionStart, "session": "s3", "source": "startup", "cwd": dir})
	if errs != "" || !strings.Contains(res.Context, "uncommitted edits included") || !strings.Contains(res.Context, "owner's reply") {
		t.Fatalf("mounted fork's start: %+v %q", res, errs)
	}
	if s := e.contractSession("s3"); s.Thread != f.Thread.ID {
		t.Fatalf("s3: %+v", s)
	}
}

// A SessionStart in or below the folder of an unfinished `workspace add
// --fork` waits for it, and isn't recorded if it stays unfinished, even
// in a folder inside another checkout.
func TestSessionStartWaitsForForkAdd(t *testing.T) {
	e := newEnv(t)
	owner := e.bindContract("s0")
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s0"})
	nested := filepath.Join(e.repo.Dir, "nested")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(nested)
	if err != nil {
		t.Fatal(err)
	}
	recPath, err := e.eng.Store().WorkspacePath(store.FolderKey(real))
	if err != nil {
		t.Fatal(err)
	}
	rec := map[string]any{"op": "add", "path": real, "main": e.repo.Dir, "name": "nested", "vcs": "git",
		"fork": map[string]any{"from": owner, "thread": "thread_000000000000", "worktree": "wt_000000000000"}, "time": time.Now()}
	if err := e.eng.Store().WriteJSON(recPath, rec); err != nil {
		t.Fatal(err)
	}

	res, _ := e.event(map[string]any{"event": EventSessionStart, "session": "s1", "source": "startup", "cwd": nested})
	if !strings.Contains(res.Warning, "interrupted") {
		t.Fatalf("start: %+v", res)
	}
	if s, err := e.eng.Session(testAgent, "s1"); err == nil {
		t.Fatalf("s1 recorded: %+v", s)
	}

	// An add holding the folder's lock: the session waits for it.
	held, err := e.eng.Store().Lock(context.Background(), store.FolderLock(store.FolderKey(real)))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(200 * time.Millisecond)
		if err := e.eng.Store().RemoveFile(recPath); err != nil {
			t.Error(err)
		}
		held.Release()
	}()
	res, errs := e.event(map[string]any{"event": EventSessionStart, "session": "s2", "source": "startup", "cwd": nested})
	<-done
	if errs != "" || res.Warning != "" {
		t.Fatalf("start after the add: %+v %q", res, errs)
	}
	if s := e.contractSession("s2"); s.Thread != owner {
		t.Fatalf("s2: %+v", s)
	}
}
