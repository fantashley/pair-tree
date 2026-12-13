package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/fantashley/pair-tree/internal/store"
)

// MergeOptions say whom a worktree merge, and the syncs it runs, are
// attributed to: the person Author names, else the agent Agent names,
// else Git's user.name.
type MergeOptions struct {
	Author string
	Agent  string
	// srcSeq, if set, is the record of the source to merge instead of
	// its head (a review's verdict pins one: review.go). The source's
	// checkouts aren't synced, since nothing of what they hold is
	// merged, and its included paths, which are its head's, aren't
	// added to the destination's.
	srcSeq *int64
}

// WorktreeMerge is what a worktree merge did.
type WorktreeMerge struct {
	// Src is the source head merged, and Dest the worktree merged into.
	Src  StateRef `json:"src"`
	Dest string   `json:"dest"`
	// Base is the merge base used.
	Base *MergeBase `json:"base,omitempty"`
	// UpToDate says Dest already held Src (Src is one of its
	// ancestors): nothing was recorded.
	UpToDate bool `json:"up_to_date,omitempty"`
	// Synced are the syncs of both worktrees' checkouts run first.
	Synced []SyncResult `json:"synced,omitempty"`
	// Batch is the merge's batch, Edits the merge and conflict edits in
	// it, and Record the sequence of its merge record (Dest's new head).
	Batch  string `json:"batch,omitempty"`
	Edits  []Edit `json:"edits"`
	Record int64  `json:"record,omitempty"`
	// Conflicts are the conflicts the merge made, and those writing it
	// back made with edits a checkout got since its first sync.
	Conflicts []ConflictStatus `json:"conflicts,omitempty"`
	// Written are the syncs that wrote the result to Dest's checkouts.
	// Failed describes the syncs, first or writing back, that failed:
	// such a checkout keeps its files, and its next sync records them
	// and writes the worktree's changes, merging where both changed.
	Written  []SyncResult `json:"written,omitempty"`
	Failed   []string     `json:"failed,omitempty"`
	Warnings []string     `json:"warnings,omitempty"`
}

// ErrMergeConflicted is wrapped by the error a worktree merge returns
// while either worktree has an unresolved conflict.
var ErrMergeConflicted = errors.New("has unresolved conflicts")

// mergeLocks returns the locks a merge between the worktrees needs: for
// each, its lock, its owner thread's, and what a sync of each of its
// checkouts needs (syncPlan).
func (e *Engine) mergeLocks(ids ...string) ([]store.LockKey, error) {
	var keys []store.LockKey
	for _, id := range ids {
		w, err := e.Worktree(id)
		if err != nil {
			return nil, err
		}
		keys = append(keys, store.WorktreeLock(id))
		if w.Owner != "" && CheckThreadID(w.Owner) == nil {
			keys = append(keys, store.ThreadLock(w.Owner))
		}
		for _, ref := range w.Checkouts {
			k, err := e.syncPlan(id, ref.ID, SyncOptions{})
			if err != nil {
				return nil, err
			}
			keys = append(keys, k...)
		}
	}
	return store.SortLockKeys(keys), nil
}

// mergeable reads a worktree a merge can use: one that exists, isn't
// tombstoned or reserved by a revert, and whose owner thread isn't being
// reverted or deleted.
func (e *Engine) mergeable(id string) (*Worktree, error) {
	w, err := e.ownableWorktree(id)
	if err != nil {
		return nil, err
	}
	if err := CheckNotReserved(w); err != nil {
		return nil, err
	}
	if w.Owner != "" {
		if _, err := e.Thread(w.Owner); err == nil {
			if err := e.CheckThreadSettled(w.Owner); err != nil {
				return nil, err
			}
		} else if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	return w, nil
}

// MergeWorktrees merges the worktree src into dest (docs/DESIGN.md,
// "Merging worktrees"). It takes the locks of both worktrees' checkouts,
// both worktrees and their owner threads, in the global order, and syncs
// every one of those checkouts first. It refuses while either worktree
// has a conflict entry, or is reserved by a revert. Then it works out
// the merge base (FindMergeBase), merges with the merge policy, and
// appends one batch to dest: the merge edits (with src), the conflict
// edits and a merge record naming src's head, even when there are
// conflicts. Last it writes the result back to dest's checkouts.
//
// If src's head is already an ancestor of dest's, nothing is recorded
// (UpToDate).
func (e *Engine) MergeWorktrees(ctx context.Context, src, dest string, opts MergeOptions) (*WorktreeMerge, error) {
	for _, id := range []string{src, dest} {
		if _, err := e.worktreePath(id, WorktreeFile); err != nil {
			return nil, err
		}
	}
	if src == dest {
		return nil, fmt.Errorf("can't merge worktree %s into itself", src)
	}
	if opts.Author != "" && opts.Agent != "" {
		return nil, errors.New("a merge is attributed to a person (--author) or an agent (--agent), not both")
	}
	var res *WorktreeMerge
	err := e.s.WithLocks(ctx, func() ([]store.LockKey, error) {
		return e.mergeLocks(src, dest)
	}, func(held *store.Locks) error {
		var err error
		res, err = e.mergeHeld(ctx, held, src, dest, opts)
		return err
	})
	return res, err
}

func (e *Engine) mergeHeld(ctx context.Context, held *store.Locks, src, dest string, opts MergeOptions) (*WorktreeMerge, error) {
	res := &WorktreeMerge{Dest: dest, Edits: []Edit{}}
	sw, err := e.mergeable(src)
	if err != nil {
		return nil, err
	}
	dw, err := e.mergeable(dest)
	if err != nil {
		return nil, err
	}
	if err := checkSamePolicy(sw, dw); err != nil {
		return nil, err
	}
	// Another session writing in one of its checkouts as a guest.
	if err := e.checkNoGuestsHeld(held, dw); err != nil {
		return nil, err
	}
	syncOpts := SyncOptions{Author: opts.Author, Agent: opts.Agent, IfChanged: true}
	// Sync every checkout first, so the merge sees what is on disk.
	for _, w := range []*Worktree{sw, dw} {
		if w == sw && opts.srcSeq != nil {
			continue
		}
		for _, ref := range w.Checkouts {
			if err := e.atStep("merge-sync"); err != nil {
				return res, err
			}
			sr, err := e.SyncHeld(ctx, held, ref.ID, syncOpts)
			if err != nil {
				// As in a revert, a checkout that can't be synced
				// keeps its files: its next sync records them and
				// merges them with the worktree's.
				if ctx.Err() != nil || isStopped(err) {
					return res, err
				}
				res.Failed = append(res.Failed, fmt.Sprintf("syncing checkout %s at %s before merging: %v", ref.ID, ref.Path, err))
				continue
			}
			res.Synced = append(res.Synced, *sr)
		}
	}
	// The syncs may have changed what they read.
	if sw, err = e.mergeable(src); err != nil {
		return res, err
	}
	if dw, err = e.mergeable(dest); err != nil {
		return res, err
	}
	var sh *State
	if opts.srcSeq != nil {
		sh, err = e.StateAtContext(ctx, src, *opts.srcSeq)
	} else {
		sh, err = e.Head(src)
	}
	if err != nil {
		return res, err
	}
	dh, err := e.Head(dest)
	if err != nil {
		return res, err
	}
	res.Src = StateRef{Worktree: src, Seq: sh.Seq}
	destRef := StateRef{Worktree: dest, Seq: dh.Seq}
	if up, err := e.newDAG().isAncestor(res.Src, destRef); err != nil {
		return res, err
	} else if up {
		// Src's included paths join Dest's here too, so a merge
		// interrupted after its append finishes when run again, even
		// over the conflicts it made: nothing new is merged.
		res.UpToDate = true
		if opts.srcSeq == nil {
			e.mergeIncluded(dw, sw, res)
		}
		return res, nil
	}
	for _, x := range []struct {
		w string
		m Manifest
	}{{src, sh.Manifest}, {dest, dh.Manifest}} {
		if c := conflictPaths(x.m); len(c) > 0 {
			return res, fmt.Errorf("worktree %s %w (%s): resolve them first", x.w, ErrMergeConflicted, joinPaths(c))
		}
	}
	author, err := e.mergeAuthor(ctx, dw, opts)
	if err != nil {
		return res, err
	}
	blobs := e.s.NewBlobBatch(held)
	merged, err := e.previewMerge(ctx, e.newDAG(), blobs, destRef, dh.Manifest, res.Src, sh.Manifest, res, mergeLimits{})
	if err != nil {
		return res, err
	}
	// The batch: merge edits, conflict edits, then the merge record.
	now := e.now()
	batch := store.NewID(store.PrefixBatch)
	next := dh.Manifest.Clone()
	var mergeEdits, conflictEdits []Edit
	// A path at or below a conflict of the result is the conflict's: a
	// folded subtree's paths go with it.
	inConflict := conflictOwner(merged.Manifest)
	for _, p := range manifestPaths(dh.Manifest, merged.Manifest) {
		before, after := entryAt(dh.Manifest, p), entryAt(merged.Manifest, p)
		if before.Equal(after) {
			continue
		}
		ed := Edit{Time: now, Batch: batch, Op: OpWrite, Path: p, Before: before, After: after,
			Thread: dw.Owner, Author: author, Origin: OriginMerge, Src: &res.Src}
		if after == nil {
			ed.Op = OpDelete
		}
		if inConflict(p) != "" {
			ed.Origin, ed.Src = OriginConflict, nil
		}
		if ed.Origin == OriginConflict {
			conflictEdits = append(conflictEdits, ed)
		} else {
			mergeEdits = append(mergeEdits, ed)
		}
	}
	if err := e.setTurnEvent(dw.Owner, false, nil, mergeEdits); err != nil {
		return res, err
	}
	if err := e.setTurnEvent(dw.Owner, false, nil, conflictEdits); err != nil {
		return res, err
	}
	seq := dh.Seq
	records := []any{}
	for _, ed := range slices.Concat(mergeEdits, conflictEdits) {
		seq++
		ed.Seq = seq
		if err := next.Apply(ed); err != nil {
			return res, err
		}
		res.Edits = append(res.Edits, ed)
	}
	for i := range res.Edits {
		records = append(records, &res.Edits[i])
	}
	seq++
	rec := &MergeRecord{Seq: seq, Batch: batch, Kind: KindMerge, Time: now, Src: res.Src, Base: res.Base,
		Thread: dw.Owner, Author: author}
	records = append(records, rec)
	// The blobs must be durable before a record names them.
	if err := blobs.Commit(); err != nil {
		return res, err
	}
	log, err := e.s.WorktreeLog(dest, EditsLog)
	if err != nil {
		return res, err
	}
	if err := e.atStep("merge-append"); err != nil {
		return res, err
	}
	b, err := log.Append(held, batch, records)
	if err != nil {
		return res, err
	}
	res.Batch, res.Record = batch, seq
	res.Conflicts = conflictStatuses(merged.Manifest)
	// A failure leaves a stale cache, which readers rebuild.
	if headPath, err := e.worktreePath(dest, HeadFile); err == nil {
		e.s.WriteJSON(headPath, State{Seq: seq, Offset: b.End, Manifest: next})
	}
	if err := e.atStep("merge-included"); err != nil {
		return res, err
	}
	if opts.srcSeq == nil {
		e.mergeIncluded(dw, sw, res)
	}
	// Write the result back to dest's checkouts.
	for _, ref := range dw.Checkouts {
		if err := e.atStep("merge-writeback"); err != nil {
			return res, err
		}
		sr, err := e.SyncHeld(ctx, held, ref.ID, syncOpts)
		if err != nil {
			if ctx.Err() != nil || isStopped(err) {
				return res, err
			}
			res.Failed = append(res.Failed, fmt.Sprintf("writing back checkout %s at %s: %v", ref.ID, ref.Path, err))
			continue
		}
		res.Written = append(res.Written, *sr)
		// Edits made to the checkout since the first sync can
		// conflict with the result.
		for _, p := range sr.NewConflicts() {
			i := slices.IndexFunc(sr.Conflicts, func(c ConflictStatus) bool { return c.Path == p })
			if !slices.ContainsFunc(res.Conflicts, func(c ConflictStatus) bool { return c.Path == p }) {
				res.Conflicts = append(res.Conflicts, sr.Conflicts[i])
			}
		}
	}
	return res, nil
}

// mergeIncluded adds src's included paths to dest's (sw and dw), which
// the merge holds locked; a failure is a warning in res.
func (e *Engine) mergeIncluded(dw, sw *Worktree, res *WorktreeMerge) {
	inc := unionSorted(dw.Included, sw.Included)
	if slices.Equal(inc, dw.Included) {
		return
	}
	dw.Included = inc
	path, err := e.worktreePath(dw.ID, WorktreeFile)
	if err == nil {
		err = e.s.WriteJSON(path, dw)
	}
	if err != nil {
		res.Warnings = append(res.Warnings, fmt.Sprintf("adding %s's included paths to %s: %v", sw.ID, dw.ID, err))
	}
}

// previewMerge merges the state src (whose manifest is srcM) into dest
// (destM), with the merge base FindMergeBase finds, storing what it makes
// through blobs. It sets res.Base and adds warnings to res. With lim it
// reads no more than a bounded reader may (ErrTooLarge).
func (e *Engine) previewMerge(ctx context.Context, dg *dag, blobs *store.BlobBatch, dest StateRef, destM Manifest, src StateRef, srcM Manifest, res *WorktreeMerge, lim mergeLimits) (*MergeResult, error) {
	base, baseM, warnings, err := e.findMergeBase(ctx, dg, dest, src, blobs)
	if err != nil {
		return nil, err
	}
	res.Base = base
	res.Warnings = append(res.Warnings, warnings...)
	m := e.NewMerger(blobs, MergeLabels{
		Ours:   fmt.Sprintf("%s (seq %d)", dest.Worktree, dest.Seq),
		Base:   "base " + base.String(),
		Theirs: fmt.Sprintf("%s (seq %d)", src.Worktree, src.Seq),
	})
	m.limits = lim
	merged, err := m.MergeManifests(ctx, baseM, destM, srcM)
	if err != nil {
		return nil, err
	}
	res.Warnings = append(res.Warnings, merged.Warnings...)
	return merged, nil
}

// mergeAuthor returns whom a merge into w is attributed to.
func (e *Engine) mergeAuthor(ctx context.Context, w *Worktree, opts MergeOptions) (Author, error) {
	switch {
	case opts.Agent != "":
		if err := store.CheckObjectID(opts.Agent); err != nil {
			return Author{}, fmt.Errorf("agent name: %w (lowercase letters, digits, '-' and '_')", err)
		}
		return Author{Kind: AuthorAgent, Name: opts.Agent}, nil
	case opts.Author != "":
		return Author{Kind: AuthorHuman, Name: opts.Author}, nil
	}
	if name := revertAuthor(ctx, []Worktree{*w}); name != "" {
		return Author{Kind: AuthorHuman, Name: name}, nil
	}
	return Author{Kind: AuthorUnknown}, nil
}

// manifestPaths returns every path of the manifests, sorted.
func manifestPaths(ms ...Manifest) []string {
	var out []string
	for _, m := range ms {
		out = slices.AppendSeq(out, maps.Keys(m))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func unionSorted(a, b []string) []string {
	out := slices.Concat(a, b)
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) == 0 {
		return nil
	}
	return out
}

// joinPaths lists paths for a message, the first few only.
func joinPaths(paths []string) string {
	const most = 5
	if len(paths) <= most {
		return strings.Join(paths, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(paths[:most], ", "), len(paths)-most)
}
