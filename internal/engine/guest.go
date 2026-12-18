package engine

import (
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

	"github.com/fantashley/pair-tree/internal/store"
)

// GuestsFile is a worktree's guests.json: the guest windows open on its
// checkouts, the suspects they left, and the checkouts a failed sync
// left dirty. See docs/DESIGN.md, "Guest checkouts".
const GuestsFile = "guests.json"

// Guests is a worktree's guests.json. It is changed only under the
// worktree's lock.
type Guests struct {
	// Windows are the guest windows, keyed by GuestKey.
	Windows map[string]GuestWindow `json:"windows,omitempty"`
	// Suspects are guest tools that may still be writing although their
	// windows were captured as abandoned, keyed as their windows were.
	Suspects map[string]Suspect `json:"suspects,omitempty"`
	// Dirty are the checkouts whose last sync failed while their writers
	// couldn't be credited: the next sync that succeeds records what it
	// finds as unknown.
	Dirty []string `json:"dirty,omitempty"`
	// Settled are the keys of the latest guest windows their tools'
	// ends settled (at most maxGuestSettled), so a repeated or resumed
	// end doesn't take them for a start that recorded nothing.
	Settled []string `json:"settled,omitempty"`
}

// empty reports whether nothing is left, so the file can go.
func (g *Guests) empty() bool {
	return len(g.Windows) == 0 && len(g.Suspects) == 0 && len(g.Dirty) == 0 && len(g.Settled) == 0
}

// GuestWindow is a guest session's tool window on a checkout of a
// worktree its thread doesn't own.
type GuestWindow struct {
	Checkout string `json:"checkout"`
	// Thread is the guest session's thread, which its edits credit.
	Thread  string `json:"thread"`
	Session string `json:"session"`
	Agent   string `json:"agent"`
	// Call is the tool call: its window in Thread's turn.json.
	Call string `json:"call"`
	// Lease is the session's lease when it opened.
	Lease *Lease `json:"lease,omitempty"`
	// Actor is ActorHuman for the person's tool.
	Actor string `json:"actor,omitempty"`
	Model string `json:"model,omitempty"`
	// Turn is the turn its work is credited to: its window's.
	Turn   int64     `json:"turn,omitempty"`
	Opened time.Time `json:"opened"`
	// Ending says its tool's end began settling it: an end retried
	// after that may find edits made since its sync, so it credits
	// nothing.
	Ending bool `json:"ending,omitempty"`
}

// IsAgent reports whether the window is an agent's tool.
func (gw GuestWindow) IsAgent() bool { return gw.Actor != ActorHuman }

// Suspect is a tool that may still be writing although no window of it
// is open: an agent window captured as abandoned while its session's
// process still ran. It lasts until its late tool.end, or until that
// process is gone (Lease no longer live).
type Suspect struct {
	// Checkout is a guest suspect's checkout; an owner's covers every
	// checkout of its thread's worktrees.
	Checkout string    `json:"checkout,omitempty"`
	Thread   string    `json:"thread"`
	Session  string    `json:"session"`
	Agent    string    `json:"agent"`
	Call     string    `json:"call"`
	Lease    Lease     `json:"lease"`
	Since    time.Time `json:"since"`
	// Guests are, for a guest session's own suspect (in its thread's
	// turn.json), the checkouts its window wrote in as a guest: its
	// late tool.end syncs them.
	Guests []GuestRef `json:"guests,omitempty"`
}

// GuestKey is the key of a guest window: checkout/agent/session/call.
func GuestKey(checkout, agent, session, call string) string {
	return checkout + "/" + agent + "/" + session + "/" + call
}

// GuestRef names a guest window's worktree and checkout, as the guest
// session's own window lists them.
type GuestRef struct {
	Worktree string `json:"worktree"`
	Checkout string `json:"checkout"`
}

// Guests reads the worktree's guests.json; a missing one is empty.
func (e *Engine) Guests(wt string) (*Guests, error) {
	p, err := e.worktreePath(wt, GuestsFile)
	if err != nil {
		return nil, err
	}
	var g Guests
	if err := store.ReadJSON(p, &g); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return &Guests{}, nil
		}
		return nil, err
	}
	return &g, nil
}

// saveGuestsHeld replaces the worktree's guests.json, or removes it when
// empty. The caller holds the worktree's lock.
func (e *Engine) saveGuestsHeld(held *store.Locks, wt string, g *Guests) error {
	if err := e.checkHeld(held, "saving the guests of "+wt, []store.LockKey{store.WorktreeLock(wt)}); err != nil {
		return err
	}
	p, err := e.worktreePath(wt, GuestsFile)
	if err != nil {
		return err
	}
	if g.empty() {
		return e.s.RemoveFile(p)
	}
	return e.s.WriteJSON(p, g)
}

// GuestLocks returns the locks a guest session's hook takes for a
// checkout it writes in as a guest, besides its own thread's: the
// checkout's, its worktree's, and its owner thread's unless that is
// thread.
func (e *Engine) GuestLocks(thread string, ref GuestRef) ([]store.LockKey, error) {
	keys := []store.LockKey{store.CheckoutLock(ref.Checkout), store.WorktreeLock(ref.Worktree)}
	w, err := e.Worktree(ref.Worktree)
	if errors.Is(err, ErrNotFound) {
		return keys, nil
	}
	if err != nil {
		return nil, err
	}
	if w.Owner != "" && w.Owner != thread {
		keys = append(keys, store.ThreadLock(w.Owner))
	}
	if w.PendingEvent != nil || w.Handover != nil {
		// A guest's sync finishes them first.
		keys = append(keys, w.ownerEventLocks()...)
	}
	return store.SortLockKeys(keys), nil
}

// GuestStatus is a guest window with why it is abandoned, if it is, and
// whether its session's window is interrupted.
type GuestStatus struct {
	Key string `json:"key"`
	GuestWindow
	Abandoned   string `json:"abandoned,omitempty"`
	Interrupted bool   `json:"interrupted,omitempty"`
}

// guestStatus judges a guest window by its session's own window in its
// thread's turn.json, read without its lock: the guest window is
// abandoned when that window is gone or abandoned.
func (e *Engine) guestStatus(key string, gw GuestWindow) (GuestStatus, error) {
	gs := GuestStatus{Key: key, GuestWindow: gw}
	if CheckThreadID(gw.Thread) != nil {
		gs.Abandoned = "its thread is not valid"
		return gs, nil
	}
	if _, err := e.Thread(gw.Thread); errors.Is(err, ErrNotFound) {
		gs.Abandoned = "its thread was deleted"
		return gs, nil
	} else if err != nil {
		return gs, err
	}
	t, err := e.Turn(gw.Thread)
	if err != nil {
		return gs, err
	}
	w, ok := t.Windows[gw.Call]
	if !ok || w.Session != gw.Session || w.Agent != gw.Agent || gw.Lease != nil && w.Lease != gw.Lease.ID {
		gs.Abandoned = "its session's tool window was closed"
		return gs, nil
	}
	statuses, _, err := e.windowStatuses(gw.Thread, &Turn{Open: t.Open, Windows: map[string]Window{gw.Call: w}, Subagents: t.Subagents}, "", reasonTurnEnded)
	if err != nil {
		return gs, err
	}
	gs.Abandoned, gs.Interrupted = statuses[0].Abandoned, w.Interrupted
	return gs, nil
}

// GuestWindowsAt returns the guest windows on the checkout of w, judged.
func (e *Engine) GuestWindowsAt(w *Worktree, checkout string) ([]GuestStatus, error) {
	g, err := e.Guests(w.ID)
	if err != nil {
		return nil, err
	}
	var out []GuestStatus
	for _, key := range slices.Sorted(maps.Keys(g.Windows)) {
		gw := g.Windows[key]
		if gw.Checkout != checkout {
			continue
		}
		gs, err := e.guestStatus(key, gw)
		if err != nil {
			return nil, err
		}
		out = append(out, gs)
	}
	return out, nil
}

// suspectLive reports whether a suspect's tool may still be writing: its
// session's process still runs.
func (e *Engine) suspectLive(s Suspect) (bool, error) {
	l := s.Lease
	if l.PID == 0 && l.Seen.IsZero() {
		l.Seen = s.Since
	}
	return e.leaseLive(&l)
}

// suspectOf returns the suspect an abandoned agent window of a session
// leaves, or nil if the process of the lease it opened under is gone:
// lease is that lease, if known, else the session's lease now.
func (e *Engine) suspectOf(thread, agent, session, call string, lease *Lease, checkout string) (*Suspect, error) {
	if lease == nil {
		s, err := e.Session(agent, session)
		if errors.Is(err, ErrNotFound) || errors.Is(err, store.ErrInvalidID) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if s.Lease == nil {
			return nil, nil
		}
		lease = s.Lease
	}
	su := &Suspect{Checkout: checkout, Thread: thread, Session: session, Agent: agent, Call: call, Lease: *lease, Since: e.now()}
	live, err := e.suspectLive(*su)
	if err != nil || !live {
		return nil, err
	}
	return su, nil
}

// writerView is who may be writing in a checkout: its writers (the
// sessions with agent windows open on it that aren't abandoned, keyed
// agent/session), whether one of their windows is interrupted, the
// threads of live suspects, and its live guest windows (any actor).
type writerView struct {
	writers     map[string]*writer
	interrupted bool
	// ending says a guest window whose end began settling is open.
	ending   bool
	suspects []suspectRef
	guests   []GuestStatus
}

// suspectRef is a tool that may be writing: its thread, session and
// the lease its window opened under.
type suspectRef struct {
	thread, agent, session, lease string
}

type writer struct {
	thread, agent, session string
	models                 []string
	turns                  []int64
	leases                 []string
	guest                  bool
}

// owns reports whether the suspect is the writer's own: the same
// session, under a lease its windows opened under.
func (wr *writer) owns(su suspectRef) bool {
	return su.agent == wr.agent && su.session == wr.session && slices.Contains(wr.leases, su.lease)
}

func (wr *writer) event() int64 {
	if len(wr.turns) == 0 {
		return 0
	}
	for _, t := range wr.turns[1:] {
		if t != wr.turns[0] {
			return 0
		}
	}
	return wr.turns[0]
}

// removeAbandonedGuests removes the abandoned guest windows on the
// checkout (every checkout if co is ""), recording a suspect for each
// whose session's process still runs, and the dead suspects, in one
// write of guests.json. It returns what it removed. The caller holds
// the worktree's lock.
func (e *Engine) removeAbandonedGuests(held *store.Locks, w *Worktree, g *Guests, co string) ([]GuestStatus, error) {
	var removed []GuestStatus
	changed := false
	for _, key := range slices.Sorted(maps.Keys(g.Windows)) {
		gw := g.Windows[key]
		if co != "" && gw.Checkout != co {
			continue
		}
		gs, err := e.guestStatus(key, gw)
		if err != nil {
			return nil, err
		}
		if gs.Abandoned == "" {
			continue
		}
		removed = append(removed, gs)
		delete(g.Windows, key)
		changed = true
		// What its tool wrote isn't anyone's: the sync that removes it
		// records it as unknown, even if it is interrupted.
		if !slices.Contains(g.Dirty, gw.Checkout) {
			g.Dirty = append(g.Dirty, gw.Checkout)
		}
		if !gw.IsAgent() {
			continue
		}
		su, err := e.suspectOf(gw.Thread, gw.Agent, gw.Session, gw.Call, gw.Lease, gw.Checkout)
		if err != nil {
			return nil, err
		}
		if su != nil {
			if g.Suspects == nil {
				g.Suspects = map[string]Suspect{}
			}
			g.Suspects[key] = *su
		}
	}
	for key, su := range g.Suspects {
		live, err := e.suspectLive(su)
		if err != nil {
			return nil, err
		}
		if !live {
			// What it wrote before it stopped may not be synced yet.
			delete(g.Suspects, key)
			if !slices.Contains(g.Dirty, su.Checkout) {
				g.Dirty = append(g.Dirty, su.Checkout)
			}
			changed = true
		}
	}
	if !changed {
		return nil, nil
	}
	return removed, e.saveGuestsHeld(held, w.ID, g)
}

// writersAt reads who may be writing in the checkout co of w: the owner
// thread's windows and suspects, and the guest windows and suspects on
// co. Abandoned guest windows have been removed.
func (e *Engine) writersAt(w *Worktree, g *Guests, co, settling string) (*writerView, error) {
	v := &writerView{writers: map[string]*writer{}}
	add := func(thread, agent, session, model string, turn int64, lease string, guest bool) {
		key := agent + "/" + session
		wr := v.writers[key]
		if wr == nil {
			wr = &writer{thread: thread, agent: agent, session: session, guest: guest}
			v.writers[key] = wr
		}
		wr.models = append(wr.models, model)
		wr.turns = append(wr.turns, turn)
		wr.leases = append(wr.leases, lease)
	}
	if w.Owner != "" {
		t, err := e.Turn(w.Owner)
		if err != nil {
			return nil, err
		}
		if len(t.Windows) > 0 {
			statuses, _, err := e.windowStatuses(w.Owner, t, "", reasonTurnEnded)
			if err != nil {
				return nil, err
			}
			for _, ws := range statuses {
				if !ws.IsAgent() {
					continue
				}
				if ws.Abandoned != "" {
					// Not captured yet: its tool may still be writing.
					v.suspects = append(v.suspects, suspectRef{w.Owner, ws.Agent, ws.Session, ws.Lease})
					continue
				}
				v.interrupted = v.interrupted || ws.Interrupted
				add(w.Owner, ws.Agent, ws.Session, ws.Model, ws.Turn, ws.Lease, false)
			}
		}
		if t.Closing != nil {
			for _, ws := range t.Closing.Windows {
				if ws.IsAgent() {
					v.suspects = append(v.suspects, suspectRef{w.Owner, ws.Agent, ws.Session, ws.Lease})
				}
			}
		}
		// A dead owner suspect counts until a sync of all the owner's
		// checkouts drops it: what it wrote may not be synced yet.
		for _, su := range t.Suspects {
			v.suspects = append(v.suspects, suspectRef{su.Thread, su.Agent, su.Session, su.Lease.ID})
		}
	}
	for _, key := range slices.Sorted(maps.Keys(g.Windows)) {
		gw := g.Windows[key]
		if gw.Checkout != co {
			continue
		}
		gs, err := e.guestStatus(key, gw)
		if err != nil {
			return nil, err
		}
		if gs.Abandoned != "" {
			continue
		}
		v.guests = append(v.guests, gs)
		if gw.Ending && key != settling {
			// An end stopped after its sync: what is there since may be
			// anyone's. Only that end's own settling sync claims it.
			v.ending = true
		}
		if gw.IsAgent() {
			v.interrupted = v.interrupted || gs.Interrupted
			lease := ""
			if gw.Lease != nil {
				lease = gw.Lease.ID
			}
			add(gw.Thread, gw.Agent, gw.Session, gw.Model, gw.Turn, lease, true)
		}
	}
	for _, su := range g.Suspects {
		if su.Checkout == co {
			v.suspects = append(v.suspects, suspectRef{su.Thread, su.Agent, su.Session, su.Lease.ID})
		}
	}
	return v, nil
}

// guestSync is what a sync of a checkout with guests in play decided:
// whom it credits, and whether a failure leaves the checkout dirty.
type guestSync struct {
	g        *Guests
	co       string
	wt       string
	uncredit bool // the writers couldn't be credited
	dirty    bool // the checkout was dirty
}

// decideGuests applies the guest rules (docs/DESIGN.md, "Guest
// checkouts") to a sync of the checkout co of w: it removes abandoned
// guest windows, refuses a sync that isn't a hook's while a guest window
// is open, and sets opts' author, thread and event. It returns nil when
// no guest is in play, leaving opts as they are. The caller holds the
// checkout's, worktree's and owner's locks.
func (e *Engine) decideGuests(held *store.Locks, w *Worktree, co string, opts *SyncOptions) (*guestSync, error) {
	g, err := e.Guests(w.ID)
	if err != nil {
		return nil, err
	}
	dirty := slices.Contains(g.Dirty, co)
	inPlay := opts.GuestThread != "" || dirty
	for _, gw := range g.Windows {
		inPlay = inPlay || gw.Checkout == co
	}
	for _, su := range g.Suspects {
		inPlay = inPlay || su.Checkout == co
	}
	if !inPlay {
		return nil, nil
	}
	if _, err := e.removeAbandonedGuests(held, w, g, co); err != nil {
		return nil, err
	}
	dirty = slices.Contains(g.Dirty, co)
	v, err := e.writersAt(w, g, co, opts.settling)
	if err != nil {
		return nil, err
	}
	gs := &guestSync{g: g, co: co, wt: w.ID, dirty: dirty}
	if !opts.Hook {
		if len(v.guests) > 0 {
			var open []string
			for _, gw := range v.guests {
				tool := "a tool"
				open = append(open, fmt.Sprintf("%s (%s, %s session %s of thread %s, open since %s)", tool, gw.Call, gw.Agent, gw.Session, gw.Thread,
					gw.Opened.Local().Format(time.TimeOnly)))
			}
			return nil, fmt.Errorf("checkout %s: %w: a guest tool is open: %s; it may be writing, so this sync records nothing: its hooks sync when the tool finishes",
				co, ErrToolRunning, strings.Join(open, ", "))
		}
		// The person, unless a guest's suspect may be writing.
		for _, su := range v.suspects {
			if su.thread != w.Owner {
				gs.uncredit = true
			}
		}
		if gs.uncredit || dirty {
			opts.setUnknown()
		}
		return gs, nil
	}
	self := opts.Session
	var credit *writer
	switch {
	case opts.Unknown:
		gs.uncredit = true
	case len(v.writers) > 1 || v.interrupted || v.ending:
		gs.uncredit = true
	case len(v.writers) == 1:
		for _, wr := range v.writers {
			credit = wr
		}
	}
	// A suspect of another thread than the one credited may have
	// written what the sync finds.
	if !gs.uncredit {
		// A writer is credited only if every suspect is its own; the
		// person, only if no guest's suspect is in play (whoever syncs)
		// and, for a guest's sync, no suspect at all.
		for _, su := range v.suspects {
			switch {
			case credit != nil:
				gs.uncredit = gs.uncredit || !credit.owns(su)
			default:
				gs.uncredit = gs.uncredit || su.thread != w.Owner || opts.GuestThread != ""
			}
		}
	}
	switch {
	case gs.uncredit || dirty:
		opts.setUnknown()
	case credit == nil:
		if opts.GuestThread != "" {
			// A guest's sync with no writer: the person's.
			*opts = SyncOptions{Hook: true, IfChanged: opts.IfChanged, Revert: opts.Revert}
		}
	case credit.guest && credit.thread == opts.GuestThread && self == credit.agent+"/"+credit.session:
		// The guest's own sync: its hook chose author and turn.
		th := credit.thread
		opts.thread, opts.guest = &th, true
		if opts.Agent == "" {
			opts.Agent, opts.Model, opts.Author = credit.agent, CommonModel(credit.models), ""
		}
		if opts.Event == nil && !opts.InTurn {
			ev := credit.event()
			opts.Event = &ev
		}
	case credit.guest || opts.GuestThread != "":
		// Another session's writes: credit them as its own windows say.
		th, ev := credit.thread, credit.event()
		*opts = SyncOptions{Hook: true, IfChanged: opts.IfChanged, Revert: opts.Revert,
			Agent: credit.agent, Model: CommonModel(credit.models), Event: &ev}
		opts.thread, opts.guest = &th, credit.guest
	}
	return gs, nil
}

// setUnknown makes the sync attribute its edits to no one, crediting no
// thread and no turn.
func (o *SyncOptions) setUnknown() {
	none := ""
	*o = SyncOptions{Hook: o.Hook, IfChanged: o.IfChanged, Revert: o.Revert, Resolve: o.Resolve, Unknown: true}
	o.thread = &none
}

// finish records what the sync's outcome says about the checkout: a
// failure while its writers couldn't be credited leaves it dirty; a
// success clears that.
func (gs *guestSync) finish(e *Engine, held *store.Locks, failed bool) error {
	if gs == nil {
		return nil
	}
	switch {
	case failed && !gs.dirty:
		gs.g.Dirty = append(gs.g.Dirty, gs.co)
	case !failed && gs.dirty:
		gs.g.Dirty = slices.DeleteFunc(gs.g.Dirty, func(c string) bool { return c == gs.co })
	default:
		return nil
	}
	return e.saveGuestsHeld(held, gs.wt, gs.g)
}

// AddGuestWindowHeld records a guest window on its checkout of wt. The
// caller holds the worktree's lock, and has written the session's own
// window listing it first.
func (e *Engine) AddGuestWindowHeld(held *store.Locks, wt string, gw GuestWindow) error {
	g, err := e.Guests(wt)
	if err != nil {
		return err
	}
	if g.Windows == nil {
		g.Windows = map[string]GuestWindow{}
	}
	g.Windows[GuestKey(gw.Checkout, gw.Agent, gw.Session, gw.Call)] = gw
	return e.saveGuestsHeld(held, wt, g)
}

// GuestWindow returns the guest window key on wt, if it is recorded.
func (e *Engine) GuestWindow(wt, key string) (*GuestWindow, error) {
	g, err := e.Guests(wt)
	if err != nil {
		return nil, err
	}
	gw, ok := g.Windows[key]
	if !ok {
		return nil, nil
	}
	return &gw, nil
}

// RemoveGuestHeld removes the guest window key, and the suspect with
// that key, from wt's guests.json. The caller holds the worktree's lock.
func (e *Engine) RemoveGuestHeld(held *store.Locks, wt, key string) error {
	g, err := e.Guests(wt)
	if err != nil {
		return err
	}
	_, w := g.Windows[key]
	_, s := g.Suspects[key]
	if !w && !s {
		return nil
	}
	if s {
		// What it wrote before it stopped may not be synced yet.
		if co := g.Suspects[key].Checkout; !slices.Contains(g.Dirty, co) {
			g.Dirty = append(g.Dirty, co)
		}
	}
	delete(g.Windows, key)
	delete(g.Suspects, key)
	return e.saveGuestsHeld(held, wt, g)
}

// HasGuestSuspect reports whether wt's guests.json has the suspect key.
func (e *Engine) HasGuestSuspect(wt, key string) (bool, error) {
	g, err := e.Guests(wt)
	if err != nil {
		return false, err
	}
	_, ok := g.Suspects[key]
	return ok, nil
}

// checkNoGuestsHeld closes the abandoned guest windows on every checkout
// of w and refuses while one is still open: attach, detach, revert,
// delete and workspace remove call it. The caller holds the worktree's
// lock.
func (e *Engine) checkNoGuestsHeld(held *store.Locks, w *Worktree) error {
	g, err := e.Guests(w.ID)
	if err != nil || len(g.Windows) == 0 {
		return err
	}
	if _, err := e.removeAbandonedGuests(held, w, g, ""); err != nil {
		return err
	}
	return guestsOpenError(w.ID, g)
}

// CheckNoGuests refuses while a guest window is open on a checkout of w,
// counting abandoned ones too: for callers that can't remove them.
func (e *Engine) CheckNoGuests(w *Worktree) error {
	g, err := e.Guests(w.ID)
	if err != nil {
		return err
	}
	return guestsOpenError(w.ID, g)
}

func guestsOpenError(wt string, g *Guests) error {
	if len(g.Windows) == 0 {
		return nil
	}
	var open []string
	for _, key := range slices.Sorted(maps.Keys(g.Windows)) {
		gw := g.Windows[key]
		open = append(open, fmt.Sprintf("%s session %s of thread %s (%s)", gw.Agent, gw.Session, gw.Thread, gw.Call))
	}
	return fmt.Errorf("worktree %s: %w: a guest tool window is open (%s); wait for it to finish, or `pair-tree sync` once it is abandoned",
		wt, ErrToolRunning, strings.Join(open, ", "))
}

// pruneSuspects drops the thread's suspects whose process is gone, and
// its unsettled calls whose session's process is (no retry of their
// end can come), and reports whether it dropped any.
func (e *Engine) pruneSuspects(t *Turn) (bool, error) {
	n, m := len(t.Suspects), len(t.Unsettled)
	var keep []Suspect
	for _, su := range t.Suspects {
		live, err := e.suspectLive(su)
		if err != nil {
			return false, err
		}
		if live {
			keep = append(keep, su)
		}
	}
	var left []UnsettledCall
	for _, u := range t.Unsettled {
		live, err := e.unsettledLive(u)
		if err != nil {
			return false, err
		}
		if live {
			left = append(left, u)
		}
	}
	t.Suspects, t.Unsettled = keep, left
	return len(keep) != n || len(left) != m, nil
}

// unsettledLive reports whether an unsettled call's end may still be
// retried: its session's process still runs. The session's lease now,
// if it is still the one the end ran under, is what says so (its Seen
// is renewed by later hooks, as the copy kept with the call isn't).
func (e *Engine) unsettledLive(u UnsettledCall) (bool, error) {
	l := u.Lease
	if parts := strings.SplitN(u.Call, "/", 3); len(parts) == 3 && l.ID != "" {
		s, err := e.Session(parts[0], parts[1])
		switch {
		case errors.Is(err, ErrNotFound) || errors.Is(err, store.ErrInvalidID):
		case err != nil:
			return false, err
		case s.Lease != nil && s.Lease.ID == l.ID:
			l = *s.Lease
		}
	}
	return e.suspectLive(Suspect{Lease: l, Since: u.Since})
}

// ClearSuspectHeld drops the thread's suspect for the call of the
// session: its late tool.end shows it stopped. The caller holds the
// thread's lock.
func (e *Engine) ClearSuspectHeld(held *store.Locks, thread, agent, session, call string) error {
	t, err := e.Turn(thread)
	if err != nil {
		return err
	}
	n := len(t.Suspects)
	t.Suspects = slices.DeleteFunc(t.Suspects, func(su Suspect) bool {
		return su.Agent == agent && su.Session == session && su.Call == call
	})
	if len(t.Suspects) == n {
		return nil
	}
	return e.SaveTurnHeld(held, thread, t)
}

// holdsGuest reports whether held has what syncing the guest checkout
// ref needs: its checkout's, worktree's and owner's locks.
func (e *Engine) holdsGuest(held *store.Locks, thread string, ref GuestRef) bool {
	keys, err := e.GuestLocks(thread, ref)
	if err != nil {
		return false
	}
	for _, k := range keys {
		if !held.HoldsIn(e.s, k) {
			return false
		}
	}
	return true
}

// closeGuestsOfHeld removes the guest windows of the thread's windows a
// capture closed as abandoned, where held covers them (a hook of the
// thread's session holds them; otherwise they are left to whoever next
// syncs their checkouts, which finds them abandoned), and syncs each of
// those checkouts, recording what it finds as unknown.
func (e *Engine) closeGuestsOfHeld(ctx context.Context, held *store.Locks, thread string, closed []WindowStatus) error {
	for _, ws := range closed {
		for _, ref := range ws.Guests {
			if !e.holdsGuest(held, thread, ref) {
				continue
			}
			w, err := e.Worktree(ref.Worktree)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			g, err := e.Guests(w.ID)
			if err != nil {
				return err
			}
			key := GuestKey(ref.Checkout, ws.Agent, ws.Session, ws.ToolUse)
			gw, ok := g.Windows[key]
			if !ok {
				continue
			}
			delete(g.Windows, key)
			if !slices.Contains(g.Dirty, gw.Checkout) {
				g.Dirty = append(g.Dirty, gw.Checkout)
			}
			if gw.IsAgent() && ws.Abandoned != reasonTurnEnded {
				su, err := e.suspectOf(thread, gw.Agent, gw.Session, gw.Call, gw.Lease, gw.Checkout)
				if err != nil {
					return err
				}
				if su != nil {
					if g.Suspects == nil {
						g.Suspects = map[string]Suspect{}
					}
					g.Suspects[key] = *su
				}
			}
			if err := e.saveGuestsHeld(held, w.ID, g); err != nil {
				return err
			}
			// A failure leaves the checkout dirty: its next sync records
			// as unknown.
			e.SyncHeld(ctx, held, gw.Checkout, SyncOptions{Hook: true, Unknown: true, IfChanged: true})
		}
	}
	return nil
}

// SettleGuestHeld syncs the guest checkout ref at the end of the tool
// call of the session (agent/session), and removes its guest window
// unless keep (the tool runs on in the background). The sync credits the
// session (opts: its agent, model and turn) only if the guest window is
// still recorded under lease; otherwise the tool may have written there
// unseen, and the sync records what it finds as unknown (and its late
// end clears its suspect). The caller holds GuestLocks(thread, ref) and
// ThreadLocks(thread).
func (e *Engine) SettleGuestHeld(ctx context.Context, held *store.Locks, thread string, ref GuestRef, agent, session, call, lease string, opts SyncOptions, mode SettleMode) (*SyncResult, error) {
	key := GuestKey(ref.Checkout, agent, session, call)
	g, err := e.Guests(ref.Worktree)
	if err != nil {
		return nil, err
	}
	var gw *GuestWindow
	if w, ok := g.Windows[key]; ok {
		gw = &w
	} else if slices.Contains(g.Settled, key) {
		// Settled already (a repeated end, or one interrupted after
		// this target): nothing of it is left to sync here.
		return nil, nil
	}
	opts.Hook, opts.IfChanged = true, true
	opts.GuestThread, opts.Session = thread, agent+"/"+session
	claimed := gw != nil && gw.Checkout == ref.Checkout && (gw.Lease == nil || gw.Lease.ID == lease) && !gw.Ending
	if claimed && mode == SettleClose {
		opts.settling = key
		// Recorded before the sync, so that a retried end, if this one
		// stops before the window is settled, credits nothing.
		g.Windows[key] = func() GuestWindow { w := *gw; w.Ending = true; return w }()
		if err := e.saveGuestsHeld(held, ref.Worktree, g); err != nil {
			return nil, err
		}
	}
	if claimed {
		// Credited as the session's windows on this checkout say (its
		// writer in decideGuests: their common model, the turn they
		// share, or the person's for a person's tool with none open),
		// not as its own thread's other windows would.
		opts.Agent, opts.Model, opts.Author, opts.Event, opts.InTurn = "", "", "", nil, false
	} else {
		// Its start recorded nothing here: what it wrote is no one's.
		// The guest's context stays, so a failure marks the checkout
		// dirty.
		opts.setUnknown()
		opts.GuestThread, opts.Session = thread, agent+"/"+session
	}
	res, err := e.SyncHeld(ctx, held, ref.Checkout, opts)
	if err == nil {
		// Tests stop here, as a crash between the sync and the
		// settlement would.
		if ferr := e.failAt("guest-settle"); ferr != nil {
			return res, ferr
		}
	}
	switch mode {
	case SettleKeep:
		// It runs on: its window (or suspect) stays.
		return res, err
	case SettleSuspect:
		if rerr := e.suspectGuestHeld(held, ref.Worktree, key); rerr != nil && err == nil {
			err = rerr
		}
		return res, err
	}
	if rerr := e.settleGuestKeyHeld(held, ref.Worktree, key, err == nil); rerr != nil && err == nil {
		err = rerr
	}
	return res, err
}

// SettleMode says what SettleGuestHeld does with the guest window once
// it synced.
type SettleMode int

const (
	// SettleClose removes it: its tool ended.
	SettleClose SettleMode = iota
	// SettleKeep keeps it: its tool runs on in the background.
	SettleKeep
	// SettleSuspect replaces it with a suspect: its tool runs on, but its
	// session's window can't stay open.
	SettleSuspect
)

// maxGuestSettled is how many settled guest keys guests.json remembers.
const maxGuestSettled = 64

// settleGuestKeyHeld removes the guest window (or suspect) key and
// remembers it settled, in one write; synced says its late end's sync
// of the checkout succeeded. The caller holds the worktree's lock.
func (e *Engine) settleGuestKeyHeld(held *store.Locks, wt, key string, synced bool) error {
	g, err := e.Guests(wt)
	if err != nil {
		return err
	}
	if su, ok := g.Suspects[key]; ok && !synced && !slices.Contains(g.Dirty, su.Checkout) {
		// What it wrote before it stopped may not be synced yet.
		g.Dirty = append(g.Dirty, su.Checkout)
	}
	delete(g.Windows, key)
	delete(g.Suspects, key)
	// Only a key whose sync succeeded is settled: a failed one's retried
	// end syncs the checkout again (crediting no one).
	if synced && !slices.Contains(g.Settled, key) {
		g.Settled = append(g.Settled, key)
		if n := len(g.Settled); n > maxGuestSettled {
			g.Settled = slices.Clone(g.Settled[n-maxGuestSettled:])
		}
	}
	return e.saveGuestsHeld(held, wt, g)
}

// suspectGuestHeld replaces the guest window key with a suspect. The
// caller holds the worktree's lock.
func (e *Engine) suspectGuestHeld(held *store.Locks, wt, key string) error {
	g, err := e.Guests(wt)
	if err != nil {
		return err
	}
	gw, ok := g.Windows[key]
	if !ok {
		return nil
	}
	delete(g.Windows, key)
	su := Suspect{Checkout: gw.Checkout, Thread: gw.Thread, Session: gw.Session, Agent: gw.Agent, Call: gw.Call, Since: e.now()}
	if gw.Lease != nil {
		su.Lease = *gw.Lease
	}
	if g.Suspects == nil {
		g.Suspects = map[string]Suspect{}
	}
	g.Suspects[key] = su
	return e.saveGuestsHeld(held, wt, g)
}

// Target is a checkout a tool may write in, as ResolveTargets finds it.
type Target struct {
	GuestRef
	// Owner is the worktree's owner thread, "" if detached.
	Owner string
	// ReservedBy is the revert that reserves the worktree, if any.
	ReservedBy string
}

// ResolveTargets returns the checkouts the paths are in (relative ones
// are relative to cwd), each resolved from its nearest existing folder,
// and the folders of the paths in no checkout. A path that can't be
// resolved is skipped.
func (e *Engine) ResolveTargets(paths []string, cwd string) ([]Target, []string, error) {
	if len(paths) == 0 {
		return nil, nil, nil
	}
	wts, err := e.listWorktrees("", false)
	if err != nil {
		return nil, nil, err
	}
	type hit struct {
		w   *Worktree
		ref CheckoutRef
	}
	byPath := map[string]hit{}
	for i := range wts {
		for _, ref := range wts[i].Checkouts {
			byPath[ref.Path] = hit{&wts[i], ref}
		}
	}
	var out []Target
	var none []string
	seen := map[string]bool{}
	for _, p := range paths {
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) {
			if cwd == "" {
				continue
			}
			p = filepath.Join(cwd, p)
		}
		dir := filepath.Clean(p)
		for {
			if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
				break
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			continue
		}
		found := false
		for d := real; ; d = filepath.Dir(d) {
			if h, ok := byPath[d]; ok {
				found = true
				if !seen[h.ref.ID] {
					seen[h.ref.ID] = true
					out = append(out, Target{GuestRef: GuestRef{Worktree: h.w.ID, Checkout: h.ref.ID}, Owner: h.w.Owner, ReservedBy: h.w.ReservedBy})
				}
				break
			}
			if parent := filepath.Dir(d); parent == d {
				break
			}
		}
		if !found && !slices.Contains(none, real) {
			none = append(none, real)
		}
	}
	return out, none, nil
}

// OtherWriters reports whether a session other than self (agent/id)
// writes in the checkout co of wt: strict mode denies a guest's tool
// then.
func (e *Engine) OtherWriters(wt, co, self string) (bool, error) {
	w, err := e.Worktree(wt)
	if err != nil {
		return false, err
	}
	g, err := e.Guests(wt)
	if err != nil {
		return false, err
	}
	v, err := e.writersAt(w, g, co, "")
	if err != nil {
		return false, err
	}
	for key := range v.writers {
		if key != self {
			return true, nil
		}
	}
	return false, nil
}

// GuestsOfOthers reports whether a guest window of a session other
// than self is open on a checkout of a worktree thread owns: strict
// mode denies the owner's tool then.
func (e *Engine) GuestsOfOthers(thread, self string) ([]GuestStatus, error) {
	owned, err := e.ListWorktrees(thread)
	if err != nil {
		return nil, err
	}
	var out []GuestStatus
	for i := range owned {
		for _, ref := range owned[i].Checkouts {
			gss, err := e.GuestWindowsAt(&owned[i], ref.ID)
			if err != nil {
				return nil, err
			}
			for _, gs := range gss {
				if gs.Abandoned == "" && gs.IsAgent() && gs.Agent+"/"+gs.Session != self {
					out = append(out, gs)
				}
			}
		}
	}
	return out, nil
}

// SuspectOf returns the thread's suspect for the call of the session,
// or nil.
func (e *Engine) SuspectOf(thread, agent, session, call string) (*Suspect, error) {
	t, err := e.Turn(thread)
	if err != nil {
		return nil, err
	}
	for _, su := range t.Suspects {
		if su.Agent == agent && su.Session == session && su.Call == call {
			return &su, nil
		}
	}
	return nil, nil
}

// checkLiveGuests refuses while a guest window that isn't abandoned is
// open on a checkout of the worktree. It writes nothing.
func (e *Engine) checkLiveGuests(wt string) error {
	g, err := e.Guests(wt)
	if err != nil || len(g.Windows) == 0 {
		return err
	}
	live := &Guests{Windows: map[string]GuestWindow{}}
	for key, gw := range g.Windows {
		gs, err := e.guestStatus(key, gw)
		if err != nil {
			return err
		}
		if gs.Abandoned == "" {
			live.Windows[key] = gw
		}
	}
	return guestsOpenError(wt, live)
}

// GuestEdits are a thread's guest edits in one worktree, for one turn.
type GuestEdits struct {
	Worktree string `json:"worktree"`
	Project  string `json:"project,omitempty"`
	// Event is the turn they were made in (0: none).
	Event int64 `json:"event"`
	Edits int   `json:"edits"`
	// First and Last are the sequences of the first and last of them.
	First int64     `json:"first"`
	Last  int64     `json:"last"`
	Time  time.Time `json:"time"`
}

// GuestEditsOf scans every worktree's edits, tombstoned ones included,
// for the thread's guest edits recorded after since (all if since is
// zero), and returns them by worktree and turn, in the order recorded.
func (e *Engine) GuestEditsOf(thread string, since time.Time) ([]GuestEdits, error) {
	all, err := e.listWorktrees("", true)
	if err != nil {
		return nil, err
	}
	var out []GuestEdits
	for _, w := range all {
		log, err := e.s.WorktreeLog(w.ID, EditsLog)
		if err != nil {
			return nil, err
		}
		idx := map[int64]int{}
		err = log.ReadBatches(func(b store.Batch) error {
			for _, raw := range b.Records {
				var h struct {
					Kind   string    `json:"kind"`
					Thread string    `json:"thread"`
					Guest  bool      `json:"guest"`
					Seq    int64     `json:"seq"`
					Event  *int64    `json:"event"`
					Time   time.Time `json:"time"`
				}
				if err := json.Unmarshal(raw, &h); err != nil {
					return fmt.Errorf("worktree %s: %w", w.ID, err)
				}
				if h.Kind != KindEdit || !h.Guest || h.Thread != thread || !h.Time.After(since) {
					continue
				}
				var ev int64
				if h.Event != nil {
					ev = *h.Event
				}
				i, ok := idx[ev]
				if !ok {
					i = len(out)
					idx[ev] = i
					out = append(out, GuestEdits{Worktree: w.ID, Project: w.Project, Event: ev, First: h.Seq, Time: h.Time})
				}
				out[i].Edits++
				out[i].Last = h.Seq
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// maxSettled is how many settled calls a thread's turn.json remembers.
const maxSettled = 64

// GuestSettled reports whether the thread's call settled its guest
// windows already.
func (e *Engine) GuestSettled(thread, agent, session, call string) (bool, error) {
	t, err := e.Turn(thread)
	if err != nil {
		return false, err
	}
	return slices.Contains(t.Settled, agent+"/"+session+"/"+call), nil
}

// UnsettledCall is a tool call whose end failed to settle some of its
// guest windows (Turn.Unsettled).
type UnsettledCall struct {
	// Call is AGENT/SESSION/CALL.
	Call string `json:"call"`
	// Guests are the targets it failed to settle.
	Guests []GuestRef `json:"guests"`
	// Lease is the session's lease at the end, and Since when it ended:
	// once its process is gone no retry can come, and the call is
	// dropped as a stopped suspect is.
	Lease Lease     `json:"lease"`
	Since time.Time `json:"since"`
}

// GuestUnsettled returns the targets the thread's call's end failed to
// settle, and whether its end left any.
func (e *Engine) GuestUnsettled(thread, agent, session, call string) ([]GuestRef, bool, error) {
	t, err := e.Turn(thread)
	if err != nil {
		return nil, false, err
	}
	key := agent + "/" + session + "/" + call
	for _, u := range t.Unsettled {
		if u.Call == key {
			return u.Guests, true, nil
		}
	}
	return nil, false, nil
}

// MarkGuestSettledHeld remembers that the thread's call settled its
// guest windows, but for those of failed: those it keeps instead, for a
// retried end to settle. The caller holds the thread's lock.
func (e *Engine) MarkGuestSettledHeld(held *store.Locks, thread, agent, session, call string, failed []GuestRef, lease *Lease) error {
	if call == "" {
		return nil
	}
	call = agent + "/" + session + "/" + call
	t, err := e.Turn(thread)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(t.Unsettled, func(u UnsettledCall) bool { return u.Call == call })
	if len(failed) > 0 {
		// Kept until a retry settles them or the session's process is
		// gone (pruneSuspects), however many: never cut by a count.
		u := UnsettledCall{Call: call, Guests: slices.Clone(failed), Since: e.now()}
		if lease != nil {
			u.Lease = *lease
		}
		if i >= 0 {
			t.Unsettled[i] = u
		} else {
			t.Unsettled = append(t.Unsettled, u)
		}
		if err := e.failAt("guest-unsettled"); err != nil {
			return err
		}
		return e.SaveTurnHeld(held, thread, t)
	}
	if i < 0 && slices.Contains(t.Settled, call) {
		return nil
	}
	if i >= 0 {
		t.Unsettled = slices.Delete(t.Unsettled, i, i+1)
	}
	if !slices.Contains(t.Settled, call) {
		t.Settled = append(t.Settled, call)
		if n := len(t.Settled); n > maxSettled {
			t.Settled = slices.Clone(t.Settled[n-maxSettled:])
		}
	}
	return e.SaveTurnHeld(held, thread, t)
}

// AddSuspectHeld records a suspect of the thread's own (in its
// turn.json), replacing one for the same call. The caller holds the
// thread's lock.
func (e *Engine) AddSuspectHeld(held *store.Locks, thread string, su Suspect) error {
	t, err := e.Turn(thread)
	if err != nil {
		return err
	}
	t.Suspects = append(slices.DeleteFunc(t.Suspects, func(x Suspect) bool {
		return x.Session == su.Session && x.Agent == su.Agent && x.Call == su.Call
	}), su)
	return e.SaveTurnHeld(held, thread, t)
}
