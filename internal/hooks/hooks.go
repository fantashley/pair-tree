// Package hooks is the hook core of Pairtree's agent integrations and
// their native adapters. An integration reports an agent's lifecycle as
// events of one contract (Event); the core binds sessions to threads
// with leases, records prompts and replies, and opens and closes tool
// windows so that syncs attribute changes to the agent or the person.
// `pair-tree hook event` reads contract events as they are (RunEvent);
// `pair-tree hook claude-code` translates Claude Code's hooks (Run),
// `pair-tree hook codex` Codex's (RunCodex), and `pair-tree hook
// antigravity` the Antigravity CLI's (RunAntigravity). See
// docs/DESIGN.md, "Agent integrations", "Claude Code integration",
// "Attribution" and "Session leases".
//
// A hook never blocks the agent, except that a tool.start is denied to a
// revoked session and while a thread is being reverted: whatever fails
// is reported on stderr (and in the thread, as a system event, when a
// sync fails), and the hook exits 0.
package hooks

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/proc"
	"github.com/fantashley/pair-tree/internal/store"
)

// Options adjust Run and RunEvent for tests.
type Options struct {
	// FindAgent returns the agent's process, or nil if it can't be
	// found, when the event names none (Event.PID). nil means
	// $PAIRTREE_AGENT_PID, else the adapter's matcher.
	FindAgent func() *proc.Process
	// LockWait bounds how long a hook waits for its locks before giving
	// up (recording nothing); 0 means the adapter's wait for the event
	// (Adapter.Waits), else a minute.
	LockWait time.Duration
}

// Adapter describes the integration an event comes through: a native
// adapter, or the contract itself (Contract).
type Adapter struct {
	// Agent is the agent's name; "" takes each event's own.
	Agent string
	// Name is how messages to the person name the agent; "" means the
	// agent's name.
	Name string
	// Match recognizes the agent's process among the hook's ancestors,
	// seen through shell and package wrappers; nil means none can be.
	Match func(*proc.Info) bool
	// AnyReplacement says a new session from the process that ran
	// another takes over that one's lease whatever its source, and, if
	// no process can be found, after clear and compact (Claude Code).
	// Otherwise only clear, compact and new replace a session, and only
	// when the process was found. See docs/DESIGN.md, "Processes".
	AnyReplacement bool
	// ReplacesAny says a new session from the process that ran another
	// takes over that one's lease whatever its source, but only when the
	// process was found and the other is idle: no turn open, no
	// subagent running, no tool window open but abandoned ones (one left
	// running after its turn was interrupted counts as open: its tool
	// may still write). See sessionBusy. For Codex, whose sessions
	// share one server process that doesn't say which session replaces
	// which.
	ReplacesAny bool
	// Waits is how long an event waits for its locks, by contract
	// event, for events the agent gives a short deadline; others wait
	// a minute.
	Waits map[string]time.Duration
	// SubagentOwnTurns says the agent gives each subagent a turn ID of
	// its own, not its launching prompt's, and names no launching call:
	// each tool.start of a tool that launches subagents is queued
	// (Turn.Launches) until a subagent.start takes it, which is credited
	// to the turn the session's pending launches name, or to none
	// (Subagent.NoTurn) if they name several; without any, to the
	// session's open turn.
	SubagentOwnTurns bool
	// EditNotes says the agent's tool.start hook gives the result's
	// context to the model with the tool allowed, so every tool.start
	// asks for an edit note (an event's own edit_notes asks for one
	// through any adapter). See docs/DESIGN.md, "Edit notes".
	EditNotes bool
	// LegacyLauncher reports whether a window recorded before windows
	// said whether they launch subagents is such a tool.
	LegacyLauncher func(engine.Window) bool
}

// Contract is the adapter of `pair-tree hook event`: events name their
// agent, which has no process matcher.
var Contract = &Adapter{}

// agentProcess finds the agent's process when the event names none:
// $PAIRTREE_AGENT_PID if it is set, else the nearest ancestor process
// match recognizes. It returns nil if there is none.
func agentProcess(match func(*proc.Info) bool) *proc.Process {
	if s := os.Getenv("PAIRTREE_AGENT_PID"); s != "" {
		pid, err := strconv.Atoi(s)
		if err != nil {
			return nil
		}
		return lookupProcess(pid)
	}
	if match == nil {
		return nil
	}
	info := proc.FindAncestor(os.Getppid(), match)
	if info == nil {
		return nil
	}
	return &info.Process
}

// lookupProcess returns the process pid with its start time, or nil if
// there is none.
func lookupProcess(pid int) *proc.Process {
	if pid <= 0 {
		return nil
	}
	info, err := proc.Lookup(pid)
	if err != nil {
		return nil
	}
	return &info.Process
}

// handler runs the core on one event.
type handler struct {
	// binds counts bind's attempts: a handover committed meanwhile
	// makes it bind again, to the new owner.
	binds  int
	ctx    context.Context
	eng    *engine.Engine
	ad     *Adapter
	ev     *Event
	opts   Options
	stderr io.Writer
	res    Result
	// Set by withSession when the session can't record.
	revoked   string // its thread
	reverting string // its thread
	// Set by withSession when the session records.
	recording bool
	// returnPrompt says the event is a returning session's prompt, which
	// runs its return.
	returnPrompt bool
	// noReturn says why a displaced session can't return.
	noReturn string
	// The agent's process, once looked up.
	agent     *proc.Process
	agentDone bool
	// The checkouts the event's tool may write in as a guest, and the
	// repositories it may write in that aren't checkouts (see
	// prepareTargets).
	targets   []engine.Target
	unadopted []string
	// joined are the targets that come only from the session's joins
	// (under the lease it had when they were found), and guestsRecorded
	// says tool.start recorded its guest windows.
	joined         map[engine.GuestRef]bool
	guestsRecorded bool
	// editThread is the thread tool.start opened its window in, and
	// editSession the session: who an edit note is for.
	editThread  string
	editSession string
	// editLeft are the edit note's works that ran out of time: each is
	// closed once its work has ended (see within).
	editLeft []<-chan struct{}
	// returnSaid is what markReturning put in res.Warning and
	// res.Context, taken back if the checkout comes back meanwhile.
	returnSaid struct{ warning, context string }
	// syncedDirs are the checkouts the handler's syncs synced (owned
	// and guest ones), by project and folder: automatic push and pull
	// looks at each once the handler's locks are released.
	syncedDirs map[[2]string]bool
}

// synced notes a checkout a sync of the handler synced (nil: none).
func (h *handler) synced(r *engine.SyncResult) {
	if r == nil || r.Project == "" || r.Path == "" {
		return
	}
	if h.syncedDirs == nil {
		h.syncedDirs = map[[2]string]bool{}
	}
	h.syncedDirs[[2]string{r.Project, r.Path}] = true
}

// autoDispatch lets each project the handler synced push or pull its
// history if its refs moved (docs/DESIGN.md, "Automatic push and pull"),
// once the handler's locks are released. A project without a mapping
// costs one stat; warnings go to the person.
func (h *handler) autoDispatch() {
	seen := map[string]bool{}
	for _, pd := range slices.SortedFunc(maps.Keys(h.syncedDirs), func(a, b [2]string) int {
		return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1]))
	}) {
		for _, w := range h.eng.AutoDispatch(h.ctx, pd[0], pd[1]) {
			if seen[w] {
				continue // a project's warning, once
			}
			seen[w] = true
			h.warn("%s", w)
			msg := "Pairtree: " + w
			if h.res.Warning == "" {
				h.res.Warning = msg
			} else {
				h.res.Warning += "\n" + msg
			}
		}
	}
}

// handle runs the core on one event, returning its result. Errors are
// what the caller warns about; the result stands either way.
func (ad *Adapter) handle(ctx context.Context, eng *engine.Engine, ev *Event, opts Options, stderr io.Writer) (res Result, err error) {
	h := &handler{ctx: ctx, eng: eng, ad: ad, ev: ev, opts: opts, stderr: stderr}
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("internal error: %v", r)
		}
		res = h.res
	}()
	if ad.Agent != "" {
		ev.Agent = ad.Agent
	}
	if err := ev.Validate(); err != nil {
		return h.res, err
	}
	err = h.dispatch()
	// (Not while an edit note's work that ran out of time still reads
	// the store: it may hold the blob guard an automatic pull takes
	// alone. The tool's end dispatches then.)
	if (err == nil || !errors.Is(err, store.ErrPullPending) && !errors.Is(err, store.ErrJoinPending)) && !h.editBusy() {
		h.autoDispatch()
	}
	if errors.Is(err, store.ErrJoinPending) {
		// As for an interrupted pull: see docs/DESIGN.md, "Joining two
		// projects".
		msg := "Pairtree: an interrupted `pair-tree project join` must be finished before anything can be recorded: ask the person to run `pair-tree project join` in a terminal."
		if ev.Event == EventToolStart {
			h.res.Deny = msg
		} else {
			h.res.Warning = msg
		}
		return h.res, nil
	}
	if errors.Is(err, store.ErrPullPending) {
		// Nothing can be recorded until the pull is finished, and
		// nothing must change unrecorded: see docs/DESIGN.md, "Pull".
		// A pull from the journal's remote finishes it; one from
		// another remote refuses.
		cmd := "pair-tree remote pull"
		if name, perr := h.eng.PendingPull(); perr == nil && name != "" {
			cmd += " " + name
		}
		msg := "Pairtree: an interrupted `pair-tree remote pull` must be finished before anything can be recorded: ask the person to run `" + cmd + "` in a terminal."
		if ev.Event == EventToolStart {
			h.res.Deny = msg
		} else {
			h.res.Warning = msg
		}
		return h.res, nil
	}
	return h.res, err
}

func (h *handler) warn(format string, args ...any) {
	fmt.Fprintf(h.stderr, "pair-tree: warning: "+format+"\n", args...)
}

func (h *handler) dispatch() error {
	switch h.ev.Event {
	case EventSessionStart:
		return h.sessionStart()
	case EventPrompt, EventNotification:
		err := h.withSession(h.prompt)
		// A pending session's handover blocked by another session's tool
		// (which needs these locks to end): try again a moment later,
		// while the hook's lock wait lasts.
		for deadline := time.Now().Add(h.lockWait()); errors.Is(err, engine.ErrHandoverBlocked) && time.Now().Before(deadline); {
			select {
			case <-h.ctx.Done():
				return h.ctx.Err()
			case <-time.After(handoverRetry):
			}
			err = h.withSession(h.prompt)
		}
		if errors.Is(err, engine.ErrHandoverBlocked) {
			msg := fmt.Sprintf("Pairtree: this prompt wasn't recorded: it starts a new conversation, whose thread takes this checkout over, and %v. "+
				"The next prompt tries again.", err)
			if h.returnPrompt {
				msg = fmt.Sprintf("Pairtree: this prompt wasn't recorded: it hands this checkout back to this session's thread, and %v. "+
					"The next prompt tries again.", err)
			}
			h.warn("%s", msg)
			h.res.Warning = msg
			return nil
		}
		if h.revoked != "" {
			h.res.Warning = h.revokedReason(h.revoked)
		}
		return err
	case EventToolStart:
		return h.toolStart()
	case EventToolEnd:
		// As at its start: a session whose lease was released takes one
		// again for the sync, so its targets are found too.
		if s, err := h.session(); err == nil && s != nil && s.Thread != "" && s.Unbound == "" && s.Handover == "" {
			if err := h.prepareTargets(s, false, false); err != nil {
				h.warn("%v", err)
			}
		}
		switch h.ev.Outcome {
		case OutcomeCompleted, OutcomeFailed:
			return h.withSession(h.toolEnd)
		case OutcomeSkipped:
			return h.withSession(h.closeWindow)
		}
		// unknown: the window is left to be abandoned.
		return h.withSession(func(*store.Locks, *engine.Session, *engine.Thread) error { return nil })
	case EventSubagentStart:
		return h.withSession(h.subagentStart)
	case EventSubagentEnd:
		return h.withSession(h.subagentStop)
	case EventTurnEnd:
		return h.withSession(h.stop)
	case EventTurnAborted:
		return h.withSession(h.aborted)
	case EventSessionEnd:
		return h.sessionEnd()
	}
	return nil
}

// agentName is the name the agent's sessions, edits and messages are
// recorded under.
func (h *handler) agentName() string { return h.ev.Agent }

// displayName is how messages to the person name the agent.
func (h *handler) displayName() string {
	if h.ad.Name != "" {
		return h.ad.Name
	}
	return h.ev.Agent
}

func (h *handler) now() time.Time { return h.eng.Now().UTC() }

// findAgent returns the agent process running this hook, or nil if it
// can't be found: the event's pid, else $PAIRTREE_AGENT_PID, else the
// adapter's matcher. See docs/DESIGN.md, "Processes".
func (h *handler) findAgent() *proc.Process {
	if !h.agentDone {
		h.agentDone = true
		switch {
		case h.ev.PID > 0:
			h.agent = lookupProcess(h.ev.PID)
		case h.opts.FindAgent != nil:
			h.agent = h.opts.FindAgent()
		default:
			h.agent = agentProcess(h.ad.Match)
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
	case h.ad.Waits[h.ev.Event] > 0:
		return h.ad.Waits[h.ev.Event]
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
		// Pending owner events and committed handovers naming the
		// thread are finished before anything is recorded.
		more, err := h.eng.OwnerEventLocks(thread)
		if err != nil {
			return nil, err
		}
		keys = append(keys, more...)
		s, err := h.session()
		if err != nil {
			return nil, err
		}
		if s != nil && s.Thread != "" && s.Thread != thread {
			keys = append(keys, store.ThreadLock(s.Thread))
		}
		if s != nil && s.Handover != "" && s.Thread == thread && engine.CheckThreadID(s.Handover) == nil {
			// A pending session's first prompt hands the checkout's
			// worktree over to this thread.
			keys = append(keys, store.ThreadLock(s.Handover))
		}
		if s != nil && s.Return != nil && s.Thread == thread {
			// A returning session's first prompt hands the worktree
			// back from the thread that owns it.
			more, err := h.returnLocks(s)
			if err != nil {
				return nil, err
			}
			keys = append(keys, more...)
		}
		guests, err := h.guestKeys(thread, s)
		if err != nil {
			return nil, err
		}
		return store.SortLockKeys(append(keys, guests...)), nil
	}, fn)
	if err != nil && lctx.Err() != nil && h.ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("thread %s stayed locked for %s (a sync or another hook is running); this hook recorded nothing", thread, h.lockWait())
	}
	return err
}

// session reads this hook's session record, or returns nil if there is
// none.
func (h *handler) session() (*engine.Session, error) {
	s, err := h.eng.Session(h.agentName(), h.ev.Session)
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
	// A committed handover finished under the locks may move the session
	// to its new thread: then it runs again there.
	for attempt := 0; ; attempt++ {
		err := h.withSessionOnce(fn)
		if !errors.Is(err, errSessionMoved) || attempt == 2 {
			if errors.Is(err, errSessionMoved) {
				err = nil
			}
			return err
		}
	}
}

// handoverRetry is how long a prompt whose handover is blocked waits
// before trying again.
var handoverRetry = 250 * time.Millisecond

// errSessionMoved says a committed handover moved the session to another
// thread while the hook held its old one's locks.
var errSessionMoved = errors.New("the session moved to another thread")

func (h *handler) withSessionOnce(fn func(held *store.Locks, s *engine.Session, t *engine.Thread) error) error {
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
		if err := h.eng.FinishOwnerEventsHeld(held, thread); err != nil {
			return err
		}
		if s, err = h.session(); err != nil || s == nil {
			return err
		}
		if s.Thread != thread {
			return errSessionMoved
		}
		t, err := h.eng.Thread(thread)
		if errors.Is(err, engine.ErrNotFound) {
			if engine.Revoked(s, nil) {
				h.revoked = thread
			}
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
			if r && h.returnPrompting(s) {
				// The return waits for it, as for anything else that
				// blocks it.
				h.returnPrompt = true
				return fmt.Errorf("%w: thread %s is being reverted", engine.ErrHandoverBlocked, thread)
			}
			if r {
				h.reverting = thread
			}
			return err
		}
		if err := h.eng.CheckThreadSettled(thread); err != nil {
			if h.returnPrompting(s) {
				h.returnPrompt = true
				return fmt.Errorf("%w: %w", engine.ErrHandoverBlocked, err)
			}
			return nil
		}
		if s.Return != nil {
			// Returning: nothing is recorded but its first prompt,
			// which hands the checkout back first.
			done, err := h.returning(held, s, t)
			if err != nil || done {
				return err
			}
		}
		ok, err := h.holdLease(held, s, t)
		if err != nil || !ok {
			return err
		}
		if s.Handover != "" {
			// A pending session records nothing but its first prompt,
			// which starts its conversation's thread.
			if h.ev.Event != EventPrompt || strings.TrimSpace(h.ev.Text) == "" {
				return nil
			}
			return h.handOver(held, s, t)
		}
		h.recording = true
		if err := h.noteModel(held, s, t.ID); err != nil {
			return err
		}
		return fn(held, s, t)
	})
}

// handOver runs a pending session's handover at its first prompt: the
// checkout's worktree goes to the new conversation's thread, which
// records the prompt as its first message. See docs/DESIGN.md, "New
// conversations". A handover that can't happen yet returns an error
// wrapping engine.ErrHandoverBlocked, having recorded no prompt.
func (h *handler) handOver(held *store.Locks, s *engine.Session, t *engine.Thread) error {
	co, err := h.eng.Checkout(s.Checkout)
	if err != nil {
		return err
	}
	if h.ev.Model != "" {
		s.Model = h.ev.Model
		if err := h.eng.SaveSession(s); err != nil {
			return err
		}
	}
	_, err = h.eng.HandOverHeld(h.ctx, held, engine.HandoverOptions{
		Worktree: co.Worktree, From: t.ID, To: s.Handover, Agent: s.Agent, Session: s.ID,
		Prompt: engine.HandoverPrompt{Text: h.ev.Text, Model: h.ev.Model, Time: h.now(), PromptID: h.ev.Turn},
	})
	if errors.Is(err, engine.ErrOwned) {
		// Its thread lost the checkout meanwhile (a revert detached it):
		// the conversation isn't recorded. Having recorded nothing, the
		// session is a new conversation still: resumed, it binds afresh.
		s.Lease, s.Thread, s.Epoch, s.Handover = nil, "", 0, ""
		s.Unbound = fmt.Sprintf("its checkout %s no longer belongs to thread %s", s.Checkout, t.ID)
		msg := fmt.Sprintf("Pairtree: this prompt wasn't recorded: %s. Resume this session (or start a new one) to record it again.", s.Unbound)
		h.warn("%s", msg)
		h.res.Warning = msg
		return h.eng.SaveSession(s)
	}
	if err != nil {
		return err
	}
	h.recording = true
	return nil
}

// noteModel keeps the model the event reports: on the session's record
// for its own events, on the subagent's for a subagent's. A human tool's
// event names none.
func (h *handler) noteModel(held *store.Locks, s *engine.Session, thread string) error {
	if h.ev.Model == "" || h.ev.human() {
		return nil
	}
	if h.ev.Event == EventTurnEnd || h.ev.Event == EventTurnAborted {
		return nil // only once it is known to end the open turn (endModel)
	}
	if h.ev.Subagent == "" {
		if s.Model == h.ev.Model {
			return nil
		}
		s.Model = h.ev.Model
		return h.eng.SaveSession(s)
	}
	if h.ev.Event == EventSubagentStart {
		return nil // subagentStart records it
	}
	turn, err := h.eng.Turn(thread)
	if err != nil {
		return err
	}
	sa := turn.Subagent(h.ev.Subagent, s)
	if sa == nil || sa.Model == h.ev.Model {
		return nil
	}
	sa.Model = h.ev.Model
	turn.Subagents[h.ev.Subagent] = *sa
	return h.eng.SaveTurnHeld(held, thread, turn)
}

// effectiveModel is the model behind the event's agent tool: the
// event's, else its subagent's, if known, else the session's.
func (h *handler) effectiveModel(turn *engine.Turn, s *engine.Session) string {
	if h.ev.Model != "" {
		return h.ev.Model
	}
	if sa := turn.Subagent(h.ev.Subagent, s); sa != nil && sa.Model != "" {
		return sa.Model
	}
	return s.Model
}

// agentWindows returns the models of the turn's agent windows open, and
// whether there is any.
func agentWindows(turn *engine.Turn) ([]string, bool) {
	var models []string
	for _, w := range turn.Windows {
		if w.IsAgent() {
			models = append(models, w.Model)
		}
	}
	return models, len(models) > 0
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
		// An agent that runs no SessionStart on resume: its first hook
		// judges the return.
		r, _, err := h.returnable(s, t.ID)
		if err != nil {
			return false, err
		}
		if r != nil {
			if err := h.markReturning(s, t.ID, r); err != nil {
				return false, err
			}
			if h.ev.Event == EventPrompt {
				// Again with the owner's locks: its prompt returns.
				return false, errSessionMoved
			}
			return false, nil
		}
		h.unbind(s, fmt.Sprintf("its checkout %s no longer belongs to thread %s", s.Checkout, t.ID))
		return false, h.eng.SaveSession(s)
	}
	// A continuation whose predecessor's lease is this very process's
	// takes it over, as a resume would.
	if mine, err := h.predecessorHere(s); err != nil {
		return false, err
	} else if mine {
		if err := h.retirePredecessor(held, s, t); err != nil {
			return false, err
		}
	}
	other, _, err := h.liveHolder(held, t, s.ID, nil, false)
	if err != nil {
		return false, err
	}
	if other != nil {
		if s.Shared == nil || s.Shared.With != other.ID || s.Shared.Agent != other.Agent {
			// Another session took the thread while this one's lease
			// ended (or another holds it now): it shares the thread.
			s.Lease = nil
			if launching, err := h.launchingInProcess(t.ID, other); err != nil {
				return false, err
			} else if !launching {
				s.Shared = h.shared(t.ID, other)
				if s.Checkout != "" {
					// Its own checkout's settings decide, wherever
					// this tool runs.
					s.Shared.Checkout = s.Checkout
				}
			}
			return false, h.eng.SaveSession(s)
		}
		return false, nil
	}
	// It takes the lease: a continuation under a new ID retires its
	// predecessor first.
	if err := h.retirePredecessor(held, s, t); err != nil {
		return false, err
	}
	s.Lease = h.eng.NewLease(h.findAgent())
	return true, h.eng.SaveSession(s)
}

// checkoutOwned reports whether the session's checkout still belongs to
// a worktree the thread owns, or shares (a shared fork's). A session recorded without its checkout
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
	if w.Tombstone {
		return false, nil
	}
	if w.Owner == thread {
		return true, nil
	}
	// A shared fork's checkout: the worktree it shares.
	t, err := h.eng.Thread(thread)
	if errors.Is(err, engine.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return h.eng.Shares(t, w.ID)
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
	turn, err := h.eng.Turn(thread)
	if err != nil {
		return err
	}
	for _, w := range turn.Windows {
		if w.Interrupted {
			// A tool left running after the person interrupted its turn
			// may have written anything found now: no one's, and no
			// turn's.
			opts = engine.SyncOptions{Hook: true, IfChanged: true, Unknown: true}
			break
		}
	}
	results, failed, err := h.eng.SyncThreadHeld(h.ctx, held, thread, opts)
	if err != nil {
		return err
	}
	for i := range results {
		h.synced(&results[i])
		if made := results[i].NewConflicts(); len(made) > 0 {
			h.warn("the sync of %s made conflicts on %s: they are written in the files (pair-tree status lists them), and pair-tree resolve resolves them",
				results[i].Path, strings.Join(made, ", "))
		}
		for _, a := range results[i].Awaiting {
			if slices.Contains(results[i].NewlyAwaiting, a.Path) {
				h.warn("in %s, a submodule doesn't have the worktree's commit, and Pairtree never switches one: %s", results[i].Path, a.Advice())
			}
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

// closeReplaced closes the thread's abandoned tool windows at a new
// prompt of session: its windows from a turn it didn't end are
// abandoned, but may still be running.
func (h *handler) closeReplaced(held *store.Locks, thread, session string) error {
	c, _, err := h.eng.CloseReplacedHeld(h.ctx, held, thread, session)
	if err != nil || c == nil {
		return err
	}
	for _, f := range c.Failed {
		h.warn("%s", f)
	}
	return nil
}

// prompt records a prompt, or a notification: it closes the windows the
// last turn left open, syncs as the person, appends the prompt as a user
// message (a notification as a system message by the agent) and opens a
// turn on it, so the agent's response is credited to it. A notification
// that doesn't open a turn is only appended.
func (h *handler) prompt(held *store.Locks, s *engine.Session, t *engine.Thread) error {
	note := h.ev.Event == EventNotification
	if err := h.fixLabel(s); err != nil {
		return err
	}
	if note && !h.ev.OpensTurn {
		return h.notification(held, s, t)
	}
	if err := h.closeReplaced(held, t.ID, s.ID); err != nil {
		return err
	}
	if err := h.pruneSubagents(held, t.ID, s.ID); err != nil {
		return err
	}
	if strings.TrimSpace(h.ev.Text) == "" {
		return h.taskStopped(held, s, t.ID)
	}
	busy, err := h.syncWhileBusy(held, s, t.ID)
	if err != nil {
		return err
	}
	msg := engine.MessageOptions{Role: engine.RoleUser, Text: h.ev.Text, Sync: !busy, PromptID: h.ev.Turn, OpensTurn: engine.OpensTurn(true)}
	if note {
		// The agent wrote it, not the person: a system message, still
		// syncing first as the person, since no turn was open.
		msg.Role, msg.Author = engine.RoleSystem, h.agentName()
		if msg.Text, err = h.notificationText(t.ID, s); err != nil {
			return err
		}
	}
	ap, err := h.eng.AppendMessageHeld(h.ctx, held, t.ID, msg)
	if ap != nil {
		for i := range ap.Syncs {
			h.synced(&ap.Syncs[i])
		}
	}
	if err != nil {
		return err
	}
	for _, f := range ap.Failed {
		h.warn("%s", f)
	}
	// Once its text is decided (a report recorded since its last stop
	// makes it a short note).
	if err := h.taskStopped(held, s, t.ID); err != nil {
		return err
	}
	if !note {
		if err := h.eng.TitleFromPromptHeld(held, t.ID, h.ev.Text); err != nil {
			return err
		}
		if s.LabelNext {
			// The session's own conversation, for `session list`: its
			// first prompt. A session bound before labels existed has
			// none, and shows its thread's title.
			if s.Label == "" {
				s.Label = engine.TitleFrom(h.ev.Text)
			}
			s.LabelNext = false
			if err := h.eng.SaveSession(s); err != nil {
				return err
			}
		}
	}
	turn, err := h.eng.Turn(t.ID)
	if err != nil {
		return err
	}
	// A turn still open was interrupted: this one replaces it.
	turn.Open = &engine.OpenTurn{Session: s.ID, Agent: h.agentName(), Started: h.now(), Prompt: ap.Event.Seq, PromptID: h.ev.Turn}
	return h.eng.SaveTurnHeld(held, t.ID, turn)
}

// notification appends a notification that doesn't open a turn: a
// system message by the agent, with no sync.
func (h *handler) notification(held *store.Locks, s *engine.Session, t *engine.Thread) error {
	if strings.TrimSpace(h.ev.Text) == "" {
		return h.taskStopped(held, s, t.ID)
	}
	text, err := h.notificationText(t.ID, s)
	if err != nil {
		return err
	}
	if _, err = h.eng.AppendMessageHeld(h.ctx, held, t.ID, engine.MessageOptions{Role: engine.RoleSystem, Author: h.agentName(), Text: text, OpensTurn: engine.OpensTurn(false)}); err != nil {
		return err
	}
	return h.taskStopped(held, s, t.ID)
}

// taskStopped marks the subagent a notification says has stopped (a
// hand-back, or a task notification about it) stopped, if the thread
// records it running: an agent can end a subagent without a
// subagent.end.
func (h *handler) taskStopped(held *store.Locks, s *engine.Session, thread string) error {
	if !h.ev.Stopped || h.ev.Task == "" {
		return nil
	}
	turn, err := h.eng.Turn(thread)
	if err != nil {
		return err
	}
	sa := turn.Subagent(h.ev.Task, s)
	if sa == nil || !sa.Running() {
		return nil
	}
	now := h.now()
	sa.Stopped = &now
	// A report recorded before it ran again is an earlier run's: not
	// this stop's (a later hand-back is recorded in full).
	sa.ReportBatch, sa.ReportSum = "", ""
	turn.Subagents[h.ev.Task] = *sa
	return h.eng.SaveTurnHeld(held, thread, turn)
}

// generatedLabel matches a session label an earlier Pairtree took from
// a hand-back's or a task notification's first line.
var generatedLabel = regexp.MustCompile(`^(<agent-message from="[^"]*">|<task-notification>)$`)

// fixLabel clears a session label an earlier Pairtree took from a
// hand-back or a task notification, so `session list` shows the
// thread's title instead.
func (h *handler) fixLabel(s *engine.Session) error {
	if !generatedLabel.MatchString(s.Label) {
		return nil
	}
	s.Label = ""
	return h.eng.SaveSession(s)
}

// notificationText is what a notification is recorded as: its text, or,
// when it is about a background subagent whose report the thread
// already records (since it last stopped), a short note naming the task,
// its status and the report's event.
func (h *handler) notificationText(thread string, s *engine.Session) (string, error) {
	task := h.ev.Task
	turn, err := h.eng.Turn(thread)
	if err != nil {
		return "", err
	}
	sa := turn.Subagent(task, s)
	if sa == nil || sa.Running() || sa.ReportBatch == "" || sa.Report != "" {
		return h.ev.Text, nil
	}
	evs, err := h.eng.Events(thread)
	if err != nil {
		return "", err
	}
	for i := len(evs) - 1; i >= 0; i-- {
		ev := evs[i]
		if ev.Batch != sa.ReportBatch || ev.Subagent != task {
			continue
		}
		if h.ev.Handback {
			if strings.TrimSpace(ev.Text) != strings.TrimSpace(h.ev.Report) {
				// Not the report recorded: in full.
				return h.ev.Text, nil
			}
			return fmt.Sprintf("Hand-back from subagent %s. Its report is event %d.", task, ev.Seq), nil
		}
		text := "Task notification for task " + task
		if h.ev.Status != "" {
			text += " (" + h.ev.Status + ")"
		}
		if h.ev.Summary != "" {
			text += ": " + strings.TrimSuffix(h.ev.Summary, ".")
		}
		return fmt.Sprintf("%s. Its report is event %d.", text, ev.Seq), nil
	}
	return h.ev.Text, nil
}

// syncWhileBusy handles a prompt or a reply while a tool window is still
// open once the abandoned ones are closed (a background subagent's,
// which a turn's end leaves open): the person's sync would fail, since
// the tool may be writing. As any sync while an agent's window is open,
// it syncs as the agent instead, crediting what it finds to the turn
// that launched the subagents whose windows are open, if they all share
// one, else to the open turn; the message's heads then include it. While
// only the person's own tools are open, it syncs as the person. It
// reports whether a window was open, so the caller doesn't sync again.
func (h *handler) syncWhileBusy(held *store.Locks, s *engine.Session, thread string) (bool, error) {
	turn, err := h.eng.Turn(thread)
	if err != nil || len(turn.Windows) == 0 {
		return false, err
	}
	models, agentOpen := agentWindows(turn)
	if !agentOpen {
		return true, h.syncThread(held, thread, engine.SyncOptions{})
	}
	if credit, ok := h.backgroundCredit(turn, s, "", nil); ok {
		return true, h.syncThread(held, thread, engine.SyncOptions{Agent: h.agentName(), Event: credit, Model: engine.CommonModel(models)})
	}
	var credit *int64
	for _, w := range turn.Windows {
		if !w.IsAgent() {
			continue
		}
		sa := turn.Subagent(w.Subagent, s)
		if sa == nil || sa.Event <= 0 && !sa.NoTurn || credit != nil && *credit != sa.Event {
			credit = nil
			break
		}
		ev := sa.Event
		credit = &ev
	}
	return true, h.syncThread(held, thread, engine.SyncOptions{Agent: h.agentName(), Event: credit, Model: engine.CommonModel(models)})
}

// backgroundCredit says which turn a sync as the agent credits while
// background windows (Window.Background) are open: what it finds may be
// theirs, written for the turn they opened in, or the other open
// windows', or (own, when not nil) the closing tool's, whose window
// (skip) own stands for. It
// returns ok false when no such window is open, leaving the credit to
// the usual rules. Otherwise the credit is the turn all of them share,
// else none (event 0): a batch that tools of different turns may have
// written belongs to no one turn. A window's turn is its subagent's
// launching turn, a background window's the turn it opened in, any
// other's the open turn's (none if no turn is open).
func (h *handler) backgroundCredit(turn *engine.Turn, s *engine.Session, skip string, own *int64) (*int64, bool) {
	bg := false
	for _, w := range turn.Windows {
		if w.IsAgent() && w.Background {
			bg = true
			break
		}
	}
	if !bg {
		return nil, false
	}
	var open int64
	if turn.Open != nil {
		open = turn.Open.Prompt
	}
	var credit *int64
	shared := true
	add := func(ev int64) {
		switch {
		case credit == nil:
			credit = &ev
		case *credit != ev:
			shared = false
		}
	}
	if own != nil {
		add(*own)
	}
	for id, w := range turn.Windows {
		if id == skip || !w.IsAgent() {
			continue
		}
		switch sa := turn.Subagent(w.Subagent, s); {
		case w.Background:
			add(w.Turn)
		case sa != nil && (sa.Event > 0 || sa.NoTurn):
			add(sa.Event)
		default:
			add(open)
		}
	}
	if !shared {
		var none int64
		return &none, true
	}
	return credit, true
}

// windowKey is the window's key: the tool call's ID, or, if the agent
// didn't send one, a name no tool.end can match, so the window is
// abandoned at the end of the turn.
func (h *handler) windowKey() string {
	if h.ev.Call != "" {
		return h.ev.Call
	}
	return fmt.Sprintf("%s@%d", h.ev.Tool, h.now().UnixNano())
}

// toolStart denies the tool to a revoked session or while the thread is
// being reverted; otherwise it opens the tool's window, syncing as the
// person first if no other window is open.
func (h *handler) toolStart() error {
	s, err := h.session()
	if err != nil {
		return err
	}
	// A checkout its paths name is being reverted: whatever the session,
	// it mustn't write there.
	if reason := h.targetsReverting(); reason != "" {
		h.deny(reason)
		return nil
	}
	if s != nil && s.Return != nil {
		// A returning session's mark follows whoever records its
		// checkout now (saved under the locks, below).
		if s.Shared, err = h.returnShared(s); err != nil {
			return err
		}
	}
	if s != nil && (s.Thread == "" || s.Unbound != "") {
		// Strict mode: a session refused for sharing a thread runs no
		// tool. (A bound one that lost its lease is decided once its
		// lease is arbitrated, below: the thread may be free again.)
		if denied, err := h.denyShared(s); denied || err != nil {
			return err
		}
	}
	if s != nil && h.denyDisplaced(s) {
		return nil
	}
	if s == nil || s.Thread == "" {
		// A session not bound (its start may have met the journal) takes
		// no lock that would refuse: in a checkout, an unfinished pull or
		// join still denies its tools, as it does a bound session's.
		if err := h.journalPendingHere(); err != nil {
			return err
		}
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
	if t, err := h.eng.Thread(s.Thread); (err == nil || errors.Is(err, engine.ErrNotFound)) && engine.Revoked(s, t) {
		h.deny(h.revokedReason(s.Thread))
		return nil
	}
	if r, err := h.eng.Reverting(s.Thread); err == nil && r {
		h.deny(h.revertingReason(s.Thread))
		return nil
	}
	// The checkouts it may write in as a guest, adopting any that asks
	// to be (before any lock).
	// A session whose lease was released takes one again below, so its
	// targets are found too (its joins lapsed with that lease).
	// A pending session (whose tools aren't recorded) adopts nothing,
	// but its targets are still checked.
	if s.Thread != "" && s.Unbound == "" {
		if err := h.prepareTargets(s, s.Handover == "", true); err != nil {
			h.warn("%v", err)
		}
	}
	for _, tg := range h.targets {
		if w, err := h.eng.Worktree(tg.Worktree); err == nil {
			if reason := h.revertReason(w); reason != "" {
				h.deny(reason)
				return nil
			}
		}
	}
	if denied, err := h.denyGuestsOpen(s); denied || err != nil {
		return err
	}
	if s.Handover != "" && s.Unbound == "" {
		// Pending: nothing is recorded, but strict mode still blocks a
		// tool writing where another session writes.
		if reason := h.strictOthers(s); reason != "" {
			h.deny(reason)
			return nil
		}
	}
	err = h.withSession(func(held *store.Locks, s *engine.Session, t *engine.Thread) error {
		h.editThread = ""
		if err := h.warnUnadopted(s); err != nil {
			h.warn("%v", err)
		}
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
		if _, err := h.recoverSubagent(turn, s, t.ID); err != nil {
			return err
		}
		if sa := turn.Subagent(h.ev.Subagent, s); sa != nil {
			if !sa.Running() {
				// Its stop was blocked, or it was resumed: it runs again.
				sa.Stopped = nil
			}
			now := h.now()
			sa.Seen = &now
			turn.Subagents[h.ev.Subagent] = *sa
		}
		w := engine.Window{
			Session: s.ID, Agent: h.agentName(), Tool: h.ev.Tool, Subagent: h.ev.Subagent,
			Opened: h.now(), Limit: int64(h.windowLimit(s) / time.Second), Lease: s.Lease.ID,
			LaunchesSubagents: h.ev.LaunchesSubagents, ParentCall: h.ev.ParentCall,
			PID: s.Lease.PID, Start: s.Lease.Start,
		}
		if h.ev.human() {
			w.Actor = engine.ActorHuman
		} else {
			w.Model = h.effectiveModel(turn, s)
		}
		// The turn its work is credited to: a running subagent's
		// launching turn, else the open turn.
		w.Turn = h.launcherEvent(turn, s)
		if o := turn.Open; o != nil && o.Session == s.ID && o.Agent == s.Agent {
			w.PromptID = o.PromptID
		}
		// Checked again under the locks: a guest window, a revert or
		// a new owner may have come while the hook waited for them.
		if denied, err := h.denyGuestsOpen(s); denied || err != nil {
			return err
		}
		if reason, err := h.revalidateTargets(s); reason != "" || err != nil {
			if reason != "" {
				h.deny(reason)
			}
			return err
		}
		key := h.windowKey()
		// Its guest checkouts: each synced first, then listed on the
		// window, which is saved before their guest windows.
		if reason := h.openGuests(held, s, t.ID, key, w); reason != "" {
			h.deny(reason)
			return nil
		}
		for _, tg := range h.targets {
			w.Guests = append(w.Guests, tg.GuestRef)
		}
		turn.Windows[key] = w
		if h.ad.SubagentOwnTurns && w.LaunchesSubagents {
			// Its subagents' starts may come after its turn has ended.
			// A tool in no turn (a no-turn subagent's) queues -1, so
			// what it launches is credited to no turn too.
			ev := w.Turn
			if ev <= 0 {
				ev = -1
			}
			turn.Launches = append(h.liveLaunches(turn, s), engine.Launch{Session: s.ID, Agent: s.Agent, Lease: s.Lease.ID, Event: ev, Time: h.now()})
			if n := len(turn.Launches); n > maxLaunches {
				turn.Launches = turn.Launches[n-maxLaunches:]
			}
		}
		if err := h.eng.SaveTurnHeld(held, t.ID, turn); err != nil {
			return err
		}
		if reason := h.recordGuests(held, s, t.ID, key, w); reason != "" {
			h.deny(reason)
			h.dropGuests(held, s, key, w)
			delete(turn.Windows, key)
			return h.eng.SaveTurnHeld(held, t.ID, turn)
		}
		h.guestsRecorded = true
		h.editThread, h.editSession = t.ID, s.ID
		return nil
	})
	// Its window is open and the locks are released: an edit note, if
	// one is due, costs the tool's start nothing but its time limit.
	if err == nil && h.res.Deny == "" && h.editThread != "" {
		h.editNote()
	}
	// In strict mode a guest tool runs only once its guest windows are
	// recorded: a hook that failed before (its locks, its own window)
	// denies it.
	if !h.guestsRecorded && (err != nil || h.recording) && h.res.Deny == "" {
		if reason := h.strictUnrecorded(); reason != "" {
			h.deny(reason)
		}
	}
	switch {
	case h.revoked != "":
		h.deny(h.revokedReason(h.revoked))
	case h.reverting != "":
		h.deny(h.revertingReason(h.reverting))
	case !h.recording:
		if cur, serr := h.session(); serr == nil && cur != nil {
			if denied, derr := h.denyShared(cur); denied || derr != nil {
				return errors.Join(err, derr)
			}
			if h.denyDisplaced(cur) {
				// Resumed in another process meanwhile.
				return err
			}
		}
		h.denyIfCheckoutReverting()
	}
	return err
}

// denyDisplaced denies the tool in strict mode to a process running the
// session s whose lease names another process, and reports whether it
// did.
func (h *handler) denyDisplaced(s *engine.Session) bool {
	if h.ev.human() || !h.displacedDenied(s) {
		return false
	}
	h.deny(fmt.Sprintf("Pairtree: session %s now runs in another process (%d), which Pairtree records; this one isn't recorded, and its tools are blocked (\"shared_checkout\": \"deny\"). "+
		"For a recorded folder of its own, run `pair-tree workspace add` and start %s in the folder it prints.", s.ID, s.Lease.PID, h.displayName()))
	return true
}

// sharedHere reports whether the shared mark sh was made by this hook's
// process (or by one Pairtree couldn't find).
func (h *handler) sharedHere(sh *engine.Shared) bool {
	if sh.PID == 0 {
		return true
	}
	p := h.findAgent()
	return p != nil && p.PID == sh.PID && p.Start == sh.Start
}

// denyShared denies the tool in strict mode to the session s, marked
// shared, unless it has become a subagent's conversation its holder's
// launch covers, or the tool is a human's.
func (h *handler) denyShared(s *engine.Session) (bool, error) {
	if s.Shared == nil || h.ev.human() || !h.sharedDenied(s.Shared) {
		return false, nil
	}
	launching, err := h.launchingInProcess(s.Shared.Thread, &engine.Session{ID: s.Shared.With, Agent: s.Shared.Agent, Lease: h.holderLease(s.Shared)})
	if err != nil || launching {
		return false, err
	}
	h.deny(h.sharedReason(s.Shared) + " Its tools are blocked (\"shared_checkout\": \"deny\").")
	return true, nil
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

// journalPendingHere returns an error wrapping store.ErrPullPending (or
// store.ErrJoinPending) if the hook runs in a checkout, or names a path
// in one, while an interrupted pull's (or join's) journal exists, nil
// otherwise. Seeing a journal, it takes the blob guard alone, as any
// lock set does: that waits out a pull or join still running (for
// lockWait) and finishes an automatic one's journal, so only one left
// for a person to finish denies the tool.
func (h *handler) journalPendingHere() error {
	pending, err := h.journalPending()
	if err != nil || pending == nil || h.checkoutWorktree() == nil && !h.pathsInCheckout() {
		return err
	}
	lctx, cancel := context.WithTimeout(h.ctx, h.lockWait())
	defer cancel()
	held, err := h.eng.Store().Lock(lctx)
	if err == nil {
		return held.Release()
	}
	// The guard not taken in time (or recovery failing) must not let the
	// tool run: a journal still there denies it.
	if p, perr := h.journalPending(); perr == nil && p != nil && !errors.Is(err, store.ErrPullPending) && !errors.Is(err, store.ErrJoinPending) {
		return fmt.Errorf("%w (%v)", p, err)
	}
	return err
}

// journalPending returns store.ErrJoinPending or store.ErrPullPending if
// that journal exists (a join's first, as taking locks checks), else nil.
func (h *handler) journalPending() (error, error) {
	for _, j := range []struct {
		path string
		err  error
	}{{h.eng.Store().JoinPendingPath(), store.ErrJoinPending}, {h.eng.Store().PullPendingPath(), store.ErrPullPending}} {
		if _, err := os.Lstat(j.path); err == nil {
			return j.err, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	return nil, nil
}

// pathsInCheckout reports whether a path the event names resolves to a
// checkout.
func (h *handler) pathsInCheckout() bool {
	if len(h.ev.Paths) == 0 {
		return false
	}
	var paths []string
	for _, p := range h.ev.Paths {
		paths = append(paths, absPath(h.ev.Cwd, p))
	}
	targets, _, err := h.eng.ResolveTargets(paths, h.ev.Cwd)
	return err == nil && len(targets) > 0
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
	cwd := h.ev.Cwd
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

// deny denies the tool, telling the person too.
func (h *handler) deny(reason string) {
	h.res.Deny, h.res.Warning = reason, reason
}

func (h *handler) revokedReason(thread string) string {
	return fmt.Sprintf("Pairtree: this session was revoked because thread %s was reverted after it started, so its tools are blocked. "+
		"Exit and start a new %s session in this folder to continue from the reverted conversation.", thread, h.displayName())
}

func (h *handler) revertingReason(thread string) string {
	return fmt.Sprintf("Pairtree: thread %s is being reverted, so tools are blocked until the revert finishes. "+
		"`pair-tree thread revert %s` resumes an interrupted revert.", thread, thread)
}

// toolEnd syncs as the agent (as the person for the person's own tool,
// unless an agent's window is open) and closes the tool's window. A tool
// of a running subagent the thread's turns launched credits its edits to
// the turn that launched it. A tool that launched a subagent in the
// background marks it so (see launched).
func (h *handler) toolEnd(held *store.Locks, s *engine.Session, t *engine.Thread) error {
	if err := h.closeAbandoned(held, t.ID, ""); err != nil {
		return err
	}
	turn, err := h.eng.Turn(t.ID)
	if err != nil {
		return err
	}
	if found, err := h.recoverSubagent(turn, s, t.ID); err != nil {
		return err
	} else if found {
		if err := h.eng.SaveTurnHeld(held, t.ID, turn); err != nil {
			return err
		}
	}
	models, agentOpen := agentWindows(turn)
	var opts engine.SyncOptions
	switch {
	case !h.ev.human():
		if _, open := turn.Windows[h.ev.Call]; !open || h.ev.Call == "" {
			// Its window is gone: the model it would have recorded.
			models = append(models, h.effectiveModel(turn, s))
		}
		opts = engine.SyncOptions{Agent: h.agentName(), Model: engine.CommonModel(models)}
	case agentOpen:
		opts = engine.SyncOptions{Agent: h.agentName(), Model: engine.CommonModel(models)}
	}
	if sa := turn.Subagent(h.ev.Subagent, s); sa != nil && (sa.Event > 0 || sa.NoTurn) && opts.Agent != "" {
		opts.Event = &sa.Event
	}
	if w, ok := turn.Windows[h.ev.Call]; ok && w.Background && opts.Agent != "" && opts.Event == nil && h.ev.Call != "" {
		// A tool that ran on past its turn's end: credited to the turn
		// it opened in, not the one open now.
		ev := w.Turn
		opts.Event = &ev
	}
	if opts.Agent != "" {
		own := opts.Event
		if own == nil {
			var open int64
			if turn.Open != nil {
				open = turn.Open.Prompt
			}
			own = &open
		}
		if credit, ok := h.backgroundCredit(turn, s, h.ev.Call, own); ok {
			opts.Event = credit
		}
	}
	if err := h.syncThread(held, t.ID, opts); err != nil {
		return err
	}
	// The checkouts it may have written in as a guest: each synced,
	// crediting the session where its guest window still stands.
	var own *engine.Window
	if w, ok := turn.Windows[h.ev.Call]; ok && h.ev.Call != "" {
		own = &w
	}
	// What it started runs on: its window stays open, in the
	// background, until the agent's turn ends with nothing running; its
	// guest windows with it. If its window can't stay (a subagent's, an
	// interrupted one), they become suspects: it may still write there.
	kept := false
	if h.ev.Running {
		if kept, err = h.keepInBackground(held, s, t.ID); err != nil {
			return err
		}
	}
	mode := engine.SettleClose
	switch {
	case kept:
		mode = engine.SettleKeep
	case h.ev.Running:
		mode = engine.SettleSuspect
	}
	if err := h.settleGuests(held, s, t.ID, h.ev.Call, own, opts, mode); err != nil {
		return err
	}
	if mode == engine.SettleSuspect && own != nil && len(own.Guests) > 0 {
		// Its window closes, but its tool runs on: its own suspect
		// keeps its targets, so its late end settles them.
		lease := engine.Lease{ID: own.Lease, PID: own.PID, Start: own.Start, Seen: own.Opened}
		if err := h.eng.AddSuspectHeld(held, t.ID, engine.Suspect{Thread: t.ID, Session: s.ID, Agent: own.Agent,
			Call: h.ev.Call, Lease: lease, Since: h.now(), Guests: own.Guests}); err != nil {
			return err
		}
	}
	// Its late end shows a tool captured as abandoned has stopped,
	// unless it says it runs on.
	if !h.ev.Running {
		if err := h.eng.ClearSuspectHeld(held, t.ID, s.Agent, s.ID, h.ev.Call); err != nil {
			return err
		}
	}
	if kept {
		return nil
	}
	if l := h.ev.Launched; l != nil && l.Resumed {
		// Before the window closes: when it opened tells the earlier
		// run's stop from the resumed run's (see resumed), and a retry
		// after an interruption still finds it.
		if err := h.launched(held, s, t); err != nil {
			return err
		}
		return h.closeWindow(held, s, t)
	}
	if err := h.closeWindow(held, s, t); err != nil {
		return err
	}
	return h.launched(held, s, t)
}

// keepInBackground marks the tool.end's window a background window
// (Window.Background) instead of closing it, and reports whether it is
// one. Only the session's agent's own tool runs on in the background:
// the person's, a subagent's or an interrupted one closes as usual.
func (h *handler) keepInBackground(held *store.Locks, s *engine.Session, thread string) (bool, error) {
	turn, err := h.eng.Turn(thread)
	if err != nil {
		return false, err
	}
	w, ok := turn.Windows[h.ev.Call]
	switch {
	case !ok || h.ev.Call == "" || !w.IsAgent() || w.Interrupted || w.Subagent != "" || w.Session != s.ID || w.Agent != s.Agent:
		return false, nil
	case w.Background:
		return true, nil
	}
	w.Background = true
	turn.Windows[h.ev.Call] = w
	return true, h.eng.SaveTurnHeld(held, thread, turn)
}

// launcherEvent returns the prompt event of the turn whose work the hook
// is part of: the session's open turn, if it is the one the event's turn
// names (or the event names none and comes from no subagent), else that
// of the running subagent the event comes from, or of one launched from
// the same prompt, else that of the window of the tool call that
// launched it. It returns 0 if there is none.
func (h *handler) launcherEvent(turn *engine.Turn, s *engine.Session) int64 {
	start := h.ev.Event == EventSubagentStart
	if o := turn.Open; o != nil && o.Session == s.ID && o.Agent == s.Agent && o.Prompt > 0 {
		if h.ev.Turn != "" && o.PromptID == h.ev.Turn ||
			h.ev.Turn == "" && h.ev.Subagent == "" && !start {
			return o.Prompt
		}
	}
	if !start {
		if sa := turn.Subagent(h.ev.Subagent, s); sa != nil && sa.Event > 0 {
			return sa.Event
		}
	}
	if h.ev.Turn != "" {
		for id := range turn.Subagents {
			if sa := turn.Subagent(id, s); sa != nil && sa.PromptID == h.ev.Turn && sa.Event > 0 {
				return sa.Event
			}
		}
	}
	if start && h.ev.LaunchCall != "" {
		if w, ok := turn.Windows[h.ev.LaunchCall]; ok && w.Session == s.ID && w.Agent == s.Agent && w.Lease == s.Lease.ID && w.Turn > 0 {
			return w.Turn
		}
	}
	if start && h.ad.SubagentOwnTurns {
		if ev, ok := launchTurn(h.liveLaunches(turn, s)); ok {
			return ev
		}
		if o := turn.Open; o != nil && o.Session == s.ID && o.Agent == s.Agent && o.Prompt > 0 {
			return o.Prompt
		}
	}
	return 0
}

// maxLaunches bounds Turn.Launches.
const maxLaunches = 16

// liveLaunches returns the session's launches still pending under its
// lease, but those from before its tool window limit (a launch whose
// subagent never started). A launch naming event 0, which an older
// Pairtree saved for a tool in no turn, names -1, as one now does.
func (h *handler) liveLaunches(turn *engine.Turn, s *engine.Session) []engine.Launch {
	var out []engine.Launch
	cutoff := h.now().Add(-h.windowLimit(s))
	for _, l := range turn.Launches {
		if l.Session == s.ID && l.Agent == s.Agent && l.Lease == s.Lease.ID && l.Time.After(cutoff) {
			if l.Event == 0 {
				l.Event = -1
			}
			out = append(out, l)
		}
	}
	return out
}

// launchTurn returns the turn the session's pending launches name, if
// there are any: their prompt event if they all name the same one,
// else -1 (the subagent's turn can't be told). A launch from a tool in
// no turn names -1 itself.
func launchTurn(launches []engine.Launch) (int64, bool) {
	if len(launches) == 0 {
		return 0, false
	}
	ev := launches[0].Event
	for _, l := range launches[1:] {
		if l.Event != ev {
			return -1, true
		}
	}
	return ev, true
}

// takeLaunch removes the launch a subagent that started was credited
// to: the oldest naming its turn, else (it couldn't be told) the oldest.
func takeLaunch(turn *engine.Turn, s *engine.Session, ev int64) {
	first := -1
	for i, l := range turn.Launches {
		if l.Session != s.ID || l.Agent != s.Agent || l.Lease != s.Lease.ID {
			continue
		}
		if first < 0 {
			first = i
		}
		if l.Event == ev {
			first = i
			break
		}
	}
	if first >= 0 {
		turn.Launches = append(turn.Launches[:first:first], turn.Launches[first+1:]...)
	}
}

// launched records the subagent a tool launched in the background, if it
// did: credited to the turn that launched it, unless subagent.start
// recorded it already; either way, as running in the background. A
// subagent that stopped before this hook ran (recorded by its
// subagent.end, perhaps without its turn) gets its turn now, and its
// report is recorded. A subagent that ran in the foreground has finished:
// it is forgotten.
func (h *handler) launched(held *store.Locks, s *engine.Session, t *engine.Thread) error {
	l := h.ev.Launched
	if l == nil || l.Subagent == "" {
		return nil
	}
	if store.CheckID(l.Subagent) != nil {
		h.warn("the %s tool launched a subagent with an ID Pairtree can't record: %q", h.ev.Tool, l.Subagent)
		return nil
	}
	turn, err := h.eng.Turn(t.ID)
	if err != nil {
		return err
	}
	sa := turn.Subagent(l.Subagent, s)
	if !l.Background {
		// A foreground subagent finished: its report is this result.
		if sa != nil && !sa.Background {
			delete(turn.Subagents, l.Subagent)
			return h.eng.SaveTurnHeld(held, t.ID, turn)
		}
		return nil
	}
	if l.Resumed {
		return h.resumed(held, s, t, turn, sa, l.Subagent)
	}
	// The main agent's tool (one naming no subagent) launched it.
	top := h.ev.Subagent == ""
	if sa != nil && sa.Background && sa.Report == "" {
		if top && !sa.TopLevel {
			sa.TopLevel = true
			turn.Subagents[l.Subagent] = *sa
			return h.eng.SaveTurnHeld(held, t.ID, turn)
		}
		return nil
	}
	if sa == nil {
		sa = &engine.Subagent{Session: s.ID, Agent: h.agentName(), PromptID: h.ev.Turn, Lease: s.Lease.ID, Started: h.now()}
	}
	sa.TopLevel = sa.TopLevel || top
	if sa.Event <= 0 {
		sa.Event = h.launcherEvent(turn, s)
	}
	if sa.Event <= 0 {
		// No turn to credit: forget it.
		delete(turn.Subagents, l.Subagent)
		return h.eng.SaveTurnHeld(held, t.ID, turn)
	}
	sa.Background = true
	if turn.Subagents == nil {
		turn.Subagents = map[string]engine.Subagent{}
	}
	if !sa.Running() && sa.Report != "" {
		return h.recordReport(held, t.ID, turn, l.Subagent, sa, sa.Report)
	}
	turn.Subagents[l.Subagent] = *sa
	return h.eng.SaveTurnHeld(held, t.ID, turn)
}

// resumed records that a tool (SendMessage) resumed a subagent that had
// stopped: it runs in the background. A record with an event keeps it
// (the run's start moves it); a provisional one, or none, takes the
// turn of the prompt the tool's own hook names, else the open turn, else
// no turn, and a report it held, the earlier run's, is dropped.
// top_level comes only from the record or forgot_top_level, never from
// the tool's caller. A stop recorded before the tool's window opened
// (the earlier run's) is undone: the resumed run is running. One after
// it is the resumed run's own (a late result), and stays. With no
// window (its tool.start missed, or the window abandoned), nothing
// tells them apart, and the resume, which succeeded, wakes it. Called
// before the tool's window closes.
func (h *handler) resumed(held *store.Locks, s *engine.Session, t *engine.Thread, turn *engine.Turn, sa *engine.Subagent, id string) error {
	if h.ad.SubagentOwnTurns {
		return nil
	}
	if sa != nil && h.ev.Call != "" && sa.ResumedBy == h.ev.Call {
		// A replay of the end that resumed it: it only finishes
		// recording a report an interrupted one left held.
		if !sa.Running() && sa.Report != "" && (sa.Event > 0 || sa.NoTurn) {
			return h.recordReport(held, t.ID, turn, id, sa, sa.Report)
		}
		return nil
	}
	if sa == nil || sa.Event <= 0 && !sa.NoTurn {
		ev, err := h.promptEvent(turn, s, t.ID, h.ev.Turn)
		if err != nil {
			return err
		}
		if ev <= 0 {
			ev = h.launcherEvent(turn, s)
		}
		if sa == nil {
			now := h.now()
			sa = &engine.Subagent{Session: s.ID, Agent: h.agentName(), Lease: s.Lease.ID, Started: now, Seen: &now,
				TopLevel: turn.TakeForgotTopLevel(id, s)}
		}
		if ev > 0 {
			sa.Event, sa.PromptID = ev, h.eventPromptID(turn, s, t.ID, ev)
		} else {
			sa.Event, sa.PromptID, sa.NoTurn = 0, "", true
		}
		sa.Report = ""
	}
	sa.Background = true
	w, open := turn.Windows[h.ev.Call]
	open = open && h.ev.Call != ""
	if sa.Stopped == nil || !open || sa.Stopped.Before(w.Opened) {
		// A new run: the earlier run's report is no longer its latest,
		// as at a start.
		now := h.now()
		sa.Stopped, sa.Seen = nil, &now
		sa.Report, sa.ReportBatch, sa.ReportSum = "", "", ""
	}
	sa.ResumedBy = h.ev.Call
	if turn.Subagents == nil {
		turn.Subagents = map[string]engine.Subagent{}
	}
	if !sa.Running() && sa.Report != "" && (sa.Event > 0 || sa.NoTurn) {
		// The resumed run stopped before this result, its report held
		// while it wasn't known as background: it is now.
		return h.recordReport(held, t.ID, turn, id, sa, sa.Report)
	}
	turn.Subagents[id] = *sa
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
		Role: engine.RoleAgent, Author: sa.Agent, Text: report, Subagent: id, Turn: sa.Event, Batch: sa.ReportBatch, Model: sa.Model,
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
// as running, credited to that turn: the open one, if the event's turn
// is its prompt's, else that of a running subagent launched from the
// same prompt (it launched this one), else that of the launching tool's
// window.
func (h *handler) subagentStart(held *store.Locks, s *engine.Session, t *engine.Thread) error {
	id := h.ev.Subagent
	if store.CheckID(id) != nil {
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
	if sa := turn.Subagent(id, s); sa != nil {
		// It starts again (resumed): running, without an old report,
		// and with its turn if a stop before its launch left none.
		// A new run: an earlier run's report is no longer its latest,
		// and the same text reported again is a new report.
		sa.Stopped, sa.Report, sa.ReportBatch, sa.ReportSum = nil, "", "", ""
		now := h.now()
		sa.Seen = &now
		// A resumed run is credited to the turn that resumed it: the
		// prompt the start names (docs/DESIGN.md, "Subagents", resumed
		// subagents). A provisional record (a stop made it, no event)
		// resolves its prompt the same way.
		if !h.ad.SubagentOwnTurns && h.ev.Turn != "" && (sa.Background || sa.Event <= 0 && !sa.NoTurn) &&
			(h.ev.Turn != sa.PromptID || sa.Event <= 0) {
			ev, err := h.promptEvent(turn, s, t.ID, h.ev.Turn)
			if err != nil {
				return err
			}
			if ev > 0 {
				sa.PromptID, sa.Event, sa.NoTurn, sa.Legacy, sa.LegacyChecked = h.ev.Turn, ev, false, false, 0
			}
		}
		if sa.Event <= 0 && !sa.NoTurn {
			sa.Event = h.launcherEvent(turn, s)
			h.startedLaunch(turn, s, sa)
			if sa.Event > 0 && !h.ad.SubagentOwnTurns {
				sa.PromptID = h.eventPromptID(turn, s, t.ID, sa.Event)
			}
		}
		if sa.TopLevel && (sa.Event > 0 || sa.NoTurn) {
			// A forgotten main-agent subagent whose run has its turn
			// again: only background ones are forgotten as top_level.
			sa.Background = true
		}
		if h.ev.Background {
			sa.Background = true
		}
		if h.ev.Model != "" {
			sa.Model = h.ev.Model
		}
		turn.Subagents[id] = *sa
		return h.eng.SaveTurnHeld(held, t.ID, turn)
	}
	sa := &engine.Subagent{Session: s.ID, Agent: h.agentName(), Type: h.ev.Type,
		PromptID: h.ev.Turn, Event: h.launcherEvent(turn, s), Background: h.ev.Background, Lease: s.Lease.ID, Started: h.now(), Model: h.ev.Model}
	if sa.Event <= 0 && !h.ad.SubagentOwnTurns && h.ev.Turn != "" {
		// A forgotten subagent resumed after the turn that resumed it
		// closed: the prompt its start names.
		if sa.Event, err = h.promptEvent(turn, s, t.ID, h.ev.Turn); err != nil {
			return err
		}
	}
	launches := len(turn.Launches)
	h.startedLaunch(turn, s, sa)
	if sa.Event <= 0 && !sa.NoTurn {
		if pruned || len(turn.Launches) != launches {
			return h.eng.SaveTurnHeld(held, t.ID, turn)
		}
		return nil
	}
	if turn.Subagents == nil {
		turn.Subagents = map[string]engine.Subagent{}
	}
	if sa.TopLevel = turn.TakeForgotTopLevel(id, s); sa.TopLevel {
		sa.Background = true
	}
	turn.Subagents[id] = *sa
	return h.eng.SaveTurnHeld(held, t.ID, turn)
}

// promptEvent resolves an agent's prompt ID to the event of the turn it
// opened: the open turn's, when it is s's and has that prompt, else the
// thread's message recording it; 0 if neither.
func (h *handler) promptEvent(turn *engine.Turn, s *engine.Session, thread, promptID string) (int64, error) {
	if promptID == "" {
		return 0, nil
	}
	if o := turn.Open; o != nil && o.Session == s.ID && o.Agent == s.Agent && o.Prompt > 0 && o.PromptID == promptID {
		return o.Prompt, nil
	}
	return h.eng.PromptEvent(thread, promptID)
}

// eventPromptID returns the prompt ID that goes with event ev of s, so a
// record's prompt and event always agree: the event's own prompt, as
// the hook names it, the open turn's, or a subagent's of s credited to
// it; "" if none says.
func (h *handler) eventPromptID(turn *engine.Turn, s *engine.Session, thread string, ev int64) string {
	if h.ev.Turn != "" {
		if pe, err := h.eng.PromptEvent(thread, h.ev.Turn); err == nil && pe == ev {
			return h.ev.Turn
		}
	}
	if o := turn.Open; o != nil && o.Session == s.ID && o.Agent == s.Agent && o.Prompt == ev && o.PromptID != "" {
		return o.PromptID
	}
	for id := range turn.Subagents {
		if sa := turn.Subagent(id, s); sa != nil && sa.Event == ev && sa.PromptID != "" {
			return sa.PromptID
		}
	}
	return ""
}

// startedLaunch takes, for an agent whose subagents name no launch
// (Adapter.SubagentOwnTurns), the pending launch the subagent that
// started came from out of the turn, and marks the subagent NoTurn if
// its launching turn couldn't be told (launcherEvent returned -1).
func (h *handler) startedLaunch(turn *engine.Turn, s *engine.Session, sa *engine.Subagent) {
	if !h.ad.SubagentOwnTurns {
		return
	}
	turn.Launches = append(h.liveLaunches(turn, s), otherLaunches(turn, s)...)
	takeLaunch(turn, s, sa.Event)
	if sa.Event < 0 {
		sa.Event, sa.NoTurn = 0, true
		// Which launch it took can't be told, so neither can the
		// turns of those left.
		for i, l := range turn.Launches {
			if l.Session == s.ID && l.Agent == s.Agent {
				turn.Launches[i].Event = -1
			}
		}
	}
}

// otherLaunches returns the turn's launches that aren't s's.
func otherLaunches(turn *engine.Turn, s *engine.Session) []engine.Launch {
	var out []engine.Launch
	for _, l := range turn.Launches {
		if l.Session != s.ID || l.Agent != s.Agent {
			out = append(out, l)
		}
	}
	return out
}

// subagentStop records that the subagent stopped, and a background
// one's final report as an agent message that names it and the turn that
// launched it. Another hook can block the stop, so the subagent stays
// recorded: its later tools are still credited to its turn, and its next
// stop records its new report. A stop seen before the launching tool said
// whether the subagent runs in the background keeps the report until it
// does (see launched).
func (h *handler) subagentStop(held *store.Locks, s *engine.Session, t *engine.Thread) error {
	id := h.ev.Subagent
	if store.CheckID(id) != nil {
		return nil
	}
	turn, err := h.eng.Turn(t.ID)
	if err != nil {
		return err
	}
	report := h.ev.resolvedText(h.warn)
	if strings.TrimSpace(report) == "" {
		report = ""
	}
	sa := turn.Subagent(id, s)
	if sa == nil {
		// Its start wasn't recorded (no turn): the tool that launched it
		// may still say it runs in the background.
		sa = &engine.Subagent{Session: s.ID, Agent: h.agentName(), Type: h.ev.Type, PromptID: h.ev.Turn,
			Lease: s.Lease.ID, Started: h.now(), Model: h.ev.Model, TopLevel: turn.TakeForgotTopLevel(id, s)}
	}
	now := h.now()
	sa.Stopped = &now
	if turn.Subagents == nil {
		turn.Subagents = map[string]engine.Subagent{}
	}
	if sa.Background && (sa.Event > 0 || sa.NoTurn) {
		if report == "" {
			turn.Subagents[id] = *sa
			return h.eng.SaveTurnHeld(held, t.ID, turn)
		}
		return h.recordReport(held, t.ID, turn, id, sa, report)
	}
	sa.Report = report
	turn.Subagents[id] = *sa
	return h.eng.SaveTurnHeld(held, t.ID, turn)
}

// unrecoverable returns the test ExpireSubagents keeps subagents by:
// one launched by a message that doesn't record its prompt's ID (a
// message recorded before Event.PromptID existed), which
// recoverSubagent couldn't find again if it resumed after being
// forgotten. Such subagents are finitely many: every prompt now records
// its ID. An agent whose subagents have turns of their own can't be
// recovered anyway, so its subagents aren't kept. What it finds is saved
// on the subagent's record (engine.Subagent.Legacy), so the thread's
// events are read at most once per subagent, and only when one has no
// answer saved.
func (h *handler) unrecoverable(thread string) func(string, *engine.Subagent) (bool, error) {
	var prompts map[int64]string
	return func(_ string, sa *engine.Subagent) (bool, error) {
		if h.ad.SubagentOwnTurns || sa.Agent != h.agentName() || sa.Event <= 0 || sa.PromptID == "" {
			return false, nil
		}
		if sa.LegacyChecked == sa.Event {
			return sa.Legacy, nil
		}
		if prompts == nil {
			var err error
			if prompts, err = readPromptIDs(h.eng, thread); err != nil {
				return false, err
			}
		}
		sa.LegacyChecked, sa.Legacy = sa.Event, prompts[sa.Event] != sa.PromptID
		return sa.Legacy, nil
	}
}

// readPromptIDs reads the prompt ID each event of the thread records,
// by sequence. A variable, so tests can count the reads.
var readPromptIDs = func(eng *engine.Engine, thread string) (map[int64]string, error) {
	evs, err := eng.Events(thread)
	if err != nil {
		return nil, err
	}
	prompts := map[int64]string{}
	for _, ev := range evs {
		prompts[ev.Seq] = ev.PromptID
	}
	return prompts, nil
}

// recoverSubagent records again, in turn, the subagent of the event's
// tool that the thread no longer records (it was forgotten among older
// stops: see engine.MaxStoppedSubagents) when its hook names the prompt
// that launched it, a turn already closed: as a background subagent
// launched by that prompt's turn (the message that names it,
// Event.PromptID), so it is credited to that turn again. It reports
// whether it did; the caller saves turn. It is the main agent's
// (TopLevel) if it was when it was forgotten (Turn.ForgotTopLevel): a
// recovered subagent's hooks don't say, and a guess would let a list of
// the main agent's tasks stop a nested one.
//
// A provisional record (a stop recorded it, no launch explained it: not
// background, no turn) is upgraded the same way, keeping its
// classification; the report it held, which no turn could be credited
// with, is dropped, as pruning it would have.
func (h *handler) recoverSubagent(turn *engine.Turn, s *engine.Session, thread string) (bool, error) {
	id := h.ev.Subagent
	if id == "" || h.ev.Turn == "" || h.ad.SubagentOwnTurns || store.CheckID(id) != nil {
		// (An agent whose subagents have turns of their own names no
		// launching prompt.)
		return false, nil
	}
	sa := turn.Subagent(id, s)
	if sa != nil && (sa.Background || sa.Event > 0 || sa.NoTurn) {
		return false, nil
	}
	if _, other := turn.Subagents[id]; other && sa == nil {
		return false, nil // another session's or lease's
	}
	// The open turn's own subagent is a foreground one, unless it is
	// known as a forgotten background subagent of the main agent's
	// (resumed in that turn): in forgot_top_level, or a top_level
	// provisional record.
	known := sa != nil && sa.TopLevel || sa == nil && turn.ForgotTopLevelHas(id, s)
	if o := turn.Open; !known && o != nil && o.Session == s.ID && o.Agent == s.Agent && o.PromptID == h.ev.Turn {
		return false, nil
	}
	ev, err := h.promptEvent(turn, s, thread, h.ev.Turn)
	if err != nil || ev <= 0 {
		return false, err
	}
	if sa != nil {
		sa.Event, sa.Background, sa.PromptID, sa.Report = ev, true, h.ev.Turn, ""
		turn.Subagents[id] = *sa
		return true, nil
	}
	now := h.now()
	if turn.Subagents == nil {
		turn.Subagents = map[string]engine.Subagent{}
	}
	turn.Subagents[id] = engine.Subagent{Session: s.ID, Agent: h.agentName(), Type: h.ev.Type, PromptID: h.ev.Turn,
		Event: ev, Background: true, Lease: s.Lease.ID, Started: now, Seen: &now, Model: h.ev.Model,
		TopLevel: turn.TakeForgotTopLevel(id, s)}
	return true, nil
}

// launches reports whether the window is a tool that can launch
// subagents.
func (h *handler) launches(w engine.Window) bool {
	return w.LaunchesSubagents || h.ad.LegacyLauncher != nil && h.ad.LegacyLauncher(w)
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
		if w.Session == session && w.Agent == h.agentName() && h.launches(w) {
			launching = true
		}
	}
	for id, sa := range turn.Subagents {
		if sa.Session == session && sa.Agent == h.agentName() && !sa.Background && !launching && (!sa.Running() || !turn.BackgroundFrom(sa)) {
			delete(turn.Subagents, id)
			// A record a lifecycle hook made again for a forgotten
			// subagent of the main agent's that no launch explained:
			// it stays remembered for its next recovery.
			turn.RememberTopLevel(id, sa)
			pruned = true
		}
	}
	// Subagents silent past the limit are treated as stopped (an agent
	// can end one without any hook saying so), and those long stopped
	// are forgotten.
	before := maps.Clone(turn.Subagents)
	x, err := turn.ExpireSubagents(h.now(), h.unrecoverable(thread))
	if err != nil {
		return err
	}
	if !pruned && !x.Changed() {
		return nil
	}
	if len(x.Idle) > 0 {
		// The note first: if the turn's save fails, the next pass finds
		// them again, and the same note isn't appended twice.
		if _, err := h.eng.AppendSystemHeld(held, thread, idleText(before, x.Idle)); err != nil {
			return err
		}
	}
	return h.eng.SaveTurnHeld(held, thread, turn)
}

// idleText is the system message about subagents treated as stopped
// for want of a sign of life.
func idleText(subagents map[string]engine.Subagent, idle map[string]time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Treated as stopped, since no hook reported on them for %s (an agent can end a subagent without saying so):",
		engine.SubagentIdleLimit)
	for _, id := range slices.Sorted(maps.Keys(idle)) {
		sa := subagents[id]
		fmt.Fprintf(&b, "\n- %s (session %s", id, sa.Session)
		if sa.Event > 0 {
			fmt.Fprintf(&b, ", launched in turn #%d", sa.Event)
		}
		fmt.Fprintf(&b, "), last seen %s", idle[id].UTC().Format(time.RFC3339))
	}
	return b.String()
}

// closeWindow closes the tool's window. A skipped tool.end calls it
// alone: the tool didn't run, so there is nothing to sync.
func (h *handler) closeWindow(held *store.Locks, s *engine.Session, t *engine.Thread) error {
	if h.ev.Call == "" {
		return nil
	}
	turn, err := h.eng.Turn(t.ID)
	if err != nil {
		return err
	}
	seen := false
	if sa := turn.Subagent(h.ev.Subagent, s); sa != nil {
		// A sign of life (see engine.SubagentIdleLimit).
		now := h.now()
		sa.Seen, seen = &now, true
		turn.Subagents[h.ev.Subagent] = *sa
	}
	w, ok := turn.Windows[h.ev.Call]
	if !ok {
		if seen {
			return h.eng.SaveTurnHeld(held, t.ID, turn)
		}
		return nil
	}
	delete(turn.Windows, h.ev.Call)
	if err := h.eng.SaveTurnHeld(held, t.ID, turn); err != nil {
		return err
	}
	// Its guest windows, if a tool.end didn't settle them (skipped).
	if h.ev.Outcome == OutcomeSkipped {
		h.dropGuests(held, s, h.ev.Call, w)
	}
	return nil
}

// matchesTurn reports whether a turn.end or turn.aborted is about the
// session's open turn: any turn it has open, if the event names none;
// else only the open turn the session opened on that prompt. One that
// doesn't is late (its turn was closed, or another opened since).
func (h *handler) matchesTurn(s *engine.Session, thread string) (bool, error) {
	if h.ev.Turn == "" {
		return true, nil
	}
	turn, err := h.eng.Turn(thread)
	if err != nil {
		return false, err
	}
	o := turn.Open
	return o != nil && o.Session == s.ID && o.Agent == s.Agent && o.PromptID == h.ev.Turn, nil
}

// endModel keeps the model a turn's end reports on the session's
// record, once it is known to end the open turn: a late one's mustn't
// relabel the turn that follows.
func (h *handler) endModel(s *engine.Session) error {
	if h.ev.Model == "" || h.ev.Subagent != "" || s.Model == h.ev.Model {
		return nil
	}
	s.Model = h.ev.Model
	return h.eng.SaveSession(s)
}

// replyModel is the model a reply names: the event's, else the
// session's.
func (h *handler) replyModel(s *engine.Session) string {
	if h.ev.Model != "" {
		return h.ev.Model
	}
	return s.Model
}

// stop records the reply: it closes the windows still open as
// abandoned, syncs as the person, appends the reply as an agent message
// and closes the turn. A late turn.end only appends its reply.
func (h *handler) stop(held *store.Locks, s *engine.Session, t *engine.Thread) error {
	match, err := h.matchesTurn(s, t.ID)
	if err != nil {
		return err
	}
	if match {
		if err := h.endModel(s); err != nil {
			return err
		}
		if h.ev.Running {
			if err := h.runOn(held, s, t.ID); err != nil {
				return err
			}
		}
	}
	if !match {
		if !h.ev.Running && h.ev.Turn != "" {
			// A late turn's end that says nothing runs any more settles
			// the background windows of the turn it names.
			if err := h.settleLate(held, s, t.ID); err != nil {
				return err
			}
		}
		reply := h.ev.resolvedText(h.warn)
		if strings.TrimSpace(reply) == "" {
			return nil
		}
		_, err := h.eng.AppendMessageHeld(h.ctx, held, t.ID, engine.MessageOptions{
			Role: engine.RoleAgent, Author: h.agentName(), Text: reply, Model: h.replyModel(s),
		})
		return err
	}
	if err := h.closeAbandoned(held, t.ID, s.ID); err != nil {
		return err
	}
	if !h.ev.Running {
		// After the abandoned windows are closed, so that expired
		// windows and earlier leases' are captured as such, not
		// credited to their turn.
		if err := h.endBackground(held, s, t.ID, h.ev.Turn); err != nil {
			return err
		}
	}
	if err := h.endedSubagents(held, s, t.ID); err != nil {
		return err
	}
	if err := h.pruneSubagents(held, t.ID, s.ID); err != nil {
		return err
	}
	reply := h.ev.resolvedText(h.warn)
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
			Role: engine.RoleAgent, Author: h.agentName(), Text: reply, Sync: !busy, InTurn: true, Model: h.replyModel(s),
		})
		if err != nil {
			return err
		}
		for i := range ap.Syncs {
			h.synced(&ap.Syncs[i])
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

// endedSubagents marks stopped, at the end of the session's open turn
// whose agent lists the background subagents still running
// (Event.RunningSubagents), the running background subagents of the
// session, under its lease, that its main agent launched (TopLevel) and
// that the list leaves out: they have ended, though no hook said so. One
// with a window open is left running (its tool's end decides). As at a
// notification's stop, a report recorded before is an earlier run's. A
// subagent wrongly marked so runs again at its next tool. One the list
// names is the main agent's (the list holds only its tasks): it is
// marked TopLevel, as one recorded again after being forgotten
// (recoverSubagent) can't otherwise tell once it has dropped out of
// Turn.ForgotTopLevel.
func (h *handler) endedSubagents(held *store.Locks, s *engine.Session, thread string) error {
	if h.ev.RunningSubagents == nil {
		return nil
	}
	turn, err := h.eng.Turn(thread)
	if err != nil {
		return err
	}
	open := map[string]bool{}
	for _, w := range turn.Windows {
		if w.Subagent != "" && w.Session == s.ID && w.Agent == s.Agent {
			open[w.Subagent] = true
		}
	}
	listed := map[string]bool{}
	for _, id := range *h.ev.RunningSubagents {
		listed[id] = true
	}
	changed := false
	now := h.now()
	for id := range turn.Subagents {
		sa := turn.Subagent(id, s)
		if sa != nil && listed[id] && !sa.TopLevel {
			sa.TopLevel = true
			turn.Subagents[id] = *sa
			changed = true
		}
		if sa == nil || !sa.Running() || !sa.Background || !sa.TopLevel || listed[id] || open[id] {
			continue
		}
		sa.Stopped = &now
		sa.ReportBatch, sa.ReportSum = "", ""
		turn.Subagents[id] = *sa
		changed = true
	}
	if !changed {
		return nil
	}
	return h.eng.SaveTurnHeld(held, thread, turn)
}

// runOn marks the session's tool windows still open, at a turn's end
// whose agent says its tools run on in the background, as background
// windows, so the turn's end doesn't abandon them (Window.Background).
// A running subagent's windows go on with it anyway.
func (h *handler) runOn(held *store.Locks, s *engine.Session, thread string) error {
	ws, _, err := h.eng.Windows(thread, "")
	if err != nil {
		return err
	}
	turn, err := h.eng.Turn(thread)
	if err != nil {
		return err
	}
	changed := false
	for _, st := range ws {
		w, ok := turn.Windows[st.ToolUse]
		if !ok || st.Abandoned != "" || w.Session != s.ID || w.Agent != s.Agent || w.Subagent != "" || !w.IsAgent() || w.Interrupted || w.Background {
			continue
		}
		w.Background, changed = true, true
		turn.Windows[st.ToolUse] = w
	}
	if !changed {
		return nil
	}
	return h.eng.SaveTurnHeld(held, thread, turn)
}

// settleLate closes the background windows of the turn a late turn.end
// without running names (one already closed): abandoned windows first,
// as at any turn's end. Other turns' windows stay open.
func (h *handler) settleLate(held *store.Locks, s *engine.Session, thread string) error {
	turn, err := h.eng.Turn(thread)
	if err != nil {
		return err
	}
	found := false
	for _, w := range turn.Windows {
		if w.Background && w.Session == s.ID && w.PromptID == h.ev.Turn {
			found = true
			break
		}
	}
	if !found {
		return nil
	}
	if err := h.closeAbandoned(held, thread, ""); err != nil {
		return err
	}
	return h.endBackground(held, s, thread, h.ev.Turn)
}

// endBackground closes the session's background windows at a turn's
// end whose agent doesn't say anything runs on: their tools have ended.
// A turn.end naming a turn (promptID) settles only that turn's.
// What changed since the last sync is the agent's, credited as
// backgroundCredit says (the turn every open agent window shares, else
// none).
func (h *handler) endBackground(held *store.Locks, s *engine.Session, thread, promptID string) error {
	turn, err := h.eng.Turn(thread)
	if err != nil {
		return err
	}
	var ids []string
	for id, w := range turn.Windows {
		if w.Background && w.IsAgent() && w.Session == s.ID && w.Agent == s.Agent && w.Lease == s.Lease.ID && (promptID == "" || w.PromptID == promptID) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	credit, _ := h.backgroundCredit(turn, s, "", nil)
	models, _ := agentWindows(turn)
	opts := engine.SyncOptions{Agent: h.agentName(), Model: engine.CommonModel(models), Event: credit}
	if err := h.syncThread(held, thread, opts); err != nil {
		return err
	}
	// Their guest checkouts, settled before their windows close.
	for _, id := range ids {
		w := turn.Windows[id]
		if err := h.settleGuests(held, s, thread, id, &w, opts, engine.SettleClose); err != nil {
			return err
		}
	}
	if turn, err = h.eng.Turn(thread); err != nil {
		return err
	}
	for _, id := range ids {
		delete(turn.Windows, id)
	}
	return h.eng.SaveTurnHeld(held, thread, turn)
}

// aborted handles a turn the person interrupted. Once the agent says
// its tools have stopped, it closes the turn's windows as abandoned (but
// running background subagents'), forgets its foreground subagents, and
// closes the turn without a reply. When it says they keep running, it
// closes the turn and marks the session's open windows interrupted, so
// they outlive it. Otherwise, or for a late one, it changes nothing: the
// next prompt, turn.end or a stale lease captures them.
func (h *handler) aborted(held *store.Locks, s *engine.Session, t *engine.Thread) error {
	if h.ev.Running {
		return h.abortedRunning(held, s, t)
	}
	if !h.ev.Stopped {
		return nil
	}
	match, err := h.matchesTurn(s, t.ID)
	if err != nil || !match {
		return err
	}
	if err := h.endModel(s); err != nil {
		return err
	}
	if err := h.closeAbandoned(held, t.ID, s.ID); err != nil {
		return err
	}
	if err := h.pruneSubagents(held, t.ID, s.ID); err != nil {
		return err
	}
	turn, err := h.eng.Turn(t.ID)
	if err != nil || turn.Open == nil || turn.Open.Session != s.ID {
		return err
	}
	turn.Open = nil
	return h.eng.SaveTurnHeld(held, t.ID, turn)
}

// abortedRunning closes an interrupted turn whose tools run on: their
// windows outlive it (Window.Interrupted).
func (h *handler) abortedRunning(held *store.Locks, s *engine.Session, t *engine.Thread) error {
	match, err := h.matchesTurn(s, t.ID)
	if err != nil || !match {
		return err
	}
	if err := h.endModel(s); err != nil {
		return err
	}
	turn, err := h.eng.Turn(t.ID)
	if err != nil {
		return err
	}
	changed := false
	for id, w := range turn.Windows {
		// A running subagent's tools go on with it, as after any turn.
		// A background window outlives a turn's end anyway.
		if w.Session == s.ID && w.Agent == s.Agent && !w.Interrupted && !w.Background && w.Subagent == "" {
			w.Interrupted, changed = true, true
			turn.Windows[id] = w
		}
	}
	if turn.Open != nil && turn.Open.Session == s.ID {
		turn.Open, changed = nil, true
	}
	if !changed {
		return nil
	}
	return h.eng.SaveTurnHeld(held, t.ID, turn)
}

// sessionEnd releases the session's lease and closes its turn. Its
// windows, if any, are abandoned and closed by the next capture. The end
// of a process whose session was since resumed by another changes
// nothing.
func (h *handler) sessionEnd() error {
	s, err := h.session()
	if err == nil && s != nil && s.Thread != "" && s.Return != nil && h.returnProcess(s.Return) {
		// A returning session ended without its prompt: it returns no
		// longer (a later SessionStart judges it afresh), though its
		// process (a daemon) may live on.
		thread := s.Thread
		end := func(held *store.Locks) error {
			s, err := h.session()
			if err != nil || s == nil || s.Thread != thread || s.Return == nil || !h.returnProcess(s.Return) {
				return err
			}
			// A return committed (its prompt stopped after): finished
			// first, so the session ends with the lease it took.
			if w, err := h.eng.Worktree(s.Return.Worktree); err == nil {
				ok, err := h.eng.FinishOwnerEventHeld(held, w)
				if err != nil {
					return err
				}
				if !ok {
					return errSessionMoved
				}
			} else if !errors.Is(err, engine.ErrNotFound) {
				return err
			}
			if s, err = h.session(); err != nil || s == nil || s.Return == nil {
				return err
			}
			s.Return, s.Shared = nil, nil
			s.Unbound = fmt.Sprintf("its checkout %s no longer belongs to thread %s", s.Checkout, thread)
			return h.eng.SaveSession(s)
		}
		err := errSessionMoved
		for attempt := 0; attempt < 3 && errors.Is(err, errSessionMoved); attempt++ {
			err = h.withThreadLocks(thread, end)
		}
		if err != nil {
			return err
		}
		// A return that went through ends as any session does.
		s, err = h.session()
	}
	if err == nil && s != nil && s.Lease == nil && s.Shared != nil && h.sharedHere(s.Shared) {
		// A refused session ended: it no longer shares the checkout,
		// though its process (a daemon) may live on.
		thread := s.Shared.Thread
		return h.withThreadLocks(thread, func(held *store.Locks) error {
			s, err := h.session()
			if err != nil || s == nil || s.Lease != nil || s.Shared == nil || s.Shared.Thread != thread || !h.sharedHere(s.Shared) {
				return err
			}
			s.Shared = nil
			return h.eng.SaveSession(s)
		})
	}
	if err != nil || s == nil || s.Thread == "" || s.Lease == nil || !h.ownsLease(s.Lease) {
		return err
	}
	// A committed handover finished below moves the session to its new
	// thread, with its lease and a turn open there: it ends there, under
	// that thread's locks.
	err = errSessionMoved
	for attempt := 0; attempt < 3 && errors.Is(err, errSessionMoved); attempt++ {
		if s, err = h.session(); err != nil || s == nil || s.Thread == "" || s.Lease == nil || !h.ownsLease(s.Lease) {
			return err
		}
		err = h.endIn(s.Thread)
	}
	return err
}

// endIn ends the session bound to thread, holding its locks: its lease
// released, its turn and subagents there forgotten. It returns
// errSessionMoved if finishing a committed handover moved the session.
func (h *handler) endIn(thread string) error {
	return h.withThreadLocks(thread, func(held *store.Locks) error {
		// A committed handover or return is finished first, so it
		// doesn't open a turn for the session after it ended.
		if err := h.eng.FinishOwnerEventsHeld(held, thread); err != nil {
			return err
		}
		s, err := h.session()
		if err == nil && s != nil && s.Thread != thread && s.Thread != "" {
			return errSessionMoved
		}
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
			if sa.Session == s.ID && sa.Agent == h.agentName() {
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
