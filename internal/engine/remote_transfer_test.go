package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/remote/gcsfake"
)

// TestTransfer: at most jobs run at once, every item runs once, and the
// first failure is the one returned, cancelling the rest.
func TestTransfer(t *testing.T) {
	ctx := context.Background()
	items := make([]int, 100)
	for i := range items {
		items[i] = i
	}

	var mu sync.Mutex
	in, most := 0, 0
	seen := map[int]int{}
	err := transfer(ctx, 7, items, func(ctx context.Context, i int) error {
		mu.Lock()
		in++
		most = max(most, in)
		seen[i]++
		mu.Unlock()
		time.Sleep(time.Millisecond)
		mu.Lock()
		in--
		mu.Unlock()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if most > 7 || most < 2 {
		t.Errorf("%d ran at once, want 2 to 7", most)
	}
	for _, i := range items {
		if seen[i] != 1 {
			t.Errorf("item %d ran %d times", i, seen[i])
		}
	}

	// One failure: the others, waiting, see the context end and fail
	// with its error, which isn't reported; items not started are
	// skipped.
	boom := errors.New("boom")
	var started atomic.Int32
	err = transfer(ctx, 4, items, func(ctx context.Context, i int) error {
		started.Add(1)
		if i == 2 {
			return boom
		}
		<-ctx.Done()
		return ctx.Err()
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if n := started.Load(); n > 4 {
		t.Errorf("%d items started after the failure", n)
	}

	// A cancelled parent: its error.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := transfer(cctx, 4, items, func(ctx context.Context, i int) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
	if err := transfer(ctx, 4, nil, func(ctx context.Context, i int) error { return boom }); err != nil {
		t.Fatalf("no items: %v", err)
	}
}

// manyObjects records n files in one sync and then rounds more edits,
// each a batch of its own, in a's worktree.
func manyObjects(t *testing.T, a *machine, n, rounds int) {
	t.Helper()
	_, thread, co := a.start(t)
	for i := range n {
		write(t, co, fmt.Sprintf("data/f%03d.txt", i), fmt.Sprintf("file %d\n", i), 0o644)
	}
	doSync(t, a.e, co, SyncOptions{Agent: "claude-code"})
	for i := range rounds {
		a.work(t, thread, co, fmt.Sprintf("src/r%02d.go", i), fmt.Sprintf("package main // %d\n", i))
	}
}

// addGCSRemote adds a remote under prefix on the fake.
func addGCSRemote(t *testing.T, m *machine, name, prefix string) {
	t.Helper()
	if _, err := m.e.RemoteAdd(context.Background(), name, "gs://"+gcsTestBucket+"/"+prefix); err != nil {
		t.Fatal(err)
	}
}

// TestRemoteGCSParallelFaults: transient failures and lost answers on
// many concurrent uploads and downloads are retried, each upload
// recognizing its own object by its put ID.
func TestRemoteGCSParallelFaults(t *testing.T) {
	a, b, s := twoMachinesGCS(t)
	manyObjects(t, a, 40, 3)
	s.SetLatency(2 * time.Millisecond)
	s.Inject(gcsfake.Fault{Op: gcsfake.OpUpload, Object: "team/pairdb/blobs/", Status: 503, Times: 20})
	s.Inject(gcsfake.Fault{Op: gcsfake.OpUpload, Object: "team/pairdb/blobs/", Drop: true, Times: 10})
	s.Inject(gcsfake.Fault{Op: gcsfake.OpUpload, Object: "team/pairdb/t/", Drop: true, Times: 3})
	s.Inject(gcsfake.Fault{Op: gcsfake.OpUpload, Object: "team/pairdb/w/", Status: 429, Times: 3})
	res := a.push(t)
	if res.Blobs < 40 || res.Present != 0 {
		t.Fatalf("push: %+v", res)
	}
	if s.Pending() != 0 {
		t.Fatalf("%d faults unused", s.Pending())
	}
	// Transfers overlapped. (The fake's count isn't an upper bound: a
	// dropped answer reaches the client before its handler returns, so
	// TestTransfer checks the limit.)
	if n := s.MaxInFlight(); n < 2 {
		t.Errorf("%d requests at once, want at least 2", n)
	}
	s.Inject(gcsfake.Fault{Op: gcsfake.OpMedia, Object: "team/pairdb/blobs/", Status: 503, Times: 20})
	s.Inject(gcsfake.Fault{Op: gcsfake.OpMedia, Object: "team/pairdb/blobs/", Drop: true, Times: 5})
	s.Inject(gcsfake.Fault{Op: gcsfake.OpMedia, Object: "team/pairdb/w/", Status: 500, Times: 3})
	b.pull(t)
	if s.Pending() != 0 {
		t.Fatalf("%d faults unused", s.Pending())
	}
	sameHistory(t, a, b)
}

// TestRemoteGCSParallelFailure: an upload that fails for good stops the
// others at once, reports itself, and creates no generation; an object
// that arrives damaged stops a pull, writing nothing. Running either
// again finishes it.
func TestRemoteGCSParallelFailure(t *testing.T) {
	a, b, s := twoMachinesGCS(t)
	manyObjects(t, a, 40, 2)
	ctx := context.Background()
	// The first upload is refused; every other one hangs until its
	// call gives up.
	s.Inject(gcsfake.Fault{Op: gcsfake.OpUpload, Object: "team/pairdb/blobs/", Status: 400})
	s.Inject(gcsfake.Fault{Op: gcsfake.OpUpload, Object: "team/pairdb/blobs/", Hang: time.Minute, Times: 1000})
	start := time.Now()
	_, err := a.e.RemotePush(ctx, "shared", PushOptions{})
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("the failed push took %v: the hanging uploads weren't cancelled", took)
	}
	if err == nil || !strings.Contains(err.Error(), "uploading blob ") || !strings.Contains(err.Error(), "400") {
		t.Fatalf("push: %v", err)
	}
	for _, n := range s.Names(gcsTestBucket) {
		if strings.HasPrefix(n, "team/pairdb/gen/") || strings.HasPrefix(n, "team/pairdb/w/") || strings.HasPrefix(n, "team/pairdb/t/") {
			t.Errorf("%s uploaded after a blob failed", n)
		}
	}
	if _, err := os.Stat(a.e.s.Root() + "/remotes/shared/push-pending.json"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("push intent: %v", err)
	}
	s.ClearFaults() // the hangs no upload reached
	a.push(t)

	s.Inject(gcsfake.Fault{Op: gcsfake.OpMedia, Object: "team/pairdb/blobs/", Corrupt: true})
	if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); !errors.Is(err, ErrRemoteChanged) {
		t.Fatalf("pull of a damaged blob: %v", err)
	}
	if j, err := b.e.readJournal(); err != nil || j != nil {
		t.Fatalf("journal after a failed download: %v, %v", j, err)
	}
	b.pull(t)
	sameHistory(t, a, b)
}

// TestRemoteGCSParallelSpeedup times a push and a pull against the fake
// with each request delayed, one object at a time and DefaultRemoteJobs
// at a time. The delay is long enough that requests, not the fixed
// costs of planning and replaying, dominate both runs; a shared runner's
// load can still stretch one measurement, so a miss is measured once
// more (against fresh remotes) before it fails.
func TestRemoteGCSParallelSpeedup(t *testing.T) {
	if testing.Short() {
		t.Skip("times transfers")
	}
	a, b, s := twoMachinesGCS(t)
	manyObjects(t, a, 60, 4)
	const latency = 25 * time.Millisecond
	s.SetLatency(latency)
	s.PageSize = 1000 // listings in one page each: what's timed is the transfers
	ctx := context.Background()
	timed := func(what string, fn func() error) time.Duration {
		t.Helper()
		start := time.Now()
		if err := fn(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		return time.Since(start)
	}
	const attempts = 2
	for attempt := 1; ; attempt++ {
		one, many := fmt.Sprintf("one%d", attempt), fmt.Sprintf("many%d", attempt)
		for _, m := range []*machine{a, b} {
			addGCSRemote(t, m, one, one)
			addGCSRemote(t, m, many, many)
		}
		var objects int
		pushOne := timed("push, 1 at a time", func() error {
			res, err := a.e.RemotePush(ctx, one, PushOptions{Jobs: 1})
			if err == nil {
				objects = res.Blobs
				for _, n := range res.Logs {
					objects += n
				}
			}
			return err
		})
		pushMany := timed("push, 16 at a time", func() error {
			_, err := a.e.RemotePush(ctx, many, PushOptions{Jobs: DefaultRemoteJobs})
			return err
		})
		// Dry runs into b's empty PairDB, each from a remote of its own,
		// so neither finds the other's staged downloads.
		pullOne := timed("pull, 1 at a time", func() error {
			_, err := b.e.RemotePull(ctx, one, PullOptions{Jobs: 1, DryRun: true})
			return err
		})
		pullMany := timed("pull, 16 at a time", func() error {
			_, err := b.e.RemotePull(ctx, many, PullOptions{Jobs: DefaultRemoteJobs, DryRun: true})
			return err
		})
		t.Logf("attempt %d: %d objects, %v per request: push %v → %v (%.1f×), pull %v → %v (%.1f×)", attempt,
			objects, latency, pushOne.Round(time.Millisecond), pushMany.Round(time.Millisecond), float64(pushOne)/float64(pushMany),
			pullOne.Round(time.Millisecond), pullMany.Round(time.Millisecond), float64(pullOne)/float64(pullMany))
		var failed []string
		if pushOne < 3*pushMany {
			failed = append(failed, fmt.Sprintf("push: %v one at a time, %v in parallel", pushOne, pushMany))
		}
		if pullOne < 3*pullMany {
			failed = append(failed, fmt.Sprintf("pull: %v one at a time, %v in parallel", pullOne, pullMany))
		}
		if len(failed) == 0 {
			return
		}
		if attempt == attempts {
			for _, f := range failed {
				t.Error(f)
			}
			return
		}
	}
}

// TestRemotePushIntentIncomplete: an interrupted push's intent whose
// objects aren't all on the remote (one blob, or one batch, gone) is
// dropped, not made a generation; the next push uploads them again.
func TestRemotePushIntentIncomplete(t *testing.T) {
	for _, gone := range []string{"blobs", "w"} {
		t.Run(gone, func(t *testing.T) {
			a, b, dir := twoMachines(t)
			ctx := context.Background()
			manyObjects(t, a, 30, 2)
			a.e.step = func(name string) error {
				if name == "remote-push-intent" {
					return errors.New("stop")
				}
				return nil
			}
			if _, err := a.e.RemotePush(ctx, "shared", PushOptions{}); err == nil {
				t.Fatal("push didn't stop")
			}
			a.e.step = nil
			var victim string
			err := filepath.WalkDir(filepath.Join(dir, "o", gone), func(p string, d fs.DirEntry, err error) error {
				if err == nil && d.Type().IsRegular() && victim == "" {
					victim = p
				}
				return err
			})
			if err != nil || victim == "" {
				t.Fatalf("no object under %s: %v", gone, err)
			}
			if err := os.Remove(victim); err != nil {
				t.Fatal(err)
			}
			rec, err := a.e.readReceipt("shared")
			if err != nil {
				t.Fatal(err)
			}
			_, r, unlock, err := a.e.remoteSession(ctx, "shared")
			if err != nil {
				t.Fatal(err)
			}
			got, err := a.e.finishPush(ctx, "shared", r, rec, 0)
			unlock()
			if err != nil || got.Gen != 0 {
				t.Fatalf("finishPush: %+v, %v", got, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "o", "gen", "000000000001")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("generation created from an incomplete intent: %v", err)
			}
			if res := a.push(t); res.Gen != 1 {
				t.Fatalf("push: %+v", res)
			}
			b.pull(t)
			sameHistory(t, a, b)
		})
	}
}
