package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/store"
)

// TestExportState: a state's files are written into a new or empty
// folder as a checkout shows them, at the head or at a record; the
// folder is no checkout and no repository, PairDB isn't written to,
// and a folder that isn't empty, or is in a checkout, is refused with
// nothing left behind.
func TestExportState(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := gittest.Init(t)
	r.Write("README.md", "hello\n", 0o644)
	r.Write("bin/run.sh", "#!/bin/sh\n", 0o755)
	r.Commit("first")
	_, wt, dir := threadWith(t, e, r.Dir)
	write(t, dir, "src/a.txt", "one\n", 0o644)
	if err := os.Symlink("a.txt", filepath.Join(dir, "src/link")); err != nil {
		t.Fatal(err)
	}
	doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	first := lastSeq(t, e, wt)
	write(t, dir, "src/a.txt", "two\n", 0o644)
	if err := os.Remove(filepath.Join(dir, "README.md")); err != nil {
		t.Fatal(err)
	}
	doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	head := lastSeq(t, e, wt)
	// Unsynced work isn't a state's.
	write(t, dir, "src/a.txt", "unsynced\n", 0o644)

	ro := readOnly(t, e)
	read := func(dir, p string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, p))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	// The head, into a folder it makes.
	base := t.TempDir()
	if real, err := filepath.EvalSymlinks(base); err == nil {
		base = real // macOS: /var is a link
	}
	out := filepath.Join(base, "export")
	res, err := ro.ExportState(ctx, ExportOptions{Worktree: wt, Dir: out})
	if err != nil {
		t.Fatal(err)
	}
	if res.Seq != head || res.Path != out || res.Files != 2 || res.Symlinks != 1 || res.Worktree != wt {
		t.Errorf("exported %+v, want record %d with 2 files and a link", res, head)
	}
	// The export knows its folder while it is held: not another one
	// made at its path after it was removed, whatever inode that gets.
	if !res.Is(out) || res.Is(base) {
		t.Error("the export doesn't know its folder")
	}
	scratch := filepath.Join(base, "scratch")
	gone, err := ro.ExportState(ctx, ExportOptions{Worktree: wt, Dir: scratch})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(scratch); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	if gone.Is(scratch) {
		t.Error("a folder made where the export's was is taken for it")
	}
	if err := gone.Close(); err != nil || gone.Is(scratch) || gone.Close() != nil {
		t.Errorf("closing an export: %v", err)
	}
	if err := os.Remove(scratch); err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	// For its owner only, whatever the umask.
	if fi, err := os.Stat(out); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("the folder's mode: %v %v", fi, err)
	}
	// Only through a handle that can't write.
	if _, err := e.ExportState(ctx, ExportOptions{Worktree: wt, Dir: filepath.Join(base, "writable")}); !errors.Is(err, ErrExportWritable) {
		t.Errorf("an export through a writable handle: %v", err)
	}
	if got := read(out, "src/a.txt"); got != "two\n" {
		t.Errorf("src/a.txt: %q", got)
	}
	if to, err := os.Readlink(filepath.Join(out, "src/link")); err != nil || to != "a.txt" {
		t.Errorf("the link: %q %v", to, err)
	}
	if st, err := os.Stat(filepath.Join(out, "bin/run.sh")); err != nil || st.Mode().Perm()&0o100 == 0 {
		t.Errorf("bin/run.sh: %v %v", st, err)
	}
	for _, gone := range []string{"README.md", ".git", ".pairtree"} {
		if _, err := os.Lstat(filepath.Join(out, gone)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s in the export: %v", gone, err)
		}
	}
	if _, _, err := e.FindCheckout(out); !errors.Is(err, ErrNotCheckout) {
		t.Errorf("the export is a checkout: %v", err)
	}
	// only lists what is in the folder beside the exports made.
	only := func(want ...string) {
		t.Helper()
		ents, err := os.ReadDir(base)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, ent := range ents {
			got = append(got, ent.Name())
		}
		if !slices.Equal(got, want) {
			t.Errorf("the folder holds %v, want %v", got, want)
		}
	}
	only("export")

	// An earlier record, and the start.
	old := filepath.Join(base, "old")
	res, err = ro.ExportState(ctx, ExportOptions{Worktree: wt, Seq: &first, Dir: old})
	if err != nil || res.Seq != first || res.Files != 3 {
		t.Fatalf("record %d: %+v %v", first, res, err)
	}
	res.Close()
	if got := read(old, "src/a.txt") + read(old, "README.md"); got != "one\nhello\n" {
		t.Errorf("record %d's files: %q", first, got)
	}
	var zero int64
	if res, err = ro.ExportState(ctx, ExportOptions{Worktree: wt, Seq: &zero, Dir: filepath.Join(base, "start")}); err != nil || res.Seq != 0 || res.Files != 2 {
		t.Fatalf("the start: %+v %v", res, err)
	}
	res.Close()
	only("export", "old", "start")

	// Refused, with nothing made or changed: a folder that exists
	// (empty too), a link, a folder whose parent doesn't exist.
	empty := filepath.Join(base, "empty")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(empty, link); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{old, empty, link, filepath.Join(base, "no", "parent"), "", base + string(filepath.Separator)} {
		if _, err := ro.ExportState(ctx, ExportOptions{Worktree: wt, Dir: d}); !errors.Is(err, ErrExportDir) {
			t.Errorf("exporting to %q: %v", d, err)
		}
	}
	if ents, err := os.ReadDir(empty); err != nil || len(ents) != 0 {
		t.Errorf("the empty folder: %d entries, %v", len(ents), err)
	}
	only("empty", "export", "link", "old", "start")

	// Where a checkout whose folder was deleted (not unmounted) is still
	// recorded, and above it.
	goneDir := filepath.Join(base, "goneDir")
	mount(t, e, MountOptions{Worktree: wt, Dir: filepath.Join(goneDir, "co")})
	if err := os.RemoveAll(goneDir); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{filepath.Join(goneDir, "co"), goneDir} {
		if _, err := ro.ExportState(ctx, ExportOptions{Worktree: wt, Dir: d}); !errors.Is(err, ErrExportDir) {
			t.Errorf("exporting to a gone checkout's place %q: %v", d, err)
		}
	}
	// So is the folder above it in other letters where the file system
	// ignores letter case, as its staging folder shows, and nothing is
	// left of the export.
	assumeCaseInsensitive = true
	t.Cleanup(func() { assumeCaseInsensitive = false })
	for _, d := range []string{filepath.Join(base, "gonedir"), filepath.Join(base, "GONEDIR")} {
		if _, err := ro.ExportState(ctx, ExportOptions{Worktree: wt, Dir: d}); !errors.Is(err, ErrExportDir) {
			t.Errorf("exporting to a gone checkout's place in other letters %q: %v", d, err)
		}
	}
	assumeCaseInsensitive = false
	only("empty", "export", "link", "old", "start")
	// Where it doesn't, that is another folder. This volume answers for
	// itself (a macOS runner's ignores letter case).
	other := filepath.Join(base, "gonedir")
	res, err = ro.ExportState(ctx, ExportOptions{Worktree: wt, Dir: other})
	if foundInOtherCase(filepath.Join(base, "export")) {
		if !errors.Is(err, ErrExportDir) {
			t.Errorf("exporting to a gone checkout's place in other letters on this volume: %v", err)
		}
	} else if err != nil {
		t.Errorf("exporting next to a gone checkout's place in other letters: %v", err)
	} else {
		res.Close()
	}
	if err := os.RemoveAll(other); err != nil {
		t.Fatal(err)
	}
	only("empty", "export", "link", "old", "start")
	only("empty", "export", "link", "old", "start")

	// Refused by where it is: in a checkout, also through a link out
	// of it and a link into it; in PairDB; in a Git repository that is
	// no checkout; in a jj repository.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "way-out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "src"), filepath.Join(base, "way-in")); err != nil {
		t.Fatal(err)
	}
	jj := t.TempDir()
	if err := os.MkdirAll(filepath.Join(jj, ".jj", "repo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(jj, "deep", "er"), 0o755); err != nil {
		t.Fatal(err)
	}
	plain := gittest.Init(t)
	bare := filepath.Join(t.TempDir(), "bare.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", bare).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v\n%s", err, out)
	}
	for what, d := range map[string]string{
		"a checkout":                     filepath.Join(dir, "exported"),
		"a checkout's folder":            filepath.Join(dir, "src", "exported"),
		"a link into a checkout":         filepath.Join(base, "way-in", "exported"),
		"PairDB":                         filepath.Join(e.s.Root(), "exported"),
		"PairDB's blobs":                 filepath.Join(e.s.Root(), "blobs", "exported"),
		"a Git repository":               filepath.Join(plain.Dir, "exported"),
		"a bare Git repository":          filepath.Join(bare, "exported"),
		"a Git directory":                filepath.Join(plain.Dir, ".git", "exported"),
		"a jj repository":                filepath.Join(jj, "deep", "er", "exported"),
		"the link's name, in a checkout": filepath.Join(dir, "way-out"),
	} {
		if _, err := ro.ExportState(ctx, ExportOptions{Worktree: wt, Dir: d}); !errors.Is(err, ErrExportDir) {
			t.Errorf("exporting into %s (%s): %v", what, d, err)
		}
		if fi, err := os.Lstat(d); err == nil && fi.IsDir() {
			t.Errorf("%s: %s was made", what, d)
		}
	}
	// Through a link out of a checkout, the place is outside it: the
	// export is made there, and the link stays.
	res, err = ro.ExportState(ctx, ExportOptions{Worktree: wt, Dir: filepath.Join(dir, "way-out", "exported")})
	if realOut, _ := filepath.EvalSymlinks(outside); err != nil || res.Path != filepath.Join(realOut, "exported") {
		t.Errorf("through a link out of a checkout: %+v %v", res, err)
	}
	res.Close()
	if fi, err := os.Lstat(filepath.Join(dir, "way-out")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the checkout's link: %v %v", fi, err)
	}

	past := head + 1
	fresh := filepath.Join(base, "past")
	if _, err := ro.ExportState(ctx, ExportOptions{Worktree: wt, Seq: &past, Dir: fresh}); err == nil {
		t.Error("a record past the head didn't fail")
	}
	if _, err := ro.ExportState(ctx, ExportOptions{Worktree: "wt_000000000000", Dir: fresh}); !errors.Is(err, ErrNotFound) {
		t.Errorf("no such worktree: %v", err)
	}
	// Something takes the name while the files are written: it is
	// left, and the export fails.
	ro.step = func(name string) error {
		if name == "export-rename" {
			return os.WriteFile(fresh, []byte("someone's\n"), 0o644)
		}
		return nil
	}
	if _, err := ro.ExportState(ctx, ExportOptions{Worktree: wt, Dir: fresh}); !errors.Is(err, ErrExportDir) {
		t.Errorf("a name taken meanwhile: %v", err)
	}
	if got := read(base, "past"); got != "someone's\n" {
		t.Errorf("what took the name: %q", got)
	}
	if err := os.Remove(fresh); err != nil {
		t.Fatal(err)
	}
	// The folder the files are written to is moved away and another
	// put at its name, before the rename and when the export fails:
	// what is there now isn't the export's, and is neither renamed nor
	// removed.
	swap := func(fail bool) func(string) error {
		return func(name string) error {
			if name != "export-rename" {
				return nil
			}
			ents, err := os.ReadDir(base)
			if err != nil {
				return err
			}
			for _, ent := range ents {
				if strings.HasPrefix(ent.Name(), ".past.exporting-") {
					staging := filepath.Join(base, ent.Name())
					if err := os.Rename(staging, filepath.Join(base, "moved-away")); err != nil {
						return err
					}
					if err := os.Mkdir(staging, 0o755); err != nil {
						return err
					}
					if err := os.WriteFile(filepath.Join(staging, "theirs.txt"), []byte("theirs\n"), 0o644); err != nil {
						return err
					}
					if fail {
						return errors.New("stop")
					}
					return nil
				}
			}
			return errors.New("no folder being written")
		}
	}
	for _, fail := range []bool{false, true} {
		ro.step = swap(fail)
		if _, err := ro.ExportState(ctx, ExportOptions{Worktree: wt, Dir: fresh}); err == nil {
			t.Fatalf("an export whose folder was replaced succeeded (fail %v)", fail)
		}
		if _, err := os.Lstat(fresh); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the replacement was renamed into place (fail %v): %v", fail, err)
		}
		ents, err := os.ReadDir(base)
		if err != nil {
			t.Fatal(err)
		}
		kept := false
		for _, ent := range ents {
			if strings.HasPrefix(ent.Name(), ".past.exporting-") {
				if got := read(filepath.Join(base, ent.Name()), "theirs.txt"); got == "theirs\n" {
					kept = true
				}
				os.RemoveAll(filepath.Join(base, ent.Name()))
			}
		}
		if !kept {
			t.Errorf("the replacement was removed (fail %v)", fail)
		}
		if err := os.RemoveAll(filepath.Join(base, "moved-away")); err != nil {
			t.Fatal(err)
		}
	}
	// The folder the export is made in is moved away and another put
	// at its path, with a folder under the sibling's name in it: the
	// other is neither written to nor cleaned up, and no export is
	// reported at a path that doesn't hold it.
	for _, fail := range []bool{false, true} {
		in := filepath.Join(base, "in")
		away := filepath.Join(base, "in-away")
		if err := os.Mkdir(in, 0o755); err != nil {
			t.Fatal(err)
		}
		ro.step = func(name string) error {
			if name != "export-rename" {
				return nil
			}
			ents, err := os.ReadDir(in)
			if err != nil || len(ents) != 1 {
				return fmt.Errorf("the folder holds %v (%v)", ents, err)
			}
			if err := os.Rename(in, away); err != nil {
				return err
			}
			theirs := filepath.Join(in, ents[0].Name())
			if err := os.MkdirAll(theirs, 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(theirs, "theirs.txt"), []byte("theirs\n"), 0o644); err != nil {
				return err
			}
			if fail {
				return errors.New("stop")
			}
			return nil
		}
		if res, err := ro.ExportState(ctx, ExportOptions{Worktree: wt, Dir: filepath.Join(in, "x")}); err == nil {
			t.Fatalf("an export whose folder's folder was replaced succeeded (fail %v): %+v", fail, res)
		}
		// The replacement: as it was put there.
		ents, err := os.ReadDir(in)
		if err != nil || len(ents) != 1 || read(filepath.Join(in, ents[0].Name()), "theirs.txt") != "theirs\n" {
			t.Errorf("the replacement (fail %v): %v %v", fail, ents, err)
		}
		// Where the export was being made: nothing of it is left.
		if ents, err := os.ReadDir(away); err != nil || len(ents) != 0 {
			t.Errorf("the folder moved away holds %v (fail %v, %v)", ents, fail, err)
		}
		for _, d := range []string{in, away} {
			if err := os.RemoveAll(d); err != nil {
				t.Fatal(err)
			}
		}
	}
	ro.step = nil
	// A umask that gives a new folder no access at all: the export's
	// folder is its owner's all the same, and when the export can't go
	// on (the folders in it are made under the same umask) nothing is
	// left. No other test runs meanwhile: the package's tests don't
	// run in parallel.
	for _, mask := range []int{0o777, 0o077, 0} {
		old := syscall.Umask(mask)
		res, err := ro.ExportState(ctx, ExportOptions{Worktree: wt, Dir: filepath.Join(base, "masked")})
		syscall.Umask(old)
		if err == nil {
			if fi, serr := os.Stat(res.Path); serr != nil || fi.Mode().Perm() != 0o700 {
				t.Errorf("umask %o: the folder's mode: %v %v", mask, fi, serr)
			}
			res.Close()
			if err := os.RemoveAll(res.Path); err != nil {
				t.Fatal(err)
			}
		} else if mask != 0o777 {
			t.Errorf("umask %o: %v", mask, err)
		}
		only("empty", "export", "link", "old", "start", "way-in")
	}
	// A version that can't be read: nothing is left, not the sibling
	// the files were written to either.
	st, err := e.StateAt(wt, head)
	if err != nil {
		t.Fatal(err)
	}
	h := st.Manifest["src/a.txt"].Hash
	if err := os.Remove(filepath.Join(e.s.Root(), "blobs", h[:2], h[2:])); err != nil {
		t.Fatal(err)
	}
	if _, err := ro.ExportState(ctx, ExportOptions{Worktree: wt, Dir: fresh}); err == nil {
		t.Fatal("a missing version didn't fail")
	}
	only("empty", "export", "link", "old", "start", "way-in")
}

// TestExportStateReadOnly: an export of a PairDB that was never
// written makes nothing there, and one met by an interrupted pull's
// journal finishes nothing.
func TestExportStateReadOnly(t *testing.T) {
	// The handle the commands use: a PairDB that isn't there can't be
	// opened, and isn't made.
	root := filepath.Join(t.TempDir(), "pairdb")
	if _, err := store.OpenReadOnly(root); err == nil {
		t.Fatal("a PairDB that isn't there was opened")
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("PairDB was made: %v", err)
	}
	out := filepath.Join(t.TempDir(), "out")

	// An automatic pull's journal, which a writing handle's locks
	// would finish: the read-only export leaves it.
	a, b, _ := twoMachines(t)
	wtB, _, _ := b.start(t)
	wt := stopPullAtJournal(t, a, b)
	p := b.e.s.PullPendingPath()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var j map[string]json.RawMessage
	if err := json.Unmarshal(data, &j); err != nil {
		t.Fatal(err)
	}
	j["auto"] = json.RawMessage("true")
	if err := b.e.s.WriteJSON(p, j); err != nil {
		t.Fatal(err)
	}
	// With no remote's lock folder yet, which a recovery would make.
	locks := filepath.Join(b.e.s.Root(), "locks", "remote")
	if err := os.RemoveAll(locks); err != nil {
		t.Fatal(err)
	}
	ro := readOnly(t, b.e)
	_, err = ro.ExportState(context.Background(), ExportOptions{Worktree: wtB, Dir: out})
	if !errors.Is(err, store.ErrPullPending) {
		t.Errorf("an export under a pull's journal: %v", err)
	}
	if pend, perr := b.e.PendingPull(); perr != nil || pend != "shared" || b.e.has(wt) {
		t.Fatalf("the export finished the pull (pending %q, %v)", pend, perr)
	}
	if _, err := os.Lstat(locks); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the export made %s: %v", locks, err)
	}
	if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused export made its folder: %v", err)
	}
}
