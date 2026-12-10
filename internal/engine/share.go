package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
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
