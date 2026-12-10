package hooks

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/proc"
	"github.com/fantashley/pair-tree/internal/store"
)

// AntigravityAgent is the agent name the Antigravity CLI's sessions,
// edits and messages are recorded under.
const AntigravityAgent = "antigravity"

// The Antigravity CLI's hook event names that the other agents' don't
// cover.
const (
	PreInvocation  = "PreInvocation"
	PostInvocation = "PostInvocation"
)

// Antigravity is the antigravity adapter. The Antigravity CLI (agy)
// runs its hooks as children of its own process, and has no session end:
// the lease ends with the process. Its SessionStart names no source;
// /clear starts a new conversation in the same process, and so does a
// subagent, while its parent's turn is open: a new session from the
// process takes over the lease of the one it ran before only if that
// one is idle, so a subagent's never does. See docs/DESIGN.md,
// "Antigravity integration".
var Antigravity = &Adapter{
	Agent:       AntigravityAgent,
	Name:        "Antigravity",
	Match:       proc.IsAntigravity,
	ReplacesAny: true,
}

// AntigravityInput is the JSON an Antigravity CLI hook reads on stdin
// (camelCase, protojson). Fields an event doesn't have are empty;
// unknown fields are ignored.
type AntigravityInput struct {
	// ConversationID is the conversation's ID: the session. A
	// subagent's hooks carry its own conversation's.
	ConversationID string `json:"conversationId"`
	// TranscriptPath is the conversation's transcript (JSON Lines, one
	// step a line), which prompts and replies are read from.
	TranscriptPath string `json:"transcriptPath"`
	Cwd            string `json:"cwd"`
	HookEventName  string `json:"hookEventName"`
	ModelName      string `json:"modelName"`
	// LastUserInput is the conversation's last user message: the same
	// for every hook until the next one, and for a subagent empty.
	LastUserInput string `json:"lastUserInput"`
	// PreInvocation: the model call's number in the execution (0 for
	// the first), and the conversation's number of steps before it.
	InvocationNum   int `json:"invocationNum"`
	InitialNumSteps int `json:"initialNumSteps"`
	// PreToolUse, PostToolUse.
	ToolCall *AntigravityToolCall `json:"toolCall"`
	// PostToolUse: set when the tool failed. Stop: set when the
	// execution stopped on an error.
	Error string `json:"error"`
	// Stop.
	TerminationReason string `json:"terminationReason"`
	// FullyIdle says no background task (a command run in the
	// background) is still running; absent counts as idle.
	FullyIdle *bool `json:"fullyIdle"`
}

// AntigravityToolCall is a tool call in a PreToolUse or PostToolUse
// hook's input.
type AntigravityToolCall struct {
	ID   string          `json:"id"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

// antigravityWriters write only the file their args name;
// antigravityReaders write nothing.
var (
	antigravityWriters = map[string]bool{
		"write_file": true, "write_to_file": true, "replace_file_content": true, "multi_replace_file_content": true,
	}
	antigravityReaders = map[string]bool{"read_file": true}
)

// antigravityTool sets the event's paths, scoped and cwd from the tool
// call's args (see docs/DESIGN.md, "Guest checkouts").
func antigravityTool(ev *Event, tc *AntigravityToolCall) {
	var args struct {
		Path       string `json:"Path"`
		TargetFile string `json:"TargetFile"`
		Cwd        string `json:"Cwd"`
	}
	_ = json.Unmarshal(tc.Args, &args)
	switch {
	case antigravityReaders[tc.Name]:
		ev.Scoped = true
	case antigravityWriters[tc.Name]:
		path := args.Path
		if path == "" {
			path = args.TargetFile
		}
		if path != "" {
			ev.Paths, ev.Scoped = []string{absPath(ev.Cwd, path)}, true
		}
	case tc.Name == "run_command" && args.Cwd != "":
		ev.Cwd = absPath(ev.Cwd, args.Cwd)
	}
}

// AntigravityLaunchTool is the tool that starts a subagent.
const AntigravityLaunchTool = "invoke_subagent"

// AntigravityEvent translates an Antigravity CLI hook's input into a
// contract event, or returns nil for a hook Pairtree doesn't handle (a
// PreInvocation that doesn't start a turn on a prompt, PostInvocation).
// A PreInvocation is a prompt only when it is the first model call of
// an execution and the step before it in the conversation's transcript
// is the person's input: the step's index is the prompt's ID. Reading
// the transcript can fail: warn reports it. See docs/DESIGN.md,
// "Antigravity integration".
func AntigravityEvent(in *AntigravityInput, warn func(string, ...any)) *Event {
	ev := &Event{V: ContractVersion, Agent: AntigravityAgent, Session: in.ConversationID, Cwd: in.Cwd, Model: in.ModelName}
	switch in.HookEventName {
	case SessionStart:
		ev.Event, ev.Transcript = EventSessionStart, in.TranscriptPath
	case PreInvocation:
		// Every model call runs it; the first of an execution follows
		// the person's prompt, or a background task's end, or (in a
		// subagent) its parent's message.
		if in.InvocationNum != 0 || in.InitialNumSteps < 1 || in.TranscriptPath == "" {
			return nil
		}
		step := in.InitialNumSteps - 1
		ok, err := AntigravityUserInputAt(in.TranscriptPath, step)
		if err != nil {
			warn("reading the prompt from the transcript: %v", err)
		}
		if !ok {
			return nil
		}
		ev.Event, ev.Text, ev.Turn = EventPrompt, in.LastUserInput, strconv.Itoa(step)
	case PreToolUse:
		if in.ToolCall == nil {
			return nil
		}
		ev.Event, ev.Call, ev.Tool = EventToolStart, in.ToolCall.ID, in.ToolCall.Name
		ev.LaunchesSubagents = in.ToolCall.Name == AntigravityLaunchTool
		antigravityTool(ev, in.ToolCall)
	case PostToolUse:
		if in.ToolCall == nil {
			return nil
		}
		ev.Event, ev.Call, ev.Tool, ev.Outcome = EventToolEnd, in.ToolCall.ID, in.ToolCall.Name, OutcomeCompleted
		antigravityTool(ev, in.ToolCall)
		switch {
		case in.Error != "":
			ev.Outcome = OutcomeFailed
		case in.ToolCall.Name == AntigravityLaunchTool:
			// It returns as soon as the subagent starts, which runs on in
			// a conversation of its own that nothing in its hooks ties to
			// this one: the tool's window stays open in the background,
			// so what changes while it runs is the agent's, until a turn
			// ends with nothing running.
			ev.Running = true
		}
	case Stop:
		ev.Event = EventTurnEnd
		if in.TerminationReason == "USER_CANCELED" {
			// The person cancelled the execution, which stops its tools.
			ev.Event, ev.Reason, ev.Stopped = EventTurnAborted, "user_canceled", true
			break
		}
		// A command still running in the background (fullyIdle false)
		// outlives the turn; the agent resumes when it ends.
		ev.Running = in.FullyIdle != nil && !*in.FullyIdle
		path := in.TranscriptPath
		ev.text = func(warn func(string, ...any)) string {
			if path == "" {
				return ""
			}
			reply, err := AntigravityReply(path)
			if err != nil {
				warn("reading the reply from the transcript: %v", err)
			}
			return reply
		}
	default:
		return nil
	}
	return ev
}

// RunAntigravity handles one Antigravity CLI hook: it reads the hook's
// JSON from stdin, translates it (AntigravityEvent), runs the hook core
// on it, and prints the JSON Antigravity expects on stdout. It returns
// the exit code, which is always 0: problems are reported on stderr.
func RunAntigravity(ctx context.Context, eng *engine.Engine, stdin io.Reader, stdout, stderr io.Writer, opts Options) int {
	warn := func(format string, args ...any) {
		fmt.Fprintf(stderr, "pair-tree: warning: "+format+"\n", args...)
	}
	var hook string
	var res Result
	defer func() {
		if r := recover(); r != nil {
			warn("internal error: %v", r)
		}
		if err := json.NewEncoder(stdout).Encode(antigravityOutput(hook, res)); err != nil {
			warn("writing the hook output: %v", err)
		}
	}()
	data, err := io.ReadAll(stdin)
	if err != nil {
		warn("reading the hook input: %v", err)
		return 0
	}
	record(data, warn)
	var in AntigravityInput
	if err := json.Unmarshal(data, &in); err != nil {
		warn("reading the hook input: %v", err)
		return 0
	}
	hook = in.HookEventName
	if err := store.CheckID(in.ConversationID); err != nil {
		warn("%s: conversationId: %v", hook, err)
		return 0
	}
	if eng == nil {
		return 0
	}
	ev := AntigravityEvent(&in, func(format string, args ...any) { warn(hook+": "+format, args...) })
	if ev == nil {
		return 0
	}
	res, err = Antigravity.handle(ctx, eng, ev, opts, stderr)
	if err != nil {
		warn("%s: %v", hook, err)
	}
	return 0
}

// AntigravityOutput is what an Antigravity CLI hook prints: a decision
// for PreToolUse, steps to inject for SessionStart and PreInvocation,
// else {}.
type AntigravityOutput struct {
	// Decision is PreToolUse's: "allow" leaves the tool to
	// Antigravity's own permissions, "deny" blocks it.
	Decision    string            `json:"decision,omitempty"`
	Reason      string            `json:"reason,omitempty"`
	InjectSteps []AntigravityStep `json:"injectSteps,omitempty"`
}

// AntigravityStep is a step a hook injects into the conversation: a
// system message.
type AntigravityStep struct {
	SystemMessage *AntigravitySystemMessage `json:"systemMessage,omitempty"`
}

// AntigravitySystemMessage is an injected system message: Text is what
// the model reads; Metadata["user_markdown"] is shown to the person
// instead of the message, and only to them.
type AntigravitySystemMessage struct {
	Text     string            `json:"systemMessage"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// antigravityOutput writes a result in Antigravity's channels: a denial
// as PreToolUse's decision (else "allow", which Antigravity requires and
// which leaves its own permission checks in force), context and warnings
// as an injected system message on the hooks that take steps (context
// for the model, a warning shown to the person only); other hooks get
// {}, and their warnings stay on stderr.
func antigravityOutput(hook string, res Result) *AntigravityOutput {
	out := &AntigravityOutput{}
	switch hook {
	case PreToolUse:
		out.Decision = "allow"
		if res.Deny != "" {
			out.Decision, out.Reason = "deny", res.Deny
		}
	case SessionStart, PreInvocation:
		if res.Context == "" && res.Warning == "" {
			break
		}
		m := &AntigravitySystemMessage{Text: res.Context}
		if res.Warning != "" {
			m.Metadata = map[string]string{"user_markdown": res.Warning}
		}
		out.InjectSteps = []AntigravityStep{{SystemMessage: m}}
	}
	return out
}

// antigravityStep is the part of a line of an Antigravity transcript
// that the adapter reads.
type antigravityStep struct {
	StepIndex int    `json:"step_index"`
	Source    string `json:"source"`
	Type      string `json:"type"`
	Content   string `json:"content"`
}

// readAntigravitySteps calls fn with each step of the transcript it can
// read, in order, until fn returns false.
func readAntigravitySteps(path string, fn func(antigravityStep) bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			var st antigravityStep
			if json.Unmarshal(line, &st) == nil && !fn(st) {
				return nil
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// AntigravityUserInputAt reports whether step index step of the
// transcript is the person's input (a USER_INPUT step).
func AntigravityUserInputAt(path string, step int) (bool, error) {
	found := false
	err := readAntigravitySteps(path, func(st antigravityStep) bool {
		if st.StepIndex != step {
			return true
		}
		found = st.Type == "USER_INPUT"
		return false
	})
	return found, err
}

// AntigravityReply returns the agent's reply in the transcript: the
// text of the last model response with text since the last step the
// model didn't write (the person's input, a system message such as a
// background task's end). A turn whose reply has no text gets "".
func AntigravityReply(path string) (string, error) {
	reply := ""
	err := readAntigravitySteps(path, func(st antigravityStep) bool {
		switch {
		case st.Source != "MODEL":
			reply = ""
		case st.Type == "PLANNER_RESPONSE" && strings.TrimSpace(st.Content) != "":
			reply = st.Content
		}
		return true
	})
	return reply, err
}
