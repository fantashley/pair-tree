package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/fantashley/pair-tree/internal/store"
)

// History is an index, kept in memory, of the records of every
// worktree's log, for readers that ask the same questions again and
// again (the web UI: which edits a thread's turn made, which batch
// holds a record). Nothing of it is stored. View checks it against
// PairDB before every use: see docs/DESIGN.md, "Turns and their
// edits".
type History struct {
	e    *Engine
	mu   sync.Mutex
	logs map[string]*historyLog
	// replaced counts the times the index gave up records it had read:
	// a log cut or replaced, a worktree gone or unreadable.
	replaced int64
}

// historyLog is one worktree's records as the index read them. It is
// never changed once a view holds it: an extension makes a new one.
type historyLog struct {
	w    Worktree
	recs []logRecord
	// batches[i] is the ID of the batch holding record i+1.
	batches []string
	// end is the log offset read to; last, lastStart and lastEnd are
	// the ID and offsets of the last batch read ("" for an empty log).
	end                int64
	last               string
	lastStart, lastEnd int64
	// stat is the log file as it was before it was last checked, set
	// only once it is old enough to trust (see History.refresh).
	stat os.FileInfo
	// origin is made when a log is read from its start and kept by
	// the historyLogs that extend that reading.
	origin *int
	// byThread lists, per thread, the sequences of its edits.
	byThread map[string][]int64
	// commits lists, per commit, the sequences of its commit records.
	commits map[string][]int64
}

// HistoryRacy is how long ago a log must have been written for the
// index to trust its stat (a var for tests).
var HistoryRacy = RacyMargin

// NewHistory returns an empty index.
func (e *Engine) NewHistory() *History {
	return &History{e: e, logs: map[string]*historyLog{}}
}

// HistoryView is the index as one View call found it: a consistent
// picture for one request.
type HistoryView struct {
	e    *Engine
	logs map[string]*historyLog
	// replaced is History.replaced as this view found it.
	replaced int64
	// Warnings name the logs that couldn't be read.
	Warnings []string
	// What one request derives and reuses: threads' events, per thread
	// and worktree the turns its old edits were made in, and per
	// worktree its paths' edits and committed versions.
	// A view serves one request, so they need no lock.
	evs       map[string][]Event
	turnSteps map[[2]string]*turnSteps
	paths     map[string]*pathIndex
}

// View brings the index up to date with PairDB and returns it. The
// worktrees are listed again, and one that is gone is dropped; a log
// whose last indexed batch is still where it was is extended with the
// batches after it; any other log (cut, replaced, even by one as long)
// is read again from its start. It takes no lock and writes nothing.
// It stops with ctx's error between worktrees and before each line of
// a log it reads, keeping what it had before.
func (h *History) View(ctx context.Context) (*HistoryView, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	wts, err := h.e.listWorktrees("", true)
	if err != nil {
		return nil, err
	}
	v := &HistoryView{e: h.e, logs: make(map[string]*historyLog, len(wts))}
	next := make(map[string]*historyLog, len(wts))
	var replaced int64
	for _, w := range wts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		have := h.logs[w.ID]
		lg, err := h.refresh(ctx, have, w)
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		if err != nil {
			v.Warnings = append(v.Warnings, fmt.Sprintf("worktree %s: %v", w.ID, err))
			continue
		}
		if have != nil && !lg.extends(have) {
			replaced++
		}
		next[w.ID] = lg
		v.logs[w.ID] = lg
	}
	for id := range h.logs {
		if next[id] == nil {
			replaced++
		}
	}
	h.logs = next
	h.replaced += replaced
	v.replaced = h.replaced
	return v, nil
}

// extends says whether lg holds everything have held: the same
// records, and maybe more after them.
func (lg *historyLog) extends(have *historyLog) bool {
	return lg.origin == have.origin
}

// Replaced counts the times the index, up to this view, gave up
// records it had read: a log cut or replaced (a pull's split), a
// worktree gone or unreadable. While it stands still, every record a
// reader found in an earlier view of the same History is the record
// there now; what was appended since doesn't count.
func (v *HistoryView) Replaced() int64 { return v.replaced }

// refresh returns have brought up to date, or the log read afresh.
func (h *History) refresh(ctx context.Context, have *historyLog, w Worktree) (*historyLog, error) {
	log, err := h.e.s.WorktreeLog(w.ID, EditsLog)
	if err != nil {
		return nil, err
	}
	// A log file that is the file it was (the same file, size and
	// modification time) holds what it held: nothing of it is read, so
	// an idle worktree costs one stat however large its last batch.
	// The stat is taken before the log is read and kept only if the
	// file was last written more than HistoryRacy before, so a write
	// in the same clock tick as the read can't hide behind it.
	st, _ := os.Lstat(log.Path())
	if have != nil && have.stat != nil && st != nil && os.SameFile(have.stat, st) &&
		st.Size() == have.stat.Size() && st.ModTime().Equal(have.stat.ModTime()) {
		if !reflect.DeepEqual(have.w, w) {
			cp := *have
			cp.w = w
			return &cp, nil
		}
		return have, nil
	}
	if st != nil && time.Since(st.ModTime()) <= HistoryRacy {
		st = nil
	}
	end, err := log.End()
	if err != nil {
		return nil, err
	}
	if have != nil && end >= have.end && h.sameTail(log, have) {
		if end == have.end {
			// The document can change with the log as it was (an owner,
			// a checkout, a project join's move): the records are kept.
			if !reflect.DeepEqual(have.w, w) || have.stat != st {
				cp := *have
				cp.w, cp.stat = w, st
				return &cp, nil
			}
			return have, nil
		}
		cp := *have
		cp.w, cp.stat = w, st
		cp.byThread = make(map[string][]int64, len(have.byThread))
		for t, seqs := range have.byThread {
			cp.byThread[t] = seqs
		}
		cp.commits = make(map[string][]int64, len(have.commits))
		for c, seqs := range have.commits {
			cp.commits[c] = seqs
		}
		// Appending may write into the arrays have's slices share, but
		// only past their lengths, which no holder of have reads.
		err := cp.read(ctx, log, have.end)
		if err == nil {
			return &cp, nil
		}
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		// The tail didn't follow: read it all again.
	}
	lg := &historyLog{w: w, stat: st, origin: new(int), byThread: map[string][]int64{}, commits: map[string][]int64{}}
	if err := lg.read(ctx, log, 0); err != nil {
		return nil, err
	}
	return lg, nil
}

// sameTail says whether the last batch have read is still the batch at
// its place in the log.
func (h *History) sameTail(log *store.Log, have *historyLog) bool {
	if have.last == "" {
		return have.end == 0
	}
	same := false
	err := log.ReadRange(have.lastStart, have.lastEnd, func(b store.Batch) error {
		same = b.ID == have.last && b.Start == have.lastStart && b.End == have.lastEnd
		return errStop
	})
	return same && (err == nil || errors.Is(err, errStop))
}

// read adds the log's complete batches from offset from, stopping
// with ctx's error before the log's next line is read.
func (lg *historyLog) read(ctx context.Context, log *store.Log, from int64) error {
	return log.ReadBatchesFromContext(ctx, from, func(b store.Batch) error {
		for _, raw := range b.Records {
			var hd RecordHead
			if err := json.Unmarshal(raw, &hd); err != nil {
				return fmt.Errorf("record after %d: %w", len(lg.recs), err)
			}
			if hd.Seq != int64(len(lg.recs))+1 {
				return fmt.Errorf("record %d follows record %d", hd.Seq, len(lg.recs))
			}
			r, err := decodeLogRecord(hd.Kind, raw)
			if err != nil {
				return fmt.Errorf("record %d: %w", hd.Seq, err)
			}
			lg.recs = append(lg.recs, r)
			lg.batches = append(lg.batches, b.ID)
			if ed := r.edit; ed != nil && ed.Thread != "" {
				// A copy of the slice per thread is never shared with
				// an earlier historyLog past its length either.
				lg.byThread[ed.Thread] = append(lg.byThread[ed.Thread], ed.Seq)
			}
			if c := r.commit; c != nil && c.Commit != "" {
				lg.commits[c.Commit] = append(lg.commits[c.Commit], hd.Seq)
			}
		}
		lg.end, lg.last, lg.lastStart, lg.lastEnd = b.End, b.ID, b.Start, b.End
		return nil
	})
}

// Worktrees returns the indexed worktrees, tombstoned ones included,
// oldest first.
func (v *HistoryView) Worktrees() []Worktree {
	out := make([]Worktree, 0, len(v.logs))
	for _, lg := range v.logs {
		out = append(out, lg.w)
	}
	slices.SortFunc(out, func(a, b Worktree) int {
		if c := a.Created.Compare(b.Created); c != 0 {
			return c
		}
		if a.ID < b.ID {
			return -1
		}
		return 1
	})
	return out
}

// Worktree returns an indexed worktree.
func (v *HistoryView) Worktree(id string) (*Worktree, bool) {
	lg, ok := v.logs[id]
	if !ok {
		return nil, false
	}
	w := lg.w
	return &w, true
}

// Head returns the number of records the worktree's log has.
func (v *HistoryView) Head(wt string) (int64, bool) {
	lg, ok := v.logs[wt]
	if !ok {
		return 0, false
	}
	return int64(len(lg.recs)), true
}

// LastBatch returns the ID of the last batch of the worktree's log as
// the view read it ("" for an empty log or a worktree it doesn't have).
func (v *HistoryView) LastBatch(wt string) string {
	if lg, ok := v.logs[wt]; ok {
		return lg.last
	}
	return ""
}

// ThreadEdits returns how many edits the view's logs credit to the
// thread, in every worktree: what ThreadHistory spreads over the
// thread's turns, Outside and Orphans.
func (v *HistoryView) ThreadEdits(thread string) int {
	n := 0
	for _, lg := range v.logs {
		for _, seq := range lg.byThread[thread] {
			if seq <= int64(len(lg.recs)) {
				n++
			}
		}
	}
	return n
}

// ThreadWorktrees returns the IDs of the worktrees whose logs hold an
// edit credited to the thread, sorted.
func (v *HistoryView) ThreadWorktrees(thread string) []string {
	var out []string
	for id, lg := range v.logs {
		if len(lg.byThread[thread]) > 0 {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// EventsTail is how much of a thread's events log LastEventBatch reads.
const EventsTail = 64 << 10

// LastEventBatch returns the ID of the last batch of the thread's
// events log ("" for none), from the log's last EventsTail bytes alone
// (store.Log.TailID); ok is false when they don't hold it. It takes no
// lock and reads no event.
func (e *Engine) LastEventBatch(thread string) (id string, ok bool, err error) {
	if err := CheckThreadID(thread); err != nil {
		return "", false, err
	}
	l, err := e.s.ThreadLog(thread, EventsLog)
	if err != nil {
		return "", false, err
	}
	return l.TailID(EventsTail)
}

// HistorySignature is a digest of the names, sizes and modification times of
// every worktree's document and log: stats only, nothing read. While it
// stays what it was before a View was made, that view is still what
// View would return. A worktree's log only grows or is replaced, and
// its document is replaced whole, so a change to either changes it.
func (e *Engine) HistorySignature() (string, error) {
	dir := filepath.Join(e.s.Root(), "worktrees")
	ents, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	h := sha256.New()
	for _, ent := range ents {
		if !ent.IsDir() || !store.HasPrefix(ent.Name(), store.PrefixWorktree) {
			continue
		}
		fmt.Fprintf(h, "%s", ent.Name())
		for _, name := range []string{WorktreeFile, EditsLog} {
			if st, err := os.Lstat(filepath.Join(dir, ent.Name(), name)); err == nil {
				fmt.Fprintf(h, " %d %d", st.Size(), st.ModTime().UnixNano())
				// Which file it is, and when it last changed: a document
				// replaced by one of the same size within one tick of a
				// coarse clock is another file (a rename makes a new one).
				if sys, ok := st.Sys().(*syscall.Stat_t); ok {
					_, ctime := statTimes(sys)
					fmt.Fprintf(h, " %d:%d %d", uint64(sys.Dev), uint64(sys.Ino), ctime)
				}
			} else {
				fmt.Fprint(h, " -")
			}
		}
		fmt.Fprintln(h)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// BatchOf returns the ID of the batch holding record seq of the
// worktree ("" for 0, the start, or a record the log doesn't have).
func (v *HistoryView) BatchOf(wt string, seq int64) string {
	lg, ok := v.logs[wt]
	if !ok || seq < 1 || seq > int64(len(lg.batches)) {
		return ""
	}
	return lg.batches[seq-1]
}

// Record is one record of a worktree's log: an edit, or a merge or
// commit record.
type Record struct {
	Worktree string
	Seq      int64
	Batch    string
	Kind     string
	Edit     *Edit
	Merge    *MergeRecord
	Commit   *CommitRecord
}

// Record returns record seq of the worktree.
func (v *HistoryView) Record(wt string, seq int64) (Record, bool) {
	lg, ok := v.logs[wt]
	if !ok || seq < 1 || seq > int64(len(lg.recs)) {
		return Record{}, false
	}
	r := lg.recs[seq-1]
	return Record{Worktree: wt, Seq: seq, Batch: lg.batches[seq-1], Kind: r.kind, Edit: r.edit, Merge: r.merge, Commit: r.commit}, true
}

// BatchRecords returns the records of the batch that holds record seq.
func (v *HistoryView) BatchRecords(wt string, seq int64) []Record {
	lg, ok := v.logs[wt]
	if !ok || seq < 1 || seq > int64(len(lg.recs)) {
		return nil
	}
	id := lg.batches[seq-1]
	lo, hi := seq, seq
	for lo > 1 && lg.batches[lo-2] == id {
		lo--
	}
	for hi < int64(len(lg.recs)) && lg.batches[hi] == id {
		hi++
	}
	out := make([]Record, 0, hi-lo+1)
	for s := lo; s <= hi; s++ {
		r, _ := v.Record(wt, s)
		out = append(out, r)
	}
	return out
}

// TurnEdit is an edit credited to a thread, with the turn it was made
// in: the event that opened it, or 0 for none.
type TurnEdit struct {
	Worktree string
	Project  string
	Batch    string
	Event    int64
	Edit     *Edit
}

// threadEdits returns the edits whose thread is the given one, in every
// worktree, by worktree (oldest first) and sequence, each with its
// turn: the edit's own event, else the one derived from evs as blame
// derives it.
func (v *HistoryView) threadEdits(thread string, evs []Event) []TurnEdit {
	var out []TurnEdit
	for _, w := range v.Worktrees() {
		lg := v.logs[w.ID]
		for _, seq := range lg.byThread[thread] {
			if seq > int64(len(lg.recs)) {
				break
			}
			ed := lg.recs[seq-1].edit
			te := TurnEdit{Worktree: w.ID, Project: w.Project, Batch: lg.batches[seq-1], Edit: ed}
			switch {
			case ed.Event != nil:
				te.Event = max(*ed.Event, 0)
			case ed.Origin != OriginRevert:
				if at := derivedEvent(evs, w.ID, ed.Seq); at != nil {
					te.Event = *at
				}
			}
			out = append(out, te)
		}
	}
	return out
}

// EditGroup is a run of one turn's edits at one path of a worktree
// that reads as one change: each edit's before is the entry the one
// before it left, and no other record wrote the path between them.
type EditGroup struct {
	Worktree string
	Project  string
	// First and Last are the run's first and last edits' sequences, and
	// Batch the first one's batch.
	First, Last int64
	Batch       string
	Count       int
	Path        string
	// From is the path a rename moved the file from.
	From          string
	Op            string
	Before, After *Entry
	Author        Author
	// Guest: recorded as a guest's in another thread's worktree.
	Guest bool
}

// GroupEdits folds a turn's edits (as Turn.Edits lists them) into the
// changes to show.
func (v *HistoryView) GroupEdits(edits []TurnEdit) []EditGroup {
	return v.groupEdits(edits, true)
}

// SingleEdits returns the edits as changes of one edit each, for lists
// whose edits share no turn.
func (v *HistoryView) SingleEdits(edits []TurnEdit) []EditGroup {
	return v.groupEdits(edits, false)
}

func (v *HistoryView) groupEdits(edits []TurnEdit, fold bool) []EditGroup {
	var out []EditGroup
	open := map[[2]string]int{}
	for _, te := range edits {
		ed := te.Edit
		key := [2]string{te.Worktree, ed.Path}
		if i, ok := open[key]; ok && fold && ed.Op != OpRename {
			g := &out[i]
			// One writer's: a change credits one author.
			if g.Author == ed.Author && g.Guest == ed.Guest && g.After.Equal(ed.Before) && !v.wroteBetween(te.Worktree, g.Last, ed.Seq, ed.Path) {
				g.Last, g.After, g.Count = ed.Seq, ed.After, g.Count+1
				if ed.Op == OpDelete {
					g.Op = OpDelete
					delete(open, key)
				}
				continue
			}
		}
		out = append(out, EditGroup{Worktree: te.Worktree, Project: te.Project, First: ed.Seq, Last: ed.Seq, Batch: te.Batch, Count: 1,
			Path: ed.Path, From: ed.From, Op: ed.Op, Before: ed.Before, After: ed.After, Author: ed.Author, Guest: ed.Guest})
		if ed.Op == OpDelete {
			delete(open, key)
		} else {
			open[key] = len(out) - 1
		}
	}
	return out
}

// wroteBetween says whether a record strictly between records a and b
// of the worktree wrote, removed or moved the path.
func (v *HistoryView) wroteBetween(wt string, a, b int64, path string) bool {
	lg, ok := v.logs[wt]
	if !ok {
		return true
	}
	for s := a + 1; s < b && s <= int64(len(lg.recs)); s++ {
		if ed := lg.recs[s-1].edit; ed != nil && (ed.Path == path || ed.From == path) {
			return true
		}
	}
	return false
}

// ErrTooLarge is a change too large to diff on request.
var ErrTooLarge = errors.New("too large to diff")

// DiffEntries returns the diff of one change to a path: from before (at
// from, if the change renamed it) to after, as a checkout shows the
// entries, conflicts in their disk form. A type change is its deletion
// and its addition. It holds the blob guard while it reads, stores
// nothing, and the result needs no blob to show.
//
// With maxBytes, a change that holds a blob larger than that is
// ErrTooLarge and isn't diffed: a diff's work grows with its input, and
// nothing interrupts it.
func (e *Engine) DiffEntries(ctx context.Context, path, from string, before, after *Entry, maxBytes int) ([]FileDiff, error) {
	guard, err := e.s.Lock(ctx)
	if err != nil {
		return nil, err
	}
	defer guard.Release()
	if maxBytes > 0 {
		hashes := map[string]bool{}
		entryHashes(before, hashes)
		entryHashes(after, hashes)
		for h := range hashes {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			// No more of a larger one is read than shows it is one.
			if _, err := e.s.GetBlobMax(h, maxBytes); errors.Is(err, store.ErrBlobTooLarge) {
				return nil, fmt.Errorf("%w: %s has a version over %d bytes", ErrTooLarge, path, maxBytes)
			} else if err != nil {
				return nil, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a, b := Manifest{}, Manifest{}
	if before != nil {
		if from == "" {
			from = path
		}
		a[from] = *before
	}
	if after != nil {
		b[path] = *after
	}
	fds, err := diffFiles(ctx, a, b, e.s.NewMemoryBlobs())
	if err != nil {
		return nil, err
	}
	return splitTypeChanges(fds), nil
}

// Threads returns the threads the worktree's edits credit, sorted.
func (v *HistoryView) Threads(wt string) []string {
	lg, ok := v.logs[wt]
	if !ok {
		return nil
	}
	out := make([]string, 0, len(lg.byThread))
	for t := range lg.byThread {
		out = append(out, t)
	}
	slices.Sort(out)
	return out
}

// Time returns when the record was made.
func (r Record) Time() (t time.Time) {
	switch {
	case r.Edit != nil:
		t = r.Edit.Time
	case r.Merge != nil:
		t = r.Merge.Time
	case r.Commit != nil:
		t = r.Commit.Time
	}
	return t
}
