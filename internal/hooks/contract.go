package hooks

import (
	_ "embed"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/fantashley/pair-tree/internal/store"
)

// ContractVersion is the version of the agent integration contract
// (Event.V) this Pairtree reads. See docs/DESIGN.md, "Agent
// integrations".
const ContractVersion = 1

// The contract's events.
const (
	EventSessionStart  = "session.start"
	EventSessionEnd    = "session.end"
	EventPrompt        = "prompt"
	EventNotification  = "notification"
	EventToolStart     = "tool.start"
	EventToolEnd       = "tool.end"
	EventTurnEnd       = "turn.end"
	EventTurnAborted   = "turn.aborted"
	EventSubagentStart = "subagent.start"
	EventSubagentEnd   = "subagent.end"
)

// A tool.end's outcomes.
const (
	OutcomeCompleted = "completed"
	OutcomeFailed    = "failed"
	OutcomeSkipped   = "skipped"
	OutcomeUnknown   = "unknown"
)

// A tool's actors.
const (
	ActorAgent = "agent"
	ActorHuman = "human"
)

// Event is one event of the agent integration contract: what an
// integration reports of an agent's lifecycle. The first fields are
// common to every event; the others belong to the events their comments
// name. See docs/DESIGN.md, "Events".
type Event struct {
	// V is the contract's version, ContractVersion.
	V       int    `json:"v"`
	Event   string `json:"event"`
	Agent   string `json:"agent"`
	Session string `json:"session"`
	Cwd     string `json:"cwd"`
	// PID is the agent's process, if the integration knows it.
	PID int `json:"pid,omitempty"`
	// Turn is the agent's ID of the prompt the event's turn answers.
	Turn string `json:"turn,omitempty"`
	// Subagent is the subagent the event comes from, or is about.
	Subagent string `json:"subagent,omitempty"`
	// Model is the model behind the event.
	Model string `json:"model,omitempty"`

	// session.start: startup, resume, clear, compact, new, fork or
	// reload, and the agent's transcript file.
	Source     string `json:"source,omitempty"`
	Transcript string `json:"transcript,omitempty"`
	// session.start: another session ID of the same agent that this new
	// session ID continues (the same conversation under a new ID, never
	// a fork). See docs/DESIGN.md, "New conversations".
	Continues string `json:"continues,omitempty"`
	// session.end, turn.aborted.
	Reason string `json:"reason,omitempty"`
	// prompt, notification.
	Text string `json:"text,omitempty"`
	// notification: the background task it is about, its status and
	// summary, and whether it opens a turn like a prompt. Handback says
	// the text is the final report of the subagent Task names, handed
	// back to its session; Stopped (below) that the task has stopped.
	Task      string `json:"task,omitempty"`
	Status    string `json:"status,omitempty"`
	Summary   string `json:"summary,omitempty"`
	OpensTurn bool   `json:"opens_turn,omitempty"`
	Handback  bool   `json:"handback,omitempty"`
	// tool.start, tool.end.
	Call              string    `json:"call,omitempty"`
	Tool              string    `json:"tool,omitempty"`
	ParentCall        string    `json:"parent_call,omitempty"`
	Actor             string    `json:"actor,omitempty"`
	LaunchesSubagents bool      `json:"launches_subagents,omitempty"`
	Outcome           string    `json:"outcome,omitempty"`
	Launched          *Launched `json:"launched,omitempty"`
	// Paths are the files the tool writes (absolute, or relative to
	// Cwd), and Scoped says it writes nothing else: they decide the
	// checkouts it may write in as a guest (docs/DESIGN.md, "Guest
	// checkouts").
	Paths  []string `json:"paths,omitempty"`
	Scoped bool     `json:"scoped,omitempty"`
	// tool.start: EditNotes says the integration gives the result's
	// context to the model without denying the tool, and so asks for an
	// edit note; Lines are the lines of Paths' files, as they are now,
	// that the tool changes (a path with none: any of its lines). See
	// docs/DESIGN.md, "Edit notes".
	EditNotes bool        `json:"edit_notes,omitempty"`
	Lines     []LineRange `json:"lines,omitempty"`
	// turn.end.
	Reply string `json:"reply,omitempty"`
	// turn.end: the session's background subagents the agent says still
	// run, when it says (nil: it doesn't; empty: none does). A running
	// background subagent the session's main agent launched that isn't
	// among them has ended.
	RunningSubagents *[]string `json:"running_subagents,omitempty"`
	// turn.aborted: the agent says the turn's tools have stopped, or
	// (Running) that they keep running. notification with Stopped: the
	// task it names has stopped (a subagent of the session is marked
	// stopped). turn.end with Running: the agent
	// says tools of the turn run on in the background past its end;
	// tool.end with Running: what the tool started runs on after it
	// returned.
	Stopped bool `json:"stopped,omitempty"`
	Running bool `json:"running,omitempty"`
	// subagent.start, subagent.end; Report also a handback
	// notification's report (its text without the agent's framing).
	Type       string `json:"type,omitempty"`
	Background bool   `json:"background,omitempty"`
	LaunchCall string `json:"launch_call,omitempty"`
	Report     string `json:"report,omitempty"`

	// text, if set, resolves Reply (turn.end) or Report (subagent.end)
	// under the thread's locks instead: an adapter's fallback, such as
	// reading the agent's transcript, which warn reports failures of.
	text func(warn func(format string, args ...any)) string
	// lines, if set, finds Lines for one file (its path, symlinks
	// resolved) when they are wanted: an adapter's reading of the file,
	// which must not cost a tool.start that gives no edit note
	// anything. nil from it: the tool may change the file anywhere.
	lines func(file string) []LineRange
}

// LineRange is the lines Start to End (from 1, inclusive) of the file
// at Path (absolute, or relative to the event's Cwd).
type LineRange struct {
	Path  string `json:"path"`
	Start int    `json:"start"`
	End   int    `json:"end"`
}

// maxLineRanges is the most line ranges a tool.start may name.
const maxLineRanges = 256

// Launched is a tool.end's report of the subagent its tool launched.
type Launched struct {
	Subagent string `json:"subagent"`
	// Background says it runs in the background; false, that it ran in
	// the foreground and has finished.
	Background bool `json:"background"`
	// Resumed says the tool resumed a subagent that had stopped rather
	// than launching one (with Background): see docs/DESIGN.md,
	// "Subagents", on resumed subagents.
	Resumed bool `json:"resumed,omitempty"`
}

// Result is the hook core's answer to an event, empty when there is
// nothing to say. See docs/DESIGN.md, "Results".
type Result struct {
	// Deny denies a tool.start's tool, with this reason.
	Deny string `json:"deny,omitempty"`
	// Context is text for the agent's context.
	Context string `json:"context,omitempty"`
	// Warning is text for the person.
	Warning string `json:"warning,omitempty"`
}

// Empty reports whether the result says nothing.
func (r Result) Empty() bool { return r == Result{} }

var events = map[string]bool{
	EventSessionStart: true, EventSessionEnd: true, EventPrompt: true, EventNotification: true,
	EventToolStart: true, EventToolEnd: true, EventTurnEnd: true, EventTurnAborted: true,
	EventSubagentStart: true, EventSubagentEnd: true,
}

// errVersion is wrapped by Validate's error for another contract
// version.
var errVersion = errors.New("unsupported contract version")

// Validate checks the event's common fields and the fields its event
// needs.
func (ev *Event) Validate() error {
	if ev.V != ContractVersion {
		return fmt.Errorf("%w %d (this pair-tree reads version %d); nothing recorded", errVersion, ev.V, ContractVersion)
	}
	if !events[ev.Event] {
		return fmt.Errorf("unknown event %q", ev.Event)
	}
	if err := store.CheckObjectID(ev.Agent); err != nil {
		return fmt.Errorf("agent: %w", err)
	}
	if err := store.CheckID(ev.Session); err != nil {
		return fmt.Errorf("session: %w", err)
	}
	if ev.PID < 0 {
		return fmt.Errorf("pid %d", ev.PID)
	}
	switch ev.Actor {
	case "", ActorAgent, ActorHuman:
	default:
		return fmt.Errorf("actor %q: agent or human", ev.Actor)
	}
	if ev.Stopped && ev.Running {
		return fmt.Errorf("turn.aborted: stopped and running both set")
	}
	if ev.Continues != "" {
		if ev.Event != EventSessionStart {
			return fmt.Errorf("%s: continues is for session.start", ev.Event)
		}
		if err := store.CheckID(ev.Continues); err != nil {
			return fmt.Errorf("continues: %w", err)
		}
	}
	if ev.Handback && (ev.Event != EventNotification || ev.Task == "") {
		return fmt.Errorf("handback is for a notification that names its task")
	}
	if ev.RunningSubagents != nil && ev.Event != EventTurnEnd {
		return fmt.Errorf("%s: running_subagents is for turn.end", ev.Event)
	}
	if ev.RunningSubagents != nil && slices.Contains(*ev.RunningSubagents, "") {
		return fmt.Errorf("running_subagents: an empty subagent ID")
	}
	for _, p := range ev.Paths {
		if p == "" || !filepath.IsAbs(p) && !filepath.IsAbs(ev.Cwd) {
			return fmt.Errorf("paths: %q isn't absolute, and cwd isn't either", p)
		}
	}
	if (len(ev.Paths) > 0 || ev.Scoped) && ev.Event != EventToolStart && ev.Event != EventToolEnd {
		return fmt.Errorf("%s: paths and scoped are for tool.start and tool.end", ev.Event)
	}
	if (ev.EditNotes || len(ev.Lines) > 0) && ev.Event != EventToolStart {
		return fmt.Errorf("%s: edit_notes and lines are for tool.start", ev.Event)
	}
	if len(ev.Lines) > maxLineRanges {
		return fmt.Errorf("lines: %d ranges, more than %d", len(ev.Lines), maxLineRanges)
	}
	for _, l := range ev.Lines {
		if l.Path == "" || !filepath.IsAbs(l.Path) && !filepath.IsAbs(ev.Cwd) {
			return fmt.Errorf("lines: %q isn't absolute, and cwd isn't either", l.Path)
		}
		if l.Start < 1 || l.End < l.Start {
			return fmt.Errorf("lines: %d to %d of %q isn't a range of lines", l.Start, l.End, l.Path)
		}
	}
	switch ev.Event {
	case EventToolEnd:
		switch ev.Outcome {
		case OutcomeCompleted, OutcomeFailed, OutcomeSkipped, OutcomeUnknown:
		default:
			return fmt.Errorf("tool.end outcome %q: completed, failed, skipped or unknown", ev.Outcome)
		}
	}
	if l := ev.Launched; l != nil {
		if ev.Event != EventToolEnd {
			return fmt.Errorf("%s: launched is for tool.end", ev.Event)
		}
		if l.Resumed && !l.Background {
			return fmt.Errorf("tool.end: a resumed subagent runs in the background")
		}
	}
	return nil
}

// human reports whether the event is about the person's own tool.
func (ev *Event) human() bool { return ev.Actor == ActorHuman }

// resolvedText returns Reply or Report, or what the adapter's fallback
// resolves them to.
func (ev *Event) resolvedText(warn func(string, ...any)) string {
	if ev.text != nil {
		return ev.text(warn)
	}
	if ev.Event == EventSubagentEnd {
		return ev.Report
	}
	return ev.Reply
}

// Schema is the JSON Schema of the contract's event and result, as
// `pair-tree hook event --schema` prints it.
//
//go:embed schema.json
var Schema string
