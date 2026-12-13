package web

import (
	"regexp"
	"strings"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/hooks"
)

// A turn is named by its opening message's first line. Two kinds of
// opening aren't a person's words but a prompt the agent submitted
// itself, framed in tags: a subagent's hand-back of its report and a
// background task's notification (see docs/DESIGN.md, "Subagents").
// Their first line is a tag, so they get a title made from what they
// say. Whatever role the event has: history recorded before the hooks
// told them apart holds them as user messages.

// handbackTag and notificationTag match a first line that is such a
// prompt's opening tag: all that is left of one in a title taken from
// its first line (a thread's, by an earlier version).
var handbackTag = regexp.MustCompile(`^<agent-message from="([^"]*)">`)

const notificationTag = "<task-notification>"

// promptTitle is the title of a turn opened by text, cut to n runes:
// its first non-empty line, or, for a hand-back or a task notification,
// what it reports.
func promptTitle(text string, n int) string {
	if t, _ := generatedTitle(text); t != "" {
		return firstLine(t, n)
	}
	return firstLine(text, n)
}

// The labels of the two kinds of prompt an agent submits itself.
const (
	labelHandback     = "Subagent hand-back"
	labelNotification = "Task notification"
)

// generatedTitle returns the title of a hand-back or a task
// notification and its label, or "" for any other text.
func generatedTitle(text string) (title, label string) {
	if !strings.HasPrefix(strings.TrimSpace(text), "<") {
		return "", ""
	}
	if hb := hooks.ParseHandback(text); hb != nil {
		return handbackTitle(hb.AgentID, hb.Report), labelHandback
	}
	if tn := hooks.ParseTaskNotification(text); tn != nil {
		return notificationTitle(tn), labelNotification
	}
	// Not one the hooks take for one, but one all the same: only its
	// opening tag (a title an earlier version took from one), or text
	// from its opening tag to its closing one (more than one block).
	// Anything else that starts with a tag is a person's prompt.
	t := strings.TrimSpace(text)
	if m := handbackTag.FindStringSubmatch(t); m != nil && (m[0] == t || strings.HasPrefix(t, m[0]+"\n") && strings.HasSuffix(t, "\n</agent-message>")) {
		return handbackTitle(m[1], ""), labelHandback
	}
	if t == notificationTag || strings.HasPrefix(t, notificationTag+"\n") && strings.HasSuffix(t, "\n</task-notification>") {
		return "Background task notification", labelNotification
	}
	return "", ""
}

// openingLabel is the label of the message that opens a turn.
func openingLabel(role, text string) string {
	if _, l := generatedTitle(text); l != "" {
		return l
	}
	if role != engine.RoleUser {
		return "Notification"
	}
	return "Prompt"
}

func handbackTitle(id, report string) string {
	t := "Report from subagent " + short(id)
	if l := firstLine(report, 1<<20); l != "" {
		t += ": " + l
	}
	return t
}

func notificationTitle(tn *hooks.TaskNotification) string {
	t := "Background task"
	switch tn.Status {
	case "completed":
		t += " finished"
	case "failed":
		t += " failed"
	case "killed", "stopped", "cancelled", "canceled":
		t += " stopped"
	case "":
		t += " reported"
	default:
		t += " reported (" + tn.Status + ")"
	}
	if tn.Summary != "" {
		return t + ": " + tn.Summary
	}
	return t + ": task " + short(tn.TaskID)
}
