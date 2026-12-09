package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/store"
)

// A sync that recorded a rescued save, interrupted before it deleted the
// rescue slot, never records that save again, even when the file has
// changed since.
func TestSyncConsumedRescueNotReread(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	write(t, a, "mod.txt", "from a\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	cleans := 0
	e.step = func(name string) error {
		switch {
		case name == "displace" && cleans == 0:
			write(t, b, "mod.txt", "intermediate\n", 0o644)
		case name == "clean":
			cleans++
			if cleans == 1 {
				// After the first batch: a newer save.
				write(t, b, "mod.txt", "final\n", 0o644)
			} else {
				// The follow-up recorded the rescue: stop before the
				// slot goes.
				return errCrash
			}
		}
		return nil
	}
	_, err := e.Sync(context.Background(), b, SyncOptions{})
	e.step = nil
	if !errors.Is(err, errCrash) {
		t.Fatalf("sync: %v (%d cleans)", err, cleans)
	}
	co := checkoutAt(t, e, b)
	if co.Cleanup == nil || len(co.Cleanup.Rescued) != 1 {
		t.Fatalf("cleanup: %+v", co.Cleanup)
	}
	if st, err := e.Status(context.Background(), b); err != nil || len(st.Rescued) != 0 || len(st.Local) != 0 {
		t.Errorf("status: %+v %v", st, err)
	}
	doSync(t, e, b, SyncOptions{})
	var got []string
	for _, ed := range allEdits(t, e, w.ID) {
		if ed.Path == "mod.txt" && ed.After != nil {
			got = append(got, blob(t, e, *ed.After))
		}
	}
	if want := []string{"from a\n", "intermediate\n", "final\n"}; !slices.Equal(got, want) {
		t.Errorf("mod.txt went through %q, want %q", got, want)
	}
	if co := checkoutAt(t, e, b); co.Cleanup != nil && len(co.Cleanup.Rescued) != 0 {
		t.Errorf("cleanup left: %+v", co.Cleanup)
	}
	wantSynced(t, e, w.ID, b)
}

// Sync deletes only the slots it listed: anything else in Pairtree's
// generated folders stays, and a commit's files there aren't recorded.
func TestSyncCleansOnlyItsOwnSlots(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	r.Write(".pairtree/displaced/tracked.txt", "tracked\n", 0o644)
	r.Write(".pairtree/prepare", "#!/bin/sh\n", 0o755)
	r.Commit("reserved")
	w, a, b := twoCheckouts(t, e, r)
	st := headOf(t, e, w.ID)
	if _, ok := st.Manifest[".pairtree/displaced/tracked.txt"]; ok {
		t.Error("recorded a file in a generated folder")
	}
	if _, ok := st.Manifest[".pairtree/prepare"]; !ok {
		t.Error(".pairtree/prepare not recorded")
	}
	write(t, b, ".pairtree/displaced/mine.txt", "mine\n", 0o644)
	write(t, b, ".pairtree/rescued/x/1/data", "not a slot of ours\n", 0o644)
	write(t, a, "mod.txt", "from a\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	doSync(t, e, b, SyncOptions{})
	doSync(t, e, b, SyncOptions{})
	for _, p := range []string{".pairtree/displaced/mine.txt", ".pairtree/rescued/x/1/data"} {
		if _, err := os.Lstat(filepath.Join(b, p)); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	if data, _ := os.ReadFile(filepath.Join(b, "mod.txt")); string(data) != "from a\n" {
		t.Errorf("mod.txt: %q", data)
	}
}

// Each writeback operation opens its folders afresh: a folder moved out
// of the checkout, and a link put in its place, after an earlier
// operation used it, is never written through.
func TestSyncFolderSwappedBetweenOps(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	r.Write("dir/sub/c", "c\n", 0o644)
	r.Commit("c")
	_, a, b := twoCheckouts(t, e, r)
	write(t, a, "dir/sub/b", "b from a\n", 0o644)
	write(t, a, "dir/sub/c", "c from a\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	outside := filepath.Join(t.TempDir(), "moved")
	checks := 0
	e.step = func(name string) error {
		if name == "check" {
			checks++
			if checks == 1 {
				// After the first op: swap dir/sub for a link.
				if err := os.Rename(filepath.Join(b, "dir", "sub"), outside); err != nil {
					t.Fatal(err)
				}
				symlink(t, b, outside, "dir/sub")
			}
		}
		return nil
	}
	_, err := e.Sync(context.Background(), b, SyncOptions{})
	e.step = nil
	if err != nil {
		t.Logf("sync: %v", err)
	}
	// The first op (dir/sub/b) ran before the swap; the second must not
	// reach the moved folder.
	data := map[string]string{}
	for _, n := range []string{"b", "c"} {
		d, _ := os.ReadFile(filepath.Join(outside, n))
		data[n] = string(d)
	}
	if data["b"] != "b from a\n" || data["c"] != "c\n" {
		t.Errorf("the moved folder holds %q", data)
	}
	if _, err := os.Lstat(filepath.Join(b, "dir", "sub")); err != nil {
		t.Error(err)
	}
}

// A file or link named .pairtree from another checkout is refused before
// anything is published.
func TestSyncRefusesRemotePairtreeFile(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	before := headOf(t, e, w.ID).Seq
	write(t, a, ".pairtree", "a file\n", 0o644)
	if _, err := e.Sync(context.Background(), a, SyncOptions{}); !errors.Is(err, ErrCantSync) {
		t.Fatalf("sync: %v", err)
	}
	if got := headOf(t, e, w.ID).Seq; got != before {
		t.Errorf("published: seq %d, was %d", got, before)
	}
	if co := checkoutAt(t, e, a); co.Pending != nil {
		t.Error("pending saved")
	}
	remove(t, a, ".pairtree")
	doSync(t, e, a, SyncOptions{})
	doSync(t, e, b, SyncOptions{})
	wantSynced(t, e, w.ID, b)
}

// Nothing below a nested Git repository is recorded, even when an
// included folder holds it, and nothing is written below one.
func TestSyncLeavesNestedRepositories(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	nested := gittest.Init(t)
	nested.Write("inner.txt", "inner\n", 0o644)
	nested.Commit("inner")
	if err := os.MkdirAll(filepath.Join(a, "vendor"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(nested.Dir, filepath.Join(a, "vendor", "nested")); err != nil {
		t.Fatal(err)
	}
	write(t, a, "vendor/own.txt", "own\n", 0o644)
	if _, err := e.Include(context.Background(), a, []string{"vendor"}, true); err != nil {
		t.Fatal(err)
	}
	doSync(t, e, a, SyncOptions{})
	for p := range headOf(t, e, w.ID).Manifest {
		if strings.HasPrefix(p, "vendor/nested") {
			t.Errorf("recorded %s", p)
		}
	}
	// B has a nested repository where A records a file.
	nested2 := gittest.Init(t)
	nested2.Write("x", "x\n", 0o644)
	nested2.Commit("x")
	if err := os.Rename(nested2.Dir, filepath.Join(b, "dir", "sub", "repo")); err != nil {
		t.Fatal(err)
	}
	write(t, a, "dir/sub/repo/f", "from a\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	if _, err := e.Sync(context.Background(), b, SyncOptions{}); !errors.Is(err, ErrCantSync) {
		t.Errorf("sync b: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(b, "dir", "sub", "repo", "f")); err == nil {
		t.Error("wrote into the nested repository")
	}
}

// Status writes nothing to the store, not even the head cache.
func TestStatusWritesNothing(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, _ := twoCheckouts(t, e, r)
	write(t, a, "mod.txt", "from a\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	headPath, err := e.worktreePath(w.ID, HeadFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(headPath); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Status(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(headPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("status wrote %s: %v", headPath, err)
	}
}

func TestLogSyncNeedsLock(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, _, _ := twoCheckouts(t, e, r)
	log, err := e.s.WorktreeLog(w.ID, EditsLog)
	if err != nil {
		t.Fatal(err)
	}
	held, err := e.s.Lock(context.Background(), store.CheckoutLock("co_x"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	if err := log.Sync(held); !errors.Is(err, store.ErrLockNotHeld) {
		t.Errorf("sync without the lock: %v", err)
	}
}

// A recovery that finds From at the path, with the slot empty because a
// racing save was rescued from it, knows the displacement ran: From is
// the person's, written since, and stays.
func TestSyncRecoveryKeepsRevertAfterRescue(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	write(t, a, "mod.txt", "from a\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	raced := false
	e.step = func(name string) error {
		switch {
		case name == "displace" && !raced:
			raced = true
			write(t, b, "mod.txt", "racing\n", 0o644)
		case name == "fsync":
			return errCrash
		}
		return nil
	}
	if _, err := e.Sync(context.Background(), b, SyncOptions{}); !errors.Is(err, errCrash) {
		t.Fatalf("sync: %v", err)
	}
	e.step = nil
	// After the crash, the person writes the old content back.
	write(t, b, "mod.txt", "one\n", 0o644)
	doSync(t, e, b, SyncOptions{})
	if data, _ := os.ReadFile(filepath.Join(b, "mod.txt")); string(data) != "one\n" {
		t.Errorf("mod.txt: %q", data)
	}
	wantFile(t, e, headOf(t, e, w.ID).Manifest, "mod.txt", ModeFile, "one\n")
	var got []string
	for _, ed := range allEdits(t, e, w.ID) {
		if ed.Path == "mod.txt" && ed.After != nil {
			got = append(got, blob(t, e, *ed.After))
		}
	}
	if want := []string{"from a\n", "racing\n", "one\n"}; !slices.Equal(got, want) {
		t.Errorf("mod.txt went through %q, want %q", got, want)
	}
	wantSynced(t, e, w.ID, b)
}

// install opens its folders afresh: a folder swapped for a link between
// the displacement and the install is never written through.
func TestSyncFolderSwappedBeforeInstall(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	_, a, b := twoCheckouts(t, e, r)
	write(t, a, "dir/sub/b", "b from a\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	outside := filepath.Join(t.TempDir(), "moved")
	e.step = func(name string) error {
		if name == "install" {
			e.step = nil
			if err := os.Rename(filepath.Join(b, "dir", "sub"), outside); err != nil {
				t.Fatal(err)
			}
			symlink(t, b, outside, "dir/sub")
		}
		return nil
	}
	res, err := e.Sync(context.Background(), b, SyncOptions{})
	e.step = nil
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "b")); err == nil {
		t.Error("installed into the moved folder")
	}
	if !slices.Contains(res.Batches[0].Kept, "dir/sub/b") {
		t.Errorf("kept: %v", res.Batches[0].Kept)
	}
}

// Nothing below a nested repository in an ignored, included folder is
// recorded or written.
func TestSyncNestedRepositoryInIgnoredFolder(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	_, a, b := twoCheckouts(t, e, r)
	write(t, a, "build/own.txt", "own\n", 0o644)
	if _, err := e.Include(context.Background(), a, []string{"build"}, true); err != nil {
		t.Fatal(err)
	}
	nested := gittest.Init(t)
	nested.Write("inner.txt", "inner\n", 0o644)
	nested.Commit("inner")
	if err := os.Rename(nested.Dir, filepath.Join(a, "build", "nested")); err != nil {
		t.Fatal(err)
	}
	res := doSync(t, e, a, SyncOptions{})
	if got := editSummary(res.Batches[0].Edits); !slices.Equal(got, []string{"write build/own.txt"}) {
		t.Errorf("edits: %q", got)
	}
	// In B, a nested repository sits where A then records a file.
	nested2 := gittest.Init(t)
	nested2.Write("x", "x\n", 0o644)
	nested2.Commit("x")
	write(t, b, "build/.keep", "", 0o644)
	if err := os.Rename(nested2.Dir, filepath.Join(b, "build", "repo")); err != nil {
		t.Fatal(err)
	}
	write(t, a, "build/repo/f", "from a\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	if _, err := e.Sync(context.Background(), b, SyncOptions{}); !errors.Is(err, ErrCantSync) {
		t.Errorf("sync b: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(b, "build", "repo", "f")); err == nil {
		t.Error("wrote into the nested repository")
	}
}

// .pairtree/rescued that isn't a folder is refused even when
// .pairtree/displaced is absent.
func TestSyncRefusesRescuedFile(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	write(t, a, "mod.txt", "from a\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	before := headOf(t, e, w.ID).Seq
	write(t, b, ".pairtree/rescued", "in the way\n", 0o644)
	if _, err := e.Sync(context.Background(), b, SyncOptions{}); err == nil || !strings.Contains(err.Error(), "not a folder") {
		t.Fatalf("sync: %v", err)
	}
	if got := headOf(t, e, w.ID).Seq; got != before {
		t.Errorf("published: seq %d, was %d", got, before)
	}
}

func TestCaseCollisions(t *testing.T) {
	ent := Entry{Type: TypeFile, Mode: ModeFile, Hash: "x"}
	if err := checkCaseCollisions(Manifest{"foo": ent, "Foo": ent}, againSync); !errors.Is(err, ErrCantSync) {
		t.Errorf("foo, Foo: %v", err)
	}
	if err := checkCaseCollisions(Manifest{"dir/a": ent, "Dir/b": ent}, againSync); !errors.Is(err, ErrCantSync) {
		t.Errorf("dir/a, Dir/b: %v", err)
	}
	if err := checkCaseCollisions(Manifest{"dir/a": ent, "dir/b": ent, "a": ent}, againSync); err != nil {
		t.Errorf("no collision: %v", err)
	}
	// Full case folding, not strings.ToLower: Σ and ς fold alike, as do
	// ß and ss, and a name's composed and decomposed spellings.
	for _, pair := range [][2]string{{"Σ/a", "ς/b"}, {"straße", "STRASSE"}, {"caf\u00e9", "CAFE\u0301"}} {
		if err := checkCaseCollisions(Manifest{pair[0]: ent, pair[1]: ent}, againSync); !errors.Is(err, ErrCantSync) {
			t.Errorf("%q, %q: %v", pair[0], pair[1], err)
		}
	}
	// Default-ignorable code points are dropped, as ext4's casefold
	// drops them: in a folder above, too.
	for _, pair := range [][2]string{{"a/x", "a\u200b/y"}, {"b\u00ad", "B"}, {"\u2764\ufe0f", "\u2764"}, {"x\U000E0001", "X"}} {
		if err := checkCaseCollisions(Manifest{pair[0]: ent, pair[1]: ent}, againSync); !errors.Is(err, ErrCantSync) {
			t.Errorf("%q, %q: %v", pair[0], pair[1], err)
		}
	}
	// But not white space, prepended concatenation marks or the
	// interlinear annotation characters.
	for _, pair := range [][2]string{{"a b", "ab"}, {"\u0600x", "x"}, {"\ufff9x", "x"}, {"a\u3000", "a"}} {
		if err := checkCaseCollisions(Manifest{pair[0]: ent, pair[1]: ent}, againSync); err != nil {
			t.Errorf("%q, %q: %v", pair[0], pair[1], err)
		}
	}
	if err := checkCaseCollisions(Manifest{"σ": ent, "τ": ent}, againSync); err != nil {
		t.Errorf("σ, τ: %v", err)
	}
	// The other sides of conflicts on Foo and foo, both deleted on
	// one side, would collide in the conflicts folder.
	md := Entry{Type: TypeConflict, Kind: ConflictModifyDelete, Base: &ent, Theirs: &ent}
	if err := checkTheirsCollisions(Manifest{}, Manifest{"Foo": md, "foo": md}, againSync); !errors.Is(err, ErrCantSync) {
		t.Errorf("theirs: %v", err)
	}
	if err := checkTheirsCollisions(Manifest{}, Manifest{"Foo": md, "bar": md}, againSync); err != nil {
		t.Errorf("theirs: %v", err)
	}
	// Another spelling on disk, seen as a file system that ignores case
	// would.
	dir := t.TempDir()
	write(t, dir, "foo", "x\n", 0o644)
	write(t, dir, "dir/a", "x\n", 0o644)
	write(t, dir, "dir/ignored", "x\n", 0o644)
	w, err := newWalker(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	w.exact = true
	add := func(p string) PendingOp { return PendingOp{Path: p, To: &ent} }
	if err := checkOtherSpellings(w, []PendingOp{add("Foo")}, nil); !errors.Is(err, ErrCantSync) {
		t.Errorf("Foo over foo: %v", err)
	}
	if err := checkOtherSpellings(w, []PendingOp{add("Foo")}, map[string]bool{"foo": true}); err != nil {
		t.Errorf("Foo with foo removed: %v", err)
	}
	if err := checkOtherSpellings(w, []PendingOp{add("Dir/a")}, map[string]bool{"dir/a": true}); !errors.Is(err, ErrCantSync) {
		t.Errorf("Dir/a over a dir holding more: %v", err)
	}
	if err := checkOtherSpellings(w, []PendingOp{add("Dir/a")}, map[string]bool{"dir/a": true, "dir/ignored": true}); err != nil {
		t.Errorf("Dir/a over an emptied dir: %v", err)
	}
	// An empty folder inside stays, and so would dir.
	if err := os.Mkdir(filepath.Join(dir, "dir", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	w2, err := newWalker(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer w2.close()
	w2.exact = true
	if err := checkOtherSpellings(w2, []PendingOp{add("Dir/a")}, map[string]bool{"dir/a": true, "dir/ignored": true}); !errors.Is(err, ErrCantSync) {
		t.Errorf("Dir/a over a dir with an empty folder: %v", err)
	}
}

// exactNames makes the test treat checkouts as on a file system that
// ignores case: names must match exactly.
func exactNames(t *testing.T) {
	assumeCaseInsensitive = true
	t.Cleanup(func() { assumeCaseInsensitive = false })
}

// A rename that changes only letter case, which Git may not list, is
// recorded as a rename, not a deletion.
func TestSyncCaseOnlyRename(t *testing.T) {
	exactNames(t)
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	// Git doesn't list the new spelling (as when it ignores case).
	f, err := os.OpenFile(filepath.Join(a, ".git", "info", "exclude"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("/Mod.txt\n")
	f.Close()
	if err := os.Rename(filepath.Join(a, "mod.txt"), filepath.Join(a, "Mod.txt")); err != nil {
		t.Fatal(err)
	}
	res := doSync(t, e, a, SyncOptions{})
	if got := editSummary(res.Batches[0].Edits); !slices.Equal(got, []string{"rename Mod.txt from mod.txt"}) {
		t.Errorf("edits: %q", got)
	}
	m := headOf(t, e, w.ID).Manifest
	if _, ok := m["Mod.txt"]; !ok {
		t.Errorf("head: %v", m)
	}
	doSync(t, e, b, SyncOptions{})
	wantSynced(t, e, w.ID, b)
}

// A scratch folder spelled another way is refused before anything is
// published.
func TestSyncRefusesMisspelledScratch(t *testing.T) {
	exactNames(t)
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	write(t, a, "mod.txt", "from a\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	before := headOf(t, e, w.ID).Seq
	if err := os.MkdirAll(filepath.Join(b, ".pairtree", "Displaced"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Sync(context.Background(), b, SyncOptions{}); err == nil || !strings.Contains(err.Error(), "is spelled") {
		t.Fatalf("sync: %v", err)
	}
	if got := headOf(t, e, w.ID).Seq; got != before {
		t.Errorf("published: seq %d, was %d", got, before)
	}
}

// Files the outer repository tracks inside what is now a nested
// repository are left alone.
func TestSyncTrackedFilesInNestedRepository(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, _ := twoCheckouts(t, e, r)
	before := headOf(t, e, w.ID).Seq
	if out, err := exec.Command("git", "-C", filepath.Join(a, "dir"), "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	f, err := os.OpenFile(filepath.Join(a, ".git", "info", "exclude"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("/dir/\n")
	f.Close()
	write(t, a, "dir/a", "changed inside the nested repository\n", 0o644)
	res := doSync(t, e, a, SyncOptions{})
	if got := editSummary(res.Batches[0].Edits); len(got) != 0 {
		t.Errorf("edits: %q", got)
	}
	if got := headOf(t, e, w.ID).Seq; got != before {
		t.Errorf("seq %d", got)
	}
}

// The same, as on a file system that ignores case: a link where a folder
// was is not another spelling.
func TestSyncNeverFollowsLinksExact(t *testing.T) {
	exactNames(t)
	TestSyncNeverFollowsLinks(t)
	TestSyncFolderSwappedBeforeInstall(t)
	TestSyncFolderSwappedBetweenOps(t)
}

// otherSpelling tells another spelling in the way from anything else.
func TestOtherSpelling(t *testing.T) {
	exactNames(t)
	dir := t.TempDir()
	write(t, dir, "NewDir/g", "other\n", 0o644)
	write(t, dir, "Foo", "other\n", 0o644)
	write(t, dir, "dir/x", "x\n", 0o644)
	symlink(t, dir, t.TempDir(), "dir/sub")
	tree, err := openDirTree(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer tree.close()
	wb := &writeback{t: tree, top: dir}
	for p, want := range map[string]bool{
		"newdir/f":  true,
		"foo":       true,
		"dir/sub/b": false,
		"dir/y":     false,
		"Foo":       false,
	} {
		if got, err := wb.otherSpelling(p); err != nil || got != want {
			t.Errorf("%s: %v %v, want %v", p, got, err, want)
		}
	}
}

// A case-only rename of a recorded file over the size limit, which Git
// lists as untracked, is recorded as a rename, not a deletion.
func TestSyncCaseOnlyRenameLarge(t *testing.T) {
	exactNames(t)
	e := newEngine(t)
	r := syncRepo(t)
	r.Write("big.bin", strings.Repeat("x", MaxUntrackedSize+1), 0o644)
	r.Commit("big")
	w, a, _ := twoCheckouts(t, e, r)
	if err := os.Rename(filepath.Join(a, "big.bin"), filepath.Join(a, "Big.bin")); err != nil {
		t.Fatal(err)
	}
	res := doSync(t, e, a, SyncOptions{})
	if got := editSummary(res.Batches[0].Edits); !slices.Equal(got, []string{"rename Big.bin from big.bin"}) {
		t.Errorf("edits: %q (warnings %q)", got, res.Warnings)
	}
	if _, ok := headOf(t, e, w.ID).Manifest["Big.bin"]; !ok {
		t.Error("Big.bin not recorded")
	}
}
