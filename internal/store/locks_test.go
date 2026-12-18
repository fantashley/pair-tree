package store

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSortLockKeys(t *testing.T) {
	got := SortLockKeys([]LockKey{
		ProjectLock("p"), ThreadLock("t2"), CheckoutLock("c2"), WorktreeLock("w"),
		ThreadLock("t1"), CheckoutLock("c1"), ThreadLock("t2"),
	})
	want := []LockKey{
		CheckoutLock("c1"), CheckoutLock("c2"), WorktreeLock("w"),
		ThreadLock("t1"), ThreadLock("t2"), ProjectLock("p"),
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestLockHolds(t *testing.T) {
	s := newStore(t)
	held, err := s.Lock(context.Background(), ThreadLock("t"), CheckoutLock("c"), ThreadLock("t"))
	if err != nil {
		t.Fatal(err)
	}
	if !held.Holds(ThreadLock("t")) || !held.Holds(CheckoutLock("c")) || held.Holds(WorktreeLock("t")) {
		t.Errorf("Holds wrong for %v", held.Keys())
	}
	if !held.HoldsIn(s, ThreadLock("t")) || held.HoldsIn(newStore(t), ThreadLock("t")) {
		t.Error("HoldsIn didn't check the store")
	}
	if len(held.Keys()) != 2 {
		t.Errorf("keys: %v", held.Keys())
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lock(context.Background(), ThreadLock("../x")); err == nil {
		t.Error("locked a bad id")
	}
	if _, err := s.Lock(context.Background(), WorktreeLock("wt_A")); err == nil {
		t.Error("locked a mixed-case id")
	}
	if _, err := s.Lock(context.Background(), LockKey{Class: 9, ID: "x"}); err == nil {
		t.Error("locked an unknown class")
	}
}

func TestLockRetain(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	held, err := s.Lock(ctx, CheckoutLock("c"), WorktreeLock("w"), ProjectLock("p"))
	if err != nil {
		t.Fatal(err)
	}
	if err := held.Retain(ThreadLock("t")); !errors.Is(err, ErrLockNotHeld) {
		t.Errorf("retaining a lock not held: %v", err)
	}
	if err := held.Retain(CheckoutLock("c")); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(held.Keys()) != fmt.Sprint([]LockKey{CheckoutLock("c")}) || !held.HoldsIn(s, CheckoutLock("c")) {
		t.Errorf("keys: %v", held.Keys())
	}
	// The others are free; the checkout's isn't.
	other, err := s.Lock(ctx, WorktreeLock("w"), ProjectLock("p"))
	if err != nil {
		t.Fatal(err)
	}
	other.Release()
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := s.Lock(short, CheckoutLock("c")); err == nil {
		t.Error("took a retained lock")
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestLockExcludesAndTimesOut(t *testing.T) {
	s := newStore(t)
	held, err := s.Lock(context.Background(), WorktreeLock("w"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := s.Lock(ctx, CheckoutLock("c"), WorktreeLock("w")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want a timeout", err)
	}
	// The failed attempt released the checkout lock it had taken.
	c, err := s.Lock(ctx2(t), CheckoutLock("c"))
	if err != nil {
		t.Fatalf("checkout lock still held: %v", err)
	}
	c.Release()

	done := make(chan error, 1)
	go func() {
		l, err := s.Lock(context.Background(), WorktreeLock("w"))
		if err == nil {
			l.Release()
		}
		done <- err
	}()
	select {
	case <-done:
		t.Fatal("got a held lock")
	case <-time.After(30 * time.Millisecond):
	}
	held.Release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func ctx2(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	t.Cleanup(cancel)
	return ctx
}

// TestLockOrderNoDeadlock has goroutines take random overlapping sets,
// given in random order, and checks that they never deadlock and that each
// lock is held by one goroutine at a time.
func TestLockOrderNoDeadlock(t *testing.T) {
	s := newStore(t)
	all := []LockKey{
		CheckoutLock("c1"), CheckoutLock("c2"), WorktreeLock("w1"), WorktreeLock("w2"),
		ThreadLock("t1"), ThreadLock("t2"), ProjectLock("p1"),
	}
	holders := make([]atomic.Int32, len(all))
	index := map[LockKey]int{}
	for i, k := range all {
		index[k] = i
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Go(func() {
			for range 100 {
				var keys []LockKey
				for _, i := range rand.Perm(len(all))[:1+rand.IntN(len(all))] {
					keys = append(keys, all[i])
				}
				held, err := s.Lock(ctx, keys...)
				if err != nil {
					errs <- err
					return
				}
				for _, k := range held.Keys() {
					if holders[index[k]].Add(1) != 1 {
						errs <- fmt.Errorf("%v held twice", k)
					}
				}
				for _, k := range held.Keys() {
					holders[index[k]].Add(-1)
				}
				held.Release()
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestWithLocksRetriesWhenSetChanges(t *testing.T) {
	s := newStore(t)
	var calls int
	owner := "t1"
	err := s.WithLocks(context.Background(), func() ([]LockKey, error) {
		calls++
		keys := []LockKey{WorktreeLock("w"), ThreadLock(owner)}
		if calls == 1 {
			owner = "t2" // ownership changes while the locks are taken
		}
		return keys, nil
	}, func(held *Locks) error {
		if !held.Holds(ThreadLock("t2")) || held.Holds(ThreadLock("t1")) {
			return fmt.Errorf("ran with %v", held.Keys())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 4 {
		t.Errorf("plan ran %d times, want 4", calls)
	}

	// A smaller set on the second look is covered: no retry.
	calls = 0
	err = s.WithLocks(context.Background(), func() ([]LockKey, error) {
		calls++
		if calls == 1 {
			return []LockKey{WorktreeLock("w"), ThreadLock("t1")}, nil
		}
		return []LockKey{WorktreeLock("w")}, nil
	}, func(*Locks) error { return nil })
	if err != nil || calls != 2 {
		t.Errorf("subset: calls %d, err %v", calls, err)
	}

	// A set that never settles gives up.
	n := 0
	err = s.WithLocks(context.Background(), func() ([]LockKey, error) {
		n++
		return []LockKey{ThreadLock(strconv.Itoa(n))}, nil
	}, func(*Locks) error { return nil })
	if !errors.Is(err, ErrLockSetUnstable) {
		t.Errorf("unstable: %v", err)
	}

	// Errors from fn come back, and the locks are released.
	boom := errors.New("boom")
	err = s.WithLocks(context.Background(), func() ([]LockKey, error) {
		return []LockKey{WorktreeLock("w")}, nil
	}, func(*Locks) error { return boom })
	if !errors.Is(err, boom) {
		t.Errorf("fn error: %v", err)
	}
	held, err := s.Lock(ctx2(t), WorktreeLock("w"))
	if err != nil {
		t.Fatalf("lock not released: %v", err)
	}
	held.Release()
}

// TestLockAcrossProcesses checks that a lock held by another process
// excludes this one. The test binary re-runs itself as the holder.
func TestLockAcrossProcesses(t *testing.T) {
	if os.Getenv("PAIRTREE_LOCK_HELPER") != "" {
		return
	}
	s := newStore(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestLockHelperProcess$")
	cmd.Env = append(os.Environ(), "PAIRTREE_LOCK_HELPER=1", "PAIRTREE_HOME="+s.Root())
	stdout, _ := cmd.StdoutPipe()
	stdin, _ := cmd.StdinPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 6)
	if _, err := stdout.Read(buf); err != nil || string(buf[:5]) != "ready" {
		t.Fatalf("helper: %q, %v", buf, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := s.Lock(ctx, ThreadLock("shared")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("took a lock another process holds: %v", err)
	}
	stdin.Close() // the helper exits, releasing its lock
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	held, err := s.Lock(ctx2(t), ThreadLock("shared"))
	if err != nil {
		t.Fatal(err)
	}
	held.Release()
}

func TestLockHelperProcess(t *testing.T) {
	if os.Getenv("PAIRTREE_LOCK_HELPER") == "" {
		t.Skip("helper for TestLockAcrossProcesses")
	}
	s, err := OpenDefault()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lock(context.Background(), ThreadLock("shared")); err != nil {
		t.Fatal(err)
	}
	os.Stdout.WriteString("ready\n")
	var b [1]byte
	os.Stdin.Read(b[:])
	os.Exit(0)
}

func TestWithLocksReleasesOnPanic(t *testing.T) {
	s := newStore(t)
	func() {
		defer func() { recover() }()
		s.WithLocks(context.Background(), func() ([]LockKey, error) {
			return []LockKey{ThreadLock("t")}, nil
		}, func(*Locks) error { panic("boom") })
	}()
	held, err := s.Lock(ctx2(t), ThreadLock("t"))
	if err != nil {
		t.Fatalf("lock still held after a panic: %v", err)
	}
	held.Release()
}

func TestLockCanceled(t *testing.T) {
	s := newStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	held, err := s.Lock(ctx, WorktreeLock("wt_a"))
	if !errors.Is(err, context.Canceled) {
		held.Release()
		t.Fatalf("Lock with a canceled context: %v", err)
	}
}

func TestBlobGuard(t *testing.T) {
	s := newStore(t)
	other, err := Open(s.Root())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	held, err := s.Lock(ctx, CheckoutLock("c"))
	if err != nil {
		t.Fatal(err)
	}
	if !held.HoldsIn(s, GuardKey) || len(held.Keys()) != 1 {
		t.Fatalf("set %v doesn't hold the guard", held.Keys())
	}
	// Nested sets share the hold.
	inner, err := s.Lock(ctx, ThreadLock("t"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.LockGCExclusive(ctx); !errors.Is(err, ErrGuardHeld) {
		t.Errorf("exclusive while holding it shared: %v", err)
	}
	// Another handle (another process) can't take it exclusive.
	if _, err := other.LockGCExclusive(ctx2short(t)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("exclusive while shared: %v", err)
	}
	inner.Release()
	if _, err := other.LockGCExclusive(ctx2short(t)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("exclusive while the outer set holds it: %v", err)
	}
	// A retained set drops the guard: it can't store blobs.
	if err := held.Retain(CheckoutLock("c")); err != nil {
		t.Fatal(err)
	}
	if held.Holds(GuardKey) {
		t.Error("Retain kept the guard")
	}
	if _, err := s.NewBlobBatch(held).Put([]byte("x")); !errors.Is(err, ErrNoGuard) {
		t.Errorf("put without the guard: %v", err)
	}
	if _, err := s.PutBlob(nil, []byte("x")); !errors.Is(err, ErrNoGuard) {
		t.Errorf("put with no set: %v", err)
	}
	ex, err := other.LockGCExclusive(ctx2short(t))
	if err != nil {
		t.Fatalf("exclusive once released: %v", err)
	}
	// While gc holds it, no set can be taken.
	if _, err := s.Lock(ctx2short(t), WorktreeLock("w")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a set while gc holds the guard: %v", err)
	}
	ex.Release()
	held.Release()
	g, err := s.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	g.Release()
}

func TestMemoryBlobs(t *testing.T) {
	s := newStore(t)
	g, err := s.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer g.Release()
	stored, err := s.PutBlob(g, []byte("stored"))
	if err != nil {
		t.Fatal(err)
	}
	m := s.NewMemoryBlobs()
	h, err := m.Put([]byte("memory only"))
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.HasBlob(h); ok {
		t.Error("a memory batch stored a blob")
	}
	for hash, want := range map[string]string{h: "memory only", stored: "stored"} {
		if got, err := m.Get(hash); err != nil || string(got) != want {
			t.Errorf("Get %s: %q, %v", hash, got, err)
		}
	}
	if err := m.Commit(); err != nil {
		t.Fatal(err)
	}
}

func ctx2short(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	t.Cleanup(cancel)
	return ctx
}

func TestBlobBatchKeep(t *testing.T) {
	s := newStore(t)
	g, err := s.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer g.Release()
	h, err := s.PutBlob(g, []byte("kept"))
	if err != nil {
		t.Fatal(err)
	}
	b := s.NewBlobBatch(g)
	if err := b.Keep(h); err != nil {
		t.Fatal(err)
	}
	p, _ := s.blobPath(h)
	if !b.shards[filepath.Dir(p)] {
		t.Error("Keep didn't add the blob's folder to the batch's fsyncs")
	}
	if err := b.Keep("nothex"); err == nil {
		t.Error("Keep took an invalid hash")
	}
	if err := b.Commit(); err != nil {
		t.Fatal(err)
	}
}

// TestLockExclusive: the guard held exclusive keeps other handles' lock
// sets out, lets its own take sets, and a pull's journal refuses every
// hold but a recovering one.
func TestLockExclusive(t *testing.T) {
	s := newStore(t)
	other, err := Open(s.Root())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ex, err := s.LockExclusive(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	// The same handle takes a set under it, and can append.
	held, err := s.Lock(ctx, ThreadLock("t"))
	if err != nil {
		t.Fatal(err)
	}
	log, err := s.ThreadLog("thread_x", "events.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	held2, err := s.Lock(ctx, log.Lock())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(held2, "b_1", []any{map[string]any{"seq": 1}}); err != nil {
		t.Fatal(err)
	}
	held2.Release()
	held.Release()
	// Another handle waits.
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := other.Lock(short, ThreadLock("u")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("another handle under the exclusive guard: %v", err)
	}
	if _, err := s.LockExclusive(ctx, false); !errors.Is(err, ErrGuardHeld) {
		t.Fatalf("exclusive twice: %v", err)
	}
	if err := ex.Release(); err != nil {
		t.Fatal(err)
	}

	// A journal refuses shared, exclusive and gc holds; recovery may.
	if err := os.WriteFile(s.PullPendingPath(), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Lock(ctx, ThreadLock("u")); !errors.Is(err, ErrPullPending) {
		t.Fatalf("lock set during a pending pull: %v", err)
	}
	if _, err := other.Lock(ctx); !errors.Is(err, ErrPullPending) {
		t.Fatalf("guard alone during a pending pull: %v", err)
	}
	if _, err := other.LockGCExclusive(ctx); !errors.Is(err, ErrPullPending) {
		t.Fatalf("gc during a pending pull: %v", err)
	}
	if _, err := other.LockExclusive(ctx, false); !errors.Is(err, ErrPullPending) {
		t.Fatalf("exclusive during a pending pull: %v", err)
	}
	rec, err := other.LockExclusive(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if held, err := other.Lock(ctx, ThreadLock("u")); err != nil {
		t.Fatalf("a set under the recovering hold: %v", err)
	} else {
		held.Release()
	}
	os.Remove(s.PullPendingPath())
	rec.Release()
	if held, err := other.Lock(ctx, ThreadLock("u")); err != nil {
		t.Fatal(err)
	} else {
		held.Release()
	}
}

func TestLockRemote(t *testing.T) {
	s := newStore(t)
	other, err := Open(s.Root())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	unlock, err := s.LockRemote(ctx, "shared")
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := other.LockRemote(short, "shared"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second holder: %v", err)
	}
	// An uncontended lock isn't taken with a context already done.
	done, stop := context.WithCancel(ctx)
	stop()
	if _, err := s.LockRemote(done, "idle"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled context: %v", err)
	}
	if _, err := s.LockRemote(ctx, "Bad Name"); err == nil {
		t.Fatal("a bad name locked")
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	u2, err := other.LockRemote(ctx, "shared")
	if err != nil {
		t.Fatal(err)
	}
	u2()
}
