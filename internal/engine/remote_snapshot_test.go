package engine

import (
	"context"
	"errors"
	"os"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The local snapshot holds no records: docs/DESIGN.md, "Staging", Memory.

// heapGrowth runs fn and returns how far the live heap grew above what
// it was before, at most, sampled as it ran.
func heapGrowth(t *testing.T, fn func()) int64 {
	t.Helper()
	defer debug.SetGCPercent(debug.SetGCPercent(10))
	debug.FreeOSMemory()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	var peak atomic.Uint64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		var ms runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
			}
			runtime.ReadMemStats(&ms)
			if ms.HeapAlloc > peak.Load() {
				peak.Store(ms.HeapAlloc)
			}
		}
	})
	fn()
	close(stop)
	wg.Wait()
	return int64(peak.Load()) - int64(base.HeapAlloc)
}

// bigThread appends n events of size bytes each to thread on m.
func bigThread(t *testing.T, m *machine, thread string, n, size int, seed uint64) {
	t.Helper()
	for i := range n {
		if _, err := m.e.AppendMessage(context.Background(), thread, MessageOptions{Role: RoleAgent, Author: "claude-code", Text: randomText(seed+uint64(i), size)}); err != nil {
			t.Fatal(err)
		}
	}
}

// TestRemoteLocalHistoryOnDemand pushes, reports and pulls with a large
// local history: none of them holds more than a few of its batches at
// once, a selection's scan of every thread included.
func TestRemoteLocalHistoryOnDemand(t *testing.T) {
	if testing.Short() {
		t.Skip("measures the heap")
	}
	a, b, _ := twoMachines(t)
	wt, thread, _ := a.start(t)
	const n, size = 48, 1 << 20
	bigThread(t, a, thread, n, size, 300)
	project := worktreeProject(t, a, wt)
	ctx := context.Background()
	bound := int64(n * size / 3)
	check := func(what string, fn func()) {
		t.Helper()
		grew := heapGrowth(t, fn)
		t.Logf("%s with %d MiB of local events: the heap grew by %.1f MiB at most", what, n*size>>20, float64(grew)/(1<<20))
		if grew > bound {
			t.Errorf("%s: the heap grew by %d bytes, with %d of local history", what, grew, n*size)
		}
	}

	// A selected push: the selection reads every thread's events, and
	// the upload makes each batch's object in its task.
	var pr *PushResult
	check("push --project", func() {
		var err error
		if pr, err = a.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Projects: []string{project}}, Jobs: 2}); err != nil {
			t.Fatal(err)
		}
	})
	if pr.Logs[threadKey(thread)] < n {
		t.Fatalf("pushed %v", pr.Logs)
	}
	check("remote status", func() {
		if _, err := a.e.RemoteStatus(ctx, "shared"); err != nil {
			t.Fatal(err)
		}
	})
	b.pull(t)

	// Pulls onto the large history: one selected, one whole.
	bigThread(t, a, thread, 1, 100, 400)
	a.push(t)
	check("pull --project", func() {
		if _, err := b.e.RemotePull(ctx, "shared", PullOptions{Select: PushSelection{Projects: []string{project}}}); err != nil {
			t.Fatal(err)
		}
	})
	bigThread(t, a, thread, 1, 100, 500)
	a.push(t)
	check("pull", func() {
		if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); err != nil {
			t.Fatal(err)
		}
	})
	// And a whole push of it, from b.
	bigThread(t, b, thread, 1, 100, 600)
	check("push", func() {
		if _, err := b.e.RemotePush(ctx, "shared", PushOptions{Jobs: 2}); err != nil {
			t.Fatal(err)
		}
	})
	a.pull(t)
	sameHistory(t, a, b)
}

// TestRemotePushAppendAfterSnapshot: what is appended once the push took
// its snapshot isn't published by it, and the next push publishes it.
func TestRemotePushAppendAfterSnapshot(t *testing.T) {
	a, b, _ := twoMachines(t)
	_, thread, _ := a.start(t)
	bigThread(t, a, thread, 3, 100, 1)
	appended := false
	a.e.step = func(name string) error {
		if name == "remote-push-blobs" && !appended {
			appended = true
			bigThread(t, a, thread, 1, 100, 9)
		}
		return nil
	}
	res := a.push(t)
	a.e.step = nil
	if !appended {
		t.Fatal("the push didn't reach its objects")
	}
	evs, err := a.e.Events(thread)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Logs[threadKey(thread)]; got != len(evs)-1 {
		t.Errorf("the push published %d batches of %d events", got, len(evs))
	}
	wantStates(t, a, map[string]string{threadKey(thread): RemoteAhead})
	a.push(t)
	b.pull(t)
	sameHistory(t, a, b)
	got, err := b.e.Events(thread)
	if err != nil || len(got) != len(evs) {
		t.Errorf("b has %d events, a %d: %v", len(got), len(evs), err)
	}
}

// TestRemotePushBatchChanged: a batch the push's snapshot named that is
// replaced (same ID and size) or cut before it is sent fails the push
// with ErrPushChanged, before any generation is created.
func TestRemotePushBatchChanged(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(t *testing.T, path string, data []byte)
	}{
		{"replaced", func(t *testing.T, path string, data []byte) {
			// One letter of the last event's text, in place.
			i := len(data) - 200
			for data[i] < 'a' || data[i] > 'z' || data[i-1] == '\\' {
				i--
			}
			data[i] = 'a' + (data[i]-'a'+1)%26
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"cut", func(t *testing.T, path string, data []byte) {
			if err := os.Truncate(path, int64(len(data)/2)); err != nil {
				t.Fatal(err)
			}
		}},
		{"gone", func(t *testing.T, path string, _ []byte) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, _, dir := twoMachines(t)
			_, thread, _ := a.start(t)
			bigThread(t, a, thread, 3, 1000, 1)
			log, err := a.e.eventsLog(thread)
			if err != nil {
				t.Fatal(err)
			}
			a.e.step = func(name string) error {
				if name == "remote-push-blobs" {
					data, err := os.ReadFile(log.Path())
					if err != nil {
						t.Fatal(err)
					}
					c.change(t, log.Path(), data)
				}
				return nil
			}
			_, err = a.e.RemotePush(context.Background(), "shared", PushOptions{})
			if !errors.Is(err, ErrPushChanged) || !errors.Is(err, errLocalChanged) {
				t.Fatalf("push: %v", err)
			}
			if gens, _ := os.ReadDir(dir + "/o/gen"); len(gens) != 0 {
				t.Errorf("the remote has %d generations", len(gens))
			}
		})
	}
}

// TestRemoteOwnersLocalChanged: when a thread's log here changes while
// a selected pull indexes ownership (a split cut it), the index takes
// those batches from the remote, and the pull finishes.
func TestRemoteOwnersLocalChanged(t *testing.T) {
	a, b, _ := twoMachines(t)
	_, thread, _ := a.start(t)
	bigThread(t, a, thread, 3, 100, 1)
	a.push(t)
	b.pull(t)
	bigThread(t, a, thread, 2, 100, 2)
	a.push(t)
	log, err := b.e.eventsLog(thread)
	if err != nil {
		t.Fatal(err)
	}
	local, err := b.e.readLog(log)
	if err != nil || len(local) < 2 {
		t.Fatalf("b's log: %d batches, %v", len(local), err)
	}
	cut := false
	b.e.Fail = func(name string) error {
		if name == "owners-local" && !cut {
			cut = true
			if err := os.Truncate(log.Path(), local[len(local)-2].End); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	}
	b.pullSel(t, PushSelection{Threads: []string{thread}})
	b.e.Fail = nil
	if !cut {
		t.Fatal("the pull didn't index b's batches")
	}
	sameHistory(t, a, b)
}
