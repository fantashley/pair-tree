package engine

import (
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

// remoteOf opens m's remote "shared".
func remoteOf(t *testing.T, m *machine) remote.Remote {
	t.Helper()
	c, err := m.e.Remote("shared")
	if err != nil {
		t.Fatal(err)
	}
	r, err := m.e.openRemote(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// freshView reads the remote's generations from the first.
func freshView(t *testing.T, r remote.Remote) *remoteView {
	t.Helper()
	v := newView()
	if _, err := fetchGens(context.Background(), r, v); err != nil {
		t.Fatal(err)
	}
	return v
}

// payloads lists the remote's payload objects (every key but
// generations and format.json).
func payloads(t *testing.T, r remote.Remote) []string {
	t.Helper()
	var out []string
	for _, p := range []string{"blobs", "w", "t", "p", "rehome"} {
		keys, err := r.List(context.Background(), p)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, keys...)
	}
	slices.Sort(out)
	return out
}

// checkRemote checks that every location the remote's generations reach
// exists, and, with tidy, that nothing else does.
func checkRemote(t *testing.T, m *machine, tidy bool) {
	t.Helper()
	r := remoteOf(t, m)
	v := freshView(t, r)
	reach, err := m.e.remoteReachable(context.Background(), "shared", r, v, 4)
	if err != nil {
		t.Fatalf("reachable: %v", err)
	}
	have := payloads(t, r)
	for loc := range reach {
		if !slices.Contains(have, loc) {
			t.Errorf("%s is reachable but gone", loc)
		}
	}
	if tidy {
		for _, loc := range have {
			if !reach[loc] {
				t.Errorf("%s is left, unreachable", loc)
			}
		}
	}
}

// newMachineOn is another PairDB using the folder remote at dir.
func newMachineOn(t *testing.T, dir, repo string) *machine {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "pairdb"))
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{e: New(s), repo: repo}
	if _, err := m.e.RemoteAdd(context.Background(), "shared", dir); err != nil {
		t.Fatal(err)
	}
	return m
}

func (m *machine) remoteDelete(t *testing.T, opts RemoteDeleteOptions) *RemoteDeleteResult {
	t.Helper()
	res, err := m.e.RemoteDelete(context.Background(), "shared", opts)
	if err != nil {
		t.Fatalf("remote delete: %v", err)
	}
	return res
}

func (m *machine) remoteGC(t *testing.T, opts RemoteGCOptions) *RemoteGCResult {
	t.Helper()
	res, err := m.e.RemoteGC(context.Background(), "shared", opts)
	if err != nil {
		t.Fatalf("remote gc: %v", err)
	}
	return res
}

func statusOf(t *testing.T, m *machine, k string) string {
	t.Helper()
	st, err := m.e.RemoteStatus(context.Background(), "shared")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range st.Objects {
		if o.Key == k {
			return o.State
		}
	}
	return ""
}

// deleteScene: a has two threads pushed, b pulled them both.
type deleteScene struct {
	a, b       *machine
	dir        string
	wt1, t1    string
	co1        string
	wt2, t2    string
	co2        string
	onlyT1Blob string
}

func newDeleteScene(t *testing.T, a, b *machine, dir string) *deleteScene {
	t.Helper()
	d := &deleteScene{a: a, b: b, dir: dir}
	d.wt1, d.t1, d.co1 = a.start(t)
	a.work(t, d.t1, d.co1, "one.txt", "only in thread one\n")
	d.onlyT1Blob = sha([]byte("only in thread one\n"))
	d.wt2, d.t2, d.co2 = a.start(t)
	a.work(t, d.t2, d.co2, "two.txt", "thread two\n")
	a.push(t)
	b.pull(t)
	return d
}

func TestRemoteDeleteAndGC(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	ctx := context.Background()
	r := remoteOf(t, a)
	before := payloads(t, r)
	if !slices.Contains(before, blobKey(d.onlyT1Blob)) {
		t.Fatalf("the blob isn't on the remote: %q", before)
	}

	// A dry run says what would go and writes nothing.
	dry, err := a.e.RemoteDelete(ctx, "shared", RemoteDeleteOptions{Threads: []string{d.t1}, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, o := range dry.Objs {
		keys = append(keys, o.Key)
		if o.Here != "same" {
			t.Errorf("%s here: %q", o.Key, o.Here)
		}
	}
	if want := []string{threadKey(d.t1), worktreeKey(d.wt1)}; !slices.Equal(keys, want) {
		t.Fatalf("dry run deletes %q, want %q", keys, want)
	}
	if v := freshView(t, r); v.Gen != 1 {
		t.Fatalf("the dry run wrote generation %d", v.Gen)
	}

	res := a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
	if res.Gen != 2 {
		t.Fatalf("delete: %+v", res)
	}
	data, err := remote.ReadAll(ctx, r, genKey(2))
	if err != nil {
		t.Fatal(err)
	}
	var g generation
	if err := json.Unmarshal(data, &g); err != nil || g.Format != RemoteFormat2 || len(g.Deleted) != 2 {
		t.Fatalf("delete's generation: %s (%v)", data, err)
	}
	// The view cache moves to view-2.json.
	rdir := filepath.Join(a.e.s.Root(), "remotes", "shared")
	if _, err := os.Stat(filepath.Join(rdir, remoteView2File)); err != nil {
		t.Errorf("no view-2.json: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rdir, remoteViewFile)); err == nil {
		t.Error("view.json left")
	}
	// Here, nothing changed.
	if _, err := a.e.Thread(d.t1); err != nil {
		t.Fatalf("thread one gone here: %v", err)
	}
	if s := statusOf(t, a, threadKey(d.t1)); s != RemoteDeletedRemote {
		t.Errorf("status of thread one: %q", s)
	}
	if s := statusOf(t, a, threadKey(d.t2)); s != RemoteInSync {
		t.Errorf("status of thread two: %q", s)
	}
	// Deleting it again refuses.
	if _, err := a.e.RemoteDelete(ctx, "shared", RemoteDeleteOptions{Threads: []string{d.t1}}); !errors.Is(err, ErrDeletedOnRemote) {
		t.Fatalf("second delete: %v", err)
	}

	// Push never publishes it again, even with new work.
	a.work(t, d.t1, d.co1, "one.txt", "more in thread one\n")
	pr := a.push(t)
	if !slices.Contains(pr.DeletedRemote, threadKey(d.t1)) || pr.Logs[threadKey(d.t1)] > 0 || pr.Logs[worktreeKey(d.wt1)] > 0 {
		t.Fatalf("push: %+v", pr)
	}
	if _, err := a.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Threads: []string{d.t1}}}); !errors.Is(err, ErrDeletedOnRemote) {
		t.Fatalf("push --thread of a deleted thread: %v", err)
	}
	// b pulls: its copy stays, and it can't push it either.
	b.pull(t)
	if _, err := b.e.Thread(d.t1); err != nil {
		t.Fatalf("b lost thread one: %v", err)
	}
	if s := statusOf(t, b, worktreeKey(d.wt1)); s != RemoteDeletedRemote {
		t.Errorf("b's status of worktree one: %q", s)
	}
	b.push(t)
	if _, err := b.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Worktrees: []string{d.wt1}}}); !errors.Is(err, ErrDeletedOnRemote) {
		t.Fatalf("b push --worktree of a deleted worktree: %v", err)
	}

	// gc: a dry run retires (would retire) the deleted history, keeping
	// it for the grace.
	gdry := a.remoteGC(t, RemoteGCOptions{Grace: DefaultRemoteGCGrace, DryRun: true})
	if !slices.Contains(gdry.Retired, blobKey(d.onlyT1Blob)) || !slices.Contains(gdry.Retired, startKey(d.wt1)) || len(gdry.Deleted) != 0 {
		t.Fatalf("gc dry run: %+v", gdry)
	}
	if got := payloads(t, r); !slices.Equal(got, before) {
		t.Fatalf("the dry run changed the remote")
	}
	// With the grace, retired and kept.
	g1 := a.remoteGC(t, RemoteGCOptions{Grace: DefaultRemoteGCGrace})
	if g1.Gen != 3 || len(g1.Deleted) != 0 || len(g1.Kept) != len(g1.Retired) {
		t.Fatalf("gc: %+v", g1)
	}
	checkRemote(t, a, false)
	// Within the grace, nothing goes; once it ends, the retired go.
	if g := a.remoteGC(t, RemoteGCOptions{Grace: DefaultRemoteGCGrace}); g.Gen != 0 || len(g.Deleted) != 0 {
		t.Fatalf("gc again: %+v", g)
	}
	a.e.Now = func() time.Time { return time.Now().Add(25 * time.Hour) }
	g2 := a.remoteGC(t, RemoteGCOptions{Grace: DefaultRemoteGCGrace})
	a.e.Now = time.Now
	if g2.Gen != 0 || len(g2.Deleted) != len(g1.Retired) || len(g2.Kept) != 0 {
		t.Fatalf("gc after the grace: %+v", g2)
	}
	checkRemote(t, a, true)
	after := payloads(t, r)
	for _, k := range after {
		if strings.Contains(k, d.t1) || strings.Contains(k, d.wt1) || k == blobKey(d.onlyT1Blob) {
			t.Errorf("%s is left", k)
		}
	}
	// Everything else is there: a new machine pulls thread two whole.
	c := newMachineOn(t, dir, a.repo)
	c.pull(t)
	if _, err := c.e.Thread(d.t2); err != nil {
		t.Fatalf("c lacks thread two: %v", err)
	}
	if _, err := c.e.Thread(d.t1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("c has thread one: %v", err)
	}
	b.pull(t)
	a.pull(t)
	_, t3, co3 := b.start(t)
	b.work(t, t3, co3, "three.txt", "three\n")
	if _, err := b.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Threads: []string{t3}}}); err != nil {
		t.Fatal(err)
	}
	a.pull(t)
	c.pull(t)
}

func TestRemoteDeleteRefusals(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	ctx := context.Background()
	// A fork of thread one refers to its worktree.
	f, err := a.e.ForkThread(ctx, d.t1, ForkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	a.push(t)
	_, err = a.e.RemoteDelete(ctx, "shared", RemoteDeleteOptions{Threads: []string{d.t1}})
	var ref *RemoteDeleteRefusal
	if !errors.As(err, &ref) || !strings.Contains(err.Error(), "forked from "+worktreeKey(d.wt1)) || !strings.Contains(err.Error(), "a fork of "+threadKey(d.t1)) {
		t.Fatalf("delete of a forked thread: %v", err)
	}
	// A worktree its owner names can't go alone.
	_, err = a.e.RemoteDelete(ctx, "shared", RemoteDeleteOptions{Worktrees: []string{d.wt2}})
	if !errors.As(err, &ref) || !strings.Contains(err.Error(), "names "+worktreeKey(d.wt2)) {
		t.Fatalf("delete of an owned worktree: %v", err)
	}
	// Unknown objects.
	if _, err := a.e.RemoteDelete(ctx, "shared", RemoteDeleteOptions{Threads: []string{"thread_000000000000"}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete of an unknown thread: %v", err)
	}
	// The fork and its parent go together.
	res := a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1, f.Thread.ID}})
	if len(res.Objs) != 4 {
		t.Fatalf("delete: %+v", res.Objs)
	}
	// History here past the remote's is reported.
	a.work(t, d.t2, d.co2, "x.txt", "x\n")
	dry, err := a.e.RemoteDelete(ctx, "shared", RemoteDeleteOptions{Threads: []string{d.t2}, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range dry.Objs {
		if o.Here != "more" {
			t.Errorf("%s here: %q", o.Key, o.Here)
		}
	}
	// A pull's journal refuses delete and gc.
	j := &pullJournal{Remote: "shared"}
	jp := a.e.s.PullPendingPath()
	if err := a.e.s.WriteJSON(jp, j); err != nil {
		t.Fatal(err)
	}
	if _, err := a.e.RemoteGC(ctx, "shared", RemoteGCOptions{}); !errors.Is(err, store.ErrPullPending) {
		t.Fatalf("gc with a journal: %v", err)
	}
	if _, err := a.e.RemoteDelete(ctx, "shared", RemoteDeleteOptions{Threads: []string{d.t2}}); !errors.Is(err, store.ErrPullPending) {
		t.Fatalf("delete with a journal: %v", err)
	}
	if err := os.Remove(jp); err != nil {
		t.Fatal(err)
	}
	// A restricted remote refuses both.
	if _, err := a.e.RemoteAdd(ctx, "narrow", dir, "proj_000000000000"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.e.RemoteGC(ctx, "narrow", RemoteGCOptions{}); !errors.Is(err, ErrRemoteRestricted) {
		t.Fatalf("gc of a restricted remote: %v", err)
	}
	if _, err := a.e.RemoteDelete(ctx, "narrow", RemoteDeleteOptions{Threads: []string{d.t2}}); !errors.Is(err, ErrRemoteRestricted) {
		t.Fatalf("delete on a restricted remote: %v", err)
	}
}

// A push whose objects a gc retired before its generation: its number is
// taken, and it uploads again to the new locations.
func TestRemoteGCUnpublished(t *testing.T) {
	for _, step := range []string{"remote-push-objects", "remote-push-intent"} {
		t.Run(step, func(t *testing.T) {
			a, b, dir := twoMachines(t)
			ctx := context.Background()
			_, thread, co := a.start(t)
			a.push(t)
			b.pull(t)
			wtB, threadB, coB := b.start(t)
			b.work(t, threadB, coB, "b.txt", "from b\n")
			b.e.step = func(name string) error {
				if name == step {
					return errors.New("stop")
				}
				return nil
			}
			if _, err := b.e.RemotePush(ctx, "shared", PushOptions{}); err == nil {
				t.Fatal("push didn't stop")
			}
			b.e.step = nil
			g := a.remoteGC(t, RemoteGCOptions{})
			if g.Gen != 2 || len(g.Retired) == 0 || len(g.Deleted) != len(g.Retired) {
				t.Fatalf("gc: %+v", g)
			}
			checkRemote(t, a, true)
			pr := b.push(t)
			if pr.Logs[worktreeKey(wtB)] == 0 {
				t.Fatalf("b's push: %+v", pr)
			}
			r := remoteOf(t, b)
			v := freshView(t, r)
			if l := v.loc(startKey(wtB)); !strings.HasPrefix(l, rehomePrefix) {
				t.Fatalf("b's start at %s", l)
			}
			checkRemote(t, a, true)
			if g := a.remoteGC(t, RemoteGCOptions{}); len(g.Deleted)+len(g.Retired) != 0 {
				t.Fatalf("gc again: %+v", g)
			}
			a.work(t, thread, co, "a.txt", "from a\n")
			a.pull(t)
			a.push(t)
			b.pull(t)
			sameHistory(t, a, b)
			c := newMachineOn(t, dir, a.repo)
			c.pull(t)
			sameHistory(t, a, c)
		})
	}
}

// A pull that read the remote before a delete and a gc that swept what
// it was downloading reads the remote again and finishes.
func TestRemotePullStale(t *testing.T) {
	a, b, dir := twoMachines(t)
	ctx := context.Background()
	d := &deleteScene{a: a, b: b, dir: dir}
	d.wt1, d.t1, d.co1 = a.start(t)
	for _, f := range []string{"1", "2", "3", "4"} {
		a.work(t, d.t1, d.co1, f+".txt", "one "+f+"\n")
	}
	d.wt2, d.t2, d.co2 = a.start(t)
	a.work(t, d.t2, d.co2, "two.txt", "two\n")
	a.push(t)
	c := newMachineOn(t, dir, a.repo)
	var once sync.Once
	ran := false
	c.e.step = func(name string) error {
		if name == "remote-pull-staged" {
			once.Do(func() {
				a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
				a.remoteGC(t, RemoteGCOptions{})
				ran = true
			})
		}
		return nil
	}
	if _, err := c.e.RemotePull(ctx, "shared", PullOptions{Jobs: 1}); err != nil {
		t.Fatalf("pull: %v", err)
	}
	c.e.step = nil
	if !ran {
		t.Fatal("the delete didn't run during the pull")
	}
	if _, err := c.e.Thread(d.t2); err != nil {
		t.Fatalf("c lacks thread two: %v", err)
	}
	if _, err := c.e.Thread(d.t1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("c has thread one: %v", err)
	}
	// An object missing that no generation moved is damage.
	r := remoteOf(t, a)
	v := freshView(t, r)
	lk := threadKey(d.t2)
	victim := filepath.Join(dir, "o", filepath.FromSlash(v.loc(batchKey(lk, v.Logs[lk][0].ID))))
	if err := os.Remove(victim); err != nil {
		t.Fatal(err)
	}
	e := newMachineOn(t, dir, a.repo)
	if _, err := e.e.RemotePull(ctx, "shared", PullOptions{}); !errors.Is(err, remote.ErrNotFound) {
		t.Fatalf("pull of a damaged remote: %v", err)
	}
}

// Each step of a delete and a gc, interrupted, leaves a remote the next
// run finishes.
func TestRemoteGCInterrupted(t *testing.T) {
	for _, step := range []string{"remote-delete-gen", "remote-gc-retire", "remote-gc-delete"} {
		t.Run(step, func(t *testing.T) {
			a, b, dir := twoMachines(t)
			d := newDeleteScene(t, a, b, dir)
			ctx := context.Background()
			stop := func(name string) error {
				if name == step {
					return errors.New("stop")
				}
				return nil
			}
			if step == "remote-delete-gen" {
				a.e.step = stop
				if _, err := a.e.RemoteDelete(ctx, "shared", RemoteDeleteOptions{Threads: []string{d.t1}}); err == nil {
					t.Fatal("delete didn't stop")
				}
				a.e.step = nil
				if _, err := a.e.RemoteDelete(ctx, "shared", RemoteDeleteOptions{Threads: []string{d.t1}}); !errors.Is(err, ErrDeletedOnRemote) {
					t.Fatalf("delete again: %v", err)
				}
				if res := a.push(t); !res.UpToDate {
					t.Fatalf("push: %+v", res)
				}
			} else {
				a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
				a.e.step = stop
				if _, err := a.e.RemoteGC(ctx, "shared", RemoteGCOptions{}); err == nil {
					t.Fatal("gc didn't stop")
				}
				a.e.step = nil
			}
			a.remoteGC(t, RemoteGCOptions{})
			checkRemote(t, a, true)
			b.pull(t)
			b.push(t)
			a.pull(t)
			c := newMachineOn(t, dir, a.repo)
			c.pull(t)
			if _, err := c.e.Thread(d.t2); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// gc runs while two machines push and pull; nothing a generation names
// is lost.
func TestRemoteGCConcurrent(t *testing.T) {
	run := func(t *testing.T, a, b, c *machine) {
		ctx := context.Background()
		_, ta, coA := a.start(t)
		a.push(t)
		b.pull(t)
		_, tb, coB := b.start(t)
		b.push(t)
		a.pull(t)
		// Push, pulling first when another machine took the number.
		sync1 := func(m *machine) error {
			for range 50 {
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
				for i := range 4 {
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
		gcs := 0
		var gcWG sync.WaitGroup
		gcWG.Add(1)
		go func() {
			defer gcWG.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				if _, err := c.e.RemoteGC(ctx, "shared", RemoteGCOptions{Jobs: 2}); err != nil {
					errs <- err
					return
				}
				gcs++
				// Not back to back: a gc that retires a push's uploads
				// before its generation takes the push's number.
				time.Sleep(50 * time.Millisecond)
			}
		}()
		wg.Wait()
		close(done)
		gcWG.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		if gcs == 0 {
			t.Fatal("gc never ran")
		}
		c.remoteGC(t, RemoteGCOptions{})
		checkRemote(t, c, true)
		a.pull(t)
		b.pull(t)
		sameHistory(t, a, b)
		c.pull(t)
		sameHistory(t, a, c)
	}
	t.Run("folder", func(t *testing.T) {
		a, b, dir := twoMachines(t)
		run(t, a, b, newMachineOn(t, dir, a.repo))
	})
	t.Run("gcs", func(t *testing.T) {
		a, b, s := twoMachinesGCS(t)
		st, err := store.Open(filepath.Join(t.TempDir(), "pairdb"))
		if err != nil {
			t.Fatal(err)
		}
		c := &machine{e: New(st), repo: a.repo}
		useGCSFake(c.e, s)
		if _, err := c.e.RemoteAdd(context.Background(), "shared", "gs://"+gcsTestBucket+"/team/pairdb"); err != nil {
			t.Fatal(err)
		}
		run(t, a, b, c)
	})
}

// On GCS, a delete whose answer is lost is retried and found done.
func TestRemoteGCGCS(t *testing.T) {
	a, b, s := twoMachinesGCS(t)
	wt1, t1, co1 := a.start(t)
	a.work(t, t1, co1, "one.txt", "only in thread one\n")
	_, t2, co2 := a.start(t)
	a.work(t, t2, co2, "two.txt", "two\n")
	a.push(t)
	b.pull(t)
	a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{t1}})
	s.Inject(gcsfake.Fault{Op: gcsfake.OpDelete, Drop: true, Times: 2})
	g := a.remoteGC(t, RemoteGCOptions{})
	if len(g.Deleted) == 0 || len(g.Deleted) != len(g.Retired) {
		t.Fatalf("gc: %+v", g)
	}
	checkRemote(t, a, true)
	for _, n := range s.Names(gcsTestBucket) {
		if strings.Contains(n, wt1) || strings.Contains(n, t1) {
			t.Errorf("%s is left", n)
		}
	}
	b.pull(t)
	b.push(t)
}

func TestRemoteViewFormat2(t *testing.T) {
	v := newView()
	g1 := &generation{Format: RemoteFormat, Gen: 1, Docs: map[string]doc{"t/thread_aaaaaaaaaaaa": {}}}
	if err := v.apply(g1, "d1"); err != nil {
		t.Fatal(err)
	}
	blob := blobKey(strings.Repeat("ab", 32))
	for _, g := range []*generation{
		{Format: 3, Gen: 2, Prev: "d1"},
		{Format: RemoteFormat, Gen: 2, Prev: "d1", Retire: []string{blob}},
		{Format: RemoteFormat2, Gen: 2, Prev: "d1", Retire: []string{"w/x/y"}},
		{Format: RemoteFormat2, Gen: 2, Prev: "d1", Retire: []string{rehomeKey(1, blob)}},
		{Format: RemoteFormat2, Gen: 2, Prev: "d1", Deleted: map[string]deletedObject{"p/proj_aaaaaaaaaaaa": {}}},
	} {
		if err := v.clone().apply(g, "d2"); !errors.Is(err, ErrRemoteChanged) {
			t.Errorf("format %d, retire %q, delete %v: %v", g.Format, g.Retire, g.Deleted, err)
		}
	}
	if err := v.apply(&generation{Format: RemoteFormat2, Gen: 2, Prev: "d1", Retire: []string{blob}}, "d2"); err != nil {
		t.Fatal(err)
	}
	if v.loc(blob) != rehomeKey(2, blob) || v.retiredBy(blob, blob) != 2 {
		t.Fatalf("loc %s", v.loc(blob))
	}
	if err := v.apply(&generation{Format: RemoteFormat2, Gen: 3, Prev: "d2", Retire: []string{rehomeKey(2, blob)}}, "d3"); err != nil {
		t.Fatal(err)
	}
	if v.loc(blob) != rehomeKey(3, blob) || v.retiredBy(blob, rehomeKey(2, blob)) != 3 || v.retiredBy(blob, rehomeKey(9, blob)) != 0 {
		t.Fatalf("loc %s", v.loc(blob))
	}
	// A deleted object stays deleted.
	k := "t/thread_aaaaaaaaaaaa"
	if err := v.apply(&generation{Format: RemoteFormat2, Gen: 4, Prev: "d3", Deleted: map[string]deletedObject{k: {}}}, "d4"); err != nil {
		t.Fatal(err)
	}
	if err := v.apply(&generation{Format: RemoteFormat, Gen: 5, Prev: "d4", Docs: map[string]doc{k: {}}, Logs: map[string]genLog{k: {From: 7}}}, "d5"); err != nil {
		t.Fatal(err)
	}
	if _, ok := v.Docs[k]; ok || !v.isDeleted(k) || v.Deleted[k].Gen != 4 {
		t.Fatalf("view: %+v", v)
	}
}

// A thread whose shares or events name a worktree deleted on the remote
// isn't published there, by a whole push or a selection.
func TestRemotePushDeletedTies(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	ctx := context.Background()
	a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
	f, err := a.e.ForkThread(ctx, d.t1, ForkOptions{Share: true})
	if err != nil {
		t.Fatal(err)
	}
	// A whole push leaves it out (docs/DESIGN.md, "Left out of a push");
	// naming it refuses.
	pr := a.push(t)
	if !slices.ContainsFunc(pr.LeftOut, func(l PushInclusion) bool {
		return l.Key == threadKey(f.Thread.ID) && strings.HasPrefix(l.Why, threadKey(d.t1)+" (the parent of ")
	}) {
		t.Fatalf("left out: %+v", pr.LeftOut)
	}
	_, err = a.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Threads: []string{f.Thread.ID}}})
	var ref *RemoteRefusal
	if !errors.As(err, &ref) || !slices.ContainsFunc(ref.DeletedRemote, func(s string) bool {
		return strings.HasPrefix(s, threadKey(f.Thread.ID)+" (selected; it needs "+threadKey(d.t1)+" (the parent of ")
	}) {
		t.Fatalf("push of the fork: %v", err)
	}
	// The rest still goes.
	a.work(t, d.t2, d.co2, "more.txt", "more\n")
	if _, err := a.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Threads: []string{d.t2}}}); err != nil {
		t.Fatal(err)
	}
}

// goneRemote finds every object present, then gone: a remote gc removed
// it between the two calls.
type goneRemote struct{ remote.Remote }

func (goneRemote) PutIfAbsent(context.Context, string, io.Reader) (bool, error) { return false, nil }

func TestPutImmutableGone(t *testing.T) {
	err := putImmutable(context.Background(), goneRemote{remote.NewMemory()}, "w/wt_aaaaaaaaaaaa/start", rehomeKey(3, "w/wt_aaaaaaaaaaaa/start"), []byte("x"))
	var se *staleError
	if !errors.As(err, &se) || se.key != "w/wt_aaaaaaaaaaaa/start" || se.loc != rehomeKey(3, "w/wt_aaaaaaaaaaaa/start") {
		t.Fatalf("putImmutable: %v", err)
	}
}
