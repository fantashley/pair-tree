package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fantashley/pair-tree/internal/store"
)

// opApplyDeletes is the pull journal's op for an apply of a remote's
// deletes (docs/DESIGN.md, "Applying a delete here").
const opApplyDeletes = "apply-deletes"

// ErrApplyNotWhole is returned for --apply-deletes on anything but a
// manual whole pull of a remote this machine doesn't restrict.
var ErrApplyNotWhole = errors.New("--apply-deletes needs a whole pull (no selection) of a remote this machine doesn't restrict, run by hand")

// DeleteUnit is a thread deleted on a remote with the worktrees it owns
// here, or a worktree alone: applied here, or kept with why.
type DeleteUnit struct {
	Thread    string   `json:"thread,omitempty"`
	Worktrees []string `json:"worktrees,omitempty"`
	Why       []string `json:"why,omitempty"`
	// Checkouts are the folders of its registered checkouts.
	Checkouts []string `json:"checkouts,omitempty"`
}

// keys returns the unit's object keys: its worktrees, then its thread.
func (u *DeleteUnit) keys() []string {
	var out []string
	for _, w := range u.Worktrees {
		out = append(out, worktreeKey(w))
	}
	if u.Thread != "" {
		out = append(out, threadKey(u.Thread))
	}
	return out
}

func (u *DeleteUnit) keep(format string, args ...any) {
	u.Why = append(u.Why, fmt.Sprintf(format, args...))
}

// checkApply refuses --apply-deletes where it doesn't apply.
func (e *Engine) checkApply(name string, opts PullOptions) error {
	if !opts.ApplyDeletes {
		return nil
	}
	if opts.Auto != nil || !opts.Select.everything() {
		return ErrApplyNotWhole
	}
	c, err := e.Remote(name)
	if err != nil {
		return err
	}
	if len(c.Projects) > 0 {
		return fmt.Errorf("%s: %w", name, ErrApplyNotWhole)
	}
	return nil
}

// applyDeletes removes this machine's copies of what the remote deleted
// that are exactly what was deleted, nobody works in, and nothing kept
// here needs; with dryRun it only says which. The caller holds the
// remote's lock, and no lock set.
func (e *Engine) applyDeletes(ctx context.Context, name string, res *PullResult, dryRun bool) error {
	view := res.view
	if view == nil {
		return errors.New("internal error: the pull read no remote state")
	}
	// Again under the remote's lock: `remote projects` may have
	// restricted it since the first check.
	if c, err := e.Remote(name); err != nil {
		return err
	} else if len(c.Projects) > 0 {
		return fmt.Errorf("%s: %w", name, ErrApplyNotWhole)
	}
	ex, err := e.s.LockExclusive(ctx, false)
	if err != nil {
		return err
	}
	defer ex.Release()
	var changing map[string]bool
	if dryRun {
		changing = pullChanges(res)
	}
	applied, kept, err := e.planApply(view, changing)
	if err != nil {
		return err
	}
	res.Applied, res.Kept = applied, kept
	if dryRun || len(applied) == 0 {
		return nil
	}
	j := &pullJournal{Remote: name, Gen: view.Gen, Digest: view.Digest, Op: opApplyDeletes, ID: store.NewID(store.PrefixOp)}
	for _, u := range applied {
		j.Remove = append(j.Remove, u.keys()...)
	}
	if err := e.atStep("remote-apply-plan"); err != nil {
		return err
	}
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	if err := e.s.WriteFile(e.s.PullPendingPath(), data, 0o600); err != nil {
		return err
	}
	if err := e.atStep("remote-apply-journal"); err != nil {
		return err
	}
	rec, err := e.readReceipt(name)
	if err != nil {
		return err
	}
	return e.finishApply(name, rec, j)
}

// pullChanges returns the objects here a dry-run pull would change
// first: an apply decides on them only after the pull.
func pullChanges(res *PullResult) map[string]bool {
	out := map[string]bool{}
	for lk := range res.Appended {
		out[objectOfLog(lk)] = true
	}
	for _, ks := range [][]string{res.Imported, res.Docs, res.Rewritten} {
		for _, k := range ks {
			out[k] = true
		}
	}
	for _, f := range res.Forked {
		out[f.Object] = true
	}
	return out
}

// finishApply removes the folders an apply's journal lists, records the
// apply done in name's receipt rec, then removes the journal. Run again,
// it finishes what an interrupted run left: the journal kept every other
// writer out since. A journal rec records done is only removed: a crash
// undid its removal, and later writes may have followed.
func (e *Engine) finishApply(name string, rec *receipt, j *pullJournal) error {
	if rec.Applied == j.ID {
		// The receipt's rename must be durable before the journal goes.
		dir, err := e.s.RemoteDir(name)
		if err != nil {
			return err
		}
		if err := store.SyncDir(dir); err != nil {
			return err
		}
		if err := e.atStep("remote-apply-clear"); err != nil {
			return err
		}
		return e.s.RemoveFile(e.s.PullPendingPath())
	}
	for _, k := range j.Remove {
		kind, id, err := parseObjectKey(k)
		if err != nil {
			return err
		}
		var dir string
		switch kind {
		case objWorktree:
			dir, err = e.s.WorktreeDir(id)
		case objThread:
			dir, err = e.s.ThreadDir(id)
		default:
			err = fmt.Errorf("an apply can't remove %s", k)
		}
		if err != nil {
			return err
		}
		if err := e.atStep("remote-apply-remove"); err != nil {
			return err
		}
		if err := e.s.RemoveTree(dir); err != nil {
			return err
		}
	}
	if err := e.atStep("remote-apply-done"); err != nil {
		return err
	}
	next := rec.clone()
	next.Applied = j.ID
	if err := e.saveReceipt(name, next); err != nil {
		return err
	}
	if err := e.atStep("remote-apply-clear"); err != nil {
		return err
	}
	return e.s.RemoveFile(e.s.PullPendingPath())
}

// planApply decides, from PairDB as it is (the caller holds the guard
// exclusive), which copies of the view's deleted objects go.
//
// changing are the objects a dry-run pull would change first: a unit
// with one of them is kept, as decided only after the pull.
func (e *Engine) planApply(view *remoteView, changing map[string]bool) (applied, kept []DeleteUnit, err error) {
	threads, err := e.readThreads()
	if err != nil {
		return nil, nil, err
	}
	wts, err := e.listWorktrees("", true)
	if err != nil {
		return nil, nil, err
	}
	thByID := map[string]*Thread{}
	for i := range threads {
		thByID[threads[i].ID] = &threads[i]
	}
	wtByID := map[string]*Worktree{}
	for i := range wts {
		wtByID[wts[i].ID] = &wts[i]
	}
	// The units: each deleted thread here with the worktrees it owns
	// here, and each deleted worktree no thread owns here.
	var units []*DeleteUnit
	unitOf := map[string]*DeleteUnit{}
	for _, k := range slices.Sorted(mapsKeys(view.Deleted)) {
		kind, id, _ := parseObjectKey(k)
		switch kind {
		case objThread:
			if thByID[id] == nil {
				continue
			}
			u := &DeleteUnit{Thread: id}
			for _, w := range wts {
				if w.Owner == id && !w.Tombstone {
					u.Worktrees = append(u.Worktrees, w.ID)
				}
			}
			units = append(units, u)
		case objWorktree:
			w := wtByID[id]
			if w == nil || w.Tombstone {
				continue
			}
			if w.Owner == "" {
				units = append(units, &DeleteUnit{Worktrees: []string{id}})
			} else if !view.isDeleted(threadKey(w.Owner)) || thByID[w.Owner] == nil {
				kept = append(kept, DeleteUnit{Worktrees: []string{id}, Why: []string{fmt.Sprintf("owned here by %s, which the remote keeps", threadKey(w.Owner))}})
			}
		}
	}
	for _, u := range units {
		for _, k := range u.keys() {
			unitOf[k] = u
		}
	}
	// Each member must be deleted on the remote and match what was.
	for _, u := range units {
		for _, k := range u.keys() {
			if changing[k] {
				u.keep("%s: the pull changes it first, so whether it goes is decided after the pull", k)
			}
			if err := e.checkMatch(view, k, thByID, wtByID, u); err != nil {
				return nil, nil, err
			}
		}
	}
	if err := e.checkApplyBusy(units, threads, wts); err != nil {
		return nil, nil, err
	}
	// Nothing kept may need a unit: every object here that isn't in a
	// unit still going is kept, and keeping a unit keeps its members, to
	// a fixed point.
	type edge struct{ from, to, why string }
	var edges []edge
	emit := func(from, to string, _ needKind, why string) {
		if unitOf[to] != nil && from != to {
			edges = append(edges, edge{from, to, why})
		}
	}
	for i := range threads {
		t := &threads[i]
		d, err := threadDoc(t)
		if err != nil {
			return nil, nil, err
		}
		docNeeds(threadKey(t.ID), d, emit)
		log, err := e.eventsLog(t.ID)
		if err != nil {
			return nil, nil, err
		}
		if err := logNeeds(threadKey(t.ID), eachLocal(log), emit); err != nil {
			return nil, nil, err
		}
	}
	for i := range wts {
		w := &wts[i]
		d, err := worktreeDoc(w)
		if err != nil {
			return nil, nil, err
		}
		docNeeds(worktreeKey(w.ID), d, emit)
		log, err := e.s.WorktreeLog(w.ID, EditsLog)
		if err != nil {
			return nil, nil, err
		}
		if err := logNeeds(worktreeKey(w.ID), eachLocal(log), emit); err != nil {
			return nil, nil, err
		}
	}
	going := func(k string) bool {
		u := unitOf[k]
		return u != nil && len(u.Why) == 0
	}
	// Only what is here (tombstones included) can need anything.
	exists := func(k string) bool {
		kind, id, _ := parseObjectKey(k)
		switch kind {
		case objThread:
			return thByID[id] != nil
		case objWorktree:
			return wtByID[id] != nil
		}
		return false
	}
	for changed := true; changed; {
		changed = false
		for _, ed := range edges {
			if exists(ed.from) && !going(ed.from) && going(ed.to) {
				unitOf[ed.to].keep("needed: %s", ed.why)
				changed = true
			}
		}
	}
	for _, u := range units {
		if len(u.Why) == 0 {
			applied = append(applied, *u)
		} else {
			slices.Sort(u.Why)
			u.Why = slices.Compact(u.Why)
			kept = append(kept, *u)
		}
	}
	return applied, kept, nil
}

// eachLocal reads a local log's records, as logNeeds wants them.
func eachLocal(log *store.Log) func(func(json.RawMessage) error) error {
	return func(fn func(json.RawMessage) error) error {
		err := log.ReadBatches(func(b store.Batch) error {
			for _, r := range b.Records {
				if err := fn(r); err != nil {
					return err
				}
			}
			return nil
		})
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
}

// checkMatch keeps u unless its member k is deleted on the remote and
// its copy here is exactly what was deleted (docs/DESIGN.md, "Applying a
// delete here", the proof).
func (e *Engine) checkMatch(view *remoteView, k string, th map[string]*Thread, wt map[string]*Worktree, u *DeleteUnit) error {
	why, err := e.mismatch(view, k, th, wt)
	if err != nil {
		return err
	}
	if why != "" {
		u.keep("%s %s", k, why)
	}
	return nil
}

// mismatch says how the copy here of k differs from what the remote
// deleted, or "" if it doesn't.
func (e *Engine) mismatch(view *remoteView, k string, th map[string]*Thread, wt map[string]*Worktree) (string, error) {
	d, ok := view.Deleted[k]
	if !ok {
		if view.isTombstoned(k) {
			return "is tombstoned on the remote, not deleted (thread delete its owner here)", nil
		}
		return "isn't deleted on the remote", nil
	}
	if d.Proof == nil || !d.Proof.OK {
		return "has no record of what the remote deleted", nil
	}
	kind, id, _ := parseObjectKey(k)
	var local doc
	var err error
	switch kind {
	case objThread:
		local, err = threadDoc(th[id])
	case objWorktree:
		local, err = worktreeDoc(wt[id])
	default:
		return "isn't a thread or a worktree", nil
	}
	if err != nil {
		return "", err
	}
	for _, lk := range logsOf(k) {
		log, err := e.logOf(lk)
		if err != nil {
			return "", err
		}
		bs, err := e.readLog(log)
		if err != nil {
			return "", err
		}
		want := d.Proof.Logs[lk]
		if len(bs) != len(want) {
			return "has history the remote didn't delete", nil
		}
		for i, b := range bs {
			if b.ID != want[i].ID || b.SHA != want[i].SHA {
				return "has history the remote didn't delete", nil
			}
		}
	}
	if kind == objWorktree {
		p, err := e.worktreePath(id, StartFile)
		if err != nil {
			return "", err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return "", err
		}
		if sha(data) != d.Proof.Start {
			return "starts from another state than the remote's", nil
		}
	}
	proof := d.Proof.Doc
	if kind == objWorktree {
		// A project a join moved since is the same project: both sides
		// are read through this machine's redirects (the proof stays as
		// recorded).
		rs, err := e.redirects()
		if err != nil {
			return "", err
		}
		if lp, pp := docString(local, "project"), docString(proof, "project"); lp != pp && lp != "" && pp != "" && rs.resolve(lp) == rs.resolve(pp) {
			local = maps.Clone(local)
			local["project"] = proof["project"]
		}
	}
	if !docEqual(local, proof) {
		return "has fields changed since the delete", nil
	}
	return "", nil
}

// checkApplyBusy keeps the units someone works in, or that an
// unfinished operation names.
func (e *Engine) checkApplyBusy(units []*DeleteUnit, threads []Thread, wts []Worktree) error {
	member := map[string]*DeleteUnit{}
	for _, u := range units {
		for _, k := range u.keys() {
			member[k] = u
		}
	}
	thByID := map[string]*Thread{}
	for i := range threads {
		thByID[threads[i].ID] = &threads[i]
	}
	for _, u := range units {
		for _, id := range u.Worktrees {
			var w *Worktree
			for i := range wts {
				if wts[i].ID == id {
					w = &wts[i]
				}
			}
			for _, c := range w.Checkouts {
				u.Checkouts = append(u.Checkouts, c.Path)
				u.keep("%s has a checkout at %s: `pair-tree thread delete` it by hand, which leaves the folder", worktreeKey(id), c.Path)
			}
			if w.ReservedBy != "" {
				u.keep("%s is reserved by a revert", worktreeKey(id))
			}
			g, err := e.Guests(id)
			if err != nil {
				return err
			}
			if len(g.Windows) > 0 {
				u.keep("a guest tool works in %s", worktreeKey(id))
			}
		}
		if t := u.Thread; t != "" {
			for _, f := range []string{TurnFile, RevertFile, DeleteFile, RenameFile} {
				p, err := e.threadPath(t, f)
				if err != nil {
					return err
				}
				if _, err := os.Lstat(p); err == nil {
					what := "an open turn or tool"
					if f != TurnFile {
						what = "an unfinished " + strings.TrimSuffix(f, ".json")
					}
					u.keep("%s has %s", threadKey(t), what)
				} else if !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			}
			sessions, err := e.ThreadSessions(t)
			if err != nil {
				return err
			}
			for i := range sessions {
				st, err := e.LeaseState(&sessions[i], thByID[t])
				if err != nil {
					return err
				}
				if st == LeaseLive {
					u.keep("%s has a live session, %s", threadKey(t), sessions[i].ID)
				}
			}
			rec, err := e.findForkAdd(func(r *workspaceRecord) bool { return r.Fork.Thread == t || r.Fork.From == t })
			if err != nil {
				return err
			}
			if rec != nil {
				u.keep("%s is named by an unfinished `workspace add --fork` of %s", threadKey(t), rec.Path)
			}
		}
	}
	// Unfinished adopts and workspace forks naming a member worktree.
	for _, u := range units {
		for _, id := range u.Worktrees {
			rec, err := e.findForkAdd(func(r *workspaceRecord) bool { return r.Fork.Worktree == id || r.Fork.FromWorktree == id })
			if err != nil {
				return err
			}
			if rec != nil {
				u.keep("%s is named by an unfinished `workspace add --fork` of %s", worktreeKey(id), rec.Path)
			}
		}
	}
	adopts, err := e.adoptIntents()
	if err != nil {
		return err
	}
	for _, in := range adopts {
		if u := member[worktreeKey(in.Worktree)]; u != nil {
			u.keep("%s is named by an unfinished adopt of %s", worktreeKey(in.Worktree), in.Path)
		}
	}
	// Unfinished operations elsewhere naming a member.
	for i := range wts {
		w := &wts[i]
		var named []string
		if w.PendingEvent != nil {
			named = append(named, threadKey(w.PendingEvent.Thread))
		}
		if h := w.Handover; h != nil {
			named = append(named, threadKey(h.From), threadKey(h.To))
		}
		if w.PendingEvent != nil || w.Handover != nil {
			named = append(named, worktreeKey(w.ID))
		}
		for _, k := range named {
			if u := member[k]; u != nil {
				u.keep("%s has an unfinished change of owner naming %s", worktreeKey(w.ID), k)
			}
		}
	}
	for i := range threads {
		t := &threads[i]
		plan, err := e.RevertPlanOf(t.ID)
		if err != nil {
			return err
		}
		if plan != nil {
			named := slices.Concat(slices.Collect(mapsKeys(plan.Heads)), plan.Detach, plan.Left)
			for _, w := range named {
				if u := member[worktreeKey(w)]; u != nil {
					u.keep("an unfinished revert of %s names %s", threadKey(t.ID), worktreeKey(w))
				}
			}
		}
		turn, err := e.Turn(t.ID)
		if err != nil {
			return err
		}
		for _, win := range turn.Windows {
			for _, g := range win.Guests {
				if u := member[worktreeKey(g.Worktree)]; u != nil {
					u.keep("a tool of %s works in %s", threadKey(t.ID), worktreeKey(g.Worktree))
				}
			}
		}
	}
	return nil
}

// adoptIntents returns the records of unfinished adopts.
func (e *Engine) adoptIntents() ([]adoptIntent, error) {
	dir := filepath.Join(e.s.Root(), "adopt")
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []adoptIntent
	for _, ent := range ents {
		if !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		var in adoptIntent
		if err := store.ReadJSON(filepath.Join(dir, ent.Name()), &in); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		out = append(out, in)
	}
	return out, nil
}
