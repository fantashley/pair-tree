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
	"time"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// Joining two projects of one repository: docs/DESIGN.md, "Joining two
// projects".

// Redirect is joined/<id>.json: a project ID a join moved to another
// project. It never leaves the machine.
type Redirect struct {
	ID   string `json:"id"`
	Into string `json:"into"`
	// IdentityKind and Identity are the dropped project's, as its
	// document held them when it was first joined.
	IdentityKind string    `json:"identity_kind,omitempty"`
	Identity     string    `json:"identity,omitempty"`
	Time         time.Time `json:"time"`
	// Aliases are the batch IDs of the dropped project's alias log this
	// machine has consumed (appended to the survivor's or skipped).
	Aliases []string `json:"aliases,omitempty"`
}

// Errors of JoinProjects.
var (
	// ErrNotJoinable is wrapped by the refusal of a pair nothing shows
	// to be one repository.
	ErrNotJoinable = errors.New("nothing shows these are one repository")
	// ErrJoinRefused is wrapped by the refusal of a join that would
	// change what a remote may hold or what is published automatically.
	ErrJoinRefused = errors.New("the join is refused")
	// ErrNoJoin is returned when there is no interrupted join to finish.
	ErrNoJoin = errors.New("no interrupted join to finish: give the two projects")
)

// redirects maps a dropped project ID to its redirect.
type redirects map[string]*Redirect

// resolve follows the redirects from id to the project it leads to.
func (rs redirects) resolve(id string) string {
	for range len(rs) + 1 {
		r := rs[id]
		if r == nil || r.Into == "" || r.Into == id {
			return id
		}
		id = r.Into
	}
	return id
}

// resolveList returns list with every ID resolved, sorted, without
// duplicates (nil for an empty list).
func (rs redirects) resolveList(list []string) []string {
	if len(list) == 0 {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, p := range list {
		out = append(out, rs.resolve(p))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// operationalProject returns the project whose settings cover id: the
// one a join moved it into, for a dropped project (one that came back
// too: the survivor's automatic mapping covers both), else id. It costs
// one stat for a project no join dropped.
func (e *Engine) operationalProject(id string) string {
	p, err := e.s.JoinedPath(id)
	if err != nil {
		return id
	}
	if _, err := os.Lstat(p); err != nil {
		return id
	}
	if to, _, err := e.ResolveProject(id); err == nil {
		return to
	}
	return id
}

// redirects reads every redirect; unreadable ones are an error (a
// redirect decides where history may go).
func (e *Engine) redirects() (redirects, error) {
	dir := filepath.Join(e.s.Root(), "joined")
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out redirects
	for _, ent := range ents {
		id, ok := strings.CutSuffix(ent.Name(), ".json")
		if !ok || store.CheckObjectID(id) != nil {
			continue
		}
		var r Redirect
		if err := store.ReadJSON(filepath.Join(dir, ent.Name()), &r); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if r.ID != id {
			return nil, fmt.Errorf("joined/%s names project %q", ent.Name(), r.ID)
		}
		if out == nil {
			out = redirects{}
		}
		out[id] = &r
	}
	return out, nil
}

// Redirects returns the redirects joins left, by dropped project ID.
func (e *Engine) Redirects() ([]Redirect, error) {
	rs, err := e.redirects()
	if err != nil {
		return nil, err
	}
	var out []Redirect
	for _, id := range slices.Sorted(mapsKeys(rs)) {
		out = append(out, *rs[id])
	}
	return out, nil
}

// ResolveProject returns the project the ID leads to through the
// redirects (itself if none), and whether it was redirected.
func (e *Engine) ResolveProject(id string) (string, bool, error) {
	rs, err := e.redirects()
	if err != nil {
		return "", false, err
	}
	to := rs.resolve(id)
	return to, to != id, nil
}

// ProjectJoinOptions say which projects JoinProjects joins: A and B, IDs taken
// as written; both empty finishes an interrupted join.
type ProjectJoinOptions struct {
	A, B string
	// Clone is a folder in a clone whose endpoint connects the two.
	Clone string
	// Remote, if set, names a remote whose state joined A into a
	// project that leads to B here: that is the evidence, A is the
	// dropped project whatever the two identities say, and either
	// project may be missing here (docs/DESIGN.md, "Publishing a
	// join", Applying a published join here).
	// An interrupted join is then finished only if a pull from that
	// remote started it, with A and B given or empty: any other
	// refuses (a *JoinPendingError naming its remote, or
	// store.ErrJoinPending for one project join started).
	Remote string
	DryRun bool
	// view is a dry run's evidence for Remote: the state just read. A
	// real join reads the remote's cached state under its locks.
	view *remoteView
	// auto is set for a join the automatic worker's pull applies: the
	// caller holds the worker's lock, and the join goes ahead only
	// where the mappings already consent (planJoin).
	auto *autoJoin
	// worker finishes an interrupted join only if the automatic worker
	// started it (A and B empty): any other refuses.
	worker bool
}

// errAutoBusy is JoinProjects' refusal, for a caller finishing the
// worker's journal, while the worker's lock is held.
var errAutoBusy = errors.New("the automatic push and pull worker is running: try again when it has finished")

// JoinRemote is a restricted remote's list of projects before and after
// a join.
type JoinRemote struct {
	Name   string   `json:"name"`
	Before []string `json:"before"`
	After  []string `json:"after"`
}

// ProjectJoin is what a join did (or, with DryRun, would do).
type ProjectJoin struct {
	Dropped  string `json:"dropped"`
	Survivor string `json:"survivor"`
	// Evidence is why the two are one repository: "canonical", "clone",
	// "redirect" (a repeated join) or "remote" (a join a remote
	// published).
	Evidence string `json:"evidence"`
	DryRun   bool   `json:"dry_run,omitempty"`
	// Resumed is set when an interrupted join was finished.
	Resumed   bool     `json:"resumed,omitempty"`
	Worktrees []string `json:"worktrees,omitempty"`
	// AliasBatches are the dropped alias log's batches appended to the
	// survivor's; AliasSkipped those it held already.
	AliasBatches int `json:"alias_batches,omitempty"`
	AliasSkipped int `json:"alias_skipped,omitempty"`
	// Overlaps are the commits both alias logs named, with the statement
	// that holds afterwards.
	Overlaps []AliasOverlap `json:"overlaps,omitempty"`
	// Records counts the adopt and workspace records rewritten.
	Records int          `json:"records,omitempty"`
	Remotes []JoinRemote `json:"remotes,omitempty"`
	// Auto is the survivor's automatic mapping written anew, if both
	// projects had the same one.
	Auto *AutoMapping `json:"auto,omitempty"`
}

// joinBatch is one batch of the dropped project's alias log: New is the
// ID it is appended under ("" if the survivor's log holds its identity).
type joinBatch struct {
	Source   string `json:"source"`
	Identity string `json:"identity"`
	New      string `json:"new,omitempty"`
}

// joinJournal is join-pending.json: a join's whole plan, written before
// its first change.
type joinJournal struct {
	Op       string    `json:"op"`
	Dropped  string    `json:"dropped"`
	Survivor string    `json:"survivor"`
	Evidence string    `json:"evidence"`
	Time     time.Time `json:"time"`
	// Redirect is the dropped project's redirect as the join writes it;
	// Redirects the IDs of redirects that named the dropped project.
	Redirect  Redirect       `json:"redirect"`
	Redirects []string       `json:"redirects,omitempty"`
	Worktrees []string       `json:"worktrees,omitempty"`
	Aliases   []joinBatch    `json:"aliases,omitempty"`
	Overlaps  []AliasOverlap `json:"overlaps,omitempty"`
	// Adopts and Workspaces are the record files whose project is
	// rewritten.
	Adopts     []string `json:"adopts,omitempty"`
	Workspaces []string `json:"workspaces,omitempty"`
	// Root and Remotes, if Root is set, replace the survivor's.
	Root        string        `json:"root,omitempty"`
	RootRemotes []gitx.Remote `json:"root_remotes,omitempty"`
	Lists       []JoinRemote  `json:"lists,omitempty"`
	// Auto is the survivor's mapping to write (nil: mappings stay).
	Auto *AutoMapping `json:"auto,omitempty"`
	// Install, if set, is the survivor's project.json to write first:
	// a remote's join whose survivor wasn't here.
	Install json.RawMessage `json:"install,omitempty"`
	// Remote is the remote whose published join this applies, if one.
	Remote string `json:"remote,omitempty"`
	// Worker is set when the automatic worker's pull started the join:
	// then any command that takes locks finishes it. Continue is the
	// pull that met the join, queued again under the survivor's new
	// mapping (Auto) when the mapping is written.
	Worker   bool         `json:"worker,omitempty"`
	Continue *AutoRequest `json:"continue,omitempty"`
}

func (j *joinJournal) result() *ProjectJoin {
	res := &ProjectJoin{
		Dropped: j.Dropped, Survivor: j.Survivor, Evidence: j.Evidence,
		Worktrees: j.Worktrees, Overlaps: j.Overlaps,
		Records: len(j.Adopts) + len(j.Workspaces), Remotes: j.Lists, Auto: j.Auto,
	}
	for _, b := range j.Aliases {
		if b.New != "" {
			res.AliasBatches++
		} else {
			res.AliasSkipped++
		}
	}
	return res
}

func (e *Engine) readJoinJournal() (*joinJournal, error) {
	var j joinJournal
	if err := store.ReadJSON(e.s.JoinPendingPath(), &j); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return &j, nil
}

// PendingJoin returns the two projects of an interrupted join (dropped,
// survivor), or empty strings.
func (e *Engine) PendingJoin() (dropped, survivor string, err error) {
	j, err := e.readJoinJournal()
	if err != nil || j == nil {
		return "", "", err
	}
	return j.Dropped, j.Survivor, nil
}

// JoinProjects moves one of two projects of one repository under the
// other's ID, or finishes an interrupted join.
func (e *Engine) JoinProjects(ctx context.Context, opts ProjectJoinOptions) (*ProjectJoin, error) {
	if (opts.A == "") != (opts.B == "") {
		return nil, errors.New("give two projects, or none to finish an interrupted join")
	}
	for _, id := range []string{opts.A, opts.B} {
		if id == "" {
			continue
		}
		if err := store.CheckObjectID(id); err != nil || !strings.HasPrefix(id, store.PrefixProject+"_") {
			return nil, fmt.Errorf("%q isn't a project ID", id)
		}
	}
	if opts.A != "" && opts.A == opts.B {
		return nil, fmt.Errorf("project %s: one project, nothing to join", opts.A)
	}
	// This handle's locks pass the journal's gate: it is the one that
	// finishes it.
	e.s.SetJoining(true)
	defer e.s.SetJoining(false)

	if opts.auto == nil {
		// (The worker's own join holds this lock already.)
		unlockAuto, err := e.s.LockAuto(ctx)
		if errors.Is(err, store.ErrLockBusy) {
			return nil, errAutoBusy
		}
		if err != nil {
			return nil, err
		}
		defer unlockAuto()
	}
	unlockRemotes, err := e.lockAllRemotes(ctx)
	if err != nil {
		return nil, err
	}
	defer unlockRemotes()

	// The worker gives up on a busy PairDB before anything is written,
	// as its transfers do.
	var wait *AutoConsent
	if opts.auto != nil {
		wait = &AutoConsent{GuardWait: opts.auto.guardWait}
	}
	ex, err := e.lockExclusive(ctx, wait)
	if err != nil {
		return nil, err
	}
	j, resumed, err := e.joinHistory(ctx, ex, opts)
	if rerr := ex.Release(); err == nil {
		err = rerr
	}
	if err != nil || j == nil {
		return nil, err
	}
	res := j.result()
	res.Resumed = resumed
	if opts.DryRun && !resumed {
		res.DryRun = true
		return res, nil
	}

	// The automatic mapping, under the state's lock, which is never
	// taken with the guard: the journal keeps everyone else out.
	if err := e.atStep("join-auto"); err != nil {
		return nil, err
	}
	if err := e.joinAuto(ctx, j); err != nil {
		return nil, err
	}

	ex, err = e.s.LockExclusive(ctx, false)
	if err != nil {
		return nil, err
	}
	err = e.joinRemove(j)
	if rerr := ex.Release(); err == nil {
		err = rerr
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

// lockAllRemotes takes every remote's lock, by name, and returns the
// function releasing them. It starts over if the set of remotes changed
// while it waited.
func (e *Engine) lockAllRemotes(ctx context.Context) (func(), error) {
	names := func() ([]string, error) {
		cs, err := e.Remotes()
		if err != nil {
			return nil, err
		}
		var out []string
		for _, c := range cs {
			out = append(out, c.Name)
		}
		slices.Sort(out)
		return out, nil
	}
	for range 10 {
		want, err := names()
		if err != nil {
			return nil, err
		}
		var unlocks []func() error
		release := func() {
			for _, u := range slices.Backward(unlocks) {
				u()
			}
		}
		for _, n := range want {
			u, err := e.s.LockRemote(ctx, n)
			if err != nil {
				release()
				return nil, err
			}
			unlocks = append(unlocks, u)
		}
		got, err := names()
		if err != nil {
			release()
			return nil, err
		}
		if slices.Equal(want, got) {
			return release, nil
		}
		release()
	}
	return nil, errors.New("the remotes keep changing: try again")
}

// joinHistory runs a join's guarded phase under the exclusive guard ex:
// it loads the journal, or plans and writes it, then does the steps up
// to the remotes' lists. It returns the journal and whether it was an
// interrupted join's; with DryRun and no journal it only plans.
func (e *Engine) joinHistory(ctx context.Context, ex *store.Locks, opts ProjectJoinOptions) (*joinJournal, bool, error) {
	j, err := e.readJoinJournal()
	if err != nil {
		return nil, false, err
	}
	resumed := j != nil
	switch {
	case j == nil && opts.A == "":
		return nil, false, ErrNoJoin
	case opts.worker && !j.Worker:
		return nil, false, fmt.Errorf("%w: the join of %s into %s", store.ErrJoinPending, j.Dropped, j.Survivor)
	case j != nil && opts.Remote != "" && j.Remote != opts.Remote:
		// A pull finishes only the join a pull from its own remote
		// started, whichever projects it asks for: this journal is
		// another remote's pull's, or project join's (written since
		// the pull looked, perhaps for the same two projects).
		if j.Remote == "" {
			return nil, false, fmt.Errorf("%w: the join of %s into %s", store.ErrJoinPending, j.Dropped, j.Survivor)
		}
		return nil, false, &JoinPendingError{Remote: j.Remote, Dropped: j.Dropped, Survivor: j.Survivor}
	case j != nil && opts.A != "" && !(opts.A == j.Dropped && opts.B == j.Survivor || opts.A == j.Survivor && opts.B == j.Dropped):
		return nil, false, fmt.Errorf("%w: the join of %s into %s (run pair-tree project join with no arguments)", store.ErrJoinPending, j.Dropped, j.Survivor)
	case j != nil && opts.DryRun:
		return nil, false, fmt.Errorf("%w: the join of %s into %s", store.ErrJoinPending, j.Dropped, j.Survivor)
	case j == nil:
		if j, err = e.planJoin(ctx, opts); err != nil {
			return nil, false, err
		}
		if opts.DryRun {
			return j, false, nil
		}
		if err := e.atStep("join-journal"); err != nil {
			return nil, false, err
		}
		if err := e.s.WriteJSON(e.s.JoinPendingPath(), j); err != nil {
			return nil, false, err
		}
	}
	if err := e.joinApply(ctx, ex, j); err != nil {
		return nil, false, err
	}
	return j, resumed, nil
}

// joinPair decides which of a and b survives and why they may be
// joined. rs are the redirects in force.
func (e *Engine) joinPair(ctx context.Context, a, b, clone string, rs redirects) (dropped, survivor *Project, evidence string, err error) {
	load := func(id string) (*Project, error) {
		p, err := e.Project(id)
		if errors.Is(err, ErrNotFound) {
			if r := rs[id]; r != nil {
				return nil, fmt.Errorf("project %s was joined into %s already, and isn't here", id, rs.resolve(id))
			}
			return nil, fmt.Errorf("no project %s here", id)
		}
		return p, err
	}
	pa, err := load(a)
	if err != nil {
		return nil, nil, "", err
	}
	pb, err := load(b)
	if err != nil {
		return nil, nil, "", err
	}
	// A repeat: the redirect fixes the direction and holds the dropped
	// project's identity.
	switch {
	case rs[a] != nil && rs.resolve(a) == b:
		return pa, pb, "redirect", nil
	case rs[b] != nil && rs.resolve(b) == a:
		return pb, pa, "redirect", nil
	}
	for _, p := range []*Project{pa, pb} {
		if r := rs[p.ID]; r != nil {
			return nil, nil, "", fmt.Errorf("project %s was joined into %s: join it there (pair-tree project join %s %s)", p.ID, rs.resolve(p.ID), p.ID, rs.resolve(p.ID))
		}
		if p.IdentityKind != IdentityRemote {
			return nil, nil, "", fmt.Errorf("%w: project %s is identified by its folder, not by a remote", ErrNotJoinable, p.ID)
		}
		if p.Identity == "" {
			return nil, nil, "", fmt.Errorf("%w: project %s was pulled without its identity: create or adopt a worktree from its clone first", ErrNotJoinable, p.ID)
		}
	}
	ca, oka := gitx.CanonicalRemote(pa.Identity)
	cb, okb := gitx.CanonicalRemote(pb.Identity)
	switch {
	case oka && okb && ca == cb:
		evidence = "canonical"
	case clone != "":
		l, err := e.ProjectEndpoint(ctx, clone)
		if err != nil {
			return nil, nil, "", err
		}
		if l.Endpoint == nil {
			why := "has no endpoint"
			if l.StaleEndpoint != nil {
				why = "has an endpoint made for another URL than its remote's now"
			}
			return nil, nil, "", fmt.Errorf("%w: the clone %s %s (pair-tree project endpoint)", ErrNotJoinable, l.Root, why)
		}
		connects := func(x, y *Project, cx string, okx bool) bool {
			return okx && cx == l.Endpoint.URL && l.Kind == IdentityRemote && y.Identity == l.Identity
		}
		if !connects(pa, pb, ca, oka) && !connects(pb, pa, cb, okb) {
			return nil, nil, "", fmt.Errorf("%w: the clone %s (%s, endpoint %s) doesn't connect %s (%s) and %s (%s)", ErrNotJoinable, l.Root, l.Identity, l.Endpoint.URL, pa.ID, pa.Identity, pb.ID, pb.Identity)
		}
		evidence = "clone"
	default:
		return nil, nil, "", fmt.Errorf("%w: %s is %s and %s is %s (a clone whose endpoint connects them is evidence: --clone DIR)", ErrNotJoinable, pa.ID, pa.Identity, pb.ID, pb.Identity)
	}
	// The survivor depends only on the two IDs and identities.
	canonical := func(p *Project, c string, ok bool) bool {
		return ok && ProjectID(IdentityRemote, c) == p.ID
	}
	na, nb := canonical(pa, ca, oka), canonical(pb, cb, okb)
	switch {
	case na && !nb:
		return pb, pa, evidence, nil
	case nb && !na:
		return pa, pb, evidence, nil
	case pa.ID < pb.ID:
		return pb, pa, evidence, nil
	}
	return pa, pb, evidence, nil
}

// joinPairRemote is joinPair for a join the remote named name
// published: dropped is joined into survivor because the remote's
// state says so (checked against the view cache, under the join's
// locks). A project missing here is returned as a document that isn't
// stored: the dropped one with the identity the remote's state holds,
// the survivor with the remote's document, which install then holds to
// write.
func (e *Engine) joinPairRemote(name, dropped, survivor string, rs redirects, now time.Time, view *remoteView) (d, s *Project, install json.RawMessage, err error) {
	entry, sdoc, err := e.remoteJoinEvidence(name, dropped, survivor, rs, view)
	if err != nil {
		return nil, nil, nil, err
	}
	if rs[survivor] != nil {
		return nil, nil, nil, fmt.Errorf("project %s was joined into %s here", survivor, rs.resolve(survivor))
	}
	if r := rs[dropped]; r != nil && rs.resolve(dropped) != survivor {
		return nil, nil, nil, fmt.Errorf("%w: project %s was joined into %s here, and remote %s joined it into %s", ErrJoinConflict, dropped, rs.resolve(dropped), name, entry.Into)
	}
	d, err = e.Project(dropped)
	if errors.Is(err, ErrNotFound) {
		d, err = &Project{ID: dropped, IdentityKind: entry.IdentityKind, Identity: entry.Identity}, nil
	}
	if err != nil {
		return nil, nil, nil, err
	}
	if d.Identity == "" {
		d.IdentityKind, d.Identity = entry.IdentityKind, entry.Identity
	}
	s, err = e.Project(survivor)
	if errors.Is(err, ErrNotFound) {
		if entry.Into != survivor || sdoc == nil {
			return nil, nil, nil, fmt.Errorf("no project %s here", survivor)
		}
		if install, err = newObject(objProject, survivor, sdoc, now); err != nil {
			return nil, nil, nil, fmt.Errorf("remote %s's project %s: %w", name, survivor, err)
		}
		s = &Project{}
		if err := json.Unmarshal(install, s); err != nil {
			return nil, nil, nil, err
		}
	}
	if err != nil {
		return nil, nil, nil, err
	}
	return d, s, install, nil
}

// planJoin plans the join of opts.A and opts.B under the exclusive
// guard, refusing what must not be joined. It writes nothing.
func (e *Engine) planJoin(ctx context.Context, opts ProjectJoinOptions) (*joinJournal, error) {
	rs, err := e.redirects()
	if err != nil {
		return nil, err
	}
	now := e.now()
	var d, s *Project
	var evidence string
	var install json.RawMessage
	if opts.Remote != "" {
		var view *remoteView
		if opts.DryRun {
			view = opts.view
		}
		d, s, install, err = e.joinPairRemote(opts.Remote, opts.A, opts.B, rs, now, view)
		evidence = "remote"
	} else {
		d, s, evidence, err = e.joinPair(ctx, opts.A, opts.B, opts.Clone, rs)
	}
	if err != nil {
		return nil, err
	}
	if opts.auto != nil {
		if err := e.autoJoinable(opts, d, s); err != nil {
			return nil, err
		}
	}
	j := &joinJournal{Op: store.NewID(store.PrefixOp), Dropped: d.ID, Survivor: s.ID, Evidence: evidence, Time: now, Install: install, Remote: opts.Remote}
	j.Redirect = Redirect{ID: d.ID, Into: s.ID, IdentityKind: d.IdentityKind, Identity: d.Identity, Time: now}
	repeat := rs[d.ID] != nil
	if old := rs[d.ID]; old != nil {
		// The identity checked when it was first joined stands.
		j.Redirect.IdentityKind, j.Redirect.Identity = old.IdentityKind, old.Identity
		j.Redirect.Aliases = slices.Clone(old.Aliases)
	}
	for _, id := range slices.Sorted(mapsKeys(rs)) {
		if id != d.ID && rs[id].Into == d.ID {
			j.Redirects = append(j.Redirects, id)
		}
	}

	// Worktrees, tombstoned ones included.
	wts, err := e.listWorktrees("", true)
	if err != nil {
		return nil, err
	}
	for _, w := range wts {
		if w.Project == d.ID {
			j.Worktrees = append(j.Worktrees, w.ID)
		}
	}
	slices.Sort(j.Worktrees)

	// The alias log: the dropped project's batches the survivor's log
	// doesn't hold by identity.
	if err := e.planJoinAliases(j); err != nil {
		return nil, err
	}

	// Records naming the dropped project.
	if j.Adopts, err = e.recordsNaming("adopt", d.ID); err != nil {
		return nil, err
	}
	if j.Workspaces, err = e.recordsNaming("workspaces", d.ID); err != nil {
		return nil, err
	}

	// The survivor's document takes the dropped one's folder if its own
	// is gone.
	if !isDir(s.Root) && isDir(d.Root) {
		j.Root, j.RootRemotes = d.Root, d.Remotes
	}

	// Restricted remotes: a list holding exactly one of the two refuses.
	cs, err := e.Remotes()
	if err != nil {
		return nil, err
	}
	for _, rc := range cs {
		// The list as remote.json holds it: Remote reads it through
		// the redirects.
		c, err := e.remoteRaw(rc.Name)
		if err != nil {
			return nil, err
		}
		if len(c.Projects) == 0 {
			continue
		}
		hasD, hasS := false, false
		after := make([]string, 0, len(c.Projects))
		for _, p := range c.Projects {
			switch r := rs.resolve(p); {
			case p == d.ID || r == d.ID:
				hasD = true
				after = append(after, s.ID)
			case r == s.ID:
				hasS = true
				// With a redirect already in force the survivor's entry
				// stands for the dropped project too.
				hasD = hasD || repeat
				after = append(after, s.ID)
			default:
				after = append(after, p)
			}
		}
		if hasD != hasS {
			has, lacks := d.ID, s.ID
			if hasS {
				has, lacks = s.ID, d.ID
			}
			return nil, fmt.Errorf("%w: remote %s takes project %s but not %s, and joining them would change what it may hold: allow both or neither first (pair-tree remote projects %s)", ErrJoinRefused, c.Name, has, lacks, c.Name)
		}
		slices.Sort(after)
		after = slices.Compact(after)
		if slices.Equal(after, c.Projects) {
			continue
		}
		rec, err := e.readReceipt(c.Name)
		if err != nil {
			return nil, err
		}
		if in, err := e.livePushIntent(c.Name, rec); err != nil {
			return nil, err
		} else if in != nil {
			return nil, fmt.Errorf("%w: remote %s: %w", ErrJoinRefused, c.Name, ErrPushIntentHere)
		}
		j.Lists = append(j.Lists, JoinRemote{Name: c.Name, Before: c.Projects, After: after})
	}

	// The automatic mapping is consent to publish one project's history.
	md, err := e.AutoMappingOf(d.ID)
	if err != nil {
		return nil, err
	}
	ms, err := e.AutoMappingOf(s.ID)
	if err != nil {
		return nil, err
	}
	switch {
	case opts.auto != nil && md == nil && ms == nil:
		return nil, ErrAutoStale // the asking pull's mapping is gone
	case opts.auto != nil && md == nil && repeat:
		// The worker joins only two projects that each have a mapping:
		// one that came back has none, and a person's pull joins it.
		return nil, autoManual(opts.Remote, d.ID, s.ID, "it came back here without an automatic mapping")
	case md == nil && ms == nil:
	case md == nil && repeat:
		// The survivor's mapping has covered both since the first join.
	case md == nil || ms == nil:
		has, lacks := d.ID, s.ID
		if ms != nil {
			has, lacks = s.ID, d.ID
		}
		return nil, fmt.Errorf("%w: project %s is pushed or pulled automatically and %s isn't, and joined they are one history: set up the same mapping for both (pair-tree remote auto), or turn it off (--off) and set it up again after the join", ErrJoinRefused, has, lacks)
	case !sameMapping(md, ms):
		return nil, fmt.Errorf("%w: the automatic mappings of %s and %s differ: make them the same (pair-tree remote auto), or turn them off (--off) and set one up again after the join", ErrJoinRefused, d.ID, s.ID)
	default:
		m := *ms
		m.ID, m.Project, m.Time, m.Baseline = "am_"+randomHex(8), s.ID, now, nil
		j.Auto = &m
	}
	if a := opts.auto; a != nil {
		// (Both have a mapping, and they agree: j.Auto is set.) The
		// pull that met the join follows it, under the new mapping.
		j.Worker = true
		j.Continue = &AutoRequest{Mapping: j.Auto.ID, Refs: a.req.Refs, Asked: a.req.Asked, Next: now, Polls: a.req.Polls, Until: a.req.Until}
	}
	return j, nil
}

// autoManual is the refusal of a join the worker doesn't apply by
// itself and a manual pull does: the transfer is skipped.
func autoManual(remote, dropped, survivor, why string) error {
	return fmt.Errorf("%w (%s into %s; %s): run pair-tree remote pull %s to apply it", ErrJoinUnapplied, dropped, survivor, why, remote)
}

// autoJoinable checks, under a join's locks, what the worker's join
// needs beyond a person's (opts.auto is set): the pull that asks is
// still the one its mapping consents to, of one of the two projects,
// from the remote that published the join. That each of the two has a
// mapping and that they agree is the join's own rule, checked with the
// rest: a project that isn't here has none, so the join is refused as
// a person's would be.
func (e *Engine) autoJoinable(opts ProjectJoinOptions, d, s *Project) error {
	a := opts.auto
	if a.project != d.ID && a.project != s.ID {
		return autoManual(opts.Remote, d.ID, s.ID, "neither is the project this pull is for")
	}
	cur, err := e.AutoMappingOf(a.project)
	if err != nil {
		return err
	}
	if cur == nil || cur.ID != a.req.Mapping || !cur.Pull || cur.PullAll || cur.Remote != opts.Remote {
		return ErrAutoStale
	}
	if why := e.AutoUsable(cur); why != "" {
		return fmt.Errorf("%w: %s", ErrAutoStale, why)
	}
	return nil
}

// sameMapping reports whether two projects' mappings agree in
// everything but their IDs, projects, times and baselines.
func sameMapping(a, b *AutoMapping) bool {
	return a.Remote == b.Remote && a.RemoteKind == b.RemoteKind && a.RemoteLocation == b.RemoteLocation &&
		a.RemoteEndpoint == b.RemoteEndpoint && a.RemoteUserProject == b.RemoteUserProject &&
		slices.Equal(a.GitRemotes, b.GitRemotes) && a.Push == b.Push && a.Pull == b.Pull && a.PullAll == b.PullAll
}

func isDir(p string) bool {
	if p == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// planJoinAliases plans the alias batches of j and the commits both
// logs name.
func (e *Engine) planJoinAliases(j *joinJournal) error {
	slog, err := e.s.ProjectLog(j.Survivor, CommitAliasesLog)
	if err != nil {
		return err
	}
	known := map[string]bool{} // identities and IDs of the survivor's batches
	named := map[string]bool{} // commits the survivor's log names
	if err := slog.ReadBatches(func(b store.Batch) error {
		id, err := batchIdentity(b.ID, b.Records)
		if err != nil {
			return fmt.Errorf("%s of %s: %w", CommitAliasesLog, j.Survivor, err)
		}
		known[b.ID], known[id] = true, true
		for _, raw := range b.Records {
			to, _, err := aliasTarget(raw)
			if err != nil {
				return fmt.Errorf("%s of %s: %w", CommitAliasesLog, j.Survivor, err)
			}
			named[to] = true
		}
		return nil
	}); err != nil {
		return err
	}
	dlog, err := e.s.ProjectLog(j.Dropped, CommitAliasesLog)
	if err != nil {
		return err
	}
	last := map[string]string{} // commit → the kind of the last record appended
	consumed := map[string]bool{}
	for _, id := range j.Redirect.Aliases {
		consumed[id] = true
	}
	if err := dlog.ReadBatches(func(b store.Batch) error {
		id, err := batchIdentity(b.ID, b.Records)
		if err != nil {
			return fmt.Errorf("%s of %s: %w", CommitAliasesLog, j.Dropped, err)
		}
		consumed[b.ID] = true
		jb := joinBatch{Source: b.ID, Identity: id}
		if !known[id] && !known[b.ID] {
			jb.New = store.NewID(store.PrefixBatch)
			// A later copy of the same statement isn't appended twice.
			known[id], known[b.ID] = true, true
			for _, raw := range b.Records {
				to, kind, err := aliasTarget(raw)
				if err != nil {
					return fmt.Errorf("%s of %s: %w", CommitAliasesLog, j.Dropped, err)
				}
				if _, err := movedAlias(raw); err != nil {
					return fmt.Errorf("%s of %s: %w", CommitAliasesLog, j.Dropped, err)
				}
				last[to] = kind
			}
		}
		j.Aliases = append(j.Aliases, jb)
		return nil
	}); err != nil {
		return err
	}
	j.Redirect.Aliases = slices.Sorted(mapsKeys(consumed))
	for _, to := range slices.Sorted(mapsKeys(last)) {
		if named[to] {
			j.Overlaps = append(j.Overlaps, AliasOverlap{Project: j.Survivor, To: to, Kind: last[to]})
		}
	}
	return nil
}

// recordsNaming returns the files of the top-level folder dir (adopt or
// workspaces) whose record's project is the given one.
func (e *Engine) recordsNaming(dir, project string) ([]string, error) {
	full := filepath.Join(e.s.Root(), dir)
	ents, err := os.ReadDir(full)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, ent := range ents {
		if !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		var rec struct {
			Project string `json:"project"`
		}
		p := filepath.Join(full, ent.Name())
		if err := store.ReadJSON(p, &rec); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if rec.Project == project {
			out = append(out, filepath.Join(dir, ent.Name()))
		}
	}
	slices.Sort(out)
	return out, nil
}

// setProjectField rewrites the JSON document at path so that its
// project field, if it is from (or to already), is to. Other fields are kept as they
// are; a missing document is left alone.
func (e *Engine) setProjectField(path, from, to string) error {
	var doc map[string]json.RawMessage
	if err := store.ReadJSON(path, &doc); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	var cur string
	if raw, ok := doc["project"]; ok {
		if err := json.Unmarshal(raw, &cur); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	// A document that names to already is written again: an interrupted
	// join may have replaced it without making that durable.
	if cur != from && cur != to {
		return nil
	}
	raw, err := json.Marshal(to)
	if err != nil {
		return err
	}
	doc["project"] = raw
	return e.s.WriteJSON(path, doc)
}

// joinApply does a join's steps under the exclusive guard, each only
// where it is left to do: the aliases, the redirect, the worktrees, the
// records, the survivor's document and index, the remotes' lists.
func (e *Engine) joinApply(ctx context.Context, ex *store.Locks, j *joinJournal) error {
	// 0. The survivor's document, when a remote's join brought a
	// survivor that wasn't here.
	if j.Install != nil {
		if err := e.atStep("join-install"); err != nil {
			return err
		}
		dir, err := e.s.ProjectDir(j.Survivor)
		if err != nil {
			return err
		}
		p := filepath.Join(dir, ProjectFile)
		if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
			if err := e.s.WriteJSON(p, j.Install); err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else if err := store.SyncDir(dir); err != nil {
			// There already: an interrupted join wrote it, perhaps not
			// durably yet.
			return err
		}
	}

	// 1. Alias batches, under the survivor's project lock.
	if err := e.atStep("join-aliases"); err != nil {
		return err
	}
	if err := e.joinAliases(ctx, j); err != nil {
		return err
	}

	// 2. The redirect, and the redirects that named the dropped project.
	if err := e.atStep("join-redirect"); err != nil {
		return err
	}
	rp, err := e.s.JoinedPath(j.Dropped)
	if err != nil {
		return err
	}
	if err := e.s.WriteJSON(rp, &j.Redirect); err != nil {
		return err
	}
	for _, id := range j.Redirects {
		p, err := e.s.JoinedPath(id)
		if err != nil {
			return err
		}
		var r Redirect
		if err := store.ReadJSON(p, &r); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return err
		}
		if r.Into == j.Dropped || r.Into == j.Survivor {
			r.Into = j.Survivor
			if err := e.s.WriteJSON(p, &r); err != nil {
				return err
			}
		}
	}

	// 3. Worktrees.
	for _, id := range j.Worktrees {
		if err := e.atStep("join-worktree"); err != nil {
			return err
		}
		p, err := e.worktreePath(id, WorktreeFile)
		if err != nil {
			return err
		}
		if err := e.setProjectField(p, j.Dropped, j.Survivor); err != nil {
			return err
		}
	}

	// 4. Adopt and workspace records.
	if err := e.atStep("join-records"); err != nil {
		return err
	}
	for _, rel := range slices.Concat(j.Adopts, j.Workspaces) {
		if err := e.setProjectField(filepath.Join(e.s.Root(), rel), j.Dropped, j.Survivor); err != nil {
			return err
		}
	}

	// 5. The survivor's document and commit index.
	if err := e.atStep("join-index"); err != nil {
		return err
	}
	if j.Root != "" {
		s, err := e.Project(j.Survivor)
		if err != nil {
			return err
		}
		next := *s
		next.Root, next.Remotes = j.Root, j.RootRemotes
		if err := e.writeProject(&next); err != nil {
			return err
		}
	}
	for _, f := range []string{CommitsIndexFile, CommitsLog} {
		p, err := e.autoPath(j.Survivor, f)
		if err != nil {
			return err
		}
		if err := e.s.RemoveFile(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}

	// 6. Restricted remotes' lists (their locks are held).
	if err := e.atStep("join-remotes"); err != nil {
		return err
	}
	for _, l := range j.Lists {
		c, err := e.remoteRaw(l.Name)
		if errors.Is(err, ErrNoRemote) {
			continue
		}
		if err != nil {
			return err
		}
		// A list that is the planned one already is saved again: the
		// interrupted write may not be durable.
		if !slices.Equal(c.Projects, l.Before) && !slices.Equal(c.Projects, l.After) {
			continue
		}
		c.Projects = l.After
		if err := e.saveRemote(c); err != nil {
			return err
		}
	}
	return nil
}

// joinAliases appends the planned alias batches the survivor's log
// doesn't hold yet.
func (e *Engine) joinAliases(ctx context.Context, j *joinJournal) error {
	todo := map[string]string{} // source batch → new ID
	for _, b := range j.Aliases {
		if b.New != "" {
			todo[b.Source] = b.New
		}
	}
	if len(j.Aliases) == 0 {
		return nil
	}
	held, err := e.s.Lock(ctx, store.ProjectLock(j.Survivor))
	if err != nil {
		return err
	}
	defer held.Release()
	slog, err := e.s.ProjectLog(j.Survivor, CommitAliasesLog)
	if err != nil {
		return err
	}
	// A batch an interrupted join appended may not be durable yet, and
	// the source is removed on the strength of it.
	if err := slog.Sync(held); err != nil {
		return err
	}
	have := map[string]bool{}
	if err := slog.ReadBatches(func(b store.Batch) error {
		have[b.ID] = true
		return nil
	}); err != nil {
		return err
	}
	dlog, err := e.s.ProjectLog(j.Dropped, CommitAliasesLog)
	if err != nil {
		return err
	}
	source := map[string][]json.RawMessage{}
	if err := dlog.ReadBatches(func(b store.Batch) error {
		if _, ok := todo[b.ID]; ok {
			source[b.ID] = b.Records
		}
		return nil
	}); err != nil {
		return err
	}
	for _, b := range j.Aliases {
		if b.New == "" || have[b.New] {
			continue
		}
		recs, ok := source[b.Source]
		if !ok {
			return fmt.Errorf("joining %s into %s: alias batch %s is gone from %s's log before it was appended", j.Dropped, j.Survivor, b.Source, j.Dropped)
		}
		out := make([]any, 0, len(recs))
		for _, raw := range recs {
			m, err := movedAlias(raw)
			if err != nil {
				return err
			}
			out = append(out, m)
		}
		if err := e.atStep("join-alias-append"); err != nil {
			return err
		}
		if _, err := slog.Append(held, b.New, out); err != nil {
			return err
		}
	}
	return nil
}

// joinAuto writes the survivor's mapping anew and drops the queued
// state of both projects, under the automatic state's lock.
func (e *Engine) joinAuto(ctx context.Context, j *joinJournal) error {
	if j.Auto == nil {
		return nil
	}
	unlock, err := e.s.LockAutoState(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	remove := func(project, file string) error {
		p, err := e.autoPath(project, file)
		if err != nil {
			return err
		}
		if err := e.s.RemoveFile(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	// The dropped project's mapping goes first: interrupted, the
	// survivor still has the one both agreed on.
	if _, err := e.Project(j.Dropped); err == nil {
		for _, f := range []string{autoMappingFile, autoStateFile} {
			if err := remove(j.Dropped, f); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	cur, err := e.AutoMappingOf(j.Survivor)
	if err != nil {
		return err
	}
	if cur != nil && cur.ID == j.Auto.ID {
		return nil // written already, and its state is its own
	}
	if err := remove(j.Survivor, autoStateFile); err != nil {
		return err
	}
	if j.Continue != nil {
		// The worker's join: the pull that met it is queued under the
		// new mapping, due at once. The state goes first: written
		// without the mapping it is written again, and once the
		// mapping is there it stands.
		sp, err := e.autoPath(j.Survivor, autoStateFile)
		if err != nil {
			return err
		}
		st := &AutoState{Pull: j.Continue, LastPull: &AutoOutcome{
			Time: j.Time, Outcome: AutoJoined,
			Message: fmt.Sprintf("joined project %s into %s, as remote %s did; the pull follows", j.Dropped, j.Survivor, j.Remote),
		}}
		if err := e.s.WriteJSON(sp, st); err != nil {
			return err
		}
		if err := e.atStep("join-auto-state"); err != nil {
			return err
		}
	}
	p, err := e.autoPath(j.Survivor, autoMappingFile)
	if err != nil {
		return err
	}
	return e.s.WriteJSON(p, j.Auto)
}

// joinRemove removes the dropped project's folder, then the journal,
// under the exclusive guard.
func (e *Engine) joinRemove(j *joinJournal) error {
	if err := e.atStep("join-remove"); err != nil {
		return err
	}
	dir, err := e.s.ProjectDir(j.Dropped)
	if err != nil {
		return err
	}
	if err := e.s.RemoveTree(dir); err != nil {
		return err
	}
	if err := e.atStep("join-clear"); err != nil {
		return err
	}
	if err := e.s.RemoveFile(e.s.JoinPendingPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// ProjectInfo is one local project as `project list` shows it.
type ProjectInfo struct {
	Project
	// Name is the name it is shown by (Project.Name: its repository,
	// OWNER/REPO, else its root folder's name), ShortName the short
	// form (REPO).
	Name      string `json:"name"`
	ShortName string `json:"short_name"`
	// Canonical is the canonical form of its identity ("" if none).
	Canonical string `json:"canonical,omitempty"`
	Worktrees int    `json:"worktrees"`
	// Duplicates are the other local projects with the same canonical
	// form; JoinedInto the project its ID redirects to (it came back).
	Duplicates []string `json:"duplicates,omitempty"`
	JoinedInto string   `json:"joined_into,omitempty"`
}

// ProjectList is what `project list` shows.
type ProjectList struct {
	Projects  []ProjectInfo `json:"projects"`
	Redirects []Redirect    `json:"redirects,omitempty"`
	// Joining is an interrupted join: the dropped project and the
	// survivor.
	Joining []string `json:"joining,omitempty"`
}

// ListProjects returns the local projects, the redirects and an
// interrupted join. It takes no lock and writes nothing.
func (e *Engine) ListProjects() (*ProjectList, error) {
	ps, err := e.projects()
	if err != nil {
		return nil, err
	}
	rs, err := e.redirects()
	if err != nil {
		return nil, err
	}
	wts, err := e.listWorktrees("", true)
	if err != nil {
		return nil, err
	}
	count := map[string]int{}
	for _, w := range wts {
		count[w.Project]++
	}
	out := &ProjectList{}
	byCanon := map[string][]string{}
	for _, p := range ps {
		pi := ProjectInfo{Project: *p, Name: p.Name(), ShortName: p.ShortName(), Worktrees: count[p.ID]}
		if p.IdentityKind == IdentityRemote && p.Identity != "" {
			if c, ok := gitx.CanonicalRemote(p.Identity); ok {
				pi.Canonical = c
				byCanon[c] = append(byCanon[c], p.ID)
			}
		}
		if rs[p.ID] != nil {
			pi.JoinedInto = rs.resolve(p.ID)
		}
		out.Projects = append(out.Projects, pi)
	}
	slices.SortFunc(out.Projects, func(a, b ProjectInfo) int { return strings.Compare(a.ID, b.ID) })
	for i := range out.Projects {
		pi := &out.Projects[i]
		for _, id := range byCanon[pi.Canonical] {
			if pi.Canonical != "" && id != pi.ID {
				pi.Duplicates = append(pi.Duplicates, id)
			}
		}
		slices.Sort(pi.Duplicates)
	}
	for _, id := range slices.Sorted(mapsKeys(rs)) {
		out.Redirects = append(out.Redirects, *rs[id])
	}
	if d, s, err := e.PendingJoin(); err != nil {
		return nil, err
	} else if d != "" {
		out.Joining = []string{d, s}
	}
	return out, nil
}
