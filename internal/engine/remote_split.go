package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/fantashley/pair-tree/internal/store"
)

// Splitting diverged logs (pull --fork): see docs/DESIGN.md,
// "Divergence". The remote's line keeps the IDs; this machine's
// unpublished line becomes forks, which local checkouts and sessions
// follow, and whatever else refers to it is rewritten in place.

// RemoteFork is an object a split forked: Fork holds this machine's line,
// forked from Object at its sequence (or event) At.
type RemoteFork struct {
	Object string `json:"object"`
	Fork   string `json:"fork"`
	At     int64  `json:"at"`
}

// journalFork is a fork a split makes: a new object's start, batches and
// document.
type journalFork struct {
	Key  string `json:"key"`
	From string `json:"from"`
	// Start is a worktree fork's start.json: inline, or in a staged
	// journal its digest (StartSHA).
	Start    []byte          `json:"start,omitempty"`
	StartSHA string          `json:"start_sha256,omitempty"`
	Batches  []journalBatch  `json:"batches"`
	Doc      json.RawMessage `json:"doc"`
}

// journalMoves is what of this machine's state follows the forks.
type journalMoves struct {
	Checkouts []checkoutMove `json:"checkouts,omitempty"`
	Sessions  []sessionMove  `json:"sessions,omitempty"`
	Claims    []string       `json:"claims,omitempty"` // checkouts whose claim goes
	Guests    []guestMove    `json:"guests,omitempty"`
	Heads     []string       `json:"heads,omitempty"`   // worktrees whose head.json goes
	Indexes   []string       `json:"indexes,omitempty"` // projects whose commit index goes
}

type checkoutMove struct {
	ID    string `json:"id"`
	From  string `json:"from"`
	To    string `json:"to"`
	Delta int64  `json:"delta"`
}

// sessionMove rebinds a session of Thread to To, or unbinds it; either
// way its joined guest checkouts follow their checkouts' moves.
type sessionMove struct {
	Agent  string `json:"agent"`
	ID     string `json:"id"`
	Thread string `json:"thread"`
	To     string `json:"to,omitempty"`
	Unbind bool   `json:"unbind,omitempty"`
	// Why, with Unbind, replaces UnboundSplit as its reason; Return, with
	// To, is the fork a returning session's return now names (its
	// checkout moved there with its thread).
	Why    string `json:"why,omitempty"`
	Return string `json:"return,omitempty"`
}

type guestMove struct {
	From      string   `json:"from"`
	To        string   `json:"to"`
	Checkouts []string `json:"checkouts"`
}

// UnboundSplit is why a session a split unbound records nothing: its
// checkout stayed with the remote's line.
const UnboundSplit = "split by remote pull: its checkout stayed with the remote's line"

// UnboundSplitReturn is why a returning session a split unbound records
// nothing: the worktree it returned to split, its checkout going with
// this machine's line, its thread not.
const UnboundSplitReturn = "split by remote pull: the worktree it was returning to split, and its checkout went with this machine's line"

// splitWT is a member worktree the remote has: its fork, and the
// sequence it forks at.
type splitWT struct {
	fork string
	p    int64
}

// split is a planned split.
type split struct {
	db      *localDB          // db with each forked member's log cut to its prefix
	members map[string]bool   // object keys
	follow  map[string]bool   // worktree keys that take the remote's line and fields, unforked
	forked  map[string]string // member key the remote has → its fork's ID
	keep    map[string]int    // forked member's log key → batches kept
	pseq    map[string]int64  // forked member key → records (or events) kept
	wt      map[string]splitWT
	th      map[string]string // forked thread → its fork
	// joint holds the reviews here only whose reviewed thread and base
	// both fork, and that follow this machine's line: review thread →
	// its start record. Its parent and records name the thread's fork,
	// its base and candidate's fork_origin the worktree's (reviewJoint).
	joint  map[string]*ReviewRecord
	stayed map[string][]CheckoutRef
	own    map[string]*ownLog // forked worktree → how its moving records map
	// bindings indexes, per worktree, its commit records' (commit, path,
	// seq) bindings: the first and last batch holding each.
	bindings map[string]map[string][2]int

	cuts     map[string][]viewBatch // forked member's log key → this machine's line, cut
	rewrites []journalLog
	// stage is where the batches and starts the split makes go, as
	// each is made (docs/DESIGN.md, "Staging").
	stage *pullStage
	forks []journalFork
	docs  []journalDoc
	moves *journalMoves

	result    []RemoteFork
	rewritten []string
	moved     []string
}

// remoteOwner returns the owner the remote's document of worktree k
// names.
func remoteOwner(nv *remoteView, k string) string {
	var o string
	if raw, ok := nv.Docs[k]["owner"]; ok {
		json.Unmarshal(raw, &o)
	}
	return o
}

// followable reports whether worktree wid has nothing of this machine's
// line: its log here is a prefix of the remote's, no local-only thread
// event changes its ownership, and it has no owner here.
func followable(db *localDB, nv *remoteView, owns map[string][]string, wid string) bool {
	wk := worktreeKey(wid)
	if _, ok := nv.Docs[wk]; !ok || !localPrefix(db.logs[wk], nv.Logs[wk]) || db.worktrees[wid].Owner != "" {
		return false
	}
	for _, ws := range owns {
		if slices.Contains(ws, wid) {
			return false
		}
	}
	return true
}

// commonPrefix returns how many batches local and rem share from the
// start.
func commonPrefix(local []localBatch, rem []viewBatch) int {
	n := 0
	for n < len(local) && n < len(rem) && local[n].ID == rem[n].ID && local[n].SHA == rem[n].SHA {
		n++
	}
	return n
}

func recordCount(bs []localBatch) int64 {
	var n int64
	for _, b := range bs {
		n += int64(b.Count)
	}
	return n
}

// localOnly returns the batches of a log that the remote doesn't have:
// past the common prefix, or all of them for an object it doesn't have.
func localOnly(db *localDB, nv *remoteView, obj, lk string) (from int, bs []localBatch) {
	loc := db.logs[lk]
	if _, ok := nv.Docs[obj]; !ok {
		return 0, loc
	}
	c := commonPrefix(loc, nv.Logs[lk])
	return c, loc[c:]
}

// eachEvent calls fn with each event of a thread's local batches, read
// one batch at a time.
func eachEvent(bs []localBatch, fn func(Event) error) error {
	return eachRecord(bs, func(raw json.RawMessage) error {
		var ev Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			return err
		}
		return fn(ev)
	})
}

// diverged reports whether a log here and on the remote both extend
// their common prefix.
func diverged(local []localBatch, rem []viewBatch) bool {
	c := commonPrefix(local, rem)
	return c < len(local) && c < len(rem)
}

// planSplit plans the split of everything that diverged between db and
// nv. Refusals go to ref.
func (e *Engine) planSplit(db *localDB, nv *remoteView, rec *receipt, strict bool, ref *RemoteRefusal, only map[string]bool, stage *pullStage) (*split, error) {
	sp := &split{members: map[string]bool{}, follow: map[string]bool{}, forked: map[string]string{}, keep: map[string]int{}, pseq: map[string]int64{},
		wt: map[string]splitWT{}, th: map[string]string{}, stayed: map[string][]CheckoutRef{}, cuts: map[string][]viewBatch{}, moves: &journalMoves{}, stage: stage}

	// The seeds: diverged logs, and owner or epoch conflicts.
	var keys []string
	for id := range db.threads {
		keys = append(keys, threadKey(id))
	}
	for id := range db.worktrees {
		keys = append(keys, worktreeKey(id))
	}
	slices.Sort(keys)
	for _, k := range keys {
		rem, onRemote := nv.Docs[k]
		if !onRemote || only != nil && !only[k] {
			continue
		}
		if diverged(db.logs[k], nv.Logs[k]) {
			sp.members[k] = true
			continue
		}
		local, err := db.localDocFor(k, rem)
		if err != nil {
			return nil, err
		}
		_, conflicts, _ := merge3(rec.Agreed[k], local, rem)
		if slices.Contains(conflicts, "owner") || slices.Contains(conflicts, "epoch") {
			sp.members[k] = true
		}
	}
	if len(sp.members) == 0 {
		return nil, nil
	}

	// Ownership changes in local-only events: thread → worktrees.
	owns := map[string][]string{}
	for _, id := range slices.Sorted(maps.Keys(db.threads)) {
		k := threadKey(id)
		_, bs := localOnly(db, nv, k, k)
		err := eachEvent(bs, func(ev Event) error {
			var ws []string
			if ev.Kind == EventAttach || ev.Kind == EventDetach {
				ws = append(ws, ev.Worktree)
			}
			ws = append(ws, ev.Detached...)
			ws = append(ws, ev.Left...)
			for _, w := range ws {
				if w != "" && db.worktrees[w] != nil && !slices.Contains(owns[id], w) {
					owns[id] = append(owns[id], w)
				}
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
	}
	for changed := true; changed; {
		changed = false
		add := func(k string) {
			if !sp.members[k] {
				sp.members[k] = true
				changed = true
			}
		}
		for k := range maps.Clone(sp.members) {
			kind, id, _ := parseObjectKey(k)
			if kind == objWorktree {
				if o := db.worktrees[id].Owner; o != "" && db.threads[o] != nil {
					add(threadKey(o))
				}
				continue
			}
			for wid, w := range db.worktrees {
				if w.Owner == id {
					add(worktreeKey(wid))
				}
			}
		}
		for t, ws := range owns {
			for _, w := range ws {
				if sp.members[threadKey(t)] || sp.members[worktreeKey(w)] {
					add(threadKey(t))
					add(worktreeKey(w))
				}
			}
		}
		for id, t := range db.threads {
			for _, w := range t.Shares {
				if sp.members[worktreeKey(w)] {
					add(threadKey(id))
				}
			}
		}
		// A worktree the remote says a member thread owns goes with the
		// remote's line of that thread: it follows the remote when this
		// machine has nothing of its own in it, else it joins.
		for k := range maps.Clone(sp.members) {
			kind, id, _ := parseObjectKey(k)
			if kind != objThread {
				continue
			}
			for _, wid := range slices.Sorted(maps.Keys(db.worktrees)) {
				wk := worktreeKey(wid)
				if sp.members[wk] || sp.follow[wk] || remoteOwner(nv, wk) != id {
					continue
				}
				if followable(db, nv, owns, wid) {
					sp.follow[wk] = true
				} else {
					add(wk)
				}
			}
		}
	}
	for k := range sp.follow {
		if sp.members[k] {
			delete(sp.follow, k)
		}
	}

	// Members the remote has fork; the others are rewritten in place.
	for _, k := range slices.Sorted(maps.Keys(sp.members)) {
		kind, id, _ := parseObjectKey(k)
		if kind == objWorktree && db.worktrees[id].Tombstone {
			ref.Busy = append(ref.Busy, id+" (a tombstoned worktree would split: its thread was deleted here)")
			continue
		}
		if _, onRemote := nv.Docs[k]; !onRemote {
			continue
		}
		loc := db.logs[k]
		c := commonPrefix(loc, nv.Logs[k])
		sp.keep[k] = c
		sp.pseq[k] = recordCount(loc[:c])
		if c < len(loc) {
			for _, b := range loc[c:] {
				sp.cuts[k] = append(sp.cuts[k], viewBatch{ID: b.ID, SHA: b.SHA})
			}
		}
		if kind == objWorktree {
			sp.forked[k] = store.NewID(store.PrefixWorktree)
			sp.wt[id] = splitWT{fork: sp.forked[k], p: sp.pseq[k]}
			// One history: the same start.
			p, err := e.worktreePath(id, StartFile)
			if err != nil {
				return nil, err
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return nil, err
			}
			if s, ok := nv.Starts[id]; ok && s != sha(data) {
				ref.Damaged = append(ref.Damaged, k+" (its start here isn't the remote's)")
			}
		} else {
			sp.forked[k] = store.NewID(store.PrefixThread)
			sp.th[id] = sp.forked[k]
		}
		sp.result = append(sp.result, RemoteFork{Object: k, Fork: sp.forked[k], At: sp.pseq[k]})
	}
	if !ref.empty() {
		return sp, nil
	}

	sp.db = &localDB{threads: db.threads, worktrees: db.worktrees, projects: db.projects, logs: maps.Clone(db.logs), joined: db.joined}
	for k, c := range sp.keep {
		if c == 0 {
			delete(sp.db.logs, k)
		} else {
			sp.db.logs[k] = db.logs[k][:c]
		}
	}

	if err := sp.reviewJoint(db, nv); err != nil {
		return nil, err
	}
	if err := e.planForks(sp, db, nv); err != nil {
		return nil, err
	}
	if err := e.planRewrites(sp, db, nv, ref); err != nil {
		return nil, err
	}
	if err := e.planMoves(sp, db, strict, ref); err != nil {
		return nil, err
	}
	return sp, nil
}

// mapThread returns a thread's fork, or the thread.
func (sp *split) mapThread(t string) string {
	if f, ok := sp.th[t]; ok {
		return f
	}
	return t
}

// mapState maps a state: a forked worktree's state past its prefix is
// its fork's.
func (sp *split) mapState(r StateRef) StateRef {
	if f, ok := sp.wt[r.Worktree]; ok && r.Seq > f.p {
		return StateRef{Worktree: f.fork, Seq: r.Seq - f.p}
	}
	return r
}

// mapEvent maps a thread event. A fork's copy (copy) keeps only the
// worktrees in the split, as thread fork's copies do.
func (sp *split) mapEvent(ev Event, copy bool) Event {
	c := ev
	c.Batch = ""
	member := func(w string) bool { return sp.members[worktreeKey(w)] && !sp.follow[worktreeKey(w)] }
	if ev.Heads != nil {
		c.Heads = Heads{}
		for w, s := range ev.Heads {
			switch f, ok := sp.wt[w]; {
			case ok:
				c.Heads[f.fork] = max(0, s-f.p)
			case member(w) || !copy:
				c.Heads[w] = s
			}
		}
	}
	if ev.Worktree != "" {
		if f, ok := sp.wt[ev.Worktree]; ok {
			c.Worktree = f.fork
			if ev.Head != nil {
				h := max(0, *ev.Head-f.p)
				c.Head = &h
			}
		} else if copy && !member(ev.Worktree) {
			c.Head = nil
		}
	}
	list := func(ws []string, keepOthers bool) []string {
		if ws == nil {
			return nil
		}
		out := []string{}
		for _, w := range ws {
			if f, ok := sp.wt[w]; ok {
				out = append(out, f.fork)
			} else if keepOthers || member(w) {
				out = append(out, w)
			}
		}
		return out
	}
	c.Detached = list(ev.Detached, !copy)
	c.Left = list(ev.Left, !copy)
	c.Guests = list(ev.Guests, true)
	// A handover's other thread.
	if ev.From != "" {
		c.From = sp.mapThread(ev.From)
	}
	if ev.To != "" {
		c.To = sp.mapThread(ev.To)
	}
	sp.mapReview(&c)
	sp.mapVerdictNote(&c)
	return c
}

// mapVerdictNote maps the reference of a reviewed thread's note of a
// verdict (label "review", reference THREAD#EVENT, as AddVerdict
// writes it): when the review thread forked here and the verdict is
// past the common prefix, it is the fork's event of that number, and
// the original thread's event of that number is the remote line's,
// maybe another verdict. Read from the text's first line, as a
// review's records are.
func (sp *split) mapVerdictNote(ev *Event) {
	if ev.Kind != EventMessage || ev.Role != RoleSystem {
		return
	}
	line, rest, more := strings.Cut(ev.Text, "\n")
	ref, ok := strings.CutPrefix(line, "["+reviewLabel+"] ")
	if !ok {
		return
	}
	if ref, ok = strings.CutSuffix(ref, noteSays); !ok {
		return
	}
	id, n, ok := strings.Cut(ref, "#")
	seq, err := strconv.ParseInt(n, 10, 64)
	f, forked := sp.th[id]
	if !ok || err != nil || !forked || seq <= sp.pseq[threadKey(id)] || ref != fmt.Sprintf("%s#%d", id, seq) {
		return
	}
	mapped := fmt.Sprintf("%s#%d", f, seq)
	ev.Text = noteHeader(reviewLabel, mapped)
	if more {
		ev.Text += "\n" + rest
	}
	if ev.Ref != "" {
		ev.Ref = mapped
	}
}

// mapReview maps what a review's record (review.go) names, in the
// event's text and, where the event has it, its reference: the thread
// reviewed as a thread's parent is mapped (planRewrites), and the
// states as every state is (mapState). So a record keeps naming the
// files it was written about, a review whose reviewed thread or
// worktree was forked here still agrees with its lineage, and a
// verdict's pin never comes to mean the other line's state at the same
// sequence. The review thread a record names stays: a diverged
// review's fork is a fork of the review, where its records are
// history, as in any fork.
func (sp *split) mapReview(ev *Event) {
	r := ReviewRecordOf(ev)
	if r == nil {
		return
	}
	old := r.ref()
	if j := sp.joint[r.Review]; j != nil {
		// Its lineage is one: the reviewed thread and base both follow
		// this machine's line.
		if r.Of != nil && *r.Of == *j.Of {
			r.Of = &ThreadParent{Thread: sp.th[r.Of.Thread], Event: r.Of.Event}
		}
		if r.Base != nil && *r.Base == *j.Base {
			r.Base = &StateRef{Worktree: sp.wt[r.Base.Worktree].fork, Seq: r.Base.Seq - sp.wt[r.Base.Worktree].p}
		}
	} else {
		if r.Of != nil {
			if f, ok := sp.th[r.Of.Thread]; ok && r.Of.Event > sp.pseq[threadKey(r.Of.Thread)] {
				r.Of = &ThreadParent{Thread: f, Event: r.Of.Event}
			}
		}
		if r.Base != nil {
			n := sp.mapState(*r.Base)
			r.Base = &n
		}
	}
	if r.Candidate != nil {
		n := sp.mapState(*r.Candidate)
		r.Candidate = &n
	}
	ref := r.ref()
	if ref == old {
		return
	}
	_, rest, more := strings.Cut(ev.Text, "\n")
	ev.Text = noteHeader(r.label(), ref)
	if more {
		ev.Text += "\n" + rest
	}
	if ev.Ref != "" {
		ev.Ref = ref
	}
}

// ownLog is what a worktree record moving into its worktree's fork needs
// to map references to its own log.
type ownLog struct {
	p      int64
	atP    Manifest
	writes map[int64]map[string]*Entry // edit seq → path → what it wrote (prefix); 0 → the start
}

// mapRecord maps a record of a worktree's log; own is set when it moves
// into the worktree's fork. It reports whether anything changed.
func (sp *split) mapRecord(raw json.RawMessage, own *ownLog) (json.RawMessage, bool, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, false, err
	}
	delete(m, "batch")
	changed := own != nil
	set := func(k string, v any) error {
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		m[k] = data
		return nil
	}
	if own != nil {
		var seq int64
		if err := json.Unmarshal(m["seq"], &seq); err != nil {
			return nil, false, err
		}
		if err := set("seq", seq-own.p); err != nil {
			return nil, false, err
		}
	}
	if raw, ok := m["thread"]; ok {
		var t string
		if err := json.Unmarshal(raw, &t); err != nil {
			return nil, false, err
		}
		if f := sp.mapThread(t); f != t && (own != nil || !sp.creditsPrefix(t, m["event"])) {
			changed = true
			if err := set("thread", f); err != nil {
				return nil, false, err
			}
		}
	}
	if raw, ok := m["src"]; ok && !isNull(raw) {
		var r StateRef
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, false, err
		}
		if n := sp.mapState(r); n != r {
			changed = true
			if err := set("src", n); err != nil {
				return nil, false, err
			}
		}
	}
	if raw, ok := m["base"]; ok && !isNull(raw) {
		var b MergeBase
		if err := json.Unmarshal(raw, &b); err != nil {
			return nil, false, err
		}
		if b.State != nil {
			if n := sp.mapState(*b.State); n != *b.State {
				changed = true
				b.State = &n
				if err := set("base", b); err != nil {
					return nil, false, err
				}
			}
		}
	}
	if raw, ok := m["undo"]; ok && own != nil && !isNull(raw) {
		var undo []int64
		if err := json.Unmarshal(raw, &undo); err != nil {
			return nil, false, err
		}
		for i, s := range undo {
			// 0 names no record but keeps the edit a compensation.
			undo[i] = max(0, s-own.p)
		}
		if err := set("undo", undo); err != nil {
			return nil, false, err
		}
	}
	if raw, ok := m["paths"]; ok && own != nil && !isNull(raw) {
		var paths map[string]int64
		if err := json.Unmarshal(raw, &paths); err != nil {
			return nil, false, err
		}
		for path, s := range paths {
			switch {
			case s > own.p:
				paths[path] = s - own.p
			case own.samePrefixWrite(s, path):
				paths[path] = 0
			default:
				delete(paths, path)
			}
		}
		if len(paths) == 0 {
			delete(m, "paths")
		} else if err := set("paths", paths); err != nil {
			return nil, false, err
		}
	}
	out, err := json.Marshal(m)
	return out, changed, err
}

// creditsPrefix reports whether a record left in place, crediting
// forked thread t at event ev, credits an event of t's common prefix:
// that event is the same in both lines, so the credit stays. A record
// naming no event (0, or none: from before edits named theirs) is
// taken as this machine's line.
func (sp *split) creditsPrefix(t string, ev json.RawMessage) bool {
	if len(ev) == 0 || isNull(ev) {
		return false
	}
	var n int64
	if err := json.Unmarshal(ev, &n); err != nil {
		return false
	}
	return n > 0 && n <= sp.pseq[threadKey(t)]
}

// samePrefixWrite reports whether the worktree at the split point holds,
// at path, what edit s of its prefix wrote there.
func (o *ownLog) samePrefixWrite(s int64, path string) bool {
	w, ok := o.writes[s][path]
	if !ok {
		return false
	}
	cur, has := o.atP[path]
	if w == nil || !has {
		return w == nil && !has
	}
	return cur.Equal(w)
}

// encodeBatch encodes records as the lines of batch id.
func encodeBatch(id string, recs []json.RawMessage) (journalBatch, error) {
	jb := journalBatch{ID: id, Records: []json.RawMessage{}}
	for _, r := range recs {
		line, err := store.EncodeRecord(id, r)
		if err != nil {
			return jb, err
		}
		jb.Records = append(jb.Records, line)
	}
	obj, err := batchObject(id, jb.Records)
	if err != nil {
		return jb, err
	}
	jb.SHA = sha(obj)
	return jb, nil
}

// prefixWrites returns, per edit of the batches bs (read one at a
// time), the path it wrote and what it wrote (nil for a delete), when
// that is what the worktree holds there at the split point atP (what
// samePrefixWrite asks); a rename writes its old path too. Sequence 0 is
// the worktree's start: a record (an earlier split's) may bind a path
// there.
func prefixWrites(start, atP Manifest, bs []localBatch) (map[int64]map[string]*Entry, error) {
	out := map[int64]map[string]*Entry{0: {}}
	add := func(seq int64, p string, w *Entry) {
		cur, has := atP[p]
		if w == nil && has || w != nil && (!has || !cur.Equal(w)) {
			return
		}
		if out[seq] == nil {
			out[seq] = map[string]*Entry{}
		}
		out[seq][p] = w
	}
	for p, ent := range start {
		add(0, p, &ent)
	}
	err := eachRecord(bs, func(raw json.RawMessage) error {
		var h RecordHead
		if err := json.Unmarshal(raw, &h); err != nil {
			return err
		}
		if h.Kind != KindEdit {
			return nil
		}
		var ed Edit
		if err := json.Unmarshal(raw, &ed); err != nil {
			return err
		}
		// A later write of the same sequence replaces an earlier one's.
		delete(out, ed.Seq)
		add(ed.Seq, ed.Path, ed.After)
		if ed.From != "" {
			add(ed.Seq, ed.From, nil)
		}
		return nil
	})
	return out, err
}

// planForks plans each fork: its start, its log and its document.
func (e *Engine) planForks(sp *split, db *localDB, nv *remoteView) error {
	now := e.now()
	for _, k := range slices.Sorted(maps.Keys(sp.forked)) {
		kind, id, _ := parseObjectKey(k)
		fid := sp.forked[k]
		loc, c := db.logs[k], sp.keep[k]
		if kind == objWorktree {
			w := db.worktrees[id]
			st, err := e.StateAt(id, sp.pseq[k])
			if err != nil {
				return err
			}
			start, err := json.Marshal(Start{Manifest: st.Manifest})
			if err != nil {
				return err
			}
			st0, err := e.StateAt(id, 0)
			if err != nil {
				return err
			}
			writes, err := prefixWrites(st0.Manifest, st.Manifest, loc[:c])
			if err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
			own := &ownLog{p: sp.pseq[k], atP: st.Manifest, writes: writes}
			if sp.own == nil {
				sp.own = map[string]*ownLog{}
			}
			sp.own[id] = own
			startSHA, err := sp.stage.putObject(start)
			if err != nil {
				return err
			}
			jf := journalFork{Key: worktreeKey(fid), From: k, StartSHA: startSHA}
			replay := &State{Manifest: maps.Clone(st.Manifest)}
			// The forked part, one batch at a time: read, mapped,
			// replayed and staged.
			err = readBatches(loc[c:], func(_ int, raws []json.RawMessage) error {
				var recs []json.RawMessage
				for _, raw := range raws {
					out, _, err := sp.mapRecord(raw, own)
					if err != nil {
						return fmt.Errorf("%s: %w", k, err)
					}
					recs = append(recs, out)
				}
				jb, err := encodeBatch(store.NewID(store.PrefixBatch), recs)
				if err != nil {
					return err
				}
				for _, r := range jb.Records {
					if err := replay.apply(r); err != nil {
						return fmt.Errorf("the fork of %s doesn't replay: %w", id, err)
					}
				}
				if err := sp.stage.stageBatch(&jb); err != nil {
					return err
				}
				jf.Batches = append(jf.Batches, jb)
				return nil
			})
			if err != nil {
				return err
			}
			nw := &Worktree{
				ID: fid, Project: w.Project, Repo: w.Repo, Source: w.Source, Rev: w.Rev, BaseCommit: w.BaseCommit,
				ForkOrigin: &StateRef{Worktree: id, Seq: sp.pseq[k]}, Included: slices.Clone(w.Included),
				Gitlinks: w.Gitlinks, Created: now,
			}
			if w.Owner != "" {
				nw.Owner = sp.mapThread(w.Owner)
			}
			for _, r := range w.Reverts {
				if r > sp.pseq[k] {
					// A revert in the forked part (Worktree.Reverts),
					// at its place in the fork's log.
					nw.Reverts = append(nw.Reverts, r-sp.pseq[k])
				}
			}
			if jf.Doc, err = json.Marshal(nw); err != nil {
				return err
			}
			sp.forks = append(sp.forks, jf)
			continue
		}
		t := db.threads[id]
		// The fork's events are one batch: this holds one thread's.
		copies := make([]Event, 0, recordCount(loc))
		if err := eachEvent(loc, func(ev Event) error {
			copies = append(copies, sp.mapEvent(ev, true))
			return nil
		}); err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
		var last int64
		if n := len(copies); n > 0 {
			last = copies[n-1].Seq
		}
		owned := OwnedAt(copies, last)
		for _, wid := range slices.Sorted(maps.Keys(sp.wt)) {
			f := sp.wt[wid]
			if db.worktrees[wid].Owner != id {
				continue
			}
			if _, ok := owned[f.fork]; !ok {
				last++
				zero := int64(0)
				copies = append(copies, Event{Seq: last, Time: now, Kind: EventAttach, Worktree: f.fork, Head: &zero})
			}
		}
		// Local-only worktrees the thread owns are now the fork's.
		for _, wid := range slices.Sorted(maps.Keys(db.worktrees)) {
			if _, ok := sp.wt[wid]; ok || db.worktrees[wid].Owner != id {
				continue
			}
			if _, ok := owned[wid]; !ok {
				last++
				head := recordCount(db.logs[worktreeKey(wid)])
				copies = append(copies, Event{Seq: last, Time: now, Kind: EventAttach, Worktree: wid, Head: &head})
			}
		}
		jf := journalFork{Key: threadKey(fid), From: k}
		if len(copies) > 0 {
			var recs []json.RawMessage
			for i := range copies {
				data, err := json.Marshal(&copies[i])
				if err != nil {
					return err
				}
				recs = append(recs, data)
			}
			jb, err := encodeBatch(store.NewID(store.PrefixBatch), recs)
			if err != nil {
				return err
			}
			if err := sp.stage.stageBatch(&jb); err != nil {
				return err
			}
			jf.Batches = append(jf.Batches, jb)
		}
		title := t.Title
		if title != "" {
			title += " (diverged)"
		}
		var lastCommon int64
		if c > 0 {
			lastCommon = sp.pseq[k]
		}
		nt := &Thread{ID: fid, Title: title, Parent: &ThreadParent{Thread: id, Event: lastCommon}, Archived: t.Archived,
			Epoch: t.Epoch, Created: now, Shares: sp.mapShares(t.Shares)}
		var err error
		if jf.Doc, err = json.Marshal(nt); err != nil {
			return err
		}
		sp.forks = append(sp.forks, jf)
	}
	return nil
}

func (sp *split) mapShares(ws []string) []string {
	if ws == nil {
		return nil
	}
	out := make([]string, 0, len(ws))
	for _, w := range ws {
		if f, ok := sp.wt[w]; ok {
			w = f.fork
		}
		out = append(out, w)
	}
	return out
}

// reviewJoint finds the reviews here only whose reviewed thread T and
// base W both fork, when either the review's event in T or its base in
// W is past the common prefix (and the base is at or past W's): the
// review is of this machine's line, so its parent and records name T's
// fork and its base W's fork, together. Mapped one at a time, a review
// of T's prefix on a state of W past it would name T while its base is
// W's fork, which T's fork owns (docs/DESIGN.md, "The forks").
func (sp *split) reviewJoint(db *localDB, nv *remoteView) error {
	sp.joint = map[string]*ReviewRecord{}
	for _, id := range slices.Sorted(maps.Keys(db.threads)) {
		k := threadKey(id)
		t := db.threads[id]
		if _, onRemote := nv.Docs[k]; onRemote || t.Parent == nil {
			continue
		}
		if _, ok := sp.th[t.Parent.Thread]; !ok {
			continue
		}
		_, bs := localOnly(db, nv, k, k)
		var start *ReviewRecord
		err := eachEvent(bs, func(ev Event) error {
			if r := ReviewRecordOf(&ev); start == nil && r != nil && r.Kind == ReviewStart && r.Review == id {
				start = r
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
		if start == nil || start.Of == nil || start.Base == nil || *start.Of != *t.Parent {
			continue
		}
		w, ok := sp.wt[start.Base.Worktree]
		if !ok || start.Base.Seq < w.p {
			continue
		}
		if start.Of.Event > sp.pseq[threadKey(start.Of.Thread)] || start.Base.Seq > w.p {
			sp.joint[id] = start
		}
	}
	return nil
}

// jointCandidate returns the start record of the joint review whose
// candidate is worktree id, if any.
func (sp *split) jointCandidate(id string) *ReviewRecord {
	for _, r := range sp.joint {
		if r.Candidate != nil && r.Candidate.Worktree == id {
			return r
		}
	}
	return nil
}

// planRewrites rewrites in place the local-only part of every object
// that refers to the forks' lines, and the members the remote doesn't
// have.
func (e *Engine) planRewrites(sp *split, db *localDB, nv *remoteView, ref *RemoteRefusal) error {
	var keys []string
	for id := range db.threads {
		keys = append(keys, threadKey(id))
	}
	for id := range db.worktrees {
		keys = append(keys, worktreeKey(id))
	}
	for id := range db.projects {
		keys = append(keys, projectKey(id))
	}
	slices.Sort(keys)
	cutProjects := map[string]bool{}
	for k := range sp.cuts {
		if kind, id, _ := parseObjectKey(k); kind == objWorktree {
			cutProjects[db.worktrees[id].Project] = true
			sp.moves.Heads = append(sp.moves.Heads, id)
		}
	}
	for _, k := range keys {
		if _, ok := sp.forked[k]; ok {
			continue
		}
		kind, id, _ := parseObjectKey(k)
		_, onRemote := nv.Docs[k]
		// The document of an object the remote doesn't have.
		if !onRemote && kind != objProject {
			var out any
			changed := false
			if kind == objWorktree {
				w := *db.worktrees[id]
				if w.Owner != "" {
					if o := sp.mapThread(w.Owner); o != w.Owner {
						w.Owner, changed = o, true
					}
				}
				if w.ForkOrigin != nil {
					n := sp.mapState(*w.ForkOrigin)
					if j := sp.jointCandidate(id); j != nil && *w.ForkOrigin == *j.Base {
						n = StateRef{Worktree: sp.wt[j.Base.Worktree].fork, Seq: j.Base.Seq - sp.wt[j.Base.Worktree].p}
					}
					if n != *w.ForkOrigin {
						w.ForkOrigin, changed = &n, true
					}
				}
				out = &w
			} else {
				t := *db.threads[id]
				if t.Parent != nil {
					f, ok := sp.th[t.Parent.Thread]
					j := sp.joint[id]
					if ok && (t.Parent.Event > sp.pseq[threadKey(t.Parent.Thread)] || j != nil && *t.Parent == *j.Of) {
						t.Parent, changed = &ThreadParent{Thread: f, Event: t.Parent.Event}, true
					}
				}
				if sh := sp.mapShares(t.Shares); !slices.Equal(sh, t.Shares) {
					t.Shares, changed = sh, true
				}
				out = &t
			}
			if changed {
				data, err := json.Marshal(out)
				if err != nil {
					return err
				}
				sp.docs = append(sp.docs, journalDoc{Key: k, Doc: data})
				sp.addRewritten(k)
			}
		}
		lk := k
		if kind == objProject {
			lk = aliasesKey(id)
			if diverged(db.logs[lk], nv.Logs[lk]) {
				continue // the pull combines it (combineAliases)
			}
		}
		from, bs := localOnly(db, nv, k, lk)
		if kind == objProject {
			if _, ok := nv.Logs[lk]; ok || onRemote {
				c := commonPrefix(db.logs[lk], nv.Logs[lk])
				from, bs = c, db.logs[lk][c:]
			}
		}
		// Each batch is mapped as it is read: once to find the first
		// that changes, then again from it, encoded and staged one at a
		// time.
		mapBatch := func(raws []json.RawMessage) ([]json.RawMessage, bool, error) {
			var recs []json.RawMessage
			some := false
			for _, raw := range raws {
				var out json.RawMessage
				var changed bool
				var err error
				switch kind {
				case objWorktree:
					out, changed, err = sp.mapRecord(raw, nil)
				case objThread:
					var ev Event
					if err = json.Unmarshal(raw, &ev); err == nil {
						c := sp.mapEvent(ev, false)
						out, err = json.Marshal(&c)
						ev.Batch = ""
						orig, _ := json.Marshal(&ev)
						changed = !bytes.Equal(orig, out)
					}
				default:
					out, changed, err = sp.mapAlias(raw, db, nv)
				}
				if err != nil {
					return nil, false, fmt.Errorf("%s: %w", lk, err)
				}
				some = some || changed
				recs = append(recs, out)
			}
			return recs, some, nil
		}
		first := -1
		err := readBatches(bs, func(i int, raws []json.RawMessage) error {
			_, changed, err := mapBatch(raws)
			if err != nil {
				return err
			}
			if changed {
				first = i
				return errStopScan
			}
			return nil
		})
		if err != nil && !errors.Is(err, errStopScan) {
			return err
		}
		if first < 0 {
			continue
		}
		jl := journalLog{Key: lk, From: from + first}
		var replay *State
		if kind == objWorktree {
			st, err := e.StateAt(id, recordCount(db.logs[lk][:from+first]))
			if err != nil {
				return err
			}
			replay = st
		}
		err = readBatches(bs[first:], func(i int, raws []json.RawMessage) error {
			b := bs[first+i]
			jl.Cut = append(jl.Cut, viewBatch{ID: b.ID, SHA: b.SHA})
			recs, _, err := mapBatch(raws)
			if err != nil {
				return err
			}
			jb, err := encodeBatch(store.NewID(store.PrefixBatch), recs)
			if err != nil {
				return err
			}
			if replay != nil {
				for _, r := range jb.Records {
					if err := replay.apply(r); err != nil {
						ref.Damaged = append(ref.Damaged, fmt.Sprintf("%s (rewritten, it doesn't replay: %v)", k, err))
						break
					}
				}
			}
			if err := sp.stage.stageBatch(&jb); err != nil {
				return err
			}
			jl.Batches = append(jl.Batches, jb)
			return nil
		})
		if err != nil {
			return err
		}
		sp.rewrites = append(sp.rewrites, jl)
		sp.addRewritten(k)
		if kind == objWorktree {
			cutProjects[db.worktrees[id].Project] = true
			sp.moves.Heads = append(sp.moves.Heads, id)
		}
	}
	for p := range cutProjects {
		if p != "" && db.projects[p] != nil {
			sp.moves.Indexes = append(sp.moves.Indexes, p)
		}
	}
	slices.Sort(sp.moves.Heads)
	sp.moves.Heads = slices.Compact(sp.moves.Heads)
	slices.Sort(sp.moves.Indexes)
	return nil
}

func (sp *split) addRewritten(k string) {
	if !slices.Contains(sp.rewritten, k) {
		sp.rewritten = append(sp.rewritten, k)
	}
}

// mapAlias maps the spans of a commit alias record, which keeps its
// identity (first_batch) under the batch it moves to.
func (sp *split) mapAlias(raw json.RawMessage, db *localDB, nv *remoteView) (json.RawMessage, bool, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, false, err
	}
	if err := keepAliasIdentity(m); err != nil {
		return nil, false, err
	}
	changed := false
	if pr, ok := m["paths"]; ok && !isNull(pr) {
		var paths map[string][]AliasSpan
		if err := json.Unmarshal(pr, &paths); err != nil {
			return nil, false, err
		}
		for path, spans := range paths {
			var out []AliasSpan
			for _, s := range spans {
				f, ok := sp.wt[s.Worktree]
				switch {
				case !ok:
				case s.Seq > f.p:
					s.Worktree, s.Seq, changed = f.fork, s.Seq-f.p, true
				default:
					bound, moved, err := sp.commitBinding(db, s)
					if err != nil {
						return nil, false, err
					}
					switch {
					case bound:
					case moved:
						s.Worktree, s.Seq, changed = f.fork, 0, true
					default:
						changed = true
						continue
					}
				}
				out = append(out, s)
			}
			if len(out) == 0 {
				delete(paths, path)
			} else {
				paths[path] = out
			}
		}
		data, err := json.Marshal(paths)
		if err != nil {
			return nil, false, err
		}
		m["paths"] = data
	}
	out, err := json.Marshal(m)
	return out, changed, err
}

// commitBinding says how a span naming a forked worktree at or before
// its split point is bound: by a commit record in the prefix (bound), or
// by one that moves into the fork with that path mapped to its start
// (moved).
func (sp *split) commitBinding(db *localDB, s AliasSpan) (bound, moved bool, err error) {
	k := worktreeKey(s.Worktree)
	idx, ok := sp.bindings[s.Worktree]
	if !ok {
		idx = map[string][2]int{}
		loc := db.logs[k]
		err := readBatches(loc, func(i int, recs []json.RawMessage) error {
			for _, raw := range recs {
				var r CommitRecord
				if err := json.Unmarshal(raw, &r); err != nil {
					return err
				}
				if r.Kind != KindCommit {
					continue
				}
				for p, seq := range r.Paths {
					key := r.Commit + "\x00" + p + "\x00" + fmt.Sprint(seq)
					if at, seen := idx[key]; seen {
						idx[key] = [2]int{at[0], i}
					} else {
						idx[key] = [2]int{i, i}
					}
				}
			}
			return nil
		})
		if err != nil {
			return false, false, err
		}
		if sp.bindings == nil {
			sp.bindings = map[string]map[string][2]int{}
		}
		sp.bindings[s.Worktree] = idx
	}
	at, ok := idx[s.Commit+"\x00"+s.Path+"\x00"+fmt.Sprint(s.Seq)]
	if !ok {
		return false, false, nil
	}
	// One in the prefix binds it; else one that moves into the fork
	// with that path as it was at the split point.
	c := sp.keep[k]
	if at[0] < c {
		return true, false, nil
	}
	own := sp.own[s.Worktree]
	return false, own != nil && own.samePrefixWrite(s.Seq, s.Path), nil
}

// planMoves plans what of this machine's state follows the forks:
// checkouts, sessions, claims and guest marks.
func (e *Engine) planMoves(sp *split, db *localDB, strict bool, ref *RemoteRefusal) error {
	movedTo := map[string]string{} // checkout → fork
	stayedOnFork := map[string]bool{}
	forkCheckouts := map[string][]CheckoutRef{}
	for _, wid := range slices.Sorted(maps.Keys(sp.wt)) {
		f := sp.wt[wid]
		w := db.worktrees[wid]
		cos, err := e.Checkouts(w)
		if err != nil {
			return err
		}
		sp.stayed[wid] = []CheckoutRef{}
		for i, co := range cos {
			if co.Synced.Seq >= f.p {
				movedTo[co.ID] = f.fork
				forkCheckouts[f.fork] = append(forkCheckouts[f.fork], w.Checkouts[i])
				sp.moves.Checkouts = append(sp.moves.Checkouts, checkoutMove{ID: co.ID, From: wid, To: f.fork, Delta: f.p})
				sp.moved = append(sp.moved, co.ID+" → "+f.fork)
			} else {
				stayedOnFork[co.ID] = true
				sp.stayed[wid] = append(sp.stayed[wid], w.Checkouts[i])
			}
		}
		g, err := e.Guests(wid)
		if err != nil {
			return err
		}
		if strict && (len(g.Windows) > 0 || len(g.Suspects) > 0) {
			ref.Busy = append(ref.Busy, wid+" (a guest's tool may be writing in it)")
		}
		var dirty []string
		for _, c := range g.Dirty {
			if movedTo[c] != "" {
				dirty = append(dirty, c)
			}
		}
		if len(dirty) > 0 {
			sp.moves.Guests = append(sp.moves.Guests, guestMove{From: wid, To: f.fork, Checkouts: dirty})
		}
	}
	// A member rewritten in place (only here), and a follower, change
	// owner too: a guest's tool still open in one is as busy.
	busyKeys := slices.Concat(slices.Collect(maps.Keys(sp.members)), slices.Collect(maps.Keys(sp.follow)))
	slices.Sort(busyKeys)
	for _, k := range busyKeys {
		kind, wid, _ := parseObjectKey(k)
		if _, ok := sp.wt[wid]; kind != objWorktree || ok || !strict {
			continue
		}
		g, err := e.Guests(wid)
		if err != nil {
			return err
		}
		if len(g.Windows) > 0 || len(g.Suspects) > 0 {
			ref.Busy = append(ref.Busy, wid+" (a guest's tool may be writing in it)")
		}
	}
	// The forks list the checkouts that move to them.
	for i := range sp.forks {
		kind, fid, _ := parseObjectKey(sp.forks[i].Key)
		if kind != objWorktree || len(forkCheckouts[fid]) == 0 {
			continue
		}
		var w Worktree
		if err := json.Unmarshal(sp.forks[i].Doc, &w); err != nil {
			return err
		}
		w.Checkouts = forkCheckouts[fid]
		data, err := json.Marshal(&w)
		if err != nil {
			return err
		}
		sp.forks[i].Doc = data
	}
	sessions, err := e.Sessions()
	if err != nil {
		return err
	}
	for _, s := range sessions {
		joins := false
		for _, g := range s.Guests {
			if movedTo[g.Checkout] != "" {
				joins = true
			}
		}
		f, forked := sp.th[s.Thread]
		// A returning session whose return's worktree splits: the
		// checkout it returns from went to the fork, or stayed.
		retMoved := ""
		if s.Return != nil {
			if _, splits := sp.wt[s.Return.Worktree]; splits {
				retMoved = movedTo[s.Checkout]
			}
		}
		switch {
		case (forked || s.Thread != "" && sp.members[threadKey(s.Thread)]) && stayedOnFork[s.Checkout]:
			// Its thread forked, or was rewritten in place: either way
			// its checkout stays on the line the remote's history takes.
			sp.moves.Sessions = append(sp.moves.Sessions, sessionMove{Agent: s.Agent, ID: s.ID, Thread: s.Thread, Unbind: true})
		case retMoved != "" && !forked && sp.members[threadKey(s.Thread)]:
			// Its thread is rewritten in place: under its own ID it
			// follows this machine's line, its checkout's, and so does
			// its return.
			sp.moves.Sessions = append(sp.moves.Sessions, sessionMove{Agent: s.Agent, ID: s.ID, Thread: s.Thread, To: s.Thread, Return: retMoved})
		case retMoved != "" && !forked:
			// Its checkout went with this machine's line, its thread
			// stayed on the remote's: a return would hand the remote's
			// line back.
			sp.moves.Sessions = append(sp.moves.Sessions, sessionMove{Agent: s.Agent, ID: s.ID, Thread: s.Thread, Unbind: true, Why: UnboundSplitReturn})
		case forked:
			sp.moves.Sessions = append(sp.moves.Sessions, sessionMove{Agent: s.Agent, ID: s.ID, Thread: s.Thread, To: f, Return: retMoved})
		case joins:
			sp.moves.Sessions = append(sp.moves.Sessions, sessionMove{Agent: s.Agent, ID: s.ID, Thread: s.Thread, To: s.Thread})
		}
	}
	claims := filepath.Join(e.s.Root(), "claims")
	ents, err := os.ReadDir(claims)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, ent := range ents {
		co, ok := strings.CutSuffix(ent.Name(), ".json")
		if !ok || store.IsTemp(ent.Name()) || !store.HasPrefix(co, store.PrefixCheckout) {
			continue
		}
		c, err := e.ClaimAt(co)
		if err != nil || c == nil {
			continue
		}
		if _, ok := sp.th[c.Thread]; ok || movedTo[co] != "" {
			sp.moves.Claims = append(sp.moves.Claims, co)
		}
	}
	if !strict {
		return nil
	}
	// No adopt or workspace intent may name what the split changes.
	var ids []string
	for k := range sp.members {
		_, id, _ := parseObjectKey(k)
		ids = append(ids, id)
	}
	for _, k := range sp.rewritten {
		_, id, _ := parseObjectKey(k)
		ids = append(ids, id)
	}
	ids = append(ids, slices.Collect(maps.Keys(movedTo))...)
	for _, dir := range []string{"adopt", "workspaces"} {
		ents, err := os.ReadDir(filepath.Join(e.s.Root(), dir))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, ent := range ents {
			if ent.IsDir() || store.IsTemp(ent.Name()) {
				continue
			}
			data, err := os.ReadFile(filepath.Join(e.s.Root(), dir, ent.Name()))
			if err != nil {
				return err
			}
			for _, id := range ids {
				if bytes.Contains(data, []byte(`"`+id+`"`)) {
					ref.Busy = append(ref.Busy, fmt.Sprintf("%s (an unfinished %s record names it)", id, strings.TrimSuffix(dir, "s")))
				}
			}
		}
	}
	return nil
}

// memberDoc returns the document a forked member keeps: the remote's
// portable fields over its own, and, for a worktree, the checkouts that
// stayed.
func (sp *split) memberDoc(db *localDB, k string, rem doc) (json.RawMessage, error) {
	kind, id, _ := parseObjectKey(k)
	if kind == objWorktree {
		w := *db.worktrees[id]
		if err := applyPortable(&w, rem, worktreeFields); err != nil {
			return nil, err
		}
		db.keptProject(id, &w)
		w.Checkouts = sp.stayed[id]
		if len(w.Checkouts) == 0 {
			w.Checkouts = nil
		}
		// The original takes the remote's reverts (Worktree.Reverts),
		// plus this machine's in the common prefix; those past it went
		// with the part cut off to the fork.
		for _, r := range db.worktrees[id].Reverts {
			if r <= sp.pseq[k] && !slices.Contains(w.Reverts, r) {
				w.Reverts = append(w.Reverts, r)
			}
		}
		slices.Sort(w.Reverts)
		return json.Marshal(&w)
	}
	return db.updatedObject(k, rem)
}

// applySplit applies a journal's forks, moves and cuts: steps 1 to 3 of
// docs/DESIGN.md, "Divergence". held holds every lock they need.
func (e *Engine) applySplit(held *store.Locks, j *pullJournal, st *pullStage) error {
	// 1. Forks: starts, logs, threads, then worktrees (which publish).
	for _, jf := range j.Forks {
		kind, id, _ := parseObjectKey(jf.Key)
		if kind != objWorktree {
			continue
		}
		if err := e.atStep("remote-split-forks"); err != nil {
			return err
		}
		data, err := j.start(st, jf.Start, jf.StartSHA)
		if err != nil {
			return fmt.Errorf("the start of %s: %w", jf.Key, err)
		}
		p, err := e.worktreePath(id, StartFile)
		if err != nil {
			return err
		}
		if have, err := os.ReadFile(p); err != nil || !bytes.Equal(have, data) {
			if err := e.s.WriteFile(p, data, 0o644); err != nil {
				return err
			}
		}
	}
	for _, jf := range j.Forks {
		log, err := e.logOf(jf.Key)
		if err != nil {
			return err
		}
		if err := e.completeLog(held, log, journalLog{Key: jf.Key, Batches: jf.Batches}, j.loader(st)); err != nil {
			return err
		}
	}
	for _, rank := range []string{objThread, objWorktree} {
		for _, jf := range j.Forks {
			if kind, _, _ := parseObjectKey(jf.Key); kind != rank {
				continue
			}
			if err := e.atStep("remote-split-forks"); err != nil {
				return err
			}
			p, err := e.docPath(jf.Key)
			if err != nil {
				return err
			}
			if err := e.s.WriteJSON(p, jf.Doc); err != nil {
				return err
			}
		}
	}
	// 2. Moves.
	if m := j.Moves; m != nil {
		moved := map[string]string{}
		for _, mv := range m.Checkouts {
			moved[mv.ID] = mv.To
			if err := e.atStep("remote-split-moves"); err != nil {
				return err
			}
			co, err := e.Checkout(mv.ID)
			if err != nil {
				return err
			}
			if co.Worktree != mv.From {
				continue // moved already
			}
			co.Worktree = mv.To
			co.Synced.Seq -= mv.Delta
			if co.Synced.Seq < 0 {
				co.Synced.Seq = 0
			}
			if err := e.saveCheckout(co); err != nil {
				return err
			}
		}
		for _, mv := range m.Sessions {
			if err := e.atStep("remote-split-moves"); err != nil {
				return err
			}
			s, err := e.Session(mv.Agent, mv.ID)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if s.Thread == mv.Thread {
				if mv.Unbind {
					why := UnboundSplit
					if mv.Why != "" {
						why = mv.Why
					}
					if s.Unbound == why {
						continue
					}
					// Unbound, it returns no longer.
					s.Unbound, s.Lease, s.Return, s.Shared = why, nil, nil, nil
				} else {
					s.Thread = mv.To
					if mv.Return != "" && s.Return != nil {
						s.Return.Worktree = mv.Return
					}
				}
			}
			for i, g := range s.Guests {
				if to := moved[g.Checkout]; to != "" {
					s.Guests[i].Worktree = to
				}
			}
			if err := e.SaveSession(s); err != nil {
				return err
			}
		}
		for _, gm := range m.Guests {
			from, err := e.Guests(gm.From)
			if err != nil {
				return err
			}
			to, err := e.Guests(gm.To)
			if err != nil {
				return err
			}
			for _, c := range gm.Checkouts {
				if !slices.Contains(to.Dirty, c) {
					to.Dirty = append(to.Dirty, c)
				}
			}
			from.Dirty = slices.DeleteFunc(from.Dirty, func(c string) bool { return slices.Contains(gm.Checkouts, c) })
			if err := e.saveGuestsHeld(held, gm.To, to); err != nil {
				return err
			}
			if err := e.saveGuestsHeld(held, gm.From, from); err != nil {
				return err
			}
		}
		for _, co := range m.Claims {
			if err := e.RemoveClaimHeld(held, co); err != nil {
				return err
			}
		}
		// 3. Cuts: the caches of offsets first.
		for _, wt := range m.Heads {
			p, err := e.worktreePath(wt, HeadFile)
			if err != nil {
				return err
			}
			if err := e.s.RemoveFile(p); err != nil {
				return err
			}
		}
		for _, proj := range m.Indexes {
			dir, err := e.s.ProjectDir(proj)
			if err != nil {
				return err
			}
			if err := e.s.RemoveFile(filepath.Join(dir, CommitsIndexFile)); err != nil {
				return err
			}
		}
	}
	for _, jl := range j.Logs {
		if len(jl.Cut) == 0 {
			continue
		}
		log, err := e.logOf(jl.Key)
		if err != nil {
			return err
		}
		local, err := e.readLog(log)
		if err != nil {
			return err
		}
		if len(local) < jl.From {
			return fmt.Errorf("%w: %s has %d batches, fewer than the split keeps (%d)", store.ErrLogCorrupt, jl.Key, len(local), jl.From)
		}
		tail := local[jl.From:]
		if !sameBatches(tail, jl.Cut) {
			continue // cut already; completeLog checks what follows
		}
		step := "remote-split-cut"
		if kind, _, _ := parseLogKey(jl.Key); kind == objProject {
			step = "remote-aliases-cut"
		}
		if err := e.atStep(step); err != nil {
			return err
		}
		var end int64
		if jl.From > 0 {
			end = local[jl.From-1].End
		}
		if err := log.Truncate(held, end); err != nil {
			return err
		}
	}
	return nil
}

func sameBatches(a []localBatch, b []viewBatch) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].SHA != b[i].SHA {
			return false
		}
	}
	return true
}

// completeLog appends the batches of jl the log lacks: its batches past
// jl.From must be a prefix of jl's.
func (e *Engine) completeLog(held *store.Locks, log *store.Log, jl journalLog, load func(journalBatch) ([]json.RawMessage, error)) error {
	local, err := e.readLog(log)
	if err != nil {
		return err
	}
	if len(local) < jl.From {
		return fmt.Errorf("%w: %s has %d batches, fewer than the pull's %d", ErrRemoteChanged, jl.Key, len(local), jl.From)
	}
	have := local[jl.From:]
	if len(have) > len(jl.Batches) {
		return fmt.Errorf("%w: %s has batches the pull didn't plan", store.ErrLogCorrupt, jl.Key)
	}
	for i, b := range have {
		if b.ID != jl.Batches[i].ID || b.SHA != jl.Batches[i].SHA {
			return fmt.Errorf("%w: %s has batch %s where the pull planned %s", store.ErrLogCorrupt, jl.Key, b.ID, jl.Batches[i].ID)
		}
	}
	for _, b := range jl.Batches[len(have):] {
		if err := e.atStep("remote-pull-append"); err != nil {
			return err
		}
		records, err := load(b)
		if err != nil {
			return err
		}
		recs := make([]any, len(records))
		for i, r := range records {
			recs[i] = r
		}
		if _, err := log.Append(held, b.ID, recs); err != nil {
			return err
		}
	}
	return nil
}

// splitLocks returns the locks applying a journal's split needs besides
// its logs' and documents'.
func splitLocks(j *pullJournal) []store.LockKey {
	var keys []store.LockKey
	for _, jf := range j.Forks {
		keys = append(keys, lockKeyOf(jf.Key))
	}
	if m := j.Moves; m != nil {
		for _, mv := range m.Checkouts {
			keys = append(keys, store.CheckoutLock(mv.ID), store.WorktreeLock(mv.From), store.WorktreeLock(mv.To))
		}
		for _, mv := range m.Sessions {
			keys = append(keys, store.ThreadLock(mv.Thread))
			if mv.To != "" {
				keys = append(keys, store.ThreadLock(mv.To))
			}
		}
		for _, gm := range m.Guests {
			keys = append(keys, store.WorktreeLock(gm.From), store.WorktreeLock(gm.To))
		}
		for _, co := range m.Claims {
			keys = append(keys, store.CheckoutLock(co))
		}
		for _, wt := range m.Heads {
			keys = append(keys, store.WorktreeLock(wt))
		}
		for _, p := range m.Indexes {
			keys = append(keys, store.ProjectLock(p))
		}
	}
	return keys
}

// addTo adds the split to a planned pull's journal: the cuts of the
// members' logs (to the pull's appends of their remote batches, or on
// their own), the rewritten logs and documents, the forks and the moves.
func (sp *split) addTo(j *pullJournal, plan *pullPlan) error {
	for _, k := range slices.Sorted(maps.Keys(sp.cuts)) {
		i := slices.IndexFunc(j.Logs, func(l journalLog) bool { return l.Key == k })
		if i < 0 {
			j.Logs = append(j.Logs, journalLog{Key: k, From: sp.keep[k], Cut: sp.cuts[k], Batches: []journalBatch{}})
			continue
		}
		if j.Logs[i].From != sp.keep[k] {
			return fmt.Errorf("splitting %s: the pull appends after batch %d, the split keeps %d", k, j.Logs[i].From, sp.keep[k])
		}
		j.Logs[i].Cut = sp.cuts[k]
	}
	for _, rw := range sp.rewrites {
		if slices.ContainsFunc(j.Logs, func(l journalLog) bool { return l.Key == rw.Key }) {
			return fmt.Errorf("splitting: %s is both pulled and rewritten", rw.Key)
		}
		j.Logs = append(j.Logs, rw)
	}
	j.Docs = append(j.Docs, sp.docs...)
	j.Forks = sp.forks
	if m := sp.moves; len(m.Checkouts)+len(m.Sessions)+len(m.Claims)+len(m.Guests)+len(m.Heads)+len(m.Indexes) > 0 {
		j.Moves = m
	}
	return nil
}

const (
	sideOurs   = "ours"
	sideTheirs = "theirs"
)

// settler matches conflicting fields with pull's --ours and --theirs.
type settler struct {
	specs []settleSpec
}

type settleSpec struct {
	side, id, field string // id "" is all; field "" is every field
	text            string
	used            bool
}

func newSettler(opts PullOptions) (*settler, error) {
	s := &settler{}
	for _, g := range []struct {
		side  string
		specs []string
	}{{sideOurs, opts.Ours}, {sideTheirs, opts.Theirs}} {
		for _, text := range g.specs {
			sp := settleSpec{side: g.side, text: text}
			if text != "all" {
				t := text
				for _, kind := range []string{objWorktree, objThread, objProject} {
					t = strings.TrimPrefix(t, kind+"/")
				}
				var dot bool
				sp.id, sp.field, dot = strings.Cut(t, ".")
				if sp.id == "" || store.CheckObjectID(sp.id) != nil || dot && sp.field == "" {
					return nil, fmt.Errorf("--%s %q: not ID.FIELD, ID or all", g.side, text)
				}
			}
			s.specs = append(s.specs, sp)
		}
	}
	return s, nil
}

// side returns how the conflict in field of the object k is settled: ""
// if no spec names it. Owner, epoch and a project's fields can't be
// settled: a spec naming one alone is an error.
func (s *settler) side(k, field string) (string, error) {
	kind, id, _ := parseObjectKey(k)
	fixed := kind == objProject || field == "owner" || field == "epoch"
	side := ""
	for i := range s.specs {
		sp := &s.specs[i]
		if sp.id != "" && sp.id != id || sp.field != "" && sp.field != field {
			continue
		}
		if fixed {
			if sp.field != "" {
				sp.used = true
				if kind == objProject {
					return "", fmt.Errorf("a project's fields can't be settled")
				}
				return "", fmt.Errorf("%s goes with the threads' events: pull --fork splits it instead", field)
			}
			continue
		}
		if side != "" && side != sp.side {
			sp.used = true
			return "", fmt.Errorf("both --ours and --theirs name it")
		}
		side, sp.used = sp.side, true
	}
	return side, nil
}

// unused returns an error naming the specs that settled nothing.
func (s *settler) unused() error {
	var bad []string
	for _, sp := range s.specs {
		if !sp.used {
			bad = append(bad, "--"+sp.side+" "+sp.text)
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("%s: no conflicting field to settle there", strings.Join(bad, ", "))
	}
	return nil
}
