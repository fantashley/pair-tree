package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// checkoutRepo builds a repository with remotes, remote-tracking branches,
// a plain file, an executable, CRLF bytes, nested folders and symlinks:
// one inside the repository, one dangling, one leaving it, one absolute
// and one to a folder.
func checkoutRepo(t *testing.T) *gittest.Repo {
	t.Helper()
	r := gittest.Init(t)
	r.Write("README.md", "hello\r\nworld", 0o644)
	r.Write("bin/run.sh", "#!/bin/sh\necho hi\n", 0o755)
	r.Write("a/b/c/deep.txt", "deep\n", 0o644)
	r.Write("empty", "", 0o644)
	r.Write(".gitignore", "*.log\n/secrets/\nnode_modules/\ncache\n", 0o644)
	r.Symlink("README.md", "link-in")
	r.Symlink("missing/target", "dangling")
	r.Symlink("../../outside/secret", "a/outside")
	r.Symlink("/etc/passwd", "abs")
	r.Symlink("a/b", "dirlink")
	r.Commit("first")
	r.Git("remote", "add", "origin", "https://example.com/proj.git")
	r.Git("remote", "add", "upstream", "git@example.com:up/proj.git")
	r.Git("update-ref", "refs/remotes/origin/main", "HEAD")
	r.Git("update-ref", "refs/remotes/upstream/feature", "HEAD")
	return r
}

func mount(t *testing.T, e *Engine, opts MountOptions) *Mounted {
	t.Helper()
	res, err := e.Mount(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// diskManifest reads the folder top as a manifest of file and symlink
// entries with blob contents inline, without following links. The .git
// folder at the top is left out, and so is .pairtree if skipPairtree is
// set. Folders that hold nothing are listed with a trailing slash.
func diskManifest(t *testing.T, top string, skipPairtree bool) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(top, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(top, path)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if rel == ".git" || skipPairtree && rel == PairtreeDir {
			return filepath.SkipDir
		}
		st, err := os.Lstat(path)
		if err != nil {
			return err
		}
		switch {
		case st.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			out[rel] = "symlink:" + target
		case st.Mode().IsRegular():
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			mode := ModeFile
			if st.Mode().Perm()&0o100 != 0 {
				mode = ModeExecutable
			}
			out[rel] = "file:" + mode + ":" + string(data)
		case st.IsDir():
			ents, err := os.ReadDir(path)
			if err != nil {
				return err
			}
			if len(ents) == 0 {
				out[rel+"/"] = "folder"
			}
		default:
			out[rel] = "special"
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// manifestDisk is diskManifest's form of a manifest.
func manifestDisk(t *testing.T, e *Engine, m Manifest) map[string]string {
	t.Helper()
	out := map[string]string{}
	files, _ := diskFiles(m) // conflicts in their disk form
	for p, ent := range files {
		switch ent.Type {
		case TypeSymlink:
			out[p] = "symlink:" + blob(t, e, ent)
		case TypeFile:
			out[p] = "file:" + ent.Mode + ":" + blob(t, e, ent)
		default:
			t.Fatalf("%s: %s entry", p, ent.Type)
		}
	}
	return out
}

func wantTree(t *testing.T, e *Engine, dir string, m Manifest) {
	t.Helper()
	got, want := diskManifest(t, dir, true), manifestDisk(t, e, m)
	if !reflect.DeepEqual(got, want) {
		for p := range got {
			if got[p] != want[p] {
				t.Errorf("%s on disk: %q, want %q", p, got[p], want[p])
			}
		}
		for p := range want {
			if _, ok := got[p]; !ok {
				t.Errorf("%s missing from disk, want %q", p, want[p])
			}
		}
	}
}

// fullListing lists everything below top, .git included, with each
// entry's type, permissions, size, modification time, and contents or
// link target, to show that nothing was written.
func fullListing(t *testing.T, top string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(top, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		st, err := os.Lstat(path)
		if err != nil {
			return err
		}
		desc := fmt.Sprintf("%v %d %d", st.Mode(), st.Size(), st.ModTime().UnixNano())
		switch {
		case st.Mode()&fs.ModeSymlink != 0:
			target, _ := os.Readlink(path)
			desc += " -> " + target
		case st.Mode().IsRegular():
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			desc += fmt.Sprintf(" %x", sha256.Sum256(data))
		}
		out[path] = desc
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func excludeCount(t *testing.T, gitDir string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(gitDir, "info", "exclude"))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(string(data), "\n") {
		if line == ExcludeLines[0] {
			n++
		}
	}
	return n
}

func TestMountManaged(t *testing.T) {
	e := newEngine(t)
	r := checkoutRepo(t)
	base := r.Git("rev-parse", "HEAD")
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	head, err := e.Head(w.ID)
	if err != nil {
		t.Fatal(err)
	}

	res := mount(t, e, MountOptions{Worktree: w.ID})
	dir := filepath.Join(r.Dir, ".pairtree", "worktrees", w.ID)
	if res.Path != dir || res.Kind != CheckoutManaged || res.Worktree != w.ID || !store.HasPrefix(res.ID, store.PrefixCheckout) {
		t.Fatalf("result: %+v", res)
	}
	if res.Files != 5 || res.Symlinks != 5 || len(res.Warnings) != 0 {
		t.Errorf("counts: %+v", res)
	}

	// The files are exactly the worktree's head.
	wantTree(t, e, dir, head.Manifest)
	if fi, err := os.Stat(filepath.Join(dir, "bin/run.sh")); err != nil || fi.Mode().Perm()&0o100 == 0 {
		t.Errorf("run.sh not executable: %v %v", fi, err)
	}

	// Git: HEAD detached at the base commit, nothing changed.
	if got := git(t, dir, "rev-parse", "HEAD"); got != base {
		t.Errorf("HEAD %s, want %s", got, base)
	}
	if out, err := exec.Command("git", "-C", dir, "symbolic-ref", "-q", "HEAD").CombinedOutput(); err == nil {
		t.Errorf("HEAD is not detached: %s", out)
	}
	if st := git(t, dir, "status", "--porcelain"); st != "" {
		t.Errorf("status in the checkout:\n%s", st)
	}

	// Remotes: the project's under their names, and local for the project.
	if got := git(t, dir, "remote", "get-url", "origin"); got != "https://example.com/proj.git" {
		t.Errorf("origin: %s", got)
	}
	if got := git(t, dir, "remote", "get-url", "upstream"); got != "git@example.com:up/proj.git" {
		t.Errorf("upstream: %s", got)
	}
	if got := git(t, dir, "remote", "get-url", "local"); got != r.Dir {
		t.Errorf("local: %s, want %s", got, r.Dir)
	}
	if got := git(t, dir, "remote"); got != "local\norigin\nupstream" {
		t.Errorf("remotes: %q", got)
	}
	refs := git(t, dir, "for-each-ref", "--format=%(refname)", "refs/remotes")
	for _, want := range []string{"refs/remotes/local/main", "refs/remotes/origin/main", "refs/remotes/upstream/feature"} {
		if !strings.Contains(refs, want) {
			t.Errorf("no %s in:\n%s", want, refs)
		}
	}

	// /.pairtree/ is excluded in both, once.
	if n := excludeCount(t, r.Path(".git")); n != 1 {
		t.Errorf("project exclude has the line %d times", n)
	}
	if n := excludeCount(t, filepath.Join(dir, ".git")); n != 1 {
		t.Errorf("checkout exclude has the line %d times", n)
	}
	if st := r.Git("status", "--porcelain"); st != "" {
		t.Errorf("project status shows the checkout:\n%s", st)
	}

	// The record and the worktree's list.
	co, err := e.Checkout(res.ID)
	if err != nil {
		t.Fatal(err)
	}
	if co.Worktree != w.ID || co.Path != dir || co.Kind != CheckoutManaged || co.Pending != nil ||
		co.Synced.Seq != head.Seq || !reflect.DeepEqual(co.Synced.Manifest, head.Manifest) {
		t.Errorf("record: %+v", co)
	}
	recPath, _ := e.s.CheckoutPath(res.ID)
	raw, _ := os.ReadFile(recPath)
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil || string(doc["pending"]) != "null" {
		t.Errorf("record JSON: %s", raw)
	}
	w2, err := e.Worktree(w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(w2.Checkouts, []CheckoutRef{{res.ID, dir}}) {
		t.Errorf("worktree checkouts: %+v", w2.Checkouts)
	}
	if cos, err := e.Checkouts(w2); err != nil || len(cos) != 1 || cos[0].ID != res.ID {
		t.Errorf("Checkouts: %+v %v", cos, err)
	}
	if gw, ref, err := e.CheckoutAt(dir); err != nil || gw.ID != w.ID || ref.ID != res.ID {
		t.Errorf("CheckoutAt: %v %v %v", gw, ref, err)
	}
	keys, err := e.WorktreeLocks(w.ID)
	if err != nil || !reflect.DeepEqual(keys, []store.LockKey{store.CheckoutLock(res.ID), store.WorktreeLock(w.ID)}) {
		t.Errorf("WorktreeLocks: %v %v", keys, err)
	}

	// A second checkout of the same worktree: the worktree's folder is
	// taken, so it is named after the checkout. Exclude lines stay single.
	res2 := mount(t, e, MountOptions{Worktree: w.ID})
	if want := filepath.Join(r.Dir, ".pairtree", "worktrees", res2.ID); res2.Path != want {
		t.Errorf("second checkout at %s, want %s", res2.Path, want)
	}
	wantTree(t, e, res2.Path, head.Manifest)
	if n := excludeCount(t, r.Path(".git")); n != 1 {
		t.Errorf("project exclude has the line %d times", n)
	}
	w2, _ = e.Worktree(w.ID)
	if len(w2.Checkouts) != 2 {
		t.Errorf("checkouts: %+v", w2.Checkouts)
	}
	keys, _ = e.WorktreeLocks(w.ID)
	if len(keys) != 3 {
		t.Errorf("WorktreeLocks: %v", keys)
	}
}

func TestMountWorkingCopy(t *testing.T) {
	e := newEngine(t)
	r := checkoutRepo(t)
	base := r.Git("rev-parse", "HEAD")
	r.Write("README.md", "changed\n", 0o644)
	if err := os.Remove(r.Path("empty")); err != nil {
		t.Fatal(err)
	}
	r.Write("new/untracked.txt", "untracked\n", 0o644)
	r.Write("new/tool", "#!/bin/sh\n", 0o755)
	r.Symlink("nowhere/at/all", "new/dangling")
	r.Write("ignored.log", "ignored\n", 0o644)
	if err := os.Chmod(r.Path("bin/run.sh"), 0o644); err != nil {
		t.Fatal(err)
	}
	w := create(t, e, CreateOptions{Repo: r.Dir, FromWorkingCopy: true}).Worktree
	head, _ := e.Head(w.ID)
	if _, ok := head.Manifest["new/untracked.txt"]; !ok {
		t.Fatal("untracked file not recorded")
	}

	dir := filepath.Join(tempDir(t), "co")
	res := mount(t, e, MountOptions{Worktree: w.ID, Dir: dir})
	if res.Path != dir {
		t.Errorf("path %s, want %s", res.Path, dir)
	}
	wantTree(t, e, dir, head.Manifest)
	if _, err := os.Lstat(filepath.Join(dir, "ignored.log")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ignored file in the checkout: %v", err)
	}
	if got := git(t, dir, "rev-parse", "HEAD"); got != base {
		t.Errorf("HEAD %s, want %s", got, base)
	}
	// Git sees the working copy's changes against the base commit.
	out, err := exec.Command("git", "-C", dir, "status", "--porcelain", "--untracked-files=all").Output()
	if err != nil {
		t.Fatal(err)
	}
	st := string(out)
	for _, want := range []string{" M README.md", " D empty", " M bin/run.sh", "?? new/untracked.txt", "?? new/tool", "?? new/dangling"} {
		if !strings.Contains(st, want) {
			t.Errorf("status lacks %q:\n%s", want, st)
		}
	}
}

func TestMountRefusesNonEmptyDir(t *testing.T) {
	e := newEngine(t)
	r := checkoutRepo(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree

	dir := tempDir(t)
	if err := os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := fullListing(t, dir)
	if _, err := e.Mount(context.Background(), MountOptions{Worktree: w.ID, Dir: dir}); !errors.Is(err, ErrDirNotEmpty) {
		t.Fatalf("mount into a non-empty folder: %v", err)
	}
	if after := fullListing(t, dir); !reflect.DeepEqual(before, after) {
		t.Errorf("the folder changed:\n%v\n%v", before, after)
	}
	file := filepath.Join(dir, "keep.txt")
	if _, err := e.Mount(context.Background(), MountOptions{Worktree: w.ID, Dir: file}); !errors.Is(err, ErrDirNotEmpty) {
		t.Errorf("mount onto a file: %v", err)
	}
	if w2, _ := e.Worktree(w.ID); len(w2.Checkouts) != 0 {
		t.Errorf("checkouts: %+v", w2.Checkouts)
	}

	// An empty folder is used as it is.
	empty := tempDir(t)
	res := mount(t, e, MountOptions{Worktree: w.ID, Dir: empty})
	if res.Path != empty {
		t.Errorf("path %s", res.Path)
	}
	// Mounting into it again is refused: it's not empty any more.
	if _, err := e.Mount(context.Background(), MountOptions{Worktree: w.ID, Dir: empty}); !errors.Is(err, ErrDirNotEmpty) {
		t.Errorf("second mount: %v", err)
	}
	if _, err := e.Mount(context.Background(), MountOptions{Worktree: store.NewID(store.PrefixWorktree)}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown worktree: %v", err)
	}
}

func TestAdopt(t *testing.T) {
	e := newEngine(t)
	r := checkoutRepo(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	head, _ := e.Head(w.ID)
	// Local differences, which the first sync will record.
	r.Write("README.md", "edited\n", 0o644)
	r.Write("scratch.txt", "new\n", 0o644)
	r.Write("debug.log", "ignored\n", 0o644)

	before := fullListing(t, r.Dir)
	res, err := e.Mount(context.Background(), MountOptions{Worktree: w.ID, Dir: r.Dir, Existing: true})
	if err != nil {
		t.Fatal(err)
	}
	if after := fullListing(t, r.Dir); !reflect.DeepEqual(before, after) {
		for p := range after {
			if before[p] != after[p] {
				t.Errorf("%s: %q became %q", p, before[p], after[p])
			}
		}
		for p := range before {
			if _, ok := after[p]; !ok {
				t.Errorf("%s removed", p)
			}
		}
	}
	if res.Kind != CheckoutAdopted || res.Path != r.Dir || res.Files != 0 {
		t.Errorf("result: %+v", res)
	}
	co, err := e.Checkout(res.ID)
	if err != nil {
		t.Fatal(err)
	}
	if co.Kind != CheckoutAdopted || co.Path != r.Dir || co.Pending != nil || !reflect.DeepEqual(co.Synced.Manifest, head.Manifest) {
		t.Errorf("record: %+v", co)
	}

	// Adopted again, by any worktree: refused.
	w2 := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	if _, err := e.Mount(context.Background(), MountOptions{Worktree: w2.ID, Dir: r.Dir, Existing: true}); err == nil || !strings.Contains(err.Error(), "already checkout "+res.ID) {
		t.Errorf("adopting twice: %v", err)
	}
	// A managed checkout of the same project can be adopted (by another
	// worktree), through a symbolic link to it too.
	managed := mount(t, e, MountOptions{Worktree: w.ID})
	link := filepath.Join(tempDir(t), "link")
	if err := os.Symlink(managed.Path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Mount(context.Background(), MountOptions{Worktree: w2.ID, Dir: link, Existing: true}); err == nil || !strings.Contains(err.Error(), "already checkout "+managed.ID) {
		t.Errorf("adopting a checkout through a link: %v", err)
	}

	// Not the top level, another project, no folder.
	if _, err := e.Mount(context.Background(), MountOptions{Worktree: w2.ID, Dir: r.Path("bin"), Existing: true}); !errors.Is(err, gitx.ErrNotTopLevel) {
		t.Errorf("adopting a subfolder: %v", err)
	}
	other := gittest.Init(t)
	other.Commit("x")
	if _, err := e.Mount(context.Background(), MountOptions{Worktree: w2.ID, Dir: other.Dir, Existing: true}); err == nil || !strings.Contains(err.Error(), "belongs to project") {
		t.Errorf("adopting another project: %v", err)
	}
	if _, err := e.Mount(context.Background(), MountOptions{Worktree: w2.ID, Existing: true}); err == nil {
		t.Error("adopting without a folder")
	}
	clone := filepath.Join(tempDir(t), "clone")
	git(t, r.Dir, "clone", "-q", "--no-checkout", r.Dir, clone)
	git(t, clone, "remote", "set-url", "origin", "https://example.com/proj.git")
	before = fullListing(t, clone)
	res2, err := e.Mount(context.Background(), MountOptions{Worktree: w2.ID, Dir: clone, Existing: true})
	if err != nil {
		t.Fatalf("adopting a clone of the same origin: %v", err)
	}
	if after := fullListing(t, clone); !reflect.DeepEqual(before, after) {
		t.Error("adopting the clone wrote to it")
	}
	if w2r, _ := e.Worktree(w2.ID); len(w2r.Checkouts) != 1 || w2r.Checkouts[0].ID != res2.ID {
		t.Errorf("checkouts: %+v", w2r.Checkouts)
	}
}

// prepareScript writes an executable script at p in r that records its
// folder and environment in a file named marker.
func prepareScript(r *gittest.Repo, p, marker string) {
	r.Write(p, "#!/bin/sh\nset -e\n{ pwd; echo \"$PAIRTREE_PROJECT\"; echo \"$PAIRTREE_CHECKOUT\"; echo \"$PAIRTREE_WORKTREE\"; cat .env; } > "+marker+"\n", 0o755)
}

func TestPrepare(t *testing.T) {
	e := newEngine(t)
	r := checkoutRepo(t)
	r.Write(".gitignore", "*.log\n.env\nprepared*\n", 0o644)
	r.Commit("ignore")
	r.Write(".env", "SECRET=1\n", 0o644)
	r.Write(".pairtree/linked", ".env\n", 0o644)
	prepareScript(r, ".pairtree/prepare", "prepared-pairtree")
	prepareScript(r, ".agents/prepare", "prepared-agents")
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	head, _ := e.Head(w.ID)

	res := mount(t, e, MountOptions{Worktree: w.ID})
	if res.Prepare != ".pairtree/prepare" || !slices.Equal(res.Linked, []string{".env"}) {
		t.Errorf("result: %+v", res)
	}
	got, err := os.ReadFile(filepath.Join(res.Path, "prepared-pairtree"))
	if err != nil {
		t.Fatal(err)
	}
	// It ran in the checkout, after the links were made.
	want := strings.Join([]string{res.Path, r.Dir, res.Path, w.ID, "SECRET=1"}, "\n") + "\n"
	if string(got) != want {
		t.Errorf("prepare saw:\n%s\nwant:\n%s", got, want)
	}
	if _, err := os.Stat(filepath.Join(res.Path, "prepared-agents")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf(".agents/prepare ran too: %v", err)
	}
	// What prepare made and the links are extra; the recorded files are
	// unchanged.
	disk := diskManifest(t, res.Path, true)
	delete(disk, "prepared-pairtree")
	delete(disk, ".env")
	if !reflect.DeepEqual(disk, manifestDisk(t, e, head.Manifest)) {
		t.Errorf("checkout differs from the head: %v", disk)
	}

	// Without .pairtree/prepare, .agents/prepare runs.
	os.Remove(r.Path(".pairtree/prepare"))
	res = mount(t, e, MountOptions{Worktree: w.ID})
	if res.Prepare != ".agents/prepare" {
		t.Errorf("prepare: %q", res.Prepare)
	}
	if _, err := os.Stat(filepath.Join(res.Path, "prepared-agents")); err != nil {
		t.Error(err)
	}

	// A .pairtree/prepare that isn't executable is not run, and
	// .agents/prepare isn't either.
	r.Write(".pairtree/prepare", "#!/bin/sh\ntouch prepared-plain\n", 0o644)
	res = mount(t, e, MountOptions{Worktree: w.ID})
	if res.Prepare != "" || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "not an executable file") {
		t.Errorf("result: %+v", res)
	}
	for _, f := range []string{"prepared-plain", "prepared-agents"} {
		if _, err := os.Stat(filepath.Join(res.Path, f)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: %v", f, err)
		}
	}

	// A failing prepare: the checkout exists, with an error.
	r.Write(".pairtree/prepare", "#!/bin/sh\necho preparing\necho broken >&2\nexit 3\n", 0o755)
	var out strings.Builder
	res, err = e.Mount(context.Background(), MountOptions{Worktree: w.ID, Output: &out})
	if !errors.Is(err, ErrSetup) || res == nil || !strings.Contains(err.Error(), "exit status 3") ||
		!strings.Contains(err.Error(), res.ID) {
		t.Fatalf("failing prepare: %+v, %v", res, err)
	}
	if out.String() != "preparing\nbroken\n" {
		t.Errorf("prepare's output: %q", out.String())
	}
	if gw, ref, err := e.CheckoutAt(res.Path); err != nil || gw.ID != w.ID || ref.ID != res.ID {
		t.Errorf("the checkout isn't listed: %v", err)
	}
	disk = diskManifest(t, res.Path, true)
	delete(disk, ".env")
	if !reflect.DeepEqual(disk, manifestDisk(t, e, head.Manifest)) {
		t.Errorf("checkout differs from the head: %v", disk)
	}
}

func TestLinked(t *testing.T) {
	e := newEngine(t)
	r := checkoutRepo(t)
	r.Write(".env", "SECRET=1\n", 0o644)
	r.Write("secrets/key", "k\n", 0o644)
	r.Write("node_modules/x/index.js", "x\n", 0o644)
	r.Write("cache/data", "c\n", 0o644)
	r.Write("local.conf", "mine\n", 0o644)
	r.Write("app.log", "log\n", 0o644)
	r.Write("conf/app.env", "x\n", 0o644)
	r.Write(":(glob)weird.log", "pathspec magic, if read as a pathspec\n", 0o644)
	r.Write(".git/info/exclude", "local.conf\n", 0o644) // only the project's own ignore rules
	r.Write(".pairtree/linked", strings.Join([]string{
		"# shared, ignored files",
		"",
		"  secrets/key  ",
		"cache/",
		"local.conf",
		"app.log",
		"app.log",
		":(glob)weird.log",
		"node_modules/",      // ignored only as a folder: a link isn't
		"README.md",          // already in the checkout
		"missing.env",        // not in the project
		"dirlink/c/deep.txt", // through a symbolic link in the checkout
		".env",               // not ignored
		"conf/app.env",       // not ignored, in a folder the checkout lacks
	}, "\n")+"\n", 0o644)
	r.Write(".agents/linked", "dangling\n", 0o644)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree

	res := mount(t, e, MountOptions{Worktree: w.ID})
	if want := []string{":(glob)weird.log", "app.log", "cache", "local.conf", "secrets/key"}; !slices.Equal(res.Linked, want) {
		t.Errorf("linked %v, want %v", res.Linked, want)
	}
	for _, p := range res.Linked {
		target, err := os.Readlink(filepath.Join(res.Path, p))
		if want := filepath.Join(r.Dir, p); err != nil || target != want {
			t.Errorf("%s -> %q, %v; want %s", p, target, err, want)
		}
	}
	for _, p := range []string{"node_modules", "missing.env", ".env", "conf"} {
		if _, err := os.Lstat(filepath.Join(res.Path, p)); err == nil {
			t.Errorf("%s was linked", p)
		}
	}
	for _, p := range []string{"README.md", "a/b/c/deep.txt"} {
		if fi, err := os.Lstat(filepath.Join(res.Path, p)); err != nil || !fi.Mode().IsRegular() {
			t.Errorf("%s replaced: %v %v", p, fi, err)
		}
	}
	warnings := strings.Join(res.Warnings, "\n")
	for _, want := range []string{
		"node_modules is not ignored", "README.md is already in the checkout", "missing.env is not in the project",
		"dirlink/c/deep.txt is below something", ".env is not ignored",
	} {
		if !strings.Contains(warnings, want) {
			t.Errorf("warnings lack %q:\n%s", want, warnings)
		}
	}
	if len(res.Warnings) != 6 {
		t.Errorf("warnings:\n%s", warnings)
	}
	// Git sees nothing new in the checkout.
	if st := git(t, res.Path, "status", "--porcelain"); st != "" {
		t.Errorf("status:\n%s", st)
	}

	// .agents/linked is used when there is no .pairtree/linked.
	os.Remove(r.Path(".pairtree/linked"))
	r.Write(".agents/linked", "app.log\n", 0o644)
	res = mount(t, e, MountOptions{Worktree: w.ID})
	if !slices.Equal(res.Linked, []string{"app.log"}) {
		t.Errorf("linked from .agents: %v", res.Linked)
	}
}

func TestLinkedRejectsUnsafeEntries(t *testing.T) {
	e := newEngine(t)
	r := checkoutRepo(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	for _, entry := range []string{
		"/etc/passwd", "../outside", "a/../../b", "a/./b", "a//b", ".git/config", "sub/.GIT/hooks",
		".pairtree/worktrees", ".PairTree", "./x", "..",
	} {
		r.Write(".pairtree/linked", "app.log\n"+entry+"\n", 0o644)
		_, err := e.Mount(context.Background(), MountOptions{Worktree: w.ID})
		if !errors.Is(err, ErrBadLinked) || !strings.Contains(err.Error(), "line 2") {
			t.Errorf("%q: %v", entry, err)
		}
	}
	// Nothing was written: no checkout folder, no exclude line.
	if _, err := os.Stat(r.Path(".pairtree/worktrees")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("checkouts folder: %v", err)
	}
	data, _ := os.ReadFile(r.Path(".git/info/exclude"))
	if strings.Contains(string(data), ExcludeLines[0]) {
		t.Error("exclude written")
	}
	if w2, _ := e.Worktree(w.ID); len(w2.Checkouts) != 0 {
		t.Errorf("checkouts: %+v", w2.Checkouts)
	}
}

func TestEnsureExcluded(t *testing.T) {
	gittest.Setup(t)
	ctx := context.Background()
	r := gittest.Init(t)
	r.Commit("x")
	repo, err := gitx.Open(ctx, r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	// No trailing newline, and no info folder at all.
	os.RemoveAll(r.Path(".git/info"))
	for i, want := range []bool{true, false} {
		if added, err := EnsureExcluded(ctx, repo); err != nil || added != want {
			t.Fatalf("call %d: %v %v", i, added, err)
		}
	}
	r.Write(".git/info/exclude", "*.tmp", 0o644)
	EnsureExcluded(ctx, repo)
	EnsureExcluded(ctx, repo)
	if data, _ := os.ReadFile(r.Path(".git/info/exclude")); string(data) != "*.tmp\n"+strings.Join(ExcludeLines, "\n")+"\n" {
		t.Errorf("exclude: %q", data)
	}
	// Lines without the trailing slash count.
	var bare []string
	for _, l := range ExcludeLines {
		bare = append(bare, strings.TrimSuffix(l, "/"))
	}
	r.Write(".git/info/exclude", strings.Join(bare, "\n")+"\n", 0o644)
	if added, _ := EnsureExcluded(ctx, repo); added {
		t.Error("added beside lines without slashes")
	}

	// A linked worktree, whose .git is a file: the line goes in the
	// common folder's info/exclude, where Git reads it.
	linked := filepath.Join(tempDir(t), "linked")
	r.Git("worktree", "add", "-q", "--detach", linked)
	if fi, err := os.Lstat(filepath.Join(linked, ".git")); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf(".git in a linked worktree: %v %v", fi, err)
	}
	r.Write(".git/info/exclude", "", 0o644)
	lrepo, err := gitx.Open(ctx, linked)
	if err != nil {
		t.Fatal(err)
	}
	if added, err := EnsureExcluded(ctx, lrepo); err != nil || !added {
		t.Fatalf("linked worktree: %v %v", added, err)
	}
	if n := excludeCount(t, r.Path(".git")); n != 1 {
		t.Errorf("common exclude has the line %d times", n)
	}
	if err := os.MkdirAll(filepath.Join(linked, ".pairtree/worktrees/x"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(linked, ".pairtree/worktrees/x/f"), []byte("x"), 0o644)
	if st := git(t, linked, "status", "--porcelain"); st != "" {
		t.Errorf("status in the linked worktree:\n%s", st)
	}
}

func TestMountFromLinkedWorktree(t *testing.T) {
	e := newEngine(t)
	r := checkoutRepo(t)
	linked := filepath.Join(tempDir(t), "linked")
	r.Git("worktree", "add", "-q", "-b", "side", linked)
	if err := os.WriteFile(filepath.Join(linked, "side.txt"), []byte("side\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w := create(t, e, CreateOptions{Repo: linked, FromWorkingCopy: true}).Worktree
	head, _ := e.Head(w.ID)
	res := mount(t, e, MountOptions{Worktree: w.ID})
	// In the main working copy, never in a linked one (which `workspace
	// remove` deletes).
	if want := filepath.Join(r.Dir, ".pairtree", "worktrees", w.ID); res.Path != want {
		t.Errorf("path %s, want %s", res.Path, want)
	}
	wantTree(t, e, res.Path, head.Manifest)
	if got := git(t, res.Path, "remote", "get-url", "local"); got != r.Dir {
		t.Errorf("local: %s", got)
	}
	if n := excludeCount(t, r.Path(".git")); n != 1 {
		t.Errorf("common exclude has the line %d times", n)
	}
}

func TestMountEmptyRepository(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o755)
	w := create(t, e, CreateOptions{Repo: r.Dir, FromWorkingCopy: true}).Worktree
	head, _ := e.Head(w.ID)
	res := mount(t, e, MountOptions{Worktree: w.ID})
	wantTree(t, e, res.Path, head.Manifest)
	if st := git(t, res.Path, "status", "--porcelain"); st != "?? a.txt" {
		t.Errorf("status: %q", st)
	}
}

func TestMountInterrupted(t *testing.T) {
	e := newEngine(t)
	r := checkoutRepo(t)
	r.Write(".pairtree/prepare", "#!/bin/sh\ntouch prepared\n", 0o755)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	head, _ := e.Head(w.ID)
	stop := errors.New("stopped")
	stopAt := func(step string) {
		e.step = func(name string) error {
			if name == step {
				return stop
			}
			return nil
		}
	}
	parent := r.Path(".pairtree/worktrees")
	listed := func() []CheckoutRef {
		w2, err := e.Worktree(w.ID)
		if err != nil {
			t.Fatal(err)
		}
		return w2.Checkouts
	}
	// Before the files are in place, a failure leaves nothing behind.
	for _, step := range []string{"clone", "materialize", "link", "place"} {
		stopAt(step)
		if _, err := e.Mount(context.Background(), MountOptions{Worktree: w.ID}); !errors.Is(err, stop) {
			t.Fatalf("%s: %v", step, err)
		}
		if got := listed(); len(got) != 0 {
			t.Errorf("%s: checkouts %+v", step, got)
		}
		if ents, _ := os.ReadDir(parent); len(ents) != 0 {
			t.Errorf("%s: left behind: %v", step, ents)
		}
		if ents, _ := os.ReadDir(r.Path(".pairtree/staging")); len(ents) != 0 {
			t.Errorf("%s: staging left behind: %v", step, ents)
		}
		if ents, _ := os.ReadDir(filepath.Join(e.s.Root(), "checkouts")); len(ents) != 0 {
			t.Errorf("%s: records left behind: %v", step, ents)
		}
	}
	// After, the files stay where they are (they may be listed already),
	// and the error says so. The next mount picks another name.
	for i, step := range []string{"record", "register"} {
		stopAt(step)
		_, err := e.Mount(context.Background(), MountOptions{Worktree: w.ID})
		if !errors.Is(err, stop) || !strings.Contains(err.Error(), "left at") {
			t.Fatalf("%s: %v", step, err)
		}
		if got := listed(); len(got) != 0 {
			t.Errorf("%s: checkouts %+v", step, got)
		}
		if ents, _ := os.ReadDir(parent); len(ents) != i+1 {
			t.Errorf("%s: folders %v", step, ents)
		}
	}
	for _, step := range []string{"prepare"} {
		stopAt(step)
		res, err := e.Mount(context.Background(), MountOptions{Worktree: w.ID})
		if !errors.Is(err, stop) || !errors.Is(err, ErrSetup) || res == nil {
			t.Fatalf("%s: %+v %v", step, res, err)
		}
		if _, _, err := e.CheckoutAt(res.Path); err != nil {
			t.Errorf("%s: %v", step, err)
		}
		wantTree(t, e, res.Path, head.Manifest)
	}
	e.step = nil
	res := mount(t, e, MountOptions{Worktree: w.ID})
	if _, err := os.Stat(filepath.Join(res.Path, "prepared")); err != nil {
		t.Error(err)
	}
	if got := listed(); len(got) != 2 {
		t.Errorf("checkouts %+v", got)
	}
}

// A file saved in the target folder while the mount works is never
// replaced or removed: the mount fails instead.
func TestMountRaceForTheFolder(t *testing.T) {
	e := newEngine(t)
	r := checkoutRepo(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	dir := tempDir(t)
	e.step = func(name string) error {
		if name == "place" {
			return os.WriteFile(filepath.Join(dir, "mine.txt"), []byte("mine\n"), 0o644)
		}
		return nil
	}
	if _, err := e.Mount(context.Background(), MountOptions{Worktree: w.ID, Dir: dir}); !errors.Is(err, ErrDirNotEmpty) {
		t.Fatalf("mount: %v", err)
	}
	if got := diskManifest(t, dir, false); !reflect.DeepEqual(got, map[string]string{"mine.txt": "file:100644:mine\n"}) {
		t.Errorf("folder: %v", got)
	}
	ents, _ := os.ReadDir(filepath.Dir(dir))
	for _, ent := range ents {
		if strings.Contains(ent.Name(), ".pairtree-") {
			t.Errorf("staging folder left behind: %s", ent.Name())
		}
	}
	if w2, _ := e.Worktree(w.ID); len(w2.Checkouts) != 0 {
		t.Errorf("checkouts: %+v", w2.Checkouts)
	}
}

func TestMountedListedInWorktreeJSON(t *testing.T) {
	e := newEngine(t)
	r := checkoutRepo(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	res := mount(t, e, MountOptions{Worktree: w.ID})
	// Attaching rewrites worktree.json and keeps the list.
	thread := newThread(t, e)
	if _, _, err := e.Attach(context.Background(), w.ID, thread); err != nil {
		t.Fatal(err)
	}
	wts, err := e.ListWorktrees(thread)
	if err != nil || len(wts) != 1 || !reflect.DeepEqual(wts[0].Checkouts, []CheckoutRef{{res.ID, res.Path}}) {
		t.Errorf("list: %+v %v", wts, err)
	}
	// A record no worktree lists is not a checkout.
	orphan := Checkout{ID: store.NewID(store.PrefixCheckout), Worktree: w.ID, Path: "/nowhere", Kind: CheckoutAdopted}
	p, _ := e.s.CheckoutPath(orphan.ID)
	if err := e.s.WriteJSON(p, orphan); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.CheckoutAt("/nowhere"); !errors.Is(err, ErrNotFound) {
		t.Errorf("orphan found: %v", err)
	}
}

func TestMountGitSettings(t *testing.T) {
	e := newEngine(t)
	r := checkoutRepo(t)
	// A separate push URL, and two for upstream.
	r.Git("remote", "set-url", "--push", "origin", "https://push.example.com/proj.git")
	r.Git("remote", "set-url", "--add", "--push", "upstream", "git@example.com:up/a.git")
	r.Git("remote", "set-url", "--add", "--push", "upstream", "git@example.com:up/b.git")
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	// An explicit push URL equal to the URL keeps pushInsteadOf away; a
	// rule in the project's own config applies to the checkout too, and
	// one the checkout sees as well isn't applied twice over.
	r.Git("remote", "add", "explicit", "https://fetch.example.com/repo")
	r.Git("remote", "set-url", "--push", "explicit", "https://fetch.example.com/repo")
	r.Git("remote", "add", "implicit", "https://fetch.example.com/other")
	r.Git("remote", "add", "local-rule", "https://local.example.com/x")
	r.Git("config", "url.https://pushed.example.com/.pushInsteadOf", "https://local.example.com/")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url.https://push.example.com/.pushInsteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://fetch.example.com/")
	w = create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	res := mount(t, e, MountOptions{Worktree: w.ID})
	if len(res.Warnings) != 0 {
		t.Errorf("warnings: %v", res.Warnings)
	}
	for _, name := range []string{"explicit", "implicit", "local-rule"} {
		for _, args := range [][]string{{"--all"}, {"--push", "--all"}} {
			args = append([]string{"remote", "get-url"}, append(args, name)...)
			if got, want := git(t, res.Path, args...), git(t, r.Dir, args...); got != want {
				t.Errorf("%v: %q, want %q", args, got, want)
			}
		}
	}
	if got := git(t, res.Path, "remote", "get-url", "--push", "local-rule"); got != "https://pushed.example.com/x" {
		t.Errorf("the project's own pushInsteadOf: %s", got)
	}
	// A clone names its remote after clone.defaultRemoteName.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "clone.defaultRemoteName")
	t.Setenv("GIT_CONFIG_VALUE_0", "source")
	res = mount(t, e, MountOptions{Worktree: w.ID})
	if got := git(t, res.Path, "remote"); got != "explicit\nimplicit\nlocal\nlocal-rule\norigin\nupstream" {
		t.Errorf("remotes: %q", got)
	}
	for _, name := range []string{"origin", "upstream", "local"} {
		want := r.Dir
		if name != "local" {
			want = git(t, r.Dir, "remote", "get-url", "--push", "--all", name)
		}
		if got := git(t, res.Path, "remote", "get-url", "--push", "--all", name); got != want {
			t.Errorf("%s pushes to %q, want %q", name, got, want)
		}
	}
	if got := git(t, res.Path, "remote", "get-url", "origin"); got != "https://example.com/proj.git" {
		t.Errorf("origin fetches from %s", got)
	}
}

func TestMountRefusesUnignoredFolder(t *testing.T) {
	e := newEngine(t)
	r := checkoutRepo(t)
	r.Write(".gitignore", "!/.pairtree/worktrees/\n", 0o644)
	r.Commit("unignore")
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	if _, err := e.Mount(context.Background(), MountOptions{Worktree: w.ID}); err == nil || !strings.Contains(err.Error(), "un-ignores") {
		t.Fatalf("mount: %v", err)
	}
	if ents, _ := os.ReadDir(r.Path(".pairtree/worktrees")); len(ents) != 0 {
		t.Errorf("left behind: %v", ents)
	}
	// Ignored as a file, but not as the folder it will be.
	r.Write(".gitignore", "*\n!*/\n", 0o644)
	r.Commit("everything but folders")
	if _, err := e.Mount(context.Background(), MountOptions{Worktree: w.ID}); err == nil || !strings.Contains(err.Error(), "un-ignores") {
		t.Fatalf("mount with folders un-ignored: %v", err)
	}
	if ents, _ := os.ReadDir(r.Path(".pairtree/worktrees")); len(ents) != 0 {
		t.Errorf("left behind: %v", ents)
	}
	// A new folder inside the project, ignored by a pattern that matches
	// only folders.
	r.Write(".gitignore", "/checkouts/\n", 0o644)
	r.Commit("checkouts")
	mount(t, e, MountOptions{Worktree: w.ID, Dir: r.Path("checkouts")})
	// Outside the project, the project's rules don't matter.
	mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(tempDir(t), "co")})

	// A line with a leading space excludes nothing, so it doesn't count.
	r2 := checkoutRepo(t)
	r2.Write(".git/info/exclude", " /.pairtree/\n", 0o644)
	repo, _ := gitx.Open(context.Background(), r2.Dir)
	if added, err := EnsureExcluded(context.Background(), repo); err != nil || !added {
		t.Errorf("leading space: %v %v", added, err)
	}
	// A later negation un-ignores it: the line goes at the end again.
	r2.Write(".git/info/exclude", "/.pairtree/\n!/.pairtree/\n", 0o644)
	if added, err := EnsureExcluded(context.Background(), repo); err != nil || !added {
		t.Errorf("after a negation: %v %v", added, err)
	}
	if added, _ := EnsureExcluded(context.Background(), repo); added {
		t.Error("added twice")
	}
	if err := os.MkdirAll(r2.Path(".pairtree/worktrees/x"), 0o755); err != nil {
		t.Fatal(err)
	}
	r2.Write(".pairtree/worktrees/x/f", "x", 0o644)
	if st := r2.Git("status", "--porcelain"); st != "" {
		t.Errorf("status: %q", st)
	}
}

func TestMountRefusesSpecialFiles(t *testing.T) {
	e := newEngine(t)
	r := checkoutRepo(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	fifo := filepath.Join(tempDir(t), "fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Mount(context.Background(), MountOptions{Worktree: w.ID, Dir: fifo}); !errors.Is(err, ErrDirNotEmpty) {
		t.Errorf("FIFO: %v", err)
	}
	// One at the default path: the checkout is named after itself.
	if err := os.MkdirAll(r.Path(".pairtree/worktrees"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(r.Path(".pairtree/worktrees/"+w.ID), 0o644); err != nil {
		t.Fatal(err)
	}
	res := mount(t, e, MountOptions{Worktree: w.ID})
	if filepath.Base(res.Path) != res.ID {
		t.Errorf("path %s", res.Path)
	}
	dangling := filepath.Join(tempDir(t), "dangling")
	os.Symlink("nowhere", dangling)
	if _, err := e.Mount(context.Background(), MountOptions{Worktree: w.ID, Dir: dangling}); !errors.Is(err, ErrDirNotEmpty) {
		t.Errorf("dangling link: %v", err)
	}
	// A link to an empty folder: the checkout goes in the folder, and
	// the link stays.
	target := tempDir(t)
	link := filepath.Join(tempDir(t), "link")
	os.Symlink(target, link)
	res = mount(t, e, MountOptions{Worktree: w.ID, Dir: link})
	if res.Path != target {
		t.Errorf("path %s, want %s", res.Path, target)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		t.Errorf("link replaced: %v %v", fi, err)
	}
}

// On a file system that ignores letter case, a mount refuses a worktree
// whose paths, or whose conflicts' other sides, are spelled alike but for
// case, with sync's diagnostic, and leaves nothing behind.
func TestMountRefusesCaseCollisions(t *testing.T) {
	e := newEngine(t)
	o := syncRepo(t)
	// The fixtures need a file system that tells foo and Foo apart; the
	// refusal is then tested by assuming one that doesn't.
	if caseInsensitive(o.Dir) {
		t.Skip("the test folder's file system ignores letter case")
	}
	o.Write("Mod.txt", "other\n", 0o644)
	o.Write("dir/Sub/c", "c\n", 0o644)
	o.Commit("collide")
	own := create(t, e, CreateOptions{Repo: o.Dir}).Worktree

	// Modify/delete conflicts at foo and Foo whose ours is absent: the
	// worktree's own files don't collide, the other sides do.
	r := syncRepo(t)
	r.Write("foo", "foo\n", 0o644)
	r.Write("Foo", "Foo\n", 0o644)
	r.Commit("theirs")
	w, a, b := twoCheckouts(t, e, r)
	write(t, a, "foo", "foo from a\n", 0o644)
	write(t, a, "Foo", "Foo from a\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	os.Remove(filepath.Join(b, "foo"))
	os.Remove(filepath.Join(b, "Foo"))
	wantConflictsMade(t, doSync(t, e, b, SyncOptions{}), "Foo", "foo")

	exactNames(t)
	for _, c := range []struct {
		name, wt, want string
		r              *gittest.Repo
	}{
		{"own paths", own.ID, "the worktree has both ", o},
		{"other sides", w.ID, ConflictsDir + " holds the other sides", r},
	} {
		for _, dir := range []string{"", filepath.Join(tempDir(t), "c")} {
			before := names(t, c.r.Path(".pairtree/worktrees"))
			_, err := e.Mount(context.Background(), MountOptions{Worktree: c.wt, Dir: dir})
			if !errors.Is(err, ErrCantSync) || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "then mount again") {
				t.Fatalf("%s, dir %q: %v", c.name, dir, err)
			}
			if after := names(t, c.r.Path(".pairtree/worktrees")); !slices.Equal(before, after) {
				t.Errorf("%s: checkout folders %v, were %v", c.name, after, before)
			}
			if staging := names(t, c.r.Path(".pairtree/staging")); len(staging) != 0 {
				t.Errorf("%s: staging left %v", c.name, staging)
			}
			if dir != "" {
				if ents, err := os.ReadDir(filepath.Dir(dir)); err != nil || len(ents) != 0 {
					t.Errorf("%s: left %v %v", c.name, ents, err)
				}
			}
			if w2, _ := e.Worktree(c.wt); len(w2.Checkouts) != map[string]int{own.ID: 0, w.ID: 2}[c.wt] {
				t.Errorf("%s: checkouts %+v", c.name, w2.Checkouts)
			}
		}
	}

	// A file system that tells them apart mounts them.
	assumeCaseInsensitive = false
	mount(t, e, MountOptions{Worktree: own.ID})
	c := mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(tempDir(t), "c")})
	if !slices.Equal(c.Conflicts, []string{"Foo", "foo"}) {
		t.Errorf("mounted %+v", c)
	}
}

// names lists the folder dir, or nothing if it is missing.
func names(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	var out []string
	for _, ent := range ents {
		out = append(out, ent.Name())
	}
	return out
}

// A mount asks of its staging folder what a sync asks of a checkout's .git.
func TestFoundInOtherCase(t *testing.T) {
	dir := tempDir(t)
	for _, p := range []string{".git", "co_x", "co_x/.git"} {
		if err := os.Mkdir(filepath.Join(dir, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := foundInOtherCase(filepath.Join(dir, "co_x")), caseInsensitive(dir); got != want {
		t.Errorf("staging %v, .git %v", got, want)
	}
	if foundInOtherCase(filepath.Join(dir, "123")) || foundInOtherCase(filepath.Join(dir, "missing")) {
		t.Error("found a name without letters, or a missing one")
	}
}

func TestMountUnbornAfterFirstCommit(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	w := create(t, e, CreateOptions{Repo: r.Dir, FromWorkingCopy: true}).Worktree
	r.Write("b.txt", "b\n", 0o644)
	r.Commit("first")
	res := mount(t, e, MountOptions{Worktree: w.ID})
	if got := git(t, res.Path, "symbolic-ref", "HEAD"); got != "refs/heads/"+w.ID {
		t.Errorf("HEAD: %s", got)
	}
	if out, err := exec.Command("git", "-C", res.Path, "rev-parse", "--verify", "-q", "HEAD").CombinedOutput(); err == nil {
		t.Errorf("HEAD has a commit: %s", out)
	}
	if st := git(t, res.Path, "status", "--porcelain"); st != "?? a.txt" {
		t.Errorf("status: %q", st)
	}
}

func TestMountStagingIsPrivateAndIgnored(t *testing.T) {
	e := newEngine(t)
	r := checkoutRepo(t)
	r.Write(".gitignore", "/checkouts/\n", 0o644)
	r.Commit("checkouts")
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	checked := false
	e.step = func(name string) error {
		if name != "place" {
			return nil
		}
		checked = true
		ents, err := os.ReadDir(r.Path(".pairtree/staging"))
		if err != nil || len(ents) != 1 {
			t.Errorf("staging: %v %v", ents, err)
		} else if fi, err := os.Stat(r.Path(".pairtree/staging/" + ents[0].Name())); err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("staging folder: %v %v", fi, err)
		}
		if st := r.Git("status", "--porcelain", "--untracked-files=all"); st != "" {
			t.Errorf("the project shows the staging folder:\n%s", st)
		}
		return nil
	}
	res := mount(t, e, MountOptions{Worktree: w.ID, Dir: r.Path("checkouts")})
	if !checked {
		t.Fatal("place step not reached")
	}
	e.step = nil
	// A new folder gets the umask's permissions, like the folder mkdir
	// makes next to it.
	probe := r.Path("probe")
	if err := os.Mkdir(probe, 0o777); err != nil {
		t.Fatal(err)
	}
	want, _ := os.Stat(probe)
	if fi, err := os.Stat(res.Path); err != nil || fi.Mode().Perm() != want.Mode().Perm() {
		t.Errorf("new checkout folder: %v %v, want %v", fi, err, want.Mode())
	}
	// An existing empty folder keeps its permissions.
	private := filepath.Join(tempDir(t), "private")
	if err := os.Mkdir(private, 0o700); err != nil {
		t.Fatal(err)
	}
	os.Chmod(private, 0o710)
	res = mount(t, e, MountOptions{Worktree: w.ID, Dir: private})
	if fi, err := os.Stat(res.Path); err != nil || fi.Mode().Perm() != 0o710 {
		t.Errorf("existing folder: %v %v", fi, err)
	}
}

// A rewrite rule that applies again to its own result makes the checkout's
// URLs differ: the warning names the remote, never a URL, which can hold
// credentials.
func TestMountRewriteWarningHidesURLs(t *testing.T) {
	e := newEngine(t)
	r := checkoutRepo(t)
	r.Git("remote", "add", "secret", "https://user:tok3n@fetch.example.com/repo")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url.https://user:tok3n@fetch.example.com/x/.insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://user:tok3n@fetch.example.com/")
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	res := mount(t, e, MountOptions{Worktree: w.ID})
	all := strings.Join(res.Warnings, "\n")
	if !strings.Contains(all, "remote secret ") || strings.Contains(all, "tok3n") {
		t.Errorf("warnings: %q", all)
	}
}

// tempDir returns a new temporary folder with symlinks in its path
// resolved. On macOS the temporary folder is under /var, a link to
// /private/var, and Pairtree records checkout paths resolved.
func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
