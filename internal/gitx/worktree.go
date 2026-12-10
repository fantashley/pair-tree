package gitx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Worktree is one entry of `git worktree list --porcelain`.
type Worktree struct {
	// Path is the worktree's folder, as Git records it (absolute).
	Path string
	// Head is the commit checked out ("" for an unborn branch).
	Head     string
	Branch   string
	Detached bool
	Bare     bool
	// Locked and Prunable hold Git's reason ("" without one) when set.
	Locked, Prunable bool
}

// Worktrees lists the repository's working trees, the main one first,
// as `git worktree list --porcelain` does.
func (r *Repo) Worktrees(ctx context.Context) ([]Worktree, error) {
	return listWorktrees(ctx, r.Dir)
}

func listWorktrees(ctx context.Context, dir string) ([]Worktree, error) {
	out, err := run(ctx, dir, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	var list []Worktree
	var cur *Worktree
	for _, line := range splitZ(out) {
		if line == "" {
			cur = nil
			continue
		}
		key, val, _ := strings.Cut(line, " ")
		if key == "worktree" {
			list = append(list, Worktree{Path: val})
			cur = &list[len(list)-1]
			continue
		}
		if cur == nil {
			continue
		}
		switch key {
		case "HEAD":
			if !isZeroOID(val) {
				cur.Head = val
			}
		case "branch":
			cur.Branch = val
		case "detached":
			cur.Detached = true
		case "bare":
			cur.Bare = true
		case "locked":
			cur.Locked = true
		case "prunable":
			cur.Prunable = true
		}
	}
	return list, nil
}

// MainWorkTree returns the top level of the repository's main working
// tree (the first entry of `git worktree list`), symlinks resolved: r
// itself unless r is a linked worktree. ok is false if the main one is
// bare or can't be resolved; then the caller uses r.Dir.
func (r *Repo) MainWorkTree(ctx context.Context) (dir string, ok bool, err error) {
	gitDir, err := r.GitPath(ctx, ".")
	if err != nil {
		return "", false, err
	}
	common, err := r.CommonDir(ctx)
	if err != nil {
		return "", false, err
	}
	if sameDir(gitDir, common) {
		return r.Dir, true, nil
	}
	list, err := r.Worktrees(ctx)
	if err != nil {
		return "", false, err
	}
	if len(list) == 0 || list[0].Bare {
		return "", false, nil
	}
	main, err := filepath.EvalSymlinks(list[0].Path)
	if err != nil {
		return "", false, nil
	}
	return main, true, nil
}

// sameDir reports whether a and b are the same folder, symlinks
// resolved.
func sameDir(a, b string) bool {
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	if err1 != nil || err2 != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return ra == rb
}

// AddWorktree runs `git worktree add --detach dir commit`.
func (r *Repo) AddWorktree(ctx context.Context, dir, commit string) error {
	_, err := run(ctx, r.Dir, "worktree", "add", "--detach", "--", dir, commit)
	return err
}

// RemoveWorktree runs `git worktree remove [--force] path`. Once the
// folder at path is gone, it removes only Git's registration of it.
func (r *Repo) RemoveWorktree(ctx context.Context, path string, force bool) error {
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	_, err := run(ctx, r.Dir, append(args, "--", path)...)
	return err
}

// StatusPorcelain returns `git status --porcelain=v1 -z`'s entries:
// changes Git hasn't committed, untracked files included (ignored ones
// not).
func (r *Repo) StatusPorcelain(ctx context.Context) ([]string, error) {
	out, err := run(ctx, r.Dir, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil {
		return nil, err
	}
	var entries []string
	parts := splitZ(out)
	for i := 0; i < len(parts); i++ {
		e := parts[i]
		if e == "" {
			continue
		}
		entries = append(entries, e)
		if len(e) > 1 && (e[0] == 'R' || e[0] == 'C') {
			i++ // the rename's source
		}
	}
	return entries, nil
}

// ReachableFromRef reports whether some ref (a branch, tag, remote
// branch or any other ref under refs/) contains commit.
func (r *Repo) ReachableFromRef(ctx context.Context, commit string) (bool, error) {
	out, err := run(ctx, r.Dir, "for-each-ref", "--count=1", "--contains", commit, "--format=%(refname)", "refs/")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// GitDirFile reads the .git file of a linked worktree's folder dir and
// returns the folder it names (absolute; relative ones against dir).
// ok is false if dir/.git is missing, a folder, or not such a file.
func GitDirFile(dir string) (gitDir string, ok bool, err error) {
	p := filepath.Join(dir, ".git")
	fi, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !fi.Mode().IsRegular() {
		return "", false, nil
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return "", false, err
	}
	line, _, _ := strings.Cut(string(data), "\n")
	g, found := strings.CutPrefix(strings.TrimSpace(line), "gitdir:")
	if !found {
		return "", false, fmt.Errorf("%s: not a gitdir file", p)
	}
	g = strings.TrimSpace(g)
	if !filepath.IsAbs(g) {
		g = filepath.Join(dir, g)
	}
	return filepath.Clean(g), true, nil
}

// IgnoredFiles returns the paths Git ignores in the working tree, as
// `git status --ignored` lists them (an ignored folder as one entry,
// ending in "/").
func (r *Repo) IgnoredFiles(ctx context.Context) ([]string, error) {
	out, err := run(ctx, r.Dir, "status", "--porcelain=v1", "-z", "--ignored=matching", "--untracked-files=normal")
	if err != nil {
		return nil, err
	}
	var paths []string
	parts := splitZ(out)
	for i := 0; i < len(parts); i++ {
		e := parts[i]
		if len(e) > 1 && (e[0] == 'R' || e[0] == 'C') {
			i++
		}
		if p, ok := strings.CutPrefix(e, "!! "); ok {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// ChangedSince returns, sorted, the paths where the working tree
// differs from commit: tracked files changed (staged or not) or deleted
// since commit, and untracked files Git doesn't ignore.
func (r *Repo) ChangedSince(ctx context.Context, commit string) ([]string, error) {
	out, err := run(ctx, r.Dir, "diff", "--name-only", "-z", "--no-renames", "--ignore-submodules=none", commit, "--")
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, p := range splitZ(out) {
		if p != "" {
			seen[p] = true
		}
	}
	out, err = run(ctx, r.Dir, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	for _, p := range splitZ(out) {
		if p != "" {
			seen[p] = true
		}
	}
	paths := make([]string, 0, len(seen))
	for p := range seen {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths, nil
}
