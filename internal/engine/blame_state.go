package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/fantashley/pair-tree/internal/difftext"
	"github.com/fantashley/pair-tree/internal/gitx"
)

// StateFiles returns the files a checkout would show for the worktree's
// state after record ref.Seq: each conflict in its disk form, and for
// the paths a conflict's disk form wrote, the conflict they belong to.
// It takes no lock and writes nothing.
func (e *Engine) StateFiles(ref StateRef) (Manifest, map[string]DiskEntry, error) {
	return e.StateFilesContext(context.Background(), ref)
}

// StateFilesContext is StateFiles for a caller with a deadline: the
// replay stops with the context's error between the log's batches.
func (e *Engine) StateFilesContext(ctx context.Context, ref StateRef) (Manifest, map[string]DiskEntry, error) {
	st, err := e.StateAtContext(ctx, ref.Worktree, ref.Seq)
	if err != nil {
		return nil, nil, err
	}
	files, owned := diskFiles(st.Manifest)
	return files, owned, nil
}

// StateShows says, for each of seqs (record numbers of the worktree, in
// ascending order), whether the state after that record shows a file
// at path, as StateFiles would list it (a conflict's disk form
// included), from one replay of the log up to the last of them. It
// fails if the log has fewer records.
func (e *Engine) StateShows(ctx context.Context, wt, path string, seqs []int64) ([]bool, error) {
	out := make([]bool, len(seqs))
	if len(seqs) == 0 {
		return out, nil
	}
	if !slices.IsSorted(seqs) || seqs[0] < 0 {
		return nil, fmt.Errorf("worktree %s: records %v aren't in ascending order", wt, seqs)
	}
	next := 0
	last := seqs[len(seqs)-1]
	st, err := e.replayVisit(ctx, wt, last, func(st *State) {
		for ; next < len(seqs) && seqs[next] == st.Seq; next++ {
			if next > 0 && seqs[next-1] == st.Seq {
				out[next] = out[next-1]
				continue
			}
			out[next] = shows(st.Manifest, path)
		}
	})
	if err != nil {
		return nil, err
	}
	if st.Seq != last {
		return nil, fmt.Errorf("worktree %s has no record %d: its head is %d", wt, last, st.Seq)
	}
	return out, nil
}

// shows reports whether diskFiles(m) has path, without making it: an
// entry there that isn't a conflict, or the disk form of the conflict
// at or above it (a conflict's disk form is at its path or below).
func shows(m Manifest, path string) bool {
	for a := path; a != ""; a = parentPath(a) {
		ent, ok := m[a]
		if !ok {
			continue
		}
		if ent.Type != TypeConflict {
			if a == path {
				return true
			}
			continue
		}
		if _, ok := DiskForm(a, ent).Files[path]; ok {
			return true
		}
	}
	return false
}

// BlameState attributes each line of the file at path in the worktree's
// state after record ref.Seq, as Blame does for a file on disk, but
// from the record alone: it needs no checkout. A conflict is blamed in
// its disk form. It fails with ErrNotFound when the state has no file
// there, ErrSubmodule for a gitlink and ErrBinary for a binary file.
//
// It writes nothing: a checked-out commit is followed through a commit
// index made in memory from the project's worktree logs, never the one
// CommitIndex keeps, and Git runs only in a repository on this machine,
// under gitx.ReadOnly and within a budget (stateContext: no object over
// maxBytes or 1 MiB read whole, git's own allocations bounded), whatever
// the repository's history holds. The base commit's blame that can't be
// made within it leaves the lines Git wrote without their commits (a
// warning says so); a checked-out commit's that can't makes the whole
// blame ErrTooLarge. It holds the blob guard while it runs. See
// docs/DESIGN.md, "Browsing the history".
func (e *Engine) BlameState(ctx context.Context, ref StateRef, path string, maxBytes int) (*BlameResult, error) {
	guard, err := e.s.Lock(ctx)
	if err != nil {
		return nil, err
	}
	defer guard.Release()
	ctx = stateContext(ctx, maxBytes)
	b := e.newBlamer(ctx)
	b.memIndex = true
	b.maxBlob = maxBytes
	lg, err := b.log(ref.Worktree)
	if err != nil {
		return nil, err
	}
	if lg == nil {
		return nil, fmt.Errorf("worktree %s: %w", ref.Worktree, ErrNotFound)
	}
	st, err := e.StateAtContext(ctx, ref.Worktree, ref.Seq)
	if err != nil {
		return nil, err
	}
	files, owned := diskFiles(st.Manifest)
	ent, ok := files[path]
	if !ok {
		return nil, fmt.Errorf("%s in worktree %s at %d: %w", path, ref.Worktree, ref.Seq, ErrNotFound)
	}
	switch ent.Type {
	case TypeGitlink:
		return nil, fmt.Errorf("%s %w", path, ErrSubmodule)
	case TypeFile, TypeSymlink:
	default:
		return nil, fmt.Errorf("%s is a %s, which has no lines to blame", path, ent.Type)
	}
	data, err := b.blob(ent.Hash)
	if err != nil {
		return nil, err
	}
	if ent.Type == TypeFile && difftext.IsBinary(data) {
		return nil, fmt.Errorf("%s %w", path, ErrBinary)
	}
	// A repository for git-only lines' commits and checked-out commits:
	// a checkout of the worktree, else the project's folder.
	repo, err := e.repoWith(ctx, nil, lg.w)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		b.warn("%v", err)
		repo = nil
	}
	b.repo, b.project = repo, lg.w.Project
	var fb *fileBlame
	if d, ok := owned[path]; ok && d.Conflict != path {
		c := st.Manifest[d.Conflict]
		fb, err = b.conflictFile(ref.Worktree, ref.Seq, d.Conflict, &c, path, &ent)
	} else {
		fb, err = b.at(ref.Worktree, ref.Seq, path)
	}
	if err != nil {
		return nil, tooLarge(err)
	}
	lines := difftext.Lines(data)
	if fb == nil || len(fb.lines) != len(lines) {
		// Nothing recorded explains the file as the state has it (a
		// conflict side with no creator found): its lines are shown
		// without attribution rather than guessed.
		fb = carry(ent.Hash, lines, &lineOrigin{status: BlameUnrecorded}, fb)
	}
	res := &BlameResult{Path: path, Worktree: ref.Worktree, Seq: ref.Seq, Lines: make([]BlameLine, len(lines))}
	for i, l := range lines {
		res.Lines[i] = BlameLine{Line: i + 1, Text: strings.TrimSuffix(l, "\n")}
	}
	if err := b.finish(res, fb.attrs, repo); err != nil {
		return nil, tooLarge(err)
	}
	res.Warnings = append(res.Warnings, b.warnings...)
	res.Read = make(map[string]int64, len(b.logs))
	for id, lg := range b.logs {
		res.Read[id] = int64(len(lg.recs))
	}
	return res, nil
}

// stateContext is the context a recorded state's blame reads Git
// under: gitx.ReadOnly and a new gitx.Budget with a commit page's
// limits (commitContext), so a repository whose history holds a very
// large version of a file can't make the blame hold it. Replacement
// refs stay as the repository has them, as a command's blame of the
// same file reads them.
func stateContext(ctx context.Context, maxObject int) context.Context {
	b := &gitx.Budget{Object: max(int64(maxObject), maxCommitBytes), Output: maxCommitOutput, Total: maxCommitRead, Alloc: maxCommitAlloc}
	return gitx.WithBudget(gitx.ReadOnly(ctx), b)
}

// memoryCommitIndex returns the project's commit index as its
// worktrees' logs give it, read through the blamer and kept nowhere.
func (b *blamer) memoryCommitIndex(project string) (*CommitIndex, error) {
	wts, err := b.e.listWorktrees("", true)
	if err != nil {
		return nil, err
	}
	idx := &CommitIndex{Project: project, Commits: map[string][]CommitEntry{}}
	for _, w := range wts {
		if w.Project != project {
			continue
		}
		lg, err := b.log(w.ID)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			idx.Warnings = append(idx.Warnings, fmt.Sprintf("indexing the commits of worktree %s: %v", w.ID, err))
			continue
		}
		if lg == nil {
			continue
		}
		for i, r := range lg.recs {
			if c := r.commit; c != nil && c.Commit != "" {
				idx.add(CommitEntry{Commit: c.Commit, Worktree: w.ID, Seq: int64(i) + 1, Paths: c.Paths, Brought: c.Brought})
			}
		}
	}
	return idx, nil
}

// blameFromBase gives the base commit's blame to the lines of data that
// the commit's version of path has, as `git blame --contents` would,
// without it: that reads the contents as a working file, through the
// path's clean filter, a command the repository configures. The commit's
// own blame and its blob run none; the lines are matched here.
func (b *blamer) blameFromBase(repo *gitx.Repo, base, path string, data []byte) ([]gitx.BlameLine, error) {
	ent, err := repo.FileAt(b.ctx, base, path)
	if err != nil || ent == nil {
		return nil, err
	}
	var old []byte
	err = repo.ReadBlobs(b.ctx, []string{ent.OID}, func(_ string, blob []byte) error {
		old = bytes.Clone(blob)
		return nil
	})
	if err != nil {
		return nil, err
	}
	gl, err := repo.Blame(b.ctx, base, path, nil)
	if err != nil {
		return nil, err
	}
	oldLines, lines := difftext.Lines(old), difftext.Lines(data)
	if len(gl) != len(oldLines) {
		return nil, nil
	}
	// Where Git would read a working file's CRLF as LF, a line is the
	// commit's with either ending: Git's own conversion, without the
	// filters.
	if b.readsCRLF(repo, path, old) {
		lines = lfLines(lines)
	}
	out := make([]gitx.BlameLine, len(lines))
	i, j := 0, 0
	same := func(n int) {
		for ; n > 0; n-- {
			out[j] = gl[i]
			i, j = i+1, j+1
		}
	}
	for _, c := range difftext.Diff(oldLines, lines) {
		same(c.I1 - i)
		i, j = i+c.Del, j+c.Ins
	}
	same(len(oldLines) - i)
	return out, nil
}

// lfLines returns the lines with CRLF endings as LF, for comparing.
func lfLines(lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		if strings.HasSuffix(l, "\r\n") {
			l = l[:len(l)-2] + "\n"
		}
		out[i] = l
	}
	return out
}

// readsCRLF says whether Git converts CRLF to LF when it reads a
// working file at path whose committed version is old, by the path's
// attributes and the repository's configuration: `text` or an `eol`
// set, or `text=auto` (or no `text` and core.autocrlf true or input)
// for a file whose committed version has no CRLF itself; never for
// `-text`. When it can't tell, it says no: the lines keep no commit
// rather than a wrong one.
func (b *blamer) readsCRLF(repo *gitx.Repo, path string, old []byte) bool {
	attrs, err := repo.CheckAttr(b.ctx, path, "text", "eol")
	if err != nil {
		return false
	}
	auto := false
	switch text := attrs["text"]; {
	case text == "unset":
		return false
	case text == "set":
		return true
	case text == "auto":
		auto = true
	case attrs["eol"] == "crlf" || attrs["eol"] == "lf":
		return true
	default:
		// "input", or a boolean in any of Git's spellings.
		v, _, err := repo.Config(b.ctx, "core.autocrlf")
		if err != nil {
			return false
		}
		if auto = strings.EqualFold(v, "input"); !auto {
			if auto, _, err = repo.ConfigBool(b.ctx, "core.autocrlf"); err != nil {
				return false
			}
		}
	}
	return auto && !bytes.Contains(old, []byte("\r\n"))
}
