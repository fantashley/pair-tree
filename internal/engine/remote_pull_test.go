package engine

import (
	"context"
	"io"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/fantashley/pair-tree/internal/remote"
)

// keyHook is a remote whose first Get of a key matching match runs hook
// first (once, whichever download worker gets there).
type keyHook struct {
	remote.Remote
	match func(string) bool
	hook  func()
	once  sync.Once
}

func (g *keyHook) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if g.match(key) {
		g.once.Do(g.hook)
	}
	return g.Remote.Get(ctx, key)
}

// TestRemotePullLogCutWhileDownloading: a local log the new generations
// don't touch, cut while a whole pull downloads, is pulled again by the
// plan made under the lock, not left behind with the receipt moved on.
func TestRemotePullLogCutWhileDownloading(t *testing.T) {
	a, b, _ := twoMachines(t)
	_, t1, co1 := a.start(t)
	_, t2, co2 := a.start(t)
	a.work(t, t2, co2, "two.txt", "two\n")
	a.push(t)
	b.pull(t)
	a.work(t, t1, co1, "one.txt", "one\n")
	a.push(t)
	log, err := b.e.eventsLog(t2)
	if err != nil {
		t.Fatal(err)
	}
	local, err := b.e.readLog(log)
	if err != nil || len(local) < 2 {
		t.Fatalf("b's log of %s: %d batches, %v", t2, len(local), err)
	}
	r := remoteOf(t, b)
	cut := false
	b.e.remoteOpener = func(*RemoteConfig) (remote.Remote, error) {
		return &keyHook{Remote: r, match: func(k string) bool { return strings.HasPrefix(k, threadKey(t1)+"/") && strings.Contains(k, "/b/") },
			hook: func() {
				cut = true
				if err := os.Truncate(log.Path(), local[len(local)-2].End); err != nil {
					t.Error(err)
				}
			}}, nil
	}
	b.pull(t)
	b.e.remoteOpener = nil
	if !cut {
		t.Fatal("the pull downloaded no batch of " + t1)
	}
	sameHistory(t, a, b)
}
