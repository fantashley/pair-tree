package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/proc"
	"github.com/fantashley/pair-tree/internal/store"
)

// Agent is the agent name Claude Code's sessions, edits and messages
// are recorded under.
const Agent = "claude-code"

// Claude Code's hook event names.
const (
	SessionStart       = "SessionStart"
	UserPromptSubmit   = "UserPromptSubmit"
	PreToolUse         = "PreToolUse"
	PostToolUse        = "PostToolUse"
	PostToolUseFailure = "PostToolUseFailure"
	Stop               = "Stop"
	SessionEnd         = "SessionEnd"
	PermissionDenied   = "PermissionDenied"
	SubagentStart      = "SubagentStart"
	SubagentStop       = "SubagentStop"
)

// AgentTools are the names of the tool that launches a subagent.
var AgentTools = map[string]bool{"Agent": true, "Task": true}

// ResumeTool is the tool that sends a stopped subagent a message,
// resuming it.
const ResumeTool = "SendMessage"

// ClaudeCode is the claude-code adapter: Claude Code's process is found
// among the hook's ancestors, any new session from it takes over the
// lease of the one it ran before, and SessionEnd, which Claude Code
// gives 1.5 seconds, waits a second for its locks.
var ClaudeCode = &Adapter{
	Agent:          Agent,
	Name:           "Claude Code",
	Match:          proc.IsClaudeCode,
	AnyReplacement: true,
	// PreToolUse's additionalContext reaches Claude with the tool
	// allowed.
	EditNotes: true,
	Waits:     map[string]time.Duration{EventSessionEnd: time.Second},
	// Windows opened before windows said whether they launch subagents.
	LegacyLauncher: func(w engine.Window) bool { return AgentTools[w.Tool] },
}

// Input is the JSON a Claude Code hook reads on stdin. Fields an event
// doesn't have are empty; unknown fields are ignored.
type Input struct {
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	Cwd            string `json:"cwd"`
	HookEventName  string `json:"hook_event_name"`
	// PreToolUse, PostToolUse, PostToolUseFailure.
	ToolName  string          `json:"tool_name"`
	ToolUseID string          `json:"tool_use_id"`
	ToolInput json.RawMessage `json:"tool_input"`
	// UserPromptSubmit.
	Prompt string `json:"prompt"`
	// SessionStart: startup, resume, clear, compact or fork.
	Source string `json:"source"`
	// Stop: Claude's final reply, if Claude Code sends it.
	LastAssistantMessage *string `json:"last_assistant_message"`
	// Stop, SubagentStop: the session's background tasks still running
	// (BackgroundTask), if Claude Code sends them; kept raw, so a shape
	// Pairtree doesn't know is ignored rather than failing the hook.
	BackgroundTasks json.RawMessage `json:"background_tasks"`
	// SessionEnd.
	Reason string `json:"reason"`
	// Set when the hook runs inside a subagent, and for SubagentStart
	// and SubagentStop: the subagent's ID and type.
	AgentID   string `json:"agent_id"`
	AgentType string `json:"agent_type"`
	// The ID of the prompt whose turn the hook runs in; a subagent's
	// hooks carry the ID of the prompt that launched it.
	PromptID string `json:"prompt_id"`
	// PostToolUse: the tool's result. The Agent tool's says whether it
	// launched a background subagent (AgentLaunch).
	ToolResponse json.RawMessage `json:"tool_response"`
	// SubagentStop: the subagent's transcript.
	AgentTranscriptPath string `json:"agent_transcript_path"`
}

// AgentLaunch is the part of the Agent tool's tool_response that says
// which subagent it launched, and whether in the background
// ("async_launched").
type AgentLaunch struct {
	Status  string `json:"status"`
	AgentID string `json:"agentId"`
	IsAsync bool   `json:"isAsync"`
}

// BackgroundTask is one entry of Stop's background_tasks: a background
// task of the session (a subagent, a shell command) still running. As
// Claude Code 2.1.337 sends it: {id, type ("subagent", "shell"), status
// ("running"), description, and agent_type or command}; a subagent's id
// is its agent_id. It lists the main agent's tasks, not those a
// subagent launched.
type BackgroundTask struct {
	ID   *string `json:"id"`
	Type string  `json:"type"`
}

// runningSubagents reads Stop's background_tasks: the IDs of the tasks
// it lists that may be subagents (every task's but those of another
// type, whatever their status: a task listed isn't known to have
// ended), or nil when the field is missing or not as expected (not a
// list, an entry without an ID), so that nothing is concluded from it.
func runningSubagents(raw json.RawMessage) *[]string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var tasks []BackgroundTask
	if json.Unmarshal(raw, &tasks) != nil {
		return nil
	}
	ids := []string{}
	for _, t := range tasks {
		if t.ID == nil || *t.ID == "" {
			return nil
		}
		if t.Type != "" && t.Type != "subagent" {
			continue
		}
		ids = append(ids, *t.ID)
	}
	return &ids
}

// Output is the JSON a hook prints on stdout, when it has something to
// say.
type Output struct {
	// SystemMessage is a warning Claude Code shows the user.
	SystemMessage      string    `json:"systemMessage,omitempty"`
	HookSpecificOutput *Specific `json:"hookSpecificOutput,omitempty"`
}

// Specific is an event's own output.
type Specific struct {
	HookEventName string `json:"hookEventName"`
	// PreToolUse: "deny" blocks the tool; the reason is shown to Claude.
	PermissionDecision       string `json:"permissionDecision,omitempty"`
	PermissionDecisionReason string `json:"permissionDecisionReason,omitempty"`
	// SessionStart: text added to Claude's context.
	AdditionalContext string `json:"additionalContext,omitempty"`
}

// AgentProcess finds the Claude Code process that runs this hook:
// $PAIRTREE_AGENT_PID if it is set, else the nearest ancestor process
// that is the Claude Code executable. It returns nil if there is none.
func AgentProcess() *proc.Process { return agentProcess(proc.IsClaudeCode) }

// Run handles one Claude Code hook: it reads the hook's JSON from stdin,
// translates it into a contract event (ClaudeCodeEvent), runs the hook
// core on it, and prints JSON on stdout if it has something to tell
// Claude Code. It returns the exit code, which is always 0: problems are
// reported on stderr.
func Run(ctx context.Context, eng *engine.Engine, stdin io.Reader, stdout, stderr io.Writer, opts Options) int {
	warn := func(format string, args ...any) {
		fmt.Fprintf(stderr, "pair-tree: warning: "+format+"\n", args...)
	}
	defer func() {
		if r := recover(); r != nil {
			warn("internal error: %v", r)
		}
	}()
	data, err := io.ReadAll(stdin)
	if err != nil {
		warn("reading the hook input: %v", err)
		return 0
	}
	record(data, warn)
	var in Input
	if err := json.Unmarshal(data, &in); err != nil {
		warn("reading the hook input: %v", err)
		return 0
	}
	if err := store.CheckID(in.SessionID); err != nil {
		warn("%s: session_id: %v", in.HookEventName, err)
		return 0
	}
	ev := ClaudeCodeEvent(&in)
	if ev == nil {
		return 0
	}
	res, err := ClaudeCode.handle(ctx, eng, ev, opts, stderr)
	if err != nil {
		warn("%s: %v", in.HookEventName, err)
	}
	out := claudeCodeOutput(in.HookEventName, res)
	if out.SystemMessage != "" || out.HookSpecificOutput != nil {
		if err := json.NewEncoder(stdout).Encode(out); err != nil {
			warn("writing the hook output: %v", err)
		}
	}
	return 0
}

// claudeCodeOutput writes a result in Claude Code's channels: a denial
// as PreToolUse's permission decision, context as additionalContext, a
// warning as systemMessage.
func claudeCodeOutput(hook string, res Result) Output {
	out := Output{SystemMessage: res.Warning}
	switch {
	case res.Deny != "":
		out.HookSpecificOutput = &Specific{HookEventName: PreToolUse, PermissionDecision: "deny", PermissionDecisionReason: res.Deny}
	case res.Context != "":
		out.HookSpecificOutput = &Specific{HookEventName: hook, AdditionalContext: res.Context}
	}
	return out
}

// ClaudeCodeEvent translates a Claude Code hook's input into a contract
// event, or returns nil for a hook Pairtree doesn't handle. See
// docs/DESIGN.md, "Claude Code integration".
func ClaudeCodeEvent(in *Input) *Event {
	ev := &Event{V: ContractVersion, Agent: Agent, Session: in.SessionID, Cwd: in.Cwd, Turn: in.PromptID, Subagent: in.AgentID}
	switch in.HookEventName {
	case SessionStart:
		ev.Event, ev.Source, ev.Transcript = EventSessionStart, in.Source, in.TranscriptPath
	case UserPromptSubmit:
		ev.Event, ev.Text = EventPrompt, in.Prompt
		if n := ParseTaskNotification(in.Prompt); n != nil {
			ev.Event, ev.OpensTurn = EventNotification, true
			ev.Task, ev.Status, ev.Summary = n.TaskID, n.Status, n.Summary
			// Claude Code notifies about a subagent each time it stops.
			ev.Stopped = true
		} else if hb := ParseHandback(in.Prompt); hb != nil {
			ev.Event, ev.OpensTurn = EventNotification, true
			ev.Task, ev.Handback, ev.Stopped, ev.Report = hb.AgentID, true, true, hb.Report
		}
	case PreToolUse:
		ev.Event, ev.Call, ev.Tool, ev.LaunchesSubagents = EventToolStart, in.ToolUseID, in.ToolName, AgentTools[in.ToolName]
		ev.Paths, ev.Scoped = claudeCodePaths(in)
		ev.lines = claudeCodeLines(in, ev.Paths)
	case PostToolUse, PostToolUseFailure, PermissionDenied:
		ev.Event, ev.Call, ev.Tool = EventToolEnd, in.ToolUseID, in.ToolName
		ev.Paths, ev.Scoped = claudeCodePaths(in)
		switch in.HookEventName {
		case PostToolUse:
			ev.Outcome = OutcomeCompleted
			ev.Launched = agentLaunched(in)
		case PostToolUseFailure:
			ev.Outcome = OutcomeFailed
		default:
			ev.Outcome = OutcomeSkipped
		}
	case SubagentStart:
		ev.Event, ev.Type = EventSubagentStart, in.AgentType
	case SubagentStop:
		ev.Event, ev.Type = EventSubagentEnd, in.AgentType
		if in.LastAssistantMessage != nil {
			ev.Report = *in.LastAssistantMessage
		}
		ev.text = transcriptFallback(ev.Report, in.AgentTranscriptPath, "reading the subagent's report from its transcript")
	case Stop:
		// Claude Code's Stop matches whatever turn the session has open.
		ev.Event, ev.Turn = EventTurnEnd, ""
		if in.LastAssistantMessage != nil {
			ev.Reply = *in.LastAssistantMessage
		}
		ev.text = transcriptFallback(ev.Reply, in.TranscriptPath, "reading the reply from the transcript")
		ev.RunningSubagents = runningSubagents(in.BackgroundTasks)
	case SessionEnd:
		ev.Event, ev.Reason = EventSessionEnd, in.Reason
	default:
		return nil
	}
	return ev
}

// transcriptFallback resolves a reply or report: the text Claude Code
// sent, or, if that is empty, the last assistant text in the transcript.
func transcriptFallback(text, transcript, failure string) func(func(string, ...any)) string {
	return func(warn func(string, ...any)) string {
		if strings.TrimSpace(text) != "" || transcript == "" {
			return text
		}
		t, err := LastAssistantText(transcript)
		if err != nil {
			warn("%s: %v", failure, err)
		}
		return t
	}
}

// agentLaunched reads, from the Agent tool's tool_response, the subagent
// it launched, if it names one; from SendMessage's, the subagent it
// resumed (Claude Code 2.1.351: resumedAgentId), in the background.
func agentLaunched(in *Input) *Launched {
	if in.ToolName == ResumeTool && len(in.ToolResponse) > 0 {
		var r struct {
			ResumedAgentID string `json:"resumedAgentId"`
		}
		if json.Unmarshal(in.ToolResponse, &r) != nil || r.ResumedAgentID == "" {
			return nil
		}
		return &Launched{Subagent: r.ResumedAgentID, Background: true, Resumed: true}
	}
	if !AgentTools[in.ToolName] || len(in.ToolResponse) == 0 {
		return nil
	}
	var l AgentLaunch
	if json.Unmarshal(in.ToolResponse, &l) != nil || l.AgentID == "" {
		return nil
	}
	return &Launched{Subagent: l.AgentID, Background: l.Status == "async_launched" || l.IsAsync}
}

// TaskNotification is a prompt Claude Code submits by itself when a
// background task (a subagent, a shell command, a monitor) finishes or
// reports. The hook's input doesn't mark it: only its text does.
type TaskNotification struct {
	TaskID    string
	ToolUseID string
	Status    string
	Summary   string
}

var concatenated = regexp.MustCompile(`</task-notification>\s*<task-notification>`)

const (
	notificationOpen  = "<task-notification>"
	notificationClose = "</task-notification>"
)

// ParseTaskNotification returns the task notification the prompt is, or
// nil. It matches conservatively: the whole prompt, but for surrounding
// white space, must be one <task-notification> block whose first field
// is the task's ID.
func ParseTaskNotification(prompt string) *TaskNotification {
	p := strings.TrimSpace(prompt)
	if !strings.HasPrefix(p, notificationOpen) || !strings.HasSuffix(p, notificationClose) {
		return nil
	}
	// The free text may hold any text, a closing tag included: what
	// marks a notification is its first field, the task's ID.
	body := p[len(notificationOpen) : len(p)-len(notificationClose)]
	if !strings.HasPrefix(strings.TrimSpace(body), "<task-id>") {
		return nil
	}
	// Each field is a line of its own, <tag>value</tag>, before the
	// free text (a note, a result, a monitor's event) that may span
	// lines and hold tags of its own.
	fields := map[string]string{}
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if line == notificationClose {
			// The block ends among its fields: the prompt holds more
			// than one.
			return nil
		}
		end := strings.Index(line, ">")
		if !strings.HasPrefix(line, "<") || end < 0 {
			break
		}
		tag := line[1:end]
		if !strings.HasSuffix(line, "</"+tag+">") || len(line) < 2*len(tag)+5 {
			break
		}
		if _, seen := fields[tag]; !seen {
			fields[tag] = strings.TrimSpace(line[end+1 : len(line)-len(tag)-3])
		}
	}
	if fields["task-id"] == "" {
		return nil
	}
	// A closing tag followed, but for white space, by an opening one
	// means the prompt holds more than one block (a closing tag quoted
	// inside a result alone doesn't).
	if concatenated.MatchString(body) {
		return nil
	}
	return &TaskNotification{TaskID: fields["task-id"], ToolUseID: fields["tool-use-id"],
		Status: fields["status"], Summary: fields["summary"]}
}

// handbackOpen is how a subagent hand-back's first line starts, and
// handbackFrame how the line that frames its report does.
const (
	handbackOpen  = `<agent-message from="`
	handbackClose = "</agent-message>"
	handbackFrame = "[Subagent hand-back]"
)

// Handback is a subagent's hand-back of its final report: the subagent
// and the report (its lines unindented).
type Handback struct {
	AgentID string
	Report  string
}

// ParseHandback returns the hand-back the prompt is, or nil: a prompt Claude Code submits by itself when a background subagent
// hands its final report back to the session. Like a task notification,
// the hook's input doesn't mark it. It matches conservatively: the whole
// prompt, but for surrounding white space, must be one
// <agent-message from="ID"> block, its lines at column zero none but
// its tags, Claude Code's notes and its frame line (Claude Code indents
// every line of the report), the frame among them.
func ParseHandback(prompt string) *Handback {
	p := strings.TrimSpace(prompt)
	first, rest, ok := strings.Cut(p, "\n")
	if !ok || !strings.HasPrefix(first, handbackOpen) || !strings.HasSuffix(first, `">`) ||
		!strings.HasSuffix(rest, "\n"+handbackClose) {
		return nil
	}
	id := strings.TrimSuffix(strings.TrimPrefix(first, handbackOpen), `">`)
	if store.CheckID(id) != nil {
		return nil
	}
	framed := false
	var report []string
	for _, line := range strings.Split(strings.TrimSuffix(rest, handbackClose), "\n") {
		switch {
		case strings.HasPrefix(line, handbackFrame):
			framed, report = true, nil
			continue
		case framed && line != "" && !strings.HasPrefix(line, " "):
			// A line at column zero after the frame: not the report
			// (another block, or text after it).
			return nil
		case strings.HasPrefix(line, "<agent-message") || line == handbackClose:
			return nil
		}
		if framed {
			report = append(report, strings.TrimPrefix(line, "  "))
		}
	}
	if !framed {
		return nil
	}
	return &Handback{AgentID: id, Report: strings.TrimSpace(strings.Join(report, "\n"))}
}

// claudeCodeWriters are the tools that write only the file their input
// names, in the field named; claudeCodeReaders write nothing.
var (
	claudeCodeWriters = map[string]string{
		"Write": "file_path", "Edit": "file_path", "MultiEdit": "file_path", "NotebookEdit": "notebook_path",
	}
	claudeCodeReaders = map[string]bool{
		"Read": true, "Glob": true, "Grep": true, "LS": true, "WebFetch": true, "WebSearch": true, "TodoWrite": true,
	}
)

// claudeCodePaths returns the files a tool writes and whether it writes
// only those (see docs/DESIGN.md, "Guest checkouts").
func claudeCodePaths(in *Input) ([]string, bool) {
	if claudeCodeReaders[in.ToolName] {
		return nil, true
	}
	field, ok := claudeCodeWriters[in.ToolName]
	if !ok {
		return nil, false
	}
	var input map[string]json.RawMessage
	if err := json.Unmarshal(in.ToolInput, &input); err != nil {
		return nil, false
	}
	var path string
	if err := json.Unmarshal(input[field], &path); err != nil || path == "" {
		return nil, false
	}
	return []string{absPath(in.Cwd, path)}, true
}

// claudeCodeLines returns what finds the lines of the file an Edit or
// a MultiEdit is about to change: those its old strings are on now.
// It finds none when the file can't be read, holds none of them, or
// holds too many to name: the tool may change it anywhere. nil for any
// other tool.
func claudeCodeLines(in *Input, paths []string) func(string) []LineRange {
	if len(paths) != 1 || in.ToolName != "Edit" && in.ToolName != "MultiEdit" {
		return nil
	}
	return func(file string) []LineRange {
		if real, ok := realFile(paths[0]); !ok || real != file {
			return nil
		}
		var input struct {
			textEdit
			Edits []textEdit `json:"edits"`
		}
		if err := json.Unmarshal(in.ToolInput, &input); err != nil {
			return nil
		}
		content, ok := readForLines(file)
		if !ok {
			return nil
		}
		edits := []textEdit{input.textEdit}
		if in.ToolName == "MultiEdit" {
			edits = input.Edits
		}
		return editLines(file, content, edits)
	}
}

// absPath makes path absolute against dir.
func absPath(dir, path string) string {
	if filepath.IsAbs(path) || dir == "" {
		return filepath.Clean(path)
	}
	return filepath.Join(dir, path)
}

// textEdit is one replacement of an Edit or MultiEdit tool.
type textEdit struct {
	Old string `json:"old_string"`
	New string `json:"new_string"`
	All bool   `json:"replace_all"`
}

// editLines returns the lines of content (the file at path as it is)
// that edits change, applied in turn as the tool applies them: each to
// the text the ones before it left. Every edit's lines are told, or
// none (nil): an edit whose text is empty or not found, or whose match
// isn't wholly text of the file as it is (an earlier edit wrote it,
// joined it or took part of it), leaves the whole file to look at.
func editLines(path, content string, edits []textEdit) []LineRange {
	// seg is a stretch of the working text copied from content.
	type seg struct{ cur, orig, n int }
	cur, segs := content, []seg{{0, 0, len(content)}}
	var lines []LineRange
	for j, e := range edits {
		if e.Old == "" {
			return nil
		}
		var at []int // where in cur the edit replaces
		for from := 0; ; {
			i := strings.Index(cur[from:], e.Old)
			if i < 0 {
				break
			}
			if len(lines)+len(at) == maxLineRanges {
				return nil // more places than a note tells
			}
			at = append(at, from+i)
			if !e.All {
				break
			}
			from += i + len(e.Old)
		}
		if len(at) == 0 {
			return nil
		}
		n := strings.Count(strings.TrimSuffix(e.Old, "\n"), "\n")
		for _, p := range at {
			k := slices.IndexFunc(segs, func(s seg) bool { return s.cur <= p && p+len(e.Old) <= s.cur+s.n })
			if k < 0 {
				return nil
			}
			o := segs[k].orig + p - segs[k].cur
			line := 1 + strings.Count(content[:o], "\n")
			lines = append(lines, LineRange{Path: path, Start: line, End: line + n})
		}
		if j == len(edits)-1 {
			break // nothing after it needs the text it leaves
		}
		// The text it leaves is kept no larger than a file read for its
		// lines may be.
		if len(cur)+len(at)*(len(e.New)-len(e.Old)) > maxLinesFile {
			return nil
		}
		// Apply it: the stretches around each match stay the file's,
		// moved by what the matches before them changed in length.
		var next []seg
		for _, s := range segs {
			shift, start := 0, s.cur
			for _, p := range at {
				if p+len(e.Old) <= start {
					shift += len(e.New) - len(e.Old)
				}
			}
			end := s.cur + s.n
			for _, p := range at {
				q := p + len(e.Old)
				if q <= start || p >= end {
					continue
				}
				if p > start {
					next = append(next, seg{start + shift, s.orig + start - s.cur, p - start})
				}
				shift += len(e.New) - len(e.Old)
				start = max(start, q)
			}
			if start < end {
				next = append(next, seg{start + shift, s.orig + start - s.cur, end - start})
			}
		}
		segs = next
		if e.All {
			cur = strings.ReplaceAll(cur, e.Old, e.New)
		} else {
			cur = strings.Replace(cur, e.Old, e.New, 1)
		}
	}
	return lines
}
