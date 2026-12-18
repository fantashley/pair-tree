package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fantashley/pair-tree/internal/gitx"
)

// What a submodule's path holds on disk. See docs/DESIGN.md, "Submodules".
const (
	// gitlinkInitialized: a folder holding a repository with a commit
	// checked out.
	gitlinkInitialized = iota
	// gitlinkEmpty: nothing, or an empty folder.
	gitlinkEmpty
	// gitlinkNoHead: a folder holding .git whose HEAD names no commit.
	gitlinkNoHead
	// gitlinkOther: anything else (a file, a link, a special file, a
	// folder with files but no .git).
	gitlinkOther
)

// readGitlink reads what the path p of the folder top holds, as a
// submodule: its state and, if it is initialized, the commit it has
// checked out. Nothing on the way is followed if it is a link.
func readGitlink(ctx context.Context, w *walker, top, p string) (int, string, error) {
	held, err := lstatNoFollow(w, p)
	if err != nil {
		return 0, "", err
	}
	switch held {
	case heldAbsent:
		return gitlinkEmpty, "", nil
	case heldFolder:
	default:
		return gitlinkOther, "", nil
	}
	names, err := w.entries(p)
	if err != nil {
		return 0, "", err
	}
	if !names[".git"] {
		if len(names) == 0 {
			return gitlinkEmpty, "", nil
		}
		return gitlinkOther, "", nil
	}
	oid, err := gitx.SubmoduleHead(ctx, filepath.Join(top, filepath.FromSlash(p)))
	switch {
	case errors.Is(err, gitx.ErrNoHead):
		return gitlinkNoHead, "", nil
	case err != nil:
		return 0, "", err
	}
	return gitlinkInitialized, oid, nil
}

// hasGitlinks reports whether m has a gitlink entry.
func hasGitlinks(m Manifest) bool {
	for _, ent := range m {
		if ent.Type == TypeGitlink {
			return true
		}
	}
	return false
}

// readGitlinks reads the submodule paths of a worktree that records
// them: the paths the index holds as gitlinks, and those where the view
// or the files the worktree gives the checkout have one. Each is read as
// docs/DESIGN.md, "Submodules", says, and, unless it is to be read as
// ordinary paths (no gitlink in the index, and something other than a
// submodule there), added to sc.gitlinks and excluded, with its entry in
// sc.disk. inRepo reports a path below a nested repository, which is
// left alone.
func (sc *scanned) readGitlinks(ctx context.Context, w *walker, in scanInput, index map[string]gitx.IndexFile, inRepo func(string) bool) error {
	cand := map[string]bool{}
	for p := range index {
		cand[p] = true
	}
	for _, m := range []Manifest{in.view, in.want} {
		for p, ent := range m {
			if ent.Type == TypeGitlink {
				cand[p] = true
			}
		}
	}
	oidLen := 0
	for _, p := range slices.Sorted(maps.Keys(cand)) {
		if err := CheckPath(p); err != nil {
			sc.warnings = append(sc.warnings, fmt.Sprintf("%q is not recorded: Pairtree can't record a path like it", p))
			continue
		}
		if IsGenerated(p) || sc.underExcluded(p) || inRepo(p) {
			continue
		}
		f, indexed := index[p]
		state, oid, err := readGitlink(ctx, w, in.dir, p)
		if err != nil {
			return err
		}
		seen := gitlinkSeen{State: state}
		if indexed && !f.Unmerged {
			seen.Index = f.OID
		}
		var ent *Entry
		switch {
		case state == gitlinkInitialized:
			if oidLen == 0 {
				if oidLen, err = in.repo.OIDLength(ctx); err != nil {
					return err
				}
			}
			if len(oid) != oidLen {
				sc.warnings = append(sc.warnings, fmt.Sprintf("%s is a submodule whose commit %s isn't of this repository's object format: it isn't recorded", p, oid))
				seen.Obstructed = true
				break
			}
			g := Gitlink(oid)
			ent = &g
		case !indexed && state == gitlinkOther:
			// Something else is there: ordinary paths.
			continue
		case !indexed && state == gitlinkNoHead:
			sc.warnings = append(sc.warnings, fmt.Sprintf("%s is a submodule whose repository has no commit checked out: it isn't recorded", p))
			seen.Obstructed = true
		case !indexed:
			// Removed (git rm), nothing left there: ordinary paths,
			// so the scan finds the deletion.
			continue
		case f.Unmerged:
			sc.warnings = append(sc.warnings, fmt.Sprintf("%s is a submodule the index holds unmerged, and isn't checked out: it isn't recorded until it is", p))
			seen.Obstructed = true
		case state == gitlinkOther:
			sc.warnings = append(sc.warnings, fmt.Sprintf("%s is a submodule in the index, but on disk it holds files and no repository: it isn't recorded", p))
			seen.Obstructed = true
		default:
			// Uninitialized: never a change, except that an index
			// holding the commit the checkout is to have reconciles it.
			if state == gitlinkNoHead {
				sc.warnings = append(sc.warnings, fmt.Sprintf("%s is a submodule whose repository has no commit checked out: it is read as not initialized", p))
			}
			ent = entryAt(in.view, p)
			if wt := entryAt(in.want, p); wt != nil && wt.Type == TypeGitlink && wt.OID == seen.Index {
				ent = wt
			}
		}
		if seen.Obstructed {
			ent = entryAt(in.view, p)
		}
		if ent != nil {
			sc.disk[p] = *ent
		}
		if sc.gitlinks == nil {
			sc.gitlinks = map[string]gitlinkSeen{}
		}
		sc.gitlinks[p] = seen
		sc.excluded[p] = true
	}
	return nil
}

// wantFiles returns the files the worktree's manifest m gives a
// checkout: conflicts in their disk form.
func wantFiles(m Manifest) Manifest {
	out, _ := diskFiles(m)
	return out
}

// setupSubmodules sets up, in a managed checkout's staging clone, the
// submodules of the files the worktree gives it (files: conflicts in
// their disk form), as docs/DESIGN.md, "Submodules", Mount, says: the
// index stages their commits, and each is cloned from a local copy that
// has its commit, checked out detached, and absorbed into the clone's
// .git/modules. One that can't be is left uninitialized, with a warning.
// An error (a failed cleanup, say) fails the mount.
func (e *Engine) setupSubmodules(ctx context.Context, clone, proj *gitx.Repo, w *Worktree, files Manifest) ([]string, error) {
	if !w.Gitlinks {
		return nil, nil
	}
	base := map[string]string{}
	if w.BaseCommit != "" {
		entries, err := clone.LsTree(ctx, w.BaseCommit)
		if err != nil {
			return nil, err
		}
		for _, te := range entries {
			if te.Mode == gitx.ModeGitlink {
				base[te.Path] = te.OID
			}
		}
	}
	var paths []string
	for p, ent := range files {
		if ent.Type == TypeGitlink && !IsGenerated(p) {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	if len(paths) == 0 && len(base) == 0 {
		return nil, nil
	}
	oidLen, err := clone.OIDLength(ctx)
	if err != nil {
		return nil, err
	}
	var warnings []string
	var links []gitx.IndexGitlink
	var setup []string
	for _, p := range paths {
		oid := files[p].OID
		if len(oid) != oidLen {
			return nil, fmt.Errorf("submodule %s: its commit %s isn't of this repository's object format: %w", p, oid, ErrCantSync)
		}
		setup = append(setup, p)
		if base[p] != oid {
			links = append(links, gitx.IndexGitlink{Path: p, OID: oid})
		}
	}
	for _, p := range slices.Sorted(maps.Keys(base)) {
		if ent, ok := files[p]; !ok || ent.Type != TypeGitlink {
			links = append(links, gitx.IndexGitlink{Path: p})
		}
	}
	if err := clone.SetIndexGitlinks(ctx, links); err != nil {
		return nil, fmt.Errorf("staging the submodules' commits: %w", err)
	}
	if len(setup) == 0 {
		return warnings, nil
	}
	names, err := gitx.SubmoduleNames(ctx, filepath.Join(clone.Dir, ".gitmodules"))
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		// The checkout is made all the same, its submodules left
		// uninitialized (docs/DESIGN.md, "Submodules").
		return append(warnings, fmt.Sprintf("the submodules aren't set up: reading .gitmodules: %v", err)), nil
	}
	gitDir, err := clone.GitPath(ctx, ".")
	if err != nil {
		return nil, err
	}
	// The local copies, in order: the project folder's, then the
	// worktree's other checkouts'.
	var used, usedPaths []string // the names set up, and their paths
	tops := []string{proj.Dir}
	for _, ref := range w.Checkouts {
		tops = append(tops, ref.Path)
	}
	for _, p := range setup {
		oid := files[p].OID
		name, ok := names[p]
		if !ok || CheckPath(name) != nil {
			warnings = append(warnings, fmt.Sprintf("submodule %s (commit %s) isn't set up: .gitmodules gives it no usable name", p, oid))
			continue
		}
		src := ""
		for _, top := range tops {
			dir := filepath.Join(top, filepath.FromSlash(p))
			if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir {
				continue
			}
			if _, err := gitx.SubmoduleHead(ctx, dir); err != nil {
				continue
			}
			repo, err := gitx.Open(ctx, dir)
			if err != nil {
				continue
			}
			if has, err := repo.HasCommit(ctx, oid); err == nil && has {
				src = dir
				break
			}
		}
		if src == "" {
			warnings = append(warnings, fmt.Sprintf("submodule %s isn't set up: no local copy has its commit %s; once one does, %s there sets it up", p, oid, submoduleUpdate(p)))
			continue
		}
		// Each submodule's repository goes in a folder of its own: one
		// whose name nests in another's, or that is there already, would
		// share it, and a cleanup would take the other's with it.
		modules := filepath.Join(gitDir, "modules", filepath.FromSlash(name))
		if i := slices.IndexFunc(used, func(n string) bool { return under(name, n) || under(n, name) }); i >= 0 {
			warnings = append(warnings, fmt.Sprintf("submodule %s (commit %s) isn't set up: its name %q nests with submodule %s's, %q", p, oid, name, usedPaths[i], used[i]))
			continue
		}
		if _, err := os.Lstat(modules); !errors.Is(err, os.ErrNotExist) {
			warnings = append(warnings, fmt.Sprintf("submodule %s (commit %s) isn't set up: %s is there already", p, oid, modules))
			continue
		}
		used, usedPaths = append(used, name), append(usedPaths, p)
		if err := e.atStep("submodule"); err != nil {
			return nil, err
		}
		if err := setupSubmodule(ctx, clone, p, name, oid, src); err != nil {
			if cerr := cleanupSubmodule(ctx, clone, modules, p, name); cerr != nil {
				return nil, fmt.Errorf("submodule %s: %v; cleaning up: %w", p, err, cerr)
			}
			warnings = append(warnings, fmt.Sprintf("submodule %s isn't set up (%v); %s there sets it up", p, err, submoduleUpdate(p)))
		}
	}
	return warnings, nil
}

// setupSubmodule clones the submodule at p from src into its folder in
// the clone, checks out oid detached, gives it the URL .gitmodules does,
// and absorbs its repository into the clone's .git/modules/NAME, which
// the caller checked isn't there.
func setupSubmodule(ctx context.Context, clone *gitx.Repo, p, name, oid, src string) error {
	sub, err := gitx.Clone(ctx, src, filepath.Join(clone.Dir, filepath.FromSlash(p)))
	if err != nil {
		return err
	}
	if has, err := sub.HasCommit(ctx, oid); err != nil {
		return err
	} else if !has {
		if err := sub.Fetch(ctx, src, oid); err != nil {
			return err
		}
	}
	if err := sub.CheckoutDetached(ctx, oid); err != nil {
		return err
	}
	url, err := clone.InitSubmodule(ctx, p, name)
	if err != nil {
		return err
	}
	if err := sub.SetRemoteURL(ctx, "origin", url); err != nil {
		return err
	}
	return clone.AbsorbGitDir(ctx, p)
}

// cleanupSubmodule undoes a failed setupSubmodule: the submodule's
// folder is emptied, and its repository in modules (which only it made)
// and its config section in the clone removed.
func cleanupSubmodule(ctx context.Context, clone *gitx.Repo, modules, p, name string) error {
	dir := filepath.Join(clone.Dir, filepath.FromSlash(p))
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o777); err != nil {
		return err
	}
	if err := os.RemoveAll(modules); err != nil {
		return err
	}
	return clone.RemoveConfigSection(ctx, "submodule."+name)
}

// ErrGitlinkPolicy is wrapped by the error a merge between a worktree
// that records gitlinks and one that doesn't returns: one side's missing
// gitlinks would read as deletions.
var ErrGitlinkPolicy = errors.New("one worktree records submodules and the other doesn't")

// checkSamePolicy refuses to merge a and b unless both record gitlinks
// or neither does.
func checkSamePolicy(a, b *Worktree) error {
	if a.Gitlinks != b.Gitlinks {
		old := a
		if a.Gitlinks {
			old = b
		}
		return fmt.Errorf("can't merge %s and %s: %w (%s was created before submodules were recorded; create a new worktree to record them)", a.ID, b.ID, ErrGitlinkPolicy, old.ID)
	}
	return nil
}

// AwaitingStatus is a submodule path where the checkout doesn't have
// what the worktree gives it: a sync never switches a submodule, so it
// awaits the person. See docs/DESIGN.md, "Submodules".
type AwaitingStatus struct {
	Path string `json:"path"`
	// Has is the commit the checkout was last observed to have, "" for
	// no submodule.
	Has string `json:"has,omitempty"`
	// Uninitialized says the submodule isn't checked out now, and Index
	// is the commit the index holds there, if any.
	Uninitialized bool   `json:"uninitialized,omitempty"`
	Index         string `json:"index,omitempty"`
	// Wants is the commit the worktree has there, "" for none (it
	// removed the submodule).
	Wants string `json:"wants,omitempty"`
}

// Advice says how to bring the checkout in step.
func (a AwaitingStatus) Advice() string {
	switch {
	case a.Wants == "":
		return fmt.Sprintf("%s: the worktree removed this submodule, which the checkout still has (at %s): keep what you need from it, then `git --literal-pathspecs rm -- %s` and sync", a.Path, shortCommit(a.Has), shellQuote(a.Path))
	case a.Uninitialized && a.Index == a.Wants:
		return fmt.Sprintf("%s: the worktree has the submodule at %s, which isn't checked out here: %s", a.Path, shortCommit(a.Wants), submoduleUpdate(a.Path))
	case a.Has == "" || a.Uninitialized:
		return fmt.Sprintf("%s: the worktree has the submodule at %s, which this checkout doesn't have: stage it (`git update-index --add --cacheinfo %s`), then %s", a.Path, shortCommit(a.Wants), shellQuote("160000,"+a.Wants+","+a.Path), submoduleUpdate(a.Path))
	}
	return fmt.Sprintf("%s: the worktree has the submodule at %s, this checkout at %s: `git -C %s checkout --detach %s` (after fetching it there, if needed), then sync", a.Path, shortCommit(a.Wants), shortCommit(a.Has), shellQuote("./"+a.Path), a.Wants)
}

// awaitingStatuses lists the paths aw holds, with what want (the files
// the worktree gives the checkout) has there, and, from the scan sc
// (nil if none), what the checkout has now.
func awaitingStatuses(aw map[string]string, want Manifest, sc *scanned) []AwaitingStatus {
	var out []AwaitingStatus
	for _, p := range slices.Sorted(maps.Keys(aw)) {
		a := AwaitingStatus{Path: p, Has: aw[p]}
		if ent := entryAt(want, p); ent != nil && ent.Type == TypeGitlink {
			a.Wants = ent.OID
		}
		if sc != nil {
			if seen, ok := sc.gitlinks[p]; ok {
				a.Uninitialized = seen.State != gitlinkInitialized
				a.Index = seen.Index
			}
		}
		out = append(out, a)
	}
	return out
}

// submoduleUpdate is the command that sets up the submodule at p, quoted
// for a shell, in backquotes.
func submoduleUpdate(p string) string {
	return "`git --literal-pathspecs submodule update --init -- " + shellQuote(p) + "`"
}

// shellQuote quotes s as one argument for a POSIX shell, unless it needs
// no quoting.
func shellQuote(s string) string {
	safe := s != ""
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_./,:=+@%-", r)) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
