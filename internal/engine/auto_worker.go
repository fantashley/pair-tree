package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/jjx"
	"github.com/fantashley/pair-tree/internal/store"
)

// The automatic push and pull worker: see docs/DESIGN.md, "Automatic push
// and pull", The worker.

const (
	// autoGuardWait bounds an automatic transfer's wait for the blob
	// guard held exclusive.
	autoGuardWait = time.Second
	// autoYoung is how long a move nothing explains yet may wait for jj
	// to publish the operation that does.
	autoYoung = time.Minute
	// autoAgain is when to look again at a repository that was moving.
	autoAgain = 3 * time.Second
	// autoPullWindow is how long a fetch's pull keeps polling.
	autoPullWindow = 15 * time.Minute
	// autoMaxBackoff bounds the backoff of a transfer that keeps failing.
	autoMaxBackoff = time.Hour
	// maxAutoOps is how far back jj's operation log is read.
	maxAutoOps = 200
)

// autoPollDelays are the delays between a fetch's pulls.
var autoPollDelays = []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute}

// AutoRun is the worker (pair-tree remote auto-run): it does the work
// due in every project's state, one worker per PairDB, and returns when
// none is left. A worker already running makes it return at once.
func (e *Engine) AutoRun(ctx context.Context) error {
	for {
		unlock, err := e.s.LockAuto(ctx)
		// A probe (status, a dispatch) holds the lock for an instant: only
		// a lock held a while is another worker's.
		for i := 0; i < 5 && errors.Is(err, store.ErrLockBusy); i++ {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(40 * time.Millisecond):
			}
			unlock, err = e.s.LockAuto(ctx)
		}
		if errors.Is(err, store.ErrJoinPending) {
			// A join's journal refuses every lock, this one included
			// (the lock is taken, the journal seen, the lock let go).
			// One a dead worker left is finished here, whenever it is
			// met: at the first try, or once a worker that was
			// applying it is gone. One a person started stays, and
			// this is the refusal.
			if err := e.recoverAutoJoin(ctx); err != nil {
				return err
			}
			continue
		}
		if errors.Is(err, store.ErrLockBusy) {
			return nil
		}
		if err != nil {
			return err
		}
		// An automatic pull a dead worker left is finished first.
		if err := e.recoverAutoPull(ctx); err != nil && !errors.Is(err, store.ErrPullPending) {
			unlock()
			return err
		}
		worked := false
		for {
			did, err := e.autoPass(ctx)
			if err != nil {
				unlock()
				return err
			}
			if did {
				worked = true
				continue
			}
			// No transfer is due: one maintenance operation, if one
			// is, then the transfers are looked at again.
			if did, err = e.maintainPass(ctx); err != nil {
				unlock()
				return err
			}
			if !did {
				break
			}
			worked = true
		}
		if err := unlock(); err != nil {
			return err
		}
		// Work a dispatch added while this worker was on its way out,
		// seeing its lock held, is done by taking the lock again. (A
		// turn that found nothing it could do ends the worker, whatever
		// still looks due.)
		if due, err := e.autoDue(); err != nil || !due || !worked {
			return err
		}
	}
}

// autoProjects returns the projects with a state file.
func (e *Engine) autoProjects() ([]string, error) {
	ents, err := os.ReadDir(filepath.Join(e.s.Root(), "projects"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, ent := range ents {
		if store.CheckObjectID(ent.Name()) != nil {
			continue
		}
		if _, err := os.Lstat(filepath.Join(e.s.Root(), "projects", ent.Name(), autoStateFile)); err == nil {
			out = append(out, ent.Name())
		}
	}
	return out, nil
}

// autoDue reports whether any project has work due.
func (e *Engine) autoDue() (bool, error) {
	projects, err := e.autoProjects()
	if err != nil {
		return false, err
	}
	now := e.now()
	for _, p := range projects {
		st, err := e.autoState(p)
		if err != nil {
			return false, err
		}
		if st.due(now) {
			return true, nil
		}
	}
	ops, err := e.maintainDue(now)
	return len(ops) > 0, err
}

// autoPass does the work due now, and reports whether it did any.
func (e *Engine) autoPass(ctx context.Context) (bool, error) {
	projects, err := e.autoProjects()
	if err != nil {
		return false, err
	}
	did := false
	for _, p := range projects {
		st, err := e.autoState(p)
		if err != nil {
			return did, err
		}
		now := e.now()
		for _, common := range slices.Sorted(mapsKeys(st.Inspect)) {
			if now.Before(st.Inspect[common].After) {
				continue
			}
			if err := e.autoInspect(ctx, p, common); err != nil {
				return did, err
			}
			did = true
		}
		st, err = e.autoState(p)
		if err != nil {
			return did, err
		}
		now = e.now()
		for _, dir := range []string{DirPull, DirPush} {
			r := st.Pull
			if dir == DirPush {
				r = st.Push
			}
			if r == nil || now.Before(r.Next) {
				continue
			}
			if err := e.autoTransfer(ctx, p, dir); err != nil {
				return did, err
			}
			did = true
		}
	}
	return did, nil
}

// autoObservation is one look at a repository's remote-tracking refs.
type autoObservation struct {
	common    string
	signature string
	jjOp      string
	jj        *jjx.JJ
	refs      map[string]string
	logs      map[string][]gitx.RefLogEntry
	remotes   []string
}

// observe looks at the repository of the checkout at dir: its signature
// and jj's operation before and after reading the refs and their whole
// reflogs. It returns nil if either changed meanwhile.
func (e *Engine) observe(ctx context.Context, dir string, m *AutoMapping) (*autoObservation, error) {
	top, err := gitx.TopLevel(ctx, dir)
	if err != nil {
		return nil, err
	}
	repo := &gitx.Repo{Dir: top}
	common, err := gitCommonDir(top)
	if err != nil {
		return nil, err
	}
	o := &autoObservation{common: common, logs: map[string][]gitx.RefLogEntry{}}
	if isJJCheckout(top) {
		if j, err := findJJ(ctx); err == nil {
			o.jj = j
		}
	}
	jjOp := func() (string, error) {
		if o.jj == nil {
			return "", nil
		}
		ops, err := o.jj.OpLog(ctx, top, 1)
		if err != nil || len(ops) == 0 {
			return "", err
		}
		return ops[0].ID, nil
	}
	sig1, _, err := autoSignature(ctx, repo, common, m)
	if err != nil {
		return nil, err
	}
	op1, err := jjOp()
	if err != nil {
		return nil, err
	}
	if o.refs, err = repo.TrackingRefs(ctx, m.GitRemotes); err != nil {
		return nil, err
	}
	for ref := range o.refs {
		// The files storage's reflog file gives each entry's old value,
		// which proves the chain continuous; reftable's (through git)
		// doesn't.
		logs, err := gitx.ReadReflogFile(filepath.Join(common, "logs", filepath.FromSlash(ref)))
		if errors.Is(err, os.ErrNotExist) {
			logs, err = repo.RefReflog(ctx, ref)
		}
		if err != nil {
			return nil, err
		}
		o.logs[ref] = logs
	}
	rems, err := repo.Remotes(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range rems {
		o.remotes = append(o.remotes, r.Name)
	}
	sig2, _, err := autoSignature(ctx, repo, common, m)
	if err != nil {
		return nil, err
	}
	op2, err := jjOp()
	if err != nil {
		return nil, err
	}
	if sig1 != sig2 || op1 != op2 {
		return nil, nil
	}
	o.signature, o.jjOp = sig1, op1
	return o, nil
}

// cursor returns the observation as a cursor under mapping.
func (o *autoObservation) cursor(mapping, dir string, now time.Time) *AutoCursor {
	c := &AutoCursor{Mapping: mapping, Dir: dir, Refs: map[string]RefAnchor{}, JJOp: o.jjOp, Signature: o.signature, Time: now}
	for ref, tip := range o.refs {
		a := RefAnchor{Tip: tip, Count: len(o.logs[ref])}
		if len(o.logs[ref]) > 0 {
			ent := o.logs[ref][0]
			a.Entry = &ent
		}
		c.Refs[ref] = a
	}
	return c
}

// autoMoves is what an inspection made of the moves since a cursor.
type autoMoves struct {
	push, pull []string // refs with a push or fetch transition
	gaps       []AutoGap
	young      bool // a move nothing explains yet may still be
}

// transition is one reflog entry: a ref moving from old to new.
type transition struct {
	ref, old, new, message string
	time                   time.Time
}

// classify explains each move since cur in o.
func (e *Engine) classify(ctx context.Context, cur *AutoCursor, o *autoObservation, dir string) *autoMoves {
	mv := &autoMoves{}
	now := e.now()
	var jjMoves []transition
	gap := func(ref, why string) {
		mv.gaps = append(mv.gaps, AutoGap{Ref: ref, Why: why, Time: now})
	}
	for _, ref := range slices.Sorted(mapsKeys(o.refs)) {
		tip, logs := o.refs[ref], o.logs[ref]
		a, known := cur.Refs[ref]
		if known && a.Tip == tip && a.Count == len(logs) && (a.Entry == nil) == (len(logs) == 0) && (a.Entry == nil || a.Entry.Same(logs[0])) {
			continue // unchanged
		}
		if len(logs) == 0 || logs[0].New != tip {
			gap(ref, "its reflog doesn't end at its tip (reflogs off, or the ref rewritten)")
			continue
		}
		// The new entries: all of them for a new ref, or one whose
		// reflog was empty at the last look (a fresh clone's); else those
		// after the anchor, which must be where the count says.
		n := len(logs)
		if known && a.Count > 0 {
			n = len(logs) - a.Count
			if n < 0 || n >= len(logs) || a.Entry == nil || !logs[n].Same(*a.Entry) || logs[n].New != a.Tip {
				gap(ref, "its reflog doesn't continue from the last look (expired, deleted or rewritten)")
				continue
			}
		}
		if why := brokenChain(logs[:n], logs[n:], a, known); why != "" {
			gap(ref, why)
			continue
		}
		for i := n - 1; i >= 0; i-- {
			t := transition{ref: ref, new: logs[i].New, message: logs[i].Message, time: logs[i].Time}
			switch {
			case gitx.IsZeroOID(logs[i].Old):
				// A creation: jj's absent bookmark.
			case logs[i].Old != "":
				t.old = logs[i].Old
			case i+1 < len(logs):
				t.old = logs[i+1].New
			case known:
				t.old = a.Tip
			}
			switch msg := logs[i].Message; {
			case msg == "update by push":
				mv.push = appendOnce(mv.push, ref)
			case strings.HasPrefix(msg, "fetch") || strings.HasPrefix(msg, "pull"):
				mv.pull = appendOnce(mv.pull, ref)
			case msg == "export from jj" && o.jj != nil:
				jjMoves = append(jjMoves, t)
			default:
				e.unexplained(mv, t, now, "nothing says whether a push or a fetch moved it ("+msg+")")
			}
		}
	}
	if len(jjMoves) > 0 {
		e.classifyJJ(ctx, mv, cur, o, dir, jjMoves, now)
	}
	return mv
}

// brokenChain returns why the new entries (newest first) don't continue
// from the ones the last look saw (before) and its anchor a ("" if
// they do): each entry's old value must be the value before it, the
// anchor's tip for the first new one, or none (zeros) for a ref created
// since. Entries read without old values (reftable) can't be checked.
func brokenChain(fresh, before []gitx.RefLogEntry, a RefAnchor, known bool) string {
	for i, ent := range fresh {
		if ent.Old == "" {
			return "its reflog gives no old values (refs stored as reftables), so its moves can't be proved continuous"
		}
		var want string
		switch {
		case i+1 < len(fresh):
			want = fresh[i+1].New
		case len(before) > 0:
			want = before[0].New
		case known:
			want = a.Tip
		default:
			if !gitx.IsZeroOID(ent.Old) {
				return "it moved before its reflog began (reflogs were off)"
			}
			continue
		}
		if ent.Old != want {
			return "its reflog skips a move (an update made with reflogs off, or the reflog rewritten)"
		}
	}
	return ""
}

// unexplained records a transition nothing explains: a gap, unless it is
// young enough that jj may not have published its operation yet.
func (e *Engine) unexplained(mv *autoMoves, t transition, now time.Time, why string) {
	if now.Sub(t.time) < autoYoung {
		mv.young = true
		return
	}
	mv.gaps = append(mv.gaps, AutoGap{Ref: t.ref, Why: why, Time: now})
}

// classifyJJ ties "export from jj" transitions to the jj operations since
// the cursor's that pushed or fetched: an operation that moved the remote
// bookmark from the transition's old commit to its new one.
func (e *Engine) classifyJJ(ctx context.Context, mv *autoMoves, cur *AutoCursor, o *autoObservation, dir string, moves []transition, now time.Time) {
	fail := func(why string) {
		for _, t := range moves {
			e.unexplained(mv, t, now, why)
		}
	}
	if cur.JJOp == "" {
		fail("no jj operation was recorded at the last look")
		return
	}
	ops, err := o.jj.OpLog(ctx, dir, maxAutoOps)
	if err != nil {
		fail(fmt.Sprintf("reading jj's operation log: %v", err))
		return
	}
	var since []jjx.Op
	found := false
	for _, op := range ops {
		if op.ID == cur.JJOp {
			found = true
			break
		}
		since = append(since, op)
	}
	if !found {
		fail("the last look's jj operation isn't in jj's operation log (collected, or too far back)")
		return
	}
	at := map[string]map[string]string{}
	bookmarksAt := func(op string) map[string]string {
		if m, ok := at[op]; ok {
			return m
		}
		m, err := o.jj.RemoteBookmarksAt(ctx, dir, op)
		if err != nil {
			m = nil
		}
		at[op] = m
		return m
	}
	// The push and fetch operations since the last look, oldest first.
	type jjMove struct {
		op   jjx.Op
		kind string
	}
	var chron []jjMove
	for i := len(since) - 1; i >= 0; i-- {
		op := since[i]
		var kind string
		switch {
		case strings.HasPrefix(op.Description, "push "):
			kind = DirPush
		case strings.HasPrefix(op.Description, "fetch from git remote"):
			kind = DirPull
		default:
			continue
		}
		if len(op.Parents) == 1 {
			chron = append(chron, jjMove{op, kind})
		}
	}
	// moved returns whether op moved the bookmark key from old to new.
	moved := func(m jjMove, key, old, new string) bool {
		after, before := bookmarksAt(m.op.ID), bookmarksAt(m.op.Parents[0])
		return after != nil && before != nil && after[key] == new && before[key] == old
	}
	// Each ref's transitions (oldest first) are matched in order to the
	// operations that made them: the first matching operation after the
	// one the previous transition matched.
	byRef := map[string][]transition{}
	for _, t := range moves {
		byRef[t.ref] = append(byRef[t.ref], t)
	}
	for _, ref := range slices.Sorted(mapsKeys(byRef)) {
		ts := byRef[ref]
		rem, name, ok := splitTrackingRef(ref, o.remotes)
		if !ok {
			for _, t := range ts {
				e.unexplained(mv, t, now, "its Git remote isn't known")
			}
			continue
		}
		key := name + "@" + rem
		// A pair of values made by more operations than transitions, of
		// both kinds, can't be told apart: those transitions stay
		// unexplained.
		type pair struct{ old, new string }
		nTrans := map[pair]int{}
		for _, t := range ts {
			nTrans[pair{t.old, t.new}]++
		}
		ambiguous := map[pair]bool{}
		for pr, n := range nTrans {
			kinds, count := map[string]bool{}, 0
			for _, m := range chron {
				if moved(m, key, pr.old, pr.new) {
					kinds[m.kind] = true
					count++
				}
			}
			if count != n && len(kinds) > 1 {
				ambiguous[pr] = true
			}
		}
		next := 0
		for _, t := range ts {
			if ambiguous[pair{t.old, t.new}] {
				e.unexplained(mv, t, now, "jj pushed and fetched its remote bookmark between the same commits, more times than its reflog shows")
				continue
			}
			dir := ""
			for k := next; k < len(chron); k++ {
				if moved(chron[k], key, t.old, t.new) {
					dir, next = chron[k].kind, k+1
					break
				}
			}
			switch dir {
			case DirPush:
				mv.push = appendOnce(mv.push, t.ref)
			case DirPull:
				mv.pull = appendOnce(mv.pull, t.ref)
			default:
				e.unexplained(mv, t, now, "no jj push or fetch moved its remote bookmark so")
			}
		}
	}
}

// splitTrackingRef splits refs/remotes/R/NAME into R (one of remotes,
// the longest that matches) and NAME.
func splitTrackingRef(ref string, remotes []string) (string, string, bool) {
	rest, ok := strings.CutPrefix(ref, "refs/remotes/")
	if !ok {
		return "", "", false
	}
	best := ""
	for _, r := range remotes {
		if strings.HasPrefix(rest, r+"/") && len(r) > len(best) {
			best = r
		}
	}
	if best == "" {
		return "", "", false
	}
	return best, rest[len(best)+1:], true
}

func appendOnce(s []string, v string) []string {
	if slices.Contains(s, v) {
		return s
	}
	return append(s, v)
}

// autoInspect looks at the repository with an inspection request, and
// saves the new cursor with the transfers it requests.
func (e *Engine) autoInspect(ctx context.Context, project, common string) error {
	m, err := e.AutoMappingOf(project)
	if err != nil {
		return err
	}
	st, err := e.autoState(project)
	if err != nil {
		return err
	}
	ins := st.Inspect[common]
	if ins == nil {
		return nil
	}
	// drop removes the request; with same, only if it is still the one
	// read here (a sync in another checkout of the repository may have
	// replaced it, for a folder this pass didn't look at).
	drop := func(same bool) error {
		return e.updateAutoState(ctx, project, func(_ *AutoMapping, st *AutoState) (bool, error) {
			i := st.Inspect[common]
			if i == nil || same && *i != *ins {
				return false, nil
			}
			delete(st.Inspect, common)
			return true, nil
		})
	}
	if m == nil || e.AutoUsable(m) != "" {
		return drop(false)
	}
	later := func() error {
		return e.updateAutoState(ctx, project, func(_ *AutoMapping, st *AutoState) (bool, error) {
			if i := st.Inspect[common]; i != nil {
				i.After = e.now().Add(autoAgain)
				return true, nil
			}
			return false, nil
		})
	}
	o, err := e.observe(ctx, ins.Dir, m)
	if err != nil {
		// The folder may be gone: a later dispatch asks again.
		return drop(true)
	}
	if o == nil {
		return later()
	}
	if o.common != common {
		// The folder is another repository now: this one's request is
		// over.
		return drop(true)
	}
	// The observation is made under m (checked again when it is saved);
	// moves since a cursor taken under m too are m's to act on.
	cur := st.cursor(m, common)
	var mv *autoMoves
	if cur != nil && cur.Mapping == m.ID {
		mv = e.classify(ctx, cur, o, ins.Dir)
		if mv.young {
			return later()
		}
	}
	if err := e.atStep("auto-inspect"); err != nil {
		return err
	}
	now := e.now()
	return e.updateAutoState(ctx, project, func(m2 *AutoMapping, st *AutoState) (bool, error) {
		i := st.Inspect[common]
		if i == nil || i.Mapping != ins.Mapping || m2 == nil {
			return false, nil
		}
		// Consent binds observations: one made under another mapping
		// (with its Git remote filter) is worth nothing under this one,
		// not even as a baseline. Look again, under the new mapping: its
		// first look is the baseline.
		if m2.ID != m.ID {
			i.Mapping, i.After = m2.ID, now
			return true, nil
		}
		// A request a sync made meanwhile, for a state this look didn't
		// see, stays: the next pass inspects it, from this cursor.
		if i.Signature == ins.Signature || i.Signature == o.signature {
			delete(st.Inspect, common)
		} else {
			i.After = now
		}
		if st.Repos == nil {
			st.Repos = map[string]*AutoCursor{}
		}
		st.Repos[common] = o.cursor(m.ID, ins.Dir, now)
		if mv == nil {
			return true, nil
		}
		st.Gaps = append(st.Gaps, mv.gaps...)
		if len(st.Gaps) > maxAutoGaps {
			st.Gaps = st.Gaps[len(st.Gaps)-maxAutoGaps:]
		}
		if m.Pull && len(mv.pull) > 0 {
			st.Pull = mergeRequest(st.Pull, m.ID, mv.pull, now, true)
			st.Trigger = &AutoTrigger{Ref: mv.pull[0], Direction: DirPull, Time: now}
		}
		if m.Push && len(mv.push) > 0 {
			st.Push = mergeRequest(st.Push, m.ID, mv.push, now, false)
			st.Trigger = &AutoTrigger{Ref: mv.push[0], Direction: DirPush, Time: now}
		}
		return true, nil
	})
}

// mergeRequest adds refs to a request (a new one if r is nil or another
// mapping's), due now.
func mergeRequest(r *AutoRequest, mapping string, refs []string, now time.Time, pull bool) *AutoRequest {
	if r == nil || r.Mapping != mapping {
		r = &AutoRequest{Mapping: mapping}
	}
	for _, ref := range refs {
		r.Refs = appendOnce(r.Refs, ref)
	}
	slices.Sort(r.Refs)
	r.Asked, r.Next, r.Attempts, r.Claimed = now, now, 0, nil
	if pull {
		r.Polls, r.Until = 0, now.Add(autoPullWindow)
	}
	return r
}

// autoTransfer runs a project's due request of one direction: claimed
// (saved) first, so a worker that dies leaves it for the next, then run,
// then its outcome saved.
func (e *Engine) autoTransfer(ctx context.Context, project, dir string) error {
	var req AutoRequest
	var m AutoMapping
	claimed := false
	err := e.updateAutoState(ctx, project, func(mp *AutoMapping, st *AutoState) (bool, error) {
		r := st.request(dir)
		if r == nil || e.now().Before(r.Next) {
			return false, nil
		}
		if mp == nil || mp.ID != r.Mapping || !mp.allows(dir) {
			st.setRequest(dir, nil) // stale: its consent is gone
			return true, nil
		}
		now := e.now()
		r.Claimed = &now
		req, m, claimed = *r, *mp, true
		return true, nil
	})
	if err != nil || !claimed {
		return err
	}
	if err := e.atStep("auto-claim"); err != nil {
		return err
	}
	out, gen, held, left, terr := e.runTransfer(ctx, &m, &req, dir)
	if isStopped(terr) {
		return terr
	}
	if out == AutoJoined {
		// The join wrote the survivor's state anew, this pull queued
		// in it: there is nothing of the old request to record (and
		// its project may be gone).
		return nil
	}
	if err := e.atStep("auto-record"); err != nil {
		return err
	}
	now := e.now()
	return e.updateAutoState(ctx, project, func(_ *AutoMapping, st *AutoState) (bool, error) {
		r := st.request(dir)
		same := r != nil && r.Mapping == req.Mapping && r.Asked.Equal(req.Asked)
		if errors.Is(terr, ErrAutoStale) {
			// Its consent went while it ran: dropped, nothing recorded.
			// A request made meanwhile stands.
			if same {
				st.setRequest(dir, nil)
			} else if r != nil {
				r.Claimed = nil
			}
			return true, nil
		}
		if !same {
			// Asked again meanwhile: the new request stands, due now.
			if r != nil {
				r.Claimed = nil
			}
			st.setLast(dir, outcomeOf(out, gen, held, left, terr, now))
			return true, nil
		}
		r.Claimed = nil
		switch {
		case out == AutoOK && dir == DirPull:
			// A fetch's pull polls through its window: the other
			// machine's history may come later than its code.
			if r.Polls < len(autoPollDelays) && now.Before(r.Until) {
				r.Next = now.Add(autoPollDelays[r.Polls])
				r.Polls++
			} else {
				st.setRequest(dir, nil)
			}
			r.Attempts = 0
		case out == AutoOK:
			st.setRequest(dir, nil)
		case out == AutoSkipped || retryable(terr):
			r.Attempts++
			r.Next = now.Add(backoff(r.Attempts))
		default:
			st.setRequest(dir, nil)
		}
		st.setLast(dir, outcomeOf(out, gen, held, left, terr, now))
		return true, nil
	})
}

func (st *AutoState) request(dir string) *AutoRequest {
	if dir == DirPush {
		return st.Push
	}
	return st.Pull
}

func (st *AutoState) setRequest(dir string, r *AutoRequest) {
	if dir == DirPush {
		st.Push = r
	} else {
		st.Pull = r
	}
}

func (st *AutoState) setLast(dir string, o *AutoOutcome) {
	if dir == DirPush {
		st.LastPush = o
	} else {
		st.LastPull = o
	}
}

func (m *AutoMapping) allows(dir string) bool {
	if dir == DirPush {
		return m.Push
	}
	return m.Pull
}

func backoff(attempts int) time.Duration {
	d := time.Minute
	for i := 1; i < attempts && d < autoMaxBackoff; i++ {
		d *= 2
	}
	return min(d, autoMaxBackoff)
}

func outcomeOf(out string, gen int64, held time.Duration, left []string, err error, now time.Time) *AutoOutcome {
	o := &AutoOutcome{Time: now, Outcome: out, Gen: gen, Held: held, LeftOut: left}
	if err != nil {
		o.Message = err.Error()
		if r := remedy(err); r != "" {
			o.Message += " (" + r + ")"
		}
	}
	return o
}

// remedy says what the person can do about a failure that needs them.
func remedy(err error) string {
	var ref *RemoteRefusal
	switch {
	case errors.As(err, &ref) && len(ref.Diverged) > 0:
		return "pair-tree remote pull --fork splits what diverged"
	case errors.As(err, &ref) && len(ref.Conflicts) > 0:
		return "pair-tree remote pull --ours or --theirs settles the fields"
	case errors.As(err, &ref) && len(ref.Crossing) > 0 && ref.Op == "pull":
		return "pull those projects with pair-tree remote pull --project=ID, or let automatic pulls bring in everything with pair-tree remote auto --pull-all"
	case errors.As(err, &ref) && len(ref.Crossing) > 0:
		return "push those projects with pair-tree remote push --project=ID"
	case errors.Is(err, ErrRemoteAhead):
		return "pair-tree remote pull --project=ID (with what it names), or pair-tree remote auto --pull"
	}
	return ""
}

// retryable reports whether a failed transfer may succeed later without
// anyone doing anything: everything but what needs the person.
func retryable(err error) bool {
	var ref *RemoteRefusal
	switch {
	case err == nil:
		return false
	case errors.As(err, &ref):
		return ref.onlyBusy()
	case errors.Is(err, ErrPushIntentHere):
		// (Wrapped by a join's refusal: a push or a pull settles it.)
		return true
	case errors.Is(err, ErrRemoteAhead), errors.Is(err, ErrRemoteChanged), errors.Is(err, ErrForeignIntent),
		errors.Is(err, ErrNoRemote), errors.Is(err, ErrAutoStale), errors.Is(err, ErrGCSSettingsLost),
		errors.Is(err, ErrJoinRefused), errors.Is(err, ErrJoinConflict):
		// (A join's refusal wants settings changed, and a conflict a
		// person: no later try passes.)
		return false
	}
	return true
}

// runTransfer runs one transfer: a pull, or a push (after which a
// refusal because the remote is ahead is followed, with the pull switch
// on, by one pull and one more push). It returns the outcome, and what a
// push left out for needing history the remote deleted.
func (e *Engine) runTransfer(ctx context.Context, m *AutoMapping, req *AutoRequest, dir string) (string, int64, time.Duration, []string, error) {
	consent := func(dir string) *AutoConsent {
		return &AutoConsent{Project: m.Project, Mapping: req.Mapping, GuardWait: autoGuardWait, Check: func() error {
			cur, err := e.AutoMappingOf(m.Project)
			if err != nil {
				return err
			}
			if cur == nil || cur.ID != req.Mapping || !cur.allows(dir) {
				return ErrAutoStale
			}
			if why := e.AutoUsable(cur); why != "" {
				return fmt.Errorf("%w: %s", ErrAutoStale, why)
			}
			return nil
		}}
	}
	// pull pulls the project (everything with --pull-all), and the
	// objects a push refusal named.
	pull := func(behind []string) (*PullResult, error) {
		opts := PullOptions{Auto: consent(DirPull)}
		if dir == DirPull && !m.PullAll {
			// A fetch's pull of one project applies a join the remote
			// published, where the mappings consent.
			opts.Auto.join = &autoJoin{project: m.Project, req: *req, guardWait: autoGuardWait}
		}
		if !m.PullAll {
			opts.Select = PushSelection{Projects: []string{m.Project}}
			opts.Allow = []string{m.Project}
			for _, k := range behind {
				switch kind, id, err := parseObjectKey(k); {
				case err != nil:
				case kind == objThread:
					opts.Select.Threads = append(opts.Select.Threads, id)
				case kind == objWorktree:
					opts.Select.Worktrees = append(opts.Select.Worktrees, id)
				}
			}
		}
		return e.RemotePull(ctx, m.Remote, opts)
	}
	var held time.Duration
	if dir == DirPull {
		res, err := pull(nil)
		if res != nil {
			held = res.Held
		}
		var joined *autoJoined
		if errors.As(err, &joined) {
			return AutoJoined, 0, held, nil, nil
		}
		if err != nil {
			return classifyOutcome(err), 0, held, nil, err
		}
		return AutoOK, res.Gen, held, nil, nil
	}
	push := func() (*PushResult, error) {
		return e.RemotePush(ctx, m.Remote, PushOptions{Select: PushSelection{Projects: []string{m.Project}}, Auto: consent(DirPush)})
	}
	res, err := push()
	if errors.Is(err, ErrRemoteAhead) && m.Pull {
		var behind *RemoteBehindError
		var keys []string
		if errors.As(err, &behind) {
			keys = behind.Keys
		}
		if err := e.atStep("auto-pull-after-push"); err != nil {
			return AutoFailed, 0, held, nil, err
		}
		pres, perr := pull(keys)
		if pres != nil {
			held += pres.Held
		}
		if perr != nil {
			// A stale pull (ErrAutoStale) means a stale push too: the
			// mapping changed meanwhile (every change writes a new ID),
			// and the request is dropped unrecorded (autoTransfer).
			return classifyOutcome(perr), 0, held, nil, perr
		}
		res, err = push()
	}
	if res != nil {
		held += res.Held
	}
	if err != nil {
		return classifyOutcome(err), 0, held, nil, err
	}
	var left []string
	for _, l := range res.LeftOut {
		left = append(left, l.Key)
	}
	return AutoOK, res.Gen, held, left, nil
}

// classifyOutcome tells a skip (busy: a later try may pass) from a
// failure.
func classifyOutcome(err error) string {
	var ref *RemoteRefusal
	switch {
	case errors.Is(err, ErrGuardBusy), errors.Is(err, ErrPushIntentPending), errors.Is(err, store.ErrPullPending),
		errors.Is(err, ErrGCBusy), errors.Is(err, ErrJoinUnapplied), errors.Is(err, ErrPushIntentHere):
		// (A join of the remote's not applied here, which the worker
		// doesn't apply by itself: a manual pull does. A join it would
		// apply but for a remote's unfinished push: a push or a pull
		// settles that.)
		return AutoSkipped
	case errors.As(err, &ref) && ref.onlyBusy():
		return AutoSkipped
	}
	return AutoFailed
}
