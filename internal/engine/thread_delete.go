package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/fantashley/pair-tree/internal/store"
)

// DeletePlan says what deleting a thread removes, and, once Done, did.
type DeletePlan struct {
	Thread string `json:"thread"`
	// Deleted are the worktrees the thread owns that nothing surviving
	// reaches: they are removed with their logs.
	Deleted []string `json:"deleted"`
	// Tombstoned are the worktrees the thread owns that a surviving
	// worktree names as its fork origin or a merge source, directly or
	// through other tombstoned worktrees: they are hidden, their logs
	// kept for merge bases and blame.
	Tombstoned []string `json:"tombstoned"`
	// Removed are worktrees tombstoned earlier that no surviving
	// worktree reaches once this thread is gone.
	Removed []string `json:"removed"`
	// Checkouts are the checkouts of those worktrees. They stop being
	// checkouts; their folders are left on disk as they are.
	Checkouts []CheckoutRef `json:"checkouts"`
	// Done says the thread was deleted (DeleteThread with force).
	Done bool `json:"done"`
}

// worktreeSources returns the worktrees w names as its fork origin or as
// the source of a merge record or merge edit in its log.
func (e *Engine) worktreeSources(w *Worktree) ([]string, error) {
	var out []string
	if w.ForkOrigin != nil && w.ForkOrigin.Worktree != "" {
		out = append(out, w.ForkOrigin.Worktree)
	}
	log, err := e.s.WorktreeLog(w.ID, EditsLog)
	if err != nil {
		return nil, err
	}
	err = log.ReadBatches(func(b store.Batch) error {
		for _, raw := range b.Records {
			var r struct {
				Src *StateRef `json:"src"`
			}
			if err := json.Unmarshal(raw, &r); err != nil {
				return fmt.Errorf("worktree %s: %w", w.ID, err)
			}
			if r.Src != nil && r.Src.Worktree != "" && r.Src.Worktree != w.ID {
				out = append(out, r.Src.Worktree)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// planDelete works out what deleting the thread removes, and the locks
// that needs: ThreadLocks, plus the locks of earlier tombstones it
// removes.
//
// Every worktree that survives (isn't tombstoned and isn't the thread's)
// keeps alive whatever it reaches through fork origins and merge
// sources. Of the thread's worktrees, those reached are tombstoned and
// the rest deleted; earlier tombstones no longer reached are removed.
func (e *Engine) planDelete(thread string) (*DeletePlan, []store.LockKey, error) {
	all, err := e.listWorktrees("", true)
	if err != nil {
		return nil, nil, err
	}
	byID := map[string]*Worktree{}
	for i := range all {
		byID[all[i].ID] = &all[i]
	}
	reached := map[string]bool{}
	var queue []string
	for _, w := range all {
		if !w.Tombstone && w.Owner != thread {
			queue = append(queue, w.ID)
		}
	}
	// A worktree a surviving thread handed over (to a new conversation)
	// holds that thread's history: it is kept while the thread is.
	handed, err := e.handedOverBy(thread, all)
	if err != nil {
		return nil, nil, err
	}
	for _, id := range handed {
		if !reached[id] {
			reached[id] = true
			queue = append(queue, id)
		}
	}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		w, ok := byID[id]
		if !ok {
			continue // a source that no longer exists
		}
		srcs, err := e.worktreeSources(w)
		if err != nil {
			return nil, nil, err
		}
		for _, s := range srcs {
			if !reached[s] {
				reached[s] = true
				queue = append(queue, s)
			}
		}
	}
	p := &DeletePlan{Thread: thread, Deleted: []string{}, Tombstoned: []string{}, Removed: []string{}, Checkouts: []CheckoutRef{}}
	var ids []string
	for _, w := range all {
		switch {
		case w.Tombstone && !reached[w.ID]:
			p.Removed = append(p.Removed, w.ID)
		case w.Tombstone:
			continue
		case w.Owner != thread:
			continue
		case reached[w.ID]:
			p.Tombstoned = append(p.Tombstoned, w.ID)
		default:
			p.Deleted = append(p.Deleted, w.ID)
		}
		ids = append(ids, w.ID)
		p.Checkouts = append(p.Checkouts, w.Checkouts...)
	}
	keys, err := e.WorktreeLocks(ids...)
	if err != nil {
		return nil, nil, err
	}
	return p, store.SortLockKeys(append(keys, store.ThreadLock(thread))), nil
}

// handedOverBy returns the worktrees that threads other than the one
// being deleted handed over: named by a handover's detach event in their
// logs, or by a committed handover not yet finished; and the tombstones
// their events name at a head.
func (e *Engine) handedOverBy(deleting string, all []Worktree) ([]string, error) {
	var out []string
	tomb := map[string]bool{}
	for _, w := range all {
		if w.Tombstone {
			tomb[w.ID] = true
		}
	}
	for _, w := range all {
		if h := w.Handover; h != nil && h.From != deleting {
			if _, err := e.Thread(h.From); err == nil {
				out = append(out, w.ID)
			} else if !errors.Is(err, ErrNotFound) {
				return nil, err
			}
		}
	}
	threads, err := e.readThreads()
	if err != nil {
		return nil, err
	}
	for _, t := range threads {
		if t.ID == deleting {
			continue
		}
		evs, err := e.Events(t.ID)
		if err != nil {
			return nil, err
		}
		for _, ev := range evs {
			if ev.Kind == EventDetach && ev.To != "" && ev.Worktree != "" {
				out = append(out, ev.Worktree)
			}
			// A tombstone a surviving thread's events name at a head
			// (one a pull brought in for them) stays while the thread
			// does: fork --at and revert read that state.
			for w := range ev.Heads {
				if tomb[w] {
					out = append(out, w)
				}
			}
			if ev.Worktree != "" && ev.Head != nil && tomb[ev.Worktree] {
				out = append(out, ev.Worktree)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// DeleteFile, in a thread's folder, lists the worktrees a forced delete
// set out to remove, so a retry finishes removing them even once their
// documents are gone. It goes with the thread's folder.
const DeleteFile = "delete.json"

// deleteRecord is DeleteFile.
type deleteRecord struct {
	Worktrees []string `json:"worktrees"`
}

func (e *Engine) readDeleteRecord(thread string) (*deleteRecord, error) {
	path, err := e.threadPath(thread, DeleteFile)
	if err != nil {
		return nil, err
	}
	var r deleteRecord
	if err := store.ReadJSON(path, &r); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return &r, nil
		}
		return nil, err
	}
	for _, id := range r.Worktrees {
		if !store.HasPrefix(id, store.PrefixWorktree) {
			return nil, fmt.Errorf("%s names %q, not a worktree", path, id)
		}
	}
	return &r, nil
}

// ErrUnsettled is wrapped by the error DeleteThread returns for a
// checkout with an interrupted sync or saves a sync rescued but hasn't
// recorded yet: deleting would lose the plan that puts its files right.
var ErrUnsettled = errors.New("has an unfinished sync")

// checkSettled refuses a checkout whose record holds an interrupted sync,
// or whose folder holds rescued saves no sync has recorded.
func (e *Engine) checkSettled(ref CheckoutRef) error {
	co, err := e.Checkout(ref.ID)
	if errors.Is(err, ErrNotFound) {
		return nil // removed by an earlier, interrupted delete
	}
	if err != nil {
		return err
	}
	hint := fmt.Sprintf("run `pair-tree sync %s` first", co.Path)
	if co.Pending != nil {
		return fmt.Errorf("checkout %s at %s %w (batch %s); %s", co.ID, co.Path, ErrUnsettled, co.Pending.Batch, hint)
	}
	consumed := consumedSlots(co)
	root := filepath.Join(co.Path, filepath.FromSlash(rescuedDir))
	batches, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, b := range batches {
		if !b.IsDir() {
			continue
		}
		slots, err := os.ReadDir(filepath.Join(root, b.Name()))
		if err != nil {
			return err
		}
		for _, sl := range slots {
			// A slot is a folder with its saved data; anything else
			// (a stray file, a slot an interrupted sync never filled,
			// which Pending covers) holds no save.
			if !sl.IsDir() || consumed[b.Name()+"/"+sl.Name()] {
				continue
			}
			// A kept slot is never recorded, and deleting leaves the
			// folder (and the slot) as it is.
			if _, err := os.Lstat(filepath.Join(root, b.Name(), sl.Name(), keptFile)); err == nil {
				continue
			}
			if _, err := os.Lstat(filepath.Join(root, b.Name(), sl.Name(), "data")); err == nil {
				return fmt.Errorf("checkout %s at %s %w: saves rescued from a sync aren't recorded yet; %s",
					co.ID, co.Path, ErrUnsettled, hint)
			}
		}
	}
	return nil
}

// DeleteThread deletes the thread and the worktrees it owns, as
// planDelete says: worktrees something surviving reaches are tombstoned
// instead. Their checkouts stop being checkouts, but the folders are left
// as they are. Without force it only returns the plan.
//
// It holds the locks of the thread, its worktrees and their checkouts
// (and of the tombstones it removes), and refuses while the thread has
// an unfinished revert, or while one of those checkouts has an unfinished
// sync (ErrUnsettled). An interrupted delete is finished by running it
// again: see deleteHeld.
func (e *Engine) DeleteThread(ctx context.Context, thread string, force bool) (*DeletePlan, error) {
	if _, err := e.Thread(thread); errors.Is(err, ErrNotFound) && force {
		return e.finishThreadRemoval(ctx, thread, err)
	} else if err != nil {
		return nil, err
	}
	locks := func() (*DeletePlan, []store.LockKey, error) {
		p, keys, err := e.planDelete(thread)
		if err != nil {
			return nil, nil, err
		}
		rec, err := e.readDeleteRecord(thread)
		if err != nil {
			return nil, nil, err
		}
		for _, id := range rec.Worktrees {
			keys = append(keys, store.WorktreeLock(id))
		}
		// A committed handover naming the thread is finished first.
		more, err := e.OwnerEventLocks(thread)
		if err != nil {
			return nil, nil, err
		}
		return p, store.SortLockKeys(append(keys, more...)), nil
	}
	// WithLocks calls the plan a last time holding the locks it names,
	// and runs fn only if they cover it: fn uses that plan. Planning again
	// in fn could see other threads' unlocked worktrees change and want a
	// lock it doesn't hold. Edges to this thread's worktrees can't appear
	// meanwhile: a fork or merge holds its source's lock.
	var p *DeletePlan
	var plan *DeletePlan
	err := e.s.WithLocks(ctx, func() ([]store.LockKey, error) {
		var keys []store.LockKey
		var err error
		p, keys, err = locks()
		return keys, err
	}, func(held *store.Locks) error {
		if _, err := e.Thread(thread); err != nil {
			return err
		}
		if err := e.CheckNotReverting(thread); err != nil {
			return err
		}
		// A `workspace add --fork` still making it.
		if err := e.checkNoForkAdd(thread); err != nil {
			return err
		}
		for _, ref := range p.Checkouts {
			if err := e.checkSettled(ref); err != nil {
				return err
			}
		}
		// Another session writing in one of its checkouts as a guest.
		for _, id := range append(slices.Clone(p.Deleted), p.Tombstoned...) {
			if err := e.checkLiveGuests(id); err != nil {
				return err
			}
		}
		plan = p
		if !force {
			return nil // a preview writes nothing
		}
		// A committed handover naming the thread is finished first (it
		// changes no owner: the plan stands).
		if err := e.FinishOwnerEventsHeld(held, thread); err != nil {
			return err
		}
		return e.deleteHeld(p)
	})
	if err != nil {
		return nil, err
	}
	return plan, nil
}

// finishThreadRemoval finishes a delete interrupted while it removed the
// thread's folder, the last step: it removes what is left, under the
// thread's lock. If nothing is left, it returns notFound.
func (e *Engine) finishThreadRemoval(ctx context.Context, thread string, notFound error) (*DeletePlan, error) {
	dir, err := e.s.ThreadDir(thread)
	if err != nil {
		return nil, err
	}
	held, err := e.s.Lock(ctx, store.ThreadLock(thread))
	if err != nil {
		return nil, err
	}
	defer held.Release()
	left := filepath.Join(filepath.Dir(dir), store.RemoveTreeTemp(dir))
	if _, err := os.Lstat(left); errors.Is(err, fs.ErrNotExist) {
		return nil, notFound
	} else if err != nil {
		return nil, err
	}
	if err := e.s.RemoveTree(dir); err != nil {
		return nil, err
	}
	return &DeletePlan{Thread: thread, Deleted: []string{}, Tombstoned: []string{}, Removed: []string{},
		Checkouts: []CheckoutRef{}, Done: true}, nil
}

// deleteHeld carries out a delete plan, so that running it again after a
// crash at any point finishes the job:
//
//  1. Record the worktrees to remove in delete.json (with any an earlier
//     attempt listed).
//  2. For each worktree to tombstone or remove: delete its checkouts'
//     records, then write it without them (a tombstone also loses its
//     owner, in the same write), so a retry still finds the checkouts
//     until their records are gone.
//  3. Remove each listed worktree's folder (store.RemoveTree, which also
//     finishes an interrupted removal).
//  4. Remove the thread's folder; a retry that finds only its leftover
//     finishes that (finishThreadRemoval).
func (e *Engine) deleteHeld(p *DeletePlan) error {
	rec, err := e.readDeleteRecord(p.Thread)
	if err != nil {
		return err
	}
	// An earlier attempt's worktrees that still exist are in this plan
	// again, decided afresh; the others may have a removal to finish.
	remove := slices.Concat(p.Deleted, p.Removed)
	for _, id := range rec.Worktrees {
		if _, err := e.Worktree(id); errors.Is(err, ErrNotFound) {
			remove = append(remove, id)
		} else if err != nil {
			return err
		}
	}
	slices.Sort(remove)
	remove = slices.Compact(remove)
	recPath, err := e.threadPath(p.Thread, DeleteFile)
	if err != nil {
		return err
	}
	if err := e.atStep("delete-record"); err != nil {
		return err
	}
	if err := e.s.WriteJSON(recPath, deleteRecord{Worktrees: remove}); err != nil {
		return err
	}
	tombstone := map[string]bool{}
	for _, id := range p.Tombstoned {
		tombstone[id] = true
	}
	for _, id := range slices.Concat(p.Tombstoned, p.Deleted, p.Removed) {
		w, err := e.Worktree(id)
		if err != nil {
			return err
		}
		if len(w.Checkouts) == 0 && !tombstone[id] {
			continue
		}
		if err := e.atStep("unlist"); err != nil {
			return err
		}
		if err := e.removeCheckoutRecords(w.Checkouts); err != nil {
			return err
		}
		if err := e.atStep("unlist-write"); err != nil {
			return err
		}
		w.Checkouts = nil
		if tombstone[id] {
			w.Tombstone, w.Owner = true, ""
		}
		path, err := e.worktreePath(id, WorktreeFile)
		if err != nil {
			return err
		}
		if err := e.s.WriteJSON(path, w); err != nil {
			return err
		}
	}
	for _, id := range remove {
		dir, err := e.s.WorktreeDir(id)
		if err != nil {
			return err
		}
		if err := e.atStep("remove " + id); err != nil {
			return err
		}
		if err := e.s.RemoveTree(dir); err != nil {
			return err
		}
	}
	dir, err := e.s.ThreadDir(p.Thread)
	if err != nil {
		return err
	}
	// The sessions still bound to it keep its epoch, so a revoked one
	// stays revoked once it is gone.
	if err := e.markDeletedThread(p.Thread); err != nil {
		return err
	}
	if err := e.atStep("remove " + p.Thread); err != nil {
		return err
	}
	if err := e.s.RemoveTree(dir); err != nil {
		return err
	}
	p.Done = true
	return nil
}

// removeCheckoutRecords removes the records of the given checkouts, and
// their claims. A missing record is not an error.
func (e *Engine) removeCheckoutRecords(refs []CheckoutRef) error {
	for _, ref := range refs {
		for _, pathOf := range []func(string) (string, error){e.s.ClaimPath, e.s.CheckoutPath} {
			path, err := pathOf(ref.ID)
			if err != nil {
				return err
			}
			if err := e.s.RemoveFile(path); err != nil {
				return err
			}
		}
	}
	return nil
}
