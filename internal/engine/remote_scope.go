package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fantashley/pair-tree/internal/store"
)

// Restricted remotes: docs/DESIGN.md, "Restricted remotes".

// ErrPushIntentHere is returned by RemoteProjects while the remote has an
// interrupted push, planned under the list it would change.
var ErrPushIntentHere = errors.New("an interrupted push to this remote must be settled first: run pair-tree remote push, or pass --discard-intent")

// checkProjectList checks and sorts a remote's list of projects.
func checkProjectList(list []string) ([]string, error) {
	if len(list) == 0 {
		return nil, nil
	}
	for _, p := range list {
		if err := store.CheckObjectID(p); err != nil || !strings.HasPrefix(p, store.PrefixProject+"_") {
			return nil, fmt.Errorf("%q isn't a project ID", p)
		}
	}
	return slices.Compact(slices.Sorted(slices.Values(list))), nil
}

// remoteScope decides what a restricted remote's list allows: a
// worktree, project or alias log by its project; a thread by the
// projects of every worktree tied to it.
type remoteScope struct {
	remote   string
	list     []string
	projects map[string]bool
	db       *localDB
	nv       *remoteView
	owners   map[string][]string // thread → the worktrees whose owner it is, either side
	// more, if set, adds the worktrees tied to thread t by events this
	// machine doesn't have (the remote's past the common prefix); it
	// returns false while some of them aren't at hand.
	more func(t string, add func(wt string)) (bool, error)
	// strict makes a verdict that isn't complete out of scope (push,
	// which downloads no events: a thread the remote has events of that
	// aren't here can't be placed).
	strict  bool
	lacking map[string]bool // threads whose more returned false
	// optional are roots a whole push or pull adds only if in scope:
	// shared forks of the listed projects' worktrees.
	optional  map[string]bool
	memo      map[string]scopeVerdict
	memoProjs map[string]map[string]bool
}

// scopeVerdict is whether an object is in scope, why not, and whether
// everything it depends on was at hand (if not, it is provisional).
type scopeVerdict struct {
	in       bool
	why      string
	complete bool
}

// newScope returns the scope of a restricted remote's list, or nil for an
// unrestricted remote.
func newScope(c *RemoteConfig, db *localDB, nv *remoteView) *remoteScope {
	if c == nil || len(c.Projects) == 0 {
		return nil
	}
	s := &remoteScope{
		remote: c.Name, list: c.Projects, projects: map[string]bool{},
		db: db, nv: nv, owners: map[string][]string{}, optional: map[string]bool{}, lacking: map[string]bool{}, memo: map[string]scopeVerdict{}, memoProjs: map[string]map[string]bool{},
	}
	for _, p := range c.Projects {
		s.projects[db.projectOf(p)] = true
	}
	for id, w := range db.worktrees {
		if w.Owner != "" {
			s.owners[w.Owner] = append(s.owners[w.Owner], id)
		}
	}
	for k, d := range nv.Docs {
		if kind, id, err := parseObjectKey(k); err == nil && kind == objWorktree {
			if o := docString(d, "owner"); o != "" {
				s.owners[o] = append(s.owners[o], id)
			}
		}
	}
	return s
}

// tiedTo returns the worktrees an event ties its thread to: its
// worktree, with or without a head, its heads, and a revert's detached
// and left ones.
func tiedTo(ev Event) []string {
	var out []string
	if ev.Worktree != "" {
		out = append(out, ev.Worktree)
	}
	for w := range ev.Heads {
		out = append(out, w)
	}
	out = append(out, ev.Detached...)
	out = append(out, ev.Left...)
	return slices.DeleteFunc(out, func(w string) bool { return w == "" })
}

// sharesOf returns a thread's shares, here and on the remote.
func (s *remoteScope) sharesOf(id string) []string {
	var out []string
	if t := s.db.threads[id]; t != nil {
		out = append(out, t.Shares...)
	}
	if d, ok := s.nv.Docs[threadKey(id)]; ok {
		var shares []string
		if raw, ok := d["shares"]; ok && !isNull(raw) {
			_ = json.Unmarshal(raw, &shares)
		}
		out = append(out, shares...)
	}
	return slices.Compact(slices.Sorted(slices.Values(out)))
}

// parentsOf returns a thread's parent, here and on the remote (one, or
// two if the sides disagree).
func (s *remoteScope) parentsOf(id string) []string {
	var out []string
	if t := s.db.threads[id]; t != nil && t.Parent != nil && t.Parent.Thread != "" {
		out = append(out, t.Parent.Thread)
	}
	if d, ok := s.nv.Docs[threadKey(id)]; ok {
		if raw, ok := d["parent"]; ok && !isNull(raw) {
			var p ThreadParent
			if json.Unmarshal(raw, &p) == nil && p.Thread != "" {
				out = append(out, p.Thread)
			}
		}
	}
	return slices.Compact(slices.Sorted(slices.Values(out)))
}

// thread returns whether thread id is in scope: tied to projects, all on
// the list, its parent in scope too.
func (s *remoteScope) thread(id string) (scopeVerdict, error) {
	v, _, err := s.threadIn(id, map[string]bool{})
	return v, err
}

func (s *remoteScope) threadIn(id string, stack map[string]bool) (scopeVerdict, map[string]bool, error) {
	if v, ok := s.memo[id]; ok {
		return v, s.memoProjs[id], nil
	}
	if stack[id] {
		return scopeVerdict{why: "the parents of " + threadKey(id) + " loop", complete: true}, nil, nil
	}
	stack[id] = true
	defer delete(stack, id)
	projs := map[string]bool{}
	why, complete, err := s.tie(id, projs)
	if err != nil {
		return scopeVerdict{}, nil, err
	}
	v := scopeVerdict{complete: complete}
	if why == "" {
		for _, p := range s.parentsOf(id) {
			if _, held := s.nv.Docs[threadKey(id)]; held && s.nv.isDeleted(threadKey(p)) {
				// A fork the remote keeps of a thread it deleted: what
				// the parent was tied to went with it. Where the delete
				// recorded that, the record places the parent, even
				// with a copy of it here (the copy may have gone on);
				// without one it fails closed. (A fork the remote never
				// held is placed as before, and left out of pushes.)
				if why = s.placedParent(id, p, projs); why != "" {
					break
				}
				continue
			}
			pv, pp, err := s.threadIn(p, stack)
			if err != nil {
				return scopeVerdict{}, nil, err
			}
			v.complete = v.complete && pv.complete
			if !pv.in {
				why = fmt.Sprintf("its parent is out of scope: %s", pv.why)
				break
			}
			for q := range pp {
				projs[q] = true
			}
		}
	}
	switch {
	case why != "":
		v.why = why
	case len(projs) == 0:
		v.why = threadKey(id) + " is tied to no project"
	default:
		all := slices.Sorted(mapsKeys(projs))
		v.in = true
		for _, p := range all {
			v.in = v.in && s.projects[p]
		}
		if !v.in {
			v.why = fmt.Sprintf("%s belongs to %s; remote %s takes only %s", threadKey(id), strings.Join(all, ", "), s.remote, strings.Join(s.list, ", "))
		}
	}
	if v.complete {
		s.memo[id], s.memoProjs[id] = v, projs
	}
	return v, projs, nil
}

// placedParent adds to projs the projects the remote's delete of thread
// p recorded for it, for its kept fork id. It returns why the record
// can't place the fork, failing closed: no sound record, a fork that
// isn't the one the remote holds (another parent or fork point here),
// or a recorded project the remote joined into another since, which
// this machine hasn't applied.
func (s *remoteScope) placedParent(id, p string, projs map[string]bool) string {
	gone := fmt.Sprintf("its parent %s is deleted on the remote", threadKey(p))
	rp := s.nv.remoteParent(id)
	if rp == nil || rp.Thread != p {
		return gone
	}
	if t := s.db.threads[id]; t != nil && (t.Parent == nil || t.Parent.Thread != rp.Thread || t.Parent.Event != rp.Event) {
		return gone
	}
	ps, ok := s.nv.placedOf(p)
	if !ok {
		return gone + ", and the delete didn't record where it belonged"
	}
	for _, q := range ps {
		if j := s.nv.Joined[q]; j != nil && s.db.projectOf(q) != s.db.projectOf(j.Into) {
			return fmt.Sprintf("its deleted parent %s belonged to %s, which the remote joined into %s: pull to apply the join first", threadKey(p), q, j.Into)
		}
		projs[s.db.projectOf(q)] = true
	}
	return ""
}

// tie adds the projects of the worktrees tied to thread id itself to
// projs. It returns why the thread can't be placed, failing closed, if
// so.
func (s *remoteScope) tie(id string, projs map[string]bool) (string, bool, error) {
	k := threadKey(id)
	_, onRemote := s.nv.Docs[k]
	if !s.db.has(k) && !onRemote {
		return threadKey(id) + " is neither here nor on the remote", true, nil
	}
	wts := map[string]bool{}
	add := func(w string) { wts[w] = true }
	err := eachRecord(s.db.logs[k], func(raw json.RawMessage) error {
		var ev Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
		for _, w := range tiedTo(ev) {
			add(w)
		}
		return nil
	})
	if err != nil {
		return "", false, err
	}
	complete := true
	if s.more != nil {
		if complete, err = s.more(id, add); err != nil {
			return "", false, err
		}
		if !complete {
			s.lacking[id] = true
		}
	}
	for _, w := range s.owners[id] {
		add(w)
	}
	for _, w := range s.sharesOf(id) {
		add(w)
	}
	for _, w := range slices.Sorted(mapsKeys(wts)) {
		p := projectOfWorktree(s.db, s.nv, w)
		if p == "" {
			return fmt.Sprintf("the project of %s, tied to %s, is unknown", worktreeKey(w), threadKey(id)), complete, nil
		}
		projs[p] = true
	}
	return "", complete, nil
}

// lackingFrom returns the threads among id and its parents whose events
// aren't all at hand.
func (s *remoteScope) lackingFrom(id string) []string {
	var out []string
	seen := map[string]bool{}
	for q := []string{id}; len(q) > 0; q = q[1:] {
		if seen[q[0]] {
			continue
		}
		seen[q[0]] = true
		if s.lacking[q[0]] {
			out = append(out, threadKey(q[0]))
		}
		q = append(q, s.parentsOf(q[0])...)
	}
	return out
}

// allHere reports whether every event the remote has of thread t is
// here: the scope can be told without downloading.
func allHere(db *localDB, nv *remoteView, t string) bool {
	k := threadKey(t)
	if !db.has(k) {
		return len(nv.Logs[k]) == 0
	}
	return commonPrefix(db.logs[k], nv.Logs[k]) == len(nv.Logs[k])
}

// check returns whether the object k is in scope.
func (s *remoteScope) check(k string) (scopeVerdict, error) {
	kind, id, err := parseObjectKey(k)
	if err != nil {
		return scopeVerdict{}, err
	}
	p := s.db.projectOf(id)
	switch kind {
	case objThread:
		v, err := s.thread(id)
		if err == nil && s.strict && !v.complete {
			v = scopeVerdict{why: fmt.Sprintf("the remote has events of %s that aren't here, so the scope of %s can't be told: pull it first", strings.Join(s.lackingFrom(id), ", "), k), complete: true}
		}
		return v, err
	case objWorktree:
		if p = projectOfWorktree(s.db, s.nv, id); p == "" {
			return scopeVerdict{why: "the project of " + k + " is unknown", complete: true}, nil
		}
	}
	if !s.projects[p] {
		return scopeVerdict{why: fmt.Sprintf("%s belongs to %s; remote %s takes only %s", k, p, s.remote, strings.Join(s.list, ", ")), complete: true}, nil
	}
	return scopeVerdict{in: true, complete: true}, nil
}

// selection returns what --all means on the restricted remote: each
// listed project this machine has (with remoteToo, or the remote has),
// and as optional roots for a push every thread here in scope, for a
// pull (remoteToo) every thread either side has sharing one of the
// listed projects' worktrees, unchecked: its selection checks each, with
// each plan's PairDB and the remote's events, leaving out one gone or
// out of scope, and adds forks of what it brings in. (So the pull's
// selection reads no log, and can't miss a tie only the remote's events
// have.)
func (s *remoteScope) selection(remoteToo bool) (PushSelection, error) {
	var sel PushSelection
	for _, p := range s.list {
		_, onRemote := s.nv.Docs[projectKey(p)]
		if s.db.projects[p] != nil || remoteToo && onRemote {
			sel.Projects = append(sel.Projects, p)
		}
	}
	threads := map[string]bool{}
	for id := range s.db.threads {
		threads[id] = true
	}
	if remoteToo {
		for k := range s.nv.Docs {
			if kind, id, err := parseObjectKey(k); err == nil && kind == objThread {
				threads[id] = true
			}
		}
	}
	for _, t := range slices.Sorted(mapsKeys(threads)) {
		if !remoteToo {
			// Push: every thread here in scope. One that is as far as
			// this machine knows, but whose remote events aren't all
			// here, is selected outright, so the push refuses it (pull
			// first) instead of leaving it out unsaid.
			if v, err := s.thread(t); err != nil {
				return sel, err
			} else if v.in {
				sel.Threads = append(sel.Threads, t)
				s.optional[t] = v.complete
			}
			continue
		}
		for _, w := range s.sharesOf(t) {
			if s.projects[projectOfWorktree(s.db, s.nv, w)] {
				sel.Threads = append(sel.Threads, t)
				s.optional[t] = true
				break
			}
		}
	}
	return sel, nil
}

// RemoteProjectsOptions change a remote's list of projects.
type RemoteProjectsOptions struct {
	// Projects is the new list; Unrestricted removes it instead.
	Projects     []string
	Unrestricted bool
	// DiscardIntent settles an interrupted push's intent first: finished
	// if its generation is on the remote, else removed, publishing
	// nothing.
	DiscardIntent bool
}

// RemoteProjectsResult is what RemoteProjects did.
type RemoteProjectsResult struct {
	Remote   string   `json:"remote"`
	Projects []string `json:"projects,omitempty"` // none: unrestricted
	// Intent is what became of an interrupted push's intent: "published"
	// (its generation, Gen, was on the remote) or "discarded".
	Intent string `json:"intent,omitempty"`
	Gen    int64  `json:"gen,omitempty"`
	// AutoOff are the projects whose automatic push and pull mapping to
	// this remote was turned off, since the list drops them.
	AutoOff []string `json:"auto_off,omitempty"`
}

// RemoteProjects replaces the list of projects the remote named name is
// limited to, or removes it, under the remote's lock (docs/DESIGN.md,
// "Restricted remotes").
func (e *Engine) RemoteProjects(ctx context.Context, name string, opts RemoteProjectsOptions) (*RemoteProjectsResult, error) {
	if opts.Unrestricted == (len(opts.Projects) > 0) {
		return nil, errors.New("give the projects (--only-project), or --unrestricted")
	}
	list, err := checkProjectList(opts.Projects)
	if err != nil {
		return nil, err
	}
	unlock, err := e.s.LockRemote(ctx, name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	c, err := e.Remote(name)
	if err != nil {
		return nil, err
	}
	// A dropped project's ID stands for its survivor. A join holds this
	// remote's lock throughout, so the redirects are settled here.
	rs, err := e.redirects()
	if err != nil {
		return nil, err
	}
	list = rs.resolveList(list)
	res := &RemoteProjectsResult{Remote: name, Projects: list}
	if j, err := e.readJournal(); err != nil {
		return nil, err
	} else if j != nil && j.Remote == name {
		return nil, fmt.Errorf("remote %s: %w", name, ErrPullPendingHere)
	}
	rec, err := e.readReceipt(name)
	if err != nil {
		return nil, err
	}
	in, err := e.livePushIntent(name, rec)
	if err != nil {
		return nil, err
	}
	if in != nil {
		if !opts.DiscardIntent {
			return nil, fmt.Errorf("remote %s: %w", name, ErrPushIntentHere)
		}
		if res.Intent, res.Gen, err = e.settleIntent(ctx, c, rec, in); err != nil {
			return nil, err
		}
		if err := e.atStep("remote-projects-intent"); err != nil {
			return nil, err
		}
	}
	if list != nil {
		// The mappings of the projects it drops go first: interrupted,
		// it leaves at worst no mapping.
		if res.AutoOff, err = e.autoOffExcept(ctx, name, list); err != nil {
			return nil, err
		}
		if err := e.atStep("remote-projects-auto"); err != nil {
			return nil, err
		}
	}
	// Saved holding the blob guard, as every write of a list is.
	if len(list) > 0 {
		guard, err := e.s.Lock(ctx)
		if err != nil {
			return nil, err
		}
		defer guard.Release()
	}
	c.Projects = list
	if err := e.saveRemote(c); err != nil {
		return nil, err
	}
	return res, nil
}

// settleIntent settles the live push intent in of the remote c, whose
// lock the caller holds, before a change of the remote's configuration:
// through the remote as configured now, an intent whose generation is
// there byte for byte is recorded as published ("published", its
// generation), one whose generation isn't is removed ("discarded").
func (e *Engine) settleIntent(ctx context.Context, c *RemoteConfig, rec *receipt, in *pushIntent) (string, int64, error) {
	r, err := e.openRemote(ctx, c)
	if err != nil {
		return "", 0, err
	}
	fate, err := intentFate(ctx, r, in)
	if err != nil {
		return "", 0, err
	}
	if fate == intentWon {
		// Published already: record it as any push would.
		next, err := e.finishPush(ctx, c.Name, r, rec, 0)
		if err != nil {
			return "", 0, err
		}
		if read, _ := next.readTo(); read >= in.Gen {
			return "published", in.Gen, nil
		}
		// A generation written meanwhile made it lost after all, and
		// finishPush dropped it.
		return "discarded", 0, nil
	}
	if err := e.removePushIntent(c.Name); err != nil {
		return "", 0, err
	}
	return "discarded", 0, nil
}

// autoOffExcept removes the automatic mappings to remote name of every
// project not in list, holding the state lock (the caller holds the
// remote's), and returns those projects.
func (e *Engine) autoOffExcept(ctx context.Context, name string, list []string) ([]string, error) {
	ents, err := os.ReadDir(filepath.Join(e.s.Root(), "projects"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	unlock, err := e.s.LockAutoState(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var off []string
	for _, ent := range ents {
		p := ent.Name()
		if !ent.IsDir() || store.CheckObjectID(p) != nil || slices.Contains(list, p) {
			continue
		}
		m, err := e.AutoMappingOf(p)
		if err != nil {
			return nil, err
		}
		if m == nil || m.Remote != name {
			continue
		}
		path, err := e.autoPath(p, autoMappingFile)
		if err != nil {
			return nil, err
		}
		if err := e.s.RemoveFile(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		off = append(off, p)
	}
	return off, nil
}

// scopeNote returns why a mapping of project to the remote c does
// nothing because the remote's list leaves it out, else "".
func scopeNote(c *RemoteConfig, project string) string {
	if len(c.Projects) == 0 || slices.Contains(c.Projects, project) {
		return ""
	}
	return fmt.Sprintf("remote %s takes only %s, not project %s (pair-tree remote projects %s)", c.Name, strings.Join(c.Projects, ", "), project, c.Name)
}

// ErrNotAllowed is returned for a project a restricted remote's list
// leaves out.
var ErrNotAllowed = errors.New("not allowed by the remote's list of projects")
