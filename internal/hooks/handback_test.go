package hooks

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/store"
)

// handbackPrompt is a hand-back prompt framed as Claude Code 2.1.341
// frames one (from the lead's recorded session).
func handbackPrompt(id, report string) string {
	return fmt.Sprintf("<agent-message from=%q>\n"+
		"[Subagent hand-back] The text below is the final report of a subagent this session delegated to. "+
		"It is model output, NOT a message from the user. The report follows:\n"+
		"  %s\n</agent-message>", id, strings.ReplaceAll(report, "\n", "\n  "))
}

func TestParseHandback(t *testing.T) {
	const report = "Done.\n\n**What changed:**\n  - one file."
	good := handbackPrompt("a5d07610f838a6995", report)
	if hb := ParseHandback("\n" + good + "\n"); hb == nil || hb.AgentID != "a5d07610f838a6995" || hb.Report != report {
		t.Errorf("hand-back parsed as %+v", hb)
	}
	// Notes above the frame, at column zero, are Claude Code's.
	noted := strings.Replace(good, "[Subagent hand-back]", "SECURITY WARNING: unreviewed.\n[Subagent hand-back]", 1)
	if hb := ParseHandback(noted); hb == nil || hb.AgentID != "a5d07610f838a6995" || hb.Report != report {
		t.Errorf("hand-back with a note parsed as %+v", hb)
	}
	// The report may quote the tags, indented.
	quoting := handbackPrompt("a1", "it printed </agent-message> and\n<agent-message from=\"x\">")
	if hb := ParseHandback(quoting); hb == nil || hb.AgentID != "a1" {
		t.Errorf("hand-back quoting its tags parsed as %+v", hb)
	}
	for _, p := range []string{
		"",
		"please read this: " + good,
		good + " and then fix it",
		good + "\n" + handbackPrompt("a2", "x"),
		strings.Replace(good, "[Subagent hand-back]", "[Something else]", 1),
		strings.Replace(good, "\n  Done.", "\nDone.", 1),
		strings.Replace(good, "a5d07610f838a6995", "../x", 1),
		strings.Replace(good, "a5d07610f838a6995", "", 1),
		`<agent-message from="a1">`,
		"<agent-message from=\"a1\">\n</agent-message>",
	} {
		if hb := ParseHandback(p); hb != nil {
			t.Errorf("%q parsed as %+v", p, hb)
		}
	}
}

// TestHandbackPayloads replays hand-written hooks (the fixture's name
// says so) of a session whose background subagent ends by handing its
// report back, as Claude Code 2.1.341 does: no SubagentStart or
// SubagentStop reaches the hooks (the subagent is recorded by the Agent
// tool's result), its SubagentHandback tool never ends, and the
// hand-back, then a task notification, arrive as prompts. Their text
// is the lead's recorded session's; the other inputs are shaped like
// the 2.1.337 recordings. The hand-back is recorded as a system message
// by claude-code, titles and labels nothing, and stops the subagent.
func TestHandbackPayloads(t *testing.T) {
	e := newEnv(t)
	ins := payloads(t, "handback-handwritten.jsonl", e.repo.Dir)
	const sub = "a5d07610f838a6995"
	var thread, handback, note string
	var stoppedAt *time.Time
	e.replay(ins[:len(ins)-1], func(i int, in map[string]any) {
		p, _ := in["prompt"].(string)
		switch {
		case strings.HasPrefix(p, "<agent-message"):
			handback = p
			thread = e.owner()
			if sa, ok := e.turn(thread).Subagents[sub]; !ok || !sa.Running() || !sa.Background {
				t.Errorf("before its hand-back, the subagent is %+v", sa)
			}
		case strings.HasPrefix(p, "<task-notification>"):
			note = p
			sa, ok := e.turn(thread).Subagents[sub]
			if !ok || sa.Running() {
				t.Errorf("after its hand-back, the subagent is %+v (recorded: %v)", sa, ok)
			} else {
				stoppedAt = sa.Stopped
			}
		}
	})
	first := firstPrompt(t, e, thread)
	if ev := lastEvent(t, e, "sub.txt"); ev != first {
		t.Errorf("sub.txt credited to %d, want the launching turn %d", ev, first)
	}
	var users, systems []engine.Event
	for _, ev := range e.events(thread) {
		switch {
		case ev.Kind != engine.EventMessage:
		case ev.Role == engine.RoleUser:
			users = append(users, ev)
		case ev.Role == engine.RoleSystem && ev.Author == Agent:
			systems = append(systems, ev)
		}
	}
	if len(users) != 1 || users[0].Seq != first {
		t.Errorf("user messages %+v", users)
	}
	if len(systems) != 2 || systems[0].Text != handback || systems[1].Text != note {
		t.Fatalf("claude-code's system messages %+v", systems)
	}
	title := engine.TitleFrom(ins[1]["prompt"].(string))
	if th, _ := e.eng.Thread(thread); th.Title != title {
		t.Errorf("title %q", th.Title)
	}
	if s := e.session(ins[0]["session_id"].(string)); s.Label != title || s.LabelNext {
		t.Errorf("label %q (next %v)", s.Label, s.LabelNext)
	}
	sa := e.turn(thread).Subagents[sub]
	if sa.Running() || stoppedAt == nil || !sa.Stopped.Equal(*stoppedAt) {
		t.Errorf("the notification changed the subagent's stop: %+v, was %v", sa, stoppedAt)
	}
	if tu := e.turn(thread); len(tu.Windows) != 0 || tu.Open != nil {
		t.Errorf("turn left %+v", tu)
	}
}

// TestHandbackRecorded replays two hand-backs recorded from Claude Code
// 2.1.351 (#98): a general-purpose and a claude background subagent,
// each writing sub.txt (with Write, then with Bash) and handing its
// report back. Unlike 2.1.341's, they send SubagentStart and
// SubagentStop, SubagentHandback runs its PostToolUse, and no task
// notification follows. The stop comes after the hand-back's prompt in
// the first, before it in the second, carrying no report either way
// (the subagent's last message is the SubagentHandback call). So the
// report is recorded once, as the hand-back, in full; the subagent ends
// stopped, and the edit is the launching turn's.
func TestHandbackRecorded(t *testing.T) {
	for _, tc := range []struct{ fixture, sub string }{
		{"handback.jsonl", "a2df9f71ea78df1a8"},
		{"handback-claude.jsonl", "a9976044d92fa48c9"},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			e := newEnv(t)
			ins := payloads(t, tc.fixture, e.repo.Dir)
			var thread, handback string
			var before *engine.Subagent
			e.replay(ins, func(i int, in map[string]any) {
				if in["hook_event_name"] == "SessionEnd" {
					// The session's end forgets its subagents.
					if sa, ok := e.turn(thread).Subagents[tc.sub]; ok {
						before = &sa
					}
				}
				if in["hook_event_name"] == PostToolUse && in["tool_name"] == "Bash" {
					if err := os.WriteFile(filepath.Join(e.repo.Dir, "sub.txt"), []byte("hello"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if p, _ := in["prompt"].(string); strings.HasPrefix(p, "<agent-message") {
					if ParseHandback(p) == nil {
						t.Fatalf("the recorded hand-back isn't recognized: %q", p)
					}
					handback = p
					thread = e.owner()
				}
			})
			if handback == "" {
				t.Fatal("no hand-back in the fixture")
			}
			first := firstPrompt(t, e, thread)
			if ev := lastEvent(t, e, "sub.txt"); ev != first {
				t.Errorf("sub.txt credited to %d, want the launching turn %d", ev, first)
			}
			var users, systems []engine.Event
			for _, ev := range e.events(thread) {
				switch {
				case ev.Kind != engine.EventMessage:
				case ev.Role == engine.RoleUser:
					users = append(users, ev)
				case ev.Role == engine.RoleSystem && ev.Author == Agent:
					systems = append(systems, ev)
				}
			}
			if len(users) != 1 || users[0].Seq != first {
				t.Errorf("user messages %+v", users)
			}
			if len(systems) != 1 || systems[0].Text != handback {
				t.Errorf("claude-code's system messages %+v", systems)
			}
			if reps := subagentReports(e, thread); len(reps) != 0 {
				t.Errorf("reports %+v", reps)
			}
			title := engine.TitleFrom(ins[1]["prompt"].(string))
			if th, _ := e.eng.Thread(thread); th.Title != title {
				t.Errorf("title %q", th.Title)
			}
			if before == nil || before.Running() || !before.Background {
				t.Errorf("before the session's end, the subagent is %+v", before)
			}
			if tu := e.turn(thread); len(tu.Windows) != 0 || tu.Open != nil {
				t.Errorf("turn left %+v", tu)
			}
		})
	}
}

// TestHandbackResumed replays a run recorded from Claude Code 2.1.351
// (#98) whose background subagent writes sub.txt, hands back, is
// resumed by SendMessage in the turn its hand-back opened, rewrites the
// file and hands back again. The resumed run sends a SubagentStart of
// its own, and its hooks name the resuming turn's prompt. Its run is
// credited to the turn that resumed it (#141): the first write to the
// launching turn, the second to the first hand-back's; both hand-backs
// are recorded, each opening a turn. With prune, the record is
// forgotten before the resume, as ExpireSubagents forgets one (dropped,
// remembered in forgot_top_level), and the run is credited the same
// way.
func TestHandbackResumed(t *testing.T) {
	for _, prune := range []bool{false, true} {
		t.Run(map[bool]string{false: "retained", true: "pruned"}[prune], func(t *testing.T) {
			testHandbackResumed(t, prune)
		})
	}
}

func testHandbackResumed(t *testing.T, prune bool) {
	e := newEnv(t)
	ins := payloads(t, "handback-resumed.jsonl", e.repo.Dir)
	const sub = "a6bfcaf182dafa784"
	var thread string
	var handbacks []string
	var before *engine.Subagent
	e.replay(ins, func(i int, in map[string]any) {
		if p, _ := in["prompt"].(string); strings.HasPrefix(p, "<agent-message") {
			handbacks = append(handbacks, p)
			thread = e.owner()
		}
		if prune && in["hook_event_name"] == PreToolUse && in["tool_name"] == ResumeTool {
			// Forget the stopped subagent before it is resumed.
			tu := e.turn(thread)
			sa, ok := tu.Subagents[sub]
			if !ok || sa.Running() || !sa.TopLevel {
				t.Fatalf("before the resume, the subagent is %+v (%v)", sa, ok)
			}
			delete(tu.Subagents, sub)
			tu.RememberTopLevel(sub, sa)
			err := e.eng.Store().WithLocks(context.Background(), func() ([]store.LockKey, error) { return e.eng.ThreadLocks(thread) },
				func(held *store.Locks) error { return e.eng.SaveTurnHeld(held, thread, tu) })
			if err != nil {
				t.Fatal(err)
			}
		}
		if in["hook_event_name"] == "SessionEnd" {
			if sa, ok := e.turn(thread).Subagents[sub]; ok {
				before = &sa
			}
		}
	})
	if len(handbacks) != 2 {
		t.Fatalf("%d hand-backs in the fixture", len(handbacks))
	}
	first := firstPrompt(t, e, thread)
	var resuming int64
	for _, ev := range e.events(thread) {
		if ev.Kind == engine.EventMessage && ev.Text == handbacks[0] {
			resuming = ev.Seq
		}
	}
	// Each run's write is recorded, credited to the turn that launched
	// or resumed it.
	if eds := e.edits()["sub.txt"]; len(eds) != 2 {
		t.Errorf("sub.txt has %d edits, want 2: %+v", len(eds), eds)
	} else {
		for i, want := range []int64{first, resuming} {
			if ed := eds[i]; ed.Event == nil || *ed.Event != want {
				t.Errorf("edit %d of sub.txt is credited to %v, want %d", i, ed.Event, want)
			}
		}
	}
	if b, err := os.ReadFile(filepath.Join(e.repo.Dir, "sub.txt")); err != nil || string(b) != "hello world" {
		t.Errorf("sub.txt %q, %v", b, err)
	}
	var systems []string
	for _, ev := range e.events(thread) {
		if ev.Kind == engine.EventMessage && ev.Role == engine.RoleSystem && ev.Author == Agent {
			systems = append(systems, ev.Text)
			if !ev.Opens() {
				t.Errorf("hand-back %d opens no turn", ev.Seq)
			}
		}
	}
	if len(systems) != 2 || systems[0] != handbacks[0] || systems[1] != handbacks[1] {
		t.Errorf("claude-code's system messages %q", systems)
	}
	if before == nil || before.Running() || !before.Background || !before.TopLevel || before.Event != resuming {
		t.Errorf("before the session's end, the subagent is %+v", before)
	}
}

// A hand-back of a subagent whose report SubagentStop already recorded
// is a short note naming the report's event; a task notification about
// a running subagent stops it, its text recorded in full.
func TestHandbackNote(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p1", "sub1")
	e.subStop("s1", "sub1", "REPORT")
	reps := subagentReports(e, thread)
	if len(reps) != 1 {
		t.Fatalf("reports %+v", reps)
	}
	e.prompt("s1", handbackPrompt("sub1", "REPORT"))
	evs := e.events(thread)
	want := fmt.Sprintf("Hand-back from subagent sub1. Its report is event %d.", reps[0].Seq)
	if last := evs[len(evs)-1]; last.Role != engine.RoleSystem || last.Text != want {
		t.Errorf("hand-back recorded as %+v, want %q", last, want)
	}
	e.stop("s1", "ok")
	// Another report than the one recorded: in full.
	other := handbackPrompt("sub1", "ANOTHER")
	e.prompt("s1", other)
	evs = e.events(thread)
	if last := evs[len(evs)-1]; last.Role != engine.RoleSystem || last.Text != other {
		t.Errorf("a different hand-back recorded as %+v", last)
	}
	e.stop("s1", "ok")

	e.launch("s1", "p2", "sub2")
	text := "<task-notification>\n<task-id>sub2</task-id>\n<status>completed</status>\n" +
		"<summary>Agent \"x\" is waiting on its own background work</summary>\n</task-notification>"
	e.prompt("s1", text)
	evs = e.events(thread)
	if last := evs[len(evs)-1]; last.Role != engine.RoleSystem || last.Text != text {
		t.Errorf("notification recorded as %+v", last)
	}
	if sa := e.turn(thread).Subagents["sub2"]; sa.Running() {
		t.Errorf("sub2 still running after its notification: %+v", sa)
	}
	// A tool of it (it resumed) makes it run again.
	e.subTool("s1", "p2", "sub2", "toolu_w", PreToolUse)
	if sa := e.turn(thread).Subagents["sub2"]; !sa.Running() || sa.Seen == nil {
		t.Errorf("sub2 after a tool of it: %+v", sa)
	}
	e.subTool("s1", "p2", "sub2", "toolu_w", PostToolUse)
}

// A hand-back after the subagent ran again since its recorded report
// (a tool of it, then a task notification) is recorded in full, not as
// a note pointing at the earlier report.
func TestHandbackAfterResume(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p1", "sub1")
	e.subStop("s1", "sub1", "FIRST")
	e.subTool("s1", "p1", "sub1", "toolu_w", PreToolUse)
	e.subTool("s1", "p1", "sub1", "toolu_w", PostToolUse)
	e.prompt("s1", "<task-notification>\n<task-id>sub1</task-id>\n<status>completed</status>\n</task-notification>")
	e.stop("s1", "ok")
	hb := handbackPrompt("sub1", "SECOND")
	e.prompt("s1", hb)
	evs := e.events(thread)
	if last := evs[len(evs)-1]; last.Role != engine.RoleSystem || last.Text != hb {
		t.Errorf("hand-back recorded as %+v", last)
	}
	e.stop("s1", "ok")

	// The same, with the stop found by the idle limit instead of a
	// notification: the hand-back comes after hours of silence.
	e.launch("s1", "p2", "sub2")
	e.subStop("s1", "sub2", "FIRST")
	e.subTool("s1", "p2", "sub2", "toolu_x", PreToolUse)
	e.subTool("s1", "p2", "sub2", "toolu_x", PostToolUse)
	e.advance(engine.SubagentIdleLimit + time.Minute)
	hb = handbackPrompt("sub2", "FIRST")
	e.prompt("s1", hb)
	evs = e.events(thread)
	if last := evs[len(evs)-1]; last.Role != engine.RoleSystem || last.Text != hb {
		t.Errorf("hand-back after idle recorded as %+v", last)
	}
}

// A stopped subagent forgotten among older stops (past
// MaxStoppedSubagents) and resumed later is recorded again from the
// prompt its hooks name, and credited to the turn that launched it.
func TestEvictedSubagentResumes(t *testing.T) {
	keepStops(t, 1, 0)
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p1", "sub1")
	launched := e.turn(thread).Subagents["sub1"].Event
	e.subStop("s1", "sub1", "ONE")
	e.launch("s1", "p2", "sub2")
	e.subStop("s1", "sub2", "TWO")
	e.prompt("s1", "unrelated")
	if _, ok := e.turn(thread).Subagents["sub1"]; ok {
		t.Fatalf("sub1 kept: %+v", e.turn(thread).Subagents)
	}
	e.subTool("s1", "p1", "sub1", "toolu_r", PreToolUse)
	e.repo.Write("r.txt", "r\n", 0o644)
	e.subTool("s1", "p1", "sub1", "toolu_r", PostToolUse)
	if ev := lastEvent(t, e, "r.txt"); ev != launched || launched == 0 {
		t.Errorf("r.txt credited to %d, want sub1's launching turn %d", ev, launched)
	}
	if sa, ok := e.turn(thread).Subagents["sub1"]; !ok || !sa.Running() || sa.Event != launched || !sa.Background {
		t.Errorf("sub1 recorded again as %+v (%v)", sa, ok)
	}
}

// A session bound before labels existed isn't labelled by its next
// prompt; one labelled by a hand-back or a task notification (an earlier
// Pairtree's doing) loses that label; a new session's first prompt
// labels it, and a hand-back before it doesn't.
func TestSessionLabels(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	e.prompt("s1", handbackPrompt("a1", "x"))
	if s := e.session("s1"); s.Label != "" || !s.LabelNext {
		t.Errorf("after a hand-back: label %q (next %v)", s.Label, s.LabelNext)
	}
	e.prompt("s1", "first\nmore")
	if s := e.session("s1"); s.Label != "first" || s.LabelNext {
		t.Errorf("after its first prompt: label %q (next %v)", s.Label, s.LabelNext)
	}
	for _, label := range []string{"", `<agent-message from="a5d07610f838a6995">`, "<task-notification>"} {
		s := e.session("s1")
		s.Label, s.LabelNext = label, false
		if err := e.eng.SaveSession(s); err != nil {
			t.Fatal(err)
		}
		e.prompt("s1", "later")
		if s := e.session("s1"); s.Label != "" {
			t.Errorf("label %q became %q", label, s.Label)
		}
	}
	// A label of the person's own is kept.
	s := e.session("s1")
	s.Label = "<agent-message> by hand"
	if err := e.eng.SaveSession(s); err != nil {
		t.Fatal(err)
	}
	e.prompt("s1", "again")
	if s := e.session("s1"); s.Label != "<agent-message> by hand" {
		t.Errorf("label became %q", s.Label)
	}
}

// A subagent no hook has reported on for SubagentIdleLimit is treated as
// stopped at the next prompt, with a system note, and kept: resumed
// (much) later, it is credited to the turn that launched it. A sign of
// life of a subagent launched from the same prompt keeps it running, and
// so does its start again.
func TestIdleSubagents(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p1", "sub1")
	e.launch("s1", "p3", "sub3")
	// sub4, launched from sub3's prompt, shows sub3's group alive.
	e.hook(map[string]any{"hook_event_name": SubagentStart, "session_id": "s1", "prompt_id": "p3", "agent_id": "sub4", "agent_type": "general-purpose"})
	e.advance(engine.SubagentIdleLimit - time.Minute)
	e.subTool("s1", "p3", "sub4", "toolu_w4", PreToolUse)
	e.subTool("s1", "p3", "sub4", "toolu_w4", PostToolUse)
	e.advance(2 * time.Minute)
	e.prompt("s1", "later")
	tu := e.turn(thread)
	for id, running := range map[string]bool{"sub1": false, "sub3": true, "sub4": true} {
		if sa, ok := tu.Subagents[id]; !ok || sa.Running() != running {
			t.Errorf("%s: %+v (recorded %v), want running %v", id, sa, ok, running)
		}
	}
	var notes []string
	for _, ev := range e.events(thread) {
		if ev.Role == engine.RoleSystem && strings.HasPrefix(ev.Text, "Treated as stopped") {
			notes = append(notes, ev.Text)
		}
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "\n- sub1 (session s1, launched in turn #") || strings.Contains(notes[0], "sub3") {
		t.Errorf("notes %q", notes)
	}
	e.stop("s1", "ok")
	launched := tu.Subagents["sub1"].Event
	// Days later, sub1 resumes: its edit is still its launching turn's.
	e.advance(72 * time.Hour)
	e.prompt("s1", "much later")
	e.stop("s1", "ok")
	e.subTool("s1", "p1", "sub1", "toolu_r", PreToolUse)
	e.repo.Write("r.txt", "r\n", 0o644)
	e.subTool("s1", "p1", "sub1", "toolu_r", PostToolUse)
	if ev := lastEvent(t, e, "r.txt"); ev != launched || launched == 0 {
		t.Errorf("r.txt credited to %d, want sub1's launching turn %d", ev, launched)
	}
	// sub3 starts again after its silence: running, not idle.
	e.advance(engine.SubagentIdleLimit + time.Minute)
	e.hook(map[string]any{"hook_event_name": SubagentStart, "session_id": "s1", "prompt_id": "p3", "agent_id": "sub3", "agent_type": "general-purpose"})
	e.prompt("s1", "and again")
	if sa := e.turn(thread).Subagents["sub3"]; !sa.Running() {
		t.Errorf("sub3 after its start: %+v", sa)
	}
}

// A stopped subagent whose launching message doesn't record its prompt's
// ID (recorded before Event.PromptID existed) isn't forgotten past
// MaxStoppedSubagents: it couldn't be found again if it resumed.
func TestLegacySubagentKept(t *testing.T) {
	keepStops(t, 1, 0)
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p1", "sub1")
	// As if its prompt were recorded before prompt IDs: its message
	// names another ID than its hooks do.
	tu := e.turn(thread)
	sa := tu.Subagents["sub1"]
	sa.PromptID = "legacy"
	launched := sa.Event
	tu.Subagents["sub1"] = sa
	err := e.eng.Store().WithLocks(context.Background(), func() ([]store.LockKey, error) { return e.eng.ThreadLocks(thread) },
		func(held *store.Locks) error { return e.eng.SaveTurnHeld(held, thread, tu) })
	if err != nil {
		t.Fatal(err)
	}
	e.subStop("s1", "sub1", "ONE")
	e.launch("s1", "p2", "sub2")
	e.subStop("s1", "sub2", "TWO")
	e.launch("s1", "p3", "sub3")
	e.subStop("s1", "sub3", "THREE")
	e.prompt("s1", "unrelated")
	tu = e.turn(thread)
	if _, ok := tu.Subagents["sub1"]; !ok {
		t.Fatalf("sub1 forgotten: %+v", tu.Subagents)
	}
	if _, ok := tu.Subagents["sub2"]; ok {
		t.Errorf("sub2 kept: %+v", tu.Subagents)
	}
	e.subTool("s1", "legacy", "sub1", "toolu_r", PreToolUse)
	e.repo.Write("r.txt", "r\n", 0o644)
	e.subTool("s1", "legacy", "sub1", "toolu_r", PostToolUse)
	if ev := lastEvent(t, e, "r.txt"); ev != launched || launched == 0 {
		t.Errorf("r.txt credited to %d, want sub1's launching turn %d", ev, launched)
	}
}

// Whether a stopped subagent's launching message records its prompt's
// ID is looked up once and saved on its record: past
// MaxStoppedSubagents, prompts and turns' ends that evict nothing new
// read the thread's events no more (#97).
func TestLegacySubagentLookedUpOnce(t *testing.T) {
	keepStops(t, 1, 0)
	reads := 0
	oldRead := readPromptIDs
	readPromptIDs = func(eng *engine.Engine, thread string) (map[int64]string, error) {
		reads++
		return oldRead(eng, thread)
	}
	t.Cleanup(func() { readPromptIDs = oldRead })
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.launch("s1", "p1", "sub1")
	tu := e.turn(thread)
	sa := tu.Subagents["sub1"]
	sa.PromptID = "legacy"
	tu.Subagents["sub1"] = sa
	err := e.eng.Store().WithLocks(context.Background(), func() ([]store.LockKey, error) { return e.eng.ThreadLocks(thread) },
		func(held *store.Locks) error { return e.eng.SaveTurnHeld(held, thread, tu) })
	if err != nil {
		t.Fatal(err)
	}
	e.subStop("s1", "sub1", "ONE")
	e.launch("s1", "p2", "sub2")
	e.subStop("s1", "sub2", "TWO")
	// sub3's prompt finds two stops: both looked up, in one read.
	e.launch("s1", "p3", "sub3")
	if reads != 1 {
		t.Errorf("%d reads of the events for sub1 and sub2, want 1", reads)
	}
	tu = e.turn(thread)
	if sa := tu.Subagents["sub1"]; !sa.Legacy || sa.LegacyChecked != sa.Event {
		t.Errorf("sub1: %+v", sa)
	}
	if sa := tu.Subagents["sub2"]; sa.Legacy || sa.LegacyChecked != sa.Event || sa.Event <= 0 {
		t.Errorf("sub2: %+v", sa)
	}
	// sub3's stop: the next prompt looks it up alone, and forgets sub2.
	e.subStop("s1", "sub3", "THREE")
	reads = 0
	e.prompt("s1", "unrelated")
	if reads != 1 {
		t.Errorf("%d reads of the events for sub3, want 1", reads)
	}
	tu = e.turn(thread)
	if _, ok := tu.Subagents["sub2"]; ok {
		t.Errorf("sub2 kept: %+v", tu.Subagents)
	}
	if sa := tu.Subagents["sub3"]; sa.Legacy || sa.LegacyChecked != sa.Event {
		t.Errorf("sub3: %+v", sa)
	}
	// Still more stops than are kept (sub1, sub3), but every answer is
	// saved.
	reads = 0
	e.stop("s1", "done")
	for range 3 {
		e.prompt("s1", "again")
		e.stop("s1", "done")
	}
	if reads != 0 {
		t.Errorf("%d reads of the events with every answer saved, want 0", reads)
	}
	if _, ok := e.turn(thread).Subagents["sub1"]; !ok {
		t.Errorf("sub1 forgotten")
	}
}

// keepStops sets, for the test, how many stops a thread keeps and how
// long a stop is kept whatever their number.
func keepStops(t *testing.T, n int, grace time.Duration) {
	oldMax, oldGrace := engine.MaxStoppedSubagents, engine.StopGrace
	engine.MaxStoppedSubagents, engine.StopGrace = n, grace
	t.Cleanup(func() { engine.MaxStoppedSubagents, engine.StopGrace = oldMax, oldGrace })
}
