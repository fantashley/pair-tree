package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/remote/gcsfake"
	"github.com/fantashley/pair-tree/internal/store"
)

func (m *machine) compact(t *testing.T, opts RemoteCompactOptions) *RemoteCompactResult {
	t.Helper()
	res, err := m.e.RemoteCompact(context.Background(), "shared", opts)
	if err != nil {
		t.Fatalf("remote compact: %v", err)
	}
	return res
}

// numbered lists the numbers of the remote's objects under prefix
// ("gen/", "ckpt/").
func numbered(t *testing.T, r remote.Remote, prefix string) []int64 {
	t.Helper()
	keys, err := r.List(context.Background(), strings.TrimSuffix(prefix, "/"))
	if err != nil {
		t.Fatal(err)
	}
	var out []int64
	for _, k := range keys {
		n, ok := parseNumbered(k, prefix)
		if !ok {
			t.Fatalf("unknown key %s", k)
		}
		out = append(out, n)
	}
	return out
}

func seq(from, to int64) []int64 {
	var out []int64
	for n := from; n <= to; n++ {
		out = append(out, n)
	}
	return out
}

// newMachineLike is another PairDB using the same remote as a: the
// folder at dir, or with a GCS fake the same bucket.
func newMachineLike(t *testing.T, a *machine, dir string, s *gcsfake.Server) *machine {
	t.Helper()
	if s == nil {
		return newMachineOn(t, dir, a.repo)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "pairdb"))
	if err != nil {
		t.Fatal(err)
	}
	c := &machine{e: New(st), repo: a.repo}
	useGCSFake(c.e, s)
	if _, err := c.e.RemoteAdd(context.Background(), "shared", "gs://"+gcsTestBucket+"/team/pairdb"); err != nil {
		t.Fatal(err)
	}
	return c
}

// onBoth runs a test on a folder remote and on the GCS fake.
func onBoth(t *testing.T, run func(t *testing.T, a, b *machine, fresh func() *machine)) {
	t.Run("folder", func(t *testing.T) {
		a, b, dir := twoMachines(t)
		run(t, a, b, func() *machine { return newMachineLike(t, a, dir, nil) })
	})
	t.Run("gcs", func(t *testing.T) {
		a, b, s := twoMachinesGCS(t)
		run(t, a, b, func() *machine { return newMachineLike(t, a, "", s) })
	})
}

// oldVersionReads replays the remote's generations as a version that
// knows formats 1 and 2 does, from the first, and returns the
// generation it refuses at (0 if it reads the whole chain).
func oldVersionReads(t *testing.T, r remote.Remote) int64 {
	t.Helper()
	for n := int64(1); ; n++ {
		g, _, err := readGen(context.Background(), r, n)
		if err != nil {
			t.Fatal(err)
		}
		if g == nil {
			return 0
		}
		if g.Format != RemoteFormat && g.Format != RemoteFormat2 {
			return n
		}
	}
}

func TestRemoteCompact(t *testing.T) {
	onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
		ctx := context.Background()
		_, thread, coA := a.start(t)
		a.work(t, thread, coA, "one.txt", "one\n")
		a.push(t) // 1
		b.pull(t)
		a.work(t, thread, coA, "two.txt", "two\n")
		a.push(t) // 2
		r := remoteOf(t, a)

		// A dry run writes nothing.
		dry, err := a.e.RemoteCompact(ctx, "shared", RemoteCompactOptions{DryRun: true})
		if err != nil {
			t.Fatal(err)
		}
		if !dry.DryRun || dry.Gen != 3 || dry.Checkpoint != 3 || dry.Fence != 3 || len(dry.Deleted) != 0 {
			t.Fatalf("dry run: %+v", dry)
		}
		if got := numbered(t, r, "gen/"); !slices.Equal(got, seq(1, 2)) || len(numbered(t, r, ckptPrefix)) != 0 {
			t.Fatalf("the dry run wrote: generations %v", got)
		}

		// The first compaction is the fence: nothing is removed.
		res := a.compact(t, RemoteCompactOptions{})
		if res.Gen != 3 || res.Checkpoint != 3 || res.Fence != 3 || !res.Written || len(res.Deleted) != 0 {
			t.Fatalf("first compaction: %+v", res)
		}
		if got := numbered(t, r, "gen/"); !slices.Equal(got, seq(1, 3)) {
			t.Fatalf("generations %v", got)
		}
		if got := numbered(t, r, ckptPrefix); !slices.Equal(got, []int64{3}) {
			t.Fatalf("checkpoints %v", got)
		}
		if at := oldVersionReads(t, r); at != 3 {
			t.Fatalf("an older version stops at %d, want the fence 3", at)
		}
		// Past the fence, only view-3.json caches the view.
		rdir := filepath.Join(a.e.s.Root(), "remotes", "shared")
		if _, err := os.Stat(filepath.Join(rdir, remoteView3File)); err != nil {
			t.Errorf("no view-3.json: %v", err)
		}
		for _, f := range []string{remoteViewFile, remoteView2File} {
			if _, err := os.Stat(filepath.Join(rdir, f)); err == nil {
				t.Errorf("%s left past the fence", f)
			}
		}
		// Nothing new: the same checkpoint, no generation.
		if again := a.compact(t, RemoteCompactOptions{}); again.Gen != 0 || again.Checkpoint != 3 || again.Written {
			t.Fatalf("compacting again: %+v", again)
		}

		// b, whose receipt is behind the checkpoint, archives the thread
		// and pulls: recognized by the history, its field merges.
		if _, _, err := b.e.SetArchived(ctx, thread, true); err != nil {
			t.Fatal(err)
		}
		b.pull(t)
		if res := b.push(t); res.Gen != 4 {
			t.Fatalf("b's push: %+v", res)
		}
		a.pull(t)
		a.work(t, thread, coA, "three.txt", "three\n")
		a.push(t) // 5

		// The second compaction removes what is between the fence and it.
		res = a.compact(t, RemoteCompactOptions{})
		if res.Gen != 6 || res.Checkpoint != 6 || res.Fence != 3 || !slices.Equal(res.Deleted, []string{ckptKey(3), genKey(4), genKey(5)}) {
			t.Fatalf("second compaction: %+v", res)
		}
		if got := numbered(t, r, "gen/"); !slices.Equal(got, []int64{1, 2, 3, 6}) {
			t.Fatalf("generations %v", got)
		}
		if got := numbered(t, r, ckptPrefix); !slices.Equal(got, []int64{6}) {
			t.Fatalf("checkpoints %v", got)
		}
		if at := oldVersionReads(t, r); at != 3 {
			t.Fatalf("an older version stops at %d, want the fence 3", at)
		}

		// b's receipt (generation 4, removed) is recognized by the
		// checkpoint; its own change still merges.
		if _, _, err := b.e.SetArchived(ctx, thread, false); err != nil {
			t.Fatal(err)
		}
		b.pull(t)
		if res := b.push(t); res.Gen != 7 {
			t.Fatalf("b's push after the second compaction: %+v", res)
		}
		a.pull(t)
		sameHistory(t, a, b)
		if ta, _ := a.e.Thread(thread); ta.Archived {
			t.Fatal("b's field didn't reach a")
		}
		// A machine that never read the remote starts at the checkpoint.
		c := fresh()
		c.pull(t)
		sameHistory(t, a, c)
		checkRemote(t, a, false)
		wantStates(t, c, map[string]string{threadKey(thread): RemoteInSync})

		// A receipt that isn't in the checkpoint's history is another
		// remote's.
		a.work(t, thread, coA, "four.txt", "four\n")
		a.push(t) // 8
		a.compact(t, RemoteCompactOptions{})
		rec, err := b.e.readReceipt("shared")
		if err != nil {
			t.Fatal(err)
		}
		rec.setRead(7, strings.Repeat("0", 64), true)
		if err := b.e.saveReceipt("shared", rec); err != nil {
			t.Fatal(err)
		}
		if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); !errors.Is(err, ErrRemoteChanged) {
			t.Fatalf("pull with another remote's receipt: %v", err)
		}
		if _, err := b.e.RemoteStatus(ctx, "shared"); !errors.Is(err, ErrRemoteChanged) {
			t.Fatalf("status with another remote's receipt: %v", err)
		}
	})
}

// Each step of a compaction interrupted: the remote stays readable, and
// the next compaction, by any machine, finishes it.
func TestRemoteCompactInterrupted(t *testing.T) {
	for _, step := range []string{"remote-compact-gen", "remote-compact-ckpt", "remote-compact-receipt", "remote-compact-delete"} {
		for _, by := range []string{"same", "other"} {
			t.Run(step+"/"+by, func(t *testing.T) {
				onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
					ctx := context.Background()
					_, thread, coA := a.start(t)
					a.push(t) // 1
					b.pull(t)
					a.compact(t, RemoteCompactOptions{}) // 2, the fence
					a.work(t, thread, coA, "one.txt", "one\n")
					a.push(t) // 3
					a.work(t, thread, coA, "two.txt", "two\n")
					a.push(t) // 4
					r := remoteOf(t, a)

					a.e.step = func(name string) error {
						if name == step {
							return errors.New("stop")
						}
						return nil
					}
					if _, err := a.e.RemoteCompact(ctx, "shared", RemoteCompactOptions{}); err == nil {
						t.Fatal("compact didn't stop")
					}
					a.e.step = nil

					// Meanwhile every machine reads and writes.
					b.pull(t)
					_, tb, coB := b.start(t)
					b.work(t, tb, coB, "b.txt", "b\n")
					if res := b.push(t); res.Gen != 6 {
						t.Fatalf("b's push: %+v", res)
					}
					c := fresh()
					c.pull(t)
					sameHistory(t, b, c)

					m := a
					if by == "other" {
						m = b
					}
					res := m.compact(t, RemoteCompactOptions{})
					switch step {
					case "remote-compact-gen":
						// Generation 5 had no checkpoint: finished, with
						// no new compaction generation.
						if res.Gen != 0 || res.Checkpoint != 5 || !res.Written {
							t.Fatalf("finishing: %+v", res)
						}
					default:
						// Its checkpoint was there: b's push follows it,
						// so a new compaction.
						if res.Gen != 7 || res.Checkpoint != 7 || !res.Written {
							t.Fatalf("compacting after: %+v", res)
						}
					}
					k := res.Checkpoint
					want := append(seq(1, 2), seq(k, 6)...)
					if k == 7 {
						want = []int64{1, 2, 7}
					}
					if got := numbered(t, r, "gen/"); !slices.Equal(got, want) {
						t.Fatalf("generations %v, want %v", got, want)
					}
					if got := numbered(t, r, ckptPrefix); !slices.Equal(got, []int64{k}) {
						t.Fatalf("checkpoints %v", got)
					}
					a.pull(t)
					a.work(t, thread, coA, "three.txt", "three\n")
					a.push(t)
					b.pull(t)
					sameHistory(t, a, b)
					d := fresh()
					d.pull(t)
					sameHistory(t, a, d)
					checkRemote(t, a, false)
				})
			})
		}
	}
}

const checkpointGoldenDigest = "df6f9f1ae452e39765d418086b0c017e9c36be2f756682fb4f601d1b2189fc92"

// compactScene: a and b share a remote already past its fence.
func compactScene(t *testing.T, a, b *machine) (thread, coA string) {
	t.Helper()
	_, thread, coA = a.start(t)
	a.push(t) // 1
	b.pull(t)
	a.compact(t, RemoteCompactOptions{}) // 2, the fence
	a.work(t, thread, coA, "one.txt", "one\n")
	a.push(t) // 3
	b.pull(t)
	return thread, coA
}

// A writer that read "no generation n" creates it after compactions
// removed the real one: it loses the number, and leaves no stray.
func TestRemoteCompactStaleCreate(t *testing.T) {
	onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
		ctx := context.Background()
		thread, coA := compactScene(t, a, b)
		_, tb, coB := b.start(t)
		r := remoteOf(t, a)
		a.work(t, thread, coA, "two.txt", "two\n")
		if _, _, err := a.e.SetArchived(ctx, thread, true); err != nil {
			t.Fatal(err)
		}
		// a has read to 3 and is about to create 4, when b pushes 4 and
		// two compactions pass.
		paused := false
		a.e.step = func(name string) error {
			if name != "remote-push-intent" || paused {
				return nil
			}
			paused = true
			b.work(t, tb, coB, "b.txt", "b\n")
			if res := b.push(t); res.Gen != 4 {
				t.Errorf("b's push: %+v", res)
			}
			b.compact(t, RemoteCompactOptions{}) // 5
			b.work(t, tb, coB, "b2.txt", "b2\n")
			b.push(t)                            // 6
			b.compact(t, RemoteCompactOptions{}) // 7
			if got := numbered(t, r, "gen/"); !slices.Equal(got, []int64{1, 2, 7}) {
				t.Errorf("generations %v", got)
			}
			return nil
		}
		_, err := a.e.RemotePush(ctx, "shared", PushOptions{})
		a.e.step = nil
		if !paused || !errors.Is(err, ErrRemoteAhead) {
			t.Fatalf("the stale push: %v", err)
		}
		if got := numbered(t, r, "gen/"); !slices.Equal(got, []int64{1, 2, 7}) {
			t.Fatalf("a stray is left: generations %v", got)
		}
		if _, err := os.Stat(filepath.Join(a.e.s.Root(), "remotes", "shared", remotePushIntentFile)); err == nil {
			t.Fatal("the lost push's intent is left")
		}
		rec, err := a.e.readReceipt("shared")
		if err != nil {
			t.Fatal(err)
		}
		if read, _ := rec.readTo(); read != 3 {
			t.Fatalf("the receipt reads to %d", read)
		}
		if _, ok := rec.Agreed[threadKey(thread)]["archived"]; ok {
			t.Fatal("the unpublished field is agreed")
		}
		a.pull(t)
		if res := a.push(t); res.Gen != 8 {
			t.Fatalf("a's push: %+v", res)
		}
		b.pull(t)
		sameHistory(t, a, b)
		if tb, _ := b.e.Thread(thread); !tb.Archived {
			t.Fatal("a's field didn't reach b")
		}
		c := fresh()
		c.pull(t)
		sameHistory(t, a, c)
	})
}

// An interrupted push's intent is settled by the checkpoint's history
// once compactions removed its generation.
func TestRemoteCompactIntent(t *testing.T) {
	stopAt := func(m *machine, step string) {
		m.e.step = func(name string) error {
			if name == step {
				return errors.New("stop")
			}
			return nil
		}
	}
	// churn: b pushes and compacts twice, removing every generation
	// between the fence and the last compaction.
	churn := func(t *testing.T, b *machine) {
		t.Helper()
		_, tb, coB := b.start(t)
		for i := range 2 {
			b.pull(t)
			b.work(t, tb, coB, "b.txt", strings.Repeat("b\n", i+1))
			b.push(t)
			b.compact(t, RemoteCompactOptions{})
		}
	}
	t.Run("won", func(t *testing.T) {
		onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
			ctx := context.Background()
			thread, coA := compactScene(t, a, b)
			a.work(t, thread, coA, "two.txt", "two\n")
			if _, _, err := a.e.SetArchived(ctx, thread, true); err != nil {
				t.Fatal(err)
			}
			// Generation 4 is created, the receipt isn't saved.
			stopAt(a, "remote-push-gen")
			if _, err := a.e.RemotePush(ctx, "shared", PushOptions{}); err == nil {
				t.Fatal("push didn't stop")
			}
			a.e.step = nil
			churn(t, b)
			r := remoteOf(t, a)
			if got := numbered(t, r, "gen/"); slices.Contains(got, 4) {
				t.Fatalf("generation 4 is still there: %v", got)
			}
			// a changes the field back: its published value is agreed,
			// so this is a local change, not the remote's.
			if _, _, err := a.e.SetArchived(ctx, thread, false); err != nil {
				t.Fatal(err)
			}
			a.pull(t)
			if ta, _ := a.e.Thread(thread); ta.Archived {
				t.Fatal("the interrupted push's field came back")
			}
			a.push(t)
			b.pull(t)
			sameHistory(t, a, b)
			if tb, _ := b.e.Thread(thread); tb.Archived {
				t.Fatal("b has the interrupted push's field")
			}
			if _, err := os.Stat(filepath.Join(a.e.s.Root(), "remotes", "shared", remotePushIntentFile)); err == nil {
				t.Fatal("the intent is left")
			}
		})
	})
	for _, stray := range []bool{false, true} {
		name := "lost"
		if stray {
			name = "lost with a stray"
		}
		t.Run(name, func(t *testing.T) {
			onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
				ctx := context.Background()
				thread, coA := compactScene(t, a, b)
				a.work(t, thread, coA, "two.txt", "two\n")
				if _, _, err := a.e.SetArchived(ctx, thread, true); err != nil {
					t.Fatal(err)
				}
				// The intent for generation 4 is saved, nothing created.
				stopAt(a, "remote-push-intent")
				if _, err := a.e.RemotePush(ctx, "shared", PushOptions{}); err == nil {
					t.Fatal("push didn't stop")
				}
				a.e.step = nil
				churn(t, b) // b's push takes 4
				r := remoteOf(t, a)
				if stray {
					// A stalled writer puts the intent's bytes at the
					// removed number.
					p := filepath.Join(a.e.s.Root(), "remotes", "shared", remotePushIntentFile)
					var in pushIntent
					if err := store.ReadJSON(p, &in); err != nil {
						t.Fatal(err)
					}
					if created, err := r.PutIfAbsent(ctx, genKey(in.Gen), bytes.NewReader(in.Data)); err != nil || !created || in.Gen != 4 {
						t.Fatalf("the stray: %v %v at %d", created, err, in.Gen)
					}
				}
				before, err := a.e.readReceipt("shared")
				if err != nil {
					t.Fatal(err)
				}
				a.pull(t)
				after, err := a.e.readReceipt("shared")
				if err != nil {
					t.Fatal(err)
				}
				if _, ok := before.Agreed[threadKey(thread)]["archived"]; ok {
					t.Fatal("agreed before it was published")
				}
				if _, err := os.Stat(filepath.Join(a.e.s.Root(), "remotes", "shared", remotePushIntentFile)); err == nil {
					t.Fatal("the lost intent is left")
				}
				if _, ok := after.Agreed[threadKey(thread)]["archived"]; ok {
					t.Fatal("the unpublished field is agreed")
				}
				a.push(t)
				b.pull(t)
				sameHistory(t, a, b)
				if tb, _ := b.e.Thread(thread); !tb.Archived {
					t.Fatal("a's field didn't reach b")
				}
				// The next compaction removes the stray.
				b.compact(t, RemoteCompactOptions{})
				if got := numbered(t, r, "gen/"); slices.Contains(got, 4) {
					t.Fatalf("the stray is left: %v", got)
				}
			})
		})
	}
}

// A pull's journal written before compactions is finished offline, and
// the receipt it saves is recognized afterwards.
func TestRemoteCompactJournal(t *testing.T) {
	for _, step := range []string{"remote-pull-journal", "remote-pull-receipt"} {
		t.Run(step, func(t *testing.T) {
			a, b, dir := twoMachines(t)
			ctx := context.Background()
			thread, coA := compactScene(t, a, b)
			a.work(t, thread, coA, "two.txt", "two\n")
			a.push(t) // 4
			b.e.step = func(name string) error {
				if name == step {
					return errors.New("stop")
				}
				return nil
			}
			if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); err == nil {
				t.Fatal("pull didn't stop")
			}
			b.e.step = nil
			for i := range 2 {
				a.work(t, thread, coA, "more.txt", strings.Repeat("m\n", i+1))
				a.push(t)
				a.compact(t, RemoteCompactOptions{})
			}
			// The journal is finished with the remote out of reach.
			if err := os.Rename(dir, dir+".away"); err != nil {
				t.Fatal(err)
			}
			if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); err == nil {
				t.Fatal("pull reached a remote that is away")
			}
			if _, err := os.Stat(b.e.s.PullPendingPath()); err == nil {
				t.Fatal("the journal is left")
			}
			if err := os.Rename(dir+".away", dir); err != nil {
				t.Fatal(err)
			}
			b.pull(t)
			sameHistory(t, a, b)
			if res := b.push(t); !res.UpToDate {
				t.Fatalf("b's push: %+v", res)
			}
		})
	}
}

// Compactions (and gc) run while two machines push and pull.
func TestRemoteCompactConcurrent(t *testing.T) {
	onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
		ctx := context.Background()
		c := fresh()
		_, ta, coA := a.start(t)
		a.push(t)
		b.pull(t)
		_, tb, coB := b.start(t)
		b.push(t)
		a.pull(t)
		c.compact(t, RemoteCompactOptions{}) // the fence
		sync1 := func(m *machine) error {
			for range 100 {
				if _, err := m.e.RemotePull(ctx, "shared", PullOptions{}); err != nil && !errors.Is(err, ErrRemoteAhead) {
					return err
				}
				_, err := m.e.RemotePush(ctx, "shared", PushOptions{})
				if err == nil {
					return nil
				}
				if !errors.Is(err, ErrRemoteAhead) {
					return err
				}
			}
			return errors.New("never pushed")
		}
		var wg sync.WaitGroup
		errs := make(chan error, 3)
		done := make(chan struct{})
		for _, w := range []struct {
			m      *machine
			thread string
			co     string
		}{{a, ta, coA}, {b, tb, coB}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range 5 {
					p := filepath.Join("work", string(rune('a'+i))+".txt")
					write(t, w.co, p, w.thread+" "+p+"\n", 0o644)
					if _, err := w.m.e.Sync(ctx, w.co, SyncOptions{Agent: "claude-code"}); err != nil {
						errs <- err
						return
					}
					if err := sync1(w.m); err != nil {
						errs <- err
						return
					}
				}
			}()
		}
		compactions := 0
		var cwg sync.WaitGroup
		cwg.Add(1)
		go func() {
			defer cwg.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				res, err := c.e.RemoteCompact(ctx, "shared", RemoteCompactOptions{Jobs: 2})
				if err != nil {
					errs <- err
					return
				}
				if res.Gen > 0 {
					compactions++
				}
				if _, err := c.e.RemoteGC(ctx, "shared", RemoteGCOptions{Jobs: 2}); err != nil {
					errs <- err
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
		wg.Wait()
		close(done)
		cwg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		if compactions == 0 {
			t.Fatal("no compaction ran")
		}
		res := c.compact(t, RemoteCompactOptions{})
		r := remoteOf(t, c)
		gens := numbered(t, r, "gen/")
		for _, n := range gens {
			if n > res.Fence && n < res.Checkpoint {
				t.Errorf("generation %d is left behind checkpoint %d", n, res.Checkpoint)
			}
		}
		if got := numbered(t, r, ckptPrefix); !slices.Equal(got, []int64{res.Checkpoint}) {
			t.Fatalf("checkpoints %v", got)
		}
		a.pull(t)
		b.pull(t)
		sameHistory(t, a, b)
		d := fresh()
		d.pull(t)
		sameHistory(t, a, d)
		checkRemote(t, c, false)
	})
}

// A compaction forgets the retirements of deleted objects' keys, and gc
// still counts what it finds under them as retired then.
func TestRemoteCompactForgets(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	ctx := context.Background()
	now := time.Date(2030, 1, 2, 3, 0, 0, 0, time.UTC)
	a.e.Now = func() time.Time { return now }
	a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
	gc := a.remoteGC(t, RemoteGCOptions{})
	if gc.Gen != 3 || len(gc.Retired) == 0 {
		t.Fatalf("gc: %+v", gc)
	}
	retiredAt := now
	r := remoteOf(t, a)
	v := freshView(t, r)
	var own, blobs int
	for key := range v.Retired {
		if payloadOwner(key) != "" {
			own++
		} else {
			blobs++
		}
	}
	if own == 0 || blobs == 0 {
		t.Fatalf("retired: %d of the deleted objects' keys, %d blobs", own, blobs)
	}

	// Within the grace nothing is forgotten.
	now = now.Add(time.Hour)
	res := a.compact(t, RemoteCompactOptions{Grace: 2 * time.Hour})
	if res.Forgot != 0 {
		t.Fatalf("compaction within the grace: %+v", res)
	}
	a.work(t, d.t2, d.co2, "more.txt", "more\n")
	a.push(t) // 5
	now = now.Add(2 * time.Hour)
	dry, err := a.e.RemoteCompact(ctx, "shared", RemoteCompactOptions{Grace: 2 * time.Hour, DryRun: true})
	if err != nil || dry.Forgot != own {
		t.Fatalf("the dry run forgets %d keys, want %d: %+v (%v)", dry.Forgot, own, dry, err)
	}
	// Stopped before anything is removed, the whole chain is still
	// there: the state its checkpoint gives is the one the generations
	// give.
	a.e.step = func(name string) error {
		if name == "remote-compact-ckpt" {
			return errors.New("stop")
		}
		return nil
	}
	if _, err := a.e.RemoteCompact(ctx, "shared", RemoteCompactOptions{Grace: 2 * time.Hour}); err == nil {
		t.Fatal("compact didn't stop")
	}
	a.e.step = nil
	v = newView()
	for n := int64(1); n <= 6; n++ {
		g, digest, err := readGen(ctx, r, n)
		if err != nil || g == nil {
			t.Fatalf("generation %d: %v", n, err)
		}
		if err := v.apply(g, digest); err != nil {
			t.Fatal(err)
		}
	}
	for key := range v.Retired {
		if payloadOwner(key) != "" {
			t.Errorf("the retirement of %s is kept", key)
		}
	}
	if len(v.Retired) != blobs {
		t.Errorf("%d blob retirements kept, want %d", len(v.Retired), blobs)
	}
	for _, k := range []string{threadKey(d.t1), worktreeKey(d.wt1)} {
		if f := v.Deleted[k].Forgot; f == nil || !f.Equal(retiredAt) {
			t.Errorf("%s forgot at %v, want %v", k, f, retiredAt)
		}
	}
	cp, err := loadCheckpoint(ctx, r, 6)
	if err != nil || cp == nil {
		t.Fatalf("checkpoint: %v", err)
	}
	want, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(cp.State)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("the checkpoint's state differs from the replay:\n%s\n%s", got, want)
	}
	if res := a.compact(t, RemoteCompactOptions{}); res.Gen != 0 || res.Checkpoint != 6 || len(res.Deleted) != 2 {
		t.Fatalf("finishing: %+v", res)
	}

	// A reader that found a payload of the deleted thread gone, once
	// its retirements are forgotten, reads the remote again: the key
	// moved, though the view names it at the key again.
	rec, err := a.e.readReceipt("shared")
	if err != nil {
		t.Fatal(err)
	}
	gonek := batchKey(threadKey(d.t1), "b_gone0000gone")
	if !a.e.movedOn(ctx, "shared", r, rec, &staleError{key: gonek, loc: gonek, err: remote.ErrNotFound}) {
		t.Error("a forgotten key's reader doesn't read again")
	}

	// An object at a forgotten key itself (an upload arriving late, or
	// a payload the delete left that no generation retired, when the
	// retirements forgotten were from before the delete) is retired
	// again, from now: the grace holds from then, not from the time
	// the compaction kept.
	late := batchKey(threadKey(d.t1), "b_late0000late")
	if _, err := r.PutIfAbsent(ctx, late, strings.NewReader(`{"batch":"b_late0000late","records":[]}`)); err != nil {
		t.Fatal(err)
	}
	if at, ok := freshView(t, r).forgotten(late); !ok || !at.Equal(retiredAt) {
		t.Fatalf("forgotten at %v %v, want %v", at, ok, retiredAt)
	}
	// An older rehomed copy of the key keeps the time the compaction
	// kept, also once the key itself is retired again.
	rehomed := rehomeKey(3, late)
	if _, err := r.PutIfAbsent(ctx, rehomed, strings.NewReader(`{"batch":"b_late0000late","records":[]}`)); err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 2; pass++ {
		gc = a.remoteGC(t, RemoteGCOptions{Grace: 24 * time.Hour})
		if len(gc.Deleted) != 0 || len(gc.Kept) != 2 {
			t.Fatalf("gc %d within the grace: %+v", pass, gc)
		}
		for _, k := range gc.Kept {
			want := retiredAt.Add(24 * time.Hour)
			if k.Key == late {
				want = now.Add(24 * time.Hour)
			}
			if !k.Until.Equal(want) {
				t.Fatalf("gc %d keeps %s until %v, want %v", pass, k.Key, k.Until, want)
			}
		}
		if (pass == 0) != (gc.Gen != 0) || pass == 0 && !slices.Equal(gc.Retired, []string{late}) {
			t.Fatalf("gc %d retires: %+v", pass, gc)
		}
	}
	now = now.Add(25 * time.Hour)
	gc = a.remoteGC(t, RemoteGCOptions{Grace: 24 * time.Hour})
	if gc.Gen != 0 || !slices.Equal(gc.Deleted, []string{rehomed, late}) {
		t.Fatalf("gc past the grace: %+v", gc)
	}

	// A key of the deleted object retired since, whose retirement is
	// kept, moves to a rehomed location: an object there is its
	// current one, retired from now, though the owner's other
	// retirements were forgotten.
	sib := batchKey(threadKey(d.t1), "b_sib00000sib0")
	if _, err := r.PutIfAbsent(ctx, sib, strings.NewReader(`{"batch":"b_sib00000sib0","records":[]}`)); err != nil {
		t.Fatal(err)
	}
	gc = a.remoteGC(t, RemoteGCOptions{Grace: 24 * time.Hour})
	if !slices.Equal(gc.Retired, []string{sib}) {
		t.Fatalf("gc retiring the sibling: %+v", gc)
	}
	cur := freshView(t, r).loc(sib)
	if cur == sib {
		t.Fatalf("the sibling's retirement didn't move it")
	}
	if _, err := r.PutIfAbsent(ctx, cur, strings.NewReader(`{"batch":"b_sib00000sib0","records":[]}`)); err != nil {
		t.Fatal(err)
	}
	gc = a.remoteGC(t, RemoteGCOptions{Grace: 24 * time.Hour})
	if slices.Contains(gc.Deleted, cur) || !slices.Contains(gc.Retired, cur) {
		t.Fatalf("gc of the sibling's current location: %+v", gc)
	}
	now = now.Add(25 * time.Hour)
	gc = a.remoteGC(t, RemoteGCOptions{Grace: 24 * time.Hour})
	if !slices.Contains(gc.Deleted, sib) || !slices.Contains(gc.Deleted, cur) {
		t.Fatalf("gc of the sibling past the grace: %+v", gc)
	}
	b.pull(t)
	b.push(t)
	checkRemote(t, a, true)
}

// A checkpoint that isn't the one its generation names, or has lost its
// generation, is damage: nothing reads it, nothing is removed behind it.
func TestRemoteCompactDamage(t *testing.T) {
	a, b, dir := twoMachines(t)
	ctx := context.Background()
	thread, coA := compactScene(t, a, b)
	a.work(t, thread, coA, "two.txt", "two\n")
	a.push(t) // 4
	// Generation 5 is a compaction generation; another checkpoint is put
	// in its place.
	a.e.step = func(name string) error {
		if name == "remote-compact-gen" {
			return errors.New("stop")
		}
		return nil
	}
	if _, err := a.e.RemoteCompact(ctx, "shared", RemoteCompactOptions{}); err == nil {
		t.Fatal("compact didn't stop")
	}
	a.e.step = nil
	r := remoteOf(t, a)
	if _, err := r.PutIfAbsent(ctx, ckptKey(5), strings.NewReader(`{"format":3,"gen":5,"history":[],"state":{}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.e.RemoteCompact(ctx, "shared", RemoteCompactOptions{}); !errors.Is(err, ErrRemoteChanged) {
		t.Fatalf("compact over a wrong checkpoint: %v", err)
	}
	if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); !errors.Is(err, ErrRemoteChanged) {
		t.Fatalf("pull over a wrong checkpoint: %v", err)
	}
	if got := numbered(t, r, "gen/"); !slices.Equal(got, seq(1, 5)) {
		t.Fatalf("generations %v", got)
	}
	// With the right checkpoint, but its generation gone.
	if err := os.Remove(filepath.Join(dir, "o", ckptKey(5))); err != nil {
		t.Fatal(err)
	}
	a.compact(t, RemoteCompactOptions{})
	b.pull(t)
	if err := r.Delete(ctx, genKey(5)); err != nil {
		t.Fatal(err)
	}
	c := newMachineOn(t, dir, a.repo)
	if _, err := c.e.RemotePull(ctx, "shared", PullOptions{}); !errors.Is(err, ErrRemoteChanged) {
		t.Fatalf("pull with the checkpoint's generation gone: %v", err)
	}
}

// A compaction generation whose pinned digest this version can't
// reproduce is left as a link, and a new compaction follows it.
func TestRemoteCompactUnreproducible(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	thread, coA := compactScene(t, a, b)
	a.work(t, thread, coA, "two.txt", "two\n")
	a.push(t) // 4
	r := remoteOf(t, a)
	v := freshView(t, r)
	g := &generation{Format: RemoteFormat3, Gen: 5, Prev: v.Digest, Time: time.Now().UTC(),
		Compact: &genCompact{ForgetBefore: time.Now().UTC(), Checkpoint: strings.Repeat("a", 64)}}
	data, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	if created, err := r.PutIfAbsent(ctx, genKey(5), bytes.NewReader(data)); err != nil || !created {
		t.Fatalf("%v %v", created, err)
	}
	res := a.compact(t, RemoteCompactOptions{})
	if res.Gen != 6 || res.Checkpoint != 6 {
		t.Fatalf("compaction: %+v", res)
	}
	if got := numbered(t, r, "gen/"); !slices.Equal(got, []int64{1, 2, 6}) {
		t.Fatalf("generations %v", got)
	}
	b.pull(t)
	sameHistory(t, a, b)
}

// The checkpoint's encoding is fixed: these bytes and this digest are
// what every version must compute for this state.
func TestCheckpointEncoding(t *testing.T) {
	at := time.Date(2030, 1, 2, 3, 4, 5, 600000000, time.FixedZone("x", 3600))
	sum := func(c string) string { return strings.Repeat(c, 64) }
	v := &remoteView{
		Gen: 4, Fence: 4, Digest: sum("f"),
		Logs: map[string][]viewBatch{
			"w/wt_b":     {{ID: "b_2", SHA: sum("2")}},
			"t/thread_a": {{ID: "b_1", SHA: sum("1")}},
		},
		Docs: map[string]doc{
			"t/thread_a": {"title": json.RawMessage(`"a <b> & c"`), "epoch": json.RawMessage(`0`), "parent": json.RawMessage(`{ "thread": "thread_p", "event": 3 }`)},
			"w/wt_b":     {"owner": json.RawMessage(`"thread_a"`)},
		},
		Starts: map[string]string{"wt_b": sum("3")},
		Deleted: map[string]deletedObject{
			"w/wt_gone": {Gen: 2, Start: sum("4"), Forgot: &at, Logs: map[string]logPos{"w/wt_gone": {Batches: 1, SHA: sum("5")}},
				Proof: &deletedProof{OK: true, Start: sum("4"), Doc: doc{"project": json.RawMessage(`"proj_x"`)}, Logs: map[string][]viewBatch{"w/wt_gone": {{ID: "b_3", SHA: sum("5")}}}}},
		},
		Retired:     map[string][]int64{"blobs/" + sum("6"): {3}},
		RetireTimes: map[int64]time.Time{3: at},
	}
	data, err := ckptBytes(v, []string{sum("7"), sum("8"), sum("9")})
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"format":3,"gen":4,"history":["7777777777777777777777777777777777777777777777777777777777777777","8888888888888888888888888888888888888888888888888888888888888888","9999999999999999999999999999999999999999999999999999999999999999"],"state":{"deleted":{"w/wt_gone":{"forgot":"2030-01-02T02:04:05.6Z","gen":2,"logs":{"w/wt_gone":{"batches":1,"sha256":"5555555555555555555555555555555555555555555555555555555555555555"}},"proof":{"doc":{"project":"proj_x"},"logs":{"w/wt_gone":[{"id":"b_3","sha256":"5555555555555555555555555555555555555555555555555555555555555555"}]},"ok":true,"start":"4444444444444444444444444444444444444444444444444444444444444444"},"start":"4444444444444444444444444444444444444444444444444444444444444444"}},"docs":{"t/thread_a":{"epoch":0,"parent":{"thread":"thread_p","event":3},"title":"a <b> & c"},"w/wt_b":{"owner":"thread_a"}},"fence":4,"gen":4,"logs":{"t/thread_a":[{"id":"b_1","sha256":"1111111111111111111111111111111111111111111111111111111111111111"}],"w/wt_b":[{"id":"b_2","sha256":"2222222222222222222222222222222222222222222222222222222222222222"}]},"retire_times":{"3":"2030-01-02T02:04:05.6Z"},"retired":{"blobs/6666666666666666666666666666666666666666666666666666666666666666":[3]},"starts":{"wt_b":"3333333333333333333333333333333333333333333333333333333333333333"}}}`
	if string(data) != want {
		t.Fatalf("checkpoint bytes:\n%s\nwant:\n%s", data, want)
	}
	if got := sha(data); got != checkpointGoldenDigest {
		t.Fatalf("checkpoint digest %s, want %s", got, checkpointGoldenDigest)
	}
	// Read back, it is the same state: fields keep their values, a zero
	// included.
	g := &generation{Format: RemoteFormat3, Gen: 4, Compact: &genCompact{Checkpoint: sha(data)}}
	gdata, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	cp, err := parseCheckpoint(4, data, gdata)
	if err != nil {
		t.Fatal(err)
	}
	for k, d := range v.Docs {
		if !docEqual(d, cp.State.Docs[k]) {
			t.Errorf("%s: %s, want %s", k, cp.State.Docs[k], d)
		}
	}
	if e, ok := cp.State.Docs["t/thread_a"]["epoch"]; !ok || string(e) != "0" {
		t.Errorf("the zero field: %q, %v", e, ok)
	}
	again, err := ckptBytes(cp.State, cp.History)
	if err != nil || !bytes.Equal(again, data) {
		t.Fatalf("encoded again: %v\n%s", err, again)
	}
}

// A reader whose state is behind a checkpoint made since it started
// goes on from the checkpoint, whether the next number is empty or
// holds a stray.
func TestRemoteCompactStaleRead(t *testing.T) {
	for _, stray := range []string{"", "follows", "garbage"} {
		t.Run("stray "+stray, func(t *testing.T) {
			a, b, _ := twoMachines(t)
			ctx := context.Background()
			thread, coA := compactScene(t, a, b)
			r := remoteOf(t, a)
			v := freshView(t, r)
			if v.Gen != 3 {
				t.Fatalf("at generation %d", v.Gen)
			}
			at3 := v.clone()
			for i := range 2 {
				a.work(t, thread, coA, "more.txt", strings.Repeat("m\n", i+1))
				a.push(t)
				a.compact(t, RemoteCompactOptions{})
			}
			switch stray {
			case "follows":
				g := &generation{Format: RemoteFormat, Gen: 4, Prev: at3.Digest, Time: time.Now().UTC()}
				data, err := json.Marshal(g)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.PutIfAbsent(ctx, genKey(4), bytes.NewReader(data)); err != nil {
					t.Fatal(err)
				}
			case "garbage":
				if _, err := r.PutIfAbsent(ctx, genKey(4), strings.NewReader(`{"format":1,"gen":4,"prev":"x"}`)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := fetchGens(ctx, r, v); err != nil {
				t.Fatal(err)
			}
			want := freshView(t, r)
			if v.Gen != 7 || v.Digest != want.Digest || len(v.Logs[threadKey(thread)]) != len(want.Logs[threadKey(thread)]) {
				t.Fatalf("read to generation %d (%s), want %d (%s)", v.Gen, v.Digest, want.Gen, want.Digest)
			}
			b.pull(t)
			sameHistory(t, a, b)
		})
	}
}

// On GCS, a checkpoint's upload and a generation's delete that lose
// their answers are retried and found done.
func TestRemoteCompactGCS(t *testing.T) {
	a, b, s := twoMachinesGCS(t)
	thread, coA := compactScene(t, a, b)
	a.work(t, thread, coA, "two.txt", "two\n")
	a.push(t) // 4
	s.Inject(gcsfake.Fault{Op: gcsfake.OpUpload, Object: "team/pairdb/ckpt/", Drop: true})
	s.Inject(gcsfake.Fault{Op: gcsfake.OpUpload, Object: "team/pairdb/gen/", Drop: true})
	s.Inject(gcsfake.Fault{Op: gcsfake.OpDelete, Drop: true, Times: 2})
	res := a.compact(t, RemoteCompactOptions{})
	if res.Gen != 5 || res.Checkpoint != 5 || len(res.Deleted) != 3 {
		t.Fatalf("compaction: %+v", res)
	}
	if s.Pending() != 0 {
		t.Fatal("a fault never fired")
	}
	var left []string
	for _, n := range s.Names(gcsTestBucket) {
		if strings.Contains(n, "/gen/") || strings.Contains(n, "/ckpt/") {
			left = append(left, strings.TrimPrefix(n, "team/pairdb/"))
		}
	}
	if want := []string{ckptKey(5), genKey(1), genKey(2), genKey(5)}; !slices.Equal(left, want) {
		t.Fatalf("left %v, want %v", left, want)
	}
	b.pull(t)
	sameHistory(t, a, b)
}

// The newest checkpoint is checked whatever this machine has cached:
// with a receipt at it or past it, a checkpoint that isn't the one its
// generation names refuses the remote, as it does for a new machine.
func TestRemoteCompactCheckpointChecked(t *testing.T) {
	for _, past := range []bool{false, true} {
		name := "receipt at the checkpoint"
		if past {
			name = "receipt past the checkpoint"
		}
		t.Run(name, func(t *testing.T) {
			a, b, dir := twoMachines(t)
			ctx := context.Background()
			thread, coA := compactScene(t, a, b)
			a.work(t, thread, coA, "two.txt", "two\n")
			a.push(t) // 4
			if res := a.compact(t, RemoteCompactOptions{}); res.Checkpoint != 5 {
				t.Fatalf("compaction: %+v", res)
			}
			if past {
				a.work(t, thread, coA, "three.txt", "three\n")
				a.push(t) // 6
			}
			p := filepath.Join(dir, "o", ckptKey(5))
			good, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, bytes.Replace(good, []byte(`"format":3`), []byte(`"format":3 `), 1), 0o644); err != nil {
				t.Fatal(err)
			}
			a.work(t, thread, coA, "four.txt", "four\n")
			if _, err := a.e.RemotePush(ctx, "shared", PushOptions{}); !errors.Is(err, ErrRemoteChanged) {
				t.Fatalf("push over a wrong checkpoint: %v", err)
			}
			if _, err := a.e.RemoteStatus(ctx, "shared"); !errors.Is(err, ErrRemoteChanged) {
				t.Fatalf("status over a wrong checkpoint: %v", err)
			}
			if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); !errors.Is(err, ErrRemoteChanged) {
				t.Fatalf("pull over a wrong checkpoint: %v", err)
			}
			if err := os.WriteFile(p, good, 0o644); err != nil {
				t.Fatal(err)
			}
			a.push(t)
			b.pull(t)
			sameHistory(t, a, b)
		})
	}
}

// A checkpoint lost after the generations behind it were removed is
// damage: no reader takes the fence for the remote's end, nothing is
// compacted over the gap, and neither a cached state nor an interrupted
// push's intent carries a writer over it.
func TestRemoteCompactCheckpointLost(t *testing.T) {
	a, b, dir := twoMachines(t)
	ctx := context.Background()
	wt, thread, coA := a.start(t)
	a.push(t) // 1
	b.pull(t)
	a.compact(t, RemoteCompactOptions{}) // 2, the fence
	b.pull(t)
	// b is interrupted with an intent for generation 3.
	if _, _, err := b.e.SetArchived(ctx, thread, true); err != nil {
		t.Fatal(err)
	}
	b.e.step = func(name string) error {
		if name == "remote-push-intent" {
			return errors.New("stop")
		}
		return nil
	}
	if _, err := b.e.RemotePush(ctx, "shared", PushOptions{}); err == nil {
		t.Fatal("push didn't stop")
	}
	b.e.step = nil
	intent := filepath.Join(b.e.s.Root(), "remotes", "shared", remotePushIntentFile)
	var in pushIntent
	if err := store.ReadJSON(intent, &in); err != nil || in.Gen != 3 {
		t.Fatalf("b's intent: %+v (%v)", in, err)
	}
	a.work(t, thread, coA, "one.txt", "one\n")
	a.push(t) // 3
	a.work(t, thread, coA, "two.txt", "two\n")
	a.push(t)                                   // 4
	res := a.compact(t, RemoteCompactOptions{}) // 5
	r := remoteOf(t, a)
	if got := numbered(t, r, "gen/"); res.Checkpoint != 5 || !slices.Equal(got, []int64{1, 2, 5}) {
		t.Fatalf("generations %v after %+v", got, res)
	}
	if err := os.Remove(filepath.Join(dir, "o", ckptKey(5))); err != nil {
		t.Fatal(err)
	}
	receiptOf := func(m *machine) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(m.e.s.Root(), "remotes", "shared", remoteReceiptFile))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	lost := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, ErrRemoteChanged) || !strings.Contains(err.Error(), "a checkpoint is lost") {
			t.Errorf("%s: %v", what, err)
		}
	}
	c := newMachineOn(t, dir, a.repo)
	_, err := c.e.RemotePull(ctx, "shared", PullOptions{})
	lost("a new machine's pull", err)
	_, err = c.e.RemotePush(ctx, "shared", PushOptions{})
	lost("a new machine's push", err)
	// a's receipt and cached state are at generation 5.
	recA := receiptOf(a)
	a.work(t, thread, coA, "three.txt", "three\n")
	_, err = a.e.RemotePush(ctx, "shared", PushOptions{})
	lost("a push from a cached state", err)
	_, err = a.e.RemoteStatus(ctx, "shared")
	lost("status from a cached state", err)
	_, err = a.e.RemoteCompact(ctx, "shared", RemoteCompactOptions{})
	lost("compact over a lost checkpoint", err)
	if receiptOf(a) != recA {
		t.Error("a's receipt changed")
	}
	// b's intent names generation 3, which is empty again.
	recB := receiptOf(b)
	_, err = b.e.RemotePush(ctx, "shared", PushOptions{})
	lost("a push with an intent for a removed generation", err)
	_, err = b.e.RemotePull(ctx, "shared", PullOptions{})
	lost("a pull with an intent for a removed generation", err)
	// Nor is the intent discarded: the lost checkpoint may be what says
	// its push was published.
	w, err := b.e.Worktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(b.e.s.Root(), "remotes", "shared", "remote.json")
	confB, err := os.ReadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{w.Project}, DiscardIntent: true})
	lost("remote projects --discard-intent", err)
	if got, err := os.ReadFile(conf); err != nil || string(got) != string(confB) {
		t.Errorf("b's remote configuration changed: %v", err)
	}
	if receiptOf(b) != recB {
		t.Error("b's receipt changed")
	}
	var still pushIntent
	if err := store.ReadJSON(intent, &still); err != nil || still.Gen != 3 || !bytes.Equal(still.Data, in.Data) {
		t.Errorf("b's intent: %v", err)
	}
	if got := numbered(t, r, "gen/"); !slices.Equal(got, []int64{1, 2, 5}) {
		t.Fatalf("generations %v", got)
	}
}

// getHook is a remote whose Get of one key runs a hook first.
type getHook struct {
	remote.Remote
	key  string
	hook func()
}

func (g *getHook) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if key == g.key && g.hook != nil {
		h := g.hook
		g.hook = nil
		h()
	}
	return g.Remote.Get(ctx, key)
}

// A checkpoint is read in two requests. Between them a newer compaction
// can remove its generation and a stalled writer put a stray at the
// number: the reader lists again instead of calling it damage.
func TestRemoteCompactCheckpointRace(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	thread, coA := compactScene(t, a, b)
	a.work(t, thread, coA, "two.txt", "two\n")
	a.push(t)                            // 4
	a.compact(t, RemoteCompactOptions{}) // 5
	r := remoteOf(t, a)
	old, err := remote.ReadAll(ctx, r, ckptKey(5))
	if err != nil {
		t.Fatal(err)
	}
	hooked := &getHook{Remote: r, key: genKey(5)}
	hooked.hook = func() {
		// After checkpoint 5 was read: a push, a compaction that
		// removes generation 5, and a stray at its number.
		a.work(t, thread, coA, "three.txt", "three\n")
		a.push(t)                            // 6
		a.compact(t, RemoteCompactOptions{}) // 7
		if got := numbered(t, r, "gen/"); !slices.Equal(got, []int64{1, 2, 7}) {
			t.Errorf("generations %v", got)
		}
		g := &generation{Format: RemoteFormat, Gen: 5, Prev: strings.Repeat("0", 64), Time: time.Now().UTC()}
		data, err := json.Marshal(g)
		if err != nil {
			t.Error(err)
		}
		if _, err := r.PutIfAbsent(ctx, genKey(5), bytes.NewReader(data)); err != nil {
			t.Error(err)
		}
	}
	cp, err := loadCheckpoint(ctx, hooked, 5)
	if err != nil || cp != nil {
		t.Fatalf("checkpoint 5 read across a compaction: %v, %v", cp, err)
	}
	// The same bytes with the checkpoint still the newest are damage.
	if _, err := parseCheckpoint(5, old, []byte(`{"format":1,"gen":5}`)); !errors.Is(err, ErrRemoteChanged) {
		t.Fatalf("a checkpoint with another generation: %v", err)
	}
	b.pull(t)
	sameHistory(t, a, b)
}

// A whole pull lists what the remote changed of an object deleted here,
// across a checkpoint too: from the state this machine cached, or,
// without it, every object deleted here that the remote holds.
func TestRemoteCompactSkipped(t *testing.T) {
	for _, cached := range []bool{true, false} {
		name := "cached"
		if !cached {
			name = "no cache"
		}
		t.Run(name, func(t *testing.T) {
			a, b, _ := twoMachines(t)
			ctx := context.Background()
			thread, coA := compactScene(t, a, b)
			_, other, _ := a.start(t)
			a.push(t) // 4
			b.pull(t)
			for _, id := range []string{thread, other} {
				if _, err := b.e.DeleteThread(ctx, id, true); err != nil {
					t.Fatal(err)
				}
			}
			a.work(t, thread, coA, "two.txt", "two\n")
			a.push(t)                            // 5
			a.compact(t, RemoteCompactOptions{}) // 6
			a.work(t, thread, coA, "three.txt", "three\n")
			a.push(t)                            // 7
			a.compact(t, RemoteCompactOptions{}) // 8: 4 to 7 are gone
			if !cached {
				for _, f := range []string{remoteView3File, remoteView2File, remoteViewFile} {
					os.Remove(filepath.Join(b.e.s.Root(), "remotes", "shared", f))
				}
			}
			pr := b.pull(t)
			if !slices.Contains(pr.Skipped, threadKey(thread)) {
				t.Fatalf("the changed thread isn't listed as skipped: %+v", pr)
			}
			if got := slices.Contains(pr.Skipped, threadKey(other)); got == cached {
				t.Fatalf("the unchanged thread listed as skipped: %v: %+v", got, pr)
			}
			for _, id := range []string{thread, other} {
				if _, err := b.e.Thread(id); !errors.Is(err, ErrNotFound) {
					t.Fatalf("deleted thread %s came back: %v", id, err)
				}
			}
			if pr := b.pull(t); !pr.UpToDate || len(pr.Skipped) != 0 {
				t.Fatalf("the next pull: %+v", pr)
			}
			wantStates(t, b, map[string]string{threadKey(thread): RemoteDeletedHere})
		})
	}
}
