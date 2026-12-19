package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/store"
)

// PullOptions are RemotePull's options.
type PullOptions struct {
	// DryRun plans the pull and changes nothing.
	DryRun bool
	// Fork splits what diverged: the remote's line keeps the IDs and
	// this machine's becomes forks (docs/DESIGN.md, "Divergence").
	Fork bool
	// Ours and Theirs settle conflicting fields: each is ID.FIELD, ID
	// (all its conflicting fields) or "all" (docs/DESIGN.md,
	// "Conflicting fields").
	Ours, Theirs []string
	// Jobs is how many objects to download at once (0:
	// DefaultRemoteJobs).
	Jobs int
	// Auto, if set, makes this an automatic pull: see AutoConsent. It
	// never settles an interrupted push (ErrPushIntentPending instead).
	Auto *AutoConsent
	// Select chooses what to pull; its zero value pulls everything
	// (docs/DESIGN.md, "Pull selections").
	Select PushSelection
	// Allow, if set, are the only projects a selection may bring in
	// worktrees or alias logs of, instead of those its roots allow: an
	// automatic pull's (its mapping's project), whatever else it selects.
	Allow []string
	// ApplyDeletes, on a manual whole pull of an unrestricted remote,
	// then removes this machine's copies of what the remote deleted
	// where they are exactly that (docs/DESIGN.md, "Applying a delete
	// here").
	ApplyDeletes bool
	// scoped is the restricted remote's configuration, and optional the
	// roots its list adds only if in scope (docs/DESIGN.md, "Restricted
	// remotes"); RemotePull sets them.
	scoped   *RemoteConfig
	optional map[string]bool
}

// PullResult is what a pull brought in (or, with DryRun, would).
type PullResult struct {
	Remote    string `json:"remote"`
	Gen       int64  `json:"gen"`
	UpToDate  bool   `json:"up_to_date,omitempty"`
	DryRun    bool   `json:"dry_run,omitempty"`
	Recovered string `json:"recovered,omitempty"` // the remote of an interrupted pull it finished
	// Joined are the remote's project joins this pull applied here
	// before it planned (with DryRun, the first it would apply:
	// JoinFirst is then set, and nothing else is previewed). JoinsLeft
	// are the remote's joins not applied here that the pull left alone
	// (it writes under neither project).
	Joined    []*ProjectJoin `json:"joined,omitempty"`
	JoinFirst bool           `json:"join_first,omitempty"`
	JoinsLeft []RemoteJoin   `json:"joins_left,omitempty"`
	// Appended counts the batches appended per log.
	Appended map[string]int `json:"appended,omitempty"`
	// Imported are the objects new to this machine; Docs those whose
	// portable fields changed; Skipped those deleted here.
	Imported []string `json:"imported,omitempty"`
	Docs     []string `json:"docs,omitempty"`
	Skipped  []string `json:"skipped,omitempty"`
	Blobs    int      `json:"blobs"`
	// Forked are the objects a split forked; Rewritten those it
	// translated in place; Moved the checkouts that followed a fork.
	Forked    []RemoteFork `json:"forked,omitempty"`
	Rewritten []string     `json:"rewritten,omitempty"`
	Moved     []string     `json:"moved,omitempty"`
	// Settled are the conflicting fields settled, as KEY.FIELD=ours or
	// =theirs.
	Settled []string `json:"settled,omitempty"`
	// Aliases are the commits whose alias both sides changed in a
	// project's diverged alias log: this machine's last record for each
	// now decides (docs/DESIGN.md, "Diverged commit aliases").
	Aliases []AliasOverlap `json:"aliases,omitempty"`
	// Withheld are the threads a restricted remote's credits left as
	// IDs, being out of its scope, and the reference that named each.
	Withheld []PushInclusion `json:"withheld,omitempty"`
	// Included lists a selection's objects and what brought each in
	// (none for a whole pull).
	Included []PushInclusion `json:"included,omitempty"`
	// Duplicates are the projects it brings in whose canonical URL is a
	// local project's under another ID (docs/DESIGN.md, "One repository,
	// many spellings").
	Duplicates []ProjectDuplicate `json:"duplicates,omitempty"`
	// Held is how long the pull held the blob guard exclusive.
	Held time.Duration `json:"held_ns,omitempty"`
	// Applied are the units --apply-deletes removed here (or, in a dry
	// run, would remove); Kept the copies of deleted objects it kept,
	// with why (docs/DESIGN.md, "Applying a delete here").
	Applied []DeleteUnit `json:"applied,omitempty"`
	Kept    []DeleteUnit `json:"kept,omitempty"`
	// view is the remote's state the pull read to.
	view *remoteView
}

// AliasOverlap is a commit both this machine and the remote aliased or
// unaliased since their alias logs' common prefix. Kind is this
// machine's last record for it (alias or unalias), which wins.
type AliasOverlap struct {
	Project string `json:"project"`
	To      string `json:"to"`
	Kind    string `json:"kind"`
}

// pullJournal is remotes/pull-pending.json: everything an interrupted
// pull needs to finish, without the remote. A staged journal (Staged)
// names its batches and starts by digest, each a staged object of the
// remote's staging folder; one written before staging holds them inline
// (Starts, and each batch's Records). See docs/DESIGN.md, "Staging".
type pullJournal struct {
	Remote string `json:"remote"`
	Gen    int64  `json:"gen"`
	Digest string `json:"digest"`
	// Starts are an inline journal's new worktrees' start.json.
	Starts map[string][]byte `json:"starts,omitempty"`
	// StartRefs are a staged journal's: each start's digest.
	StartRefs map[string]string `json:"start_refs,omitempty"`
	// Logs are written as an array inline, and as {"staged": [...]} in
	// a staged journal, which an older version refuses to read.
	Logs    []journalLog `json:"-"`
	Staged  bool         `json:"-"`
	Docs    []journalDoc `json:"docs,omitempty"`
	Receipt *receipt     `json:"receipt"`
	// Op names this pull: a split may not move the generation.
	Op string `json:"op,omitempty"`
	// Forks and Moves are a split's (docs/DESIGN.md, "Divergence").
	Forks []journalFork `json:"forks,omitempty"`
	Moves *journalMoves `json:"moves,omitempty"`
	// Auto says an automatic pull wrote it: whatever meets it while
	// taking its locks holding no other finishes it (see
	// Engine.recoverAutoPull).
	Auto bool `json:"auto,omitempty"`
	// Remove are an apply's (Op opApplyDeletes) folders to remove, as
	// object keys, in order (docs/DESIGN.md, "Applying a delete here").
	Remove []string `json:"remove,omitempty"`
	// Tombstone are the worktrees an apply (Op opApplyTombstones) turns
	// into tombstones, each with its document as it is to be written,
	// before anything is removed.
	Tombstone []journalTomb `json:"tombstone,omitempty"`
	// ID names an apply, recorded in the receipt once it finished.
	ID string `json:"id,omitempty"`
}

type journalAlias pullJournal

type journalWire struct {
	*journalAlias
	Logs json.RawMessage `json:"logs,omitempty"`
}

type stagedLogs struct {
	Staged []journalLog `json:"staged"`
}

func (j pullJournal) MarshalJSON() ([]byte, error) {
	w := journalWire{journalAlias: (*journalAlias)(&j)}
	var err error
	switch {
	case isApply(j.Op):
		// A string, which a version that doesn't know the apply, or
		// this kind of apply, refuses.
		w.Logs, err = json.Marshal(j.Op)
	case j.Staged:
		logs := j.Logs
		if logs == nil {
			logs = []journalLog{}
		}
		w.Logs, err = json.Marshal(stagedLogs{logs})
	case len(j.Logs) > 0:
		w.Logs, err = json.Marshal(j.Logs)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(w)
}

func (j *pullJournal) UnmarshalJSON(data []byte) error {
	w := journalWire{journalAlias: (*journalAlias)(j)}
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	j.Logs, j.Staged = nil, false
	logs := bytes.TrimSpace(w.Logs)
	switch {
	case len(logs) == 0 || bytes.Equal(logs, []byte("null")):
	case logs[0] == '"':
		var op string
		if err := json.Unmarshal(logs, &op); err != nil {
			return err
		}
		if !isApply(op) || j.Op != op || (len(j.Tombstone) > 0) != (op == opApplyTombstones) {
			return fmt.Errorf("a pull journal of an unknown kind %q", op)
		}
	case logs[0] == '{':
		var sl stagedLogs
		if err := json.Unmarshal(logs, &sl); err != nil {
			return err
		}
		j.Logs, j.Staged = sl.Staged, true
	default:
		if err := json.Unmarshal(logs, &j.Logs); err != nil {
			return err
		}
	}
	return nil
}

// startKeys returns the worktrees whose start.json the journal writes.
func (j *pullJournal) startKeys() []string {
	keys := slices.Collect(mapsKeys(j.Starts))
	keys = append(keys, slices.Collect(mapsKeys(j.StartRefs))...)
	slices.Sort(keys)
	return slices.Compact(keys)
}

type journalLog struct {
	Key  string `json:"key"`
	From int    `json:"from"`
	// Cut are the batches after From a split cuts first: this machine's
	// line, held by a fork, or rewritten.
	Cut     []viewBatch    `json:"cut,omitempty"`
	Batches []journalBatch `json:"batches"`
}

// journalBatch is a batch a journal appends: by ID and digest, with its
// records inline in an inline journal. While a pull plans, a batch
// without Records is a staged one, read from the staging folder when
// needed.
type journalBatch struct {
	ID      string            `json:"id"`
	SHA     string            `json:"sha256"`
	Records []json.RawMessage `json:"records,omitempty"`
}

type journalDoc struct {
	Key string          `json:"key"`
	Doc json.RawMessage `json:"doc"`
}

// pullNeed is what a plan needs that isn't downloaded yet.
type pullNeed struct {
	batches map[string]string // batch object key → digest
	starts  map[string]string // worktree → digest
	blobs   map[string]bool
}

func (n *pullNeed) empty() bool {
	return len(n.batches)+len(n.starts)+len(n.blobs) == 0
}

// pullPlan is a planned pull.
type pullPlan struct {
	journal  *pullJournal
	blobs    []string // staged blobs to store
	kept     []string // blobs already here, made durable with them
	appended map[string]int
	imported []string
	docs     []string
	skipped  []string
	split    *split
	settled  []string
	aliases  []AliasOverlap
	included []PushInclusion
	withheld []PushInclusion
}

// nothing reports whether the plan writes nothing: no log, document,
// start or split, and the same agreed fields as rec.
func (p *pullPlan) nothing(rec *receipt) bool {
	j := p.journal
	if len(j.Logs)+len(j.Docs)+len(j.Starts)+len(j.StartRefs)+len(j.Forks) > 0 || j.Moves != nil || len(p.blobs) > 0 {
		return false
	}
	if len(j.Receipt.Agreed) != len(rec.Agreed) {
		return false
	}
	for k, d := range j.Receipt.Agreed {
		if a, ok := rec.Agreed[k]; !ok || !docEqual(a, d) {
			return false
		}
	}
	return true
}

// upToDate records, when nothing was pulled, that the remote was read to
// nv (and, whole, pulled to it): the receipt and the view cache. Never
// while a journal of this remote's exists: its recovery compares the
// receipt.
func (e *Engine) upToDate(name string, rec *receipt, nv *remoteView, whole bool) error {
	j, err := e.readJournal()
	if err != nil {
		return err
	}
	if read, _ := rec.readTo(); read != nv.Gen || (whole && rec.Gen != nv.Gen) {
		if j != nil {
			return nil
		}
		next := rec.clone()
		next.setRead(nv.Gen, nv.Digest, whole)
		if err := e.saveReceipt(name, next); err != nil {
			return err
		}
	}
	e.saveView(name, nv)
	if j == nil || j.Remote != name {
		// Nothing staged is needed: a journal of this remote would name
		// its staged objects.
		return e.removeStage(name)
	}
	return nil
}

// RemotePull brings in every generation of the remote named name after
// the receipt's: see docs/DESIGN.md, "Pull". An interrupted pull from any
// remote is finished first.
//
// A project join the remote's state holds, that isn't applied here and
// that the pull would write under, is applied first, by the local join
// with the remote as its evidence; then the pull starts over
// (docs/DESIGN.md, "Publishing a join").
func (e *Engine) RemotePull(ctx context.Context, name string, opts PullOptions) (*PullResult, error) {
	var joined []*ProjectJoin
	recovered := ""
	resolveSel := func() error {
		rs, err := e.redirects()
		if err != nil {
			return err
		}
		opts.Select.Projects = rs.resolveList(opts.Select.Projects)
		if opts.Allow != nil {
			opts.Allow = append([]string{}, rs.resolveList(opts.Allow)...)
		}
		return nil
	}
	if opts.Auto == nil && !opts.DryRun {
		// A join an earlier pull started applying is finished first.
		if j, err := e.readJoinJournal(); err != nil {
			return nil, err
		} else if j != nil && j.Remote != "" && j.Remote != name {
			// Another remote's pull started it: only a pull from that
			// remote, or project join, finishes it.
			return nil, &JoinPendingError{Remote: j.Remote, Dropped: j.Dropped, Survivor: j.Survivor}
		} else if j != nil && j.Remote != "" {
			// Checked again under the join's locks.
			done, err := e.JoinProjects(ctx, ProjectJoinOptions{Remote: name})
			var other *JoinPendingError
			switch {
			case errors.As(err, &other):
				return nil, err
			case errors.Is(err, ErrNoJoin):
				// Finished by another process meanwhile.
			case err != nil:
				return nil, fmt.Errorf("finishing the join of %s into %s that a pull from %s started: %w", j.Dropped, j.Survivor, j.Remote, err)
			default:
				joined = append(joined, done)
			}
			// What the selection named may lead elsewhere now.
			if err := resolveSel(); err != nil {
				return nil, err
			}
		}
	}
	for range maxJoinRounds {
		res, err := e.remotePull(ctx, name, opts)
		if res != nil {
			if res.Recovered == "" {
				res.Recovered = recovered
			}
			res.Joined = joined
		}
		var jn *joinsNeeded
		if !errors.As(err, &jn) {
			return res, err
		}
		var auto *autoJoin
		if opts.Auto != nil {
			// An automatic pull applies a join only as the worker's
			// own; otherwise it is skipped.
			if auto = opts.Auto.join; auto == nil {
				return nil, unappliedAdvice(name, jn.joins)
			}
		}
		if jn.recovered != "" {
			recovered = jn.recovered
		}
		did, err := e.applyRemoteJoins(ctx, name, jn.joins, opts.DryRun, jn.view, auto)
		joined = append(joined, did...)
		if err != nil {
			return nil, err
		}
		if auto != nil && len(did) > 0 {
			// The join queued the pull again, under the mapping it
			// wrote: this one's consent is gone with the old mapping.
			return nil, &autoJoined{join: did[0]}
		}
		if opts.DryRun {
			// What the pull would bring in depends on the join: it is
			// previewed once the join is applied.
			return &PullResult{Remote: name, DryRun: true, Gen: jn.gen, Joined: joined, JoinFirst: true}, nil
		}
		// What the selection named now leads elsewhere.
		if err := resolveSel(); err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("pulling from %s: its joins keep changing; try again", name)
}

// maxJoinRounds is how many times a pull starts over after applying
// the remote's joins.
const maxJoinRounds = 16

// remotePull is RemotePull without the remote's joins: it returns a
// *joinsNeeded, with nothing changed, when relevant ones aren't applied
// here.
func (e *Engine) remotePull(ctx context.Context, name string, opts PullOptions) (*PullResult, error) {
	res := &PullResult{Remote: name, DryRun: opts.DryRun}
	if _, err := newSettler(opts); err != nil {
		return nil, err
	}
	if err := e.checkApply(name, opts); err != nil {
		return nil, err
	}
	if opts.Auto != nil {
		// An automatic pull finishes only an automatic pull's journal
		// (checked again under the recovery's locks); any other refuses
		// (ErrPullPending).
		if err := e.recoverAutoPull(ctx); err != nil {
			return nil, err
		}
	} else if !opts.DryRun {
		recovered, err := e.recoverPull(ctx, name)
		if err != nil {
			return nil, err
		}
		res.Recovered = recovered
	}
	c, r, unlock, err := e.autoSession(ctx, name, opts.Auto)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if opts.ApplyDeletes && len(c.Projects) > 0 {
		// Restricted since checkApply: refused before pulling.
		return nil, fmt.Errorf("%s: %w", name, ErrApplyNotWhole)
	}
	rec, err := e.readReceipt(name)
	if err != nil {
		return nil, err
	}
	if a := opts.Auto; a != nil {
		// An automatic pull never creates a generation: not even an
		// interrupted push's.
		if in, err := e.livePushIntent(name, rec); err != nil {
			return nil, err
		} else if in != nil {
			return nil, ErrPushIntentPending
		}
	}
	if !opts.DryRun {
		if rec, err = e.finishPush(ctx, name, r, rec, opts.Jobs); err != nil {
			return nil, err
		}
	}
	// A pull that finds an object gone that a later generation moved
	// (a remote gc after a delete) reads the remote again
	// (docs/DESIGN.md, "Remote garbage collection", Stale readers).
	for stale := 0; ; stale++ {
		out := *res
		got, err := e.pullFrom(ctx, name, c, r, rec, opts, &out)
		if err != nil && stale < maxStale && e.movedOn(ctx, name, r, rec, err) {
			continue
		}
		var jn *joinsNeeded
		if errors.As(err, &jn) {
			jn.recovered = res.Recovered
		}
		var ref *RemoteRefusal
		if errors.As(err, &ref) && len(ref.Crossing)+len(ref.OutOfScope) > 0 {
			for _, j := range out.JoinsLeft {
				ref.Joins = append(ref.Joins, fmt.Sprintf("%s into %s", j.Dropped, j.Into))
			}
		}
		if err != nil || !opts.ApplyDeletes {
			return got, err
		}
		return got, e.applyDeletes(ctx, name, got, opts.DryRun)
	}
}

// pullFrom runs a pull from the remote's state on, once: see RemotePull.
func (e *Engine) pullFrom(ctx context.Context, name string, c *RemoteConfig, r remote.Remote, rec *receipt, opts PullOptions, res *PullResult) (*PullResult, error) {
	view, err := e.loadView(ctx, name, r, rec)
	if err != nil {
		return nil, err
	}
	nv := view.clone()
	_, err = fetchGens(ctx, r, nv)
	if err != nil {
		return nil, err
	}
	res.Gen = nv.Gen
	res.view = nv
	unapplied, err := e.unappliedJoins(nv)
	if err != nil {
		return nil, err
	}
	if len(unapplied) > 0 {
		// The remote's joins this pull would write under come first.
		db, err := e.readLocal()
		if err != nil {
			return nil, err
		}
		allow := opts.Allow
		if allow != nil && len(c.Projects) > 0 {
			allow = slices.DeleteFunc(slices.Clone(allow), func(p string) bool { return !slices.Contains(c.Projects, p) })
		}
		set, all, err := e.transferProjects(db, nv, c, opts.Select, allow, nil)
		if err != nil {
			return nil, err
		}
		withinList(db, c, set, all)
		js, err := e.relevantJoins(db, nv, set, all)
		if err != nil {
			return nil, err
		}
		if len(js) > 0 {
			if !opts.DryRun && (opts.Auto == nil || opts.Auto.join != nil) {
				// What was read is saved, so the join's own check reads
				// it from the cache. (An automatic pull only where it
				// may apply the join: its consent was checked under
				// the remote's lock.)
				if err := e.upToDate(name, rec, nv, false); err != nil {
					return nil, err
				}
			}
			return nil, &joinsNeeded{gen: nv.Gen, joins: js, view: nv}
		}
		res.JoinsLeft = unapplied
	}
	if len(c.Projects) > 0 {
		// A restricted remote's pull is always a selection, of what its
		// list allows.
		// The list caps what the pull allows: an automatic pull's own
		// Allow within it, a selection's roots' projects within it
		// (selectPull), a whole pull the list.
		opts.scoped = c
		if opts.Allow != nil {
			allow := []string{}
			for _, p := range opts.Allow {
				if slices.Contains(c.Projects, p) {
					allow = append(allow, p)
				}
			}
			opts.Allow = allow
		} else if opts.Select.everything() {
			opts.Allow = c.Projects
		}
		if opts.Select.everything() {
			db, err := e.readLocal()
			if err != nil {
				return nil, err
			}
			sc := newScope(c, db, nv)
			if opts.Select, err = sc.selection(true); err != nil {
				return nil, err
			}
			if opts.Select.everything() {
				// Nothing of the list on either side.
				res.UpToDate = true
				if !opts.DryRun {
					if err := e.upToDate(name, rec, nv, false); err != nil {
						return nil, err
					}
				}
				return res, nil
			}
			opts.optional = sc.optional
		}
	}
	whole := opts.Select.everything()
	// What the new generations touch: objects deleted here among them
	// are listed as skipped.
	touched := map[string]bool{}
	for k := range nv.Logs {
		if len(nv.Logs[k]) != len(view.Logs[k]) {
			touched[objectOfLog(k)] = true
		}
	}
	for k, d := range nv.Docs {
		if old, ok := view.Docs[k]; !ok || !docEqual(old, d) {
			touched[k] = true
		}
	}
	for wt := range nv.Starts {
		if _, ok := view.Starts[wt]; !ok {
			touched[worktreeKey(wt)] = true
		}
	}
	if whole {
		// Everything behind here: how far each object is pulled is
		// derived (docs/DESIGN.md, "The receipt"), so what a selected
		// pull or a push left behind is found too.
		db, err := e.readLocal()
		if err != nil {
			return nil, err
		}
		for k := range db.behindSet(nv, rec) {
			touched[k] = true
		}
		for _, k := range db.returned(nv) {
			touched[k] = true
		}
		if read, _ := rec.readTo(); view.Gen > read {
			// The receipt is behind a checkpoint, and the state it read
			// isn't cached: what the generations between changed is
			// unknown, so every object deleted here that the remote
			// holds counts as changed (it is listed as skipped).
			for k := range nv.Docs {
				if _, agreed := rec.Agreed[k]; agreed && !db.has(k) {
					touched[k] = true
				}
			}
		}
		if len(touched) == 0 {
			if s, _ := newSettler(opts); len(s.specs) > 0 {
				return nil, s.unused()
			}
			res.UpToDate = true
			if !opts.DryRun {
				if err := e.upToDate(name, rec, nv, true); err != nil {
					return nil, err
				}
			}
			return res, nil
		}
	}

	// Downloads go to the remote's staging folder, and what an earlier
	// attempt staged is used (docs/DESIGN.md, "Staging").
	dl, err := e.openStage(name)
	if err != nil {
		return nil, err
	}
	if err := dl.checkBlobs(ctx); err != nil {
		return nil, err
	}
	var idx *ownerIndex
	if !whole {
		if idx, err = e.loadOwners(ctx, name, r, nv, opts.Jobs, dl, !opts.DryRun); err != nil {
			return nil, err
		}
	}
	// Rounds that only download what the plan found it needs don't
	// count: each fetches something new, so they end. Retries because
	// PairDB changed between the plans do.
	const maxRetries = 8
	for range maxRetries {
		// Plan without locks to learn what to download.
		changed := false
		for {
			db, err := e.readLocal()
			if err != nil {
				return nil, err
			}
			plan, need, err := e.planPull(name, db, nv, rec, idx, touched, dl, opts, false)
			if errors.Is(err, errLocalChanged) {
				// A batch the snapshot named was cut or removed
				// while this plan read it: plan again.
				changed = true
				break
			}
			if err != nil {
				return nil, err
			}
			if need.empty() {
				if !whole && plan.nothing(rec) {
					res.UpToDate, res.Included, res.Withheld = true, plan.included, plan.withheld
					if !opts.DryRun {
						if err := e.upToDate(name, rec, nv, false); err != nil {
							return nil, err
						}
					}
					return res, nil
				}
				break
			}
			if dl.has(need) {
				return nil, fmt.Errorf("pulling from %s: the plan needs what it has downloaded", name)
			}
			if err := e.download(ctx, r, need, dl, opts.Jobs, nv.loc); err != nil {
				return nil, err
			}
		}
		if changed {
			continue
		}
		// Plan again under the guard held exclusive, and apply.
		ex, err := e.lockExclusive(ctx, opts.Auto)
		if err != nil {
			return nil, err
		}
		took := time.Now()
		done, err := e.pullHeld(ctx, ex, name, nv, rec, idx, touched, dl, opts, res)
		if rerr := ex.Release(); err == nil {
			err = rerr
		}
		res.Held += time.Since(took)
		if err != nil {
			return nil, err
		}
		if !done {
			continue
		}
		if !opts.DryRun {
			e.saveView(name, nv)
		}
		return res, nil
	}
	return nil, fmt.Errorf("pulling from %s: PairDB kept changing; try again", name)
}

// pullHeld plans and applies a pull holding the guard exclusive in ex. It
// returns false if the plan needs more downloads.
func (e *Engine) pullHeld(ctx context.Context, ex *store.Locks, name string, nv *remoteView, rec *receipt, idx *ownerIndex, touched map[string]bool, dl *pullStage, opts PullOptions, res *PullResult) (bool, error) {
	db, err := e.readLocal()
	if err != nil {
		return false, err
	}
	plan, need, err := e.planPull(name, db, nv, rec, idx, touched, dl, opts, true)
	if err != nil {
		return false, err
	}
	if !need.empty() {
		return false, nil
	}
	res.Included, res.Withheld = plan.included, plan.withheld
	plan.journal.Auto = opts.Auto != nil
	res.Appended, res.Imported, res.Docs, res.Skipped, res.Blobs = plan.appended, plan.imported, plan.docs, plan.skipped, len(plan.blobs)
	res.Settled, res.Aliases = plan.settled, plan.aliases
	if res.Duplicates, err = e.projectDuplicates(nv, append([]string{}, plan.imported...), true); err != nil {
		return false, err
	}
	if sp := plan.split; sp != nil {
		res.Forked, res.Rewritten, res.Moved = sp.result, sp.rewritten, sp.moved
	}
	if opts.DryRun {
		return true, nil
	}
	// Every batch and start the journal names is a staged object.
	if err := e.spool(dl, plan.journal); err != nil {
		return false, err
	}
	if err := e.atStep("remote-pull-spool"); err != nil {
		return false, err
	}
	// Store the blobs before the journal names records that need them.
	blobs := e.s.NewBlobBatch(ex)
	for _, h := range plan.blobs {
		if _, err := blobs.PutStaged(h, dl.blobPath(h)); err != nil {
			return false, err
		}
	}
	// A blob found here may be an interrupted writer's, not yet durable.
	for _, h := range plan.kept {
		if err := blobs.Keep(h); err != nil {
			return false, err
		}
	}
	if err := blobs.Commit(); err != nil {
		return false, err
	}
	if err := e.atStep("remote-pull-blobs"); err != nil {
		return false, err
	}
	data, err := json.Marshal(plan.journal)
	if err != nil {
		return false, err
	}
	if err := e.s.WriteFile(e.s.PullPendingPath(), data, 0o600); err != nil {
		return false, err
	}
	if err := e.atStep("remote-pull-journal"); err != nil {
		return false, err
	}
	return true, e.applyPull(ctx, plan.journal)
}

// PullPendingError is a manual pull's refusal to finish the interrupted
// pull of another remote: it is store.ErrPullPending, naming the remote
// whose pull finishes it.
type PullPendingError struct {
	Remote string
}

func (p *PullPendingError) Error() string {
	return fmt.Sprintf("an interrupted pull from %s must be finished first: run pair-tree remote pull %s", p.Remote, p.Remote)
}

// Is makes it match store.ErrPullPending.
func (p *PullPendingError) Is(target error) bool { return target == store.ErrPullPending }

// JoinPendingError is a manual pull's refusal to finish the project
// join that a pull from another remote started: it is
// store.ErrJoinPending, naming that remote.
type JoinPendingError struct {
	Remote, Dropped, Survivor string
}

func (p *JoinPendingError) Error() string {
	return fmt.Sprintf("the join of %s into %s that a pull from %s started must be finished first: run pair-tree remote pull %s, or pair-tree project join", p.Dropped, p.Survivor, p.Remote, p.Remote)
}

// Is makes it match store.ErrJoinPending.
func (p *JoinPendingError) Is(target error) bool { return target == store.ErrJoinPending }

// PendingPull returns the remote an interrupted pull's journal names,
// or "".
func (e *Engine) PendingPull() (string, error) {
	j, err := e.readJournal()
	if err != nil || j == nil {
		return "", err
	}
	return j.Remote, nil
}

// recoverPull finishes, for a manual pull from name, an interrupted
// pull from its journal, and returns the remote it was from ("" if
// there was none). It finishes name's own journal and an automatic
// pull's (which every command finishes); a manual pull's journal of
// another remote it leaves, refusing with a *PullPendingError. Both are
// decided again under the recovery's locks.
func (e *Engine) recoverPull(ctx context.Context, name string) (string, error) {
	for {
		j, err := e.readJournal()
		if err != nil || j == nil {
			return "", err
		}
		if j.Remote != name && !j.Auto {
			return "", &PullPendingError{Remote: j.Remote}
		}
		// Another remote's journal is finished only while it is still
		// an automatic one.
		done, err := e.recoverPullFrom(ctx, j.Remote, j.Remote != name)
		if errors.Is(err, store.ErrPullPending) {
			// A manual pull replaced the automatic journal meanwhile.
			return "", &PullPendingError{Remote: j.Remote}
		}
		if err != nil || done {
			return j.Remote, err
		}
		// The journal named another remote by the time the locks were
		// held: start again.
	}
}

// recoverPullFrom finishes the journal if it is still name's, holding
// name's lock and the guard exclusive. It returns false if the journal
// is another remote's now. With onlyAuto it refuses (ErrPullPending) a
// journal an automatic pull didn't write, as found under the locks.
func (e *Engine) recoverPullFrom(ctx context.Context, name string, onlyAuto bool) (bool, error) {
	unlock, err := e.s.LockRemote(ctx, name)
	if err != nil {
		return false, err
	}
	defer unlock()
	ex, err := e.s.LockExclusive(ctx, true)
	if err != nil {
		return false, err
	}
	defer ex.Release()
	j, err := e.readJournal()
	if err != nil || j == nil {
		return err == nil, err
	}
	if j.Remote != name {
		return false, nil
	}
	if onlyAuto && !j.Auto {
		return false, fmt.Errorf("%w", store.ErrPullPending)
	}
	// A journal whose receipt is saved was applied whole: it is one whose
	// removal a crash undid, and later writes may have followed it.
	if _, err := e.Remote(name); errors.Is(err, ErrNoRemote) {
		// remove refuses a journaled remote: the pull had finished.
		return true, e.s.RemoveFile(e.s.PullPendingPath())
	}
	rec, err := e.readReceipt(name)
	if err != nil {
		return false, err
	}
	if isApply(j.Op) {
		// The journal's own rename may not be durable yet.
		if err := store.SyncDir(filepath.Dir(e.s.PullPendingPath())); err != nil {
			return false, err
		}
		if err := e.finishApply(name, rec, j); err != nil {
			return false, fmt.Errorf("finishing an interrupted apply of %s's deletes: %w", j.Remote, err)
		}
		return true, nil
	}
	if read, digest := rec.readTo(); read > j.Gen || (read == j.Gen && digest == j.Digest && (j.Op == "" || rec.Op == j.Op)) {
		// The receipt's rename must be durable before the journal goes.
		dir, err := e.s.RemoteDir(name)
		if err != nil {
			return false, err
		}
		if err := store.SyncDir(dir); err != nil {
			return false, err
		}
		if err := e.s.RemoveFile(e.s.PullPendingPath()); err != nil {
			return false, err
		}
		return true, e.removeStage(name)
	}
	// The journal's own rename may not be durable yet.
	if err := store.SyncDir(filepath.Dir(e.s.PullPendingPath())); err != nil {
		return false, err
	}
	if err := e.applyPull(ctx, j); err != nil {
		return false, fmt.Errorf("finishing an interrupted pull from %s: %w", j.Remote, err)
	}
	return true, nil
}

// lockKeyOf returns the lock guarding a log or an object's document.
func lockKeyOf(k string) store.LockKey {
	kind, id, _ := parseObjectKey(objectOfLog(k))
	switch kind {
	case objWorktree:
		return store.WorktreeLock(id)
	case objThread:
		return store.ThreadLock(id)
	}
	return store.ProjectLock(id)
}

func (e *Engine) logOf(k string) (*store.Log, error) {
	kind, id, err := parseLogKey(k)
	if err != nil {
		return nil, err
	}
	switch kind {
	case objWorktree:
		return e.s.WorktreeLog(id, EditsLog)
	case objThread:
		return e.eventsLog(id)
	}
	return e.s.ProjectLog(id, CommitAliasesLog)
}

func (e *Engine) docPath(k string) (string, error) {
	kind, id, err := parseObjectKey(k)
	if err != nil {
		return "", err
	}
	switch kind {
	case objWorktree:
		return e.worktreePath(id, WorktreeFile)
	case objThread:
		return e.threadPath(id, ThreadFile)
	}
	dir, err := e.s.ProjectDir(id)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, ProjectFile), nil
}

// applyPull applies a journal: start files, the logs' new batches, the
// documents, then makes the logs durable, saves the receipt and removes
// the journal. Every step can run again. The caller holds the guard
// exclusive.
func (e *Engine) applyPull(ctx context.Context, j *pullJournal) error {
	var keys []store.LockKey
	for _, l := range j.Logs {
		keys = append(keys, lockKeyOf(l.Key))
	}
	for _, d := range j.Docs {
		keys = append(keys, lockKeyOf(d.Key))
	}
	for _, wt := range j.startKeys() {
		keys = append(keys, store.WorktreeLock(wt))
	}
	keys = append(keys, splitLocks(j)...)
	held, err := e.s.Lock(ctx, keys...)
	if err != nil {
		return err
	}
	defer held.Release()
	st, err := e.stagingOf(j.Remote)
	if err != nil {
		return err
	}
	for _, wt := range j.startKeys() {
		data, err := j.start(st, j.Starts[wt], j.StartRefs[wt])
		if err != nil {
			return fmt.Errorf("the start of %s: %w", wt, err)
		}
		p, err := e.worktreePath(wt, StartFile)
		if err != nil {
			return err
		}
		if have, err := os.ReadFile(p); err == nil && bytes.Equal(have, data) {
			continue
		}
		if err := e.s.WriteFile(p, data, 0o644); err != nil {
			return err
		}
	}
	if err := e.applySplit(held, j, st); err != nil {
		return err
	}
	var logs []*store.Log
	for _, jf := range j.Forks {
		log, err := e.logOf(jf.Key)
		if err != nil {
			return err
		}
		logs = append(logs, log)
	}
	for _, jl := range j.Logs {
		log, err := e.logOf(jl.Key)
		if err != nil {
			return err
		}
		logs = append(logs, log)
		if err := e.completeLog(held, log, jl, j.loader(st)); err != nil {
			return err
		}
	}
	if err := e.atStep("remote-pull-docs"); err != nil {
		return err
	}
	for _, d := range j.Docs {
		p, err := e.docPath(d.Key)
		if err != nil {
			return err
		}
		if err := e.s.WriteJSON(p, d.Doc); err != nil {
			return err
		}
	}
	for _, log := range logs {
		if err := log.Sync(held); err != nil {
			return err
		}
	}
	if err := e.atStep("remote-pull-receipt"); err != nil {
		return err
	}
	if err := e.saveReceipt(j.Remote, j.Receipt); err != nil {
		return err
	}
	if err := e.atStep("remote-pull-clear"); err != nil {
		return err
	}
	if err := e.s.RemoveFile(e.s.PullPendingPath()); err != nil {
		return err
	}
	if err := e.atStep("remote-pull-unstage"); err != nil {
		return err
	}
	// Nothing names a staged object any more: the journal is gone, and
	// this holds the remote's lock, so no pull of it is downloading.
	return e.removeStage(j.Remote)
}

// loader returns how the journal's batches' records are read: inline,
// or from the staging folder st, checking each digest.
func (j *pullJournal) loader(st *pullStage) func(journalBatch) ([]json.RawMessage, error) {
	return func(b journalBatch) ([]json.RawMessage, error) {
		if !j.Staged {
			return b.Records, nil
		}
		recs, err := st.records(journalBatch{ID: b.ID, SHA: b.SHA})
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %v", store.ErrLogCorrupt, b.ID, err)
		}
		return recs, nil
	}
}

// start returns a start the journal writes: inline, or staged under
// digest.
func (j *pullJournal) start(st *pullStage, inline []byte, digest string) ([]byte, error) {
	if !j.Staged || digest == "" {
		if inline == nil {
			return nil, fmt.Errorf("the journal doesn't hold it")
		}
		return inline, nil
	}
	return st.start(digest)
}

// spool makes j a staged journal: each batch and start it would hold is
// written to the staging folder st (the remote's are there already),
// and the folder made durable. See docs/DESIGN.md, "Staging".
func (e *Engine) spool(st *pullStage, j *pullJournal) error {
	batches := func(bs []journalBatch) error {
		for i := range bs {
			b := &bs[i]
			if b.Records == nil {
				// Every batch the journal names is read whole before it
				// is written, those planning didn't read included (an
				// alias log's), so recovery never meets a bad one.
				if err := st.check(*b); err != nil {
					return err
				}
				continue
			}
			obj, err := batchObject(b.ID, b.Records)
			if err != nil {
				return err
			}
			digest, err := st.putObject(obj)
			if err != nil {
				return err
			}
			if digest != b.SHA {
				return fmt.Errorf("batch %s: its records don't give its digest", b.ID)
			}
			b.Records = nil
		}
		return nil
	}
	for i := range j.Logs {
		if err := batches(j.Logs[i].Batches); err != nil {
			return err
		}
	}
	for i := range j.Forks {
		jf := &j.Forks[i]
		if err := batches(jf.Batches); err != nil {
			return err
		}
		if jf.Start != nil {
			digest, err := st.putObject(jf.Start)
			if err != nil {
				return err
			}
			jf.Start, jf.StartSHA = nil, digest
		} else if jf.StartSHA != "" {
			// Staged by an earlier spool: it must still be whole.
			if _, err := st.start(jf.StartSHA); err != nil {
				return fmt.Errorf("the start of fork %s: %w", jf.Key, err)
			}
		}
	}
	for wt, digest := range j.StartRefs {
		if _, err := st.start(digest); err != nil {
			return fmt.Errorf("the start of %s: %w", wt, err)
		}
	}
	for wt, data := range j.Starts {
		digest, err := st.putObject(data)
		if err != nil {
			return err
		}
		if j.StartRefs == nil {
			j.StartRefs = map[string]string{}
		}
		j.StartRefs[wt] = digest
	}
	j.Starts = nil
	j.Staged = true
	return st.sync()
}

// planPull plans a pull of nv into db. It returns what it still needs
// downloaded, if anything; with strict (holding the guard exclusive) it
// also checks that nothing affected is busy and that the result replays.
func (e *Engine) planPull(name string, db *localDB, nv *remoteView, rec *receipt, idx *ownerIndex, touched map[string]bool, dl *pullStage, opts PullOptions, strict bool) (*pullPlan, *pullNeed, error) {
	need := &pullNeed{batches: map[string]string{}, starts: map[string]string{}, blobs: map[string]bool{}}
	ref := &RemoteRefusal{Op: "pull"}
	plan := &pullPlan{appended: map[string]int{}}
	j := &pullJournal{Remote: name, Gen: nv.Gen, Digest: nv.Digest, StartRefs: map[string]string{}, Op: store.NewID(store.PrefixOp)}
	whole := opts.Select.everything()
	if whole {
		// The caller found touched reading PairDB without locks: what is
		// behind the remote in this plan's own read (a log cut since) is
		// touched too.
		var more []string
		for k := range db.behindSet(nv, rec) {
			if !touched[k] {
				more = append(more, k)
			}
		}
		if len(more) > 0 {
			touched = maps.Clone(touched)
			for _, k := range more {
				touched[k] = true
			}
		}
	}
	newRec := rec.clone()
	newRec.setRead(nv.Gen, nv.Digest, whole)
	newRec.Op = j.Op
	j.Receipt = newRec
	settle, err := newSettler(opts)
	if err != nil {
		return nil, nil, err
	}
	// The remote's tombstones come in only as what the pull brings in
	// needs them: the plan revives those in its own copy of the view,
	// and frozen keeps them all (docs/DESIGN.md, "Remote tombstones").
	frozen := nv
	if len(nv.Tombstoned) > 0 {
		nv = nv.clone()
	}
	tombs := map[string]bool{}
	var sp *split
	orig := db // with a split, db becomes its view; alias spans map against this one
	// reachOf is how far this machine's copy of a tombstone holds its
	// frozen history, read once per plan.
	reaches := map[string]int64{}
	reachOf := func(k string) (int64, error) {
		if r, ok := reaches[k]; ok {
			return r, nil
		}
		r, err := e.frozenReach(orig, frozen, k)
		if err != nil {
			return 0, err
		}
		reaches[k] = r
		return r, nil
	}
	// takes says whether the pull brings the remote's tombstone k in:
	// it isn't here, or a tombstone here is a shorter prefix of it. Then
	// it is revived in the plan's view, and planned like any object.
	stays := map[string]bool{} // tombstones the pull leaves as they are here
	takes := func(k string) (bool, error) {
		if tombs[k] {
			return true, nil
		}
		t := frozen.Tombstoned[k]
		if t == nil || stays[k] {
			return false, nil
		}
		_, id, _ := parseObjectKey(k)
		if w := orig.worktrees[id]; w != nil {
			take := false
			if w.Tombstone && len(orig.logs[k]) < len(t.Logs[k]) {
				r, err := reachOf(k)
				if err != nil {
					return false, err
				}
				take = r >= 0 && localPrefix(orig.logs[k], t.Logs[k])
			}
			if !take {
				stays[k] = true
				return false, nil
			}
		}
		tombs[k] = true
		nv.revive(k)
		return true, nil
	}
	// A selection's pull set, closed over its references and, with a
	// split, over what the split requires: whatever joins is treated as
	// selected, and the split planned again, until nothing more joins.
	var pub *publication
	var allowed map[string]bool
	extra := map[string]string{}
	for round := 0; ; round++ {
		if round > 32 {
			return nil, nil, fmt.Errorf("pulling from %s: the selection kept growing", name)
		}
		if !whole {
			if pub, allowed, err = e.selectPull(orig, nv, frozen, takes, rec, idx, dl, need, opts, extra); err != nil {
				return nil, nil, err
			}
			if !need.empty() {
				return nil, need, nil
			}
		}
		if !opts.Fork {
			break
		}
		sref := &RemoteRefusal{Op: "pull"}
		var only map[string]bool
		if pub != nil {
			only = pub.objs
		}
		if sp, err = e.planSplit(orig, nv, rec, strict, sref, only, dl); err != nil {
			return nil, nil, err
		}
		if !sref.empty() {
			return nil, nil, sref
		}
		if sp == nil || pub == nil {
			break
		}
		grew := false
		joins := slices.Concat(slices.Collect(mapsKeys(sp.members)), slices.Collect(mapsKeys(sp.follow)), sp.rewritten)
		for _, k := range slices.Compact(slices.Sorted(slices.Values(joins))) {
			if pub.objs[k] || extra[k] != "" {
				continue
			}
			kind, id, _ := parseObjectKey(k)
			proj := orig.projectOf(id)
			if kind == objWorktree {
				proj = projectOfWorktree(orig, nv, id)
			}
			if kind != objThread && pub.scope != nil && !pub.scope.projects[proj] {
				// Off a restricted remote's list: no selection takes it.
				ref.OutOfScope = append(ref.OutOfScope, fmt.Sprintf("%s (project %s; remote %s takes only %s) ← the split of what the pull brings in", k, proj, pub.scope.remote, strings.Join(pub.scope.list, ", ")))
				continue
			}
			if kind != objThread && !allowed[proj] {
				ref.Crossing = append(ref.Crossing, fmt.Sprintf("%s (project %s) ← the split of what the pull brings in", k, proj))
				continue
			}
			extra[k] = "the split of what the pull brings in"
			grew = true
		}
		// The alias logs of the projects whose worktrees split come too:
		// their spans naming a split worktree's local line move to its
		// fork, which a diverged alias log only gets when it is combined.
		for _, k := range slices.Concat(joins, slices.Collect(mapsKeys(sp.forked))) {
			kind, id, _ := parseObjectKey(k)
			if kind != objWorktree {
				continue
			}
			proj := projectOfWorktree(orig, nv, id)
			pk := projectKey(proj)
			if proj == "" || pub.aliases[proj] || extra[pk] != "" {
				continue
			}
			if pub.scope != nil && !pub.scope.projects[proj] {
				ref.OutOfScope = append(ref.OutOfScope, fmt.Sprintf("%s (its commit aliases; remote %s takes only %s) ← the split of %s", pk, pub.scope.remote, strings.Join(pub.scope.list, ", "), k))
				continue
			}
			if !allowed[proj] {
				ref.Crossing = append(ref.Crossing, fmt.Sprintf("%s (its commit aliases) ← the split of %s", pk, k))
				continue
			}
			extra[pk] = "the commit aliases of " + k + ", which splits"
			grew = true
		}
		if !ref.empty() {
			return nil, nil, ref
		}
		if !grew {
			break
		}
	}
	if sp != nil {
		db, plan.split = sp.db, sp
	}
	if pub != nil {
		plan.included, plan.withheld = pub.inclusions(), pub.withheldList()
		touched = map[string]bool{}
		for k := range pub.objs {
			touched[k] = true
		}
	}

	// Which objects to update or import: those touched, and what they
	// refer to that is missing here.
	const (
		modeUpdate = "update"
		modeImport = "import"
	)
	mode := map[string]string{}
	needed := map[string]bool{}
	var queue []string
	for _, k := range slices.Sorted(mapsKeys(touched)) {
		queue = append(queue, k)
		if pub != nil && !db.has(k) {
			// A selection brings in an object deleted here only for a
			// replay reference, which needs it.
			needed[k] = pub.why[k].from != ""
		}
	}
	// A dropped project comes back, document and alias log, when the
	// remote's alias log for it holds a batch no join here consumed: a
	// whole pull, and a pull of its survivor's aliases, check that
	// (docs/DESIGN.md, "Joining two projects").
	back := map[string]bool{}
	for _, k := range db.returned(nv) {
		_, id, _ := parseObjectKey(k)
		if pub != nil && !pub.aliases[id] {
			continue // a selection takes it as a root of its survivor's
		}
		back[k], needed[k] = true, true
		if !touched[k] {
			queue = append(queue, k)
		}
	}
	if sp != nil {
		queue = append(queue, slices.Sorted(mapsKeys(sp.forked))...)
		queue = append(queue, slices.Sorted(mapsKeys(sp.follow))...)
	}
	// Per log, the batches it gains: staged ones are read one at a time
	// when their records are needed.
	newBatches := map[string][]journalBatch{}
	var tombErr error
	// referTomb follows a reference to the remote's tombstone k at pos:
	// imported when it isn't here, appended to a tombstone here that is
	// a prefix of it, else a copy here must agree with it through pos.
	tombRefused := map[string]bool{}
	referTomb := func(from, k string, pos int64) {
		if tombs[k] || tombRefused[k] {
			return // planned like any object: the selection took it, or an earlier reference
		}
		_, id, _ := parseObjectKey(k)
		if pub != nil {
			// A selection reaches a tombstone only in the projects it
			// allows, whether or not a copy here would serve.
			if p := projectOfWorktree(orig, frozen, id); !allowed[p] {
				tombRefused[k] = true
				if pub.scope != nil {
					ref.OutOfScope = append(ref.OutOfScope, fmt.Sprintf("%s (a tombstone of project %s) ← named by %s", k, p, from))
				} else {
					ref.Crossing = append(ref.Crossing, fmt.Sprintf("%s (a tombstone of project %s) ← named by %s", k, p, from))
				}
				return
			}
		}
		take, err := takes(k)
		if err == nil && take {
			needed[k] = true
			queue = append(queue, k)
			return
		}
		var r int64
		if err == nil {
			r, err = reachOf(k)
		}
		if err != nil {
			if tombErr == nil {
				tombErr = err
			}
			return
		}
		if r < pos {
			what := "a live copy"
			if orig.worktrees[id].Tombstone {
				what = "a tombstone"
			}
			ref.Tombstoned = append(ref.Tombstoned, fmt.Sprintf("%s at %d (named by %s; %s here doesn't hold that history)", k, pos, from, what))
		}
	}
	refer := func(from, k string, pos int64) {
		if k != "" && frozen.isTombstoned(k) {
			referTomb(from, k, pos)
			return
		}
		if k == "" || mode[k] != "" || db.has(k) {
			return
		}
		if _, ok := nv.Docs[k]; !ok {
			ref.Missing = append(ref.Missing, fmt.Sprintf("%s (named by %s)", k, from))
			return
		}
		if !needed[k] {
			needed[k] = true
			queue = append(queue, k)
		}
	}
	// A worktree tombstoned here keeps its own (empty) owner, so the
	// remote's names nothing the pull needs.
	keepsLocalOwner := func(k string) bool {
		kind, id, _ := parseObjectKey(k)
		return kind == objWorktree && mode[k] == modeUpdate && db.worktrees[id] != nil && db.worktrees[id].Tombstone
	}
	// pulledOwner is the owner the worktree k has once pulled, given the
	// remote's document d: the three-way merge's for one updated here
	// (the remote's where a split decides it; an owner conflict can't be
	// settled, so a pull meeting one is refused), else the remote's; ""
	// for a tombstone, which keeps its own.
	pulledOwner := func(k string, d doc) (string, error) {
		if keepsLocalOwner(k) {
			return "", nil
		}
		var w Worktree
		if err := applyPortable(&w, d, worktreeFields); err != nil {
			return "", fmt.Errorf("%w: %s: %v", ErrRemoteChanged, k, err)
		}
		_, id, _ := parseObjectKey(k)
		if mode[k] != modeUpdate || db.worktrees[id] == nil || sp != nil && (sp.forked[k] != "" || sp.follow[k]) {
			return w.Owner, nil
		}
		local, err := db.localDocFor(k, d)
		if err != nil {
			return "", err
		}
		merged, conflicts, _ := merge3(rec.Agreed[k], local, d)
		if slices.Contains(conflicts, "owner") {
			return w.Owner, nil
		}
		var mw Worktree
		if err := applyPortable(&mw, merged, worktreeFields); err != nil {
			return "", fmt.Errorf("%w: %s: %v", ErrRemoteChanged, k, err)
		}
		return mw.Owner, nil
	}
	for len(queue) > 0 {
		k := queue[0]
		queue = queue[1:]
		if mode[k] != "" {
			continue
		}
		kind, id, err := parseObjectKey(k)
		if err != nil {
			return nil, nil, err
		}
		_, onRemote := nv.Docs[k]
		if db.has(k) {
			mode[k] = modeUpdate
		} else {
			if _, agreed := rec.Agreed[k]; agreed && !needed[k] {
				if !slices.Contains(plan.skipped, k) {
					plan.skipped = append(plan.skipped, k)
				}
				continue
			}
			if !onRemote {
				ref.Damaged = append(ref.Damaged, k+" (history without its fields)")
				continue
			}
			mode[k] = modeImport
			plan.skipped = slices.DeleteFunc(plan.skipped, func(s string) bool { return s == k })
		}
		// Logs: a project that comes in by reference brings its
		// document only.
		for _, lk := range logsOf(k) {
			if pub != nil && kind == objProject && !pub.aliases[id] && !back[k] {
				continue
			}
			rem, local := nv.Logs[lk], db.logs[lk]
			if mode[k] == modeImport {
				local = nil
			}
			if batchPrefix(rem, local) {
				continue // the local log has all the remote's, maybe more
			}
			if !localPrefix(local, rem) {
				if kind != objProject || mode[k] != modeUpdate {
					ref.Diverged = append(ref.Diverged, lk)
					continue
				}
				// A diverged alias log combines: the remote's batches,
				// then this machine's under new IDs.
				jl, overlap, err := combineAliases(id, lk, local, rem, dl, need, sp, orig, nv)
				if err != nil {
					return nil, nil, err
				}
				if jl != nil {
					j.Logs = append(j.Logs, *jl)
					plan.appended[lk] = len(jl.Batches)
					newBatches[lk] = jl.Batches
					plan.aliases = append(plan.aliases, overlap...)
				}
				continue
			}
			add := rem[len(local):]
			jl := journalLog{Key: lk, From: len(local)}
			for _, b := range add {
				if !dl.hasObject(b.SHA) {
					need.batches[batchKey(lk, b.ID)] = b.SHA
					continue
				}
				jb := journalBatch{ID: b.ID, SHA: b.SHA}
				jl.Batches = append(jl.Batches, jb)
				newBatches[lk] = append(newBatches[lk], jb)
			}
			if len(jl.Batches) == len(add) {
				j.Logs = append(j.Logs, jl)
				plan.appended[lk] = len(add)
			}
		}
		// The start of an imported worktree.
		if kind == objWorktree && mode[k] == modeImport {
			s, ok := nv.Starts[id]
			switch {
			case !ok:
				ref.Damaged = append(ref.Damaged, k+" (no start)")
			case !dl.hasObject(s):
				need.starts[id] = s
			default:
				j.StartRefs[id] = s
			}
		}
		// What the worktree refers to.
		if kind == objWorktree {
			if d, ok := nv.Docs[k]; ok {
				var w Worktree
				if err := applyPortable(&w, d, worktreeFields); err != nil {
					return nil, nil, fmt.Errorf("%w: %s: %v", ErrRemoteChanged, k, err)
				}
				owner, err := pulledOwner(k, d)
				if err != nil {
					return nil, nil, err
				}
				if owner != "" {
					refer(k, threadKey(owner), 0)
				}
				// A fork origin is new to this machine with the
				// worktree, or when the remote's fields are.
				known := false
				if lw := db.worktrees[id]; mode[k] == modeUpdate && lw != nil && lw.ForkOrigin != nil && w.ForkOrigin != nil {
					known = *lw.ForkOrigin == *w.ForkOrigin
				}
				if w.ForkOrigin != nil && !known {
					refer(k, worktreeKey(w.ForkOrigin.Worktree), w.ForkOrigin.Seq)
				}
				if w.Project != "" {
					if pk := db.refersProject(k, w.Project); pk != "" {
						refer(k, pk, 0)
					}
				}
			}
			srcs, err := stagedSources(dl, newBatches[k])
			if err != nil {
				return nil, nil, fmt.Errorf("%s: %w", k, err)
			}
			for _, s := range srcs {
				if s.Worktree != id {
					refer(k, worktreeKey(s.Worktree), s.Seq)
				}
			}
		}
		// A thread's new events' numbered heads of tombstones.
		if kind == objThread && len(frozen.Tombstoned) > 0 {
			err := dl.eachRecord(newBatches[k], func(raw json.RawMessage) error {
				var ev Event
				if err := json.Unmarshal(raw, &ev); err != nil {
					return fmt.Errorf("%w: %s: %v", ErrRemoteChanged, k, err)
				}
				at := fmt.Sprintf("%s event %d", k, ev.Seq)
				for _, w := range slices.Sorted(mapsKeys(ev.Heads)) {
					if wk := worktreeKey(w); frozen.isTombstoned(wk) {
						refer(at, wk, ev.Heads[w])
					}
				}
				if wk := worktreeKey(ev.Worktree); ev.Worktree != "" && ev.Head != nil && frozen.isTombstoned(wk) {
					refer(at, wk, *ev.Head)
				}
				return nil
			})
			if err != nil {
				return nil, nil, err
			}
		}
	}
	if tombErr != nil {
		return nil, nil, tombErr
	}
	if !ref.empty() {
		return nil, nil, ref
	}
	// Blobs of the new records and starts.
	hashes := map[string]bool{}
	for _, lk := range slices.Sorted(mapsKeys(newBatches)) {
		if kind, _, _ := parseLogKey(lk); kind != objWorktree {
			continue
		}
		for _, b := range newBatches[lk] {
			recs, err := dl.records(b)
			if err != nil {
				return nil, nil, fmt.Errorf("%s: %w", lk, err)
			}
			if err := recordHashes(recs, hashes); err != nil {
				return nil, nil, fmt.Errorf("%w: %s: %v", ErrRemoteChanged, lk, err)
			}
		}
	}
	for _, wt := range slices.Sorted(mapsKeys(j.StartRefs)) {
		st, err := stagedStart(dl, wt, j.StartRefs[wt])
		if err != nil {
			return nil, nil, err
		}
		for _, ent := range st.Manifest {
			entryHashes(&ent, hashes)
		}
	}
	for _, h := range slices.Sorted(mapsKeys(hashes)) {
		if dl.hasBlob(h) {
			plan.blobs = append(plan.blobs, h)
			continue
		}
		ok, err := e.s.HasBlob(h)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			need.blobs[h] = true
		} else {
			plan.kept = append(plan.kept, h)
		}
	}
	if !need.empty() {
		return nil, need, nil
	}

	// Documents.
	for _, k := range slices.Sorted(mapsKeys(mode)) {
		kind, id, _ := parseObjectKey(k)
		rem, onRemote := nv.Docs[k]
		if mode[k] == modeImport {
			out, err := newObject(kind, id, rem, e.now())
			if err == nil && tombs[k] {
				out, err = asTombstone(out)
			}
			if err != nil {
				ref.Damaged = append(ref.Damaged, fmt.Sprintf("%s (%v)", k, err))
				continue
			}
			newRec.Agreed[k] = rem
			j.Docs = append(j.Docs, journalDoc{Key: k, Doc: out})
			plan.imported = append(plan.imported, k)
			continue
		}
		if !onRemote {
			continue // only here: push material
		}
		if sp != nil && sp.forked[k] != "" {
			// A member takes the remote's fields; its fork has its own.
			newRec.Agreed[k] = rem
			out, err := sp.memberDoc(db, k, rem)
			if err != nil {
				return nil, nil, err
			}
			j.Docs = append(j.Docs, journalDoc{Key: k, Doc: out})
			plan.docs = append(plan.docs, k)
			continue
		}
		local, err := db.localDocFor(k, rem)
		if err != nil {
			return nil, nil, err
		}
		merged, conflicts, agreed := merge3(rec.Agreed[k], local, rem)
		if sp != nil && sp.follow[k] {
			// A follower's owner is the remote's: it goes with the
			// remote's line of its thread. Its other fields merge.
			merged["owner"], agreed["owner"] = rem["owner"], rem["owner"]
			conflicts = slices.DeleteFunc(conflicts, func(f string) bool { return f == "owner" })
		}
		for _, f := range conflicts {
			switch side, err := settle.side(k, f); {
			case err != nil:
				ref.Conflicts = append(ref.Conflicts, fmt.Sprintf("%s.%s (%v)", k, f, err))
			case side == "":
				ref.Conflicts = append(ref.Conflicts, k+"."+f)
			default:
				// Either way the remote's value is the agreed one:
				// ours is then a change this machine made since.
				if !isNull(rem[f]) {
					agreed[f] = rem[f]
				} else {
					delete(agreed, f)
				}
				if side == sideTheirs {
					if !isNull(rem[f]) {
						merged[f] = rem[f]
					} else {
						delete(merged, f)
					}
				}
				plan.settled = append(plan.settled, k+"."+f+"="+side)
			}
		}
		newRec.Agreed[k] = agreed
		if kind == objProject {
			// A project's fields don't change here, but for an identity
			// it lacks, published since it was pulled, which derives
			// its ID: it takes that.
			if db.lacksIdentity(id, merged) {
				q := *db.projects[id]
				q.Identity = docString(merged, "identity")
				out, err := json.Marshal(&q)
				if err != nil {
					return nil, nil, err
				}
				j.Docs = append(j.Docs, journalDoc{Key: k, Doc: out})
				plan.docs = append(plan.docs, k)
			}
			continue
		}
		if docEqual(merged, local) {
			continue
		}
		out, err := db.updatedObject(k, merged)
		if err != nil {
			return nil, nil, err
		}
		j.Docs = append(j.Docs, journalDoc{Key: k, Doc: out})
		plan.docs = append(plan.docs, k)
	}
	if err := settle.unused(); err != nil {
		// A refusal says why first: a spec it made unused (one that names
		// an owner conflict, say, which only a split settles) is no news.
		if !ref.empty() {
			return nil, nil, ref
		}
		return nil, nil, err
	}
	if sp != nil {
		if err := sp.addTo(j, plan); err != nil {
			return nil, nil, err
		}
	}
	// Imported objects' documents go last, projects first, as a create
	// publishes them.
	slices.SortStableFunc(j.Docs, func(a, b journalDoc) int {
		rank := func(k string) int {
			if mode[k] != modeImport {
				return 0
			}
			switch k[0] {
			case 'p':
				return 1
			case 't':
				return 2
			}
			return 3
		}
		return rank(a.Key) - rank(b.Key)
	})

	// What the result holds must replay and refer to what exists.
	var countErr error
	count := func(wk string) int64 {
		n := recordCount(db.logs[wk])
		if mode[wk] == modeImport {
			n = 0
		}
		c, err := dl.count(newBatches[wk])
		if err != nil && countErr == nil {
			countErr = fmt.Errorf("%s: %w", wk, err)
		}
		return n + c
	}
	exists := func(k string) bool { return mode[k] != "" || db.has(k) }
	for _, k := range slices.Sorted(mapsKeys(mode)) {
		kind, id, _ := parseObjectKey(k)
		if kind == objThread {
			if err := checkEventSeqs(db.logs[k], mode[k] == modeImport, dl, newBatches[k]); err != nil {
				if errors.Is(err, errUnstaged) {
					return nil, nil, fmt.Errorf("%s: %w", k, err)
				}
				ref.Damaged = append(ref.Damaged, fmt.Sprintf("%s (%v)", k, err))
			}
			continue
		}
		if kind != objWorktree {
			continue
		}
		if d, ok := nv.Docs[k]; ok {
			var w Worktree
			if err := applyPortable(&w, d, worktreeFields); err != nil {
				return nil, nil, err
			}
			if w.ForkOrigin != nil && (!exists(worktreeKey(w.ForkOrigin.Worktree)) || count(worktreeKey(w.ForkOrigin.Worktree)) < w.ForkOrigin.Seq) {
				ref.Missing = append(ref.Missing, fmt.Sprintf("%s at %d (the fork origin of %s)", w.ForkOrigin.Worktree, w.ForkOrigin.Seq, id))
			}
			owner, err := pulledOwner(k, d)
			if err != nil {
				return nil, nil, err
			}
			if owner != "" && !exists(threadKey(owner)) {
				ref.Missing = append(ref.Missing, fmt.Sprintf("%s (the owner of %s)", owner, id))
			}
			// A worktree here that a join moved keeps its project, whatever
			// the remote's document still says.
			if w.Project != "" {
				if pk := db.refersProject(k, w.Project); pk != "" && !exists(pk) {
					ref.Missing = append(ref.Missing, fmt.Sprintf("%s (the project of %s)", w.Project, id))
				}
			}
		}
		srcs, err := stagedSources(dl, newBatches[k])
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", k, err)
		}
		for _, s := range srcs {
			sk := worktreeKey(s.Worktree)
			if s.Worktree == id {
				continue
			}
			if !exists(sk) || count(sk) < s.Seq {
				ref.Missing = append(ref.Missing, fmt.Sprintf("%s at %d (a source of %s)", s.Worktree, s.Seq, id))
			}
		}
		if len(newBatches[k]) > 0 && strict {
			var st *State
			if mode[k] == modeImport {
				start, err := stagedStart(dl, id, j.StartRefs[id])
				if err != nil {
					return nil, nil, err
				}
				st = &State{Manifest: start.Manifest}
			} else if sp != nil && sp.forked[k] != "" {
				// A member's remote batches follow its prefix.
				if st, err = e.StateAt(id, sp.pseq[k]); err != nil {
					return nil, nil, err
				}
			} else {
				st, err = e.PeekHead(id)
				if err != nil {
					return nil, nil, err
				}
			}
			// One batch at a time; the first record that doesn't apply
			// stops the replay.
			errReplay := errors.New("replay")
			err := dl.eachRecord(newBatches[k], func(raw json.RawMessage) error {
				if err := st.apply(raw); err != nil {
					ref.Damaged = append(ref.Damaged, fmt.Sprintf("%s (%v)", k, err))
					return errReplay
				}
				return nil
			})
			if err != nil && !errors.Is(err, errReplay) {
				return nil, nil, fmt.Errorf("%s: %w", k, err)
			}
		}
	}
	if countErr != nil {
		return nil, nil, countErr
	}
	if strict {
		if err := e.checkPullBusy(db, nv, j, ref); err != nil {
			return nil, nil, err
		}
	}
	if !ref.empty() {
		return nil, nil, ref
	}
	if pub != nil {
		if err := checkAllowed(j, orig, nv, allowed, pub.scope); err != nil {
			return nil, nil, err
		}
	}
	plan.journal = j
	slices.Sort(plan.skipped)
	return plan, need, nil
}

// localPrefix reports whether the local batches a are a prefix of the
// remote's b.
func localPrefix(a []localBatch, b []viewBatch) bool {
	if len(a) > len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].SHA != b[i].SHA {
			return false
		}
	}
	return true
}

// recordSources returns the other states a worktree log's records refer
// to: merge sources and bases, and the sources of edits.
func recordSources(records []json.RawMessage) ([]StateRef, error) {
	var out []StateRef
	for _, raw := range records {
		var r struct {
			Kind string     `json:"kind"`
			Src  *StateRef  `json:"src"`
			Base *MergeBase `json:"base"`
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, err
		}
		if r.Src != nil {
			out = append(out, *r.Src)
		}
		if r.Base != nil && r.Base.State != nil {
			out = append(out, *r.Base.State)
		}
	}
	return out, nil
}

// checkEventSeqs checks that a thread's new events, the batches bs,
// continue its numbering.
func checkEventSeqs(local []localBatch, imported bool, dl *pullStage, bs []journalBatch) error {
	var n int64
	if !imported {
		n = recordCount(local)
	}
	return dl.eachRecord(bs, func(raw json.RawMessage) error {
		var ev struct {
			Seq int64 `json:"seq"`
		}
		if err := json.Unmarshal(raw, &ev); err != nil {
			return err
		}
		if ev.Seq != n+1 {
			return fmt.Errorf("event %d follows event %d", ev.Seq, n)
		}
		n = ev.Seq
		return nil
	})
}

// stagedSources returns recordSources of the batches bs, read one at a
// time.
func stagedSources(dl *pullStage, bs []journalBatch) ([]StateRef, error) {
	var out []StateRef
	for _, b := range bs {
		recs, err := dl.records(b)
		if err != nil {
			return nil, err
		}
		srcs, err := recordSources(recs)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrRemoteChanged, err)
		}
		out = append(out, srcs...)
	}
	return out, nil
}

// stagedStart reads and decodes worktree wt's staged start object.
func stagedStart(dl *pullStage, wt, digest string) (*Start, error) {
	data, err := dl.start(digest)
	if err != nil {
		return nil, fmt.Errorf("the start of %s: %w", wt, err)
	}
	var st Start
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("%w: the start of %s: %v", ErrRemoteChanged, wt, err)
	}
	if st.Manifest == nil {
		st.Manifest = Manifest{}
	}
	return &st, nil
}

// newObject returns the document of an object new to this machine.
func newObject(kind, id string, d doc, now time.Time) (json.RawMessage, error) {
	var v any
	switch kind {
	case objWorktree:
		w := &Worktree{}
		if err := applyPortable(w, d, worktreeFields); err != nil {
			return nil, err
		}
		w.ID = id
		v = w
	case objThread:
		t := &Thread{}
		if err := applyPortable(t, d, threadFields); err != nil {
			return nil, err
		}
		t.ID = id
		v = t
	default:
		p := &Project{}
		if err := applyPortable(p, d, projectFields); err != nil {
			return nil, err
		}
		p.ID, p.Created = id, now
		if p.Identity != "" && ProjectID(p.IdentityKind, p.Identity) != id {
			return nil, fmt.Errorf("its identity doesn't give its ID")
		}
		v = p
	}
	return json.Marshal(v)
}

// updatedObject returns a local object's document with its portable
// fields set to d. A tombstoned worktree keeps its own owner.
func (db *localDB) updatedObject(k string, d doc) (json.RawMessage, error) {
	kind, id, _ := parseObjectKey(k)
	switch kind {
	case objWorktree:
		w := *db.worktrees[id]
		owner, tomb := w.Owner, w.Tombstone
		if err := applyPortable(&w, d, worktreeFields); err != nil {
			return nil, err
		}
		if tomb {
			w.Owner = owner
		}
		db.keptProject(id, &w)
		return json.Marshal(&w)
	case objThread:
		t := *db.threads[id]
		if err := applyPortable(&t, d, threadFields); err != nil {
			return nil, err
		}
		return json.Marshal(&t)
	}
	return nil, fmt.Errorf("%s: a project's fields don't change", k)
}

// checkPullBusy adds to ref what the pull would change under a running
// tool, a live session or an unfinished operation.
// threadBusy says what keeps the thread id busy for a pull or an
// applied delete: an open turn, a tool window, a running subagent, a
// capture in progress or a tool that may still be writing (turn.json's
// contents: one holding only settled calls or stopped subagents isn't
// busy), or an unfinished revert, delete or rename.
func (e *Engine) threadBusy(id string) ([]string, error) {
	var out []string
	t, err := e.Turn(id)
	if err != nil {
		return nil, err
	}
	running := false
	for _, sa := range t.Subagents {
		running = running || sa.Running()
	}
	if t.Open != nil || len(t.Windows) > 0 || t.Closing != nil || len(t.Suspects) > 0 || running {
		out = append(out, "an open turn or tool")
	}
	for _, f := range []string{RevertFile, DeleteFile, RenameFile} {
		p, err := e.threadPath(id, f)
		if err != nil {
			return nil, err
		}
		if _, err := os.Lstat(p); err == nil {
			out = append(out, "an unfinished "+strings.TrimSuffix(f, ".json"))
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	return out, nil
}

func (e *Engine) checkPullBusy(db *localDB, nv *remoteView, j *pullJournal, ref *RemoteRefusal) error {
	changedWT := map[string]bool{}
	threads := map[string]bool{}
	for _, jl := range j.Logs {
		kind, id, _ := parseLogKey(jl.Key)
		switch kind {
		case objWorktree:
			changedWT[id] = true
		case objThread:
			threads[id] = true
		}
	}
	for _, d := range j.Docs {
		kind, id, _ := parseObjectKey(d.Key)
		switch kind {
		case objWorktree:
			changedWT[id] = true
		case objThread:
			threads[id] = true
		}
	}
	for id := range changedWT {
		if w := db.worktrees[id]; w != nil {
			if w.Owner != "" {
				threads[w.Owner] = true
			}
			if w.PendingEvent != nil || w.Handover != nil {
				ref.Busy = append(ref.Busy, id+" (a pending owner event)")
			}
			if w.ReservedBy != "" {
				ref.Busy = append(ref.Busy, id+" (reserved by a revert)")
			}
			cos, err := e.Checkouts(w)
			if err != nil {
				return err
			}
			for _, c := range cos {
				if c.Pending != nil {
					ref.Busy = append(ref.Busy, fmt.Sprintf("%s (checkout %s has an unfinished sync)", id, c.ID))
				}
			}
		}
		if d, ok := nv.Docs[worktreeKey(id)]; ok {
			var w Worktree
			if err := applyPortable(&w, d, worktreeFields); err == nil && w.Owner != "" {
				threads[w.Owner] = true
			}
		}
	}
	for _, id := range slices.Sorted(mapsKeys(threads)) {
		t := db.threads[id]
		if t == nil {
			continue
		}
		busy, err := e.threadBusy(id)
		if err != nil {
			return err
		}
		for _, what := range busy {
			ref.Busy = append(ref.Busy, fmt.Sprintf("%s (%s)", id, what))
		}
		sessions, err := e.ThreadSessions(id)
		if err != nil {
			return err
		}
		for i := range sessions {
			st, err := e.LeaseState(&sessions[i], t)
			if err != nil {
				return err
			}
			if st == LeaseLive {
				ref.Busy = append(ref.Busy, fmt.Sprintf("%s (session %s is live)", id, sessions[i].ID))
			}
		}
	}
	// Guest windows and joined guest checkouts of changed worktrees.
	for _, id := range slices.Sorted(mapsKeys(db.threads)) {
		turn, err := e.Turn(id)
		if err != nil {
			return err
		}
		for _, w := range turn.Windows {
			for _, g := range w.Guests {
				if changedWT[g.Worktree] {
					ref.Busy = append(ref.Busy, fmt.Sprintf("%s (a tool of %s works in it)", g.Worktree, id))
				}
			}
		}
	}
	sessions, err := e.Sessions()
	if err != nil {
		return err
	}
	for i := range sessions {
		s := &sessions[i]
		if s.Lease == nil {
			continue
		}
		joined := s.JoinedGuests()
		if len(joined) == 0 {
			continue
		}
		// A revoked or unbound session's joins hold nothing.
		th, err := e.sessionThread(s)
		if err != nil {
			return err
		}
		st, err := e.LeaseState(s, th)
		if err != nil {
			return err
		}
		for _, g := range joined {
			if st == LeaseLive && changedWT[g.Worktree] {
				ref.Busy = append(ref.Busy, fmt.Sprintf("%s (session %s joined it)", g.Worktree, s.ID))
			}
		}
	}
	return nil
}

// asTombstone marks a new worktree's document as a tombstone: what a
// pull imports of a worktree the remote keeps only as one.
func asTombstone(raw json.RawMessage) (json.RawMessage, error) {
	var w Worktree
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, err
	}
	w.Tombstone, w.Owner = true, ""
	return json.Marshal(&w)
}

// withinList keeps, on a remote restricted to some projects, only the
// projects of set its list allows (a selection's projects count within
// the list); all, or an unrestricted remote, keeps set as it is.
func withinList(db *localDB, c *RemoteConfig, set map[string]bool, all bool) {
	if len(c.Projects) == 0 || all {
		return
	}
	list := map[string]bool{}
	for _, p := range c.Projects {
		list[p], list[db.projectOf(p)] = true, true
	}
	for p := range set {
		if !list[p] && !list[db.projectOf(p)] {
			delete(set, p)
		}
	}
}
