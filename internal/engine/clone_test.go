package engine

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/fantashley/pair-tree/internal/gittest"
)

// big returns n bytes of text that differ by seed.
func big(seed string, n int) string {
	line := seed + " the quick brown fox jumps over the lazy dog\n"
	return strings.Repeat(line, n/len(line)+1)[:n]
}

// cloneRepo builds a repository with two large files (one executable),
// a large file in a folder, and a small one.
func cloneRepo(t *testing.T) *gittest.Repo {
	t.Helper()
	r := gittest.Init(t)
	r.Write("big.bin", big("one", 80<<10), 0o644)
	r.Write("bin/tool", big("two", 90<<10), 0o755)
	r.Write("a/b/data.txt", big("three", 70<<10), 0o644)
	r.Write("small.txt", "small\n", 0o644)
	r.Symlink("big.bin", "link")
	r.Commit("first")
	return r
}

// cloneCall is one call of a test cloner.
type cloneCall struct {
	name string
	dev  uint64
}

// fakeCloner returns a cloner that copies the source's bytes into a file
// created as cloneFile creates one on Linux, and records its calls; fail,
// if set, decides an error instead (after the file is created if it
// returns created).
func fakeCloner(calls *[]cloneCall, fail func(name string) (error, bool)) cloneFunc {
	return func(src int, st *unix.Stat_t, dir *os.Root, name string, perm, _ fs.FileMode) (*os.File, bool, error) {
		*calls = append(*calls, cloneCall{name: name, dev: uint64(st.Dev)})
		var created bool
		if fail != nil {
			var err error
			if err, created = fail(name); err != nil && !created {
				return nil, false, err
			} else if err != nil {
				f, cerr := dir.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, perm)
				if cerr != nil {
					return nil, false, cerr
				}
				f.Close()
				return nil, true, err
			}
		}
		f, err := dir.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, perm)
		if err != nil {
			return nil, false, err
		}
		dup, err := unix.Dup(src)
		if err != nil {
			f.Close()
			return nil, true, err
		}
		in := os.NewFile(uintptr(dup), "src")
		defer in.Close()
		if _, err := io.Copy(f, io.NewSectionReader(in, 0, 1<<62)); err != nil {
			f.Close()
			return nil, true, err
		}
		return f, true, nil
	}
}

// sameDisk checks two checkouts hold the same files with the same
// permissions.
func sameDisk(t *testing.T, a, b string) {
	t.Helper()
	da, db := diskManifest(t, a, true), diskManifest(t, b, true)
	if len(da) != len(db) {
		t.Errorf("%d entries at %s, %d at %s", len(da), a, len(db), b)
	}
	for p, v := range da {
		if db[p] != v {
			t.Errorf("%s differs: %.40q vs %.40q", p, v, db[p])
		}
	}
	for _, p := range []string{"big.bin", "bin/tool", "a/b/data.txt", "small.txt"} {
		sa, err1 := os.Lstat(filepath.Join(a, p))
		sb, err2 := os.Lstat(filepath.Join(b, p))
		if err1 != nil || err2 != nil {
			t.Errorf("%s: %v %v", p, err1, err2)
			continue
		}
		if sa.Mode() != sb.Mode() {
			t.Errorf("%s: mode %v at %s, %v at %s", p, sa.Mode(), a, sb.Mode(), b)
		}
	}
}

func TestMountClones(t *testing.T) {
	e := newEngine(t)
	var calls []cloneCall
	e.clone = fakeCloner(&calls, nil)
	r := cloneRepo(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree

	// Nothing to clone from yet.
	a := mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(tempDir(t), "a")})
	if a.Cloned != 0 || len(calls) != 0 || a.Files != 4 {
		t.Fatalf("first mount: %+v, %d calls", a, len(calls))
	}
	// A second checkout clones the large files from the first.
	b := mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(tempDir(t), "b")})
	if b.Cloned != 3 || b.Files != 4 || b.Symlinks != 1 || len(calls) != 3 {
		t.Fatalf("second mount: %+v, calls %+v", b, calls)
	}
	sameDisk(t, a.Path, b.Path)

	// A source changed since its last sync, or one whose clone comes out
	// different (edited during it), is rejected and the blob written.
	write(t, a.Path, "big.bin", big("edited", 80<<10), 0o644)
	calls = nil
	inner := fakeCloner(&calls, nil)
	e.clone = func(src int, st *unix.Stat_t, dir *os.Root, name string, perm, um fs.FileMode) (*os.File, bool, error) {
		f, created, err := inner(src, st, dir, name, perm, um)
		if err == nil && name == "data.txt" {
			// Torn: the clone isn't what was checked.
			if _, err := f.WriteAt([]byte("X"), 10); err != nil {
				t.Fatal(err)
			}
		}
		return f, created, err
	}
	c := mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(tempDir(t), "c")})
	// big.bin: a's copy is stale, b's clones. data.txt: both torn.
	if c.Cloned != 2 || c.Files != 4 || len(calls) != 5 {
		t.Errorf("third mount: %+v, calls %+v", c, calls)
	}
	sameDisk(t, b.Path, c.Path)
}

func TestMountClonesFromForkParent(t *testing.T) {
	e := newEngine(t)
	var calls []cloneCall
	e.clone = fakeCloner(&calls, nil)
	r := cloneRepo(t)
	thread, _, dir := threadWith(t, e, r.Dir)
	// A renamed copy in the parent is a source too.
	if err := os.Rename(filepath.Join(dir, "big.bin"), filepath.Join(dir, "moved.bin")); err != nil {
		t.Fatal(err)
	}
	// A copy of bin/tool, gone from the parent's disk by the time the
	// fork is mounted: cloned from bin/tool instead.
	write(t, dir, "copy.bin", big("two", 90<<10), 0o644)
	appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: "move", Sync: true})
	f := fork(t, e, thread, ForkOptions{})
	if err := os.Remove(filepath.Join(dir, "copy.bin")); err != nil {
		t.Fatal(err)
	}
	_, fdir := forkedWorktree(t, e, f)
	if got := read(t, fdir, "copy.bin"); got != big("two", 90<<10) {
		t.Errorf("copy.bin: %.40q", got)
	}
	if st, err := os.Stat(filepath.Join(fdir, "copy.bin")); err != nil || st.Mode()&0o100 != 0 {
		t.Errorf("copy.bin: %v %v", st.Mode(), err)
	}
	if got := read(t, fdir, "moved.bin"); got != big("one", 80<<10) {
		t.Errorf("moved.bin: %.40q", got)
	}
	// moved.bin, bin/tool, a/b/data.txt, copy.bin.
	if len(calls) != 4 || calls[2].name != "copy.bin" {
		t.Errorf("calls %+v", calls)
	}
	if diskManifest(t, fdir, true)["moved.bin"] != diskManifest(t, dir, true)["moved.bin"] {
		t.Error("the fork's moved.bin differs from the parent's")
	}
}

func TestMountClonesRejectsOddSources(t *testing.T) {
	e := newEngine(t)
	var calls []cloneCall
	e.clone = fakeCloner(&calls, nil)
	r := cloneRepo(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	a := mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(tempDir(t), "a")}).Path
	// A link to a file with the right bytes, a FIFO and a folder: none
	// is opened as a source, and nothing blocks.
	outside := filepath.Join(tempDir(t), "outside")
	if err := os.WriteFile(outside, []byte(big("one", 80<<10)), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"big.bin", "bin/tool"} {
		if err := os.Remove(filepath.Join(a, p)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(a, "big.bin")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(a, "bin/tool"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A link in place of a folder on the way.
	if err := os.Rename(filepath.Join(a, "a"), filepath.Join(a, "a2")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a2", filepath.Join(a, "a")); err != nil {
		t.Fatal(err)
	}
	b := mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(tempDir(t), "b")})
	if b.Cloned != 0 || len(calls) != 0 {
		t.Errorf("mount: %+v, calls %+v", b, calls)
	}
	if got := read(t, b.Path, "bin/tool"); got != big("two", 90<<10) {
		t.Errorf("bin/tool: %.40q", got)
	}
}

func TestMountCloneErrors(t *testing.T) {
	for _, tc := range []struct {
		err     error
		created bool
		calls   int
	}{
		// The source's device can't clone: one call.
		{unix.EOPNOTSUPP, false, 1},
		{unix.EXDEV, true, 1},
		{&os.PathError{Op: "ficlone", Path: "x", Err: unix.ENOTSUP}, true, 1},
		// Cloning is off.
		{unix.ENOSYS, false, 1},
		// That file only: every file is tried.
		{unix.EINVAL, true, 3},
		{unix.EACCES, false, 3},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			e := newEngine(t)
			r := cloneRepo(t)
			w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
			a := mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(tempDir(t), "a")})
			var calls []cloneCall
			e.clone = fakeCloner(&calls, func(string) (error, bool) { return tc.err, tc.created })
			b := mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(tempDir(t), "b")})
			if b.Cloned != 0 || len(calls) != tc.calls {
				t.Errorf("mount: %+v, calls %+v", b, calls)
			}
			sameDisk(t, a.Path, b.Path)
		})
	}
}

func TestMountClonesOff(t *testing.T) {
	e := newEngine(t)
	var calls []cloneCall
	e.clone = fakeCloner(&calls, nil)
	r := cloneRepo(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(tempDir(t), "a")})
	t.Setenv(NoReflinkEnv, "1")
	b := mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(tempDir(t), "b")})
	if b.Cloned != 0 || len(calls) != 0 {
		t.Errorf("mount: %+v, calls %+v", b, calls)
	}
}

// A clone stands in for a damaged blob; a missing blob fails the mount
// whether or not a source has its bytes.
func TestMountCloneBlobs(t *testing.T) {
	e := newEngine(t)
	var calls []cloneCall
	e.clone = fakeCloner(&calls, nil)
	r := cloneRepo(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	a := mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(tempDir(t), "a")})
	head, err := e.Head(w.ID)
	if err != nil {
		t.Fatal(err)
	}
	h := head.Manifest["big.bin"].Hash
	path := filepath.Join(e.s.Root(), "blobs", h[:2], h[2:])
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("damaged"), 0o644); err != nil {
		t.Fatal(err)
	}
	b := mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(tempDir(t), "b")})
	if b.Cloned != 3 {
		t.Errorf("mount: %+v", b)
	}
	sameDisk(t, a.Path, b.Path)
	t.Setenv(NoReflinkEnv, "1")
	if _, err := e.Mount(context.Background(), MountOptions{Worktree: w.ID, Dir: filepath.Join(tempDir(t), "c")}); err == nil {
		t.Error("a mount without cloning read the damaged blob")
	}
	t.Setenv(NoReflinkEnv, "")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tempDir(t), "d")
	if _, err := e.Mount(context.Background(), MountOptions{Worktree: w.ID, Dir: dir}); err == nil {
		t.Error("a mount succeeded without the blob")
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the failed mount left %s: %v", dir, err)
	}
}

// A mount stopped after cloning leaves nothing behind.
func TestMountClonesStopped(t *testing.T) {
	e := newEngine(t)
	var calls []cloneCall
	e.clone = fakeCloner(&calls, nil)
	r := cloneRepo(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(tempDir(t), "a")})
	parent := tempDir(t)
	e.step = func(name string) error {
		if name == "link" {
			return errors.New("stop")
		}
		return nil
	}
	if _, err := e.Mount(context.Background(), MountOptions{Worktree: w.ID, Dir: filepath.Join(parent, "b")}); err == nil {
		t.Fatal("mount didn't stop")
	}
	if len(calls) != 3 {
		t.Errorf("calls %+v", calls)
	}
	if ents, _ := os.ReadDir(parent); len(ents) != 0 {
		t.Errorf("left %v", ents)
	}
	if ww, _ := e.Worktree(w.ID); len(ww.Checkouts) != 1 {
		t.Errorf("checkouts %+v", ww.Checkouts)
	}
}

// TestMountClonesForReal clones with the system's call. Where the file
// system can't clone (ext4, tmpfs) it checks the mount gave up after one
// call; where it can, that the clones are right and independent.
// PAIRTREE_TEST_COW=1 makes it fail where it can't clone, and
// PAIRTREE_TEST_COW_DIR puts the checkouts in that folder.
func TestMountClonesForReal(t *testing.T) {
	e := newEngine(t)
	calls := 0
	e.clone = func(src int, st *unix.Stat_t, dir *os.Root, name string, perm, um fs.FileMode) (*os.File, bool, error) {
		calls++
		return cloneFile(src, st, dir, name, perm, um)
	}
	base := tempDir(t)
	if d := os.Getenv("PAIRTREE_TEST_COW_DIR"); d != "" {
		var err error
		if base, err = os.MkdirTemp(d, "pairtree-cow-"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(base) })
		if base, err = filepath.EvalSymlinks(base); err != nil {
			t.Fatal(err)
		}
	}
	r := cloneRepo(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	a := mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(base, "a")})
	want := diskManifest(t, a.Path, true)
	perms := map[string]fs.FileMode{}
	for _, p := range []string{"big.bin", "bin/tool"} {
		st, err := os.Lstat(filepath.Join(a.Path, p))
		if err != nil {
			t.Fatal(err)
		}
		perms[p] = st.Mode()
	}
	// Modes the clone mustn't carry.
	if err := os.Chmod(filepath.Join(a.Path, "big.bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(a.Path, "bin/tool"), 0o444); err != nil {
		t.Fatal(err)
	}
	setXattr(t, filepath.Join(a.Path, "a/b/data.txt"))
	b := mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(base, "b")})
	if b.Cloned == 0 {
		if os.Getenv("PAIRTREE_TEST_COW") == "1" {
			t.Fatalf("nothing cloned at %s: %+v, %d calls", base, b, calls)
		}
		if calls != 1 {
			t.Errorf("%d clone calls where cloning fails", calls)
		}
		got := diskManifest(t, b.Path, true)
		for p, v := range want {
			if got[p] != v {
				t.Errorf("%s differs", p)
			}
		}
		t.Skipf("%s can't clone", base)
	}
	if b.Cloned != 3 {
		t.Errorf("cloned %d", b.Cloned)
	}
	got := diskManifest(t, b.Path, true)
	for p, v := range want {
		if got[p] != v {
			t.Errorf("%s differs", p)
		}
	}
	for p, m := range perms {
		st, err := os.Lstat(filepath.Join(b.Path, p))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode() != m {
			t.Errorf("%s: mode %v, want %v", p, st.Mode(), m)
		}
	}
	noXattrs(t, filepath.Join(b.Path, "a/b/data.txt"))
	// Independent both ways.
	sa, _ := os.Stat(filepath.Join(a.Path, "a/b/data.txt"))
	sb, _ := os.Stat(filepath.Join(b.Path, "a/b/data.txt"))
	if os.SameFile(sa, sb) {
		t.Error("the clone is the source")
	}
	write(t, b.Path, "a/b/data.txt", "changed in b\n", 0o644)
	if read(t, a.Path, "a/b/data.txt") != big("three", 70<<10) {
		t.Error("writing the clone changed the source")
	}
	if err := os.Chmod(filepath.Join(a.Path, "big.bin"), 0o644); err != nil {
		t.Fatal(err)
	}
	write(t, a.Path, "big.bin", "changed in a\n", 0o644)
	if read(t, b.Path, "big.bin") != big("one", 80<<10) {
		t.Error("writing the source changed the clone")
	}
}

// testXattr is an extended attribute name a test may set.
func testXattr() string {
	if runtime.GOOS == "linux" {
		return "user.pairtree-test"
	}
	return "com.example.pairtree-test"
}

// setXattr sets testXattr on path, if the file system lets it.
func setXattr(t *testing.T, path string) {
	t.Helper()
	if err := unix.Setxattr(path, testXattr(), []byte("x"), 0); err != nil {
		t.Logf("no extended attribute on %s: %v", path, err)
	}
}

// noXattrs checks path hasn't testXattr.
func noXattrs(t *testing.T, path string) {
	t.Helper()
	if _, err := unix.Getxattr(path, testXattr(), nil); err == nil {
		t.Errorf("%s has %s", path, testXattr())
	}
}

// Conflicts' disk forms (a conflicted path's file, its other side in
// .pairtree/conflicts/) are written, never cloned, even from a source
// holding their very bytes.
func TestMountClonesNotConflicts(t *testing.T) {
	e := newEngine(t)
	var calls []cloneCall
	e.clone = fakeCloner(&calls, nil)
	r := cloneRepo(t)
	wa := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	wb := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	a := mount(t, e, MountOptions{Worktree: wa.ID, Dir: filepath.Join(tempDir(t), "a")})
	b := mount(t, e, MountOptions{Worktree: wb.ID, Dir: filepath.Join(tempDir(t), "b")})
	// A text conflict (big.bin) and a binary one (data.dat).
	ours, theirs := "\x00ours\n"+big("four", 80<<10), "\x00theirs\n"+big("four", 80<<10)
	write(t, a.Path, "big.bin", "ours\n"+big("one", 80<<10), 0o644)
	write(t, a.Path, "data.dat", ours, 0o644)
	doSync(t, e, a.Path, SyncOptions{Author: "Ann"})
	write(t, b.Path, "big.bin", "theirs\n"+big("one", 80<<10), 0o644)
	write(t, b.Path, "data.dat", theirs, 0o644)
	doSync(t, e, b.Path, SyncOptions{Author: "Ann"})
	res := merge(t, e, wb.ID, wa.ID)
	kinds := map[string]string{}
	for _, c := range res.Conflicts {
		kinds[c.Path] = c.Kind
	}
	if len(kinds) != 2 || kinds["big.bin"] != ConflictText || kinds["data.dat"] != ConflictBinary {
		t.Fatalf("conflicts %+v", res.Conflicts)
	}
	text := read(t, a.Path, "big.bin")
	if !HasConflictMarkers([]byte(text)) || int64(len(text)) < cloneMinSize {
		t.Fatalf("disk form of %d bytes, markers %v", len(text), HasConflictMarkers([]byte(text)))
	}
	if read(t, a.Path, "data.dat") != ours || read(t, a.Path, ".pairtree/conflicts/data.dat") != theirs {
		t.Fatal("the binary conflict's disk form is wrong")
	}
	// b holds every disk form's bytes as recorded files: the text
	// conflict's file at a copy, the binary conflict's sides at data.dat
	// (theirs) and a copy (ours).
	write(t, b.Path, "text-copy.bin", text, 0o644)
	write(t, b.Path, "ours-copy.dat", ours, 0o644)
	doSync(t, e, b.Path, SyncOptions{Author: "Ann"})

	calls = nil
	c := mount(t, e, MountOptions{Worktree: wa.ID, Dir: filepath.Join(tempDir(t), "c")})
	for _, call := range calls {
		if call.name == "big.bin" || call.name == "data.dat" {
			t.Errorf("cloned a conflict's disk form: calls %+v", calls)
		}
	}
	if c.Cloned != 2 || len(calls) != 2 { // bin/tool, a/b/data.txt
		t.Errorf("mount: %+v, calls %+v", c, calls)
	}
	if read(t, c.Path, "big.bin") != text || read(t, c.Path, "data.dat") != ours || read(t, c.Path, ".pairtree/conflicts/data.dat") != theirs {
		t.Error("the conflicts' files are wrong")
	}
	// Where they aren't conflicts, the same bytes clone.
	calls = nil
	d := mount(t, e, MountOptions{Worktree: wb.ID, Dir: filepath.Join(tempDir(t), "d")})
	if d.Cloned != 6 {
		t.Errorf("mount of the source's worktree: %+v, calls %+v", d, calls)
	}
}
