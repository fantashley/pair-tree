package engine

import (
	"bytes"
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
)

// ExcludeLine is the line Pairtree adds to .git/info/exclude in a project
// and in its managed checkouts, so Git (and Pairtree's own scans) ignore
// the checkouts below the project and Pairtree's working folders.
const ExcludeLine = "/" + PairtreeDir + "/"

// EnsureExcluded adds ExcludeLine to the repository's info/exclude, unless
// a line there already excludes /.pairtree. It works through a .git file
// (a gitdir pointer): the file is wherever `git rev-parse --git-path`
// puts it. It reports whether it added the line.
func EnsureExcluded(ctx context.Context, repo *gitx.Repo) (bool, error) {
	path, err := repo.GitPath(ctx, "info/exclude")
	if err != nil {
		return false, err
	}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	// The line counts if no negation follows it, since a later "!"
	// pattern may un-ignore the folder; then the line is added again, at
	// the end, where it wins.
	found := false
	for _, line := range strings.Split(string(data), "\n") {
		// Git drops trailing spaces from a pattern, but not leading ones.
		line = strings.TrimRight(line, " ")
		switch {
		case line == ExcludeLine || line == strings.TrimSuffix(ExcludeLine, "/"):
			found = true
		case strings.HasPrefix(line, "!"):
			found = false
		}
	}
	if found {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return false, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666)
	if err != nil {
		return false, err
	}
	add := ExcludeLine + "\n"
	if len(data) > 0 && !bytes.HasSuffix(data, []byte("\n")) {
		add = "\n" + add
	}
	_, err = f.WriteString(add)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err == nil, err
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
// has something there or a folder above it isn't a folder, or if Git
// doesn't ignore the link in the checkout (a sync would record it).
func link(ctx context.Context, proj, clone *gitx.Repo, linkedFile string, paths []string, warnings *[]string) (linked []string, err error) {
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
	for _, p := range paths {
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
