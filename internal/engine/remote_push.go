package engine

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/store"
)

// PushOptions are RemotePush's options.
type PushOptions struct {
	// DryRun computes what would be published and uploads nothing.
	DryRun bool
	// Select chooses what to publish; its zero value publishes
	// everything.
	Select PushSelection
	// Jobs is how many objects to upload at once (0: DefaultRemoteJobs).
	Jobs int
	// Auto, if set, makes this an automatic push: see AutoConsent.
	Auto *AutoConsent
}

// PushResult is what a push published (or, with DryRun, would).
type PushResult struct {
	Remote   string `json:"remote"`
	Gen      int64  `json:"gen"`
	UpToDate bool   `json:"up_to_date,omitempty"`
	DryRun   bool   `json:"dry_run,omitempty"`
	// Logs counts the batches published per log.
	Logs map[string]int `json:"logs,omitempty"`
	// Docs are the objects whose portable fields were published.
	Docs []string `json:"docs,omitempty"`
	// Blobs counts the blobs uploaded; Present those the remote had.
	Blobs   int `json:"blobs"`
	Present int `json:"present"`
	// Withheld are the threads a restricted remote's credits left as
	// IDs, being out of its scope, and the reference that named each.
	Withheld []PushInclusion `json:"withheld,omitempty"`
	// Included lists a selection's objects and what brought each in
	// (none for --all).
	Included []PushInclusion `json:"included,omitempty"`
	// DeletedRemote are objects here that a remote delete removed from
	// the remote: never published again (docs/DESIGN.md, "Deleting on a
	// remote").
	DeletedRemote []string `json:"deleted_remote,omitempty"`
	// TombstonedRemote are worktrees here that the remote keeps only as
	// tombstones: never published again.
	TombstonedRemote []string `json:"tombstoned_remote,omitempty"`
	// LeftOut are objects here (and projects' alias logs) the push left
	// out because they need history the remote deleted, each with the
	// chain of references to it (docs/DESIGN.md, "Left out of a push").
	LeftOut []PushInclusion `json:"left_out,omitempty"`
	// Held is how long the push held the blob guard exclusive.
	Held time.Duration `json:"held_ns,omitempty"`
}

// pushPlan is what a push publishes.
type pushPlan struct {
	logs    map[string]genLog
	records map[string][]localBatch // the new batches, per log
	docs    map[string]doc
	starts  map[string][]byte // new worktrees' start.json
	blobs   map[string]bool
}

func (p *pushPlan) empty() bool {
	return len(p.logs) == 0 && len(p.docs) == 0 && len(p.starts) == 0
}

// RemotePush publishes every thread, worktree and project, or a
// selection, to the remote named name: see docs/DESIGN.md, "Push" and
// "Push selections".
func (e *Engine) RemotePush(ctx context.Context, name string, opts PushOptions) (*PushResult, error) {
	res, err := e.remotePush(ctx, name, opts)
	// An object gone that a later generation moved: read the remote
	// again (docs/DESIGN.md, "Remote garbage collection", Stale readers).
	for stale := 0; stale < maxStale; stale++ {
		var m *movedError
		if !errors.As(err, &m) {
			break
		}
		res, err = e.remotePush(ctx, name, opts)
	}
	var m *movedError
	if errors.As(err, &m) {
		err = m.err
	}
	if errors.Is(err, errLocalChanged) && !errors.Is(err, ErrPushChanged) {
		// A batch the snapshot named was cut or removed since (a split,
		// a delete): what the push planned can't be published.
		err = fmt.Errorf("%w: %w", ErrPushChanged, err)
	}
	return res, err
}

func (e *Engine) remotePush(ctx context.Context, name string, opts PushOptions) (*PushResult, error) {
	c, r, unlock, err := e.autoSession(ctx, name, opts.Auto)
	if err != nil {
		return nil, err
	}
	defer unlock()
	rec, err := e.readReceipt(name)
	if err != nil {
		return nil, err
	}
	// A restricted remote's push is always a selection (docs/DESIGN.md,
	// "Restricted remotes").
	selected := !opts.Select.everything() || len(c.Projects) > 0
	if a := opts.Auto; a != nil {
		// An automatic push settles only its own project's automatic
		// intent, under the same mapping.
		if in, err := e.livePushIntent(name, rec); err != nil {
			return nil, err
		} else if in != nil && (in.Auto == nil || in.Auto.Project != a.Project || in.Auto.Mapping != a.Mapping) {
			return nil, ErrForeignIntent
		}
	}
	if !opts.DryRun {
		if rec, err = e.finishPush(ctx, name, r, rec, opts.Jobs); err != nil {
			return nil, err
		}
	}
	// 1. Read the remote: every generation, and for a selection the
	// ownership index.
	view, err := e.loadView(ctx, name, r, rec)
	if err != nil {
		return nil, err
	}
	readGen, _ := rec.readTo()
	if _, err := fetchGens(ctx, r, view); err != nil {
		return nil, err
	}
	res := &PushResult{Remote: name, Gen: view.Gen, DryRun: opts.DryRun}
	var idx *ownerIndex
	if selected {
		// Batches downloaded to index go to the remote's staging
		// folder, where a later pull finds them.
		st, err := e.openStage(name)
		if err != nil {
			return nil, err
		}
		if idx, err = e.loadOwners(ctx, name, r, view, opts.Jobs, st, !opts.DryRun); err != nil {
			if e.movedOn(ctx, name, r, rec, err) {
				return nil, &movedError{err}
			}
			return nil, err
		}
	}

	// 2. A consistent snapshot, under the guard held exclusive.
	ex, err := e.lockExclusive(ctx, opts.Auto)
	if err != nil {
		return nil, err
	}
	took := time.Now()
	db, err := e.readLocal()
	var pub *publication
	// A join of the remote's that isn't applied here, under which this
	// push would write, refuses it (docs/DESIGN.md, "Publishing a
	// join"): checked for what the selection names, and again for what
	// it publishes.
	joins := func(more []string) error {
		if len(view.Joined) == 0 {
			return nil
		}
		set, all, err := e.transferProjects(db, view, c, opts.Select, nil, more)
		if err != nil {
			return err
		}
		// On a restricted remote, only the projects its list allows:
		// the push refuses the others as out of scope, which a pull
		// wouldn't settle.
		withinList(db, c, set, all)
		js, err := e.relevantJoins(db, view, set, all)
		if err != nil {
			return err
		}
		if len(js) > 0 {
			return unappliedAdvice(name, js)
		}
		return nil
	}
	if err == nil {
		err = joins(nil)
	}
	if err == nil {
		scope := newScope(c, db, view)
		if scope != nil {
			// Push downloads no events: a thread the remote has events
			// of that aren't here can't be placed, and fails closed.
			scope.strict = true
			scope.more = func(t string, _ func(string)) (bool, error) {
				return allHere(db, view, t), nil
			}
		}
		pub, err = e.selectPush(db, view, opts.Select, scope)
	}
	if err == nil {
		err = joins(slices.Collect(maps.Keys(pub.objs)))
	}
	if err == nil {
		err = e.checkPushable(db, pub)
	}
	if rerr := ex.Release(); err == nil {
		err = rerr
	}
	res.Held = time.Since(took)
	if err != nil {
		return nil, err
	}
	res.Included, res.Withheld, res.LeftOut = pub.inclusions(), pub.withheldList(), pub.leftOutList()
	for _, k := range slices.Sorted(mapsKeys(pub.skip)) {
		switch {
		case !db.has(k):
		case view.isTombstoned(k):
			res.TombstonedRemote = append(res.TombstonedRemote, k)
		default:
			res.DeletedRemote = append(res.DeletedRemote, k)
		}
	}

	// 3. Compare: nothing it publishes over may be behind.
	sel := opts.Select
	if pub.sel != nil {
		sel = *pub.sel
	}
	if !pub.all && len(pub.objs) == 0 {
		// Nothing to publish (a restricted remote whose projects this
		// machine doesn't have): nothing to compare.
	} else if err := e.checkNotBehind(db, view, rec, idx, sel, pub); err != nil {
		return nil, err
	}
	plan, err := e.planPush(db, view, rec, pub)
	if err != nil {
		return nil, err
	}
	// The receipt reads to the generation read, so the one this push
	// creates is its next.
	whole := view.Gen == readGen && readGen == rec.Gen
	rec.setRead(view.Gen, view.Digest, whole)
	if plan.empty() {
		res.UpToDate = true
		if !opts.DryRun {
			if err := e.saveReceipt(name, rec); err != nil {
				return nil, err
			}
			e.saveView(name, view)
		}
		return res, nil
	}
	res.Logs = map[string]int{}
	for k, l := range plan.logs {
		res.Logs[k] = len(l.Batches)
	}
	res.Docs = slices.Sorted(mapsKeys(plan.docs))
	if opts.DryRun {
		res.Blobs = len(plan.blobs)
		return res, nil
	}

	// 4. Upload, holding the guard shared so gc keeps the blobs: the
	// blobs first, then the start and batch objects that name them, each
	// phase jobs at a time, and the generation only once both are done.
	held, err := e.s.Lock(ctx)
	if err != nil {
		return nil, err
	}
	defer held.Release()
	jobs := remoteJobs(opts.Jobs)
	var present, uploaded atomic.Int64
	err = transfer(ctx, jobs, slices.Sorted(mapsKeys(plan.blobs)), func(ctx context.Context, h string) error {
		ok, err := r.Exists(ctx, view.loc(blobKey(h)))
		if err != nil {
			return fmt.Errorf("looking for blob %s on the remote: %w", h, err)
		}
		if ok {
			present.Add(1)
			return nil
		}
		data, err := e.s.GetBlob(h)
		if errors.Is(err, store.ErrBlobNotFound) {
			return fmt.Errorf("%w: blob %s is gone", ErrPushChanged, h)
		}
		if err != nil {
			return err
		}
		var buf bytes.Buffer
		zw := zlib.NewWriter(&buf)
		if _, err := zw.Write(data); err != nil {
			return err
		}
		if err := zw.Close(); err != nil {
			return err
		}
		if _, err := r.PutIfAbsent(ctx, view.loc(blobKey(h)), &buf); err != nil {
			return fmt.Errorf("uploading blob %s: %w", h, notFound(blobKey(h), view.loc(blobKey(h)), err))
		}
		uploaded.Add(1)
		return nil
	})
	res.Present, res.Blobs = int(present.Load()), int(uploaded.Load())
	if err != nil {
		if e.movedOn(ctx, name, r, rec, err) {
			return nil, &movedError{err}
		}
		return nil, err
	}
	if err := e.atStep("remote-push-blobs"); err != nil {
		return nil, err
	}
	// Each object's bytes are made only when it is sent, so no more than
	// jobs of them are held at once.
	type upload struct {
		key  string
		data func() ([]byte, error)
	}
	var ups []upload
	for _, wt := range slices.Sorted(mapsKeys(plan.starts)) {
		ups = append(ups, upload{startKey(wt), func() ([]byte, error) { return plan.starts[wt], nil }})
	}
	for _, k := range slices.Sorted(mapsKeys(plan.records)) {
		for _, b := range plan.records[k] {
			ups = append(ups, upload{batchKey(k, b.ID), func() ([]byte, error) { return localBatchObject(b) }})
		}
	}
	err = transfer(ctx, jobs, ups, func(ctx context.Context, u upload) error {
		data, err := u.data()
		if err != nil {
			return err
		}
		if err := putImmutable(ctx, r, u.key, view.loc(u.key), data); err != nil {
			return fmt.Errorf("uploading %s: %w", u.key, err)
		}
		return nil
	})
	if err != nil {
		// A remote gc retired and removed what was found there: read
		// the remote again (docs/DESIGN.md, "Remote garbage collection").
		if e.movedOn(ctx, name, r, rec, err) {
			return nil, &movedError{err}
		}
		return nil, err
	}
	if err := e.atStep("remote-push-objects"); err != nil {
		return nil, err
	}

	// 5. The generation, after the receipt reads to the one before it.
	if view.Gen != readGen {
		if err := e.saveReceipt(name, rec); err != nil {
			return nil, err
		}
	}
	g := &generation{Format: RemoteFormat, Gen: view.Gen + 1, Prev: view.Digest, Time: e.now(), Logs: plan.logs, Docs: plan.docs}
	if len(plan.starts) > 0 {
		g.Starts = map[string]string{}
		for wt, data := range plan.starts {
			g.Starts[wt] = sha(data)
		}
	}
	data, err := json.Marshal(g)
	if err != nil {
		return nil, err
	}
	// The intent first: if the generation is created but the receipt
	// isn't saved, the next push or pull finds it and records it as this
	// machine's, so the fields it published are agreed ones.
	in := &pushIntent{Gen: g.Gen, Data: data}
	if a := opts.Auto; a != nil {
		in.Auto = &intentAuto{Project: a.Project, Mapping: a.Mapping}
	}
	if err := e.savePushIntent(name, in); err != nil {
		return nil, err
	}
	if err := e.atStep("remote-push-intent"); err != nil {
		return nil, err
	}
	created, err := createGen(ctx, r, g.Gen, data)
	if err != nil {
		return nil, err
	}
	if !created {
		if err := e.removePushIntent(name); err != nil {
			return nil, err
		}
		return nil, ErrRemoteAhead
	}
	if err := view.apply(g, sha(data)); err != nil {
		return nil, err
	}
	if err := e.atStep("remote-push-gen"); err != nil {
		return nil, err
	}

	// 6. The receipt, then the intent goes.
	advanceReceipt(rec, g, sha(data), nil)
	if err := e.saveReceipt(name, rec); err != nil {
		return nil, err
	}
	if err := e.atStep("remote-push-receipt"); err != nil {
		return nil, err
	}
	if err := e.removePushIntent(name); err != nil {
		return nil, err
	}
	e.saveView(name, view)
	res.Gen = view.Gen
	return res, nil
}

// advanceReceipt records generation g, this machine's own and the next
// after the receipt's read, in rec: its fields were this machine's, so
// they are agreed. It is pulled to as well when everything before it was.
//
// A join generation moves only the generation read to (it may have put
// under the survivor what isn't here), and of the agreed values only
// the project of the worktrees in moved, which the intent recorded
// when the generation was planned (docs/DESIGN.md, "Publishing a
// join", The receipt).
func advanceReceipt(rec *receipt, g *generation, digest string, moved []string) {
	read, _ := rec.readTo()
	rec.setRead(g.Gen, digest, read == rec.Gen && g.Join == nil)
	for k, d := range g.Docs {
		rec.Agreed[k] = d
	}
	if g.Join != nil {
		into, _ := json.Marshal(g.Join.Into)
		for _, k := range moved {
			a, ok := rec.Agreed[k]
			if !ok || docString(a, "project") != g.Join.From {
				continue
			}
			a = maps.Clone(a)
			a["project"] = into
			rec.Agreed[k] = a
		}
	}
}

// pushIntent is remotes/<name>/push-pending.json: the generation a push
// is about to create, saved before it tries.
type pushIntent struct {
	Gen  int64  `json:"gen"`
	Data []byte `json:"data"` // the generation object's bytes
	// Auto names the project and mapping of the automatic push that
	// saved it, if one did.
	Auto *intentAuto `json:"auto,omitempty"`
	// Moved are, for a join generation, the worktree keys whose agreed
	// project it moves from the dropped project to the survivor.
	Moved []string `json:"moved,omitempty"`
}

type intentAuto struct {
	Project string `json:"project"`
	Mapping string `json:"mapping"`
}

// ErrForeignIntent is returned by an automatic push or pull that finds
// an interrupted push it may not settle: a manual push's, another
// project's, or one whose mapping changed since.
var ErrForeignIntent = errors.New("the remote has an interrupted push this automatic transfer may not finish: run pair-tree remote push (or pull) to settle it")

// livePushIntent returns the remote's interrupted push intent if it
// could still create a generation (the next after the receipt's), else
// nil: one the receipt is past is only removed by finishPush.
func (e *Engine) livePushIntent(name string, rec *receipt) (*pushIntent, error) {
	p, err := e.remoteFile(name, remotePushIntentFile)
	if err != nil {
		return nil, err
	}
	var in pushIntent
	if err := store.ReadJSON(p, &in); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var g generation
	if err := json.Unmarshal(in.Data, &g); err != nil || g.Gen != in.Gen {
		return &in, nil // damaged: finishPush says so
	}
	if read, digest := rec.readTo(); g.Gen != read+1 || g.Prev != digest {
		return nil, nil
	}
	return &in, nil
}

const remotePushIntentFile = "push-pending.json"

func (e *Engine) savePushIntent(name string, in *pushIntent) error {
	p, err := e.remoteFile(name, remotePushIntentFile)
	if err != nil {
		return err
	}
	return e.s.WriteJSON(p, in)
}

func (e *Engine) removePushIntent(name string) error {
	p, err := e.remoteFile(name, remotePushIntentFile)
	if err != nil {
		return err
	}
	if err := e.s.RemoveFile(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// finishPush settles an interrupted push's intent, holding the remote's
// lock: if the remote holds the generation it was about to create, or
// every object that generation names is there and nobody took its
// number, the receipt records it as this machine's (its fields agreed).
// It returns the receipt to go on with. It reads jobs objects at once.
func (e *Engine) finishPush(ctx context.Context, name string, r remote.Remote, rec *receipt, jobs int) (*receipt, error) {
	p, err := e.remoteFile(name, remotePushIntentFile)
	if err != nil {
		return nil, err
	}
	var in pushIntent
	if err := store.ReadJSON(p, &in); errors.Is(err, fs.ErrNotExist) {
		return rec, nil
	} else if err != nil {
		return nil, err
	}
	// The intent's rename may not be durable yet: it must be before a
	// generation is created from it.
	if err := store.SyncDir(filepath.Dir(p)); err != nil {
		return nil, err
	}
	var g generation
	if err := json.Unmarshal(in.Data, &g); err != nil || g.Gen != in.Gen {
		return nil, fmt.Errorf("%s is damaged: %v", p, err)
	}
	read, readDigest := rec.readTo()
	if g.Gen != read+1 || g.Prev != readDigest {
		// The receipt is past it already.
		return rec, e.removePushIntent(name)
	}
	if j, err := e.readJournal(); err != nil {
		return nil, err
	} else if j != nil {
		return nil, store.ErrPullPending
	}
	// The remote must be the one this machine last read (loadView
	// recognizes it, behind a checkpoint too).
	view, err := e.loadView(ctx, name, r, rec)
	if err != nil {
		return nil, err
	}
	fate, err := intentFate(ctx, r, &in)
	if err != nil {
		return nil, err
	}
	switch fate {
	case intentOpen:
		// The objects are at their locations in the generation the
		// push read: the receipt's. With the number still open no
		// checkpoint is past the receipt's generation, so the view is
		// at it.
		if view.Gen != read {
			return nil, fmt.Errorf("%w: generation %d is open, but a checkpoint is past it", ErrRemoteChanged, g.Gen)
		}
		ok, err := genComplete(ctx, r, &g, jobs, view.loc)
		if err != nil {
			return nil, err
		}
		if !ok {
			// Not this remote's objects (or not all of them): a fresh
			// push uploads them again.
			return rec, e.removePushIntent(name)
		}
		created, err := createGen(ctx, r, g.Gen, in.Data)
		if err != nil {
			return nil, err
		}
		if !created {
			return e.finishPush(ctx, name, r, rec, jobs) // someone raced: look again
		}
	case intentLost:
		// Another machine took the number: nothing was published.
		return rec, e.removePushIntent(name)
	}
	next := rec.clone()
	advanceReceipt(next, &g, sha(in.Data), in.Moved)
	if err := e.saveReceipt(name, next); err != nil {
		return nil, err
	}
	return next, e.removePushIntent(name)
}

// What became of a push intent's generation number.
const (
	intentOpen = iota // nothing is there: it can still be created
	intentWon         // the remote holds, or held, the intent's bytes there
	intentLost        // another generation took the number
)

// intentFate reads the generation an intent was to create and says what
// became of its number. Whatever it finds there (the intent's bytes,
// others, nothing), it lists the checkpoints afterwards: one past the
// number decides by its history, since an object there may be a stray
// and nothing there a generation removed since. It first checks the
// chain (soundChain): with a checkpoint lost, an empty number or other
// bytes say nothing about a push that may have won.
func intentFate(ctx context.Context, r remote.Remote, in *pushIntent) (int, error) {
	if _, err := soundChain(ctx, r); err != nil {
		return 0, err
	}
	have, err := remote.ReadAll(ctx, r, genKey(in.Gen))
	if err != nil && !errors.Is(err, remote.ErrNotFound) {
		return 0, err
	}
	found := err == nil
	covered, won, err := coveredGen(ctx, r, in.Gen, sha(in.Data))
	if err != nil {
		return 0, err
	}
	switch {
	case covered && won:
		return intentWon, nil
	case covered:
		return intentLost, nil
	case !found:
		return intentOpen, nil
	case bytes.Equal(have, in.Data):
		return intentWon, nil
	}
	return intentLost, nil
}

// genComplete reports whether the remote holds every object g names, and
// the blobs those name, with the digests g gives. It reads jobs objects
// at once.
func genComplete(ctx context.Context, r remote.Remote, g *generation, jobs int, loc func(string) string) (bool, error) {
	type object struct {
		key, sha string
		batch    string // a batch object's ID, "" for a start object
		hashes   bool   // whether its records or manifest name blobs
	}
	var objs []object
	for _, k := range slices.Sorted(mapsKeys(g.Logs)) {
		kind, _, err := parseLogKey(k)
		if err != nil {
			return false, nil
		}
		for _, b := range g.Logs[k].Batches {
			objs = append(objs, object{key: batchKey(k, b.ID), sha: b.SHA, batch: b.ID, hashes: kind == objWorktree})
		}
	}
	for _, wt := range slices.Sorted(mapsKeys(g.Starts)) {
		objs = append(objs, object{key: startKey(wt), sha: g.Starts[wt], hashes: true})
	}
	var mu sync.Mutex
	hashes := map[string]bool{}
	err := transfer(ctx, jobs, objs, func(ctx context.Context, o object) error {
		data, err := remote.ReadAll(ctx, r, loc(o.key))
		if errors.Is(err, remote.ErrNotFound) {
			return errIncomplete
		}
		if err != nil {
			return fmt.Errorf("reading %s: %w", o.key, err)
		}
		if sha(data) != o.sha {
			return errIncomplete
		}
		if !o.hashes {
			return nil
		}
		named := map[string]bool{}
		if o.batch != "" {
			recs, err := parseBatchObject(data, o.batch)
			if err != nil {
				return errIncomplete
			}
			if err := recordHashes(recs, named); err != nil {
				return errIncomplete
			}
		} else {
			var st Start
			if err := json.Unmarshal(data, &st); err != nil {
				return errIncomplete
			}
			for _, ent := range st.Manifest {
				entryHashes(&ent, named)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		for h := range named {
			hashes[h] = true
		}
		return nil
	})
	if errors.Is(err, errIncomplete) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	err = transfer(ctx, jobs, slices.Sorted(mapsKeys(hashes)), func(ctx context.Context, h string) error {
		ok, err := r.Exists(ctx, loc(blobKey(h)))
		if err != nil {
			return fmt.Errorf("looking for blob %s on the remote: %w", h, err)
		}
		if !ok {
			return errIncomplete
		}
		return nil
	})
	if errors.Is(err, errIncomplete) {
		return false, nil
	}
	return err == nil, err
}

// putImmutable creates key with data, or checks that the object there
// already holds data (an earlier, interrupted push's).
func putImmutable(ctx context.Context, r remote.Remote, key, loc string, data []byte) error {
	created, err := r.PutIfAbsent(ctx, loc, bytes.NewReader(data))
	if err != nil || created {
		return notFound(key, loc, err)
	}
	have, err := remote.ReadAll(ctx, r, loc)
	if err != nil {
		// Gone since: a remote gc retired and removed it.
		return notFound(key, loc, err)
	}
	if !bytes.Equal(have, data) {
		return fmt.Errorf("%w: %s holds other contents", ErrRemoteChanged, loc)
	}
	return nil
}

// checkPushable refuses a snapshot whose publication has an operation
// left half done.
func (e *Engine) checkPushable(db *localDB, pub *publication) error {
	ref := &RemoteRefusal{Op: "push"}
	for _, id := range slices.Sorted(mapsKeys(db.threads)) {
		if !pub.has(threadKey(id)) {
			continue
		}
		for _, f := range []string{RevertFile, DeleteFile, RenameFile} {
			p, err := e.threadPath(id, f)
			if err != nil {
				return err
			}
			if _, err := os.Lstat(p); err == nil {
				ref.Busy = append(ref.Busy, fmt.Sprintf("%s (an unfinished %s)", id, f))
			}
		}
	}
	for _, id := range slices.Sorted(mapsKeys(db.worktrees)) {
		if !pub.has(worktreeKey(id)) {
			continue
		}
		w := db.worktrees[id]
		if w.PendingEvent != nil || w.Handover != nil {
			ref.Busy = append(ref.Busy, id+" (a pending owner event)")
		}
		if w.ReservedBy != "" {
			ref.Busy = append(ref.Busy, id+" (reserved by a revert)")
		}
	}
	if !ref.empty() {
		return ref
	}
	return nil
}

// localDocFor returns the portable fields a local object publishes. A
// tombstoned worktree publishes no owner of its own: the remote's stays.
func (db *localDB) localDocFor(k string, rem doc) (doc, error) {
	d, err := db.docOf(k)
	if err != nil {
		return nil, err
	}
	kind, id, _ := parseObjectKey(k)
	if kind == objWorktree && db.worktrees[id].Tombstone {
		delete(d, "owner")
		if o, ok := rem["owner"]; ok {
			d["owner"] = o
		}
	}
	if kind == objProject {
		if _, ok := remoteIdentityFor(id, d, rem); ok {
			// A project pulled before its identity was published has
			// none here: it never says the identity is gone.
			d["identity"] = rem["identity"]
		}
	}
	return d, nil
}

// remoteIdentityFor returns the remote's identity of project id, when
// the local document d has none and that identity, of d's kind, derives
// the project's ID.
func remoteIdentityFor(id string, d, rem doc) (string, bool) {
	if docString(d, "identity") != "" || rem == nil {
		return "", false
	}
	kind, ident := docString(rem, "identity_kind"), docString(rem, "identity")
	if ident == "" || kind != docString(d, "identity_kind") || ProjectID(kind, ident) != id {
		return "", false
	}
	return ident, true
}

func (e *Engine) planPush(db *localDB, view *remoteView, rec *receipt, pub *publication) (*pushPlan, error) {
	plan := &pushPlan{logs: map[string]genLog{}, records: map[string][]localBatch{}, docs: map[string]doc{}, starts: map[string][]byte{}, blobs: map[string]bool{}}
	ref := &RemoteRefusal{Op: "push"}
	// Every log of a published object, including one empty here that the
	// remote holds batches of (a split cut it back): it must extend the
	// remote's.
	logKeys := map[string]bool{}
	for k := range db.logs {
		logKeys[k] = true
	}
	for k := range view.Logs {
		if db.has(objectOfLog(k)) {
			logKeys[k] = true
		}
	}
	for _, k := range slices.Sorted(mapsKeys(logKeys)) {
		if !pub.publishesLog(k) {
			continue
		}
		local, rem := db.logs[k], view.Logs[k]
		if !batchPrefix(rem, local) {
			ref.Diverged = append(ref.Diverged, k)
			continue
		}
		if len(local) == len(rem) {
			continue
		}
		add := local[len(rem):]
		gl := genLog{From: len(rem)}
		for _, b := range add {
			gl.Batches = append(gl.Batches, viewBatch{ID: b.ID, SHA: b.SHA})
		}
		plan.logs[k] = gl
		plan.records[k] = add
		if kind, _, _ := parseLogKey(k); kind == objWorktree {
			if err := readBatches(add, func(_ int, recs []json.RawMessage) error {
				if err := recordHashes(recs, plan.blobs); err != nil {
					return fmt.Errorf("%s: %w", k, err)
				}
				return nil
			}); err != nil {
				return nil, err
			}
		}
	}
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
	for _, k := range keys {
		if !pub.has(k) {
			continue
		}
		rem, onRemote := view.Docs[k]
		d, err := db.localDocFor(k, rem)
		if err != nil {
			return nil, err
		}
		if onRemote && docEqual(d, rem) {
			rec.Agreed[k] = rem
			continue
		}
		plan.docs[k] = d
	}
	for _, id := range slices.Sorted(mapsKeys(db.worktrees)) {
		if !pub.has(worktreeKey(id)) {
			continue
		}
		p, err := e.worktreePath(id, StartFile)
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		if s, ok := view.Starts[id]; ok {
			if s != sha(data) {
				// Not the remote's history of it.
				ref.Diverged = append(ref.Diverged, worktreeKey(id)+" (its start)")
			}
			continue
		}
		var st Start
		if err := json.Unmarshal(data, &st); err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		for _, ent := range st.Manifest {
			entryHashes(&ent, plan.blobs)
		}
		plan.starts[id] = data
		if _, ok := plan.docs[worktreeKey(id)]; !ok {
			d, err := db.localDocFor(worktreeKey(id), nil)
			if err != nil {
				return nil, err
			}
			plan.docs[worktreeKey(id)] = d
		}
	}
	if !ref.empty() {
		return nil, ref
	}
	return plan, nil
}

// localBatchObject returns the remote object of a batch of the
// snapshot, read from its log again (readBatches checks its digest).
func localBatchObject(b localBatch) ([]byte, error) {
	var obj []byte
	err := readBatches([]localBatch{b}, func(_ int, recs []json.RawMessage) error {
		var err error
		obj, err = batchObject(b.ID, recs)
		return err
	})
	return obj, err
}

// batchPrefix reports whether a is a prefix of b: the same batch IDs with
// the same digests.
func batchPrefix(a []viewBatch, b []localBatch) bool {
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
