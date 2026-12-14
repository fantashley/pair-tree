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

	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/store"
)

// Publishing a project join to a remote, and applying a published one
// here: see docs/DESIGN.md, "Publishing a join".

// RemoteFormat5 is the format of a generation that publishes a project
// join, and of every compaction generation and checkpoint after the
// first one.
const RemoteFormat5 = 5

// ErrJoinUnapplied is returned by a push, a publication or an automatic
// transfer when the remote holds a project join that isn't applied
// here and that the transfer would write under.
var ErrJoinUnapplied = errors.New("the remote joined two projects, which isn't applied here")

// ErrJoinConflict is wrapped by a pull's refusal of a remote join this
// machine's own redirects contradict.
var ErrJoinConflict = errors.New("the remote's join contradicts a join made here")

// genJoin is a format-5 generation's join: project From is Into from
// here on. IdentityKind and Identity are From's; Aliases is the
// position of From's alias log in the state the generation applies to.
type genJoin struct {
	From         string  `json:"from"`
	Into         string  `json:"into"`
	IdentityKind string  `json:"identity_kind,omitempty"`
	Identity     string  `json:"identity,omitempty"`
	Aliases      *logPos `json:"aliases,omitempty"`
}

// viewJoin is a joined project in the remote's state, by its dropped
// ID: the project it leads to, the dropped project's identity, and the
// generation that joined it.
type viewJoin struct {
	Into         string `json:"into"`
	IdentityKind string `json:"identity_kind,omitempty"`
	Identity     string `json:"identity,omitempty"`
	Gen          int64  `json:"gen"`
	// Forgot is the latest time of the retirements of the dropped
	// project's alias batches that a compaction forgot: a location gc
	// finds under them counts as retired then.
	Forgot *time.Time `json:"forgot,omitempty"`
}

func validProjectID(id string) bool {
	kind, _, err := parseObjectKey(projectKey(id))
	return err == nil && kind == objProject
}

// joinedSound reports whether the state's joins are what replaying
// generations leaves: valid IDs, flat (no join leads to a joined
// project), each made by a generation from the first join's to the
// state's, the first join's among them; the state holds every
// survivor's document, and nothing under a dropped ID (no document, no
// alias log, no worktree of it, tombstoned or not).
func (v *remoteView) joinedSound() bool {
	first := int64(0)
	for id, j := range v.Joined {
		if j == nil || !validProjectID(id) || !validProjectID(j.Into) || j.Into == id || v.Joined[j.Into] != nil {
			return false
		}
		if j.Gen < 1 || j.Gen < v.Format5 || j.Gen > v.Gen {
			return false
		}
		if first == 0 || j.Gen < first {
			first = j.Gen
		}
		if _, ok := v.Docs[projectKey(j.Into)]; !ok {
			return false
		}
		if _, ok := v.Docs[projectKey(id)]; ok || len(v.Logs[aliasesKey(id)]) > 0 {
			return false
		}
	}
	if len(v.Joined) == 0 {
		return v.Format5 == 0
	}
	if first != v.Format5 {
		return false
	}
	for k, d := range v.Docs {
		if kind, _, err := parseObjectKey(k); err == nil && kind == objWorktree && v.Joined[docString(d, "project")] != nil {
			return false
		}
	}
	for _, t := range v.Tombstoned {
		if t == nil || v.Joined[docString(t.Doc, "project")] != nil {
			return false
		}
	}
	return true
}

// applyJoin applies g's join to the state: the dropped project's
// document and alias log leave it, every worktree document naming it
// (tombstones' too) names the survivor, and earlier joins into it lead
// to the survivor. g's own log extension is applied by apply, after.
func (v *remoteView) applyJoin(g *generation) error {
	j := g.Join
	bad := func(what string) error {
		return fmt.Errorf("%w: generation %d joins project %q into %q: %s", ErrRemoteChanged, g.Gen, j.From, j.Into, what)
	}
	if !validProjectID(j.From) || !validProjectID(j.Into) || j.From == j.Into {
		return bad("not two projects")
	}
	if old := v.Joined[j.From]; old != nil {
		return bad(fmt.Sprintf("generation %d joined it into %s already", old.Gen, old.Into))
	}
	if old := v.Joined[j.Into]; old != nil {
		return bad(fmt.Sprintf("generation %d joined the survivor into %s", old.Gen, old.Into))
	}
	if _, ok := v.Docs[projectKey(j.Into)]; !ok {
		return bad("the remote doesn't hold the survivor")
	}
	if (j.Identity == "") != (j.IdentityKind == "") && j.Identity != "" {
		return bad("an identity without its kind")
	}
	for lk := range g.Logs {
		if lk != aliasesKey(j.Into) {
			return bad(fmt.Sprintf("it extends %s", lk))
		}
	}
	bs := v.Logs[aliasesKey(j.From)]
	pos := logPos{}
	if j.Aliases != nil {
		pos = *j.Aliases
	}
	if len(bs) != pos.Batches || len(bs) > 0 && bs[len(bs)-1].SHA != pos.SHA || len(bs) == 0 && pos.SHA != "" {
		return bad("the dropped project's alias log isn't at that position")
	}
	delete(v.Docs, projectKey(j.From))
	delete(v.Logs, aliasesKey(j.From))
	into, err := json.Marshal(j.Into)
	if err != nil {
		return err
	}
	for k, d := range v.Docs {
		if kind, _, err := parseObjectKey(k); err != nil || kind != objWorktree || docString(d, "project") != j.From {
			continue
		}
		d = maps.Clone(d)
		d["project"] = into
		v.Docs[k] = d
	}
	for k, t := range v.Tombstoned {
		if t == nil || docString(t.Doc, "project") != j.From {
			continue
		}
		c := *t
		c.Doc = maps.Clone(t.Doc)
		c.Doc["project"] = into
		v.Tombstoned[k] = &c
	}
	for id, old := range v.Joined {
		if old.Into == j.From {
			c := *old
			c.Into = j.Into
			v.Joined[id] = &c
		}
	}
	if v.Joined == nil {
		v.Joined = map[string]*viewJoin{}
	}
	v.Joined[j.From] = &viewJoin{Into: j.Into, IdentityKind: j.IdentityKind, Identity: j.Identity, Gen: g.Gen}
	return nil
}

// RemoteJoin is a project join the remote's state holds.
type RemoteJoin struct {
	Dropped string `json:"dropped"`
	Into    string `json:"into"`
	Gen     int64  `json:"gen"`
	// Applied reports whether it is applied here.
	Applied bool `json:"applied"`
}

// hereUnder returns the dropped project IDs that something here is
// still (or again) recorded under: a project of that ID, or a worktree
// whose project it is. It reads only for the IDs in ids.
func (e *Engine) hereUnder(ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	for _, id := range ids {
		if _, err := e.Project(id); err == nil {
			out[id] = true
		} else if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	wts, err := e.listWorktrees("", true)
	if err != nil {
		return nil, err
	}
	for _, w := range wts {
		if slices.Contains(ids, w.Project) {
			out[w.Project] = true
		}
	}
	return out, nil
}

// remoteJoins returns the joins of the remote's state v, each with
// whether it is applied here: this machine has a redirect for the
// dropped project, both lead to the same project through its redirects,
// and nothing is here under the dropped ID.
func (e *Engine) remoteJoins(v *remoteView) ([]RemoteJoin, error) {
	if len(v.Joined) == 0 {
		return nil, nil
	}
	rs, err := e.redirects()
	if err != nil {
		return nil, err
	}
	ids := slices.Sorted(maps.Keys(v.Joined))
	here, err := e.hereUnder(ids)
	if err != nil {
		return nil, err
	}
	var out []RemoteJoin
	for _, id := range ids {
		j := v.Joined[id]
		out = append(out, RemoteJoin{
			Dropped: id, Into: j.Into, Gen: j.Gen,
			Applied: rs[id] != nil && rs.resolve(id) == rs.resolve(j.Into) && !here[id],
		})
	}
	return out, nil
}

// unappliedJoins returns the joins of v that aren't applied here.
func (e *Engine) unappliedJoins(v *remoteView) ([]RemoteJoin, error) {
	js, err := e.remoteJoins(v)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(js, func(j RemoteJoin) bool { return j.Applied }), nil
}

// transferProjects returns the projects a transfer of sel with the
// remote configured as c may write: all (true) for an unrestricted
// whole transfer; else a set holding each project as written and as
// this machine's redirects read it. allow, if not nil, is an automatic
// pull's own; more are worktree keys a push publishes.
func (e *Engine) transferProjects(db *localDB, nv *remoteView, c *RemoteConfig, sel PushSelection, allow []string, more []string) (map[string]bool, bool, error) {
	set := map[string]bool{}
	add := func(p string) {
		if p != "" {
			set[p], set[db.projectOf(p)] = true, true
		}
	}
	worktree := func(id string) {
		if w := db.worktrees[id]; w != nil {
			add(w.Project)
		}
		// (A worktree the remote tombstoned or deleted is no root, and
		// nothing is written to it.)
		if d, ok := nv.Docs[worktreeKey(id)]; ok {
			add(docString(d, "project"))
		}
	}
	// The projects named: an automatic pull's, the list's, or the
	// selection's.
	var named []string
	switch {
	case allow != nil:
		named = allow
	case sel.everything():
		if len(c.Projects) == 0 {
			return nil, true, nil
		}
		named = c.Projects
	default:
		named = sel.Projects
	}
	for _, p := range named {
		add(p)
	}
	// Their root worktrees, as a selection of the projects has them
	// (selectRoots): live on the remote, of a named project by either
	// side's document, and no tombstone here. A worktree the remote
	// calls S and this machine X counts for both.
	if len(named) > 0 {
		in := maps.Clone(set)
		for k, d := range nv.Docs {
			kind, id, err := parseObjectKey(k)
			if err != nil || kind != objWorktree {
				continue
			}
			w := db.worktrees[id]
			if w != nil && w.Tombstone {
				continue
			}
			p := docString(d, "project")
			if in[p] || in[db.projectOf(p)] || w != nil && (in[w.Project] || in[db.projectOf(w.Project)]) {
				worktree(id)
			}
		}
	}
	if allow == nil && !sel.everything() {
		// The selection's other roots on both sides: the worktrees it
		// names, and those a thread it names owns or shares.
		roots := sel
		roots.Projects = nil
		rs, err := selectRoots(db, nv, nil, roots)
		if err != nil {
			return nil, false, err
		}
		for _, k := range rs.keys {
			if kind, id, _ := parseObjectKey(k); kind == objWorktree {
				worktree(id)
			}
		}
		for _, id := range sel.Worktrees {
			worktree(id)
		}
		for _, t := range sel.Threads {
			for id, w := range db.worktrees {
				if w.Owner == t {
					worktree(id)
				}
			}
			if th := db.threads[t]; th != nil {
				for _, id := range th.Shares {
					worktree(id)
				}
			}
			for k, d := range nv.Docs {
				if kind, id, err := parseObjectKey(k); err == nil && kind == objWorktree && docString(d, "owner") == t {
					worktree(id)
				}
			}
		}
	}
	for _, k := range more {
		if kind, id, err := parseObjectKey(k); err == nil && kind == objWorktree {
			worktree(id)
		} else if err == nil && kind == objProject {
			add(id)
		}
	}
	// A fork the remote keeps of a thread it deleted is placed by the
	// projects the delete recorded for the parent (docs/DESIGN.md,
	// "Placing a deleted parent"), and so is every thread below the
	// fork, through its parents. So a join of one of those matters to
	// a transfer of a thread the selection names, or of one that owns
	// a worktree of the projects found so far: its parents are
	// followed, by either side's document as the scope follows them,
	// to each deleted one's record.
	in := maps.Clone(set)
	owns := map[string]bool{}
	for _, w := range db.worktrees {
		if w.Owner != "" && (in[w.Project] || in[db.projectOf(w.Project)]) {
			owns[w.Owner] = true
		}
	}
	for k, d := range nv.Docs {
		if kind, _, err := parseObjectKey(k); err == nil && kind == objWorktree {
			if o, p := docString(d, "owner"), docString(d, "project"); o != "" && (in[p] || in[db.projectOf(p)]) {
				owns[o] = true
			}
		}
	}
	for _, id := range sel.Threads {
		owns[id] = true
	}
	seen := map[string]bool{}
	var up func(id string)
	up = func(id string) {
		if seen[id] {
			return
		}
		seen[id] = true
		var parents []string
		if t := db.threads[id]; t != nil && t.Parent != nil && t.Parent.Thread != "" {
			parents = append(parents, t.Parent.Thread)
		}
		if rp := nv.remoteParent(id); rp != nil {
			parents = append(parents, rp.Thread)
		}
		for _, p := range parents {
			if _, held := nv.Docs[threadKey(p)]; held {
				up(p)
				continue
			}
			if ps, ok := nv.placedOf(p); ok {
				for _, q := range ps {
					add(q)
				}
			} else {
				up(p) // a parent only this machine holds
			}
		}
	}
	for id := range owns {
		up(id)
	}
	return set, false, nil
}

// relevantJoins returns the unapplied joins of v that a transfer which
// may write the projects in set (all of them with all) would write
// under.
func (e *Engine) relevantJoins(db *localDB, v *remoteView, set map[string]bool, all bool) ([]RemoteJoin, error) {
	js, err := e.unappliedJoins(v)
	if err != nil {
		return nil, err
	}
	var out []RemoteJoin
	for _, j := range js {
		if all || set[j.Dropped] || set[j.Into] || set[db.projectOf(j.Dropped)] || set[db.projectOf(j.Into)] {
			out = append(out, j)
		}
	}
	return out, nil
}

// joinsNeeded is returned by a pull that found relevant joins of the
// remote not applied here: RemotePull applies them and pulls again.
type joinsNeeded struct {
	gen   int64
	joins []RemoteJoin
	// recovered is the interrupted pull the pull finished first.
	recovered string
	// view is the remote's state the joins were read from: a dry run's
	// evidence (a real one reads the cache again, under its locks).
	view *remoteView
}

func (j *joinsNeeded) Error() string {
	var parts []string
	for _, x := range j.joins {
		parts = append(parts, fmt.Sprintf("%s into %s", x.Dropped, x.Into))
	}
	return fmt.Sprintf("%v (%s)", ErrJoinUnapplied, strings.Join(parts, ", "))
}

func (j *joinsNeeded) Unwrap() error { return ErrJoinUnapplied }

// unappliedAdvice is the refusal of a push or an automatic transfer
// that would write under joins not applied here.
func unappliedAdvice(name string, js []RemoteJoin) error {
	return fmt.Errorf("%w: run pair-tree remote pull %s to apply it", &joinsNeeded{joins: js}, name)
}

// applyRemoteJoins applies here the joins js of the remote named name
// (whose state the view cache holds), in an order that lets chains
// resolve, until nothing changes. With dry it plans the first and
// stops. What is left unapplied and not applicable is a conflict.
//
// With auto (the automatic worker's pull) it applies one join, as the
// worker's own, and stops.
func (e *Engine) applyRemoteJoins(ctx context.Context, name string, js []RemoteJoin, dry bool, view *remoteView, auto *autoJoin) ([]*ProjectJoin, error) {
	var out []*ProjectJoin
	left := slices.Clone(js)
	for len(left) > 0 {
		rs, err := e.redirects()
		if err != nil {
			return nil, err
		}
		var ids []string
		for _, j := range left {
			ids = append(ids, j.Dropped)
		}
		here, err := e.hereUnder(ids)
		if err != nil {
			return nil, err
		}
		var waiting []RemoteJoin
		var others []RemoteJoin
		progress := false
		for _, j := range left {
			target := rs.resolve(j.Into)
			switch {
			case rs[j.Dropped] != nil && rs.resolve(j.Dropped) == target && !here[j.Dropped]:
				continue // applied meanwhile (an earlier join took it along)
			case auto != nil && j.Dropped != auto.project && target != auto.project:
				// The worker applies only a join of its pull's own
				// project: another one (the pull reached it through a
				// worktree the remote moved) is passed over, so it
				// doesn't stand in the way of one it may apply.
				others = append(others, j)
				continue
			case target == j.Dropped,
				rs[j.Dropped] != nil && rs.resolve(j.Dropped) != target:
				// The reverse join here, or a redirect elsewhere: it
				// waits for a later pass, or is a conflict.
				waiting = append(waiting, j)
				continue
			}
			if progress {
				// One join at a time: the next is judged with the
				// redirects the last one left.
				waiting = append(waiting, j)
				continue
			}
			jo := ProjectJoinOptions{A: j.Dropped, B: target, Remote: name, DryRun: dry, auto: auto}
			if dry {
				jo.view = view
			}
			res, err := e.JoinProjects(ctx, jo)
			if err != nil {
				return out, fmt.Errorf("applying remote %s's join of %s into %s here: %w", name, j.Dropped, j.Into, err)
			}
			out = append(out, res)
			if dry || auto != nil {
				return out, nil
			}
			progress = true
		}
		if !progress && len(waiting) > 0 {
			var parts []string
			for _, j := range waiting {
				local := "joined " + j.Into + " into " + rs.resolve(j.Into)
				if r := rs[j.Dropped]; r != nil {
					local = "joined " + j.Dropped + " into " + rs.resolve(j.Dropped)
				}
				parts = append(parts, fmt.Sprintf("the remote joined %s into %s, this machine %s", j.Dropped, j.Into, local))
			}
			return out, fmt.Errorf("%w: %s (pair-tree project list shows the redirects here)", ErrJoinConflict, strings.Join(parts, "; "))
		}
		if !progress && len(others) > 0 {
			// Nothing of the pull's own project to apply, and what is
			// left isn't the worker's to apply.
			return out, autoManual(name, others[0].Dropped, others[0].Into, "neither is the project this automatic pull is for")
		}
		left = waiting
	}
	return out, nil
}

// remoteJoinEvidence checks, under a join's locks, that the remote
// named name joined dropped into a project that leads to survivor
// here, by the state this machine last read (the view cache), and
// returns that entry and the remote's document of the project it was
// joined into.
func (e *Engine) remoteJoinEvidence(name, dropped, survivor string, rs redirects, v *remoteView) (*viewJoin, doc, error) {
	if v == nil {
		rec, err := e.readReceipt(name)
		if err != nil {
			return nil, nil, err
		}
		gen, digest := rec.readTo()
		if v, err = e.cachedView(name, gen, digest); err != nil {
			return nil, nil, err
		}
		if v == nil {
			return nil, nil, fmt.Errorf("remote %s's state isn't cached here any more: pull again (pair-tree remote pull %s)", name, name)
		}
	}
	j := v.Joined[dropped]
	if j == nil || rs.resolve(j.Into) != survivor {
		return nil, nil, fmt.Errorf("remote %s doesn't join %s into %s", name, dropped, survivor)
	}
	return j, v.Docs[projectKey(j.Into)], nil
}

// RemotePublishJoinOptions are RemotePublishJoin's.
type RemotePublishJoinOptions struct {
	DryRun bool
	Jobs   int
}

// RemoteJoinPublished is what RemotePublishJoin did (or, with DryRun,
// would do).
type RemoteJoinPublished struct {
	Remote   string `json:"remote"`
	Dropped  string `json:"dropped"`
	Survivor string `json:"survivor"`
	DryRun   bool   `json:"dry_run,omitempty"`
	// Already is set when the remote's state held the join already.
	Already bool `json:"already,omitempty"`
	// Read is the generation read; Gen the one created (0 with DryRun
	// or Already).
	Read int64 `json:"read"`
	Gen  int64 `json:"gen,omitempty"`
	// Worktrees counts the remote's worktrees (tombstones included)
	// the join moves to the survivor; AliasBatches the batches of the
	// dropped project's alias log it puts under the survivor's, and
	// AliasSkipped those the survivor's log held already.
	Worktrees    int `json:"worktrees"`
	AliasBatches int `json:"alias_batches"`
	AliasSkipped int `json:"alias_skipped,omitempty"`
}

// maxJoinRaces is how many times a publication starts over because
// another writer took its generation number.
const maxJoinRaces = 8

// RemotePublishJoin publishes the join of dropped into survivor, made
// here, to the remote named name: one format-5 generation (see
// docs/DESIGN.md, "Publishing a join").
func (e *Engine) RemotePublishJoin(ctx context.Context, name, dropped, survivor string, opts RemotePublishJoinOptions) (*RemoteJoinPublished, error) {
	for _, id := range []string{dropped, survivor} {
		if !validProjectID(id) {
			return nil, fmt.Errorf("%q isn't a project ID", id)
		}
	}
	if dropped == survivor {
		return nil, fmt.Errorf("project %s: one project, no join to publish", dropped)
	}
	c, r, unlock, err := e.remoteSession(ctx, name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if j, err := e.readJournal(); err != nil {
		return nil, err
	} else if j != nil {
		return nil, store.ErrPullPending
	}
	rec, err := e.readReceipt(name)
	if err != nil {
		return nil, err
	}
	if !opts.DryRun {
		if rec, err = e.finishPush(ctx, name, r, rec, opts.Jobs); err != nil {
			// Not this pair's failure: what was interrupted is an
			// earlier push or publication, of whatever it was.
			return nil, &PushUnsettled{Remote: name, Err: err}
		}
	}
	stale := 0
	for range maxJoinRaces {
		res, retry, err := e.publishJoin(ctx, name, c, r, rec, dropped, survivor, opts)
		if err != nil && stale < maxStale && e.movedOn(ctx, name, r, rec, err) {
			stale++
			continue
		}
		if err != nil || !retry {
			return res, err
		}
		// Another writer took the number: read what it wrote.
		if rec, err = e.readReceipt(name); err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("publishing the join to %s: %w (other machines keep writing; try again)", name, ErrRemoteAhead)
}

// JoinPair names a join: the project dropped and the one it was joined
// into.
type JoinPair struct {
	Dropped  string `json:"dropped"`
	Survivor string `json:"survivor"`
}

// What became of a publication that returned an error.
const (
	// JoinNotPublished: its generation wasn't created. (An intent it
	// saved is left for the next manual push, pull or publication of
	// the remote, which creates the generation from it if the number
	// is still free.)
	JoinNotPublished = "not_published"
	// JoinPublished: its generation is on the remote; this machine's
	// record of it wasn't finished, which the next manual push, pull
	// or publication of the remote does.
	JoinPublished = "published"
	// JoinMaybePublished: creating its generation failed in a way that
	// doesn't say whether the remote took it.
	JoinMaybePublished = "unknown"
)

// JoinPublishStopped is the error of a publication that stopped after
// it began to write: State says what became of generation Gen.
type JoinPublishStopped struct {
	Dropped  string
	Survivor string
	Gen      int64
	State    string
	Err      error
}

func (j *JoinPublishStopped) Error() string { return j.Err.Error() }
func (j *JoinPublishStopped) Unwrap() error { return j.Err }

// PushUnsettled is the error of a publication that couldn't finish an
// earlier interrupted push or publication of the remote, which comes
// before anything of its own: it says nothing about the pair it was
// asked to publish, which wasn't tried.
type PushUnsettled struct {
	Remote string
	Err    error
}

func (p *PushUnsettled) Error() string {
	return fmt.Sprintf("finishing an interrupted push or publication to %s: %v", p.Remote, p.Err)
}
func (p *PushUnsettled) Unwrap() error { return p.Err }

// JoinStopped is the pair a run of several stopped at.
type JoinStopped struct {
	JoinPair
	// State is JoinNotPublished, JoinPublished or JoinMaybePublished;
	// Gen the generation meant for it, when it got that far.
	State string `json:"state"`
	Gen   int64  `json:"gen,omitempty"`
}

// RemoteJoinsPublished is what RemotePublishJoins did: the pairs
// published (or found published already), in order, and, when one
// returned an error, that pair with what became of it and the ones
// after it, which weren't tried.
type RemoteJoinsPublished struct {
	Remote    string                 `json:"remote"`
	DryRun    bool                   `json:"dry_run,omitempty"`
	Published []*RemoteJoinPublished `json:"published"`
	Stopped   *JoinStopped           `json:"stopped,omitempty"`
	Left      []JoinPair             `json:"left,omitempty"`
	// Unsettled is set when the run stopped because an earlier
	// interrupted push or publication of the remote couldn't be
	// finished: no pair stopped, and Left holds every pair from the one
	// it was about to try. What that earlier work was, and whether its
	// generation is on the remote, isn't known here; the pairs before
	// it in this run stay published.
	Unsettled bool `json:"unsettled,omitempty"`
}

// RemotePublishJoins publishes several joins made here to the remote
// named name, one generation each, in the order given, each exactly as
// RemotePublishJoin does. Every pair is checked against this machine's
// redirects, and for anything here under a dropped ID, before any is
// published, so a pair that is wrong here publishes nothing. It stops
// at the first pair that returns an error and returns the error with
// what was done and what became of that pair: a publication can change
// what the next needs (it may lengthen the survivor's alias log on the
// remote, so that a pull must come first). With DryRun each pair is
// judged against the remote as it is, not as the pairs before it would
// leave it.
func (e *Engine) RemotePublishJoins(ctx context.Context, name string, pairs []JoinPair, opts RemotePublishJoinOptions) (*RemoteJoinsPublished, error) {
	if len(pairs) == 0 {
		return nil, errors.New("no join to publish")
	}
	rs, err := e.redirects()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, p := range pairs {
		for _, id := range []string{p.Dropped, p.Survivor} {
			if !validProjectID(id) {
				return nil, fmt.Errorf("%q isn't a project ID", id)
			}
		}
		switch {
		case p.Dropped == p.Survivor:
			return nil, fmt.Errorf("project %s: one project, no join to publish", p.Dropped)
		case seen[p.Dropped]:
			return nil, fmt.Errorf("project %s is named as joined twice", p.Dropped)
		case rs[p.Dropped] == nil || rs.resolve(p.Dropped) != p.Survivor:
			return nil, fmt.Errorf("project %s isn't joined into %s here: join them first (pair-tree project join %s %s)", p.Dropped, p.Survivor, p.Dropped, p.Survivor)
		}
		seen[p.Dropped] = true
	}
	here, err := e.hereUnder(slices.Sorted(mapsKeys(seen)))
	if err != nil {
		return nil, err
	}
	for _, p := range pairs {
		if here[p.Dropped] {
			return nil, fmt.Errorf("project %s is here again since it was joined into %s: repeat the join first (pair-tree project join %s %s)", p.Dropped, p.Survivor, p.Dropped, p.Survivor)
		}
	}
	out := &RemoteJoinsPublished{Remote: name, DryRun: opts.DryRun, Published: []*RemoteJoinPublished{}}
	for i, p := range pairs {
		res, err := e.RemotePublishJoin(ctx, name, p.Dropped, p.Survivor, opts)
		var un *PushUnsettled
		if errors.As(err, &un) {
			out.Unsettled, out.Left = true, pairs[i:]
			return out, err
		}
		if err != nil {
			out.Stopped, out.Left = &JoinStopped{JoinPair: p, State: JoinNotPublished}, pairs[i+1:]
			var st *JoinPublishStopped
			if errors.As(err, &st) {
				out.Stopped.State, out.Stopped.Gen = st.State, st.Gen
			}
			return out, err
		}
		out.Published = append(out.Published, res)
	}
	return out, nil
}

// publishJoin runs one attempt of a publication; retry is set when
// another writer took the generation's number.
func (e *Engine) publishJoin(ctx context.Context, name string, c *RemoteConfig, r remote.Remote, rec *receipt, dropped, survivor string, opts RemotePublishJoinOptions) (*RemoteJoinPublished, bool, error) {
	// 1. Read the remote, and check the pair here and there.
	view, err := e.loadView(ctx, name, r, rec)
	if err != nil {
		return nil, false, err
	}
	view = view.clone()
	readGen, _ := rec.readTo()
	if _, err := fetchGens(ctx, r, view); err != nil {
		return nil, false, err
	}
	res := &RemoteJoinPublished{Remote: name, Dropped: dropped, Survivor: survivor, DryRun: opts.DryRun, Read: view.Gen}
	rs, err := e.redirects()
	if err != nil {
		return nil, false, err
	}
	red := rs[dropped]
	if red == nil || rs.resolve(dropped) != survivor {
		return nil, false, fmt.Errorf("project %s isn't joined into %s here: join them first (pair-tree project join %s %s)", dropped, survivor, dropped, survivor)
	}
	here, err := e.hereUnder([]string{dropped})
	if err != nil {
		return nil, false, err
	}
	if here[dropped] {
		return nil, false, fmt.Errorf("project %s is here again since it was joined into %s: repeat the join first (pair-tree project join %s %s)", dropped, survivor, dropped, survivor)
	}
	if old := view.Joined[dropped]; old != nil && old.Into == survivor {
		res.Already = true
		if !opts.DryRun && view.Gen != readGen {
			next := rec.clone()
			next.setRead(view.Gen, view.Digest, false)
			if err := e.saveReceipt(name, next); err != nil {
				return nil, false, err
			}
			e.saveView(name, view)
		}
		return res, false, nil
	} else if old != nil && rs.resolve(old.Into) == survivor {
		// Joined further here since: publishing that join puts this
		// project under the survivor too.
		return nil, false, fmt.Errorf("remote %s already joins project %s into %s, which was joined into %s here since: publish that join instead (pair-tree remote publish-join %s %s %s)", name, dropped, old.Into, survivor, name, old.Into, survivor)
	} else if old != nil {
		return nil, false, fmt.Errorf("remote %s joined project %s into %s, not %s: %w", name, dropped, old.Into, survivor, unappliedAdvice(name, []RemoteJoin{{Dropped: dropped, Into: old.Into, Gen: old.Gen}}))
	}
	// A join of the remote that involves either project must be applied
	// here first.
	js, err := e.remoteJoins(view)
	if err != nil {
		return nil, false, err
	}
	var unapplied []RemoteJoin
	for _, j := range js {
		if !j.Applied && (j.Dropped == survivor || j.Into == survivor || j.Into == dropped || rs.resolve(j.Dropped) == survivor || rs.resolve(j.Into) == survivor) {
			unapplied = append(unapplied, j)
		}
	}
	if len(unapplied) > 0 {
		return nil, false, unappliedAdvice(name, unapplied)
	}
	if len(c.Projects) > 0 && !slices.Contains(c.Projects, survivor) {
		return nil, false, fmt.Errorf("%w: remote %s isn't allowed project %s (pair-tree remote projects %s)", ErrNotAllowed, name, survivor, name)
	}
	if _, ok := view.Docs[projectKey(survivor)]; !ok {
		return nil, false, fmt.Errorf("remote %s doesn't hold project %s yet: push it first (pair-tree remote push %s --project=%s)", name, survivor, name, survivor)
	}

	// The survivor's alias log must be the remote's, batch for batch.
	slog, err := e.s.ProjectLog(survivor, CommitAliasesLog)
	if err != nil {
		return nil, false, err
	}
	local, err := e.readLog(slog)
	if err != nil {
		return nil, false, err
	}
	rem := view.Logs[aliasesKey(survivor)]
	n := 0
	for n < len(local) && n < len(rem) && local[n].ID == rem[n].ID && local[n].SHA == rem[n].SHA {
		n++
	}
	switch {
	case n == len(local) && n == len(rem):
	case n == len(rem):
		return nil, false, fmt.Errorf("project %s's commit aliases here aren't all on remote %s: push it first (pair-tree remote push %s --project=%s)", survivor, name, name, survivor)
	default:
		return nil, false, fmt.Errorf("remote %s has commit aliases of project %s that aren't here: pull first (pair-tree remote pull %s --project=%s)", name, survivor, name, survivor)
	}
	known := map[string]bool{}
	if err := readBatches(local, func(i int, recs []json.RawMessage) error {
		id, err := batchIdentity(local[i].ID, recs)
		if err != nil {
			return fmt.Errorf("%s of %s: %w", CommitAliasesLog, survivor, err)
		}
		known[local[i].ID], known[id] = true, true
		return nil
	}); err != nil {
		return nil, false, err
	}

	// 2. The dropped log's batches this machine hasn't consumed: read
	// them, and write again the ones the survivor's log lacks.
	dlog := view.Logs[aliasesKey(dropped)]
	consumed := map[string]bool{}
	for _, id := range red.Aliases {
		consumed[id] = true
	}
	need := &pullNeed{batches: map[string]string{}, starts: map[string]string{}, blobs: map[string]bool{}}
	for _, b := range dlog {
		if !consumed[b.ID] {
			need.batches[batchKey(aliasesKey(dropped), b.ID)] = b.SHA
		}
	}
	var added []viewBatch
	if !need.empty() {
		st, err := e.openStage(name)
		if err != nil {
			return nil, false, err
		}
		if err := e.download(ctx, r, need, st, opts.Jobs, view.loc); err != nil {
			return nil, false, err
		}
		for _, b := range dlog {
			if consumed[b.ID] {
				continue
			}
			recs, ok, err := st.batch(b.ID, b.SHA)
			if err != nil {
				return nil, false, err
			}
			if !ok {
				return nil, false, fmt.Errorf("publishing the join to %s: alias batch %s wasn't downloaded", name, b.ID)
			}
			id, err := batchIdentity(b.ID, recs)
			if err != nil {
				return nil, false, fmt.Errorf("%w: %s: %v", ErrRemoteChanged, aliasesKey(dropped), err)
			}
			if known[id] || known[b.ID] {
				res.AliasSkipped++
				continue
			}
			known[id], known[b.ID] = true, true
			var moved []json.RawMessage
			for _, raw := range recs {
				m, err := movedAlias(raw)
				if err != nil {
					return nil, false, fmt.Errorf("%w: %s: %v", ErrRemoteChanged, aliasesKey(dropped), err)
				}
				moved = append(moved, m)
			}
			jb, err := encodeBatch(store.NewID(store.PrefixBatch), moved)
			if err != nil {
				return nil, false, err
			}
			added = append(added, viewBatch{ID: jb.ID, SHA: jb.SHA})
			if opts.DryRun {
				continue
			}
			// Uploaded as made, one at a time: no more than a batch
			// is held.
			obj, err := batchObject(jb.ID, jb.Records)
			if err != nil {
				return nil, false, err
			}
			key := batchKey(aliasesKey(survivor), jb.ID)
			if err := putImmutable(ctx, r, key, view.loc(key), obj); err != nil {
				return nil, false, fmt.Errorf("uploading %s: %w", key, err)
			}
		}
	}
	res.AliasBatches = len(added)
	res.AliasSkipped += len(dlog) - len(need.batches)

	// The worktrees the join moves on the remote, and those among them
	// whose agreed project moves with it.
	var moved []string
	count := func(k string, d doc) {
		if docString(d, "project") != dropped {
			return
		}
		res.Worktrees++
		if a, ok := rec.Agreed[k]; ok && docString(a, "project") == dropped {
			moved = append(moved, k)
		}
	}
	for k, d := range view.Docs {
		if kind, _, err := parseObjectKey(k); err == nil && kind == objWorktree {
			count(k, d)
		}
	}
	for k, t := range view.Tombstoned {
		count(k, t.Doc)
	}
	slices.Sort(moved)
	if opts.DryRun {
		return res, false, nil
	}

	if err := e.atStep("remote-join-objects"); err != nil {
		return nil, false, err
	}

	// 3. The receipt reads to the generation read; then the intent, and
	// the generation.
	next := rec.clone()
	next.setRead(view.Gen, view.Digest, view.Gen == readGen && readGen == rec.Gen)
	if view.Gen != readGen {
		if err := e.saveReceipt(name, next); err != nil {
			return nil, false, err
		}
	}
	j := &genJoin{From: dropped, Into: survivor}
	if d, ok := view.Docs[projectKey(dropped)]; ok {
		j.IdentityKind, j.Identity = docString(d, "identity_kind"), docString(d, "identity")
	} else if portableIdentity(red.IdentityKind, red.Identity) {
		j.IdentityKind, j.Identity = red.IdentityKind, red.Identity
	}
	if len(dlog) > 0 {
		j.Aliases = &logPos{Batches: len(dlog), SHA: dlog[len(dlog)-1].SHA}
	}
	g := &generation{Format: RemoteFormat5, Gen: view.Gen + 1, Prev: view.Digest, Time: e.now(), Join: j}
	if len(added) > 0 {
		g.Logs = map[string]genLog{aliasesKey(survivor): {From: len(rem), Batches: added}}
	}
	data, err := json.Marshal(g)
	if err != nil {
		return nil, false, err
	}
	// From here on an error leaves the publication under way: its
	// intent may be saved, and its generation created.
	under := func(state string, err error) error {
		return &JoinPublishStopped{Dropped: dropped, Survivor: survivor, Gen: g.Gen, State: state, Err: err}
	}
	if err := e.savePushIntent(name, &pushIntent{Gen: g.Gen, Data: data, Moved: moved}); err != nil {
		return nil, false, under(JoinNotPublished, err)
	}
	if err := e.atStep("remote-join-intent"); err != nil {
		return nil, false, under(JoinNotPublished, err)
	}
	created, err := createGen(ctx, r, g.Gen, data)
	if err != nil {
		// The request may have reached the remote all the same.
		return nil, false, under(JoinMaybePublished, err)
	}
	if !created {
		if err := e.removePushIntent(name); err != nil {
			return nil, false, under(JoinNotPublished, err)
		}
		return nil, true, nil
	}
	if err := view.apply(g, sha(data)); err != nil {
		return nil, false, under(JoinPublished, err)
	}
	if err := e.atStep("remote-join-gen"); err != nil {
		return nil, false, under(JoinPublished, err)
	}

	// 4. The receipt, then the intent goes.
	advanceReceipt(next, g, sha(data), moved)
	if err := e.saveReceipt(name, next); err != nil {
		return nil, false, under(JoinPublished, err)
	}
	if err := e.atStep("remote-join-receipt"); err != nil {
		return nil, false, under(JoinPublished, err)
	}
	if err := e.removePushIntent(name); err != nil {
		return nil, false, under(JoinPublished, err)
	}
	e.saveView(name, view)
	res.Gen = view.Gen
	return res, false, nil
}
