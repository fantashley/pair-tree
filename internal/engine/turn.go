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
// any, the open tool windows, keyed by the tool call's ID, and the
// subagents running, keyed by the agent's subagent ID. See
// docs/DESIGN.md, "Attribution" and "Subagents".
type Turn struct {
	Open    *OpenTurn         `json:"open,omitempty"`
	Windows map[string]Window `json:"windows,omitempty"`
	// Subagents are the subagents the thread's turns launched that are
	// still running: their tools' edits are credited to the turn that
	// launched them, even once it has ended.
	Subagents map[string]Subagent `json:"subagents,omitempty"`
	// Closing is a capture of abandoned windows in progress: see
	// CloseAbandonedHeld. The next capture finishes it.
	Closing *Closing `json:"closing,omitempty"`
	// Launches are the calls of tools that launch subagents whose
	// subagents may not have started yet, oldest first, kept for agents
	// whose subagents name neither the call nor the turn that launched
	// them (Codex): a subagent's start is credited to their turn if they
	// all name one, else to none.
	Launches []Launch `json:"launches,omitempty"`
	// Suspects are the thread's agent tools that may still be writing
	// although their windows were captured as abandoned (see Suspect):
	// a sync crediting a guest in one of the thread's checkouts records
	// unknown while one lasts.
	Suspects []Suspect `json:"suspects,omitempty"`
	// Settled are the thread's latest tool calls whose guest windows
	// were settled (at most maxSettled), so a repeated tool.end syncs
	// none of their guest checkouts.
	Settled []string `json:"settled,omitempty"`
	// Unsettled are the thread's tool calls whose ends failed to settle
	// some of their guest windows: the targets left, which a retried
	// tool.end settles, kept until then or until the session's process
	// is gone. A call is in Settled or here, never both.
	Unsettled []UnsettledCall `json:"unsettled,omitempty"`
	// ForgotTopLevel are the latest subagents ExpireSubagents forgot that
	// were known to be the main agent's (TopLevel), at most
	// MaxStoppedSubagents, oldest first: one recorded again when it
	// resumes is the main agent's still (TakeForgotTopLevel), so the
	// agent's list of its background tasks covers it.
	ForgotTopLevel []ForgotSubagent `json:"forgot_top_level,omitempty"`
}

// ForgotSubagent is a subagent ExpireSubagents forgot: its ID and the
// session that ran it.
type ForgotSubagent struct {
	ID      string `json:"id"`
	Session string `json:"session"`
	Agent   string `json:"agent"`
}

// RememberTopLevel adds subagent id, which the caller dropped from
// Subagents, to ForgotTopLevel if it was the main agent's, keeping the
// latest MaxStoppedSubagents.
func (t *Turn) RememberTopLevel(id string, sa Subagent) {
	if !sa.TopLevel {
		return
	}
	t.ForgotTopLevel = slices.DeleteFunc(t.ForgotTopLevel, func(f ForgotSubagent) bool { return f.ID == id })
	t.ForgotTopLevel = append(t.ForgotTopLevel, ForgotSubagent{ID: id, Session: sa.Session, Agent: sa.Agent})
	if n := len(t.ForgotTopLevel) - MaxStoppedSubagents; n > 0 {
		t.ForgotTopLevel = slices.Delete(t.ForgotTopLevel, 0, n)
	}
}

// ForgotTopLevelHas reports whether subagent id of session s is in
// ForgotTopLevel, without taking it.
func (t *Turn) ForgotTopLevelHas(id string, s *Session) bool {
	if s == nil {
		return false
	}
	for _, f := range t.ForgotTopLevel {
		if f.ID == id && f.Session == s.ID && f.Agent == s.Agent {
			return true
		}
	}
	return false
}

// TakeForgotTopLevel reports whether subagent id of session s was the
// main agent's when ExpireSubagents forgot it, and if so drops it from
// ForgotTopLevel: the caller records it again, TopLevel, and saves t.
func (t *Turn) TakeForgotTopLevel(id string, s *Session) bool {
	if s == nil {
		return false
	}
	for i, f := range t.ForgotTopLevel {
		if f.ID == id && f.Session == s.ID && f.Agent == s.Agent {
			t.ForgotTopLevel = slices.Delete(t.ForgotTopLevel, i, i+1)
			return true
		}
	}
	return false
}

// Launch is a tool call that launches subagents: the session and lease
// that ran it, the prompt event of its turn (-1 if it ran in no turn, a
// no-turn subagent's tool, or once its turn can't be told: an earlier
// subagent's start was ambiguous, so it may have taken this launch), and
// when it started.
type Launch struct {
	Session string    `json:"session"`
	Agent   string    `json:"agent"`
	Lease   string    `json:"lease,omitempty"`
	Event   int64     `json:"event"`
	Time    time.Time `json:"time"`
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
	// NoTurn says the capture credits its edits to no turn: a window it
	// closes or leaves open was interrupted, so its tool may have written
	// anything found.
	NoTurn bool `json:"no_turn,omitempty"`
	// Event, when set, is the turn the capture credits its edits to
	// instead of the open turn: the one every agent window it closes or
	// leaves open shares, else none (0), when a window's turn isn't the
	// open turn's (a background window's or a running subagent's from
	// an earlier turn). See captureCredit.
	Event *int64 `json:"event,omitempty"`
}

// OpenTurn is a turn that started with a prompt and hasn't ended yet.
type OpenTurn struct {
	Session string    `json:"session"`
	Agent   string    `json:"agent"`
	Started time.Time `json:"started"`
	// Prompt is the event that recorded the prompt.
	Prompt int64 `json:"prompt,omitempty"`
	// PromptID is the agent's own ID for the prompt (Claude Code's
	// prompt_id), which the hooks of the subagents it launches carry
	// too.
	PromptID string `json:"prompt_id,omitempty"`
}

// Subagent is a subagent a turn launched, in the session that ran the
// turn: its tool windows' syncs credit their edits to Event, the turn's
// prompt event, even after that turn has ended, and its windows stay
// open when a turn of its session ends. A stop is only an attempt
// (another hook can keep it running, or the agent resume it), so a
// background one stays recorded, Stopped (among the latest
// MaxStoppedSubagents: see ExpireSubagents), and is ignored (then
// pruned) once its session no longer holds, live, the lease it was
// recorded under. See docs/DESIGN.md, "Subagents".
type Subagent struct {
	Session string `json:"session"`
	Agent   string `json:"agent"`
	// Type is the subagent's type, as the agent names it.
	Type string `json:"type,omitempty"`
	// PromptID is the agent's ID of the prompt that launched it.
	PromptID string `json:"prompt_id,omitempty"`
	// Event is the prompt event of the turn that launched it.
	Event int64 `json:"event"`
	// Event 0: it stopped before the tool that launched it returned,
	// which fills Event in, or (NoTurn) its launching turn can't be told.
	// Background says it runs in the background: its final report is
	// recorded as an agent message when it stops.
	Background bool      `json:"background,omitempty"`
	Lease      string    `json:"lease,omitempty"`
	Started    time.Time `json:"started"`
	// Stopped is when it last stopped, if it did: its stop hook, or,
	// for an agent whose subagents may end without one, the other signs
	// of its end the hooks see (docs/DESIGN.md, "Subagents"), or a
	// silence past SubagentIdleLimit.
	Stopped *time.Time `json:"stopped,omitempty"`
	// Seen is when one of its tools last started or ended, if any did.
	Seen *time.Time `json:"seen,omitempty"`
	// Report is the final report of a stop seen before the launching
	// tool said whether it runs in the background: recorded then, if it
	// does.
	Report string `json:"report,omitempty"`
	// ReportBatch is the batch ID of its latest report's message, and
	// ReportSum that report's SHA-256: a stop with the same report again
	// records nothing more, and a retry finishes an interrupted one.
	ReportBatch string `json:"report_batch,omitempty"`
	ReportSum   string `json:"report_sum,omitempty"`
	// Model is the last model the subagent's own events reported.
	Model string `json:"model,omitempty"`
	// NoTurn says the turn that launched it can't be told (several
	// launches it may come from name different turns): its edits and
	// report are credited to no turn.
	NoTurn bool `json:"no_turn,omitempty"`
	// TopLevel says the session's main agent launched it (its launching
	// tool's end said so, naming no subagent): the agent's list of the
	// session's background tasks covers it (see Event.RunningSubagents
	// in internal/hooks).
	TopLevel bool `json:"top_level,omitempty"`
	// LegacyChecked is the launching event (Event) whose message was
	// looked up, the first time ExpireSubagents asked whether to keep
	// the subagent, and Legacy what was found: that message doesn't
	// record PromptID (recorded before messages kept prompt IDs), so the
	// subagent couldn't be found again if it were forgotten. Saved so
	// the thread's events are read once per subagent, not at every
	// prompt and turn's end.
	LegacyChecked int64 `json:"legacy_checked,omitempty"`
	Legacy        bool  `json:"legacy,omitempty"`
	// ResumedBy is the call of the tool whose end last resumed it (a
	// resumed launched), so a replay of that end changes nothing.
	ResumedBy string `json:"resumed_by,omitempty"`
}

// Running reports whether the subagent hasn't stopped since it started.
func (sa *Subagent) Running() bool { return sa.Stopped == nil }

// SubagentIdleLimit is how long a running subagent may go without a sign
// of life (its start, one of its tools starting or ending, an open
// window of its, or the same of a subagent launched from the same
// prompt) before it is treated as stopped: an agent can end one without
// any hook saying so. MaxStoppedSubagents is how many stopped subagents
// a thread keeps (the latest stops), so one resumed later is still
// credited to the turn that launched it while turn.json stays bounded.
// A stop younger than StopGrace is never forgotten, even past those:
// its stop hook, with the report, may still be on its way (a stop can
// be seen first in another sign, such as the agent's list of the tasks
// still running). Variables for tests.
var (
	SubagentIdleLimit   = 2 * time.Hour
	MaxStoppedSubagents = 64
	StopGrace           = 10 * time.Minute
)

// subagentGroup is the key of the subagents launched from the same
// prompt of a session as sa (by its prompt ID, else its turn), whose
// signs of life count for each other: one may be waiting for another.
func subagentGroup(id string, sa Subagent) string {
	key := sa.Session + "\x00" + sa.Agent + "\x00" + sa.Lease + "\x00"
	switch {
	case sa.PromptID != "":
		return key + "p" + sa.PromptID
	case sa.Event > 0:
		return key + fmt.Sprintf("e%d", sa.Event)
	}
	return key + "i" + id
}

// ExpiredSubagents are what ExpireSubagents changed: the subagents it
// treated as stopped (no sign of life since Idle's times), those it
// forgot, and those whose record its keep updated.
type ExpiredSubagents struct {
	Idle    map[string]time.Time
	Forgot  []string
	Updated []string
}

// Changed reports whether anything changed.
func (x ExpiredSubagents) Changed() bool {
	return len(x.Idle) > 0 || len(x.Forgot) > 0 || len(x.Updated) > 0
}

// ExpireSubagents treats as stopped, at now, the running subagents with
// no sign of life for SubagentIdleLimit, and forgets the stopped ones
// past the latest MaxStoppedSubagents stops, but those younger than
// StopGrace, those holding a report for their launching tool's result
// and those keep (if not nil, asked
// only when there are too many) says to keep: those whose launching
// turn couldn't be found again if they resumed. keep may update the
// record it is given (what it looked up, so it needn't again): the
// change is kept, and listed in Updated. A subagent with a window open
// counts as alive, whatever the window's age: its capture decides. The
// caller saves t.
func (t *Turn) ExpireSubagents(now time.Time, keep func(id string, sa *Subagent) (bool, error)) (ExpiredSubagents, error) {
	var x ExpiredSubagents
	if len(t.Subagents) == 0 {
		return x, nil
	}
	last := map[string]time.Time{}
	alive := map[string]bool{}
	note := func(key string, at time.Time) {
		if at.After(last[key]) {
			last[key] = at
		}
	}
	for id, sa := range t.Subagents {
		key := subagentGroup(id, sa)
		note(key, sa.Started)
		if sa.Seen != nil {
			note(key, *sa.Seen)
		}
		if sa.Stopped != nil {
			note(key, *sa.Stopped)
		}
	}
	for _, w := range t.Windows {
		sa, ok := t.Subagents[w.Subagent]
		if w.Subagent == "" || !ok || sa.Session != w.Session || sa.Agent != w.Agent {
			continue
		}
		alive[subagentGroup(w.Subagent, sa)] = true
	}
	var stopped []string
	for id, sa := range t.Subagents {
		key := subagentGroup(id, sa)
		switch {
		case alive[key]:
			continue
		case sa.Running():
			seen := last[key]
			if now.Sub(seen) < SubagentIdleLimit {
				continue
			}
			if x.Idle == nil {
				x.Idle = map[string]time.Time{}
			}
			x.Idle[id] = seen
			at := now
			// A report recorded before its last sign of life is an
			// earlier run's, not this stop's.
			sa.Stopped, sa.ReportBatch, sa.ReportSum = &at, "", ""
			t.Subagents[id] = sa
		}
		if sa.Report == "" {
			stopped = append(stopped, id)
		}
	}
	if len(stopped) > MaxStoppedSubagents && keep != nil {
		kept := stopped[:0]
		for _, id := range stopped {
			sa := t.Subagents[id]
			before := sa
			k, err := keep(id, &sa)
			if sa != before {
				t.Subagents[id] = sa
				x.Updated = append(x.Updated, id)
			}
			if err != nil {
				return x, err
			}
			if !k {
				kept = append(kept, id)
			}
		}
		stopped = kept
	}
	slices.Sort(x.Updated)
	if len(stopped) <= MaxStoppedSubagents {
		return x, nil
	}
	// The latest stops are kept (ties by ID, so it is deterministic).
	slices.SortFunc(stopped, func(a, b string) int {
		if c := t.Subagents[b].Stopped.Compare(*t.Subagents[a].Stopped); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	// Oldest first, so ForgotTopLevel keeps the latest.
	for _, id := range slices.Backward(stopped[MaxStoppedSubagents:]) {
		if now.Sub(*t.Subagents[id].Stopped) < StopGrace {
			continue
		}
		sa := t.Subagents[id]
		delete(t.Subagents, id)
		x.Forgot = append(x.Forgot, id)
		t.RememberTopLevel(id, sa)
	}
	slices.Sort(x.Forgot)
	return x, nil
}

// Subagent returns the running subagent id of session s, if the turn
// records it under s's current lease; else nil.
func (t *Turn) Subagent(id string, s *Session) *Subagent {
	if id == "" || s == nil || s.Lease == nil {
		return nil
	}
	sa, ok := t.Subagents[id]
	if !ok || sa.Session != s.ID || sa.Agent != s.Agent || sa.Lease != s.Lease.ID {
		return nil
	}
	return &sa
}

// runsSubagent reports whether the window is a tool of a subagent that
// outlives the turn that launched it: one the turn records as running in
// the window's session, under the window's lease, that runs in the
// background or was launched from the prompt of one that does and still
// runs (a subagent's own subagent). A foreground subagent of an ending
// turn ends with it.
func (t *Turn) runsSubagent(w Window) bool {
	if w.Subagent == "" {
		return false
	}
	sa, ok := t.Subagents[w.Subagent]
	if !ok || sa.Session != w.Session || sa.Agent != w.Agent || w.Lease != "" && sa.Lease != w.Lease || !sa.Running() {
		return false
	}
	return sa.Background || t.BackgroundFrom(sa)
}

// BackgroundFrom reports whether a running background subagent of sa's
// session and lease was launched from the same prompt as sa: one with
// the same prompt ID, or, when either names none (one credited through
// the call that launched it), the same turn.
func (t *Turn) BackgroundFrom(sa Subagent) bool {
	if sa.PromptID == "" && sa.Event <= 0 {
		return false
	}
	for _, o := range t.Subagents {
		if !o.Background || !o.Running() || o.Session != sa.Session || o.Agent != sa.Agent || o.Lease != sa.Lease {
			continue
		}
		if sa.PromptID != "" && o.PromptID == sa.PromptID ||
			(sa.PromptID == "" || o.PromptID == "") && sa.Event > 0 && o.Event == sa.Event {
			return true
		}
	}
	return false
}

// PruneSubagents forgets the subagents of t, the turn of thread, whose
// session no longer holds, live, the lease they were recorded under (it
// ended, was released, revoked or resumed elsewhere: its subagents ran
// in the process that held it). It reports whether it forgot any; the
// caller saves t.
func (e *Engine) PruneSubagents(thread string, t *Turn) (bool, error) {
	if len(t.Subagents) == 0 {
		return false, nil
	}
	th, err := e.Thread(thread)
	if err != nil {
		return false, err
	}
	pruned := false
	for id, sa := range t.Subagents {
		s, err := e.Session(sa.Agent, sa.Session)
		if errors.Is(err, ErrNotFound) || errors.Is(err, store.ErrInvalidID) {
			delete(t.Subagents, id)
			pruned = true
			continue
		}
		if err != nil {
			return false, err
		}
		state := LeaseUnbound
		if s.Thread == thread {
			if state, err = e.LeaseState(s, th); err != nil {
				return false, err
			}
		}
		if state != LeaseLive || s.Lease == nil || s.Lease.ID != sa.Lease {
			delete(t.Subagents, id)
			pruned = true
		}
	}
	return pruned, nil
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
	// Actor is ActorHuman for a tool the person ran through the agent,
	// else "" (the agent's): a human window never makes a sync the
	// agent's.
	Actor string `json:"actor,omitempty"`
	// Model is the model behind the tool, recorded when it opened.
	Model string `json:"model,omitempty"`
	// LaunchesSubagents marks a tool that can launch subagents.
	LaunchesSubagents bool `json:"launches_subagents,omitempty"`
	// ParentCall is the tool call this one runs inside, if the agent
	// said.
	ParentCall string `json:"parent_call,omitempty"`
	// Turn is the prompt event of its session's turn open when it
	// opened, if any.
	Turn int64 `json:"turn,omitempty"`
	// Interrupted marks a tool whose turn the person interrupted while
	// it ran on (turn.aborted with running): it outlives its turn, and
	// is closed only by its tool.end, its limit or its session's lease.
	// While it is open, nothing a hook's sync finds can be told from its
	// writes: such syncs attribute changes to no one and no turn.
	Interrupted bool `json:"interrupted,omitempty"`
	// Background marks a tool the agent said runs on in the background
	// (turn.end or tool.end with running): its turn's end doesn't
	// abandon it, nor does the next prompt; it is closed by its tool.end,
	// its limit, its session's lease, or the session's next turn.end that
	// doesn't say running, and its writes are the agent's, credited to
	// the turn it opened in.
	Background bool `json:"background,omitempty"`
	// PromptID is the agent's ID of the turn the window opened in
	// (OpenTurn.PromptID), if it gave one: a turn.end naming that turn
	// settles the window if it is a background one, another's doesn't.
	PromptID string `json:"prompt_id,omitempty"`
	// PID and Start name the process of the lease the window opened
	// under: an abandoned window leaves a suspect while it runs.
	PID   int    `json:"pid,omitempty"`
	Start string `json:"start,omitempty"`
	// Guests are the checkouts of other threads' (or detached)
	// worktrees the tool may write in, each with a guest window there
	// (see GuestWindow), written before them.
	Guests []GuestRef `json:"guests,omitempty"`
}

// reasonTurnEnded is why a window is abandoned when its session's turn
// ended: the agent said its tools had stopped.
const reasonTurnEnded = "the turn ended while it was open"

// reasonTurnReplaced is why a window is abandoned when its session
// starts a new turn without having ended the last one: unlike a turn's
// end, that says nothing about whether its tool stopped.
const reasonTurnReplaced = "a new turn started while it was open"

// ActorHuman is Window.Actor for the person's own tool.
const ActorHuman = "human"

// IsAgent reports whether the window is an agent's tool.
func (w Window) IsAgent() bool { return w.Actor != ActorHuman }

// CommonModel returns the model every one of models names, or "" if
// there are none, any is unknown, or they differ.
func CommonModel(models []string) string {
	if len(models) == 0 {
		return ""
	}
	for _, m := range models[1:] {
		if m != models[0] {
			return ""
		}
	}
	return models[0]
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
// thread owns: credit if it is set (a subagent's tool, see
// SyncOptions.Event); else with inTurn (the caller captures the open
// turn's work, see SyncOptions.InTurn), the prompt event of the thread's
// open turn; else, or with no turn open, 0. It returns nil for no
// thread, and for an open turn that doesn't name its prompt (from before
// turns did), so blame derives it. The caller holds the thread's lock.
func (e *Engine) turnEvent(thread string, inTurn bool, credit *int64) (*int64, error) {
	if thread == "" || CheckThreadID(thread) != nil {
		return nil, nil
	}
	if credit != nil {
		n := *credit
		return &n, nil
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
func (e *Engine) setTurnEvent(thread string, inTurn bool, credit *int64, edits []Edit) error {
	ev, err := e.turnEvent(thread, inTurn, credit)
	if err != nil || ev == nil {
		return err
	}
	for i := range edits {
		if edits[i].Thread == thread && edits[i].Origin != OriginCheckout {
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
	if t.Open == nil && len(t.Windows) == 0 && t.Closing == nil && len(t.Subagents) == 0 && len(t.Launches) == 0 && len(t.Suspects) == 0 && len(t.Settled) == 0 && len(t.Unsettled) == 0 && len(t.ForgotTopLevel) == 0 {
		return e.s.RemoveFile(p)
	}
	return e.s.WriteJSON(p, t)
}

// CloseTurnHeld closes the thread's open turn, keeping its windows, and
// forgets its running subagents: the revert that calls it revokes their
// sessions. The caller holds the thread's lock. Issue 7's revert calls
// it.
func (e *Engine) CloseTurnHeld(held *store.Locks, thread string) error {
	t, err := e.Turn(thread)
	if err != nil {
		return err
	}
	if t.Open == nil && len(t.Subagents) == 0 {
		return nil
	}
	t.Open, t.Subagents = nil, nil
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
// turn has ended, whose windows are all abandoned but those of the
// subagents the turn records as running. See docs/DESIGN.md,
// "Attribution". It also returns the sessions whose stale or revoked
// leases it found.
func (e *Engine) Windows(thread string, endTurn string) ([]WindowStatus, []Session, error) {
	t, err := e.Turn(thread)
	if err != nil {
		return nil, nil, err
	}
	return e.windowStatuses(thread, t, endTurn, reasonTurnEnded)
}

func (e *Engine) windowStatuses(thread string, t *Turn, endTurn, endReason string) ([]WindowStatus, []Session, error) {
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
		case endTurn != "" && w.Session == endTurn && !t.runsSubagent(w) && !w.Interrupted && !w.Background:
			ws.Abandoned = endReason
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
// finds to no one (unknown), or to the agent of a window that stays open,
// and crediting it to the open turn, or as captureCredit says while a
// window of another turn is among them; appends the system event; closes the windows; and releases the stale
// leases it found. A failed sync is reported in the event and doesn't
// stop the rest. An interrupted capture is finished by the next one, as
// planned (without syncing again once its event is recorded), which then
// closes any other window abandoned meanwhile. While the thread has an
// unfinished revert or delete, it closes nothing, and fails if a window
// is abandoned. The caller holds ThreadLocks(thread).
func (e *Engine) CloseAbandonedHeld(ctx context.Context, held *store.Locks, thread string, endTurn string) (*Capture, []WindowStatus, error) {
	return e.closeAbandonedFor(ctx, held, thread, endTurn, reasonTurnEnded)
}

// CloseReplacedHeld is CloseAbandonedHeld for a new prompt of session
// endTurn: its windows from the turn it didn't end are abandoned, but,
// since that says nothing about whether their tools stopped, they leave
// suspects (see docs/DESIGN.md, "Guest checkouts").
func (e *Engine) CloseReplacedHeld(ctx context.Context, held *store.Locks, thread string, endTurn string) (*Capture, []WindowStatus, error) {
	return e.closeAbandonedFor(ctx, held, thread, endTurn, reasonTurnReplaced)
}

func (e *Engine) closeAbandonedFor(ctx context.Context, held *store.Locks, thread, endTurn, endReason string) (*Capture, []WindowStatus, error) {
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
		round, open, more, err := e.closeAbandonedHeld(ctx, held, thread, endTurn, endReason)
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
func (e *Engine) closeAbandonedHeld(ctx context.Context, held *store.Locks, thread, endTurn, endReason string) (c *Capture, open []WindowStatus, more bool, err error) {
	t, err := e.Turn(thread)
	if err != nil {
		return nil, nil, false, err
	}
	if len(t.Windows) == 0 && t.Closing == nil {
		return nil, nil, false, nil
	}
	statuses, stale, err := e.windowStatuses(thread, t, endTurn, endReason)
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
		// A human window never makes the capture the agent's, nor does
		// any while an interrupted one stays open (its tool may write
		// at any time); the model is named only if every agent window,
		// closed or still open, names the same one.
		author := Author{Kind: AuthorUnknown}
		var models []string
		interrupted := false
		for _, ws := range append(append([]WindowStatus(nil), open...), abandoned...) {
			interrupted = interrupted || ws.Interrupted
		}
		for _, ws := range open {
			if ws.IsAgent() && !interrupted {
				if author.Kind == AuthorUnknown {
					author = Author{Kind: AuthorAgent, Name: ws.Agent}
				}
				models = append(models, ws.Model)
			}
		}
		if author.Kind == AuthorAgent {
			for _, ws := range abandoned {
				if ws.IsAgent() {
					models = append(models, ws.Model)
				}
			}
			author.Model = CommonModel(models)
		}
		t.Closing = &Closing{Batch: store.NewID(store.PrefixBatch), Windows: abandoned, Author: author, Heads: heads, Time: e.now(), NoTurn: interrupted}
		if !interrupted {
			t.Closing.Event = t.captureCredit(append(append([]WindowStatus(nil), open...), abandoned...))
		}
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
		opts := SyncOptions{Hook: true, InTurn: !cl.NoTurn, Unknown: true, IfChanged: true}
		if cl.Author.Kind == AuthorAgent {
			opts = SyncOptions{Hook: true, InTurn: !cl.NoTurn, Agent: cl.Author.Name, Model: cl.Author.Model, IfChanged: true}
		}
		if !cl.NoTurn {
			opts.Event = cl.Event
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
		if !ws.IsAgent() || ws.Abandoned == reasonTurnEnded {
			continue
		}
		var lease *Lease
		if ws.PID != 0 {
			lease = &Lease{ID: ws.Lease, PID: ws.PID, Start: ws.Start, Seen: ws.Opened}
		}
		su, err := e.suspectOf(thread, ws.Agent, ws.Session, ws.ToolUse, lease, "")
		if err != nil {
			return nil, nil, false, err
		}
		if su != nil {
			su.Guests = ws.Guests
			t.Suspects = append(slices.DeleteFunc(t.Suspects, func(x Suspect) bool {
				return x.Session == su.Session && x.Agent == su.Agent && x.Call == su.Call
			}), *su)
		}
	}
	t.Closing = nil
	if err := e.SaveTurnHeld(held, thread, t); err != nil {
		return nil, nil, false, err
	}
	// The guest windows of the windows it closed, where the caller holds
	// their locks (a hook of the thread's session): they are abandoned as
	// their windows were.
	if err := e.closeGuestsOfHeld(ctx, held, thread, cl.Windows); err != nil {
		return nil, nil, false, err
	}
	if c.Released, err = e.releaseStaleHeld(held, thread, stale); err != nil {
		return nil, nil, false, err
	}
	return c, open, resumed, nil
}

// captureCredit returns the turn a capture credits what it finds to when
// that isn't simply the open turn: while one of the agent windows it
// closes or leaves open has a turn of its own (a background window's
// is the turn it opened in, a running subagent's its launching turn,
// any other's the open turn) other than the open turn's, any of them
// may have written what it finds, so it is the turn they all share,
// else none (0). It returns nil when every agent window is the open
// turn's, leaving the credit to the open turn, as before.
func (t *Turn) captureCredit(windows []WindowStatus) *int64 {
	var open int64
	if t.Open != nil {
		open = t.Open.Prompt
	}
	var credit *int64
	shared, other := true, false
	for _, ws := range windows {
		if !ws.IsAgent() {
			continue
		}
		ev := open
		sa, ok := t.Subagents[ws.Subagent]
		switch {
		case ws.Background:
			ev = ws.Turn
		case ws.Subagent != "" && ok && sa.Session == ws.Session && sa.Agent == ws.Agent &&
			(ws.Lease == "" || sa.Lease == ws.Lease) && (sa.Event > 0 || sa.NoTurn):
			ev = sa.Event
		}
		other = other || ev != open
		switch {
		case credit == nil:
			credit = &ev
		case *credit != ev:
			shared = false
		}
	}
	if !other {
		return nil
	}
	if !shared {
		var none int64
		return &none
	}
	return credit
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
	// Every checkout synced: what the thread's stopped suspects wrote is
	// recorded, so they go.
	if len(failed) == 0 {
		if t, err := e.Turn(thread); err == nil && (len(t.Suspects) > 0 || len(t.Unsettled) > 0) {
			if pruned, err := e.pruneSuspects(t); err != nil {
				return results, failed, err
			} else if pruned {
				if err := e.SaveTurnHeld(held, thread, t); err != nil {
					return results, failed, err
				}
			}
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
