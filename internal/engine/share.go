package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/store"
)

// ClaimTTL is how long a claim lasts (docs/DESIGN.md, "Sharing
// worktrees"). A var for tests.
var ClaimTTL = 10 * time.Minute

// Claim is claims/<checkout>.json: the next session that binds in the
// checkout binds to Thread, a shared fork, until Expires.
type Claim struct {
	Thread   string    `json:"thread"`
	Checkout string    `json:"checkout"`
	Time     time.Time `json:"time"`
	Expires  time.Time `json:"expires"`
}

// Expired reports whether the claim no longer counts at now.
func (c *Claim) Expired(now time.Time) bool { return !now.Before(c.Expires) }

// ErrNotShared is wrapped by the error a claim returns for a checkout
// whose worktree the thread doesn't share.
var ErrNotShared = errors.New("isn't shared with the thread")

// liveShares returns the thread's shares that still count: worktrees
// that exist and aren't tombstoned.
func (e *Engine) liveShares(t *Thread) ([]string, error) {
	var out []string
	for _, id := range t.Shares {
		w, err := e.Worktree(id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !w.Tombstone {
			out = append(out, id)
		}
	}
	return out, nil
}

// Shares reports whether the thread shares the worktree: it is in its
// Shares, exists and isn't tombstoned.
func (e *Engine) Shares(t *Thread, worktree string) (bool, error) {
	if !slices.Contains(t.Shares, worktree) {
		return false, nil
	}
	w, err := e.Worktree(worktree)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !w.Tombstone, nil
}

// ClaimAt reads the claim on the checkout, or nil if there is none.
func (e *Engine) ClaimAt(checkout string) (*Claim, error) {
	path, err := e.s.ClaimPath(checkout)
	if err != nil {
		return nil, err
	}
	var c Claim
	if err := store.ReadJSON(path, &c); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return &c, nil
}

// RemoveClaimHeld removes the claim on the checkout, whose lock held
// must hold.
func (e *Engine) RemoveClaimHeld(held *store.Locks, checkout string) error {
	if err := e.checkHeld(held, "removing the claim on checkout "+checkout, []store.LockKey{store.CheckoutLock(checkout)}); err != nil {
		return err
	}
	path, err := e.s.ClaimPath(checkout)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return e.s.RemoveFile(path)
}

// Claimed is what ClaimCheckout did.
type Claimed struct {
	Claim Claim  `json:"claim"`
	Path  string `json:"path"` // the checkout's folder
}

// ClaimCheckout claims the checkout at or above dir for the thread, a
// shared fork of its worktree: the next session that binds there binds
// to the thread (docs/DESIGN.md, "Sharing worktrees"). It replaces any
// claim on the checkout. It refuses a worktree the thread doesn't share
// (ErrNotShared), and a thread being reverted or deleted.
func (e *Engine) ClaimCheckout(ctx context.Context, thread, dir string) (*Claimed, error) {
	if _, err := e.Thread(thread); err != nil {
		return nil, err
	}
	_, ref, err := e.FindCheckout(dir)
	if err != nil {
		return nil, err
	}
	var res *Claimed
	err = e.s.WithLocks(ctx, func() ([]store.LockKey, error) {
		if err := e.atStep("claim-lock"); err != nil {
			return nil, err
		}
		return store.SortLockKeys([]store.LockKey{store.CheckoutLock(ref.ID), store.ThreadLock(thread)}), nil
	}, func(held *store.Locks) error {
		t, err := e.Thread(thread)
		if err != nil {
			return err
		}
		if err := e.CheckThreadSettled(thread); err != nil {
			return err
		}
		co, err := e.Checkout(ref.ID)
		if err != nil {
			return err
		}
		// It may have been unregistered while the locks were awaited.
		w, err := e.Worktree(co.Worktree)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(w.Checkouts, func(c CheckoutRef) bool { return c.ID == ref.ID }) {
			return fmt.Errorf("the checkout at %s isn't one of %s's any more", ref.Path, co.Worktree)
		}
		ok, err := e.Shares(t, co.Worktree)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("the worktree %s of the checkout at %s %w %s (its shares: %v)", co.Worktree, ref.Path, ErrNotShared, thread, t.Shares)
		}
		now := e.now()
		c := Claim{Thread: thread, Checkout: ref.ID, Time: now, Expires: now.Add(ClaimTTL)}
		path, err := e.s.ClaimPath(ref.ID)
		if err != nil {
			return err
		}
		if err := e.s.WriteJSON(path, c); err != nil {
			return err
		}
		res = &Claimed{Claim: c, Path: ref.Path}
		return nil
	})
	return res, err
}

// sharedForkNote is the system event that ends a shared fork's copies
// when it forks at an event before the thread's last: the conversation
// stops there, while the shared files are as they are now. For each
// shared worktree it lists the paths changed since (the thread's head
// of it at the event, from events, against its head now).
func (e *Engine) sharedForkNote(thread string, at int64, events []Event, shares []string) (string, error) {
	then := OwnedAt(events, at)
	var b strings.Builder
	fmt.Fprintf(&b, "Forked from thread %s at #%d as a shared fork: this conversation stops at #%d, but the shared files are as they are now, not as they were then.", thread, at, at)
	for _, wt := range shares {
		now, err := e.PeekHead(wt)
		if err != nil {
			return "", err
		}
		h, ok := then[wt]
		if !ok {
			fmt.Fprintf(&b, "\nWorktree %s wasn't thread %s's at #%d.", wt, thread, at)
			continue
		}
		old, err := e.StateAt(wt, h)
		if err != nil {
			return "", err
		}
		changed := changedPaths(old.Manifest, now.Manifest)
		if len(changed) == 0 {
			fmt.Fprintf(&b, "\nWorktree %s hasn't changed since #%d.", wt, at)
			continue
		}
		fmt.Fprintf(&b, "\nIn worktree %s, %d %s changed since #%d:", wt, len(changed), plural(len(changed), "path", "paths"), at)
		for _, p := range firstN(changed, maxForkPaths) {
			b.WriteString("\n  ")
			b.WriteString(p)
		}
		if n := len(changed) - maxForkPaths; n > 0 {
			fmt.Fprintf(&b, "\n  (and %d more)", n)
		}
	}
	return b.String(), nil
}

// changedPaths returns the paths whose entries differ between a and b,
// sorted.
func changedPaths(a, b Manifest) []string {
	var out []string
	for p := range a {
		ea, eb := entryAt(a, p), entryAt(b, p)
		if !ea.Equal(eb) {
			out = append(out, p)
		}
	}
	for p := range b {
		if _, ok := a[p]; !ok {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}
