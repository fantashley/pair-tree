package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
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

// Automatic push and pull: a project's history follows its code. See
// docs/DESIGN.md, "Automatic push and pull".

// AutoMapping is a project's automatic push and pull mapping on this
// machine: projects/<id>/auto.json, never published.
type AutoMapping struct {
	// ID is new for every mapping written: requests and observations
	// made under one mapping never act under another.
	ID      string `json:"id"`
	Project string `json:"project"`
	// Remote is the PairDB remote, and RemoteKind and RemoteLocation
	// what it was when the mapping was written: a remote added again
	// elsewhere under the name disables the mapping.
	Remote         string `json:"remote"`
	RemoteKind     string `json:"remote_kind"`
	RemoteLocation string `json:"remote_location"`
	// RemoteEndpoint and RemoteUserProject are a GCS remote's endpoint
	// and user project when it was written (none for a mapping written
	// before they existed: the defaults).
	RemoteEndpoint    string `json:"remote_endpoint,omitempty"`
	RemoteUserProject string `json:"remote_user_project,omitempty"`
	// GitRemotes are the Git remotes whose refs it watches (every one
	// when empty).
	GitRemotes []string `json:"git_remotes,omitempty"`
	Push       bool     `json:"push,omitempty"`
	Pull       bool     `json:"pull,omitempty"`
	// PullAll lets an automatic pull write other projects' history.
	PullAll bool      `json:"pull_all,omitempty"`
	Time    time.Time `json:"time"`
	// Baseline is the cursor `remote auto` took of the repository it ran
	// in, by Git common folder, written with the mapping in one write:
	// the repository's cursor until the worker saves one under this
	// mapping.
	Baseline map[string]*AutoCursor `json:"baseline,omitempty"`
}

// cursor returns the cursor of the repository common under m: the one
// saved under m, else m's baseline, else (a baseline to be) whatever was
// saved under another mapping, or nil.
func (st *AutoState) cursor(m *AutoMapping, common string) *AutoCursor {
	if c := st.Repos[common]; c != nil && c.Mapping == m.ID {
		return c
	}
	if b := m.Baseline[common]; b != nil {
		return b
	}
	return st.Repos[common]
}

// AutoState is projects/<id>/auto-state.json: what the automatic worker
// has seen of the project's repositories, what it has to do, and how its
// last transfers went.
type AutoState struct {
	// Repos are the cursors, by Git common folder.
	Repos map[string]*AutoCursor `json:"repos,omitempty"`
	// Inspect are the repositories to look at, by Git common folder.
	Inspect map[string]*AutoInspect `json:"inspect,omitempty"`
	// Push and Pull are the transfers requested.
	Push *AutoRequest `json:"push,omitempty"`
	Pull *AutoRequest `json:"pull,omitempty"`
	// LastPush and LastPull are the last outcomes.
	LastPush *AutoOutcome `json:"last_push,omitempty"`
	LastPull *AutoOutcome `json:"last_pull,omitempty"`
	// Trigger is the last move that requested a transfer.
	Trigger *AutoTrigger `json:"trigger,omitempty"`
	// Gaps are the last moves nothing explained (at most maxAutoGaps).
	Gaps []AutoGap `json:"gaps,omitempty"`
}

// AutoCursor is what an inspection of a repository saw, under a mapping.
type AutoCursor struct {
	Mapping   string               `json:"mapping"`
	Dir       string               `json:"dir"`
	Refs      map[string]RefAnchor `json:"refs,omitempty"`
	JJOp      string               `json:"jj_op,omitempty"`
	Signature string               `json:"signature"`
	Time      time.Time            `json:"time"`
}

// RefAnchor is a remote-tracking ref as an inspection saw it: its tip,
// and its reflog's length and newest entry, which mark the position the
// next inspection reads on from.
type RefAnchor struct {
	Tip   string            `json:"tip"`
	Count int               `json:"count"`
	Entry *gitx.RefLogEntry `json:"entry,omitempty"`
}

// AutoInspect asks the worker to look at a repository: a dispatch saw
// its signature differ from the cursor's.
type AutoInspect struct {
	Dir       string    `json:"dir"`
	Signature string    `json:"signature"`
	Mapping   string    `json:"mapping"`
	Asked     time.Time `json:"asked"`
	// After, if set, is when to look again (the repository was moving,
	// or a move isn't explained yet).
	After time.Time `json:"after,omitzero"`
}

// AutoRequest is a transfer requested.
type AutoRequest struct {
	Mapping string    `json:"mapping"`
	Refs    []string  `json:"refs,omitempty"`
	Asked   time.Time `json:"asked"`
	// Next is when it is due.
	Next     time.Time `json:"next"`
	Attempts int       `json:"attempts,omitempty"`
	// Polls counts a pull's tries in its window, which ends at Until.
	Polls int       `json:"polls,omitempty"`
	Until time.Time `json:"until,omitzero"`
	// Claimed is set while a worker runs it.
	Claimed *time.Time `json:"claimed,omitempty"`
}

// The outcomes of a transfer.
const (
	AutoOK      = "ok"
	AutoSkipped = "skipped"
	AutoFailed  = "failed"
	// AutoJoined: a pull that applied a join the remote published
	// instead of pulling; the pull itself is queued again.
	AutoJoined = "joined"
)

// AutoOutcome is how a transfer went.
type AutoOutcome struct {
	Time    time.Time `json:"time"`
	Outcome string    `json:"outcome"`
	Gen     int64     `json:"gen,omitempty"`
	Message string    `json:"message,omitempty"`
	// Held is how long it held the blob guard exclusive.
	Held time.Duration `json:"held_ns,omitempty"`
	// LeftOut are the objects (and alias logs) an ok push left out
	// because they need history the remote deleted (docs/DESIGN.md,
	// "Left out of a push").
	LeftOut []string `json:"left_out,omitempty"`
	// Reported says a warning told the person.
	Reported bool `json:"reported,omitempty"`
}

// AutoTrigger is a move that requested a transfer.
type AutoTrigger struct {
	Ref       string    `json:"ref"`
	Direction string    `json:"direction"`
	Time      time.Time `json:"time"`
}

// AutoGap is a move nothing explained.
type AutoGap struct {
	Ref  string    `json:"ref"`
	Why  string    `json:"why"`
	Time time.Time `json:"time"`
}

const (
	autoMappingFile = "auto.json"
	autoStateFile   = "auto-state.json"
	maxAutoGaps     = 8
)

// The transfer directions.
const (
	DirPush = "push"
	DirPull = "pull"
)

func (e *Engine) autoPath(project, file string) (string, error) {
	dir, err := e.s.ProjectDir(project)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, file), nil
}

// AutoMappingOf returns the project's mapping, or nil if it has none.
func (e *Engine) AutoMappingOf(project string) (*AutoMapping, error) {
	p, err := e.autoPath(project, autoMappingFile)
	if err != nil {
		return nil, err
	}
	var m AutoMapping
	if err := store.ReadJSON(p, &m); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return &m, nil
}

// autoState returns the project's state (empty if it has none).
func (e *Engine) autoState(project string) (*AutoState, error) {
	p, err := e.autoPath(project, autoStateFile)
	if err != nil {
		return nil, err
	}
	var st AutoState
	if err := store.ReadJSON(p, &st); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return &st, nil
}

// updateAutoState runs fn on the project's mapping (nil if none) and
// state under the state lock, and saves the state if fn says so.
func (e *Engine) updateAutoState(ctx context.Context, project string, fn func(m *AutoMapping, st *AutoState) (bool, error)) error {
	unlock, err := e.s.LockAutoState(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	m, err := e.AutoMappingOf(project)
	if err != nil {
		return err
	}
	st, err := e.autoState(project)
	if err != nil {
		return err
	}
	save, err := fn(m, st)
	if err != nil || !save {
		return err
	}
	p, err := e.autoPath(project, autoStateFile)
	if err != nil {
		return err
	}
	return e.s.WriteJSON(p, st)
}

// AutoUsable returns why the mapping does nothing ("" if it is usable):
// its remote is missing, or isn't the one it was written for.
func (e *Engine) AutoUsable(m *AutoMapping) string {
	c, err := e.Remote(m.Remote)
	if err != nil {
		return fmt.Sprintf("this PairDB has no remote %s", m.Remote)
	}
	if c.lost {
		return fmt.Sprintf("remote %s: %v", m.Remote, ErrGCSSettingsLost)
	}
	if autoKind(c) != m.RemoteKind || c.Location() != m.RemoteLocation {
		return fmt.Sprintf("remote %s is now %s, not %s, which the mapping was set up for: run pair-tree remote auto again", m.Remote, c.Location(), m.RemoteLocation)
	}
	if c.Endpoint != m.RemoteEndpoint || c.UserProject != m.RemoteUserProject {
		return fmt.Sprintf("remote %s's endpoint or user project changed since the mapping was set up (it sends history only where, and bills only whom, it was set up for): run pair-tree remote auto again", m.Remote)
	}
	return scopeNote(c, m.Project)
}

// autoKind is the remote kind a mapping records for c: gcs2 for a GCS
// remote with an endpoint or a user project, as remote.json stores it,
// so an older worker, which compares only kind and location, never runs
// a mapping made with them (docs/DESIGN.md, "GCS backend", Identity).
func autoKind(c *RemoteConfig) string {
	if c.Kind == RemoteKindGCS && c.hasGCSSettings() {
		return remoteKindGCS2
	}
	return c.Kind
}

// AutoOptions are AutoConfigure's options.
type AutoOptions struct {
	Project string
	// Dir, if set, is a folder in a clone of the project, whose
	// repository's baseline is recorded.
	Dir        string
	Remote     string
	GitRemotes []string
	Push, Pull bool
	PullAll    bool
	// Off removes the mapping.
	Off bool
}

// AutoConfigure writes (or with Off removes) a project's mapping, holding
// the lock of its remote and of the mapping it replaces (read again under
// the state lock: if another configuration changed it meanwhile, it
// starts over), so a transfer in flight under either finishes first and
// none starts on the old mapping afterwards. It returns the new mapping
// (nil with Off).
func (e *Engine) AutoConfigure(ctx context.Context, opts AutoOptions) (*AutoMapping, error) {
	if err := store.CheckObjectID(opts.Project); err != nil {
		return nil, err
	}
	var cfg *RemoteConfig
	var m *AutoMapping
	if !opts.Off {
		if !opts.Push && !opts.Pull {
			return nil, errors.New("give --push, --pull or both (or --off)")
		}
		var err error
		if cfg, err = e.Remote(opts.Remote); err != nil {
			return nil, err
		}
		if cfg.lost {
			return nil, fmt.Errorf("remote %s: %w", cfg.Name, ErrGCSSettingsLost)
		}
		m = &AutoMapping{
			ID: "am_" + randomHex(8), Project: opts.Project,
			Remote: cfg.Name, RemoteKind: autoKind(cfg), RemoteLocation: cfg.Location(),
			RemoteEndpoint: cfg.Endpoint, RemoteUserProject: cfg.UserProject,
			GitRemotes: slices.Compact(slices.Sorted(slices.Values(opts.GitRemotes))),
			Push:       opts.Push, Pull: opts.Pull, PullAll: opts.PullAll, Time: e.now(),
		}
	}
	// The baseline is read before any lock is taken: under the new
	// mapping's filter, bound to its ID.
	var base *AutoCursor
	var cd string
	if m != nil && opts.Dir != "" {
		obs, err := e.observe(ctx, opts.Dir, m)
		if err == nil && obs != nil {
			cd, base = obs.common, obs.cursor(m.ID, opts.Dir, e.now())
		}
	}
	for range 10 {
		old, err := e.AutoMappingOf(opts.Project)
		if err != nil {
			return nil, err
		}
		done, err := e.configureLocked(ctx, opts.Project, old, m, cd, base)
		if err != nil || done {
			return m, err
		}
	}
	return nil, errors.New("the project's automatic push and pull mapping keeps changing: try again")
}

// configureLocked takes the locks of the remotes of old (the mapping
// read before) and m, then the state lock, and writes m (removes the
// mapping if m is nil) unless the mapping is no longer old's: then it
// returns false, having written nothing.
func (e *Engine) configureLocked(ctx context.Context, project string, old, m *AutoMapping, cd string, base *AutoCursor) (bool, error) {
	var names []string
	if old != nil {
		names = append(names, old.Remote)
	}
	if m != nil {
		names = append(names, m.Remote)
	}
	slices.Sort(names)
	for _, n := range slices.Compact(names) {
		// Locked even if the remote is gone: it may be added again
		// meanwhile, and a transfer under the old mapping must not
		// start then.
		unlock, err := e.s.LockRemote(ctx, n)
		if err != nil {
			return false, err
		}
		defer unlock()
	}
	unlock, err := e.s.LockAutoState(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	cur, err := e.AutoMappingOf(project)
	if err != nil {
		return false, err
	}
	if (cur == nil) != (old == nil) || cur != nil && cur.ID != old.ID {
		return false, nil
	}
	if m != nil {
		// A restricted remote takes a mapping only for a project on its
		// list, checked under its lock.
		c, err := e.Remote(m.Remote)
		if err != nil {
			return false, err
		}
		if note := scopeNote(c, project); note != "" {
			return false, fmt.Errorf("%w: %s", ErrNotAllowed, note)
		}
	}
	p, err := e.autoPath(project, autoMappingFile)
	if err != nil {
		return false, err
	}
	if m == nil {
		if err := e.s.RemoveFile(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
		return true, nil
	}
	// The baseline goes in the mapping's own document: one write puts
	// both in force, and the old mapping's cursors stay until then.
	if base != nil {
		m.Baseline = map[string]*AutoCursor{cd: base}
	}
	if err := e.s.WriteJSON(p, m); err != nil {
		return false, err
	}
	return true, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// gitCommonDir returns the Git common folder of the working tree whose
// top level is top, from its .git: a folder (its commondir file, in a
// linked worktree's administrative folder, else itself) or a "gitdir:"
// file naming one.
func gitCommonDir(top string) (string, error) {
	dot := filepath.Join(top, ".git")
	fi, err := os.Stat(dot)
	if err != nil {
		return "", err
	}
	gitDir := dot
	if !fi.IsDir() {
		data, err := os.ReadFile(dot)
		if err != nil {
			return "", err
		}
		line, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
		if !ok {
			return "", fmt.Errorf("%s: not a gitdir file", dot)
		}
		gitDir = strings.TrimSpace(line)
		if !filepath.IsAbs(gitDir) {
			gitDir = filepath.Join(top, gitDir)
		}
	}
	common := gitDir
	if data, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		c := strings.TrimSpace(string(data))
		if !filepath.IsAbs(c) {
			c = filepath.Join(gitDir, c)
		}
		common = c
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(common); err == nil {
		common = r
	}
	return filepath.Clean(common), nil
}

// autoSignature is a repository's signature for a mapping: its
// remote-tracking refs, and the size and time of their reflog files (or
// the reftable list), so a ref that moved away and back changes it too.
func autoSignature(ctx context.Context, repo *gitx.Repo, common string, m *AutoMapping) (string, map[string]string, error) {
	refs, err := repo.TrackingRefs(ctx, m.GitRemotes)
	if err != nil {
		return "", nil, err
	}
	h := sha256.New()
	for _, r := range slices.Sorted(mapsKeys(refs)) {
		fmt.Fprintf(h, "%s %s", r, refs[r])
		if fi, err := os.Stat(filepath.Join(common, "logs", filepath.FromSlash(r))); err == nil {
			fmt.Fprintf(h, " %d %d", fi.Size(), fi.ModTime().UnixNano())
		}
		fmt.Fprintln(h)
	}
	// Reflogs of refs since deleted, and a reftable repository's tables.
	if data, err := os.ReadFile(filepath.Join(common, "reftable", "tables.list")); err == nil {
		h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil)), refs, nil
}

// AutoDispatch is what a sync, a hook call that synced, and each watch
// tick do for the project of a checkout at dir, after releasing their
// locks: notice that its remote-tracking refs moved and start the worker
// when there is work. A project without a mapping costs one missing-file
// stat, and the remotes one directory listing. It returns warnings to
// show: failures not reported yet.
//
// It also reports and starts what is due of the remotes' automatic
// maintenance, which belongs to no project: any dispatch does.
func (e *Engine) AutoDispatch(ctx context.Context, project, dir string) []string {
	warnings, due := e.maintainDispatch(ctx)
	warnings = append(warnings, e.autoDispatch(ctx, project, dir)...)
	if due {
		if err := e.startAuto(ctx); err != nil {
			warnings = append(warnings, fmt.Sprintf("starting the automatic push and pull worker: %v", err))
		}
	}
	return warnings
}

func (e *Engine) autoDispatch(ctx context.Context, project, dir string) []string {
	project = e.operationalProject(project)
	p, err := e.autoPath(project, autoMappingFile)
	if err != nil {
		return nil
	}
	if _, err := os.Lstat(p); err != nil {
		return nil
	}
	m, err := e.AutoMappingOf(project)
	if err != nil || m == nil {
		return nil
	}
	warnings := e.reportAuto(ctx, project)
	if e.AutoUsable(m) != "" {
		return warnings
	}
	need, err := e.noticeRefs(ctx, project, dir, m)
	if err != nil {
		return append(warnings, fmt.Sprintf("automatic push and pull: %v", err))
	}
	if need {
		if err := e.startAuto(ctx); err != nil {
			warnings = append(warnings, fmt.Sprintf("starting the automatic push and pull worker: %v", err))
		}
	}
	return warnings
}

// noticeRefs adds an inspection request when the repository at dir has
// moved since its cursor, and reports whether the worker has work due.
func (e *Engine) noticeRefs(ctx context.Context, project, dir string, m *AutoMapping) (bool, error) {
	top, err := gitx.TopLevel(ctx, dir)
	if err != nil {
		return false, err
	}
	common, err := gitCommonDir(top)
	if err != nil {
		return false, err
	}
	sig, _, err := autoSignature(ctx, &gitx.Repo{Dir: top}, common, m)
	if err != nil {
		return false, err
	}
	st, err := e.autoState(project)
	if err != nil {
		return false, err
	}
	now := e.now()
	cur, ins := st.cursor(m, common), st.Inspect[common]
	moved := cur == nil || cur.Signature != sig || cur.Mapping != m.ID
	asked := ins != nil && ins.Signature == sig && ins.Mapping == m.ID
	if moved && !asked {
		err := e.updateAutoState(ctx, project, func(m2 *AutoMapping, st *AutoState) (bool, error) {
			if m2 == nil || m2.ID != m.ID {
				return false, nil
			}
			if st.Inspect == nil {
				st.Inspect = map[string]*AutoInspect{}
			}
			st.Inspect[common] = &AutoInspect{Dir: top, Signature: sig, Mapping: m.ID, Asked: now}
			return true, nil
		})
		if err != nil {
			return false, err
		}
		return true, nil
	}
	return st.due(now), nil
}

// due reports whether the state has work due at now.
func (st *AutoState) due(now time.Time) bool {
	for _, ins := range st.Inspect {
		if !now.Before(ins.After) {
			return true
		}
	}
	for _, r := range []*AutoRequest{st.Push, st.Pull} {
		if r != nil && !now.Before(r.Next) {
			return true
		}
	}
	return false
}

// startAuto starts the worker unless one is running.
func (e *Engine) startAuto(ctx context.Context) error {
	if e.StartAuto == nil {
		return nil
	}
	// Another probe (status, a dispatch) holds the lock for an instant:
	// only a lock held through a few looks is a worker's, which looks for
	// work again before it exits.
	for i := 0; ; i++ {
		running, err := e.s.AutoRunning(ctx)
		if err != nil {
			return err
		}
		if !running {
			break
		}
		if i == 2 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	return e.StartAuto()
}

// reportAuto returns the warnings for outcomes not reported yet, and
// marks them reported: a failure, or a skip whose request is still
// pending an hour after it was asked.
func (e *Engine) reportAuto(ctx context.Context, project string) []string {
	st, err := e.autoState(project)
	if err != nil || !st.unreported(e.now()) {
		return nil
	}
	var out []string
	e.updateAutoState(ctx, project, func(m *AutoMapping, st *AutoState) (bool, error) {
		now := e.now()
		save := false
		for _, d := range []struct {
			dir  string
			last *AutoOutcome
			req  *AutoRequest
		}{{DirPush, st.LastPush, st.Push}, {DirPull, st.LastPull, st.Pull}} {
			if !reportable(d.last, d.req, now) {
				continue
			}
			d.last.Reported, save = true, true
			what := "failed"
			if d.last.Outcome == AutoSkipped {
				what = "has been skipped for an hour"
			}
			out = append(out, fmt.Sprintf("the automatic %s of this project's history %s: %s", d.dir, what, d.last.Message))
		}
		return save, nil
	})
	return out
}

func (st *AutoState) unreported(now time.Time) bool {
	return reportable(st.LastPush, st.Push, now) || reportable(st.LastPull, st.Pull, now)
}

func reportable(last *AutoOutcome, req *AutoRequest, now time.Time) bool {
	if last == nil || last.Reported {
		return false
	}
	switch last.Outcome {
	case AutoFailed:
		return true
	case AutoSkipped:
		return req != nil && now.Sub(req.Asked) >= time.Hour
	}
	return false
}

// AutoStatus is a project's automatic push and pull, as status shows it.
type AutoStatus struct {
	Mapping *AutoMapping `json:"mapping"`
	// Disabled says why the mapping does nothing, if it doesn't.
	Disabled string       `json:"disabled,omitempty"`
	Running  bool         `json:"running,omitempty"`
	Push     *AutoRequest `json:"push,omitempty"`
	Pull     *AutoRequest `json:"pull,omitempty"`
	// Inspecting counts the repositories waiting to be looked at.
	Inspecting int          `json:"inspecting,omitempty"`
	LastPush   *AutoOutcome `json:"last_push,omitempty"`
	LastPull   *AutoOutcome `json:"last_pull,omitempty"`
	Trigger    *AutoTrigger `json:"trigger,omitempty"`
	Gaps       []AutoGap    `json:"gaps,omitempty"`
}

// ProjectAutoStatus returns the project's automatic push and pull, or
// nil if it has no mapping. It writes nothing.
func (e *Engine) ProjectAutoStatus(ctx context.Context, project string) (*AutoStatus, error) {
	project = e.operationalProject(project)
	m, err := e.AutoMappingOf(project)
	if err != nil || m == nil {
		return nil, err
	}
	st, err := e.autoState(project)
	if err != nil {
		return nil, err
	}
	as := &AutoStatus{Mapping: m, Disabled: e.AutoUsable(m), Push: st.Push, Pull: st.Pull, Inspecting: len(st.Inspect),
		LastPush: st.LastPush, LastPull: st.LastPull, Trigger: st.Trigger, Gaps: st.Gaps}
	as.Running, _ = e.s.AutoRunning(ctx)
	return as, nil
}

// AutoConsent is an automatic push's or pull's consent: see
// docs/DESIGN.md, "Automatic push and pull".
type AutoConsent struct {
	Project string
	Mapping string
	// Check, called once the transfer holds the remote's lock, returns
	// an error (wrapping ErrAutoStale) unless the consent still holds.
	Check func() error
	// GuardWait bounds the wait for the blob guard held exclusive
	// (ErrGuardBusy past it).
	GuardWait time.Duration
	// join, if set, lets the pull apply a join the remote published,
	// as the worker's own: see autoJoin.
	join *autoJoin
}

// autoJoin is the automatic worker's say for a join its pull applies
// (docs/DESIGN.md, "Applying a join in an automatic pull"): the
// project and the request of the pull that met the join, whose mapping
// must be one of the two the join makes one. The worker holds its own
// lock.
type autoJoin struct {
	project string
	req     AutoRequest
	// guardWait bounds the wait for the blob guard before anything is
	// written.
	guardWait time.Duration
}

// autoJoined is what a pull returns, as its error, after it applied a
// join instead of pulling: the pull is queued again by the join.
type autoJoined struct {
	join *ProjectJoin
}

func (a *autoJoined) Error() string {
	return fmt.Sprintf("joined project %s into %s, as the remote did; the pull follows", a.join.Dropped, a.join.Survivor)
}

var (
	// ErrAutoStale is returned by an automatic transfer whose mapping
	// changed, or no longer allows it, since it was requested.
	ErrAutoStale = errors.New("the automatic push and pull mapping changed since the transfer was requested")
	// ErrGuardBusy is returned by an automatic transfer that couldn't
	// take the blob guard exclusive in time.
	ErrGuardBusy = errors.New("PairDB is busy (the blob guard is held)")
	// ErrPushIntentPending is returned by an automatic pull while the
	// remote has an interrupted push, which only a push settles.
	ErrPushIntentPending = errors.New("the remote has an interrupted push, which an automatic pull doesn't settle")
)

// lockExclusive takes the blob guard exclusive, within an automatic
// transfer's bound if a is set.
func (e *Engine) lockExclusive(ctx context.Context, a *AutoConsent) (*store.Locks, error) {
	if a == nil || a.GuardWait <= 0 {
		return e.s.LockExclusive(ctx, false)
	}
	lctx, cancel := context.WithTimeout(ctx, a.GuardWait)
	defer cancel()
	ex, err := e.s.LockExclusive(lctx, false)
	if err != nil && ctx.Err() == nil && lctx.Err() != nil {
		return nil, ErrGuardBusy
	}
	return ex, err
}

// recoverAuto is the store's PullRecovery: it finishes a join's journal
// the automatic worker started, then an automatic pull's, and refuses
// for any other journal.
func (e *Engine) recoverAuto(ctx context.Context) error {
	if err := e.recoverAutoJoin(ctx); err != nil {
		return err
	}
	return e.recoverAutoPull(ctx)
}

// autoJoinWait is how long a command waits for a join the worker is
// applying right now before it refuses.
var autoJoinWait = 10 * time.Second

// recoverAutoJoin finishes the journal of a join the automatic worker
// started and didn't finish, replaying its saved plan under the join's
// own locks. It refuses (ErrJoinPending) for a journal anything else
// started, and for one whose worker is still running after a wait.
func (e *Engine) recoverAutoJoin(ctx context.Context) error {
	deadline := time.Now().Add(autoJoinWait)
	for {
		j, err := e.readJoinJournal()
		if err != nil {
			// A journal that can't be read refuses as any does.
			return fmt.Errorf("%w: %v", store.ErrJoinPending, err)
		}
		if j == nil {
			return nil
		}
		if !j.Worker {
			return fmt.Errorf("%w", store.ErrJoinPending)
		}
		_, err = e.JoinProjects(ctx, ProjectJoinOptions{worker: true})
		switch {
		case err == nil, errors.Is(err, ErrNoJoin):
			return nil
		case !errors.Is(err, errAutoBusy):
			return err
		case time.Now().After(deadline):
			return fmt.Errorf("%w: the automatic worker is applying the join of %s into %s that remote %s published; try again when it has finished", store.ErrJoinPending, j.Dropped, j.Survivor, j.Remote)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// recoverAutoPull finishes an automatic
// pull's journal, holding the journal's remote's lock and the guard
// exclusive, and refuses (ErrPullPending) for any other journal.
func (e *Engine) recoverAutoPull(ctx context.Context) error {
	for {
		j, err := e.readJournal()
		if err != nil {
			return err
		}
		if j == nil {
			return nil
		}
		if !j.Auto {
			return fmt.Errorf("%w", store.ErrPullPending)
		}
		done, err := e.recoverPullFrom(ctx, j.Remote, true)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
}
