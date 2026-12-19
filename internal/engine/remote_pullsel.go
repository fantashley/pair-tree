package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/store"
)

// Pull selections: docs/DESIGN.md, "Pull selections" and "The receipt".

// behind reports whether the object k, which the remote has, is behind
// the remote here: its remote log isn't a prefix of the local one, its
// remote fields differ from the agreed ones (or none are agreed), or this
// machine never had it. An object deleted here (gone, with agreed fields)
// isn't. With logs false a project's alias log is left out (a project
// that comes in by reference brings its document only).
func (db *localDB) behind(nv *remoteView, rec *receipt, k string, logs bool) bool {
	rem, ok := nv.Docs[k]
	if !ok {
		return false
	}
	_, agreed := rec.Agreed[k]
	if !db.has(k) {
		return !agreed
	}
	kind, id, _ := parseObjectKey(k)
	if logs || kind != objProject {
		for _, lk := range logsOf(k) {
			if !batchPrefix(nv.Logs[lk], db.logs[lk]) {
				return true
			}
		}
	}
	if kind == objProject && db.lacksIdentity(id, rem) {
		// An identity published since it was pulled, which a pull
		// writes here, whatever the agreed one.
		return true
	}
	return !agreed || !docEqual(rec.Agreed[k], rem)
}

// lacksIdentity reports whether the local project id has no identity and
// the remote's document rem gives one of its kind that derives its ID:
// one a pull fills in.
func (db *localDB) lacksIdentity(id string, rem doc) bool {
	p := db.projects[id]
	if p == nil || p.Identity != "" {
		return false
	}
	ident := docString(rem, "identity")
	return ident != "" && docString(rem, "identity_kind") == p.IdentityKind && ProjectID(p.IdentityKind, ident) == id
}

// behindSet returns every object the remote has that is behind here, and
// those whose log here doesn't extend the remote's though the remote has
// no document for it (damage, which the plan names).
func (db *localDB) behindSet(nv *remoteView, rec *receipt) map[string]bool {
	out := map[string]bool{}
	for k := range nv.Docs {
		if db.behind(nv, rec, k, true) {
			out[k] = true
		}
	}
	for lk, l := range db.logs {
		if !batchPrefix(nv.Logs[lk], l) {
			out[objectOfLog(lk)] = true
		}
	}
	return out
}

// RemoteBehindError is push's refusal while what it would publish over
// is behind the remote: pull Keys (with the selection) first.
type RemoteBehindError struct {
	Keys []string `json:"behind"`
}

func (e *RemoteBehindError) Error() string {
	return fmt.Sprintf("%v: %s", ErrRemoteAhead, strings.Join(e.Keys, ", "))
}

func (e *RemoteBehindError) Unwrap() error { return ErrRemoteAhead }

// The ownership index: remotes/<name>/owners.json.

const remoteOwnersFile = "owners.json"

// ownerIndex is, per thread log on the remote, the batches indexed and
// the ownership changes their events make.
type ownerIndex struct {
	Threads map[string]*ownerThread `json:"threads"`
}

type ownerThread struct {
	Batches []viewBatch   `json:"batches"`
	Changes []ownerChange `json:"changes,omitempty"`
}

// ownerChange is a batch (its position in the log) whose events change
// a worktree's ownership.
type ownerChange struct {
	Batch    int    `json:"batch"`
	Worktree string `json:"worktree"`
}

// names returns the threads whose remote events ever change the
// ownership of worktree wt.
func (x *ownerIndex) names(wt string) []string {
	var out []string
	for t, ot := range x.Threads {
		for _, c := range ot.Changes {
			if c.Worktree == wt {
				out = append(out, t)
				break
			}
		}
	}
	slices.Sort(out)
	return out
}

// unpulled returns the threads whose remote events past their common
// prefix with the local log change the ownership of worktree wt; a
// thread deleted here isn't (a pull leaves it deleted).
func (x *ownerIndex) unpulled(wt string, db *localDB, nv *remoteView, rec *receipt) []string {
	var out []string
	for t, ot := range x.Threads {
		k := threadKey(t)
		c := 0
		if db.has(k) {
			c = commonPrefix(db.logs[k], nv.Logs[k])
		} else if _, agreed := rec.Agreed[k]; agreed {
			continue // deleted here: its changes stay on the remote
		}
		for _, ch := range ot.Changes {
			if ch.Worktree == wt && ch.Batch >= c {
				out = append(out, t)
				break
			}
		}
	}
	slices.Sort(out)
	return out
}

func viewPrefix(a, b []viewBatch) bool {
	if len(a) > len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// loadOwners brings the ownership index up to the view: cached threads
// whose batches still prefix the remote's log keep them, the rest are
// read from the local log where it has the same batches and otherwise
// from the staging folder dl, downloaded there first, one batch at a
// time. With save it saves the cache (a dry run doesn't); a failure
// there only costs a rebuild.
func (e *Engine) loadOwners(ctx context.Context, name string, r remote.Remote, nv *remoteView, jobs int, dl *pullStage, save bool) (*ownerIndex, error) {
	p, err := e.remoteFile(name, remoteOwnersFile)
	if err != nil {
		return nil, err
	}
	var idx ownerIndex
	if err := store.ReadJSON(p, &idx); err != nil || idx.Threads == nil {
		idx = ownerIndex{Threads: map[string]*ownerThread{}}
	}
	changed := false
	type todo struct {
		id    string
		from  int
		local []localBatch
	}
	var work []todo
	need := &pullNeed{batches: map[string]string{}, starts: map[string]string{}, blobs: map[string]bool{}}
	for _, lk := range slices.Sorted(mapsKeys(nv.Logs)) {
		kind, id, err := parseLogKey(lk)
		if err != nil || kind != objThread {
			continue
		}
		rem := nv.Logs[lk]
		ot := idx.Threads[id]
		if ot == nil || !viewPrefix(ot.Batches, rem) {
			ot = &ownerThread{}
			idx.Threads[id] = ot
			changed = true
		}
		if len(ot.Batches) == len(rem) {
			continue
		}
		var local []localBatch
		if _, err := e.Thread(id); err == nil {
			log, err := e.eventsLog(id)
			if err != nil {
				return nil, err
			}
			if local, err = e.readLog(log); err != nil {
				return nil, err
			}
		}
		c := commonPrefix(local, rem)
		for i := len(ot.Batches); i < len(rem); i++ {
			if i < c {
				continue
			}
			if dl.hasObject(rem[i].SHA) {
				continue
			}
			need.batches[batchKey(lk, rem[i].ID)] = rem[i].SHA
		}
		work = append(work, todo{id: id, from: len(ot.Batches), local: local[:c]})
	}
	if len(need.batches) > 0 {
		if err := e.download(ctx, r, need, dl, jobs, nv.loc); err != nil {
			return nil, err
		}
	}
	for _, w := range work {
		lk := threadKey(w.id)
		rem := nv.Logs[lk]
		ot := idx.Threads[w.id]
		index := func(i int, recs []json.RawMessage) error {
			seen := map[string]bool{}
			for _, raw := range recs {
				var ev Event
				if err := json.Unmarshal(raw, &ev); err != nil {
					return fmt.Errorf("%w: %s: %v", ErrRemoteChanged, lk, err)
				}
				for _, wt := range ownedBy(ev) {
					if !seen[wt] {
						seen[wt] = true
						ot.Changes = append(ot.Changes, ownerChange{Batch: i, Worktree: wt})
					}
				}
			}
			ot.Batches = append(ot.Batches, rem[i])
			return nil
		}
		// The batches this machine has, read from its log; the rest
		// staged.
		local := w.local
		if w.from < len(local) {
			nb, nc := len(ot.Batches), len(ot.Changes)
			err := e.failAt("owners-local")
			if err == nil {
				err = readBatches(local[w.from:], func(i int, recs []json.RawMessage) error {
					return index(w.from+i, recs)
				})
			}
			if errors.Is(err, errLocalChanged) {
				// A split or a delete changed the log since: the
				// remote's copies of those batches index the same.
				ot.Batches, ot.Changes = ot.Batches[:nb], ot.Changes[:nc]
				local = nil
				more := &pullNeed{batches: map[string]string{}, starts: map[string]string{}, blobs: map[string]bool{}}
				for i := w.from; i < len(rem); i++ {
					if !dl.hasObject(rem[i].SHA) {
						more.batches[batchKey(lk, rem[i].ID)] = rem[i].SHA
					}
				}
				if len(more.batches) > 0 {
					if err := e.download(ctx, r, more, dl, jobs, nv.loc); err != nil {
						return nil, err
					}
				}
			} else if err != nil {
				return nil, err
			}
		}
		for i := max(w.from, len(local)); i < len(rem); i++ {
			recs, err := dl.records(journalBatch{ID: rem[i].ID, SHA: rem[i].SHA})
			if err != nil {
				return nil, fmt.Errorf("%s: %w", lk, err)
			}
			if err := index(i, recs); err != nil {
				return nil, err
			}
		}
		changed = true
	}
	for id := range idx.Threads {
		if _, ok := nv.Logs[threadKey(id)]; !ok {
			delete(idx.Threads, id)
			changed = true
		}
	}
	if changed && save {
		_ = e.s.WriteJSON(p, &idx)
	}
	return &idx, nil
}

// Roots.

// pullRoots are what a selection selects in a pull before references are
// followed.
type pullRoots struct {
	keys    []string
	allowed map[string]bool // projects a reference may add worktrees of
	aliases map[string]bool // projects whose alias logs come
}

// remoteField returns a string field of the remote's document of k.
func remoteField(nv *remoteView, k, f string) string {
	d, ok := nv.heldDoc(k)
	if !ok {
		return ""
	}
	return docString(d, f)
}

// projectOfWorktree returns a worktree's project: the remote's document's,
// else the local one's.
func projectOfWorktree(db *localDB, nv *remoteView, id string) string {
	if p := remoteField(nv, worktreeKey(id), "project"); p != "" {
		return db.projectOf(p)
	}
	if w := db.worktrees[id]; w != nil {
		return db.projectOf(w.Project)
	}
	return ""
}

// selectRoots computes sel's roots against the remote's view and PairDB.
func selectRoots(db *localDB, nv *remoteView, idx *ownerIndex, sel PushSelection) (*pullRoots, error) {
	rs := &pullRoots{allowed: map[string]bool{}, aliases: map[string]bool{}}
	seen := map[string]bool{}
	root := func(k string) {
		if _, onRemote := nv.Docs[k]; onRemote && !seen[k] {
			seen[k] = true
			rs.keys = append(rs.keys, k)
		}
	}
	exists := func(k string) bool {
		_, onRemote := nv.Docs[k]
		return onRemote || db.has(k)
	}
	rootWorktree := func(id string) {
		root(worktreeKey(id))
		if p := projectOfWorktree(db, nv, id); p != "" {
			rs.allowed[p] = true
		}
	}
	var remoteWorktrees []string
	for k := range nv.Docs {
		if kind, id, err := parseObjectKey(k); err == nil && kind == objWorktree {
			remoteWorktrees = append(remoteWorktrees, id)
		}
	}
	slices.Sort(remoteWorktrees)
	for _, p := range sel.Projects {
		if !exists(projectKey(p)) {
			return nil, fmt.Errorf("%w: project %s", ErrNotFound, p)
		}
		root(projectKey(p))
		rs.aliases[p] = true
		rs.allowed[p] = true
		// The projects joined into it that are here again, or come back
		// with this pull, are its history under their own IDs: roots
		// too, so their alias logs' references are followed.
		back := db.returned(nv)
		for _, d := range db.droppedInto(p) {
			if dk := projectKey(d); db.projects[d] != nil || slices.Contains(back, dk) {
				root(dk)
				rs.aliases[d] = true
			}
		}
		mine := map[string]bool{}
		for _, id := range remoteWorktrees {
			if db.projectOf(remoteField(nv, worktreeKey(id), "project")) == p {
				mine[id] = true
			}
		}
		for id, w := range db.worktrees {
			if db.projectOf(w.Project) == p {
				mine[id] = true
			}
		}
		for _, id := range slices.Sorted(mapsKeys(mine)) {
			if w := db.worktrees[id]; w != nil && w.Tombstone {
				continue
			}
			rootWorktree(id)
			if o := remoteField(nv, worktreeKey(id), "owner"); o != "" {
				root(threadKey(o))
			}
			if w := db.worktrees[id]; w != nil && w.Owner != "" {
				root(threadKey(w.Owner))
			}
			// The worktrees' earlier conversations, on either side.
			if idx != nil {
				for _, t := range idx.names(id) {
					root(threadKey(t))
				}
			}
		}
		// The project's tombstones on the remote are never roots, but
		// the kept conversations that owned them are the project's.
		if idx != nil {
			for _, tk := range slices.Sorted(mapsKeys(nv.Tombstoned)) {
				_, id, _ := parseObjectKey(tk)
				if db.projectOf(remoteField(nv, tk, "project")) != p {
					continue
				}
				for _, t := range idx.names(id) {
					root(threadKey(t))
				}
			}
		}
		for _, t := range slices.Sorted(mapsKeys(db.threads)) {
			k := threadKey(t)
			err := eachRecord(db.logs[k], func(raw json.RawMessage) error {
				var ev Event
				if err := json.Unmarshal(raw, &ev); err != nil {
					return fmt.Errorf("%s: %w", k, err)
				}
				for _, w := range ownedBy(ev) {
					if mine[w] {
						root(k)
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
		k := threadKey(t)
		if !exists(k) {
			return nil, fmt.Errorf("%w: thread %s", ErrNotFound, t)
		}
		root(k)
		for _, id := range remoteWorktrees {
			if remoteField(nv, worktreeKey(id), "owner") == t {
				rootWorktree(id)
			}
		}
		for _, id := range slices.Sorted(mapsKeys(db.worktrees)) {
			if db.worktrees[id].Owner == t {
				rootWorktree(id)
			}
		}
		var shares []string
		if d, ok := nv.Docs[k]; ok {
			if raw, ok := d["shares"]; ok && !isNull(raw) {
				_ = json.Unmarshal(raw, &shares)
			}
		}
		if th := db.threads[t]; th != nil {
			shares = append(shares, th.Shares...)
		}
		for _, id := range slices.Compact(slices.Sorted(slices.Values(shares))) {
			if exists(worktreeKey(id)) {
				rootWorktree(id)
			}
		}
	}
	for _, id := range sel.Worktrees {
		if nv.isTombstoned(worktreeKey(id)) {
			return nil, fmt.Errorf("worktree %s is %w: it comes in with what needs it, never by name", id, ErrTombstonedOnRemote)
		}
		if !exists(worktreeKey(id)) {
			return nil, fmt.Errorf("%w: worktree %s", ErrNotFound, id)
		}
		rootWorktree(id)
	}
	slices.Sort(rs.keys)
	return rs, nil
}

// The pull set.

// pullSelector closes a pull selection over the references of what it
// brings in: the remote's new parts, read from what is downloaded (and
// asking for the rest in need).
type pullSelector struct {
	e       *Engine
	db      *localDB
	nv      *remoteView
	rec     *receipt
	idx     *ownerIndex
	dl      *pullStage
	need    *pullNeed
	pub     *publication
	ref     *RemoteRefusal
	allowed map[string]bool
	queue   []string
	reach   map[string]int64
	starts  map[string]bool
	crossed map[string]bool // objects already refused as out of scope
	// frozen is the remote's view with every tombstone still one; nv is
	// the plan's, where takes revives the tombstones the pull brings in.
	frozen *remoteView
	takes  func(k string) (bool, error)
}

// selectPull computes the pull set of sel, with extra objects joining
// as if selected (a split's). The publication it returns names the pull
// set (objs), the projects whose alias logs come (aliases) and why each
// came. If need isn't empty afterwards the set isn't complete: download
// it and select again.
func (e *Engine) selectPull(db *localDB, nv, frozen *remoteView, takes func(string) (bool, error), rec *receipt, idx *ownerIndex, dl *pullStage, need *pullNeed, opts PullOptions, extra map[string]string) (*publication, map[string]bool, error) {
	sel, allow := opts.Select, opts.Allow
	pub := emptyPublication(nil)
	var sc *remoteScope
	if opts.scoped != nil {
		// A restricted remote's roots, and what a split adds, must be in
		// scope; a thread's scope reads its remote events, staged.
		sc = newScope(opts.scoped, db, nv)
		sc.more = func(t string, add func(string)) (bool, error) {
			return eachRemoteTie(db, nv, dl, need, t, add)
		}
		pub.scope = sc
		// A whole pull's optional roots (threads either side had,
		// sharing a listed project's worktree, when the pull began) are
		// checked here, with this plan's PairDB and the remote's
		// events: one gone since is left out, and so is one out of
		// scope, before its worktrees become roots of their own. One
		// whose scope needs events not yet staged waits for them. Only
		// those kept stay optional: one left out that comes back as a
		// root some other way (a selected project's owner) is checked
		// as any root, refusing out of scope.
		var threads []string
		for _, t := range sel.Threads {
			if !opts.optional[t] {
				threads = append(threads, t)
				continue
			}
			k := threadKey(t)
			if _, onRemote := nv.Docs[k]; !db.has(k) && !onRemote {
				continue
			}
			v, err := sc.check(k)
			if err != nil {
				return nil, nil, err
			}
			if !v.complete {
				pub.deferred++
			} else if v.in {
				threads = append(threads, t)
				sc.optional[t] = true
			}
		}
		sel.Threads = threads
	}
	rs, err := selectRoots(db, nv, idx, sel)
	if err != nil {
		return nil, nil, err
	}
	// A root deleted here stays an ID, as a reference to it does, unless
	// a replay brings it back (refer): left out before its scope is
	// told (one named explicitly is still checked below). A project
	// joined away that comes back (returned) isn't deleted: its alias log
	// is followed.
	back := db.returned(nv)
	rs.keys = slices.DeleteFunc(rs.keys, func(k string) bool {
		if db.has(k) || slices.Contains(back, k) {
			return false // here, or a joined project coming back
		}
		_, agreed := rec.Agreed[k]
		return agreed
	})
	if sc != nil {
		ref := &RemoteRefusal{Op: "pull"}
		// What the selection names explicitly must be in scope, on the
		// remote or not (the roots keep only what the remote has).
		var named []string
		for _, p := range sel.Projects {
			named = append(named, projectKey(p))
		}
		for _, t := range sel.Threads {
			if !sc.optional[t] {
				named = append(named, threadKey(t))
			}
		}
		for _, w := range sel.Worktrees {
			named = append(named, worktreeKey(w))
		}
		named = slices.DeleteFunc(slices.Compact(slices.Sorted(slices.Values(named))), func(k string) bool {
			return slices.Contains(rs.keys, k)
		})
		if _, err := scopeRoots(sc, pub, named, ref); err != nil {
			return nil, nil, err
		}
		if rs.keys, err = scopeRoots(sc, pub, rs.keys, ref); err != nil {
			return nil, nil, err
		}
		var joins []string
		for _, k := range slices.Sorted(mapsKeys(extra)) {
			joins = append(joins, k)
		}
		if _, err := scopeRoots(sc, pub, joins, ref); err != nil {
			return nil, nil, err
		}
		if !ref.empty() {
			return nil, nil, ref
		}
	}
	if allow != nil {
		// Only these projects, whatever the roots are: a root of another
		// project crosses.
		rs.allowed = map[string]bool{}
		for _, p := range allow {
			rs.allowed[p] = true
		}
		var crossing []string
		for _, k := range rs.keys {
			kind, id, _ := parseObjectKey(k)
			p := db.projectOf(id)
			if kind == objWorktree {
				p = projectOfWorktree(db, nv, id)
			}
			if kind != objThread && !rs.allowed[p] {
				crossing = append(crossing, fmt.Sprintf("%s (project %s) ← selected", k, p))
			}
		}
		if len(crossing) > 0 {
			return nil, nil, &RemoteRefusal{Op: "pull", Crossing: crossing}
		}
	}
	if pub.scope != nil {
		// The remote's list caps what the selection allows.
		for p := range rs.allowed {
			if !pub.scope.projects[p] {
				delete(rs.allowed, p)
			}
		}
	}
	pub.aliases = rs.aliases
	s := &pullSelector{
		e: e, db: db, nv: nv, rec: rec, idx: idx, dl: dl, need: need,
		frozen: frozen, takes: takes,
		pub:     pub,
		ref:     &RemoteRefusal{Op: "pull"},
		allowed: rs.allowed,
		reach:   map[string]int64{},
		starts:  map[string]bool{},
		crossed: map[string]bool{},
	}
	for _, k := range rs.keys {
		s.pub.objs[k] = true
		s.queue = append(s.queue, k)
	}
	for _, k := range slices.Sorted(mapsKeys(extra)) {
		if kind, id, _ := parseObjectKey(k); kind == objProject {
			s.pub.aliases[id] = true
		}
		if s.pub.objs[k] {
			continue
		}
		s.pub.objs[k] = true
		s.pub.why[k] = pubWhy{from: k, ref: extra[k]}
		s.queue = append(s.queue, k)
	}
	for {
		for len(s.queue) > 0 {
			k := s.queue[0]
			s.queue = s.queue[1:]
			if err := s.follow(k); err != nil {
				return nil, nil, err
			}
		}
		if opts.optional == nil {
			break
		}
		// A restricted remote's whole pull: the forks of the threads it
		// brings in come too, if in scope.
		forks, err := s.scopedForks()
		if err != nil {
			return nil, nil, err
		}
		if len(forks) == 0 {
			break
		}
	}
	if pub.scope != nil && s.ref.empty() && need.empty() {
		if pub.deferred > 0 {
			// Every deferral asks for downloads; none left means a
			// verdict that can't settle: fail closed.
			return nil, nil, fmt.Errorf("pulling: the scope of %d objects couldn't be told", pub.deferred)
		}
		if err := scopeCheck(pub.scope, pub, s.ref, false); err != nil {
			return nil, nil, err
		}
	}
	if !s.ref.empty() {
		return nil, nil, s.ref
	}
	return s.pub, s.allowed, nil
}

// eachRemoteTie adds the worktrees the remote's events of thread t past
// the common prefix with the local log tie it to, reading staged batches
// and asking for the rest in need; it returns false while some aren't
// staged.
func eachRemoteTie(db *localDB, nv *remoteView, dl *pullStage, need *pullNeed, t string, add func(string)) (bool, error) {
	k := threadKey(t)
	rem := nv.Logs[k]
	c := 0
	if db.has(k) {
		c = commonPrefix(db.logs[k], rem)
	}
	complete := true
	for _, b := range rem[c:] {
		recs, have, err := dl.batch(b.ID, b.SHA)
		if err != nil {
			return false, err
		}
		if !have {
			need.batches[batchKey(k, b.ID)] = b.SHA
			complete = false
			continue
		}
		for _, raw := range recs {
			var ev Event
			if err := json.Unmarshal(raw, &ev); err != nil {
				return false, fmt.Errorf("%w: %s: %v", ErrRemoteChanged, k, err)
			}
			for _, w := range tiedTo(ev) {
				add(w)
			}
		}
	}
	return complete, nil
}

// eachNew calls fn with each of the remote's records of log lk past its
// common prefix with the local log, one staged batch at a time; the
// batches not staged yet it asks for in need.
func (s *pullSelector) eachNew(lk string, fn func(json.RawMessage) error) error {
	rem := s.nv.Logs[lk]
	c := 0
	if s.db.has(objectOfLog(lk)) {
		c = commonPrefix(s.db.logs[lk], rem)
	}
	for _, b := range rem[c:] {
		recs, have, err := s.dl.batch(b.ID, b.SHA)
		if err != nil {
			return err
		}
		if !have {
			s.need.batches[batchKey(lk, b.ID)] = b.SHA
			continue
		}
		for _, raw := range recs {
			if err := fn(raw); err != nil {
				return err
			}
		}
	}
	return nil
}

// sameStart reports whether a worktree here starts as the remote's.
func (s *pullSelector) sameStart(id string) (bool, error) {
	if v, ok := s.starts[id]; ok {
		return v, nil
	}
	p, err := s.e.worktreePath(id, StartFile)
	if err != nil {
		return false, err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return false, err
	}
	v := s.nv.Starts[id] == sha(data)
	s.starts[id] = v
	return v, nil
}

// localReach returns the highest sequence (or event) of k's history this
// machine holds as the remote has it: the records of the two logs'
// common prefix, given the same start; -1 if none.
func (s *pullSelector) localReach(k string) (int64, error) {
	if r, ok := s.reach[k]; ok {
		return r, nil
	}
	kind, id, _ := parseObjectKey(k)
	var r int64 = -1
	if s.db.has(k) {
		same := true
		if kind == objWorktree {
			var err error
			if same, err = s.sameStart(id); err != nil {
				return 0, err
			}
		}
		if same {
			r = 0
			if kind != objProject {
				local := s.db.logs[k]
				var err error
				if r, err = maxSeq(k, local[:commonPrefix(local, s.nv.Logs[k])]); err != nil {
					return 0, err
				}
			}
		}
	}
	s.reach[k] = r
	return r, nil
}

// atEnd reports whether this machine holds all of k's remote history.
func (s *pullSelector) atEnd(k string) (bool, error) {
	if !s.db.has(k) {
		return false, nil
	}
	kind, id, _ := parseObjectKey(k)
	if kind == objWorktree {
		if same, err := s.sameStart(id); err != nil || !same {
			return false, err
		}
	}
	for _, lk := range logsOf(k) {
		if kind == objProject {
			continue
		}
		if !batchPrefix(s.nv.Logs[lk], s.db.logs[lk]) {
			return false, nil
		}
	}
	return true, nil
}

// ownBehind reports whether an ownership reference to k has something to
// bring: k is behind, or (a worktree) a thread's ownership change naming
// it isn't here.
func (s *pullSelector) ownBehind(k string) bool {
	if s.db.behind(s.nv, s.rec, k, false) {
		return true
	}
	if kind, id, _ := parseObjectKey(k); kind == objWorktree && s.idx != nil {
		return len(s.idx.unpulled(id, s.db, s.nv, s.rec)) > 0
	}
	return false
}

// atRemoteEnd is the position of a reference read without the target's
// records: the remote's end of its log.
const atRemoteEnd = -1

// refer follows a reference from object from to k at pos (atRemoteEnd:
// all of it), described by desc.
func (s *pullSelector) refer(from, k string, pos int64, kind refKind, desc string) error {
	if k == "" || s.pub.objs[k] {
		return nil
	}
	if s.frozen.isTombstoned(k) {
		return s.referTomb(from, k, pos, kind, desc)
	}
	if _, onRemote := s.nv.Docs[k]; !onRemote {
		if kind == refReplay && !s.db.has(k) {
			s.ref.Missing = append(s.ref.Missing, fmt.Sprintf("%s (%s)", k, desc))
		}
		return nil // nothing to pull: it stays an ID, or is here
	}
	if !s.db.has(k) {
		if _, agreed := s.rec.Agreed[k]; agreed && kind != refReplay {
			return nil // deleted here: it stays an ID
		}
	}
	if s.pub.scope != nil {
		same := func() (bool, error) {
			if !s.db.has(k) {
				return true, nil // not here, or deleted here: it stays an ID
			}
			if pos == atRemoteEnd {
				return s.atEnd(k)
			}
			r, err := s.localReach(k)
			return r >= pos, err
		}
		if ok, err := scopeRefer(s.pub.scope, s.pub, s.ref, s.crossed, from, k, kind, desc, same); err != nil || !ok {
			return err
		}
	}
	if s.db.has(k) {
		var covered bool
		switch {
		case kind == refOwnership:
			covered = !s.ownBehind(k)
		case pos == atRemoteEnd:
			ok, err := s.atEnd(k)
			if err != nil {
				return err
			}
			covered = ok
		default:
			r, err := s.localReach(k)
			if err != nil {
				return err
			}
			covered = r >= pos
		}
		if covered {
			return nil
		}
	}
	okind, id, _ := parseObjectKey(k)
	if okind == objWorktree {
		if p := projectOfWorktree(s.db, s.nv, id); !s.allowed[p] {
			s.ref.Crossing = append(s.ref.Crossing, fmt.Sprintf("%s (project %s) ← %s ← %s", k, p, desc, s.pub.chain(from)))
			return nil
		}
	}
	s.pub.objs[k] = true
	s.pub.why[k] = pubWhy{from: from, ref: desc}
	s.queue = append(s.queue, k)
	return nil
}

// referTomb follows a reference to a worktree the remote keeps as a
// tombstone. A replay or head reference brings it in when it isn't here
// (or extends a tombstone here that is a prefix of it), with what it
// refers to in turn; a copy that stays as it is is checked against the
// position by the plan. Anything else names it without needing it.
func (s *pullSelector) referTomb(from, k string, pos int64, kind refKind, desc string) error {
	if s.pub.scope != nil {
		// Its project is checked before its history serves anything.
		ok, err := scopeRefer(s.pub.scope, s.pub, s.ref, s.crossed, from, k, kind, desc, func() (bool, error) { return false, nil })
		if err != nil || !ok {
			return err
		}
	}
	if kind != refReplay && kind != refHead || pos == atRemoteEnd {
		return nil
	}
	_, id, _ := parseObjectKey(k)
	if p := projectOfWorktree(s.db, s.frozen, id); !s.allowed[p] {
		if !s.crossed[k] {
			s.crossed[k] = true
			s.ref.Crossing = append(s.ref.Crossing, fmt.Sprintf("%s (a tombstone of project %s) ← %s ← %s", k, p, desc, s.pub.chain(from)))
		}
		return nil
	}
	take, err := s.takes(k)
	if err != nil || !take {
		return err
	}
	s.pub.objs[k] = true
	s.pub.why[k] = pubWhy{from: from, ref: desc}
	s.queue = append(s.queue, k)
	return nil
}

func (s *pullSelector) follow(k string) error {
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

func (s *pullSelector) followWorktree(k, id string) error {
	// The remote's ownership changes travel with the worktree (a
	// tombstone has no owner, and needs none of them).
	if s.idx != nil && !s.frozen.isTombstoned(k) {
		for _, t := range s.idx.unpulled(id, s.db, s.nv, s.rec) {
			if err := s.refer(k, threadKey(t), 0, refOwnership, "an ownership change of "+k); err != nil {
				return err
			}
		}
	}
	if d, ok := s.nv.Docs[k]; ok {
		var w Worktree
		if err := applyPortable(&w, d, worktreeFields); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrRemoteChanged, k, err)
		}
		if pk := s.db.refersProject(k, w.Project); w.Project != "" && pk != "" {
			if err := s.refer(k, pk, 0, refReplay, "the project of "+k); err != nil {
				return err
			}
		}
		if fo := w.ForkOrigin; fo != nil {
			if err := s.refer(k, worktreeKey(fo.Worktree), fo.Seq, refReplay, "the fork origin of "+k); err != nil {
				return err
			}
		}
		was := ""
		if lw := s.db.worktrees[id]; lw != nil {
			was = lw.Owner
		}
		if w.Owner != was {
			for _, t := range []string{w.Owner, was} {
				if t != "" {
					if err := s.refer(k, threadKey(t), 0, refOwnership, "an owner of "+k); err != nil {
						return err
					}
				}
			}
		}
	}
	if err := s.eachNew(k, func(raw json.RawMessage) error {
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
			return fmt.Errorf("%w: %s: %v", ErrRemoteChanged, k, err)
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
				// Restored files travel with the revert that restored
				// them, which only the thread's events can place.
				ev, desc, kind = atRemoteEnd, fmt.Sprintf("a revert in %s seq %d", k, r.Seq), refRevert
			}
			if err := s.refer(k, threadKey(r.Thread), ev, kind, desc); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return nil
}

func (s *pullSelector) followThread(k, id string) error {
	if d, ok := s.nv.Docs[k]; ok {
		var t Thread
		if err := applyPortable(&t, d, threadFields); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrRemoteChanged, k, err)
		}
		if t.Parent != nil {
			if err := s.refer(k, threadKey(t.Parent.Thread), t.Parent.Event, refParent, "the parent of "+k); err != nil {
				return err
			}
		}
		if s.pub.scope != nil {
			// What places the thread on a restricted remote comes with it.
			for _, w := range t.Shares {
				if err := s.refer(k, worktreeKey(w), 0, refTie, "a share of "+k); err != nil {
					return err
				}
			}
		}
	}
	if err := s.eachNew(k, func(raw json.RawMessage) error {
		var ev Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrRemoteChanged, k, err)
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
		if s.pub.scope != nil {
			for _, w := range tiedTo(ev) {
				if err := s.refer(k, worktreeKey(w), 0, refTie, "a worktree "+at+" names"); err != nil {
					return err
				}
			}
		}
		for _, w := range ownedBy(ev) {
			if err := s.refer(k, worktreeKey(w), 0, refOwnership, "an ownership change in "+at); err != nil {
				return err
			}
		}
		for _, o := range []string{ev.From, ev.To} {
			if o != "" && ownershipChange(ev) {
				if err := s.refer(k, threadKey(o), 0, refOwnership, "a handover in "+at); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return nil
}

func (s *pullSelector) followProject(k, id string) error {
	if !s.pub.aliases[id] {
		return nil
	}
	if err := s.eachNew(aliasesKey(id), func(raw json.RawMessage) error {
		var a CommitAlias
		if err := json.Unmarshal(raw, &a); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrRemoteChanged, aliasesKey(id), err)
		}
		for _, path := range slices.Sorted(mapsKeys(a.Paths)) {
			for _, sp := range a.Paths[path] {
				if sp.Worktree == "" {
					continue
				}
				if err := s.refer(k, worktreeKey(sp.Worktree), atRemoteEnd, refHead, fmt.Sprintf("an alias of %s in %s", a.To, aliasesKey(id))); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return nil
}

// checkAllowed refuses a selected pull's journal that writes a worktree
// or alias log of a project the selection doesn't allow: what a split
// requires there (a fork, a follower, a rewrite) is never dropped.
func checkAllowed(j *pullJournal, db *localDB, nv *remoteView, allowed map[string]bool, scope *remoteScope) error {
	// out holds the writes off the selection's allowed projects (a
	// crossing: a wider selection takes them), scoped those a restricted
	// remote's list doesn't allow (no selection takes them).
	out, scoped := map[string]bool{}, map[string]bool{}
	// A fork is checked as the object it forks.
	forkOf := map[string]string{}
	for _, f := range j.Forks {
		forkOf[f.Key] = f.From
	}
	var serr error
	check := func(k string) {
		if from, ok := forkOf[k]; ok {
			k = from
		}
		kind, id, err := parseObjectKey(k)
		if err != nil {
			out[k] = true
			return
		}
		if scope != nil {
			// A restricted remote's: every object written, threads
			// included, must be in scope, its verdict complete.
			v, err := scope.check(k)
			if err != nil {
				serr = err
				return
			}
			if !v.in || !v.complete {
				scoped[k] = true
				return
			}
		}
		switch kind {
		case objProject:
			if !allowed[db.projectOf(id)] {
				out[k] = true
			}
		case objWorktree:
			if !allowed[projectOfWorktree(db, nv, id)] {
				out[k] = true
			}
		}
	}
	// Every worktree the journal starts (planned starts are staged,
	// StartRefs) or writes the document of.
	for _, wt := range j.startKeys() {
		check(worktreeKey(wt))
	}
	for _, l := range j.Logs {
		if kind, id, err := parseLogKey(l.Key); err == nil && kind == objProject {
			check(projectKey(id))
			continue
		}
		check(objectOfLog(l.Key))
	}
	for _, f := range j.Forks {
		check(f.From)
	}
	for _, d := range j.Docs {
		if kind, _, err := parseObjectKey(d.Key); scope != nil || err == nil && kind == objWorktree {
			check(d.Key)
		}
	}
	if serr != nil {
		return serr
	}
	if len(out)+len(scoped) == 0 {
		return nil
	}
	ref := &RemoteRefusal{Op: "pull"}
	for _, k := range slices.Sorted(mapsKeys(scoped)) {
		ref.OutOfScope = append(ref.OutOfScope, k+" (a write the pull requires)")
	}
	for _, k := range slices.Sorted(mapsKeys(out)) {
		ref.Crossing = append(ref.Crossing, k+" (a write the pull requires)")
	}
	return ref
}

// checkNotBehind is push's step 3 check: nothing it publishes over may be
// behind the remote. For everything, no object; for a selection, no
// object of the publication and no root the same selection has in a pull.
func (e *Engine) checkNotBehind(db *localDB, nv *remoteView, rec *receipt, idx *ownerIndex, sel PushSelection, pub *publication) error {
	out := map[string]bool{}
	if sel.everything() {
		for k := range nv.Docs {
			// A left-out alias log is compared by its fields only.
			kind, id, _ := parseObjectKey(k)
			if !pub.isLeft(k) && db.behind(nv, rec, k, kind != objProject || !pub.aliasLeft(id)) {
				out[k] = true
			}
		}
	} else {
		for k := range pub.objs {
			kind, id, _ := parseObjectKey(k)
			if db.behind(nv, rec, k, kind != objProject || pub.aliases[id]) {
				out[k] = true
			}
		}
		rs, err := selectRoots(db, nv, idx, sel)
		if err != nil {
			return err
		}
		for _, k := range rs.keys {
			if pub.isLeft(k) {
				continue // left out: nothing of it is published
			}
			kind, id, _ := parseObjectKey(k)
			if db.behind(nv, rec, k, kind != objProject || rs.aliases[id] && !pub.aliasLeft(id)) {
				out[k] = true
			}
			if kind == objWorktree && idx != nil {
				for _, t := range idx.unpulled(id, db, nv, rec) {
					if !pub.isLeft(threadKey(t)) {
						out[threadKey(t)] = true
					}
				}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return &RemoteBehindError{Keys: slices.Sorted(mapsKeys(out))}
}

// scopedForks adds to the pull set the remote's threads forked from a
// thread in it, unless out of scope, and returns them.
func (s *pullSelector) scopedForks() ([]string, error) {
	var added []string
	for _, k := range slices.Sorted(mapsKeys(s.nv.Docs)) {
		kind, _, err := parseObjectKey(k)
		if err != nil || kind != objThread || s.pub.objs[k] {
			continue
		}
		var t Thread
		if err := applyPortable(&t, s.nv.Docs[k], threadFields); err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrRemoteChanged, k, err)
		}
		if t.Parent == nil || !s.pub.objs[threadKey(t.Parent.Thread)] {
			continue
		}
		v, err := s.pub.scope.check(k)
		if err != nil {
			return nil, err
		}
		if !v.complete {
			s.pub.deferred++ // its events are asked for: next round
			continue
		}
		if !v.in {
			continue
		}
		s.pub.objs[k] = true
		s.pub.why[k] = pubWhy{from: threadKey(t.Parent.Thread), ref: "a fork of " + threadKey(t.Parent.Thread)}
		s.queue = append(s.queue, k)
		added = append(added, k)
	}
	return added, nil
}
