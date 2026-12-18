package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"time"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// Kinds of change Status lists.
const (
	ChangeAdded    = "added"
	ChangeModified = "modified"
	ChangeDeleted  = "deleted"
)

// Change is a path that differs between two states: Before is the
// last-synced entry, After the one on disk (a local change) or in the
// worktree (a remote change); nil is absent.
type Change struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	Before *Entry `json:"before"`
	After  *Entry `json:"after"`
}

// CheckoutStatus describes a checkout and what its next sync would do.
type CheckoutStatus struct {
	Checkout string `json:"checkout"`
	Worktree string `json:"worktree"`
	Path     string `json:"path"`
	Kind     string `json:"kind"`
	// Thread is the worktree's owner; "" if it is detached.
	Thread string `json:"thread,omitempty"`
	// Reverting says the owner thread has an unfinished revert.
	Reverting bool `json:"reverting,omitempty"`
	// ReservedBy is the unfinished revert that holds the worktree, if
	// any: see Worktree.ReservedBy.
	ReservedBy string `json:"reserved_by,omitempty"`
	// Claim is the unexpired claim on the checkout, if any: the shared
	// fork the next session started there binds to.
	Claim *Claim `json:"claim,omitempty"`
	// SyncedSeq is the worktree record the checkout last synced at, and
	// HeadSeq the worktree's latest.
	SyncedSeq int64 `json:"synced_seq"`
	HeadSeq   int64 `json:"head_seq"`
	// Pending is an interrupted sync, which the next sync finishes or
	// drops.
	Pending *PendingSummary `json:"pending,omitempty"`
	// Commit is the commit the checkout's HEAD points at ("" before the
	// first commit), and HeadMoved says it isn't the one the last sync
	// looked at (Checkout.Commit, or, before a sync looked, the
	// worktree's base commit): the next sync records the new commits.
	Commit    string `json:"commit,omitempty"`
	HeadMoved bool   `json:"head_moved,omitempty"`
	// Local are the changes on disk since the last sync, which the next
	// sync records; Remote are the worktree's, which it writes back.
	Local  []Change `json:"local"`
	Remote []Change `json:"remote"`
	// Rescued are saves that raced a writeback, kept in rescue slots,
	// which the next sync records.
	Rescued []string `json:"rescued,omitempty"`
	// Conflicts are the worktree head's unresolved conflicts, and
	// Unrecorded the paths of the checkout's conflicts changed on disk,
	// which no sync records until the conflict is resolved.
	Conflicts  []ConflictStatus `json:"conflicts,omitempty"`
	Unrecorded []string         `json:"unrecorded,omitempty"`
	// Awaiting are the submodule paths where the checkout doesn't have
	// what the worktree gives it, which no sync switches.
	Awaiting []AwaitingStatus `json:"awaiting,omitempty"`
	// Turn is the owner thread's open turn, Windows its tool windows
	// (sync and watch don't capture while one that isn't abandoned is
	// open), and Sessions the agent sessions bound to it, with their
	// leases.
	Turn    *OpenTurn      `json:"turn,omitempty"`
	Windows []WindowStatus `json:"windows,omitempty"`
	// Subagents are the subagents its turns launched, in sessions whose
	// lease is live: running, or stopped (a stop can be blocked).
	Subagents map[string]Subagent `json:"subagents,omitempty"`
	// Closing says a capture of abandoned windows was interrupted: the
	// next sync finishes it.
	Closing  bool            `json:"closing,omitempty"`
	Sessions []SessionStatus `json:"sessions,omitempty"`
	// Shared are the sessions not recorded because one of Sessions
	// holds the thread (see Session.Shared).
	Shared []Session `json:"shared,omitempty"`
	// Returning are the sessions of other threads whose first prompt
	// hands this checkout's worktree back to their thread (see
	// Session.Return), whose process still runs.
	Returning []Session `json:"returning,omitempty"`
	// Released are sessions whose stale leases status released.
	Released []string `json:"released,omitempty"`
	// Guests are the guest windows on the checkout (see docs/DESIGN.md,
	// "Guest checkouts"): sync and watch don't capture while one that
	// isn't abandoned is open. Suspects are the guest tools that may
	// still be writing there, and Dirty says the next sync records as
	// unknown.
	Guests   []GuestStatus `json:"guests,omitempty"`
	Suspects []Suspect     `json:"suspects,omitempty"`
	Dirty    bool          `json:"dirty,omitempty"`
	// Auto is the project's automatic push and pull, if it has a mapping
	// (see docs/DESIGN.md, "Automatic push and pull").
	Auto     *AutoStatus `json:"auto,omitempty"`
	Warnings []string    `json:"warnings,omitempty"`
}

// ToolRunning reports whether a tool window that isn't abandoned is open:
// then sync and watch don't capture.
func (st *CheckoutStatus) ToolRunning() bool {
	for _, w := range st.Windows {
		if w.Abandoned == "" {
			return true
		}
	}
	for _, g := range st.Guests {
		if g.Abandoned == "" {
			return true
		}
	}
	return false
}

// Abandoning reports whether a tool window is abandoned (or a capture
// of abandoned ones unfinished): a sync closes it.
func (st *CheckoutStatus) Abandoning() bool {
	for _, w := range st.Windows {
		if w.Abandoned != "" {
			return true
		}
	}
	for _, g := range st.Guests {
		if g.Abandoned != "" {
			return true
		}
	}
	return st.Closing
}

// PendingSummary describes an interrupted sync.
type PendingSummary struct {
	Batch string `json:"batch"`
	Ops   int    `json:"ops"`
}

// Status describes the checkout at dir (or the nearest folder above it
// that is one): its worktree and owner, an interrupted sync, the local
// changes the next sync would record and the worktree's changes it would
// write back; and the owner thread's turn, tool windows and sessions.
// It writes nothing and takes no locks, so it may see a sync halfway,
// except that it releases the stale leases of the owner's sessions,
// holding the thread's lock briefly (see docs/DESIGN.md, "Session
// leases").
func (e *Engine) Status(ctx context.Context, dir string) (*CheckoutStatus, error) {
	_, ref, err := e.FindCheckout(dir)
	if err != nil {
		return nil, err
	}
	co, err := e.Checkout(ref.ID)
	if err != nil {
		return nil, err
	}
	w, err := e.Worktree(co.Worktree)
	if err != nil {
		return nil, err
	}
	head, err := e.PeekHead(w.ID)
	if err != nil {
		return nil, err
	}
	repo, err := gitx.Open(ctx, co.Path)
	if err != nil {
		return nil, err
	}
	st := &CheckoutStatus{
		Checkout: co.ID, Worktree: w.ID, Path: co.Path, Kind: co.Kind, Thread: w.Owner,
		SyncedSeq: co.Synced.Seq, HeadSeq: head.Seq, Local: []Change{}, Remote: []Change{},
		ReservedBy: w.ReservedBy,
	}
	if w.Owner != "" {
		if st.Reverting, err = e.Reverting(w.Owner); err != nil {
			return nil, err
		}
		if err := e.threadStatus(ctx, w.Owner, st); err != nil {
			return nil, err
		}
	}
	if p := co.Pending; p != nil {
		st.Pending = &PendingSummary{Batch: p.Batch, Ops: len(p.Ops)}
	}
	if c, err := e.ClaimAt(co.ID); err != nil {
		return nil, err
	} else if c != nil && !c.Expired(e.now()) {
		st.Claim = c
	}
	if err := e.guestStatusOf(w, co.ID, st); err != nil {
		return nil, err
	}
	if err := e.localStatus(ctx, co, w, head, repo, st); err != nil {
		return nil, err
	}
	if st.Auto, err = e.ProjectAutoStatus(ctx, w.Project); err != nil {
		st.Warnings = append(st.Warnings, fmt.Sprintf("reading the automatic push and pull state: %v", err))
	}
	return st, nil
}

// localStatus fills in st what the checkout co of w holds that its last
// sync didn't see, against the worktree's head: the commit HEAD is at,
// the local and remote changes, rescued saves, conflicts and the work
// on them no sync records. It writes nothing.
func (e *Engine) localStatus(ctx context.Context, co *Checkout, w *Worktree, head *State, repo *gitx.Repo, st *CheckoutStatus) error {
	var headWarning string
	switch commit, err := repo.Head(ctx); {
	case err == nil:
		// A checkout no sync has looked at yet (Commit is empty) has
		// nothing to record while HEAD is the base commit, which every
		// walk excludes.
		st.Commit, st.HeadMoved = commit, commit != cmp.Or(co.Commit, w.BaseCommit)
	case !errors.Is(err, gitx.ErrNoCommits):
		headWarning = fmt.Sprintf("reading HEAD in %s: %v", co.Path, err)
	}
	synced, heads := scanSources(co.Synced, head.Manifest)
	sc, err := e.scan(ctx, scanInput{
		repo: repo, dir: co.Path, synced: synced, head: heads,
		included: w.Included, cache: co.Stat,
		gitlinks: w.Gitlinks, view: co.Synced.View(), want: wantFiles(head.Manifest), consumed: consumedSlots(co),
	})
	if err != nil {
		return err
	}
	st.Warnings = sc.warnings
	if headWarning != "" {
		st.Warnings = append(st.Warnings, headWarning)
	}
	sOwner, hOwner := conflictOwner(co.Synced.Manifest), conflictOwner(head.Manifest)
	for _, r := range sc.rescues {
		if c := cmp.Or(sOwner(r.Path), hOwner(r.Path)); c != "" {
			st.Warnings = append(st.Warnings, fmt.Sprintf("a save to %s, rescued in %s/%s, isn't recorded while %s is conflicted", r.Path, rescuedDir, r.Slot, c))
			continue
		}
		st.Rescued = append(st.Rescued, r.Path)
	}
	paths, unrecorded, err := classifyLocal(co, head.Manifest, sc)
	if err != nil {
		return err
	}
	st.Unrecorded = unrecorded
	st.Local = diffManifests(co.Synced.View(), sc.disk, paths)
	st.Conflicts = conflictStatuses(head.Manifest)
	st.Awaiting = awaitingStatuses(co.Synced.Awaiting, wantFiles(co.Synced.Manifest), sc)
	var all []string
	for _, m := range []Manifest{co.Synced.Manifest, head.Manifest} {
		for p := range m {
			all = append(all, p)
		}
	}
	slices.Sort(all)
	st.Remote = diffManifests(co.Synced.Manifest, head.Manifest, slices.Compact(all))
	return nil
}

// classifyLocal sorts the paths a scan of the checkout looked at into
// those whose changes on disk the next sync can record (paths) and the
// conflicted ones changed on disk, which no sync records until the
// conflict is resolved (unrecorded). head is the worktree's manifest.
// Changes to an unresolved conflict's files aren't recorded, except a
// text conflict's file free of markers, which resolves it.
func classifyLocal(co *Checkout, head Manifest, sc *scanned) (paths, unrecorded []string, err error) {
	S, SV := co.Synced.Manifest, co.Synced.View()
	sOwner, hOwner := conflictOwner(S), conflictOwner(head)
	for _, p := range sc.paths {
		c := sOwner(p)
		if c == "" && hOwner(p) == "" {
			paths = append(paths, p)
			continue
		}
		d := entryAt(sc.disk, p)
		if d.Equal(entryAt(SV, p)) {
			continue
		}
		// Below a conflict the worktree made since the last sync, or
		// one this checkout shows: the next sync can't record it.
		sEnt := S[c]
		if c != "" && p == c && sEnt.Kind == ConflictText && entryAt(head, c).Equal(&sEnt) && co.Synced.Disk[c].Conflict == c {
			ok, err := resolvesOnDisk(co.Path, p, d)
			if err != nil {
				return nil, nil, err
			}
			if ok {
				paths = append(paths, p)
				continue
			}
		}
		unrecorded = append(unrecorded, p)
	}
	return paths, unrecorded, nil
}

// unrecordedHeld returns the checkout's conflicted paths changed on disk
// (see classifyLocal): work no sync records, which replacing the
// conflict's files would move aside. The caller holds the checkout's and
// its worktree's locks.
func (e *Engine) unrecordedHeld(ctx context.Context, co *Checkout, w *Worktree) ([]string, error) {
	head, err := e.Head(w.ID)
	if err != nil {
		return nil, err
	}
	repo, err := gitx.Open(ctx, co.Path)
	if err != nil {
		return nil, fmt.Errorf("checkout %s: %w", co.ID, err)
	}
	synced, heads := scanSources(co.Synced, head.Manifest)
	sc, err := e.scan(ctx, scanInput{
		repo: repo, dir: co.Path, synced: synced, head: heads,
		included: w.Included, cache: co.Stat,
		gitlinks: w.Gitlinks, view: co.Synced.View(), want: wantFiles(head.Manifest), consumed: consumedSlots(co),
	})
	if err != nil {
		return nil, err
	}
	_, unrecorded, err := classifyLocal(co, head.Manifest, sc)
	return unrecorded, err
}

// diffManifests lists the paths among paths (sorted) where b differs
// from a.
func diffManifests(a, b Manifest, paths []string) []Change {
	out := []Change{}
	for _, p := range paths {
		if IsGenerated(p) {
			continue
		}
		var before, after *Entry
		if ent, ok := a[p]; ok {
			before = &ent
		}
		if ent, ok := b[p]; ok {
			after = &ent
		}
		if before.Equal(after) {
			continue
		}
		kind := ChangeModified
		switch {
		case before == nil:
			kind = ChangeAdded
		case after == nil:
			kind = ChangeDeleted
		}
		out = append(out, Change{Path: p, Kind: kind, Before: before, After: after})
	}
	return out
}

// IncludeResult is what Include did.
type IncludeResult struct {
	Worktree string `json:"worktree"`
	// Added are the paths added to the worktree's included list, and
	// Already those it had.
	Added   []string `json:"added"`
	Already []string `json:"already,omitempty"`
}

// ErrIgnored is wrapped by the error Include returns for a path Git
// ignores, without force.
var ErrIgnored = errors.New("is ignored by Git")

// Include adds paths, relative to the checkout at dir (or the nearest
// folder above it that is one), to its worktree's included list, so every
// sync records them: an ignored path (with force), or an untracked file
// over MaxUntrackedSize. A folder includes everything below it. Each path
// must exist in the checkout, not below a symbolic link, and not in
// Pairtree's generated folders.
func (e *Engine) Include(ctx context.Context, dir string, paths []string, force bool) (*IncludeResult, error) {
	w, ref, err := e.FindCheckout(dir)
	if err != nil {
		return nil, err
	}
	repo, err := gitx.Open(ctx, ref.Path)
	if err != nil {
		return nil, err
	}
	walk, err := newWalker(ref.Path)
	if err != nil {
		return nil, err
	}
	defer walk.close()
	for _, p := range paths {
		if err := CheckPath(p); err != nil {
			return nil, err
		}
		if IsJJ(p) {
			return nil, fmt.Errorf("%s is in jj's .jj folder, which is never recorded", p)
		}
		if IsGenerated(p) {
			return nil, fmt.Errorf("%s is in Pairtree's generated folders, which are never recorded", p)
		}
		held, err := lstatNoFollow(walk, p)
		if err != nil {
			return nil, err
		}
		switch held {
		case heldAbsent:
			return nil, fmt.Errorf("%s: %w in %s (or is below a symbolic link)", p, fs.ErrNotExist, ref.Path)
		case heldSpecial:
			return nil, fmt.Errorf("%s is a special file, which Pairtree doesn't record", p)
		}
	}
	ignored, err := repo.Ignored(ctx, paths)
	if err != nil {
		return nil, err
	}
	if !force {
		var bad []string
		for _, p := range paths {
			if ignored[p] {
				bad = append(bad, p)
			}
		}
		if len(bad) > 0 {
			return nil, fmt.Errorf("%s %w; pass --force to record it anyway", bad[0], ErrIgnored)
		}
	}
	res := &IncludeResult{Worktree: w.ID, Added: []string{}}
	err = e.s.WithLocks(ctx, func() ([]store.LockKey, error) {
		return []store.LockKey{store.WorktreeLock(w.ID)}, nil
	}, func(*store.Locks) error {
		cur, err := e.Worktree(w.ID)
		if err != nil {
			return err
		}
		if cur.Tombstone {
			return fmt.Errorf("worktree %s: %w", w.ID, ErrNotFound)
		}
		inc := slices.Clone(cur.Included)
		for _, p := range paths {
			if slices.Contains(inc, p) {
				if !slices.Contains(res.Already, p) {
					res.Already = append(res.Already, p)
				}
				continue
			}
			inc = append(inc, p)
			res.Added = append(res.Added, p)
		}
		if len(res.Added) == 0 {
			return nil
		}
		slices.Sort(inc)
		cur.Included = inc
		wtPath, err := e.worktreePath(w.ID, WorktreeFile)
		if err != nil {
			return err
		}
		return e.s.WriteJSON(wtPath, cur)
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// statusLockWait bounds how long status waits for a thread's lock to
// release stale leases; if it is busy, they are left for the next hook
// or sync.
const statusLockWait = 2 * time.Second

// threadStatus fills in the thread's turn, windows and sessions,
// releasing stale leases first.
func (e *Engine) threadStatus(ctx context.Context, thread string, st *CheckoutStatus) error {
	sessions, err := e.ThreadSessions(thread)
	if err != nil {
		return err
	}
	t, err := e.Thread(thread)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var stale []Session
	for _, s := range sessions {
		state, err := e.LeaseState(&s, t)
		if err != nil {
			return err
		}
		if s.Lease != nil && (state == LeaseStale || state == LeaseRevoked) {
			stale = append(stale, s)
		}
	}
	if len(stale) > 0 {
		lctx, cancel := context.WithTimeout(ctx, statusLockWait)
		held, err := e.s.Lock(lctx, store.ThreadLock(thread))
		cancel()
		if err == nil {
			st.Released, err = e.releaseStaleHeld(held, thread, stale)
			held.Release()
			if err != nil {
				return err
			}
			if sessions, err = e.ThreadSessions(thread); err != nil {
				return err
			}
		} else if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	for _, s := range sessions {
		state, err := e.LeaseState(&s, t)
		if err != nil {
			return err
		}
		st.Sessions = append(st.Sessions, SessionStatus{Session: s, State: state})
	}
	all, err := e.Sessions()
	if err != nil {
		return err
	}
	for _, s := range all {
		if s.Return == nil || s.Thread == thread || s.Return.Worktree != st.Worktree {
			continue
		}
		if w, err := e.Worktree(s.Return.Worktree); err != nil || w.Owner != thread {
			continue
		}
		if rt, err := e.Thread(s.Thread); err != nil || Revoked(&s, rt) {
			continue
		}
		if live, err := e.leaseLive(&Lease{PID: s.Return.PID, Start: s.Return.Start, Seen: s.Updated}); err != nil {
			return err
		} else if live {
			st.Returning = append(st.Returning, s)
		}
	}
	for _, s := range all {
		if s.Shared == nil || s.Shared.Thread != thread {
			continue
		}
		if live, err := e.SharedLive(s.Shared); err != nil {
			return err
		} else if live {
			st.Shared = append(st.Shared, s)
		}
	}
	turn, err := e.Turn(thread)
	if err != nil {
		return err
	}
	st.Turn, st.Closing = turn.Open, turn.Closing != nil
	// Only those whose session still holds the lease they ran under
	// (the copy read here is pruned, not saved).
	if _, err := e.PruneSubagents(thread, turn); err != nil {
		return err
	}
	st.Subagents = turn.Subagents
	st.Windows, _, err = e.windowStatuses(thread, turn, "", reasonTurnEnded)
	return err
}

// resolvesOnDisk reports whether the file at p in the checkout top, which
// a scan saw as ent, is free of conflict markers, so it resolves the text
// conflict there.
func resolvesOnDisk(top, p string, ent *Entry) (bool, error) {
	if ent == nil || ent.Type != TypeFile {
		return false, nil
	}
	t, err := openDirTree(top)
	if err != nil {
		return false, err
	}
	defer t.close()
	fd, name, ok, err := t.parent(p, false)
	if err != nil || !ok {
		return false, err
	}
	held, got, data, err := readAt(fd, name)
	if err != nil || held != heldEntry || got.Hash != ent.Hash {
		return false, err // changed since: the next look decides
	}
	return !HasConflictMarkers(data), nil
}

// guestStatusOf fills in st the guest windows, suspects and dirty mark
// of the checkout co of w.
func (e *Engine) guestStatusOf(w *Worktree, co string, st *CheckoutStatus) error {
	g, err := e.Guests(w.ID)
	if err != nil {
		return err
	}
	if st.Guests, err = e.GuestWindowsAt(w, co); err != nil {
		return err
	}
	st.Dirty = slices.Contains(g.Dirty, co)
	for _, key := range slices.Sorted(maps.Keys(g.Suspects)) {
		if su := g.Suspects[key]; su.Checkout == co {
			if live, err := e.suspectLive(su); err != nil {
				return err
			} else if live {
				st.Suspects = append(st.Suspects, su)
			} else {
				// The next sync retires a dead suspect into Dirty.
				st.Dirty = true
			}
		}
	}
	return nil
}
