package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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
	// Hook says an agent integration's hook runs the sync and has dealt
	// with the owner thread's tool windows itself: it closed the
	// abandoned ones and chose the author. Any other sync of a worktree
	// whose owner thread has tool windows open first closes the
	// abandoned ones (CloseAbandonedHeld, which needs the thread's
	// ThreadLocks), then refuses with ErrToolRunning while any is still
	// open, since an agent may be writing.
	Hook bool
}

// SyncResult is what a sync did.
type SyncResult struct {
	Checkout string `json:"checkout"`
	Worktree string `json:"worktree"`
	Path     string `json:"path"`
	// Thread is the worktree's owner, which the edits name; "" if the
	// worktree is detached.
	Thread string `json:"thread,omitempty"`
	Author Author `json:"author"`
	// Recovered is the interrupted sync this one found, if any.
	Recovered *Recovered `json:"recovered,omitempty"`
	// Batches are the transactions run: the sync's own, then one for
	// each round of saves rescued during the one before.
	Batches []BatchResult `json:"batches"`
	// UpToDate says IfChanged found nothing to do.
	UpToDate bool `json:"up_to_date,omitempty"`
	// Abandoned is what closing the owner thread's abandoned tool
	// windows did first, if there were any.
	Abandoned *Capture `json:"abandoned,omitempty"`
	// Seq is the worktree record the checkout's last-synced state is at.
	Seq      int64    `json:"seq"`
	Warnings []string `json:"warnings,omitempty"`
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
}

// ErrBothChanged is wrapped by the error a sync returns when paths
// changed both on disk and in the worktree since the last sync. Merging
// them isn't supported yet, so the sync writes nothing.
var ErrBothChanged = errors.New("changed both on disk and in the worktree since the last sync")

// ErrCantMerge is wrapped by the error a sync returns for changes that
// would need a merge Pairtree can't make yet (a type conflict), such as
// a folder that would have to become a file. The sync writes nothing.
var ErrCantMerge = errors.New("can't be merged yet")

// BothChangedError lists the paths that changed on both sides.
type BothChangedError struct {
	Paths []string
}

func (e *BothChangedError) Error() string {
	return fmt.Sprintf("%s %v; Pairtree can't merge them yet, so nothing was recorded or written: make the files on disk match one side, then sync again",
		strings.Join(e.Paths, ", "), ErrBothChanged)
}

func (e *BothChangedError) Unwrap() error { return ErrBothChanged }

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
	return nil, nil, fmt.Errorf("%s is not in a checkout (pair-tree worktree mount makes one): %w", real, ErrNotFound)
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
	if err != nil || opts.Hook {
		return keys, err
	}
	w, err := e.Worktree(worktree)
	if err != nil {
		return nil, err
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
// merge (ErrCantMerge).
//
// Unless opts.Hook, a sync of a worktree whose owner thread has tool
// windows open first closes the abandoned ones (CloseAbandonedHeld,
// which needs ThreadLocks(owner) held too), then refuses with
// ErrToolRunning while any window is still open.
//
// The context can stop a sync only before its transaction is saved;
// after that it runs to the end.
func (e *Engine) SyncHeld(ctx context.Context, held *store.Locks, checkout string, opts SyncOptions) (*SyncResult, error) {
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
	repo, err := gitx.Open(ctx, co.Path)
	if err != nil {
		return nil, fmt.Errorf("checkout %s: %w", co.ID, err)
	}
	author, err := syncAuthor(ctx, repo, opts)
	if err != nil {
		return nil, err
	}
	res := &SyncResult{Checkout: co.ID, Worktree: w.ID, Path: co.Path, Thread: w.Owner, Author: author, Batches: []BatchResult{}}

	// While a tool window is open, only the hooks capture: see
	// docs/DESIGN.md, "Attribution".
	if !opts.Hook && w.Owner != "" {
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
	for round := 0; round < maxRounds; round++ {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		br, err := e.transact(ctx, held, co, w, repo, author, opts.IfChanged || round > 0, res)
		if err != nil {
			return res, err
		}
		res.Seq = co.Synced.Seq
		if br == nil {
			res.UpToDate = round == 0
			break
		}
		res.Batches = append(res.Batches, *br)
		if len(br.Rescued) == 0 {
			break
		}
	}
	return res, nil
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
		return Author{Kind: AuthorAgent, Name: opts.Agent}, nil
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
func (e *Engine) transact(ctx context.Context, held *store.Locks, co *Checkout, w *Worktree, repo *gitx.Repo, author Author, ifChanged bool, res *SyncResult) (*BatchResult, error) {
	head, err := e.Head(w.ID)
	if err != nil {
		return nil, err
	}
	hadCleanup := co.Cleanup != nil
	if err := e.cleanup(co); err != nil {
		res.Warnings = append(res.Warnings, err.Error())
	}
	blobs := e.s.NewBlobBatch()
	sc, err := e.scan(ctx, scanInput{
		repo: repo, dir: co.Path, synced: co.Synced.Manifest, head: head.Manifest,
		included: w.Included, cache: co.Stat, blobs: blobs, consumed: consumedSlots(co),
	})
	if err != nil {
		return nil, err
	}
	res.Warnings = append(res.Warnings, sc.warnings...)
	batch := store.NewID(store.PrefixBatch)
	pending, edits, err := e.plan(co, head, sc, batch, author, w.Owner)
	if err != nil {
		return nil, err
	}
	if ifChanged && len(edits) == 0 && len(pending.Ops) == 0 && len(pending.Rescued) == 0 &&
		head.Seq == co.Synced.Seq {
		// Keep what this sync learnt: a stat cache, so polling needn't
		// reread every file, and a cleanup done.
		if co.Stat == nil || hadCleanup && co.Cleanup == nil {
			co.Stat = sc.stat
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
	br := &BatchResult{Batch: batch, Edits: edits}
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

// plan computes a transaction from the last-synced state, the worktree's
// head and the scan: the edits that record the local changes, the new
// last-synced state, and the writeback's operations. It writes nothing.
func (e *Engine) plan(co *Checkout, head *State, sc *scanned, batch string, author Author, thread string) (*Pending, []Edit, error) {
	S, H := co.Synced.Manifest, head.Manifest
	for _, m := range []Manifest{S, H} {
		for p, ent := range m {
			if ent.Type == TypeConflict {
				return nil, nil, fmt.Errorf("%s has an unresolved conflict; syncing a worktree with conflicts isn't supported yet", p)
			}
		}
	}
	get := func(m Manifest, p string) *Entry {
		if ent, ok := m[p]; ok {
			return &ent
		}
		return nil
	}
	rescuesBy := map[string][]rescue{}
	var slots []string
	for _, r := range sc.rescues {
		rescuesBy[r.Path] = append(rescuesBy[r.Path], r)
		slots = append(slots, r.Slot)
	}

	// Local changes: for each path, the versions it went through since
	// the last sync. Rescued saves come first, oldest first, then what
	// is on disk if that changed.
	local := map[string][]*Entry{}
	for _, p := range sc.paths {
		sp := get(S, p)
		var vs []*Entry
		for _, r := range rescuesBy[p] {
			vs = append(vs, &r.Entry)
		}
		if d := get(sc.disk, p); !d.Equal(sp) {
			vs = append(vs, d)
		}
		var out []*Entry
		prev := sp
		for _, v := range vs {
			if !v.Equal(prev) {
				out = append(out, v)
				prev = v
			}
		}
		if len(out) > 0 {
			local[p] = out
		}
	}

	// Paths changed on both sides need the merge policy, which isn't
	// supported yet; the same change on both sides needs nothing.
	var both []string
	for p, vs := range local {
		hp := get(H, p)
		if hp.Equal(get(S, p)) {
			continue
		}
		if len(vs) == 1 && vs[0].Equal(hp) {
			delete(local, p)
			continue
		}
		both = append(both, p)
	}
	for p, why := range sc.occupied {
		if hp := get(H, p); why != OccupiedFolder && hp != nil && !hp.Equal(get(S, p)) {
			if _, ok := local[p]; !ok {
				both = append(both, p)
			}
		}
	}
	if len(both) > 0 {
		slices.Sort(both)
		return nil, nil, &BothChangedError{Paths: both}
	}

	// Renames: a path deleted and a path added with the same content.
	var adds, dels []string
	for p, vs := range local {
		if len(vs) != 1 || len(rescuesBy[p]) > 0 {
			continue
		}
		switch sp := get(S, p); {
		case sp == nil && vs[0] != nil:
			adds = append(adds, p)
		case sp != nil && vs[0] == nil:
			dels = append(dels, p)
		}
	}
	slices.Sort(adds)
	slices.Sort(dels)
	renamedFrom := map[string]string{} // added path → deleted path
	usedDel := map[string]bool{}
	for _, a := range adds {
		ae := local[a][0]
		best := ""
		for _, d := range dels {
			de := S[d]
			if usedDel[d] || de.Type != ae.Type || de.Hash != ae.Hash {
				continue
			}
			if best == "" || path.Base(d) == path.Base(a) && path.Base(best) != path.Base(a) {
				best = d
			}
		}
		if best != "" {
			renamedFrom[a] = best
			usedDel[best] = true
		}
	}

	var edits []Edit
	now := e.now()
	paths := make([]string, 0, len(local))
	for p := range local {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		if usedDel[p] {
			continue
		}
		base := Edit{Batch: batch, Time: now, Path: p, Thread: thread, Author: author, Origin: OriginSync}
		if from, ok := renamedFrom[p]; ok {
			ed := base
			ed.Op, ed.From, ed.Before, ed.After = OpRename, from, get(S, from), local[p][0]
			edits = append(edits, ed)
			continue
		}
		prev := get(S, p)
		for _, v := range local[p] {
			ed := base
			ed.Op, ed.Before, ed.After = OpWrite, prev, v
			if v == nil {
				ed.Op = OpDelete
			}
			edits = append(edits, ed)
			prev = v
		}
	}
	next := H.Clone()
	for i := range edits {
		edits[i].Seq = head.Seq + int64(i) + 1
		if err := next.Apply(edits[i]); err != nil {
			return nil, nil, fmt.Errorf("planning the sync: %w", err)
		}
	}
	// A file where the result has paths below it is a type conflict.
	for p := range next {
		for a := parentPath(p); a != ""; a = parentPath(a) {
			if _, ok := next[a]; ok {
				return nil, nil, fmt.Errorf("%s would be a file with %s below it: %w; make the files on disk match one side, then sync again", a, p, ErrCantMerge)
			}
		}
	}

	// .pairtree at the top is Pairtree's folder: a file or link there
	// would leave a sync nowhere to keep what it moves aside.
	for p := range next {
		if strings.EqualFold(p, PairtreeDir) {
			return nil, nil, fmt.Errorf("the worktree would have a %s at %s, where Pairtree keeps its folder: %w; rename it, then sync again", next[p].Type, p, ErrCantMerge)
		}
	}

	// The writeback: every path whose entry on disk isn't the result's.
	cand := map[string]bool{}
	for _, p := range sc.paths {
		cand[p] = true
	}
	for p := range next {
		if !IsGenerated(p) {
			cand[p] = true
		}
	}
	var ops []PendingOp
	var toFolder []string // folders on disk that must become a file or link
	for p := range cand {
		tgt := get(next, p)
		cur := get(sc.disk, p)
		if sc.underExcluded(p) {
			if tgt.Equal(get(S, p)) {
				continue // nothing changed there to write
			}
			// Another checkout recorded it; here it is inside a Git
			// repository or submodule, which Pairtree leaves alone.
			return nil, nil, fmt.Errorf("the worktree has %s, but in %s it is inside a nested Git repository or submodule, which Pairtree doesn't touch: %w", p, co.Path, ErrCantMerge)
		}
		if why := sc.occupied[p]; why != "" {
			if tgt == nil {
				continue
			}
			if why != OccupiedFolder {
				return nil, nil, fmt.Errorf("%s on disk is a %s, which Pairtree doesn't record, and the worktree has an entry there: %w", p, why, ErrCantMerge)
			}
			toFolder = append(toFolder, p)
		}
		if cur.Equal(tgt) {
			continue
		}
		ops = append(ops, PendingOp{Path: p, From: cur, To: tgt})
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
		return nil, nil, err
	}
	defer w.close()
	// On a file system that ignores letter case, two paths spelled alike
	// can't both be there, and an entry spelled another way is in the way
	// of a new one.
	if w.exact {
		if err := checkCaseCollisions(next); err != nil {
			return nil, nil, err
		}
		if err := checkOtherSpellings(w, ops, removed); err != nil {
			return nil, nil, err
		}
	}

	// Folders: the plan removes a folder only with rmdir, once its
	// operations have emptied it. One that must go to make room for a
	// file must hold nothing but what the plan removes; otherwise it is
	// a type conflict, which isn't supported yet.
	inNext := map[string]bool{} // folders the result has paths below
	for p := range next {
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
	for _, p := range toFolder {
		files, dirs, special, err := listBelow(w, p)
		if err != nil {
			return nil, nil, err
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
			more := ""
			if len(stray) > 5 {
				more = fmt.Sprintf(" and %d more", len(stray)-5)
				stray = stray[:5]
			}
			return nil, nil, fmt.Errorf("the worktree has a file at %s, but on disk it is a folder that holds %s%s, which the worktree doesn't have: a folder becoming a file %w; move them, then sync again",
				p, strings.Join(stray, ", "), more, ErrCantMerge)
		}
		folders[p] = true
		for _, d := range dirs {
			folders[d] = true
		}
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
				return nil, nil, err
			}
			if held == heldAbsent || removed[a] {
				break
			}
			if held != heldFolder {
				return nil, nil, fmt.Errorf("the worktree has %s, but %s on disk is not a folder (a %s Pairtree doesn't record, or ignored): %w; move it, then sync again",
					op.Path, a, describeHeld(held), ErrCantMerge)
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
				return nil, nil, err
			}
			if held != heldAbsent && held != heldFolder {
				return nil, nil, fmt.Errorf("%s in %s is a %s, not a folder: Pairtree keeps the files a sync moves aside there; move it, then sync again",
					d, co.Path, describeHeld(held))
			}
			if held == heldAbsent && w.exact {
				if q, ok, err := w.actual(d); err != nil {
					return nil, nil, err
				} else if ok {
					return nil, nil, fmt.Errorf("%s in %s is spelled %s: Pairtree keeps the files a sync moves aside in %s; rename it, then sync again",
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
	return &Pending{
		Batch:   batch,
		Synced:  Synced{Seq: head.Seq + int64(len(edits)), Manifest: next},
		Ops:     ops,
		Folders: folderList,
		Rescued: slots,
	}, edits, nil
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
	top       string // the checkout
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
		if err != nil {
			return fmt.Errorf("writing back %s: %w", op.Path, err)
		}
	}
	if !foldersDone {
		if err := wb.removeFolders(); err != nil {
			return err
		}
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
		for _, p := range wb.unwritten {
			delete(co.Synced.Manifest, p)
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
	}
	wb.br.Kept = append(wb.br.Kept, op.Path)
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
	fd, err := wb.t.dir(d, true)
	if errors.Is(err, errNotFolder) {
		return keep() // a save put something else on the way
	}
	if err != nil {
		return err
	}
	// The temporary file's folder may be stale after dir made folders.
	sfd, err = wb.t.dir(wb.slots(), false)
	if err != nil {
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
	wb.br.Rescued = append(wb.br.Rescued, op.Path)
	return nil
}

// checkCaseCollisions refuses a result with two paths, or folders above
// them, spelled alike but for letter case, which a file system that
// ignores case can't hold.
func checkCaseCollisions(next Manifest) error {
	seen := map[string]string{}
	for p := range next {
		for a := p; a != ""; a = parentPath(a) {
			k := strings.ToLower(a)
			if prev, ok := seen[k]; ok {
				if prev != a {
					return fmt.Errorf("the worktree has both %s and %s, which this checkout's file system can't tell apart: %w; rename one, then sync again", prev, a, ErrCantMerge)
				}
				break
			}
			seen[k] = a
		}
	}
	return nil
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
				if n == name || !strings.EqualFold(n, name) {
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
				return fmt.Errorf("the worktree has %s, but %s is on disk, which this checkout's file system can't tell apart from it: %w; move it, then sync again", a, other, ErrCantMerge)
			}
		}
	}
	return nil
}
