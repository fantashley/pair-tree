package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/fantashley/pair-tree/internal/gitx"
)

// PushSelection chooses what a push publishes: everything (All), or the
// union of the projects, threads and worktrees named, closed over what
// they refer to (docs/DESIGN.md, "Push selections"). A selection naming
// nothing publishes everything, as All does.
type PushSelection struct {
	All       bool     `json:"all,omitempty"`
	Projects  []string `json:"projects,omitempty"`
	Threads   []string `json:"threads,omitempty"`
	Worktrees []string `json:"worktrees,omitempty"`
}

func (s PushSelection) everything() bool {
	return s.All || len(s.Projects)+len(s.Threads)+len(s.Worktrees) == 0
}

// PushInclusion is an object a selection publishes, and what brought it
// in: "selected" for a root, else the reference.
type PushInclusion struct {
	Key string `json:"key"`
	Why string `json:"why"`
}

// publication is what a push publishes: every object (all), or those in
// objs, with the alias logs of the projects in aliases.
type publication struct {
	all     bool
	objs    map[string]bool
	aliases map[string]bool
	why     map[string]pubWhy
	// withheld are the out-of-scope threads a restricted remote's
	// credits leave as IDs, and the reference that named each.
	withheld map[string]string
	// scope is the restricted remote's, if any, and sel what its list
	// made of an empty selection.
	scope *remoteScope
	sel   *PushSelection
	// deferred counts the references and roots a pull left for a later
	// round, their scope waiting on events still to download.
	deferred int
	// skip are the objects deleted on the remote, never published
	// again.
	skip map[string]bool
	// left is what the push leaves out because it needs history the
	// remote deleted, and omitted the left-out roots and alias logs a
	// selection dropped (docs/DESIGN.md, "Left out of a push").
	left    *leftOut
	omitted map[string]string
}

// pubWhy is what brought an object into a publication: from the object
// whose reference ref names it, or nothing for a root.
type pubWhy struct {
	from, ref string
}

func (p *publication) has(k string) bool {
	return !p.skip[k] && !p.isLeft(k) && (p.all || p.objs[k])
}

// isLeft reports whether k is left out for needing deleted history.
func (p *publication) isLeft(k string) bool {
	if p.left == nil {
		return false
	}
	_, ok := p.left.objs[k]
	return ok
}

// aliasLeft reports whether project id's alias-log append is left out
// for a span naming history the remote deleted.
func (p *publication) aliasLeft(id string) bool {
	return p.left != nil && p.left.aliases[id] != ""
}

// publishesLog reports whether the log lk is published.
func (p *publication) publishesLog(lk string) bool {
	if p.skip[objectOfLog(lk)] || p.isLeft(objectOfLog(lk)) {
		return false
	}
	kind, id, err := parseLogKey(lk)
	if err != nil {
		return false
	}
	if kind == objProject && p.aliasLeft(id) {
		return false
	}
	if p.all {
		return true
	}
	if kind == objProject {
		return p.aliases[id]
	}
	return p.objs[lk]
}

// leftOutList lists what the push leaves out for needing deleted
// history: everything left out for --all, else the roots and alias logs
// the selection dropped.
func (p *publication) leftOutList() []PushInclusion {
	if p.all {
		return p.left.list()
	}
	var out []PushInclusion
	for _, k := range slices.Sorted(mapsKeys(p.omitted)) {
		out = append(out, PushInclusion{Key: k, Why: p.omitted[k]})
	}
	return out
}

// chain describes how k was reached: "k ← ref ← …".
func (p *publication) chain(k string) string {
	parts := []string{k}
	for seen := map[string]bool{}; !seen[k]; {
		seen[k] = true
		w, ok := p.why[k]
		if !ok || w.from == "" {
			break
		}
		parts = append(parts, w.ref)
		k = w.from
	}
	return strings.Join(parts, " ← ")
}

// inclusions lists the selection's objects and what brought each in.
func (p *publication) inclusions() []PushInclusion {
	if p.all {
		return nil
	}
	out := []PushInclusion{}
	for _, k := range slices.Sorted(mapsKeys(p.objs)) {
		w := p.why[k]
		why := "selected"
		if w.from != "" {
			why = w.ref
		}
		if kind, id, _ := parseObjectKey(k); kind == objProject && !p.aliases[id] {
			why += " (document only)"
		}
		out = append(out, PushInclusion{Key: k, Why: why})
	}
	return out
}

// withheldList lists the threads a restricted remote's credits left as
// IDs.
func (p *publication) withheldList() []PushInclusion {
	var out []PushInclusion
	for _, k := range slices.Sorted(mapsKeys(p.withheld)) {
		out = append(out, PushInclusion{Key: k, Why: p.withheld[k]})
	}
	return out
}

// Kinds of reference (docs/DESIGN.md, "Push selections", References).
type refKind int

const (
	refReplay    refKind = iota // pull needs it: gone here is damage
	refOwnership                // always published with what refers to it
	refCredit                   // a thread at an event
	refHead                     // a worktree at a sequence
	refTie                      // a restricted remote's: a worktree tied to a thread
	refParent                   // a thread's parent at its event
	refRevert                   // a revert's edit names its thread at its revert event
	refHandover                 // a handover's other thread: as refOwnership, but an ID once deleted on the remote
	refAlias                    // a commit alias span's worktree: as refHead, but an ID once deleted on the remote
)

// selector computes a publication from a snapshot of PairDB and the
// remote's view.
type selector struct {
	e       *Engine
	db      *localDB
	view    *remoteView
	pub     *publication
	ref     *RemoteRefusal
	allowed map[string]bool // projects a reference may add worktrees of
	queue   []string
	reach   map[string]int64            // log → the highest seq the remote holds; -1 when it diverged
	reverts map[string]*threadReverts   // thread → its revert events
	binds   map[string]map[string]int64 // worktree → commit\x00path\x00seq → the commit record's seq
	// changes maps a worktree to the threads with ownership changes
	// naming it that the remote doesn't hold.
	changes map[string][]string
	crossed map[string]bool // worktrees already refused as another project's
	scope   *remoteScope    // a restricted remote's, else nil
	// left is what the push leaves out for needing deleted history.
	left *leftOut
	// edges, when set, collects every reference, target first, in place
	// of following it (leftOutOf).
	edges map[string][]depEdge
	// tombReach caches frozenReach per tombstone.
	tombReach map[string]int64
}

// ProjectOfFolder returns the project of the repository around dir: its
// checkout's worktree's, else the one its identity names.
func (e *Engine) ProjectOfFolder(ctx context.Context, dir string) (string, error) {
	top, err := gitx.TopLevel(ctx, dir)
	if err != nil {
		return "", err
	}
	repo, err := gitx.Open(ctx, top)
	if err != nil {
		return "", err
	}
	id, _, _, err := e.projectOfRepo(ctx, top, repo)
	return id, err
}

// selectPush computes what sel publishes, as of the snapshot db. On a
// restricted remote (scope set) everything is what its list allows, and
// every reference is checked against it.
func (e *Engine) selectPush(db *localDB, view *remoteView, sel PushSelection, scope *remoteScope) (*publication, error) {
	var listed *PushSelection
	if scope != nil && sel.everything() {
		var err error
		if sel, err = scope.selection(false); err != nil {
			return nil, err
		}
		// What the remote deleted isn't its list's any more.
		sel.Threads = slices.DeleteFunc(sel.Threads, func(t string) bool { return view.isGone(threadKey(t)) })
		sel.Worktrees = slices.DeleteFunc(sel.Worktrees, func(w string) bool { return view.isGone(worktreeKey(w)) })
		listed = &sel
	}
	left, err := e.leftOutOf(db, view, scope)
	if err != nil {
		return nil, err
	}
	omitted := map[string]string{}
	if listed != nil && left != nil {
		// The list's thread roots are implicit: what needs deleted
		// history is left out, not refused.
		drop := func(k string) bool {
			why, ok := left.objs[k]
			if ok {
				omitted[k] = why
			}
			return ok
		}
		sel.Threads = slices.DeleteFunc(sel.Threads, func(t string) bool { return drop(threadKey(t)) })
		sel.Worktrees = slices.DeleteFunc(sel.Worktrees, func(w string) bool { return drop(worktreeKey(w)) })
	}
	if listed != nil && sel.everything() {
		p := emptyPublication(scope) // nothing of the list here
		p.left, p.omitted = left, omitted
		return p, nil
	}
	for _, t := range sel.Threads {
		if view.isDeleted(threadKey(t)) {
			return nil, fmt.Errorf("thread %s is %w: it can't be pushed there again", t, ErrDeletedOnRemote)
		}
	}
	for _, w := range sel.Worktrees {
		if view.isDeleted(worktreeKey(w)) {
			return nil, fmt.Errorf("worktree %s is %w: it can't be pushed there again", w, ErrDeletedOnRemote)
		}
		if view.isTombstoned(worktreeKey(w)) {
			return nil, fmt.Errorf("worktree %s is %w: its history there is frozen, and work recorded in it since stays here", w, ErrTombstonedOnRemote)
		}
	}
	if left != nil && listed == nil {
		// Named outright: refuse, with the chain to what was deleted.
		named := &RemoteRefusal{Op: "push"}
		for _, k := range slices.Concat(keysOf(sel.Threads, threadKey), keysOf(sel.Worktrees, worktreeKey)) {
			if why, ok := left.objs[k]; ok {
				named.DeletedRemote = append(named.DeletedRemote, fmt.Sprintf("%s (selected; it needs %s)", k, why))
			}
		}
		if !named.empty() {
			return nil, named
		}
	}
	var skip map[string]bool
	if view.anyGone() {
		skip = map[string]bool{}
		for k := range view.Deleted {
			skip[k] = true
		}
		for k := range view.Tombstoned {
			skip[k] = true
		}
	}
	if sel.everything() {
		pub := &publication{all: true, skip: skip, left: left, withheld: map[string]string{}}
		if left != nil {
			pub.withheld = left.withheld
		}
		return pub, nil
	}
	s := &selector{
		e: e, db: db, view: view, scope: scope, left: left,
		pub:     emptyPublication(scope, skip),
		ref:     &RemoteRefusal{Op: "push"},
		allowed: map[string]bool{},
		reach:   map[string]int64{},
		reverts: map[string]*threadReverts{},
		binds:   map[string]map[string]int64{},
		crossed: map[string]bool{},
	}
	s.pub.left, s.pub.omitted = left, omitted
	if err := s.indexChanges(); err != nil {
		return nil, err
	}
	// The roots.
	var roots []string
	root := func(k string) {
		if view.isGone(k) {
			return // never published again
		}
		if left != nil {
			if why, ok := left.objs[k]; ok {
				omitted[k] = why // left out, listed (named roots refused above)
				return
			}
		}
		if !s.pub.objs[k] {
			s.pub.objs[k] = true
			roots = append(roots, k)
		}
	}
	rootWorktree := func(id string) {
		root(worktreeKey(id))
		s.allowed[db.projectOf(db.worktrees[id].Project)] = true
	}
	for _, p := range sel.Projects {
		if db.projects[p] == nil {
			return nil, fmt.Errorf("%w: project %s", ErrNotFound, p)
		}
		root(projectKey(p))
		if left != nil && left.aliases[p] != "" {
			omitted[aliasesKey(p)] = left.aliases[p]
		} else {
			s.pub.aliases[p] = true
		}
		s.allowed[p] = true
		// A project joined into it that is here again is its history
		// under another ID.
		for _, d := range db.droppedInto(p) {
			if db.projects[d] == nil {
				continue
			}
			root(projectKey(d))
			if left != nil && left.aliases[d] != "" {
				omitted[aliasesKey(d)] = left.aliases[d]
			} else {
				s.pub.aliases[d] = true
			}
		}
		mine := map[string]bool{}
		for _, id := range slices.Sorted(mapsKeys(db.worktrees)) {
			w := db.worktrees[id]
			if db.projectOf(w.Project) != p {
				continue
			}
			if w.Tombstone {
				// A tombstone the remote keeps too is never a root, but
				// the kept conversations that owned it are the project's.
				if view.isTombstoned(worktreeKey(id)) {
					mine[id] = true
				}
				continue
			}
			mine[id] = true
			rootWorktree(id)
			if w.Owner != "" && db.threads[w.Owner] != nil {
				root(threadKey(w.Owner))
			}
		}
		// Threads whose events recorded one of them as owned: the
		// worktrees' earlier conversations.
		for _, t := range slices.Sorted(mapsKeys(db.threads)) {
			err := eachRecord(db.logs[threadKey(t)], func(raw json.RawMessage) error {
				var ev Event
				if err := json.Unmarshal(raw, &ev); err != nil {
					return fmt.Errorf("%s: %w", threadKey(t), err)
				}
				if ownershipChange(ev) && mine[ev.Worktree] {
					root(threadKey(t))
					return errStopScan
				}
				for w := range ev.Heads {
					if mine[w] {
						root(threadKey(t))
						return errStopScan
					}
				}
				return nil
			})
			if err != nil && !errors.Is(err, errStopScan) {
				return nil, err
			}
		}
	}
	for _, t := range sel.Threads {
		th := db.threads[t]
		if th == nil {
			return nil, fmt.Errorf("%w: thread %s", ErrNotFound, t)
		}
		root(threadKey(t))
		for _, id := range slices.Sorted(mapsKeys(db.worktrees)) {
			if db.worktrees[id].Owner == t {
				rootWorktree(id)
			}
		}
		for _, id := range th.Shares {
			if db.worktrees[id] != nil {
				rootWorktree(id)
			}
		}
	}
	for _, id := range sel.Worktrees {
		if db.worktrees[id] == nil {
			return nil, fmt.Errorf("%w: worktree %s", ErrNotFound, id)
		}
		rootWorktree(id)
	}
	slices.Sort(roots)
	if scope != nil {
		var err error
		if roots, err = scopeRoots(scope, s.pub, roots, s.ref); err != nil {
			return nil, err
		}
	}
	s.queue = roots
	for len(s.queue) > 0 {
		k := s.queue[0]
		s.queue = s.queue[1:]
		if err := s.follow(k); err != nil {
			return nil, err
		}
	}
	if scope != nil && s.ref.empty() {
		if err := scopeCheck(scope, s.pub, s.ref, false); err != nil {
			return nil, err
		}
	}
	if !s.ref.empty() {
		return nil, s.ref
	}
	s.pub.sel = listed
	return s.pub, nil
}

// emptyPublication returns a selection's publication before its roots.
func emptyPublication(scope *remoteScope, skip ...map[string]bool) *publication {
	p := &publication{objs: map[string]bool{}, aliases: map[string]bool{}, why: map[string]pubWhy{}, withheld: map[string]string{}, scope: scope}
	if len(skip) > 0 {
		p.skip = skip[0]
	}
	return p
}

// keysOf maps IDs to their object keys.
func keysOf(ids []string, key func(string) string) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = key(id)
	}
	return out
}

// scopeRoots checks a selection's roots against a restricted remote's
// list: an optional one out of scope is dropped, any other refuses. One
// whose verdict is provisional (pull: events not downloaded yet) is
// left for a later round.
func scopeRoots(scope *remoteScope, pub *publication, roots []string, ref *RemoteRefusal) ([]string, error) {
	kept := roots[:0]
	for _, k := range roots {
		v, err := scope.check(k)
		if err != nil {
			return nil, err
		}
		if !v.complete {
			pub.deferred++
			delete(pub.objs, k)
			continue
		}
		if v.in {
			kept = append(kept, k)
			continue
		}
		delete(pub.objs, k)
		if kind, id, _ := parseObjectKey(k); kind == objThread && scope.optional[id] {
			continue
		}
		ref.OutOfScope = append(ref.OutOfScope, fmt.Sprintf("%s (%s) ← selected", k, v.why))
	}
	return kept, nil
}

// scopeCheck checks every object of a publication against a restricted
// remote's list once its closure is complete. With provisional, an
// object whose verdict isn't complete passes (pull asks for more first);
// otherwise it fails closed.
func scopeCheck(scope *remoteScope, pub *publication, ref *RemoteRefusal, provisional bool) error {
	for _, k := range slices.Sorted(mapsKeys(pub.objs)) {
		v, err := scope.check(k)
		if err != nil {
			return err
		}
		if !v.in && (v.complete || !provisional) {
			why := v.why
			if why == "" {
				why = "its scope isn't known yet"
			}
			ref.OutOfScope = append(ref.OutOfScope, fmt.Sprintf("%s (%s) ← %s", k, why, pub.chain(k)))
		}
	}
	for _, p := range slices.Sorted(mapsKeys(pub.aliases)) {
		if !scope.projects[p] {
			ref.OutOfScope = append(ref.OutOfScope, fmt.Sprintf("%s (remote %s takes only %s)", aliasesKey(p), scope.remote, strings.Join(scope.list, ", ")))
		}
	}
	return nil
}

// scopeRefer checks a reference to k against a restricted remote's list:
// it returns false when the reference is settled (withheld, or refused
// into ref) and mustn't be followed. same says whether the other side
// holds no other history of k than this one up to the position named.
func scopeRefer(scope *remoteScope, pub *publication, ref *RemoteRefusal, crossed map[string]bool, from, k string, kind refKind, desc string, same func() (bool, error)) (bool, error) {
	v, err := scope.check(k)
	if err != nil {
		return false, err
	}
	if !v.complete {
		// Pull: its scope waits on events still to download; follow it
		// once they are here, not before (what it would bring could
		// refuse a pull its scope settles otherwise).
		pub.deferred++
		return false, nil
	}
	if v.in {
		return true, nil
	}
	if okind, _, _ := parseObjectKey(k); okind == objThread && kind == refCredit {
		// A credit to an out-of-scope thread stays an ID, unless the
		// other side holds it with another history: there the ID and
		// event would name another conversation's turn.
		ok, err := same()
		if err != nil {
			return false, err
		}
		if ok {
			if _, ok := pub.withheld[k]; !ok {
				pub.withheld[k] = desc + " ← " + pub.chain(from)
			}
			return false, nil
		}
		v.why += "; the other side holds it with another history, so the credit can't stay an ID"
	}
	if !crossed[k] {
		crossed[k] = true
		ref.OutOfScope = append(ref.OutOfScope, fmt.Sprintf("%s (%s) ← %s ← %s", k, v.why, desc, pub.chain(from)))
	}
	return false, nil
}

// remoteReach returns the highest record sequence of the log lk the
// remote holds as this machine does, or -1 when the two logs diverged
// (push then refuses it as diverged).
func (s *selector) remoteReach(lk string) (int64, error) {
	if r, ok := s.reach[lk]; ok {
		return r, nil
	}
	rem, local := s.view.Logs[lk], s.db.logs[lk]
	var r int64 = -1
	// The remote's log is a prefix of this one, or extends it (this
	// machine is behind on it): the records both hold are one history.
	same := batchPrefix(rem, local) || localPrefix(local, rem)
	if kind, id, _ := parseLogKey(lk); same && kind == objWorktree {
		// The same history starts from the same state.
		p, err := s.e.worktreePath(id, StartFile)
		if err != nil {
			return 0, err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return 0, err
		}
		same = s.view.Starts[id] == sha(data)
	}
	if same {
		var err error
		if r, err = maxSeq(lk, local[:min(len(rem), len(local))]); err != nil {
			return 0, err
		}
	}
	s.reach[lk] = r
	return r, nil
}

// covered reports whether the remote holds k (and, for pos > 0, its
// records up to pos), or the publication includes it.
func (s *selector) covered(k string, pos int64) (bool, error) {
	if s.pub.objs[k] {
		return true, nil
	}
	if _, ok := s.view.Docs[k]; !ok {
		return false, nil
	}
	if kind, _, _ := parseObjectKey(k); kind == objProject {
		return true, nil // only its document is named
	}
	r, err := s.remoteReach(k)
	return r >= 0 && r >= pos, err
}

// refer follows a reference from object from to k at pos, described by
// desc.
func (s *selector) refer(from, k string, pos int64, kind refKind, desc string) error {
	if s.edges != nil {
		s.record(from, k, pos, kind, desc)
		return nil
	}
	if s.pub.objs[k] {
		return nil
	}
	if s.view.isTombstoned(k) {
		// Tombstoned on the remote: frozen. Its history satisfies what
		// it covers; anything else can't be published (docs/DESIGN.md,
		// "Remote tombstones").
		if !s.db.has(k) {
			if kind == refReplay {
				s.ref.Missing = append(s.ref.Missing, fmt.Sprintf("%s (%s, gone here)", k, desc))
			}
			return nil
		}
		if s.scope != nil {
			same := func() (bool, error) { return s.tombCovers(k, pos, kind) }
			if ok, err := scopeRefer(s.scope, s.pub, s.ref, s.crossed, from, k, kind, desc, same); err != nil || !ok {
				return err
			}
		}
		ok, err := s.tombCovers(k, pos, kind)
		if err != nil || ok {
			return err
		}
		s.ref.DeletedRemote = append(s.ref.DeletedRemote, fmt.Sprintf("%s (%s ← %s; it is tombstoned on the remote, its history there frozen)", k, desc, s.pub.chain(from)))
		return nil
	}
	if s.view.isDeleted(k) {
		// Deleted on the remote: never published again. What stays an
		// ID for any object the push leaves out stays one; anything
		// else would need it (docs/DESIGN.md, "Deleting on a remote").
		switch kind {
		case refCredit, refHandover, refAlias:
		default:
			s.ref.DeletedRemote = append(s.ref.DeletedRemote, fmt.Sprintf("%s (%s ← %s)", k, desc, s.pub.chain(from)))
		}
		return nil
	}
	if s.left != nil {
		if why, ok := s.left.objs[k]; ok {
			return s.referLeft(from, k, pos, kind, desc, why)
		}
	}
	if !s.db.has(k) {
		if kind == refReplay {
			s.ref.Missing = append(s.ref.Missing, fmt.Sprintf("%s (%s, gone here)", k, desc))
		}
		return nil // it stays an ID
	}
	if s.scope != nil {
		same := func() (bool, error) {
			if _, onRemote := s.view.Docs[k]; !onRemote {
				return true, nil
			}
			return s.covered(k, pos)
		}
		if ok, err := scopeRefer(s.scope, s.pub, s.ref, s.crossed, from, k, kind, desc, same); err != nil || !ok {
			return err
		}
	}
	if kind != refOwnership && kind != refHandover {
		ok, err := s.covered(k, pos)
		if err != nil || ok {
			return err
		}
	}
	okind, id, _ := parseObjectKey(k)
	if okind == objWorktree {
		if p := s.db.projectOf(s.db.worktrees[id].Project); !s.allowed[p] {
			if !s.crossed[k] {
				s.crossed[k] = true
				s.ref.Crossing = append(s.ref.Crossing, fmt.Sprintf("%s (project %s) ← %s ← %s", k, p, desc, s.pub.chain(from)))
			}
			return nil
		}
	}
	s.pub.objs[k] = true
	s.pub.why[k] = pubWhy{from: from, ref: desc}
	s.queue = append(s.queue, k)
	return nil
}

// newBatches returns the batches of lk past the remote's end: what a
// push publishes of it. A log that doesn't extend the remote's gives
// none here; the push refuses it.
func (s *selector) newBatches(lk string) []localBatch {
	rem, local := s.view.Logs[lk], s.db.logs[lk]
	if s.edges != nil {
		// Discovering what needs deleted history: everything past the
		// common prefix, a diverged log's local suffix included
		// (docs/DESIGN.md, "Left out of a push").
		return local[commonPrefix(local, rem):]
	}
	if !batchPrefix(rem, local) {
		return nil
	}
	return local[len(rem):]
}

// threadReverts is what revertEvent needs of a thread's events: its
// revert events' numbers and heads, in order, and its last event.
type threadReverts struct {
	reverts []Event // Seq and Heads only
	last    int64
}

func (s *selector) threadReverts(t string) (*threadReverts, error) {
	if tr, ok := s.reverts[t]; ok {
		return tr, nil
	}
	tr := &threadReverts{}
	err := eachRecord(s.db.logs[threadKey(t)], func(raw json.RawMessage) error {
		var ev Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			return fmt.Errorf("%s: %w", threadKey(t), err)
		}
		if ev.Kind == EventRevert {
			tr.reverts = append(tr.reverts, Event{Seq: ev.Seq, Kind: ev.Kind, Heads: ev.Heads})
		}
		tr.last = max(tr.last, ev.Seq)
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.reverts[t] = tr
	return tr, nil
}

// docChanged reports whether the push publishes k's document.
func (s *selector) docChanged(k string) (doc, doc, bool, error) {
	rem, onRemote := s.view.Docs[k]
	d, err := s.db.localDocFor(k, rem)
	if err != nil {
		return nil, nil, false, err
	}
	return d, rem, !onRemote || !docEqual(d, rem), nil
}

func docString(d doc, f string) string {
	var v string
	if raw, ok := d[f]; ok && !isNull(raw) {
		_ = json.Unmarshal(raw, &v)
	}
	return v
}

// follow checks what the parts of k the push publishes refer to.
func (s *selector) follow(k string) error {
	kind, id, err := parseObjectKey(k)
	if err != nil {
		return err
	}
	switch kind {
	case objWorktree:
		return s.followWorktree(k, id)
	case objThread:
		return s.followThread(k, id)
	}
	return s.followProject(k, id)
}

func (s *selector) followWorktree(k, id string) error {
	w := s.db.worktrees[id]
	for _, t := range s.changes[id] {
		if err := s.refer(k, threadKey(t), 0, refOwnership, "an ownership change of "+k); err != nil {
			return err
		}
	}
	d, rem, changed, err := s.docChanged(k)
	if err != nil {
		return err
	}
	if changed {
		if w.Project != "" {
			if err := s.refer(k, projectKey(w.Project), 0, refReplay, "the project of "+k); err != nil {
				return err
			}
		}
		if fo := w.ForkOrigin; fo != nil {
			if err := s.refer(k, worktreeKey(fo.Worktree), fo.Seq, refReplay, "the fork origin of "+k); err != nil {
				return err
			}
		}
		if owner, was := docString(d, "owner"), docString(rem, "owner"); owner != was {
			for _, t := range []string{owner, was} {
				if t != "" {
					if err := s.refer(k, threadKey(t), 0, refOwnership, "an owner of "+k); err != nil {
						return err
					}
				}
			}
		}
	}
	return eachRecord(s.newBatches(k), func(raw json.RawMessage) error {
		var r struct {
			Seq    int64      `json:"seq"`
			Thread string     `json:"thread"`
			Event  *int64     `json:"event"`
			Src    *StateRef  `json:"src"`
			Base   *MergeBase `json:"base"`
			Origin string     `json:"origin"`
			Undo   []int64    `json:"undo"`
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
		if r.Src != nil && r.Src.Worktree != id {
			if err := s.refer(k, worktreeKey(r.Src.Worktree), r.Src.Seq, refReplay, fmt.Sprintf("a source in %s seq %d", k, r.Seq)); err != nil {
				return err
			}
		}
		if r.Base != nil && r.Base.State != nil && r.Base.State.Worktree != id {
			if err := s.refer(k, worktreeKey(r.Base.State.Worktree), r.Base.State.Seq, refReplay, fmt.Sprintf("a merge base in %s seq %d", k, r.Seq)); err != nil {
				return err
			}
		}
		if r.Thread != "" {
			var ev int64
			if r.Event != nil {
				ev = *r.Event
			}
			desc, kind := fmt.Sprintf("a credit in %s seq %d", k, r.Seq), refCredit
			if r.Origin == OriginRevert && len(r.Undo) == 0 {
				// Restored files travel with the revert that
				// restored them.
				at, err := s.revertEvent(r.Thread, id, r.Seq)
				if err != nil {
					return err
				}
				ev, desc, kind = max(ev, at), fmt.Sprintf("a revert in %s seq %d", k, r.Seq), refRevert
			}
			if err := s.refer(k, threadKey(r.Thread), ev, kind, desc); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *selector) followThread(k, id string) error {
	t := s.db.threads[id]
	_, _, changed, err := s.docChanged(k)
	if err != nil {
		return err
	}
	if (changed || s.scope != nil) && t.Parent != nil && !s.sameDeletedParent(k, t.Parent) {
		if err := s.refer(k, threadKey(t.Parent.Thread), t.Parent.Event, refParent, "the parent of "+k); err != nil {
			return err
		}
	}
	if s.scope != nil || len(s.view.Deleted) > 0 {
		// What places the thread on a restricted remote goes with it,
		// so the other side can tell its scope: its shares, and every
		// worktree its whole log names. Any remote refuses a thread
		// naming one so that it deleted, for the same reason
		// (docs/DESIGN.md, "Deleting on a remote").
		tie := func(w, desc string) error {
			if s.scope == nil && !s.view.isDeleted(worktreeKey(w)) {
				return nil
			}
			return s.refer(k, worktreeKey(w), 0, refTie, desc)
		}
		for _, w := range t.Shares {
			if err := tie(w, "a share of "+k); err != nil {
				return err
			}
		}
		// The remote's copy named none that it deleted (a delete
		// refuses that): only the new part can.
		log := s.newBatches(k)
		if s.scope != nil {
			log = s.db.logs[k]
		}
		err := eachRecord(log, func(raw json.RawMessage) error {
			var ev Event
			if err := json.Unmarshal(raw, &ev); err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
			for _, w := range tiedTo(ev) {
				if err := tie(w, fmt.Sprintf("a worktree %s event %d names", k, ev.Seq)); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return eachRecord(s.newBatches(k), func(raw json.RawMessage) error {
		var ev Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
		at := fmt.Sprintf("%s event %d", k, ev.Seq)
		for _, w := range slices.Sorted(mapsKeys(ev.Heads)) {
			if err := s.refer(k, worktreeKey(w), ev.Heads[w], refHead, "the heads of "+at); err != nil {
				return err
			}
		}
		if ev.Worktree != "" && ev.Head != nil {
			if err := s.refer(k, worktreeKey(ev.Worktree), *ev.Head, refHead, "the head of "+at); err != nil {
				return err
			}
		}
		for _, w := range ownedBy(ev) {
			if err := s.refer(k, worktreeKey(w), 0, refOwnership, "an ownership change in "+at); err != nil {
				return err
			}
		}
		for _, o := range []string{ev.From, ev.To} {
			// A copy without a head is no ownership change: its
			// handover's other thread stays an ID.
			if o != "" && ownershipChange(ev) {
				if err := s.refer(k, threadKey(o), 0, refHandover, "a handover in "+at); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s *selector) followProject(k, id string) error {
	if !s.pub.aliases[id] {
		return nil
	}
	return eachRecord(s.newBatches(aliasesKey(id)), func(raw json.RawMessage) error {
		var a CommitAlias
		if err := json.Unmarshal(raw, &a); err != nil {
			return fmt.Errorf("%s: %w", aliasesKey(id), err)
		}
		for _, path := range slices.Sorted(mapsKeys(a.Paths)) {
			for _, sp := range a.Paths[path] {
				if sp.Worktree == "" {
					continue
				}
				pos, err := s.binding(sp, path)
				if err != nil {
					return err
				}
				if err := s.refer(k, worktreeKey(sp.Worktree), pos, refAlias, fmt.Sprintf("an alias of %s in %s", a.To, aliasesKey(id))); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// binding returns the sequence of the commit record that binds an alias
// span (the same commit, path and edit sequence), else the span's own
// sequence.
func (s *selector) binding(sp AliasSpan, path string) (int64, error) {
	if sp.Path != "" {
		path = sp.Path
	}
	m, ok := s.binds[sp.Worktree]
	if !ok {
		m = map[string]int64{}
		err := eachRecord(s.db.logs[worktreeKey(sp.Worktree)], func(raw json.RawMessage) error {
			var r CommitRecord
			if err := json.Unmarshal(raw, &r); err != nil {
				return fmt.Errorf("%s: %w", worktreeKey(sp.Worktree), err)
			}
			if r.Kind != KindCommit {
				return nil
			}
			for p, seq := range r.Paths {
				key := r.Commit + "\x00" + p + "\x00" + fmt.Sprint(seq)
				if _, seen := m[key]; !seen {
					m[key] = r.Seq
				}
			}
			return nil
		})
		if err != nil {
			return 0, err
		}
		s.binds[sp.Worktree] = m
	}
	if seq, ok := m[sp.Commit+"\x00"+path+"\x00"+fmt.Sprint(sp.Seq)]; ok {
		return seq, nil
	}
	return sp.Seq, nil
}

// ownershipChange reports whether ev attaches or detaches a worktree: a
// copy without a head (thread fork's of its parent's) doesn't.
func ownershipChange(ev Event) bool {
	return (ev.Kind == EventAttach || ev.Kind == EventDetach) && ev.Worktree != "" && ev.Head != nil
}

// ownedBy returns the worktrees whose ownership ev changes.
func ownedBy(ev Event) []string {
	if ownershipChange(ev) {
		return []string{ev.Worktree}
	}
	if ev.Kind == EventRevert {
		return slices.DeleteFunc(slices.Clone(ev.Detached), func(w string) bool { return w == "" })
	}
	return nil
}

// indexChanges finds the ownership changes the remote doesn't hold: in
// every thread's events past its common prefix with the remote's.
func (s *selector) indexChanges() error {
	s.changes = map[string][]string{}
	for _, t := range slices.Sorted(mapsKeys(s.db.threads)) {
		k := threadKey(t)
		local := s.db.logs[k]
		err := eachRecord(local[commonPrefix(local, s.view.Logs[k]):], func(raw json.RawMessage) error {
			var ev Event
			if err := json.Unmarshal(raw, &ev); err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
			for _, w := range ownedBy(ev) {
				if !slices.Contains(s.changes[w], t) {
					s.changes[w] = append(s.changes[w], t)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// revertEvent returns the event of thread t that recorded the revert
// whose edit in worktree w is at seq: its first revert event whose heads
// give w at seq or later, else its last event.
func (s *selector) revertEvent(t, w string, seq int64) (int64, error) {
	tr, err := s.threadReverts(t)
	if err != nil {
		return 0, err
	}
	for _, ev := range tr.reverts {
		if h, ok := ev.Heads[w]; ok && h >= seq {
			return ev.Seq, nil
		}
	}
	return tr.last, nil
}

// sameDeletedParent reports whether the remote deleted thread k's parent
// p while holding k with that very parent: k was a fork there before the
// delete, and its parent stays an ID. A fork the remote never held this
// way would bring the deleted conversation back in its copied events
// (docs/DESIGN.md, "Remote tombstones").
func (s *selector) sameDeletedParent(k string, p *ThreadParent) bool {
	if !s.view.isDeleted(threadKey(p.Thread)) {
		return false
	}
	var rp *ThreadParent
	if raw, ok := s.view.Docs[k]["parent"]; ok && !isNull(raw) {
		if err := json.Unmarshal(raw, &rp); err != nil {
			return false
		}
	}
	return rp != nil && rp.Thread == p.Thread && rp.Event == p.Event
}
