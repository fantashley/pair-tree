package cli

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
)

// hookIn runs `pair-tree hook claude-code` with the given input.
func hookIn(t *testing.T, fields map[string]any) (string, string) {
	t.Helper()
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	code, out, errs := runIn(t, string(data), "hook", "claude-code")
	if code != 0 {
		t.Fatalf("hook %v: exit %d: %s", fields, code, errs)
	}
	return out, errs
}

// TestHookWatchAndSessions drives the hooks through the CLI in an
// adopted checkout, as when dog-fooding, with a watch running: neither
// watch nor sync captures while a tool runs, and the hooks attribute the
// tool's changes to the agent.
func TestHookWatchAndSessions(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	r.Git("config", "user.name", "Dog Fooder")
	t.Chdir(r.Dir)
	wt, _ := mustRun(t, "worktree", "create", "--from-working-copy")
	wt = strings.TrimSpace(wt)
	mustRun(t, "worktree", "mount", wt, ".", "--existing-checkout")
	// This test process plays the agent's.
	t.Setenv("PAIRTREE_AGENT_PID", strconv.Itoa(os.Getpid()))

	if out, errs := hookIn(t, map[string]any{"hook_event_name": "SessionStart", "session_id": "sess-1", "cwd": r.Dir, "source": "startup"}); out != "" || errs != "" {
		t.Fatalf("SessionStart: %q %q", out, errs)
	}
	status, _ := mustRun(t, "status")
	if !strings.Contains(status, "owned by thread_") || !strings.Contains(status, "session sess-1 (claude-code): lease live, pid "+strconv.Itoa(os.Getpid())) {
		t.Fatalf("status:\n%s", status)
	}
	hookIn(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "sess-1", "cwd": r.Dir, "prompt": "add a file"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wout, werrs syncBuffer
	code := make(chan int)
	go func() {
		code <- Execute(ctx, []string{"watch", r.Dir, "--interval", "20ms"}, &wout, &werrs)
	}()
	wait := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s; stderr:\n%s", what, werrs.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	wait("watch to start", func() bool { return strings.Contains(werrs.String(), "watching") })

	hookIn(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "sess-1", "cwd": r.Dir,
		"tool_use_id": "toolu_1", "tool_name": "Write", "tool_input": map[string]any{}})
	r.Write("tool.txt", "written by the tool\n", 0o644)
	wait("watch to wait", func() bool { return strings.Contains(werrs.String(), "waiting for the agent's tools to finish") })
	time.Sleep(200 * time.Millisecond)
	if got := edits(t, wt); len(got) != 0 {
		t.Fatalf("watch recorded %q during a tool", got)
	}
	mustFail(t, "an agent's tool is running", "sync")
	status, _ = mustRun(t, "status")
	if !strings.Contains(status, "Write toolu_1, claude-code since") || !strings.Contains(status, "open: sync and watch wait for it") ||
		!strings.Contains(status, "turn open since") || !strings.Contains(status, "A tool.txt") {
		t.Fatalf("status:\n%s", status)
	}

	hookIn(t, map[string]any{"hook_event_name": "PostToolUse", "session_id": "sess-1", "cwd": r.Dir,
		"tool_use_id": "toolu_1", "tool_name": "Write", "tool_response": map[string]any{}})
	if got := edits(t, wt); strings.Join(got, ",") != "write tool.txt" {
		t.Fatalf("edits %q", got)
	}
	// The person's edit after the tool: watch records it, as the person.
	r.Write("person.txt", "the person's\n", 0o644)
	wait("watch to record the person's edit", func() bool { return len(edits(t, wt)) == 2 })
	cancel()
	select {
	case c := <-code:
		if c != 0 {
			t.Errorf("watch exit %d: %s", c, werrs.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("watch didn't stop")
	}
	s := testEngine(t)
	w, err := s.Worktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	log, _ := s.Store().WorktreeLog(wt, engine.EditsLog)
	batches, _ := log.ReadAll()
	var authors []string
	for _, b := range batches {
		for _, raw := range b.Records {
			var ed engine.Edit
			json.Unmarshal(raw, &ed)
			authors = append(authors, ed.Path+":"+ed.Author.Kind+":"+ed.Author.Name+":"+ed.Thread)
		}
	}
	if strings.Join(authors, ",") != "tool.txt:agent:claude-code:"+w.Owner+",person.txt:human:Dog Fooder:"+w.Owner {
		t.Fatalf("edits %q", authors)
	}

	hookIn(t, map[string]any{"hook_event_name": "Stop", "session_id": "sess-1", "cwd": r.Dir, "last_assistant_message": "Added tool.txt."})
	out, _ := mustRun(t, "thread", "show", "--format", "prose")
	if !strings.Contains(out, "User (Dog Fooder): add a file") || !strings.Contains(out, "Agent (claude-code): Added tool.txt.") {
		t.Fatalf("thread show:\n%s", out)
	}

	// Sessions: list, then release by hand.
	out, _ = mustRun(t, "session", "list")
	if !strings.Contains(out, "sess-1") || !strings.Contains(out, w.Owner) || !strings.Contains(out, "live") {
		t.Fatalf("session list:\n%s", out)
	}
	out, _ = mustRun(t, "session", "release", "sess-1")
	if !strings.Contains(out, "released session sess-1") {
		t.Fatalf("session release: %q", out)
	}
	out, _ = mustRun(t, "session", "release", "sess-1")
	if !strings.Contains(out, "holds no lease") {
		t.Fatalf("session release again: %q", out)
	}
	out, _ = mustRun(t, "--json", "session", "list")
	var ss []engine.SessionStatus
	if err := json.Unmarshal([]byte(out), &ss); err != nil || len(ss) != 1 || ss[0].State != engine.LeaseReleased {
		t.Fatalf("session list --json: %s %v", out, err)
	}
	mustFail(t, "not found", "session", "release", "nope")

	// A hook never fails, even with input it can't read.
	if code, out, _ := runIn(t, "{", "hook", "claude-code"); code != 0 || out != "" {
		t.Fatalf("bad input: exit %d, %q", code, out)
	}
}

// TestHookEvent drives `pair-tree hook event` in a project that adopts
// itself, and checks that blame, thread show and thread search show the
// models the events named.
func TestHookEvent(t *testing.T) {
	gittest.Setup(t)
	t.Setenv("PAIRTREE_AGENT_PID", "")
	out, _ := mustRun(t, "hook", "event", "--schema")
	var schema map[string]any
	if err := json.Unmarshal([]byte(out), &schema); err != nil || schema["$defs"] == nil {
		t.Fatalf("schema %q: %v", out, err)
	}
	r := gittest.Init(t)
	r.Git("config", "user.name", "Pat")
	r.Write(".pairtree/settings.json", `{"adopt": true}`+"\n", 0o644)
	r.Write("a.txt", "a\n", 0o644)
	r.Commit("one")
	send := func(fields map[string]any) string {
		t.Helper()
		fields["v"], fields["agent"], fields["session"], fields["cwd"] = 1, "pi", "s1", r.Dir
		data, _ := json.Marshal(fields)
		code, out, errs := runIn(t, string(data), "hook", "event")
		if code != 0 || errs != "" {
			t.Fatalf("%v: exit %d: %s", fields["event"], code, errs)
		}
		return strings.TrimSpace(out)
	}
	for _, ev := range []map[string]any{
		{"event": "session.start", "source": "startup", "model": "m1"},
		{"event": "prompt", "turn": "p1", "text": "write b"},
		{"event": "tool.start", "turn": "p1", "call": "c1", "tool": "write"},
	} {
		if out := send(ev); out != "{}" {
			t.Fatalf("%v: %s", ev["event"], out)
		}
	}
	r.Write("b.txt", "b\n", 0o644)
	send(map[string]any{"event": "tool.end", "turn": "p1", "call": "c1", "tool": "write", "outcome": "completed"})
	send(map[string]any{"event": "turn.end", "turn": "p1", "reply": "wrote b"})
	t.Chdir(r.Dir)
	if out, _ := mustRun(t, "blame", "b.txt"); !strings.Contains(out, "pi (m1)") {
		t.Errorf("blame: %s", out)
	}
	if out, _ := mustRun(t, "thread", "show", "--format", "messages"); !strings.Contains(out, "agent (pi, m1)") {
		t.Errorf("thread show: %s", out)
	}
	if out, _ := mustRun(t, "thread", "search", "model:M1"); !strings.Contains(out, "write b") {
		t.Errorf("search: %s", out)
	}
	if out, _ := mustRun(t, "thread", "search", "model:m2"); strings.Contains(out, "write b") {
		t.Errorf("search model:m2: %s", out)
	}
}
