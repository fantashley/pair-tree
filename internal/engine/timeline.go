package engine

import (
	"cmp"
	"context"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/gitx"
)

// Kinds of timeline entries.
const (
	TimelineEdits  = "edits"
	TimelineMerge  = "merge"
	TimelineCommit = "commit"
)

// TimelineEntry is one entry of a worktree's timeline: a run of
// consecutive edits with one credit (the same thread, turn, author,
// origin and guest mark), a merge record that closes no such run, or a
// commit record. See docs/DESIGN.md, "A worktree's timeline".
type TimelineEntry struct {
	Kind string
	// First and Last are the entry's first and last records.
	First, Last int64
	// Batch is the batch of Last.
	Batch string
	// Batches counts the batches the entry's records are in.
	Batches int
	// Start and End are the times of First and Last.
	Start, End time.Time

	// A run of edits.
	Author Author
	Origin string
	Thread string
	// Event is the turn's opening event, or 0 for none.
	Event int64
	Guest bool
	Edits int
	// Paths are the paths the run wrote, the last written first.
	Paths []TimelinePath
	// Src is the state a merge's or a revert's edits took from.
	Src *StateRef
	// Merge is the merge record that closes the run's last batch, or
	// the entry itself.
	Merge *MergeRecord

	// A commit record.
	Commit *CommitRecord
	// Turns are the turns the commit holds edits of, and Outside the
	// number of edits it holds that were made in no turn.
	Turns   []CommitTurn
	Outside int
}

// TimelinePath is a path an entry's edits wrote: the last of them, and
// how many there were.
type TimelinePath struct {
	Path string
	// Op and Seq are the last edit's, and From the path it moved the
	// file from, for a rename.
	From  string
	Op    string
	Seq   int64
	Count int
}

// CommitTurn is a turn a commit holds edits of, in one worktree.
type CommitTurn struct {
	Thread string
	Event  int64
	// Paths are the commit's paths the turn wrote, sorted.
	Paths []string
	// Last is the turn's last edit the commit holds.
	Last int64
}

// timelineKey is what the edits of one entry share.
type timelineKey struct {
	thread string
	event  int64
	author Author
	origin string
	guest  bool
}

// turnSteps answers derivedEvent for one thread and worktree without
// reading the thread's events again for every edit: steps are the
// events that say how far the worktree had got, in order; maxH[i] is
// the highest head among steps 0 to i, and at[i] the open turn after
// step i (0: none).
type turnSteps struct {
	maxH []int64
	at   []int64
}

func newTurnSteps(ctx context.Context, evs []Event, wt string) (*turnSteps, error) {
	ts := &turnSteps{}
	var at, top int64
	for i := range evs {
		if i%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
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
		switch {
		case ev.Kind != EventMessage, ev.Role == RoleAgent:
			at = 0
		case ev.Role == RoleUser:
			at = ev.Seq
		}
		top = max(top, h)
		ts.maxH = append(ts.maxH, top)
		ts.at = append(ts.at, at)
	}
	return ts, nil
}

// event is derivedEvent(evs, wt, seq), 0 for none: the turn open after
// the steps before the first whose head reaches seq.
func (ts *turnSteps) event(seq int64) int64 {
	i := sort.Search(len(ts.maxH), func(i int) bool { return ts.maxH[i] >= seq })
	if i == 0 {
		return 0
	}
	return ts.at[i-1]
}

// steps returns the turn steps of a thread in a worktree, made once per
// view from the thread's events (none for a thread that is gone).
func (v *HistoryView) steps(ctx context.Context, thread, wt string) (*turnSteps, error) {
	k := [2]string{thread, wt}
	if ts, ok := v.turnSteps[k]; ok {
		return ts, nil
	}
	evs, ok := v.evs[thread]
	if !ok {
		var err error
		if evs, err = v.e.EventsContext(ctx, thread); err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return nil, cerr
			}
			evs = nil
		}
		if v.evs == nil {
			v.evs = map[string][]Event{}
		}
		v.evs[thread] = evs
	}
	ts, err := newTurnSteps(ctx, evs, wt)
	if err != nil {
		return nil, err
	}
	if v.turnSteps == nil {
		v.turnSteps = map[[2]string]*turnSteps{}
	}
	v.turnSteps[k] = ts
	return ts, nil
}

// eventOf returns the turn an edit of worktree wt was made in: its own
// event, else the one blame derives from its thread's events; 0 for
// none. It fails only with the context's error.
func (v *HistoryView) eventOf(ctx context.Context, wt string, ed *Edit) (int64, error) {
	switch {
	case ed.Thread == "":
	case ed.Event != nil:
		return max(*ed.Event, 0), nil
	case ed.Origin != OriginRevert:
		ts, err := v.steps(ctx, ed.Thread, wt)
		if err != nil {
			return 0, err
		}
		return ts.event(ed.Seq), nil
	}
	return 0, nil
}

// Timeline lists the worktree's records from record to down (0: from
// its head), newest first, as at most limit entries. next is the
// record to continue from, or 0 when the list reached the log's start.
func (v *HistoryView) Timeline(ctx context.Context, wt string, to int64, limit int) (entries []TimelineEntry, next int64, err error) {
	lg, ok := v.logs[wt]
	if !ok {
		return nil, 0, ErrNotFound
	}
	if n := int64(len(lg.recs)); to <= 0 || to > n {
		to = n
	}
	var cur *TimelineEntry
	var key timelineKey
	paths := map[string]int{}
	for seq := to; seq >= 1; seq-- {
		if seq%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
		}
		r := lg.recs[seq-1]
		batch := lg.batches[seq-1]
		full := len(entries) == limit
		switch {
		case r.edit != nil:
			ed := r.edit
			ev, err := v.eventOf(ctx, wt, ed)
			if err != nil {
				return nil, 0, err
			}
			k := timelineKey{ed.Thread, ev, ed.Author, ed.Origin, ed.Guest}
			// A merge's entry takes only the edits of its own batch.
			if cur == nil || cur.Kind != TimelineEdits || k != key || cur.Merge != nil && batch != cur.Batch {
				if full {
					return entries, seq, nil
				}
				entries = append(entries, TimelineEntry{Kind: TimelineEdits, Last: seq, Batch: batch, End: ed.Time, Batches: 1,
					Author: ed.Author, Origin: ed.Origin, Thread: ed.Thread, Event: k.event, Guest: ed.Guest, Src: ed.Src})
				cur, key = &entries[len(entries)-1], k
				clear(paths)
			} else if lg.batches[seq] != batch {
				cur.Batches++
			}
			cur.First, cur.Start = seq, ed.Time
			cur.Edits++
			if i, ok := paths[ed.Path]; ok {
				cur.Paths[i].Count++
			} else {
				paths[ed.Path] = len(cur.Paths)
				cur.Paths = append(cur.Paths, TimelinePath{Path: ed.Path, From: ed.From, Op: ed.Op, Seq: seq, Count: 1})
			}
		case r.merge != nil:
			if full {
				return entries, seq, nil
			}
			// The edits before it in its batch are the merge's: they
			// join this entry while they share one credit.
			entries = append(entries, TimelineEntry{Kind: TimelineMerge, First: seq, Last: seq, Batch: batch, Start: r.merge.Time, End: r.merge.Time, Batches: 1,
				Author: r.merge.Author, Thread: r.merge.Thread, Merge: r.merge})
			cur = &entries[len(entries)-1]
			if seq > 1 && lg.batches[seq-2] == batch {
				if ed := lg.recs[seq-2].edit; ed != nil {
					ev, err := v.eventOf(ctx, wt, ed)
					if err != nil {
						return nil, 0, err
					}
					key = timelineKey{ed.Thread, ev, ed.Author, ed.Origin, ed.Guest}
					cur.Kind, cur.Author, cur.Origin, cur.Thread, cur.Event, cur.Guest, cur.Src = TimelineEdits, ed.Author, ed.Origin, ed.Thread, key.event, ed.Guest, ed.Src
					clear(paths)
				}
			}
		case r.commit != nil:
			if full {
				return entries, seq, nil
			}
			e := TimelineEntry{Kind: TimelineCommit, First: seq, Last: seq, Batch: batch, Start: r.commit.Time, End: r.commit.Time, Batches: 1, Commit: r.commit}
			var err error
			if e.Turns, e.Outside, err = v.CommitTurns(ctx, wt, r.commit); err != nil {
				return nil, 0, err
			}
			entries = append(entries, e)
			cur = &entries[len(entries)-1]
		}
	}
	return entries, 0, nil
}

// matchedAt is a version of a path that commit records matched: the
// edit that wrote it, and the commit records that hold it, in log
// order.
type matchedAt struct {
	seq  int64
	recs []int64
}

// pathIndex is what the view derives from one worktree's log, for
// tying commits to turns: per path, its edits and the versions commit
// records matched, both by sequence.
type pathIndex struct {
	edits   map[string][]int64
	matched map[string][]matchedAt
}

func (v *HistoryView) pathIndex(ctx context.Context, wt string) (*pathIndex, error) {
	if pi, ok := v.paths[wt]; ok {
		return pi, nil
	}
	pi := &pathIndex{edits: map[string][]int64{}, matched: map[string][]matchedAt{}}
	if lg, ok := v.logs[wt]; ok {
		for i, r := range lg.recs {
			if i%4096 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			seq := int64(i) + 1
			switch {
			case r.edit != nil:
				pi.edits[r.edit.Path] = append(pi.edits[r.edit.Path], seq)
			case r.commit != nil && !r.commit.Brought:
				for p, s := range r.commit.Paths {
					if s < 1 || s > seq {
						continue
					}
					m := pi.matched[p]
					j := sort.Search(len(m), func(j int) bool { return m[j].seq >= s })
					if j == len(m) || m[j].seq != s {
						m = slices.Insert(m, j, matchedAt{seq: s})
					}
					m[j].recs = append(m[j].recs, seq)
					pi.matched[p] = m
				}
			}
		}
	}
	if v.paths == nil {
		v.paths = map[string]*pathIndex{}
	}
	v.paths[wt] = pi
	return pi, nil
}

// held returns the edits of path that commit record rec holds, given
// the edit s it matched: s and the edits of the path before it, back to
// the latest earlier version that a commit record had matched before
// the first record that matched s. That first record sets the boundary
// for every record that matches s, so what a commit holds never changes
// once it is recorded, and a commit rewritten with the same content
// holds what the one it replaced holds, whatever was recorded between.
func (pi *pathIndex) held(path string, s, rec int64) []int64 {
	eds := pi.edits[path]
	return eds[pi.after(path, s, rec):sort.Search(len(eds), func(i int) bool { return eds[i] > s })]
}

// after returns the index in the path's edits of the first one a commit
// record rec that matched edit s holds.
func (pi *pathIndex) after(path string, s, rec int64) int {
	prev := pi.boundary(path, s, rec)
	eds := pi.edits[path]
	return sort.Search(len(eds), func(i int) bool { return eds[i] > prev })
}

// boundary returns the edit that wrote the version before the ones a
// commit record rec that matched edit s of the path holds (0: it holds
// the path's edits from the worktree's start): the latest version
// before s that a commit record matched before the first record that
// matched s.
func (pi *pathIndex) boundary(path string, s, rec int64) int64 {
	m := pi.matched[path]
	j := sort.Search(len(m), func(j int) bool { return m[j].seq >= s })
	// recs are in log order: the first is the earliest.
	if j < len(m) && m[j].seq == s {
		rec = min(rec, m[j].recs[0])
	}
	for j--; j >= 0; j-- {
		if m[j].recs[0] < rec {
			return m[j].seq
		}
	}
	return 0
}

// CommitTurns returns the turns whose edits a commit record of the
// worktree holds, the latest first, and the number of edits it holds
// that were made in no turn. For each path the record matched with an
// edit, the commit holds that edit and the edits of the path before
// it, back to the version an earlier commit record had matched. It
// fails only with the context's error. See docs/DESIGN.md, "A
// worktree's timeline".
func (v *HistoryView) CommitTurns(ctx context.Context, wt string, rec *CommitRecord) (turns []CommitTurn, outside int, err error) {
	lg, ok := v.logs[wt]
	if !ok || rec.Brought {
		return nil, 0, nil
	}
	pi, err := v.pathIndex(ctx, wt)
	if err != nil {
		return nil, 0, err
	}
	type turnKey struct {
		thread string
		event  int64
	}
	at := map[turnKey]int{}
	for p, s := range rec.Paths {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		if s < 1 || s > int64(len(lg.recs)) {
			continue
		}
		for i, seq := range pi.held(p, s, rec.Seq) {
			if i%1024 == 1023 {
				if err := ctx.Err(); err != nil {
					return nil, 0, err
				}
			}
			ed := lg.recs[seq-1].edit
			ev, err := v.eventOf(ctx, wt, ed)
			if err != nil {
				return nil, 0, err
			}
			if ed.Thread == "" || ev == 0 {
				outside++
				continue
			}
			k := turnKey{ed.Thread, ev}
			i, ok := at[k]
			if !ok {
				i = len(turns)
				at[k] = i
				turns = append(turns, CommitTurn{Thread: ed.Thread, Event: ev})
			}
			t := &turns[i]
			if !slices.Contains(t.Paths, p) {
				t.Paths = append(t.Paths, p)
			}
			t.Last = max(t.Last, seq)
		}
	}
	for i := range turns {
		slices.Sort(turns[i].Paths)
	}
	slices.SortFunc(turns, func(a, b CommitTurn) int { return cmp.Compare(b.Last, a.Last) })
	return turns, outside, nil
}

// CommitSummary is what a list shows of a Git commit.
type CommitSummary struct {
	Commit string
	// Subject is the message's first line, and Author the author's name
	// and email as the commit stores them, each cut to 200 characters.
	Subject string
	Author  string
	Time    time.Time
}

const (
	// maxSummaryRepos is how many of a project's folders
	// CommitSummaries looks in.
	maxSummaryRepos = 6
	// maxSummaryBytes is the largest commit object CommitSummaries
	// reads.
	maxSummaryBytes = 256 << 10
	// maxSummaryText is how much of a subject or an author it keeps.
	maxSummaryText = 200
)

// CommitSummaries reads the subject, author and author time of each of
// commits that a repository of the project on this machine holds: the
// project's folder first, then its worktrees' checkouts, the latest
// worktree's first, at most six folders in all. A commit none of them
// holds is left out, and so is one whose object is over 256 KiB: sizes
// are asked first, so no more is read. Git runs under gitx.ReadOnly and
// gitx.WithoutReplacements (the object is the one the ID names, never
// a replacement's) and reads commit objects only; nothing is written.
func (e *Engine) CommitSummaries(ctx context.Context, project string, commits []string) (map[string]CommitSummary, error) {
	out := map[string]CommitSummary{}
	var want []string
	for _, c := range commits {
		if ValidOID(c) {
			want = append(want, c)
		}
	}
	slices.Sort(want)
	want = slices.Compact(want)
	if len(want) == 0 {
		return out, nil
	}
	ctx = gitx.WithoutReplacements(gitx.ReadOnly(ctx))
	dirs, err := e.projectFolders(project)
	if err != nil {
		return nil, err
	}
	for _, dir := range dirs[:min(len(dirs), maxSummaryRepos)] {
		if len(want) == 0 {
			break
		}
		rest, err := readSummaries(ctx, dir, want, out)
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		if err == nil {
			want = rest
		}
	}
	return out, nil
}

// readSummaries adds to out the summaries of the commits of want that
// the repository at dir holds, and returns the ones still wanted: those
// it doesn't hold. One too large to read is neither.
func readSummaries(ctx context.Context, dir string, want []string, out map[string]CommitSummary) (rest []string, err error) {
	repo, err := gitx.Open(ctx, dir)
	if err != nil {
		return nil, err
	}
	have, err := repo.HasCommits(ctx, want)
	if err != nil {
		return nil, err
	}
	var here []string
	for _, c := range want {
		if have[c] {
			here = append(here, c)
		} else {
			rest = append(rest, c)
		}
	}
	sizes, err := repo.ObjectSizes(ctx, here)
	if err != nil {
		return nil, err
	}
	here = slices.DeleteFunc(here, func(c string) bool {
		size, ok := sizes[c]
		return !ok || size > maxSummaryBytes
	})
	raw, err := repo.RawCommits(ctx, here)
	if err != nil {
		return nil, err
	}
	for c, rc := range raw {
		out[c] = summaryOf(c, rc)
	}
	return rest, nil
}

func summaryOf(commit string, rc gitx.RawCommit) CommitSummary {
	s := CommitSummary{Commit: commit, Subject: cutText(firstMessageLine(rc.Message), maxSummaryText)}
	if who, at, ok := gitx.Ident(rc.Author); ok {
		s.Author, s.Time = cutText(who, maxSummaryText), at
	}
	return s
}

// cutText is s cut to n characters, with an ellipsis when it was
// longer; bytes that aren't UTF-8 are replaced.
func cutText(s string, n int) string {
	r := []rune(strings.ToValidUTF8(s, "\uFFFD"))
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return string(r)
}

// firstMessageLine is a commit message's subject: its first line.
func firstMessageLine(msg []byte) string {
	for i, c := range msg {
		if c == '\n' {
			return string(msg[:i])
		}
	}
	return string(msg)
}

// projectFolders lists the folders on this machine that may hold the
// project's repository: its root, then the checkouts of its worktrees
// that aren't tombstones, the latest worktree's first.
func (e *Engine) projectFolders(project string) ([]string, error) {
	var dirs []string
	add := func(dir string) {
		if dir != "" && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	if p, err := e.Project(project); err == nil {
		add(p.Root)
	}
	wts, err := e.listWorktrees("", true)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(wts, func(a, b Worktree) int { return b.Created.Compare(a.Created) })
	for _, w := range wts {
		if w.Project != project || w.Tombstone {
			continue
		}
		for _, ref := range w.Checkouts {
			add(ref.Path)
		}
	}
	return dirs, nil
}
