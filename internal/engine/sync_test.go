package engine

import (
	"context"
	"encoding/json"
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
	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// syncRepo builds a repository with plain files, an executable, a
// symlink and nested folders.
func syncRepo(t *testing.T) *gittest.Repo {
	t.Helper()
	r := gittest.Init(t)
	r.Write("keep.txt", "keep\n", 0o644)
	r.Write("mod.txt", "one\n", 0o644)
	r.Write("del.txt", "doomed\n", 0o644)
	r.Write("dir/a", "a\n", 0o644)
	r.Write("dir/sub/b", "b\n", 0o644)
	r.Write("exec.sh", "#!/bin/sh\n", 0o755)
	r.Write(".gitignore", "*.log\nbuild/\n", 0o644)
	r.Symlink("keep.txt", "link")
	r.Commit("first")
	return r
}

// twoCheckouts records the repository's HEAD as a worktree and mounts two
// managed checkouts of it.
func twoCheckouts(t *testing.T, e *Engine, r *gittest.Repo) (w Worktree, a, b string) {
	t.Helper()
	w = create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	a = mount(t, e, MountOptions{Worktree: w.ID}).Path
	b = mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(t.TempDir(), "b")}).Path
	return w, a, b
}

func doSync(t *testing.T, e *Engine, dir string, opts SyncOptions) *SyncResult {
	t.Helper()
	res, err := e.Sync(context.Background(), dir, opts)
	if err != nil {
		t.Fatalf("sync %s: %v", dir, err)
	}
	return res
}

func headOf(t *testing.T, e *Engine, wt string) *State {
	t.Helper()
	st, err := e.Head(wt)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// logBatches returns the worktree's complete batches, each as its edits.
func logBatches(t *testing.T, e *Engine, wt string) [][]Edit {
	t.Helper()
	log, err := e.s.WorktreeLog(wt, EditsLog)
	if err != nil {
		t.Fatal(err)
	}
	batches, err := log.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	var out [][]Edit
	for _, b := range batches {
		eds := []Edit{}
		for _, raw := range b.Records {
			var ed Edit
			if err := json.Unmarshal(raw, &ed); err != nil {
				t.Fatal(err)
			}
			eds = append(eds, ed)
		}
		out = append(out, eds)
	}
	return out
}

func allEdits(t *testing.T, e *Engine, wt string) []Edit {
	t.Helper()
	var out []Edit
	for _, b := range logBatches(t, e, wt) {
		out = append(out, b...)
	}
	return out
}

func checkoutAt(t *testing.T, e *Engine, dir string) *Checkout {
	t.Helper()
	_, ref, err := e.FindCheckout(dir)
	if err != nil {
		t.Fatal(err)
	}
	co, err := e.Checkout(ref.ID)
	if err != nil {
		t.Fatal(err)
	}
	return co
}

func write(t *testing.T, dir, p, data string, perm os.FileMode) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(p))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(data), perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(full, perm); err != nil {
		t.Fatal(err)
	}
}

func remove(t *testing.T, dir, p string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(dir, filepath.FromSlash(p))); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, dir, target, p string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(p))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, full); err != nil {
		t.Fatal(err)
	}
}

// wantSynced checks that the checkout at dir holds exactly the worktree's
// head, has no pending sync or leftover slots, and last synced at it.
func wantSynced(t *testing.T, e *Engine, wt, dir string) {
	t.Helper()
	st := headOf(t, e, wt)
	wantTree(t, e, dir, st.Manifest)
	co := checkoutAt(t, e, dir)
	if co.Pending != nil {
		t.Errorf("%s: pending %+v", dir, co.Pending)
	}
	if co.Synced.Seq != st.Seq || !reflect.DeepEqual(co.Synced.Manifest, st.Manifest) {
		t.Errorf("%s: synced at %d, head at %d", dir, co.Synced.Seq, st.Seq)
	}
	for _, d := range []string{displacedDir, rescuedDir} {
		if ents, err := os.ReadDir(filepath.Join(dir, d)); err == nil && len(ents) > 0 {
			t.Errorf("%s: %s holds %v", dir, d, ents)
		}
	}
}

func editSummary(eds []Edit) []string {
	var out []string
	for _, ed := range eds {
		s := ed.Op + " " + ed.Path
		if ed.From != "" {
			s += " from " + ed.From
		}
		out = append(out, s)
	}
	return out
}

func TestSyncRecordsLocalChanges(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, _ := twoCheckouts(t, e, r)
	git(t, a, "config", "user.name", "Pat Person")
	thread := store.NewID(store.PrefixThread)
	if _, _, err := e.Attach(context.Background(), w.ID, thread); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	e.Now = func() time.Time { return now }

	write(t, a, "mod.txt", "two\n", 0o644)
	remove(t, a, "del.txt")
	write(t, a, "new/deep/file.txt", "new\n", 0o644)
	os.Chmod(filepath.Join(a, "exec.sh"), 0o644)
	os.Chmod(filepath.Join(a, "keep.txt"), 0o755)
	remove(t, a, "link")
	symlink(t, a, "mod.txt", "link")
	// A rename: same content, new path.
	if err := os.Rename(filepath.Join(a, "dir/a"), filepath.Join(a, "dir/renamed")); err != nil {
		t.Fatal(err)
	}
	write(t, a, "ignored.log", "not recorded\n", 0o644)

	res := doSync(t, e, a, SyncOptions{})
	if len(res.Batches) != 1 {
		t.Fatalf("batches: %+v", res.Batches)
	}
	eds := res.Batches[0].Edits
	want := []string{"delete del.txt", "rename dir/renamed from dir/a", "write exec.sh", "write keep.txt", "write link", "write mod.txt", "write new/deep/file.txt"}
	if got := editSummary(eds); !slices.Equal(got, want) {
		t.Errorf("edits:\n%q\nwant\n%q", got, want)
	}
	for i, ed := range eds {
		if ed.Seq != int64(i+1) || ed.Batch != res.Batches[0].Batch || !ed.Time.Equal(now) || ed.Origin != OriginSync ||
			ed.Thread != thread || ed.Author != (Author{Kind: AuthorHuman, Name: "Pat Person"}) {
			t.Errorf("edit %d: %+v", i, ed)
		}
	}
	if got := allEdits(t, e, w.ID); !reflect.DeepEqual(editSummary(got), want) {
		t.Errorf("log: %q", editSummary(got))
	}
	st := headOf(t, e, w.ID)
	wantFile(t, e, st.Manifest, "exec.sh", ModeFile, "#!/bin/sh\n")
	wantFile(t, e, st.Manifest, "keep.txt", ModeExecutable, "keep\n")
	wantSymlink(t, e, st.Manifest, "link", "mod.txt")
	wantFile(t, e, st.Manifest, "dir/renamed", ModeFile, "a\n")
	wantAbsent(t, st.Manifest, "dir/a", "del.txt", "ignored.log")
	remove(t, a, "ignored.log")
	wantSynced(t, e, w.ID, a)

	// Attribution: --author, and --agent.
	write(t, a, "mod.txt", "three\n", 0o644)
	res = doSync(t, e, a, SyncOptions{Author: "Someone Else"})
	if got := res.Batches[0].Edits[0].Author; got != (Author{Kind: AuthorHuman, Name: "Someone Else"}) {
		t.Errorf("--author: %+v", got)
	}
	write(t, a, "mod.txt", "four\n", 0o644)
	res = doSync(t, e, filepath.Join(a, "dir"), SyncOptions{Agent: "claude-code"})
	if got := res.Batches[0].Edits[0].Author; got != (Author{Kind: AuthorAgent, Name: "claude-code"}) {
		t.Errorf("--agent: %+v", got)
	}
	if _, err := e.Sync(context.Background(), a, SyncOptions{Agent: "Not Valid"}); err == nil {
		t.Error("synced with a bad agent name")
	}
	if _, err := e.Sync(context.Background(), a, SyncOptions{Agent: "x", Author: "y"}); err == nil {
		t.Error("synced with both an author and an agent")
	}
}

func TestSyncEmptyBatch(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, _ := twoCheckouts(t, e, r)
	res := doSync(t, e, a, SyncOptions{})
	batches := logBatches(t, e, w.ID)
	if len(batches) != 1 || len(batches[0]) != 0 || len(res.Batches) != 1 || res.Batches[0].Edits == nil {
		t.Fatalf("batches: %v; result %+v", batches, res)
	}
	data, _ := os.ReadFile(filepath.Join(e.s.Root(), "worktrees", w.ID, EditsLog))
	if want := fmt.Sprintf(`{"kind":"batch_end","batch":%q,"count":0,"start":0}`+"\n", res.Batches[0].Batch); string(data) != want {
		t.Errorf("log %q, want %q", data, want)
	}
	if res.Seq != 0 || headOf(t, e, w.ID).Seq != 0 {
		t.Errorf("seq %d", res.Seq)
	}
	// IfChanged appends nothing when there's nothing to do.
	res = doSync(t, e, a, SyncOptions{IfChanged: true})
	if !res.UpToDate || len(res.Batches) != 0 || len(logBatches(t, e, w.ID)) != 1 {
		t.Errorf("IfChanged: %+v", res)
	}
	write(t, a, "mod.txt", "x\n", 0o644)
	if res := doSync(t, e, a, SyncOptions{IfChanged: true}); res.UpToDate || len(res.Batches) != 1 {
		t.Errorf("IfChanged with a change: %+v", res)
	}
}

func TestSyncTwoCheckoutsConverge(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)

	// Every kind of change in A, then B catches up.
	write(t, a, "mod.txt", "changed in a\n", 0o644)
	remove(t, a, "del.txt")
	remove(t, a, "dir") // a folder emptied: B's goes too
	write(t, a, "new/deep/f.txt", "f\n", 0o755)
	remove(t, a, "link")
	write(t, a, "link", "a file now\n", 0o644) // symlink → file
	remove(t, a, "keep.txt")
	symlink(t, a, "mod.txt", "keep.txt") // file → symlink
	os.Chmod(filepath.Join(a, "exec.sh"), 0o644)
	doSync(t, e, a, SyncOptions{})
	// An ignored file in a folder B must remove: the folder stays.
	write(t, b, "dir/sub/x.log", "ignored\n", 0o644)
	res := doSync(t, e, b, SyncOptions{})
	if len(res.Batches) != 1 || len(res.Batches[0].Edits) != 0 {
		t.Errorf("B recorded %v", editSummary(res.Batches[0].Edits))
	}
	if data, err := os.ReadFile(filepath.Join(b, "dir/sub/x.log")); err != nil || string(data) != "ignored\n" {
		t.Errorf("ignored file: %q %v", data, err)
	}
	remove(t, b, "dir")
	wantSynced(t, e, w.ID, a)
	wantSynced(t, e, w.ID, b)
	if st, _ := os.Lstat(filepath.Join(b, "new/deep/f.txt")); st == nil || st.Mode().Perm()&0o100 == 0 {
		t.Errorf("f.txt in B: %v", st)
	}

	// Back the other way: file → folder and folder → file.
	remove(t, b, "mod.txt")
	write(t, b, "mod.txt/inside", "in a folder\n", 0o644)
	remove(t, b, "new")
	write(t, b, "new", "a file where a folder was\n", 0o644)
	if err := os.Rename(filepath.Join(b, "exec.sh"), filepath.Join(b, "moved.sh")); err != nil {
		t.Fatal(err)
	}
	doSync(t, e, b, SyncOptions{})
	doSync(t, e, a, SyncOptions{})
	wantSynced(t, e, w.ID, a)
	wantSynced(t, e, w.ID, b)
	st := headOf(t, e, w.ID)
	wantFile(t, e, st.Manifest, "mod.txt/inside", ModeFile, "in a folder\n")
	wantFile(t, e, st.Manifest, "new", ModeFile, "a file where a folder was\n")
	wantFile(t, e, st.Manifest, "moved.sh", ModeFile, "#!/bin/sh\n")

	// Syncing again changes nothing and records nothing.
	before := len(allEdits(t, e, w.ID))
	doSync(t, e, a, SyncOptions{})
	doSync(t, e, b, SyncOptions{})
	if n := len(allEdits(t, e, w.ID)); n != before {
		t.Errorf("idle syncs recorded %d edits", n-before)
	}
}

func TestSyncBothSidesRefused(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	write(t, a, "mod.txt", "from a\n", 0o644)
	write(t, a, "same.txt", "same\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	write(t, b, "mod.txt", "from b\n", 0o644)
	write(t, b, "same.txt", "same\n", 0o644) // the same change: fine
	write(t, b, "other.txt", "b only\n", 0o644)
	logBefore := allEdits(t, e, w.ID)
	recBefore := checkoutAt(t, e, b)
	diskBefore := fullListing(t, b)
	_, err := e.Sync(context.Background(), b, SyncOptions{})
	var both *BothChangedError
	if !errors.As(err, &both) || !errors.Is(err, ErrBothChanged) || !slices.Equal(both.Paths, []string{"mod.txt"}) {
		t.Fatalf("sync: %v", err)
	}
	if !strings.Contains(err.Error(), "mod.txt") || !strings.Contains(err.Error(), "nothing was recorded or written") {
		t.Errorf("message: %v", err)
	}
	if got := allEdits(t, e, w.ID); !reflect.DeepEqual(got, logBefore) {
		t.Errorf("log changed: %q", editSummary(got))
	}
	if rec := checkoutAt(t, e, b); !reflect.DeepEqual(rec, recBefore) {
		t.Errorf("record changed")
	}
	if got := fullListing(t, b); !reflect.DeepEqual(got, diskBefore) {
		t.Errorf("disk changed")
	}
	// Settle it by taking the worktree's side: then it syncs.
	write(t, b, "mod.txt", "from a\n", 0o644)
	res := doSync(t, e, b, SyncOptions{})
	if got := editSummary(res.Batches[0].Edits); !slices.Equal(got, []string{"write other.txt"}) {
		t.Errorf("edits: %q", got)
	}
	wantSynced(t, e, w.ID, b)

	// A local change where the worktree deleted the path.
	remove(t, a, "keep.txt")
	doSync(t, e, a, SyncOptions{})
	write(t, b, "keep.txt", "edited\n", 0o644)
	if _, err := e.Sync(context.Background(), b, SyncOptions{}); !errors.Is(err, ErrBothChanged) {
		t.Errorf("modify/delete: %v", err)
	}
}

func TestSyncFolderBecomingFile(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	// In A, folder dir becomes a file.
	remove(t, a, "dir")
	write(t, a, "dir", "now a file\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	// B's dir holds an ignored file, which the worktree doesn't have:
	// the folder can't become a file without a type conflict.
	write(t, b, "dir/sub/x.log", "ignored\n", 0o644)
	diskBefore := fullListing(t, b)
	_, err := e.Sync(context.Background(), b, SyncOptions{})
	if !errors.Is(err, ErrCantMerge) || !strings.Contains(err.Error(), "dir/sub/x.log") {
		t.Fatalf("sync: %v", err)
	}
	if got := fullListing(t, b); !reflect.DeepEqual(got, diskBefore) {
		t.Errorf("disk changed")
	}
	remove(t, b, "dir/sub/x.log")
	doSync(t, e, b, SyncOptions{})
	wantSynced(t, e, w.ID, b)

	// A file on disk where the worktree needs a folder.
	write(t, a, "blocked/inner.txt", "x\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	write(t, b, "blocked", "ignored file in the way\n", 0o644)
	write(t, b, ".git/info/exclude", "blocked\n", 0o644)
	if _, err := e.Sync(context.Background(), b, SyncOptions{}); !errors.Is(err, ErrCantMerge) || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("synced over a file in the way: %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(b, "blocked")); string(data) != "ignored file in the way\n" {
		t.Errorf("blocked: %q", data)
	}
}

func TestSyncRacyGit(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, _ := twoCheckouts(t, e, r)
	write(t, a, "mod.txt", "1234\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	co := checkoutAt(t, e, a)
	if co.Stat == nil || co.Stat.Files["mod.txt"].Hash == "" {
		t.Fatalf("stat cache: %+v", co.Stat)
	}
	other, err := e.s.PutBlob([]byte("abcd\n"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Lstat(filepath.Join(a, "mod.txt"))
	if err != nil {
		t.Fatal(err)
	}
	fst := fileStatOf(st)
	// The cache vouches for other contents with the file's very stat,
	// as if it had changed without its stat changing. Synced well after
	// the file's times, the cache is trusted: the file isn't read.
	setCache := func(start time.Time) {
		co := checkoutAt(t, e, a)
		f := fst
		f.Hash = other
		co.Stat = &StatCache{Start: start, Files: map[string]FileStat{"mod.txt": f}}
		if err := e.saveCheckout(co); err != nil {
			t.Fatal(err)
		}
	}
	setCache(st.ModTime().Add(time.Hour))
	if loc := statusLocal(t, e, a); !slices.Equal(loc, []string{"modified mod.txt"}) {
		t.Errorf("a trusted cache wasn't used: %v", loc)
	}
	// Racy: the sync that cached it started no later than the file's
	// times (less the margin), so it is read again, and is unchanged.
	for _, start := range []time.Time{st.ModTime(), st.ModTime().Add(RacyMargin - time.Millisecond), st.ModTime().Add(-time.Second)} {
		setCache(start)
		if loc := statusLocal(t, e, a); len(loc) != 0 {
			t.Errorf("start %v: racy file not reread: %v", start.Sub(st.ModTime()), loc)
		}
	}
	res := doSync(t, e, a, SyncOptions{})
	if n := len(res.Batches[0].Edits); n != 0 {
		t.Errorf("recorded %d edits", n)
	}
	wantSynced(t, e, w.ID, a)

	// Any change to the stat misses the cache.
	setCache(st.ModTime().Add(time.Hour))
	os.Chmod(filepath.Join(a, "mod.txt"), 0o600)
	if loc := statusLocal(t, e, a); len(loc) != 0 {
		t.Errorf("after chmod: %v", loc)
	}
	if !racy(FileStat{Mtime: 10}, time.Unix(0, 10).Add(RacyMargin)) || racy(FileStat{Mtime: 9, Ctime: 9}, time.Unix(0, 10).Add(RacyMargin)) {
		t.Error("racy boundary")
	}
}

func statusLocal(t *testing.T, e *Engine, dir string) []string {
	t.Helper()
	st, err := e.Status(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range st.Local {
		out = append(out, c.Kind+" "+c.Path)
	}
	return out
}

func TestSyncSizeLimitAndInclude(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	big := strings.Repeat("x", MaxUntrackedSize+1)
	write(t, a, "big.bin", big, 0o644)
	write(t, a, "limit.bin", big[:MaxUntrackedSize], 0o644) // exactly 10 MiB: recorded
	write(t, a, "build/out.o", "object\n", 0o644)
	write(t, a, "build/lib/x.o", "x\n", 0o644)
	write(t, a, "app.log", "log\n", 0o644)
	res := doSync(t, e, a, SyncOptions{})
	if got := editSummary(res.Batches[0].Edits); !slices.Equal(got, []string{"write limit.bin"}) {
		t.Errorf("edits: %q", got)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "big.bin") || !strings.Contains(res.Warnings[0], "pair-tree add") {
		t.Errorf("warnings: %q", res.Warnings)
	}

	ctx := context.Background()
	if _, err := e.Include(ctx, a, []string{"app.log"}, false); !errors.Is(err, ErrIgnored) {
		t.Errorf("ignored without force: %v", err)
	}
	if _, err := e.Include(ctx, a, []string{"missing"}, true); err == nil {
		t.Error("included a missing path")
	}
	if _, err := e.Include(ctx, a, []string{".pairtree/worktrees"}, true); err == nil {
		t.Error("included a generated folder")
	}
	inc, err := e.Include(ctx, a, []string{"big.bin"}, false) // not ignored: no force needed
	if err != nil || !slices.Equal(inc.Added, []string{"big.bin"}) {
		t.Fatalf("include big.bin: %+v %v", inc, err)
	}
	if _, err := e.Include(ctx, filepath.Join(a, "dir"), []string{"build", "app.log"}, true); err != nil {
		t.Fatal(err)
	}
	inc, err = e.Include(ctx, a, []string{"app.log"}, true)
	if err != nil || len(inc.Added) != 0 || !slices.Equal(inc.Already, []string{"app.log"}) {
		t.Errorf("again: %+v %v", inc, err)
	}
	wt, _ := e.Worktree(w.ID)
	if !slices.Equal(wt.Included, []string{"app.log", "big.bin", "build"}) {
		t.Errorf("included: %q", wt.Included)
	}
	res = doSync(t, e, a, SyncOptions{})
	if got := editSummary(res.Batches[0].Edits); !slices.Equal(got, []string{"write app.log", "write big.bin", "write build/lib/x.o", "write build/out.o"}) {
		t.Errorf("edits: %q", got)
	}
	// The other checkout gets them, ignored or not.
	doSync(t, e, b, SyncOptions{})
	for p, want := range map[string]string{"app.log": "log\n", "build/out.o": "object\n"} {
		if data, _ := os.ReadFile(filepath.Join(b, p)); string(data) != want {
			t.Errorf("%s in B: %q", p, data)
		}
	}
	// A recorded file stays recorded when it grows past the limit, and
	// a new file in an included folder is recorded.
	write(t, a, "limit.bin", big, 0o644)
	write(t, a, "build/new.o", "new\n", 0o644)
	res = doSync(t, e, a, SyncOptions{})
	if got := editSummary(res.Batches[0].Edits); !slices.Equal(got, []string{"write build/new.o", "write limit.bin"}) {
		t.Errorf("edits: %q", got)
	}
}

func TestSyncAdoptedCheckout(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	r.Write(".pairtree/settings.json", `{"adopt": true}`+"\n", 0o644)
	r.Write(".pairtree/linked", ".env\n", 0o644)
	r.Commit("pairtree settings")
	// What earlier versions wrote: the whole folder excluded.
	r.Write(".git/info/exclude", "# local\n/.pairtree/\n*.tmp\n", 0o644)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	// A managed checkout inside the project: never recorded.
	mount(t, e, MountOptions{Worktree: w.ID})
	git(t, r.Dir, "config", "user.name", "Pat Person")
	// The folder differs from the worktree before it is adopted.
	r.Write("mod.txt", "changed before adopting\n", 0o644)
	r.Write(".pairtree/prepare", "#!/bin/sh\n", 0o755)
	before := fullListing(t, r.Dir)
	res := mount(t, e, MountOptions{Worktree: w.ID, Dir: r.Dir, Existing: true})
	if got := fullListing(t, r.Dir); !reflect.DeepEqual(got, before) {
		t.Error("adopting wrote to the folder")
	}
	write(t, r.Dir, ".pairtree/settings.json", `{"adopt": false}`+"\n", 0o644)
	write(t, r.Dir, ".pairtree/displaced/b_x/1", "not a project file\n", 0o644)
	write(t, r.Dir, ".pairtree/conflicts/x~theirs", "not a project file\n", 0o644)

	sres, err := e.Sync(ctx, filepath.Join(r.Dir, "dir"), SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if sres.Checkout != res.ID {
		t.Errorf("synced %s, not the adopted %s", sres.Checkout, res.ID)
	}
	eds := sres.Batches[0].Edits
	if got := editSummary(eds); !slices.Equal(got, []string{"write .pairtree/prepare", "write .pairtree/settings.json", "write mod.txt"}) {
		t.Errorf("edits: %q", got)
	}
	if eds[0].Author != (Author{Kind: AuthorHuman, Name: "Pat Person"}) {
		t.Errorf("author: %+v", eds[0].Author)
	}
	data, _ := os.ReadFile(r.Path(".git/info/exclude"))
	if want := "# local\n" + strings.Join(ExcludeLines, "\n") + "\n*.tmp\n"; string(data) != want {
		t.Errorf("exclude:\n%s\nwant\n%s", data, want)
	}
	// Git shows the project files in .pairtree/, and none of the
	// generated folders.
	if st := r.Git("status", "--porcelain", "--untracked-files=all"); !strings.Contains(st, "?? .pairtree/prepare") ||
		!strings.Contains(st, "M .pairtree/settings.json") || strings.Contains(st, "displaced") ||
		strings.Contains(st, "worktrees") || strings.Contains(st, "conflicts") {
		t.Errorf("git status:\n%s", st)
	}
	st := headOf(t, e, w.ID)
	wantFile(t, e, st.Manifest, ".pairtree/prepare", ModeExecutable, "#!/bin/sh\n")
	wantAbsent(t, st.Manifest, ".pairtree/displaced/b_x/1", ".pairtree/conflicts/x~theirs")
	for p := range st.Manifest {
		if strings.HasPrefix(p, ".pairtree/worktrees/") {
			t.Errorf("recorded %s", p)
		}
	}
	// The generated folders are left alone.
	if _, err := os.Stat(r.Path(".pairtree/conflicts/x~theirs")); err != nil {
		t.Errorf("conflicts folder: %v", err)
	}
}

func TestSyncSaveRacesDisplacement(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	write(t, a, "mod.txt", "from a\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	// Just before B's writeback displaces mod.txt, someone saves it.
	e.step = func(name string) error {
		if name == "displace" {
			write(t, b, "mod.txt", "saved during the sync\n", 0o644)
			e.step = nil
		}
		return nil
	}
	res := doSync(t, e, b, SyncOptions{Author: "Saver"})
	if len(res.Batches) != 2 || !slices.Equal(res.Batches[0].Rescued, []string{"mod.txt"}) {
		t.Fatalf("result: %+v", res)
	}
	if got := editSummary(res.Batches[1].Edits); !slices.Equal(got, []string{"write mod.txt"}) {
		t.Errorf("follow-up edits: %q", got)
	}
	if got := res.Batches[1].Edits[0]; got.Author.Name != "Saver" || blob(t, e, *got.Before) != "from a\n" || blob(t, e, *got.After) != "saved during the sync\n" {
		t.Errorf("follow-up edit: %+v", got)
	}
	if data, _ := os.ReadFile(filepath.Join(b, "mod.txt")); string(data) != "saved during the sync\n" {
		t.Errorf("mod.txt: %q", data)
	}
	wantSynced(t, e, w.ID, b)
	doSync(t, e, a, SyncOptions{})
	wantSynced(t, e, w.ID, a)
}

func TestSyncSaveRacesInstall(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	write(t, a, "mod.txt", "from a\n", 0o644)
	write(t, a, "created.txt", "from a\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	// After mod.txt is displaced, before its install, a save recreates
	// it: the save wins. A save creates created.txt before its install.
	saved := map[string]bool{}
	e.step = func(name string) error {
		if name != "install" {
			return nil
		}
		for _, p := range []string{"created.txt", "mod.txt"} {
			if !saved[p] {
				saved[p] = true
				write(t, b, p, "saved by "+p+"\n", 0o644)
				return nil
			}
		}
		return nil
	}
	res := doSync(t, e, b, SyncOptions{})
	e.step = nil
	if !slices.Equal(res.Batches[0].Kept, []string{"created.txt", "mod.txt"}) || len(res.Batches[0].Rescued) != 0 {
		t.Fatalf("result: %+v", res.Batches[0])
	}
	for _, p := range []string{"created.txt", "mod.txt"} {
		if data, _ := os.ReadFile(filepath.Join(b, p)); string(data) != "saved by "+p+"\n" {
			t.Errorf("%s: %q", p, data)
		}
	}
	// The next sync records the saves.
	res = doSync(t, e, b, SyncOptions{})
	if got := editSummary(res.Batches[0].Edits); !slices.Equal(got, []string{"write created.txt", "write mod.txt"}) {
		t.Errorf("edits: %q", got)
	}
	wantSynced(t, e, w.ID, b)
	doSync(t, e, a, SyncOptions{})
	wantSynced(t, e, w.ID, a)
}

func TestSyncNeverFollowsLinks(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	outside := t.TempDir()
	write(t, a, "dir/sub/new", "new\n", 0o644)
	write(t, a, "dir/sub/b", "changed\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	// While B's writeback runs, dir/sub is swapped for a link to a folder
	// outside the checkout: nothing is written or moved through it.
	e.step = func(name string) error {
		if name == "displace" {
			if err := os.Rename(filepath.Join(b, "dir/sub"), filepath.Join(outside, "sub")); err != nil {
				return err
			}
			symlink(t, b, filepath.Join(outside, "sub"), "dir/sub")
			e.step = nil
		}
		return nil
	}
	res := doSync(t, e, b, SyncOptions{})
	if ents, _ := os.ReadDir(filepath.Join(outside, "sub")); len(ents) != 1 || ents[0].Name() != "b" {
		t.Errorf("outside: %v", ents)
	}
	if data, _ := os.ReadFile(filepath.Join(outside, "sub/b")); string(data) != "b\n" {
		t.Errorf("sub/b outside: %q", data)
	}
	if !slices.Equal(res.Batches[0].Kept, []string{"dir/sub/b", "dir/sub/new"}) {
		t.Errorf("kept %q", res.Batches[0].Kept)
	}
	// The next sync records the link, and the paths below it as gone.
	res = doSync(t, e, b, SyncOptions{})
	if got := editSummary(res.Batches[0].Edits); !slices.Equal(got, []string{"write dir/sub", "delete dir/sub/b", "delete dir/sub/new"}) {
		t.Errorf("next sync: %q", got)
	}
	if ents, _ := os.ReadDir(filepath.Join(outside, "sub")); len(ents) != 1 {
		t.Errorf("outside: %v", ents)
	}
	wantSynced(t, e, w.ID, b)
	doSync(t, e, a, SyncOptions{})
	wantSynced(t, e, w.ID, a)
}

func TestSyncRefusesPairtreeLink(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	write(t, a, "mod.txt", "x\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	outside := t.TempDir()
	symlink(t, b, outside, ".pairtree")
	_, err := e.Sync(context.Background(), b, SyncOptions{})
	if err == nil || !strings.Contains(err.Error(), "Pairtree keeps") {
		t.Fatalf("sync: %v", err)
	}
	if co := checkoutAt(t, e, b); co.Pending != nil {
		t.Error("pending saved")
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 0 {
		t.Errorf("wrote through the link: %v", ents)
	}
	remove(t, b, ".pairtree")
	doSync(t, e, b, SyncOptions{})
	wantSynced(t, e, w.ID, b)
}

func TestSyncNeedsLocks(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, _ := twoCheckouts(t, e, r)
	co := checkoutAt(t, e, a)
	thread := store.NewID(store.PrefixThread)
	if _, _, err := e.Attach(context.Background(), w.ID, thread); err != nil {
		t.Fatal(err)
	}
	keys, err := e.SyncLocks(w.ID, co.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := []store.LockKey{store.CheckoutLock(co.ID), store.WorktreeLock(w.ID), store.ThreadLock(thread)}
	if !reflect.DeepEqual(keys, want) {
		t.Errorf("locks %v", keys)
	}
	held, err := e.s.Lock(context.Background(), keys[:2]...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.SyncHeld(context.Background(), held, co.ID, SyncOptions{}); !errors.Is(err, store.ErrLockNotHeld) {
		t.Errorf("without the thread's lock: %v", err)
	}
	held.Release()
	// A sync waits for a lock held elsewhere.
	held, err = e.s.Lock(context.Background(), store.ThreadLock(thread))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := e.Sync(ctx, a, SyncOptions{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("while the thread was locked: %v", err)
	}
	held.Release()
	res := doSync(t, e, a, SyncOptions{})
	if res.Thread != thread {
		t.Errorf("thread %q", res.Thread)
	}
}

func TestSyncCanceledBeforeTransaction(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, _ := twoCheckouts(t, e, r)
	write(t, a, "mod.txt", "x\n", 0o644)
	ctx, cancel := context.WithCancel(context.Background())
	// Canceled while planning: nothing is saved.
	e.step = func(name string) error {
		if name == "pending" {
			cancel()
		}
		return nil
	}
	if _, err := e.Sync(ctx, a, SyncOptions{}); err != nil {
		// The step runs after the last check; the transaction carries on.
		t.Fatalf("sync: %v", err)
	}
	e.step = nil
	wantSynced(t, e, w.ID, a)
	cancel()
	write(t, a, "mod.txt", "y\n", 0o644)
	if _, err := e.Sync(ctx, a, SyncOptions{}); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: %v", err)
	}
	if co := checkoutAt(t, e, a); co.Pending != nil {
		t.Error("pending saved")
	}
}

func TestFindCheckout(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, _ := twoCheckouts(t, e, r)
	for _, dir := range []string{a, filepath.Join(a, "dir", "sub")} {
		gw, ref, err := e.FindCheckout(dir)
		if err != nil || gw.ID != w.ID || ref.Path != a {
			t.Errorf("%s: %v %v %v", dir, gw, ref, err)
		}
	}
	// The project folder isn't a checkout; the managed one in it is
	// found from inside.
	if _, _, err := e.FindCheckout(r.Dir); !errors.Is(err, ErrNotFound) {
		t.Errorf("project: %v", err)
	}
}

func TestSyncStatus(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	write(t, a, "mod.txt", "x\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	write(t, b, "new.txt", "n\n", 0o644)
	remove(t, b, "del.txt")
	st, err := e.Status(context.Background(), b)
	if err != nil {
		t.Fatal(err)
	}
	if st.Worktree != w.ID || st.SyncedSeq != 0 || st.HeadSeq != 1 || st.Pending != nil {
		t.Errorf("status: %+v", st)
	}
	var local, remote []string
	for _, c := range st.Local {
		local = append(local, c.Kind+" "+c.Path)
	}
	for _, c := range st.Remote {
		remote = append(remote, c.Kind+" "+c.Path)
	}
	if !slices.Equal(local, []string{"deleted del.txt", "added new.txt"}) || !slices.Equal(remote, []string{"modified mod.txt"}) {
		t.Errorf("local %q, remote %q", local, remote)
	}
	// Status writes nothing.
	if co := checkoutAt(t, e, b); co.Stat != nil {
		t.Error("status saved a stat cache")
	}
}

func TestEnsureExcludedRewritesBroadLine(t *testing.T) {
	gittest.Setup(t)
	ctx := context.Background()
	r := gittest.Init(t)
	repo, err := gitx.Open(ctx, r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	r.Write(".git/info/exclude", "a\n/.pairtree  \nb", 0o600)
	if changed, err := EnsureExcluded(ctx, repo); err != nil || !changed {
		t.Fatalf("%v %v", changed, err)
	}
	data, _ := os.ReadFile(r.Path(".git/info/exclude"))
	if want := "a\n" + strings.Join(ExcludeLines, "\n") + "\nb\n"; string(data) != want {
		t.Errorf("exclude %q, want %q", data, want)
	}
	if st, _ := os.Stat(r.Path(".git/info/exclude")); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
	if changed, _ := EnsureExcluded(ctx, repo); changed {
		t.Error("changed again")
	}
	// Only some lines there: the others are added.
	r.Write(".git/info/exclude", ExcludeLines[0]+"\n", 0o644)
	EnsureExcluded(ctx, repo)
	data, _ = os.ReadFile(r.Path(".git/info/exclude"))
	if want := strings.Join(ExcludeLines, "\n") + "\n"; string(data) != want {
		t.Errorf("exclude %q", data)
	}
	for _, p := range []string{".pairtree/worktrees/x", ".PairTree/Rescued/b/1/data", ".pairtree/staging/co"} {
		if !IsGenerated(p) {
			t.Errorf("%s not generated", p)
		}
	}
	for _, p := range []string{".pairtree/settings.json", ".pairtree/prepare", ".pairtree", "x/.pairtree/worktrees/y", ".pairtree/worktreesx/y"} {
		if IsGenerated(p) {
			t.Errorf("%s generated", p)
		}
	}
}
