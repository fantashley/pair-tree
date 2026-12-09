package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/store"
)

// TurnFile is a thread's open turn and tool windows.
const TurnFile = "turn.json"

// ErrToolRunning is wrapped by the error a sync returns while an agent's
// tool window is open on the worktree's owner thread: the agent may be
// writing, and its hooks sync when the tool finishes.
var ErrToolRunning = errors.New("an agent's tool is running")

// Turn is threads/<id>/turn.json: the open turn (prompt to reply), if
// any, and the open tool windows, keyed by the tool call's ID. See
// docs/DESIGN.md, "Attribution".
type Turn struct {
	Open    *OpenTurn         `json:"open,omitempty"`
	Windows map[string]Window `json:"windows,omitempty"`
	// Closing is a capture of abandoned windows in progress: see
	// CloseAbandonedHeld. The next capture finishes it.
	Closing *Closing `json:"closing,omitempty"`
}

// Closing records a capture of abandoned windows before it syncs, so an
// interrupted one is finished as planned: the same author, the edits
// counted from the same heads, and the system event appended once, with
// this batch ID.
type Closing struct {
	Batch   string         `json:"batch"`
	Windows []WindowStatus `json:"windows"`
	Author  Author         `json:"author"`
	// Heads are the heads of the thread's worktrees before the capture
	// synced.
	Heads Heads     `json:"heads"`
	Time  time.Time `json:"time"`
}

// OpenTurn is a turn that started with a prompt and hasn't ended yet.
type OpenTurn struct {
	Session string    `json:"session"`
	Agent   string    `json:"agent"`
	Started time.Time `json:"started"`
	// Prompt is the event that recorded the prompt.
	Prompt int64 `json:"prompt,omitempty"`
}

// Window is an open tool window: an agent's tool that may be writing.
type Window struct {
	Session string `json:"session"`
	Agent   string `json:"agent"`
	Tool    string `json:"tool,omitempty"`
	// Subagent is the subagent that runs the tool, if any.
	Subagent string    `json:"subagent,omitempty"`
	Opened   time.Time `json:"opened"`
	// Limit is how long, in seconds, the window may stay open before it
	// is abandoned; 0 means DefaultToolWindowLimit.
	Limit int64 `json:"limit,omitempty"`
	// Lease is the ID of the session's lease the window was opened
	// under: a window from an earlier lease is abandoned.
	Lease string `json:"lease,omitempty"`
}

// LimitDuration returns the window's limit.
func (w Window) LimitDuration() time.Duration {
	if w.Limit <= 0 {
		return DefaultToolWindowLimit
	}
	return time.Duration(w.Limit) * time.Second
}

// WindowStatus is a tool window and, if it is abandoned, why.
type WindowStatus struct {
	ToolUse string `json:"tool_use"`
	Window
	Abandoned string `json:"abandoned,omitempty"`
}

// Turn reads the thread's turn.json; a missing one is an empty Turn.
func (e *Engine) Turn(thread string) (*Turn, error) {
	p, err := e.threadPath(thread, TurnFile)
	if err != nil {
		return nil, err
	}
	var t Turn
	if err := store.ReadJSON(p, &t); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return &Turn{}, nil
		}
		return nil, err
	}
	return &t, nil
}

// turnEvent returns the Event of an edit recorded now in a worktree the
// thread owns: with inTurn (the caller captures the open turn's work,
// see SyncOptions.InTurn), the prompt event of the thread's open turn;
// else, or with no turn open, 0. It returns nil for no thread, and for
// an open turn that doesn't name its prompt (from before turns did), so
// blame derives it. The caller holds the thread's lock.
func (e *Engine) turnEvent(thread string, inTurn bool) (*int64, error) {
	if thread == "" || CheckThreadID(thread) != nil {
		return nil, nil
	}
	if !inTurn {
		var none int64
		return &none, nil
	}
	t, err := e.Turn(thread)
	if err != nil {
		return nil, err
	}
	var ev int64
	if t.Open != nil {
		if t.Open.Prompt <= 0 {
			return nil, nil
		}
		ev = t.Open.Prompt
	}
	return &ev, nil
}

// setTurnEvent sets the Event of edits made in worktrees thread owns
// (see turnEvent).
func (e *Engine) setTurnEvent(thread string, inTurn bool, edits []Edit) error {
	ev, err := e.turnEvent(thread, inTurn)
	if err != nil || ev == nil {
		return err
	}
	for i := range edits {
		if edits[i].Thread == thread {
			n := *ev
			edits[i].Event = &n
		}
	}
	return nil
}

// SaveTurnHeld replaces the thread's turn.json, or removes it when the
// turn is empty. The caller holds the thread's lock.
func (e *Engine) SaveTurnHeld(held *store.Locks, thread string, t *Turn) error {
	if err := e.checkHeld(held, "saving the turn of "+thread, []store.LockKey{store.ThreadLock(thread)}); err != nil {
		return err
	}
	p, err := e.threadPath(thread, TurnFile)
	if err != nil {
		return err
	}
	if t.Open == nil && len(t.Windows) == 0 && t.Closing == nil {
		return e.s.RemoveFile(p)
	}
	return e.s.WriteJSON(p, t)
}

// CloseTurnHeld closes the thread's open turn, keeping its windows. The
// caller holds the thread's lock. Issue 7's revert calls it.
func (e *Engine) CloseTurnHeld(held *store.Locks, thread string) error {
	t, err := e.Turn(thread)
	if err != nil {
		return err
	}
	if t.Open == nil {
		return nil
	}
	t.Open = nil
	return e.SaveTurnHeld(held, thread, t)
}

// hasWindows reports whether the thread has a tool window open, or a
// capture of abandoned ones unfinished.
func (e *Engine) hasWindows(thread string) (bool, error) {
	if thread == "" {
		return false, nil
	}
	t, err := e.Turn(thread)
	if err != nil {
		return false, err
	}
	return len(t.Windows) > 0 || t.Closing != nil, nil
}

// Windows returns the thread's tool windows, sorted by when they opened,
// each with why it is abandoned, if it is: endTurn names a session whose
// turn has ended, whose windows are all abandoned. See docs/DESIGN.md,
// "Attribution". It also returns the sessions whose stale or revoked
// leases it found.
func (e *Engine) Windows(thread string, endTurn string) ([]WindowStatus, []Session, error) {
	t, err := e.Turn(thread)
	if err != nil {
		return nil, nil, err
	}
	return e.windowStatuses(thread, t, endTurn)
}

func (e *Engine) windowStatuses(thread string, t *Turn, endTurn string) ([]WindowStatus, []Session, error) {
	now := e.now()
	type seen struct {
		s      *Session
		reason string
	}
	sessions := map[string]*seen{}
	var stale []Session
	th, err := e.Thread(thread)
	if errors.Is(err, ErrNotFound) {
		th = nil
	} else if err != nil {
		return nil, nil, err
	}
	session := func(agent, id string) (*seen, error) {
		key := agent + "/" + id
		if sv, ok := sessions[key]; ok {
			return sv, nil
		}
		sv := &seen{}
		sessions[key] = sv
		s, err := e.Session(agent, id)
		if errors.Is(err, ErrNotFound) || errors.Is(err, store.ErrInvalidID) {
			sv.reason = "its session has no record"
			return sv, nil
		}
		if err != nil {
			return nil, err
		}
		sv.s = s
		if s.Thread != thread {
			sv.reason = "its session is no longer bound to this thread"
			return sv, nil
		}
		state, err := e.LeaseState(s, th)
		if err != nil {
			return nil, err
		}
		switch state {
		case LeaseStale:
			sv.reason = "its session's process is gone"
			stale = append(stale, *s)
		case LeaseRevoked:
			sv.reason = "its session was revoked by a revert"
			stale = append(stale, *s)
		case LeaseReleased:
			sv.reason = "its session ended or was released"
		case LeaseUnbound:
			sv.reason = "its session is not bound"
		}
		return sv, nil
	}
	var out []WindowStatus
	for _, id := range slices.Sorted(maps.Keys(t.Windows)) {
		w := t.Windows[id]
		ws := WindowStatus{ToolUse: id, Window: w}
		switch {
		case endTurn != "" && w.Session == endTurn:
			ws.Abandoned = "the turn ended while it was open"
		case now.Sub(w.Opened) > w.LimitDuration():
			ws.Abandoned = fmt.Sprintf("it was open longer than %s", w.LimitDuration())
		default:
			sv, err := session(w.Agent, w.Session)
			if err != nil {
				return nil, nil, err
			}
			ws.Abandoned = sv.reason
			if ws.Abandoned == "" && w.Lease != "" && sv.s.Lease.ID != w.Lease {
				ws.Abandoned = "it was opened under an earlier lease of its session"
			}
		}
		out = append(out, ws)
	}
	slices.SortStableFunc(out, func(a, b WindowStatus) int { return a.Opened.Compare(b.Opened) })
	return out, stale, nil
}

// Capture is what closing abandoned tool windows did.
type Capture struct {
	// Closed are the windows closed, with why.
	Closed []WindowStatus `json:"closed"`
	// Author is whom the capture's syncs attributed changes to: unknown,
	// or the agent of a window still open.
	Author Author       `json:"author"`
	Syncs  []SyncResult `json:"syncs,omitempty"`
	Failed []string     `json:"failed,omitempty"`
	// System is the system event that records the capture.
	System *Event `json:"system,omitempty"`
	// Released are the sessions whose stale leases were released.
	Released []string `json:"released,omitempty"`
}

// CloseAbandonedHeld closes the thread's abandoned tool windows (see
// Windows; endTurn names a session whose turn ended), and returns the
// capture (nil if no window was abandoned) and the windows still open,
// classified once, so the caller decides on the same view.
//
// The capture first records its plan in turn.json (Closing): the windows,
// the author, the heads, and the batch ID of its system event. Then it
// syncs every checkout of the thread's worktrees, attributing what it
// finds to no one (unknown), or to the agent of a window that stays open;
// appends the system event; closes the windows; and releases the stale
// leases it found. A failed sync is reported in the event and doesn't
// stop the rest. An interrupted capture is finished by the next one, as
// planned (without syncing again once its event is recorded), which then
// closes any other window abandoned meanwhile. While the thread has an
// unfinished revert or delete, it closes nothing, and fails if a window
// is abandoned. The caller holds ThreadLocks(thread).
func (e *Engine) CloseAbandonedHeld(ctx context.Context, held *store.Locks, thread string, endTurn string) (*Capture, []WindowStatus, error) {
	want, err := e.ThreadLocks(thread)
	if err != nil {
		return nil, nil, err
	}
	if err := e.checkHeld(held, "closing tool windows of thread "+thread, want); err != nil {
		return nil, nil, err
	}
	var c *Capture
	// At most two rounds: an interrupted capture, then a new one.
	for range 2 {
		round, open, more, err := e.closeAbandonedHeld(ctx, held, thread, endTurn)
		if err != nil {
			return nil, nil, err
		}
		c = mergeCaptures(c, round)
		if !more {
			return c, open, nil
		}
	}
	return nil, nil, fmt.Errorf("thread %s: closing abandoned tool windows didn't finish", thread)
}

func mergeCaptures(a, b *Capture) *Capture {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	}
	a.Closed = append(a.Closed, b.Closed...)
	a.Author = b.Author
	a.Syncs = append(a.Syncs, b.Syncs...)
	a.Failed = append(a.Failed, b.Failed...)
	if b.System != nil {
		a.System = b.System
	}
	a.Released = append(a.Released, b.Released...)
	return a
}

// closeAbandonedHeld runs one capture: an interrupted one if turn.json
// has one (more is then true: other windows may be abandoned too), else
// a new one.
func (e *Engine) closeAbandonedHeld(ctx context.Context, held *store.Locks, thread string, endTurn string) (c *Capture, open []WindowStatus, more bool, err error) {
	t, err := e.Turn(thread)
	if err != nil || len(t.Windows) == 0 && t.Closing == nil {
		return nil, nil, false, err
	}
	statuses, stale, err := e.windowStatuses(thread, t, endTurn)
	if err != nil {
		return nil, nil, false, err
	}
	closing := map[string]bool{}
	if t.Closing != nil {
		for _, ws := range t.Closing.Windows {
			closing[ws.ToolUse] = true
		}
	}
	var abandoned []WindowStatus
	for _, ws := range statuses {
		switch {
		case closing[ws.ToolUse]:
		case ws.Abandoned != "":
			abandoned = append(abandoned, ws)
		default:
			open = append(open, ws)
		}
	}
	if err := e.CheckThreadSettled(thread); err != nil {
		if len(abandoned) > 0 || t.Closing != nil {
			return nil, nil, false, fmt.Errorf("abandoned tool windows aren't closed: %w", err)
		}
		return nil, open, false, nil
	}
	resumed := t.Closing != nil
	if !resumed {
		if len(abandoned) == 0 {
			return nil, open, false, nil
		}
		owned, err := e.ListWorktrees(thread)
		if err != nil {
			return nil, nil, false, err
		}
		heads, err := e.headsHeld(held, owned)
		if err != nil {
			return nil, nil, false, err
		}
		author := Author{Kind: AuthorUnknown}
		if len(open) > 0 {
			author = Author{Kind: AuthorAgent, Name: open[0].Agent}
		}
		t.Closing = &Closing{Batch: store.NewID(store.PrefixBatch), Windows: abandoned, Author: author, Heads: heads, Time: e.now()}
		if err := e.SaveTurnHeld(held, thread, t); err != nil {
			return nil, nil, false, err
		}
	}
	cl := t.Closing
	c = &Capture{Closed: cl.Windows, Author: cl.Author}
	log, err := e.eventsLog(thread)
	if err != nil {
		return nil, nil, false, err
	}
	recorded, err := log.HasBatch(cl.Batch)
	if err != nil {
		return nil, nil, false, err
	}
	if recorded {
		// The interrupted capture synced and recorded its event: syncing
		// again would attribute later changes to it. Make the event
		// durable (its writer may have stopped before its fsync).
		if err := log.Sync(held); err != nil {
			return nil, nil, false, err
		}
	} else {
		if err := e.atStep("capture-sync"); err != nil {
			return nil, nil, false, err
		}
		opts := SyncOptions{Hook: true, InTurn: true, Unknown: true, IfChanged: true}
		if cl.Author.Kind == AuthorAgent {
			opts = SyncOptions{Hook: true, InTurn: true, Agent: cl.Author.Name, IfChanged: true}
		}
		if c.Syncs, c.Failed, err = e.SyncThreadHeld(ctx, held, thread, opts); err != nil {
			return nil, nil, false, err
		}
		if err := e.atStep("capture-event"); err != nil {
			return nil, nil, false, err
		}
		owned, err := e.ListWorktrees(thread)
		if err != nil {
			return nil, nil, false, err
		}
		heads, err := e.headsHeld(held, owned)
		if err != nil {
			return nil, nil, false, err
		}
		// Only syncs append to the worktrees under these locks, so the
		// records since the planned heads are the capture's edits.
		edits := int64(0)
		for id, h := range heads {
			edits += h - cl.Heads[id]
		}
		c.System = &Event{Kind: EventMessage, Role: RoleSystem, Author: "pair-tree", Heads: heads, Batch: cl.Batch,
			Text: captureText(cl, int(edits), c.Failed)}
		if err := e.AppendEventHeld(held, thread, c.System); err != nil {
			return nil, nil, false, err
		}
	}
	if err := e.atStep("capture-close"); err != nil {
		return nil, nil, false, err
	}
	if t, err = e.Turn(thread); err != nil {
		return nil, nil, false, err
	}
	for _, ws := range cl.Windows {
		delete(t.Windows, ws.ToolUse)
	}
	t.Closing = nil
	if err := e.SaveTurnHeld(held, thread, t); err != nil {
		return nil, nil, false, err
	}
	if c.Released, err = e.releaseStaleHeld(held, thread, stale); err != nil {
		return nil, nil, false, err
	}
	return c, open, resumed, nil
}

// captureText is the system event of a capture of abandoned windows.
func captureText(cl *Closing, edits int, failed []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Closed %s:\n", plural(len(cl.Windows), "an abandoned tool window", fmt.Sprintf("%d abandoned tool windows", len(cl.Windows))))
	for _, ws := range cl.Windows {
		tool := ws.Tool
		if tool == "" {
			tool = "a tool"
		}
		fmt.Fprintf(&b, "- %s (%s, session %s, opened %s): %s\n", tool, ws.ToolUse, ws.Session,
			ws.Opened.Format(time.RFC3339), ws.Abandoned)
	}
	switch {
	case cl.Author.Kind == AuthorAgent:
		fmt.Fprintf(&b, "Another tool window was still open, so the %d %s found then %s attributed to the agent %s.",
			edits, plural(edits, "change", "changes"), plural(edits, "was", "were"), cl.Author.Name)
	case edits > 0:
		fmt.Fprintf(&b, "The %d %s found then %s recorded as unknown: the agent or the person may have made them.",
			edits, plural(edits, "change", "changes"), plural(edits, "was", "were"))
	default:
		b.WriteString("No changes were found then.")
	}
	if len(failed) > 0 {
		fmt.Fprintf(&b, "\n%s:\n%s", plural(len(failed), "A sync failed", "Syncs failed"), strings.Join(failed, "\n"))
	}
	return b.String()
}

// checkAgentIdle refuses a change of the thread's worktrees while an
// agent may be writing: while the thread has a tool window open (or a
// capture unfinished), and, when detaching, while a session holds a live
// lease on it, since its hooks would stop syncing the worktree it works
// in. Issue 7's revert revokes the sessions and closes abandoned windows
// first. The caller holds the thread's lock.
func (e *Engine) checkAgentIdle(thread string, detach bool) error {
	t, err := e.Turn(thread)
	if err != nil {
		return err
	}
	if len(t.Windows) > 0 || t.Closing != nil {
		return fmt.Errorf("thread %s: %w (a tool window is open): wait for it to finish; `pair-tree sync` closes abandoned windows", thread, ErrToolRunning)
	}
	if !detach {
		return nil
	}
	th, err := e.Thread(thread)
	if err != nil {
		return err
	}
	sessions, err := e.ThreadSessions(thread)
	if err != nil {
		return err
	}
	for _, s := range sessions {
		state, err := e.LeaseState(&s, th)
		if err != nil {
			return err
		}
		if state == LeaseLive {
			return fmt.Errorf("thread %s is recorded by the live %s session %s: end it, or `pair-tree session release %s`, before detaching its worktrees",
				thread, s.Agent, s.ID, s.ID)
		}
	}
	return nil
}

// SyncThreadHeld syncs every checkout of every worktree the thread owns
// (SyncHeld with opts), and returns the results and a description of
// each sync that failed. Only a done context stops it with an error. The
// caller holds ThreadLocks(thread).
func (e *Engine) SyncThreadHeld(ctx context.Context, held *store.Locks, thread string, opts SyncOptions) ([]SyncResult, []string, error) {
	owned, err := e.ListWorktrees(thread)
	if err != nil {
		return nil, nil, err
	}
	var results []SyncResult
	var failed []string
	for _, w := range owned {
		for _, ref := range w.Checkouts {
			if err := ctx.Err(); err != nil {
				return results, failed, err
			}
			sr, err := e.SyncHeld(ctx, held, ref.ID, opts)
			if err != nil {
				if ctx.Err() != nil {
					return results, failed, err
				}
				failed = append(failed, fmt.Sprintf("syncing checkout %s at %s: %v", ref.ID, ref.Path, err))
				continue
			}
			results = append(results, *sr)
		}
	}
	return results, failed, nil
}

// AppendSystemHeld appends a system message to the thread, with the
// heads of the worktrees it owns, unless the thread's last event is the
// same system message (so a failure that repeats at every hook is
// recorded once). It returns the event appended, or nil. The caller
// holds ThreadLocks(thread).
func (e *Engine) AppendSystemHeld(held *store.Locks, thread, text string) (*Event, error) {
	log, err := e.eventsLog(thread)
	if err != nil {
		return nil, err
	}
	last, err := log.Last()
	if err != nil {
		return nil, err
	}
	if last != nil && len(last.Records) > 0 {
		var prev Event
		if json.Unmarshal(last.Records[len(last.Records)-1], &prev) == nil &&
			prev.Kind == EventMessage && prev.Role == RoleSystem && prev.Text == text {
			return nil, nil
		}
	}
	owned, err := e.ListWorktrees(thread)
	if err != nil {
		return nil, err
	}
	heads, err := e.headsHeld(held, owned)
	if err != nil {
		return nil, err
	}
	ev := &Event{Kind: EventMessage, Role: RoleSystem, Author: "pair-tree", Text: text, Heads: heads}
	if err := e.AppendEventHeld(held, thread, ev); err != nil {
		return nil, err
	}
	return ev, nil
}
