package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"
)

// LockClass is the kind of object a lock protects. Classes are listed in the
// global lock order: every command takes all its checkout locks, then all
// its worktree locks, then thread locks, then project locks.
//
// The blob guard (LockGC) comes first of all: every lock set takes it
// shared, and only gc takes it exclusive (see Store.LockGCExclusive and
// docs/DESIGN.md, "Garbage collection").
//
// A folder lock comes before all the others. It serializes adopting one
// project folder, which runs a create and then a mount: a command holding
// a folder lock may take other sets one after another (each in order),
// since nothing takes a folder lock while it holds another lock.
type LockClass int

const (
	LockGC LockClass = iota
	LockFolder
	LockCheckout
	LockWorktree
	LockThread
	LockProject
)

func (c LockClass) String() string {
	switch c {
	case LockGC:
		return "gc"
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

// GuardKey is the blob guard's key. Every lock set holds it (shared), unless
// Retain dropped it; NewBlobBatch and PutBlob need a set that does.
var GuardKey = LockKey{LockGC, "gc"}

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
	s     *Store // the store the locks belong to
	root  string // its PairDB folder
	keys  []LockKey
	files []*os.File // nil for the blob guard, which the store counts
}

// Keys returns the held keys, in lock order, without the blob guard, which
// every set holds shared (Holds(GuardKey) says whether this one does).
func (l *Locks) Keys() []LockKey {
	return slices.DeleteFunc(slices.Clone(l.keys), func(k LockKey) bool { return k == GuardKey })
}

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
	for i := len(l.keys) - 1; i >= 0; i-- {
		if err := l.releaseOne(i); err != nil {
			errs = append(errs, err)
		}
	}
	l.files = nil
	l.keys = nil
	l.root = ""
	return errors.Join(errs...)
}

// releaseOne releases the i'th held lock.
func (l *Locks) releaseOne(i int) error {
	if l.keys[i] == GuardKey {
		return l.s.releaseGuard()
	}
	f := l.files[i]
	var errs []error
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		errs = append(errs, err)
	}
	if err := f.Close(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Retain releases every held lock except those in keep, which must all be
// held, and goes on holding those. Releasing never breaks the global
// order, so a command can keep part of its set, say a checkout's lock
// while it runs something slow, without letting another command in
// between. The blob guard is released too unless keep names GuardKey.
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
		if err := l.releaseOne(i); err != nil {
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
	case LockGC, LockFolder, LockCheckout, LockWorktree, LockThread, LockProject:
	default:
		return "", fmt.Errorf("unknown lock class %d", int(k.Class))
	}
	return s.objectPath(k.ID, "locks", k.Class.String(), k.ID+".lock")
}

// Lock takes every lock in keys, and the blob guard (shared), in the global
// lock order, and returns them as one set. Duplicates are ignored. It
// waits for locks held elsewhere until ctx is done, and takes none if ctx
// is already done. With no keys it takes the blob guard alone.
//
// A goroutine must not call Lock while it holds another set: that would
// break the global order. Compute the whole set first, or use WithLocks.
// A set holding only the blob guard is the exception: the guard comes
// first in the order, and a process holding it doesn't lock it again.
func (s *Store) Lock(ctx context.Context, keys ...LockKey) (*Locks, error) {
	held, err := s.lock(ctx, keys)
	if err == nil || !journalPending(err) {
		return held, err
	}
	if fn := s.mayRecover(); fn != nil {
		// Nothing else is held: finish an automatic pull's journal, or
		// a join's the automatic worker started, then take the locks
		// again (see PullRecovery).
		if rerr := fn(ctx); rerr != nil {
			return nil, rerr
		}
		return s.lock(ctx, keys)
	}
	return held, err
}

// journalPending reports whether err is the refusal of a pull's or a
// join's journal.
func journalPending(err error) bool {
	return errors.Is(err, ErrPullPending) || errors.Is(err, ErrJoinPending)
}

// mayRecover returns the PullRecovery that may finish a journal met
// while taking locks: the one set, if this handle holds no lock; else
// nil.
func (s *Store) mayRecover() PullRecovery {
	fn := s.recovery.Load()
	if fn == nil || s.outside.Load() > 0 {
		return nil
	}
	s.guard.mu.Lock()
	defer s.guard.mu.Unlock()
	if s.guard.n != 0 {
		return nil
	}
	return *fn
}

func (s *Store) lock(ctx context.Context, keys []LockKey) (*Locks, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sorted := SortLockKeys(append(slices.Clone(keys), GuardKey))
	held := &Locks{s: s, root: s.root}
	for _, k := range sorted {
		if k == GuardKey {
			if err := s.acquireGuard(ctx); err != nil {
				held.Release()
				return nil, err
			}
			held.files = append(held.files, nil)
			held.keys = append(held.keys, k)
			continue
		}
		if k.Class == LockGC {
			held.Release()
			return nil, fmt.Errorf("%s: unknown blob guard", k)
		}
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
	if err := s.writable(); err != nil {
		return nil, err
	}
	p, err := s.lockPath(k)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return nil, err
	}
	// Lock files are never deleted: removing one while another process
	// waits on it would let two holders in at once.
	return s.lockFile(ctx, p, k, syscall.LOCK_EX)
}

// lockFile opens the lock file at p and flocks it with how (LOCK_EX or
// LOCK_SH).
func (s *Store) lockFile(ctx context.Context, p string, k LockKey, how int) (*os.File, error) {
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := flock(ctx, f, how); err != nil {
		f.Close()
		return nil, fmt.Errorf("locking %s: %w", k, err)
	}
	return f, nil
}

func flock(ctx context.Context, f *os.File, how int) error {
	fd := int(f.Fd())
	if ctx.Done() == nil {
		for {
			err := syscall.Flock(fd, how)
			if err != syscall.EINTR {
				return err
			}
		}
	}
	delay := time.Millisecond
	for {
		err := syscall.Flock(fd, how|syscall.LOCK_NB)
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

// guard counts this store handle's shared holds of the blob guard: the
// file is locked once, by the first hold, and unlocked by the last.
type guard struct {
	mu sync.Mutex
	n  int
	f  *os.File
}

// acquireGuard takes a shared hold of the blob guard.
func (s *Store) acquireGuard(ctx context.Context) error {
	s.guard.mu.Lock()
	defer s.guard.mu.Unlock()
	if s.guard.n > 0 {
		s.guard.n++
		return nil
	}
	var f *os.File
	var err error
	if s.readOnly {
		f, err = s.readGuard(ctx)
	} else {
		var p string
		if p, err = s.guardPath(); err == nil {
			f, err = s.lockFile(ctx, p, GuardKey, syscall.LOCK_SH)
		}
	}
	if err != nil {
		return err
	}
	if err := s.checkJoinPending(); err != nil {
		unlockClose(f)
		return err
	}
	if err := s.checkPullPending(); err != nil {
		unlockClose(f)
		return err
	}
	s.guard.f, s.guard.n = f, 1
	return nil
}

// ErrPullPending is wrapped by the error every lock set, and gc, returns
// while an interrupted remote pull's journal exists: see
// docs/DESIGN.md, "Pull".
var ErrPullPending = errors.New("an interrupted remote pull must be finished first: run pair-tree remote pull")

// checkPullPending returns an error wrapping ErrPullPending if a pull's
// journal exists. It is called holding the guard, which the pull holds
// exclusive while it writes or removes the journal.
func (s *Store) checkPullPending() error {
	_, err := os.Lstat(s.PullPendingPath())
	if err == nil {
		return fmt.Errorf("%w", ErrPullPending)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// ErrJoinPending is wrapped by the error every lock returns while an
// interrupted project join's journal exists: see docs/DESIGN.md,
// "Joining two projects".
var ErrJoinPending = errors.New("an interrupted project join must be finished first: run pair-tree project join")

// checkJoinPending returns an error wrapping ErrJoinPending if a join's
// journal exists and this handle isn't the one joining.
func (s *Store) checkJoinPending() error {
	if s.joining.Load() {
		return nil
	}
	_, err := os.Lstat(s.JoinPendingPath())
	if err == nil {
		return fmt.Errorf("%w", ErrJoinPending)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// gated returns an outside lock just taken, unless a join's journal
// exists: then it releases the lock and returns ErrJoinPending.
func (s *Store) gated(unlock func() error, err error) (func() error, error) {
	if err != nil {
		return nil, err
	}
	if err := s.checkJoinPending(); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

func unlockClose(f *os.File) error {
	var errs []error
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		errs = append(errs, err)
	}
	if err := f.Close(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// LockExclusive takes the blob guard exclusive and returns it as a set
// holding only the guard. While it is held no other process holds any
// lock set, and this one may take lock sets (they count the hold, as a
// set taken under a guard-only set does). Remote push takes it to read a
// consistent snapshot, and pull to apply what it pulled. It fails with
// ErrPullPending while a pull's journal exists, unless recovering (the
// pull that finishes it). It must be taken holding no other lock.
func (s *Store) LockExclusive(ctx context.Context, recovering bool) (*Locks, error) {
	held, err := s.lockExclusive(ctx, recovering)
	if err == nil || recovering || !journalPending(err) {
		return held, err
	}
	if fn := s.mayRecover(); fn != nil {
		if rerr := fn(ctx); rerr != nil {
			return nil, rerr
		}
		return s.lockExclusive(ctx, recovering)
	}
	return held, err
}

func (s *Store) lockExclusive(ctx context.Context, recovering bool) (*Locks, error) {
	if err := s.writable(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.guard.mu.Lock()
	defer s.guard.mu.Unlock()
	if s.guard.n > 0 {
		return nil, ErrGuardHeld
	}
	p, err := s.guardPath()
	if err != nil {
		return nil, err
	}
	f, err := s.lockFile(ctx, p, GuardKey, syscall.LOCK_EX)
	if err != nil {
		return nil, err
	}
	if err := s.checkJoinPending(); err != nil {
		unlockClose(f)
		return nil, err
	}
	if !recovering {
		if err := s.checkPullPending(); err != nil {
			unlockClose(f)
			return nil, err
		}
	}
	s.guard.f, s.guard.n = f, 1
	return &Locks{s: s, root: s.root, keys: []LockKey{GuardKey}, files: []*os.File{nil}}, nil
}

// LockRemote takes the lock of the remote named name
// (locks/remote/<name>.lock), which serializes the commands that read or
// write its configuration and receipt. It is taken before the blob guard,
// holding no other lock. Release it with the returned function.
func (s *Store) LockRemote(ctx context.Context, name string) (func() error, error) {
	if err := CheckObjectID(name); err != nil {
		return nil, fmt.Errorf("remote name: %w", err)
	}
	p := filepath.Join(s.root, "locks", "remote", name+".lock")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return nil, err
	}
	return s.gated(s.lockOutside(ctx, p, "remote:"+name, true))
}

// lockOutside takes the lock file at p, outside every lock set, waiting
// for it if wait, and counts it as held outside sets (Store.outside)
// until the returned function releases it. Without wait it fails with
// ErrLockBusy when another holds it.
func (s *Store) lockOutside(ctx context.Context, p, id string, wait bool) (func() error, error) {
	if err := s.writable(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return nil, err
	}
	var f *os.File
	var err error
	if wait {
		f, err = s.lockFile(ctx, p, LockKey{Class: LockFolder, ID: id}, syscall.LOCK_EX)
	} else {
		if f, err = os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o644); err == nil {
			if ferr := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); ferr != nil {
				f.Close()
				f, err = nil, ferr
				if ferr == syscall.EWOULDBLOCK {
					err = ErrLockBusy
				}
			}
		}
	}
	if err != nil {
		return nil, err
	}
	s.outside.Add(1)
	var once sync.Once
	return func() error {
		var err error
		once.Do(func() {
			err = unlockClose(f)
			s.outside.Add(-1)
		})
		return err
	}, nil
}

// ErrLockBusy is returned by a lock taken without waiting that another
// holds.
var ErrLockBusy = errors.New("held by another process")

// LockAuto takes the automatic push and pull worker's lock
// (locks/auto.lock) without waiting: ErrLockBusy if another worker holds
// it. It is taken before any other lock. See docs/DESIGN.md, "Automatic
// push and pull".
func (s *Store) LockAuto(ctx context.Context) (func() error, error) {
	return s.gated(s.lockAuto(ctx))
}

func (s *Store) lockAuto(ctx context.Context) (func() error, error) {
	return s.lockOutside(ctx, filepath.Join(s.root, "locks", "auto.lock"), "auto", false)
}

// AutoRunning reports whether a worker holds the automatic worker's
// lock, without keeping it.
func (s *Store) AutoRunning(ctx context.Context) (bool, error) {
	unlock, err := s.lockAuto(ctx)
	if errors.Is(err, ErrLockBusy) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, unlock()
}

// LockAutoState takes the lock around one update of a project's
// automatic mapping or state (locks/auto-state.lock). It is taken last:
// after the worker's lock or a remote's, never holding a lock set or the
// blob guard.
func (s *Store) LockAutoState(ctx context.Context) (func() error, error) {
	return s.gated(s.lockOutside(ctx, filepath.Join(s.root, "locks", "auto-state.lock"), "auto-state", true))
}

// LockLLM takes the lock around one update of the model providers
// (locks/llm.lock). It is taken alone.
func (s *Store) LockLLM(ctx context.Context) (func() error, error) {
	return s.gated(s.lockOutside(ctx, filepath.Join(s.root, "locks", "llm.lock"), "llm", true))
}

// releaseGuard ends a shared hold of the blob guard.
func (s *Store) releaseGuard() error {
	s.guard.mu.Lock()
	defer s.guard.mu.Unlock()
	if s.guard.n == 0 {
		return fmt.Errorf("%s: %w", GuardKey, ErrLockNotHeld)
	}
	s.guard.n--
	if s.guard.n > 0 {
		return nil
	}
	f := s.guard.f
	s.guard.f = nil
	var errs []error
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		errs = append(errs, err)
	}
	if err := f.Close(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// readGuard takes the blob guard shared for a read-only handle: through
// a descriptor opened read-only on the lock file, which it never
// creates (ErrNeverWritten without one). flock needs no write access.
func (s *Store) readGuard(ctx context.Context) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(s.root, "locks", "gc", "gc.lock"), os.O_RDONLY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNeverWritten
	}
	if err != nil {
		return nil, err
	}
	if err := flock(ctx, f, syscall.LOCK_SH); err != nil {
		f.Close()
		return nil, fmt.Errorf("locking %s: %w", GuardKey, err)
	}
	return f, nil
}

func (s *Store) guardPath() (string, error) {
	p := filepath.Join(s.root, "locks", "gc", "gc.lock")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	return p, nil
}

// ErrGuardHeld is returned by LockGCExclusive when this store handle holds
// the blob guard shared: waiting would never end.
var ErrGuardHeld = errors.New("this process holds the blob guard")

// GCLock is the blob guard held exclusive. Release it once.
type GCLock struct{ f *os.File }

// Release releases the exclusive blob guard.
func (g *GCLock) Release() error {
	if g == nil || g.f == nil {
		return nil
	}
	f := g.f
	g.f = nil
	var errs []error
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		errs = append(errs, err)
	}
	if err := f.Close(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// LockGCExclusive takes the blob guard exclusive, waiting until ctx is
// done. While it is held no lock set can be taken, so no command is
// between storing a blob and publishing what names it. Only gc takes it,
// and it must hold no other lock.
func (s *Store) LockGCExclusive(ctx context.Context) (*GCLock, error) {
	l, err := s.lockGCExclusive(ctx)
	if err == nil || !journalPending(err) {
		return l, err
	}
	// An automatic pull's journal, and a join's the automatic worker
	// started, are finished here too (see PullRecovery); any other
	// still refuses.
	if fn := s.mayRecover(); fn != nil {
		if rerr := fn(ctx); rerr != nil {
			return nil, rerr
		}
		return s.lockGCExclusive(ctx)
	}
	return l, err
}

func (s *Store) lockGCExclusive(ctx context.Context) (*GCLock, error) {
	if err := s.writable(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.guard.mu.Lock()
	n := s.guard.n
	s.guard.mu.Unlock()
	if n > 0 {
		return nil, ErrGuardHeld
	}
	p, err := s.guardPath()
	if err != nil {
		return nil, err
	}
	f, err := s.lockFile(ctx, p, GuardKey, syscall.LOCK_EX)
	if err != nil {
		return nil, err
	}
	if err := s.checkJoinPending(); err != nil {
		unlockClose(f)
		return nil, err
	}
	if err := s.checkPullPending(); err != nil {
		unlockClose(f)
		return nil, err
	}
	return &GCLock{f: f}, nil
}
