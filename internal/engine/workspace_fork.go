package engine

import (
	"context"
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

// A workspace fork: `workspace add --fork` makes a thread F that copies
// the conversation of T, the owner of the checkout the add runs in, and
// owns the new workspace's worktree W. See docs/DESIGN.md, "Workspaces:
// a folder per agent session", Fork.

// workspaceFork is the fork's plan in an add's record: everything F is,
// so a retry builds the same F whatever happened to T meanwhile.
type workspaceFork struct {
	// From is T, FromWorktree the source checkout's worktree WT, and At
	// T's last event when the fork was planned.
	From         string `json:"from"`
	FromWorktree string `json:"from_worktree"`
	At           int64  `json:"at"`
	// Thread is F, Worktree W, Batch the batch of F's events.
	Thread   string    `json:"thread"`
	Worktree string    `json:"worktree"`
	Batch    string    `json:"batch"`
	Title    string    `json:"title"`
	Created  time.Time `json:"created"`
	// Events are F's events, numbered and in batch Batch: the copies,
	// an attach of W if they don't show it owned, and the system note.
	Events []Event `json:"events"`
}

// ErrWorkspaceForking is wrapped by the error of an adopt or a mount
// --existing-checkout of a folder whose `workspace add --fork` is
// unfinished, and of a delete of its fork.
var ErrWorkspaceForking = errors.New("a `workspace add --fork` of it is unfinished")

// maxForkPaths bounds the paths the fork's system note lists.
const maxForkPaths = 50

// forkSource finds the checkout that is the repository top, the one
// the workspace is added to, and its worktree's owner, the thread a
// workspace fork forks. A checkout around top (top is a repository
// nested in it) isn't top's.
func (e *Engine) forkSource(top string) (*Worktree, *CheckoutRef, error) {
	w, ref, err := e.FindCheckout(top)
	if err == nil && !samePath(ref.Path, top, top) {
		err = fmt.Errorf("%s is a repository of its own inside checkout %s at %s: %w", top, ref.ID, ref.Path, ErrNotFound)
	}
	if errors.Is(err, ErrNotFound) {
		return nil, nil, fmt.Errorf("--fork forks the thread of the checkout here: %w", err)
	}
	if err != nil {
		return nil, nil, err
	}
	if w.Owner == "" {
		return nil, nil, fmt.Errorf("--fork forks the thread of checkout %s, but its worktree %s has no thread (`pair-tree thread create --worktree %s` makes one)", ref.ID, w.ID, w.ID)
	}
	return w, ref, nil
}

// planWorkspaceFork plans the fork of the thread owning the checkout
// that is the repository top dir into the workspace target, starting at base, and calls
// write with the plan, all holding that thread's locks: it syncs the
// thread's checkouts first, as forking now does. It returns warnings.
// The caller holds target's folder lock.
func (e *Engine) planWorkspaceFork(ctx context.Context, dir, target, base string, write func(*workspaceFork) error) ([]string, error) {
	w0, ref0, err := e.forkSource(dir)
	if err != nil {
		return nil, err
	}
	thread, wt := w0.Owner, w0.ID
	var warnings []string
	err = e.s.WithLocks(ctx, func() ([]store.LockKey, error) {
		w, _, err := e.CheckoutAt(ref0.Path)
		if err != nil {
			return nil, err
		}
		owner := w.Owner
		if owner == "" {
			owner = thread
		}
		return e.ThreadLocks(owner)
	}, func(held *store.Locks) error {
		w, ref, err := e.CheckoutAt(ref0.Path)
		if err != nil {
			return err
		}
		if ref.ID != ref0.ID || w.ID != wt || w.Owner != thread {
			return fmt.Errorf("checkout %s changed while the fork waited (its worktree is %s, owned by %q now); run it again", ref0.ID, w.ID, w.Owner)
		}
		if err := e.CheckThreadSettled(thread); err != nil {
			return err
		}
		parent, err := e.Thread(thread)
		if err != nil {
			return err
		}
		if err := e.atStep("workspace-fork-plan"); err != nil {
			return err
		}
		_, failed, err := e.SyncThreadHeld(ctx, held, thread, SyncOptions{IfChanged: true})
		if err != nil {
			return err
		}
		for _, f := range failed {
			warnings = append(warnings, fmt.Sprintf("syncing thread %s before forking it: %s; its unsynced edits there are left out of the fork", thread, f))
		}
		owned, err := e.ListWorktrees(thread)
		if err != nil {
			return err
		}
		var others []string
		for _, o := range owned {
			if o.ID != wt {
				others = append(others, o.ID)
			}
		}
		if len(others) > 0 {
			warnings = append(warnings, fmt.Sprintf("thread %s's other worktrees (%s) aren't forked into the workspace; `pair-tree thread fork %s` and `pair-tree worktree mount` fork them",
				thread, strings.Join(others, ", "), thread))
		}
		events, err := e.Events(thread)
		if err != nil {
			return err
		}
		for i, ev := range events {
			if ev.Seq != int64(i)+1 {
				return fmt.Errorf("thread %s: event #%d follows #%d", thread, ev.Seq, i)
			}
		}
		var at int64
		if n := len(events); n > 0 {
			at = events[n-1].Seq
		}
		f := &workspaceFork{
			From: thread, FromWorktree: wt, At: at,
			Thread: store.NewID(store.PrefixThread), Worktree: store.NewID(store.PrefixWorktree),
			Batch: store.NewID(store.PrefixBatch), Created: e.now(),
		}
		f.Title = "fork of " + thread
		if parent.Title != "" {
			f.Title = parent.Title + " (fork)"
		}
		evs := forkEvents(events, map[string]string{wt: f.Worktree})
		zero := int64(0)
		if _, ok := OwnedAt(derefEvents(evs), at)[f.Worktree]; !ok {
			evs = append(evs, &Event{Kind: EventAttach, Worktree: f.Worktree, Head: &zero})
		}
		note, err := e.forkNote(ctx, thread, at, ref.Path, target, base)
		if err != nil {
			return err
		}
		evs = append(evs, &Event{Kind: EventMessage, Role: RoleSystem, Author: "pair-tree", Text: note, Heads: Heads{f.Worktree: 0}})
		now := e.now()
		for i, ev := range evs {
			ev.Seq, ev.Batch = int64(i)+1, f.Batch
			if ev.Time.IsZero() {
				ev.Time = now
			}
			f.Events = append(f.Events, *ev)
		}
		return write(f)
	})
	return warnings, err
}

// forkNote is the system event that tells a workspace fork's sessions
// where its files start: the base commit, without the uncommitted
// changes the source folder had.
func (e *Engine) forkNote(ctx context.Context, thread string, at int64, source, target, base string) (string, error) {
	repo, err := gitx.Open(ctx, source)
	if err != nil {
		return "", err
	}
	changed, err := repo.ChangedSince(ctx, base)
	if err != nil {
		return "", err
	}
	changed = slices.DeleteFunc(changed, IsGenerated)
	var b strings.Builder
	fmt.Fprintf(&b, "Forked from thread %s at #%d into the workspace %s, which starts at commit %s.", thread, at, target, base)
	if len(changed) == 0 {
		fmt.Fprintf(&b, " Thread %s's folder %s had no changes from that commit.", thread, source)
		return b.String(), nil
	}
	fmt.Fprintf(&b, " Thread %s's folder %s had changes from that commit that this folder doesn't have:", thread, source)
	for _, p := range firstN(changed, maxForkPaths) {
		b.WriteString("\n  ")
		b.WriteString(p)
	}
	if n := len(changed) - maxForkPaths; n > 0 {
		fmt.Fprintf(&b, "\n  (and %d more)", n)
	}
	return b.String(), nil
}

// writeWorkspaceFork writes the fork F the plan f describes, where it is
// missing, under F's lock: its events first, then thread.json, which
// publishes it (a thread folder without it is no thread to anyone), so
// F is never seen without its conversation. The caller holds the
// workspace folder's lock.
func (e *Engine) writeWorkspaceFork(ctx context.Context, f *workspaceFork) error {
	held, err := e.s.Lock(ctx, store.ThreadLock(f.Thread))
	if err != nil {
		return err
	}
	defer held.Release()
	want := &ThreadParent{Thread: f.From, Event: f.At}
	switch t, err := e.Thread(f.Thread); {
	case err == nil:
		if t.Parent == nil || *t.Parent != *want {
			return fmt.Errorf("thread %s isn't the fork the workspace add planned (its parent is %v)", f.Thread, t.Parent)
		}
		// Written by an add that may have stopped before it was
		// durable: make the log and thread.json so before W names F.
		if len(f.Events) > 0 {
			if found, err := e.EventRecordedHeld(held, f.Thread, f.Batch); err != nil {
				return err
			} else if !found {
				return fmt.Errorf("thread %s lacks the events the workspace add planned", f.Thread)
			}
		}
		dir, err := e.s.ThreadDir(f.Thread)
		if err != nil {
			return err
		}
		return store.SyncDir(dir)
	case !errors.Is(err, ErrNotFound):
		return err
	}
	if len(f.Events) > 0 {
		found, err := e.EventRecordedHeld(held, f.Thread, f.Batch)
		if err != nil {
			return err
		}
		if !found {
			if err := e.atStep("workspace-fork-events"); err != nil {
				return err
			}
			log, err := e.eventsLog(f.Thread)
			if err != nil {
				return err
			}
			recs := make([]any, len(f.Events))
			for i := range f.Events {
				recs[i] = &f.Events[i]
			}
			if _, err := log.Append(held, f.Batch, recs); err != nil {
				return err
			}
		}
	}
	if err := e.atStep("workspace-fork-thread"); err != nil {
		return err
	}
	return e.saveThread(&Thread{ID: f.Thread, Title: f.Title, Parent: want, Created: f.Created})
}

// dropDraftFork removes the folder of the fork f while it is
// unpublished (no thread.json): only the add has seen or written it. A
// published fork is left, and warning says so. The caller holds F's
// lock.
func (e *Engine) dropDraftFork(f *workspaceFork) (warning string, err error) {
	if _, err := e.Thread(f.Thread); err == nil {
		return fmt.Sprintf("thread %s, the add's fork of thread %s, is left as it is: `pair-tree thread delete %s` deletes it", f.Thread, f.From, f.Thread), nil
	} else if !errors.Is(err, ErrNotFound) {
		return "", err
	}
	dir, err := e.s.ThreadDir(f.Thread)
	if err != nil {
		return "", err
	}
	if err := e.s.RemoveTree(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return "", nil
}

// dropForkAdopt removes the adopt of the folder path that a cancelled
// `workspace add --fork` planned with its fork's worktree wt, and that
// worktree's folder while unpublished, so the folder can be added
// again. An adopt planning another worktree isn't the add's: it stays.
// The caller holds the folder's lock and wt's.
func (e *Engine) dropForkAdopt(path, wt string) error {
	intentPath, err := e.s.AdoptPath(store.FolderKey(path))
	if err != nil {
		return err
	}
	intent, ok, err := e.readAdoptIntent(intentPath, path)
	if err != nil || !ok || intent.Worktree != wt {
		return err
	}
	if _, err := e.Worktree(wt); errors.Is(err, ErrNotFound) {
		dir, err := e.s.WorktreeDir(wt)
		if err != nil {
			return err
		}
		if err := e.s.RemoveTree(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	} else if err != nil {
		return err
	}
	return e.s.RemoveFile(intentPath)
}

// forkAddOf returns the folder of an unfinished `workspace add --fork`
// whose fork is thread, if any.
func (e *Engine) forkAddOf(thread string) (string, error) {
	rec, err := e.findForkAdd(func(r *workspaceRecord) bool { return r.Fork.Thread == thread })
	if err != nil || rec == nil {
		return "", err
	}
	return rec.Path, nil
}

// checkNotForking refuses a change of owner of the worktree wt while an
// unfinished `workspace add --fork` plans it for its fork. The caller
// holds the worktree's lock.
func (e *Engine) checkNotForking(wt string) error {
	rec, err := e.findForkAdd(func(r *workspaceRecord) bool { return r.Fork.Worktree == wt })
	if err != nil || rec == nil {
		return err
	}
	return fmt.Errorf("worktree %s: %w (the workspace %s): run the add again to finish it, or `pair-tree workspace remove --force %s` to cancel it",
		wt, ErrWorkspaceForking, rec.Path, rec.Path)
}

// findForkAdd returns the record of an unfinished `workspace add
// --fork` whose plan match accepts, if any.
func (e *Engine) findForkAdd(match func(*workspaceRecord) bool) (*workspaceRecord, error) {
	dir := filepath.Join(e.s.Root(), "workspaces")
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, ent := range ents {
		if !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		var rec workspaceRecord
		if err := store.ReadJSON(filepath.Join(dir, ent.Name()), &rec); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if rec.Op == workspaceAdd && rec.Fork != nil && match(&rec) {
			return &rec, nil
		}
	}
	return nil, nil
}

// checkNoForkAdd refuses while an unfinished `workspace add --fork`
// makes thread. The caller holds the thread's lock.
func (e *Engine) checkNoForkAdd(thread string) error {
	path, err := e.forkAddOf(thread)
	if err != nil || path == "" {
		return err
	}
	return fmt.Errorf("thread %s: %w (the workspace %s): run the add again to finish it, or `pair-tree workspace remove --force %s` to cancel it",
		thread, ErrWorkspaceForking, path, path)
}

// PendingForkAdd returns the folder of an unfinished `workspace add
// --fork` at dir or a folder above it, if any. A SessionStart there
// waits for it (WaitForAdd) before it looks for a checkout.
func (e *Engine) PendingForkAdd(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	for d := abs; ; d = filepath.Dir(d) {
		rec, _, err := e.readWorkspaceRecord(d)
		if err != nil {
			return "", err
		}
		if rec != nil && rec.Op == workspaceAdd && rec.Fork != nil {
			return d, nil
		}
		if filepath.Dir(d) == d {
			return "", nil
		}
	}
}

// WaitForAdd waits for whatever holds the folder's lock (an add of it)
// to finish.
func (e *Engine) WaitForAdd(ctx context.Context, path string) error {
	held, err := e.s.Lock(ctx, store.FolderLock(store.FolderKey(path)))
	if err != nil {
		return err
	}
	return held.Release()
}
