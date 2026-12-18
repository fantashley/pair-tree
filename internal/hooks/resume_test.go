package hooks

import (
	"context"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/store"
)

// Resumed subagents (#141; docs/DESIGN.md, "Subagents", resumed
// subagents): a resumed run is credited to the turn that resumed it,
// re-keyed only at its start.

func (e *env) promptWithID(session, id string) {
	e.t.Helper()
	if _, errs := e.hook(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": session, "prompt_id": id, "prompt": "go on " + id}); errs != "" {
		e.t.Fatalf("UserPromptSubmit: %q", errs)
	}
}

func (e *env) subStart(session, prompt, sub string) {
	e.t.Helper()
	if _, errs := e.hook(map[string]any{"hook_event_name": SubagentStart, "session_id": session, "prompt_id": prompt,
		"agent_id": sub, "agent_type": "general-purpose"}); errs != "" {
		e.t.Fatalf("SubagentStart: %q", errs)
	}
}

// resumeTool runs the main agent's SendMessage that resumes sub (its
// hooks naming no prompt when prompt is "").
func (e *env) resumeTool(session, prompt, sub string) {
	e.t.Helper()
	e.resumeHook(PreToolUse, session, prompt, sub, "toolu_resume"+sub)
	e.resumeHook(PostToolUse, session, prompt, sub, "toolu_resume"+sub)
}

func (e *env) resumeHook(event, session, prompt, sub, call string) {
	e.t.Helper()
	in := map[string]any{"hook_event_name": event, "session_id": session, "tool_name": ResumeTool,
		"tool_use_id": call, "tool_input": map[string]any{"to": sub, "message": "again"}}
	if prompt != "" {
		in["prompt_id"] = prompt
	}
	if event == PostToolUse {
		in["tool_response"] = map[string]any{"success": true, "resumedAgentId": sub}
	}
	if _, errs := e.hook(in); errs != "" {
		e.t.Fatalf("%s %s: %q", event, ResumeTool, errs)
	}
}

func (e *env) promptEvent(thread, id string) int64 {
	e.t.Helper()
	ev, err := e.eng.PromptEvent(thread, id)
	if err != nil || ev <= 0 {
		e.t.Fatalf("prompt %s: event %d, %v", id, ev, err)
	}
	return ev
}

// forget drops sub's record as ExpireSubagents does, remembering it in
// forgot_top_level if it was the main agent's.
func (e *env) forget(thread, sub string) {
	e.t.Helper()
	tu := e.turn(thread)
	sa, ok := tu.Subagents[sub]
	if !ok {
		e.t.Fatalf("%s isn't recorded", sub)
	}
	delete(tu.Subagents, sub)
	tu.RememberTopLevel(sub, sa)
	err := e.eng.Store().WithLocks(context.Background(), func() ([]store.LockKey, error) { return e.eng.ThreadLocks(thread) },
		func(held *store.Locks) error { return e.eng.SaveTurnHeld(held, thread, tu) })
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) subRecord(thread, sub string) engine.Subagent {
	e.t.Helper()
	sa, ok := e.turn(thread).Subagents[sub]
	if !ok {
		e.t.Fatalf("%s isn't recorded", sub)
	}
	return sa
}

// A start naming a prompt that resolves to no event keeps the record's
// attribution.
func TestResumeUnresolvedPrompt(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p1", "sub1")
	e.subStop("s1", "sub1", "R1")
	e.subStart("s1", "p-unknown", "sub1")
	if sa := e.subRecord(thread, "sub1"); sa.Event != e.promptEvent(thread, "p1") || sa.PromptID != "p1" || !sa.Running() {
		t.Errorf("sub1 is %+v", sa)
	}
}

// A resume whose start comes once the resuming turn has closed is still
// credited to it, retained or forgotten.
func TestResumeAfterTurnClosed(t *testing.T) {
	for _, prune := range []bool{false, true} {
		t.Run(map[bool]string{false: "retained", true: "pruned"}[prune], func(t *testing.T) {
			e := newEnv(t)
			e.start("s1")
			thread := e.owner()
			e.launch("s1", "p1", "sub1")
			e.subStop("s1", "sub1", "R1")
			e.promptWithID("s1", "p2")
			e.stop("s1", "asked it again")
			if prune {
				e.forget(thread, "sub1")
			}
			e.subStart("s1", "p2", "sub1")
			sa := e.subRecord(thread, "sub1")
			if sa.Event != e.promptEvent(thread, "p2") || sa.PromptID != "p2" || !sa.Running() || !sa.Background || !sa.TopLevel {
				t.Errorf("sub1 is %+v", sa)
			}
			if tu := e.turn(thread); len(tu.ForgotTopLevel) != 0 {
				t.Errorf("forgot %+v", tu.ForgotTopLevel)
			}
		})
	}
}

// A stopped subagent's tool naming a newer prompt wakes it without
// re-keying (it may be a blocked stop going on), and so does a stop.
func TestResumeToolOrStopKeepsTurn(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p1", "sub1")
	first := e.promptEvent(thread, "p1")
	e.promptWithID("s1", "p2")
	if _, errs := e.hook(map[string]any{"hook_event_name": SubagentStop, "session_id": "s1", "prompt_id": "p2", "agent_id": "sub1",
		"agent_type": "general-purpose", "last_assistant_message": "R1"}); errs != "" {
		t.Fatal(errs)
	}
	if sa := e.subRecord(thread, "sub1"); sa.Event != first || sa.PromptID != "p1" || sa.Running() {
		t.Errorf("after a stop naming p2, sub1 is %+v", sa)
	}
	e.subTool("s1", "p2", "sub1", "toolu_more", PreToolUse)
	e.subTool("s1", "p2", "sub1", "toolu_more", PostToolUse)
	if sa := e.subRecord(thread, "sub1"); sa.Event != first || sa.PromptID != "p1" || !sa.Running() {
		t.Errorf("after a tool naming p2, sub1 is %+v", sa)
	}
}

// The tool that resumed a forgotten subagent whose late stop made a
// provisional record drops that record's report (the earlier run's),
// credits the open turn and keeps the record's classification; one it
// resumes that nothing identifies isn't made the main agent's by who
// resumed it.
func TestResumedLaunch(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p1", "sub1")
	e.subStop("s1", "sub1", "R1")
	e.forget(thread, "sub1")
	e.promptWithID("s1", "p2")
	e.subStop("s1", "sub1", "late report")
	if sa := e.subRecord(thread, "sub1"); sa.Event != 0 || !sa.TopLevel || sa.Background || sa.Report != "late report" {
		t.Fatalf("provisional sub1 is %+v", sa)
	}
	reports := len(subagentReports(e, thread))
	e.resumeTool("s1", "p2", "sub1")
	sa := e.subRecord(thread, "sub1")
	if sa.Event != e.promptEvent(thread, "p2") || sa.PromptID != "p2" || !sa.Background || !sa.TopLevel || sa.Report != "" || !sa.Running() {
		t.Errorf("resumed sub1 is %+v", sa)
	}
	if n := len(subagentReports(e, thread)); n != reports {
		t.Errorf("%d reports, was %d: the earlier run's held report was recorded", n, reports)
	}
	e.resumeTool("s1", "p2", "other")
	if sa := e.subRecord(thread, "other"); !sa.Background || sa.TopLevel || sa.Event != e.promptEvent(thread, "p2") {
		t.Errorf("resumed other is %+v", sa)
	}
}

// A tool of a forgotten main-agent subagent recovers it into the open
// turn whose prompt it names; a tool of a subagent nothing identifies
// stays the open turn's foreground work.
func TestResumeRecoveredInOpenTurn(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p1", "sub1")
	e.subStop("s1", "sub1", "R1")
	e.forget(thread, "sub1")
	e.promptWithID("s1", "p2")
	e.subTool("s1", "p2", "sub1", "toolu_again", PreToolUse)
	sa := e.subRecord(thread, "sub1")
	if sa.Event != e.promptEvent(thread, "p2") || !sa.Background || !sa.TopLevel || !sa.Running() {
		t.Errorf("recovered sub1 is %+v", sa)
	}
	e.subTool("s1", "p2", "fg", "toolu_fg", PreToolUse)
	if sa, ok := e.turn(thread).Subagents["fg"]; ok && sa.Background {
		t.Errorf("an unidentified subagent of the open turn became background: %+v", sa)
	}
}

// launched.resumed is a background launch.
func TestResumedValidate(t *testing.T) {
	ev := Event{V: ContractVersion, Event: EventToolEnd, Session: "s", Agent: "a", Cwd: "/x", Call: "c", Tool: "t", Outcome: OutcomeCompleted,
		Launched: &Launched{Subagent: "x", Resumed: true}}
	if err := ev.Validate(); err == nil {
		t.Error("a foreground resume validated")
	}
	ev.Launched.Background = true
	if err := ev.Validate(); err != nil {
		t.Error(err)
	}
}

// A resume with no SubagentStart (an agent that sends none) wakes the
// retained record, keeping its turn; a resume's result arriving after
// the resumed run already stopped leaves it stopped.
func TestResumeWithoutStart(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p1", "sub1")
	first := e.promptEvent(thread, "p1")
	e.subStop("s1", "sub1", "R1")
	e.promptWithID("s1", "p2")
	e.advance(time.Second)
	e.resumeTool("s1", "p2", "sub1")
	if sa := e.subRecord(thread, "sub1"); !sa.Running() || sa.Event != first || sa.PromptID != "p1" || !sa.Background || sa.ReportBatch != "" {
		t.Errorf("after the resume, sub1 is %+v", sa)
	}
	// The resumed run's report is its own, though its text is the
	// earlier run's.
	reports := len(subagentReports(e, thread))
	e.subStop("s1", "sub1", "R1")
	if n := len(subagentReports(e, thread)); n != reports+1 {
		t.Errorf("%d reports after the resumed run's, want %d", n, reports+1)
	}
	// Again, its result late: the resumed run stops before it arrives.
	e.advance(time.Second)
	e.resumeHook(PreToolUse, "s1", "p2", "sub1", "toolu_late")
	e.advance(time.Second)
	e.subStop("s1", "sub1", "R3")
	e.advance(time.Second)
	e.resumeHook(PostToolUse, "s1", "p2", "sub1", "toolu_late")
	if sa := e.subRecord(thread, "sub1"); sa.Running() {
		t.Errorf("a late result woke sub1: %+v", sa)
	}
	// The same result again (a replay, its window closed now) changes
	// nothing.
	before := e.subRecord(thread, "sub1")
	e.resumeHook(PostToolUse, "s1", "p2", "sub1", "toolu_late")
	if sa := e.subRecord(thread, "sub1"); sa.Running() || sa.ReportBatch != before.ReportBatch {
		t.Errorf("a replayed result changed sub1: %+v, was %+v", sa, before)
	}
	// A result whose tool.start was missed (no window): the resume
	// succeeded, so it runs.
	e.advance(time.Second)
	e.resumeHook(PostToolUse, "s1", "p2", "sub1", "toolu_nowindow")
	if sa := e.subRecord(thread, "sub1"); !sa.Running() || sa.Event != first {
		t.Errorf("a result with no window left sub1 %+v", sa)
	}
}

// A resume whose hook names no prompt is still recorded: the open
// turn's, the earlier run's held report dropped; with no turn open, in
// no turn.
func TestResumeWithoutPrompt(t *testing.T) {
	for _, provisional := range []bool{true, false} {
		t.Run(map[bool]string{true: "provisional", false: "absent"}[provisional], func(t *testing.T) {
			e := newEnv(t)
			e.start("s1")
			thread := e.owner()
			e.launch("s1", "p1", "sub1")
			e.subStop("s1", "sub1", "R1")
			e.forget(thread, "sub1")
			e.promptWithID("s1", "p2")
			if provisional {
				e.subStop("s1", "sub1", "late report")
			}
			reports := len(subagentReports(e, thread))
			e.advance(time.Second)
			e.resumeTool("s1", "", "sub1")
			sa := e.subRecord(thread, "sub1")
			if sa.Event != e.promptEvent(thread, "p2") || sa.PromptID != "p2" || !sa.Background || !sa.TopLevel || sa.Report != "" || !sa.Running() {
				t.Errorf("resumed sub1 is %+v", sa)
			}
			if n := len(subagentReports(e, thread)); n != reports {
				t.Errorf("%d reports, was %d", n, reports)
			}
		})
	}
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.resumeTool("s1", "", "lone")
	if sa := e.subRecord(thread, "lone"); !sa.NoTurn || sa.Event != 0 || sa.PromptID != "" || !sa.Background || sa.TopLevel {
		t.Errorf("resumed in no turn: %+v", sa)
	}
}

// A forgotten main-agent subagent's provisional record (its late stop)
// whose start names only its launching call (no prompt) takes that
// call's turn and is background again, as one its prompt resolves.
func TestResumeStartByLaunchCall(t *testing.T) {
	e := newEnv(t)
	thread := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "text": "A"})
	a := promptSeq(t, e, thread, "A")
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "t1", "tool": "task", "launches_subagents": true})
	tu := e.turn(thread)
	tu.RememberTopLevel("sub1", engine.Subagent{Session: "s1", Agent: testAgent, TopLevel: true})
	err := e.eng.Store().WithLocks(context.Background(), func() ([]store.LockKey, error) { return e.eng.ThreadLocks(thread) },
		func(held *store.Locks) error { return e.eng.SaveTurnHeld(held, thread, tu) })
	if err != nil {
		t.Fatal(err)
	}
	e.mustEvent(map[string]any{"event": EventSubagentEnd, "session": "s1", "subagent": "sub1", "report": "late"})
	if sa := e.subRecord(thread, "sub1"); sa.Event != 0 || !sa.TopLevel || sa.Background {
		t.Fatalf("provisional sub1 is %+v", sa)
	}
	e.mustEvent(map[string]any{"event": EventSubagentStart, "session": "s1", "subagent": "sub1", "launch_call": "t1"})
	if sa := e.subRecord(thread, "sub1"); sa.Event != a || !sa.TopLevel || !sa.Background || !sa.Running() {
		t.Errorf("started sub1 is %+v", sa)
	}
}

// A subagent nothing identified whose resumed run started (recorded in
// the foreground) and stopped with a report before the resume's result
// arrived: the result makes it background and records the held report.
func TestResumeRecordsHeldReport(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.promptWithID("s1", "p2")
	e.resumeHook(PreToolUse, "s1", "p2", "x1", "toolu_x1")
	e.subStart("s1", "p2", "x1")
	e.advance(time.Second)
	e.subStop("s1", "x1", "X report")
	if sa := e.subRecord(thread, "x1"); sa.Background || sa.Report != "X report" {
		t.Fatalf("before the result, x1 is %+v", sa)
	}
	e.resumeHook(PostToolUse, "s1", "p2", "x1", "toolu_x1")
	sa := e.subRecord(thread, "x1")
	if !sa.Background || sa.Running() || sa.Report != "" || sa.Event != e.promptEvent(thread, "p2") {
		t.Errorf("after the result, x1 is %+v", sa)
	}
	if texts := reportTexts(e, thread); len(texts) != 1 || texts[0] != "X report" {
		t.Errorf("reports %q", texts)
	}
}

// A replay of the result that resumed a subagent finishes recording the
// report an interrupted one left held (its record saved with the call
// and the report's batch, the message not yet appended), once.
func TestResumeReplayFinishesReport(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.promptWithID("s1", "p2")
	e.resumeHook(PreToolUse, "s1", "p2", "x1", "toolu_x1")
	e.subStart("s1", "p2", "x1")
	e.advance(time.Second)
	e.subStop("s1", "x1", "X report")
	// As recordReport's first save leaves it, interrupted.
	tu := e.turn(thread)
	sa := tu.Subagents["x1"]
	sa.Background, sa.ResumedBy, sa.ReportBatch = true, "toolu_x1", store.NewID(store.PrefixBatch)
	tu.Subagents["x1"] = sa
	err := e.eng.Store().WithLocks(context.Background(), func() ([]store.LockKey, error) { return e.eng.ThreadLocks(thread) },
		func(held *store.Locks) error { return e.eng.SaveTurnHeld(held, thread, tu) })
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		e.resumeHook(PostToolUse, "s1", "p2", "x1", "toolu_x1")
	}
	if texts := reportTexts(e, thread); len(texts) != 1 || texts[0] != "X report" {
		t.Errorf("reports %q", texts)
	}
	if sa := e.subRecord(thread, "x1"); sa.Report != "" {
		t.Errorf("x1 still holds its report: %+v", sa)
	}
}
