package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// CommitAliasesLog is a project's log of commit aliases. See
// docs/DESIGN.md, "Rewritten commits".
const CommitAliasesLog = "commit-aliases.jsonl"

// Kinds of commit alias records.
const (
	KindAlias   = "alias"
	KindUnalias = "unalias"
)

// Errors of commit aliases.
var (
	// ErrNoAlias is a commit with no live alias.
	ErrNoAlias = errors.New("no alias for this commit")
	// ErrAliasNoMatch is an alias whose commit shares no change with the
	// range it names.
	ErrAliasNoMatch = errors.New("none of its changes match the range's")
	// ErrAliasUnrecorded is an alias none of whose lines lead to a
	// recorded edit.
	ErrAliasUnrecorded = errors.New("none of the lines it maps come from a commit a sync recorded (sync first)")
)

// CommitAlias is a record of commit-aliases.jsonl: commit To rewrites the
// commits From (oldest first, after Base), and Paths maps lines of To's
// files to the lines that wrote them; or (KindUnalias) To's alias is
// removed.
type CommitAlias struct {
	Kind  string `json:"kind"`
	Batch string `json:"batch,omitempty"`
	// FirstBatch is the batch the record was first appended in, when a
	// pull moved it to another (docs/DESIGN.md, "Diverged commit
	// aliases"): the record's identity across remotes.
	FirstBatch string                 `json:"first_batch,omitempty"`
	To         string                 `json:"to"`
	From       []string               `json:"from,omitempty"`
	Base       string                 `json:"base,omitempty"`
	Time       time.Time              `json:"time"`
	Author     string                 `json:"author,omitempty"`
	Paths      map[string][]AliasSpan `json:"paths,omitempty"`
}

// AliasSpan maps N lines of a file of the alias's commit, from Line
// (from 1), to the lines from SrcLine of Path as Commit has it, whose
// content hashes to Hash, through the commit record of Worktree that
// matched Path with its edit Seq.
type AliasSpan struct {
	Line     int    `json:"line"`
	N        int    `json:"n"`
	Commit   string `json:"commit"`
	Path     string `json:"path"`
	SrcLine  int    `json:"src_line"`
	Hash     string `json:"hash"`
	Worktree string `json:"worktree"`
	Seq      int64  `json:"seq"`
}

// Lines counts the lines an alias maps.
func (a *CommitAlias) Lines() int {
	n := 0
	for _, spans := range a.Paths {
		for _, sp := range spans {
			n += sp.N
		}
	}
	return n
}

// readAliases returns the records of a project's alias log, in order.
func (e *Engine) readAliases(project string) ([]CommitAlias, error) {
	log, err := e.s.ProjectLog(project, CommitAliasesLog)
	if err != nil {
		return nil, err
	}
	var out []CommitAlias
	err = log.ReadBatches(func(b store.Batch) error {
		for _, raw := range b.Records {
			var a CommitAlias
			if err := json.Unmarshal(raw, &a); err != nil {
				return fmt.Errorf("%s: %w", CommitAliasesLog, err)
			}
			out = append(out, a)
		}
		return nil
	})
	return out, err
}

// liveAliases folds a project's alias log: each commit's last alias,
// unless removed since.
func (e *Engine) liveAliases(project string) (map[string]*CommitAlias, error) {
	recs, err := e.readAliases(project)
	if err != nil {
		return nil, err
	}
	live := map[string]*CommitAlias{}
	for i := range recs {
		switch recs[i].Kind {
		case KindAlias:
			live[recs[i].To] = &recs[i]
		case KindUnalias:
			delete(live, recs[i].To)
		}
	}
	return live, nil
}

// spanLine resolves line k of a span through its bound record: the
// commit record of the span's worktree that matched its path with its
// edit, whose replayed version must still have the span's hash. ok is
// false when it doesn't resolve to a recorded edit.
func (b *blamer) spanLine(sp AliasSpan, k int) (lineAttr, bool, error) {
	if b.idx == nil {
		return lineAttr{}, false, nil
	}
	for _, ent := range b.idx.Commits[sp.Commit] {
		// The path must be there: a span a split bound to a fork's
		// start names sequence 0, which a missing key would match.
		if s, ok := ent.Paths[sp.Path]; ent.Worktree != sp.Worktree || !ok || s != sp.Seq {
			continue
		}
		return b.recordLine(ent.Worktree, sp.Seq, sp.Path, sp.SrcLine-1+k, sp.Hash)
	}
	return lineAttr{}, false, nil
}

// recordLine returns the attribution of line j (from 0) of path in
// worktree wt after record seq, if that version hashes to hash and the
// line comes from an edit.
func (b *blamer) recordLine(wt string, seq int64, path string, j int, hash string) (lineAttr, bool, error) {
	fb, err := b.atNested(wt, seq, path)
	if err != nil {
		return lineAttr{}, false, err
	}
	if fb == nil || fb.hash != hash || j < 0 || j >= len(fb.attrs) {
		return lineAttr{}, false, nil
	}
	a := fb.attrs[j]
	if a.o == nil || a.o.edit == nil {
		return lineAttr{}, false, nil
	}
	return a, true, nil
}

// bindLine finds the commit record a line of commit's file at path
// (from 0), whose content hashes to hash, resolves through: of the
// commit's records with an exact match for the path that credit the
// line to an edit, the one whose edit is earliest (several worktrees
// may hold the same content; the first to write the line wrote it).
func (b *blamer) bindLine(commit, path string, j int, hash string) (wt string, seq int64, ok bool, err error) {
	if b.idx == nil {
		return "", 0, false, nil
	}
	var best lineAttr
	for _, ent := range b.idx.Commits[commit] {
		s, has := ent.Paths[path]
		if !has {
			continue
		}
		a, found, err := b.recordLine(ent.Worktree, s, path, j, hash)
		if err != nil {
			return "", 0, false, err
		}
		if found && (!ok || a.o.edit.Time.Before(best.o.edit.Time)) {
			best, wt, seq, ok = a, ent.Worktree, s, true
		}
	}
	return wt, seq, ok, nil
}

// aliasFile attributes the lines of path as an alias's commit has it:
// the lines its spans cover and resolve, and no others.
func (b *blamer) aliasFile(al *CommitAlias, path string) (*commitFile, error) {
	spans := al.Paths[path]
	n := 0
	for _, sp := range spans {
		n = max(n, sp.Line-1+sp.N)
	}
	cf := &commitFile{attrs: make([]lineAttr, n), follow: make([]*BlameFollow, n)}
	for _, sp := range spans {
		for k := range sp.N {
			d := sp.Line - 1 + k
			if d < 0 {
				continue
			}
			a, ok, err := b.spanLine(sp, k)
			if err != nil {
				return nil, err
			}
			if ok {
				cf.attrs[d], cf.follow[d] = a, &BlameFollow{Commit: sp.Commit, How: FollowAlias}
			}
		}
	}
	return cf, nil
}

// CommitAliasOptions are commit alias's.
type CommitAliasOptions struct {
	// From is the range rewritten: A..B, or A for A^..A.
	From string
	// To is the commit that rewrites it.
	To string
	// Author names who made the alias (default: Git's user.name).
	Author string
}

// CommitAliasAdded is what commit alias recorded.
type CommitAliasAdded struct {
	Project string      `json:"project"`
	Alias   CommitAlias `json:"alias"`
	// Lines the changes' pairing maps, and how many of them lead to
	// recorded edits: those the alias stores.
	Lines    int  `json:"lines"`
	Resolved int  `json:"resolved"`
	Replaced bool `json:"replaced,omitempty"`
}

// aliasRepo opens the repository of dir (any folder of the project) and
// finds its project, which must be recorded.
func (e *Engine) aliasRepo(ctx context.Context, dir string) (*gitx.Repo, string, error) {
	top, err := gitx.TopLevel(ctx, dir)
	if err != nil {
		return nil, "", err
	}
	repo, err := gitx.Open(ctx, top)
	if err != nil {
		return nil, "", err
	}
	project, _, _, err := e.projectOfRepo(ctx, top, repo)
	if err != nil {
		return nil, "", err
	}
	if _, err := e.Project(project); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, "", fmt.Errorf("Pairtree has recorded nothing of the project of %s: %w", top, err)
		}
		return nil, "", err
	}
	return repo, project, nil
}

// sourceRange resolves an alias's --from: a nonempty linear range A..B,
// or a single commit A (A^..A). It returns the base and the commits,
// oldest first.
func sourceRange(ctx context.Context, repo *gitx.Repo, spec string) (string, []gitx.Commit, error) {
	if strings.Contains(spec, "...") {
		return "", nil, fmt.Errorf("--from %q: want A..B or A", spec)
	}
	if a, bs, ok := strings.Cut(spec, ".."); ok {
		if a == "" || bs == "" {
			return "", nil, fmt.Errorf("--from %q: want A..B or A", spec)
		}
		base, err := repo.ResolveCommit(ctx, a)
		if err != nil {
			return "", nil, err
		}
		tip, err := repo.ResolveCommit(ctx, bs)
		if err != nil {
			return "", nil, err
		}
		commits, more, err := repo.RevList(ctx, tip, []string{base}, maxNewCommits)
		if err != nil {
			return "", nil, err
		}
		if more {
			return "", nil, fmt.Errorf("--from %q has more than %d commits", spec, maxNewCommits)
		}
		if len(commits) == 0 {
			return "", nil, fmt.Errorf("--from %q has no commits", spec)
		}
		prev := base
		for _, c := range commits {
			if len(c.Parents) != 1 || c.Parents[0] != prev {
				return "", nil, fmt.Errorf("--from %q is not a linear range from %s", spec, shortCommit(base))
			}
			prev = c.ID
		}
		return base, commits, nil
	}
	tip, err := repo.ResolveCommit(ctx, spec)
	if err != nil {
		return "", nil, err
	}
	info, err := repo.CommitInfo(ctx, []string{tip})
	if err != nil {
		return "", nil, err
	}
	if len(info[tip].Parents) != 1 {
		return "", nil, fmt.Errorf("--from %s: a commit with one parent, or a range A..B", spec)
	}
	return info[tip].Parents[0], []gitx.Commit{{ID: tip, Parents: info[tip].Parents}}, nil
}

// AddCommitAlias records that commit opts.To rewrites the commits of
// opts.From, in the project of the repository at dir: their changes are
// paired, and each line To inserted in a paired change is resolved,
// through git blame at the range's tip, to the commit and line that
// wrote it. See docs/DESIGN.md, "Rewritten commits".
func (e *Engine) AddCommitAlias(ctx context.Context, dir string, opts CommitAliasOptions) (*CommitAliasAdded, error) {
	repo, project, err := e.aliasRepo(ctx, dir)
	if err != nil {
		return nil, err
	}
	to, err := repo.ResolveCommit(ctx, opts.To)
	if err != nil {
		return nil, err
	}
	base, commits, err := sourceRange(ctx, repo, opts.From)
	if err != nil {
		return nil, err
	}
	author := opts.Author
	if author == "" {
		author, _, _ = repo.Config(ctx, "user.name")
	}
	var from []string
	for _, c := range commits {
		from = append(from, c.ID)
	}
	// Blame reads blobs: the guard keeps gc from deleting one meanwhile.
	guard, err := e.s.Lock(ctx)
	if err != nil {
		return nil, err
	}
	defer guard.Release()
	b, err := e.aliasBlamer(ctx, repo, project)
	if err != nil {
		return nil, err
	}
	planned, err := e.planAlias(ctx, b, aliasSource{base: base, from: from, to: to}, author)
	if err != nil {
		return nil, fmt.Errorf("aliasing %s to %s: %w", shortCommit(to), opts.From, err)
	}
	if err := e.appendAliases(ctx, project, []*CommitAliasAdded{planned}, nil); err != nil {
		return nil, err
	}
	return planned, nil
}

// aliasBlamer makes the blamer that plans aliases of the project's
// commits in repo. The caller holds the blob guard.
func (e *Engine) aliasBlamer(ctx context.Context, repo *gitx.Repo, project string) (*blamer, error) {
	b := e.newBlamer(ctx)
	b.repo = repo
	var err error
	if b.idx, err = e.CommitIndex(ctx, project); err != nil {
		return nil, err
	}
	return b, nil
}

// aliasSource is what an alias pairs: commit to's change (from its first
// parent) against the change from base to the last of from (the
// commits rewritten, oldest first).
type aliasSource struct {
	base string
	from []string
	to   string
	// src is the change from base to the tip, when the caller has it.
	src []gitx.TreeChange
}

// planAlias pairs an alias's changes and resolves the lines it maps:
// the record to append (its batch not set yet) and its counts, or
// ErrAliasNoMatch or ErrAliasUnrecorded. It writes nothing.
func (e *Engine) planAlias(ctx context.Context, b *blamer, as aliasSource, author string) (*CommitAliasAdded, error) {
	repo := b.repo
	to, base := as.to, as.base
	tip := as.from[len(as.from)-1]
	if slices.Contains(as.from, to) {
		return nil, fmt.Errorf("%s is in the range it would rewrite", shortCommit(to))
	}
	info, err := repo.CommitInfo(ctx, []string{to})
	if err != nil {
		return nil, err
	}
	if len(info[to].Parents) == 0 {
		return nil, fmt.Errorf("%s has no parent to compare it with", shortCommit(to))
	}
	src := as.src
	if src == nil {
		if src, err = repo.TreeDiff(ctx, base, tip); err != nil {
			return nil, err
		}
	}
	chs, err := repo.CommitChanges(ctx, []gitx.Commit{{ID: to, Parents: info[to].Parents}})
	if err != nil {
		return nil, err
	}
	m, ok, err := b.correspond(repo, src, chs[to], false)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrAliasNoMatch
	}
	rec := CommitAlias{Kind: KindAlias, To: to, From: slices.Clone(as.from), Base: base, Time: e.now(), Author: author, Paths: map[string][]AliasSpan{}}
	res := &CommitAliasAdded{}
	hashes := map[[2]string]string{}
	for _, path := range slices.Sorted(maps.Keys(m)) {
		gb, err := repo.Blame(ctx, tip, path, nil)
		if err != nil {
			return nil, err
		}
		lm := m[path]
		var spans []AliasSpan
		for _, d := range slices.Sorted(maps.Keys(lm)) {
			s := lm[d]
			if s < 0 || s >= len(gb) || gb[s].Commit == "" {
				continue
			}
			g := gb[s]
			hk := [2]string{g.Commit, g.Path}
			h, ok := hashes[hk]
			if !ok {
				te, err := repo.FileAt(ctx, g.Commit, g.Path)
				if err != nil {
					return nil, err
				}
				if te != nil {
					if err := repo.ReadBlobs(ctx, []string{te.OID}, func(_ string, data []byte) error {
						h = store.HashBytes(data)
						return nil
					}); err != nil {
						return nil, err
					}
				}
				hashes[hk] = h
			}
			if h == "" {
				continue
			}
			res.Lines++
			wt, seq, ok, err := b.bindLine(g.Commit, g.Path, g.OrigLine-1, h)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			if n := len(spans); n > 0 {
				last := &spans[n-1]
				if last.Line+last.N == d+1 && last.Commit == g.Commit && last.Path == g.Path &&
					last.SrcLine+last.N == g.OrigLine && last.Hash == h && last.Worktree == wt && last.Seq == seq {
					last.N++
					continue
				}
			}
			spans = append(spans, AliasSpan{Line: d + 1, N: 1, Commit: g.Commit, Path: g.Path, SrcLine: g.OrigLine, Hash: h, Worktree: wt, Seq: seq})
		}
		if len(spans) > 0 {
			rec.Paths[path] = spans
		}
	}
	res.Resolved = rec.Lines()
	if res.Resolved == 0 {
		return nil, ErrAliasUnrecorded
	}
	res.Alias = rec
	return res, nil
}

// appendAliases appends planned aliases to the project's alias log as
// one batch, under the project lock, setting each one's Project,
// Replaced and batch. check, if set, sees the live aliases under the
// lock first; an error it returns writes nothing.
func (e *Engine) appendAliases(ctx context.Context, project string, planned []*CommitAliasAdded, check func(live map[string]*CommitAlias) error) error {
	return e.s.WithLocks(ctx, func() ([]store.LockKey, error) {
		return []store.LockKey{store.ProjectLock(project)}, nil
	}, func(held *store.Locks) error {
		live, err := e.liveAliases(project)
		if err != nil {
			return err
		}
		if check != nil {
			if err := check(live); err != nil {
				return err
			}
		}
		if err := e.atStep("commit-alias-append"); err != nil {
			return err
		}
		log, err := e.s.ProjectLog(project, CommitAliasesLog)
		if err != nil {
			return err
		}
		batch := store.NewID(store.PrefixBatch)
		recs := make([]any, len(planned))
		for i, p := range planned {
			p.Project = project
			p.Replaced = live[p.Alias.To] != nil
			p.Alias.Batch = batch
			recs[i] = &p.Alias
		}
		_, err = log.Append(held, batch, recs)
		return err
	})
}

// resolvedLines counts an alias's lines that resolve to recorded edits.
func (b *blamer) resolvedLines(al *CommitAlias) (int, error) {
	n := 0
	for _, path := range slices.Sorted(maps.Keys(al.Paths)) {
		for _, sp := range al.Paths[path] {
			for k := range sp.N {
				_, ok, err := b.spanLine(sp, k)
				if err != nil {
					return 0, err
				}
				if ok {
					n++
				}
			}
		}
	}
	return n, nil
}

// CommitAliasStatus is a live alias, with how many of its lines no
// longer lead to a recorded edit.
type CommitAliasStatus struct {
	Alias      CommitAlias `json:"alias"`
	Lines      int         `json:"lines"`
	Unresolved int         `json:"unresolved"`
}

// CommitAliases lists the live aliases of the project of the repository
// at dir, oldest first.
func (e *Engine) CommitAliases(ctx context.Context, dir string) ([]CommitAliasStatus, error) {
	repo, project, err := e.aliasRepo(ctx, dir)
	if err != nil {
		return nil, err
	}
	live, err := e.liveAliases(project)
	if err != nil {
		return nil, err
	}
	out := []CommitAliasStatus{}
	if len(live) == 0 {
		return out, nil
	}
	guard, err := e.s.Lock(ctx)
	if err != nil {
		return nil, err
	}
	defer guard.Release()
	b := e.newBlamer(ctx)
	b.repo = repo
	if b.idx, err = e.CommitIndex(ctx, project); err != nil {
		return nil, err
	}
	for _, al := range live {
		n, err := b.resolvedLines(al)
		if err != nil {
			return nil, err
		}
		out = append(out, CommitAliasStatus{Alias: *al, Lines: al.Lines(), Unresolved: al.Lines() - n})
	}
	slices.SortFunc(out, func(a, b CommitAliasStatus) int {
		if c := a.Alias.Time.Compare(b.Alias.Time); c != 0 {
			return c
		}
		return strings.Compare(a.Alias.To, b.Alias.To)
	})
	return out, nil
}

// RemoveCommitAlias removes the live alias of commit to (a revision of
// the repository at dir, or a full or unique abbreviated commit id of an
// alias), and returns it.
func (e *Engine) RemoveCommitAlias(ctx context.Context, dir, to string) (*CommitAlias, error) {
	repo, project, err := e.aliasRepo(ctx, dir)
	if err != nil {
		return nil, err
	}
	resolved, rerr := repo.ResolveCommit(ctx, to)
	var removed *CommitAlias
	err = e.s.WithLocks(ctx, func() ([]store.LockKey, error) {
		return []store.LockKey{store.ProjectLock(project)}, nil
	}, func(held *store.Locks) error {
		live, err := e.liveAliases(project)
		if err != nil {
			return err
		}
		removed = nil
		if rerr == nil {
			// A revision names one commit: only its alias.
			removed = live[resolved]
		} else if len(to) >= 4 {
			for c, al := range live {
				if strings.HasPrefix(c, strings.ToLower(to)) {
					if removed != nil {
						return fmt.Errorf("%q names several aliased commits", to)
					}
					removed = al
				}
			}
		}
		if removed == nil {
			return fmt.Errorf("%s: %w", to, ErrNoAlias)
		}
		if err := e.atStep("commit-unalias-append"); err != nil {
			return err
		}
		log, err := e.s.ProjectLog(project, CommitAliasesLog)
		if err != nil {
			return err
		}
		batch := store.NewID(store.PrefixBatch)
		_, err = log.Append(held, batch, []any{&CommitAlias{Kind: KindUnalias, Batch: batch, To: removed.To, Time: e.now()}})
		return err
	})
	if err != nil {
		return nil, err
	}
	return removed, nil
}
