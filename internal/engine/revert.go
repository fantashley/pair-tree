package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// RevertPlan is an unfinished revert's operation record,
// threads/<id>/revert.json. While it exists the thread is reverting:
// nothing else may change it, and the worktrees it names are reserved
// (Worktree.ReservedBy = Op). See docs/DESIGN.md, "Revert".
type RevertPlan struct {
	// Op is the operation's ID; the revert event carries it.
	Op     string `json:"op"`
	Thread string `json:"thread"`
	// Target is the event reverted to (0: before the first event).
	Target int64 `json:"target"`
	// Heads are the worktrees to restore, each to its head at Target:
	// the worktrees the thread owned at Target and still owns.
	Heads Heads `json:"heads"`
	// Detach are the worktrees the thread attached after Target: the
	// revert detaches them, leaving their files alone.
	Detach []string `json:"detach"`
	// Left are the worktrees the thread owned at Target but has since
	// detached: the revert leaves them alone.
	Left []string `json:"left"`
	// Guests are the worktrees the thread has guest edits in, recorded
	// after Target, that the revert neither restores nor detaches: it
	// leaves them alone (see docs/DESIGN.md, "Guest checkouts").
	Guests []string `json:"guests,omitempty"`
	// Epoch is the thread's new revert epoch.
	Epoch int64 `json:"epoch"`
	// Author is the person the revert's edits and syncs are attributed
	// to: the one named, else Git's user.name (see revertAuthor).
	Author string `json:"author,omitempty"`
	// Batch is the batch ID of the revert event.
	Batch string `json:"batch"`
	// Restored says every worktree's revert edits are appended, so a
	// resumed revert doesn't capture again: it writes back.
	Restored bool `json:"restored,omitempty"`
	// Failed are the capture syncs that failed, saved with Restored so
	// a resumed revert still reports them in its event.
	Failed []string  `json:"failed,omitempty"`
	Time   time.Time `json:"time"`
}

// worktrees returns every worktree the plan reserves, sorted.
func (p *RevertPlan) worktrees() []string {
	ids := slices.Collect(maps.Keys(p.Heads))
	ids = append(ids, p.Detach...)
	slices.Sort(ids)
	return slices.Compact(ids)
}

// RevertOptions say what Revert does.
type RevertOptions struct {
	// To is the event to revert to; nil resumes the thread's unfinished
	// revert.
	To *int64
	// Author names the person the revert's edits and capture syncs are
	// attributed to; "" means Git's user.name.
	Author string
}

// RevertResult is what a revert did.
type RevertResult struct {
	Thread string `json:"thread"`
	Op     string `json:"op"`
	Target int64  `json:"target"`
	// Resumed says it finished an interrupted revert.
	Resumed bool `json:"resumed,omitempty"`
	// Abandoned is what closing abandoned tool windows did first.
	Abandoned *Capture `json:"abandoned,omitempty"`
	// Captured are the syncs that recorded unsynced edits first.
	Captured []SyncResult `json:"captured,omitempty"`
	// Edits counts the revert edits appended to each worktree.
	Edits map[string]int `json:"edits"`
	// Written are the syncs that wrote the restored worktrees back to
	// their checkouts.
	Written []SyncResult `json:"written,omitempty"`
	// Failed describes the syncs that failed. The revert went on: a
	// checkout that wasn't captured or written back keeps its files, and
	// its next sync records and merges them.
	Failed []string `json:"failed,omitempty"`
	// Event is the revert event, and System the system event recorded
	// with it when syncs failed.
	Event  *Event `json:"event,omitempty"`
	System *Event `json:"system,omitempty"`
	// Heads, Detached and Left are as in the event.
	Heads    Heads    `json:"heads"`
	Detached []string `json:"detached"`
	Left     []string `json:"left"`
	Guests   []string `json:"guests,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// ErrToolWindowOpen is wrapped by the error Revert returns while an
// agent's tool window that isn't abandoned is open on the thread.
var ErrToolWindowOpen = errors.New("an agent's tool is running")

// ErrUnrecordedConflictWork is wrapped by the error Revert returns while
// a checkout has changes on disk to conflicted paths, which no sync
// records and the revert would replace.
var ErrUnrecordedConflictWork = errors.New("has unrecorded changes to conflicted paths")

// ErrNoRevert is wrapped by the error Revert returns when asked to
// resume a revert of a thread that has none unfinished.
var ErrNoRevert = errors.New("has no unfinished revert")

// RevertPlanOf reads the thread's unfinished revert, or nil if it has
// none.
func (e *Engine) RevertPlanOf(thread string) (*RevertPlan, error) {
	path, err := e.threadPath(thread, RevertFile)
	if err != nil {
		return nil, err
	}
	var p RevertPlan
	if err := store.ReadJSON(path, &p); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !store.HasPrefix(p.Op, store.PrefixOp) || p.Thread != thread || p.Batch == "" {
		return nil, fmt.Errorf("%s is not a revert plan of thread %s", path, thread)
	}
	if p.Heads == nil {
		p.Heads = Heads{}
	}
	return &p, nil
}

// OwnedAt returns the worktrees the thread owned right after event
// target (0: before the first event), each with its head then, from its
// events: a message's or a revert's heads name every worktree the thread
// owned, and attaches and detaches change the set in between.
func OwnedAt(events []Event, target int64) Heads {
	owned := Heads{}
	for _, ev := range events {
		if ev.Seq > target {
			break
		}
		switch ev.Kind {
		case EventMessage, EventRevert:
			owned = maps.Clone(ev.Heads)
			if owned == nil {
				owned = Heads{}
			}
		case EventAttach:
			if ev.Head != nil {
				owned[ev.Worktree] = *ev.Head
			}
		case EventDetach:
			delete(owned, ev.Worktree)
		}
	}
	return owned
}

// detachedSince reports whether the worktree was detached from the
// thread after event target: by a detach event, or by a revert that
// detached it.
func detachedSince(events []Event, target int64, wt string) bool {
	for _, ev := range events {
		if ev.Seq <= target {
			continue
		}
		if ev.Kind == EventDetach && ev.Worktree == wt || ev.Kind == EventRevert && slices.Contains(ev.Detached, wt) {
			return true
		}
	}
	return false
}

// revertLocks returns the locks a revert of the thread needs:
// ThreadLocks, the locks of every worktree an unfinished plan names (and
// their checkouts), whether the thread still owns them or not, and the
// thread of each of those worktrees' pending owner events, which the
// revert records first. A worktree the plan names that is gone (a
// finished revert released it before it could delete its plan, and it
// was deleted since) needs no lock.
func (e *Engine) revertLocks(thread string) ([]store.LockKey, error) {
	owned, err := e.ListWorktrees(thread)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for _, w := range owned {
		ids = append(ids, w.ID)
	}
	p, err := e.RevertPlanOf(thread)
	if err != nil {
		return nil, err
	}
	if p != nil {
		ids = append(ids, p.worktrees()...)
	}
	slices.Sort(ids)
	keys := []store.LockKey{store.ThreadLock(thread)}
	// A worktree the thread detached whose detach event is still
	// pending: the revert records it first (pendingOwnerEvents).
	others, err := e.pendingElsewhere(thread)
	if err != nil {
		return nil, err
	}
	for _, w := range others {
		keys = append(keys, w.ownerEventLocks()...)
	}
	for _, id := range slices.Compact(ids) {
		w, err := e.Worktree(id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		keys = append(keys, w.ownerEventLocks()...)
		for _, ref := range w.Checkouts {
			keys = append(keys, store.CheckoutLock(ref.ID))
		}
	}
	return store.SortLockKeys(keys), nil
}

// pendingElsewhere returns the worktrees the thread doesn't own whose
// pending owner event is the thread's (a detach not yet in its log).
func (e *Engine) pendingElsewhere(thread string) ([]Worktree, error) {
	all, err := e.ListWorktrees("")
	if err != nil {
		return nil, err
	}
	var out []Worktree
	for _, w := range all {
		if w.Owner != thread && (w.PendingEvent != nil && w.PendingEvent.Thread == thread || w.Handover != nil && w.Handover.From == thread) {
			out = append(out, w)
		}
	}
	return out, nil
}

// Revert restores the thread and the worktrees it owns to the state
// recorded at event opts.To, or, with opts.To nil, resumes its unfinished
// revert. See docs/DESIGN.md, "Revert":
//
//  1. Lock every checkout of every worktree the thread owns, those
//     worktrees and the thread (and, resuming, every worktree the plan
//     names), and read everything again under the locks.
//  2. Check: refuse while a tool window that isn't abandoned is open
//     (closing the abandoned ones first), or while a checkout has
//     unrecorded changes to conflicted paths.
//  3. Plan: write revert.json, then reserve each worktree it names.
//  4. Revoke: raise the thread's epoch and close its turn.
//  5. Capture: sync every checkout, so unsynced edits are recorded.
//  6. Restore: append revert edits turning each worktree's head into
//     its manifest at the target, write the checkouts back, and detach
//     the worktrees attached after the target (if the thread still owns
//     them).
//  7. Record the revert event, clear the reservations and delete
//     revert.json.
//
// Every step can be repeated, so a revert interrupted at any point is
// finished by resuming it, which follows the saved plan.
func (e *Engine) Revert(ctx context.Context, thread string, opts RevertOptions) (*RevertResult, error) {
	if _, err := e.Thread(thread); err != nil {
		return nil, err
	}
	var res *RevertResult
	err := e.s.WithLocks(ctx, func() ([]store.LockKey, error) {
		return e.revertLocks(thread)
	}, func(held *store.Locks) error {
		var err error
		res, err = e.revertHeld(ctx, held, thread, opts)
		return err
	})
	return res, err
}

func (e *Engine) revertHeld(ctx context.Context, held *store.Locks, thread string, opts RevertOptions) (*RevertResult, error) {
	t, err := e.Thread(thread)
	if err != nil {
		return nil, err
	}
	p, err := e.RevertPlanOf(thread)
	if err != nil {
		return nil, err
	}
	res := &RevertResult{Thread: thread, Edits: map[string]int{}}
	switch {
	case p == nil && opts.To == nil:
		return nil, fmt.Errorf("thread %s %w: give --to EVENT to revert it", thread, ErrNoRevert)
	case p != nil && opts.To != nil && *opts.To != p.Target:
		return nil, fmt.Errorf("thread %s %w to #%d (%s): resume it with `pair-tree thread revert %s` first",
			thread, ErrReverting, p.Target, RevertFile, thread)
	case p != nil:
		res.Resumed = true
	default:
		if err := e.CheckThreadSettled(thread); err != nil {
			return nil, err
		}
		// A fork an unfinished `workspace add --fork` is making owns its
		// worktree only once the add finishes.
		if err := e.checkNoForkAdd(thread); err != nil {
			return nil, err
		}
		// Record the owner events still pending, so the events the plan
		// reads are complete, and none is appended after the revert.
		owned, err := e.ListWorktrees(thread)
		if err != nil {
			return nil, err
		}
		others, err := e.pendingElsewhere(thread)
		if err != nil {
			return nil, err
		}
		owned = append(owned, others...)
		for i := range owned {
			if err := e.finishOwnerEvent(held, &owned[i]); err != nil {
				return nil, err
			}
		}
		// 2. Check.
		if res.Abandoned, err = e.checkRevertable(ctx, held, thread); err != nil {
			return res, err
		}
		// 3. Plan.
		if p, err = e.planRevert(ctx, t, *opts.To, opts.Author); err != nil {
			return res, err
		}
		if err := e.atStep("revert-plan"); err != nil {
			return res, err
		}
		if err := e.saveRevertPlan(p); err != nil {
			return res, err
		}
	}
	res.Op, res.Target = p.Op, p.Target
	res.Failed = slices.Clone(p.Failed)
	res.Heads, res.Detached, res.Left, res.Guests = Heads{}, nonNil(p.Detach), nonNil(p.Left), p.Guests
	// The plan's locks, which a new plan's worktrees and their pending
	// owner events may add to; a resumed revert takes them first.
	keys, err := e.revertLocks(thread)
	if err != nil {
		return res, err
	}
	if err := e.checkHeld(held, "reverting thread "+thread, keys); err != nil {
		return res, fmt.Errorf("%w; `pair-tree thread revert %s` resumes it", err, thread)
	}

	ev, err := e.revertEvent(held, p)
	if err != nil {
		return res, err
	}
	if ev == nil {
		if err := e.runRevert(ctx, held, p, res); err != nil {
			return res, err
		}
	} else {
		// 7. Recorded already: only the cleanup is left.
		res.Event = ev
		if ev.Heads != nil {
			res.Heads = ev.Heads
		}
	}
	// 7. Clear the reservations and the plan.
	for _, id := range p.worktrees() {
		if err := e.atStep("revert-unreserve"); err != nil {
			return res, err
		}
		_, restored := p.Heads[id]
		if err := e.setReservation(id, p.Op, "", restored); err != nil && !errors.Is(err, ErrNotFound) {
			return res, err
		}
	}
	if err := e.atStep("revert-clear"); err != nil {
		return res, err
	}
	path, err := e.threadPath(thread, RevertFile)
	if err != nil {
		return res, err
	}
	if err := e.s.RemoveFile(path); err != nil {
		return res, err
	}
	return res, nil
}

// openWindowsAdvice describes the tool windows that keep a revert from
// running and what ends them. A window left running after the person
// interrupted its turn (Window.Interrupted) isn't ended by interrupting
// again: it closes at its tool's end or its limit, or when its session's
// lease is released.
func openWindowsAdvice(open []WindowStatus) string {
	var running, interrupted []string
	sessions := map[string]bool{}
	var release []string
	var until time.Time
	for _, ws := range open {
		tool := ws.Tool
		if tool == "" {
			tool = "a tool"
		}
		d := fmt.Sprintf("%s (%s, %s, open since %s)", tool, ws.ToolUse, ws.Agent, ws.Opened.Local().Format(time.TimeOnly))
		if !ws.Interrupted {
			running = append(running, d)
			continue
		}
		interrupted = append(interrupted, d)
		if end := ws.Opened.Add(ws.LimitDuration()); end.After(until) {
			until = end
		}
		if key := ws.Agent + " " + ws.Session; !sessions[key] {
			sessions[key] = true
			release = append(release, fmt.Sprintf("`pair-tree session release %s`", ws.Session))
		}
	}
	var parts []string
	if len(running) > 0 {
		parts = append(parts, strings.Join(running, ", ")+
			"; it may be writing: stop the agent (interrupt or exit it), then revert again")
	}
	if len(interrupted) > 0 {
		parts = append(parts, strings.Join(interrupted, ", ")+
			" left running after its turn was interrupted; it may still be writing, and interrupting or exiting the agent doesn't end it: "+
			"revert again once it ends or passes its tool window limit (at "+until.Local().Format(time.TimeOnly)+
			"), or release its session ("+strings.Join(release, ", ")+
			") to close it as abandoned (stop the command first: only the changes found when the window is closed are recorded as unknown, "+
			"and what it writes after that is recorded by later syncs like any other edit)")
	}
	return strings.Join(parts, "; ")
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// checkRevertable closes the thread's abandoned tool windows, then
// refuses while one is still open, or while a checkout of a worktree the
// thread owns has unrecorded changes to conflicted paths. The caller
// holds ThreadLocks(thread).
func (e *Engine) checkRevertable(ctx context.Context, held *store.Locks, thread string) (*Capture, error) {
	c, open, err := e.CloseAbandonedHeld(ctx, held, thread, "")
	if err != nil {
		return nil, err
	}
	if len(open) > 0 {
		return c, fmt.Errorf("thread %s: %w: %s", thread, ErrToolWindowOpen, openWindowsAdvice(open))
	}
	owned, err := e.ListWorktrees(thread)
	if err != nil {
		return c, err
	}
	// Another session writing in one of its checkouts as a guest.
	for i := range owned {
		if err := e.checkNoGuestsHeld(held, &owned[i]); err != nil {
			return c, fmt.Errorf("%w: %v", ErrToolWindowOpen, err)
		}
	}
	for i := range owned {
		cos, err := e.Checkouts(&owned[i])
		if err != nil {
			return c, err
		}
		head, err := e.Head(owned[i].ID)
		if err != nil {
			return c, err
		}
		for j := range cos {
			// Only a conflicted path can hold unrecorded work: a
			// checkout with no conflict in the head, its last sync or
			// an interrupted one isn't looked at (an unavailable one is
			// then the capture's to report).
			co := &cos[j]
			conflicted := len(conflictStatuses(head.Manifest)) > 0 || len(conflictStatuses(co.Synced.Manifest)) > 0 ||
				co.Pending != nil && len(conflictStatuses(co.Pending.Synced.Manifest)) > 0
			if !conflicted {
				continue
			}
			if co.Pending != nil {
				// An interrupted sync's writeback isn't the person's
				// work: finish it (or drop it) first.
				if err := e.recoverForCheck(ctx, held, co, &owned[i]); err != nil {
					return c, err
				}
			}
			paths, err := e.unrecordedHeld(ctx, &cos[j], &owned[i])
			if err != nil {
				return c, fmt.Errorf("looking for unrecorded changes in %s: %w", cos[j].Path, err)
			}
			if len(paths) > 0 {
				return c, fmt.Errorf("checkout %s at %s %w (%s): resolve the conflicts (`pair-tree resolve`), then revert again",
					cos[j].ID, cos[j].Path, ErrUnrecordedConflictWork, strings.Join(paths, ", "))
			}
		}
	}
	return c, nil
}

// recoverForCheck finishes or drops the interrupted sync in co.Pending,
// as a sync would first, and reads the checkout again into co. The
// caller holds the checkout's, its worktree's and the thread's locks.
func (e *Engine) recoverForCheck(ctx context.Context, held *store.Locks, co *Checkout, w *Worktree) error {
	repo, err := gitx.Open(ctx, co.Path)
	if err != nil {
		return fmt.Errorf("checkout %s: %w", co.ID, err)
	}
	if _, err := EnsureExcluded(ctx, repo); err != nil {
		return fmt.Errorf("excluding Pairtree's generated folders in %s: %w", co.Path, err)
	}
	if err := e.recoverSync(held, co, w, &SyncResult{}); err != nil {
		return fmt.Errorf("finishing an interrupted sync of %s: %w", co.Path, err)
	}
	fresh, err := e.Checkout(co.ID)
	if err != nil {
		return err
	}
	*co = *fresh
	return nil
}

// planRevert works out a revert of thread t to event target. The caller
// holds ThreadLocks(t.ID).
func (e *Engine) planRevert(ctx context.Context, t *Thread, target int64, author string) (*RevertPlan, error) {
	events, err := e.Events(t.ID)
	if err != nil {
		return nil, err
	}
	var last int64
	if n := len(events); n > 0 {
		last = events[n-1].Seq
	}
	if target < 0 || target > last {
		return nil, fmt.Errorf("thread %s has no event #%d (its events are #1 to #%d)", t.ID, target, last)
	}
	owned, err := e.ListWorktrees(t.ID)
	if err != nil {
		return nil, err
	}
	if author == "" {
		author = revertAuthor(ctx, owned)
	}
	at := OwnedAt(events, target)
	p := &RevertPlan{
		Op: store.NewID(store.PrefixOp), Thread: t.ID, Target: target, Heads: Heads{},
		Detach: []string{}, Left: []string{}, Epoch: t.Epoch + 1, Author: author,
		Batch: store.NewID(store.PrefixBatch), Time: e.now(),
	}
	now := map[string]bool{}
	for _, w := range owned {
		h, ok := at[w.ID]
		switch {
		case !ok:
			p.Detach = append(p.Detach, w.ID)
		case detachedSince(events, target, w.ID):
			// Owned at the target and now, but not throughout: another
			// thread (another conversation, after a handover) may have
			// written it in between, so it is left as it is.
		default:
			now[w.ID] = true
			p.Heads[w.ID] = h
		}
	}
	for _, id := range slices.Sorted(maps.Keys(at)) {
		if !now[id] {
			p.Left = append(p.Left, id)
		}
	}
	// The worktrees it wrote in as a guest after the target, which it
	// leaves alone.
	var since time.Time
	for _, ev := range events {
		if ev.Seq == target {
			since = ev.Time
		}
	}
	guests, err := e.GuestEditsOf(t.ID, since)
	if err != nil {
		return nil, err
	}
	for _, ge := range guests {
		if _, ok := p.Heads[ge.Worktree]; ok || slices.Contains(p.Detach, ge.Worktree) || slices.Contains(p.Guests, ge.Worktree) {
			continue
		}
		p.Guests = append(p.Guests, ge.Worktree)
	}
	// Each target head must be in the worktree's log.
	for id, h := range p.Heads {
		head, err := e.Head(id)
		if err != nil {
			return nil, err
		}
		if h > head.Seq {
			return nil, fmt.Errorf("event #%d names worktree %s at record %d, but its head is %d", target, id, h, head.Seq)
		}
	}
	return p, nil
}

// revertAuthor returns the person a revert is attributed to when no one
// is named: Git's user.name in the first checkout of the worktrees that
// has one, as a sync there would use, else in the user's configuration,
// else $USER.
func revertAuthor(ctx context.Context, owned []Worktree) string {
	for _, w := range owned {
		for _, ref := range w.Checkouts {
			repo, err := gitx.Open(ctx, ref.Path)
			if err != nil {
				continue
			}
			if name, ok, err := repo.Config(ctx, "user.name"); err == nil && ok && name != "" {
				return name
			}
		}
	}
	return defaultUserName(ctx)
}

func (e *Engine) saveRevertPlan(p *RevertPlan) error {
	path, err := e.threadPath(p.Thread, RevertFile)
	if err != nil {
		return err
	}
	return e.s.WriteJSON(path, p)
}

// setReservation sets the worktree's reservation to to if it is from;
// it leaves any other alone. Restored (a release by a revert that
// restored the worktree) adds its head to Worktree.Reverts in the
// same write.
func (e *Engine) setReservation(id, from, to string, restored bool) error {
	w, err := e.Worktree(id)
	if err != nil {
		return err
	}
	if w.ReservedBy != from {
		return nil
	}
	w.ReservedBy = to
	if restored {
		head, err := e.Head(id)
		if err != nil {
			return err
		}
		if n := len(w.Reverts); n == 0 || w.Reverts[n-1] < head.Seq {
			w.Reverts = append(w.Reverts, head.Seq)
		}
	}
	path, err := e.worktreePath(id, WorktreeFile)
	if err != nil {
		return err
	}
	return e.s.WriteJSON(path, w)
}

// revertEvent returns the plan's revert event if the thread's log has it.
func (e *Engine) revertEvent(held *store.Locks, p *RevertPlan) (*Event, error) {
	events, err := e.Events(p.Thread)
	if err != nil {
		return nil, err
	}
	for i := range events {
		if events[i].Kind == EventRevert && events[i].Op == p.Op {
			// Its writer may have stopped before its fsync.
			log, err := e.eventsLog(p.Thread)
			if err != nil {
				return nil, err
			}
			if err := log.Sync(held); err != nil {
				return nil, err
			}
			return &events[i], nil
		}
	}
	return nil, nil
}

// runRevert runs steps 3 (the reservations) to 7 (the event) of the
// plan, each of which can be repeated.
func (e *Engine) runRevert(ctx context.Context, held *store.Locks, p *RevertPlan, res *RevertResult) error {
	// 3. Reserve.
	for _, id := range p.worktrees() {
		w, err := e.Worktree(id)
		if err != nil {
			return err
		}
		if w.ReservedBy == p.Op {
			continue
		}
		if w.ReservedBy != "" {
			return fmt.Errorf("worktree %s is reserved by another revert (%s)", id, w.ReservedBy)
		}
		if err := e.atStep("revert-reserve"); err != nil {
			return err
		}
		if err := e.setReservation(id, "", p.Op, false); err != nil {
			return err
		}
	}
	// 4. Revoke: the sessions bound at an older epoch can't record.
	t, err := e.Thread(p.Thread)
	if err != nil {
		return err
	}
	if t.Epoch < p.Epoch {
		if err := e.atStep("revert-revoke"); err != nil {
			return err
		}
		e.touchRevoked(t)
		t.Epoch = p.Epoch
		if err := e.saveThread(t); err != nil {
			return err
		}
	}
	if err := e.atStep("revert-turn"); err != nil {
		return err
	}
	if err := e.CloseTurnHeld(held, p.Thread); err != nil {
		return err
	}
	syncOpts := SyncOptions{Author: p.Author, Revert: p.Op}
	checkouts := func(ids []string) ([]CheckoutRef, error) {
		var out []CheckoutRef
		for _, id := range ids {
			w, err := e.Worktree(id)
			if err != nil {
				return nil, err
			}
			out = append(out, w.Checkouts...)
		}
		return out, nil
	}
	restore := slices.Sorted(maps.Keys(p.Heads))
	if !p.Restored {
		// 5. Capture: every checkout of every worktree the plan names
		// that the thread still owns. A worktree detached already (by
		// an interrupted run) isn't the thread's to sync.
		var capture []string
		for _, id := range p.worktrees() {
			w, err := e.Worktree(id)
			if err != nil {
				return err
			}
			if w.Owner == p.Thread {
				capture = append(capture, id)
			}
		}
		refs, err := checkouts(capture)
		if err != nil {
			return err
		}
		for _, ref := range refs {
			if err := e.atStep("revert-capture"); err != nil {
				return err
			}
			sr, err := e.SyncHeld(ctx, held, ref.ID, syncOpts)
			if err != nil {
				if ctx.Err() != nil || isStopped(err) {
					return err
				}
				res.Failed = append(res.Failed, fmt.Sprintf("capturing checkout %s at %s: %v", ref.ID, ref.Path, err))
				continue
			}
			res.Captured = append(res.Captured, *sr)
		}
		// 6. Restore each worktree's manifest at its target head.
		for _, id := range restore {
			n, err := e.restoreWorktree(ctx, held, p, id)
			if err != nil {
				return err
			}
			res.Edits[id] = n
		}
		if err := e.atStep("revert-restored"); err != nil {
			return err
		}
		p.Restored, p.Failed = true, slices.Clone(res.Failed)
		if err := e.saveRevertPlan(p); err != nil {
			return err
		}
	}
	// Write the restored worktrees back to their checkouts.
	refs, err := checkouts(restore)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		if err := e.atStep("revert-writeback"); err != nil {
			return err
		}
		sr, err := e.SyncHeld(ctx, held, ref.ID, syncOpts)
		if err != nil {
			if ctx.Err() != nil || isStopped(err) {
				return err
			}
			res.Failed = append(res.Failed, fmt.Sprintf("writing back checkout %s at %s: %v", ref.ID, ref.Path, err))
			continue
		}
		res.Written = append(res.Written, *sr)
	}
	// Detach the worktrees attached after the target, if still owned.
	for _, id := range p.Detach {
		if err := e.revertDetach(held, p, id); err != nil {
			return err
		}
	}
	// 7. Record.
	for _, id := range restore {
		head, err := e.Head(id)
		if err != nil {
			return err
		}
		res.Heads[id] = head.Seq
	}
	// A worktree left alone that the thread still owns (detached since
	// the target, and attached again) keeps its head in the event, so
	// the events still say the thread owns it.
	for _, id := range p.Left {
		w, err := e.Worktree(id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if w.Owner != p.Thread || w.Tombstone {
			continue
		}
		if err := e.checkHeld(held, "reading the head of "+id, []store.LockKey{store.WorktreeLock(id)}); err != nil {
			return err
		}
		head, err := e.Head(id)
		if err != nil {
			return err
		}
		res.Heads[id] = head.Seq
	}
	res.Event = &Event{Kind: EventRevert, Op: p.Op, Target: p.Target, Heads: res.Heads,
		Detached: p.Detach, Left: p.Left, Guests: p.Guests, Batch: p.Batch}
	evs := []*Event{res.Event}
	if len(res.Failed) > 0 {
		res.System = &Event{Kind: EventMessage, Role: RoleSystem, Author: "pair-tree", Heads: res.Heads,
			Text: fmt.Sprintf("While reverting, %s, so %s may hold files from before the revert; the next sync records and merges them:\n%s",
				plural(len(res.Failed), "a sync failed", "syncs failed"),
				plural(len(res.Failed), "that checkout", "those checkouts"), strings.Join(res.Failed, "\n"))}
		evs = append(evs, res.System)
	}
	if err := e.atStep("revert-record"); err != nil {
		return err
	}
	return e.AppendEventsHeld(held, p.Thread, evs...)
}

// restoreWorktree appends the revert edits that turn the worktree's head
// into its manifest at the plan's target head, as one batch, and returns
// how many it appended: none if it is there already.
func (e *Engine) restoreWorktree(ctx context.Context, held *store.Locks, p *RevertPlan, id string) (int, error) {
	if err := e.checkHeld(held, "restoring worktree "+id, []store.LockKey{store.WorktreeLock(id)}); err != nil {
		return 0, err
	}
	w, err := e.Worktree(id)
	if err != nil {
		return 0, err
	}
	if w.Owner != p.Thread {
		return 0, fmt.Errorf("worktree %s, which revert %s restores, is owned by %q, not %s", id, p.Op, w.Owner, p.Thread)
	}
	head, err := e.Head(id)
	if err != nil {
		return 0, err
	}
	target, err := e.StateAt(id, p.Heads[id])
	if err != nil {
		return 0, err
	}
	author := Author{Kind: AuthorHuman, Name: p.Author}
	if author.Name == "" {
		author = Author{Kind: AuthorUnknown}
	}
	now := e.now()
	var edits []Edit
	seq := head.Seq
	next := head.Manifest.Clone()
	paths := slices.Collect(maps.Keys(head.Manifest))
	for path := range target.Manifest {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	for _, path := range slices.Compact(paths) {
		before, after := entryAt(head.Manifest, path), entryAt(target.Manifest, path)
		if before.Equal(after) {
			continue
		}
		seq++
		ed := Edit{Seq: seq, Time: now, Op: OpWrite, Path: path, Before: before, After: after,
			Thread: p.Thread, Author: author, Origin: OriginRevert}
		if after == nil {
			ed.Op = OpDelete
		} else {
			// The state it restores, for blame.
			ed.Src = &StateRef{Worktree: id, Seq: target.Seq}
		}
		if err := next.Apply(ed); err != nil {
			return 0, err
		}
		edits = append(edits, ed)
	}
	if err := e.setTurnEvent(p.Thread, false, nil, edits); err != nil {
		return 0, err
	}
	log, err := e.s.WorktreeLog(id, EditsLog)
	if err != nil {
		return 0, err
	}
	if len(edits) == 0 {
		// An interrupted run may have appended the edits and stopped
		// before its fsync: make them durable before the event names
		// the head they reach.
		return 0, log.Sync(held)
	}
	if err := e.atStep("revert-restore"); err != nil {
		return 0, err
	}
	batch := store.NewID(store.PrefixBatch)
	records := make([]any, len(edits))
	for i := range edits {
		edits[i].Batch = batch
		records[i] = &edits[i]
	}
	b, err := log.Append(held, batch, records)
	if err != nil {
		return 0, err
	}
	// A failure leaves a stale cache, which readers rebuild.
	if headPath, err := e.worktreePath(id, HeadFile); err == nil {
		e.s.WriteJSON(headPath, State{Seq: seq, Offset: b.End, Manifest: next})
	}
	return len(edits), nil
}

// revertDetach detaches a worktree the plan detaches, if the thread
// still owns it, finishing a pending owner event first. It records no
// detach event: the revert event names it. The reservation stays.
func (e *Engine) revertDetach(held *store.Locks, p *RevertPlan, id string) error {
	w, err := e.Worktree(id)
	if err != nil {
		return err
	}
	if w.PendingEvent != nil || w.Handover != nil {
		if err := e.finishOwnerEvent(held, w); err != nil {
			return err
		}
	}
	if w.Owner != p.Thread {
		return nil
	}
	if err := e.atStep("revert-detach"); err != nil {
		return err
	}
	w.Owner = ""
	path, err := e.worktreePath(id, WorktreeFile)
	if err != nil {
		return err
	}
	return e.s.WriteJSON(path, w)
}

// touchRevoked saves again the records of the sessions bound to thread t
// at its current epoch, which the revert is about to revoke, so their
// Updated says when they ended (session list shows sessions that ended
// lately). Sessions revoked by an earlier revert are left alone. It is
// best effort: a session record it can't read or write (another
// session's, damaged) never stops the revert. The caller holds the
// thread's lock.
func (e *Engine) touchRevoked(t *Thread) {
	sessions, err := e.ThreadSessions(t.ID)
	if err != nil {
		return
	}
	for _, s := range sessions {
		if s.Epoch >= t.Epoch {
			_ = e.SaveSession(&s)
		}
	}
}
