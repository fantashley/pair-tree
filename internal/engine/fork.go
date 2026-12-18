package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/fantashley/pair-tree/internal/store"
)

// ForkOptions say what ForkThread makes.
type ForkOptions struct {
	// Name is the new thread's title; "" means the parent's, marked as a
	// fork.
	Name string
	// At is the event to fork at; nil means now: the thread's last event,
	// with its worktrees at their heads after a sync of their checkouts.
	At *int64
	// Author names the person that sync attributes unsynced edits to;
	// "" means Git's user.name.
	Author string
	// Share makes a shared fork: it forks no worktree, and works in the
	// thread's worktrees, as they are now, as a guest (Thread.Shares),
	// whatever At is.
	Share bool
	// review makes the fork a review thread (review.go).
	review *reviewFork
}

// ForkedWorktree is a worktree a fork made: Worktree, forked from the
// state From.
type ForkedWorktree struct {
	From     StateRef `json:"from"`
	Worktree string   `json:"worktree"`
}

// Forked is what ForkThread did.
type Forked struct {
	Thread *Thread `json:"thread"`
	// Events is how many events were copied.
	Events    int              `json:"events"`
	Worktrees []ForkedWorktree `json:"worktrees"`
	// Synced are the syncs run first (forking now), and Failed those
	// that failed: their unsynced edits stay out of the fork.
	Synced []SyncResult `json:"synced,omitempty"`
	Failed []string     `json:"failed,omitempty"`
	// Warnings say what went wrong after the fork was made whole: a
	// review that couldn't be given its title.
	Warnings []string `json:"warnings,omitempty"`
}

// forkLocks returns the locks a fork of thread needs: forking now, or
// sharing, ThreadLocks (it syncs the checkouts first); at an event, the
// thread's lock and the locks of the worktrees it owned then, which a
// delete mustn't remove meanwhile. Then the new thread's lock.
func (e *Engine) forkLocks(thread, newThread string, at *int64, share bool) ([]store.LockKey, error) {
	var keys []store.LockKey
	if at == nil || share {
		var err error
		if keys, err = e.ThreadLocks(thread); err != nil {
			return nil, err
		}
	} else {
		events, err := e.Events(thread)
		if err != nil {
			return nil, err
		}
		keys = append(keys, store.ThreadLock(thread))
		for id := range OwnedAt(events, *at) {
			if store.HasPrefix(id, store.PrefixWorktree) {
				keys = append(keys, store.WorktreeLock(id))
			}
		}
	}
	return store.SortLockKeys(append(keys, store.ThreadLock(newThread))), nil
}

// ForkThread forks the thread at event opts.At, or now: a new thread
// whose conversation is a copy of the thread's events up to that one,
// and, for each worktree the thread owned at that point, a new worktree
// owned by the new thread that starts from that worktree's state there
// (docs/DESIGN.md, "Pairtree worktree", fork). Each new worktree's
// start.json is that state in full (conflict entries included), its
// fork_origin names it, and it takes the parent's base commit and
// included paths. It refuses while the thread is reverting or being
// deleted.
//
// Forking now syncs the thread's checkouts first; a sync that fails
// (while an agent's tool runs, say) leaves that checkout's unsynced
// edits out, and is reported in Failed.
func (e *Engine) ForkThread(ctx context.Context, thread string, opts ForkOptions) (*Forked, error) {
	if _, err := e.Thread(thread); err != nil {
		return nil, err
	}
	id := store.NewID(store.PrefixThread)
	var res *Forked
	err := e.s.WithLocks(ctx, func() ([]store.LockKey, error) {
		return e.forkLocks(thread, id, opts.At, opts.Share)
	}, func(held *store.Locks) error {
		var err error
		res, err = e.forkHeld(ctx, held, thread, id, opts)
		return err
	})
	return res, err
}

// checkForkEvent refuses an event the thread doesn't have.
func (e *Engine) checkForkEvent(thread string, at int64) error {
	events, err := e.Events(thread)
	if err != nil {
		return err
	}
	var last int64
	if n := len(events); n > 0 {
		last = events[n-1].Seq
	}
	if at < 0 || at > last {
		return fmt.Errorf("thread %s has no event #%d (its events are #1 to #%d)", thread, at, last)
	}
	return nil
}

func (e *Engine) forkHeld(ctx context.Context, held *store.Locks, thread, id string, opts ForkOptions) (*Forked, error) {
	parent, err := e.Thread(thread)
	if err != nil {
		return nil, err
	}
	if err := e.CheckThreadSettled(thread); err != nil {
		return nil, err
	}
	if opts.At != nil {
		// Checked before anything is synced, so a bad event changes
		// nothing; checked again below.
		if err := e.checkForkEvent(thread, *opts.At); err != nil {
			return nil, err
		}
	}
	res := &Forked{Worktrees: []ForkedWorktree{}}
	sources := Heads{}
	if opts.At == nil || opts.Share {
		res.Synced, res.Failed, err = e.SyncThreadHeld(ctx, held, thread, SyncOptions{Author: opts.Author, IfChanged: true})
		if err != nil {
			return nil, err
		}
		if opts.review != nil && len(res.Failed) > 0 {
			// A review pins the state it starts from: not one that
			// misses edits on disk.
			return nil, fmt.Errorf("thread %s isn't reviewed as it is now, since %s (try again, or review it at an event: --at): %s",
				thread, plural(len(res.Failed), "a sync of its checkouts failed", "syncs of its checkouts failed"), strings.Join(res.Failed, "; "))
		}
		owned, err := e.ListWorktrees(thread)
		if err != nil {
			return nil, err
		}
		if sources, err = e.headsHeld(held, owned); err != nil {
			return nil, err
		}
	}
	var shares []string
	if opts.Share {
		// It shares what the thread owns and what it shares, and forks
		// none of it.
		for w := range sources {
			shares = append(shares, w)
		}
		live, err := e.liveShares(parent)
		if err != nil {
			return nil, err
		}
		shares = unionSorted(shares, live)
		sources = Heads{}
	}
	events, err := e.Events(thread)
	if err != nil {
		return nil, err
	}
	var last int64
	if n := len(events); n > 0 {
		last = events[n-1].Seq
	}
	at := last
	if opts.At != nil {
		at = *opts.At
		if at < 0 || at > last {
			return nil, fmt.Errorf("thread %s has no event #%d (its events are #1 to #%d)", thread, at, last)
		}
	}
	if opts.At != nil && !opts.Share {
		sources = OwnedAt(events, at)
		keys := []store.LockKey{}
		for w := range sources {
			keys = append(keys, store.WorktreeLock(w))
		}
		if err := e.checkHeld(held, "forking thread "+thread, keys); err != nil {
			return nil, err
		}
	}
	if opts.review != nil && len(sources) != 1 {
		return nil, fmt.Errorf("a review has one worktree to review: thread %s owned %d at #%d", thread, len(sources), at)
	}
	copied := events
	for i, ev := range events {
		if ev.Seq != int64(i)+1 {
			return nil, fmt.Errorf("thread %s: event #%d follows #%d", thread, ev.Seq, i)
		}
		if ev.Seq > at {
			copied = events[:i]
			break
		}
	}

	// The new worktrees: start.json and head.json first, unpublished.
	forks := map[string]string{} // parent worktree → its fork
	var docs []*Worktree
	for _, src := range slices.Sorted(maps.Keys(sources)) {
		w, err := e.Worktree(src)
		if errors.Is(err, ErrNotFound) {
			return nil, fmt.Errorf("worktree %s, which thread %s owned at #%d, is gone", src, thread, at)
		}
		if err != nil {
			return nil, err
		}
		st, err := e.StateAt(src, sources[src])
		if err != nil {
			return nil, err
		}
		nw := &Worktree{
			ID: store.NewID(store.PrefixWorktree), Project: w.Project, Repo: w.Repo, Source: w.Source,
			Rev: w.Rev, BaseCommit: w.BaseCommit, ForkOrigin: &StateRef{Worktree: src, Seq: sources[src]},
			Owner: id, Included: slices.Clone(w.Included), Gitlinks: w.Gitlinks, Created: e.now(),
		}
		if err := e.atStep("fork-start"); err != nil {
			return nil, err
		}
		for name, doc := range map[string]any{StartFile: Start{Manifest: st.Manifest}, HeadFile: State{Manifest: st.Manifest}} {
			path, err := e.worktreePath(nw.ID, name)
			if err != nil {
				return nil, err
			}
			if err := e.s.WriteJSON(path, doc); err != nil {
				return nil, err
			}
		}
		forks[src] = nw.ID
		docs = append(docs, nw)
		res.Worktrees = append(res.Worktrees, ForkedWorktree{From: *nw.ForkOrigin, Worktree: nw.ID})
	}

	// The thread, then its worktrees, then its events.
	title := opts.Name
	if title == "" {
		title = "fork of " + thread
		if parent.Title != "" {
			title = parent.Title + " (fork)"
		}
	}
	// A review is titled as one once its records are recorded: until
	// then, and if it stops before, it is a fork like any other.
	reviewTitle := ""
	if opts.review != nil && opts.Name == "" {
		reviewTitle = "review of " + thread
		if parent.Title != "" {
			reviewTitle = parent.Title + " (review)"
		}
	}
	if opts.Share && opts.Name == "" {
		title = "shared fork of " + thread
		if parent.Title != "" {
			title = parent.Title + " (shared fork)"
		}
	}
	t := &Thread{ID: id, Title: title, Parent: &ThreadParent{Thread: thread, Event: at}, Created: e.now(), Shares: shares}
	// A shared fork at an earlier event says its files are today's: the
	// note is made before anything is published, so a failure leaves
	// nothing.
	var note string
	if opts.Share && at < last {
		var err error
		if note, err = e.sharedForkNote(thread, at, events, shares); err != nil {
			return nil, err
		}
	}
	if err := e.atStep("fork-thread"); err != nil {
		return nil, err
	}
	if err := e.saveThread(t); err != nil {
		return nil, err
	}
	res.Thread = t
	for _, nw := range docs {
		if err := e.atStep("fork-worktree"); err != nil {
			return res, err
		}
		path, err := e.worktreePath(nw.ID, WorktreeFile)
		if err != nil {
			return res, err
		}
		if err := e.s.WriteJSON(path, nw); err != nil {
			return res, err
		}
	}
	evs := forkEvents(copied, forks)
	res.Events = len(evs)
	// A forked worktree the copies don't show owned (its attach was
	// still pending when forking now) is attached at its start.
	owned := OwnedAt(derefEvents(evs), at)
	for _, src := range slices.Sorted(maps.Keys(forks)) {
		if _, ok := owned[forks[src]]; !ok {
			zero := int64(0)
			evs = append(evs, &Event{Kind: EventAttach, Worktree: forks[src], Head: &zero})
		}
	}
	// A shared fork at an earlier event says its files are today's.
	if note != "" {
		evs = append(evs, &Event{Kind: EventMessage, Role: RoleSystem, Author: "pair-tree", Text: note})
	}
	if rv := opts.review; rv != nil {
		// In the batch of the copies: a review is one from its first
		// event of its own.
		more, err := rv.events(t, res.Worktrees[0])
		if err != nil {
			return res, err
		}
		evs = append(evs, more...)
	}
	if len(evs) > 0 {
		if err := e.atStep("fork-events"); err != nil {
			return res, err
		}
		if err := e.AppendEventsHeld(held, id, evs...); err != nil {
			return res, err
		}
	}
	if reviewTitle != "" {
		if err := e.atStep("review-title"); err != nil {
			return res, err
		}
		// The review is whole without it: failing to write the title
		// fails nothing.
		titled := *t
		titled.Title = reviewTitle
		if err := e.saveThread(&titled); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("the review is made, but titling it %q failed: %v (pair-tree thread rename sets a title)", reviewTitle, err))
		} else {
			res.Thread = &titled
		}
	}
	return res, nil
}

// forkEvents copies a thread's events for its fork, numbered as they
// were, with each forked worktree (forks maps it to its fork) replaced by
// its fork at its start (sequence 0): before the fork point, a fork's
// worktree stands where it started. A worktree that wasn't forked (one
// the thread had detached by then) leaves the heads and the revert
// lists, and its attach and detach events lose their heads: the copies
// keep it as history without making it the new thread's.
func forkEvents(events []Event, forks map[string]string) []*Event {
	out := make([]*Event, 0, len(events))
	// keep maps a worktree list onto the forks, dropping the worktrees
	// that weren't forked: the new thread doesn't own them.
	keep := func(ws []string) []string {
		if ws == nil {
			return nil
		}
		out := []string{}
		for _, w := range ws {
			if f, ok := forks[w]; ok {
				out = append(out, f)
			}
		}
		return out
	}
	for _, ev := range events {
		c := ev
		c.Batch = ""
		// A copy of what is recorded, a review's records included:
		// history in the new thread (review.go).
		c.record = true
		if ev.Heads != nil {
			c.Heads = Heads{}
			for w := range ev.Heads {
				if f, ok := forks[w]; ok {
					c.Heads[f] = 0
				}
			}
		}
		if ev.Worktree != "" {
			// An attach or detach of a worktree that wasn't forked
			// stays in the conversation, naming the parent's
			// worktree, but without a head: it gives the new thread
			// no claim on it (OwnedAt, a revert).
			if f, ok := forks[ev.Worktree]; ok {
				c.Worktree = f
				if ev.Head != nil {
					zero := int64(0)
					c.Head = &zero
				}
			} else {
				c.Head = nil
			}
		}
		c.Detached = keep(ev.Detached)
		c.Left = keep(ev.Left)
		out = append(out, &c)
	}
	return out
}

func derefEvents(evs []*Event) []Event {
	out := make([]Event, len(evs))
	for i, ev := range evs {
		out[i] = *ev
	}
	return out
}
