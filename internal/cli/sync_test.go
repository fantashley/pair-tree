package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/store"
)

// edits returns the ops and paths of the worktree's recorded edits, in
// order.
func edits(t *testing.T, wt string) []string {
	t.Helper()
	s, err := store.OpenDefault()
	if err != nil {
		t.Fatal(err)
	}
	log, err := s.WorktreeLog(wt, engine.EditsLog)
	if err != nil {
		t.Fatal(err)
	}
	batches, err := log.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, b := range batches {
		for _, raw := range b.Records {
			var ed engine.Edit
			if err := json.Unmarshal(raw, &ed); err != nil {
				t.Fatal(err)
			}
			if ed.Op == "" {
				continue // a merge or commit record
			}
			out = append(out, ed.Op+" "+ed.Path)
		}
	}
	return out
}

// commits returns the commits the worktree's commit records name, in
// order.
func commits(t *testing.T, wt string) []string {
	t.Helper()
	s, err := store.OpenDefault()
	if err != nil {
		t.Fatal(err)
	}
	log, err := s.WorktreeLog(wt, engine.EditsLog)
	if err != nil {
		t.Fatal(err)
	}
	batches, err := log.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, b := range batches {
		for _, raw := range b.Records {
			var rec engine.CommitRecord
			if err := json.Unmarshal(raw, &rec); err != nil {
				t.Fatal(err)
			}
			if rec.Kind == engine.KindCommit {
				out = append(out, rec.Commit)
			}
		}
	}
	return out
}

// TestDogfoodSetup runs the commands AGENTS.md gives for recording this
// repository's own development: adopt the repository folder as a
// checkout of a worktree recorded from its working copy, then sync.
func TestDogfoodSetup(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	// A colocated jj repository keeps its own folder, which it ignores.
	r.Write(".jj/.gitignore", "/*\n", 0o644)
	r.Write(".jj/repo/store", "jj data\n", 0o644)
	r.Write("wip.txt", "uncommitted\n", 0o644)
	r.Git("config", "user.name", "Dog Fooder")
	t.Chdir(r.Dir)

	out, _ := mustRun(t, "--json", "adopt")
	var a engine.Adopted
	if err := json.Unmarshal([]byte(out), &a); err != nil {
		t.Fatal(err)
	}
	wt := a.Worktree.ID
	if a.Checkout.Path != r.Dir || a.Existing {
		t.Errorf("adopt printed %s", out)
	}
	// Nothing differs yet: the first sync records nothing.
	out, _ = mustRun(t, "sync")
	if !strings.Contains(out, "0 edits recorded") {
		t.Errorf("first sync: %q", out)
	}
	r.Write("main.go", "package main\n\nfunc main() {}\n", 0o644)
	r.Write("sub/new.txt", "new\n", 0o644)
	out, _ = mustRun(t, "status")
	for _, want := range []string{"(adopted)", "detached", "M main.go", "A sub/new.txt"} {
		if !strings.Contains(out, want) {
			t.Errorf("status doesn't say %q:\n%s", want, out)
		}
	}
	out, errs := mustRun(t, "sync")
	if !strings.Contains(out, "2 edits recorded") || !strings.Contains(errs, "M main.go") || !strings.Contains(errs, "A sub/new.txt") {
		t.Errorf("sync: %q %q", out, errs)
	}
	if got := edits(t, wt); strings.Join(got, ",") != "write main.go,write sub/new.txt" {
		t.Errorf("edits: %q", got)
	}
	out, _ = mustRun(t, "status")
	if !strings.Contains(out, "nothing to sync") {
		t.Errorf("status: %s", out)
	}
	// Git still shows the project as it was, apart from the edits.
	if st := r.Git("status", "--porcelain"); strings.Contains(st, ".pairtree") || strings.Contains(st, ".jj") {
		t.Errorf("git status:\n%s", st)
	}
}

func TestSyncCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	wt, _ := mustRun(t, "worktree", "create", r.Dir)
	wt = strings.TrimSpace(wt)
	dir, _ := mustRun(t, "worktree", "mount", wt)
	dir = strings.TrimSpace(dir)
	os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main // edited\n"), 0o644)

	out, _ := mustRun(t, "--json", "sync", dir, "--agent", "claude-code")
	var res engine.SyncResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if len(res.Batches) != 1 || len(res.Batches[0].Edits) != 1 || res.Batches[0].Edits[0].Author != (engine.Author{Kind: engine.AuthorAgent, Name: "claude-code"}) {
		t.Errorf("result: %+v", res)
	}
	mustFail(t, "if any flags in the group [author agent unknown] are set none of the others can be", "sync", dir, "--agent", "x", "--author", "y")
	mustFail(t, "if any flags in the group [author agent unknown] are set none of the others can be", "sync", dir, "--unknown", "--author", "y")

	// --unknown credits no one.
	os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main // by someone\n"), 0o644)
	out, _ = mustRun(t, "--json", "sync", dir, "--unknown")
	res = engine.SyncResult{}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if len(res.Batches) != 1 || len(res.Batches[0].Edits) != 1 {
		t.Fatalf("unknown sync: %+v", res)
	}
	if ed := res.Batches[0].Edits[0]; ed.Author != (engine.Author{Kind: engine.AuthorUnknown}) || ed.Event != nil && *ed.Event != 0 {
		t.Errorf("unknown sync's edit: %+v", ed)
	}
	mustFail(t, "not in a checkout", "sync", r.Dir)
	if code, _, _ := run(t, "sync", r.Dir); code != ExitNotCheckout {
		t.Errorf("sync outside a checkout exited %d", code)
	}

	out, _ = mustRun(t, "--json", "status", dir)
	var st engine.CheckoutStatus
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatal(err)
	}
	if st.Worktree != wt || st.SyncedSeq != 2 || len(st.Local) != 0 {
		t.Errorf("status: %+v", st)
	}

	// add, from inside the checkout.
	t.Chdir(filepath.Join(dir, "sub"))
	os.WriteFile(filepath.Join(dir, "sub", "trace.log"), []byte("log\n"), 0o644)
	mustFail(t, "pass --force", "add", "trace.log")
	out, _ = mustRun(t, "add", "trace.log", "--force")
	if strings.TrimSpace(out) != "included sub/trace.log" {
		t.Errorf("add: %q", out)
	}
	mustFail(t, "not inside the checkout", "add", r.Path("main.go"))
	out, _ = mustRun(t, "sync")
	if !strings.Contains(out, "1 edit recorded") {
		t.Errorf("sync: %q", out)
	}
}

// syncBuffer is a bytes.Buffer safe to read while a command writes it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestWatchCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	wt, _ := mustRun(t, "worktree", "create", r.Dir)
	wt = strings.TrimSpace(wt)
	dir, _ := mustRun(t, "worktree", "mount", wt)
	dir = strings.TrimSpace(dir)

	// A checkout set up before .pairtree/ held project files ignores all
	// of it.
	excl := filepath.Join(dir, ".git", "info", "exclude")
	if err := os.WriteFile(excl, []byte("/.pairtree/\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errs syncBuffer
	code := make(chan int)
	go func() {
		code <- Execute(ctx, []string{"watch", dir, "--interval", "20ms"}, &out, &errs)
	}()
	wait := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s; stderr:\n%s", what, errs.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	wait("watch to start", func() bool { return strings.Contains(errs.String(), "watching") })
	// watch sets up the excludes before it polls: the old broad line is
	// gone, so .pairtree/prepare is seen.
	wait("the excludes", func() bool {
		data, _ := os.ReadFile(filepath.Join(dir, ".git", "info", "exclude"))
		return !strings.Contains(string(data), "/.pairtree/\n")
	})
	os.Mkdir(filepath.Join(dir, ".pairtree"), 0o755)
	os.WriteFile(filepath.Join(dir, ".pairtree", "prepare"), []byte("#!/bin/sh\n"), 0o755)
	wait("the prepare edit", func() bool { return len(edits(t, wt)) == 1 })
	os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main // watched\n"), 0o644)
	wait("the edit", func() bool { return len(edits(t, wt)) == 2 })
	os.WriteFile(filepath.Join(dir, "new.txt"), []byte("new\n"), 0o644)
	wait("the third edit", func() bool { return len(edits(t, wt)) == 3 })
	// Idle: no empty batches pile up.
	time.Sleep(200 * time.Millisecond)
	s, _ := store.OpenDefault()
	log, _ := s.WorktreeLog(wt, engine.EditsLog)
	batches, _ := log.ReadAll()
	if len(batches) != 3 {
		t.Errorf("%d batches", len(batches))
	}
	// Committing what was recorded changes no file: watch sees HEAD move
	// and records the commit.
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("add", "-A")
	git("commit", "-qm", "watched")
	commit := git("rev-parse", "HEAD")
	wait("the commit record", func() bool { return slices.Equal(commits(t, wt), []string{commit}) })
	// Then idle again: no more batches.
	time.Sleep(200 * time.Millisecond)
	if batches, _ = log.ReadAll(); len(batches) != 4 || len(edits(t, wt)) != 3 {
		t.Errorf("%d batches, edits %q", len(batches), edits(t, wt))
	}
	cancel()
	select {
	case c := <-code:
		if c != 0 {
			t.Errorf("exit %d: %s", c, errs.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("watch didn't stop")
	}
	if !strings.Contains(errs.String(), "stopped watching") || !strings.Contains(out.String(), "1 edit recorded") {
		t.Errorf("stdout %q, stderr %q", out.String(), errs.String())
	}
}

// TestWatchCommitsFailed: when recording a moved HEAD's commits fails,
// watch warns once and doesn't sync again for that HEAD alone; the next
// sync it runs for a change records them.
func TestWatchCommitsFailed(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	wt, _ := mustRun(t, "worktree", "create", r.Dir)
	wt = strings.TrimSpace(wt)
	dir, _ := mustRun(t, "worktree", "mount", wt)
	dir = strings.TrimSpace(dir)
	mustRun(t, "sync", dir) // the checkout's HEAD is looked at
	s, err := store.OpenDefault()
	if err != nil {
		t.Fatal(err)
	}
	e := engine.New(s)
	var failing atomic.Bool
	var failures atomic.Int32
	failing.Store(true)
	e.Fail = func(name string) error {
		if name == "commits" && failing.Load() {
			failures.Add(1)
			return errors.New("injected failure")
		}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errs syncBuffer
	a := &app{stdout: &out, stderr: &errs, eng: e}
	done := make(chan error)
	go func() { done <- a.watch(ctx, dir, engine.SyncOptions{IfChanged: true}, 20*time.Millisecond) }()
	wait := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s; stderr:\n%s", what, errs.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	wait("watch to start", func() bool { return strings.Contains(errs.String(), "watching") })
	time.Sleep(100 * time.Millisecond) // the first sync is done
	if n := failures.Load(); n != 0 {
		t.Fatalf("%d failed recordings before a commit", n)
	}
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("commit", "-q", "--allow-empty", "-m", "empty")
	commit := git("rev-parse", "HEAD")
	wait("the failed recording", func() bool { return strings.Contains(errs.String(), "injected failure") })
	// Twenty intervals: HEAD still differs from what was recorded, but
	// watch doesn't sync again for it.
	time.Sleep(400 * time.Millisecond)
	if n := failures.Load(); n != 1 {
		t.Errorf("%d failed recordings of the same HEAD", n)
	}
	if strings.Count(errs.String(), "injected failure") != 1 {
		t.Errorf("stderr:\n%s", errs.String())
	}
	// A change syncs again, and this time the commit is recorded.
	failing.Store(false)
	os.WriteFile(filepath.Join(dir, "new.txt"), []byte("new\n"), 0o644)
	wait("the commit record", func() bool { return slices.Equal(commits(t, wt), []string{commit}) })
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("watch didn't stop")
	}
}

// TestConflictCLI: a sync that makes a conflict exits 1; status lists
// it; resolve resolves it.
func TestConflictCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	wt, _ := mustRun(t, "worktree", "create", r.Dir)
	wt = strings.TrimSpace(wt)
	a, _ := mustRun(t, "worktree", "mount", wt, filepath.Join(t.TempDir(), "a"))
	b, _ := mustRun(t, "worktree", "mount", wt, filepath.Join(t.TempDir(), "b"))
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if err := os.WriteFile(filepath.Join(a, "main.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "sync", a)
	if err := os.WriteFile(filepath.Join(b, "main.go"), []byte("package b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs := run(t, "sync", b)
	if code != 1 || !strings.Contains(out, "1 edit recorded") || !strings.Contains(errs, "C main.go (text conflict)") ||
		!strings.Contains(errs, "1 conflict: main.go") {
		t.Fatalf("sync: exit %d\n%s\n%s", code, out, errs)
	}
	t.Chdir(b)
	out, _ = mustRun(t, "status")
	if !strings.Contains(out, "unresolved conflicts") || !strings.Contains(out, "main.go (text)") {
		t.Errorf("status:\n%s", out)
	}
	mustFail(t, "has no unresolved conflict", "resolve", "run.sh")
	out, errs = mustRun(t, "resolve", "--theirs", "main.go")
	if !strings.Contains(errs, "resolved main.go") || !strings.Contains(out, "1 edit recorded") {
		t.Errorf("resolve:\n%s\n%s", out, errs)
	}
	if data, _ := os.ReadFile(filepath.Join(b, "main.go")); string(data) != "package a\n" {
		t.Errorf("main.go: %q", data)
	}
	out, _ = mustRun(t, "status")
	if strings.Contains(out, "conflict") {
		t.Errorf("status:\n%s", out)
	}
}

// TestCheckoutRelativeMissing: a path to resolve may not exist, nor its
// folders (a deleted side of a conflict).
func TestCheckoutRelativeMissing(t *testing.T) {
	top, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(top)
	for arg, want := range map[string]string{
		"a/b/c":                      "a/b/c",
		filepath.Join(top, "gone/x"): "gone/x",
		"missing":                    "missing",
	} {
		if got, err := checkoutRelative(top, arg); err != nil || got != want {
			t.Errorf("%s: %q, %v", arg, got, err)
		}
	}
	if _, err := checkoutRelative(top, "../elsewhere/x"); err == nil {
		t.Error("outside the checkout accepted")
	}
}
