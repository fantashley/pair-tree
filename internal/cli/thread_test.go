package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/store"
)

// runIn runs pair-tree in-process with stdin.
func runIn(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	root := NewRootCommand(&out, &errb)
	root.SetIn(strings.NewReader(stdin))
	root.SetArgs(args)
	code := 0
	if err := root.ExecuteContext(context.Background()); err != nil {
		errb.WriteString("pair-tree: " + err.Error() + "\n")
		code = 1
	}
	return code, out.String(), errb.String()
}

func testEngine(t *testing.T) *engine.Engine {
	t.Helper()
	s, err := store.OpenDefault()
	if err != nil {
		t.Fatal(err)
	}
	return engine.New(s)
}

func showJSON(t *testing.T, args ...string) (thread engine.Thread, events []engine.Event) {
	t.Helper()
	out, _ := mustRun(t, append([]string{"thread", "show", "--format", "json"}, args...)...)
	var res struct {
		Thread engine.Thread  `json:"thread"`
		Events []engine.Event `json:"events"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return res.Thread, res.Events
}

func TestThreadCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	dir := filepath.Join(t.TempDir(), "co")
	mustRun(t, "worktree", "mount", wt, dir)
	dir, _ = filepath.EvalSymlinks(dir)
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main // edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, errs := mustRun(t, "thread", "create", "--title", "Speed", "--prompt", "make it fast", "--author", "Pat", "--worktree", wt)
	th := strings.TrimSpace(out)
	if !store.HasPrefix(th, store.PrefixThread) || !strings.Contains(errs, "attached "+wt) || !strings.Contains(errs, "M main.go") {
		t.Fatalf("create: %q %q", out, errs)
	}
	thread, evs := showJSON(t, th)
	if thread.Title != "Speed" || len(evs) != 2 || evs[1].Text != "make it fast" || evs[1].Heads[wt] != 1 {
		t.Fatalf("show: %+v %+v", thread, evs)
	}
	mustFail(t, "detach it first", "thread", "create", "--worktree", wt)

	// Inside the checkout, the thread defaults to its owner.
	t.Chdir(dir)
	if err := os.WriteFile("run.sh", []byte("#!/bin/sh\necho\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, out, errs := runIn(t, "from stdin\n\n", "thread", "append", "--role", "user", "--author", "Sam")
	if code != 0 || out != "appended #3 to "+th+"\n" || !strings.Contains(errs, "M run.sh") {
		t.Fatalf("append from stdin: %d %q %q", code, out, errs)
	}
	mustRun(t, "thread", "append", "--role", "agent", "--author", "claude-code", "the agent says")
	code, out, _ = runIn(t, "piped", "thread", "append", th, "--role", "agent")
	if code != 0 || !strings.Contains(out, "#5") {
		t.Fatalf("append T from stdin: %d %q", code, out)
	}
	_, evs = showJSON(t)
	if len(evs) != 5 || evs[2].Text != "from stdin" || evs[2].Author != "Sam" || evs[2].Heads[wt] != 2 ||
		evs[3].Text != "the agent says" || evs[3].Role != engine.RoleAgent || evs[4].Text != "piped" {
		t.Fatalf("events: %+v", evs)
	}
	mustFail(t, "--role is required", "thread", "append", "x")
	mustFail(t, "--role \"boss\"", "thread", "append", "--role", "boss", "x")
	if code, _, errs := runIn(t, "  \n", "thread", "append", "--role", "agent"); code == 0 || !strings.Contains(errs, "empty message") {
		t.Errorf("empty message: %d %q", code, errs)
	}

	// $PAIRTREE_THREAD overrides the checkout's owner.
	other := strings.TrimSpace(func() string { o, _ := mustRun(t, "thread", "create", "--title", "Other"); return o }())
	t.Setenv("PAIRTREE_THREAD", other)
	mustRun(t, "thread", "append", "--role", "agent", "to other")
	if _, evs := showJSON(t); len(evs) != 1 || evs[0].Text != "to other" {
		t.Errorf("other: %+v", evs)
	}
	t.Setenv("PAIRTREE_THREAD", "")

	// Formats.
	out, _ = mustRun(t, "thread", "show", th)
	for _, want := range []string{"thread " + th + ": Speed", "#1 attached " + wt + " at seq 0", "#2 user (Pat)", "heads " + wt + "@1", "    make it fast", "#4 agent (claude-code)"} {
		if !strings.Contains(out, want) {
			t.Errorf("transcript lacks %q:\n%s", want, out)
		}
	}
	out, _ = mustRun(t, "thread", "show", th, "--format", "messages", "--messages", "2-3")
	if out != "#2 user (Pat)\nmake it fast\n\n#3 user (Sam)\nfrom stdin\n" {
		t.Errorf("messages:\n%q", out)
	}
	out, _ = mustRun(t, "thread", "show", th, "--format", "prose", "--messages", "4-")
	if out != "Agent (claude-code): the agent says\n\nAgent: piped\n" {
		t.Errorf("prose:\n%q", out)
	}
	mustFail(t, "--messages", "thread", "show", th, "--messages", "5-2")
	mustFail(t, "--format", "thread", "show", th, "--format", "xml")
	out, _ = mustRun(t, "thread", "show", th, "--json", "--messages", "1")
	if !strings.Contains(out, `"kind": "attach"`) || strings.Contains(out, `"kind": "message"`) {
		t.Errorf("--json --messages 1:\n%s", out)
	}

	// A revert event hides what came after its target, unless --all.
	e := testEngine(t)
	held, err := e.Store().Lock(context.Background(), store.ThreadLock(th))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.AppendEventHeld(held, th, &engine.Event{Kind: engine.EventRevert, Op: "op_x", Target: 2, Heads: engine.Heads{wt: 1}}); err != nil {
		t.Fatal(err)
	}
	held.Release()
	out, _ = mustRun(t, "thread", "show", th, "--format", "messages")
	if strings.Contains(out, "from stdin") || !strings.Contains(out, "make it fast") {
		t.Errorf("after a revert:\n%s", out)
	}
	out, _ = mustRun(t, "thread", "show", th, "--all")
	if !strings.Contains(out, "from stdin") || !strings.Contains(out, "(hidden by a revert)") || !strings.Contains(out, "#6 reverted to #2") {
		t.Errorf("--all:\n%s", out)
	}

	// While a revert is unfinished, append, attach, detach and delete refuse.
	tdir, _ := e.Store().ThreadDir(th)
	rp := filepath.Join(tdir, engine.RevertFile)
	if err := os.WriteFile(rp, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustFail(t, "unfinished revert", "thread", "append", "--role", "agent", "x")
	mustFail(t, "unfinished revert", "worktree", "detach", wt)
	mustFail(t, "unfinished revert", "thread", "delete", "--force")
	mustFail(t, "unfinished revert", "thread", "rename", "Renamed")
	out, _ = mustRun(t, "status")
	if !strings.Contains(out, "unfinished revert") {
		t.Errorf("status:\n%s", out)
	}
	if err := os.Remove(rp); err != nil {
		t.Fatal(err)
	}

	// list, search, archive.
	out, _ = mustRun(t, "thread", "list")
	if lines := strings.Split(strings.TrimSpace(out), "\n"); len(lines) != 3 || !strings.HasPrefix(lines[0], "THREAD") ||
		!strings.HasPrefix(lines[0], "THREAD  ") || !strings.Contains(lines[0], "FOLDER") ||
		!strings.Contains(lines[1], th) || !strings.Contains(lines[1], homePath(dir)) || strings.Contains(lines[1], wt) {
		t.Errorf("list:\n%s", out)
	}
	out, _ = mustRun(t, "--json", "thread", "list")
	var listed []engine.ThreadSummary
	if err := json.Unmarshal([]byte(out), &listed); err != nil || len(listed) != 2 || listed[0].ID != th ||
		!slices.Equal(listed[0].Worktrees, []string{wt}) || !slices.Equal(listed[0].Folders, []string{dir}) || listed[1].Folders != nil {
		t.Errorf("list --json: %v\n%s", err, out)
	}
	out, _ = mustRun(t, "thread", "search", "title:speed", "wrote:run.sh")
	if !strings.Contains(out, th) || strings.Contains(out, other) {
		t.Errorf("search:\n%s", out)
	}
	out, _ = mustRun(t, "thread", "search", "--json", "body:other")
	var found []engine.ThreadSummary
	if err := json.Unmarshal([]byte(out), &found); err != nil || len(found) != 1 || found[0].ID != other {
		t.Errorf("search --json: %s %v", out, err)
	}
	mustFail(t, "is:open", "thread", "search", "is:open")
	out, _ = mustRun(t, "thread", "rename", other, "Other work")
	if out != "renamed "+other+" to \"Other work\"\n" {
		t.Errorf("rename: %q", out)
	}
	out, _ = mustRun(t, "thread", "rename", "--json", other, "Other work")
	var renamed engine.ThreadRenamed
	if err := json.Unmarshal([]byte(out), &renamed); err != nil || renamed.Changed || renamed.Thread.Title != "Other work" {
		t.Errorf("rename --json again: %s %v", out, err)
	}
	if out, _ = mustRun(t, "thread", "list"); !strings.Contains(out, "Other work") {
		t.Errorf("list after rename:\n%s", out)
	}
	if out, _ = mustRun(t, "thread", "show", other); !strings.Contains(out, `Renamed the thread`) {
		t.Errorf("show after rename:\n%s", out)
	}
	out, _ = mustRun(t, "thread", "archive", other)
	if out != "archived "+other+"\n" {
		t.Errorf("archive: %q", out)
	}
	out, _ = mustRun(t, "thread", "archive", other)
	if !strings.Contains(out, "already archived") {
		t.Errorf("archive again: %q", out)
	}
	if out, _ = mustRun(t, "thread", "list"); strings.Contains(out, other) {
		t.Errorf("list shows archived:\n%s", out)
	}
	if out, _ = mustRun(t, "thread", "list", "--archived", "--json"); !strings.Contains(out, other) || strings.Contains(out, th) {
		t.Errorf("list --archived:\n%s", out)
	}
	mustRun(t, "thread", "unarchive", other)

	// Delete: first what would go, then for real.
	out, _ = mustRun(t, "thread", "delete")
	for _, want := range []string{"would delete thread " + th, "would delete worktree " + wt, "would leave " + dir, "--force"} {
		if !strings.Contains(out, want) {
			t.Errorf("delete without --force lacks %q:\n%s", want, out)
		}
	}
	if _, err := e.Thread(th); err != nil {
		t.Fatal(err)
	}
	out, _ = mustRun(t, "thread", "delete", th, "--force")
	if !strings.Contains(out, "deleted thread "+th) || !strings.Contains(out, "left "+dir) {
		t.Errorf("delete --force:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "run.sh")); err != nil {
		t.Errorf("the checkout's folder: %v", err)
	}
	mustFail(t, "not found", "thread", "show", th)
	mustFail(t, "PAIRTREE_THREAD", "thread", "show")
}

func TestThreadRevertCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	dir := filepath.Join(t.TempDir(), "co")
	mustRun(t, "worktree", "mount", wt, dir)
	dir, _ = filepath.EvalSymlinks(dir)
	out, _ = mustRun(t, "thread", "create", "--prompt", "first", "--author", "Pat", "--worktree", wt) // #1, #2
	th := strings.TrimSpace(out)
	mustRun(t, "thread", "append", th, "--role", "agent", "--author", "claude-code", "kept reply") // #3
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main // later\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "thread", "append", th, "--role", "user", "--author", "Pat", "hidden prompt")         // #4
	mustRun(t, "thread", "append", th, "--role", "agent", "--author", "claude-code", "hidden reply") // #5

	mustFail(t, "has no unfinished revert", "thread", "revert", th)
	mustFail(t, "no event #9", "thread", "revert", th, "--to", "9")
	out, _ = mustRun(t, "thread", "revert", th, "--to", "3", "--author", "Pat")
	if !strings.Contains(out, "reverted "+th+" to #3 (event #6)") || !strings.Contains(out, "restored "+wt) {
		t.Fatalf("revert: %q", out)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "main.go")); string(data) != "package main\n" {
		t.Fatalf("main.go: %q", data)
	}
	// Hidden by default, shown (marked) with --all.
	out, _ = mustRun(t, "thread", "show", th)
	if strings.Contains(out, "hidden prompt") || !strings.Contains(out, "kept reply") || !strings.Contains(out, "#6 reverted to #3") {
		t.Fatalf("show:\n%s", out)
	}
	out, _ = mustRun(t, "thread", "show", th, "--all")
	if !strings.Contains(out, "hidden prompt") || !strings.Contains(out, "(hidden by a revert)") {
		t.Fatalf("show --all:\n%s", out)
	}
	_, evs := showJSON(t, th)
	if len(evs) != 4 || evs[3].Kind != engine.EventRevert || evs[3].Target != 3 {
		t.Fatalf("visible events %+v", evs)
	}
	thread, _ := showJSON(t, th)
	if thread.Epoch != 1 {
		t.Fatalf("epoch %d", thread.Epoch)
	}
	out, _ = mustRun(t, "--json", "thread", "revert", th, "--to", "1")
	var res engine.RevertResult
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Target != 1 || res.Event == nil || res.Event.Target != 1 {
		t.Fatalf("revert --json: %v %s", err, out)
	}
}
