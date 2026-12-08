package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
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
	// SyncedSeq is the worktree record the checkout last synced at, and
	// HeadSeq the worktree's latest.
	SyncedSeq int64 `json:"synced_seq"`
	HeadSeq   int64 `json:"head_seq"`
	// Pending is an interrupted sync, which the next sync finishes or
	// drops.
	Pending *PendingSummary `json:"pending,omitempty"`
	// Local are the changes on disk since the last sync, which the next
	// sync records; Remote are the worktree's, which it writes back.
	Local  []Change `json:"local"`
	Remote []Change `json:"remote"`
	// Rescued are saves that raced a writeback, kept in rescue slots,
	// which the next sync records.
	Rescued []string `json:"rescued,omitempty"`
	// Turn is the owner thread's open turn, Windows its tool windows
	// (sync and watch don't capture while one that isn't abandoned is
	// open), and Sessions the agent sessions bound to it, with their
	// leases.
	Turn    *OpenTurn      `json:"turn,omitempty"`
	Windows []WindowStatus `json:"windows,omitempty"`
	// Closing says a capture of abandoned windows was interrupted: the
	// next sync finishes it.
	Closing  bool            `json:"closing,omitempty"`
	Sessions []SessionStatus `json:"sessions,omitempty"`
	// Released are sessions whose stale leases status released.
	Released []string `json:"released,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// ToolRunning reports whether a tool window that isn't abandoned is open:
// then sync and watch don't capture.
func (st *CheckoutStatus) ToolRunning() bool {
	for _, w := range st.Windows {
		if w.Abandoned == "" {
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
	sc, err := e.scan(ctx, scanInput{
		repo: repo, dir: co.Path, synced: co.Synced.Manifest, head: head.Manifest,
		included: w.Included, cache: co.Stat, consumed: consumedSlots(co),
	})
	if err != nil {
		return nil, err
	}
	st.Warnings = sc.warnings
	for _, r := range sc.rescues {
		st.Rescued = append(st.Rescued, r.Path)
	}
	st.Local = diffManifests(co.Synced.Manifest, sc.disk, sc.paths)
	var all []string
	for _, m := range []Manifest{co.Synced.Manifest, head.Manifest} {
		for p := range m {
			all = append(all, p)
		}
	}
	slices.Sort(all)
	st.Remote = diffManifests(co.Synced.Manifest, head.Manifest, slices.Compact(all))
	return st, nil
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
		st.Sessions = append(st.Sessions, SessionStatus{s, state})
	}
	turn, err := e.Turn(thread)
	if err != nil {
		return err
	}
	st.Turn, st.Closing = turn.Open, turn.Closing != nil
	st.Windows, _, err = e.windowStatuses(thread, turn, "")
	return err
}
