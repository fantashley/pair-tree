package engine

import (
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/fantashley/pair-tree/internal/difftext"
	"github.com/fantashley/pair-tree/internal/gitx"
)

// Following rewritten commits in blame --revision. See docs/DESIGN.md,
// "Rewritten commits".

// rewriteContext is how many lines of context, before and after, a
// change must share with the change it corresponds to.
const rewriteContext = 3

var (
	// maxFollowDepth bounds how many rewritten commits deep blame follows.
	maxFollowDepth = 8
	// maxRewriteChecks bounds how many candidate sources are verified
	// for one commit.
	maxRewriteChecks = 50
	// maxRewriteUnique bounds the commits listed when looking for a
	// commit's candidate sources.
	maxRewriteUnique = 5000
	// rewriteSlack is how much newer than the rewriting commit a source
	// may be (committer times, which clocks skew).
	rewriteSlack = 24 * time.Hour
)

// BlameFollow says a line was credited by following the commit git
// blame gives it to a commit it rewrote.
type BlameFollow struct {
	// Commit is the source: the tip the line was mapped to (inferred),
	// or the commit that wrote it there (alias).
	Commit string `json:"commit"`
	// How is FollowInferred or FollowAlias.
	How string `json:"how"`
}

// How a rewritten commit's source was found.
const (
	FollowInferred = "inferred"
	FollowAlias    = "alias"
)

// lineHunk is one change of a line diff, with its context in the old
// version and where its inserted lines start in the new one.
type lineHunk struct {
	del, ins, before, after []string
	// from is where the change starts in the old version, at where its
	// inserted lines start in the new one (from 0).
	from, at int
	// ambiguous: its window occurs more than once in the old version.
	ambiguous bool
}

func lineHunks(old, new []string) []lineHunk {
	var hs []lineHunk
	for _, c := range difftext.Diff(old, new) {
		hs = append(hs, lineHunk{
			del:    old[c.I1 : c.I1+c.Del],
			ins:    new[c.I2 : c.I2+c.Ins],
			before: old[max(0, c.I1-rewriteContext):c.I1],
			after:  old[c.I1+c.Del : min(len(old), c.I1+c.Del+rewriteContext)],
			from:   c.I1,
			at:     c.I2,
		})
	}
	return hs
}

// same reports whether two changes correspond: the same lines deleted
// and inserted, with the same context (a change near a file's edge has
// less, so it matches only one as near the same edge).
func (h lineHunk) same(o lineHunk) bool {
	return slices.Equal(h.del, o.del) && slices.Equal(h.ins, o.ins) &&
		slices.Equal(h.before, o.before) && slices.Equal(h.after, o.after)
}

// window is the old lines a change covers with its context.
func (h lineHunk) window() []string {
	return slices.Concat(h.before, h.del, h.after)
}

// occursOnce reports whether window occurs exactly once in lines.
func occursOnce(lines, window []string) bool {
	if len(window) == 0 {
		return len(lines) == 0
	}
	n := 0
	for i := 0; i+len(window) <= len(lines); i++ {
		if slices.Equal(lines[i:i+len(window)], window) {
			if n++; n > 1 {
				return false
			}
		}
	}
	return n == 1
}

// lineMap maps lines (from 0) of a rewriting commit's file to lines of
// the source tip's file.
type lineMap map[int]int

// gitText returns a blob's lines, and whether it is text, reading it
// once per blamer. A zero object name is an absent file: no lines.
func (b *blamer) gitText(repo *gitx.Repo, oid string) ([]string, bool, error) {
	if oid == "" || isZeroOID(oid) {
		return nil, true, nil
	}
	if t, ok := b.gitBlobs[oid]; ok {
		return t.lines, t.text, nil
	}
	var data []byte
	err := repo.ReadBlobs(b.ctx, []string{oid}, func(_ string, d []byte) error {
		data = d
		return nil
	})
	if errors.Is(err, gitx.ErrBudget) && b.ctx.Err() == nil {
		// Too large for a reader with a budget: like a binary file,
		// it has no lines to compare.
		b.gitBlobs[oid] = gitBlob{}
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	t := gitBlob{text: !difftext.IsBinary(data)}
	if t.text {
		t.lines = difftext.Lines(data)
	}
	b.gitBlobs[oid] = t
	return t.lines, t.text, nil
}

type gitBlob struct {
	lines []string
	text  bool
}

func isZeroOID(s string) bool {
	for _, c := range s {
		if c != '0' {
			return false
		}
	}
	return true
}

func isTextMode(mode string) bool {
	return mode == gitx.ModeFile || mode == gitx.ModeExecutable
}

// correspond compares a source change with a rewriting commit's change,
// path by path, and maps the lines the rewriting commit inserted to the
// source tip's. Strict, every path and every change must correspond;
// else (an alias) the paths both changed are paired, and per path each
// change with the one change it corresponds to, in any order. ok is
// false when they don't correspond (strict) or nothing maps (partial).
func (b *blamer) correspond(repo *gitx.Repo, src, dst []gitx.TreeChange, strict bool) (map[string]lineMap, bool, error) {
	bySrc := map[string]gitx.TreeChange{}
	for _, c := range src {
		bySrc[c.Path] = c
	}
	if strict && len(src) != len(dst) {
		return nil, false, nil
	}
	out := map[string]lineMap{}
	for _, d := range dst {
		s, found := bySrc[d.Path]
		if !found {
			if strict {
				return nil, false, nil
			}
			continue
		}
		if strict && (s.OldMode != d.OldMode || s.NewMode != d.NewMode) || !strict && s.NewMode != d.NewMode {
			if strict {
				return nil, false, nil
			}
			continue
		}
		m, fine, err := b.correspondPath(repo, s, d, strict)
		if err != nil {
			return nil, false, err
		}
		if !fine {
			if strict {
				return nil, false, nil
			}
			continue
		}
		if len(m) > 0 {
			out[d.Path] = m
		}
	}
	if !strict && len(out) == 0 {
		return nil, false, nil
	}
	return out, true, nil
}

// correspondPath compares one path's changes. Same blobs on both sides
// correspond line for line; otherwise both sides must be text files
// (or absent), compared change by change.
func (b *blamer) correspondPath(repo *gitx.Repo, s, d gitx.TreeChange, strict bool) (lineMap, bool, error) {
	if s.OldOID == d.OldOID && s.NewOID == d.NewOID {
		// The same change: its inserted lines map to themselves (none
		// for a change of mode only, or of a file that isn't text).
		m := lineMap{}
		if d.OldOID != d.NewOID && isTextMode(d.NewMode) && !isZeroOID(d.NewOID) &&
			(isZeroOID(d.OldOID) || isTextMode(d.OldMode)) {
			old, ot, err := b.gitText(repo, d.OldOID)
			if err != nil {
				return nil, false, err
			}
			nw, nt, err := b.gitText(repo, d.NewOID)
			if err != nil {
				return nil, false, err
			}
			if ot && nt {
				for _, h := range lineHunks(old, nw) {
					for j := range h.ins {
						m[h.at+j] = h.at + j
					}
				}
			}
		}
		return m, true, nil
	}
	for _, c := range []gitx.TreeChange{s, d} {
		if !isZeroOID(c.OldOID) && !isTextMode(c.OldMode) || !isZeroOID(c.NewOID) && !isTextMode(c.NewMode) {
			return nil, false, nil
		}
	}
	var hunks [2][]lineHunk
	sameOld := s.OldOID == d.OldOID
	for i, c := range []gitx.TreeChange{s, d} {
		old, ot, err := b.gitText(repo, c.OldOID)
		if err != nil {
			return nil, false, err
		}
		nw, nt, err := b.gitText(repo, c.NewOID)
		if err != nil {
			return nil, false, err
		}
		if !ot || !nt {
			return nil, false, nil
		}
		hunks[i] = lineHunks(old, nw)
		if !sameOld {
			// Each change must be placed unambiguously: strict, or the
			// path doesn't correspond; partial, or the change pairs with
			// none.
			for j, h := range hunks[i] {
				if !occursOnce(old, h.window()) {
					if strict {
						return nil, false, nil
					}
					hunks[i][j].ambiguous = true
				}
			}
		}
	}
	sh, dh := hunks[0], hunks[1]
	same := func(x, y lineHunk) bool {
		return !x.ambiguous && !y.ambiguous && x.same(y) && (!sameOld || x.from == y.from)
	}
	m := lineMap{}
	pair := func(x, y lineHunk) {
		for j := range y.ins {
			m[y.at+j] = x.at + j
		}
	}
	if strict {
		if len(sh) != len(dh) {
			return nil, false, nil
		}
		for i := range sh {
			if !same(sh[i], dh[i]) {
				return nil, false, nil
			}
			pair(sh[i], dh[i])
		}
		return m, true, nil
	}
	// Each change paired with the one change it corresponds to, in any
	// order.
	for _, y := range dh {
		var match []lineHunk
		for _, x := range sh {
			if same(x, y) {
				match = append(match, x)
			}
		}
		if len(match) == 1 {
			pair(match[0], y)
		}
	}
	return m, len(m) > 0, nil
}

// rewriteSource is a verified source of a rewriting commit: the source
// tip, and per path the lines that map to it.
type rewriteSource struct {
	tip   string
	lines map[string]lineMap
}

// rewriteFinder holds, for one blame run, what inference needs once:
// the indexed commits the repository holds, with their parents and
// committer times.
type rewriteFinder struct {
	held   map[string]gitx.CommitMeta
	oldest time.Time
}

func (b *blamer) finder() (*rewriteFinder, error) {
	if b.rf != nil {
		return b.rf, nil
	}
	rf := &rewriteFinder{held: map[string]gitx.CommitMeta{}}
	// Candidates are commits some worktree recorded as its own: a
	// commit only ever seen brought leads to no edit.
	var ids []string
	if b.idx != nil {
		for c, ents := range b.idx.Commits {
			if slices.ContainsFunc(ents, func(e CommitEntry) bool { return !e.Brought }) {
				ids = append(ids, c)
			}
		}
		slices.Sort(ids)
	}
	if len(ids) > 0 {
		held, err := b.repo.CommitInfo(b.ctx, ids)
		if err != nil {
			return nil, err
		}
		rf.held = held
	}
	for _, m := range rf.held {
		if rf.oldest.IsZero() || m.CommitTime.Before(rf.oldest) {
			rf.oldest = m.CommitTime
		}
	}
	b.rf = rf
	return rf, nil
}

// anyBefore reports whether a held commit's committer time is at or
// before t.
func (rf *rewriteFinder) anyBefore(t time.Time) bool {
	return !rf.oldest.IsZero() && !rf.oldest.After(t)
}

func samePaths(a, b []gitx.TreeChange) bool {
	if len(a) != len(b) {
		return false
	}
	m := map[string]gitx.TreeChange{}
	for _, c := range a {
		m[c.Path] = c
	}
	for _, c := range b {
		o, ok := m[c.Path]
		if !ok || o.OldMode != c.OldMode || o.NewMode != c.NewMode {
			return false
		}
	}
	return true
}

// rewrites finds the verified sources of commit c: indexed commits the
// repository holds that c rewrote by a rebase or cherry-pick (base: the
// source's first parent) or a squash (base: the only merge base of the
// source and c's parent). It stores nothing; the result is memoized per
// run.
func (b *blamer) rewrites(c string) ([]rewriteSource, error) {
	if srcs, ok := b.rewritten[c]; ok {
		return srcs, nil
	}
	srcs, err := b.findRewrites(c)
	if errors.Is(err, gitx.ErrBudget) && b.ctx.Err() == nil {
		// A reader with a budget (the web UI) doesn't read what
		// finding out would take: the commit isn't followed.
		b.warn("commit %s wasn't followed to the commits it may have rewritten: that would read more of the repository than a page may", shortCommit(c))
		srcs, err = nil, nil
	}
	if err != nil {
		return nil, err
	}
	b.rewritten[c] = srcs
	return srcs, nil
}

func (b *blamer) findRewrites(c string) ([]rewriteSource, error) {
	ctx, repo := b.ctx, b.repo
	rf, err := b.finder()
	if err != nil || len(rf.held) == 0 {
		return nil, err
	}
	if t, ok := b.commitTimes[c]; ok && !rf.anyBefore(t.Add(rewriteSlack)) {
		// Older than every recorded commit: no source to look for.
		return nil, nil
	}
	info, err := repo.CommitInfo(ctx, []string{c})
	if err != nil {
		return nil, err
	}
	cm, ok := info[c]
	if !ok || len(cm.Parents) != 1 {
		return nil, nil
	}
	parent := cm.Parents[0]
	var cands []string
	for t, tm := range rf.held {
		if t != c && !tm.CommitTime.After(cm.CommitTime.Add(rewriteSlack)) {
			cands = append(cands, t)
		}
	}
	if len(cands) == 0 {
		return nil, nil
	}
	slices.Sort(cands)
	unique, more, err := repo.RevListAll(ctx, cands, []string{parent}, maxRewriteUnique)
	if err != nil {
		return nil, err
	}
	if more {
		b.warn("too many recorded commits outside the history of %s to look for the commits it rewrote", shortCommit(c))
		return nil, nil
	}
	parents := map[string][]string{}
	for _, u := range unique {
		parents[u.ID] = u.Parents
	}
	// A descendant of c holds c's change already: never its source.
	descends := map[string]bool{c: true}
	var isDescendant func(u string) bool
	isDescendant = func(u string) bool {
		if d, ok := descends[u]; ok {
			return d
		}
		descends[u] = false
		for _, p := range parents[u] {
			if isDescendant(p) {
				descends[u] = true
				break
			}
		}
		return descends[u]
	}
	cands = slices.DeleteFunc(cands, func(t string) bool { _, in := parents[t]; return !in || isDescendant(t) })
	if len(cands) == 0 {
		return nil, nil
	}
	toDiff := unique
	if _, in := parents[c]; !in {
		toDiff = append(slices.Clip(unique), gitx.Commit{ID: c, Parents: cm.Parents})
	}
	chs, err := repo.CommitChanges(ctx, toDiff)
	if err != nil {
		return nil, err
	}
	dst := chs[c]
	if len(dst) == 0 {
		return nil, nil
	}
	want := map[string]bool{}
	for _, d := range dst {
		want[d.Path] = true
	}
	// covers reports whether the commits of t's own history (outside
	// c's parent's) changed every path c changed.
	covers := func(t string) bool {
		left := maps.Clone(want)
		seen := map[string]bool{}
		stack := []string{t}
		for len(stack) > 0 && len(left) > 0 {
			u := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[u] {
				continue
			}
			seen[u] = true
			ps, in := parents[u]
			if !in {
				continue
			}
			for _, ch := range chs[u] {
				delete(left, ch.Path)
			}
			stack = append(stack, ps...)
		}
		return len(left) == 0
	}
	type pair struct {
		base, tip string
		changes   []gitx.TreeChange
	}
	// The shortlist: rebases of a commit that changed the same paths,
	// and squashes of a branch whose commits changed them all.
	var rebases, squashes []string
	for _, t := range cands {
		if ps := parents[t]; len(ps) == 1 && samePaths(chs[t], dst) {
			rebases = append(rebases, t)
		}
		if covers(t) {
			squashes = append(squashes, t)
		}
	}
	tips := map[string]bool{}
	for _, t := range slices.Concat(rebases, squashes) {
		tips[t] = true
	}
	if len(tips) > maxRewriteChecks {
		b.warn("more than %d candidate sources for %s: not following it", maxRewriteChecks, shortCommit(c))
		return nil, nil
	}
	var pairs []pair
	seen := map[[2]string]bool{}
	for _, t := range rebases {
		seen[[2]string{parents[t][0], t}] = true
		pairs = append(pairs, pair{parents[t][0], t, chs[t]})
	}
	for _, t := range squashes {
		bases, err := repo.MergeBases(ctx, t, parent)
		if err != nil {
			return nil, err
		}
		if len(bases) != 1 || seen[[2]string{bases[0], t}] {
			continue
		}
		seen[[2]string{bases[0], t}] = true
		diff, err := repo.TreeDiff(ctx, bases[0], t)
		if err != nil {
			return nil, err
		}
		if samePaths(diff, dst) {
			pairs = append(pairs, pair{bases[0], t, diff})
		}
	}
	var srcs []rewriteSource
	for _, p := range pairs {
		m, ok, err := b.correspond(repo, p.changes, dst, true)
		if err != nil {
			return nil, err
		}
		if ok {
			srcs = append(srcs, rewriteSource{tip: p.tip, lines: m})
		}
	}
	return srcs, nil
}
