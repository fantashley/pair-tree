// Package hooks handles Claude Code's hooks (pair-tree hook claude-code):
// it binds sessions to threads with leases, records prompts and replies,
// and opens and closes tool windows so that syncs attribute changes to
// the agent or the person. See docs/DESIGN.md, "Claude Code integration",
// "Attribution" and "Session leases".
//
// A hook never blocks the session, except that PreToolUse denies tools
// to a revoked session and while the thread is being reverted: whatever
// fails is reported on stderr (and in the thread, as a system event,
// when a sync fails), and the hook exits 0.
package hooks

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/proc"
	"github.com/fantashley/pair-tree/internal/store"
)

// Agent is the agent name Claude Code's sessions, edits and messages
// are recorded under.
const Agent = "claude-code"

// Hook event names.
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

// Input is the JSON a Claude Code hook reads on stdin. Fields an event
// doesn't have are empty; unknown fields are ignored.
type Input struct {
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	Cwd            string `json:"cwd"`
	HookEventName  string `json:"hook_event_name"`
	// PreToolUse, PostToolUse, PostToolUseFailure.
	ToolName  string `json:"tool_name"`
	ToolUseID string `json:"tool_use_id"`
	// UserPromptSubmit.
	Prompt string `json:"prompt"`
	// SessionStart: startup, resume, clear, compact or fork.
	Source string `json:"source"`
	// Stop: Claude's final reply, if Claude Code sends it.
	LastAssistantMessage *string `json:"last_assistant_message"`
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

// Options adjust Run for tests.
type Options struct {
	// FindAgent returns the agent's process, or nil if it can't be
	// found. nil means AgentProcess.
	FindAgent func() *proc.Process
	// LockWait bounds how long a hook waits for its locks before giving
	// up (recording nothing); 0 means a minute, and a second for
	// SessionEnd, which Claude Code gives 1.5 seconds.
	LockWait time.Duration
}

// AgentProcess finds the Claude Code process that runs this hook:
// $PAIRTREE_AGENT_PID if it is set, else the nearest ancestor process
// that is the Claude Code executable. It returns nil if there is none.
func AgentProcess() *proc.Process {
	if s := os.Getenv("PAIRTREE_AGENT_PID"); s != "" {
		pid, err := strconv.Atoi(s)
		if err != nil {
			return nil
		}
		info, err := proc.Lookup(pid)
		if err != nil {
			return nil
		}
		return &info.Process
	}
	info := proc.FindAncestor(os.Getppid(), proc.IsClaudeCode)
	if info == nil {
		return nil
	}
	return &info.Process
}

// handler runs one hook.
type handler struct {
	ctx    context.Context
	eng    *engine.Engine
	in     Input
	opts   Options
	stderr io.Writer
	out    Output
	// Set by withSession when the session can't record.
	revoked   string // its thread
	reverting string // its thread
	// Set by withSession when the session records.
	recording bool
	// The agent's process, once looked up.
	agent     *proc.Process
	agentDone bool
}

// Run handles one Claude Code hook: it reads the hook's JSON from stdin,
// acts on it by its hook_event_name, and prints JSON on stdout if it has
// something to tell Claude Code. It returns the exit code, which is
// always 0: problems are reported on stderr.
func Run(ctx context.Context, eng *engine.Engine, stdin io.Reader, stdout, stderr io.Writer, opts Options) int {
	h := &handler{ctx: ctx, eng: eng, opts: opts, stderr: stderr}
	defer func() {
		if r := recover(); r != nil {
			h.warn("internal error: %v", r)
		}
	}()
	data, err := io.ReadAll(stdin)
	if err != nil {
		h.warn("reading the hook input: %v", err)
		return 0
	}
	if err := json.Unmarshal(data, &h.in); err != nil {
		h.warn("reading the hook input: %v", err)
		return 0
	}
	if err := h.dispatch(); err != nil {
		h.warn("%s: %v", h.in.HookEventName, err)
	}
	if h.out.SystemMessage != "" || h.out.HookSpecificOutput != nil {
		enc := json.NewEncoder(stdout)
		if err := enc.Encode(h.out); err != nil {
			h.warn("writing the hook output: %v", err)
		}
	}
	return 0
}

func (h *handler) warn(format string, args ...any) {
	fmt.Fprintf(h.stderr, "pair-tree: warning: "+format+"\n", args...)
}

func (h *handler) dispatch() error {
	if err := store.CheckID(h.in.SessionID); err != nil {
		return fmt.Errorf("session_id: %w", err)
	}
	switch h.in.HookEventName {
	case SessionStart:
		return h.sessionStart()
	case UserPromptSubmit:
		err := h.withSession(h.userPrompt)
		if h.revoked != "" {
			h.out.SystemMessage = h.revokedReason(h.revoked)
		}
		return err
	case PreToolUse:
		return h.preToolUse()
	case PostToolUse, PostToolUseFailure:
		return h.withSession(h.postTool)
	case PermissionDenied:
		return h.withSession(h.closeWindow)
	case SubagentStart:
		return h.withSession(h.subagentStart)
	case SubagentStop:
		return h.withSession(h.subagentStop)
	case Stop:
		return h.withSession(h.stop)
	case SessionEnd:
		return h.sessionEnd()
	}
	return nil
}

func (h *handler) now() time.Time { return h.eng.Now().UTC() }

// findAgent returns the agent process running this hook, or nil if it
// can't be found.
func (h *handler) findAgent() *proc.Process {
	if !h.agentDone {
		h.agentDone = true
		if h.opts.FindAgent != nil {
			h.agent = h.opts.FindAgent()
		} else {
			h.agent = AgentProcess()
		}
	}
	return h.agent
}

// ownsLease reports whether this hook's agent process is the one the
// lease names. A lease without a process belongs to a process that
// can't be found: the hook's, if it can't be found either. Two such
// processes can't be told apart (see sameSessionElsewhere).
func (h *handler) ownsLease(l *engine.Lease) bool {
	if l == nil {
		return true
	}
	p := h.findAgent()
	if l.PID == 0 || p == nil {
		return l.PID == 0 && p == nil
	}
	return p.PID == l.PID && p.Start == l.Start
}

func (h *handler) lockWait() time.Duration {
	switch {
	case h.opts.LockWait > 0:
		return h.opts.LockWait
	case h.in.HookEventName == SessionEnd:
		return time.Second
	}
	return time.Minute
}

// withThreadLocks runs fn holding ThreadLocks(thread), waiting at most
// lockWait for them. It also holds the lock of the thread the session's
// record names, if another: a record is only changed holding the lock of
// the thread it names, so binding it elsewhere holds both.
func (h *handler) withThreadLocks(thread string, fn func(*store.Locks) error) error {
	lctx, cancel := context.WithTimeout(h.ctx, h.lockWait())
	defer cancel()
	err := h.eng.Store().WithLocks(lctx, func() ([]store.LockKey, error) {
		keys, err := h.eng.ThreadLocks(thread)
		if err != nil {
			return nil, err
		}
		s, err := h.session()
		if err != nil {
			return nil, err
		}
		if s != nil && s.Thread != "" && s.Thread != thread {
			keys = append(keys, store.ThreadLock(s.Thread))
		}
		return keys, nil
	}, fn)
	if err != nil && lctx.Err() != nil && h.ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("thread %s stayed locked for %s (a sync or another hook is running); this hook recorded nothing", thread, h.lockWait())
	}
	return err
}

// session reads this hook's session record, or returns nil if there is
// none.
func (h *handler) session() (*engine.Session, error) {
	s, err := h.eng.Session(Agent, h.in.SessionID)
	if errors.Is(err, engine.ErrNotFound) {
		return nil, nil
	}
	return s, err
}

// withSession runs fn for a session bound to a thread, holding the
// thread's locks, once it has made sure the session may record: it isn't
// revoked, the thread has no unfinished revert or delete, and the session
// holds the thread's lease, from this hook's process (see holdLease).
// Otherwise it records nothing, setting h.revoked or h.reverting when
// that is why.
func (h *handler) withSession(fn func(held *store.Locks, s *engine.Session, t *engine.Thread) error) error {
	s, err := h.session()
	if err != nil || s == nil || s.Thread == "" {
		return err
	}
	thread := s.Thread
	return h.withThreadLocks(thread, func(held *store.Locks) error {
		s, err := h.session()
		if err != nil || s == nil || s.Thread != thread {
			return err
		}
		t, err := h.eng.Thread(thread)
		if errors.Is(err, engine.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if engine.Revoked(s, t) {
			h.revoked = thread
			return nil
		}
		if r, err := h.eng.Reverting(thread); err != nil || r {
			if r {
				h.reverting = thread
			}
			return err
		}
		if err := h.eng.CheckThreadSettled(thread); err != nil {
			return nil
		}
		ok, err := h.holdLease(held, s, t)
		if err != nil || !ok {
			return err
		}
		h.recording = true
		return fn(held, s, t)
	})
}

// leaseRefresh is how often a fallback lease (no process) is renewed.
const leaseRefresh = time.Minute

// holdLease makes sure the session holds its thread's lease, from this
// hook's process, holding the thread's locks. A live lease from another
// process (the session was resumed elsewhere) records nothing here. A
// lease that ended (stale or released) is replaced by a new one, so the
// windows opened under it stay abandoned, unless another live session
// holds the thread, or the session's checkout no longer belongs to the
// thread: then the session is unbound.
func (h *handler) holdLease(held *store.Locks, s *engine.Session, t *engine.Thread) (bool, error) {
	state, err := h.eng.LeaseState(s, t)
	if err != nil {
		return false, err
	}
	if state == engine.LeaseLive {
		if !h.ownsLease(s.Lease) {
			return false, nil
		}
		if s.Lease.PID == 0 && h.now().Sub(s.Lease.Seen) > leaseRefresh {
			s.Lease.Seen = h.now()
			return true, h.eng.SaveSession(s)
		}
		return true, nil
	}
	if state != engine.LeaseStale && state != engine.LeaseReleased {
		return false, nil
	}
	owned, err := h.checkoutOwned(s, t.ID)
	if err != nil {
		return false, err
	}
	if !owned {
		h.unbind(s, fmt.Sprintf("its checkout %s no longer belongs to thread %s", s.Checkout, t.ID))
		return false, h.eng.SaveSession(s)
	}
	other, _, err := h.liveHolder(held, t, s.ID, nil, false)
	if err != nil {
		return false, err
	}
	if other != nil {
		if s.Lease != nil {
			s.Lease = nil
			return false, h.eng.SaveSession(s)
		}
		return false, nil
	}
	s.Lease = h.eng.NewLease(h.findAgent())
	return true, h.eng.SaveSession(s)
}

// checkoutOwned reports whether the session's checkout still belongs to
// a worktree the thread owns. A session recorded without its checkout
// counts as owned.
func (h *handler) checkoutOwned(s *engine.Session, thread string) (bool, error) {
	if s.Checkout == "" {
		return true, nil
	}
	co, err := h.eng.Checkout(s.Checkout)
	if errors.Is(err, engine.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	w, err := h.eng.Worktree(co.Worktree)
	if errors.Is(err, engine.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return w.Owner == thread && !w.Tombstone, nil
}

// unbind unbinds the session, saying why; the caller saves it.
// It keeps its thread and epoch, so a revert of that thread still
// revokes it.
func (h *handler) unbind(s *engine.Session, why string) {
	h.warn("session %s is no longer recorded: %s", s.ID, why)
	s.Lease, s.Unbound = nil, why
}

// syncThread syncs every checkout of the thread's worktrees as a hook
// does, and records a failure as a system event and a warning: it
// never stops the hook.
func (h *handler) syncThread(held *store.Locks, thread string, opts engine.SyncOptions) error {
	opts.Hook, opts.IfChanged, opts.InTurn = true, true, true
	results, failed, err := h.eng.SyncThreadHeld(h.ctx, held, thread, opts)
	if err != nil {
		return err
	}
	for i := range results {
		if made := results[i].NewConflicts(); len(made) > 0 {
			h.warn("the sync of %s made conflicts on %s: they are written in the files (pair-tree status lists them), and pair-tree resolve resolves them",
				results[i].Path, strings.Join(made, ", "))
		}
	}
	return h.recordFailures(held, thread, failed)
}

// recordFailures warns about failed syncs and records them as a system
// event; the same failures repeated at every hook are recorded once.
func (h *handler) recordFailures(held *store.Locks, thread string, failed []string) error {
	if len(failed) == 0 {
		return nil
	}
	for _, f := range failed {
		h.warn("%s", f)
	}
	text := fmt.Sprintf("While recording the agent's tools, %s, so changes made on disk may be missing or attributed later:\n%s",
		plural(len(failed), "a sync failed", "syncs failed"), strings.Join(failed, "\n"))
	_, err := h.eng.AppendSystemHeld(held, thread, text)
	return err
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// closeAbandoned closes the thread's abandoned tool windows; endTurn
// names a session whose turn ended.
func (h *handler) closeAbandoned(held *store.Locks, thread, endTurn string) error {
	c, _, err := h.eng.CloseAbandonedHeld(h.ctx, held, thread, endTurn)
	if err != nil || c == nil {
		return err
	}
	for _, f := range c.Failed {
		h.warn("%s", f)
	}
	return nil
}

// userPrompt records the prompt: it closes the windows the last turn
// left open, syncs as the person, appends the prompt as a user message
// (a task notification as a system message: see ParseTaskNotification)
// and opens a turn on it, so the agent's response is credited to it.
func (h *handler) userPrompt(held *store.Locks, s *engine.Session, t *engine.Thread) error {
	if err := h.closeAbandoned(held, t.ID, s.ID); err != nil {
		return err
	}
	if err := h.pruneSubagents(held, t.ID, s.ID); err != nil {
		return err
	}
	if strings.TrimSpace(h.in.Prompt) == "" {
		return nil
	}
	busy, err := h.syncWhileBusy(held, s, t.ID)
	if err != nil {
		return err
	}
	msg := engine.MessageOptions{Role: engine.RoleUser, Text: h.in.Prompt, Sync: !busy}
	note := ParseTaskNotification(h.in.Prompt)
	if note != nil {
		// Claude Code wrote it, not the person: a system message, still
		// syncing first as the person, since no turn was open.
		msg.Role, msg.Author = engine.RoleSystem, Agent
		if msg.Text, err = h.notificationText(t.ID, s, note); err != nil {
			return err
		}
	}
	ap, err := h.eng.AppendMessageHeld(h.ctx, held, t.ID, msg)
	if err != nil {
		return err
	}
	for _, f := range ap.Failed {
		h.warn("%s", f)
	}
	if note == nil {
		if err := h.eng.TitleFromPromptHeld(held, t.ID, h.in.Prompt); err != nil {
			return err
		}
	}
	turn, err := h.eng.Turn(t.ID)
	if err != nil {
		return err
	}
	// A turn still open was interrupted: this one replaces it.
	turn.Open = &engine.OpenTurn{Session: s.ID, Agent: Agent, Started: h.now(), Prompt: ap.Event.Seq, PromptID: h.in.PromptID}
	return h.eng.SaveTurnHeld(held, t.ID, turn)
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
	return &TaskNotification{TaskID: fields["task-id"], ToolUseID: fields["tool-use-id"],
		Status: fields["status"], Summary: fields["summary"]}
}

// notificationText is what a task notification is recorded as: the
// notification itself, or, when it is about a background subagent whose
// report the thread already records, a short note naming the task, its
// status and the report's event.
func (h *handler) notificationText(thread string, s *engine.Session, n *TaskNotification) (string, error) {
	turn, err := h.eng.Turn(thread)
	if err != nil {
		return "", err
	}
	sa := turn.Subagent(n.TaskID, s)
	if sa == nil || sa.Running() || sa.ReportBatch == "" || sa.Report != "" {
		return h.in.Prompt, nil
	}
	evs, err := h.eng.Events(thread)
	if err != nil {
		return "", err
	}
	for i := len(evs) - 1; i >= 0; i-- {
		ev := evs[i]
		if ev.Batch != sa.ReportBatch || ev.Subagent != n.TaskID {
			continue
		}
		text := "Task notification for task " + n.TaskID
		if n.Status != "" {
			text += " (" + n.Status + ")"
		}
		if n.Summary != "" {
			text += ": " + strings.TrimSuffix(n.Summary, ".")
		}
		return fmt.Sprintf("%s. Its report is event %d.", text, ev.Seq), nil
	}
	return h.in.Prompt, nil
}

// syncWhileBusy handles a prompt or a reply while a tool window is still
// open once the abandoned ones are closed (a background subagent's,
// which a turn's end leaves open): the person's sync would fail, since
// the tool may be writing. As any sync while a window is open, it syncs
// as the agent instead, crediting what it finds to the turn that
// launched the subagents whose windows are open, if they all share one,
// else to the open turn; the message's heads then include it. It
// reports whether a window was open, so the caller doesn't sync again.
func (h *handler) syncWhileBusy(held *store.Locks, s *engine.Session, thread string) (bool, error) {
	turn, err := h.eng.Turn(thread)
	if err != nil || len(turn.Windows) == 0 {
		return false, err
	}
	var credit *int64
	for _, w := range turn.Windows {
		sa := turn.Subagent(w.Subagent, s)
		if sa == nil || sa.Event <= 0 || credit != nil && *credit != sa.Event {
			credit = nil
			break
		}
		ev := sa.Event
		credit = &ev
	}
	return true, h.syncThread(held, thread, engine.SyncOptions{Agent: Agent, Event: credit})
}

// windowKey is the window's key: the tool call's ID, or, if Claude Code
// didn't send one, a name the PostToolUse can't match, so the window is
// abandoned at the end of the turn.
func (h *handler) windowKey() string {
	if h.in.ToolUseID != "" {
		return h.in.ToolUseID
	}
	return fmt.Sprintf("%s@%d", h.in.ToolName, h.now().UnixNano())
}

// preToolUse denies the tool to a revoked session or while the thread is
// being reverted; otherwise it opens the tool's window, syncing as the
// person first if no other window is open.
func (h *handler) preToolUse() error {
	s, err := h.session()
	if err != nil {
		return err
	}
	if s == nil || s.Thread == "" {
		h.denyIfCheckoutReverting()
		return nil
	}
	// The thread of the checkout the tool runs in may be another than
	// the session's: it mustn't write there during a revert either, nor
	// in a worktree a revert has detached but still holds.
	if w := h.checkoutWorktree(); w != nil && w.Owner != s.Thread {
		if reason := h.revertReason(w); reason != "" {
			h.deny(reason)
			return nil
		}
	}
	// Deny at once, without waiting for locks, when the records say so.
	if t, err := h.eng.Thread(s.Thread); err == nil && engine.Revoked(s, t) {
		h.deny(h.revokedReason(s.Thread))
		return nil
	}
	if r, err := h.eng.Reverting(s.Thread); err == nil && r {
		h.deny(h.revertingReason(s.Thread))
		return nil
	}
	err = h.withSession(func(held *store.Locks, s *engine.Session, t *engine.Thread) error {
		if err := h.closeAbandoned(held, t.ID, ""); err != nil {
			return err
		}
		turn, err := h.eng.Turn(t.ID)
		if err != nil {
			return err
		}
		if len(turn.Windows) == 0 {
			if err := h.syncThread(held, t.ID, engine.SyncOptions{}); err != nil {
				return err
			}
		}
		if turn, err = h.eng.Turn(t.ID); err != nil {
			return err
		}
		if turn.Windows == nil {
			turn.Windows = map[string]engine.Window{}
		}
		if sa := turn.Subagent(h.in.AgentID, s); sa != nil && !sa.Running() {
			// Its stop was blocked: it runs again.
			sa.Stopped = nil
			turn.Subagents[h.in.AgentID] = *sa
		}
		turn.Windows[h.windowKey()] = engine.Window{
			Session: s.ID, Agent: Agent, Tool: h.in.ToolName, Subagent: h.in.AgentID,
			Opened: h.now(), Limit: int64(h.windowLimit(s) / time.Second), Lease: s.Lease.ID,
		}
		return h.eng.SaveTurnHeld(held, t.ID, turn)
	})
	switch {
	case h.revoked != "":
		h.deny(h.revokedReason(h.revoked))
	case h.reverting != "":
		h.deny(h.revertingReason(h.reverting))
	case !h.recording:
		h.denyIfCheckoutReverting()
	}
	return err
}

// denyIfCheckoutReverting denies the tool while the owner thread of the
// checkout the hook runs in is being reverted: a session that isn't
// recording there (not bound, unbound, or bound to another thread) still
// mustn't write.
func (h *handler) denyIfCheckoutReverting() {
	if w := h.checkoutWorktree(); w != nil {
		if reason := h.revertReason(w); reason != "" {
			h.deny(reason)
		}
	}
}

// revertReason says why tools are denied in a checkout of w: its owner
// thread is being reverted, or an unfinished revert holds it (it
// detached it). It returns "" if neither.
func (h *handler) revertReason(w *engine.Worktree) string {
	if w.Owner != "" {
		if r, err := h.eng.Reverting(w.Owner); err == nil && r {
			return h.revertingReason(w.Owner)
		}
	}
	if w.ReservedBy != "" {
		return fmt.Sprintf("Pairtree: worktree %s is held by an unfinished revert (%s), so tools are blocked in its checkouts until the revert finishes. "+
			"`pair-tree thread revert` in the reverted thread resumes it.", w.ID, w.ReservedBy)
	}
	return ""
}

// checkoutWorktree returns the worktree of the checkout the hook runs
// in, or nil.
func (h *handler) checkoutWorktree() *engine.Worktree {
	cwd := h.in.Cwd
	if cwd == "" {
		var err error
		if cwd, err = os.Getwd(); err != nil {
			return nil
		}
	}
	w, _, err := h.eng.FindCheckout(cwd)
	if err != nil {
		return nil
	}
	return w
}

// windowLimit reads the tool window limit from the settings of the
// session's checkout.
func (h *handler) windowLimit(s *engine.Session) time.Duration {
	if s.Checkout == "" {
		return engine.DefaultToolWindowLimit
	}
	co, err := h.eng.Checkout(s.Checkout)
	if err != nil {
		return engine.DefaultToolWindowLimit
	}
	st, err := engine.ReadSettings(co.Path)
	if err != nil {
		h.warn("%v", err)
		return engine.DefaultToolWindowLimit
	}
	d, err := st.WindowLimit()
	if err != nil {
		h.warn("%v", err)
	}
	return d
}

func (h *handler) deny(reason string) {
	h.out.HookSpecificOutput = &Specific{
		HookEventName:            PreToolUse,
		PermissionDecision:       "deny",
		PermissionDecisionReason: reason,
	}
	h.out.SystemMessage = reason
}

func (h *handler) revokedReason(thread string) string {
	return fmt.Sprintf("Pairtree: this session was revoked because thread %s was reverted after it started, so its tools are blocked. "+
		"Exit and start a new Claude Code session in this folder to continue from the reverted conversation.", thread)
}

func (h *handler) revertingReason(thread string) string {
	return fmt.Sprintf("Pairtree: thread %s is being reverted, so tools are blocked until the revert finishes. "+
		"`pair-tree thread revert %s` resumes an interrupted revert.", thread, thread)
}

// postTool syncs as the agent and closes the tool's window. A tool of a
// running subagent the thread's turns launched credits its edits to the
// turn that launched it. An Agent tool that launched a subagent in the
// background marks it so (see launched).
func (h *handler) postTool(held *store.Locks, s *engine.Session, t *engine.Thread) error {
	if err := h.closeAbandoned(held, t.ID, ""); err != nil {
		return err
	}
	opts := engine.SyncOptions{Agent: Agent}
	turn, err := h.eng.Turn(t.ID)
	if err != nil {
		return err
	}
	if sa := turn.Subagent(h.in.AgentID, s); sa != nil && sa.Event > 0 {
		opts.Event = &sa.Event
	}
	if err := h.syncThread(held, t.ID, opts); err != nil {
		return err
	}
	if err := h.closeWindow(held, s, t); err != nil {
		return err
	}
	return h.launched(held, s, t)
}

// launcherEvent returns the prompt event of the turn whose work the hook
// is part of: the session's open turn, if it is the one the hook's
// prompt ID names (or the hook names none and runs in no subagent), else
// that of the running subagent that runs the hook, or of one launched
// from the same prompt. It returns 0 if there is none.
func (h *handler) launcherEvent(turn *engine.Turn, s *engine.Session) int64 {
	if o := turn.Open; o != nil && o.Session == s.ID && o.Prompt > 0 {
		if h.in.PromptID != "" && o.PromptID == h.in.PromptID ||
			h.in.PromptID == "" && h.in.AgentID == "" && h.in.HookEventName != SubagentStart {
			return o.Prompt
		}
	}
	if h.in.HookEventName != SubagentStart {
		if sa := turn.Subagent(h.in.AgentID, s); sa != nil && sa.Event > 0 {
			return sa.Event
		}
	}
	if h.in.PromptID != "" {
		for id := range turn.Subagents {
			if sa := turn.Subagent(id, s); sa != nil && sa.PromptID == h.in.PromptID && sa.Event > 0 {
				return sa.Event
			}
		}
	}
	return 0
}

// launched records the subagent the Agent tool launched in the
// background, if it did: credited to the turn that launched it, unless
// SubagentStart recorded it already; either way, as running in the
// background. A subagent that stopped before this hook ran (recorded by
// its SubagentStop, perhaps without its turn) gets its turn now, and its
// report is recorded.
func (h *handler) launched(held *store.Locks, s *engine.Session, t *engine.Thread) error {
	if !AgentTools[h.in.ToolName] || len(h.in.ToolResponse) == 0 || h.in.HookEventName != PostToolUse {
		return nil
	}
	var l AgentLaunch
	if json.Unmarshal(h.in.ToolResponse, &l) != nil || l.AgentID == "" {
		return nil
	}
	if store.CheckID(l.AgentID) != nil {
		h.warn("the Agent tool launched a subagent with an ID Pairtree can't record: %q", l.AgentID)
		return nil
	}
	turn, err := h.eng.Turn(t.ID)
	if err != nil {
		return err
	}
	sa := turn.Subagent(l.AgentID, s)
	if l.Status != "async_launched" && !l.IsAsync {
		// A foreground subagent finished: its report is this result.
		if sa != nil && !sa.Background {
			delete(turn.Subagents, l.AgentID)
			return h.eng.SaveTurnHeld(held, t.ID, turn)
		}
		return nil
	}
	if sa != nil && sa.Background && sa.Report == "" {
		return nil
	}
	if sa == nil {
		sa = &engine.Subagent{Session: s.ID, Agent: Agent, PromptID: h.in.PromptID, Lease: s.Lease.ID, Started: h.now()}
	}
	if sa.Event <= 0 {
		sa.Event = h.launcherEvent(turn, s)
	}
	if sa.Event <= 0 {
		// No turn to credit: forget it.
		delete(turn.Subagents, l.AgentID)
		return h.eng.SaveTurnHeld(held, t.ID, turn)
	}
	sa.Background = true
	if turn.Subagents == nil {
		turn.Subagents = map[string]engine.Subagent{}
	}
	if !sa.Running() && sa.Report != "" {
		return h.recordReport(held, t.ID, turn, l.AgentID, sa, sa.Report)
	}
	turn.Subagents[l.AgentID] = *sa
	return h.eng.SaveTurnHeld(held, t.ID, turn)
}

// recordReport records a background subagent's report as an agent message
// naming it and the turn that launched it, unless it is the report its
// last stop recorded: it saves the report's batch ID in turn.json first,
// so a retry of an interrupted one appends it once. It saves the turn
// with sa as id's record, its held report (Report) cleared once
// recorded.
func (h *handler) recordReport(held *store.Locks, thread string, turn *engine.Turn, id string, sa *engine.Subagent, report string) error {
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(report)))
	if sa.ReportSum == sum && sa.ReportBatch != "" {
		done, err := h.eng.EventRecordedHeld(held, thread, sa.ReportBatch)
		if err != nil {
			return err
		}
		if done {
			sa.Report = ""
			turn.Subagents[id] = *sa
			return h.eng.SaveTurnHeld(held, thread, turn)
		}
	} else {
		sa.ReportSum, sa.ReportBatch = sum, store.NewID(store.PrefixBatch)
	}
	turn.Subagents[id] = *sa
	if err := h.eng.SaveTurnHeld(held, thread, turn); err != nil {
		return err
	}
	// No sync first: its tools synced when they finished, and another
	// tool may be running.
	if _, err := h.eng.AppendMessageHeld(h.ctx, held, thread, engine.MessageOptions{
		Role: engine.RoleAgent, Author: Agent, Text: report, Subagent: id, Turn: sa.Event, Batch: sa.ReportBatch,
	}); err != nil {
		return err
	}
	if sa.Report == "" {
		return nil
	}
	sa.Report = ""
	turn.Subagents[id] = *sa
	return h.eng.SaveTurnHeld(held, thread, turn)
}

// subagentStart records a subagent that a turn of the session launched
// as running, credited to that turn: the open one, if the hook's prompt
// ID is its prompt's, else that of a running subagent launched from the
// same prompt (it launched this one).
func (h *handler) subagentStart(held *store.Locks, s *engine.Session, t *engine.Thread) error {
	if h.in.AgentID == "" || store.CheckID(h.in.AgentID) != nil {
		return nil
	}
	turn, err := h.eng.Turn(t.ID)
	if err != nil {
		return err
	}
	pruned, err := h.eng.PruneSubagents(t.ID, turn)
	if err != nil {
		return err
	}
	if sa := turn.Subagent(h.in.AgentID, s); sa != nil {
		// It starts again (resumed): running, without an old report,
		// and with its turn if a stop before its launch left none.
		sa.Stopped, sa.Report = nil, ""
		if sa.Event <= 0 {
			sa.Event = h.launcherEvent(turn, s)
		}
		turn.Subagents[h.in.AgentID] = *sa
		return h.eng.SaveTurnHeld(held, t.ID, turn)
	}
	ev := h.launcherEvent(turn, s)
	if ev <= 0 {
		if pruned {
			return h.eng.SaveTurnHeld(held, t.ID, turn)
		}
		return nil
	}
	if turn.Subagents == nil {
		turn.Subagents = map[string]engine.Subagent{}
	}
	turn.Subagents[h.in.AgentID] = engine.Subagent{Session: s.ID, Agent: Agent, Type: h.in.AgentType,
		PromptID: h.in.PromptID, Event: ev, Lease: s.Lease.ID, Started: h.now()}
	return h.eng.SaveTurnHeld(held, t.ID, turn)
}

// subagentStop records that the subagent stopped, and a background
// one's final report as an agent message that names it and the turn that
// launched it. Another hook can block the stop, so the subagent stays
// recorded: its later tools are still credited to its turn, and its next
// stop records its new report. A stop seen before the launching tool said
// whether the subagent runs in the background keeps the report until it
// does (see launched).
func (h *handler) subagentStop(held *store.Locks, s *engine.Session, t *engine.Thread) error {
	if h.in.AgentID == "" || store.CheckID(h.in.AgentID) != nil {
		return nil
	}
	turn, err := h.eng.Turn(t.ID)
	if err != nil {
		return err
	}
	report := ""
	if h.in.LastAssistantMessage != nil {
		report = *h.in.LastAssistantMessage
	}
	if strings.TrimSpace(report) == "" && h.in.AgentTranscriptPath != "" {
		if report, err = LastAssistantText(h.in.AgentTranscriptPath); err != nil {
			h.warn("reading the subagent's report from its transcript: %v", err)
		}
	}
	if strings.TrimSpace(report) == "" {
		report = ""
	}
	sa := turn.Subagent(h.in.AgentID, s)
	if sa == nil {
		// Its start wasn't recorded (no prompt ID): the tool that
		// launched it may still say it runs in the background.
		sa = &engine.Subagent{Session: s.ID, Agent: Agent, Type: h.in.AgentType, PromptID: h.in.PromptID,
			Lease: s.Lease.ID, Started: h.now()}
	}
	now := h.now()
	sa.Stopped = &now
	if turn.Subagents == nil {
		turn.Subagents = map[string]engine.Subagent{}
	}
	if sa.Background && sa.Event > 0 {
		if report == "" {
			turn.Subagents[h.in.AgentID] = *sa
			return h.eng.SaveTurnHeld(held, t.ID, turn)
		}
		return h.recordReport(held, t.ID, turn, h.in.AgentID, sa, report)
	}
	sa.Report = report
	turn.Subagents[h.in.AgentID] = *sa
	return h.eng.SaveTurnHeld(held, t.ID, turn)
}

// pruneSubagents forgets the subagents whose session no longer holds the
// lease they were recorded under, and, at the session's prompt or
// reply, the foreground ones (not known to run in the background: the
// tool that launches a background one returns at once, so before its
// turn's reply) that stopped, or that ran in the ending turn: all but a
// running background subagent's own, and none while a tool that
// launches subagents is open.
func (h *handler) pruneSubagents(held *store.Locks, thread, session string) error {
	turn, err := h.eng.Turn(thread)
	if err != nil {
		return err
	}
	pruned, err := h.eng.PruneSubagents(thread, turn)
	if err != nil {
		return err
	}
	// While a tool that launches subagents still runs (a background
	// subagent's: the turn's own were abandoned first), its result may
	// yet say that one it launched runs in the background, which a stop
	// seen first left waiting with its report.
	launching := false
	for _, w := range turn.Windows {
		if w.Session == session && AgentTools[w.Tool] {
			launching = true
		}
	}
	for id, sa := range turn.Subagents {
		if sa.Session == session && !sa.Background && !launching && (!sa.Running() || !turn.BackgroundFrom(sa)) {
			delete(turn.Subagents, id)
			pruned = true
		}
	}
	if !pruned {
		return nil
	}
	return h.eng.SaveTurnHeld(held, thread, turn)
}

// closeWindow closes the tool's window. PermissionDenied calls it alone:
// the tool didn't run, so there is nothing to sync.
func (h *handler) closeWindow(held *store.Locks, s *engine.Session, t *engine.Thread) error {
	if h.in.ToolUseID == "" {
		return nil
	}
	turn, err := h.eng.Turn(t.ID)
	if err != nil {
		return err
	}
	if _, ok := turn.Windows[h.in.ToolUseID]; !ok {
		return nil
	}
	delete(turn.Windows, h.in.ToolUseID)
	return h.eng.SaveTurnHeld(held, t.ID, turn)
}

// stop records the reply: it closes the windows still open as
// abandoned, syncs as the person, appends the reply as an agent message
// and closes the turn.
func (h *handler) stop(held *store.Locks, s *engine.Session, t *engine.Thread) error {
	if err := h.closeAbandoned(held, t.ID, s.ID); err != nil {
		return err
	}
	if err := h.pruneSubagents(held, t.ID, s.ID); err != nil {
		return err
	}
	reply := ""
	if h.in.LastAssistantMessage != nil {
		reply = *h.in.LastAssistantMessage
	}
	if strings.TrimSpace(reply) == "" && h.in.TranscriptPath != "" {
		var err error
		if reply, err = LastAssistantText(h.in.TranscriptPath); err != nil {
			h.warn("reading the reply from the transcript: %v", err)
		}
	}
	busy, err := h.syncWhileBusy(held, s, t.ID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(reply) == "" {
		if !busy {
			if err := h.syncThread(held, t.ID, engine.SyncOptions{}); err != nil {
				return err
			}
		}
	} else {
		ap, err := h.eng.AppendMessageHeld(h.ctx, held, t.ID, engine.MessageOptions{
			Role: engine.RoleAgent, Author: Agent, Text: reply, Sync: !busy, InTurn: true,
		})
		if err != nil {
			return err
		}
		for _, f := range ap.Failed {
			h.warn("%s", f)
		}
	}
	turn, err := h.eng.Turn(t.ID)
	if err != nil || turn.Open == nil || turn.Open.Session != s.ID {
		return err
	}
	turn.Open = nil
	return h.eng.SaveTurnHeld(held, t.ID, turn)
}

// sessionEnd releases the session's lease and closes its turn. Its
// windows, if any, are abandoned and closed by the next capture. The end
// of a process whose session was since resumed by another changes
// nothing.
func (h *handler) sessionEnd() error {
	s, err := h.session()
	if err != nil || s == nil || s.Thread == "" || s.Lease == nil || !h.ownsLease(s.Lease) {
		return err
	}
	thread := s.Thread
	return h.withThreadLocks(thread, func(held *store.Locks) error {
		s, err := h.session()
		if err != nil || s == nil || s.Thread != thread || s.Lease == nil || !h.ownsLease(s.Lease) {
			return err
		}
		s.Lease = nil
		if err := h.eng.SaveSession(s); err != nil {
			return err
		}
		turn, err := h.eng.Turn(thread)
		if err != nil {
			return err
		}
		// Its subagents ran in its process.
		changed := false
		for id, sa := range turn.Subagents {
			if sa.Session == s.ID && sa.Agent == Agent {
				delete(turn.Subagents, id)
				changed = true
			}
		}
		if turn.Open != nil && turn.Open.Session == s.ID {
			turn.Open, changed = nil, true
		}
		if !changed {
			return nil
		}
		return h.eng.SaveTurnHeld(held, thread, turn)
	})
}
