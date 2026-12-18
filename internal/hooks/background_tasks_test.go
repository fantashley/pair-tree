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

// A subagent recorded again after being forgotten is the main agent's
// if it was when forgotten (Turn.ForgotTopLevel), so a Stop that leaves
// it out stops it; a nested one isn't, and stays running.
func TestStopBackgroundTasksRecovered(t *testing.T) {
	keepStops(t, 1, 0)
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p2", "sub2")
	e.advance(time.Second)
	e.subStop("s1", "sub2", "R2")
	e.launch("s1", "p1", "sub1")
	// sub1 launches nested in the background.
	e.hook(map[string]any{"hook_event_name": PreToolUse, "session_id": "s1", "prompt_id": "p1", "agent_id": "sub1",
		"agent_type": "general-purpose", "tool_name": "Agent", "tool_use_id": "toolu_nested", "tool_input": map[string]any{"run_in_background": true}})
	e.hook(map[string]any{"hook_event_name": SubagentStart, "session_id": "s1", "prompt_id": "p1", "agent_id": "nested", "agent_type": "general-purpose"})
	e.hook(map[string]any{"hook_event_name": PostToolUse, "session_id": "s1", "prompt_id": "p1", "agent_id": "sub1",
		"agent_type": "general-purpose", "tool_name": "Agent", "tool_use_id": "toolu_nested",
		"tool_response": map[string]any{"isAsync": true, "status": "async_launched", "agentId": "nested"}})
	e.advance(time.Second)
	e.subStop("s1", "nested", "RN")
	e.advance(time.Second)
	e.subStop("s1", "sub1", "R1")
	e.launch("s1", "p3", "sub3")
	e.advance(time.Second)
	e.subStop("s1", "sub3", "R3")
	e.prompt("s1", "forget")
	tu := e.turn(thread)
	for _, id := range []string{"sub1", "sub2", "nested"} {
		if _, ok := tu.Subagents[id]; ok {
			t.Fatalf("%s kept: %+v", id, tu.Subagents)
		}
	}
	var forgot []string
	for _, f := range tu.ForgotTopLevel {
		forgot = append(forgot, f.ID)
	}
	// One kept (MaxStoppedSubagents), the latest forgotten.
	if fmt.Sprint(forgot) != "[sub1]" {
		t.Errorf("forgot top-level %v, want [sub1]", forgot)
	}
	for _, id := range []string{"sub1", "nested"} {
		e.subTool("s1", "p1", id, "toolu_r"+id, PreToolUse)
		e.subTool("s1", "p1", id, "toolu_r"+id, PostToolUse)
	}
	tu = e.turn(thread)
	if sa := tu.Subagents["sub1"]; !sa.Running() || !sa.TopLevel {
		t.Fatalf("sub1 recovered as %+v", sa)
	}
	if sa := tu.Subagents["nested"]; !sa.Running() || sa.TopLevel {
		t.Fatalf("nested recovered as %+v", sa)
	}
	if len(tu.ForgotTopLevel) != 0 {
		t.Errorf("forgot top-level after the recovery: %+v", tu.ForgotTopLevel)
	}
	e.prompt("s1", "and?")
	e.stopWith("s1", `[]`)
	tu = e.turn(thread)
	if sa := tu.Subagents["sub1"]; sa.Running() {
		t.Errorf("sub1 still running: %+v", sa)
	}
	if sa := tu.Subagents["nested"]; !sa.Running() {
		t.Errorf("nested stopped by a list of the main agent's tasks: %+v", sa)
	}
}

// A forgotten main-agent subagent its lifecycle hooks record again
// before any launch explains it stays remembered as the main agent's. A
// late SubagentStop's provisional record is pruned as before at the
// next prompt (so stopped records stay bounded), and its tools recover
// it as the main agent's. A SubagentStart is a new run (a resume): it
// resolves the prompt it names and records it again as a running
// background subagent of that turn, the main agent's (#141). Either
// way a Stop whose list leaves it out stops it.
func TestStopBackgroundTasksLifecycleRecovered(t *testing.T) {
	for _, via := range []string{SubagentStop, SubagentStart} {
		t.Run(via, func(t *testing.T) {
			keepStops(t, 1, 0)
			e := newEnv(t)
			e.start("s1")
			thread := e.owner()
			e.launch("s1", "p1", "sub1")
			e.advance(time.Second)
			e.subStop("s1", "sub1", "R1")
			e.launch("s1", "p2", "sub2")
			e.advance(time.Second)
			e.subStop("s1", "sub2", "R2")
			e.prompt("s1", "forget")
			tu := e.turn(thread)
			if _, ok := tu.Subagents["sub1"]; ok || len(tu.ForgotTopLevel) != 1 || tu.ForgotTopLevel[0].ID != "sub1" {
				t.Fatalf("sub1 not forgotten as the main agent's: %+v, %+v", tu.Subagents, tu.ForgotTopLevel)
			}
			e.advance(time.Second)
			if via == SubagentStop {
				e.subStop("s1", "sub1", "R1 again")
				if sa, ok := e.turn(thread).Subagents["sub1"]; !ok || !sa.TopLevel {
					t.Fatalf("sub1 recorded again as %+v (%v)", sa, ok)
				}
			} else {
				e.hook(map[string]any{"hook_event_name": SubagentStart, "session_id": "s1", "prompt_id": "p1", "agent_id": "sub1", "agent_type": "general-purpose"})
			}
			e.prompt("s1", "and?")
			tu = e.turn(thread)
			if via == SubagentStop {
				if _, ok := tu.Subagents["sub1"]; ok || len(tu.ForgotTopLevel) != 1 || tu.ForgotTopLevel[0].ID != "sub1" {
					t.Fatalf("sub1 after the prompt: %+v, forgot %+v", tu.Subagents, tu.ForgotTopLevel)
				}
			} else if sa, ok := tu.Subagents["sub1"]; !ok || !sa.Running() || !sa.Background || !sa.TopLevel ||
				sa.Event != firstPrompt(t, e, thread) || len(tu.ForgotTopLevel) != 0 {
				t.Fatalf("sub1 after its start and the prompt: %+v (%v), forgot %+v", sa, ok, tu.ForgotTopLevel)
			}
			e.subTool("s1", "p1", "sub1", "toolu_again", PreToolUse)
			e.subTool("s1", "p1", "sub1", "toolu_again", PostToolUse)
			if sa := e.turn(thread).Subagents["sub1"]; !sa.Running() || !sa.TopLevel {
				t.Fatalf("sub1 running again as %+v", sa)
			}
			e.stopWith("s1", `[]`)
			if sa := e.turn(thread).Subagents["sub1"]; sa.Running() {
				t.Errorf("sub1 still running: %+v", sa)
			}
		})
	}
}

// A forgotten main-agent subagent whose late stop recorded it again and
// that then runs a tool before the next prompt is recovered from that
// provisional record: a background subagent of its turn, still the main
// agent's, so a Stop listing it keeps it and one leaving it out stops
// it.
func TestStopBackgroundTasksLateStopThenTool(t *testing.T) {
	keepStops(t, 1, 0)
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p1", "sub1")
	e.advance(time.Second)
	e.subStop("s1", "sub1", "R1")
	e.launch("s1", "p2", "sub2")
	e.advance(time.Second)
	e.subStop("s1", "sub2", "R2")
	e.prompt("s1", "forget")
	if _, ok := e.turn(thread).Subagents["sub1"]; ok {
		t.Fatal("sub1 not forgotten")
	}
	e.advance(time.Second)
	e.subStop("s1", "sub1", "late")
	e.subTool("s1", "p1", "sub1", "toolu_again", PreToolUse)
	e.subTool("s1", "p1", "sub1", "toolu_again", PostToolUse)
	sa := e.turn(thread).Subagents["sub1"]
	if !sa.Running() || !sa.Background || !sa.TopLevel || sa.Event <= 0 || sa.Report != "" {
		t.Fatalf("sub1 after its tool: %+v", sa)
	}
	e.stopWith("s1", `["sub1"]`)
	if sa := e.turn(thread).Subagents["sub1"]; !sa.Running() {
		t.Fatalf("sub1 listed as running, yet %+v", sa)
	}
	e.prompt("s1", "and?")
	e.stopWith("s1", `[]`)
	if sa, ok := e.turn(thread).Subagents["sub1"]; !ok || sa.Running() {
		t.Errorf("sub1 after a list leaving it out: %+v (%v)", sa, ok)
	}
}

// Late stops of forgotten main-agent subagents leave no records past
// the next prompt.
func TestForgotTopLevelLateStopsBounded(t *testing.T) {
	keepStops(t, 1, 0)
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	for n := range 5 {
		id := fmt.Sprintf("sub%d", n)
		e.launch("s1", "p"+id, id)
		e.advance(time.Second)
		e.subStop("s1", id, "R")
		e.prompt("s1", "next")
	}
	for n := range 4 {
		e.advance(time.Second)
		e.subStop("s1", fmt.Sprintf("sub%d", n), "late")
	}
	e.prompt("s1", "again")
	if n := len(e.turn(thread).Subagents); n > 1 {
		t.Errorf("%d subagent records kept: %+v", n, e.turn(thread).Subagents)
	}
}

// The forgotten main-agent subagents a thread remembers are bounded by
// MaxStoppedSubagents, the latest kept.
func TestForgotTopLevelBounded(t *testing.T) {
	keepStops(t, 2, 0)
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	for n := range 6 {
		id := fmt.Sprintf("sub%d", n)
		e.launch("s1", "p"+id, id)
		e.advance(time.Second)
		e.subStop("s1", id, "R")
		e.prompt("s1", "next")
	}
	var forgot []string
	for _, f := range e.turn(thread).ForgotTopLevel {
		forgot = append(forgot, f.ID)
	}
	if fmt.Sprint(forgot) != "[sub2 sub3]" {
		t.Errorf("forgot top-level %v, want [sub2 sub3]", forgot)
	}
}
