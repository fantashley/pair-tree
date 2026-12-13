package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/gitx"
)

// GitCommit is a Git commit as a repository of its project on this
// machine holds it. See docs/DESIGN.md, "Commits in the browser".
type GitCommit struct {
	Project string
	Commit  string
	Parents []string
	// Author and Committer are names and emails, as the commit stores
	// them.
	Author, Committer      string
	AuthorTime, CommitTime time.Time
	Message                string
	// Changes are the paths the commit changed against its first
	// parent (everything it holds, for a root commit), sorted; a rename
	// is a deletion and an addition.
	Changes []gitx.TreeChange
	// NoParent says no repository here holds the commit's first parent
	// (a shallow clone's boundary), and TooMany that the list of
	// changed paths is over the budget: Changes is empty.
	NoParent, TooMany bool
}

const (
	// maxCommitRepos is how many of a project's folders are searched
	// for a commit.
	maxCommitRepos = 12
	// maxCommitBytes is the largest commit object a commit's page
	// reads.
	maxCommitBytes = 1 << 20
	// maxCommitOutput is the most one git command of a commit's page
	// may print (a list of changed paths, a folder, a blame), and
	// maxCommitRead the most all the commands of one read may read.
	maxCommitOutput = 8 << 20
	maxCommitRead   = 96 << 20
)

// maxCommitAlloc is the largest single allocation git may make for a
// commit's page (gitx.Budget.Alloc): what bounds a blame, which loads
// whole each version of the file it walks through. A variable so tests
// can lower it.
var maxCommitAlloc int64 = 64 << 20

// ErrNoParent is wrapped by the error of a commit's diff when no
// repository here holds the commit's first parent (a shallow clone's
// boundary).
var ErrNoParent = errors.New("its parent isn't in a repository here")

// commitContext is the context a commit's pages read Git under:
// gitx.ReadOnly; gitx.WithoutReplacements, so a commit, its parents
// and its files are the ones its ID names; and a new gitx.Budget, so
// no object over maxObject bytes (at least maxCommitBytes) is read
// whole, no command prints over maxCommitOutput, the read takes no
// more than maxCommitRead in all, and git itself allocates no more
// than maxCommitAlloc at once, whatever the repository holds.
func commitContext(ctx context.Context, maxObject int) context.Context {
	b := &gitx.Budget{Object: max(int64(maxObject), maxCommitBytes), Output: maxCommitOutput, Total: maxCommitRead, Alloc: maxCommitAlloc}
	return gitx.WithBudget(gitx.WithoutReplacements(gitx.ReadOnly(ctx)), b)
}

// tooLarge turns a budget's refusal into ErrTooLarge.
func tooLarge(err error) error {
	if errors.Is(err, gitx.ErrBudget) {
		return fmt.Errorf("%w: %w", ErrTooLarge, err)
	}
	return err
}

// gitPath reports whether p can name a path of a commit's tree:
// slash-separated names, none empty, "." or "..". (CheckPath's rules
// are for paths PairDB records and writes; a commit may hold others.)
func gitPath(p string) bool {
	if p == "" || strings.ContainsRune(p, 0) {
		return false
	}
	for _, name := range strings.Split(p, "/") {
		if name == "" || name == "." || name == ".." {
			return false
		}
	}
	return true
}

// heldCommit is a commit as a repository here holds it.
type heldCommit struct {
	repo *gitx.Repo
	raw  gitx.RawCommit
	// parent says the repository holds the commit's first parent too,
	// or that it has none: the commit's changes can be read.
	parent bool
}

// commitRepo returns a repository of the project on this machine that
// holds the commit, with the commit: the project's folder, else a
// checkout of one of its worktrees (see projectFolders), twelve
// folders at most; the first that also holds the commit's first
// parent, else (shallow clones only) the first that holds the commit.
// ctx is a commitContext. A commit object over maxCommitBytes is
// ErrTooLarge.
func (e *Engine) commitRepo(ctx context.Context, project, commit string) (*heldCommit, error) {
	if !ValidOID(commit) {
		return nil, fmt.Errorf("%q is not a commit's full ID: %w", commit, ErrNotFound)
	}
	if _, err := e.Project(project); err != nil {
		return nil, err
	}
	dirs, err := e.projectFolders(project)
	if err != nil {
		return nil, err
	}
	var found *heldCommit
	for _, dir := range dirs[:min(len(dirs), maxCommitRepos)] {
		hc, err := holdsCommit(ctx, dir, commit, found)
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		if errors.Is(err, ErrTooLarge) {
			return nil, err
		}
		if err != nil || hc == nil {
			continue
		}
		if hc.parent {
			return hc, nil
		}
		if found == nil {
			found = hc
		}
	}
	if found == nil {
		return nil, fmt.Errorf("no repository of the project on this machine holds commit %s: %w", commit, ErrNotFound)
	}
	return found, nil
}

// holdsCommit returns the commit as the repository at dir holds it, or
// nil. known is the commit as an earlier folder held it: it isn't read
// again.
func holdsCommit(ctx context.Context, dir, commit string, known *heldCommit) (*heldCommit, error) {
	repo, err := gitx.Open(ctx, dir)
	if err != nil {
		return nil, err
	}
	has, err := repo.HasCommit(ctx, commit)
	if err != nil || !has {
		return nil, err
	}
	hc := &heldCommit{repo: repo}
	if known != nil {
		hc.raw = known.raw
	} else {
		sizes, err := repo.ObjectSizes(ctx, []string{commit})
		if err != nil {
			return nil, err
		}
		if sizes[commit] > maxCommitBytes {
			return nil, fmt.Errorf("%w: commit %s is %d bytes", ErrTooLarge, shortCommit(commit), sizes[commit])
		}
		raw, err := repo.RawCommits(ctx, []string{commit})
		if err != nil {
			return nil, tooLarge(err)
		}
		rc, ok := raw[commit]
		if !ok {
			return nil, nil
		}
		hc.raw = rc
	}
	hc.parent = len(hc.raw.Parents) == 0
	if !hc.parent {
		if hc.parent, err = repo.HasCommit(ctx, hc.raw.Parents[0]); err != nil {
			return nil, err
		}
	}
	return hc, nil
}

// ResolveCommitPrefix returns the full ID of the commit that prefix, at
// least seven hexadecimal digits, names in the repositories of the
// project on this machine (those commitRepo searches), or ErrNotFound:
// also when two of them know it as different commits. It reads as
// GitCommit does and writes nothing.
func (e *Engine) ResolveCommitPrefix(ctx context.Context, project, prefix string) (string, error) {
	if len(prefix) < 7 || len(prefix) > 64 || strings.Trim(prefix, "0123456789abcdef") != "" {
		return "", fmt.Errorf("%q is not a commit's ID: %w", prefix, ErrNotFound)
	}
	if _, err := e.Project(project); err != nil {
		return "", err
	}
	ctx = commitContext(ctx, 0)
	dirs, err := e.projectFolders(project)
	if err != nil {
		return "", err
	}
	found := ""
	for _, dir := range dirs[:min(len(dirs), maxCommitRepos)] {
		repo, err := gitx.Open(ctx, dir)
		if err == nil {
			var id string
			if id, err = repo.ResolveCommit(ctx, prefix); err == nil && ValidOID(id) && strings.HasPrefix(id, prefix) {
				if found != "" && id != found {
					return "", fmt.Errorf("%s names more than one commit in the project's repositories here: %w", prefix, ErrNotFound)
				}
				found = id
			}
		}
		if cerr := ctx.Err(); cerr != nil {
			return "", cerr
		}
	}
	if found == "" {
		return "", fmt.Errorf("no repository of the project on this machine has one commit %s: %w", prefix, ErrNotFound)
	}
	return found, nil
}

// GitCommit reads a commit (its full ID) of the project and the paths
// it changed. Git runs under gitx.ReadOnly and
// gitx.WithoutReplacements, within a gitx.Budget, reading objects
// only: no diff driver, text conversion, filter or signature verifier
// runs, and no replacement ref or graft changes what the ID names.
// Nothing is written. A commit object over 1 MiB is ErrTooLarge.
func (e *Engine) GitCommit(ctx context.Context, project, commit string) (*GitCommit, error) {
	ctx = commitContext(ctx, 0)
	hc, err := e.commitRepo(ctx, project, commit)
	if err != nil {
		return nil, err
	}
	rc := hc.raw
	gc := &GitCommit{Project: project, Commit: commit, Parents: rc.Parents, Message: string(rc.Message), NoParent: !hc.parent}
	if who, at, ok := gitx.Ident(rc.Author); ok {
		gc.Author, gc.AuthorTime = who, at
	}
	if who, at, ok := gitx.Ident(rc.Committer); ok {
		gc.Committer, gc.CommitTime = who, at
	}
	if gc.NoParent {
		return gc, nil
	}
	changes, err := hc.repo.CommitChanges(ctx, []gitx.Commit{{ID: commit, Parents: rc.Parents}})
	switch {
	case errors.Is(err, gitx.ErrBudget) && ctx.Err() == nil:
		gc.TooMany = true
	case err != nil:
		return nil, err
	}
	gc.Changes = changes[commit]
	slices.SortFunc(gc.Changes, func(a, b gitx.TreeChange) int { return strings.Compare(a.Path, b.Path) })
	return gc, nil
}

// CommitTree lists one folder (dir, "" for the top) of the commit's
// tree, as GitCommit reads: files, symbolic links, gitlinks (type
// commit) and folders (type tree), by path. It is ErrNotFound when the
// commit has no such folder, and ErrTooLarge for a folder whose
// listing is over the budget.
func (e *Engine) CommitTree(ctx context.Context, project, commit, dir string) ([]gitx.TreeEntry, error) {
	ctx = commitContext(ctx, 0)
	hc, err := e.commitRepo(ctx, project, commit)
	if err != nil {
		return nil, err
	}
	if dir != "" && !gitPath(dir) {
		return nil, fmt.Errorf("commit %s has no folder %q: %w", shortCommit(commit), dir, ErrNotFound)
	}
	ents, err := hc.repo.LsDir(ctx, commit, dir)
	if err != nil {
		return nil, tooLarge(err)
	}
	if dir != "" && len(ents) == 0 {
		return nil, fmt.Errorf("commit %s has no folder %s: %w", shortCommit(commit), dir, ErrNotFound)
	}
	return ents, nil
}

// CommitBlob is a path of a commit: its tree entry, its size and, for
// a file or symbolic link no larger than the limit asked for, its
// contents.
type CommitBlob struct {
	Entry gitx.TreeEntry
	Size  int64
	// Data is nil for a gitlink and for a blob over the limit.
	Data []byte
}

// CommitBlob reads path as the commit has it, as GitCommit reads; the
// contents only of a blob of at most maxBytes bytes (0: any). It is
// ErrNotFound when the commit has no file, link or submodule there.
func (e *Engine) CommitBlob(ctx context.Context, project, commit, path string, maxBytes int) (*CommitBlob, error) {
	ctx = commitContext(ctx, maxBytes)
	hc, err := e.commitRepo(ctx, project, commit)
	if err != nil {
		return nil, err
	}
	repo := hc.repo
	if !gitPath(path) {
		return nil, fmt.Errorf("commit %s has no file %q: %w", shortCommit(commit), path, ErrNotFound)
	}
	ent, err := repo.PathAt(ctx, commit, path)
	if err != nil {
		return nil, err
	}
	if ent == nil || ent.Type == "tree" {
		return nil, fmt.Errorf("commit %s has no file %s: %w", shortCommit(commit), path, ErrNotFound)
	}
	cb := &CommitBlob{Entry: *ent}
	if ent.Type != "blob" {
		return cb, nil
	}
	sizes, err := repo.ObjectSizes(ctx, []string{ent.OID})
	if err != nil {
		return nil, err
	}
	cb.Size = sizes[ent.OID]
	if maxBytes > 0 && cb.Size > int64(maxBytes) {
		return cb, nil
	}
	err = repo.ReadBlobs(ctx, []string{ent.OID}, func(_ string, d []byte) error {
		cb.Data = slices.Clone(d)
		if cb.Data == nil {
			cb.Data = []byte{}
		}
		return nil
	})
	return cb, tooLarge(err)
}

// commitSide puts one side of a tree change in blobs and returns its
// entry: nil for an absent side, a gitlink for a submodule.
func commitSide(mode, oid string, data map[string][]byte, put func([]byte) (string, error)) (*Entry, error) {
	if gitx.IsZeroOID(oid) {
		return nil, nil
	}
	if mode == gitx.ModeGitlink {
		ent := Gitlink(oid)
		return &ent, nil
	}
	hash, err := put(data[oid])
	if err != nil {
		return nil, err
	}
	if ent, ok := gitEntry(mode, oid, hash); ok {
		return ent, nil
	}
	// A mode older Gits wrote (100664): a plain file.
	ent := File(ModeFile, hash)
	return &ent, nil
}

// CommitDiff returns the diff of path in the commit against its first
// parent, computed here from the two blobs (Git's own diff, which may
// run a diff driver or a text conversion the repository configures,
// isn't used); a type change is its deletion and its addition. Only
// the path's two entries are looked up (git ls-tree), not the commit's
// changes. With maxBytes, a change holding a blob larger than that is
// ErrTooLarge. It is ErrNotFound when the commit didn't change the
// path, and ErrNoParent when no repository here holds the parent. It
// reads as GitCommit does, and nothing of PairDB: the two versions are
// held in memory, and nothing is stored.
func (e *Engine) CommitDiff(ctx context.Context, project, commit, path string, maxBytes int) ([]FileDiff, error) {
	ctx = commitContext(ctx, maxBytes)
	hc, err := e.commitRepo(ctx, project, commit)
	if err != nil {
		return nil, err
	}
	repo := hc.repo
	if !hc.parent {
		return nil, fmt.Errorf("commit %s: %w", shortCommit(commit), ErrNoParent)
	}
	if !gitPath(path) {
		return nil, fmt.Errorf("commit %s didn't change %q: %w", shortCommit(commit), path, ErrNotFound)
	}
	// A side that is a folder there holds no file at the path.
	side := func(rev string) (*gitx.TreeEntry, error) {
		ent, err := repo.PathAt(ctx, rev, path)
		if err != nil || ent == nil || ent.Type == "tree" {
			return nil, err
		}
		return ent, nil
	}
	var old *gitx.TreeEntry
	if len(hc.raw.Parents) > 0 {
		if old, err = side(hc.raw.Parents[0]); err != nil {
			return nil, err
		}
	}
	cur, err := side(commit)
	if err != nil {
		return nil, err
	}
	if old == nil && cur == nil || old != nil && cur != nil && old.Mode == cur.Mode && old.OID == cur.OID {
		return nil, fmt.Errorf("commit %s didn't change %s: %w", shortCommit(commit), path, ErrNotFound)
	}
	var oids []string
	for _, ent := range []*gitx.TreeEntry{old, cur} {
		if ent != nil && ent.Type == "blob" && !slices.Contains(oids, ent.OID) {
			oids = append(oids, ent.OID)
		}
	}
	if maxBytes > 0 {
		sizes, err := repo.ObjectSizes(ctx, oids)
		if err != nil {
			return nil, err
		}
		for _, o := range oids {
			if sizes[o] > int64(maxBytes) {
				return nil, fmt.Errorf("%w: %s has a version over %d bytes", ErrTooLarge, path, maxBytes)
			}
		}
	}
	data := map[string][]byte{}
	if err := repo.ReadBlobs(ctx, oids, func(oid string, d []byte) error {
		data[oid] = slices.Clone(d)
		return nil
	}); err != nil {
		return nil, tooLarge(err)
	}
	blobs := e.s.NewMemoryBlobs()
	a, b := Manifest{}, Manifest{}
	for _, x := range []struct {
		ent *gitx.TreeEntry
		m   Manifest
	}{{old, a}, {cur, b}} {
		if x.ent == nil {
			continue
		}
		ent, err := commitSide(x.ent.Mode, x.ent.OID, data, blobs.Put)
		if err != nil {
			return nil, err
		}
		x.m[path] = *ent
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fds, err := diffFiles(ctx, a, b, blobs)
	if err != nil {
		return nil, err
	}
	return splitTypeChanges(fds), nil
}

// splitTypeChanges returns the diffs with each type change as its
// deletion and its addition.
func splitTypeChanges(fds []FileDiff) []FileDiff {
	var out []FileDiff
	for _, fd := range fds {
		if fd.Status == DiffTypeChanged && fd.typeHalves != nil {
			out = append(out, fd.typeHalves[0], fd.typeHalves[1])
			continue
		}
		out = append(out, fd)
	}
	return out
}

// CommitAliasOf returns the project's live alias for the commit, or
// nil.
func (e *Engine) CommitAliasOf(project, commit string) (*CommitAlias, error) {
	live, err := e.liveAliases(project)
	if err != nil {
		return nil, err
	}
	return live[commit], nil
}

// CommitRecords returns the commit records that name the commit in the
// project's worktrees, the latest recorded first (then by worktree and
// sequence, the highest first).
func (v *HistoryView) CommitRecords(project, commit string) []Record {
	var out []Record
	for _, w := range v.Worktrees() {
		if w.Project != project {
			continue
		}
		for _, seq := range v.logs[w.ID].commits[commit] {
			if r, ok := v.Record(w.ID, seq); ok && r.Commit != nil {
				out = append(out, r)
			}
		}
	}
	slices.SortFunc(out, func(a, b Record) int {
		return cmp.Or(b.Time().Compare(a.Time()), strings.Compare(a.Worktree, b.Worktree), cmp.Compare(b.Seq, a.Seq))
	})
	return out
}

// CommitIndex returns the project's commit index as the view's logs
// give it: what CommitIndex keeps on disk, made in memory.
func (v *HistoryView) CommitIndex(project string) *CommitIndex {
	idx := &CommitIndex{Project: project, Commits: map[string][]CommitEntry{}}
	ids := make([]string, 0, len(v.logs))
	for id, lg := range v.logs {
		if lg.w.Project == project {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	for _, id := range ids {
		lg := v.logs[id]
		for i, r := range lg.recs {
			if c := r.commit; c != nil && c.Commit != "" {
				idx.add(CommitEntry{Commit: c.Commit, Worktree: id, Seq: int64(i) + 1, Paths: c.Paths, Brought: c.Brought})
			}
		}
	}
	return idx
}

// TurnCommit is a commit that holds edits of a turn, as a commit record
// of a worktree found it.
type TurnCommit struct {
	Commit   string
	Worktree string
	Project  string
	// Seq is the commit record, the latest that names the commit there.
	Seq int64
	// Paths are the paths of the turn's edits the commit holds, sorted.
	Paths []string
}

// TurnCommits returns the commits that hold the edits, the reverse of
// CommitTurns by the same rule: an edit is held by every commit record
// that matched a version of its path at or after it whose interval
// (pathIndex.held) reaches back to it. The latest recorded come first;
// a commit recorded several times is listed once. It fails only with
// the context's error.
func (v *HistoryView) TurnCommits(ctx context.Context, edits []TurnEdit) ([]TurnCommit, error) {
	var out []TurnCommit
	at := map[string]int{}
	for n, te := range edits {
		if n%256 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		lg, ok := v.logs[te.Worktree]
		if !ok {
			continue
		}
		pi, err := v.pathIndex(ctx, te.Worktree)
		if err != nil {
			return nil, err
		}
		path, q := te.Edit.Path, te.Edit.Seq
		m := pi.matched[path]
		for j := sort.Search(len(m), func(j int) bool { return m[j].seq >= q }); j < len(m); j++ {
			if j%256 == 255 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			// Every record that matched this version holds the same
			// edits: those after the version its first record's
			// boundary names.
			if pi.boundary(path, m[j].seq, m[j].recs[0]) >= q {
				continue
			}
			for _, seq := range m[j].recs {
				c := lg.recs[seq-1].commit
				i, ok := at[c.Commit]
				if !ok {
					i = len(out)
					at[c.Commit] = i
					out = append(out, TurnCommit{Commit: c.Commit, Worktree: te.Worktree, Project: lg.w.Project, Seq: seq})
				}
				tc := &out[i]
				if tc.Worktree == te.Worktree {
					tc.Seq = max(tc.Seq, seq)
				}
				if !slices.Contains(tc.Paths, path) {
					tc.Paths = append(tc.Paths, path)
				}
			}
		}
	}
	for i := range out {
		slices.Sort(out[i].Paths)
	}
	slices.SortStableFunc(out, func(a, b TurnCommit) int {
		ra, _ := v.Record(a.Worktree, a.Seq)
		rb, _ := v.Record(b.Worktree, b.Seq)
		return rb.Time().Compare(ra.Time())
	})
	return out, nil
}

// BlameCommit attributes each line of path as the commit (its full ID)
// of the project has it, as Blame does with a revision: git blame says
// which commit each line comes from, and that commit's alias, commit
// records or the commits it rewrote say which edit (docs/DESIGN.md,
// "Rewritten commits"). It needs no checkout and writes nothing: the
// commit index is the view's, made in memory, never the one CommitIndex
// keeps, and Git runs as GitCommit runs it in a repository of the
// project on this machine, reading objects only (git blame without
// --contents and with --no-textconv). It holds the blob
// guard while it runs. Git reads within a budget (commitContext, no
// object over maxBytes or 1 MiB): a commit that following would read
// too much for isn't followed (a warning says so), and a blame that
// can't be made within it is ErrTooLarge. It fails with ErrNotFound
// when no repository here holds the commit or the commit has no file
// there, ErrSubmodule for a gitlink and ErrBinary for a binary file.
func (v *HistoryView) BlameCommit(ctx context.Context, project, commit, path string, maxBytes int) (*BlameResult, error) {
	e := v.e
	guard, err := e.s.Lock(ctx)
	if err != nil {
		return nil, err
	}
	defer guard.Release()
	ctx = commitContext(ctx, maxBytes)
	hc, err := e.commitRepo(ctx, project, commit)
	if err != nil {
		return nil, err
	}
	repo := hc.repo
	b := e.newBlamer(ctx)
	b.memIndex = true
	b.idx = v.CommitIndex(project)
	if b.aliases, err = e.liveAliases(project); err != nil {
		return nil, err
	}
	b.repo, b.idxTried, b.project = repo, true, project
	if !gitPath(path) {
		return nil, fmt.Errorf("commit %s has no file %q: %w", shortCommit(commit), path, ErrNotFound)
	}
	ent, err := repo.PathAt(ctx, commit, path)
	if err != nil {
		return nil, err
	}
	switch {
	case ent == nil || ent.Type == "tree":
		return nil, fmt.Errorf("commit %s has no file %s: %w", shortCommit(commit), path, ErrNotFound)
	case ent.Type != "blob":
		return nil, fmt.Errorf("%s %w", path, ErrSubmodule)
	}
	res := &BlameResult{Path: path, Dir: repo.Dir, Revision: commit}
	attrs, err := b.revisionLines(res, ent.OID)
	if err != nil {
		return nil, tooLarge(err)
	}
	if err := b.finish(res, attrs, repo); err != nil {
		return nil, tooLarge(err)
	}
	res.Warnings = append(res.Warnings, b.warnings...)
	return res, nil
}
