package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/proc"
	"github.com/fantashley/pair-tree/internal/store"
)

// LeaseFallback is how long a lease whose agent process couldn't be
// found stays live after its last hook.
const LeaseFallback = 12 * time.Hour

// Session is an agent session's record: sessions/<agent>/<id>.json. It
// is never deleted, so a revert can still revoke it. See docs/DESIGN.md,
// "Session leases" and "Revert and agent sessions".
// MaxEditNoted is the most files a session is marked as looked at for
// an edit note: past it, the session gets no more edit notes.
const MaxEditNoted = 2000

type Session struct {
	ID    string `json:"id"`
	Agent string `json:"agent"`
	// Thread is the thread the session is bound to, and Epoch the
	// thread's revert epoch when it was bound; "" if it never was. A
	// session unbound since (Unbound says why) keeps them, so a revert
	// of that thread still revokes it.
	Thread string `json:"thread,omitempty"`
	Epoch  int64  `json:"epoch"`
	// Checkout is the checkout it was bound in.
	Checkout string    `json:"checkout,omitempty"`
	Bound    time.Time `json:"bound,omitempty"`
	// Lease is the binding's lease, nil once released. Only a session
	// with a live lease records anything.
	Lease *Lease `json:"lease,omitempty"`
	// Unbound says why the session isn't bound, if it isn't: it records
	// nothing until a SessionStart binds it again.
	Unbound string `json:"unbound,omitempty"`
	// Transcript is the agent's own transcript file, if it said.
	Transcript string    `json:"transcript,omitempty"`
	Started    time.Time `json:"started"`
	// Dir is the folder the session last started in (symlinks
	// resolved), as its SessionStart said; "" in records written before
	// it existed.
	Dir string `json:"dir,omitempty"`
	// Updated is when the record was last saved (a revert that revokes
	// the session saves it too). Records written before it existed read
	// it from their file's modification time.
	Updated time.Time `json:"updated,omitempty"`
	// Model is the last model an event of the session's own (not a
	// subagent's, not the person's tool) reported, if any.
	Model string `json:"model,omitempty"`
	// Shared is set while the session isn't recorded because another
	// session's live lease holds the thread: in strict mode its tools
	// are denied. Taking a lease clears it.
	Shared *Shared `json:"shared,omitempty"`
	// Guests are the checkouts the session joined (pair-tree session
	// join): its shell commands may write there, so they are recorded
	// as a guest's. A join lasts while the lease it was made under does.
	Guests []GuestJoin `json:"guests,omitempty"`
	// GuestWarned are the repositories (top-level folders) the session
	// wrote in without their being checkouts, already warned about.
	GuestWarned []string `json:"guest_warned,omitempty"`
	// Handover, while the session is pending (a new conversation bound
	// to a thread that holds another), is the thread chosen for it: its
	// first prompt hands the checkout's worktree over to that thread.
	// See docs/DESIGN.md, "New conversations".
	Handover string `json:"handover,omitempty"`
	// Return is set while the session is returning: bound before, its
	// thread lost the worktree of its checkout only by handovers, and its
	// first prompt hands it back. It is unbound meanwhile, holding no
	// lease. See docs/DESIGN.md, "New conversations".
	Return *Return `json:"return,omitempty"`
	// Continues is the session this one continues under a new ID, when
	// its start said so (session.start's continues). See docs/DESIGN.md,
	// "New conversations".
	Continues string `json:"continues,omitempty"`
	// Label is the first line of the session's first recorded prompt.
	Label string `json:"label,omitempty"`
	// LabelNext says the session's next recorded prompt (not a
	// notification) labels it: set when it binds for the first time. A
	// session bound before labels existed has neither, so a later prompt
	// (perhaps a hand-back's) never labels it.
	LabelNext bool `json:"label_next,omitempty"`
	// Deleted is the revert epoch Thread had when it was deleted,
	// written on every session still bound to it before its folder goes,
	// so the session's revocation outlives the thread (see Revoked). It
	// counts only while Thread is the thread it names. See
	// docs/DESIGN.md, "New conversations".
	Deleted *DeletedBinding `json:"deleted,omitempty"`
}

// DeletedBinding records the epoch of a session's thread when the thread
// was deleted.
type DeletedBinding struct {
	Thread string `json:"thread"`
	Epoch  int64  `json:"epoch"`
}

// deletedEpoch returns the epoch Deleted recorded for the session's
// thread, if it recorded one.
func (s *Session) deletedEpoch() (int64, bool) {
	if s.Deleted == nil || s.Thread == "" || s.Deleted.Thread != s.Thread {
		return 0, false
	}
	return s.Deleted.Epoch, true
}

// DeletedCurrent reports whether the session's thread was deleted while
// the session was bound at its current epoch: it wasn't revoked before
// the thread went.
func DeletedCurrent(s *Session) bool {
	d, ok := s.deletedEpoch()
	return ok && s.Epoch >= d
}

// Return is what a returning session's first prompt hands back: the
// worktree, and the process the session was resumed in (none if it
// couldn't be found), from which alone that prompt counts.
type Return struct {
	Worktree string `json:"worktree"`
	PID      int    `json:"pid,omitempty"`
	Start    string `json:"start,omitempty"`
}

// GuestJoin is a checkout a session joined, under the lease Lease.
type GuestJoin struct {
	Checkout string    `json:"checkout"`
	Worktree string    `json:"worktree"`
	Lease    string    `json:"lease"`
	Joined   time.Time `json:"joined"`
}

// JoinedGuests returns the checkouts the session joined under its
// current lease.
func (s *Session) JoinedGuests() []GuestRef {
	if s.Lease == nil {
		return nil
	}
	var out []GuestRef
	for _, j := range s.Guests {
		if j.Lease == s.Lease.ID {
			out = append(out, GuestRef{Worktree: j.Worktree, Checkout: j.Checkout})
		}
	}
	return out
}

// Shared says why a session isn't recorded when another live session
// holds its thread (see docs/DESIGN.md, "Session leases"): the holder
// (With, Agent), the thread, the checkout the session was refused in,
// and the refused process (PID and Start as a lease names one; none if
// it couldn't be found).
type Shared struct {
	With     string `json:"with"`
	Agent    string `json:"agent"`
	Thread   string `json:"thread"`
	Checkout string `json:"checkout,omitempty"`
	PID      int    `json:"pid,omitempty"`
	Start    string `json:"start,omitempty"`
	// Time is when it was refused.
	Time time.Time `json:"time"`
}

// SharedLive reports whether the shared session's refused process is
// still running (for one that couldn't be found, whether it was refused
// less than LeaseFallback ago).
func (e *Engine) SharedLive(sh *Shared) (bool, error) {
	return e.leaseLive(&Lease{PID: sh.PID, Start: sh.Start, Seen: sh.Time})
}

// Lease names the agent's process: its PID and start time. A lease
// without a process (PID 0) is live until LeaseFallback after Seen, the
// time of its last hook.
type Lease struct {
	// ID is new at each lease the session takes, so the tool windows it
	// opened under an earlier one are abandoned. Leases written before it
	// existed have none.
	ID    string    `json:"id,omitempty"`
	PID   int       `json:"pid,omitempty"`
	Start string    `json:"start,omitempty"`
	Seen  time.Time `json:"seen"`
}

// NewLease returns a new lease on the process p, or one without a
// process if p is nil.
func (e *Engine) NewLease(p *proc.Process) *Lease {
	l := &Lease{ID: store.NewID(store.PrefixLease), Seen: e.now()}
	if p != nil {
		l.PID, l.Start = p.PID, p.Start
	}
	return l
}

// Process returns the lease's process.
func (l *Lease) Process() proc.Process { return proc.Process{PID: l.PID, Start: l.Start} }

// Lease states, as Engine.LeaseState reports them.
const (
	LeaseLive     = "live"
	LeaseStale    = "stale"
	LeaseReleased = "released"
	LeaseRevoked  = "revoked"
	LeaseUnbound  = "unbound"
)

// ErrRevoked is wrapped by errors about a session bound to its thread
// at an older revert epoch: the thread was reverted since, and the
// session can't record or write anything again.
var ErrRevoked = errors.New("was revoked by a revert of its thread")

func (e *Engine) sessionPath(agent, id string) (string, error) {
	return e.s.SessionPath(agent, id)
}

// Session reads the session record, or returns ErrNotFound.
func (e *Engine) Session(agent, id string) (*Session, error) {
	p, err := e.sessionPath(agent, id)
	if err != nil {
		return nil, err
	}
	var s Session
	if err := store.ReadJSON(p, &s); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("session %s: %w", id, ErrNotFound)
		}
		return nil, err
	}
	if s.ID != id || s.Agent != agent {
		return nil, fmt.Errorf("%s names session %s/%s", p, s.Agent, s.ID)
	}
	return &s, nil
}

// SaveSession replaces the session's record. A record bound to a thread
// is written holding that thread's lock; an unbound one by its own
// session's hooks.
func (e *Engine) SaveSession(s *Session) error {
	if s.Lease != nil {
		s.Shared = nil
	}
	s.Updated = e.now()
	p, err := e.sessionPath(s.Agent, s.ID)
	if err != nil {
		return err
	}
	return e.s.WriteJSON(p, s)
}

// editNotedDir is the folder of the session's edit-note marks, beside
// its record: one empty-named file per file looked at.
func (e *Engine) editNotedDir(agent, id string) (string, error) {
	p, err := e.sessionPath(agent, id)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(p, ".json") + ".edit-noted", nil
}

// editNotedName names file's mark.
func editNotedName(file string) string {
	return store.HashBytes([]byte(file))[:32]
}

// EditNoted reports whether file (an absolute path) is marked as looked
// at for an edit note in the session. See docs/DESIGN.md, "Edit notes".
func (e *Engine) EditNoted(agent, id, file string) (bool, error) {
	dir, err := e.editNotedDir(agent, id)
	if err != nil {
		return false, err
	}
	if _, err := os.Lstat(filepath.Join(dir, editNotedName(file))); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// MarkEditNoted marks file as looked at for an edit note in the
// session, and reports whether this call did: false if it was marked
// already, or the session has MaxEditNoted marks. Of calls that race
// for one file, one marks; the limit is counted before the mark is
// made, so calls that race for different files can pass it by a few. It takes no lock and syncs nothing to disk: a mark lost
// in a crash costs one more note.
func (e *Engine) MarkEditNoted(agent, id, file string) (bool, error) {
	dir, err := e.editNotedDir(agent, id)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	if len(ents) >= MaxEditNoted {
		return false, nil
	}
	f, err := os.OpenFile(filepath.Join(dir, editNotedName(file)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	// What it marks, for whoever looks.
	_, werr := f.WriteString(file + "\n")
	return true, errors.Join(werr, f.Close())
}

// Sessions returns every session record, of every agent, oldest first.
func (e *Engine) Sessions() ([]Session, error) {
	root := filepath.Join(e.s.Root(), "sessions")
	agents, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var out []Session
	for _, a := range agents {
		if !a.IsDir() || store.CheckObjectID(a.Name()) != nil {
			continue
		}
		ents, err := os.ReadDir(filepath.Join(root, a.Name()))
		if err != nil {
			return nil, err
		}
		for _, ent := range ents {
			id, ok := strings.CutSuffix(ent.Name(), ".json")
			if !ok || ent.IsDir() || store.IsTemp(ent.Name()) || store.CheckID(id) != nil {
				continue
			}
			s, err := e.Session(a.Name(), id)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if s.Updated.IsZero() {
				if info, err := ent.Info(); err == nil {
					s.Updated = info.ModTime()
				}
			}
			out = append(out, *s)
		}
	}
	slices.SortFunc(out, func(a, b Session) int {
		return cmp.Or(a.Started.Compare(b.Started), cmp.Compare(a.Agent, b.Agent), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}

// ThreadSessions returns the sessions bound to the thread, oldest first.
func (e *Engine) ThreadSessions(thread string) ([]Session, error) {
	all, err := e.Sessions()
	if err != nil {
		return nil, err
	}
	var out []Session
	for _, s := range all {
		if s.Thread == thread {
			out = append(out, s)
		}
	}
	return out, nil
}

// Revoked reports whether the session is bound at an older revert epoch
// than its thread's: the thread's current one, or the one it had when it
// was deleted (Session.Deleted). t is the session's thread, or nil if it
// doesn't exist. Both count when both are known, so a copy of the thread
// from before a revert, pulled back after the delete, revives nothing.
func Revoked(s *Session, t *Thread) bool {
	if s.Thread == "" {
		return false
	}
	if d, ok := s.deletedEpoch(); ok && s.Epoch < d {
		return true
	}
	return t != nil && t.ID == s.Thread && s.Epoch < t.Epoch
}

// markDeletedSessions records thread t's epoch on every session still
// bound to it, before the thread is removed (Session.Deleted). A save
// that fails stops the removal; a retry while the thread exists saves
// each again. The epoch kept for a binding never goes down.
func (e *Engine) markDeletedSessions(t *Thread) error {
	ss, err := e.ThreadSessions(t.ID)
	if err != nil {
		return err
	}
	for i := range ss {
		s := &ss[i]
		// Saved again even when a retry finds it marked: an earlier
		// save may have stopped between its rename and its folder's
		// sync, and the thread mustn't go before the mark is durable.
		epoch := t.Epoch
		if d, ok := s.deletedEpoch(); ok && d > epoch {
			epoch = d
		}
		s.Deleted = &DeletedBinding{Thread: t.ID, Epoch: epoch}
		if err := e.atStep("delete-session"); err != nil {
			return err
		}
		if err := e.SaveSession(s); err != nil {
			return err
		}
	}
	return nil
}

// markDeletedThread runs markDeletedSessions for thread id if it still
// exists (a retry may find it removed already).
func (e *Engine) markDeletedThread(id string) error {
	t, err := e.Thread(id)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return e.markDeletedSessions(t)
}

// LeaseState says whether the session's lease is live, stale (its
// process is gone, or its fallback time ran out), released, or whether
// the session is revoked or unbound. t is the session's thread, or nil
// if it doesn't exist.
func (e *Engine) LeaseState(s *Session, t *Thread) (string, error) {
	switch {
	case s.Thread == "":
		return LeaseUnbound, nil
	case Revoked(s, t):
		return LeaseRevoked, nil
	case t == nil:
		return LeaseUnbound, nil
	case s.Unbound != "":
		return LeaseUnbound, nil
	case s.Lease == nil:
		return LeaseReleased, nil
	}
	live, err := e.leaseLive(s.Lease)
	if err != nil {
		return "", err
	}
	if live {
		return LeaseLive, nil
	}
	return LeaseStale, nil
}

func (e *Engine) leaseLive(l *Lease) (bool, error) {
	if l.PID == 0 {
		return e.now().Sub(l.Seen) < LeaseFallback, nil
	}
	alive := e.ProcessAlive
	if alive == nil {
		alive = proc.Alive
	}
	return alive(l.Process())
}

// sessionThread reads the session's thread, or nil if it has none or it
// is gone.
func (e *Engine) sessionThread(s *Session) (*Thread, error) {
	if s.Thread == "" {
		return nil, nil
	}
	t, err := e.Thread(s.Thread)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return t, err
}

// releaseStaleHeld releases the leases of the given sessions bound to
// thread that are stale or revoked, holding the thread's lock, and
// returns their IDs.
func (e *Engine) releaseStaleHeld(held *store.Locks, thread string, sessions []Session) ([]string, error) {
	if err := e.checkHeld(held, "releasing leases of thread "+thread, []store.LockKey{store.ThreadLock(thread)}); err != nil {
		return nil, err
	}
	t, err := e.Thread(thread)
	if err != nil {
		return nil, err
	}
	var released []string
	for _, s := range sessions {
		cur, err := e.Session(s.Agent, s.ID)
		if err != nil {
			return released, err
		}
		if cur.Thread != thread || cur.Lease == nil {
			continue
		}
		state, err := e.LeaseState(cur, t)
		if err != nil {
			return released, err
		}
		if state != LeaseStale && state != LeaseRevoked {
			continue
		}
		cur.Lease = nil
		if err := e.SaveSession(cur); err != nil {
			return released, err
		}
		released = append(released, cur.ID)
	}
	return released, nil
}

// ReleaseSession releases the session's lease by hand (pair-tree session
// release), holding its thread's lock. Its record stays, so a revert can
// still revoke it; its tool windows are abandoned. changed reports
// whether it held a lease.
//
// The locks are planned from the record. If the record names a thread
// whose lock isn't held when it is read again under them (a SessionStart
// bound it, for the first time or to another thread, in between), it
// plans again: a lease is never cleared without its thread's lock.
func (e *Engine) ReleaseSession(ctx context.Context, agent, id string) (s *Session, changed bool, err error) {
	if _, err := e.Session(agent, id); err != nil {
		return nil, false, err
	}
	plan := func() ([]store.LockKey, error) {
		cur, err := e.Session(agent, id)
		if err != nil || cur.Thread == "" {
			return nil, err
		}
		return []store.LockKey{store.ThreadLock(cur.Thread)}, nil
	}
	for range maxReleaseAttempts {
		replan := false
		err = e.s.WithLocks(ctx, plan, func(held *store.Locks) error {
			if err := e.atStep("release-read"); err != nil {
				return err
			}
			if s, err = e.Session(agent, id); err != nil {
				return err
			}
			if s.Thread != "" && !held.HoldsIn(e.s, store.ThreadLock(s.Thread)) {
				replan = true
				return nil
			}
			if s.Lease == nil {
				return nil
			}
			s.Lease, changed = nil, true
			return e.SaveSession(s)
		})
		if err != nil {
			return nil, false, err
		}
		if !replan {
			return s, changed, nil
		}
	}
	return nil, false, store.ErrLockSetUnstable
}

// maxReleaseAttempts bounds ReleaseSession's plans.
const maxReleaseAttempts = 16

// ErrAmbiguous is wrapped by FindSession's error for a prefix several
// sessions' IDs start with.
var ErrAmbiguous = errors.New("is ambiguous")

// FindSession finds a session by ID among every agent's sessions, or by
// a prefix of its ID that only one session's ID starts with (an ID that
// matches exactly wins over longer ones it is a prefix of).
func (e *Engine) FindSession(id string) (*Session, error) {
	if err := store.CheckID(id); err != nil {
		return nil, err
	}
	all, err := e.Sessions()
	if err != nil {
		return nil, err
	}
	var exact, prefixed []Session
	for _, s := range all {
		switch {
		case s.ID == id:
			exact = append(exact, s)
		case strings.HasPrefix(s.ID, id):
			prefixed = append(prefixed, s)
		}
	}
	found := exact
	if len(found) == 0 {
		found = prefixed
	}
	switch {
	case len(found) == 1:
		return &found[0], nil
	case len(found) == 0:
		return nil, fmt.Errorf("session %s: %w", id, ErrNotFound)
	case len(exact) > 1:
		return nil, fmt.Errorf("session %s exists for several agents", id)
	}
	var names []string
	for _, s := range found {
		names = append(names, s.ID+" ("+s.Agent+")")
	}
	return nil, fmt.Errorf("session %s %w: it starts %d sessions' IDs: %s; give more of the ID", id, ErrAmbiguous, len(found), strings.Join(names, ", "))
}

// SessionStatus is a session with its lease's state, and where it is.
type SessionStatus struct {
	Session
	State string `json:"state"`
	// Folder is the path of the checkout the session is bound in, or for
	// a session that isn't bound (or whose checkout is gone), the folder
	// it started in, if known (for a record from before Dir, the
	// checkout it was refused in, if it says).
	Folder string `json:"folder,omitempty"`
	// Project is the project of the checkout at or above Folder, if any.
	Project string `json:"project,omitempty"`
	// Title is the session's own conversation's: its label (its first
	// prompt's first line), else NewConversation while it is pending,
	// else its thread's title.
	Title string `json:"title,omitempty"`
	// ThreadTitle is its thread's title.
	ThreadTitle string `json:"thread_title,omitempty"`
}

// Ended reports whether the session no longer holds a lease: its state
// is released, revoked or unbound.
func (s *SessionStatus) Ended() bool {
	return s.State != LeaseLive && s.State != LeaseStale
}

// NewConversation is a pending session's title in `session list`: its
// first prompt starts its conversation's thread.
const NewConversation = "(new conversation)"

// ListSessions returns every session with its lease's state, oldest
// first.
func (e *Engine) ListSessions() ([]SessionStatus, error) {
	all, err := e.Sessions()
	if err != nil {
		return nil, err
	}
	places, err := e.checkoutPlaces()
	if err != nil {
		return nil, err
	}
	out := make([]SessionStatus, 0, len(all))
	threads := map[string]*Thread{}
	for _, s := range all {
		t, ok := threads[s.Thread]
		if !ok {
			if t, err = e.sessionThread(&s); err != nil {
				return nil, err
			}
			threads[s.Thread] = t
		}
		state, err := e.LeaseState(&s, t)
		if err != nil {
			return nil, err
		}
		st := SessionStatus{Session: s, State: state}
		if t != nil {
			st.ThreadTitle = t.Title
		}
		switch {
		case s.Label != "":
			st.Title = s.Label
		case s.Handover != "" && s.Unbound == "":
			st.Title = NewConversation
		case t != nil:
			st.Title = t.Title
		}
		pl, bound := places.byID[s.Checkout]
		if bound && (state != LeaseUnbound || s.Dir == "") {
			st.Folder, st.Project = pl.path, pl.project
		} else if s.Dir != "" {
			st.Folder = s.Dir
			st.Project = places.projectAt(s.Dir)
		} else if pl, ok := places.byID[sharedCheckout(&s)]; ok {
			// A record from before Dir, refused in this checkout.
			st.Folder, st.Project = pl.path, pl.project
		}
		out = append(out, st)
	}
	return out, nil
}

func sharedCheckout(s *Session) string {
	if s.Shared == nil {
		return ""
	}
	return s.Shared.Checkout
}

// checkoutPlace is a registered checkout's folder and project.
type checkoutPlace struct {
	path, project string
}

// checkoutPlaces maps the registered checkouts of every worktree that
// isn't tombstoned.
type checkoutPlaces struct {
	byID map[string]checkoutPlace
}

func (e *Engine) checkoutPlaces() (*checkoutPlaces, error) {
	wts, err := e.listWorktrees("", false)
	if err != nil {
		return nil, err
	}
	p := &checkoutPlaces{byID: map[string]checkoutPlace{}}
	for _, w := range wts {
		for _, ref := range w.Checkouts {
			p.byID[ref.ID] = checkoutPlace{ref.Path, w.Project}
		}
	}
	return p, nil
}

// projectAt returns the project of the checkout at or above dir (the
// deepest one), or "".
func (p *checkoutPlaces) projectAt(dir string) string {
	best, project := -1, ""
	for _, pl := range p.byID {
		if within(dir, pl.path) && len(pl.path) > best {
			best, project = len(pl.path), pl.project
		}
	}
	return project
}

// within reports whether path is dir or below it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// ProjectAt returns the project of the checkout at or above dir, or
// wraps ErrNotCheckout.
func (e *Engine) ProjectAt(dir string) (string, error) {
	w, _, err := e.FindCheckout(dir)
	if err != nil {
		return "", err
	}
	return w.Project, nil
}
