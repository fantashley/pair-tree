package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

// LockClass is the kind of object a lock protects. Classes are listed in the
// global lock order: every command takes all its checkout locks, then all
// its worktree locks, then thread locks, then project locks.
//
// A folder lock comes before all of them. It serializes adopting one
// project folder, which runs a create and then a mount: a command holding
// a folder lock may take other sets one after another (each in order),
// since nothing takes a folder lock while it holds another lock.
type LockClass int

const (
	LockFolder LockClass = iota
	LockCheckout
	LockWorktree
	LockThread
	LockProject
)

func (c LockClass) String() string {
	switch c {
	case LockFolder:
		return "folder"
	case LockCheckout:
		return "checkout"
	case LockWorktree:
		return "worktree"
	case LockThread:
		return "thread"
	case LockProject:
		return "project"
	}
	return fmt.Sprintf("LockClass(%d)", int(c))
}

// LockKey names one lock.
type LockKey struct {
	Class LockClass
	ID    string
}

func (k LockKey) String() string { return k.Class.String() + ":" + k.ID }

// FolderLock, CheckoutLock, WorktreeLock, ThreadLock and ProjectLock
// build lock keys. A folder lock's id is the folder's key (FolderKey).
func FolderLock(key string) LockKey  { return LockKey{LockFolder, key} }
func CheckoutLock(id string) LockKey { return LockKey{LockCheckout, id} }
func WorktreeLock(id string) LockKey { return LockKey{LockWorktree, id} }
func ThreadLock(id string) LockKey   { return LockKey{LockThread, id} }
func ProjectLock(id string) LockKey  { return LockKey{LockProject, id} }

func compareKeys(a, b LockKey) int {
	if a.Class != b.Class {
		return int(a.Class) - int(b.Class)
	}
	switch {
	case a.ID < b.ID:
		return -1
	case a.ID > b.ID:
		return 1
	}
	return 0
}

// SortLockKeys sorts keys into the global lock order and removes duplicates.
func SortLockKeys(keys []LockKey) []LockKey {
	out := slices.Clone(keys)
	slices.SortFunc(out, compareKeys)
	return slices.Compact(out)
}

// Locks is a set of held locks. Release it exactly once.
type Locks struct {
	root  string // the PairDB folder the locks belong to
	keys  []LockKey
	files []*os.File
}

// Keys returns the held keys, in lock order.
func (l *Locks) Keys() []LockKey { return slices.Clone(l.keys) }

// Holds reports whether k is one of the held locks.
func (l *Locks) Holds(k LockKey) bool {
	if l == nil {
		return false
	}
	_, ok := slices.BinarySearchFunc(l.keys, k, compareKeys)
	return ok
}

// HoldsIn reports whether k is one of the held locks and they were taken
// in the store s.
func (l *Locks) HoldsIn(s *Store, k LockKey) bool {
	if l == nil || s == nil || l.root != s.root {
		return false
	}
	_, ok := slices.BinarySearchFunc(l.keys, k, compareKeys)
	return ok
}

// Release releases every lock in the set, in reverse order.
func (l *Locks) Release() error {
	var errs []error
	for _, f := range slices.Backward(l.files) {
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
			errs = append(errs, err)
		}
		if err := f.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	l.files = nil
	l.keys = nil
	l.root = ""
	return errors.Join(errs...)
}

// Retain releases every held lock except those in keep, which must all be
// held, and goes on holding those. Releasing never breaks the global
// order, so a command can keep part of its set, say a checkout's lock
// while it runs something slow, without letting another command in
// between.
func (l *Locks) Retain(keep ...LockKey) error {
	for _, k := range keep {
		if !l.Holds(k) {
			return fmt.Errorf("%s: %w", k, ErrLockNotHeld)
		}
	}
	var errs []error
	var keys []LockKey
	var files []*os.File
	for i := len(l.keys) - 1; i >= 0; i-- {
		if slices.Contains(keep, l.keys[i]) {
			continue
		}
		f := l.files[i]
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
			errs = append(errs, err)
		}
		if err := f.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	for i, k := range l.keys {
		if slices.Contains(keep, k) {
			keys = append(keys, k)
			files = append(files, l.files[i])
		}
	}
	l.keys, l.files = keys, files
	return errors.Join(errs...)
}

func (s *Store) lockPath(k LockKey) (string, error) {
	switch k.Class {
	case LockFolder, LockCheckout, LockWorktree, LockThread, LockProject:
	default:
		return "", fmt.Errorf("unknown lock class %d", int(k.Class))
	}
	return s.objectPath(k.ID, "locks", k.Class.String(), k.ID+".lock")
}

// Lock takes every lock in keys, in the global lock order, and returns them
// as one set. Duplicates are ignored. It waits for locks held elsewhere
// until ctx is done, and takes none if ctx is already done.
//
// A goroutine must not call Lock while it holds another set: that would
// break the global order. Compute the whole set first, or use WithLocks.
func (s *Store) Lock(ctx context.Context, keys ...LockKey) (*Locks, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sorted := SortLockKeys(keys)
	held := &Locks{root: s.root}
	for _, k := range sorted {
		f, err := s.lockOne(ctx, k)
		if err != nil {
			held.Release()
			return nil, err
		}
		held.files = append(held.files, f)
		held.keys = append(held.keys, k)
	}
	return held, nil
}

func (s *Store) lockOne(ctx context.Context, k LockKey) (*os.File, error) {
	p, err := s.lockPath(k)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return nil, err
	}
	// Lock files are never deleted: removing one while another process
	// waits on it would let two holders in at once.
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := flock(ctx, f); err != nil {
		f.Close()
		return nil, fmt.Errorf("locking %s: %w", k, err)
	}
	return f, nil
}

func flock(ctx context.Context, f *os.File) error {
	fd := int(f.Fd())
	if ctx.Done() == nil {
		for {
			err := syscall.Flock(fd, syscall.LOCK_EX)
			if err != syscall.EINTR {
				return err
			}
		}
	}
	delay := time.Millisecond
	for {
		err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EINTR {
			return err
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		delay = min(delay*2, 25*time.Millisecond)
	}
}

// ErrLockSetUnstable is returned by WithLocks when the set of locks a
// command needs keeps changing while it waits for them.
var ErrLockSetUnstable = errors.New("the locks needed kept changing; try again")

// maxLockAttempts bounds WithLocks' retries.
const maxLockAttempts = 64

// WithLocks runs fn holding the locks that plan says are needed.
//
// plan reads the state that decides the lock set (owners, checkouts, the
// open turn) and returns the keys. WithLocks takes those locks, then calls
// plan again under them. If the second set needs a lock that isn't held, the
// state changed while it waited: it releases everything and starts over.
// Otherwise it runs fn, which must re-read any state it depends on.
func (s *Store) WithLocks(ctx context.Context, plan func() ([]LockKey, error), fn func(*Locks) error) error {
	for range maxLockAttempts {
		want, err := plan()
		if err != nil {
			return err
		}
		held, err := s.Lock(ctx, want...)
		if err != nil {
			return err
		}
		again, err := plan()
		if err != nil {
			held.Release()
			return err
		}
		covered := true
		for _, k := range again {
			if !held.Holds(k) {
				covered = false
				break
			}
		}
		if !covered {
			if err := held.Release(); err != nil {
				return err
			}
			continue
		}
		return runHolding(held, fn)
	}
	return ErrLockSetUnstable
}

// runHolding runs fn and releases held afterwards, even if fn panics.
func runHolding(held *Locks, fn func(*Locks) error) (err error) {
	defer func() {
		if rerr := held.Release(); err == nil {
			err = rerr
		}
	}()
	return fn(held)
}
