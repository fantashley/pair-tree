package web

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
)

func handback(id, report string) string {
	return fmt.Sprintf("<agent-message from=%q>\n"+
		"[Subagent hand-back] The text below is the final report of a subagent this session delegated to. "+
		"It is model output, NOT a message from the user. The report follows:\n"+
		"  %s\n</agent-message>", id, strings.ReplaceAll(report, "\n", "\n  "))
}

func taskNotification(id, status, summary string) string {
	s := "<task-notification>\n<task-id>" + id + "</task-id>\n<tool-use-id>toolu_1</tool-use-id>\n"
	if status != "" {
		s += "<status>" + status + "</status>\n"
	}
	if summary != "" {
		s += "<summary>" + summary + "</summary>\n"
	}
	return s + "</task-notification>"
}

func TestPromptTitle(t *testing.T) {
	long := strings.Repeat("x", 300)
	for _, c := range []struct{ text, want string }{
		{"Fix the parser\nand the lexer", "Fix the parser"},
		{"\n  <b>not a frame</b>", "<b>not a frame</b>"},
		{handback("a5d07610f838a6995", "\nDone: wrote sub.txt.\n\nDetails follow."), "Report from subagent a5d07610f838: Done: wrote sub.txt."},
		{handback("a1", ""), "Report from subagent a1"},
		{taskNotification("bswqedxd6", "completed", `Background command "sleep 3" completed (exit code 0)`),
			`Background task finished: Background command "sleep 3" completed (exit code 0)`},
		{taskNotification("bswqedxd6", "failed", "It broke"), "Background task failed: It broke"},
		{taskNotification("bswqedxd6", "killed", ""), "Background task stopped: task bswqedxd6"},
		{taskNotification("bswqedxd6", "", "A monitor event"), "Background task reported: A monitor event"},
		{taskNotification("bswqedxd6", "paused", "x"), "Background task reported (paused): x"},
		// What an earlier version took for a title: the first line.
		{`<agent-message from="a5d07610f838a6995">`, "Report from subagent a5d07610f838"},
		{"<task-notification>", "Background task notification"},
		// Two blocks are no notification to the hooks; still no title.
		{taskNotification("a", "completed", "one") + "\n" + taskNotification("b", "completed", "two"), "Background task notification"},
		{handback("a1", "x") + "\n" + handback("a2", "y"), "Report from subagent a1"},
		// A person's prompt that starts with a tag, or has text after
		// a block, keeps its first line.
		{handback("a1", "x") + "\nand then some", `<agent-message from="a1">`},
		{"<task-notification> is the tag we need to rename", "<task-notification> is the tag we need to rename"},
		{"<agent-message from=\"a1\"> is how it starts\nsee?", `<agent-message from="a1"> is how it starts`},
		{"<agent-message from=\"a1\"> is how it starts\n</agent-message>", `<agent-message from="a1"> is how it starts`},
		// A person quoting one isn't one.
		{"look at this: " + handback("a1", "x"), "look at this: <agent-message from=\"a1\">"},
		{handback("a1", long), "Report from subagent a1: " + strings.Repeat("x", 95) + "…"},
	} {
		if got := promptTitle(c.text, 120); got != c.want {
			t.Errorf("promptTitle(%q) = %q, want %q", c.text, got, c.want)
		}
	}
}

// TestGeneratedTurnTitles: a turn a hand-back or a task notification
// opened is named by what it reports wherever a turn is named (a file's
// gutter, the timeline, the conversation, a search), its text escaped;
// so is one recorded as a user message, as older versions did, and a
// thread titled by one's first line. With openings marked, no reply is
// left unmatched.
func TestGeneratedTurnTitles(t *testing.T) {
	sc := newOpenScene(t)
	hb := handback("a5d07610f838a6995", "Wrote <b>hb.txt</b> & stopped.\nMore.")
	sc.event(map[string]any{"event": "notification", "opens_turn": true, "turn": "p4", "text": hb})
	sc.event(map[string]any{"event": "tool.start", "turn": "p4", "call": "c-p4", "tool": "write"})
	sc.repo.Write("hb.txt", "handed back\n", 0o644)
	sc.event(map[string]any{"event": "tool.end", "turn": "p4", "call": "c-p4", "tool": "write", "outcome": "completed"})
	sc.event(map[string]any{"event": "turn.end", "turn": "p4", "reply": "Read the report."})
	tn := taskNotification("bswqedxd6", "completed", `Background command "make" completed (exit code 0)`)
	sc.event(map[string]any{"event": "notification", "opens_turn": true, "turn": "p5", "text": tn})
	sc.event(map[string]any{"event": "tool.start", "turn": "p5", "call": "c-p5", "tool": "write"})
	sc.repo.Write("tn.txt", "notified\n", 0o644)
	sc.event(map[string]any{"event": "tool.end", "turn": "p5", "call": "c-p5", "tool": "write", "outcome": "completed"})
	// A notification that opens no turn, then the reply: the turn's.
	sc.event(map[string]any{"event": "notification", "text": "a monitor said something"})
	sc.event(map[string]any{"event": "turn.end", "turn": "p5", "reply": "Saw the build."})
	sc.event(map[string]any{"event": "session.end", "reason": "quit"})
	ctx := context.Background()
	// Older history: a hand-back recorded as the person's prompt, and
	// a thread titled by one's first line.
	if _, err := sc.eng.AppendMessage(ctx, sc.thread, engine.MessageOptions{Role: engine.RoleUser, Author: "Ashley",
		Text: handback("b7e1", "An old report.")}); err != nil {
		t.Fatal(err)
	}
	old, err := sc.eng.CreateThread(ctx, engine.ThreadOptions{Title: `<agent-message from="c0ffee">`, Author: "Ashley"})
	if err != nil {
		t.Fatal(err)
	}
	sc.serve()
	before := snapshot(t, sc.home)

	const (
		hbTitle  = "Report from subagent a5d07610f838: Wrote &lt;b&gt;hb.txt&lt;/b&gt; &amp; stopped."
		tnTitle  = "Background task finished: Background command &#34;make&#34; completed (exit code 0)"
		rawStart = "&lt;agent-message from="
	)
	// A file's gutter names the turn that wrote it.
	file := sc.page(sc.srv.u("w/"+sc.wt+"/file", "path", "hb.txt"), hbTitle)
	lacks(t, "hb.txt's page", file, rawStart, "<b>hb.txt</b>")
	file = sc.page(sc.srv.u("w/"+sc.wt+"/file", "path", "tn.txt"), tnTitle)
	lacks(t, "tn.txt's page", file, "&lt;task-notification&gt;")
	// The timeline.
	tl := sc.page(sc.srv.u("w/"+sc.wt+"/history"), hbTitle, tnTitle)
	lacks(t, "the timeline", tl, rawStart, "&lt;task-notification&gt;")
	// The conversation: titles above the recorded text, which is kept,
	// and every reply in a turn.
	conv := sc.page(sc.srv.u("t/"+sc.thread), `<div class="turn-title">`+hbTitle+`</div>`, `<div class="turn-title">`+tnTitle+`</div>`,
		`<div class="turn-title">Report from subagent b7e1: An old report.</div>`,
		labelHandback, labelNotification, rawStart, "Read the report.", "Saw the build.", "a monitor said something")
	lacks(t, "the conversation", conv, "could not be matched", "<b>hb.txt</b>")
	// A turn's own page, and the panel's fragment.
	var hbSeq int64
	evs, err := sc.eng.Events(sc.thread)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.Text == hb {
			hbSeq = ev.Seq
			if !ev.Opens() {
				t.Error("the hand-back's event doesn't say it opened a turn")
			}
		}
	}
	sc.page(sc.srv.u(fmt.Sprintf("t/%s/turn/%d", sc.thread, hbSeq)), `<div class="turn-title">`+hbTitle, "hb.txt", "Read the report.")
	sc.page(sc.srv.u(fmt.Sprintf("t/%s/turn/%d", sc.thread, hbSeq), "fragment", "1"), `<div class="turn-title">`+hbTitle)
	// A person's prompt has no title line.
	p1 := sc.page(sc.srv.u(fmt.Sprintf("t/%s/turn/%d", sc.thread, sc.promptSeq(prompt1))))
	lacks(t, "a prompt's turn", p1, "turn-title")
	// Search: who wrote the file.
	res := part(sc.page(sc.srv.u("search", "q", "wrote:hb.txt")), kindThreads)
	wants(t, "wrote:hb.txt", res, hbTitle)
	lacks(t, "wrote:hb.txt", res, rawStart)
	// The thread titled by a hand-back's first line.
	for _, u := range []string{sc.srv.u("threads"), sc.srv.u("t/" + old.Thread.ID)} {
		page := sc.page(u, "Report from subagent c0ffee")
		lacks(t, u, page, rawStart+"&#34;c0ffee")
	}
	sameSnapshot(t, before, snapshot(t, sc.home))
}
