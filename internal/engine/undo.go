package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	Undone []int64 `json:"undone"`
	Batch  string  `json:"batch,omitempty"`
	// Replayed are the paths whose undo kept later changes by replaying
	// them (docs/DESIGN.md, "Undoing guest edits").
	Replayed []string      `json:"replayed,omitempty"`
	Edits    []Edit        `json:"edits"`
	Refused  []UndoRefusal `json:"refused,omitempty"`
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
	if len(opts.Edits) > 0 && opts.Since != nil {
		return nil, errors.New("--since and --edit can't be given together: --edit names the records to undo")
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
			// One the thread owns now (attached after it edited there as
			// a guest) is undone by reverting the thread.
			if w, err := e.Worktree(g.Worktree); err != nil || w.Tombstone || w.Owner == thread {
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
	undone   []int64 // the outstanding edits undone, oldest first
	earliest int64
	replay   []int64 // the later records replayed onto the result, oldest first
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

	// The walk, path by path: the edits an undo edit of the thread
	// lists are done; the selected ones not done are outstanding.
	walks := map[string]*undoPath{}
	need := map[int64][]string{} // a record → the paths whose entries around it are needed
	revertHeadOf := int64(-2)    // not read yet
	reverted := func(earliest int64) (*UndoRefusal, error) {
		if r := revertedSince(lg, -1, thread, earliest); r != nil {
			return r, nil
		}
		if revertHeadOf == -2 {
			h, err := e.revertHead(wt)
			if err != nil {
				return nil, err
			}
			revertHeadOf = h
		}
		return revertedSince(lg, revertHeadOf, thread, earliest), nil
	}
	for _, p := range paths {
		u := &undoPath{}
		undoneBy := map[int64]int64{} // a done edit → the last undo edit that lists it
		var mine []int64              // the records of p, oldest first
		for i, r := range lg.recs {
			ed, seq := r.edit, int64(i)+1
			if ed == nil || !touches(ed, p) {
				continue
			}
			mine = append(mine, seq)
			if ed.Thread == thread && len(ed.Undo) > 0 {
				for _, s := range ed.Undo {
					undoneBy[s] = seq
				}
			}
		}
		var refusal *UndoRefusal
		for _, seq := range mine {
			if !selected[seq] {
				continue
			}
			if by, ok := undoneBy[seq]; ok {
				if refusal = rewoundUndo(lg, thread, p, seq, by, touches); refusal != nil {
					break
				}
				continue
			}
			if u.earliest == 0 {
				u.earliest = seq
			}
			u.undone = append(u.undone, seq)
		}
		if refusal != nil {
			res.Refused = append(res.Refused, *refusal)
			continue
		}
		if u.earliest > 0 {
			if refusal, err := reverted(u.earliest); err != nil {
				return res, err
			} else if refusal != nil {
				refusal.Path = p
				res.Refused = append(res.Refused, *refusal)
				continue
			}
			need[u.earliest] = append(need[u.earliest], p)
			outstanding := func(seq int64) bool { return slices.Contains(u.undone, seq) }
			replay, _, refusal := undoReplay(lg, thread, p, u.earliest, int64(len(lg.recs))+1, outstanding, touches)
			if refusal != nil {
				res.Refused = append(res.Refused, *refusal)
				continue
			}
			u.replay = replay
			for _, seq := range replay {
				need[seq] = append(need[seq], p)
			}
		}
		walks[p] = u
	}
	if len(res.Refused) > 0 {
		return res, nil
	}

	// The entries around the records the walks need, by replaying the
	// log once; the replay ends at the head.
	type at struct {
		seq  int64
		path string
	}
	m := lg.start.Clone()
	before, after := map[at]*Entry{}, map[at]*Entry{}
	for i, r := range lg.recs {
		if r.edit == nil {
			continue
		}
		seq := int64(i) + 1
		for _, p := range need[seq] {
			before[at{seq, p}] = entryAt(m, p)
		}
		if err := m.Apply(*r.edit); err != nil {
			return res, fmt.Errorf("worktree %s: %w", wt, err)
		}
		for _, p := range need[seq] {
			after[at{seq, p}] = entryAt(m, p)
		}
	}

	// Each path's result: its entry before the earliest outstanding
	// edit, with every later edit that isn't outstanding replayed onto
	// it.
	blobs := e.s.NewBlobBatch(held)
	merger := e.NewMerger(blobs, MergeLabels{Ours: "undo", Base: "before", Theirs: "after"})
	results := map[string]*Entry{}
	for _, p := range paths {
		u := walks[p]
		if u.earliest == 0 {
			continue
		}
		acc := before[at{u.earliest, p}]
		var refusal *UndoRefusal
		for _, seq := range u.replay {
			ed := lg.recs[seq-1].edit
			ent, warnings, err := merger.MergeEntry(ctx, p, before[at{seq, p}], acc, after[at{seq, p}])
			switch {
			case errors.Is(err, ErrNestedConflict) || err == nil && ent != nil && ent.Type == TypeConflict:
				refusal = &UndoRefusal{Path: p, Edit: seq, Reason: fmt.Sprintf("%s's change (record %d) can't be kept without thread %s's edit (record %d): undoing it would make a conflict",
					describeAuthor(ed), seq, thread, u.earliest)}
			case err != nil:
				return res, err
			case len(warnings) > 0:
				refusal = &UndoRefusal{Path: p, Edit: seq, Reason: fmt.Sprintf("%s's change (record %d) can't be kept without thread %s's edit (record %d): %s",
					describeAuthor(ed), seq, thread, u.earliest, strings.Join(warnings, "; "))}
			}
			if refusal != nil {
				break
			}
			acc = ent
		}
		if refusal != nil {
			res.Refused = append(res.Refused, *refusal)
			continue
		}
		results[p] = acc
	}
	if len(res.Refused) > 0 {
		return res, nil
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
		cur, want := entryAt(m, p), results[p]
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
		if len(u.replay) > 0 {
			res.Replayed = append(res.Replayed, p)
		}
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
		res.Undone, res.Replayed, edits = []int64{}, nil, nil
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
	// The merged contents a replay made, before the record naming them.
	if err := blobs.Commit(); err != nil {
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

// revertedSince says why undoing the outstanding edit earliest is
// refused if the worktree was reverted since (docs/DESIGN.md, "Undoing
// guest edits"), by log position: one of Worktree.Reverts at or after
// it, a revert edit (not an undo edit) at any path after it, or a
// revert event of any thread whose heads put the worktree at or after
// it (for reverts recorded before Worktree.Reverts). revertHead is the
// highest such event head, -1 for none.
func revertedSince(lg *worktreeLog, revertHead int64, thread string, earliest int64) *UndoRefusal {
	if n := len(lg.w.Reverts); n > 0 && lg.w.Reverts[n-1] >= earliest {
		return &UndoRefusal{Reason: fmt.Sprintf("the worktree was reverted (at record %d) after thread %s's edit (record %d): an undo can't tell what the revert would have restored without it",
			lg.w.Reverts[n-1], thread, earliest)}
	}
	for seq := earliest + 1; seq <= int64(len(lg.recs)); seq++ {
		ed := lg.recs[seq-1].edit
		if ed != nil && ed.Origin == OriginRevert && len(ed.Undo) == 0 {
			return &UndoRefusal{Edit: seq, Reason: fmt.Sprintf("the worktree was reverted (record %d, %s) after thread %s's edit (record %d): an undo can't tell what the revert would have restored without it",
				seq, ed.Path, thread, earliest)}
		}
	}
	if revertHead >= earliest {
		return &UndoRefusal{Reason: fmt.Sprintf("the worktree was reverted (at record %d) after thread %s's edit (record %d): an undo can't tell what the revert would have restored without it",
			revertHead, thread, earliest)}
	}
	return nil
}

// revertHead returns the highest head a revert event of any thread gives
// the worktree wt it restored (not one it left alone), or -1.
func (e *Engine) revertHead(wt string) (int64, error) {
	head := int64(-1)
	ents, err := os.ReadDir(filepath.Join(e.s.Root(), "threads"))
	if err != nil {
		return 0, err
	}
	for _, ent := range ents {
		if !ent.IsDir() || !store.HasPrefix(ent.Name(), store.PrefixThread) {
			continue
		}
		events, err := e.Events(ent.Name())
		if errors.Is(err, ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		for _, ev := range events {
			if h, ok := ev.Heads[wt]; ok && ev.Kind == EventRevert && !slices.Contains(ev.Left, wt) {
				head = max(head, h)
			}
		}
	}
	return head, nil
}

// undoReplay returns the records of path p after record earliest and
// before record end, oldest first, that an undo of the thread whose
// outstanding edits those are replays (docs/DESIGN.md, "Undoing guest
// edits"), and the ones it skips besides them: undo pairs wholly inside
// the range, an undo edit (of any thread) and the edits it lists, which
// cancel out. It refuses an undo edit listing edits both before and
// inside the range, and a rename it would replay (it may carry the
// thread's content to a path the undo doesn't look at). Blame reads a
// replayed undo edit with it (earliest = its src's record + 1, end = the
// undo edit).
func undoReplay(lg *worktreeLog, thread, p string, earliest, end int64, outstanding func(int64) bool, touches func(*Edit, string) bool) ([]int64, map[int64]bool, *UndoRefusal) {
	var mine []int64
	for seq := earliest + 1; seq < end && seq <= int64(len(lg.recs)); seq++ {
		if ed := lg.recs[seq-1].edit; ed != nil && touches(ed, p) {
			mine = append(mine, seq)
		}
	}
	skip := map[int64]bool{}
	for _, seq := range mine {
		ed := lg.recs[seq-1].edit
		if len(ed.Undo) == 0 || outstanding(seq) {
			continue
		}
		inside, outside := 0, 0
		for _, s := range ed.Undo {
			if s > earliest {
				inside++
			} else {
				outside++
			}
		}
		switch {
		case inside > 0 && outside > 0:
			return nil, nil, &UndoRefusal{Path: p, Edit: seq, Reason: fmt.Sprintf("an earlier undo (record %d) undid edits both before and after thread %s's edit (record %d), so it can't be kept or dropped whole",
				seq, thread, earliest)}
		case inside > 0:
			skip[seq] = true
			for _, s := range ed.Undo {
				skip[s] = true
			}
		}
	}
	var replay []int64
	for _, seq := range mine {
		if outstanding(seq) || skip[seq] {
			continue
		}
		if ed := lg.recs[seq-1].edit; ed.Op == OpRename {
			return nil, nil, &UndoRefusal{Path: p, Edit: seq, Reason: fmt.Sprintf("%s renamed %s to %s (record %d) after thread %s's edit (record %d): an undo doesn't follow a rename",
				describeAuthor(ed), ed.From, ed.Path, seq, thread, earliest)}
		}
		replay = append(replay, seq)
	}
	return replay, skip, nil
}

// rewoundUndo says why the selected edit seq of path p, done by the
// undo edit by, can't be taken as done, or nil if it can: a revert edit
// of p after that undo (one that isn't an undo edit) may have brought it
// back.
func rewoundUndo(lg *worktreeLog, thread, p string, seq, by int64, touches func(*Edit, string) bool) *UndoRefusal {
	for j := by; j < int64(len(lg.recs)); j++ {
		later := lg.recs[j].edit
		if later != nil && touches(later, p) && later.Origin == OriginRevert && len(later.Undo) == 0 {
			return &UndoRefusal{Path: p, Edit: j + 1, Reason: fmt.Sprintf("a revert (record %d) may have brought back thread %s's edit (record %d), undone by record %d",
				j+1, thread, seq, by)}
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
	spellingsOf := func(m Manifest) map[string]map[string]bool {
		out := map[string]map[string]bool{}
		for p := range m {
			for _, a := range append(ancestors(p), p) {
				k := foldName(a)
				if out[k] == nil {
					out[k] = map[string]bool{}
				}
				out[k][a] = true
			}
		}
		return out
	}
	spellings, before := spellingsOf(next), spellingsOf(m)
	// A collision is refused only if the head didn't already have it:
	// the result spells a name in a way the head didn't.
	added := func(k string) bool {
		if len(spellings[k]) < 2 {
			return false
		}
		for a := range spellings[k] {
			if !before[k][a] {
				return true
			}
		}
		return false
	}
	for _, p := range restored {
		for _, a := range append(ancestors(p), p) {
			if added(foldName(a)) {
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
