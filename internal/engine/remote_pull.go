package engine

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sync"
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
}

// PullResult is what a pull brought in (or, with DryRun, would).
type PullResult struct {
	Remote    string `json:"remote"`
	Gen       int64  `json:"gen"`
	UpToDate  bool   `json:"up_to_date,omitempty"`
	DryRun    bool   `json:"dry_run,omitempty"`
	Recovered string `json:"recovered,omitempty"` // the remote of an interrupted pull it finished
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
	// Included lists a selection's objects and what brought each in
	// (none for a whole pull).
	Included []PushInclusion `json:"included,omitempty"`
	// Held is how long the pull held the blob guard exclusive.
	Held time.Duration `json:"held_ns,omitempty"`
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
// pull needs to finish, without the remote.
type pullJournal struct {
	Remote  string            `json:"remote"`
	Gen     int64             `json:"gen"`
	Digest  string            `json:"digest"`
	Starts  map[string][]byte `json:"starts,omitempty"`
	Logs    []journalLog      `json:"logs,omitempty"`
	Docs    []journalDoc      `json:"docs,omitempty"`
	Receipt *receipt          `json:"receipt"`
	// Op names this pull: a split may not move the generation.
	Op string `json:"op,omitempty"`
	// Forks and Moves are a split's (docs/DESIGN.md, "Divergence").
	Forks []journalFork `json:"forks,omitempty"`
	Moves *journalMoves `json:"moves,omitempty"`
	// Auto says an automatic pull wrote it: whatever meets it while
	// taking its locks holding no other finishes it (see
	// Engine.recoverAutoPull).
	Auto bool `json:"auto,omitempty"`
}

type journalLog struct {
	Key  string `json:"key"`
	From int    `json:"from"`
	// Cut are the batches after From a split cuts first: this machine's
	// line, held by a fork, or rewritten.
	Cut     []viewBatch    `json:"cut,omitempty"`
	Batches []journalBatch `json:"batches"`
}

type journalBatch struct {
	ID      string            `json:"id"`
	SHA     string            `json:"sha256"`
	Records []json.RawMessage `json:"records"`
}

type journalDoc struct {
	Key string          `json:"key"`
	Doc json.RawMessage `json:"doc"`
}

// downloads holds what a pull fetched, verified.
type downloads struct {
	batches map[string][]json.RawMessage // by batch object key
	starts  map[string][]byte            // by worktree
	blobs   map[string][]byte            // by hash
}

// pullNeed is what a plan needs that isn't downloaded yet.
type pullNeed struct {
	batches map[string]string // batch object key → digest
	starts  map[string]string // worktree → digest
	blobs   map[string]bool
}

// has reports whether dl holds everything n names.
func (dl *downloads) has(n *pullNeed) bool {
	for k := range n.batches {
		if _, ok := dl.batches[k]; !ok {
			return false
		}
	}
	for k := range n.starts {
		if _, ok := dl.starts[k]; !ok {
			return false
		}
	}
	for k := range n.blobs {
		if _, ok := dl.blobs[k]; !ok {
			return false
		}
	}
	return true
}

func (n *pullNeed) empty() bool {
	return len(n.batches)+len(n.starts)+len(n.blobs) == 0
}

// pullPlan is a planned pull.
type pullPlan struct {
	journal  *pullJournal
	blobs    []string // downloaded blobs to store
	kept     []string // blobs already here, made durable with them
	appended map[string]int
	imported []string
	docs     []string
	skipped  []string
	split    *split
	settled  []string
	aliases  []AliasOverlap
	included []PushInclusion
}

// nothing reports whether the plan writes nothing: no log, document,
// start or split, and the same agreed fields as rec.
func (p *pullPlan) nothing(rec *receipt) bool {
	j := p.journal
	if len(j.Logs)+len(j.Docs)+len(j.Starts)+len(j.Forks) > 0 || j.Moves != nil || len(p.blobs) > 0 {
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
	if read, _ := rec.readTo(); read != nv.Gen || (whole && rec.Gen != nv.Gen) {
		j, err := e.readJournal()
		if err != nil {
			return err
		}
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
	return nil
}

// RemotePull brings in every generation of the remote named name after
// the receipt's: see docs/DESIGN.md, "Pull". An interrupted pull from any
// remote is finished first.
func (e *Engine) RemotePull(ctx context.Context, name string, opts PullOptions) (*PullResult, error) {
	res := &PullResult{Remote: name, DryRun: opts.DryRun}
	if _, err := newSettler(opts); err != nil {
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
		recovered, err := e.recoverPull(ctx)
		if err != nil {
			return nil, err
		}
		res.Recovered = recovered
	}
	_, r, unlock, err := e.autoSession(ctx, name, opts.Auto)
	if err != nil {
		return nil, err
	}
	defer unlock()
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

	dl := &downloads{batches: map[string][]json.RawMessage{}, starts: map[string][]byte{}, blobs: map[string][]byte{}}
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
		for {
			db, err := e.readLocal()
			if err != nil {
				return nil, err
			}
			plan, need, err := e.planPull(name, db, nv, rec, idx, touched, dl, opts, false)
			if err != nil {
				return nil, err
			}
			if need.empty() {
				if !whole && plan.nothing(rec) {
					res.UpToDate, res.Included = true, plan.included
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
			if err := download(ctx, r, need, dl, opts.Jobs); err != nil {
				return nil, err
			}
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
func (e *Engine) pullHeld(ctx context.Context, ex *store.Locks, name string, nv *remoteView, rec *receipt, idx *ownerIndex, touched map[string]bool, dl *downloads, opts PullOptions, res *PullResult) (bool, error) {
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
	res.Included = plan.included
	plan.journal.Auto = opts.Auto != nil
	res.Appended, res.Imported, res.Docs, res.Skipped, res.Blobs = plan.appended, plan.imported, plan.docs, plan.skipped, len(plan.blobs)
	res.Settled, res.Aliases = plan.settled, plan.aliases
	if sp := plan.split; sp != nil {
		res.Forked, res.Rewritten, res.Moved = sp.result, sp.rewritten, sp.moved
	}
	if opts.DryRun {
		return true, nil
	}
	// Store the blobs before the journal names records that need them.
	blobs := e.s.NewBlobBatch(ex)
	for _, h := range plan.blobs {
		if _, err := blobs.Put(dl.blobs[h]); err != nil {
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

// recoverPull finishes an interrupted pull from its journal, and returns
// the remote it was from ("" if there was none).
func (e *Engine) recoverPull(ctx context.Context) (string, error) {
	for {
		j, err := e.readJournal()
		if err != nil || j == nil {
			return "", err
		}
		done, err := e.recoverPullFrom(ctx, j.Remote, false)
		if err != nil || done {
			return j.Remote, err
		}
		// The journal named another remote by the time the locks were
		// held: start again with its lock.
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
	if read, digest := rec.readTo(); read > j.Gen || (read == j.Gen && digest == j.Digest && (j.Op == "" || rec.Op == j.Op)) {
		// The receipt's rename must be durable before the journal goes.
		dir, err := e.s.RemoteDir(name)
		if err != nil {
			return false, err
		}
		if err := store.SyncDir(dir); err != nil {
			return false, err
		}
		return true, e.s.RemoveFile(e.s.PullPendingPath())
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
	for wt := range j.Starts {
		keys = append(keys, store.WorktreeLock(wt))
	}
	keys = append(keys, splitLocks(j)...)
	held, err := e.s.Lock(ctx, keys...)
	if err != nil {
		return err
	}
	defer held.Release()
	for _, wt := range slices.Sorted(mapsKeys(j.Starts)) {
		p, err := e.worktreePath(wt, StartFile)
		if err != nil {
			return err
		}
		if have, err := os.ReadFile(p); err == nil && bytes.Equal(have, j.Starts[wt]) {
			continue
		}
		if err := e.s.WriteFile(p, j.Starts[wt], 0o644); err != nil {
			return err
		}
	}
	if err := e.applySplit(held, j); err != nil {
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
		if err := e.completeLog(held, log, jl); err != nil {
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
	return e.s.RemoveFile(e.s.PullPendingPath())
}

// download fetches what need names into dl, jobs objects at once,
// verifying each digest and blob hash.
func download(ctx context.Context, r remote.Remote, need *pullNeed, dl *downloads, jobs int) error {
	type object struct {
		kind byte // 'b' batch, 's' start, 'o' blob
		key  string
	}
	var objs []object
	for _, k := range slices.Sorted(mapsKeys(need.batches)) {
		objs = append(objs, object{'b', k})
	}
	for _, wt := range slices.Sorted(mapsKeys(need.starts)) {
		objs = append(objs, object{'s', wt})
	}
	for _, h := range slices.Sorted(mapsKeys(need.blobs)) {
		objs = append(objs, object{'o', h})
	}
	var mu sync.Mutex
	return transfer(ctx, jobs, objs, func(ctx context.Context, o object) error {
		switch o.kind {
		case 'b':
			data, err := remote.ReadAll(ctx, r, o.key)
			if err != nil {
				return fmt.Errorf("reading %s: %w", o.key, err)
			}
			if sha(data) != need.batches[o.key] {
				return fmt.Errorf("%w: %s doesn't match its digest", ErrRemoteChanged, o.key)
			}
			recs, err := parseBatchObject(data, path.Base(o.key))
			if err != nil {
				return fmt.Errorf("%w: %s: %v", ErrRemoteChanged, o.key, err)
			}
			mu.Lock()
			dl.batches[o.key] = recs
			mu.Unlock()
		case 's':
			data, err := remote.ReadAll(ctx, r, startKey(o.key))
			if err != nil {
				return fmt.Errorf("reading the start of %s: %w", o.key, err)
			}
			if sha(data) != need.starts[o.key] {
				return fmt.Errorf("%w: the start of %s doesn't match its digest", ErrRemoteChanged, o.key)
			}
			mu.Lock()
			dl.starts[o.key] = data
			mu.Unlock()
		default:
			rc, err := r.Get(ctx, blobKey(o.key))
			if err != nil {
				return fmt.Errorf("reading blob %s: %w", o.key, err)
			}
			zr, err := zlib.NewReader(rc)
			var data []byte
			if err == nil {
				data, err = io.ReadAll(zr)
			}
			rc.Close()
			if err != nil && ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				return fmt.Errorf("%w: blob %s is damaged (%v)", ErrRemoteChanged, o.key, err)
			}
			if store.HashBytes(data) != o.key {
				return fmt.Errorf("%w: blob %s is damaged", ErrRemoteChanged, o.key)
			}
			mu.Lock()
			dl.blobs[o.key] = data
			mu.Unlock()
		}
		return nil
	})
}

// planPull plans a pull of nv into db. It returns what it still needs
// downloaded, if anything; with strict (holding the guard exclusive) it
// also checks that nothing affected is busy and that the result replays.
func (e *Engine) planPull(name string, db *localDB, nv *remoteView, rec *receipt, idx *ownerIndex, touched map[string]bool, dl *downloads, opts PullOptions, strict bool) (*pullPlan, *pullNeed, error) {
	need := &pullNeed{batches: map[string]string{}, starts: map[string]string{}, blobs: map[string]bool{}}
	ref := &RemoteRefusal{Op: "pull"}
	plan := &pullPlan{appended: map[string]int{}}
	j := &pullJournal{Remote: name, Gen: nv.Gen, Digest: nv.Digest, Starts: map[string][]byte{}, Op: store.NewID(store.PrefixOp)}
	whole := opts.Select.everything()
	newRec := rec.clone()
	newRec.setRead(nv.Gen, nv.Digest, whole)
	newRec.Op = j.Op
	j.Receipt = newRec
	settle, err := newSettler(opts)
	if err != nil {
		return nil, nil, err
	}
	var sp *split
	orig := db // with a split, db becomes its view; alias spans map against this one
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
			if pub, allowed, err = e.selectPull(orig, nv, rec, idx, dl, need, opts.Select, opts.Allow, extra); err != nil {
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
		if sp, err = e.planSplit(orig, nv, rec, strict, sref, only); err != nil {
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
			proj := id
			if kind == objWorktree {
				proj = projectOfWorktree(orig, nv, id)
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
		plan.included = pub.inclusions()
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
	if sp != nil {
		queue = append(queue, slices.Sorted(mapsKeys(sp.forked))...)
		queue = append(queue, slices.Sorted(mapsKeys(sp.follow))...)
	}
	newRecords := map[string][]json.RawMessage{} // per log, the records it gains
	refer := func(from, k string) {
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
			if pub != nil && kind == objProject && !pub.aliases[id] {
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
				jl, recs, overlap, err := combineAliases(id, lk, local, rem, dl, need, sp, orig, nv)
				if err != nil {
					return nil, nil, err
				}
				if jl != nil {
					j.Logs = append(j.Logs, *jl)
					plan.appended[lk] = len(jl.Batches)
					newRecords[lk] = recs
					plan.aliases = append(plan.aliases, overlap...)
				}
				continue
			}
			add := rem[len(local):]
			jl := journalLog{Key: lk, From: len(local)}
			for _, b := range add {
				bk := batchKey(lk, b.ID)
				recs, ok := dl.batches[bk]
				if !ok {
					need.batches[bk] = b.SHA
					continue
				}
				jl.Batches = append(jl.Batches, journalBatch{ID: b.ID, SHA: b.SHA, Records: recs})
				newRecords[lk] = append(newRecords[lk], recs...)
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
			case dl.starts[id] == nil:
				need.starts[id] = s
			default:
				j.Starts[id] = dl.starts[id]
			}
		}
		// What the worktree refers to.
		if kind == objWorktree {
			if d, ok := nv.Docs[k]; ok {
				var w Worktree
				if err := applyPortable(&w, d, worktreeFields); err != nil {
					return nil, nil, fmt.Errorf("%w: %s: %v", ErrRemoteChanged, k, err)
				}
				if w.Owner != "" && !keepsLocalOwner(k) {
					refer(k, threadKey(w.Owner))
				}
				if w.ForkOrigin != nil {
					refer(k, worktreeKey(w.ForkOrigin.Worktree))
				}
				if w.Project != "" {
					refer(k, projectKey(w.Project))
				}
			}
			srcs, err := recordSources(newRecords[k])
			if err != nil {
				return nil, nil, fmt.Errorf("%w: %s: %v", ErrRemoteChanged, k, err)
			}
			for _, s := range srcs {
				refer(k, worktreeKey(s.Worktree))
			}
		}
	}
	if !ref.empty() {
		return nil, nil, ref
	}
	// Blobs of the new records and starts.
	hashes := map[string]bool{}
	for lk, recs := range newRecords {
		if kind, _, _ := parseLogKey(lk); kind == objWorktree {
			if err := recordHashes(recs, hashes); err != nil {
				return nil, nil, fmt.Errorf("%w: %s: %v", ErrRemoteChanged, lk, err)
			}
		}
	}
	starts := map[string]*Start{}
	for wt, data := range j.Starts {
		var st Start
		if err := json.Unmarshal(data, &st); err != nil {
			return nil, nil, fmt.Errorf("%w: the start of %s: %v", ErrRemoteChanged, wt, err)
		}
		if st.Manifest == nil {
			st.Manifest = Manifest{}
		}
		starts[wt] = &st
		for _, ent := range st.Manifest {
			entryHashes(&ent, hashes)
		}
	}
	for _, h := range slices.Sorted(mapsKeys(hashes)) {
		if _, ok := dl.blobs[h]; ok {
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
		if docEqual(merged, local) || kind == objProject {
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
	count := func(wk string) int64 {
		var n int64
		for _, b := range db.logs[wk] {
			n += int64(len(b.Records))
		}
		if mode[wk] == modeImport {
			n = 0
		}
		return n + int64(len(newRecords[wk]))
	}
	exists := func(k string) bool { return mode[k] != "" || db.has(k) }
	for _, k := range slices.Sorted(mapsKeys(mode)) {
		kind, id, _ := parseObjectKey(k)
		if kind == objThread {
			if err := checkEventSeqs(db.logs[k], mode[k] == modeImport, newRecords[k]); err != nil {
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
			if w.Owner != "" && !keepsLocalOwner(k) && !exists(threadKey(w.Owner)) {
				ref.Missing = append(ref.Missing, fmt.Sprintf("%s (the owner of %s)", w.Owner, id))
			}
			if w.Project != "" && !exists(projectKey(w.Project)) {
				ref.Missing = append(ref.Missing, fmt.Sprintf("%s (the project of %s)", w.Project, id))
			}
		}
		srcs, err := recordSources(newRecords[k])
		if err != nil {
			return nil, nil, err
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
		if len(newRecords[k]) > 0 && strict {
			var st *State
			if mode[k] == modeImport {
				st = &State{Manifest: starts[id].Manifest}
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
			for _, raw := range newRecords[k] {
				if err := st.apply(raw); err != nil {
					ref.Damaged = append(ref.Damaged, fmt.Sprintf("%s (%v)", k, err))
					break
				}
			}
		}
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
		if err := checkAllowed(j, orig, nv, allowed); err != nil {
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

// checkEventSeqs checks that a thread's new events continue its
// numbering.
func checkEventSeqs(local []localBatch, imported bool, recs []json.RawMessage) error {
	var n int64
	if !imported {
		for _, b := range local {
			n += int64(len(b.Records))
		}
	}
	for _, raw := range recs {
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
	}
	return nil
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
		for _, f := range []string{TurnFile, RevertFile, DeleteFile, RenameFile} {
			p, err := e.threadPath(id, f)
			if err != nil {
				return err
			}
			if _, err := os.Lstat(p); err == nil {
				what := "an open turn or tool"
				if f != TurnFile {
					what = "an unfinished " + f
				}
				ref.Busy = append(ref.Busy, fmt.Sprintf("%s (%s)", id, what))
			}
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
		live, err := e.leaseLive(s.Lease)
		if err != nil {
			return err
		}
		for _, g := range joined {
			if live && changedWT[g.Worktree] {
				ref.Busy = append(ref.Busy, fmt.Sprintf("%s (session %s joined it)", g.Worktree, s.ID))
			}
		}
	}
	return nil
}
