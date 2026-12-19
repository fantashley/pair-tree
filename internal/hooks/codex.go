package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/proc"
	"github.com/fantashley/pair-tree/internal/store"
)

// CodexAgent is the agent name Codex's sessions, edits and messages are
// recorded under.
const CodexAgent = "codex"

// Codex's hook event names that Claude Code's don't cover.
const (
	Interrupt         = "Interrupt"
	PermissionRequest = "PermissionRequest"
)

// Codex is the codex adapter. Codex runs its hooks outside its sandbox,
// as children of the process that runs the session: `codex exec`, the
// TUI when it runs the session itself, or else the app server (a daemon
// the TUI starts and leaves running, an editor's, the desktop app's),
// which runs every session of its clients. A TUI starts a new session
// (/new, /clear, /resume) before it ends the one before, and the server
// doesn't say which client a session belongs to, so a new session from
// the process takes over the lease of the one it ran before whatever
// its source, if that one is idle (no turn open, no subagent or tool
// running). Codex gives SessionEnd and Interrupt at most three seconds,
// and each subagent a turn ID of its own: a subagent is credited to the
// turn of the pending spawn calls, or to none if they name several. See
// docs/DESIGN.md, "Codex integration".
var Codex = &Adapter{
	Agent:            CodexAgent,
	Name:             "Codex",
	Match:            proc.IsCodex,
	ReplacesAny:      true,
	Waits:            map[string]time.Duration{EventSessionEnd: 2 * time.Second, EventTurnAborted: 2 * time.Second},
	SubagentOwnTurns: true,
	// PreToolUse's additionalContext reaches the model with the tool
	// allowed.
	EditNotes: true,
}

// CodexInput is the JSON a Codex hook reads on stdin. Fields an event
// doesn't have are empty; unknown fields are ignored. See
// https://developers.openai.com/codex/hooks.
type CodexInput struct {
	// SessionID is the session's ID; a subagent's hooks carry its
	// parent's.
	SessionID string `json:"session_id"`
	// TranscriptPath is the session's rollout file, kept in its record.
	TranscriptPath string `json:"transcript_path"`
	Cwd            string `json:"cwd"`
	HookEventName  string `json:"hook_event_name"`
	Model          string `json:"model"`
	// TurnID is the turn the hook runs in: the prompt's (a subagent's
	// hooks carry the subagent's own turn).
	TurnID string `json:"turn_id"`
	// SessionStart: startup, resume, clear, compact or fork.
	Source string `json:"source"`
	// SessionEnd: always "other" so far.
	Reason string `json:"reason"`
	// UserPromptSubmit.
	Prompt string `json:"prompt"`
	// PreToolUse, PostToolUse.
	ToolName  string          `json:"tool_name"`
	ToolUseID string          `json:"tool_use_id"`
	ToolInput json.RawMessage `json:"tool_input"`
	// Set when the hook runs inside a subagent, and for SubagentStart
	// and SubagentStop: the subagent's ID and type.
	AgentID   string `json:"agent_id"`
	AgentType string `json:"agent_type"`
	// Stop, SubagentStop: the last assistant message, if any.
	LastAssistantMessage *string `json:"last_assistant_message"`
}

// codexLaunches reports whether a Codex tool launches subagents: its
// spawn_agent tool, which hooks name with its namespace
// ("collaborationspawn_agent").
func codexLaunches(tool string) bool { return strings.HasSuffix(tool, "spawn_agent") }

// CodexEvent translates a Codex hook's input into a contract event, or
// returns nil for a hook Pairtree doesn't handle (PermissionRequest,
// which names no tool call). See docs/DESIGN.md, "Codex integration".
func CodexEvent(in *CodexInput) *Event {
	ev := &Event{V: ContractVersion, Agent: CodexAgent, Session: in.SessionID, Cwd: in.Cwd, Turn: in.TurnID,
		Subagent: in.AgentID, Model: in.Model}
	switch in.HookEventName {
	case SessionStart:
		ev.Event, ev.Source, ev.Transcript = EventSessionStart, in.Source, in.TranscriptPath
	case UserPromptSubmit:
		ev.Event, ev.Text = EventPrompt, in.Prompt
	case PreToolUse:
		ev.Event, ev.Call, ev.Tool, ev.LaunchesSubagents = EventToolStart, in.ToolUseID, in.ToolName, codexLaunches(in.ToolName)
		ev.Paths, ev.Scoped = codexPaths(in)
		ev.lines = codexPatchLines(in)
	case PostToolUse:
		// Codex runs PostToolUse after a shell command that exits non-zero
		// too, and none after a tool that fails before it runs (an
		// apply_patch that doesn't apply): a failure syncs as a success
		// does, so every PostToolUse is completed.
		ev.Event, ev.Call, ev.Tool, ev.Outcome = EventToolEnd, in.ToolUseID, in.ToolName, OutcomeCompleted
		ev.Paths, ev.Scoped = codexPaths(in)
	case SubagentStart:
		// Codex's subagents run on beside the tool that spawned them,
		// which returns at once: they are background subagents, whose
		// reports are recorded.
		ev.Event, ev.Type, ev.Background = EventSubagentStart, in.AgentType, true
	case SubagentStop:
		ev.Event, ev.Type = EventSubagentEnd, in.AgentType
		if in.LastAssistantMessage != nil {
			ev.Report = *in.LastAssistantMessage
		}
	case Stop:
		ev.Event = EventTurnEnd
		if in.LastAssistantMessage != nil {
			ev.Reply = *in.LastAssistantMessage
		}
	case Interrupt:
		// The turn stops, but its tools don't: a shell command runs on
		// (and no PostToolUse follows), so the turn closes and its
		// windows outlive it, until their limit or the lease ends.
		ev.Event, ev.Reason, ev.Running = EventTurnAborted, "interrupt", true
	case SessionEnd:
		ev.Event, ev.Reason, ev.Turn, ev.Model = EventSessionEnd, in.Reason, "", ""
	default:
		return nil
	}
	return ev
}

// RunCodex handles one Codex hook: it reads the hook's JSON from stdin,
// translates it (CodexEvent), runs the hook core on it, and prints what
// Codex accepts for the hook on stdout. It returns the exit code, which
// is always 0: problems are reported on stderr.
func RunCodex(ctx context.Context, eng *engine.Engine, stdin io.Reader, stdout, stderr io.Writer, opts Options) int {
	warn := func(format string, args ...any) {
		fmt.Fprintf(stderr, "pair-tree: warning: "+format+"\n", args...)
	}
	var hook string
	var res Result
	defer func() {
		if r := recover(); r != nil {
			warn("internal error: %v", r)
		}
		if out := codexOutput(hook, res); out != nil {
			if err := json.NewEncoder(stdout).Encode(out); err != nil {
				warn("writing the hook output: %v", err)
			}
		}
	}()
	data, err := io.ReadAll(stdin)
	if err != nil {
		warn("reading the hook input: %v", err)
		return 0
	}
	record(data, warn)
	var in CodexInput
	if err := json.Unmarshal(data, &in); err != nil {
		warn("reading the hook input: %v", err)
		return 0
	}
	hook = in.HookEventName
	if err := store.CheckID(in.SessionID); err != nil {
		warn("%s: session_id: %v", hook, err)
		return 0
	}
	ev := CodexEvent(&in)
	if ev == nil || eng == nil {
		return 0
	}
	res, err = Codex.handle(ctx, eng, ev, opts, stderr)
	if err != nil {
		warn("%s: %v", hook, err)
	}
	return 0
}

// codexOutput writes a result in Codex's channels, or returns nil for no
// output: a denial as PreToolUse's permission decision, context as
// additionalContext for the hooks that take it, a warning as
// systemMessage. Stop, SubagentStop and Interrupt need JSON whenever
// they exit 0, so they get {} at least; SessionEnd's output is ignored,
// so it gets none.
func codexOutput(hook string, res Result) *Output {
	if hook == SessionEnd {
		return nil
	}
	out := &Output{SystemMessage: res.Warning}
	switch {
	case res.Deny != "" && hook == PreToolUse:
		out.HookSpecificOutput = &Specific{HookEventName: PreToolUse, PermissionDecision: "deny", PermissionDecisionReason: res.Deny}
	case res.Context != "" && codexContext[hook]:
		out.HookSpecificOutput = &Specific{HookEventName: hook, AdditionalContext: res.Context}
	}
	if out.SystemMessage == "" && out.HookSpecificOutput == nil {
		switch hook {
		case Stop, SubagentStop, Interrupt:
			return out
		}
		return nil
	}
	return out
}

// codexContext are the Codex hooks whose output can add context.
var codexContext = map[string]bool{
	SessionStart: true, UserPromptSubmit: true, PreToolUse: true, PostToolUse: true, SubagentStart: true,
}

// codexPatchFile matches the lines of an apply_patch patch that name
// the files it writes.
var codexPatchFile = regexp.MustCompile(`(?m)^\*\*\* (?:Add File|Update File|Delete File|Move to): (.+?)\s*$`)

// codexPatchLines returns what finds the lines of a file that an
// apply_patch removes or replaces, as the file is now: each hunk is
// placed as Codex places it (after its @@ anchors, from where the hunk
// before ended, at the end of the file for one marked so), and the
// lines it removes are named. It finds none, so that the patch may
// change the file anywhere, when any hunk can't be placed or the patch
// can't be read. nil for any other tool.
func codexPatchLines(in *CodexInput) func(string) []LineRange {
	if in.ToolName != "apply_patch" {
		return nil
	}
	return func(file string) []LineRange {
		var input struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal(in.ToolInput, &input); err != nil {
			return nil
		}
		hunks, ok := codexHunks(input.Command, func(path string) bool {
			real, ok := realFile(absPath(in.Cwd, path))
			return ok && real == file
		})
		if !ok || len(hunks) == 0 {
			return nil
		}
		content, ok := readForLines(file)
		if !ok {
			return nil
		}
		return placeHunks(file, content, hunks)
	}
}

// patchHunk is one hunk of an apply_patch's update of a file: the
// lines its @@ headers name, the lines it expects to find (context and
// removed ones, removed saying which), and whether it is marked as the
// end of the file.
type patchHunk struct {
	anchors []string
	old     []string
	removed []bool
	eof     bool
	added   bool
}

// codexHunks returns the hunks of the patch's updates of the files
// that is recognizes, and false for a patch it can't read.
func codexHunks(patch string, is func(path string) bool) ([]patchHunk, bool) {
	var hunks []patchHunk
	var cur *patchHunk
	in := false
	flush := func() {
		if cur != nil && (len(cur.old) > 0 || cur.added || len(cur.anchors) > 0) {
			hunks = append(hunks, *cur)
		}
		cur = nil
	}
	lines := strings.Split(patch, "\n")
	for i, l := range lines {
		l = strings.TrimSuffix(l, "\r")
		switch {
		case strings.HasPrefix(l, "*** Move to: "):
		case l == "*** End of File":
			if in && cur != nil {
				cur.eof = true
			}
		case strings.HasPrefix(l, "*** "):
			flush()
			in = false
			if path, ok := strings.CutPrefix(l, "*** Update File: "); ok && is(strings.TrimSpace(path)) {
				in, cur = true, &patchHunk{}
			}
		case !in:
		case strings.HasPrefix(l, "@@"):
			if len(cur.old) > 0 || cur.added {
				flush()
				cur = &patchHunk{}
			}
			if a := strings.TrimPrefix(strings.TrimPrefix(l, "@@"), " "); a != "" {
				cur.anchors = append(cur.anchors, a)
			}
		case strings.HasPrefix(l, "+"):
			cur.added = true
		case strings.HasPrefix(l, " "), strings.HasPrefix(l, "-"):
			cur.old, cur.removed = append(cur.old, l[1:]), append(cur.removed, l[0] == '-')
		case l == "":
			// An empty context line; the patch's own last line end
			// isn't one.
			if i < len(lines)-1 {
				cur.old, cur.removed = append(cur.old, ""), append(cur.removed, false)
			}
		default:
			return nil, false
		}
	}
	flush()
	return hunks, true
}

// placeHunks finds each hunk in content, in order, and returns the
// lines the hunks remove; nil if one can't be placed, or they are too
// many.
func placeHunks(path, content string, hunks []patchHunk) []LineRange {
	// A line's text is what comes before its end, "\n" or "\r\n", as
	// Codex reads a file.
	lines := strings.Split(content, "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	for i, l := range lines {
		lines[i] = strings.TrimSuffix(l, "\r")
	}
	var out []LineRange
	pos := 0
	for _, h := range hunks {
		for _, a := range h.anchors {
			i := seekLines(lines, []string{a}, pos, false)
			if i < 0 {
				return nil
			}
			pos = i + 1
		}
		if len(h.old) == 0 {
			continue // lines added only: none of the file's is changed
		}
		old := h.old
		i := seekLines(lines, old, pos, h.eof)
		if i < 0 && len(old) > 1 && old[len(old)-1] == "" && !h.removed[len(old)-1] {
			// The file's last line end, written as an empty context
			// line (never all the hunk has, nor a line it removes).
			old = old[:len(old)-1]
			i = seekLines(lines, old, pos, h.eof)
		}
		if i < 0 {
			return nil
		}
		for j := range old {
			if !h.removed[j] {
				continue
			}
			line := i + j + 1
			if n := len(out); n > 0 && out[n-1].End == line-1 {
				out[n-1].End = line
				continue
			}
			if len(out) == maxLineRanges {
				return nil
			}
			out = append(out, LineRange{Path: path, Start: line, End: line})
		}
		pos = i + len(old)
	}
	return out
}

// seekLines returns where pattern is in lines at or after start, or at
// the very end with eof if it is there, else -1: first exactly, then
// with spaces at line ends ignored, then at both ends of lines.
func seekLines(lines, pattern []string, start int, eof bool) int {
	if len(pattern) == 0 {
		return start
	}
	if len(pattern) > len(lines) {
		return -1
	}
	if eof {
		start = len(lines) - len(pattern)
	}
	for _, norm := range []func(string) string{
		func(s string) string { return s },
		func(s string) string { return strings.TrimRight(s, " \t\r") },
		strings.TrimSpace,
	} {
		for i := start; i+len(pattern) <= len(lines); i++ {
			match := true
			for j, p := range pattern {
				if norm(lines[i+j]) != norm(p) {
					match = false
					break
				}
			}
			if match {
				return i
			}
		}
	}
	return -1
}

// codexPaths returns the files a Codex tool writes and whether it
// writes only those: apply_patch's are the files its patch names (see
// docs/DESIGN.md, "Guest checkouts").
func codexPaths(in *CodexInput) ([]string, bool) {
	if in.ToolName != "apply_patch" {
		return nil, false
	}
	var input struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(in.ToolInput, &input); err != nil || input.Command == "" {
		return nil, false
	}
	var paths []string
	for _, m := range codexPatchFile.FindAllStringSubmatch(input.Command, -1) {
		if p := absPath(in.Cwd, m[1]); !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return nil, false
	}
	return paths, true
}
