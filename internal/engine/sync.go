package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// SyncOptions say whom a sync attributes its edits to. See
// docs/DESIGN.md, "Attribution".
type SyncOptions struct {
	// Author names the person who made the changes. "" means Git's
	// user.name in the checkout.
	Author string
	// Agent names the agent that made the changes, instead of a person.
	// It must pass store.CheckObjectID.
	Agent string
	// IfChanged skips the transaction when there is nothing to record or
	// write back, instead of appending an empty batch. watch uses it.
	IfChanged bool
	// Unknown attributes the edits to no one (author kind unknown), as
	// the capture that closes abandoned tool windows does.
	Unknown bool
	// Resolve resolves conflicts in the same transaction: for each
	// conflicted path, the side to record (ResolveDisk, ResolveOurs or
	// ResolveTheirs). See docs/DESIGN.md, "Conflicts".
	Resolve map[string]string
	// Revert is the ID of the revert operation running the sync: only
	// its own syncs may change a worktree it reserves, or one whose
	// owner thread it is reverting.
	Revert string
	// Hook says an agent integration's hook runs the sync and has dealt
	// with the owner thread's tool windows itself: it closed the
	// abandoned ones and chose the author. Any other sync of a worktree
	// whose owner thread has tool windows open first closes the
	// abandoned ones (CloseAbandonedHeld, which needs the thread's
	// ThreadLocks), then refuses with ErrToolRunning while any is still
	// open, since an agent may be writing.
	Hook bool
	// InTurn says the sync captures the work of the owner thread's open
	// turn (a hook's sync, a capture of abandoned windows, the sync
	// before the turn's reply): its edits name the turn's prompt event
	// (Edit.Event). Any other sync's edits name none (0), even while a
	// turn is open, since that turn may have been left open by a session
	// that is gone.
	InTurn bool
	// Event, if set, is the event the sync's edits are credited to
	// (Edit.Event) instead, whatever InTurn says: the prompt event of
	// the turn that launched the subagent whose tool the sync follows,
	// which may have ended (see Turn.Subagents).
	Event *int64
	// Model is the model behind the agent's edits (Author.Model), if
	// known; only with Agent.
	Model string
	// GuestThread, set by a hook of a session whose thread doesn't own
	// the worktree, is that thread: the sync credits it (with
	// Edit.Guest) when the session is the checkout's one writer. See
	// docs/DESIGN.md, "Guest checkouts".
	GuestThread string
	// Session is the hook's session, agent/id: whose windows are its own
	// among the checkout's writers.
	Session string

	// thread, when set, is the thread the edits credit instead of the
	// owner ("" for none), and guest says it is a guest's.
	thread *string
	// settling is the guest window key whose closing end runs this
	// sync (see SettleGuestHeld).
	settling string
	guest    bool
}

// SyncResult is what a sync did.
type SyncResult struct {
	Checkout string `json:"checkout"`
	Worktree string `json:"worktree"`
	Project  string `json:"project,omitempty"`
	Path     string `json:"path"`
	// Thread is the thread the edits name: the worktree's owner, or a
	// guest's (Guest); "" if the worktree is detached or no one could be
	// credited.
	Thread string `json:"thread,omitempty"`
	Guest  bool   `json:"guest,omitempty"`
	Author Author `json:"author"`
	// Recovered is the interrupted sync this one found, if any.
	Recovered *Recovered `json:"recovered,omitempty"`
	// Batches are the transactions run: the sync's own, then one for
	// each round of saves rescued during the one before.
	Batches []BatchResult `json:"batches"`
	// UpToDate says the sync appended no batch: IfChanged found nothing
	// to do, or the only change was a submodule that reconciled.
	UpToDate bool `json:"up_to_date,omitempty"`
	// Abandoned is what closing the owner thread's abandoned tool
	// windows did first, if there were any.
	Abandoned *Capture `json:"abandoned,omitempty"`
	// Seq is the worktree record the checkout's last-synced state is at.
	Seq int64 `json:"seq"`
	// Conflicts are the worktree's unresolved conflicts after the sync,
	// and Unrecorded the paths of theirs changed on disk, which no sync
	// records until the conflict is resolved.
	Conflicts  []ConflictStatus `json:"conflicts,omitempty"`
	Unrecorded []string         `json:"unrecorded,omitempty"`
	// Commits are the commit records appended for new commits in the
	// checkout.
	Commits []CommitRecord `json:"commits,omitempty"`
	// CommitsFailed is the commit HEAD pointed at when recording the
	// new commits failed (a warning says why); "" if it didn't fail or
	// HEAD couldn't be read.
	CommitsFailed string `json:"commits_failed,omitempty"`
	// Awaiting are the submodule paths the checkout awaits after the
	// sync (see AwaitingStatus), and NewlyAwaiting those of them that
	// weren't awaiting the same before it.
	Awaiting      []AwaitingStatus `json:"awaiting,omitempty"`
	NewlyAwaiting []string         `json:"newly_awaiting,omitempty"`
	Warnings      []string         `json:"warnings,omitempty"`
}

// Recovered describes an interrupted sync that a sync found in the
// checkout record. Finished says its batch was in the log, so it was
// finished; otherwise nothing had been published, and it was dropped.
type Recovered struct {
	Batch    string   `json:"batch"`
	Finished bool     `json:"finished"`
	Written  []string `json:"written,omitempty"`
	Kept     []string `json:"kept,omitempty"`
	Rescued  []string `json:"rescued,omitempty"`
}

// BatchResult is one sync transaction.
type BatchResult struct {
	Batch string `json:"batch"`
	// Edits are the records appended: the local changes.
	Edits []Edit `json:"edits"`
	// Written are the paths written back: the worktree's changes, and
	// rescued saves.
	Written []string `json:"written,omitempty"`
	// Kept are paths where the planned entry wasn't installed because a
	// save got there first; the next sync records the save.
	Kept []string `json:"kept,omitempty"`
	// Rescued are paths saved while the writeback ran, moved to rescue
	// slots; the next transaction records them.
	Rescued []string `json:"rescued,omitempty"`
	// Set aside are paths whose unrecorded changes (they were
	// conflicted) the writeback moved to rescue slots marked kept, which
	// no sync records.
	SetAside []string `json:"set_aside,omitempty"`
	// Conflicts are the paths the batch made conflicts, and Resolved
	// those whose conflicts it resolved.
	Conflicts []string `json:"conflicts,omitempty"`
	Resolved  []string `json:"resolved,omitempty"`
}

// NewConflicts returns the paths the sync's batches made conflicts and
// left unresolved.
func (r *SyncResult) NewConflicts() []string {
	var out []string
	for _, b := range r.Batches {
		out = append(out, b.Conflicts...)
	}
	slices.Sort(out)
	out = slices.Compact(out)
	return slices.DeleteFunc(out, func(p string) bool {
		return !slices.ContainsFunc(r.Conflicts, func(c ConflictStatus) bool { return c.Path == p })
	})
}

// scanSources returns the manifests whose paths a scan of a checkout
// looks at besides the ones Git lists: what the last sync left on disk
// (conflicted paths included), and the worktree's head (conflicts'
// paths, and their disk forms).
func scanSources(synced Synced, head Manifest) (Manifest, Manifest) {
	s := synced.View()
	for p, ent := range synced.Manifest {
		s[p] = ent
	}
	h, _ := diskFiles(head)
	for p, ent := range head {
		h[p] = ent
	}
	return s, h
}

// ErrCantSync is wrapped by the error a sync returns for a result it
// can't write in the checkout: a path inside a nested repository, a
// file in the way of a folder, names a file system that ignores case
// can't tell apart. The sync records and writes nothing.
var ErrCantSync = errors.New("can't be written in this checkout")

// ErrNotConflicted is wrapped by the error resolve returns for a path
// that has no conflict.
var ErrNotConflicted = errors.New("has no unresolved conflict")

// ErrConflictNotShown is wrapped by the error resolve returns for a
// conflict the checkout's last sync didn't write: it changed in the
// worktree since.
var ErrConflictNotShown = errors.New("the checkout doesn't show this conflict as the worktree has it yet")

// ErrConflictChanged is wrapped by the error resolve returns when asked
// to take a side of a conflict whose files changed on disk: that would
// replace unrecorded work.
var ErrConflictChanged = errors.New("taking a side would replace the change")

// maxRounds bounds how many transactions one sync runs: its own, then
// one per round of saves rescued during the one before.
const maxRounds = 4

// FindCheckout returns the checkout whose folder is dir or the nearest
// folder above it that is a checkout, and its worktree.
func (e *Engine) FindCheckout(dir string) (*Worktree, *CheckoutRef, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, nil, err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, nil, err
	}
	wts, err := e.listWorktrees("", false)
	if err != nil {
		return nil, nil, err
	}
	type hit struct {
		w   *Worktree
		ref CheckoutRef
	}
	byPath := map[string]hit{}
	for i := range wts {
		for _, ref := range wts[i].Checkouts {
			byPath[ref.Path] = hit{&wts[i], ref}
		}
	}
	for d := real; ; d = filepath.Dir(d) {
		if h, ok := byPath[d]; ok {
			return h.w, &h.ref, nil
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	return nil, nil, &notCheckoutError{path: real}
}

// ErrNotCheckout is wrapped by the error a command returns for a folder
// that isn't in a checkout (FindCheckout) or isn't one (AdoptStatus). The
// error wraps ErrNotFound too. The CLI exits 3 for it.
var ErrNotCheckout = errors.New("not in a checkout")

type notCheckoutError struct{ path string }

func (e *notCheckoutError) Error() string {
	return fmt.Sprintf("%s is not in a checkout (pair-tree adopt adopts a repository's folder as one; pair-tree worktree mount makes a new one)", e.path)
}

func (e *notCheckoutError) Is(target error) bool {
	return target == ErrNotCheckout || target == ErrNotFound
}

// SyncLocks returns the locks a sync of the checkout needs: the
// checkout's, its worktree's, and the owner thread's, if any. Hooks that
// hold a larger set call SyncHeld under it.
func (e *Engine) SyncLocks(worktree, checkout string) ([]store.LockKey, error) {
	w, err := e.Worktree(worktree)
	if err != nil {
		return nil, err
	}
	keys := []store.LockKey{store.CheckoutLock(checkout), store.WorktreeLock(w.ID)}
	if w.Owner != "" {
		keys = append(keys, store.ThreadLock(w.Owner))
	}
	return store.SortLockKeys(keys), nil
}

// syncPlan returns the locks a sync of the checkout needs: SyncLocks,
// and, unless opts.Hook, while the owner thread has tool windows open,
// ThreadLocks(owner), so the sync can close the abandoned ones.
func (e *Engine) syncPlan(worktree, checkout string, opts SyncOptions) ([]store.LockKey, error) {
	keys, err := e.SyncLocks(worktree, checkout)
	if err != nil {
		return keys, err
	}
	w, err := e.Worktree(worktree)
	if err != nil {
		return nil, err
	}
	if w.PendingEvent != nil || w.Handover != nil {
		// The sync finishes them first.
		keys = store.SortLockKeys(append(keys, w.ownerEventLocks()...))
	}
	if opts.Hook {
		return keys, nil
	}
	windows, err := e.hasWindows(w.Owner)
	if err != nil || !windows {
		return keys, err
	}
	more, err := e.ThreadLocks(w.Owner)
	if err != nil {
		return nil, err
	}
	return store.SortLockKeys(append(keys, more...)), nil
}

// Sync syncs the checkout at dir (or the nearest folder above it that is
// one) with its worktree, holding SyncLocks (and ThreadLocks of the
// owner while it has tool windows open). See SyncHeld.
func (e *Engine) Sync(ctx context.Context, dir string, opts SyncOptions) (*SyncResult, error) {
	w, ref, err := e.FindCheckout(dir)
	if err != nil {
		return nil, err
	}
	var res *SyncResult
	err = e.s.WithLocks(ctx, func() ([]store.LockKey, error) {
		return e.syncPlan(w.ID, ref.ID, opts)
	}, func(held *store.Locks) error {
		var err error
		res, err = e.SyncHeld(ctx, held, ref.ID, opts)
		return err
	})
	if err == nil && len(res.Commits) > 0 {
		// The index is a cache, caught up by any reader: a failure here
		// costs nothing.
		if idx, ierr := e.CommitIndex(ctx, w.Project); ierr != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("indexing commits: %v", ierr))
		} else {
			res.Warnings = append(res.Warnings, idx.Warnings...)
		}
	}
	if err == nil {
		// The project's history may follow its code (docs/DESIGN.md,
		// "Automatic push and pull"); nothing without a mapping.
		res.Warnings = append(res.Warnings, e.AutoDispatch(ctx, w.Project, ref.Path)...)
	}
	return res, err
}

// SyncHeld syncs a checkout with its worktree. The caller holds the
// checkout's, worktree's and owner thread's locks (SyncLocks), taken in
// this store; SyncHeld reads everything again under them.
//
// An interrupted sync found in the record is finished first (or dropped,
// if it published nothing). Then the sync scans the folder, records the
// local changes (disk ≠ last synced) as one batch of edits, and writes
// the worktree's changes (head ≠ last synced) back by displacement, as a
// transaction: see docs/DESIGN.md, "Sync transactions". Saves that raced
// the writeback are rescued and recorded by another transaction right
// after. A path changed on both sides fails the sync before anything is
// written (ErrBothChanged), as does a change that would need a type
// merge (ErrCantSync).
//
// Unless opts.Hook, a sync of a worktree whose owner thread has tool
// windows open first closes the abandoned ones (CloseAbandonedHeld,
// which needs ThreadLocks(owner) held too), then refuses with
// ErrToolRunning while any window is still open.
//
// The context can stop a sync only before its transaction is saved;
// after that it runs to the end.
func (e *Engine) SyncHeld(ctx context.Context, held *store.Locks, checkout string, opts SyncOptions) (*SyncResult, error) {
	var gs *guestSync
	res, err := e.syncHeldGuests(ctx, held, checkout, opts, &gs)
	if ferr := gs.finish(e, held, err != nil); ferr != nil && err == nil {
		err = ferr
	}
	return res, err
}

func (e *Engine) syncHeldGuests(ctx context.Context, held *store.Locks, checkout string, opts SyncOptions, gsp **guestSync) (*SyncResult, error) {
	co, err := e.Checkout(checkout)
	if err != nil {
		return nil, err
	}
	w, err := e.Worktree(co.Worktree)
	if err != nil {
		return nil, err
	}
	if w.Tombstone {
		return nil, fmt.Errorf("worktree %s: %w", w.ID, ErrNotFound)
	}
	if !slices.Contains(w.Checkouts, CheckoutRef{ID: co.ID, Path: co.Path}) {
		return nil, fmt.Errorf("checkout %s: %w (worktree %s doesn't list it)", co.ID, ErrNotFound, w.ID)
	}
	want, err := e.SyncLocks(w.ID, co.ID)
	if err != nil {
		return nil, err
	}
	for _, k := range want {
		if !held.HoldsIn(e.s, k) {
			return nil, fmt.Errorf("syncing checkout %s: %w: %s", co.ID, store.ErrLockNotHeld, k)
		}
	}
	if w.PendingEvent != nil || w.Handover != nil {
		if e.checkHeld(held, "", w.ownerEventLocks()) == nil {
			// A committed handover's events (and an owner event)
			// precede any edit the sync records.
			if err := e.finishOwnerEvent(held, w); err != nil {
				return nil, err
			}
		} else if w.Handover != nil {
			// Its new owner's thread may not exist yet: nothing is
			// recorded for it before its first prompt.
			return nil, fmt.Errorf("checkout %s: %w: worktree %s's handover to thread %s isn't finished yet; `pair-tree sync %s` finishes it",
				co.ID, ErrHandoverPending, w.ID, w.Handover.To, co.Path)
		}
	}
	if err := e.checkSyncAllowed(w, opts); err != nil {
		return nil, err
	}
	// The caller's own choice (guests below may make a sync unknown).
	explicitUnknown := opts.Unknown && !opts.Hook
	// Guests in the checkout: whom the sync credits. See docs/DESIGN.md,
	// "Guest checkouts".
	if *gsp, err = e.decideGuests(held, w, co.ID, &opts); err != nil {
		return nil, err
	}
	thread := w.Owner
	if opts.thread != nil {
		thread = *opts.thread
	}
	repo, err := gitx.Open(ctx, co.Path)
	if err != nil {
		return nil, fmt.Errorf("checkout %s: %w", co.ID, err)
	}
	author, err := syncAuthor(ctx, repo, opts)
	if err != nil {
		return nil, err
	}
	res := &SyncResult{Checkout: co.ID, Worktree: w.ID, Project: w.Project, Path: co.Path, Thread: thread, Guest: opts.guest, Author: author, Batches: []BatchResult{}}

	// While a tool window is open, only the hooks capture: see
	// docs/DESIGN.md, "Attribution".
	if !opts.Hook && w.Owner != "" {
		if explicitUnknown {
			// Closing windows captures what they wrote, credited by
			// their own rules, in every checkout of the thread: a sync
			// that credits no one leaves them alone instead.
			if windows, err := e.hasWindows(w.Owner); err != nil {
				return res, err
			} else if windows {
				return res, fmt.Errorf("thread %s: %w: tool windows are open or abandoned there, and closing them records what they wrote; "+
					"sync --unknown records nothing until they are closed (`pair-tree status` shows them)", w.Owner, ErrToolRunning)
			}
		}
		if res.Abandoned, err = e.checkWindowsHeld(ctx, held, w.Owner); err != nil {
			return res, err
		}
		if res.Abandoned != nil {
			// The capture synced this checkout too.
			if co, err = e.Checkout(checkout); err != nil {
				return res, err
			}
		}
	}

	// Before anything is created in .pairtree/: Git must ignore the
	// generated folders, and must not hide the project files there.
	if _, err := EnsureExcluded(ctx, repo); err != nil {
		return nil, fmt.Errorf("excluding Pairtree's generated folders in %s: %w", co.Path, err)
	}
	if co.Pending != nil {
		if err := e.recoverSync(held, co, w, res); err != nil {
			return res, err
		}
	}
	res.Seq = co.Synced.Seq
	// HEAD, read once: a move onto others' commits it proves is recorded
	// as checkout edits, and recordCommits records up to it. See
	// docs/DESIGN.md, "Checked-out commits".
	var pinned, anchor string
	var mv *headMove
	if opts.Revert == "" {
		if pinned, err = repo.Head(ctx); err != nil {
			pinned = "" // recordCommits reports it
		} else if pinned != co.Commit {
			anchor = headLogAnchor(ctx, repo, pinned)
			if mv, err = e.findMove(ctx, co, repo, pinned); err != nil {
				return res, err
			}
		}
	}
	// A resolve that would be refused is refused before anything is
	// recorded (the commits brought included). Brought commits change
	// no path, so what it checks is the same after them.
	resolve := opts.Resolve
	if len(resolve) > 0 {
		head, err := e.Head(w.ID)
		if err != nil {
			return res, err
		}
		if err := checkResolvable(head.Manifest, resolve); err != nil {
			return res, err
		}
		// A resolution applies to the conflict this checkout shows,
		// which must be the worktree's: what is on disk there may be
		// the person's work, not the conflict.
		for _, c := range slices.Sorted(maps.Keys(resolve)) {
			shown := entryAt(co.Synced.Manifest, c).Equal(entryAt(head.Manifest, c))
			if shown {
				for f, ent := range DiskForm(c, head.Manifest[c]).Files {
					if d, ok := co.Synced.Disk[f]; !ok || d.Conflict != c || !d.Entry.Equal(&ent) {
						shown = false // not written: in the way of something
					}
				}
			}
			if !shown {
				return res, fmt.Errorf("%s: %w; sync first, look at what it writes there, then resolve", c, ErrConflictNotShown)
			}
		}
	}
	if mv != nil {
		// The commits it brought, recorded before anything relies on
		// them.
		recs, warns, err := e.recordNewCommits(ctx, held, co, w, repo, pinned, mv, "", true)
		res.Warnings = append(res.Warnings, warns...)
		if err != nil {
			if isStopped(err) || ctx.Err() != nil {
				return res, err
			}
			res.Warnings = append(res.Warnings, fmt.Sprintf("recording the commits brought into %s: %v", co.Path, err))
			mv = nil
		}
		res.Commits = append(res.Commits, recs...)
		res.Seq = co.Synced.Seq
	}
	for round := 0; round < maxRounds; round++ {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		r := resolve
		if round > 0 {
			r = nil
		}
		br, err := e.transact(ctx, held, co, w, repo, author, thread, opts.guest, opts.IfChanged && r == nil || round > 0, opts.InTurn, opts.Event, r, mv, res)
		if err != nil {
			return res, err
		}
		res.Seq = co.Synced.Seq
		if br == nil {
			res.UpToDate = round == 0 && len(res.Batches) == 0
			break
		}
		res.Batches = append(res.Batches, *br)
		if len(br.Rescued) == 0 {
			break
		}
	}
	// Commits made in the checkout: see docs/DESIGN.md, "Commits". A
	// revert's syncs leave them to the next sync.
	if opts.Revert == "" {
		head, recs, warns, err := e.recordCommits(ctx, held, co, w, repo, pinned, mv, anchor)
		res.Warnings = append(res.Warnings, warns...)
		if isStopped(err) {
			return res, err
		}
		if err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("recording the commits made in %s: %v", co.Path, err))
			res.CommitsFailed = head
		}
		res.Commits = append(res.Commits, recs...)
		res.Seq = co.Synced.Seq
		if len(res.Commits) > 0 {
			res.UpToDate = false
		}
	}
	head, err := e.Head(w.ID)
	if err != nil {
		return res, err
	}
	res.Conflicts = conflictStatuses(head.Manifest)
	// The other sides of conflicts, rewritten from the manifest where
	// they differ, so every sync repairs an earlier one's failure.
	if err := e.writeConflicts(co.Path, co.Synced.Manifest); err != nil {
		res.Warnings = append(res.Warnings, fmt.Sprintf("writing the other sides of conflicts in %s: %v", ConflictsDir, err))
	}
	return res, nil
}

// checkSyncAllowed refuses a sync of a worktree an unfinished revert
// reserves, or whose owner thread is being reverted, unless that revert
// runs it (opts.Revert). The caller holds the worktree's and owner
// thread's locks.
func (e *Engine) checkSyncAllowed(w *Worktree, opts SyncOptions) error {
	if w.ReservedBy != "" && w.ReservedBy != opts.Revert {
		return fmt.Errorf("syncing %w", CheckNotReserved(w))
	}
	if w.Owner == "" || opts.Revert != "" {
		return nil
	}
	return e.CheckNotReverting(w.Owner)
}

// checkResolvable checks that each path resolve names is a conflict in
// the worktree's manifest m.
func checkResolvable(m Manifest, resolve map[string]string) error {
	owner := conflictOwner(m)
	for _, c := range slices.Sorted(maps.Keys(resolve)) {
		switch side := resolve[c]; side {
		case ResolveDisk, ResolveOurs, ResolveTheirs:
		default:
			return fmt.Errorf("resolving %s: unknown side %q", c, side)
		}
		if ent, ok := m[c]; ok && ent.Type == TypeConflict {
			continue
		}
		if o := owner(c); o != "" {
			return fmt.Errorf("%s is part of the conflict on %s: resolve %s", c, o, o)
		}
		return fmt.Errorf("%s %w", c, ErrNotConflicted)
	}
	return nil
}

// checkWindowsHeld closes the thread's abandoned tool windows, and
// returns an error wrapping ErrToolRunning if any window stays open.
func (e *Engine) checkWindowsHeld(ctx context.Context, held *store.Locks, thread string) (*Capture, error) {
	windows, err := e.hasWindows(thread)
	if err != nil || !windows {
		return nil, err
	}
	// The windows still open are classified with the ones the capture
	// closed, at one time, so a window can't be skipped by both.
	c, statuses, err := e.CloseAbandonedHeld(ctx, held, thread, "")
	if err != nil {
		return nil, err
	}
	var open []string
	for _, ws := range statuses {
		tool := ws.Tool
		if tool == "" {
			tool = "a tool"
		}
		open = append(open, fmt.Sprintf("%s (%s, %s, open since %s)", tool, ws.ToolUse, ws.Agent, ws.Opened.Local().Format(time.TimeOnly)))
	}
	if len(open) > 0 {
		return c, fmt.Errorf("thread %s: %w: %s; it may be writing, so this sync records nothing: its hooks sync when the tool finishes",
			thread, ErrToolRunning, strings.Join(open, ", "))
	}
	return c, nil
}

// syncAuthor returns whom a sync attributes its edits to: no one with
// opts.Unknown, else the agent opts.Agent names, else the person
// opts.Author names, else Git's user.name in the checkout.
func syncAuthor(ctx context.Context, repo *gitx.Repo, opts SyncOptions) (Author, error) {
	switch {
	case opts.Agent != "" && opts.Author != "":
		return Author{}, errors.New("a sync is attributed to a person (--author) or an agent (--agent), not both")
	case opts.Unknown:
		if opts.Agent != "" || opts.Author != "" {
			return Author{}, errors.New("a sync attributed to no one names no author")
		}
		return Author{Kind: AuthorUnknown}, nil
	case opts.Agent != "":
		if err := store.CheckObjectID(opts.Agent); err != nil {
			return Author{}, fmt.Errorf("agent name: %w (lowercase letters, digits, '-' and '_')", err)
		}
		return Author{Kind: AuthorAgent, Name: opts.Agent, Model: opts.Model}, nil
	case opts.Author != "":
		return Author{Kind: AuthorHuman, Name: opts.Author}, nil
	}
	name, _, err := repo.Config(ctx, "user.name")
	if err != nil {
		return Author{}, err
	}
	return Author{Kind: AuthorHuman, Name: name}, nil
}

// saveCheckout replaces the checkout's record.
func (e *Engine) saveCheckout(co *Checkout) error {
	p, err := e.s.CheckoutPath(co.ID)
	if err != nil {
		return err
	}
	return e.s.WriteJSON(p, co)
}

// transact runs one sync transaction: scan, plan, save the plan, append
// the batch, write back, make it durable, finish. With ifChanged, a sync
// with nothing to record or write back returns nil and changes nothing.
func (e *Engine) transact(ctx context.Context, held *store.Locks, co *Checkout, w *Worktree, repo *gitx.Repo, author Author, thread string, guest, ifChanged, inTurn bool, credit *int64, resolve map[string]string, mv *headMove, res *SyncResult) (*BatchResult, error) {
	head, err := e.Head(w.ID)
	if err != nil {
		return nil, err
	}
	hadCleanup := co.Cleanup != nil
	if err := e.cleanup(co); err != nil {
		res.Warnings = append(res.Warnings, err.Error())
	}
	blobs := e.s.NewBlobBatch(held)
	synced, heads := scanSources(co.Synced, head.Manifest)
	sc, err := e.scan(ctx, scanInput{
		repo: repo, dir: co.Path, synced: synced, head: heads,
		included: w.Included, cache: co.Stat,
		gitlinks: w.Gitlinks, view: co.Synced.View(), want: wantFiles(head.Manifest), blobs: blobs, consumed: consumedSlots(co),
	})
	if err != nil {
		return nil, err
	}
	res.Warnings = append(res.Warnings, sc.warnings...)
	if mv != nil {
		// HEAD moved again during the scan: what the disk holds may be
		// neither commit's.
		if h, err := repo.Head(ctx); err != nil || h != mv.to {
			if cerr := ctx.Err(); cerr != nil {
				return nil, cerr
			}
			mv = nil
		}
	}
	batch := store.NewID(store.PrefixBatch)
	pending, edits, info, err := e.plan(ctx, co, head, sc, blobs, batch, author, thread, resolve, mv)
	if err != nil {
		return nil, err
	}
	if err := e.setTurnEvent(thread, inTurn, credit, edits); err != nil {
		return nil, err
	}
	if guest {
		for i := range edits {
			if edits[i].Thread == thread && edits[i].Origin != OriginCheckout {
				edits[i].Guest = true
			}
		}
	}
	res.Warnings = append(res.Warnings, info.warnings...)
	res.Unrecorded = info.unrecorded
	res.Awaiting = awaitingStatuses(pending.Synced.Awaiting, wantFiles(pending.Synced.Manifest), sc)
	for _, a := range res.Awaiting {
		if old, ok := co.Synced.Awaiting[a.Path]; (!ok || old != a.Has) && !slices.Contains(res.NewlyAwaiting, a.Path) {
			res.NewlyAwaiting = append(res.NewlyAwaiting, a.Path)
		}
	}
	// A submodule that reconciled (or moved on while awaiting) without
	// a change to record only updates the checkout record, even for a
	// sync that would otherwise append an empty batch: see
	// docs/DESIGN.md, "Submodules".
	awaitingChanged := !maps.Equal(pending.Synced.Awaiting, co.Synced.Awaiting)
	if (ifChanged || awaitingChanged) && len(edits) == 0 && len(pending.Ops) == 0 && len(pending.Rescued) == 0 && len(pending.Kept) == 0 &&
		head.Seq == co.Synced.Seq && maps.EqualFunc(pending.Synced.Disk, co.Synced.Disk, func(a, b DiskEntry) bool {
		return a.Conflict == b.Conflict && a.Entry.Equal(&b.Entry)
	}) && maps.EqualFunc(pending.Synced.Manifest, co.Synced.Manifest, func(a, b Entry) bool { return a.Equal(&b) }) {
		// Keep what this sync learnt: a stat cache, so polling needn't
		// reread every file, a cleanup done, and a submodule that
		// reconciled (or moved on while awaiting) without a change to
		// record.
		// What the scan stored (or a cache hit reused) is durable
		// before a stat cache names it, and before a later sync's
		// cache hit takes it as stored.
		if err := blobs.Commit(); err != nil {
			return nil, err
		}
		if co.Stat == nil || hadCleanup && co.Cleanup == nil || awaitingChanged {
			co.Stat = sc.stat
			co.Synced.Awaiting = pending.Synced.Awaiting
			if err := e.saveCheckout(co); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	// 1. Plan: the blobs are durable before anything names them.
	if err := blobs.Commit(); err != nil {
		return nil, err
	}
	// Last chance to stop: from here the transaction runs to the end.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// 2. Save the plan.
	if err := e.atStep("pending"); err != nil {
		return nil, err
	}
	co.Pending = pending
	if err := e.saveCheckout(co); err != nil {
		return nil, err
	}
	// 3. Append the batch, which may be empty.
	if err := e.atStep("append"); err != nil {
		return nil, err
	}
	log, err := e.s.WorktreeLog(w.ID, EditsLog)
	if err != nil {
		return nil, err
	}
	records := make([]any, len(edits))
	for i := range edits {
		records[i] = &edits[i]
	}
	b, err := log.Append(held, batch, records)
	if err != nil {
		return nil, err
	}
	// The head cache, so the next reader needn't replay the log. A
	// failure leaves a stale cache, which readers rebuild.
	if err := e.atStep("head"); err != nil {
		return nil, err
	}
	if headPath, err := e.worktreePath(w.ID, HeadFile); err == nil {
		e.s.WriteJSON(headPath, State{Seq: pending.Synced.Seq, Offset: b.End, Manifest: pending.Synced.Manifest})
	}
	br := &BatchResult{Batch: batch, Edits: edits, Conflicts: info.conflicts, Resolved: info.resolved}
	// 4–6. Write back, make it durable, finish.
	if err := e.complete(co, sc.stat, false, br, res); err != nil {
		return br, err
	}
	return br, nil
}

// recoverSync finishes or drops the interrupted sync in co.Pending. See
// docs/DESIGN.md, "Displacement", Recovery.
func (e *Engine) recoverSync(held *store.Locks, co *Checkout, w *Worktree, res *SyncResult) error {
	p := co.Pending
	log, err := e.s.WorktreeLog(w.ID, EditsLog)
	if err != nil {
		return err
	}
	if !held.HoldsIn(e.s, log.Lock()) {
		return fmt.Errorf("recovering checkout %s: %w: %s", co.ID, store.ErrLockNotHeld, log.Lock())
	}
	found, err := log.HasBatch(p.Batch)
	if err != nil {
		return err
	}
	res.Recovered = &Recovered{Batch: p.Batch, Finished: found}
	if found {
		// The batch may have been read back before the process that
		// appended it fsynced it: make it durable before acting on it.
		if err := log.Sync(held); err != nil {
			return err
		}
	}
	if !found {
		// Nothing was published and no file was written.
		if err := e.atStep("drop"); err != nil {
			return err
		}
		co.Pending = nil
		return e.saveCheckout(co)
	}
	br := &BatchResult{Batch: p.Batch}
	err = e.complete(co, nil, true, br, res)
	res.Recovered.Written, res.Recovered.Kept, res.Recovered.Rescued = br.Written, br.Kept, br.Rescued
	return err
}

// cleanup deletes what finished syncs listed in co.Cleanup: their
// displacement slots, and the rescue slots whose saves they recorded,
// never anything else in .pairtree/. Once the deletions are durable it
// clears the list in co, which the next save of the record persists
// (until then a listed rescue slot is never read again).
func (e *Engine) cleanup(co *Checkout) error {
	c := co.Cleanup
	if c == nil || co.Pending != nil {
		return nil
	}
	t, err := openDirTree(co.Path)
	if err != nil {
		return err
	}
	defer t.close()
	// A retry may find the deletions done but not durable: the folders
	// they changed are fsynced whatever this pass finds.
	for _, d := range []string{"", PairtreeDir, displacedDir, rescuedDir} {
		t.dirty[d] = true
	}
	for _, s := range c.Rescued {
		t.dirty[rescuedDir+"/"+parentPath(s)] = true
	}
	var errs []error
	for _, b := range c.Displaced {
		errs = append(errs, t.removeAll(displacedDir+"/"+b))
	}
	batches := map[string]bool{}
	for _, s := range c.Rescued {
		errs = append(errs, t.removeAll(rescuedDir+"/"+s))
		batches[parentPath(s)] = true
	}
	// Folders left empty go too; rmdir leaves any that aren't.
	var dirs []string
	for b := range batches {
		dirs = append(dirs, rescuedDir+"/"+b)
	}
	slices.Sort(dirs)
	dirs = append(dirs, displacedDir, rescuedDir)
	for _, d := range dirs {
		if fd, name, ok, err := t.parent(d, false); err == nil && ok {
			if unix.Unlinkat(fd, name, unix.AT_REMOVEDIR) == nil {
				t.forget(d)
				t.dirty[parentPath(d)] = true
			}
		}
	}
	errs = append(errs, t.sync())
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("cleaning up after a finished sync: %w", err)
	}
	co.Cleanup = nil
	return nil
}

// consumedSlots returns the rescue slots finished syncs recorded, which
// are never read again.
func consumedSlots(co *Checkout) map[string]bool {
	out := map[string]bool{}
	if co.Cleanup != nil {
		for _, s := range co.Cleanup.Rescued {
			out[s] = true
		}
	}
	return out
}

// Resolution sides for SyncOptions.Resolve.
const (
	// ResolveDisk records the conflicted path as it is on disk: a file,
	// a subtree, or nothing.
	ResolveDisk = "disk"
	// ResolveOurs and ResolveTheirs record a side of the conflict.
	ResolveOurs   = "ours"
	ResolveTheirs = "theirs"
)

// planned is what a plan found besides the transaction itself.
type planned struct {
	// conflicts are the paths the batch makes conflicts, and resolved
	// those whose conflicts it resolves.
	conflicts, resolved []string
	// unrecorded are the paths of unresolved conflicts changed on disk:
	// left there, and not recorded.
	unrecorded []string
	warnings   []string
}

// planVersion is one version of a path a sync records: a save rescued
// from an earlier sync (slot names its rescue slot) or what is on disk
// (slot "").
type planVersion struct {
	ent  *Entry
	slot string
}

// plan computes a transaction from the last-synced state, the worktree's
// head and the scan: the edits that record the local changes (merged
// with the worktree's by the merge policy where both changed a path),
// the new last-synced state, and the writeback's operations. It writes
// nothing but blobs. A folder that must become a file but holds paths
// the plan doesn't remove makes the path a type conflict.
func (e *Engine) plan(ctx context.Context, co *Checkout, head *State, sc *scanned, blobs *store.BlobBatch, batch string, author Author, thread string, resolve map[string]string, mv *headMove) (*Pending, []Edit, *planned, error) {
	var forced []string
	var first *strayError
	for {
		pending, edits, info, strays, err := e.planOnce(ctx, co, head, sc, blobs, batch, author, thread, resolve, forced, mv)
		switch {
		case err != nil && first != nil && errors.Is(err, ErrNestedConflict):
			// The folder can't be folded into a type conflict.
			return nil, nil, nil, first
		case err != nil || len(strays) == 0:
			return pending, edits, info, err
		}
		if first == nil {
			first = strays[0]
		}
		more := false
		for _, s := range strays {
			if !slices.Contains(forced, s.path) {
				forced = append(forced, s.path)
				more = true
			}
		}
		if !more {
			return nil, nil, nil, strays[0]
		}
	}
}

// strayError is a folder that must become a file or a link but holds
// paths the plan doesn't remove.
type strayError struct {
	path  string
	stray []string
}

func (s *strayError) Error() string {
	stray := s.stray
	more := ""
	if len(stray) > 5 {
		more = fmt.Sprintf(" and %d more", len(stray)-5)
		stray = stray[:5]
	}
	return fmt.Sprintf("the worktree has a file at %s, but on disk it is a folder that holds %s%s, which the worktree doesn't have: a folder becoming a file %v; move them, then sync again",
		s.path, strings.Join(stray, ", "), more, ErrCantSync)
}

func (s *strayError) Unwrap() error { return ErrCantSync }

// planOnce is one attempt at plan, with the paths in forced made type
// conflicts. It returns the folders that must become a file but hold
// paths the plan doesn't remove, if folding them into type conflicts
// would help, instead of a plan.
func (e *Engine) planOnce(ctx context.Context, co *Checkout, head *State, sc *scanned, blobs *store.BlobBatch, batch string, author Author, thread string, resolve map[string]string, forced []string, mv *headMove) (*Pending, []Edit, *planned, []*strayError, error) {
	S, H := co.Synced.Manifest, head.Manifest
	SV := co.Synced.View()
	get := entryAt
	// A submodule that awaited what the last sync gave the checkout and
	// now has it is reconciled: no local change. One still awaiting
	// merges any change with its observation as the base. See
	// docs/DESIGN.md, "Submodules".
	awaited := map[string]bool{}
	if len(co.Synced.Awaiting) > 0 {
		wantS := wantFiles(S)
		for p := range co.Synced.Awaiting {
			if w := get(wantS, p); get(sc.disk, p).Equal(w) {
				setEntry(SV, p, w)
			} else {
				awaited[p] = true
			}
		}
	}
	sOwner, hOwner := conflictOwner(S), conflictOwner(H)
	info := &planned{}
	merger := e.NewMerger(blobs, MergeLabels{
		Ours:   "disk (" + co.ID + ")",
		Base:   fmt.Sprintf("last sync (seq %d)", co.Synced.Seq),
		Theirs: fmt.Sprintf("worktree (seq %d)", head.Seq),
	})

	// Local changes: for each path, the versions it went through since
	// the last sync, against what the last sync left on disk (a
	// conflict's disk entries included). Rescued saves come first,
	// oldest first, then what is on disk if that changed.
	rescuesBy := map[string][]rescue{}
	for _, r := range sc.rescues {
		rescuesBy[r.Path] = append(rescuesBy[r.Path], r)
	}
	local := map[string][]planVersion{}
	for _, p := range sc.paths {
		var vs []planVersion
		for _, r := range rescuesBy[p] {
			vs = append(vs, planVersion{ent: &r.Entry, slot: r.Slot})
		}
		if d := get(sc.disk, p); !d.Equal(get(SV, p)) {
			vs = append(vs, planVersion{ent: d})
		}
		if len(vs) > 0 {
			local[p] = vs
		}
	}
	diskChanged := func(p string) bool {
		return !get(sc.disk, p).Equal(get(SV, p))
	}

	// held are rescue slots left for a later sync: their path is
	// conflicted. dropped are paths whose local changes aren't recorded:
	// the writeback expects the recorded disk entry there, so a change
	// it would replace is rescued, never lost.
	consumed := map[string]bool{}
	held := map[string]bool{}
	dropped := map[string]bool{}
	hold := func(p string, vs []planVersion) {
		for _, v := range vs {
			if v.slot != "" {
				held[v.slot] = true
			} else {
				dropped[p] = true
			}
		}
	}
	var edits []Edit
	now := e.now()
	edit := func(op, p string, before, after *Entry, origin string) {
		if op == "" {
			op = OpWrite
			if after == nil {
				op = OpDelete
			}
		}
		edits = append(edits, Edit{Batch: batch, Time: now, Op: op, Path: p, Before: before, After: after,
			Thread: thread, Author: author, Origin: origin})
	}

	// Resolutions asked for: see docs/DESIGN.md, "Conflicts".
	resolving := map[string]bool{}
	for _, c := range slices.Sorted(maps.Keys(resolve)) {
		side := resolve[c]
		ent, ok := S[c]
		if !ok || ent.Type != TypeConflict || !get(H, c).Equal(&ent) {
			return nil, nil, nil, nil, fmt.Errorf("%s: %w", c, ErrNotConflicted)
		}
		var chosen *Entry
		switch side {
		case ResolveOurs, ResolveTheirs:
			for _, p := range sc.paths {
				if under(p, c) && diskChanged(p) {
					return nil, nil, nil, nil, fmt.Errorf("%s changed on disk since the conflict was written: %w; resolve it as it is (without --%s), or undo the change", p, ErrConflictChanged, side)
				}
			}
			chosen = ent.Ours
			if side == ResolveTheirs {
				chosen = ent.Theirs
			}
		case ResolveDisk:
			// The disk must hold nothing at the path a sync can't
			// record, or the resolution would leave it out.
			for _, p := range slices.Sorted(maps.Keys(sc.occupied)) {
				if why := sc.occupied[p]; why != OccupiedFolder && under(p, c) {
					return nil, nil, nil, nil, fmt.Errorf("can't resolve %s as it is on disk: %s is a %s, which Pairtree doesn't record: %w; move it (or pair-tree add it), then resolve", c, p, why, ErrCantSync)
				}
			}
			for r := range sc.excluded {
				if !under(r, c) && !under(c, r) {
					continue
				}
				if seen, ok := sc.gitlinks[r]; ok && under(r, c) {
					// A submodule is resolved as the commit it has.
					if seen.State == gitlinkInitialized && !seen.Obstructed {
						continue
					}
					return nil, nil, nil, nil, fmt.Errorf("can't resolve %s as it is on disk: the submodule %s isn't checked out, or something else is in its way: %w; initialize it, or resolve with --ours or --theirs", c, r, ErrCantSync)
				}
				return nil, nil, nil, nil, fmt.Errorf("can't resolve %s as it is on disk: %s is a nested Git repository or submodule, which Pairtree doesn't record: %w", c, r, ErrCantSync)
			}
			// Nor anything the scan doesn't read (an ignored file, say).
			if missed, err := unscannedBelow(co.Path, c, sc.disk, sc.gitlinks); err != nil {
				return nil, nil, nil, nil, err
			} else if len(missed) > 0 {
				return nil, nil, nil, nil, fmt.Errorf("can't resolve %s as it is on disk: %s isn't recorded (ignored by Git, or a special file): %w; pair-tree add it, or move it, then resolve", c, strings.Join(missed, ", "), ErrCantSync)
			}
			var err error
			if chosen, err = SideAt(sc.disk, c); err != nil {
				return nil, nil, nil, nil, err
			}
		default:
			return nil, nil, nil, nil, fmt.Errorf("resolving %s: unknown side %q", c, side)
		}
		resolving[c] = true
		info.resolved = append(info.resolved, c)
		switch {
		case chosen == nil:
			edit(OpDelete, c, &ent, nil, OriginResolve)
		case chosen.Type == TypeTree:
			edit(OpDelete, c, &ent, nil, OriginResolve)
			for _, q := range slices.Sorted(maps.Keys(chosen.Tree)) {
				f := chosen.Tree[q]
				edit(OpWrite, c+"/"+q, nil, &f, OriginResolve)
			}
		default:
			edit(OpWrite, c, &ent, chosen, OriginResolve)
		}
	}

	// Conflicted paths. Changes to an unresolved conflict's files stay on
	// disk, unrecorded, except that a text conflict's file changed and
	// free of markers resolves it.
	recordable := map[string][]planVersion{}
	for _, p := range slices.Sorted(maps.Keys(local)) {
		vs := local[p]
		if c := sOwner(p); c != "" {
			sEnt := S[c]
			switch {
			case resolving[c]:
				hold(p, vs)
				delete(dropped, p) // the resolution takes the disk as it is, or it is unchanged
			case !get(H, c).Equal(&sEnt):
				// The worktree changed the conflict: its writeback
				// rescues whatever it replaces.
				hold(p, vs)
			case sEnt.Kind == ConflictText && p == c && diskChanged(p) && co.Synced.Disk[c].Conflict == c:
				// (Only a marker file this checkout wrote: an adopted
				// folder's own file never resolves a conflict.)
				ok, err := e.resolvesText(get(sc.disk, p))
				if err != nil {
					return nil, nil, nil, nil, err
				}
				if ok {
					hold(p, vs[:len(vs)-1])
					edit(OpWrite, c, &sEnt, get(sc.disk, p), OriginResolve)
					info.resolved = append(info.resolved, c)
					break
				}
				hold(p, vs)
				info.unrecorded = append(info.unrecorded, p)
			default:
				hold(p, vs)
				if diskChanged(p) {
					info.unrecorded = append(info.unrecorded, p)
				}
			}
			continue
		}
		if c := hOwner(p); c != "" {
			// The worktree has a conflict here that this checkout
			// hasn't written yet: a change here can't be merged into
			// it, so the writeback rescues it.
			hold(p, vs)
			continue
		}
		recordable[p] = vs
	}

	// Changes a proved move of HEAD brought: see docs/DESIGN.md,
	// "Checked-out commits".
	var moved []string
	if mv != nil {
		for _, p := range slices.Sorted(maps.Keys(recordable)) {
			vs := recordable[p]
			if _, ok := mv.paths[p]; ok && len(vs) == 1 && vs[0].slot == "" && get(H, p).Equal(get(S, p)) && get(S, p).Equal(get(SV, p)) && !awaited[p] {
				moved = append(moved, p)
			}
		}
		if len(moved) > 0 {
			if err := mv.load(ctx, moved); err != nil {
				if cerr := ctx.Err(); cerr != nil {
					return nil, nil, nil, nil, cerr
				}
				moved = nil // unproved: recorded as before
			}
		}
	}

	// Local changes outside conflicts: taken as they are where the
	// worktree has no change, else merged with the worktree's change.
	onlyOurs := map[string]bool{}
	ours := SV.Clone() // what the disk holds, for folding
	for _, p := range slices.Sorted(maps.Keys(recordable)) {
		vs := recordable[p]
		sp, hp := get(S, p), get(H, p)
		if hp.Equal(sp) && !awaited[p] {
			onlyOurs[p] = true
			if slices.Contains(moved, p) && mv.checkoutEdit(p, sp, vs[0].ent) {
				edits = append(edits, Edit{Batch: batch, Time: now, Op: opOf(vs[0].ent), Path: p, Before: sp, After: vs[0].ent,
					Event: new(int64), Author: Author{Kind: AuthorUnknown}, Origin: OriginCheckout, Commit: mv.to})
				setEntry(ours, p, vs[0].ent)
				continue
			}
			prev := sp
			for _, v := range vs {
				if v.slot != "" {
					consumed[v.slot] = true
				}
				if !v.ent.Equal(prev) {
					edit("", p, prev, v.ent, OriginSync)
					prev = v.ent
				}
			}
			setEntry(ours, p, prev)
			continue
		}
		prevOurs, cur := sp, hp
		if awaited[p] {
			prevOurs = get(SV, p)
		}
		for i, v := range vs {
			if v.slot != "" {
				consumed[v.slot] = true
			}
			if v.ent.Equal(prevOurs) {
				continue
			}
			r, warn, err := merger.MergeEntry(ctx, p, prevOurs, v.ent, cur)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			info.warnings = append(info.warnings, warn...)
			if !r.Equal(cur) {
				origin := OriginSync
				if r != nil && r.Type == TypeConflict {
					origin = OriginConflict
				}
				edit("", p, cur, r, origin)
			}
			prevOurs, cur = v.ent, r
			if r != nil && r.Type == TypeConflict {
				info.conflicts = append(info.conflicts, p)
				// Later versions can't be merged into a conflict.
				hold(p, vs[i+1:])
				break
			}
		}
		setEntry(ours, p, prevOurs)
	}

	next := H.Clone()
	for i := range edits {
		if err := next.Apply(edits[i]); err != nil {
			return nil, nil, nil, nil, fmt.Errorf("planning the sync: %w", err)
		}
	}

	// Prefix collisions, and folders that can't become files, become
	// type conflicts holding each side whole.
	roots := CollisionRoots(next)
	for _, f := range forced {
		if !slices.Contains(roots, f) {
			roots = append(roots, f)
		}
	}
	if len(roots) > 0 {
		folded := Manifest{}
		for p, ent := range next {
			folded[p] = ent
		}
		roots, err := FoldPrefixCollisions(folded, SV, ours, H, roots)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		inRoot := func(p string) bool {
			for _, r := range roots {
				if under(p, r) {
					return true
				}
			}
			return false
		}
		kept := edits[:0]
		for _, ed := range edits {
			if !inRoot(ed.Path) {
				kept = append(kept, ed)
			}
		}
		edits = kept
		info.conflicts = slices.DeleteFunc(info.conflicts, inRoot)
		info.resolved = slices.DeleteFunc(info.resolved, inRoot)
		for _, r := range roots {
			c := folded[r]
			for _, q := range slices.Sorted(maps.Keys(H)) {
				if under(q, r) && q != r {
					edit(OpDelete, q, get(H, q), nil, OriginConflict)
				}
			}
			edit(OpWrite, r, get(H, r), &c, OriginConflict)
			info.conflicts = append(info.conflicts, r)
			for p, vs := range rescuesBy {
				if under(p, r) {
					for _, v := range vs {
						delete(consumed, v.Slot)
						held[v.Slot] = true
					}
				}
			}
			for p := range onlyOurs {
				if under(p, r) {
					delete(onlyOurs, p)
				}
			}
		}
		slices.Sort(info.conflicts)
	}

	// Renames: a path deleted and a path added with the same content,
	// where the worktree changed neither.
	var adds, dels []string
	count := map[string]int{}
	for _, ed := range edits {
		count[ed.Path]++
	}
	byPath := map[string]int{}
	for i, ed := range edits {
		if !onlyOurs[ed.Path] || count[ed.Path] != 1 || len(rescuesBy[ed.Path]) > 0 {
			continue
		}
		byPath[ed.Path] = i
		switch {
		case ed.Before == nil && ed.After != nil:
			adds = append(adds, ed.Path)
		case ed.Before != nil && ed.After == nil:
			dels = append(dels, ed.Path)
		}
	}
	slices.Sort(adds)
	slices.Sort(dels)
	usedDel := map[string]bool{}
	for _, a := range adds {
		ae := edits[byPath[a]].After
		best := ""
		for _, d := range dels {
			de := S[d]
			if usedDel[d] || edits[byPath[d]].Origin != edits[byPath[a]].Origin || de.Type != ae.Type || de.Hash != ae.Hash || de.OID != ae.OID {
				continue
			}
			if best == "" || path.Base(d) == path.Base(a) && path.Base(best) != path.Base(a) {
				best = d
			}
		}
		if best != "" {
			ed := &edits[byPath[a]]
			ed.Op, ed.From, ed.Before = OpRename, best, get(S, best)
			usedDel[best] = true
		}
	}
	if len(usedDel) > 0 {
		edits = slices.DeleteFunc(edits, func(ed Edit) bool { return ed.Op == OpDelete && usedDel[ed.Path] })
	}
	// Per path, edits stay in order.
	slices.SortStableFunc(edits, func(a, b Edit) int { return strings.Compare(a.Path, b.Path) })

	next = H.Clone()
	for i := range edits {
		edits[i].Seq = head.Seq + int64(i) + 1
		if err := next.Apply(edits[i]); err != nil {
			return nil, nil, nil, nil, fmt.Errorf("planning the sync: %w", err)
		}
	}
	if roots := CollisionRoots(next); len(roots) > 0 {
		return nil, nil, nil, nil, fmt.Errorf("planning the sync: %s would be a file with paths below it", roots[0])
	}
	// Saves rescued to conflicted paths aren't merged into the
	// conflict, or recorded over its resolution later: they are kept.
	var slots, keep []string
	for _, r := range sc.rescues {
		switch {
		case held[r.Slot]:
			keep = append(keep, r.Slot)
			slot := rescuedDir + "/" + r.Slot
			info.warnings = append(info.warnings, fmt.Sprintf("a save to %s, made while it was conflicted, is kept at %s/data and isn't recorded: take what you need from it, then delete %s",
				r.Path, slot, slot))
		case consumed[r.Slot]:
			slots = append(slots, r.Slot)
		}
	}

	// The files the checkout gets: conflicts in their disk form.
	want, owned := diskFiles(next)

	// .pairtree at the top is Pairtree's folder: a file or link there
	// would leave a sync nowhere to keep what it moves aside.
	for p := range want {
		if strings.EqualFold(p, PairtreeDir) {
			return nil, nil, nil, nil, fmt.Errorf("the worktree would have a %s at %s, where Pairtree keeps its folder: %w; rename it, then sync again", want[p].Type, p, ErrCantSync)
		}
	}

	// obstructs reports whether something at p would be in the way of
	// the result: an entry above it, or paths below it.
	wantDirs := map[string]bool{}
	for p := range want {
		for a := parentPath(p); a != "" && !wantDirs[a]; a = parentPath(a) {
			wantDirs[a] = true
		}
	}
	obstructs := func(p string) bool {
		if wantDirs[p] {
			return true
		}
		for _, a := range ancestors(p) {
			if _, ok := want[a]; ok {
				return true
			}
		}
		return false
	}

	nextOwner := conflictOwner(next)

	// The writeback: every path whose entry on disk isn't the result's.
	cand := map[string]bool{}
	for _, p := range sc.paths {
		cand[p] = true
	}
	for p := range want {
		if !IsGenerated(p) {
			cand[p] = true
		}
	}
	// What the checkout last had inside a repository the scan leaves
	// alone: a change there (a deletion the worktree has, say) is refused
	// below, not dropped from the checkout's last-synced state.
	for p := range SV {
		if sc.underExcluded(p) {
			cand[p] = true
		}
	}
	var ops []PendingOp
	var toFolder []string // folders on disk that must become a file or link
	var awaiting map[string]string
	await := func(p string, ent *Entry) {
		if awaiting == nil {
			awaiting = map[string]string{}
		}
		awaiting[p] = ""
		if ent != nil {
			awaiting[p] = ent.OID
		}
	}
	for p := range cand {
		tgt := get(want, p)
		cur := get(sc.disk, p)
		// A submodule is never switched, removed or replaced: the path
		// awaits what the result gives it. See docs/DESIGN.md,
		// "Submodules".
		if _, ok := sc.gitlinks[p]; ok {
			if tgt != nil && tgt.Type != TypeGitlink {
				return nil, nil, nil, nil, fmt.Errorf("the worktree has a %s at %s, but in %s it is a submodule, which a sync never removes: %w; move or deinit and remove it, then sync again", tgt.Type, p, co.Path, ErrCantSync)
			}
			if !cur.Equal(tgt) {
				await(p, cur)
			}
			continue
		}
		if tgt != nil && tgt.Type == TypeGitlink {
			// No submodule here: what is there goes, and the path
			// awaits one.
			await(p, nil)
			if cur == nil {
				continue
			}
			tgt = nil
		}
		from := cur
		keep := false
		if dropped[p] {
			// A change this sync doesn't record: the plan expects the
			// recorded entry, so if the writeback must replace the
			// change it moves it to a rescue slot marked kept, and
			// otherwise leaves it on disk.
			// While the path stays conflicted, the change stays on disk
			// (unless it is in the way); once the conflict is resolved
			// or gone, it is moved aside, since a later sync would
			// otherwise record it over the resolution.
			from, keep = get(SV, p), true
			if tgt.Equal(from) && nextOwner(p) != "" && (from != nil || !obstructs(p)) {
				continue
			}
		}
		if sc.underExcluded(p) {
			if tgt.Equal(get(SV, p)) {
				continue // nothing changed there to write
			}
			// Another checkout recorded it; here it is inside a Git
			// repository or submodule, which Pairtree leaves alone.
			return nil, nil, nil, nil, fmt.Errorf("the worktree has %s, but in %s it is inside a nested Git repository or submodule, which Pairtree doesn't touch: %w", p, co.Path, ErrCantSync)
		}
		if why := sc.occupied[p]; why != "" {
			if tgt == nil {
				continue
			}
			if why != OccupiedFolder {
				return nil, nil, nil, nil, fmt.Errorf("%s on disk is a %s, which Pairtree doesn't record, and the worktree has an entry there: %w", p, why, ErrCantSync)
			}
			toFolder = append(toFolder, p)
		}
		if cur.Equal(tgt) {
			continue
		}
		ops = append(ops, PendingOp{Path: p, From: from, To: tgt, Keep: keep})
	}
	depth := func(p string) int { return strings.Count(p, "/") }
	slices.SortFunc(ops, func(a, b PendingOp) int {
		ra, rb := a.To == nil, b.To == nil
		switch {
		case ra && !rb:
			return -1
		case !ra && rb:
			return 1
		case ra:
			return cmp.Or(cmp.Compare(depth(b.Path), depth(a.Path)), strings.Compare(a.Path, b.Path))
		}
		return cmp.Or(cmp.Compare(depth(a.Path), depth(b.Path)), strings.Compare(a.Path, b.Path))
	})
	removed := map[string]bool{}
	for i := range ops {
		ops[i].N = i + 1
		if ops[i].To == nil {
			removed[ops[i].Path] = true
		}
	}

	w, err := newWalker(co.Path)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	defer w.close()
	// On a file system that ignores letter case, two paths spelled alike
	// can't both be there, and an entry spelled another way is in the way
	// of a new one.
	if w.exact {
		if err := checkCaseCollisions(want, againSync); err != nil {
			return nil, nil, nil, nil, err
		}
		if err := checkTheirsCollisions(want, next, againSync); err != nil {
			return nil, nil, nil, nil, err
		}
		if err := checkOtherSpellings(w, ops, removed); err != nil {
			return nil, nil, nil, nil, err
		}
	}

	// Folders: the plan removes a folder only with rmdir, once its
	// operations have emptied it. One that must go to make room for a
	// file must hold nothing but what the plan removes; otherwise it is
	// a type conflict.
	inNext := map[string]bool{} // folders the result has paths below
	for p := range want {
		for a := parentPath(p); a != ""; a = parentPath(a) {
			if inNext[a] {
				break
			}
			inNext[a] = true
		}
	}
	folders := map[string]bool{}
	for p := range removed {
		for a := parentPath(p); a != "" && !inNext[a]; a = parentPath(a) {
			folders[a] = true
		}
	}
	slices.Sort(toFolder)
	var strays []*strayError
	for _, p := range toFolder {
		files, dirs, special, err := listBelow(w, p)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		var stray []string
		for _, f := range files {
			if !removed[f] {
				stray = append(stray, f)
			}
		}
		stray = append(stray, special...)
		if len(stray) > 0 {
			slices.Sort(stray)
			strays = append(strays, &strayError{path: p, stray: stray})
			continue
		}
		folders[p] = true
		for _, d := range dirs {
			folders[d] = true
		}
	}
	if len(strays) > 0 {
		return nil, nil, nil, strays, nil
	}
	// Every folder above a new entry must be a folder on disk, or be
	// made: something else there is in the way, unless the plan removes
	// it first.
	checked := map[string]bool{}
	for _, op := range ops {
		if op.To == nil {
			continue
		}
		for _, a := range ancestors(op.Path) {
			if checked[a] {
				continue
			}
			checked[a] = true
			held, err := lstatNoFollow(w, a)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			if held == heldAbsent || removed[a] {
				break
			}
			if held != heldFolder {
				return nil, nil, nil, nil, fmt.Errorf("the worktree has %s, but %s on disk is not a folder (a %s Pairtree doesn't record, or ignored): %w; move it, then sync again",
					op.Path, a, describeHeld(held), ErrCantSync)
			}
		}
	}
	// The writeback keeps its slots in .pairtree/: each folder on the way
	// must be a folder (or absent), or it couldn't finish once the batch
	// is published.
	if len(ops) > 0 {
		for _, d := range []string{PairtreeDir, displacedDir, rescuedDir} {
			held, err := lstatNoFollow(w, d)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			if held != heldAbsent && held != heldFolder {
				return nil, nil, nil, nil, fmt.Errorf("%s in %s is a %s, not a folder: Pairtree keeps the files a sync moves aside there; move it, then sync again",
					d, co.Path, describeHeld(held))
			}
			if held == heldAbsent && w.exact {
				if q, ok, err := w.actual(d); err != nil {
					return nil, nil, nil, nil, err
				} else if ok {
					return nil, nil, nil, nil, fmt.Errorf("%s in %s is spelled %s: Pairtree keeps the files a sync moves aside in %s; rename it, then sync again",
						d, co.Path, q, d)
				}
			}
			if held == heldAbsent && d == PairtreeDir {
				break
			}
		}
	}
	folderList := make([]string, 0, len(folders))
	for f := range folders {
		folderList = append(folderList, f)
	}
	slices.SortFunc(folderList, func(a, b string) int {
		return cmp.Or(cmp.Compare(depth(b), depth(a)), strings.Compare(a, b))
	})

	if edits == nil {
		edits = []Edit{}
	}
	slices.Sort(info.unrecorded)
	return &Pending{
		Batch:   batch,
		Synced:  Synced{Seq: head.Seq + int64(len(edits)), Manifest: next, Disk: owned, Awaiting: awaiting},
		Ops:     ops,
		Folders: folderList,
		Rescued: slots,
		Kept:    keep,
	}, edits, info, nil, nil
}

// setEntry sets m's entry at p, or removes it if ent is nil.
func setEntry(m Manifest, p string, ent *Entry) {
	if ent == nil {
		delete(m, p)
	} else {
		m[p] = *ent
	}
}

// resolvesText reports whether ent, what is on disk at a text conflict's
// path, resolves it: a file free of conflict markers.
func (e *Engine) resolvesText(ent *Entry) (bool, error) {
	if ent == nil || ent.Type != TypeFile {
		return false, nil
	}
	data, err := e.s.GetBlob(ent.Hash)
	if err != nil {
		return false, err
	}
	return !HasConflictMarkers(data), nil
}

func describeHeld(held string) string {
	if held == heldEntry {
		return "file or symbolic link"
	}
	return held
}

// parentPath returns the folder of a slash-separated path, "" at the top.
func parentPath(p string) string {
	d, _ := splitPath(p)
	return d
}

// ancestors returns the folders above p, shallowest first.
func ancestors(p string) []string {
	var out []string
	for i := 0; i < len(p); i++ {
		if p[i] == '/' {
			out = append(out, p[:i])
		}
	}
	return out
}

// writeback carries out a transaction's operations in a checkout.
type writeback struct {
	e  *Engine
	t  *dirTree
	p  *Pending
	br *BatchResult
	// unwritten are kept paths with nothing at them as spelled, because
	// on a file system that ignores case another spelling was in the way.
	unwritten []string
	// skipped are operations below a repository that appeared since the
	// plan, with what the checkout has at their path.
	skipped []skippedOp
	top     string // the checkout
}

// otherSpelling reports whether nothing is at p as spelled because an
// entry spelled another way (for letter case) is there, at p or a folder
// above it. Anything else in the way, a link where a folder was, say,
// isn't.
func (wb *writeback) otherSpelling(p string) (bool, error) {
	wb.t.reset()
	held, _, err := wb.t.readPath(p)
	if err != nil || held != heldAbsent {
		return false, err
	}
	w, err := newWalker(wb.top)
	if err != nil {
		return false, err
	}
	defer w.close()
	parts := strings.Split(p, "/")
	for i := range parts {
		prefix := strings.Join(parts[:i+1], "/")
		q, ok, err := w.actual(prefix)
		if err != nil || !ok {
			return false, err
		}
		if q != prefix {
			return true, nil
		}
	}
	return false, nil
}

// rescueSlots returns the names of the batch's rescue slots.
func (wb *writeback) rescueSlots() ([]string, error) {
	wb.t.reset()
	fd, err := wb.t.dir(rescuedDir+"/"+wb.p.Batch, false)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errNotFolder) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	dfd, err := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(dfd), ".")
	defer f.Close()
	return f.Readdirnames(-1)
}

// rescued reports whether a save displaced by operation op is in a rescue
// slot: then the displacement ran.
func (wb *writeback) rescued(op PendingOp) (bool, error) {
	slots, err := wb.rescueSlots()
	if err != nil {
		return false, err
	}
	n := wb.slot(op.N)
	for _, s := range slots {
		if s != n && !strings.HasPrefix(s, n+"-") {
			continue
		}
		if s != n {
			if _, err := strconv.Atoi(strings.TrimPrefix(s, n+"-")); err != nil {
				continue
			}
		}
		held, _, err := wb.t.readPath(rescuedDir + "/" + wb.p.Batch + "/" + s + "/data")
		if err != nil {
			return false, err
		}
		if held != heldAbsent {
			return true, nil
		}
	}
	return false, nil
}

func (wb *writeback) slots() string     { return displacedDir + "/" + wb.p.Batch }
func (wb *writeback) slot(n int) string { return strconv.Itoa(n) }

// complete runs steps 4 to 6 of the transaction in co.Pending: write back
// (or, recovering, finish writing back), make it durable, and finish.
// cache is the stat cache to save; nil drops it.
func (e *Engine) complete(co *Checkout, cache *StatCache, recovering bool, br *BatchResult, res *SyncResult) error {
	p := co.Pending
	t, err := openDirTree(co.Path)
	if err != nil {
		return err
	}
	defer t.close()
	wb := &writeback{e: e, t: t, p: p, br: br, top: co.Path}
	if recovering {
		// The interrupted sync may have changed folders without making
		// the changes durable, and recovery may find nothing left to
		// do in them: sync every folder the plan touches.
		mark := func(p string) {
			for d := p; ; d = parentPath(d) {
				t.dirty[d] = true
				if d == "" {
					break
				}
			}
		}
		for _, op := range p.Ops {
			mark(parentPath(op.Path))
		}
		for _, f := range p.Folders {
			mark(parentPath(f))
		}
		mark(wb.slots())
		slots, err := wb.rescueSlots()
		if err != nil {
			return err
		}
		for _, s := range slots {
			mark(rescuedDir + "/" + p.Batch + "/" + s)
		}
	}
	// 4. Write back: removals, then the folders they emptied, then
	// creations.
	foldersDone := false
	for _, op := range p.Ops {
		if op.To != nil && !foldersDone {
			if err := wb.removeFolders(); err != nil {
				return err
			}
			foldersDone = true
		}
		t.reset()
		var err error
		if recovering {
			err = wb.recoverOp(op)
		} else {
			err = wb.runOp(op)
		}
		var below *belowRepoError
		if errors.As(err, &below) {
			// A repository that appeared on the way since the plan (a
			// submodule initialized meanwhile) is never written into:
			// the operation is skipped. See docs/DESIGN.md,
			// "Submodules".
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s isn't written back: %s is a Git repository now, which Pairtree doesn't write into", op.Path, below.repo))
			has, serr := wb.skip(op)
			if serr != nil {
				return fmt.Errorf("writing back %s: %w", op.Path, serr)
			}
			wb.skipped = append(wb.skipped, skippedOp{op.Path, has})
			continue
		}
		if err != nil {
			return fmt.Errorf("writing back %s: %w", op.Path, err)
		}
	}
	if !foldersDone {
		if err := wb.removeFolders(); err != nil {
			return err
		}
	}
	// Saves to conflicted paths: kept, never recorded.
	for _, slot := range p.Kept {
		t.reset()
		fd, err := t.dir(rescuedDir+"/"+slot, false)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		kfd, err := unix.Openat(fd, keptFile, unix.O_WRONLY|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o666)
		if err != nil {
			return &os.PathError{Op: "create", Path: rescuedDir + "/" + slot + "/" + keptFile, Err: err}
		}
		unix.Close(kfd)
		t.dirty[rescuedDir+"/"+slot] = true
	}
	// 5. Make it durable.
	if err := e.atStep("fsync"); err != nil {
		return err
	}
	t.reset()
	if err := t.sync(); err != nil {
		return err
	}
	// 6. Finish.
	if err := e.atStep("finish"); err != nil {
		return err
	}
	co.Synced = p.Synced
	if len(wb.unwritten) > 0 {
		// The planned entry isn't there, and nothing is at the path as
		// spelled: the checkout doesn't have it, so the next sync must
		// not take its absence for a deletion.
		co.Synced.Manifest = co.Synced.Manifest.Clone()
		co.Synced.Disk = maps.Clone(co.Synced.Disk)
		for _, p := range wb.unwritten {
			if _, ok := co.Synced.Disk[p]; ok {
				delete(co.Synced.Disk, p) // a conflict's file
			} else {
				delete(co.Synced.Manifest, p)
			}
		}
	}
	if len(wb.skipped) > 0 {
		// The checkout still has what a skipped operation would have
		// replaced: the worktree's entry stays a change to write.
		co.Synced.Manifest = co.Synced.Manifest.Clone()
		co.Synced.Disk = maps.Clone(co.Synced.Disk)
		for _, op := range wb.skipped {
			if d, ok := co.Synced.Disk[op.path]; ok {
				if op.has == nil {
					delete(co.Synced.Disk, op.path)
				} else {
					co.Synced.Disk[op.path] = DiskEntry{Entry: *op.has, Conflict: d.Conflict}
				}
			} else {
				setEntry(co.Synced.Manifest, op.path, op.has)
			}
		}
	}
	co.Pending = nil
	co.Stat = cache
	if co.Cleanup == nil {
		co.Cleanup = &Cleanup{}
	}
	co.Cleanup.Displaced = append(co.Cleanup.Displaced, p.Batch)
	co.Cleanup.Rescued = append(co.Cleanup.Rescued, p.Rescued...)
	if err := e.saveCheckout(co); err != nil {
		return err
	}
	if err := e.atStep("clean"); err != nil {
		return err
	}
	t.close()
	if err := e.cleanup(co); err != nil {
		res.Warnings = append(res.Warnings, fmt.Sprintf("the sync finished, but %v; the next sync tries again", err))
	}
	return nil
}

// skippedOp is a writeback operation skipped below a repository, and
// what the checkout has at its path for its last-synced state.
type skippedOp struct {
	path string
	has  *Entry
}

// belowRepoError is what a writeback mutation returns, having changed
// nothing, when a folder above its path holds .git.
type belowRepoError struct{ repo string }

func (e *belowRepoError) Error() string { return e.repo + " is a Git repository" }

// guard returns a *belowRepoError if a folder above p, below the
// checkout's top, holds .git: a nested repository or submodule that
// appeared since the plan. It looks through the folders the tree holds
// open, so a mutation that follows with them acts where it checked.
func (wb *writeback) guard(p string) error {
	for d := parentPath(p); d != ""; d = parentPath(d) {
		fd, err := wb.t.dir(d, false)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errNotFolder) {
			continue
		}
		if err != nil {
			return err
		}
		var st unix.Stat_t
		switch err := unix.Fstatat(fd, ".git", &st, unix.AT_SYMLINK_NOFOLLOW); err {
		case nil:
			return &belowRepoError{d}
		case unix.ENOENT, unix.ENOTDIR:
		default:
			return &os.PathError{Op: "lstat", Path: d + "/.git", Err: err}
		}
	}
	return nil
}

// skip settles an operation skipped below a repository. What it
// displaced, if anything, is checked as ever (a save rescued). The
// checkout's last-synced state at its path is From if it never
// displaced anything there (what is there now is the person's to
// record), else nothing: the absence is Pairtree's, and From is in the
// store.
func (wb *writeback) skip(op PendingOp) (*Entry, error) {
	if err := wb.check(op); err != nil {
		return nil, err
	}
	wb.t.reset()
	empty, err := wb.slotEmpty(op)
	if err != nil {
		return nil, err
	}
	ran := !empty
	if !ran {
		if ran, err = wb.rescued(op); err != nil {
			return nil, err
		}
	}
	if ran {
		return nil, nil
	}
	return op.From, nil
}

// removeFolders removes, deepest first, the folders the plan empties.
// rmdir removes only an empty folder: one that still holds something the
// plan didn't remove (an ignored file, say) stays.
func (wb *writeback) removeFolders() error {
	if len(wb.p.Folders) == 0 {
		return nil
	}
	if err := wb.e.atStep("rmdir"); err != nil {
		return err
	}
	for _, d := range wb.p.Folders {
		wb.t.reset()
		fd, name, ok, err := wb.t.parent(d, false)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if wb.t.exact {
			if there, err := hasEntry(fd, name); err != nil {
				return err
			} else if !there {
				continue // another spelling's folder: not ours to remove
			}
		}
		var below *belowRepoError
		if err := wb.guard(d); errors.As(err, &below) {
			continue // in a repository now: left alone
		} else if err != nil {
			return err
		}
		if unix.Unlinkat(fd, name, unix.AT_REMOVEDIR) == nil {
			wb.t.forget(d)
			wb.t.dirty[parentPath(d)] = true
		}
	}
	return nil
}

// runOp carries out an operation: displace, install, check.
func (wb *writeback) runOp(op PendingOp) error {
	if err := wb.e.atStep("displace"); err != nil {
		return err
	}
	if err := wb.displace(op); err != nil {
		return err
	}
	if op.To != nil {
		if err := wb.e.atStep("install"); err != nil {
			return err
		}
		if err := wb.install(op); err != nil {
			return err
		}
	}
	if err := wb.e.atStep("check"); err != nil {
		return err
	}
	return wb.check(op)
}

// recoverOp finishes an operation of an interrupted sync whose batch is
// in the log. A displaced entry is checked first, so a racing save is
// rescued whether or not the crash came before the install. Then the
// path: holding To, the operation is done; absent, or holding From with
// the slot empty and no save rescued from it, it is displaced (if
// needed) and installed; anything else is the person's change, left for
// the next sync to record.
func (wb *writeback) recoverOp(op PendingOp) error {
	if err := wb.e.atStep("check"); err != nil {
		return err
	}
	if err := wb.check(op); err != nil {
		return err
	}
	wb.t.reset()
	held, ent, err := wb.t.readPath(op.Path)
	if err != nil {
		return err
	}
	slotEmpty, err := wb.slotEmpty(op)
	if err != nil {
		return err
	}
	if slotEmpty && held == heldEntry && ent.Equal(op.From) {
		// A rescued save shows the displacement ran: From at the path
		// now is the person's, written since.
		ran, err := wb.rescued(op)
		if err != nil {
			return err
		}
		slotEmpty = !ran
	}
	switch {
	case op.To == nil && held == heldAbsent, held == heldEntry && ent.Equal(op.To):
		// Done.
		return nil
	case held == heldAbsent:
		if err := wb.e.atStep("install"); err != nil {
			return err
		}
		return wb.install(op)
	case held == heldEntry && ent.Equal(op.From) && slotEmpty:
		return wb.runOp(op)
	case held == heldEntry && op.Keep:
		// Unrecorded work on a conflicted path, which the plan moves
		// aside (kept) whenever it ran: a save since can't be told
		// from it. The slot holds From, if anything (check rescued
		// anything else), which the worktree has: make room.
		if !slotEmpty {
			if err := wb.clearSlot(op); err != nil {
				return err
			}
		}
		return wb.runOp(op)
	}
	wb.br.Kept = append(wb.br.Kept, op.Path)
	return nil
}

// clearSlot removes the entry in operation op's displacement slot,
// which check found to be op.From: recorded content, kept in the store.
func (wb *writeback) clearSlot(op PendingOp) error {
	sfd, err := wb.t.dir(wb.slots(), false)
	if err != nil {
		return err
	}
	if err := unix.Unlinkat(sfd, wb.slot(op.N), 0); err != nil && err != unix.ENOENT {
		return &os.PathError{Op: "remove", Path: wb.slots() + "/" + wb.slot(op.N), Err: err}
	}
	wb.t.dirty[wb.slots()] = true
	return nil
}

// slotEmpty reports whether operation op's displacement slot holds
// nothing.
func (wb *writeback) slotEmpty(op PendingOp) (bool, error) {
	fd, err := wb.t.dir(wb.slots(), false)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errNotFolder) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var st unix.Stat_t
	err = unix.Fstatat(fd, wb.slot(op.N), &st, unix.AT_SYMLINK_NOFOLLOW)
	if err == unix.ENOENT {
		return true, nil
	}
	return false, err
}

// displace moves the file or symbolic link at op.Path into the
// operation's slot. A folder is never displaced, and nothing there is
// nothing to do.
func (wb *writeback) displace(op PendingOp) error {
	wb.t.reset()
	fd, name, ok, err := wb.t.parent(op.Path, false)
	if err != nil || !ok {
		return err
	}
	if err := wb.guard(op.Path); err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err == unix.ENOENT {
		return nil
	} else if err != nil {
		return &os.PathError{Op: "lstat", Path: op.Path, Err: err}
	}
	if uint32(st.Mode)&unix.S_IFMT == unix.S_IFDIR {
		return nil
	}
	if wb.t.exact {
		if ok, err := hasEntry(fd, name); err != nil || !ok {
			return err // another spelling: not this path
		}
	}
	sfd, err := wb.t.dir(wb.slots(), true)
	if err != nil {
		return err
	}
	// The slot is new, so a plain rename, which is atomic, can't replace
	// anything there; and it moves exactly the entry at the path.
	err = unix.Renameat(fd, name, sfd, wb.slot(op.N))
	if err == unix.ENOENT {
		return nil // gone meanwhile
	}
	if err != nil {
		return &os.LinkError{Op: "displace", Old: op.Path, New: wb.slots() + "/" + wb.slot(op.N), Err: err}
	}
	wb.t.dirty[parentPath(op.Path)] = true
	wb.t.dirty[wb.slots()] = true
	return nil
}

// install creates op.To under a temporary name in the slots folder and
// moves it to op.Path with a rename that fails if the path exists,
// making missing folders on the way with mkdir. If a save got there
// first, the save wins: the entry is not installed, and the next sync
// records the save.
func (wb *writeback) install(op PendingOp) error {
	data, err := wb.e.s.GetBlob(op.To.Hash)
	if err != nil {
		return err
	}
	wb.t.reset()
	// Checked first, so no folder is made in a repository, and again
	// before the rename.
	if err := wb.guard(op.Path); err != nil {
		return err
	}
	sfd, err := wb.t.dir(wb.slots(), true)
	if err != nil {
		return err
	}
	tmp := wb.slot(op.N) + ".new"
	if err := unix.Unlinkat(sfd, tmp, 0); err != nil && err != unix.ENOENT {
		return err
	}
	switch op.To.Type {
	case TypeFile:
		perm := uint32(0o666)
		if op.To.Mode == ModeExecutable {
			perm = 0o777
		}
		ffd, err := unix.Openat(sfd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, perm)
		if err != nil {
			return &os.PathError{Op: "create", Path: wb.slots() + "/" + tmp, Err: err}
		}
		f := os.NewFile(uintptr(ffd), tmp)
		err = writeAndSync(f, data, op.To.Mode == ModeExecutable)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	case TypeSymlink:
		if err := unix.Symlinkat(string(data), sfd, tmp); err != nil {
			return &os.PathError{Op: "symlink", Path: wb.slots() + "/" + tmp, Err: err}
		}
	default:
		return fmt.Errorf("can't write a %s entry", op.To.Type)
	}
	keep := func() error {
		wb.br.Kept = append(wb.br.Kept, op.Path)
		if err := unix.Unlinkat(sfd, tmp, 0); err != nil && err != unix.ENOENT {
			return err
		}
		if wb.t.exact {
			other, err := wb.otherSpelling(op.Path)
			if err != nil {
				return err
			}
			if other {
				wb.unwritten = append(wb.unwritten, op.Path)
			}
		}
		return nil
	}
	d, name := splitPath(op.Path)
	if err := wb.e.atStep("install-folders"); err != nil {
		return err
	}
	// The folders on the way are made one at a time, each after checking
	// no repository is above it.
	var fd int
	for i := 0; ; {
		j := strings.IndexByte(d[i:], '/')
		q := d
		if j >= 0 {
			q = d[:i+j]
		}
		if q != "" {
			if err := wb.guard(q + "/"); err != nil {
				// The slots folder's descriptor may be stale after dir
				// made folders: open it again.
				sfd, serr := wb.t.dir(wb.slots(), false)
				if serr != nil {
					return serr
				}
				if uerr := unix.Unlinkat(sfd, tmp, 0); uerr != nil && uerr != unix.ENOENT {
					return uerr
				}
				return err
			}
		}
		fd, err = wb.t.dir(q, true)
		if errors.Is(err, errNotFolder) {
			return keep() // a save put something else on the way
		}
		if err != nil {
			return err
		}
		if j < 0 {
			break
		}
		i += j + 1
	}
	// The temporary file's folder may be stale after dir made folders.
	sfd, err = wb.t.dir(wb.slots(), false)
	if err != nil {
		return err
	}
	if err := wb.guard(op.Path); err != nil {
		if uerr := unix.Unlinkat(sfd, tmp, 0); uerr != nil && uerr != unix.ENOENT {
			return uerr
		}
		return err
	}
	if err := renameNoReplace(sfd, tmp, fd, name); err != nil {
		if err == unix.EEXIST || err == unix.ENOTEMPTY || err == unix.EISDIR {
			return keep()
		}
		return &os.LinkError{Op: "install", Old: wb.slots() + "/" + tmp, New: op.Path, Err: err}
	}
	wb.t.dirty[d] = true
	wb.t.dirty[wb.slots()] = true
	wb.br.Written = append(wb.br.Written, op.Path)
	return nil
}

// check looks at what the operation displaced: anything but op.From was
// saved during the sync, and is moved to a rescue slot.
func (wb *writeback) check(op PendingOp) error {
	wb.t.reset()
	fd, err := wb.t.dir(wb.slots(), false)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errNotFolder) {
		return nil
	}
	if err != nil {
		return err
	}
	held, ent, _, err := readAt(fd, wb.slot(op.N))
	if err != nil {
		return err
	}
	if held == heldAbsent || held == heldEntry && ent.Equal(op.From) {
		return nil
	}
	return wb.rescue(op, held, ent)
}

// rescue moves what operation op displaced, which isn't what the plan
// expected, to a rescue slot: .pairtree/rescued/<batch>/<n>/ (or
// <n>-<k>, if a save to that operation was rescued before). meta.json
// is written and fsynced first, then the entry is moved in as data.
func (wb *writeback) rescue(op PendingOp, held string, ent *Entry) error {
	base := rescuedDir + "/" + wb.p.Batch
	var slot string
	for k := 0; ; k++ {
		slot = base + "/" + wb.slot(op.N)
		if k > 0 {
			slot += "-" + strconv.Itoa(k)
		}
		fd, err := wb.t.dir(slot, false)
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		if err != nil {
			return err
		}
		var st unix.Stat_t
		if err := unix.Fstatat(fd, "data", &st, unix.AT_SYMLINK_NOFOLLOW); err == unix.ENOENT {
			break // incomplete: reuse it
		} else if err != nil {
			return err
		}
	}
	if err := wb.e.atStep("rescue"); err != nil {
		return err
	}
	rfd, err := wb.t.dir(slot, true)
	if err != nil {
		return err
	}
	meta := rescueMeta{Path: op.Path, Type: held, Batch: wb.p.Batch, Op: op.N, Time: wb.e.now()}
	if ent != nil {
		meta.Type, meta.Mode = ent.Type, ent.Mode
	}
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	mfd, err := unix.Openat(rfd, "meta.json", unix.O_WRONLY|unix.O_CREAT|unix.O_TRUNC|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o666)
	if err != nil {
		return &os.PathError{Op: "create", Path: slot + "/meta.json", Err: err}
	}
	f := os.NewFile(uintptr(mfd), "meta.json")
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if op.Keep {
		// Work on a conflicted path: kept for the person, never
		// recorded. Marked before the data moves in, so a slot with
		// data is always marked.
		kfd, err := unix.Openat(rfd, keptFile, unix.O_WRONLY|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o666)
		if err != nil {
			return &os.PathError{Op: "create", Path: slot + "/" + keptFile, Err: err}
		}
		unix.Close(kfd)
	}
	if err := wb.t.syncDir(slot); err != nil {
		return err
	}
	if err := wb.e.atStep("rescue-data"); err != nil {
		return err
	}
	sfd, err := wb.t.dir(wb.slots(), false)
	if err != nil {
		return err
	}
	// The slot has no data (it was picked so), and nothing else writes
	// there: a plain, atomic rename.
	if err := unix.Renameat(sfd, wb.slot(op.N), rfd, "data"); err != nil {
		return &os.LinkError{Op: "rescue", Old: wb.slots() + "/" + wb.slot(op.N), New: slot + "/data", Err: err}
	}
	if err := unix.Fsync(rfd); err != nil {
		return err
	}
	if err := unix.Fsync(sfd); err != nil {
		return err
	}
	if op.Keep {
		wb.br.SetAside = append(wb.br.SetAside, op.Path)
	} else {
		wb.br.Rescued = append(wb.br.Rescued, op.Path)
	}
	return nil
}

// What to do about a case collision: rename one path, then try again. A
// sync is tried again where it failed; a mount, once a checkout whose file
// system tells the paths apart has recorded the rename.
const (
	againSync  = "rename one, then sync again"
	againMount = "rename one in a checkout whose file system tells them apart, sync it, then mount again"
)

// checkCaseCollisions refuses a result with two paths, or folders above
// them, spelled alike but for letter case (compared as foldName does),
// which a file system that ignores case can't hold. again says how to
// fix it.
func checkCaseCollisions(next Manifest, again string) error {
	seen := map[string]string{}
	for p := range next {
		for a := p; a != ""; a = parentPath(a) {
			k := foldName(a)
			if prev, ok := seen[k]; ok {
				if prev != a {
					return fmt.Errorf("the worktree has both %s and %s, which this checkout's file system can't tell apart: %w; %s", prev, a, ErrCantSync, again)
				}
				break
			}
			seen[k] = a
		}
	}
	return nil
}

// checkTheirsCollisions refuses a result whose conflicts' other sides,
// in the conflicts folder, can't all be there, spelled alike but for
// letter case, on a file system that ignores it. want is what the
// checkout shows of next (diskFiles), again as for checkCaseCollisions.
func checkTheirsCollisions(want, next Manifest, again string) error {
	theirs := conflictTheirs(next)
	if len(theirs) == 0 {
		return nil
	}
	all := want.Clone()
	maps.Copy(all, theirs)
	if err := checkCaseCollisions(all, again); err != nil {
		return fmt.Errorf("%w (%s holds the other sides of conflicts: resolve one of them in a checkout whose file system tells them apart)", err, ConflictsDir)
	}
	return nil
}

// unscannedBelow returns the files and special files on disk at or below
// p, in the checkout top, that the scan didn't read into disk: ignored
// by Git, or inside a nested repository, say.
func unscannedBelow(top, p string, disk Manifest, gitlinks map[string]gitlinkSeen) ([]string, error) {
	if _, ok := gitlinks[p]; ok {
		return nil, nil // a submodule: what it holds is its own
	}
	w, err := newWalker(top)
	if err != nil {
		return nil, err
	}
	defer w.close()
	held, err := lstatNoFollow(w, p)
	if err != nil || held != heldFolder {
		return nil, err
	}
	files, _, special, err := listBelow(w, p)
	if err != nil {
		return nil, err
	}
	inSubmodule := func(f string) bool {
		for a := parentPath(f); a != "" && a != parentPath(p); a = parentPath(a) {
			if _, ok := gitlinks[a]; ok {
				return true
			}
		}
		return false
	}
	missed := slices.DeleteFunc(special, inSubmodule)
	for _, f := range files {
		if _, ok := disk[f]; !ok && !inSubmodule(f) {
			missed = append(missed, f)
		}
	}
	slices.Sort(missed)
	return missed, nil
}

// checkOtherSpellings refuses a plan that creates a path where a file or
// folder spelled another way (for letter case) is on disk, at the path or
// a folder above it, unless the plan removes it first.
func checkOtherSpellings(w *walker, ops []PendingOp, removed map[string]bool) error {
	checked := map[string]bool{}
	for _, op := range ops {
		if op.To == nil {
			continue
		}
		for a := op.Path; a != ""; a = parentPath(a) {
			if checked[a] {
				break
			}
			checked[a] = true
			d, name := splitPath(a)
			names, err := w.entries(d)
			if err != nil {
				return err
			}
			for n := range names {
				if n == name || !sameFolded(n, name) {
					continue
				}
				other := n
				if d != "" {
					other = d + "/" + n
				}
				if removed[other] {
					continue
				}
				// A folder the plan empties completely goes too.
				held, err := lstatNoFollow(w, other)
				if err != nil {
					return err
				}
				if held == heldFolder {
					// rmdir removes the folders above removed files
					// only: every file and folder in it must be one.
					files, dirs, special, err := listBelow(w, other)
					if err != nil {
						return err
					}
					gone := len(special) == 0 && len(files) > 0
					above := map[string]bool{}
					for _, f := range files {
						gone = gone && removed[f]
						for a := parentPath(f); a != other && a != ""; a = parentPath(a) {
							above[a] = true
						}
					}
					for _, sd := range dirs {
						gone = gone && above[sd]
					}
					if gone {
						continue
					}
				}
				return fmt.Errorf("the worktree has %s, but %s is on disk, which this checkout's file system can't tell apart from it: %w; move it, then sync again", a, other, ErrCantSync)
			}
		}
	}
	return nil
}
