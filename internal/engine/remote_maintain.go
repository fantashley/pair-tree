package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/store"
)

// Automatic maintenance of a remote: gc and compaction run by the
// automatic worker, where the person turned them on for that remote
// name on this machine. See docs/DESIGN.md, "Automatic maintenance".

const (
	maintainFile      = "maintain.json"
	maintainStateFile = "maintain-state.json"

	// The maintenance operations.
	OpGC      = "gc"
	OpCompact = "compact"

	// DefaultMaintainEvery is how often an operation runs unless the
	// setting says otherwise; MinMaintainEvery the least it may say.
	DefaultMaintainEvery = 7 * 24 * time.Hour
	MinMaintainEvery     = 24 * time.Hour
	// DefaultMaintainGrace is the grace of an automatic gc or
	// compaction, and the least a setting may say: a shorter one stays
	// a person's decision, run by hand.
	DefaultMaintainGrace = 24 * time.Hour
	MinMaintainGrace     = 24 * time.Hour
)

// maintainLockWait bounds the worker's wait for the remote name's lock.
var maintainLockWait = 30 * time.Second

// maintainRestart is the least time between two starts of the worker
// for one remote's maintenance: a worker that can't run (a person's
// join is unfinished) or dies before recording leaves the operation
// due, and a watch dispatches every tick.
const maintainRestart = 10 * time.Minute

// maintainJoinStamp, in locks/, is when a dispatch last started the
// worker to finish a join its predecessor left (see startForJoin).
const maintainJoinStamp = "maintain-join-start.json"

var (
	// ErrMaintainStale is returned by an automatic gc or compaction
	// whose setting changed, or no longer fits the remote, since the
	// worker chose it.
	ErrMaintainStale = errors.New("the remote's automatic maintenance setting changed, or the remote did, since it was chosen")
	// ErrMaintainBusy is returned by one that couldn't take the remote
	// name's lock in time.
	ErrMaintainBusy = errors.New("the remote is busy on this machine (another command holds its lock)")
	// ErrNoFence is returned by an automatic compaction of a remote
	// nobody compacted yet.
	ErrNoFence = errors.New("the remote has never been compacted, and its first compaction makes older versions of pair-tree refuse it, so it isn't run automatically")
)

// RemoteMaintenance is maintain.json: the person's say, on this
// machine, that the worker may run gc, compaction or both on one
// remote name. It holds what the remote was when it was written; it is
// unusable once the remote differs.
type RemoteMaintenance struct {
	// ID is new at every write: a state or a run chosen under another
	// ID is another setting's.
	ID     string `json:"id"`
	Remote string `json:"remote"`

	// RemoteConfig is the remote's ConfigID when it was written: a
	// configuration changed since, even back to the same values, has
	// another or none.
	RemoteConfig      string `json:"remote_config"`
	RemoteKind        string `json:"remote_kind"`
	RemoteLocation    string `json:"remote_location"`
	RemoteEndpoint    string `json:"remote_endpoint,omitempty"`
	RemoteUserProject string `json:"remote_user_project,omitempty"`

	GC      bool `json:"gc,omitempty"`
	Compact bool `json:"compact,omitempty"`
	// Every is the time between two runs of an operation; Grace the
	// grace each runs with.
	Every time.Duration `json:"every_ns"`
	Grace time.Duration `json:"grace_ns"`
	Time  time.Time     `json:"time"`
}

func (m *RemoteMaintenance) on(op string) bool {
	if op == OpGC {
		return m.GC
	}
	return m.Compact
}

// MaintenanceOutcome is how one run of an operation went.
type MaintenanceOutcome struct {
	Time    time.Time `json:"time"`
	Outcome string    `json:"outcome"` // AutoOK, AutoSkipped, AutoFailed
	// Gen is the generation it created (0 if none); Checkpoint the
	// checkpoint a compaction wrote, finished or found.
	Gen        int64 `json:"gen,omitempty"`
	Checkpoint int64 `json:"checkpoint,omitempty"`
	// Retired, Deleted and Kept count what a gc retired, removed and
	// left to its grace; Deleted also what a compaction removed.
	Retired int    `json:"retired,omitempty"`
	Deleted int    `json:"deleted,omitempty"`
	Kept    int    `json:"kept,omitempty"`
	Message string `json:"message,omitempty"`
	// Person says the outcome waits for a person, whatever its kind;
	// Reported that a warning told them.
	Person   bool `json:"person,omitempty"`
	Reported bool `json:"reported,omitempty"`
}

// MaintenanceRun is one operation's schedule and last outcome.
type MaintenanceRun struct {
	Next     time.Time           `json:"next"`
	Attempts int                 `json:"attempts,omitempty"`
	Last     *MaintenanceOutcome `json:"last,omitempty"`
}

// MaintenanceState is maintain-state.json, the worker's own: it belongs
// to the setting whose ID it names, and starts over under another.
type MaintenanceState struct {
	Setting string `json:"setting"`
	// Started is when the worker was last started for this remote's
	// maintenance, or began an operation, without having recorded an
	// outcome since (see maintainRestart).
	Started time.Time       `json:"started,omitempty"`
	GC      *MaintenanceRun `json:"gc,omitempty"`
	Compact *MaintenanceRun `json:"compact,omitempty"`
}

func (st *MaintenanceState) run(op string) *MaintenanceRun {
	if op == OpGC {
		return st.GC
	}
	return st.Compact
}

func (st *MaintenanceState) setRun(op string, r *MaintenanceRun) {
	if op == OpGC {
		st.GC = r
	} else {
		st.Compact = r
	}
}

// maintainRun is the worker's say for one gc or compaction: the setting
// it runs under, checked again under the remote name's lock.
type maintainRun struct {
	id       string
	lockWait time.Duration
}

// MaintenanceOf returns the remote's maintenance setting, or nil.
func (e *Engine) MaintenanceOf(name string) (*RemoteMaintenance, error) {
	p, err := e.remoteFile(name, maintainFile)
	if err != nil {
		return nil, err
	}
	var m RemoteMaintenance
	if err := store.ReadJSON(p, &m); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return &m, nil
}

// maintainState returns the state of the setting m (empty if the file
// is another setting's, or missing).
func (e *Engine) maintainState(name string, m *RemoteMaintenance) (*MaintenanceState, error) {
	p, err := e.remoteFile(name, maintainStateFile)
	if err != nil {
		return nil, err
	}
	var st MaintenanceState
	if err := store.ReadJSON(p, &st); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if m == nil || st.Setting != m.ID {
		st = MaintenanceState{}
		if m != nil {
			st.Setting = m.ID
		}
	}
	return &st, nil
}

// updateMaintainState changes the state of the remote's setting under
// the automatic state's lock. fn gets the setting as it is now (nil if
// off) and its state, and returns whether to save.
func (e *Engine) updateMaintainState(ctx context.Context, name string, fn func(m *RemoteMaintenance, st *MaintenanceState) (bool, error)) error {
	unlock, err := e.s.LockAutoState(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	m, err := e.MaintenanceOf(name)
	if err != nil {
		return err
	}
	st, err := e.maintainState(name, m)
	if err != nil {
		return err
	}
	save, err := fn(m, st)
	if err != nil || !save || m == nil {
		return err
	}
	p, err := e.remoteFile(name, maintainStateFile)
	if err != nil {
		return err
	}
	return e.s.WriteJSON(p, st)
}

// MaintainUsable returns "" if the setting m may be run on the remote
// as it is configured now, else why not.
func (e *Engine) MaintainUsable(m *RemoteMaintenance) string {
	c, err := e.Remote(m.Remote)
	if err != nil {
		return fmt.Sprintf("this PairDB has no remote %s", m.Remote)
	}
	return maintainUsable(c, m)
}

func maintainUsable(c *RemoteConfig, m *RemoteMaintenance) string {
	if c.lost {
		return fmt.Sprintf("remote %s: %v", c.Name, ErrGCSSettingsLost)
	}
	if autoKind(c) != m.RemoteKind || c.Location() != m.RemoteLocation {
		return fmt.Sprintf("remote %s is now %s, not %s, which automatic maintenance was turned on for: run pair-tree remote maintain %s again", c.Name, c.Location(), m.RemoteLocation, c.Name)
	}
	if c.Endpoint != m.RemoteEndpoint || c.UserProject != m.RemoteUserProject {
		return fmt.Sprintf("remote %s's endpoint or user project changed since automatic maintenance was turned on: run pair-tree remote maintain %s again", c.Name, c.Name)
	}
	if len(c.Projects) > 0 {
		return fmt.Sprintf("remote %s is restricted to some projects on this machine, and automatic maintenance runs only where it isn't", c.Name)
	}
	if c.ConfigID == "" || c.ConfigID != m.RemoteConfig {
		// Changed, and perhaps changed back: what was turned on was
		// the remote as it was then.
		return fmt.Sprintf("remote %s's configuration changed since automatic maintenance was turned on: run pair-tree remote maintain %s again", c.Name, c.Name)
	}
	return ""
}

// MaintainOptions are RemoteMaintain's: the operations to turn on (at
// least one), or Off.
type MaintainOptions struct {
	GC      bool
	Compact bool
	// Every and Grace: 0 for the defaults.
	Every time.Duration
	Grace time.Duration
	Off   bool
}

// RemoteMaintain turns automatic maintenance of the remote named name
// on, replacing any setting it had (and its state), or off. It contacts
// no remote. With Off it returns nil.
func (e *Engine) RemoteMaintain(ctx context.Context, name string, opts MaintainOptions) (*RemoteMaintenance, error) {
	unlock, err := e.s.LockRemote(ctx, name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	c, err := e.Remote(name)
	if err != nil {
		return nil, err
	}
	mp, err := e.remoteFile(name, maintainFile)
	if err != nil {
		return nil, err
	}
	sp, err := e.remoteFile(name, maintainStateFile)
	if err != nil {
		return nil, err
	}
	remove := func(p string) error {
		if err := e.s.RemoveFile(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	var m *RemoteMaintenance
	if !opts.Off {
		switch {
		case !opts.GC && !opts.Compact:
			return nil, errors.New("say what to run: --gc, --compact or both")
		case len(c.Projects) > 0:
			return nil, fmt.Errorf("%s: %w", name, ErrRemoteRestricted)
		case c.lost:
			return nil, fmt.Errorf("remote %s: %w", name, ErrGCSSettingsLost)
		}
		if opts.Every == 0 {
			opts.Every = DefaultMaintainEvery
		}
		if opts.Grace == 0 {
			opts.Grace = DefaultMaintainGrace
		}
		if opts.Every < MinMaintainEvery {
			return nil, fmt.Errorf("automatic maintenance runs at most every %s", hours(MinMaintainEvery))
		}
		if opts.Grace < MinMaintainGrace {
			return nil, fmt.Errorf("automatic maintenance keeps a grace of at least %s: run pair-tree remote gc or compact by hand for less", hours(MinMaintainGrace))
		}
		if c.ConfigID == "" {
			raw, err := e.remoteRaw(name)
			if err != nil {
				return nil, err
			}
			raw.ConfigID = "rc_" + randomHex(8)
			if err := e.saveRemote(raw); err != nil {
				return nil, err
			}
			c.ConfigID = raw.ConfigID
		}
		m = &RemoteMaintenance{
			ID: "mt_" + randomHex(8), Remote: name, RemoteConfig: c.ConfigID,
			RemoteKind: autoKind(c), RemoteLocation: c.Location(), RemoteEndpoint: c.Endpoint, RemoteUserProject: c.UserProject,
			GC: opts.GC, Compact: opts.Compact, Every: opts.Every, Grace: opts.Grace, Time: e.now(),
		}
	}
	// The state is the old setting's: it goes with it, under the lock
	// the worker records under.
	unlockState, err := e.s.LockAutoState(ctx)
	if err != nil {
		return nil, err
	}
	defer unlockState()
	if m == nil {
		// The setting first: a state without one is nobody's.
		if err := remove(mp); err != nil {
			return nil, err
		}
		return nil, remove(sp)
	}
	if err := e.s.WriteJSON(mp, m); err != nil {
		return nil, err
	}
	return m, remove(sp)
}

func hours(d time.Duration) string {
	return fmt.Sprintf("%gh", d.Hours())
}

// MaintenanceStatus is a remote's automatic maintenance, as status
// shows it.
type MaintenanceStatus struct {
	Setting *RemoteMaintenance `json:"setting"`
	// Disabled is why the setting isn't run now ("" if it is).
	Disabled string          `json:"disabled,omitempty"`
	GC       *MaintenanceRun `json:"gc,omitempty"`
	Compact  *MaintenanceRun `json:"compact,omitempty"`
}

// RemoteMaintenanceStatus returns the remote's setting and what its
// runs did; nil if it has none.
func (e *Engine) RemoteMaintenanceStatus(name string) (*MaintenanceStatus, error) {
	if _, err := e.Remote(name); err != nil {
		return nil, err
	}
	m, err := e.MaintenanceOf(name)
	if err != nil || m == nil {
		return nil, err
	}
	st, err := e.maintainState(name, m)
	if err != nil {
		return nil, err
	}
	return &MaintenanceStatus{Setting: m, Disabled: e.MaintainUsable(m), GC: st.GC, Compact: st.Compact}, nil
}

// maintained returns the names of the remotes with a setting, sorted.
// It reads only local files.
func (e *Engine) maintained() ([]string, error) {
	ents, err := os.ReadDir(filepath.Join(e.s.Root(), "remotes"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, ent := range ents {
		if store.CheckObjectID(ent.Name()) != nil {
			continue
		}
		if _, err := os.Lstat(filepath.Join(e.s.Root(), "remotes", ent.Name(), maintainFile)); err == nil {
			out = append(out, ent.Name())
		}
	}
	slices.Sort(out)
	return out, nil
}

// dueOp is an operation due on a remote, under the setting m.
type dueOp struct {
	name string
	op   string
	m    *RemoteMaintenance
}

// maintainDue returns the operations due now on the remotes whose
// setting is usable, by remote name, gc before compaction. It reads
// only local files.
func (e *Engine) maintainDue(now time.Time) ([]dueOp, error) {
	names, err := e.maintained()
	if err != nil {
		return nil, err
	}
	var out []dueOp
	for _, name := range names {
		m, err := e.MaintenanceOf(name)
		if err != nil {
			return nil, err
		}
		if m == nil || m.Remote != name || e.MaintainUsable(m) != "" {
			continue
		}
		st, err := e.maintainState(name, m)
		if err != nil {
			return nil, err
		}
		for _, op := range []string{OpGC, OpCompact} {
			if !m.on(op) {
				continue
			}
			// An operation that never ran is due.
			if r := st.run(op); r == nil || !now.Before(r.Next) {
				out = append(out, dueOp{name: name, op: op, m: m})
			}
		}
	}
	return out, nil
}

// maintainPass runs the first operation due, as the worker (whose lock
// is the claim), and records its outcome and next attempt together. It
// reports whether it ran one.
func (e *Engine) maintainPass(ctx context.Context) (bool, error) {
	due, err := e.maintainDue(e.now())
	if err != nil || len(due) == 0 {
		return false, err
	}
	// The first due operation whose state can be written: one that
	// can't would run again at every start, with nothing to hold it
	// back, and must not keep the other remotes waiting.
	var d *dueOp
	var unwritable []error
	failed := map[string]bool{}
	for i := range due {
		if failed[due[i].name] {
			continue
		}
		current := false
		if err := e.updateMaintainState(ctx, due[i].name, func(m *RemoteMaintenance, st *MaintenanceState) (bool, error) {
			if m == nil || m.ID != due[i].m.ID {
				return false, nil
			}
			st.Started, current = e.now(), true
			return true, nil
		}); err != nil {
			failed[due[i].name] = true
			unwritable = append(unwritable, fmt.Errorf("automatic maintenance of remote %s: %w", due[i].name, err))
			continue
		}
		if current {
			d = &due[i]
			break
		}
	}
	if d == nil {
		return false, errors.Join(unwritable...)
	}
	if err := e.atStep("maintain-run"); err != nil {
		return false, err
	}
	run := &maintainRun{id: d.m.ID, lockWait: maintainLockWait}
	out := &MaintenanceOutcome{}
	var rerr error
	if d.op == OpGC {
		var res *RemoteGCResult
		if res, rerr = e.RemoteGC(ctx, d.name, RemoteGCOptions{Grace: d.m.Grace, Jobs: DefaultRemoteJobs, auto: run}); res != nil {
			out.Gen, out.Retired, out.Deleted, out.Kept = res.Gen, len(res.Retired), len(res.Deleted), len(res.Kept)
		}
	} else {
		var res *RemoteCompactResult
		if res, rerr = e.RemoteCompact(ctx, d.name, RemoteCompactOptions{Grace: d.m.Grace, Jobs: DefaultRemoteJobs, auto: run}); res != nil {
			out.Gen, out.Checkpoint, out.Deleted = res.Gen, res.Checkpoint, len(res.Deleted)
		}
	}
	if isStopped(rerr) {
		return false, rerr
	}
	if errors.Is(rerr, ErrMaintainStale) {
		// The setting, or the remote, changed meanwhile: nothing ran,
		// and there is nothing of this setting's to record. What is
		// due is looked at again (an unusable setting isn't due, so
		// this doesn't repeat).
		return true, nil
	}
	if err := e.atStep("maintain-record"); err != nil {
		return false, err
	}
	now := e.now()
	out.Time = now
	backedOff := func(attempts int) time.Time {
		return now.Add(min(backoff(attempts), d.m.Every))
	}
	err = e.updateMaintainState(ctx, d.name, func(m *RemoteMaintenance, st *MaintenanceState) (bool, error) {
		if m == nil || m.ID != d.m.ID {
			return false, nil // replaced or turned off meanwhile
		}
		r := st.run(d.op)
		if r == nil {
			r = &MaintenanceRun{}
			st.setRun(d.op, r)
		}
		// A run that recorded is held back by its next attempt alone.
		st.Started = time.Time{}
		switch kind, person, soon := classifyMaintenance(rerr); {
		case rerr == nil:
			out.Outcome = AutoOK
			r.Attempts, r.Next = 0, now.Add(m.Every)
		case !soon:
			// Looked at again at the next interval, not sooner.
			out.Outcome, out.Person, out.Message = kind, person, maintainMessage(d.name, d.op, rerr)
			r.Attempts, r.Next = 0, now.Add(m.Every)
		default:
			// Busy, a failure that may pass by itself, or something
			// a person settles with a command they run anyway.
			out.Outcome, out.Person, out.Message = kind, person, maintainMessage(d.name, d.op, rerr)
			r.Attempts++
			r.Next = backedOff(r.Attempts)
		}
		// The same thing said again isn't reported again.
		if l := r.Last; l != nil && l.Reported && l.Outcome == out.Outcome && l.Message == out.Message {
			out.Reported = true
		}
		r.Last = out
		return true, nil
	})
	return err == nil, err
}

// classifyMaintenance tells how an automatic gc or compaction that
// returned err ended: skipped or failed; whether it waits for a person
// (who is then told, once); and whether it is tried again soon, with
// backoff, or only at the next interval.
func classifyMaintenance(err error) (outcome string, person, soon bool) {
	switch {
	case err == nil:
		return AutoOK, false, false
	case errors.Is(err, ErrNoFence):
		return AutoSkipped, true, false
	case errors.Is(err, store.ErrPullPending), errors.Is(err, ErrPushIntentPending):
		// A manual push or pull settles it, and the next try finds
		// that out.
		return AutoSkipped, true, true
	case errors.Is(err, ErrMaintainBusy), errors.Is(err, ErrGuardBusy), errors.Is(err, ErrGCBusy), errors.Is(err, store.ErrLockBusy):
		return AutoSkipped, false, true
	case errors.Is(err, ErrRemoteRestricted), errors.Is(err, ErrRemoteChanged), errors.Is(err, ErrForeignIntent), errors.Is(err, ErrNoRemote):
		return AutoFailed, true, false
	}
	return AutoFailed, false, true
}

func maintainMessage(name, op string, err error) string {
	msg := err.Error()
	switch {
	case errors.Is(err, ErrNoFence):
		msg += fmt.Sprintf(": run pair-tree remote compact %s once, by hand", name)
	case errors.Is(err, ErrPushIntentPending):
		msg = fmt.Sprintf("remote %s has an interrupted push, which automatic maintenance doesn't settle: run pair-tree remote push or pull %s", name, name)
	case errors.Is(err, store.ErrPullPending):
		msg = "an interrupted pull must be finished first (pair-tree remote pull)"
	}
	return msg
}

// maintainReport returns the warnings for maintenance outcomes not
// reported yet (a failure, or one that waits for a person), and marks
// them reported.
func (e *Engine) maintainReport(ctx context.Context) []string {
	names, err := e.maintained()
	if err != nil {
		return nil
	}
	reportable := func(st *MaintenanceState) bool {
		for _, r := range []*MaintenanceRun{st.GC, st.Compact} {
			if r != nil && r.Last != nil && !r.Last.Reported && (r.Last.Outcome == AutoFailed || r.Last.Person) {
				return true
			}
		}
		return false
	}
	var out []string
	for _, name := range names {
		m, err := e.MaintenanceOf(name)
		if err != nil || m == nil {
			continue
		}
		if st, err := e.maintainState(name, m); err != nil || !reportable(st) {
			continue
		}
		e.updateMaintainState(ctx, name, func(m *RemoteMaintenance, st *MaintenanceState) (bool, error) {
			save := false
			for _, o := range []struct {
				what string
				r    *MaintenanceRun
			}{{"gc", st.GC}, {"compaction", st.Compact}} {
				l := (*MaintenanceOutcome)(nil)
				if o.r != nil {
					l = o.r.Last
				}
				if l == nil || l.Reported || (l.Outcome != AutoFailed && !l.Person) {
					continue
				}
				l.Reported, save = true, true
				how := "failed"
				if l.Outcome == AutoSkipped {
					how = "is waiting"
				}
				out = append(out, fmt.Sprintf("the automatic %s of remote %s %s: %s", o.what, name, how, l.Message))
			}
			return save, nil
		})
	}
	return out
}

// maintainDispatch is the part of a dispatch that is about remotes, not
// a project: the warnings to show, and whether maintenance is due (the
// caller starts the worker). It reads only local files.
func (e *Engine) maintainDispatch(ctx context.Context) (warnings []string, due bool) {
	names, err := e.maintained()
	if err != nil || len(names) == 0 {
		return nil, false
	}
	warnings = e.maintainReport(ctx)
	now := e.now()
	ops, err := e.maintainDue(now)
	if err != nil {
		return append(warnings, fmt.Sprintf("automatic maintenance: %v", err)), false
	}
	// One start per remote and maintainRestart: the start is written
	// down before it is made. A state that can't be written (a join's
	// journal refuses the lock) starts nothing.
	seen := map[string]bool{}
	for _, d := range ops {
		if seen[d.name] {
			continue
		}
		seen[d.name] = true
		start := false
		err := e.updateMaintainState(ctx, d.name, func(m *RemoteMaintenance, st *MaintenanceState) (bool, error) {
			if m == nil || m.ID != d.m.ID || (!st.Started.IsZero() && now.Sub(st.Started) < maintainRestart && !now.Before(st.Started)) {
				return false, nil
			}
			st.Started, start = now, true
			return true, nil
		})
		switch {
		case err == nil:
			due = due || start
		case ctx.Err() != nil:
		case errors.Is(err, store.ErrJoinPending):
			// A join's journal says so itself, to every command; one
			// a dead worker left is the next worker's to finish.
			due = due || e.startForJoin(now)
		default:
			// Once a process: a watch dispatches at every tick.
			if _, said := e.maintainSaid.LoadOrStore(d.name, true); !said {
				warnings = append(warnings, fmt.Sprintf("the automatic maintenance of remote %s can't run: its state can't be written: %v", d.name, err))
			}
		}
	}
	return warnings, due
}

// startForJoin reports whether a dispatch that found maintenance due
// behind a join's journal should start the worker: only for a journal
// the worker itself left, which the next worker finishes, and at most
// once per maintainRestart. The state can't hold that start (its lock
// refuses while the journal is there), so a stamp of its own does,
// written before the start; two dispatches racing for it start two
// workers, of which one does the work.
func (e *Engine) startForJoin(now time.Time) bool {
	if j, err := e.readJoinJournal(); err != nil || j == nil || !j.Worker {
		return false
	}
	p := filepath.Join(e.s.Root(), "locks", maintainJoinStamp)
	var last time.Time
	if err := store.ReadJSON(p, &last); err == nil && !now.Before(last) && now.Sub(last) < maintainRestart {
		return false
	}
	return e.s.WriteJSON(p, now) == nil
}

// maintainSession takes the remote name's lock and opens the remote for
// a gc, a compaction or a delete: remoteSession, or, for the worker's
// run a, with a bounded wait for the lock and the setting checked again
// under it, before the remote is opened.
func (e *Engine) maintainSession(ctx context.Context, name string, a *maintainRun) (*RemoteConfig, remote.Remote, func() error, error) {
	if a == nil {
		return e.remoteSession(ctx, name)
	}
	lctx, cancel := context.WithTimeout(ctx, a.lockWait)
	unlock, err := e.s.LockRemote(lctx, name)
	timedOut := lctx.Err() != nil
	cancel()
	if err != nil {
		if ctx.Err() == nil && timedOut {
			return nil, nil, nil, ErrMaintainBusy
		}
		return nil, nil, nil, err
	}
	fail := func(err error) (*RemoteConfig, remote.Remote, func() error, error) {
		unlock()
		return nil, nil, nil, err
	}
	c, err := e.Remote(name)
	if err != nil {
		return fail(err)
	}
	m, err := e.MaintenanceOf(name)
	if err != nil {
		return fail(err)
	}
	if m == nil || m.ID != a.id {
		return fail(ErrMaintainStale)
	}
	if why := maintainUsable(c, m); why != "" {
		return fail(fmt.Errorf("%w: %s", ErrMaintainStale, why))
	}
	r, err := e.openRemote(ctx, c)
	if err != nil {
		return fail(err)
	}
	return c, r, unlock, nil
}
