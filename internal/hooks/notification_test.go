package hooks

import (
	"fmt"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
)

func TestParseTaskNotification(t *testing.T) {
	const shell = "<task-notification>\n<task-id>bswqedxd6</task-id>\n<tool-use-id>toolu_01NB</tool-use-id>\n" +
		"<output-file>/tmp/x/tasks/bswqedxd6.output</output-file>\n<status>completed</status>\n" +
		"<summary>Background command \"Run sleep 3\" completed (exit code 0)</summary>\n</task-notification>"
	n := ParseTaskNotification("\n" + shell + "\n")
	if n == nil || n.TaskID != "bswqedxd6" || n.ToolUseID != "toolu_01NB" || n.Status != "completed" ||
		n.Summary != `Background command "Run sleep 3" completed (exit code 0)` {
		t.Errorf("shell notification: %+v", n)
	}
	// A monitor's event has no status, and free text after the fields.
	monitor := "<task-notification>\n<task-id>bomrl8ak9</task-id>\n<summary>Monitor event: \"verdicts\"</summary>\n" +
		"<event>VERDICT <status>x</status></event>\n</task-notification>"
	// A result may quote a closing tag.
	agent := "<task-notification>\n<task-id>a1</task-id>\n<status>completed</status>\n" +
		"<result>it printed </task-notification> once</result>\n</task-notification>"
	if n := ParseTaskNotification(agent); n == nil || n.TaskID != "a1" {
		t.Errorf("notification quoting its closing tag: %+v", n)
	}
	if n := ParseTaskNotification(monitor); n == nil || n.TaskID != "bomrl8ak9" || n.Status != "" {
		t.Errorf("monitor notification: %+v", n)
	}
	for _, p := range []string{
		"",
		"please read this: " + shell,
		shell + " and then fix it",
		"<task-notification>\n<summary>x</summary>\n<task-id>a</task-id>\n</task-notification>",
		"<task-notification>\n<status>completed</status>\n</task-notification>",
		"<task-notification><task-id>a\nb</task-id></task-notification>",
		"<task-notification>",
	} {
		if n := ParseTaskNotification(p); n != nil {
			t.Errorf("%q parsed as %+v", p, n)
		}
	}
}

// TestRecordedBackgroundCommand replays the hooks of a session (Claude
// Code 2.1.337) whose turn ran a shell command in the background; its
// notification arrived as a prompt, and the agent wrote a file in
// response. The notification is recorded as a system message, not as
// the person's, and still opens the turn the file is credited to.
func TestRecordedBackgroundCommand(t *testing.T) {
	e := newEnv(t)
	e.repo.Git("config", "user.name", "Test Author")
	ins := payloads(t, "background-command.jsonl", e.repo.Dir)
	var notification string
	e.replay(ins, func(i int, in map[string]any) {
		if p, ok := in["prompt"].(string); ok && strings.HasPrefix(p, "<task-notification>") {
			notification = p
			// The person edited while the command ran: theirs, credited
			// to no turn.
			e.repo.Write("p.txt", "p\n", 0o644)
		}
	})
	thread := e.owner()
	var users, systems []engine.Event
	for _, ev := range e.events(thread) {
		switch {
		case ev.Kind != engine.EventMessage:
		case ev.Role == engine.RoleUser:
			users = append(users, ev)
		case ev.Role == engine.RoleSystem:
			systems = append(systems, ev)
		}
	}
	if len(users) != 1 || !strings.HasPrefix(users[0].Text, "Use the Bash tool") {
		t.Errorf("user messages %+v", users)
	}
	if len(systems) != 1 || systems[0].Text != notification || systems[0].Author != Agent {
		t.Fatalf("system messages %+v", systems)
	}
	if ev := lastEvent(t, e, "note.txt"); ev != systems[0].Seq {
		t.Errorf("note.txt credited to %d, want the notification's turn %d", ev, systems[0].Seq)
	}
	if a := e.author("note.txt"); a != agentAuthor {
		t.Errorf("note.txt by %+v", a)
	}
	if ev := lastEvent(t, e, "p.txt"); ev != 0 {
		t.Errorf("p.txt credited to %d, want none", ev)
	}
	if a := e.author("p.txt"); a != personAuthor {
		t.Errorf("p.txt by %+v", a)
	}
	if th, _ := e.eng.Thread(thread); strings.Contains(th.Title, "task-notification") {
		t.Errorf("title %q", th.Title)
	}
}

// A notification about a background subagent whose report the thread
// already records is a short note naming the report's event.
func TestSubagentNotificationNote(t *testing.T) {
	e := newEnv(t)
	ins := payloads(t, "subagent-background.jsonl", e.repo.Dir)
	e.replay(ins, nil)
	thread := e.owner()
	reps := subagentReports(e, thread)
	if len(reps) != 1 {
		t.Fatalf("reports %+v", reps)
	}
	evs := e.events(thread)
	var note *engine.Event
	for i, ev := range evs {
		if ev.Role == engine.RoleUser && strings.Contains(ev.Text, "task-notification") {
			t.Errorf("notification recorded as the person's: %+v", ev)
		}
		if ev.Role == engine.RoleSystem {
			note = &evs[i]
		}
	}
	want := fmt.Sprintf("Task notification for task ad67b5b2c8a0bcc5b (completed). Its report is event %d.", reps[0].Seq)
	if note == nil || note.Text != want || note.Seq <= reps[0].Seq {
		t.Fatalf("note %+v, want %q", note, want)
	}
	// The reply to it closes the turn it opened.
	last := evs[len(evs)-1]
	if last.Role != engine.RoleAgent || last.Seq != note.Seq+1 {
		t.Errorf("reply %+v", last)
	}
}
