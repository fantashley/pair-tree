package engine

import (
	"cmp"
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
	"unicode"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// Files in a thread's folder. See docs/DESIGN.md, "PairDB layout".
const (
	ThreadFile = "thread.json"
	EventsLog  = "events.jsonl"
	RevertFile = "revert.json"
)

// Event kinds in events.jsonl.
const (
	EventMessage = "message"
	EventAttach  = "attach"
	EventDetach  = "detach"
	EventRevert  = "revert"
)

// Message roles.
const (
	RoleUser   = "user"
	RoleAgent  = "agent"
	RoleSystem = "system"
)

// ErrReverting is wrapped by the error a command returns for a thread
// with an unfinished revert (threads/<id>/revert.json): nothing else may
// change the thread until the revert finishes.
var ErrReverting = errors.New("has an unfinished revert")

// Thread is a thread's document: threads/<id>/thread.json.
type Thread struct {
	ID    string `json:"id"`
	Title string `json:"title,omitempty"`
	// Parent is the thread and event this thread was forked from, if it
	// is a fork.
	Parent   *ThreadParent `json:"parent,omitempty"`
	Archived bool          `json:"archived,omitempty"`
	// Epoch is the revert epoch: each revert raises it, revoking the
	// sessions bound at an older one. A new thread is at 0.
	Epoch   int64     `json:"epoch"`
	Created time.Time `json:"created"`
	// Shares are the worktrees a shared fork works in as a guest: the
	// worktrees its parent owned, and shared, when it was forked. They
	// give no ownership (docs/DESIGN.md, "Sharing worktrees").
	Shares []string `json:"shares,omitempty"`
}

// ThreadParent names the point a fork was taken from.
type ThreadParent struct {
	Thread string `json:"thread"`
	Event  int64  `json:"event"`
}

// Heads maps worktree IDs to their head: the sequence of their latest
// record.
type Heads map[string]int64

// Event is a record of events.jsonl. Events are numbered 1, 2, 3… (Seq) in
// log order, one event per batch, except that a message whose syncs
// failed shares its batch with the system message that says so.
//
//   - message: Role (user, agent or system), Author, Text, and Heads: the
//     head of every worktree the thread owned when it was recorded. A
//     background subagent's final report also has Subagent, its ID, and
//     Turn, the prompt event of the turn that launched it.
//   - attach, detach: Worktree, and Head, its head at that moment.
//   - revert: Op, the revert operation's ID; Target, the event reverted
//     to; Heads, the heads it left; Detached and Left, the worktrees it
//     detached and left alone. Events after Target and before the revert
//     are hidden from the default transcript.
type Event struct {
	Seq      int64     `json:"seq"`
	Batch    string    `json:"batch,omitempty"`
	Time     time.Time `json:"time"`
	Kind     string    `json:"kind"`
	Role     string    `json:"role,omitempty"`
	Author   string    `json:"author,omitempty"`
	Text     string    `json:"text,omitempty"`
	Heads    Heads     `json:"heads,omitempty"`
	Worktree string    `json:"worktree,omitempty"`
	Head     *int64    `json:"head,omitempty"`
	Op       string    `json:"op,omitempty"`
	Target   int64     `json:"target,omitempty"`
	Detached []string  `json:"detached,omitempty"`
	Left     []string  `json:"left,omitempty"`
	// Guests, for a revert, are the worktrees the thread wrote in as a
	// guest after the target, which the revert left alone.
	Guests   []string `json:"guests,omitempty"`
	Subagent string   `json:"subagent,omitempty"`
	Turn     int64    `json:"turn,omitempty"`
	// Model is the model behind an agent's message, when its
	// integration reported it.
	Model string `json:"model,omitempty"`
	// From, for an attach, and To, for a detach, name the other thread
	// of a handover (docs/DESIGN.md, "New conversations").
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
	// PromptID is the agent's ID for the prompt a message opened a turn
	// on (Claude Code's prompt_id), when it gave one: a subagent's later
	// hooks name it, which finds the turn that launched it.
	PromptID string `json:"prompt_id,omitempty"`
	// OpensTurn says whether the message opened a turn, for a message
	// an agent's integration recorded for a prompt: true for one a turn
	// opened on (the person's prompt, or one the agent submitted
	// itself: a background task's notification, a subagent's
	// hand-back), and what the agent did next answers it; false for a
	// notification that opened none. Nil says nothing: every other
	// event, and all those recorded before the field existed (see
	// ThreadHistory).
	OpensTurn *bool `json:"opens_turn,omitempty"`
	// Label and Ref make a system message a note (note.go): what kind
	// of thing outside Pairtree it is about, in its writer's words, and
	// the thing itself (a URL, an ID). A note always has a label.
	Label string `json:"label,omitempty"`
	Ref   string `json:"ref,omitempty"`
	// record says the event may be a review's record (review.go): one
	// that review.go wrote, or a copy of an event already recorded.
	// Anything else whose text reads as a record is refused
	// (appendEvents). It isn't stored.
	record bool
}

// IsNote reports whether the event is a note: a system message with a
// label (docs/DESIGN.md, "Thread notes").
func (ev *Event) IsNote() bool {
	return ev.Kind == EventMessage && ev.Role == RoleSystem && ev.Label != ""
}

func (e *Engine) threadPath(id, name string) (string, error) {
	if err := CheckThreadID(id); err != nil {
		return "", err
	}
	dir, err := e.s.ThreadDir(id)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

// Opens reports whether the event says it opened a turn.
func (ev *Event) Opens() bool { return ev.OpensTurn != nil && *ev.OpensTurn }

// OpensTurn is a value for Event.OpensTurn and MessageOptions.OpensTurn.
func OpensTurn(opens bool) *bool { return &opens }

// Thread reads the thread with the given ID, or returns ErrNotFound.
func (e *Engine) Thread(id string) (*Thread, error) {
	path, err := e.threadPath(id, ThreadFile)
	if err != nil {
		return nil, err
	}
	var t Thread
	if err := store.ReadJSON(path, &t); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("thread %s: %w", id, ErrNotFound)
		}
		return nil, err
	}
	if t.ID != id {
		return nil, fmt.Errorf("%s names thread %q", path, t.ID)
	}
	return &t, nil
}

func (e *Engine) saveThread(t *Thread) error {
	path, err := e.threadPath(t.ID, ThreadFile)
	if err != nil {
		return err
	}
	return e.s.WriteJSON(path, t)
}

// Reverting reports whether the thread has an unfinished revert: whether
// threads/<id>/revert.json exists.
func (e *Engine) Reverting(id string) (bool, error) {
	path, err := e.threadPath(id, RevertFile)
	if err != nil {
		return false, err
	}
	if _, err := os.Lstat(path); err == nil {
		return true, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	return false, nil
}

// CheckNotReverting returns an error wrapping ErrReverting if the thread
// has an unfinished revert. Append, attach, detach, delete and fork call
// it holding the thread's lock.
func (e *Engine) CheckNotReverting(id string) error {
	r, err := e.Reverting(id)
	if err != nil {
		return err
	}
	if r {
		return fmt.Errorf("thread %s %w (%s): it must finish before the thread can change; `pair-tree thread revert %s` resumes it",
			id, ErrReverting, RevertFile, id)
	}
	return nil
}

// Deleting reports whether the thread has an unfinished delete: whether
// threads/<id>/delete.json exists.
func (e *Engine) Deleting(id string) (bool, error) {
	path, err := e.threadPath(id, DeleteFile)
	if err != nil {
		return false, err
	}
	if _, err := os.Lstat(path); err == nil {
		return true, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	return false, nil
}

// ErrDeleting is wrapped by the error a command returns for a thread
// whose delete was interrupted: only finishing the delete may change it.
var ErrDeleting = errors.New("has an unfinished delete")

// CheckThreadSettled returns an error wrapping ErrReverting or
// ErrDeleting if the thread has an unfinished revert or delete. Commands
// that change a thread call it holding the thread's lock.
func (e *Engine) CheckThreadSettled(id string) error {
	if err := e.CheckNotReverting(id); err != nil {
		return err
	}
	d, err := e.Deleting(id)
	if err != nil {
		return err
	}
	if d {
		return fmt.Errorf("thread %s %w (%s): `pair-tree thread delete %s --force` finishes it", id, ErrDeleting, DeleteFile, id)
	}
	return nil
}

func (e *Engine) eventsLog(id string) (*store.Log, error) {
	if err := CheckThreadID(id); err != nil {
		return nil, err
	}
	return e.s.ThreadLog(id, EventsLog)
}

// Events returns every event in the thread's log, in order, hidden ones
// included (see Visible).
func (e *Engine) Events(id string) ([]Event, error) {
	return e.EventsContext(context.Background(), id)
}

// EventsContext is Events for a caller with a deadline: it stops with
// the context's error between the log's batches.
func (e *Engine) EventsContext(ctx context.Context, id string) ([]Event, error) {
	log, err := e.eventsLog(id)
	if err != nil {
		return nil, err
	}
	var out []Event
	err = log.ReadBatches(func(b store.Batch) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, raw := range b.Records {
			var ev Event
			if err := json.Unmarshal(raw, &ev); err != nil {
				return fmt.Errorf("thread %s, batch %s: %w", id, b.ID, err)
			}
			out = append(out, ev)
		}
		return nil
	})
	return out, err
}

// Visible returns the events a transcript shows: every event, except
// those a revert hid. A revert to event T recorded as event R makes the
// conversation what it was right after T, followed by R; so it hides the
// events between them, and undoes the hiding of reverts it hides.
func Visible(events []Event) []Event {
	type node struct {
		i    int
		prev *node
	}
	after := map[int64]*node{} // the visible list right after each event
	var cur *node
	for i, ev := range events {
		prev := cur
		if ev.Kind == EventRevert {
			if n, ok := after[ev.Target]; ok || ev.Target == 0 {
				prev = n
			}
		}
		cur = &node{i, prev}
		after[ev.Seq] = cur
	}
	var idx []int
	for n := cur; n != nil; n = n.prev {
		idx = append(idx, n.i)
	}
	out := make([]Event, 0, len(idx))
	for _, i := range slices.Backward(idx) {
		out = append(out, events[i])
	}
	return out
}

// ThreadLocks returns the locks a command needs to change the thread
// together with everything it owns: the lock of each checkout of each
// worktree it owns, those worktrees' locks, and the thread's, in the
// global order. Ownership changes only under the thread's lock, so a
// store.WithLocks plan built on it sees a worktree attached while it
// waited.
func (e *Engine) ThreadLocks(id string) ([]store.LockKey, error) {
	if err := CheckThreadID(id); err != nil {
		return nil, err
	}
	owned, err := e.ListWorktrees(id)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(owned))
	for _, w := range owned {
		ids = append(ids, w.ID)
	}
	keys, err := e.WorktreeLocks(ids...)
	if err != nil {
		return nil, err
	}
	return store.SortLockKeys(append(keys, store.ThreadLock(id))), nil
}

// checkHeld returns an error unless every key is held in this store.
func (e *Engine) checkHeld(held *store.Locks, what string, keys []store.LockKey) error {
	for _, k := range keys {
		if !held.HoldsIn(e.s, k) {
			return fmt.Errorf("%s: %w: %s", what, store.ErrLockNotHeld, k)
		}
	}
	return nil
}

// AppendEventHeld appends ev to the thread's log as one batch, numbering
// it after the last event and setting its time (if zero) and batch. The
// caller holds the thread's lock in held; for a message or revert, which
// record heads, it also holds the locks of the worktrees whose heads it
// read. It doesn't check revert.json: a revert appends its own event
// while the record exists. Issue 7's revert calls it.
func (e *Engine) AppendEventHeld(held *store.Locks, thread string, ev *Event) error {
	return e.AppendEventsHeld(held, thread, ev)
}

// AppendEventsHeld appends events to the thread's log as one batch, so
// they are recorded together or not at all, numbered in order. See
// AppendEventHeld.
func (e *Engine) AppendEventsHeld(held *store.Locks, thread string, evs ...*Event) error {
	return e.appendEvents(held, thread, true, evs...)
}

// appendEvents is AppendEventsHeld; without mustExist, the thread may
// have no thread.json yet (a handover appends a new thread's first
// events before publishing it).
func (e *Engine) appendEvents(held *store.Locks, thread string, mustExist bool, evs ...*Event) error {
	if err := e.checkHeld(held, "appending to thread "+thread, []store.LockKey{store.ThreadLock(thread)}); err != nil {
		return err
	}
	if !mustExist {
		if err := CheckThreadID(thread); err != nil {
			return err
		}
	} else if _, err := e.Thread(thread); err != nil {
		return err
	}
	if len(evs) == 0 {
		return errors.New("appending no events")
	}
	for _, ev := range evs {
		switch ev.Kind {
		case EventMessage:
			switch ev.Role {
			case RoleUser, RoleAgent, RoleSystem:
			default:
				return fmt.Errorf("a message's role is user, agent or system, not %q", ev.Role)
			}
			if ev.Label != "" || ev.Ref != "" {
				if err := checkNote(ev); err != nil {
					return err
				}
			}
			// Records are read from a message's text, whoever wrote
			// it: only review.go writes a text that reads as one.
			if !ev.record && ReviewRecordOf(ev) != nil {
				return errors.New("a message whose text is a review's record is written by pair-tree thread review, and by nothing else")
			}
		case EventAttach, EventDetach, EventRevert:
		default:
			return fmt.Errorf("unknown event kind %q", ev.Kind)
		}
	}
	log, err := e.eventsLog(thread)
	if err != nil {
		return err
	}
	last, err := log.Last()
	if err != nil {
		return err
	}
	seq := int64(1)
	if last != nil {
		if len(last.Records) == 0 {
			return fmt.Errorf("thread %s: %w: batch %s has no event", thread, store.ErrLogCorrupt, last.ID)
		}
		var prev Event
		if err := json.Unmarshal(last.Records[len(last.Records)-1], &prev); err != nil {
			return fmt.Errorf("thread %s: %w", thread, err)
		}
		seq = prev.Seq + 1
	}
	batch := evs[0].Batch // set when recording a pending owner event
	if batch == "" {
		batch = store.NewID(store.PrefixBatch)
	}
	now := e.now()
	recs := make([]any, len(evs))
	for i, ev := range evs {
		ev.Seq, ev.Batch = seq+int64(i), batch
		if ev.Time.IsZero() {
			ev.Time = now
		}
		recs[i] = ev
	}
	if _, err := log.Append(held, batch, recs); err != nil {
		return err
	}
	return nil
}

// EventRecordedHeld reports whether the thread's log has the batch, and
// if it has, makes the log durable (its writer may have stopped before
// its fsync). The caller holds the thread's lock.
func (e *Engine) EventRecordedHeld(held *store.Locks, thread, batch string) (bool, error) {
	if err := e.checkHeld(held, "reading thread "+thread, []store.LockKey{store.ThreadLock(thread)}); err != nil {
		return false, err
	}
	log, err := e.eventsLog(thread)
	if err != nil {
		return false, err
	}
	found, err := log.HasBatch(batch)
	if err != nil || !found {
		return false, err
	}
	return true, log.Sync(held)
}

// headsHeld returns the heads of the given worktrees. The caller holds
// their locks.
func (e *Engine) headsHeld(held *store.Locks, wts []Worktree) (Heads, error) {
	heads := Heads{}
	for _, w := range wts {
		if err := e.checkHeld(held, "reading the head of "+w.ID, []store.LockKey{store.WorktreeLock(w.ID)}); err != nil {
			return nil, err
		}
		st, err := e.Head(w.ID)
		if err != nil {
			return nil, err
		}
		heads[w.ID] = st.Seq
	}
	return heads, nil
}

// ThreadOptions say what CreateThread makes.
type ThreadOptions struct {
	Title string
	// Prompt, if not empty, is appended as the thread's first message,
	// from the person Author names ("" means Git's user.name), after a
	// sync of every checkout of Worktree.
	Prompt string
	Author string
	// Worktree, if not empty, is attached to the new thread. It must
	// have no owner.
	Worktree string
}

// ThreadCreated is the result of CreateThread.
type ThreadCreated struct {
	Thread *Thread `json:"thread"`
	// Attached is the worktree attached, if any.
	Attached string `json:"attached,omitempty"`
	// Message is the prompt's message, if any.
	Message  *Appended `json:"message,omitempty"`
	Warnings []string  `json:"warnings,omitempty"`
}

// maxTitle is the longest title taken from a prompt, in runes.
const maxTitle = 72

// TitleFrom returns a title for a thread from its prompt: the first
// non-empty line, shortened. A session's label is taken the same way.
func TitleFrom(prompt string) string { return titleFrom(prompt) }

// titleFrom returns a title for a thread from its prompt: the first
// non-empty line, shortened.
func titleFrom(prompt string) string {
	for line := range strings.SplitSeq(prompt, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if r := []rune(line); len(r) > maxTitle {
			return strings.TrimSpace(string(r[:maxTitle-1])) + "…"
		}
		return line
	}
	return ""
}

// CreateThread makes a new thread, attaches opts.Worktree to it, and
// appends opts.Prompt as its first message (after syncing the worktree's
// checkouts, as AppendMessage does for a user message). Without a title,
// the prompt's first line is the title.
func (e *Engine) CreateThread(ctx context.Context, opts ThreadOptions) (*ThreadCreated, error) {
	id := store.NewID(store.PrefixThread)
	plan := func() ([]store.LockKey, error) {
		keys := []store.LockKey{store.ThreadLock(id)}
		if opts.Worktree != "" {
			wk, err := e.WorktreeLocks(opts.Worktree)
			if err != nil {
				return nil, err
			}
			ok, err := e.ownerLocks(opts.Worktree, id)
			if err != nil {
				return nil, err
			}
			keys = append(append(keys, wk...), ok...)
		}
		return keys, nil
	}
	if opts.Worktree != "" {
		if _, err := e.worktreePath(opts.Worktree, WorktreeFile); err != nil {
			return nil, err
		}
	}
	title := opts.Title
	if title == "" {
		title = titleFrom(opts.Prompt)
	}
	var res *ThreadCreated
	err := e.s.WithLocks(ctx, plan, func(held *store.Locks) error {
		var w *Worktree
		if opts.Worktree != "" {
			var err error
			if w, err = e.ownableWorktree(opts.Worktree); err != nil {
				return err
			}
			if w.Owner != "" {
				return fmt.Errorf("worktree %s is %w %s; detach it first", w.ID, ErrOwned, w.Owner)
			}
			if err := CheckNotReserved(w); err != nil {
				return err
			}
		}
		t := &Thread{ID: id, Title: title, Created: e.now()}
		if err := e.saveThread(t); err != nil {
			return err
		}
		res = &ThreadCreated{Thread: t}
		if w != nil {
			if _, _, err := e.setOwnerHeld(held, w, id, true); err != nil {
				return err
			}
			res.Attached = w.ID
		}
		if opts.Prompt != "" {
			ap, err := e.AppendMessageHeld(ctx, held, id, MessageOptions{
				Role: RoleUser, Author: opts.Author, Text: opts.Prompt, Sync: true,
			})
			if err != nil {
				return err
			}
			res.Message = ap
		}
		return nil
	})
	if err != nil {
		return res, err
	}
	return res, nil
}

// ThreadSummary is a thread with what lists show about it.
type ThreadSummary struct {
	Thread
	// Worktrees are the worktrees it owns, oldest first.
	Worktrees []string `json:"worktrees"`
	// Folders are the paths of those worktrees' checkouts, in the same
	// order.
	Folders []string `json:"folders,omitempty"`
	// Updated is the time of its latest event, or its creation.
	Updated time.Time `json:"updated"`
	// Reverting says it has an unfinished revert.
	Reverting bool `json:"reverting,omitempty"`
}

// readThreads returns every thread, in no particular order. A folder
// without thread.json is skipped (a create that never finished).
func (e *Engine) readThreads() ([]Thread, error) {
	ents, err := os.ReadDir(filepath.Join(e.s.Root(), "threads"))
	if err != nil {
		return nil, err
	}
	var out []Thread
	for _, ent := range ents {
		if !ent.IsDir() || !store.HasPrefix(ent.Name(), store.PrefixThread) {
			continue
		}
		t, err := e.Thread(ent.Name())
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, nil
}

// summaries returns the summaries of threads, most recently updated first.
func (e *Engine) summaries(threads []Thread) ([]ThreadSummary, error) {
	return e.summariesContext(context.Background(), threads)
}

// summariesContext is summaries, stopping with the context's error
// between threads.
func (e *Engine) summariesContext(ctx context.Context, threads []Thread) ([]ThreadSummary, error) {
	wts, err := e.ListWorktrees("")
	if err != nil {
		return nil, err
	}
	owned := map[string][]string{}
	folders := map[string][]string{}
	for _, w := range wts {
		if w.Owner != "" {
			owned[w.Owner] = append(owned[w.Owner], w.ID)
			for _, ref := range w.Checkouts {
				folders[w.Owner] = append(folders[w.Owner], ref.Path)
			}
		}
	}
	out := make([]ThreadSummary, 0, len(threads))
	for _, t := range threads {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s := ThreadSummary{Thread: t, Worktrees: owned[t.ID], Folders: folders[t.ID], Updated: t.Created}
		if s.Worktrees == nil {
			s.Worktrees = []string{}
		}
		log, err := e.eventsLog(t.ID)
		if err != nil {
			return nil, err
		}
		last, err := log.Last()
		if err != nil {
			return nil, err
		}
		if last != nil && len(last.Records) > 0 {
			var ev Event
			if err := json.Unmarshal(last.Records[len(last.Records)-1], &ev); err == nil && ev.Time.After(s.Updated) {
				s.Updated = ev.Time
			}
		}
		if s.Reverting, err = e.Reverting(t.ID); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b ThreadSummary) int {
		return cmp.Or(b.Updated.Compare(a.Updated), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}

// ListThreads returns the threads that aren't archived, or with archived
// only those that are, most recently updated first.
func (e *Engine) ListThreads(archived bool) ([]ThreadSummary, error) {
	all, err := e.readThreads()
	if err != nil {
		return nil, err
	}
	var keep []Thread
	for _, t := range all {
		if t.Archived == archived {
			keep = append(keep, t)
		}
	}
	return e.summaries(keep)
}

// SetArchived archives or unarchives the thread. changed reports whether
// it was not already so.
func (e *Engine) SetArchived(ctx context.Context, id string, archived bool) (t *Thread, changed bool, err error) {
	if err := CheckThreadID(id); err != nil {
		return nil, false, err
	}
	held, err := e.s.Lock(ctx, store.ThreadLock(id))
	if err != nil {
		return nil, false, err
	}
	defer held.Release()
	if t, err = e.Thread(id); err != nil {
		return nil, false, err
	}
	if err := e.CheckThreadSettled(id); err != nil {
		return nil, false, err
	}
	if t.Archived == archived {
		return t, false, nil
	}
	t.Archived = archived
	if err := e.saveThread(t); err != nil {
		return nil, false, err
	}
	return t, true, nil
}

// ThreadRenamed is the result of RenameThread.
type ThreadRenamed struct {
	Thread *Thread `json:"thread"`
	// Changed is false when the thread had the title already.
	Changed bool `json:"changed"`
	// Event is the system event recording the rename, if this call
	// appended it.
	Event *Event `json:"event,omitempty"`
}

// RenameFile is a thread's rename intent: written before the rename's
// event is appended, removed once thread.json has the new title.
const RenameFile = "rename.json"

// renameIntent is rename.json: the batch the rename's event is appended
// in, the event's text, and the new title.
type renameIntent struct {
	Batch string `json:"batch"`
	Text  string `json:"text"`
	Title string `json:"title"`
}

// RenameThread gives the thread a new title, holding ThreadLocks (the
// system event that records it holds the heads). It refuses an empty or
// multi-line title, and a thread with an unfinished revert or delete.
// It writes an intent (rename.json), appends the event in the intent's
// batch, makes it durable, saves thread.json and removes the intent; the
// next rename of the thread finishes an interrupted one first, without
// repeating its event. A thread renamed keeps its title: only a thread
// without one takes it from a prompt.
func (e *Engine) RenameThread(ctx context.Context, id, title string) (*ThreadRenamed, error) {
	if err := CheckThreadID(id); err != nil {
		return nil, err
	}
	title = strings.TrimSpace(title)
	if title == "" {
		return nil, errors.New("a thread's title can't be empty")
	}
	if strings.ContainsFunc(title, unicode.IsControl) {
		return nil, errors.New("a thread's title is one line, without control characters")
	}
	if _, err := e.Thread(id); err != nil {
		return nil, err
	}
	var res *ThreadRenamed
	err := e.s.WithLocks(ctx, func() ([]store.LockKey, error) {
		return e.ThreadLocks(id)
	}, func(held *store.Locks) error {
		if _, err := e.Thread(id); err != nil {
			return err
		}
		if err := e.CheckThreadSettled(id); err != nil {
			return err
		}
		ip, err := e.threadPath(id, RenameFile)
		if err != nil {
			return err
		}
		res = &ThreadRenamed{}
		// An interrupted rename first.
		var pending renameIntent
		switch err := store.ReadJSON(ip, &pending); {
		case err == nil:
			ev, err := e.finishRenameHeld(held, id, ip, &pending)
			if err != nil {
				return err
			}
			if pending.Title == title {
				res.Changed, res.Event = true, ev
			}
		case !errors.Is(err, fs.ErrNotExist):
			return err
		}
		t, err := e.Thread(id)
		if err != nil {
			return err
		}
		res.Thread = t
		if t.Title == title {
			return nil
		}
		in := &renameIntent{Batch: store.NewID(store.PrefixBatch), Title: title,
			Text: fmt.Sprintf("Renamed the thread to %q.", title)}
		if t.Title != "" {
			in.Text = fmt.Sprintf("Renamed the thread from %q to %q.", t.Title, title)
		}
		if err := e.s.WriteJSON(ip, in); err != nil {
			return err
		}
		if res.Event, err = e.finishRenameHeld(held, id, ip, in); err != nil {
			return err
		}
		res.Changed = true
		res.Thread, err = e.Thread(id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// finishRenameHeld carries out the rename intent at ip: it appends the
// event unless its batch is in the log, makes the log durable, saves the
// title, then removes the intent. It returns the event if it appended
// it. The caller holds ThreadLocks(thread).
func (e *Engine) finishRenameHeld(held *store.Locks, thread, ip string, in *renameIntent) (*Event, error) {
	log, err := e.eventsLog(thread)
	if err != nil {
		return nil, err
	}
	found, err := log.HasBatch(in.Batch)
	if err != nil {
		return nil, err
	}
	var ev *Event
	if !found {
		if err := e.atStep("rename-intent"); err != nil {
			return nil, err
		}
		owned, err := e.ListWorktrees(thread)
		if err != nil {
			return nil, err
		}
		heads, err := e.headsHeld(held, owned)
		if err != nil {
			return nil, err
		}
		ev = &Event{Batch: in.Batch, Kind: EventMessage, Role: RoleSystem, Author: "pair-tree", Text: in.Text, Heads: heads}
		if err := e.AppendEventHeld(held, thread, ev); err != nil {
			return nil, err
		}
	} else if err := log.Sync(held); err != nil {
		// Found, perhaps not yet durable: before the title says so.
		return nil, err
	}
	if err := e.atStep("rename-event"); err != nil {
		return nil, err
	}
	t, err := e.Thread(thread)
	if err != nil {
		return nil, err
	}
	if t.Title != in.Title {
		t.Title = in.Title
		if err := e.saveThread(t); err != nil {
			return nil, err
		}
	}
	if err := e.atStep("rename-title"); err != nil {
		return nil, err
	}
	return ev, e.s.RemoveFile(ip)
}

// MessageOptions say what AppendMessage records.
type MessageOptions struct {
	Role string
	// Author names who wrote the message: for a user message, "" means
	// Git's user.name (in the first checkout synced, else the user's
	// configuration, else $USER); an agent's name must pass
	// store.CheckObjectID.
	Author string
	Text   string
	// Sync syncs every checkout of the thread's worktrees first, as the
	// person SyncAuthor names, so the message's heads include their
	// edits. Any message can sync (a hook records Claude Code's task
	// notifications as system messages that do).
	Sync bool
	// SyncAuthor names the person the syncs attribute changes to: ""
	// means Author for a user message, else Git's user.name.
	SyncAuthor string
	// InTurn says the syncs capture the open turn's work (the turn's
	// reply, as Stop records it): see SyncOptions.InTurn.
	InTurn bool
	// Subagent and Turn mark an agent message as the final report of a
	// background subagent, launched by the turn whose prompt event is
	// Turn (Event.Subagent, Event.Turn); Turn is 0 if that turn can't be
	// told.
	Subagent string
	Turn     int64
	// Batch, if set, is the batch ID the message is appended in, chosen
	// beforehand so a retry can tell whether it was (EventRecordedHeld).
	Batch string
	// Model is the model behind an agent's message (Event.Model).
	Model string
	// PromptID is the agent's ID for the prompt the message opens a
	// turn on (Event.PromptID).
	PromptID string
	// OpensTurn says whether the caller opens a turn on the message
	// (Event.OpensTurn); nil records nothing.
	OpensTurn *bool
	// Label and Ref make the message a note (Event.Label, Event.Ref):
	// see AddNote.
	Label, Ref string
	// record says the message is a review's record (Event.record).
	record bool
}

// Appended is the result of AppendMessage.
type Appended struct {
	Event Event `json:"event"`
	// Syncs are the syncs run first.
	Syncs []SyncResult `json:"syncs,omitempty"`
	// Failed describes the syncs that failed; the message was recorded
	// anyway, with the heads as they were, followed by a system event
	// that says so.
	Failed []string `json:"failed,omitempty"`
	// System is that system event.
	System *Event `json:"system,omitempty"`
}

// AppendMessage appends a message to the thread, holding ThreadLocks.
// See AppendMessageHeld.
func (e *Engine) AppendMessage(ctx context.Context, thread string, opts MessageOptions) (*Appended, error) {
	if _, err := e.Thread(thread); err != nil {
		return nil, err
	}
	var res *Appended
	err := e.s.WithLocks(ctx, func() ([]store.LockKey, error) {
		keys, err := e.ThreadLocks(thread)
		if err != nil {
			return nil, err
		}
		// Pending owner events and handovers naming the thread are
		// finished first.
		more, err := e.OwnerEventLocks(thread)
		return store.SortLockKeys(append(keys, more...)), err
	}, func(held *store.Locks) error {
		var err error
		res, err = e.AppendMessageHeld(ctx, held, thread, opts)
		return err
	})
	return res, err
}

// AppendMessageHeld appends a message to the thread, recording the heads
// of every worktree it owns. The caller holds ThreadLocks(thread), taken
// in this store; it is read again here. With opts.Sync, every checkout of
// those worktrees is synced first (SyncHeld), so the heads include what
// the person changed. A sync that fails doesn't stop the message: it is
// recorded with the heads as they are, then a system event describes the
// failure. Issue 10's hooks call this under their own lock set.
//
// It refuses while the thread has an unfinished revert.
func (e *Engine) AppendMessageHeld(ctx context.Context, held *store.Locks, thread string, opts MessageOptions) (*Appended, error) {
	want, err := e.ThreadLocks(thread)
	if err != nil {
		return nil, err
	}
	if err := e.checkHeld(held, "appending to thread "+thread, want); err != nil {
		return nil, err
	}
	if _, err := e.Thread(thread); err != nil {
		return nil, err
	}
	if err := e.CheckThreadSettled(thread); err != nil {
		return nil, err
	}
	// A committed handover's events come before the message (those whose
	// locks the caller holds: hooks and AppendMessage take them).
	if err := e.FinishOwnerEventsHeld(held, thread); err != nil {
		return nil, err
	}
	switch opts.Role {
	case RoleUser:
	case RoleAgent:
		if opts.Author != "" {
			if err := store.CheckObjectID(opts.Author); err != nil {
				return nil, fmt.Errorf("agent name: %w (lowercase letters, digits, '-' and '_')", err)
			}
		}
	case RoleSystem:
	default:
		return nil, fmt.Errorf("a message's role is user, agent or system, not %q", opts.Role)
	}
	owned, err := e.ListWorktrees(thread)
	if err != nil {
		return nil, err
	}
	res := &Appended{}
	author := opts.Author
	if opts.Sync {
		syncAuthor := opts.SyncAuthor
		if syncAuthor == "" && opts.Role == RoleUser {
			syncAuthor = opts.Author
		}
		for _, w := range owned {
			for _, ref := range w.Checkouts {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				sr, err := e.SyncHeld(ctx, held, ref.ID, SyncOptions{Author: syncAuthor, IfChanged: true, InTurn: opts.InTurn})
				if err != nil {
					if ctx.Err() != nil {
						return nil, err
					}
					res.Failed = append(res.Failed, fmt.Sprintf("syncing checkout %s at %s: %v", ref.ID, ref.Path, err))
					continue
				}
				res.Syncs = append(res.Syncs, *sr)
				if author == "" && opts.Role == RoleUser && sr.Author.Kind == AuthorHuman {
					author = sr.Author.Name
				}
			}
		}
	}
	if author == "" && opts.Role == RoleUser {
		author = defaultUserName(ctx)
	}
	heads, err := e.headsHeld(held, owned)
	if err != nil {
		return nil, err
	}
	if (opts.Subagent != "" || opts.Turn != 0) && (opts.Role != RoleAgent || opts.Subagent == "" || opts.Turn < 0) {
		return nil, errors.New("only an agent message is a subagent's report, naming the subagent and, if it can be told, the turn that launched it")
	}
	res.Event = Event{Kind: EventMessage, Role: opts.Role, Author: author, Text: opts.Text, Heads: heads,
		Subagent: opts.Subagent, Turn: opts.Turn, Batch: opts.Batch, Model: opts.Model, PromptID: opts.PromptID, OpensTurn: opts.OpensTurn,
		Label: opts.Label, Ref: opts.Ref, record: opts.record}
	evs := []*Event{&res.Event}
	if len(res.Failed) > 0 {
		// In the message's batch, so the warning can't be lost.
		res.System = &Event{Kind: EventMessage, Role: RoleSystem, Author: "pair-tree", Heads: heads,
			Text: fmt.Sprintf("Before the message above, %s, so its heads may miss changes made on disk:\n%s",
				plural(len(res.Failed), "a sync failed", "syncs failed"), strings.Join(res.Failed, "\n"))}
		evs = append(evs, res.System)
	}
	if err := e.AppendEventsHeld(held, thread, evs...); err != nil {
		return nil, err
	}
	return res, nil
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// defaultUserName returns Git's user.name from the user's configuration,
// else $USER.
func defaultUserName(ctx context.Context) string {
	if name, ok, err := gitx.UserConfig(ctx, "user.name"); err == nil && ok && name != "" {
		return name
	}
	return os.Getenv("USER")
}

// TitleFromPromptHeld gives a thread without a title one taken from a
// prompt, as CreateThread does. An interrupted rename (rename.json) is
// finished instead, so its title wins. The caller holds
// ThreadLocks(thread).
func (e *Engine) TitleFromPromptHeld(held *store.Locks, thread, prompt string) error {
	want, err := e.ThreadLocks(thread)
	if err != nil {
		return err
	}
	if err := e.checkHeld(held, "titling thread "+thread, want); err != nil {
		return err
	}
	ip, err := e.threadPath(thread, RenameFile)
	if err != nil {
		return err
	}
	var pending renameIntent
	switch err := store.ReadJSON(ip, &pending); {
	case err == nil:
		if err := e.CheckThreadSettled(thread); err != nil {
			// The rename finishes once the revert or delete has.
			return nil
		}
		_, err := e.finishRenameHeld(held, thread, ip, &pending)
		return err
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	t, err := e.Thread(thread)
	if err != nil {
		return err
	}
	title := titleFrom(prompt)
	if t.Title != "" || title == "" {
		return nil
	}
	t.Title = title
	return e.saveThread(t)
}

// PromptEvent returns the event of the thread's message that opened a
// turn on the agent's prompt promptID, or 0 if none names it (messages
// recorded before Event.PromptID existed name none).
func (e *Engine) PromptEvent(thread, promptID string) (int64, error) {
	if promptID == "" {
		return 0, nil
	}
	evs, err := e.Events(thread)
	if err != nil {
		return 0, err
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind == EventMessage && evs[i].PromptID == promptID {
			return evs[i].Seq, nil
		}
	}
	return 0, nil
}
