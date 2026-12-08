package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/store"
)

// run runs pair-tree in-process and returns its exit code, stdout and
// stderr.
func run(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := Execute(context.Background(), args, &out, &errb)
	return code, out.String(), errb.String()
}

func mustRun(t *testing.T, args ...string) (string, string) {
	t.Helper()
	code, out, errs := run(t, args...)
	if code != 0 {
		t.Fatalf("pair-tree %s: exit %d\nstdout: %s\nstderr: %s", strings.Join(args, " "), code, out, errs)
	}
	return out, errs
}

func mustFail(t *testing.T, want string, args ...string) {
	t.Helper()
	code, out, errs := run(t, args...)
	if code == 0 {
		t.Fatalf("pair-tree %s succeeded: %s", strings.Join(args, " "), out)
	}
	if out != "" {
		t.Errorf("pair-tree %s: failure wrote to stdout: %q", strings.Join(args, " "), out)
	}
	if !strings.Contains(errs, want) {
		t.Errorf("pair-tree %s: stderr %q doesn't mention %q", strings.Join(args, " "), errs, want)
	}
}

func repo(t *testing.T) *gittest.Repo {
	t.Helper()
	r := gittest.Init(t)
	r.Write("main.go", "package main\n", 0o644)
	r.Write("run.sh", "#!/bin/sh\n", 0o755)
	r.Write(".gitignore", "*.log\n", 0o644)
	r.Symlink("../elsewhere", "out-link")
	r.Symlink("nowhere", "dangling")
	r.Write("sub/inner.txt", "x\n", 0o644)
	r.Commit("one")
	return r
}

func TestWorktreeCreateCLI(t *testing.T) {
	home := gittest.Setup(t)
	r := repo(t)
	r.Write("notes.txt", "untracked\n", 0o644)
	r.Write("debug.log", "ignored\n", 0o644)

	out, errs := mustRun(t, "worktree", "create", r.Dir)
	id := strings.TrimSpace(out)
	if !store.HasPrefix(id, store.PrefixWorktree) {
		t.Fatalf("stdout %q is not a worktree ID", out)
	}
	if !strings.Contains(errs, "recorded 4 files and 2 symlinks") || !strings.Contains(errs, "new project") {
		t.Errorf("stderr: %q", errs)
	}
	// It used $PAIRTREE_HOME.
	if _, err := os.Stat(filepath.Join(home, "worktrees", id, "worktree.json")); err != nil {
		t.Fatal(err)
	}

	// --json, from the working copy, run from inside the repository.
	t.Chdir(r.Dir)
	out, _ = mustRun(t, "worktree", "create", "--from-working-copy", "--json")
	var res engine.Created
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if res.ProjectCreated || res.Worktree.Source != engine.SourceWorkingCopy || res.Files != 5 || res.Symlinks != 2 {
		t.Errorf("json: %+v", res)
	}
	s, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	st, err := engine.New(s).Head(res.Worktree.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.Manifest["notes.txt"]; !ok {
		t.Error("untracked file not recorded")
	}
	if _, ok := st.Manifest["debug.log"]; ok {
		t.Error("ignored file recorded")
	}
	if st.Manifest["run.sh"].Mode != engine.ModeExecutable || st.Manifest["dangling"].Type != engine.TypeSymlink {
		t.Errorf("manifest: %v", st.Manifest)
	}

	// REPO and REV.
	first := r.Git("rev-parse", "HEAD")
	r.Write("main.go", "package main // two\n", 0o644)
	r.Commit("two")
	out, _ = mustRun(t, "worktree", "create", ".", "HEAD~1", "--json")
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	if res.Worktree.BaseCommit != first || res.Worktree.Rev != "HEAD~1" {
		t.Errorf("rev: %+v", res.Worktree)
	}

	mustFail(t, "can't be combined", "worktree", "create", ".", "HEAD", "--from-working-copy")
	mustFail(t, "not the top level", "worktree", "create", "sub")
	mustFail(t, "not in a Git repository", "worktree", "create", t.TempDir())
	mustFail(t, "does not name a commit", "worktree", "create", ".", "no-such-rev")
	mustFail(t, "accepts at most 2 arg", "worktree", "create", ".", "HEAD", "extra")
}

func TestWorktreeCreateEmptyRepoCLI(t *testing.T) {
	gittest.Setup(t)
	r := gittest.Init(t)
	mustFail(t, "no commits yet", "worktree", "create", r.Dir)
	r.Write("a.txt", "a\n", 0o644)
	out, _ := mustRun(t, "worktree", "create", r.Dir, "--from-working-copy", "--json")
	var res engine.Created
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	if res.Worktree.BaseCommit != "" || res.Files != 1 {
		t.Errorf("%+v", res)
	}
	if strings.Contains(out, "base_commit") {
		t.Errorf("base_commit written for an empty repository: %s", out)
	}
}

func TestWorktreeListAttachDetachCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	out, _ := mustRun(t, "worktree", "list")
	if out != "" {
		t.Errorf("empty list: %q", out)
	}
	out, _ = mustRun(t, "worktree", "list", "--json")
	if strings.TrimSpace(out) != "[]" {
		t.Errorf("empty list --json: %q", out)
	}

	out, _ = mustRun(t, "worktree", "create", r.Dir)
	w1 := strings.TrimSpace(out)
	out, _ = mustRun(t, "worktree", "create", r.Dir)
	w2 := strings.TrimSpace(out)
	mustFail(t, "not found", "worktree", "attach", w1, "--thread", store.NewID(store.PrefixThread))
	out, _ = mustRun(t, "thread", "create")
	t1 := strings.TrimSpace(out)
	out, _ = mustRun(t, "thread", "create")
	t2 := strings.TrimSpace(out)

	out, _ = mustRun(t, "worktree", "attach", w1, "--thread", t1)
	if out != "attached "+w1+" to "+t1+"\n" {
		t.Errorf("attach: %q", out)
	}
	out, _ = mustRun(t, "worktree", "attach", w1, "--thread", t1)
	if !strings.Contains(out, "already attached") {
		t.Errorf("attach again: %q", out)
	}
	mustFail(t, "detach it first", "worktree", "attach", w1, "--thread", t2)
	mustFail(t, t1+", not "+t2, "worktree", "detach", w1, "--thread", t2)
	mustFail(t, "not a thread ID", "worktree", "attach", w2, "--thread", "bob")
	mustFail(t, "--thread is required", "worktree", "attach", w2)
	mustFail(t, "not a worktree ID", "worktree", "attach", "nope", "--thread", t1)
	mustFail(t, "not found", "worktree", "attach", store.NewID(store.PrefixWorktree), "--thread", t1)

	// $PAIRTREE_THREAD stands in for --thread.
	t.Setenv("PAIRTREE_THREAD", t2)
	out, _ = mustRun(t, "worktree", "attach", w2, "--json")
	var res struct {
		Worktree engine.Worktree `json:"worktree"`
		Changed  bool            `json:"changed"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || !res.Changed || res.Worktree.Owner != t2 {
		t.Errorf("attach --json: %s %v", out, err)
	}

	out, _ = mustRun(t, "worktree", "list")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "WORKTREE") ||
		!strings.Contains(lines[1], w1) || !strings.Contains(lines[1], t1) ||
		!strings.Contains(lines[2], w2) || !strings.Contains(lines[2], t2) {
		t.Errorf("list:\n%s", out)
	}
	out, _ = mustRun(t, "worktree", "list", "--thread", t1, "--json")
	var wts []engine.Worktree
	if err := json.Unmarshal([]byte(out), &wts); err != nil || len(wts) != 1 || wts[0].ID != w1 {
		t.Errorf("list --thread: %s %v", out, err)
	}
	mustFail(t, "not a thread ID", "worktree", "list", "--thread", "x")

	out, _ = mustRun(t, "worktree", "detach", w1, "--thread", t1)
	if out != "detached "+w1+" from "+t1+"\n" {
		t.Errorf("detach: %q", out)
	}
	out, _ = mustRun(t, "worktree", "detach", w1, "--thread", t1)
	if !strings.Contains(out, "already detached") {
		t.Errorf("detach again: %q", out)
	}
	mustRun(t, "worktree", "attach", w1, "--thread", t2)
	out, _ = mustRun(t, "worktree", "list", "--thread", t2)
	if strings.Count(out, "\n") != 3 {
		t.Errorf("list --thread after re-attach:\n%s", out)
	}
}

func TestHelpDoesNotNeedTheStore(t *testing.T) {
	home := gittest.Setup(t)
	for _, args := range [][]string{{"--help"}, {"help"}, {"worktree", "--help"}, {"help", "worktree", "create"}} {
		out, _ := mustRun(t, args...)
		if !strings.Contains(out, "Usage") {
			t.Errorf("%v: %q", args, out)
		}
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Errorf("help created PairDB: %v", err)
	}
}

func TestWorktreeMountCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	id := strings.TrimSpace(out)

	out, errs := mustRun(t, "worktree", "mount", id)
	dir := filepath.Join(r.Dir, ".pairtree", "worktrees", id)
	if out != dir+"\n" {
		t.Errorf("stdout %q, want %s", out, dir)
	}
	if !strings.Contains(errs, "mounted "+id+" at "+dir) || !strings.Contains(errs, "4 files and 2 symlinks") {
		t.Errorf("stderr: %q", errs)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "run.sh")); err != nil || string(data) != "#!/bin/sh\n" {
		t.Errorf("run.sh: %q %v", data, err)
	}

	out, _ = mustRun(t, "worktree", "list")
	if !strings.Contains(out, "CHECKOUTS") || !strings.Contains(out, dir) {
		t.Errorf("list:\n%s", out)
	}

	// Adopt the project folder, with --json.
	out, errs = mustRun(t, "worktree", "mount", id, r.Dir, "--existing-checkout", "--json")
	var res engine.Mounted
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if res.Kind != engine.CheckoutAdopted || res.Path != r.Dir || !strings.Contains(errs, "adopted "+r.Dir) {
		t.Errorf("adopt: %+v %q", res, errs)
	}
	out, _ = mustRun(t, "worktree", "list", "--json")
	var wts []engine.Worktree
	if err := json.Unmarshal([]byte(out), &wts); err != nil || len(wts) != 1 || len(wts[0].Checkouts) != 2 ||
		wts[0].Checkouts[1] != (engine.CheckoutRef{ID: res.ID, Path: r.Dir}) {
		t.Errorf("list --json: %s %v", out, err)
	}

	mustFail(t, "not empty", "worktree", "mount", id, r.Dir)
	mustFail(t, "needs the folder", "worktree", "mount", id, "--existing-checkout")
	mustFail(t, "already checkout", "worktree", "mount", id, r.Dir, "--existing-checkout")
	mustFail(t, "not a worktree ID", "worktree", "mount", "nope")
	mustFail(t, "accepts between 1 and 2 arg", "worktree", "mount")

	// A failing prepare: the checkout is made and printed, and the
	// command fails. Prepare's output goes to stderr.
	r.Write(".pairtree/prepare", "#!/bin/sh\necho from-prepare\nexit 1\n", 0o755)
	code, out, errs := run(t, "worktree", "mount", id)
	if code == 0 || !strings.HasPrefix(out, filepath.Join(r.Dir, ".pairtree", "worktrees", "co_")) ||
		!strings.Contains(errs, "from-prepare") || !strings.Contains(errs, "prepare failed") {
		t.Errorf("failing prepare: %d %q %q", code, out, errs)
	}
}
