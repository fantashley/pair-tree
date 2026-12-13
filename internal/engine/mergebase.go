package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// MergeRecord is a merge record in edits.jsonl: the source state a merge
// integrated. It is the last record of the merge's batch, after the
// merge and conflict edits, and is written even when the merge made
// conflicts. See docs/DESIGN.md, "Recording a merge".
type MergeRecord struct {
	Seq   int64     `json:"seq"`
	Batch string    `json:"batch,omitempty"`
	Kind  string    `json:"kind"`
	Time  time.Time `json:"time"`
	// Src is the source worktree's head that was merged.
	Src StateRef `json:"src"`
	// Base is the merge base used.
	Base   *MergeBase `json:"base,omitempty"`
	Thread string     `json:"thread,omitempty"`
	Author Author     `json:"author"`
}

// Merge base kinds.
const (
	// MergeBaseState is a recorded state: the most recent common
	// ancestor of the two heads in the state DAG.
	MergeBaseState = "state"
	// MergeBaseCommit is the tree of `git merge-base` of the two
	// worktrees' base commits.
	MergeBaseCommit = "commit"
	// MergeBaseEmpty is the empty manifest.
	MergeBaseEmpty = "empty"
)

// MergeBase says what a merge used as its base.
type MergeBase struct {
	Kind   string    `json:"kind"`
	State  *StateRef `json:"state,omitempty"`
	Commit string    `json:"commit,omitempty"`
}

// String describes the base for people.
func (b *MergeBase) String() string {
	switch b.Kind {
	case MergeBaseState:
		return fmt.Sprintf("%s (seq %d)", b.State.Worktree, b.State.Seq)
	case MergeBaseCommit:
		return "commit " + shortCommit(b.Commit)
	}
	return "empty"
}

func shortCommit(c string) string {
	if len(c) > 12 {
		return c[:12]
	}
	return c
}

// dagNode is what merge-base selection reads from a worktree: its parent
// edges and the times of its states.
type dagNode struct {
	missing bool
	created time.Time
	fork    *StateRef
	// times[i] is the time of record i+1.
	times []time.Time
	// merges are the merge records, in order.
	merges []MergeRecord
}

// dag reads worktrees' states as a DAG: state n of a worktree has state
// n-1 as a parent; its state 0 has its fork origin; a merge record also
// has the source state it integrated. Nodes are read once.
type dag struct {
	e     *Engine
	ctx   context.Context
	nodes map[string]*dagNode
}

func (e *Engine) newDAG() *dag { return e.newDAGContext(context.Background()) }

// newDAGContext is newDAG for a caller with a deadline: reading a
// worktree's log stops with the context's error between its batches.
func (e *Engine) newDAGContext(ctx context.Context) *dag {
	return &dag{e: e, ctx: ctx, nodes: map[string]*dagNode{}}
}

func (d *dag) node(id string) (*dagNode, error) {
	// Checked for a node read already too: every step of a walk comes
	// through here, so a walk over cached nodes stops as well.
	if err := d.ctx.Err(); err != nil {
		return nil, err
	}
	if n, ok := d.nodes[id]; ok {
		return n, nil
	}
	n := &dagNode{}
	w, err := d.e.Worktree(id)
	if errors.Is(err, ErrNotFound) {
		// A source that is gone: no further ancestry.
		n.missing = true
		d.nodes[id] = n
		return n, nil
	}
	if err != nil {
		return nil, err
	}
	n.created, n.fork = w.Created, w.ForkOrigin
	log, err := d.e.s.WorktreeLog(id, EditsLog)
	if err != nil {
		return nil, err
	}
	err = log.ReadBatches(func(b store.Batch) error {
		if err := d.ctx.Err(); err != nil {
			return err
		}
		for _, raw := range b.Records {
			var r struct {
				RecordHead
				Time time.Time `json:"time"`
			}
			if err := json.Unmarshal(raw, &r); err != nil {
				return fmt.Errorf("worktree %s: %w", id, err)
			}
			if r.Seq != int64(len(n.times))+1 {
				return fmt.Errorf("worktree %s: record %d follows record %d", id, r.Seq, len(n.times))
			}
			t := r.Time
			if t.IsZero() && len(n.times) > 0 {
				t = n.times[len(n.times)-1]
			}
			n.times = append(n.times, t)
			if r.Kind == KindMerge {
				var m MergeRecord
				if err := json.Unmarshal(raw, &m); err != nil {
					return fmt.Errorf("worktree %s, merge record %d: %w", id, r.Seq, err)
				}
				n.merges = append(n.merges, m)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	d.nodes[id] = n
	return n, nil
}

// time returns the time of a state: its record's, or for state 0 the
// worktree's creation.
func (d *dag) time(ref StateRef) (time.Time, error) {
	n, err := d.node(ref.Worktree)
	if err != nil {
		return time.Time{}, err
	}
	if ref.Seq <= 0 || len(n.times) == 0 {
		return n.created, nil
	}
	return n.times[min(ref.Seq, int64(len(n.times)))-1], nil
}

// ancestors returns the states ref descends from, itself included, as the
// highest sequence reached in each worktree: every state of a worktree
// up to that sequence is an ancestor.
func (d *dag) ancestors(ref StateRef) (map[string]int64, error) {
	out := map[string]int64{}
	stack := []StateRef{ref}
	for len(stack) > 0 {
		s := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		n, err := d.node(s.Worktree)
		if err != nil {
			return nil, err
		}
		if n.missing {
			continue
		}
		seq := min(max(s.Seq, 0), int64(len(n.times)))
		prev, seen := out[s.Worktree]
		if seen && prev >= seq {
			continue
		}
		out[s.Worktree] = seq
		if !seen && n.fork != nil && n.fork.Worktree != "" {
			stack = append(stack, *n.fork)
		}
		for _, m := range n.merges {
			if m.Seq <= seq && (!seen || m.Seq > prev) {
				stack = append(stack, m.Src)
			}
		}
	}
	return out, nil
}

// commonAncestor returns the most recent common ancestor of a and b in
// the state DAG: of the common ancestors that aren't ancestors of another
// one, the newest by time (then the highest sequence, then the worktree
// ID, so the choice is stable). ok is false if there is none.
func (d *dag) commonAncestor(a, b StateRef) (StateRef, bool, error) {
	ancA, err := d.ancestors(a)
	if err != nil {
		return StateRef{}, false, err
	}
	ancB, err := d.ancestors(b)
	if err != nil {
		return StateRef{}, false, err
	}
	var cands []StateRef
	for w, sa := range ancA {
		if sb, ok := ancB[w]; ok {
			cands = append(cands, StateRef{Worktree: w, Seq: min(sa, sb)})
		}
	}
	if len(cands) == 0 {
		return StateRef{}, false, nil
	}
	// Drop the candidates another one descends from.
	ancs := make([]map[string]int64, len(cands))
	for i, c := range cands {
		if ancs[i], err = d.ancestors(c); err != nil {
			return StateRef{}, false, err
		}
	}
	var best []StateRef
	for i, c := range cands {
		if err := d.ctx.Err(); err != nil {
			return StateRef{}, false, err
		}
		dominated := false
		for j := range cands {
			if i != j {
				if s, ok := ancs[j][c.Worktree]; ok && s >= c.Seq {
					dominated = true
					break
				}
			}
		}
		if !dominated {
			best = append(best, c)
		}
	}
	times := map[StateRef]time.Time{}
	for _, c := range best {
		if times[c], err = d.time(c); err != nil {
			return StateRef{}, false, err
		}
	}
	slices.SortFunc(best, func(x, y StateRef) int {
		return cmp.Or(times[y].Compare(times[x]), cmp.Compare(y.Seq, x.Seq), cmp.Compare(x.Worktree, y.Worktree))
	})
	return best[0], true, nil
}

// isAncestor reports whether state a is an ancestor of state b (or b
// itself).
func (d *dag) isAncestor(a, b StateRef) (bool, error) {
	anc, err := d.ancestors(b)
	if err != nil {
		return false, err
	}
	s, ok := anc[a.Worktree]
	return ok && s >= a.Seq, nil
}

// FindMergeBase works out the base of a merge of the state src into the
// state dest (docs/DESIGN.md, "Merge base"):
//
//  1. the most recent common ancestor of the two in the state DAG;
//     otherwise
//  2. for worktrees of the same project, the tree of `git merge-base`
//     of their base commits, looked up in the repositories Pairtree knows
//     for them (their checkouts, the folders they were recorded from,
//     the project's folder); otherwise
//  3. empty.
//
// It returns the base and its manifest, whose blobs (for a commit) it
// stores through blobs. A state's conflicts are taken in their disk form,
// the files both sides went on from.
func (e *Engine) FindMergeBase(ctx context.Context, dest, src StateRef, blobs *store.BlobBatch) (*MergeBase, Manifest, []string, error) {
	return e.findMergeBase(ctx, e.newDAGContext(ctx), dest, src, blobs)
}

// findMergeBase is FindMergeBase over a DAG the caller has read from
// already (its ancestry check), so no log is read twice.
func (e *Engine) findMergeBase(ctx context.Context, d *dag, dest, src StateRef, blobs *store.BlobBatch) (*MergeBase, Manifest, []string, error) {
	ca, ok, err := d.commonAncestor(dest, src)
	if err != nil {
		return nil, nil, nil, err
	}
	if ok {
		st, err := e.StateAtContext(ctx, ca.Worktree, ca.Seq)
		if err != nil {
			return nil, nil, nil, err
		}
		m, _ := diskFiles(st.Manifest)
		return &MergeBase{Kind: MergeBaseState, State: &ca}, m, nil, nil
	}
	dw, err := e.Worktree(dest.Worktree)
	if err != nil {
		return nil, nil, nil, err
	}
	sw, err := e.Worktree(src.Worktree)
	if err != nil {
		return nil, nil, nil, err
	}
	empty := &MergeBase{Kind: MergeBaseEmpty}
	if dw.Project != sw.Project || dw.BaseCommit == "" || sw.BaseCommit == "" {
		return empty, Manifest{}, nil, nil
	}
	repo, mb, warning, err := e.gitMergeBase(ctx, dw.BaseCommit, sw.BaseCommit, dw, sw)
	if err != nil {
		return nil, nil, nil, err
	}
	if mb == "" {
		var warnings []string
		if warning != "" {
			warnings = append(warnings, warning+": merging against an empty base")
		}
		return empty, Manifest{}, warnings, nil
	}
	m, err := recordCommit(ctx, repo, mb, dw.Gitlinks, blobs, &Created{})
	if err != nil {
		return nil, nil, nil, err
	}
	return &MergeBase{Kind: MergeBaseCommit, Commit: mb}, m, nil, nil
}

// gitMergeBase returns `git merge-base` of the commits a and b, and the
// repository that found it (see reposWith; those with full history
// first). It returns "" when they have no common ancestor, and, with a
// warning, when no repository holds both or only shallow ones do (their
// history may stop before the merge base).
func (e *Engine) gitMergeBase(ctx context.Context, a, b string, wts ...*Worktree) (*gitx.Repo, string, string, error) {
	full, shallow, err := e.reposWith(ctx, []string{a, b}, wts...)
	if err != nil {
		return nil, "", "", err
	}
	if len(full) > 0 {
		// Full history: no merge base means none exists.
		mb, err := full[0].MergeBase(ctx, a, b)
		return full[0], mb, "", err
	}
	for _, repo := range shallow {
		mb, err := repo.MergeBase(ctx, a, b)
		if err != nil || mb != "" {
			return repo, mb, "", err
		}
	}
	if len(shallow) > 0 {
		return nil, "", fmt.Sprintf("the repositories of project %s that hold both base commits (%s and %s) are shallow and show no common ancestor",
			wts[0].Project, shortCommit(a), shortCommit(b)), nil
	}
	return nil, "", fmt.Sprintf("no repository of project %s holds both base commits (%s and %s)",
		wts[0].Project, shortCommit(a), shortCommit(b)), nil
}

// repoWith returns a repository of the worktrees' project that holds
// the commits (see reposWith), or nil.
func (e *Engine) repoWith(ctx context.Context, commits []string, wts ...*Worktree) (*gitx.Repo, error) {
	full, shallow, err := e.reposWith(ctx, commits, wts...)
	if err != nil {
		return nil, err
	}
	if all := slices.Concat(full, shallow); len(all) > 0 {
		return all[0], nil
	}
	return nil, nil
}

// reposWith returns the repositories of the worktrees' project that hold
// all the commits, with full history and shallow: in order, their
// checkouts, the folders they were recorded from, then the project's
// folder.
func (e *Engine) reposWith(ctx context.Context, commits []string, wts ...*Worktree) (full, shallow []*gitx.Repo, err error) {
	var dirs []string
	for _, w := range wts {
		for _, ref := range w.Checkouts {
			dirs = append(dirs, ref.Path)
		}
	}
	for _, w := range wts {
		dirs = append(dirs, w.Repo)
	}
	if p, err := e.Project(wts[0].Project); err == nil {
		dirs = append(dirs, p.Root)
	}
	seen := map[string]bool{}
next:
	for _, dir := range dirs {
		if dir == "" || seen[dir] {
			continue
		}
		seen[dir] = true
		repo, err := gitx.Open(ctx, dir)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			continue
		}
		for _, c := range commits {
			has, err := repo.HasCommit(ctx, c)
			if err != nil {
				return nil, nil, err
			}
			if !has {
				continue next
			}
		}
		isShallow, err := repo.IsShallow(ctx)
		if err != nil {
			return nil, nil, err
		}
		if isShallow {
			shallow = append(shallow, repo)
		} else {
			full = append(full, repo)
		}
	}
	return full, shallow, nil
}
