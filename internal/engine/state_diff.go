package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/fantashley/pair-tree/internal/store"
)

// StateDiffOptions say how much of a comparison DiffStates and
// DiffMergeStates make, for a reader that must bound its work (the web
// UI; docs/DESIGN.md, "Comparing states").
type StateDiffOptions struct {
	// Path asks for one path's change with its line diff (a type change
	// as its deletion and its addition). Without it the result lists
	// every changed path with its entries and no line diff, which reads
	// no file's contents.
	Path string
	// MaxBytes, if not 0, is the largest blob read: a diff of a larger
	// version, or a merge that would read one, is ErrTooLarge. Git then
	// reads within the budget of stateContext.
	MaxBytes int
	// MaxMerges, if not 0, is how many paths a merge preview may merge
	// by their contents (both sides changed them) before it is
	// ErrTooLarge.
	MaxMerges int
}

// mergeLimits bound a Merger's reading: see StateDiffOptions.
type mergeLimits struct {
	maxBytes, maxMerges int
}

// DiffStates compares two recorded states, of one worktree or of two:
// what a checkout of from would have to change to show to, conflicts in
// their disk form. It writes nothing, and holds the blob guard until its
// last read. See StateDiffOptions for what it reads.
func (e *Engine) DiffStates(ctx context.Context, from, to StateRef, opts StateDiffOptions) (*WorktreeDiff, error) {
	guard, err := e.s.Lock(ctx)
	if err != nil {
		return nil, err
	}
	defer guard.Release()
	a, err := e.StateAtContext(ctx, from.Worktree, from.Seq)
	if err != nil {
		return nil, err
	}
	b, err := e.StateAtContext(ctx, to.Worktree, to.Seq)
	if err != nil {
		return nil, err
	}
	d := &WorktreeDiff{Worktree: to.Worktree, Files: []FileDiff{},
		From: DiffSide{Kind: DiffState, State: &from}, To: DiffSide{Kind: DiffState, State: &to}}
	d.Conflicts = conflictStatuses(b.Manifest)
	if err := e.fillDiff(ctx, d, a.Manifest, b.Manifest, e.s.NewMemoryBlobs(), opts); err != nil {
		return nil, err
	}
	return d, nil
}

// DiffMergeStates previews merging the state src into the state dest,
// as DiffWorktree does for two worktrees' heads: dest against the
// merged result, with the base and the conflicts the merge would make.
// It refuses as the merge does (ErrMergeConflicted, ErrGitlinkPolicy, a
// tombstoned worktree), unless dest already holds src (UpToDate). It
// stores nothing: what it makes stays in memory.
func (e *Engine) DiffMergeStates(ctx context.Context, dest, src StateRef, opts StateDiffOptions) (*WorktreeDiff, error) {
	dw, err := e.ownableWorktree(dest.Worktree)
	if err != nil {
		return nil, err
	}
	sw, err := e.ownableWorktree(src.Worktree)
	if err != nil {
		return nil, err
	}
	if sw.ID == dw.ID {
		return nil, fmt.Errorf("can't merge worktree %s into itself", dw.ID)
	}
	if err := checkSamePolicy(sw, dw); err != nil {
		return nil, err
	}
	guard, err := e.s.Lock(ctx)
	if err != nil {
		return nil, err
	}
	defer guard.Release()
	if opts.MaxBytes > 0 {
		ctx = stateContext(ctx, opts.MaxBytes)
	}
	ds, err := e.StateAtContext(ctx, dest.Worktree, dest.Seq)
	if err != nil {
		return nil, err
	}
	ss, err := e.StateAtContext(ctx, src.Worktree, src.Seq)
	if err != nil {
		return nil, err
	}
	d := &WorktreeDiff{Worktree: dest.Worktree, Files: []FileDiff{}}
	blobs := e.s.NewMemoryBlobs()
	to, err := e.mergeDiff(ctx, d, blobs, dest, ds.Manifest, src, ss.Manifest, mergeLimits{opts.MaxBytes, opts.MaxMerges})
	if err != nil {
		return nil, tooLarge(err)
	}
	d.Conflicts = conflictStatuses(to)
	if err := e.fillDiff(ctx, d, ds.Manifest, to, blobs, opts); err != nil {
		return nil, err
	}
	return d, nil
}

// mergeDiff sets d up as the preview of merging the state src (srcM)
// into dest (destM), and returns the merged manifest, whose new blobs
// are in blobs. As in the merge, a source dest already holds is nothing
// to merge, conflicts or not; else a conflict on either side refuses.
func (e *Engine) mergeDiff(ctx context.Context, d *WorktreeDiff, blobs *store.BlobBatch, dest StateRef, destM Manifest, src StateRef, srcM Manifest, lim mergeLimits) (Manifest, error) {
	dg := e.newDAGContext(ctx)
	up, err := dg.isAncestor(src, dest)
	if err != nil {
		return nil, err
	}
	if !up {
		for _, x := range []struct {
			w string
			m Manifest
		}{{src.Worktree, srcM}, {dest.Worktree, destM}} {
			if c := conflictPaths(x.m); len(c) > 0 {
				return nil, fmt.Errorf("worktree %s %w (%s): a merge would refuse; resolve them first", x.w, ErrMergeConflicted, joinPaths(c))
			}
		}
	}
	d.Merge = &WorktreeMerge{Src: src, Dest: dest.Worktree, Edits: []Edit{}}
	d.From, d.To = DiffSide{Kind: DiffState, State: &dest}, DiffSide{Kind: DiffMerge}
	if up {
		d.Merge.UpToDate = true
		return destM, nil
	}
	merged, err := e.previewMerge(ctx, dg, blobs, dest, destM, src, srcM, d.Merge, lim)
	if err != nil {
		return nil, err
	}
	return merged.Manifest, nil
}

// fillDiff gives d the changes from the manifest from to to: all of
// them without line diffs, or opts.Path's with its line diff.
func (e *Engine) fillDiff(ctx context.Context, d *WorktreeDiff, from, to Manifest, blobs *store.BlobBatch, opts StateDiffOptions) error {
	files, err := changedFiles(ctx, from, to)
	if err != nil {
		return err
	}
	if opts.Path == "" {
		d.Files = files
		return nil
	}
	var picked []FileDiff
	for _, fd := range files {
		if fd.Path == opts.Path {
			picked = append(picked, fd)
		}
	}
	if len(picked) == 0 {
		return fmt.Errorf("%s doesn't differ between the two: %w", opts.Path, ErrNotFound)
	}
	if opts.MaxBytes > 0 {
		hashes := map[string]bool{}
		for _, fd := range picked {
			entryHashes(fd.Old, hashes)
			entryHashes(fd.New, hashes)
		}
		for h := range hashes {
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, err := e.blobWithin(blobs, h, opts.MaxBytes); errors.Is(err, ErrTooLarge) {
				return fmt.Errorf("%w: %s has a version over %d bytes", ErrTooLarge, opts.Path, opts.MaxBytes)
			} else if err != nil {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := diffHunks(picked, blobs); err != nil {
		return err
	}
	d.Files = splitTypeChanges(picked)
	return nil
}

// blobWithin reads a blob of at most max bytes (0: any size) through
// blobs: a larger one is ErrTooLarge, and no more of one in the store
// is read than shows it.
func (e *Engine) blobWithin(blobs *store.BlobBatch, hash string, max int) ([]byte, error) {
	if max <= 0 {
		return blobs.Get(hash)
	}
	data, err := e.s.GetBlobMax(hash, max)
	switch {
	case errors.Is(err, store.ErrBlobTooLarge):
		return nil, fmt.Errorf("%w: a blob over %d bytes", ErrTooLarge, max)
	case errors.Is(err, store.ErrBlobNotFound):
		// One the batch holds in memory (a base commit's file, a merged
		// result).
		if data, err = blobs.Get(hash); err != nil {
			return nil, err
		}
		if len(data) > max {
			return nil, fmt.Errorf("%w: a blob over %d bytes", ErrTooLarge, max)
		}
		return data, nil
	}
	return data, err
}
