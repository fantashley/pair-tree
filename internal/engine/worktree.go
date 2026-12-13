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
	"time"

	"github.com/fantashley/pair-tree/internal/store"
)

// Files in a worktree's folder.
const (
	WorktreeFile = "worktree.json"
	StartFile    = "start.json"
	HeadFile     = "head.json"
	EditsLog     = "edits.jsonl"
)

// Worktree sources.
const (
	SourceCommit      = "commit"
	SourceWorkingCopy = "working-copy"
)

// Worktree is a worktree's document: worktrees/<id>/worktree.json.
type Worktree struct {
	ID      string `json:"id"`
	Project string `json:"project"`
	// Repo is the folder the worktree was recorded from.
	Repo string `json:"repo"`
	// Source is SourceCommit (recorded from Git objects) or
	// SourceWorkingCopy (recorded from the files on disk).
	Source string `json:"source"`
	// Rev is the revision named at create, for SourceCommit.
	Rev string `json:"rev,omitempty"`
	// BaseCommit is the commit the worktree started from: Rev resolved,
	// or HEAD for a working copy. It is empty for a working copy recorded
	// before the repository had any commits.
	BaseCommit string `json:"base_commit,omitempty"`
	// ForkOrigin is the state a fork started from, for a worktree made
	// by forking another. Deleting a thread keeps (tombstones) a
	// worktree that a surviving one reaches through it.
	ForkOrigin *StateRef `json:"fork_origin,omitempty"`
	// Owner is the thread that owns the worktree, or empty while it is
	// detached. It is the only record of ownership.
	Owner string `json:"owner,omitempty"`
	// Checkouts lists the worktree's checkouts. It is the record of which
	// checkouts exist: a checkout record that isn't listed here is a mount
	// that never finished, and is ignored. See checkout.go.
	Checkouts []CheckoutRef `json:"checkouts,omitempty"`
	// Included lists paths (files, or folders for everything below them)
	// that every sync records even though Git ignores them or, for
	// untracked files, they are over the size limit: see
	// Engine.Include. Sorted.
	Included []string `json:"included,omitempty"`
	// PendingEvent is an attach or detach event that may not be in its
	// thread's log yet: see OwnerEvent.
	PendingEvent *OwnerEvent `json:"pending_event,omitempty"`
	// Handover is a committed handover to Owner not yet finished: see
	// Handover.
	Handover *Handover `json:"handover,omitempty"`
	// ReservedBy is the ID of the unfinished revert (its op) that holds
	// the worktree: until it finishes, no one else can attach it, bind
	// a session to it or merge into it. See CheckNotReserved.
	ReservedBy string `json:"reserved_by,omitempty"`
	// Reverts are the worktree's heads (records' sequences), ascending,
	// when each revert that restored it finished, written with the
	// reservation's release, so a revert that wrote nothing is known
	// too: an undo of a guest edit recorded at or before one is refused
	// (docs/DESIGN.md, "Undoing guest edits"). Portable (merged as a
	// union); a split gives the fork those past the common prefix.
	Reverts   []int64 `json:"reverts,omitempty"`
	Tombstone bool    `json:"tombstone,omitempty"`
	// Gitlinks says the worktree records submodules as gitlink entries.
	// A worktree created before they were recorded has it unset and
	// keeps skipping them. See docs/DESIGN.md, "Submodules".
	Gitlinks bool      `json:"gitlinks,omitempty"`
	Created  time.Time `json:"created"`
}

// Start is a worktree's starting state: start.json. It is self-contained,
// so the worktree can be replayed without any other worktree.
type Start struct {
	Manifest Manifest `json:"manifest"`
}

// State is a worktree's manifest after record Seq: head.json caches the
// state at the end of the log. Offset is the end of the last complete
// batch of edits.jsonl the state reflects (store.Log.End).
type State struct {
	Seq      int64    `json:"seq"`
	Offset   int64    `json:"offset"`
	Manifest Manifest `json:"manifest"`
}

func (e *Engine) worktreePath(id, name string) (string, error) {
	if !store.HasPrefix(id, store.PrefixWorktree) {
		return "", fmt.Errorf("%q is not a worktree ID (like wt_3f8h2n5r0b6d)", id)
	}
	dir, err := e.s.WorktreeDir(id)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

// Worktree reads the worktree named by ref, its ID. Tombstoned worktrees
// are returned too.
func (e *Engine) Worktree(ref string) (*Worktree, error) {
	path, err := e.worktreePath(ref, WorktreeFile)
	if err != nil {
		return nil, err
	}
	var w Worktree
	if err := store.ReadJSON(path, &w); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("worktree %s: %w", ref, ErrNotFound)
		}
		return nil, err
	}
	if w.ID != ref {
		return nil, fmt.Errorf("%s names worktree %q", path, w.ID)
	}
	return &w, nil
}

// ListWorktrees returns every worktree that isn't tombstoned, oldest
// first. If thread is not empty, only the worktrees it owns are returned.
// A folder without worktree.json is a create that never finished and is
// skipped.
func (e *Engine) ListWorktrees(thread string) ([]Worktree, error) {
	return e.listWorktrees(thread, false)
}

func (e *Engine) listWorktrees(thread string, tombstoned bool) ([]Worktree, error) {
	ents, err := os.ReadDir(filepath.Join(e.s.Root(), "worktrees"))
	if err != nil {
		return nil, err
	}
	var out []Worktree
	for _, ent := range ents {
		if !ent.IsDir() || !store.HasPrefix(ent.Name(), store.PrefixWorktree) {
			continue
		}
		w, err := e.Worktree(ent.Name())
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if w.Tombstone && !tombstoned || thread != "" && w.Owner != thread {
			continue
		}
		out = append(out, *w)
	}
	slices.SortFunc(out, func(a, b Worktree) int {
		return cmp.Or(a.Created.Compare(b.Created), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}

// ErrOwned is returned by Attach and Detach for a worktree another thread
// owns.
var ErrOwned = errors.New("owned by another thread")

// ErrReserved is wrapped by the error a command returns for a worktree
// an unfinished revert holds (Worktree.ReservedBy).
var ErrReserved = errors.New("is reserved by an unfinished revert")

// CheckNotReserved returns an error wrapping ErrReserved if an unfinished
// revert holds the worktree. Attach and thread create call it; issue 8's
// merge must call it for the worktree it merges into, holding its lock.
func CheckNotReserved(w *Worktree) error {
	if w.ReservedBy == "" {
		return nil
	}
	return fmt.Errorf("worktree %s %w (%s): it can't change hands until the revert finishes; `pair-tree thread revert` resumes it in its thread",
		w.ID, ErrReserved, w.ReservedBy)
}

// CheckThreadID reports whether id is a well-formed thread ID.
func CheckThreadID(id string) error {
	if !store.HasPrefix(id, store.PrefixThread) {
		return fmt.Errorf("%q is not a thread ID (like thread_7k2m9q4x1c0p)", id)
	}
	return nil
}

// Attach makes thread, which must exist, the owner of the worktree ref,
// and records an attach event in the thread's log. It refuses a worktree
// another thread owns, and a thread with an unfinished revert; attaching
// the owner again changes nothing. changed reports whether the owner was
// set.
func (e *Engine) Attach(ctx context.Context, ref, thread string) (w *Worktree, changed bool, err error) {
	return e.setOwner(ctx, ref, thread, true)
}

// Detach leaves the worktree ref without an owner and records a detach
// event in the thread's log. thread must exist and be its owner;
// detaching a detached worktree changes nothing.
func (e *Engine) Detach(ctx context.Context, ref, thread string) (w *Worktree, changed bool, err error) {
	return e.setOwner(ctx, ref, thread, false)
}

func (e *Engine) setOwner(ctx context.Context, ref, thread string, attach bool) (*Worktree, bool, error) {
	if err := CheckThreadID(thread); err != nil {
		return nil, false, err
	}
	if _, err := e.worktreePath(ref, WorktreeFile); err != nil {
		return nil, false, err
	}
	var w *Worktree
	var changed bool
	err := e.s.WithLocks(ctx, func() ([]store.LockKey, error) {
		return e.ownerLocks(ref, thread)
	}, func(held *store.Locks) error {
		var err error
		if w, err = e.ownableWorktree(ref); err != nil {
			return err
		}
		w, changed, err = e.setOwnerHeld(held, w, thread, attach)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return w, changed, nil
}

// ownerLocks returns the locks an attach or detach of the worktree by
// thread needs: the worktree's, the thread's, and the thread named by the
// worktree's pending owner event, if any, which the change records first.
func (e *Engine) ownerLocks(ref, thread string) ([]store.LockKey, error) {
	w, err := e.Worktree(ref)
	if err != nil {
		return nil, err
	}
	keys := append(w.ownerEventLocks(), store.ThreadLock(thread))
	return store.SortLockKeys(keys), nil
}

// ownableWorktree reads a worktree that can be attached or detached: one
// that exists and isn't tombstoned.
func (e *Engine) ownableWorktree(ref string) (*Worktree, error) {
	w, err := e.Worktree(ref)
	if err != nil {
		return nil, err
	}
	if w.Tombstone {
		return nil, fmt.Errorf("worktree %s: %w", ref, ErrNotFound)
	}
	return w, nil
}

// OwnerEvent is an attach or detach event not yet known to be in its
// thread's log: Worktree.PendingEvent. The owner change and this record
// are one write; the event, with this batch ID, head and time, is
// appended next, and then the record cleared. Whoever next changes the
// worktree's owner finishes it first, appending the event unless the
// log already has its batch, so it is recorded exactly once, as it was.
type OwnerEvent struct {
	Thread string    `json:"thread"`
	Kind   string    `json:"kind"`
	Head   int64     `json:"head"`
	Time   time.Time `json:"time"`
	Batch  string    `json:"batch"`
}

// finishOwnerEvent appends w's pending owner event, if any, to its
// thread's log, unless the log has its batch or the thread is gone, and
// clears it; then it finishes w's committed handover, if any
// (finishHandover). The caller holds the locks of w and the event's
// thread (and the handover's two threads).
func (e *Engine) finishOwnerEvent(held *store.Locks, w *Worktree) error {
	if err := e.finishPendingEvent(held, w); err != nil {
		return err
	}
	return e.finishHandover(held, w)
}

func (e *Engine) finishPendingEvent(held *store.Locks, w *Worktree) error {
	pe := w.PendingEvent
	if pe == nil {
		return nil
	}
	if err := e.checkHeld(held, "recording an owner event of "+w.ID,
		[]store.LockKey{store.WorktreeLock(w.ID), store.ThreadLock(pe.Thread)}); err != nil {
		return err
	}
	if _, err := e.Thread(pe.Thread); err == nil {
		log, err := e.eventsLog(pe.Thread)
		if err != nil {
			return err
		}
		has, err := log.HasBatch(pe.Batch)
		if err != nil {
			return err
		}
		if has {
			// Another process may have written it and stopped before
			// its fsync: make it durable before forgetting the record.
			if err := log.Sync(held); err != nil {
				return err
			}
		} else {
			head := pe.Head
			ev := Event{Kind: pe.Kind, Worktree: w.ID, Head: &head, Time: pe.Time, Batch: pe.Batch}
			if err := e.AppendEventHeld(held, pe.Thread, &ev); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	if err := e.atStep("owner-clear"); err != nil {
		return err
	}
	w.PendingEvent = nil
	path, err := e.worktreePath(w.ID, WorktreeFile)
	if err != nil {
		return err
	}
	return e.s.WriteJSON(path, w)
}

// setOwnerHeld attaches w to thread, or detaches it, holding the locks of
// w, the thread and the thread of w's pending owner event (ownerLocks); w
// was read under them. It finishes a pending owner event, checks that the
// thread exists and has no unfinished revert or delete, then writes the
// owner and its pending event in one write, appends the event and clears
// it (see OwnerEvent).
//
// A worktree attached before threads were recorded can name a thread
// with no thread.json. Detaching it with that ID clears the owner,
// without an event, so it can be attached to a real thread.
func (e *Engine) setOwnerHeld(held *store.Locks, w *Worktree, thread string, attach bool) (*Worktree, bool, error) {
	want := append(w.ownerEventLocks(), store.ThreadLock(thread))
	if err := e.checkHeld(held, "changing the owner of "+w.ID, want); err != nil {
		return nil, false, err
	}
	if err := e.finishOwnerEvent(held, w); err != nil {
		return nil, false, err
	}
	// A `workspace add --fork` publishes it owned by its fork, and
	// finishes only once its checkout is there.
	if err := e.checkNotForking(w.ID); err != nil {
		return nil, false, err
	}
	path, err := e.worktreePath(w.ID, WorktreeFile)
	if err != nil {
		return nil, false, err
	}
	if _, err := e.Thread(thread); errors.Is(err, ErrNotFound) && !attach && w.Owner == thread {
		w.Owner = ""
		if err := e.s.WriteJSON(path, w); err != nil {
			return nil, false, err
		}
		return w, true, nil
	} else if err != nil {
		return nil, false, err
	}
	if err := e.CheckThreadSettled(thread); err != nil {
		return nil, false, err
	}
	if attach && w.Owner != thread {
		if err := CheckNotReserved(w); err != nil {
			return nil, false, err
		}
	}
	switch {
	case attach && w.Owner == thread, !attach && w.Owner == "":
		return w, false, nil
	case attach && w.Owner != "":
		return nil, false, fmt.Errorf("worktree %s is %w %s; detach it first", w.ID, ErrOwned, w.Owner)
	case !attach && w.Owner != thread:
		return nil, false, fmt.Errorf("worktree %s is %w %s, not %s", w.ID, ErrOwned, w.Owner, thread)
	}
	if err := e.checkAgentIdle(thread, !attach); err != nil {
		return nil, false, err
	}
	if err := e.CheckNoGuests(w); err != nil {
		return nil, false, err
	}
	head, err := e.Head(w.ID)
	if err != nil {
		return nil, false, err
	}
	pe := &OwnerEvent{Thread: thread, Kind: EventDetach, Head: head.Seq, Time: e.now(), Batch: store.NewID(store.PrefixBatch)}
	if attach {
		w.Owner, pe.Kind = thread, EventAttach
	} else {
		w.Owner = ""
	}
	w.PendingEvent = pe
	if err := e.s.WriteJSON(path, w); err != nil {
		return nil, false, err
	}
	if err := e.atStep("owner-event"); err != nil {
		return nil, false, err
	}
	if err := e.finishOwnerEvent(held, w); err != nil {
		return w, true, err
	}
	return w, true, nil
}

// Head returns the worktree's state at the end of its log. The worktree
// must be published (have worktree.json). It uses
// head.json when that reflects the log's end, and otherwise rebuilds the
// state from start.json and the log and saves it. The cache can be saved
// without the worktree's lock: a stale save is detected and rebuilt by the
// next reader.
func (e *Engine) Head(ref string) (*State, error) {
	return e.head(ref, true)
}

// PeekHead returns the worktree's state at the end of its log, as Head
// does, but never saves head.json: for readers that must write nothing,
// such as Status.
func (e *Engine) PeekHead(ref string) (*State, error) {
	return e.head(ref, false)
}

func (e *Engine) head(ref string, save bool) (*State, error) {
	headPath, err := e.worktreePath(ref, HeadFile)
	if err != nil {
		return nil, err
	}
	if _, err := e.Worktree(ref); err != nil {
		return nil, err
	}
	log, err := e.s.WorktreeLog(ref, EditsLog)
	if err != nil {
		return nil, err
	}
	end, err := log.End()
	if err != nil {
		return nil, err
	}
	// A missing or unreadable cache is rebuilt.
	var cached State
	if err := store.ReadJSON(headPath, &cached); err == nil && cached.Offset == end && cached.Manifest != nil {
		return &cached, nil
	}
	st, err := e.Replay(ref)
	if err != nil {
		return nil, err
	}
	if !save {
		return st, nil
	}
	if err := e.s.WriteJSON(headPath, st); err != nil {
		return nil, err
	}
	return st, nil
}

// StateAt returns the worktree's state after record seq (0 is its
// start), by applying records 1 to seq of edits.jsonl to start.json. It
// fails if the log has fewer records.
func (e *Engine) StateAt(ref string, seq int64) (*State, error) {
	return e.StateAtContext(context.Background(), ref, seq)
}

// StateAtContext is StateAt for a caller with a deadline: it stops with
// the context's error between the log's batches.
func (e *Engine) StateAtContext(ctx context.Context, ref string, seq int64) (*State, error) {
	if seq < 0 {
		return nil, fmt.Errorf("worktree %s has no record %d", ref, seq)
	}
	st, err := e.replayContext(ctx, ref, seq)
	if err != nil {
		return nil, err
	}
	if st.Seq != seq {
		return nil, fmt.Errorf("worktree %s has no record %d: its head is %d", ref, seq, st.Seq)
	}
	return st, nil
}

// Replay returns the worktree's state at the end of its log, by applying
// every record of edits.jsonl to start.json. The worktree must be
// published (have worktree.json).
func (e *Engine) Replay(ref string) (*State, error) {
	return e.replay(ref, -1)
}

// errStop ends a log read early.
var errStop = errors.New("stop")

// replay applies the records of edits.jsonl to start.json, up to record
// upTo (all of them if it is negative).
func (e *Engine) replay(ref string, upTo int64) (*State, error) {
	return e.replayContext(context.Background(), ref, upTo)
}

func (e *Engine) replayContext(ctx context.Context, ref string, upTo int64) (*State, error) {
	return e.replayVisit(ctx, ref, upTo, nil)
}

// replayVisit is replayContext calling visit, if it isn't nil, with
// the state at the start and after each record applied: the one state,
// changed in place, which visit must not keep or change.
func (e *Engine) replayVisit(ctx context.Context, ref string, upTo int64, visit func(*State)) (*State, error) {
	startPath, err := e.worktreePath(ref, StartFile)
	if err != nil {
		return nil, err
	}
	if _, err := e.Worktree(ref); err != nil {
		return nil, err
	}
	var start Start
	if err := store.ReadJSON(startPath, &start); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("worktree %s: %w", ref, ErrNotFound)
		}
		return nil, err
	}
	log, err := e.s.WorktreeLog(ref, EditsLog)
	if err != nil {
		return nil, err
	}
	st := &State{Manifest: start.Manifest}
	if st.Manifest == nil {
		st.Manifest = Manifest{}
	}
	if visit != nil {
		visit(st)
	}
	err = log.ReadBatches(func(b store.Batch) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, raw := range b.Records {
			if upTo >= 0 && st.Seq >= upTo {
				return errStop
			}
			if err := st.apply(raw); err != nil {
				return fmt.Errorf("worktree %s: %w", ref, err)
			}
			if visit != nil {
				visit(st)
			}
		}
		st.Offset = b.End
		return nil
	})
	if err != nil && !errors.Is(err, errStop) {
		return nil, err
	}
	return st, nil
}

// apply applies one record of edits.jsonl to st. Records must be numbered
// 1, 2, 3… in log order. Merge and commit records change no path.
func (st *State) apply(raw json.RawMessage) error {
	var h RecordHead
	if err := json.Unmarshal(raw, &h); err != nil {
		return fmt.Errorf("record after %d: %w", st.Seq, err)
	}
	if h.Seq != st.Seq+1 {
		return fmt.Errorf("record %d follows record %d", h.Seq, st.Seq)
	}
	switch h.Kind {
	case KindEdit:
		var ed Edit
		if err := json.Unmarshal(raw, &ed); err != nil {
			return fmt.Errorf("edit %d: %w", h.Seq, err)
		}
		if err := st.Manifest.Apply(ed); err != nil {
			return err
		}
	case KindMerge, KindCommit:
	default:
		return fmt.Errorf("record %d has unknown kind %q", h.Seq, h.Kind)
	}
	st.Seq = h.Seq
	return nil
}
