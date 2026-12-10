package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/fantashley/pair-tree/internal/store"
)

// UndoOptions say which of a thread's guest edits UndoGuestEdits undoes.
type UndoOptions struct {
	// Since, when set, picks the edits recorded after that event of the
	// thread (an edit's batch time later than the event's); nil or 0
	// picks every one.
	Since *int64
	// Worktree picks one worktree; "" means every worktree with guest
	// edits of the thread.
	Worktree string
	// Edits picks these sequences only, in Worktree.
	Edits []int64
	// Author names the person the undo is attributed to; "" means Git's
	// user.name.
	Author string
}

// UndoRefusal is why a worktree's undo was refused: a path, and the edit
// that stopped it (0 if none).
type UndoRefusal struct {
	Path   string `json:"path"`
	Edit   int64  `json:"edit,omitempty"`
	Reason string `json:"reason"`
}

// WorktreeUndo is what an undo did in one worktree.
type WorktreeUndo struct {
	Worktree string `json:"worktree"`
	// Undone are the sequences of the guest edits undone, Edits the
	// undo edits recorded for them (in Batch), and Refused why nothing
	// was.
	Undone  []int64       `json:"undone"`
	Batch   string        `json:"batch,omitempty"`
	Edits   []Edit        `json:"edits"`
	Refused []UndoRefusal `json:"refused,omitempty"`
	// Synced are the syncs run first, Written those that wrote the
	// result back, and Failed the ones that failed (as in a merge).
	Synced   []SyncResult `json:"synced,omitempty"`
	Written  []SyncResult `json:"written,omitempty"`
	Failed   []string     `json:"failed,omitempty"`
	Warnings []string     `json:"warnings,omitempty"`
}

// UndoResult is what UndoGuestEdits did.
type UndoResult struct {
	Thread    string         `json:"thread"`
	Worktrees []WorktreeUndo `json:"worktrees"`
}

// Refused reports whether any worktree's undo was refused.
func (r *UndoResult) Refused() bool {
	return slices.ContainsFunc(r.Worktrees, func(w WorktreeUndo) bool { return len(w.Refused) > 0 })
}

// ErrOwnWorktree is wrapped by the error an undo returns for a worktree
// the thread owns: its edits there are undone by a revert.
var ErrOwnWorktree = errors.New("is owned by the thread")

// UndoGuestEdits undoes the thread's guest edits (docs/DESIGN.md,
// "Undoing guest edits"): in each worktree, one batch, under the locks a
// merge into it holds and the thread's. A worktree whose undo is refused
// records nothing, and the others go on.
func (e *Engine) UndoGuestEdits(ctx context.Context, thread string, opts UndoOptions) (*UndoResult, error) {
	if _, err := e.Thread(thread); err != nil {
		return nil, err
	}
	if len(opts.Edits) > 0 && opts.Worktree == "" {
		return nil, errors.New("--edit needs --worktree: sequences are a worktree's")
	}
	var since time.Time
	if opts.Since != nil && *opts.Since != 0 {
		events, err := e.Events(thread)
		if err != nil {
			return nil, err
		}
		i := slices.IndexFunc(events, func(ev Event) bool { return ev.Seq == *opts.Since })
		if i < 0 {
			return nil, fmt.Errorf("thread %s has no event #%d", thread, *opts.Since)
		}
		since = events[i].Time
	}
	var wts []string
	if opts.Worktree != "" {
		if _, err := e.worktreePath(opts.Worktree, WorktreeFile); err != nil {
			return nil, err
		}
		wts = []string{opts.Worktree}
	} else {
		ge, err := e.GuestEditsOf(thread, since)
		if err != nil {
			return nil, err
		}
		for _, g := range ge {
			if slices.Contains(wts, g.Worktree) {
				continue
			}
			// A tombstoned worktree is history: nothing to write back.
			if w, err := e.Worktree(g.Worktree); err != nil || w.Tombstone {
				continue
			}
			wts = append(wts, g.Worktree)
		}
	}
	res := &UndoResult{Thread: thread, Worktrees: []WorktreeUndo{}}
	for _, wt := range wts {
		var wu *WorktreeUndo
		err := e.s.WithLocks(ctx, func() ([]store.LockKey, error) {
			keys, err := e.mergeLocks(wt)
			if err != nil {
				return nil, err
			}
			return store.SortLockKeys(append(keys, store.ThreadLock(thread))), nil
		}, func(held *store.Locks) error {
			var err error
			wu, err = e.undoHeld(ctx, held, thread, wt, since, opts)
			return err
		})
		if wu != nil {
			res.Worktrees = append(res.Worktrees, *wu)
		}
		if err != nil {
			return res, fmt.Errorf("undoing the guest edits of thread %s in worktree %s: %w", thread, wt, err)
		}
	}
	return res, nil
}

// undoPath is what the walk found for one path.
type undoPath struct {
	undone   []int64 // the selected edits undone, newest first
	earliest int64
}

func (e *Engine) undoHeld(ctx context.Context, held *store.Locks, thread, wt string, since time.Time, opts UndoOptions) (*WorktreeUndo, error) {
	res := &WorktreeUndo{Worktree: wt, Undone: []int64{}, Edits: []Edit{}}
	w, err := e.mergeable(wt)
	if err != nil {
		return nil, err
	}
	if w.Owner == thread {
		return nil, fmt.Errorf("worktree %s %w %s: revert the thread instead", wt, ErrOwnWorktree, thread)
	}
	if err := e.CheckThreadSettled(thread); err != nil {
		return nil, err
	}
	if err := e.checkNoGuestsHeld(held, w); err != nil {
		return nil, err
	}
	syncOpts := SyncOptions{Author: opts.Author, IfChanged: true}
	for _, ref := range w.Checkouts {
		if err := e.atStep("undo-sync"); err != nil {
			return res, err
		}
		sr, err := e.SyncHeld(ctx, held, ref.ID, syncOpts)
		if err != nil {
			if ctx.Err() != nil || isStopped(err) {
				return res, err
			}
			// What is on disk there may change what can be undone
			// (an agent's tool may be writing): undo nothing.
			res.Failed = append(res.Failed, fmt.Sprintf("syncing checkout %s at %s before undoing: %v", ref.ID, ref.Path, err))
			res.Refused = append(res.Refused, UndoRefusal{Reason: fmt.Sprintf("the checkout at %s couldn't be synced first: %v", ref.Path, err)})
			continue
		}
		res.Synced = append(res.Synced, *sr)
	}
	if len(res.Refused) > 0 {
		return res, nil
	}
	if w, err = e.mergeable(wt); err != nil {
		return res, err
	}
	lg, err := e.readWorktreeLog(wt)
	if err != nil {
		return res, err
	}

	// The selection.
	selected := map[int64]bool{}
	for i, r := range lg.recs {
		ed := r.edit
		if ed == nil || ed.Thread != thread || !ed.Guest || len(ed.Undo) > 0 {
			continue
		}
		seq := int64(i) + 1
		if len(opts.Edits) > 0 {
			selected[seq] = slices.Contains(opts.Edits, seq)
		} else {
			selected[seq] = ed.Time.After(since)
		}
	}
	for _, seq := range opts.Edits {
		if !selected[seq] {
			return res, fmt.Errorf("record %d of worktree %s isn't a guest edit of thread %s (an undo edit can't be undone)", seq, wt, thread)
		}
	}
	touches := func(ed *Edit, p string) bool {
		return ed.Path == p || ed.Op == OpRename && ed.From == p
	}
	var paths []string
	for seq, ok := range selected {
		if !ok {
			continue
		}
		ed := lg.recs[seq-1].edit
		paths = append(paths, ed.Path)
		if ed.Op == OpRename {
			paths = append(paths, ed.From)
		}
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)
	if len(paths) == 0 {
		return res, nil
	}

	// The walk, path by path, from the head back.
	walks := map[string]*undoPath{}
	for _, p := range paths {
		u := &undoPath{}
		passed := map[int64]bool{}
		stop := int64(0)
		for i := len(lg.recs) - 1; i >= 0; i-- {
			ed, seq := lg.recs[i].edit, int64(i)+1
			if ed == nil || !touches(ed, p) {
				continue
			}
			switch {
			case ed.Thread == thread && len(ed.Undo) > 0:
				for _, s := range ed.Undo {
					passed[s] = true
				}
				continue
			case passed[seq]:
				continue
			case selected[seq]:
				u.undone = append(u.undone, seq)
				u.earliest = seq
				continue
			}
			stop = seq
			break
		}
		if stop > 0 {
			if r := undoRefusal(lg, thread, p, stop, selected, touches); r != nil {
				res.Refused = append(res.Refused, *r)
				continue
			}
		}
		walks[p] = u
	}
	if len(res.Refused) > 0 {
		return res, nil
	}

	// The entries before each path's earliest undone edit, by replaying
	// the log once; the replay ends at the head.
	need := map[int64][]string{}
	for p, u := range walks {
		if u.earliest > 0 {
			need[u.earliest] = append(need[u.earliest], p)
		}
	}
	m := lg.start.Clone()
	before := map[string]*Entry{}
	for i, r := range lg.recs {
		if r.edit == nil {
			continue
		}
		for _, p := range need[int64(i)+1] {
			before[p] = entryAt(m, p)
		}
		if err := m.Apply(*r.edit); err != nil {
			return res, fmt.Errorf("worktree %s: %w", wt, err)
		}
	}

	// The result.
	author, err := e.mergeAuthor(ctx, w, MergeOptions{Author: opts.Author})
	if err != nil {
		return res, err
	}
	now := e.now()
	batch := store.NewID(store.PrefixBatch)
	next := m.Clone()
	var edits []Edit
	recorded := map[string]bool{}
	var restored []string
	zero := int64(0)
	for _, p := range paths {
		u := walks[p]
		if u.earliest == 0 {
			continue
		}
		cur, want := entryAt(m, p), before[p]
		if cur.Equal(want) {
			continue
		}
		if cur != nil && cur.Type == TypeConflict || want != nil && want.Type == TypeConflict {
			// Never write a conflict into another thread's worktree, nor
			// replace one there.
			res.Refused = append(res.Refused, UndoRefusal{Path: p, Edit: u.earliest,
				Reason: "undoing it would replace or bring back a conflict"})
			continue
		}
		undone := slices.Clone(u.undone)
		slices.Sort(undone)
		ed := Edit{Time: now, Batch: batch, Op: OpWrite, Path: p, Before: cur, After: want, Thread: thread,
			Event: &zero, Guest: true, Author: author, Origin: OriginRevert,
			Src: &StateRef{Worktree: wt, Seq: u.earliest - 1}, Undo: undone}
		if want == nil {
			ed.Op = OpDelete
		} else {
			restored = append(restored, p)
		}
		edits = append(edits, ed)
		recorded[p] = true
		res.Undone = append(res.Undone, undone...)
	}
	// A rename's two ends are undone together or not at all.
	for _, p := range paths {
		for _, seq := range walks[p].undone {
			ed := lg.recs[seq-1].edit
			if ed.Op == OpRename && recorded[ed.Path] != recorded[ed.From] {
				res.Refused = append(res.Refused, UndoRefusal{Path: p, Edit: seq,
					Reason: fmt.Sprintf("undoing the rename of %s to %s (record %d) would change only one of its ends", ed.From, ed.Path, seq)})
			}
		}
	}
	for _, ed := range edits {
		if err := next.Apply(ed); err != nil {
			return res, err
		}
	}
	changed := make([]string, 0, len(edits))
	for _, ed := range edits {
		changed = append(changed, ed.Path)
	}
	res.Refused = append(res.Refused, e.checkUndoResult(w, m, next, restored, changed)...)
	if len(res.Refused) > 0 {
		res.Undone, edits = []int64{}, nil
		return res, nil
	}
	slices.Sort(res.Undone)
	res.Undone = slices.Compact(res.Undone)
	if len(edits) == 0 {
		return res, nil
	}

	seq := int64(len(lg.recs))
	records := make([]any, 0, len(edits))
	for i := range edits {
		seq++
		edits[i].Seq = seq
	}
	res.Edits = edits
	for i := range res.Edits {
		records = append(records, &res.Edits[i])
	}
	log, err := e.s.WorktreeLog(wt, EditsLog)
	if err != nil {
		return res, err
	}
	if err := e.atStep("undo-append"); err != nil {
		return res, err
	}
	b, err := log.Append(held, batch, records)
	if err != nil {
		return res, err
	}
	res.Batch = batch
	// A failure leaves a stale cache, which readers rebuild.
	if headPath, err := e.worktreePath(wt, HeadFile); err == nil {
		e.s.WriteJSON(headPath, State{Seq: seq, Offset: b.End, Manifest: next})
	}
	for _, ref := range w.Checkouts {
		if err := e.atStep("undo-writeback"); err != nil {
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
	}
	return res, nil
}

// undoRefusal says why the walk of path p, stopped by record stop, can't
// undo the selected edits of p before it, or nil if it can: each is
// undone already, by an undo edit before stop that no revert after it
// may have rewound.
func undoRefusal(lg *worktreeLog, thread, p string, stop int64, selected map[int64]bool, touches func(*Edit, string) bool) *UndoRefusal {
	undoneBy := map[int64]int64{} // a selected edit → the undo edit that compensates it
	for i := int64(0); i < stop-1; i++ {
		ed := lg.recs[i].edit
		if ed != nil && ed.Thread == thread && len(ed.Undo) > 0 && touches(ed, p) {
			for _, s := range ed.Undo {
				undoneBy[s] = i + 1
			}
		}
	}
	stopper := lg.recs[stop-1].edit
	for i := int64(0); i < stop-1; i++ {
		seq := i + 1
		ed := lg.recs[i].edit
		if ed == nil || !selected[seq] || !touches(ed, p) {
			continue
		}
		u, ok := undoneBy[seq]
		if !ok {
			return &UndoRefusal{Path: p, Edit: stop, Reason: fmt.Sprintf("%s changed it (record %d) after thread %s's edit (record %d)",
				describeAuthor(stopper), stop, thread, seq)}
		}
		// Undone already; unless a revert after that undo may have
		// brought it back.
		for j := u; j < int64(len(lg.recs)); j++ {
			later := lg.recs[j].edit
			if later != nil && touches(later, p) && later.Origin == OriginRevert && len(later.Undo) == 0 {
				return &UndoRefusal{Path: p, Edit: j + 1, Reason: fmt.Sprintf("a revert (record %d) may have brought back thread %s's edit (record %d), undone by record %d",
					j+1, thread, seq, u)}
			}
		}
	}
	return nil
}

// describeAuthor names who made an edit, for a message.
func describeAuthor(ed *Edit) string {
	who := ed.Author.String()
	if ed.Thread != "" {
		who += " (thread " + ed.Thread + ")"
	}
	return who
}

// checkUndoResult checks that the undo's result next (from the head m,
// restoring the paths restored) can be written back: no file or gitlink
// with paths below it that m didn't have, no two paths spelled alike
// but for letter case involving a restored path, and no changed path
// below a nested repository in one of the worktree's checkouts.
func (e *Engine) checkUndoResult(w *Worktree, m, next Manifest, restored, changed []string) []UndoRefusal {
	var out []UndoRefusal
	had := map[string]bool{}
	for _, r := range CollisionRoots(m) {
		had[r] = true
	}
	for _, r := range CollisionRoots(next) {
		if !had[r] {
			out = append(out, UndoRefusal{Path: r, Reason: "the result would have paths below " + r + ", which isn't a folder"})
		}
	}
	spellings := map[string]map[string]bool{}
	for p := range next {
		for _, a := range append(ancestors(p), p) {
			k := foldName(a)
			if spellings[k] == nil {
				spellings[k] = map[string]bool{}
			}
			spellings[k][a] = true
		}
	}
	for _, p := range restored {
		for _, a := range append(ancestors(p), p) {
			if len(spellings[foldName(a)]) > 1 {
				out = append(out, UndoRefusal{Path: p, Reason: "the result would have paths spelled alike but for letter case at " + a})
				break
			}
		}
	}
	for _, ref := range w.Checkouts {
		for _, p := range changed {
			for _, a := range ancestors(p) {
				if _, err := os.Lstat(filepath.Join(ref.Path, filepath.FromSlash(a), ".git")); err == nil {
					out = append(out, UndoRefusal{Path: p, Reason: fmt.Sprintf("%s is a nested repository in the checkout at %s", a, ref.Path)})
					break
				}
			}
		}
	}
	return out
}
