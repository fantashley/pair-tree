package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/store"
)

// gcScene is a store with a kept worktree K (checkout kdir, with an edit
// of its own), and a worktree D whose thread was deleted, whose edit's
// blob nothing else names; and an orphan blob nothing names.
type gcScene struct {
	e                    *Engine
	K                    Worktree
	kdir, repo           string
	keep, doomed, orphan string // blob hashes
}

func gcSetup(t *testing.T) *gcScene {
	t.Helper()
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	sc := &gcScene{e: e, repo: r.Dir}
	sc.K = create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	sc.kdir = mount(t, e, MountOptions{Worktree: sc.K.ID}).Path
	write(t, sc.kdir, "kept.txt", "only in K\n", 0o644)
	doSync(t, e, sc.kdir, SyncOptions{})
	sc.keep = store.HashBytes([]byte("only in K\n"))

	D := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	thread := newThread(t, e)
	if _, _, err := e.Attach(ctx, D.ID, thread); err != nil {
		t.Fatal(err)
	}
	ddir := mount(t, e, MountOptions{Worktree: D.ID, Dir: filepath.Join(t.TempDir(), "d")}).Path
	write(t, ddir, "gone.txt", "only in D\n", 0o644)
	doSync(t, e, ddir, SyncOptions{})
	sc.doomed = store.HashBytes([]byte("only in D\n"))
	if _, err := e.DeleteThread(ctx, thread, true); err != nil {
		t.Fatal(err)
	}
	var err error
	if sc.orphan, err = testPutBlob(e, []byte("orphan\n")); err != nil {
		t.Fatal(err)
	}
	return sc
}

func hasBlob(t *testing.T, e *Engine, h string) bool {
	t.Helper()
	ok, err := e.s.HasBlob(h)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func runGC(t *testing.T, e *Engine, opts GCOptions) *GCResult {
	t.Helper()
	res, err := e.GC(context.Background(), opts)
	if err != nil {
		t.Fatalf("gc: %v (%+v)", err, res)
	}
	return res
}

// fsck checks that every blob every published worktree's history and
// every listed checkout's record names can be read.
func fsck(t *testing.T, e *Engine) {
	t.Helper()
	var check func(where string, ent *Entry)
	check = func(where string, ent *Entry) {
		if ent == nil {
			return
		}
		switch ent.Type {
		case TypeFile, TypeSymlink:
			if _, err := e.s.GetBlob(ent.Hash); err != nil {
				t.Errorf("%s: %v", where, err)
			}
		case TypeConflict:
			if ent.Merged != "" {
				if _, err := e.s.GetBlob(ent.Merged); err != nil {
					t.Errorf("%s: %v", where, err)
				}
			}
			check(where, ent.Base)
			check(where, ent.Ours)
			check(where, ent.Theirs)
		case TypeTree:
			for _, sub := range ent.Tree {
				check(where, &sub)
			}
		}
	}
	wts, err := e.listWorktrees("", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range wts {
		lg, err := e.readWorktreeLog(w.ID)
		if err != nil {
			t.Fatal(err)
		}
		for p, ent := range lg.start {
			check(w.ID+" start "+p, &ent)
		}
		for i, r := range lg.recs {
			if r.edit != nil {
				check(fmt.Sprintf("%s record %d", w.ID, i+1), r.edit.Before)
				check(fmt.Sprintf("%s record %d", w.ID, i+1), r.edit.After)
			}
		}
		for _, ref := range w.Checkouts {
			co, err := e.Checkout(ref.ID)
			if err != nil {
				t.Fatal(err)
			}
			for p, ent := range co.Synced.Manifest {
				check(co.ID+" synced "+p, &ent)
			}
			for p, de := range co.Synced.Disk {
				check(co.ID+" disk "+p, &de.Entry)
			}
		}
	}
}

func TestGCRemovesUnreferenced(t *testing.T) {
	sc := gcSetup(t)
	e := sc.e
	dry := runGC(t, e, GCOptions{DryRun: true})
	if !dry.DryRun || dry.Removed < 2 || dry.Worktrees != 1 || dry.Checkouts != 1 || dry.Locked != 0 {
		t.Fatalf("dry run %+v", dry)
	}
	if !hasBlob(t, e, sc.doomed) || !hasBlob(t, e, sc.orphan) {
		t.Fatal("the dry run deleted")
	}
	res := runGC(t, e, GCOptions{})
	if res.Removed != dry.Removed || res.RemovedBytes == 0 || res.Referenced != res.Blobs-res.Removed || len(res.Missing) != 0 {
		t.Fatalf("gc %+v, dry run %+v", res, dry)
	}
	if hasBlob(t, e, sc.doomed) || hasBlob(t, e, sc.orphan) || !hasBlob(t, e, sc.keep) {
		t.Fatal("gc kept garbage or lost a kept blob")
	}
	fsck(t, e)
	if again := runGC(t, e, GCOptions{}); again.Removed != 0 {
		t.Fatalf("second gc removed %d", again.Removed)
	}
	// What gc kept still syncs and mounts.
	write(t, sc.kdir, "kept.txt", "changed\n", 0o644)
	doSync(t, e, sc.kdir, SyncOptions{})
	mount(t, e, MountOptions{Worktree: sc.K.ID, Dir: filepath.Join(t.TempDir(), "k2")})
}

func TestGCGrace(t *testing.T) {
	sc := gcSetup(t)
	res := runGC(t, sc.e, GCOptions{Grace: time.Hour})
	if res.Removed != 0 || res.KeptByGrace < 2 {
		t.Fatalf("gc %+v", res)
	}
}

func TestGCKeepsTombstones(t *testing.T) {
	sc := gcSetup(t)
	e := sc.e
	K := sc.K
	K.Tombstone = true
	writeWorktree(t, e, &K)
	res := runGC(t, e, GCOptions{})
	if res.Tombstones != 1 || res.Worktrees != 0 || !hasBlob(t, e, sc.keep) {
		t.Fatalf("gc %+v", res)
	}
	fsck(t, e)
}

func TestGCKeepsPendingAndStatCache(t *testing.T) {
	sc := gcSetup(t)
	e := sc.e
	// A sync stopped after saving its plan, before appending its batch.
	write(t, sc.kdir, "new.txt", "pending only\n", 0o644)
	e.step = func(name string) error {
		if name == "append" {
			return errCrash
		}
		return nil
	}
	if _, err := e.Sync(context.Background(), sc.kdir, SyncOptions{}); !errors.Is(err, errCrash) {
		t.Fatalf("sync: %v", err)
	}
	e.step = nil
	// A stat cache naming a blob nothing else does.
	co := checkoutAt(t, e, sc.kdir)
	co.Stat = &StatCache{Start: time.Now(), Files: map[string]FileStat{"cached": {Hash: sc.orphan}}}
	if err := e.saveCheckout(co); err != nil {
		t.Fatal(err)
	}
	res := runGC(t, e, GCOptions{})
	pending := store.HashBytes([]byte("pending only\n"))
	if res.PendingSyncs != 1 || !hasBlob(t, e, pending) || !hasBlob(t, e, sc.orphan) || hasBlob(t, e, sc.doomed) {
		t.Fatalf("gc %+v", res)
	}
	// A stat cache's missing blob is only a warning.
	if err := os.Remove(e.blobPath(mustKey(t, sc.orphan))); err != nil {
		t.Fatal(err)
	}
	res = runGC(t, e, GCOptions{})
	if !res.Remarked || len(res.Missing) != 1 || res.Missing[0].Source != "stat" || len(res.Warnings) == 0 {
		t.Fatalf("gc %+v", res)
	}
	// Recovery finishes the sync.
	doSync(t, e, sc.kdir, SyncOptions{})
	fsck(t, e)
}

func mustKey(t *testing.T, h string) gcKey {
	t.Helper()
	k, ok := gcKeyOf(h)
	if !ok {
		t.Fatalf("bad hash %q", h)
	}
	return k
}

// TestStatCacheMissingBlobIsMiss: a cached hash whose blob is gone is
// read and stored again, so no record names a missing blob.
func TestStatCacheMissingBlobIsMiss(t *testing.T) {
	sc := gcSetup(t)
	e := sc.e
	write(t, sc.kdir, "c.txt", "cached\n", 0o644)
	doSync(t, e, sc.kdir, SyncOptions{})
	// A sync past the racy margin caches the file as not racy.
	time.Sleep(RacyMargin + 100*time.Millisecond)
	doSync(t, e, sc.kdir, SyncOptions{})
	h := store.HashBytes([]byte("cached\n"))
	if co := checkoutAt(t, e, sc.kdir); co.Stat == nil || co.Stat.Files["c.txt"].Hash != h || racy(co.Stat.Files["c.txt"], co.Stat.Start) {
		t.Fatalf("not cached: %+v", co.Stat)
	}
	if err := os.Remove(e.blobPath(mustKey(t, h))); err != nil {
		t.Fatal(err)
	}
	write(t, sc.kdir, "other.txt", "x\n", 0o644)
	doSync(t, e, sc.kdir, SyncOptions{})
	if !hasBlob(t, e, h) {
		t.Fatal("a cache hit whose blob is missing didn't store the file again")
	}
}

func TestGCInterrupted(t *testing.T) {
	for _, step := range []string{"gc-marked", "gc-locked", "gc-caught-up", "gc-synced", "gc-swept-one"} {
		t.Run(step, func(t *testing.T) {
			sc := gcSetup(t)
			e := sc.e
			e.step = func(name string) error {
				if name == step {
					return errCrash
				}
				return nil
			}
			if _, err := e.GC(context.Background(), GCOptions{}); !errors.Is(err, errCrash) {
				t.Fatalf("gc: %v", err)
			}
			e.step = nil
			fsck(t, e)
			gone := 0
			for _, h := range []string{sc.doomed, sc.orphan} {
				if !hasBlob(t, e, h) {
					gone++
				}
			}
			if step == "gc-swept-one" && gone != 1 || step != "gc-swept-one" && gone != 0 {
				t.Fatalf("%d gone after stopping at %s", gone, step)
			}
			runGC(t, e, GCOptions{})
			if hasBlob(t, e, sc.doomed) || hasBlob(t, e, sc.orphan) {
				t.Fatal("garbage left")
			}
			fsck(t, e)
		})
	}
}

// TestGCDedupRace: between the mark and the exclusive part, a sync
// records a file whose contents are an unreferenced blob: its Put finds
// the blob stored and writes nothing. gc must keep it.
func TestGCDedupRace(t *testing.T) {
	sc := gcSetup(t)
	e := sc.e
	e.step = func(name string) error {
		if name == "gc-marked" {
			write(t, sc.kdir, "dup.txt", "orphan\n", 0o644)
			doSync(t, e, sc.kdir, SyncOptions{})
		}
		return nil
	}
	runGC(t, e, GCOptions{})
	e.step = nil
	if !hasBlob(t, e, sc.orphan) || hasBlob(t, e, sc.doomed) {
		t.Fatal("gc lost the deduplicated blob or kept garbage")
	}
	fsck(t, e)
}

// TestGCWaitsForWriters: gc doesn't sweep while a command holds the blob
// guard, as a writer does from its first blob to its record.
func TestGCWaitsForWriters(t *testing.T) {
	sc := gcSetup(t)
	e := sc.e
	s2, err := store.Open(e.s.Root())
	if err != nil {
		t.Fatal(err)
	}
	gc := New(s2)

	held, err := e.s.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	res, err := gc.GC(context.Background(), GCOptions{Wait: 50 * time.Millisecond})
	held.Release()
	if !errors.Is(err, ErrGCBusy) || res.Removed != 0 || !hasBlob(t, e, sc.orphan) {
		t.Fatalf("gc while the guard is held: %v, %+v", err, res)
	}

	// A sync stopped between storing a blob (the orphan's contents: it
	// writes nothing) and appending the record that names it.
	reached, release := make(chan struct{}), make(chan struct{})
	e.step = func(name string) error {
		if name == "append" {
			close(reached)
			<-release
		}
		return nil
	}
	write(t, sc.kdir, "dup.txt", "orphan\n", 0o644)
	synced := make(chan error, 1)
	go func() {
		_, err := e.Sync(context.Background(), sc.kdir, SyncOptions{})
		synced <- err
	}()
	<-reached
	type out struct {
		res *GCResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := gc.GC(context.Background(), GCOptions{Wait: 10 * time.Second})
		done <- out{res, err}
	}()
	select {
	case o := <-done:
		t.Fatalf("gc ran while a sync held the guard: %+v, %v", o.res, o.err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if err := <-synced; err != nil {
		t.Fatal(err)
	}
	e.step = nil
	o := <-done
	if o.err != nil {
		t.Fatal(o.err)
	}
	if !hasBlob(t, e, sc.orphan) || hasBlob(t, e, sc.doomed) {
		t.Fatalf("gc %+v: lost the writer's blob or kept garbage", o.res)
	}
	fsck(t, e)
}

// TestGCRemarks: between the mark and the exclusive part, a worktree is
// deleted and another gc collects its blobs: the marked blob is missing,
// and gc marks again instead of refusing.
func TestGCRemarks(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	D := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	thread := newThread(t, e)
	if _, _, err := e.Attach(ctx, D.ID, thread); err != nil {
		t.Fatal(err)
	}
	ddir := mount(t, e, MountOptions{Worktree: D.ID}).Path
	write(t, ddir, "gone.txt", "only in D\n", 0o644)
	doSync(t, e, ddir, SyncOptions{})
	doomed := store.HashBytes([]byte("only in D\n"))
	s2, err := store.Open(e.s.Root())
	if err != nil {
		t.Fatal(err)
	}
	other := New(s2)
	e.step = func(name string) error {
		if name != "gc-marked" {
			return nil
		}
		if _, err := other.DeleteThread(ctx, thread, true); err != nil {
			return err
		}
		_, err := other.GC(ctx, GCOptions{})
		return err
	}
	res := runGC(t, e, GCOptions{})
	e.step = nil
	if !res.Remarked || len(res.Missing) != 0 || hasBlob(t, e, doomed) {
		t.Fatalf("gc %+v", res)
	}
	fsck(t, e)
}

func TestGCRefusesDamage(t *testing.T) {
	logPath := func(t *testing.T, e *Engine, wt string) string {
		log, err := e.s.WorktreeLog(wt, EditsLog)
		if err != nil {
			t.Fatal(err)
		}
		return log.Path()
	}
	cases := map[string]func(t *testing.T, sc *gcScene){
		"corrupt log": func(t *testing.T, sc *gcScene) {
			p := logPath(t, sc.e, sc.K.ID)
			data, _ := os.ReadFile(p)
			os.WriteFile(p, append([]byte("garbage\n"), data...), 0o644)
		},
		"log gone": func(t *testing.T, sc *gcScene) {
			headOf(t, sc.e, sc.K.ID) // head.json is saved
			os.Remove(logPath(t, sc.e, sc.K.ID))
		},
		"missing blob": func(t *testing.T, sc *gcScene) {
			os.Remove(sc.e.blobPath(mustKey(t, sc.keep)))
		},
		"worktree.json gone": func(t *testing.T, sc *gcScene) {
			p, _ := sc.e.worktreePath(sc.K.ID, WorktreeFile)
			os.Remove(p)
		},
		"start.json gone": func(t *testing.T, sc *gcScene) {
			p, _ := sc.e.worktreePath(sc.K.ID, StartFile)
			os.Remove(p)
		},
		"checkout record gone": func(t *testing.T, sc *gcScene) {
			co := checkoutAt(t, sc.e, sc.kdir)
			p, _ := sc.e.s.CheckoutPath(co.ID)
			os.Remove(p)
		},
		"worktree folder a link": func(t *testing.T, sc *gcScene) {
			dir, _ := sc.e.s.WorktreeDir(sc.K.ID)
			moved := filepath.Join(t.TempDir(), "moved")
			if err := os.Rename(dir, moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(moved, dir); err != nil {
				t.Fatal(err)
			}
		},
		"start.json emptied": func(t *testing.T, sc *gcScene) {
			headOf(t, sc.e, sc.K.ID)
			p, _ := sc.e.worktreePath(sc.K.ID, StartFile)
			os.WriteFile(p, []byte(`{"manifest":{}}`), 0o644)
		},
		"start.json with a null manifest": func(t *testing.T, sc *gcScene) {
			p, _ := sc.e.worktreePath(sc.K.ID, StartFile)
			os.WriteFile(p, []byte(`{"manifest":null}`), 0o644)
			h, _ := sc.e.worktreePath(sc.K.ID, HeadFile)
			os.Remove(h)
		},
		"head.json at the log's end with another sequence": func(t *testing.T, sc *gcScene) {
			st := headOf(t, sc.e, sc.K.ID)
			st.Seq--
			p, _ := sc.e.worktreePath(sc.K.ID, HeadFile)
			sc.e.s.WriteJSON(p, st)
		},
		"checkout listed twice": func(t *testing.T, sc *gcScene) {
			w, err := sc.e.Worktree(sc.K.ID)
			if err != nil {
				t.Fatal(err)
			}
			o := create(t, sc.e, CreateOptions{Repo: sc.repo}).Worktree
			o.Checkouts = append(o.Checkouts, w.Checkouts...)
			p, _ := sc.e.worktreePath(o.ID, WorktreeFile)
			sc.e.s.WriteJSON(p, o)
		},
		"start.json without a manifest": func(t *testing.T, sc *gcScene) {
			p, _ := sc.e.worktreePath(sc.K.ID, StartFile)
			os.WriteFile(p, []byte(`{}`), 0o644)
		},
		"edit doesn't replay": func(t *testing.T, sc *gcScene) {
			write(t, sc.kdir, "kept.txt", "v2\n", 0o644)
			doSync(t, sc.e, sc.kdir, SyncOptions{})
			p := logPath(t, sc.e, sc.K.ID)
			data, _ := os.ReadFile(p)
			// The last edit's before entry names another blob, of
			// the same length, so the framing still holds.
			i := strings.LastIndex(string(data), `"before":`)
			j := i + strings.Index(string(data[i:]), sc.keep)
			if i < 0 || j < i {
				t.Fatal("no before entry")
			}
			copy(data[j:], sc.orphan)
			os.WriteFile(p, data, 0o644)
		},
		"checkout record of another checkout": func(t *testing.T, sc *gcScene) {
			co := checkoutAt(t, sc.e, sc.kdir)
			p, _ := sc.e.s.CheckoutPath(co.ID)
			co.ID = store.NewID(store.PrefixCheckout)
			sc.e.s.WriteJSON(p, co)
		},
		"checkout record with trailing junk": func(t *testing.T, sc *gcScene) {
			co := checkoutAt(t, sc.e, sc.kdir)
			p, _ := sc.e.s.CheckoutPath(co.ID)
			data, _ := os.ReadFile(p)
			os.WriteFile(p, append(data, "x"...), 0o644)
		},
		"checkout record unreadable": func(t *testing.T, sc *gcScene) {
			co := checkoutAt(t, sc.e, sc.kdir)
			p, _ := sc.e.s.CheckoutPath(co.ID)
			os.WriteFile(p, []byte("{"), 0o644)
		},
	}
	for name, damage := range cases {
		t.Run(name, func(t *testing.T) {
			sc := gcSetup(t)
			damage(t, sc)
			for _, dry := range []bool{true, false} {
				res, err := sc.e.GC(context.Background(), GCOptions{DryRun: dry})
				if !errors.Is(err, ErrGCDamaged) {
					t.Fatalf("dry run %v: %v, %+v", dry, err, res)
				}
			}
			if !hasBlob(t, sc.e, sc.orphan) || !hasBlob(t, sc.e, sc.doomed) {
				t.Fatal("gc deleted on damage")
			}
		})
	}
}

func TestGCMissingBlobListed(t *testing.T) {
	sc := gcSetup(t)
	os.Remove(sc.e.blobPath(mustKey(t, sc.keep)))
	res, err := sc.e.GC(context.Background(), GCOptions{})
	if !errors.Is(err, ErrGCDamaged) || len(res.Missing) == 0 {
		t.Fatalf("%v, %+v", err, res)
	}
	found := false
	for _, m := range res.Missing {
		if m.Hash == sc.keep && m.Worktree == sc.K.ID && m.Source == "edit" && m.Path == "kept.txt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing %+v", res.Missing)
	}
}

func TestGCBlobFolderLeftovers(t *testing.T) {
	sc := gcSetup(t)
	e := sc.e
	shard := filepath.Join(e.s.Root(), "blobs", sc.keep[:2])
	tmp := filepath.Join(shard, ".tmp-123")
	stray := filepath.Join(shard, "README")
	os.WriteFile(tmp, []byte("x"), 0o644)
	os.WriteFile(stray, []byte("x"), 0o644)
	res := runGC(t, e, GCOptions{})
	if res.TempRemoved != 1 || len(res.Warnings) == 0 {
		t.Fatalf("gc %+v", res)
	}
	if _, err := os.Lstat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Error("temporary file kept")
	}
	if _, err := os.Lstat(stray); err != nil {
		t.Error("stray file removed")
	}
}

// An unpublished worktree folder (a create that died before
// worktree.json) is garbage, unless it shows history.
func TestGCUnpublishedWorktree(t *testing.T) {
	sc := gcSetup(t)
	e := sc.e
	dir := filepath.Join(e.s.Root(), "worktrees", store.NewID(store.PrefixWorktree))
	os.MkdirAll(dir, 0o755)
	h, err := testPutBlob(e, []byte("unpublished\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.WriteJSON(filepath.Join(dir, StartFile), Start{Manifest: Manifest{"u": File(ModeFile, h)}}); err != nil {
		t.Fatal(err)
	}
	runGC(t, e, GCOptions{})
	if hasBlob(t, e, h) {
		t.Fatal("an unpublished worktree's blob was kept")
	}
	os.WriteFile(filepath.Join(dir, EditsLog), nil, 0o644)
	if _, err := e.GC(context.Background(), GCOptions{}); !errors.Is(err, ErrGCDamaged) {
		t.Fatalf("a folder with a log but no worktree.json: %v", err)
	}
}

func TestGCDiffWritesNoBlobs(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := gittest.Init(t)
	r.Write("f", "1\n2\n3\n4\n5\n6\n7\n", 0o644)
	r.Write("t", "file\n", 0o644)
	r.Commit("first")
	A := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	B := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	adir := mount(t, e, MountOptions{Worktree: A.ID}).Path
	bdir := mount(t, e, MountOptions{Worktree: B.ID, Dir: filepath.Join(t.TempDir(), "b")}).Path
	write(t, adir, "f", "one\n2\n3\n4\n5\n6\n7\n", 0o644)
	write(t, bdir, "f", "1\n2\n3\n4\n5\n6\nseven\n", 0o644)
	remove(t, bdir, "t")
	symlink(t, bdir, "f", "t")
	doSync(t, e, adir, SyncOptions{})
	doSync(t, e, bdir, SyncOptions{})
	count := func() int {
		l, err := e.listBlobs()
		if err != nil {
			t.Fatal(err)
		}
		return len(l.blobs)
	}
	before := count()
	d, err := e.DiffWorktree(ctx, B.ID, DiffOptions{Merge: A.ID})
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := d.WriteText(&out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "+one") {
		t.Errorf("diff:\n%s", out.String())
	}
	d, err = e.DiffWorktree(ctx, B.ID, DiffOptions{})
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := d.WriteText(&out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "new file mode 120000") {
		t.Errorf("diff:\n%s", out.String())
	}
	if after := count(); after != before {
		t.Fatalf("diff stored %d blobs", after-before)
	}
}

// TestGCRootCoverage fails when a persisted type gains a field that
// holds entries (Entry, Manifest or FileStat): decide whether gc marks
// it, and list it here.
func TestGCRootCoverage(t *testing.T) {
	// Where gc reads entries (marked), and where it deliberately doesn't.
	// Gitlink entries name commits, not blobs, and Synced.Awaiting holds
	// commit IDs only, so neither is a root.
	want := []string{
		"Checkout.Pending.Ops.From",
		"Checkout.Pending.Ops.To",
		"Checkout.Pending.Synced.Disk.Entry",
		"Checkout.Pending.Synced.Manifest",
		"Checkout.Stat.Files",
		"Checkout.Synced.Disk.Entry",
		"Checkout.Synced.Manifest",
		"Edit.After",
		"Edit.Before",
		"Start.Manifest",
		"State.Manifest", // head.json: derived from start.json and the log
	}
	roots := []any{
		Start{}, State{}, Edit{}, MergeRecord{}, CommitRecord{}, Checkout{}, Worktree{},
		Thread{}, Event{}, Turn{}, Session{}, RevertPlan{}, Project{}, deleteRecord{},
	}
	entryTypes := map[reflect.Type]bool{
		reflect.TypeFor[Entry](): true, reflect.TypeFor[Manifest](): true, reflect.TypeFor[FileStat](): true,
	}
	var got []string
	var walk func(t reflect.Type, path string, seen map[reflect.Type]bool)
	walk = func(t reflect.Type, path string, seen map[reflect.Type]bool) {
		for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
			t = t.Elem()
		}
		if t.Kind() == reflect.Map {
			if entryTypes[t] {
				got = append(got, path)
				return
			}
			t = t.Elem()
			walk(t, path, seen)
			return
		}
		if entryTypes[t] {
			got = append(got, path)
			return
		}
		if t.Kind() != reflect.Struct || seen[t] {
			return
		}
		seen[t] = true
		defer delete(seen, t)
		for f := range t.Fields() {
			if !f.IsExported() || f.Tag.Get("json") == "-" {
				continue
			}
			walk(f.Type, path+"."+f.Name, seen)
		}
	}
	for _, r := range roots {
		t := reflect.TypeOf(r)
		walk(t, t.Name(), map[reflect.Type]bool{})
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("persisted fields holding entries:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
