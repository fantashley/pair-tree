package hooks

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
)

func TestRunningSubagents(t *testing.T) {
	for _, c := range []struct {
		raw  string
		want string
	}{
		{``, `null`},
		{`null`, `null`},
		{`[]`, `[]`},
		{`[{"id":"a1","type":"subagent","status":"running","description":"x","agent_type":"general-purpose"}]`, `["a1"]`},
		// Another type's task isn't a subagent; one without a type may be.
		{`[{"id":"b1","type":"shell","status":"running","command":"sleep 3"},{"id":"a2"}]`, `["a2"]`},
		// Listed whatever its status: not known to have ended.
		{`[{"id":"a3","type":"subagent","status":"completed"}]`, `["a3"]`},
		// A shape not known: nothing is concluded.
		{`{"a1":{}}`, `null`},
		{`[{"type":"subagent"}]`, `null`},
		{`[{"id":"","type":"subagent"}]`, `null`},
		{`[{"id":7,"type":"subagent"}]`, `null`},
		{`["a1"]`, `null`},
		{`"a1"`, `null`},
	} {
		got, _ := json.Marshal(runningSubagents(json.RawMessage(c.raw)))
		if string(got) != c.want {
			t.Errorf("%s: %s, want %s", c.raw, got, c.want)
		}
	}
	// A Stop whose background_tasks has a shape not known is still read.
	var in Input
	if err := json.Unmarshal([]byte(`{"hook_event_name":"Stop","session_id":"s1","background_tasks":{"x":1}}`), &in); err != nil {
		t.Fatal(err)
	}
	if ev := ClaudeCodeEvent(&in); ev == nil || ev.Event != EventTurnEnd || ev.RunningSubagents != nil {
		t.Errorf("translated as %+v", ev)
	}
}

// stopWith ends the session's turn with Stop's background_tasks (raw
// JSON; empty leaves the field out).
func (e *env) stopWith(session, tasks string) {
	e.t.Helper()
	in := map[string]any{"hook_event_name": Stop, "session_id": session, "stop_hook_active": false, "last_assistant_message": "ok"}
	if tasks != "" {
		in["background_tasks"] = json.RawMessage(tasks)
	}
	if _, errs := e.hook(in); errs != "" {
		e.t.Fatalf("Stop: %q", errs)
	}
}

func subagentTask(id string) string {
	return fmt.Sprintf(`{"id":%q,"type":"subagent","status":"running","description":"x","agent_type":"general-purpose"}`, id)
}

// A Stop whose background_tasks leaves out a running background
// subagent the session's main agent launched marks it stopped: it has
// ended. Nothing else is concluded: not from a Stop without the field
// or with a shape not known, nor for a subagent listed, one a subagent
// launched, or one with a window open.
func TestStopBackgroundTasks(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p1", "sub1")
	running := func(id string) bool {
		e.t.Helper()
		sa, ok := e.turn(thread).Subagents[id]
		if !ok {
			t.Fatalf("%s not recorded", id)
		}
		return sa.Running()
	}
	if sa := e.turn(thread).Subagents["sub1"]; !sa.TopLevel || !sa.Background {
		t.Fatalf("sub1: %+v", sa)
	}
	// sub1 launches sub2 in the background.
	e.hook(map[string]any{"hook_event_name": PreToolUse, "session_id": "s1", "prompt_id": "p1", "agent_id": "sub1",
		"agent_type": "general-purpose", "tool_name": "Agent", "tool_use_id": "toolu_nested", "tool_input": map[string]any{"run_in_background": true}})
	e.hook(map[string]any{"hook_event_name": SubagentStart, "session_id": "s1", "prompt_id": "p1", "agent_id": "sub2", "agent_type": "general-purpose"})
	e.hook(map[string]any{"hook_event_name": PostToolUse, "session_id": "s1", "prompt_id": "p1", "agent_id": "sub1",
		"agent_type": "general-purpose", "tool_name": "Agent", "tool_use_id": "toolu_nested",
		"tool_response": map[string]any{"isAsync": true, "status": "async_launched", "agentId": "sub2"}})
	if sa := e.turn(thread).Subagents["sub2"]; sa.TopLevel || !sa.Background || !sa.Running() {
		t.Fatalf("sub2: %+v", sa)
	}
	for _, tasks := range []string{"", `null`, `{"x":1}`, `[{"type":"subagent"}]`, "[" + subagentTask("sub1") + "]"} {
		e.prompt("s1", "more")
		e.stopWith("s1", tasks)
		if !running("sub1") || !running("sub2") {
			t.Errorf("background_tasks %q stopped %+v", tasks, e.turn(thread).Subagents)
		}
	}
	// sub3 has a tool running: left running, though not listed.
	e.launch("s1", "p3", "sub3")
	e.subTool("s1", "p3", "sub3", "toolu_w3", PreToolUse)
	e.prompt("s1", "and now")
	e.stopWith("s1", `[{"id":"bsh1","type":"shell","status":"running"}]`)
	if running("sub1") {
		t.Errorf("sub1 still running")
	}
	if !running("sub2") || !running("sub3") {
		t.Errorf("sub2 or sub3 stopped: %+v", e.turn(thread).Subagents)
	}
	// Its hand-back after that is recorded in full.
	hb := handbackPrompt("sub1", "DONE")
	e.prompt("s1", hb)
	evs := e.events(thread)
	if last := evs[len(evs)-1]; last.Text != hb {
		t.Errorf("hand-back recorded as %+v", last)
	}
	e.stopWith("s1", "["+subagentTask("sub3")+"]")
	// A tool of a subagent marked so makes it run again.
	e.subTool("s1", "p1", "sub1", "toolu_w1", PreToolUse)
	e.subTool("s1", "p1", "sub1", "toolu_w1", PostToolUse)
	if !running("sub1") {
		t.Errorf("sub1 not running after a tool of it")
	}
	e.subTool("s1", "p3", "sub3", "toolu_w3", PostToolUse)
}

// Subagents a Stop's list shows ended, more than a thread keeps stops
// of, are kept for StopGrace: their SubagentStop hooks, arriving later,
// still record their reports.
func TestStopBackgroundTasksThenReports(t *testing.T) {
	keepStops(t, 1, engine.StopGrace)
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p1", "sub1")
	e.launch("s1", "p2", "sub2")
	e.prompt("s1", "anything new?")
	e.stopWith("s1", `[]`)
	tu := e.turn(thread)
	for _, id := range []string{"sub1", "sub2"} {
		if sa, ok := tu.Subagents[id]; !ok || sa.Running() {
			t.Fatalf("%s after the Stop: %+v (recorded: %v)", id, sa, ok)
		}
	}
	e.subStop("s1", "sub1", "ONE")
	e.subStop("s1", "sub2", "TWO")
	if got := fmt.Sprint(reportTexts(e, thread)); got != "[ONE TWO]" {
		t.Errorf("reports %s", got)
	}
	// Past the grace, the older stop goes.
	e.advance(engine.StopGrace + time.Minute)
	e.prompt("s1", "later")
	if n := len(e.turn(thread).Subagents); n != 1 {
		t.Errorf("%d subagents kept, want 1", n)
	}
}

// A subagent recorded again after being forgotten (its launching tool
// unknown) becomes the main agent's once a Stop lists it, so a later
// Stop that leaves it out stops it.
func TestStopBackgroundTasksRecovered(t *testing.T) {
	keepStops(t, 1, 0)
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	for _, n := range []string{"1", "2", "3"} {
		e.launch("s1", "p"+n, "sub"+n)
		e.subStop("s1", "sub"+n, "R"+n)
	}
	e.prompt("s1", "forget")
	if _, ok := e.turn(thread).Subagents["sub1"]; ok {
		t.Fatalf("sub1 kept: %+v", e.turn(thread).Subagents)
	}
	e.subTool("s1", "p1", "sub1", "toolu_r", PreToolUse)
	e.subTool("s1", "p1", "sub1", "toolu_r", PostToolUse)
	if sa := e.turn(thread).Subagents["sub1"]; !sa.Running() || sa.TopLevel {
		t.Fatalf("sub1 recovered as %+v", sa)
	}
	e.stopWith("s1", `[]`)
	if sa := e.turn(thread).Subagents["sub1"]; !sa.Running() {
		t.Errorf("sub1 stopped before it was known to be the main agent's: %+v", sa)
	}
	e.prompt("s1", "and?")
	e.stopWith("s1", "["+subagentTask("sub1")+"]")
	if sa := e.turn(thread).Subagents["sub1"]; !sa.Running() || !sa.TopLevel {
		t.Errorf("sub1 after a Stop listing it: %+v", sa)
	}
	e.prompt("s1", "and now?")
	e.stopWith("s1", `[]`)
	if sa := e.turn(thread).Subagents["sub1"]; sa.Running() {
		t.Errorf("sub1 still running: %+v", sa)
	}
}
