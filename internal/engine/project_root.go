package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// A project's root is the working copy managed checkouts are cloned
// from. See docs/DESIGN.md, "Project: what you give the agent", The
// root.

// ErrNotProjectFolder is returned by SetProjectRoot for a folder that
// can't be a project's root.
var ErrNotProjectFolder = errors.New("can't be the project's root")

// ProjectRootInfo is a project's root, as pair-tree project root shows
// and sets it.
type ProjectRootInfo struct {
	Project string `json:"project"`
	Name    string `json:"name"`
	// Root is the project's root folder ("" if none is recorded).
	Root    string        `json:"root"`
	Remotes []gitx.Remote `json:"remotes"`
	// Problem says why the root no longer stands for the project (the
	// next create moves it); "" while it holds.
	Problem string `json:"problem,omitempty"`
	// Unchecked says why the root couldn't be judged (it can't be read,
	// Git failed there): a create then leaves it alone.
	Unchecked string `json:"unchecked,omitempty"`
	// Previous is the root a set replaced; Changed is set if the set
	// wrote the document (its root or its remotes differed).
	Previous string `json:"previous,omitempty"`
	Changed  bool   `json:"changed,omitempty"`
}

// projectOfTop returns the project of the repository repo, a top level,
// with root its project folder and remotes its own: its worktree's if
// it is a checkout (co), else the one the folder finds (isNew: none is
// recorded yet). A dropped project's ID stands for its survivor. Unlike
// a lookup for blame, it fails when PairDB can't say whether the folder
// is a checkout.
func (e *Engine) projectOfTop(ctx context.Context, repo *gitx.Repo, root string, remotes []gitx.Remote) (id string, look *ProjectLookup, co *Checkout, isNew bool, err error) {
	if look, err = e.lookupProject(root, remotes); err != nil {
		return "", nil, nil, false, err
	}
	w, ref, err := e.FindCheckout(repo.Dir)
	switch {
	case err == nil && ref.Path == repo.Dir:
		if co, err = e.Checkout(ref.ID); err != nil {
			return "", nil, nil, false, err
		}
		return look.rs.resolve(w.Project), look, co, false, nil
	case err != nil && !errors.Is(err, ErrNotCheckout):
		return "", nil, nil, false, err
	}
	// Not a checkout (or a repository nested in one).
	if id, _, _, err = look.choose(""); err != nil {
		return "", nil, nil, false, err
	}
	return id, look, nil, look.New, nil
}

// ProjectRootOf returns the root of the project of the folder dir (a
// checkout's worktree's project, else the one the folder finds), and
// whether it still holds. It takes no lock and writes nothing.
func (e *Engine) ProjectRootOf(ctx context.Context, dir string) (*ProjectRootInfo, error) {
	repo, err := openTop(ctx, dir)
	if err != nil {
		return nil, err
	}
	remotes, err := repo.Remotes(ctx)
	if err != nil {
		return nil, err
	}
	root, err := ProjectRoot(ctx, repo)
	if err != nil {
		return nil, err
	}
	id, _, _, isNew, err := e.projectOfTop(ctx, repo, root, remotes)
	if err != nil {
		return nil, err
	}
	p, err := e.Project(id)
	if isNew || errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf("%s: no project is recorded for it yet (pair-tree adopt records one): %w", repo.Dir, ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	out := &ProjectRootInfo{Project: p.ID, Name: p.Name(), Root: p.Root, Remotes: p.Remotes}
	if _, out.Problem, err = e.rootHolds(ctx, p); err != nil {
		// It can't be judged: said, not failed, so the root is shown.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out.Unchecked = err.Error()
	}
	return out, nil
}

// settableRoot checks that the folder dir can be its project's root,
// as it is now, and returns the folder, its remotes and the project.
func (e *Engine) settableRoot(ctx context.Context, dir string) (root string, remotes []gitx.Remote, id string, err error) {
	fail := func(err error) (string, []gitx.Remote, string, error) { return "", nil, "", err }
	repo, err := gitx.Open(ctx, dir)
	if err != nil {
		if errors.Is(err, gitx.ErrNotRepo) || errors.Is(err, gitx.ErrNotTopLevel) {
			err = fmt.Errorf("%s %w: %w", dir, ErrNotProjectFolder, err)
		}
		return fail(err)
	}
	if root, err = ProjectRoot(ctx, repo); err != nil {
		return fail(err)
	}
	if root != repo.Dir {
		return fail(fmt.Errorf("%s %w: it is a linked worktree of %s, which can be", repo.Dir, ErrNotProjectFolder, root))
	}
	if remotes, err = repo.Remotes(ctx); err != nil {
		return fail(err)
	}
	if err := checkRecordable(root, remotes); err != nil {
		return fail(err)
	}
	id, look, co, isNew, err := e.projectOfTop(ctx, repo, root, remotes)
	if err != nil {
		return fail(err)
	}
	switch {
	case co != nil && co.Kind == CheckoutManaged:
		return fail(fmt.Errorf("%s %w: it is a managed checkout of worktree %s, cloned from the project's root", root, ErrNotProjectFolder, co.Worktree))
	case isNew:
		return fail(fmt.Errorf("%s %w: no project is recorded for it yet (pair-tree adopt records one)", root, ErrNotProjectFolder))
	case !look.Member(id):
		return fail(fmt.Errorf("%s %w: it isn't a working copy of project %s (%s)", root, ErrNotProjectFolder, id, look.describe()))
	}
	return root, remotes, id, nil
}

// SetProjectRoot makes the folder dir the root of its project: the
// project of its worktree if it is a checkout, else the one the folder
// finds. dir must be the top level of a working copy of that project
// that can stay: not a linked worktree (its main working copy is the
// candidate), not a managed checkout. The folder is read again under
// the project's lock, and the document replaced in one write with the
// remotes read there, as a create records them.
func (e *Engine) SetProjectRoot(ctx context.Context, dir string) (*ProjectRootInfo, error) {
	dir, err := ResolveFolder(dir)
	if err != nil {
		return nil, err
	}
	_, _, id, err := e.settableRoot(ctx, dir)
	if err != nil {
		return nil, err
	}
	held, err := e.s.Lock(ctx, store.ProjectLock(id))
	if err != nil {
		return nil, err
	}
	defer held.Release()
	if err := e.atStep("project-root-locked"); err != nil {
		return nil, err
	}
	// Under the lock: the folder as it is now, still a working copy of
	// the same project (a join may have redirected the ID meanwhile).
	root, remotes, now, err := e.settableRoot(ctx, dir)
	if err != nil {
		return nil, err
	}
	if now != id {
		return nil, fmt.Errorf("%s: its project changed from %s to %s meanwhile: run it again", root, id, now)
	}
	p, err := e.Project(id)
	if errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf("%s %w: project %s is gone", root, ErrNotProjectFolder, id)
	}
	if err != nil {
		return nil, err
	}
	out := &ProjectRootInfo{Project: p.ID}
	if p.Root != root {
		out.Previous = p.Root
	}
	before := *p
	if err := e.atStep("project-root"); err != nil {
		return nil, err
	}
	if err := e.updateProject(held, p, root, remotes); err != nil {
		return nil, err
	}
	out.Root, out.Remotes, out.Name = p.Root, p.Remotes, p.Name()
	out.Changed = before.Root != p.Root || !slices.Equal(before.Remotes, p.Remotes)
	return out, nil
}
