package engine

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// requireClones skips the test unless the file system of dir clones
// files, or fails it there with PAIRTREE_TEST_COW=1.
func requireClones(t *testing.T, dir string) {
	t.Helper()
	src, dst := filepath.Join(dir, ".probe"), filepath.Join(dir, ".probe-clone")
	if err := os.WriteFile(src, []byte("probe"), 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(src)
	defer os.Remove(dst)
	if err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW); err != nil {
		if os.Getenv("PAIRTREE_TEST_COW") == "1" {
			t.Fatalf("%s can't clone: %v", dir, err)
		}
		t.Skipf("%s can't clone: %v", dir, err)
	}
}

// A source changed between the mount's check and the clone: made
// immutable and read-only (the clone carries both, and is made a written
// file's anyway), edited too (the clone is rejected and removed, and the
// blob written), or made unreadable (the clone is refused, or made
// readable). Either way the checkout's file is a written file's.
func TestMountCloneSourceRace(t *testing.T) {
	for _, tc := range []struct {
		name   string
		edit   bool
		mode   uint32
		flags  int
		cloned []int
	}{
		{"same bytes", false, 0o400, unix.UF_IMMUTABLE, []int{3}},
		{"edited", true, 0o400, unix.UF_IMMUTABLE, []int{2}},
		{"unreadable", false, 0, 0, []int{2, 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEngine(t)
			r := cloneRepo(t)
			w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
			base := tempDir(t)
			requireClones(t, base)
			a := mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(base, "a")})
			src := filepath.Join(a.Path, "big.bin")
			want, err := os.Lstat(src)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				unix.Chflags(src, 0)
				os.Chmod(src, 0o644)
			})
			hit := false
			afterFlagCheck = func(fd int) {
				var st unix.Stat_t
				if unix.Fstat(fd, &st) != nil || st.Size != 80<<10 || hit {
					return
				}
				hit = true
				if tc.edit {
					if err := os.WriteFile(src, []byte(big("edited", 80<<10)), 0o644); err != nil {
						t.Error(err)
					}
				}
				if err := unix.Fchmod(fd, tc.mode); err != nil {
					t.Error(err)
				}
				if err := unix.Fchflags(fd, tc.flags); err != nil {
					t.Error(err)
				}
			}
			t.Cleanup(func() { afterFlagCheck = nil })
			b := mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(base, "b")})
			if !hit {
				t.Fatal("the source wasn't changed")
			}
			ok := false
			for _, n := range tc.cloned {
				ok = ok || b.Cloned == n
			}
			if !ok {
				t.Errorf("cloned %d, want one of %v", b.Cloned, tc.cloned)
			}
			got := filepath.Join(b.Path, "big.bin")
			if read(t, b.Path, "big.bin") != big("one", 80<<10) {
				t.Error("big.bin's bytes are wrong")
			}
			var st unix.Stat_t
			if err := unix.Lstat(got, &st); err != nil {
				t.Fatal(err)
			}
			if st.Flags != 0 {
				t.Errorf("big.bin has flags %#x", st.Flags)
			}
			if m := os.FileMode(st.Mode & 0o777); m != want.Mode().Perm() {
				t.Errorf("big.bin: mode %v, want %v", m, want.Mode().Perm())
			}
			noXattrs(t, got)
		})
	}
}

// Sources the mount can't normalize a clone of aren't cloned: one with a
// user flag, one its owner can't read.
func TestMountCloneSkipsSources(t *testing.T) {
	e := newEngine(t)
	calls := 0
	e.clone = func(src int, st *unix.Stat_t, dir *os.Root, name string, perm, um os.FileMode) (*os.File, bool, error) {
		calls++
		return cloneFile(src, st, dir, name, perm, um)
	}
	r := cloneRepo(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	base := tempDir(t)
	requireClones(t, base)
	a := mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(base, "a")})
	hidden := filepath.Join(a.Path, "big.bin")
	if err := unix.Chflags(hidden, unix.UF_HIDDEN); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Chflags(hidden, 0) })
	if err := os.Chmod(filepath.Join(a.Path, "bin/tool"), 0o055); err != nil {
		t.Fatal(err)
	}
	b := mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(base, "b")})
	// a/b/data.txt only; the others are written (bin/tool isn't even
	// opened).
	if b.Cloned != 1 || calls != 2 {
		t.Errorf("cloned %d in %d calls", b.Cloned, calls)
	}
	var st unix.Stat_t
	if err := unix.Lstat(filepath.Join(b.Path, "big.bin"), &st); err != nil || st.Flags != 0 {
		t.Errorf("big.bin: flags %#x, %v", st.Flags, err)
	}
	if read(t, b.Path, "bin/tool") != big("two", 90<<10) {
		t.Error("bin/tool's bytes are wrong")
	}
}

// A clone that came out unreadable, with a user flag and an extended
// attribute (a source changed between the check and the clone's copy of
// its attributes) is still made a written file's; one that came out
// unreadable and immutable can't be, nor removed (unless run as root).
func TestNormalizeClone(t *testing.T) {
	dir := tempDir(t)
	p := filepath.Join(dir, "clone")
	if err := os.WriteFile(p, []byte("bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	setXattr(t, p)
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chflags(p, unix.UF_HIDDEN); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Chflags(p, 0) })
	d, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	f, err := normalizeClone(int(d.Fd()), "clone", 0o666, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		t.Fatal(err)
	}
	if st.Flags != 0 || st.Mode&0o777 != 0o644 {
		t.Errorf("flags %#x, mode %o", st.Flags, st.Mode&0o777)
	}
	noXattrs(t, p)
	if got, err := io.ReadAll(f); err != nil || string(got) != "bytes" {
		t.Errorf("read %q, %v", got, err)
	}

	if os.Geteuid() == 0 {
		// Root opens an unreadable file and may clear the flag.
		return
	}
	q := filepath.Join(dir, "stuck")
	if err := os.WriteFile(q, []byte("bytes"), 0); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chflags(q, unix.UF_IMMUTABLE); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Chflags(q, 0) })
	if f, err := normalizeClone(int(d.Fd()), "stuck", 0o666, 0o755); err == nil {
		f.Close()
		t.Error("an unreadable, immutable clone was normalized")
	}
}
