package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fantashley/pair-tree/internal/difftext"
	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// Blame line statuses.
const (
	// BlameRecorded is a line an edit in PairDB wrote.
	BlameRecorded = "recorded"
	// BlameGitOnly is a line from before Pairtree's history: the commit
	// or working copy a worktree was recorded from, or a commit no sync
	// has matched to an edit.
	BlameGitOnly = "git-only"
	// BlameUnrecorded is a line on disk that no sync has recorded.
	BlameUnrecorded = "unrecorded"
)

// BlameOptions are blame's options.
type BlameOptions struct {
	// Revision blames the file as it is in this Git commit instead of on
	// disk.
	Revision string
	// Start and End limit the lines reported (from 1, inclusive); 0
	// means the first or the last line.
	Start, End int
	// Recorded leaves git-only lines without their commits: what a
	// reader that wants only recorded edits saves is a git blame.
	Recorded bool
}

// BlameResult is a file's lines and where each came from.
type BlameResult struct {
	// Path is the file's path in the checkout or repository.
	Path string `json:"path"`
	// Dir is the checkout or repository folder.
	Dir      string `json:"dir"`
	Checkout string `json:"checkout,omitempty"`
	// Worktree and Seq are the recorded state the file on disk was
	// compared with: the checkout's last sync.
	Worktree string `json:"worktree,omitempty"`
	Seq      int64  `json:"seq,omitempty"`
	// Revision is the commit blamed, with --revision.
	Revision string      `json:"revision,omitempty"`
	Lines    []BlameLine `json:"lines"`
	Warnings []string    `json:"warnings,omitempty"`
	// Read is, for BlameState, every worktree whose log the blame
	// read, with the number of records it had then: what a reader
	// that keeps the result must still find (the web UI's kept
	// blames).
	Read map[string]int64 `json:"-"`
}

// BlameLine is one line of a blamed file.
type BlameLine struct {
	Line   int    `json:"line"`
	Text   string `json:"text"`
	Status string `json:"status"`
	// Edit is the edit that wrote the line, for a recorded line.
	Edit *BlameEdit `json:"edit,omitempty"`
	// Commit is the Git commit git blame gives the line: for a git-only
	// line, where it comes from (none for a line of a working copy that
	// wasn't committed); with --revision, the commit that brought it.
	Commit *BlameCommit `json:"commit,omitempty"`
}

// BlameEdit is the edit a line comes from.
type BlameEdit struct {
	Worktree string `json:"worktree"`
	Seq      int64  `json:"seq"`
	// Path is the file the edit wrote, and Line the line's number
	// there.
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Op     string `json:"op"`
	Origin string `json:"origin"`
	Author Author `json:"author"`
	Thread string `json:"thread,omitempty"`
	// Event is the user message whose turn the edit was made in; none
	// for an edit made outside any turn.
	Event *int64    `json:"event,omitempty"`
	Time  time.Time `json:"time"`
	// Guest says Thread made it as a guest: the worktree isn't its own.
	Guest bool `json:"guest,omitempty"`
}

// BlameCommit is the Git commit of a line, as git blame gives it.
type BlameCommit struct {
	Commit  string    `json:"commit"`
	Path    string    `json:"path,omitempty"`
	Line    int       `json:"line,omitempty"`
	Author  string    `json:"author,omitempty"`
	Time    time.Time `json:"time,omitzero"`
	Summary string    `json:"summary,omitempty"`
	// Followed says the line's edit was found by following this commit
	// to a commit it rewrote (see docs/DESIGN.md, "Rewritten commits").
	Followed *BlameFollow `json:"followed,omitempty"`
}

// ErrBinary is returned for blame of a binary file.
var ErrBinary = errors.New("is a binary file")

// ErrSubmodule is returned for blame of a submodule's path.
var ErrSubmodule = errors.New("is a submodule, which has no lines to blame")

// lineOrigin is where lines come from: an edit, the start of a worktree
// whose history goes no further (git-only), a Git commit with no
// recorded match, or the disk (unrecorded). Lines share it.
type lineOrigin struct {
	status string
	// An edit, in worktree wt.
	wt   string
	edit *Edit
	// git-only from a worktree's start: wt, path and its content's hash.
	path, hash string
	// git-only from a commit with no recorded match (--revision).
	commit *BlameCommit
}

// lineAttr says where a line comes from: its origin, and its number
// (from 0) in the content that origin wrote.
type lineAttr struct {
	o    *lineOrigin
	line int
}

// fileBlame is a version of a file, line by line, with its attribution.
type fileBlame struct {
	hash  string
	lines []string
	attrs []lineAttr
}

type blameKey struct {
	wt   string
	seq  int64
	path string
	// nested: blamed while following a commit, where checkout edits
	// aren't followed again (see blamer.nested).
	nested bool
}

// blamer replays files' histories. It reads each worktree's log once.
type blamer struct {
	e       *Engine
	ctx     context.Context
	logs    map[string]*worktreeLog
	missing map[string]bool
	memo    map[blameKey]*fileBlame
	busy    map[blameKey]bool
	// lines holds versions read ahead of a walk, by hash, while need
	// counts the walks' steps still to apply each (nested walks add
	// theirs): content keeps a version only while some step needs it,
	// and gives it up at the last, so what the blamer holds stays within
	// its windows and the kept blames.
	lines    map[string][]string
	need     map[string]int
	starts   map[[3]string]*lineOrigin
	events   map[string][]Event
	entries  map[blameKey]*Entry
	warnings []string
	// recorded: git-only lines' commits aren't looked up.
	recorded bool

	// For --revision: the repository, the project's commit index and
	// aliases, and what following rewritten commits found.
	repo      *gitx.Repo
	idx       *CommitIndex
	aliases   map[string]*CommitAlias
	rf        *rewriteFinder
	rewritten map[string][]rewriteSource
	gitBlobs  map[string]gitBlob
	revs      map[[2]string][]revLine
	revBusy   map[[2]string]bool
	// cuts counts the commits placed at maxFollowDepth, where the
	// commits they rewrote weren't followed. A result whose placing met
	// none holds at any depth (revs, files); one that met one holds only
	// for its depth (revsAt, filesAt), so a shallower visit places it
	// again, following further.
	cuts    int
	revsAt  map[depthKey][]revLine
	filesAt map[depthKey]*commitFile
	files   map[[2]string]*commitFile
	// commitTimes are committer times git blame reported.
	commitTimes map[string]time.Time

	// nested counts the commits being followed (a commit record's
	// version replayed): there, a checkout edit's lines are git-only
	// with its commit rather than followed again. See docs/DESIGN.md,
	// "Agent blame", Checked-out commits.
	nested int
	// idxTried says the commit index and aliases were looked up (for a
	// disk blame, at the first checkout edit); project is the project
	// whose they are.
	idxTried bool
	project  string
	// memIndex makes the commit index in memory from the worktrees'
	// logs (memoryCommitIndex) instead of catching up the project's,
	// which writes: for BlameState.
	memIndex bool
	// maxBlob, if not 0, is the largest recorded version read (blob):
	// a history that holds a larger one is ErrTooLarge. For BlameState.
	maxBlob int
	// kept is the size of what memo holds (blameSize a version,
	// memoKeyBytes a key), held within keepBudget (memoBudget) by
	// keep; order is memo's keys, the least lately kept or used
	// first, and refs how many of them hold each version.
	kept, keepBudget int64
	order            []blameKey
	refs             map[*fileBlame]int
	// reads counts the recorded versions read (blob), for tests.
	reads atomic.Int64
}

// A walk through a file's versions keeps the blame of one in memoEvery
// of them, and of the last, for a later walk to start from: a fork's
// start, a merge's source or an undo's target partway is then a few
// versions from one kept. Everything kept (memo) stays within
// memoBudget bytes for the whole blame: when it doesn't fit, every
// other key is dropped, from the one least lately kept or used (a
// walk starting from a version uses it), so those left are still
// spread over the histories walked, further apart, and a later walk
// goes back that much further. The memoKeep versions kept or used last
// always stay, whatever their size: with versions so large that the
// budget holds one, a walk still leaves the version it started from
// beside the one it ended at, for the next walk between them. Nothing
// but time depends on what is kept. So what a blame holds doesn't
// grow with the length of the history or with how many of its states
// are asked for: the versions read ahead (prefetchWindow), those kept
// within the budget (or memoKeep of them), and the one each walk in
// progress is at.
const (
	memoEvery    = 32
	memoBudget   = 64 << 20
	memoKeep     = 2
	memoKeyBytes = 128
)

// keep remembers the blame of the version at key, within the budget.
func (b *blamer) keep(key blameKey, fb *fileBlame) {
	if _, ok := b.memo[key]; ok {
		b.used(key)
		return
	}
	b.memo[key] = fb
	b.order = append(b.order, key)
	b.kept += memoKeyBytes
	if fb != nil {
		if b.refs[fb] == 0 {
			b.kept += blameSize(fb)
		}
		b.refs[fb]++
	}
	for b.kept > b.keepBudget {
		// The keys of the memoKeep versions kept or used last stay:
		// versions, not keys, since a version may be under two (the
		// record that wrote it and a later state asked for).
		stay := len(b.order)
		last := make([]*fileBlame, 0, memoKeep+1)
		for stay > 0 {
			if v := b.memo[b.order[stay-1]]; v != nil && !slices.Contains(last, v) {
				if last = append(last, v); len(last) > memoKeep {
					break
				}
			}
			stay--
		}
		if stay == 0 {
			break
		}
		// Of the others, every other one goes, from the least
		// lately used.
		left := b.order[:0]
		for i, k := range b.order {
			if i%2 == 1 || i >= stay {
				left = append(left, k)
				continue
			}
			old := b.memo[k]
			delete(b.memo, k)
			b.kept -= memoKeyBytes
			if old != nil {
				if b.refs[old]--; b.refs[old] == 0 {
					delete(b.refs, old)
					b.kept -= blameSize(old)
				}
			}
		}
		b.order = left
	}
}

// used marks a kept version as used just now: the last to be dropped.
func (b *blamer) used(key blameKey) {
	if i := slices.Index(b.order, key); i >= 0 && i != len(b.order)-1 {
		b.order = append(slices.Delete(b.order, i, i+1), key)
	}
}

// blameSize is about what a blamed version holds in memory: its text,
// and a line's header and attribution.
func blameSize(fb *fileBlame) int64 {
	if fb == nil {
		return 0
	}
	n := int64(len(fb.lines)) * 32
	for _, l := range fb.lines {
		n += int64(len(l))
	}
	return n
}

func (e *Engine) newBlamer(ctx context.Context) *blamer {
	return &blamer{
		e: e, ctx: ctx,
		logs: map[string]*worktreeLog{}, missing: map[string]bool{},
		memo: map[blameKey]*fileBlame{}, busy: map[blameKey]bool{}, keepBudget: memoBudget, refs: map[*fileBlame]int{},
		lines: map[string][]string{}, need: map[string]int{}, starts: map[[3]string]*lineOrigin{},
		events: map[string][]Event{}, entries: map[blameKey]*Entry{},
		rewritten: map[string][]rewriteSource{}, gitBlobs: map[string]gitBlob{},
		revs: map[[2]string][]revLine{}, revBusy: map[[2]string]bool{}, files: map[[2]string]*commitFile{},
		revsAt: map[depthKey][]revLine{}, filesAt: map[depthKey]*commitFile{},
		commitTimes: map[string]time.Time{},
	}
}

func (b *blamer) warn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if !slices.Contains(b.warnings, msg) {
		b.warnings = append(b.warnings, msg)
	}
}

// log returns a worktree's log, or nil for one that is gone.
func (b *blamer) log(wt string) (*worktreeLog, error) {
	if lg, ok := b.logs[wt]; ok {
		return lg, nil
	}
	if b.missing[wt] {
		return nil, nil
	}
	lg, err := b.e.readWorktreeLog(wt)
	if errors.Is(err, ErrNotFound) {
		b.missing[wt] = true
		b.warn("worktree %s is gone: lines from it are credited to the edits that took them", wt)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	b.logs[wt] = lg
	return lg, nil
}

// fileOf returns the file a checkout shows for the entry at path (a
// conflict's disk form there), or nil if it shows none with lines.
func fileOf(path string, ent *Entry) *Entry {
	if ent == nil {
		return nil
	}
	if ent.Type == TypeConflict {
		f, ok := DiskForm(path, *ent).Files[path]
		if !ok {
			return nil
		}
		ent = &f
	}
	if ent.Type != TypeFile && ent.Type != TypeSymlink {
		return nil
	}
	return ent
}

// content returns the lines of a file as a checkout shows the entry at
// path: a conflict in its disk form.
func (b *blamer) content(path string, ent *Entry) (string, []string, error) {
	ent = fileOf(path, ent)
	if ent == nil {
		return "", nil, nil
	}
	if l, ok := b.lines[ent.Hash]; ok {
		if b.need[ent.Hash] <= 0 {
			delete(b.lines, ent.Hash)
		}
		return ent.Hash, l, nil
	}
	data, err := b.blob(ent.Hash)
	if err != nil {
		return "", nil, err
	}
	l := difftext.Lines(data)
	if b.need[ent.Hash] > 0 {
		b.lines[ent.Hash] = l
	}
	return ent.Hash, l, nil
}

// prefetchMin is the fewest versions of a history worth reading ahead;
// prefetchWorkers the most read at once; prefetchWindow how many
// versions ahead of the one being applied are read.
const (
	prefetchMin     = 8
	prefetchWorkers = 8
	prefetchWindow  = 32
)

// prefetch reads the versions the records ahead (of lg, in the order
// they will be applied) wrote, several at a time, so that content
// finds them read: a file's history is walked one version after
// another, and reading them (inflating, checking the hash, splitting
// lines) is most of a long one's time. The caller hands it a window
// of the walk at a time (prefetchWindow), so a version the walk fails
// on is at most that far from the last one read. It reads nothing
// content wouldn't, and reports nothing: a version it can't read is
// left for content, which fails as it would have, and after the first
// failure it starts no other.
func (b *blamer) prefetch(lg *worktreeLog, ahead []int64) {
	var hashes []string
	seen := map[string]bool{}
	for _, seq := range ahead {
		ed := lg.recs[seq-1].edit
		f := fileOf(ed.Path, ed.After)
		if f == nil || seen[f.Hash] {
			continue
		}
		if _, ok := b.lines[f.Hash]; ok {
			continue
		}
		seen[f.Hash] = true
		hashes = append(hashes, f.Hash)
	}
	if len(hashes) < 2 {
		return
	}
	out := make([][]string, len(hashes))
	read := make([]bool, len(hashes))
	var next atomic.Int64
	var failed atomic.Bool
	var wg sync.WaitGroup
	for range min(prefetchWorkers, runtime.GOMAXPROCS(0), len(hashes)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !failed.Load() {
				i := int(next.Add(1)) - 1
				if i >= len(hashes) {
					return
				}
				data, err := b.blob(hashes[i])
				if err != nil {
					failed.Store(true)
					return
				}
				out[i], read[i] = difftext.Lines(data), true
			}
		}()
	}
	wg.Wait()
	for i, h := range hashes {
		if read[i] && b.need[h] > 0 {
			b.lines[h] = out[i]
		}
	}
}

// blob reads a recorded version: within maxBlob when that is set, and
// not once the blamer's context is done.
func (b *blamer) blob(hash string) ([]byte, error) {
	if err := b.ctx.Err(); err != nil {
		return nil, err
	}
	b.reads.Add(1)
	if b.maxBlob <= 0 {
		return b.e.s.GetBlob(hash)
	}
	data, err := b.e.s.GetBlobMax(hash, b.maxBlob)
	if errors.Is(err, store.ErrBlobTooLarge) {
		return nil, fmt.Errorf("%w: the file's history has a version over %d bytes", ErrTooLarge, b.maxBlob)
	}
	return data, err
}

// carry attributes the lines of a new version: a line that a source
// version has too (by a line diff, in order of preference) keeps its
// attribution there; the others come from o.
func carry(hash string, lines []string, o *lineOrigin, sources ...*fileBlame) *fileBlame {
	fb := &fileBlame{hash: hash, lines: lines, attrs: make([]lineAttr, len(lines))}
	done := make([]bool, len(lines))
	left := len(lines)
	for _, src := range sources {
		if src == nil || left == 0 {
			continue
		}
		if hash != "" && src.hash == hash && len(src.lines) == len(lines) {
			for i := range lines {
				if !done[i] {
					fb.attrs[i], done[i] = src.attrs[i], true
				}
			}
			left = 0
			break
		}
		ai, bi := 0, 0
		match := func(to int) {
			for ; bi < to; ai, bi = ai+1, bi+1 {
				if !done[bi] {
					fb.attrs[bi], done[bi] = src.attrs[ai], true
					left--
				}
			}
		}
		for _, c := range difftext.Diff(src.lines, lines) {
			match(c.I2)
			ai, bi = c.I1+c.Del, c.I2+c.Ins
		}
		match(len(lines))
	}
	for i := range lines {
		if !done[i] {
			fb.attrs[i] = lineAttr{o, i}
		}
	}
	return fb
}

// at returns the blame of path in worktree wt's state after record seq,
// or nil if the state has no file there.
func (b *blamer) at(wt string, seq int64, path string) (*fileBlame, error) {
	nested := b.nested > 0
	key := blameKey{wt, seq, path, nested}
	if fb, ok := b.memo[key]; ok {
		b.used(key)
		return fb, nil
	}
	if err := b.ctx.Err(); err != nil {
		return nil, err
	}
	if b.busy[key] {
		return nil, fmt.Errorf("worktree %s: the history of %s at %d leads back to itself", wt, path, seq)
	}
	b.busy[key] = true
	defer delete(b.busy, key)
	lg, err := b.log(wt)
	if err != nil || lg == nil {
		return nil, err
	}
	if seq < 0 || seq > int64(len(lg.recs)) {
		return nil, fmt.Errorf("worktree %s has no record %d", wt, seq)
	}
	// Walk back to where the file's history in this worktree starts,
	// following renames.
	cur := path
	var chain []int64
	var known *fileBlame // a version blamed before, where the walk stops
	created := false
	for i := seq; i >= 1; i-- {
		ed := lg.recs[i-1].edit
		if ed == nil {
			continue
		}
		if ed.Path == cur {
			if fb, ok := b.memo[blameKey{wt, i, cur, nested}]; ok && ed.Op != OpDelete {
				b.used(blameKey{wt, i, cur, nested})
				known, created = fb, true
				break
			}
			if ed.Op == OpDelete {
				if len(chain) == 0 {
					return nil, nil
				}
				created = true
				break
			}
			chain = append(chain, i)
			if ed.Op == OpRename {
				cur = ed.From
				continue
			}
			if ed.Before == nil {
				created = true
				break
			}
			continue
		}
		if ed.Op == OpRename && ed.From == cur {
			if len(chain) == 0 {
				return nil, nil
			}
			created = true
			break
		}
	}
	var fb *fileBlame
	if !created {
		ent, ok := lg.start[cur]
		if !ok && len(chain) == 0 {
			return nil, nil
		}
		if ok {
			if fb, err = b.startOf(lg, cur, &ent); err != nil {
				return nil, err
			}
		}
	}
	if known != nil {
		fb = known
	}
	if fb == nil {
		fb = &fileBlame{}
	}
	// chain is newest first and applied oldest first: the versions are
	// read ahead a window of the walk at a time, in that order. pending
	// counts, by hash, the versions of the window not applied yet (in
	// b.need too, given back however the walk ends).
	var ahead []int64
	pending := map[string]int{}
	defer func() {
		for h, n := range pending {
			b.needed(h, -n)
		}
	}()
	for j := len(chain) - 1; j >= 0; j-- {
		n := len(chain) - 1 - j
		if n%prefetchWindow == 0 {
			ahead = ahead[:0]
			for k := j; k >= 0 && k > j-prefetchWindow; k-- {
				ahead = append(ahead, chain[k])
				ed := lg.recs[chain[k]-1].edit
				if f := fileOf(ed.Path, ed.After); f != nil {
					pending[f.Hash]++
					b.needed(f.Hash, 1)
				}
			}
			if len(chain) >= prefetchMin {
				b.prefetch(lg, ahead)
			}
		}
		ed := lg.recs[chain[j]-1].edit
		if fb, err = b.apply(lg, chain[j], fb); err != nil {
			return nil, err
		}
		// This step is done with its version.
		if f := fileOf(ed.Path, ed.After); f != nil {
			if pending[f.Hash]--; pending[f.Hash] == 0 {
				delete(pending, f.Hash)
			}
			b.needed(f.Hash, -1)
		}
		if j == 0 || n%memoEvery == memoEvery-1 {
			b.keep(blameKey{wt, chain[j], ed.Path, nested}, fb)
		}
	}
	b.keep(key, fb)
	return fb, nil
}

// needed adds n to the steps still needing version h; at none, its
// lines aren't held for them.
func (b *blamer) needed(h string, n int) {
	if b.need[h] += n; b.need[h] <= 0 {
		delete(b.need, h)
		delete(b.lines, h)
	}
}

// startOf returns the blame of the file at path in a worktree's start:
// its parent's at the fork, or, for a worktree recorded from Git, lines
// git-only.
func (b *blamer) startOf(lg *worktreeLog, path string, ent *Entry) (*fileBlame, error) {
	// Its version is needed until its parent's blame is carried onto
	// it: a chain of forks that left the file alone shares one copy.
	if f := fileOf(path, ent); f != nil {
		b.needed(f.Hash, 1)
		defer b.needed(f.Hash, -1)
	}
	hash, lines, err := b.content(path, ent)
	if err != nil {
		return nil, err
	}
	var parent *fileBlame
	if f := lg.w.ForkOrigin; f != nil {
		if parent, err = b.at(f.Worktree, f.Seq, path); err != nil {
			return nil, err
		}
	}
	key := [3]string{lg.w.ID, path, hash}
	o := b.starts[key]
	if o == nil {
		o = &lineOrigin{status: BlameGitOnly, wt: lg.w.ID, path: path, hash: hash}
		b.starts[key] = o
	}
	return carry(hash, lines, o, parent), nil
}

// apply returns the blame of the file record seq wrote, from prev, the
// blame of the file it replaced.
func (b *blamer) apply(lg *worktreeLog, seq int64, prev *fileBlame) (*fileBlame, error) {
	ed := lg.recs[seq-1].edit
	hash, lines, err := b.content(ed.Path, ed.After)
	if err != nil {
		return nil, err
	}
	o := &lineOrigin{status: BlameRecorded, wt: lg.w.ID, edit: ed}
	if ed.Origin == OriginCheckout && ed.Commit != "" {
		if b.nested > 0 {
			o = &lineOrigin{status: BlameGitOnly, commit: &BlameCommit{Commit: ed.Commit, Path: ed.Path}}
			return carry(hash, lines, o, prev), nil
		}
		followed, err := b.checkoutLines(lg, ed, hash, lines)
		if err != nil {
			return nil, err
		}
		return carry(hash, lines, o, prev, followed), nil
	}
	if skipped := replayedUndo(lg, seq, ed); skipped != nil {
		// An undo that kept later changes: the version it replaced,
		// without the lines of what it skipped, holds them; then what
		// it restored.
		blames := []*fileBlame{unskipped(prev, lg.w.ID, skipped)}
		srcs := []StateRef{*ed.Src}
		for _, s := range ed.Undo {
			if ref := (StateRef{Worktree: lg.w.ID, Seq: s - 1}); s > 0 && !slices.Contains(srcs, ref) {
				srcs = append(srcs, ref)
			}
		}
		for _, src := range srcs {
			sfb, err := b.at(src.Worktree, src.Seq, ed.Path)
			if err != nil {
				return nil, err
			}
			blames = append(blames, sfb)
		}
		return carry(hash, lines, o, blames...), nil
	}
	srcs, prefer := b.sources(lg, seq, ed)
	blames := make([]*fileBlame, 0, len(srcs)+1)
	if !prefer {
		blames = append(blames, prev)
	}
	for _, src := range srcs {
		sfb, err := b.at(src.Worktree, src.Seq, ed.Path)
		if err != nil {
			return nil, err
		}
		blames = append(blames, sfb)
	}
	if prefer {
		blames = append(blames, prev)
	}
	return carry(hash, lines, o, blames...), nil
}

// replayedUndo returns the records the undo edit ed, record seq,
// skipped if it replayed later changes (docs/DESIGN.md, "Undoing guest
// edits"; undoReplay), else nil.
func replayedUndo(lg *worktreeLog, seq int64, ed *Edit) map[int64]bool {
	if ed.Origin != OriginRevert || len(ed.Undo) == 0 || ed.Src == nil || ed.After == nil || ed.Src.Worktree != lg.w.ID {
		return nil
	}
	touches := func(r *Edit, p string) bool { return r.Path == p || r.Op == OpRename && r.From == p }
	outstanding := func(s int64) bool { return slices.Contains(ed.Undo, s) }
	replay, skip, _ := undoReplay(lg, ed.Thread, ed.Path, ed.Src.Seq+1, seq, outstanding, touches)
	if len(replay) == 0 {
		return nil
	}
	for _, s := range ed.Undo {
		skip[s] = true
	}
	return skip
}

// unskipped returns fb with the lines credited to a record skipped (of
// worktree wt) masked, so they match nothing.
func unskipped(fb *fileBlame, wt string, skipped map[int64]bool) *fileBlame {
	if fb == nil {
		return nil
	}
	out := &fileBlame{lines: slices.Clone(fb.lines), attrs: fb.attrs}
	for i, a := range fb.attrs {
		if a.o != nil && a.o.wt == wt && a.o.edit != nil && skipped[a.o.edit.Seq] {
			out.lines[i] = fmt.Sprintf("\x00skipped %d", i)
		}
	}
	return out
}

// sources returns the states (at the edit's path) an edit took lines
// from, besides the version it replaced, and whether their lines take
// precedence over the ones the edit kept:
//
//   - a merge edit: the merge's source;
//   - a conflict a merge made: the merge's source;
//   - a revert's write: the state it restores (its src; for revert edits
//     recorded without one, the last earlier version of the file with
//     the same entry), so the lines it brings back are credited to the
//     edits that first wrote them (an undo edit that replayed later
//     changes is handled in apply: replayedUndo);
//   - an edit that resolves a conflict (at its path or a folder above
//     it): the conflict's sides, that is the version before the
//     conflict and, for a merge's conflict, the merge's source, so a
//     side the resolution keeps keeps its attribution; a side whose
//     file it took whole comes first, ahead of the conflict's disk form.
func (b *blamer) sources(lg *worktreeLog, seq int64, ed *Edit) ([]StateRef, bool) {
	switch ed.Origin {
	case OriginMerge:
		if ed.Src != nil {
			return []StateRef{*ed.Src}, false
		}
	case OriginConflict:
		if src, ok := lg.mergeSrc[ed.Batch]; ok {
			return []StateRef{src}, false
		}
	case OriginRevert:
		if ed.After == nil {
			return nil, false
		}
		if ed.Src != nil {
			return []StateRef{*ed.Src}, true
		}
		for i := seq - 1; i >= 1; i-- {
			if e := lg.recs[i-1].edit; e != nil && e.Path == ed.Path && e.After.Equal(ed.After) {
				return []StateRef{{Worktree: lg.w.ID, Seq: i}}, true
			}
		}
		if ent, ok := lg.start[ed.Path]; ok && (&ent).Equal(ed.After) {
			return []StateRef{{Worktree: lg.w.ID, Seq: 0}}, true
		}
	case OriginResolve:
		c, conflict := lg.resolved(seq, ed)
		if conflict == nil {
			return nil, false
		}
		sides, _, _, err := b.conflictSides(lg.w.ID, seq-1, c, conflict, 0)
		if err != nil {
			b.warn("finding the sides of the conflict at %s: %v", c, err)
		}
		// A resolution that took one side whole (--ours, --theirs, or
		// the same entry) keeps that side's attribution first. Sides
		// are matched by their entry at the path, not by content alone,
		// so a file and a symlink with the same bytes are told apart.
		if ed.After == nil || ed.After.Type != TypeFile && ed.After.Type != TypeSymlink {
			return sides, false
		}
		for i, side := range sides {
			ent, err := b.entryAt(side, ed.Path)
			if err != nil {
				b.warn("reading the side of the conflict at %s: %v", c, err)
				continue
			}
			if ent != nil && ent.Type == ed.After.Type && ent.Mode == ed.After.Mode && ent.Hash == ed.After.Hash {
				taken := append([]StateRef{side}, sides[:i]...)
				return append(taken, sides[i+1:]...), true
			}
		}
		return sides, false
	}
	return nil, false
}

// entryAt returns the entry at path in the state ref, nil if it has none
// (or its worktree is gone): as a replay would find it, since an edit
// changes only the entry at its path and a rename's source, from the
// last such edit before the state, else from the worktree's start.
func (b *blamer) entryAt(ref StateRef, path string) (*Entry, error) {
	key := blameKey{ref.Worktree, ref.Seq, path, false}
	if ent, ok := b.entries[key]; ok {
		return ent, nil
	}
	lg, err := b.log(ref.Worktree)
	if err != nil || lg == nil {
		return nil, err
	}
	if ref.Seq < 0 || ref.Seq > int64(len(lg.recs)) {
		return nil, fmt.Errorf("worktree %s has no record %d", ref.Worktree, ref.Seq)
	}
	ent := entryAt(lg.start, path)
	for i := ref.Seq; i >= 1; i-- {
		ed := lg.recs[i-1].edit
		if ed == nil {
			continue
		}
		if ed.Path == path {
			ent = ed.After
			if ed.Op == OpDelete {
				ent = nil
			}
			break
		}
		if ed.Op == OpRename && ed.From == path {
			ent = nil
			break
		}
	}
	b.entries[key] = ent
	return ent, nil
}

// resolved returns the conflict a resolving edit resolves: the conflict
// entry an edit of its batch replaced at its path or a folder above it.
func (lg *worktreeLog) resolved(seq int64, ed *Edit) (string, *Entry) {
	under := func(c string) bool { return c == ed.Path || strings.HasPrefix(ed.Path, c+"/") }
	for _, dir := range []int64{-1, 1} {
		for i := seq; i >= 1 && i <= int64(len(lg.recs)); i += dir {
			e := lg.recs[i-1].edit
			if e == nil || e.Batch != ed.Batch {
				break
			}
			if e.Before != nil && e.Before.Type == TypeConflict && under(e.Path) {
				return e.Path, e.Before
			}
		}
	}
	return "", nil
}

// maxConflictHops bounds how far conflictSides follows a conflict
// through forks and reverts.
const maxConflictHops = 64

// conflictSides returns the states holding the sides of the conflict ent
// at path c in worktree wt's state after record seq, and the edit that
// made it (in worktree creatorWt): the state before that edit's batch
// (a sync that folds a prefix collision deletes the subtree first), and,
// for a merge's conflict, the merge's source. A conflict a revert
// restored is followed to the state the revert restored, and one a fork
// copied into its start to the parent.
func (b *blamer) conflictSides(wt string, seq int64, c string, ent *Entry, hops int) (sides []StateRef, creatorWt string, creator *Edit, err error) {
	if hops > maxConflictHops {
		return nil, "", nil, fmt.Errorf("the conflict at %s leads through more than %d forks and reverts", c, maxConflictHops)
	}
	lg, err := b.log(wt)
	if err != nil || lg == nil {
		return nil, "", nil, err
	}
	for i := min(seq, int64(len(lg.recs))); i >= 1; i-- {
		e := lg.recs[i-1].edit
		if e == nil || e.Path != c || !e.After.Equal(ent) {
			continue
		}
		if e.Origin == OriginRevert && e.Src != nil {
			return b.conflictSides(e.Src.Worktree, e.Src.Seq, c, ent, hops+1)
		}
		first := i
		for first > 1 && lg.recs[first-2].edit != nil && lg.recs[first-2].edit.Batch == e.Batch {
			first--
		}
		sides = []StateRef{{Worktree: wt, Seq: first - 1}}
		if src, ok := lg.mergeSrc[e.Batch]; ok {
			sides = append(sides, src)
		}
		return sides, wt, e, nil
	}
	if st, ok := lg.start[c]; ok && (&st).Equal(ent) && lg.w.ForkOrigin != nil {
		return b.conflictSides(lg.w.ForkOrigin.Worktree, lg.w.ForkOrigin.Seq, c, ent, hops+1)
	}
	return nil, "", nil, nil
}

// conflictFile blames a file a conflict's disk form wrote below the
// conflict (a side's subtree): its lines come from the conflict's sides,
// else from the conflict edit.
func (b *blamer) conflictFile(wt string, seq int64, c string, conflict *Entry, path string, ent *Entry) (*fileBlame, error) {
	hash, lines, err := b.content(path, ent)
	if err != nil {
		return nil, err
	}
	sides, cwt, creator, err := b.conflictSides(wt, seq, c, conflict, 0)
	if err != nil || creator == nil {
		return nil, err
	}
	var blames []*fileBlame
	for _, src := range sides {
		sfb, err := b.at(src.Worktree, src.Seq, path)
		if err != nil {
			return nil, err
		}
		blames = append(blames, sfb)
	}
	return carry(hash, lines, &lineOrigin{status: BlameRecorded, wt: cwt, edit: creator}, blames...), nil
}

// event returns the user message whose turn edit ed, record ed.Seq of
// worktree wt, was made in, if any. An edit that records its turn
// (Edit.Event) says; for an older one, it is derived from the thread's
// events: the last user message recorded before the edit (its heads for
// wt below ed.Seq), unless an agent message or a revert, which end a
// turn, or the worktree's detach or attach came after it and before the
// edit. A revert's own edits are made
// outside any turn.
func (b *blamer) event(ed *Edit, wt string) *int64 {
	thread, seq := ed.Thread, ed.Seq
	if thread == "" {
		return nil
	}
	if ed.Event != nil {
		if *ed.Event <= 0 {
			return nil
		}
		n := *ed.Event
		return &n
	}
	if ed.Origin == OriginRevert {
		// A revert closes the turn before it writes.
		return nil
	}
	evs, ok := b.events[thread]
	if !ok {
		var err error
		if evs, err = b.e.Events(thread); err != nil && !errors.Is(err, ErrNotFound) {
			b.warn("reading the events of %s: %v", thread, err)
		}
		b.events[thread] = evs
	}
	return derivedEvent(evs, wt, seq)
}

// derivedEvent is the turn of record seq of worktree wt, for an edit
// that doesn't record its own, from its thread's events evs: see
// blamer.event.
func derivedEvent(evs []Event, wt string, seq int64) *int64 {
	var at *int64
	for i := range evs {
		ev := &evs[i]
		var h int64
		switch ev.Kind {
		case EventMessage, EventRevert:
			var ok bool
			if h, ok = ev.Heads[wt]; !ok {
				continue
			}
		case EventAttach, EventDetach:
			if ev.Worktree != wt || ev.Head == nil {
				continue
			}
			h = *ev.Head
		default:
			continue
		}
		if h >= seq {
			break
		}
		switch {
		case ev.Kind != EventMessage, ev.Role == RoleAgent:
			// A turn doesn't carry across a reply, a revert, or the
			// thread losing or gaining the worktree.
			at = nil
		case ev.Role == RoleUser:
			n := ev.Seq
			at = &n
		}
	}
	return at
}

// Blame attributes each line of file (a path, absolute or relative to
// the current folder) to the edit that last wrote it. See
// docs/DESIGN.md, "Agent blame".
func (e *Engine) Blame(ctx context.Context, file string, opts BlameOptions) (*BlameResult, error) {
	if opts.Start < 0 || opts.End < 0 || opts.End > 0 && opts.End < opts.Start {
		return nil, fmt.Errorf("bad line range %d,%d", opts.Start, opts.End)
	}
	// Blame reads blobs: the guard keeps gc from deleting one meanwhile.
	guard, err := e.s.Lock(ctx)
	if err != nil {
		return nil, err
	}
	defer guard.Release()
	b := e.newBlamer(ctx)
	var res *BlameResult
	var attrs []lineAttr
	var repo *gitx.Repo
	if opts.Revision != "" {
		res, attrs, repo, err = b.revision(file, opts.Revision)
	} else {
		var full string
		if full, err = resolvePath(file); err == nil {
			res, attrs, repo, err = b.disk(full)
		}
	}
	if err != nil {
		return nil, err
	}
	n := len(res.Lines)
	first, last := 1, n
	if opts.Start > 0 {
		first = opts.Start
	}
	if opts.End > 0 && opts.End < last {
		last = opts.End
	}
	if first > max(n, 1) || n == 0 && opts.Start > 0 {
		return nil, fmt.Errorf("%s has only %d lines", res.Path, n)
	}
	res.Lines = res.Lines[first-1 : max(last, first-1)]
	attrs = attrs[first-1 : max(last, first-1)]
	b.recorded = opts.Recorded
	if err := b.finish(res, attrs, repo); err != nil {
		return nil, err
	}
	res.Warnings = append(res.Warnings, b.warnings...)
	return res, nil
}

// resolvePath returns file as an absolute path whose nearest existing
// folder has its symbolic links resolved.
func resolvePath(file string) (string, error) {
	abs, err := filepath.Abs(file)
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(abs)
	for {
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			break
		}
		up := filepath.Dir(dir)
		if up == dir {
			return "", fmt.Errorf("%s: no folder of it exists", file)
		}
		dir = up
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	rest, err := filepath.Rel(dir, abs)
	if err != nil {
		return "", err
	}
	return filepath.Join(real, rest), nil
}

// revisionTarget finds the repository and the path in it that a
// --revision blame names. The path may be gone from disk, or be a
// symlink or a nested repository now, so it is taken lexically: in the
// repository of the current folder when it is below that, else in the
// repository of the folder lexicalDir finds.
func revisionTarget(ctx context.Context, file string) (top, rel string, err error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", "", err
	}
	real, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return "", "", err
	}
	full := filepath.Clean(file)
	if !filepath.IsAbs(full) {
		full = filepath.Join(real, full)
	} else if r, err := filepath.Rel(cwd, full); err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		full = filepath.Join(real, r)
	}
	if t, err := gitx.TopLevel(ctx, real); err == nil {
		if r, err := relPath(t, full); err == nil {
			return t, r, nil
		}
	}
	dir := lexicalDir(full)
	if top, err = gitx.TopLevel(ctx, dir); err != nil {
		return "", "", err
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", "", err
	}
	rest, err := filepath.Rel(dir, full)
	if err != nil {
		return "", "", err
	}
	rel, err = relPath(top, filepath.Join(realDir, rest))
	return top, rel, err
}

// lexicalDir returns the deepest folder above full reached from the
// root through folders only: a symbolic link is followed only outside a
// repository (a link to the project from elsewhere), never below a
// folder holding .git, so the rest of the path stays lexical.
func lexicalDir(full string) string {
	vol := filepath.VolumeName(full)
	dir := vol + string(filepath.Separator)
	inRepo := false
	parts := strings.Split(strings.TrimPrefix(filepath.Dir(full)[len(vol):], string(filepath.Separator)), string(filepath.Separator))
	for _, part := range parts {
		if part == "" {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			inRepo = true
		}
		next := filepath.Join(dir, part)
		fi, err := os.Lstat(next)
		if err != nil {
			break
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			if inRepo {
				break
			}
			if fi, err = os.Stat(next); err != nil {
				break
			}
		}
		if !fi.IsDir() {
			break
		}
		dir = next
	}
	return dir
}

// relPath returns full's path below top, slash-separated, if it is a
// path a worktree can record.
func relPath(top, full string) (string, error) {
	rel, err := filepath.Rel(top, full)
	if err != nil {
		return "", err
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s is not a file in %s", full, top)
	}
	rel = filepath.ToSlash(rel)
	if err := CheckPath(rel); err != nil {
		return "", err
	}
	if IsJJ(rel) {
		return "", fmt.Errorf("%s is in jj's .jj folder, which Pairtree doesn't record", rel)
	}
	if IsGenerated(rel) {
		return "", fmt.Errorf("%s is in a folder Pairtree generates, which it doesn't record", rel)
	}
	return rel, nil
}

// readDisk reads a file as a sync records it: a symlink's target, or a
// regular file's bytes.
func readDisk(full string) ([]byte, error) {
	fi, err := os.Lstat(full)
	if err != nil {
		return nil, err
	}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		t, err := os.Readlink(full)
		return []byte(t), err
	case fi.Mode().IsRegular():
		return os.ReadFile(full)
	}
	return nil, fmt.Errorf("%s is not a file", full)
}

// disk blames the file on disk in a checkout: its last sync's state,
// replayed, then the lines no sync has recorded.
func (b *blamer) disk(full string) (*BlameResult, []lineAttr, *gitx.Repo, error) {
	w, ref, err := b.e.FindCheckout(filepath.Dir(full))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%w; --revision blames a commit in any folder of a project", err)
	}
	co, err := b.e.Checkout(ref.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	rel, err := relPath(co.Path, full)
	if err != nil {
		return nil, nil, nil, err
	}
	if ent, ok := co.Synced.View()[rel]; ok && ent.Type == TypeGitlink {
		return nil, nil, nil, fmt.Errorf("%s %w", rel, ErrSubmodule)
	}
	data, err := readDisk(full)
	if err != nil {
		return nil, nil, nil, err
	}
	if difftext.IsBinary(data) {
		return nil, nil, nil, fmt.Errorf("%s %w", rel, ErrBinary)
	}
	res := &BlameResult{Path: rel, Dir: co.Path, Checkout: co.ID, Worktree: w.ID, Seq: co.Synced.Seq}
	// The checkout's repository: for git-only lines' commits, and for
	// following checkout edits' commits.
	repo, err := gitx.Open(b.ctx, co.Path)
	if err != nil {
		b.warn("%v", err)
		repo = nil
	}
	b.repo, b.project = repo, w.Project
	if co.Pending != nil {
		b.warn("checkout %s has an unfinished sync: `pair-tree sync` finishes it", co.ID)
	}
	// What the last sync left on disk: a file it didn't write there is
	// unrecorded, whatever the worktree has.
	var rec *fileBlame
	if ent, ok := co.Synced.View()[rel]; ok {
		if d, ok := co.Synced.Disk[rel]; ok && d.Conflict != rel {
			c := co.Synced.Manifest[d.Conflict]
			rec, err = b.conflictFile(w.ID, co.Synced.Seq, d.Conflict, &c, rel, &ent)
		} else {
			rec, err = b.at(w.ID, co.Synced.Seq, rel)
		}
		if err != nil {
			return nil, nil, nil, err
		}
	}
	lines := difftext.Lines(data)
	fb := carry(store.HashBytes(data), lines, &lineOrigin{status: BlameUnrecorded}, rec)
	res.Lines = make([]BlameLine, len(lines))
	for i, l := range lines {
		res.Lines[i] = BlameLine{Line: i + 1, Text: strings.TrimSuffix(l, "\n")}
	}
	return res, fb.attrs, repo, nil
}

// projectOfRepo returns the project of the repository at top: its
// checkout's worktree's, if top is a checkout (with them), else the one
// its identity names, as worktree create finds it.
func (e *Engine) projectOfRepo(ctx context.Context, top string, repo *gitx.Repo) (string, *Worktree, *CheckoutRef, error) {
	if w, ref, err := e.FindCheckout(top); err == nil && ref.Path == top {
		return w.Project, w, ref, nil
	}
	look, _, err := e.folderLookup(ctx, repo)
	if err != nil {
		return "", nil, nil, err
	}
	id, _, _, err := look.choose("")
	if err != nil {
		return "", nil, nil, err
	}
	return id, nil, nil, nil
}

// revision blames the file as it is in a commit: git blame says which
// commit each line comes from; a commit a sync recorded, with an edit
// that wrote the file's content there, gives the line's edit.
func (b *blamer) revision(file, rev string) (*BlameResult, []lineAttr, *gitx.Repo, error) {
	ctx := b.ctx
	top, rel, err := revisionTarget(ctx, file)
	if err != nil {
		return nil, nil, nil, err
	}
	repo, err := gitx.Open(ctx, top)
	if err != nil {
		return nil, nil, nil, err
	}
	commit, err := repo.ResolveCommit(ctx, rev)
	if err != nil {
		return nil, nil, nil, err
	}
	res := &BlameResult{Path: rel, Dir: top, Revision: commit}
	project, w, ref, err := b.e.projectOfRepo(ctx, top, repo)
	if err != nil {
		return nil, nil, nil, err
	}
	if w != nil {
		res.Checkout, res.Worktree = ref.ID, w.ID
	}
	ent, err := repo.FileAt(ctx, commit, rel)
	if err != nil {
		return nil, nil, nil, err
	}
	if ent == nil {
		return nil, nil, nil, fmt.Errorf("%s is not a file in %s", rel, shortCommit(commit))
	}
	if ent.Mode == gitx.ModeGitlink {
		return nil, nil, nil, fmt.Errorf("%s %w", rel, ErrSubmodule)
	}
	if _, err := b.e.Project(project); err == nil {
		if b.idx, err = b.e.CommitIndex(ctx, project); err != nil {
			return nil, nil, nil, err
		}
		b.warnings = append(b.warnings, b.idx.Warnings...)
		if b.aliases, err = b.e.liveAliases(project); err != nil {
			return nil, nil, nil, err
		}
	} else if !errors.Is(err, ErrNotFound) {
		return nil, nil, nil, err
	}
	b.repo, b.idxTried, b.project = repo, true, project
	attrs, err := b.revisionLines(res, ent.OID)
	if err != nil {
		return nil, nil, nil, err
	}
	return res, attrs, repo, nil
}

// revisionLines fills res.Lines with the lines of the blob oid, the
// file res.Path of commit res.Revision, and returns where each comes
// from. The blamer's repository, commit index and aliases are set.
func (b *blamer) revisionLines(res *BlameResult, oid string) ([]lineAttr, error) {
	var data []byte
	if err := b.repo.ReadBlobs(b.ctx, []string{oid}, func(_ string, d []byte) error {
		data = d
		return nil
	}); err != nil {
		return nil, err
	}
	if difftext.IsBinary(data) {
		return nil, fmt.Errorf("%s %w", res.Path, ErrBinary)
	}
	lines := difftext.Lines(data)
	rl, err := b.revLines(res.Revision, res.Path, 0)
	if err != nil {
		return nil, err
	}
	if len(rl) != len(lines) {
		return nil, fmt.Errorf("git blame gave %d lines for %s, which has %d", len(rl), res.Path, len(lines))
	}
	res.Lines = make([]BlameLine, len(lines))
	attrs := make([]lineAttr, len(lines))
	for i, l := range rl {
		res.Lines[i] = BlameLine{Line: i + 1, Text: strings.TrimSuffix(lines[i], "\n"), Commit: l.commit}
		if l.follow != nil && l.commit != nil {
			c := *l.commit
			c.Followed = l.follow
			res.Lines[i].Commit = &c
		}
		attrs[i] = l.attr
	}
	return attrs, nil
}

// revLine is a line of a commit's file: where it comes from, the commit
// git blame gives it, and the commit it was followed to, if any.
type revLine struct {
	attr   lineAttr
	commit *BlameCommit
	follow *BlameFollow
}

// revLines blames path as commit has it: git blame says which commit
// each line comes from, and that commit's version of its file (see
// commitFile) which edit. Memoized; a commit already being blamed (a
// rewrite leading back to itself) gives nothing.
func (b *blamer) revLines(commit, path string, depth int) ([]revLine, error) {
	key := [2]string{commit, path}
	if rl, ok := b.revs[key]; ok {
		return rl, nil
	}
	if rl, ok := b.revsAt[depthKey{commit, path, depth}]; ok {
		b.cuts++ // its placing met a cut, which holds for the caller too
		return rl, nil
	}
	if b.revBusy[key] {
		return nil, nil
	}
	b.revBusy[key] = true
	defer delete(b.revBusy, key)
	cuts := b.cuts
	gb, err := b.repo.Blame(b.ctx, commit, path, nil)
	if err != nil {
		return nil, err
	}
	rl := make([]revLine, len(gb))
	for i, g := range gb {
		bc := &BlameCommit{Commit: g.Commit, Path: g.Path, Line: g.OrigLine, Author: g.Author, Time: g.AuthorTime, Summary: g.Summary}
		if g.Commit != "" {
			rl[i].commit = bc
			if !g.CommitTime.IsZero() {
				b.commitTimes[g.Commit] = g.CommitTime
			}
		}
		cf, err := b.commitFile(g.Commit, g.Path, depth)
		if err != nil {
			return nil, err
		}
		var a lineAttr
		var fol *BlameFollow
		if j := g.OrigLine - 1; cf != nil && j >= 0 && j < len(cf.attrs) {
			a, fol = cf.attrs[j], cf.follow[j]
		}
		switch {
		case a.o != nil && a.o.status != BlameGitOnly:
			rl[i].attr, rl[i].follow = a, fol
		case a.o != nil && a.o.commit == nil:
			// From before Pairtree's history: git blame's commit
			// says where it comes from.
			rl[i].attr = lineAttr{&lineOrigin{status: BlameGitOnly, commit: bc}, a.line}
		default:
			rl[i].attr = lineAttr{&lineOrigin{status: BlameGitOnly, commit: bc}, i}
		}
	}
	if b.cuts == cuts {
		b.revs[key] = rl
	} else {
		b.revsAt[depthKey{commit, path, depth}] = rl
	}
	return rl, nil
}

// depthKey is a commit's file at a follow depth.
type depthKey struct {
	commit, path string
	depth        int
}

// commitFile is a commit's file, line by line: where each line comes
// from (o nil: nowhere known), and the commit it was followed to.
type commitFile struct {
	attrs  []lineAttr
	follow []*BlameFollow
	// blocked marks lines inference decided can't be placed (its
	// sources disagree, or one doesn't lead to an edit): no fallback
	// places them.
	blocked []bool
}

// commitFile attributes the lines of path as commit has it, by the
// first rule that applies (docs/DESIGN.md, "Rewritten commits"): the
// commit's alias; its commit record's exact match for the path; the
// commits it rewrote, inferred; the version its commit record found
// nearest. It returns nil for a commit nothing places.
func (b *blamer) commitFile(commit, path string, depth int) (*commitFile, error) {
	if commit == "" {
		return nil, nil
	}
	key := [2]string{commit, path}
	if cf, ok := b.files[key]; ok {
		return cf, nil
	}
	if cf, ok := b.filesAt[depthKey{commit, path, depth}]; ok {
		b.cuts++ // its placing met a cut, which holds for the caller too
		return cf, nil
	}
	cuts := b.cuts
	cf, err := b.placeCommitFile(commit, path, depth)
	if err != nil {
		return nil, err
	}
	if b.cuts == cuts {
		b.files[key] = cf
	} else {
		b.filesAt[depthKey{commit, path, depth}] = cf
	}
	return cf, nil
}

func (b *blamer) placeCommitFile(commit, path string, depth int) (*commitFile, error) {
	if al := b.aliases[commit]; al != nil {
		return b.aliasFile(al, path)
	}
	fb, err := b.commitVersion(commit, path, true)
	if err != nil {
		return nil, err
	}
	if fb != nil {
		return &commitFile{attrs: fb.attrs, follow: make([]*BlameFollow, len(fb.attrs))}, nil
	}
	var cf *commitFile
	if b.idx != nil && depth >= maxFollowDepth {
		b.cuts++
	} else if b.idx != nil {
		if cf, err = b.inferredFile(commit, path, depth); err != nil {
			return nil, err
		}
	}
	if fb, err = b.commitVersion(commit, path, false); err != nil {
		return nil, err
	}
	if fb == nil {
		return cf, nil
	}
	if cf == nil {
		return &commitFile{attrs: fb.attrs, follow: make([]*BlameFollow, len(fb.attrs))}, nil
	}
	for i := range cf.attrs {
		if cf.attrs[i].o == nil && !cf.blocked[i] && i < len(fb.attrs) {
			cf.attrs[i] = fb.attrs[i]
		}
	}
	return cf, nil
}

// inferredFile maps the lines commit inserted at path through the
// verified sources it rewrote, each to the edit its source tip's line
// is credited to; a line whose sources disagree, or that one of them
// doesn't credit to an edit, is blocked.
func (b *blamer) inferredFile(commit, path string, depth int) (*commitFile, error) {
	srcs, err := b.rewrites(commit)
	if err != nil || len(srcs) == 0 {
		return nil, err
	}
	var cf *commitFile
	for _, src := range srcs {
		m := src.lines[path]
		if len(m) == 0 {
			continue
		}
		tl, err := b.revLines(src.tip, path, depth+1)
		if err != nil {
			return nil, err
		}
		if cf == nil {
			n := 0
			for d := range m {
				n = max(n, d+1)
			}
			te, err := b.repo.FileAt(b.ctx, commit, path)
			if err != nil {
				return nil, err
			}
			if te != nil {
				lines, _, err := b.gitText(b.repo, te.OID)
				if err != nil {
					return nil, err
				}
				n = max(n, len(lines))
			}
			cf = &commitFile{attrs: make([]lineAttr, n), follow: make([]*BlameFollow, n), blocked: make([]bool, n)}
		}
		for d, s := range m {
			if d < 0 || d >= len(cf.attrs) || cf.blocked[d] {
				continue
			}
			var a lineAttr
			if s >= 0 && s < len(tl) {
				a = tl[s].attr
			}
			if a.o == nil || a.o.edit == nil {
				cf.blocked[d] = true
				cf.attrs[d], cf.follow[d] = lineAttr{}, nil
				continue
			}
			if have := cf.attrs[d]; have.o != nil {
				if have.o.wt != a.o.wt || have.o.edit.Seq != a.o.edit.Seq || have.line != a.line {
					cf.blocked[d] = true
					cf.attrs[d], cf.follow[d] = lineAttr{}, nil
				}
				continue
			}
			fol := tl[s].follow
			if fol == nil {
				fol = &BlameFollow{Commit: src.tip, How: FollowInferred}
			}
			cf.attrs[d], cf.follow[d] = a, fol
		}
	}
	return cf, nil
}

// commitVersion blames path as commit has it, through the commit index:
// exact, replayed up to the edit a commit record matched with it; else
// the version the worktree had recorded when its sync saw the commit,
// diffed against the committed file. Lines it can't place are git-only
// with the commit. It returns nil for a commit no sync recorded (or,
// exact, matched with path).
func (b *blamer) commitVersion(commit, path string, exact bool) (*fileBlame, error) {
	idx, repo := b.idx, b.repo
	if idx == nil || commit == "" || len(idx.Commits[commit]) == 0 {
		return nil, nil
	}
	var rec *fileBlame
	for _, ent := range idx.Commits[commit] {
		seq, ok := ent.Paths[path]
		if !exact {
			seq, ok = ent.Seq, true
		}
		if !ok {
			continue
		}
		if ent.Brought {
			// Its state there is only what the move brought.
			continue
		}
		fb, err := b.atNested(ent.Worktree, seq, path)
		if err != nil {
			return nil, err
		}
		if fb != nil {
			rec = fb
			break
		}
	}
	if rec == nil {
		return nil, nil
	}
	te, err := repo.FileAt(b.ctx, commit, path)
	if err != nil || te == nil {
		return nil, err
	}
	var data []byte
	if err := repo.ReadBlobs(b.ctx, []string{te.OID}, func(_ string, d []byte) error {
		data = d
		return nil
	}); err != nil {
		return nil, err
	}
	o := &lineOrigin{status: BlameGitOnly, commit: &BlameCommit{Commit: commit, Path: path}}
	return carry(store.HashBytes(data), difftext.Lines(data), o, rec), nil
}

// finish fills in the lines' statuses, edits and the commits of git-only
// lines.
func (b *blamer) finish(res *BlameResult, attrs []lineAttr, repo *gitx.Repo) error {
	gitBlames := map[*lineOrigin][]gitx.BlameLine{}
	for i, a := range attrs {
		l := &res.Lines[i]
		o := a.o
		l.Status = o.status
		switch {
		case o.edit != nil:
			ed := o.edit
			l.Edit = &BlameEdit{Worktree: o.wt, Seq: ed.Seq, Path: ed.Path, Line: a.line + 1, Op: ed.Op, Origin: ed.Origin,
				Author: ed.Author, Thread: ed.Thread, Event: b.event(ed, o.wt), Time: ed.Time, Guest: ed.Guest}
		case o.commit != nil:
			if l.Commit == nil || l.Commit.Commit != o.commit.Commit {
				l.Commit = o.commit
			}
		case o.status == BlameGitOnly && b.recorded:
			l.Commit = nil
		case o.status == BlameGitOnly:
			gl, ok := gitBlames[o]
			if !ok {
				var err error
				if gl, err = b.gitBlame(o, repo); err != nil {
					return err
				}
				gitBlames[o] = gl
			}
			if a.line < len(gl) && gl[a.line].Commit != "" {
				g := gl[a.line]
				l.Commit = &BlameCommit{Commit: g.Commit, Path: g.Path, Line: g.OrigLine, Author: g.Author, Time: g.AuthorTime, Summary: g.Summary}
			} else {
				l.Commit = nil
			}
		}
	}
	return nil
}

// gitBlame runs git blame on a worktree's start content at path, from its
// base commit, for the commits of git-only lines. A failure is a
// warning: the lines stay git-only without a commit.
func (b *blamer) gitBlame(o *lineOrigin, repo *gitx.Repo) ([]gitx.BlameLine, error) {
	lg, err := b.log(o.wt)
	if err != nil || lg == nil {
		return nil, err
	}
	base := lg.w.BaseCommit
	if base == "" {
		return nil, nil
	}
	data, err := b.blob(o.hash)
	if err != nil {
		return nil, err
	}
	// A reader with a budget (the web UI) doesn't read what the blame
	// would take, the look for the commit included: the lines stay
	// git-only without a commit.
	overBudget := func(err error) bool {
		if !errors.Is(err, gitx.ErrBudget) || b.ctx.Err() != nil {
			return false
		}
		b.warn("the lines of %s that Git wrote are shown without their commits: its history at %s is more of the repository than a page reads", o.path, shortCommit(base))
		return true
	}
	if repo != nil {
		has, err := repo.HasCommit(b.ctx, base)
		if overBudget(err) {
			return nil, nil
		}
		if err != nil || !has {
			repo = nil
		}
	}
	if repo == nil {
		if repo, err = b.e.repoWith(b.ctx, []string{base}, lg.w); overBudget(err) {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
	}
	if repo == nil {
		b.warn("no repository holds %s, the base commit of %s: git-only lines are shown without their commits", shortCommit(base), o.wt)
		return nil, nil
	}
	var gl []gitx.BlameLine
	if b.memIndex {
		gl, err = b.blameFromBase(repo, base, o.path, data)
	} else {
		gl, err = repo.Blame(b.ctx, base, o.path, data)
	}
	if err != nil {
		if b.ctx.Err() != nil {
			return nil, b.ctx.Err()
		}
		var ge *gitx.Error
		if errors.As(err, &ge) {
			// A file the base commit doesn't have, say: no commits to
			// give.
			return nil, nil
		}
		if overBudget(err) {
			return nil, nil
		}
		b.warn("git blame %s: %v", o.path, err)
		return nil, nil
	}
	return gl, nil
}

// atNested is at while following a commit: see blamer.nested.
func (b *blamer) atNested(wt string, seq int64, path string) (*fileBlame, error) {
	b.nested++
	defer func() { b.nested-- }()
	return b.at(wt, seq, path)
}

// checkoutLines blames the file a checkout edit wrote as its commit has
// it, as --revision does (docs/DESIGN.md, "Agent blame", Checked-out
// commits), or returns nil when the repository can't: the edit's lines
// are then its own.
func (b *blamer) checkoutLines(lg *worktreeLog, ed *Edit, hash string, lines []string) (*fileBlame, error) {
	if b.repo == nil || len(lines) == 0 {
		return nil, nil
	}
	if has, err := b.repo.HasCommit(b.ctx, ed.Commit); err != nil || !has {
		if cerr := b.ctx.Err(); cerr != nil {
			return nil, cerr
		}
		if errors.Is(err, gitx.ErrBudget) {
			// Not a missing commit: a reader with a budget couldn't
			// look. Its lines aren't the checkout's to credit.
			return nil, err
		}
		b.warn("the repository doesn't have %s, which %s's lines came from: they are shown as the checkout's", shortCommit(ed.Commit), ed.Path)
		return nil, nil
	}
	if !b.idxTried {
		b.idxTried = true
		project := b.project
		if project == "" {
			project = lg.w.Project
		}
		if _, err := b.e.Project(project); err == nil {
			if b.memIndex {
				b.idx, err = b.memoryCommitIndex(project)
			} else {
				b.idx, err = b.e.CommitIndex(b.ctx, project)
			}
			if err != nil {
				return nil, err
			}
			b.warnings = append(b.warnings, b.idx.Warnings...)
			if b.aliases, err = b.e.liveAliases(project); err != nil {
				return nil, err
			}
		} else if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	rl, err := b.revLines(ed.Commit, ed.Path, 0)
	if err != nil {
		var ge *gitx.Error
		if errors.As(err, &ge) {
			b.warn("git blame %s at %s: %v", ed.Path, shortCommit(ed.Commit), err)
			return nil, nil
		}
		return nil, err
	}
	if len(rl) != len(lines) {
		return nil, nil
	}
	fb := &fileBlame{hash: hash, lines: lines, attrs: make([]lineAttr, len(lines))}
	for i := range rl {
		fb.attrs[i] = rl[i].attr
	}
	return fb, nil
}
