package engine

import (
	"context"
	"errors"
	"sync"
)

// DefaultRemoteJobs is how many objects a push or pull transfers at
// once unless told otherwise (PushOptions.Jobs, PullOptions.Jobs).
const DefaultRemoteJobs = 16

// remoteJobs returns the number of transfers to run at once: n, else
// DefaultRemoteJobs.
func remoteJobs(n int) int {
	if n <= 0 {
		return DefaultRemoteJobs
	}
	return n
}

// transfer runs fn for each item, at most jobs at once, and waits for
// them. The first failure cancels the context the others run under, and
// is the one returned: what fails only because of that cancellation
// isn't reported. Items not started by then are skipped. With ctx done
// and no failure, it returns ctx's error.
func transfer[T any](ctx context.Context, jobs int, items []T, fn func(context.Context, T) error) error {
	if len(items) == 0 {
		return ctx.Err()
	}
	tctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var (
		mu    sync.Mutex
		first error
	)
	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if first == nil {
			first = err
			cancel(err)
		}
	}
	work := make(chan T)
	var wg sync.WaitGroup
	for range min(remoteJobs(jobs), len(items)) {
		wg.Go(func() {
			for it := range work {
				if tctx.Err() != nil {
					continue
				}
				if err := fn(tctx, it); err != nil {
					fail(err)
				}
			}
		})
	}
feed:
	for _, it := range items {
		select {
		case work <- it:
		case <-tctx.Done():
			break feed
		}
	}
	close(work)
	wg.Wait()
	if first != nil {
		return first
	}
	return ctx.Err()
}

// errIncomplete stops a transfer that has found its answer (an object
// missing or different) early.
var errIncomplete = errors.New("incomplete")
