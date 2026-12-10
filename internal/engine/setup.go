package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// GeneratedDirs are the folders Pairtree generates inside a project's or
// checkout's .pairtree/ folder: managed checkouts, a mount's staging
// folder, a sync's displacement and rescue slots, and conflicts' other
// sides. Git is told to ignore them (EnsureExcluded) and every scan skips
// them. Everything else in .pairtree/ (prepare, linked, settings.json) is
// a project file, recorded and committed like any other.
var GeneratedDirs = []string{"worktrees", "staging", "displaced", "rescued", "conflicts"}

// ExcludeLines are the lines Pairtree keeps in .git/info/exclude in a
// project and in its checkouts, one per generated folder:
// /.pairtree/worktrees/ and so on.
var ExcludeLines = func() []string {
	out := make([]string, len(GeneratedDirs))
	for i, d := range GeneratedDirs {
		out[i] = "/" + PairtreeDir + "/" + d + "/"
	}
	return out
}()

// broadExcludeLine is the line earlier versions added, which hid the whole
// .pairtree/ folder, project files included. EnsureExcluded replaces it.
const broadExcludeLine = "/" + PairtreeDir + "/"

// JJDir is jj's metadata folder at a repository's top level. It is
// reserved like the generated folders: never recorded or written.
const JJDir = ".jj"

// IsGenerated reports whether the slash-separated path p is one of
// Pairtree's generated folders or inside one (see GeneratedDirs), or is
// jj's top-level .jj or inside it (see IsJJ). Letter case is ignored, as
// a case-insensitive file system would. Such paths are never recorded,
// written or linked.
func IsGenerated(p string) bool {
	if IsJJ(p) {
		return true
	}
	first, rest, ok := strings.Cut(p, "/")
	if !ok || !strings.EqualFold(first, PairtreeDir) {
		return false
	}
	second, _, _ := strings.Cut(rest, "/")
	for _, g := range GeneratedDirs {
		if strings.EqualFold(second, g) {
			return true
		}
	}
	return false
}

// IsJJ reports whether the slash-separated path p is a top-level .jj (in
// any letter case) or inside one: jj's metadata, which a colocated jj
// repository keeps beside .git (docs/DESIGN.md, "jj checkouts").
func IsJJ(p string) bool {
	first, _, _ := strings.Cut(p, "/")
	return strings.EqualFold(first, JJDir)
}

// EnsureExcluded makes the repository's info/exclude ignore Pairtree's
// generated folders (ExcludeLines). A line /.pairtree/ (or /.pairtree),
// which would also hide the project files in .pairtree/, is replaced in
// place by them. A line counts only if no negation ("!") follows it, since
// that may un-ignore the folder; a missing line is added at the end, where
// it wins. The file is replaced atomically. It works through a .git file
// (a gitdir pointer): the file is wherever `git rev-parse --git-path`
// puts it. It reports whether it changed the file.
func EnsureExcluded(ctx context.Context, repo *gitx.Repo) (bool, error) {
	return ensureExcluded(ctx, repo, ExcludeLines)
}

// ensureExcluded makes the repository's info/exclude hold each of want,
// as EnsureExcluded describes.
func ensureExcluded(ctx context.Context, repo *gitx.Repo, want []string) (bool, error) {
	path, err := repo.GitPath(ctx, "info/exclude")
	if err != nil {
		return false, err
	}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	text := string(data)
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if text == "" {
		lines = nil
	}
	changed := false
	var out []string
	for _, line := range lines {
		// Git drops trailing spaces from a pattern, but not leading ones.
		if t := strings.TrimRight(line, " "); t == broadExcludeLine || t == strings.TrimSuffix(broadExcludeLine, "/") {
			out = append(out, ExcludeLines...)
			changed = true
			continue
		}
		out = append(out, line)
	}
	for _, want := range want {
		found := false
		for _, line := range out {
			switch t := strings.TrimRight(line, " "); {
			case t == want || t == strings.TrimSuffix(want, "/"):
				found = true
			case strings.HasPrefix(t, "!"):
				found = false
			}
		}
		if !found {
			out = append(out, want)
			changed = true
		}
	}
	if !changed {
		return false, nil
	}
	if err := writeFileAtomic(path, []byte(strings.Join(out, "\n")+"\n")); err != nil {
		return false, err
	}
	return true, nil
}

// writeFileAtomic replaces the file at path, outside PairDB, with data: a
// temporary file in the same folder, fsynced, renamed over it, and the
// folder fsynced. The file keeps its permissions, or gets the umask's.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return err
	}
	keep := fs.FileMode(0)
	st, err := os.Stat(path)
	if err == nil {
		keep = st.Mode().Perm()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	tmp := filepath.Join(dir, "."+filepath.Base(path)+".pairtree-"+store.NewID(store.PrefixOp))
	// Created with the umask's permissions, then given the old file's.
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			os.Remove(tmp)
		}
	}()
	_, err = f.Write(data)
	if err == nil && keep != 0 {
		err = f.Chmod(keep)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	return store.SyncDir(dir)
}

// Files in a project that set up its managed checkouts, in order of
// preference: the first that exists is used.
var (
	LinkedFiles  = []string{PairtreeDir + "/linked", ".agents/linked"}
	PrepareFiles = []string{PairtreeDir + "/prepare", ".agents/prepare"}
)

// ErrBadLinked is returned for a linked list with an unsafe entry.
var ErrBadLinked = errors.New("unsafe entry")

// readLinked reads the project's list of files to link into a managed
// checkout: .pairtree/linked, else .agents/linked. It returns the file it
// read, relative to the project, and its paths, sorted. Each line is a
// path relative to the project; blank lines and lines starting with # are
// skipped, and surrounding spaces and a trailing slash are dropped. An
// entry that could land outside the checkout or inside its repository or
// Pairtree's folder (absolute, with "..", "." or empty components, a .git
// component in any letter case, or a first component of .pairtree) fails
// the whole list.
func readLinked(project string) (string, []string, error) {
	for _, name := range LinkedFiles {
		data, err := os.ReadFile(filepath.Join(project, filepath.FromSlash(name)))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", nil, err
		}
		paths, err := parseLinked(data)
		if err != nil {
			return "", nil, fmt.Errorf("%s: %w", name, err)
		}
		return name, paths, nil
	}
	return "", nil, nil
}

func parseLinked(data []byte) ([]string, error) {
	var paths []string
	for i, line := range strings.Split(string(data), "\n") {
		p := strings.TrimSpace(line)
		if p == "" || strings.HasPrefix(p, "#") {
			continue
		}
		bad := func(why string) error {
			return fmt.Errorf("line %d: %w %q: %s", i+1, ErrBadLinked, p, why)
		}
		if strings.HasPrefix(p, "/") || filepath.IsAbs(p) {
			return nil, bad("paths must be relative to the project")
		}
		p = strings.TrimSuffix(p, "/")
		if err := CheckPath(p); err != nil {
			return nil, bad(`paths can't have "..", "." or empty parts, or a .git part`)
		}
		if first, _, _ := strings.Cut(p, "/"); strings.EqualFold(first, PairtreeDir) {
			return nil, bad("Pairtree's own folder can't be linked")
		}
		if IsJJ(p) {
			return nil, bad("jj's .jj folder can't be linked")
		}
		paths = append(paths, p)
	}
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

// prepare runs the project's prepare script in a new managed checkout.
// The caller holds the checkout's lock.
func (e *Engine) prepare(ctx context.Context, co *Checkout, proj *gitx.Repo, out io.Writer, res *Mounted) error {
	if err := e.atStep("prepare"); err != nil {
		return err
	}
	script, warn := findPrepare(proj.Dir)
	if warn != "" {
		res.Warnings = append(res.Warnings, warn)
	}
	if script == "" {
		return nil
	}
	res.Prepare = script
	if out == nil {
		out = io.Discard
	}
	cmd := exec.CommandContext(ctx, filepath.Join(proj.Dir, filepath.FromSlash(script)))
	cmd.Dir = co.Path
	cmd.Env = append(gitx.Env(),
		"PAIRTREE_PROJECT="+proj.Dir,
		"PAIRTREE_CHECKOUT="+co.Path,
		"PAIRTREE_WORKTREE="+co.Worktree,
	)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s failed: %w", script, err)
	}
	return nil
}

// findPrepare returns the project's prepare script, relative to the
// project: .pairtree/prepare, else .agents/prepare. The first that exists
// is the one: if it isn't an executable file, nothing runs, and warn says
// why.
func findPrepare(project string) (script, warn string) {
	for _, name := range PrepareFiles {
		st, err := os.Stat(filepath.Join(project, filepath.FromSlash(name)))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", fmt.Sprintf("%s: %v; not run", name, err)
		}
		if !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
			return "", fmt.Sprintf("%s is not an executable file; not run", name)
		}
		return name, ""
	}
	return "", ""
}

// link symlinks each path into the new checkout clone, pointing at the
// project's copy, and returns the paths it linked. A path is skipped, with
// a warning, if the project has nothing there, if the checkout already
// has something there or a folder above it isn't a folder, if it is at
// or below one of files' submodules, or if Git doesn't ignore the link
// in the checkout (a sync would record it).
func link(ctx context.Context, proj, clone *gitx.Repo, linkedFile string, paths []string, files Manifest, warnings *[]string) (linked []string, err error) {
	if len(paths) == 0 {
		return nil, nil
	}
	warn := func(p, why string) {
		*warnings = append(*warnings, fmt.Sprintf("%s: %s %s; not linked", linkedFile, p, why))
	}
	t, err := newTree(clone.Dir)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := t.close(); err == nil && cerr != nil {
			err = cerr
		}
	}()
	var made []string
	belowGitlink := func(p string) bool {
		for a := p; a != ""; a = parentPath(a) {
			if ent, ok := files[a]; ok && ent.Type == TypeGitlink {
				return true
			}
		}
		return false
	}
	for _, p := range paths {
		if belowGitlink(p) {
			warn(p, "is a submodule's folder or below one")
			continue
		}
		target := filepath.Join(proj.Dir, filepath.FromSlash(p))
		if _, err := os.Lstat(target); errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			warn(p, "is not in the project")
			continue
		} else if err != nil {
			return nil, err
		}
		d, name := splitPath(p)
		if err := t.evict(d); err != nil {
			return nil, err
		}
		r, err := t.dir(d, true)
		if errors.Is(err, errNotFolder) {
			warn(p, "is below something in the checkout that isn't a folder")
			continue
		} else if err != nil {
			return nil, err
		}
		if _, err := r.Lstat(name); err == nil {
			warn(p, "is already in the checkout")
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if err := r.Symlink(target, name); err != nil {
			return nil, err
		}
		t.dirty[d] = true
		made = append(made, p)
	}
	// Only now does Git see each link as what it is: a pattern that ends
	// in a slash matches a folder, not a link to one.
	ignored, err := clone.Ignored(ctx, made)
	if err != nil {
		return nil, err
	}
	for _, p := range made {
		if ignored[p] {
			linked = append(linked, p)
			continue
		}
		d, name := splitPath(p)
		if err := t.evict(d); err != nil {
			return nil, err
		}
		r, err := t.dir(d, false)
		if err != nil {
			return nil, err
		}
		if err := r.Remove(name); err != nil {
			return nil, err
		}
		t.dirty[d] = true
		if err := t.prune(d); err != nil {
			return nil, err
		}
		warn(p, "is not ignored in the checkout (as a symbolic link), so a sync would record it")
	}
	return linked, nil
}
