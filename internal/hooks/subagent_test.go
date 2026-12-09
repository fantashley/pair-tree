package hooks

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/store"
)

// payloads reads hook inputs recorded from Claude Code (2.1.337) in
// testdata, with their folder written as @CWD@: see TestRecordedPayloads.
func payloads(t *testing.T, name, cwd string) []map[string]any {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []map[string]any
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := strings.ReplaceAll(sc.Text(), "@CWD@", cwd)
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// replay runs the hooks in order. Before a Write tool's PostToolUse it
// writes the file the tool wrote; before runs is called with each input
// first, and may change it.
func (e *env) replay(ins []map[string]any, before func(i int, in map[string]any)) {
	e.t.Helper()
	for i, in := range ins {
		if before != nil {
			before(i, in)
		}
		if in["hook_event_name"] == PostToolUse && in["tool_name"] == "Write" {
			ti := in["tool_input"].(map[string]any)
			if err := os.WriteFile(ti["file_path"].(string), []byte(ti["content"].(string)), 0o644); err != nil {
				e.t.Fatal(err)
			}
		}
		if out, errs := e.hook(in); errs != "" || out != nil && out.HookSpecificOutput != nil {
			e.t.Fatalf("hook %d (%s): %+v %q", i, in["hook_event_name"], out, errs)
		}
	}
}

func lastEvent(t *testing.T, e *env, path string) int64 {
	t.Helper()
	eds := e.edits()[path]
	if len(eds) == 0 {
		t.Fatalf("no edit of %s", path)
	}
	ed := eds[len(eds)-1]
	if ed.Event == nil {
		t.Fatalf("%s: edit names no event", path)
	}
	return *ed.Event
}

// firstPrompt returns the seq of the first user message.
func firstPrompt(t *testing.T, e *env, thread string) int64 {
	t.Helper()
	for _, ev := range e.events(thread) {
		if ev.Kind == engine.EventMessage && ev.Role == engine.RoleUser {
			return ev.Seq
		}
	}
	t.Fatal("no prompt recorded")
	return 0
}

func subagentReports(e *env, thread string) []engine.Event {
	var out []engine.Event
	for _, ev := range e.events(thread) {
		if ev.Subagent != "" {
			out = append(out, ev)
		}
	}
	return out
}

// TestRecordedPayloads replays the hooks of a session whose turn
// launched a background subagent and ended at once: the subagent's
// Write ran after the turn's Stop, and its edit is still credited to the
// turn, its report recorded as an agent message linked to it. Without
// prompt_id (an older Claude Code), the Agent tool's PostToolUse links
// the subagent instead.
func TestRecordedPayloads(t *testing.T) {
	for _, withPromptID := range []bool{true, false} {
		name := "prompt_id"
		if !withPromptID {
			name = "no prompt_id"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.repo.Git("config", "user.name", "Test Author")
			ins := payloads(t, "subagent-background.jsonl", e.repo.Dir)
			const sub = "ad67b5b2c8a0bcc5b"
			var thread string
			var linked bool
			e.replay(ins, func(i int, in map[string]any) {
				if !withPromptID {
					delete(in, "prompt_id")
				}
				switch {
				case in["hook_event_name"] == Stop && thread == "":
					thread = e.owner()
					sa, ok := e.turn(thread).Subagents[sub]
					linked = ok && sa.Background
				case in["hook_event_name"] == PreToolUse && in["agent_id"] == sub:
					// The person edits after the turn ended.
					e.repo.Write("p.txt", "p\n", 0o644)
				}
			})
			if !linked {
				t.Errorf("the subagent wasn't recorded as running in the background when the turn ended: %+v", e.turn(thread))
			}
			first := firstPrompt(t, e, thread)
			if ev := lastEvent(t, e, "sub.txt"); ev != first {
				t.Errorf("sub.txt credited to %d, want the launching turn %d", ev, first)
			}
			if a := e.author("sub.txt"); a != agentAuthor {
				t.Errorf("sub.txt by %+v", a)
			}
			if ev := lastEvent(t, e, "p.txt"); ev != 0 {
				t.Errorf("p.txt credited to %d, want none", ev)
			}
			if a := e.author("p.txt"); a != personAuthor {
				t.Errorf("p.txt by %+v", a)
			}
			reps := subagentReports(e, thread)
			if len(reps) != 1 || reps[0].Subagent != sub || reps[0].Turn != first || reps[0].Text != "DONE-SUB" ||
				reps[0].Role != engine.RoleAgent || reps[0].Author != Agent {
				t.Errorf("reports %+v", reps)
			}
			if tu := e.turn(thread); len(tu.Subagents) != 0 || tu.Open != nil || len(tu.Windows) != 0 {
				t.Errorf("turn left %+v", tu)
			}
		})
	}
}

// TestRecordedNestedPayloads: a background subagent launches a
// foreground one after the turn ended; the nested one's edit is credited
// to the turn too, and only the background one's report is recorded.
func TestRecordedNestedPayloads(t *testing.T) {
	e := newEnv(t)
	ins := payloads(t, "subagent-nested.jsonl", e.repo.Dir)
	e.replay(ins, nil)
	thread := e.owner()
	first := firstPrompt(t, e, thread)
	if ev := lastEvent(t, e, "nested.txt"); ev != first {
		t.Errorf("nested.txt credited to %d, want %d", ev, first)
	}
	reps := subagentReports(e, thread)
	if len(reps) != 1 || reps[0].Subagent != "acae68d2d7155f04a" || reps[0].Turn != first {
		t.Errorf("reports %+v", reps)
	}
	if tu := e.turn(thread); len(tu.Subagents) != 0 {
		t.Errorf("subagents left %+v", tu.Subagents)
	}
}

// subagentHooks are the hooks of a background subagent's launch and of
// one of its tools, built like the recorded ones.
func (e *env) launch(session, prompt, sub string) {
	e.t.Helper()
	for _, in := range []map[string]any{
		{"hook_event_name": UserPromptSubmit, "session_id": session, "prompt_id": prompt, "prompt": "go"},
		{"hook_event_name": PreToolUse, "session_id": session, "prompt_id": prompt, "tool_name": "Agent", "tool_use_id": "toolu_launch" + sub,
			"tool_input": map[string]any{"run_in_background": true}},
		{"hook_event_name": SubagentStart, "session_id": session, "prompt_id": prompt, "agent_id": sub, "agent_type": "general-purpose"},
		{"hook_event_name": PostToolUse, "session_id": session, "prompt_id": prompt, "tool_name": "Agent", "tool_use_id": "toolu_launch" + sub,
			"tool_response": map[string]any{"isAsync": true, "status": "async_launched", "agentId": sub}},
		{"hook_event_name": Stop, "session_id": session, "prompt_id": prompt, "last_assistant_message": "launched"},
	} {
		if _, errs := e.hook(in); errs != "" {
			e.t.Fatalf("%s: %q", in["hook_event_name"], errs)
		}
	}
}

func (e *env) subTool(session, prompt, sub, id, event string) (*Output, string) {
	e.t.Helper()
	in := map[string]any{"hook_event_name": event, "session_id": session, "prompt_id": prompt, "agent_id": sub,
		"agent_type": "general-purpose", "tool_name": "Write", "tool_use_id": id, "tool_input": map[string]any{}}
	if event == PostToolUse {
		in["tool_response"] = map[string]any{}
	}
	return e.hook(in)
}

// A background subagent's tool window stays open across the end of its
// session's turns, and its edits are credited to the turn that launched
// it, even while a later turn is open.
func TestSubagentWindowOutlivesTurn(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p1", "sub1")
	launched := e.turn(thread).Subagents["sub1"].Event
	if out, errs := e.subTool("s1", "p1", "sub1", "toolu_w", PreToolUse); out != nil || errs != "" {
		t.Fatalf("pre: %+v %q", out, errs)
	}
	// A new turn starts and ends while the subagent's tool runs.
	e.prompt("s1", "second")
	e.stop("s1", "ok")
	if _, ok := e.turn(thread).Windows["toolu_w"]; !ok {
		t.Fatalf("the subagent's window was closed: %+v", e.turn(thread))
	}
	e.prompt("s1", "third")
	e.repo.Write("w.txt", "w\n", 0o644)
	if out, errs := e.subTool("s1", "p1", "sub1", "toolu_w", PostToolUse); out != nil || errs != "" {
		t.Fatalf("post: %+v %q", out, errs)
	}
	if ev := lastEvent(t, e, "w.txt"); ev != launched || launched == 0 {
		t.Errorf("w.txt credited to %d, want %d", ev, launched)
	}
	if a := e.author("w.txt"); a != agentAuthor {
		t.Errorf("w.txt by %+v", a)
	}
	for _, ev := range e.events(thread) {
		if ev.Role == engine.RoleSystem {
			t.Errorf("system event %q", ev.Text)
		}
	}
}

// A subagent recorded under an earlier lease of its session (the session
// was resumed in another process) credits nothing and is forgotten; a
// revoked session's subagent records nothing; the session's end forgets
// its subagents.
func TestSubagentLeaseRules(t *testing.T) {
	t.Run("resumed", func(t *testing.T) {
		e := newEnv(t)
		e.start("s1")
		thread := e.owner()
		e.launch("s1", "p1", "sub1")
		e.setAlive(proc1, false)
		p := proc2
		e.agent = &p
		e.subTool("s1", "p1", "sub1", "toolu_w", PreToolUse)
		e.repo.Write("w.txt", "w\n", 0o644)
		e.subTool("s1", "p1", "sub1", "toolu_w", PostToolUse)
		if ev := lastEvent(t, e, "w.txt"); ev != 0 {
			t.Errorf("w.txt credited to %d, want none", ev)
		}
		e.hook(map[string]any{"hook_event_name": SubagentStop, "session_id": "s1", "agent_id": "sub1", "last_assistant_message": "done"})
		if reps := subagentReports(e, thread); len(reps) != 0 {
			t.Errorf("reports %+v", reps)
		}
		e.prompt("s1", "again")
		if tu := e.turn(thread); len(tu.Subagents) != 0 {
			t.Errorf("subagents left %+v", tu.Subagents)
		}
	})
	t.Run("revoked", func(t *testing.T) {
		e := newEnv(t)
		e.start("s1")
		thread := e.owner()
		e.launch("s1", "p1", "sub1")
		e.setEpoch(thread, 5)
		out, _ := e.subTool("s1", "p1", "sub1", "toolu_w", PreToolUse)
		checkDeny(t, out, "revoked")
		e.hook(map[string]any{"hook_event_name": SubagentStop, "session_id": "s1", "agent_id": "sub1", "last_assistant_message": "done"})
		if reps := subagentReports(e, thread); len(reps) != 0 {
			t.Errorf("reports %+v", reps)
		}
	})
	t.Run("session end", func(t *testing.T) {
		e := newEnv(t)
		e.start("s1")
		thread := e.owner()
		e.launch("s1", "p1", "sub1")
		e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
		if tu := e.turn(thread); len(tu.Subagents) != 0 {
			t.Errorf("subagents left %+v", tu.Subagents)
		}
	})
}

func (e *env) subStop(session, sub, report string) {
	e.t.Helper()
	if _, errs := e.hook(map[string]any{"hook_event_name": SubagentStop, "session_id": session, "agent_id": sub,
		"agent_type": "general-purpose", "last_assistant_message": report}); errs != "" {
		e.t.Fatalf("SubagentStop: %q", errs)
	}
}

func reportTexts(e *env, thread string) []string {
	var out []string
	for _, ev := range subagentReports(e, thread) {
		out = append(out, ev.Text)
	}
	return out
}

// Another hook can block a SubagentStop: the subagent keeps working, its
// edits are still credited to its turn, and its next stop records its
// new report; the same report again records nothing.
func TestSubagentBlockedStop(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p1", "sub1")
	launched := e.turn(thread).Subagents["sub1"].Event
	e.subStop("s1", "sub1", "interim")
	e.subTool("s1", "p1", "sub1", "toolu_w", PreToolUse)
	e.repo.Write("w.txt", "w\n", 0o644)
	e.subTool("s1", "p1", "sub1", "toolu_w", PostToolUse)
	if ev := lastEvent(t, e, "w.txt"); ev != launched {
		t.Errorf("w.txt credited to %d, want %d", ev, launched)
	}
	e.subStop("s1", "sub1", "final")
	e.subStop("s1", "sub1", "final")
	if got := reportTexts(e, thread); strings.Join(got, "|") != "interim|final" {
		t.Errorf("reports %q", got)
	}
	// A prompt and a reply keep it: it ran in the background.
	e.prompt("s1", "next")
	e.stop("s1", "ok")
	if sa, ok := e.turn(thread).Subagents["sub1"]; !ok || sa.Running() || !sa.Background {
		t.Errorf("subagent %+v %v", sa, ok)
	}
}

// A subagent can stop before the tool that launched it returns: its
// report is recorded once that tool says it runs in the background, with
// or without its start recorded.
func TestSubagentStopBeforeLaunchResult(t *testing.T) {
	for _, withPromptID := range []bool{true, false} {
		t.Run(fmt.Sprint("prompt_id=", withPromptID), func(t *testing.T) {
			e := newEnv(t)
			e.start("s1")
			thread := e.owner()
			pid := func(m map[string]any) map[string]any {
				if withPromptID {
					m["prompt_id"] = "p1"
				}
				return m
			}
			ins := []map[string]any{
				pid(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": "s1", "prompt": "go"}),
				pid(map[string]any{"hook_event_name": PreToolUse, "session_id": "s1", "tool_name": "Agent", "tool_use_id": "toolu_l"}),
				pid(map[string]any{"hook_event_name": SubagentStart, "session_id": "s1", "agent_id": "sub1"}),
				pid(map[string]any{"hook_event_name": SubagentStop, "session_id": "s1", "agent_id": "sub1", "last_assistant_message": "early"}),
				pid(map[string]any{"hook_event_name": PostToolUse, "session_id": "s1", "tool_name": "Agent", "tool_use_id": "toolu_l",
					"tool_response": map[string]any{"status": "async_launched", "agentId": "sub1"}}),
				pid(map[string]any{"hook_event_name": Stop, "session_id": "s1", "last_assistant_message": "launched"}),
			}
			e.replay(ins, nil)
			first := firstPrompt(t, e, thread)
			reps := subagentReports(e, thread)
			if len(reps) != 1 || reps[0].Text != "early" || reps[0].Turn != first || reps[0].Subagent != "sub1" {
				t.Errorf("reports %+v", reps)
			}
			if sa := e.turn(thread).Subagents["sub1"]; sa.Report != "" || !sa.Background || sa.Event != first {
				t.Errorf("subagent %+v", sa)
			}
		})
	}
}

// A foreground subagent's stop records no report, and it is forgotten at
// its session's next reply.
func TestForegroundSubagentForgotten(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	for _, in := range []map[string]any{
		{"hook_event_name": UserPromptSubmit, "session_id": "s1", "prompt_id": "p1", "prompt": "go"},
		{"hook_event_name": SubagentStart, "session_id": "s1", "prompt_id": "p1", "agent_id": "fg"},
		{"hook_event_name": SubagentStop, "session_id": "s1", "prompt_id": "p1", "agent_id": "fg", "last_assistant_message": "fg done"},
		{"hook_event_name": Stop, "session_id": "s1", "prompt_id": "p1", "last_assistant_message": "ok"},
	} {
		e.hook(in)
	}
	if reps := subagentReports(e, thread); len(reps) != 0 {
		t.Errorf("reports %+v", reps)
	}
	if tu := e.turn(thread); len(tu.Subagents) != 0 {
		t.Errorf("subagents %+v", tu.Subagents)
	}
}

// A prompt while a subagent's tool runs syncs as the agent, crediting the
// subagent's turn, so the prompt's heads include what changed.
func TestPromptWhileSubagentToolRuns(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p1", "sub1")
	launched := e.turn(thread).Subagents["sub1"].Event
	e.subTool("s1", "p1", "sub1", "toolu_w", PreToolUse)
	e.repo.Write("p.txt", "p\n", 0o644)
	if _, errs := e.prompt("s1", "second"); errs != "" {
		t.Fatalf("prompt: %q", errs)
	}
	if a := e.author("p.txt"); a != agentAuthor {
		t.Errorf("p.txt by %+v", a)
	}
	if ev := lastEvent(t, e, "p.txt"); ev != launched {
		t.Errorf("p.txt credited to %d, want %d", ev, launched)
	}
	evs := e.events(thread)
	last := evs[len(evs)-1]
	eds := e.edits()["p.txt"]
	if last.Text != "second" || last.Heads[e.wt] != eds[len(eds)-1].Seq {
		t.Errorf("prompt event %+v, p.txt at %d", last, eds[len(eds)-1].Seq)
	}
	for _, ev := range evs {
		if ev.Role == engine.RoleSystem {
			t.Errorf("system event %q", ev.Text)
		}
	}
}

// A report whose batch was saved but not appended (the hook stopped in
// between) is appended once by the retry.
func TestSubagentReportRetry(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p1", "sub1")
	tu := e.turn(thread)
	sa := tu.Subagents["sub1"]
	sa.ReportSum = fmt.Sprintf("%x", sha256.Sum256([]byte("done")))
	sa.ReportBatch = "b_retrybatch01"
	tu.Subagents["sub1"] = sa
	err := e.eng.Store().WithLocks(context.Background(), func() ([]store.LockKey, error) { return e.eng.ThreadLocks(thread) },
		func(held *store.Locks) error { return e.eng.SaveTurnHeld(held, thread, tu) })
	if err != nil {
		t.Fatal(err)
	}
	e.subStop("s1", "sub1", "done")
	e.subStop("s1", "sub1", "done")
	reps := subagentReports(e, thread)
	if len(reps) != 1 || reps[0].Batch != "b_retrybatch01" {
		t.Errorf("reports %+v", reps)
	}
}

// An interrupted foreground subagent's window is abandoned when the turn
// ends, as any tool's of the turn; a nested one of a running background
// subagent stays open.
func TestForegroundSubagentWindowEndsWithTurn(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p1", "bg")
	for _, in := range []map[string]any{
		// A nested child of bg, from bg's prompt.
		{"hook_event_name": SubagentStart, "session_id": "s1", "prompt_id": "p1", "agent_id": "child"},
		{"hook_event_name": UserPromptSubmit, "session_id": "s1", "prompt_id": "p2", "prompt": "two"},
		// A foreground subagent of turn p2, interrupted mid-tool.
		{"hook_event_name": SubagentStart, "session_id": "s1", "prompt_id": "p2", "agent_id": "fg"},
	} {
		e.hook(in)
	}
	e.subTool("s1", "p1", "child", "toolu_child", PreToolUse)
	e.subTool("s1", "p2", "fg", "toolu_fg", PreToolUse)
	e.prompt("s1", "three")
	tu := e.turn(thread)
	if _, ok := tu.Windows["toolu_fg"]; ok {
		t.Errorf("the foreground subagent's window stayed open")
	}
	if _, ok := tu.Windows["toolu_child"]; !ok {
		t.Errorf("the nested subagent's window was closed")
	}
	if _, ok := tu.Subagents["fg"]; ok {
		t.Errorf("the foreground subagent is still recorded")
	}
	if _, ok := tu.Subagents["child"]; !ok {
		t.Errorf("the nested subagent was forgotten")
	}
}

// A foreground subagent's completed result forgets it; resumed in the
// background later, it records only its new report.
func TestForegroundThenBackgroundResume(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	for _, in := range []map[string]any{
		{"hook_event_name": UserPromptSubmit, "session_id": "s1", "prompt_id": "p1", "prompt": "go"},
		{"hook_event_name": SubagentStart, "session_id": "s1", "prompt_id": "p1", "agent_id": "sub"},
		{"hook_event_name": SubagentStop, "session_id": "s1", "prompt_id": "p1", "agent_id": "sub", "last_assistant_message": "fg report"},
		{"hook_event_name": PostToolUse, "session_id": "s1", "prompt_id": "p1", "tool_name": "Agent", "tool_use_id": "toolu_1",
			"tool_response": map[string]any{"status": "completed", "agentId": "sub"}},
	} {
		e.hook(in)
	}
	if _, ok := e.turn(thread).Subagents["sub"]; ok {
		t.Fatal("the finished foreground subagent is still recorded")
	}
	for _, in := range []map[string]any{
		{"hook_event_name": SubagentStart, "session_id": "s1", "prompt_id": "p1", "agent_id": "sub"},
		{"hook_event_name": PostToolUse, "session_id": "s1", "prompt_id": "p1", "tool_name": "Agent", "tool_use_id": "toolu_2",
			"tool_response": map[string]any{"status": "async_launched", "agentId": "sub"}},
		{"hook_event_name": SubagentStop, "session_id": "s1", "prompt_id": "p1", "agent_id": "sub", "last_assistant_message": "bg report"},
	} {
		e.hook(in)
	}
	if got := reportTexts(e, thread); strings.Join(got, "|") != "bg report" {
		t.Errorf("reports %q", got)
	}
}

// A background subagent's own background subagent can stop before the
// tool that launched it returns, with a prompt of the session in
// between: its report waits for that result, then is recorded.
func TestNestedEarlyStopAcrossPrompt(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p1", "bg")
	launched := e.turn(thread).Subagents["bg"].Event
	for _, in := range []map[string]any{
		{"hook_event_name": PreToolUse, "session_id": "s1", "prompt_id": "p1", "agent_id": "bg", "tool_name": "Agent", "tool_use_id": "toolu_n"},
		{"hook_event_name": SubagentStart, "session_id": "s1", "prompt_id": "p1", "agent_id": "child"},
		{"hook_event_name": SubagentStop, "session_id": "s1", "prompt_id": "p1", "agent_id": "child", "last_assistant_message": "nested report"},
		{"hook_event_name": UserPromptSubmit, "session_id": "s1", "prompt_id": "p2", "prompt": "two"},
		{"hook_event_name": Stop, "session_id": "s1", "prompt_id": "p2", "last_assistant_message": "ok"},
		{"hook_event_name": PostToolUse, "session_id": "s1", "prompt_id": "p1", "agent_id": "bg", "tool_name": "Agent", "tool_use_id": "toolu_n",
			"tool_response": map[string]any{"status": "async_launched", "agentId": "child"}},
	} {
		if _, errs := e.hook(in); errs != "" {
			t.Fatalf("%s: %q", in["hook_event_name"], errs)
		}
	}
	reps := subagentReports(e, thread)
	if len(reps) != 1 || reps[0].Subagent != "child" || reps[0].Text != "nested report" || reps[0].Turn != launched {
		t.Errorf("reports %+v", reps)
	}
	if sa := e.turn(thread).Subagents["child"]; sa.Running() || !sa.Background || sa.Report != "" {
		t.Errorf("child %+v", sa)
	}
}
