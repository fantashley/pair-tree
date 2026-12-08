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
	Included  []string  `json:"included,omitempty"`
	Tombstone bool      `json:"tombstone,omitempty"`
	Created   time.Time `json:"created"`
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

// CheckThreadID reports whether id is a well-formed thread ID.
//
// TODO(issue 6): Attach and Detach must also check that the thread exists
// and record attach and detach events in its log.
func CheckThreadID(id string) error {
	if !store.HasPrefix(id, store.PrefixThread) {
		return fmt.Errorf("%q is not a thread ID (like thread_7k2m9q4x1c0p)", id)
	}
	return nil
}

// Attach makes thread the owner of the worktree ref. It refuses a
// worktree another thread owns; attaching the owner again changes nothing.
// changed reports whether the owner was set.
func (e *Engine) Attach(ctx context.Context, ref, thread string) (w *Worktree, changed bool, err error) {
	return e.setOwner(ctx, ref, thread, true)
}

// Detach leaves the worktree ref without an owner. thread must be its
// owner; detaching a detached worktree changes nothing.
func (e *Engine) Detach(ctx context.Context, ref, thread string) (w *Worktree, changed bool, err error) {
	return e.setOwner(ctx, ref, thread, false)
}

func (e *Engine) setOwner(ctx context.Context, ref, thread string, attach bool) (*Worktree, bool, error) {
	if err := CheckThreadID(thread); err != nil {
		return nil, false, err
	}
	path, err := e.worktreePath(ref, WorktreeFile)
	if err != nil {
		return nil, false, err
	}
	held, err := e.s.Lock(ctx, store.WorktreeLock(ref), store.ThreadLock(thread))
	if err != nil {
		return nil, false, err
	}
	defer held.Release()
	w, err := e.Worktree(ref)
	if err != nil {
		return nil, false, err
	}
	if w.Tombstone {
		return nil, false, fmt.Errorf("worktree %s: %w", ref, ErrNotFound)
	}
	switch {
	case attach && w.Owner == thread, !attach && w.Owner == "":
		return w, false, nil
	case attach && w.Owner != "":
		return nil, false, fmt.Errorf("worktree %s is %w %s; detach it first", ref, ErrOwned, w.Owner)
	case !attach && w.Owner != thread:
		return nil, false, fmt.Errorf("worktree %s is %w %s, not %s", ref, ErrOwned, w.Owner, thread)
	}
	if attach {
		w.Owner = thread
	} else {
		w.Owner = ""
	}
	if err := e.s.WriteJSON(path, w); err != nil {
		return nil, false, err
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

// Replay returns the worktree's state at the end of its log, by applying
// every record of edits.jsonl to start.json. The worktree must be
// published (have worktree.json).
func (e *Engine) Replay(ref string) (*State, error) {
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
	err = log.ReadBatches(func(b store.Batch) error {
		for _, raw := range b.Records {
			if err := st.apply(raw); err != nil {
				return fmt.Errorf("worktree %s: %w", ref, err)
			}
		}
		st.Offset = b.End
		return nil
	})
	if err != nil {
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
