package engine

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"time"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// Project identity kinds.
const (
	IdentityRemote = "remote" // a remote's URL
	IdentityPath   = "path"   // the top-level folder's absolute path
)

// ProjectFile is the name of a project's document in its folder.
const ProjectFile = "project.json"

// Project is a Git repository folder that worktrees are recorded from:
// projects/<id>/project.json.
type Project struct {
	ID string `json:"id"`
	// IdentityKind and Identity identify the project: the URL of the
	// remote named origin, or of the only remote if there is just one,
	// without credentials (gitx.StripUserinfo); otherwise the folder's
	// absolute path. The ID is derived from them.
	IdentityKind string `json:"identity_kind"`
	Identity     string `json:"identity"`
	// Root and Remotes describe the folder of the latest worktree create.
	// Remote URLs are stored without credentials; managed checkouts take
	// their remotes from the project folder's Git config, not from here.
	Root    string        `json:"root"`
	Remotes []gitx.Remote `json:"remotes"`
	Created time.Time     `json:"created"`
}

// ProjectIdentity returns the identity of the project at root with the
// given remotes, as written: the URL of the remote named origin; else
// the URL of the only remote; else root. A URL's credentials are removed
// first (gitx.StripUserinfo), so a clone with them and one without are
// the same project. A folder finds its project by the URL's canonical
// form (lookupProject), and a new project takes that as its identity.
func ProjectIdentity(root string, remotes []gitx.Remote) (kind, identity string) {
	for _, r := range remotes {
		if r.Name == "origin" {
			return IdentityRemote, gitx.StripUserinfo(r.URL)
		}
	}
	if len(remotes) == 1 {
		return IdentityRemote, gitx.StripUserinfo(remotes[0].URL)
	}
	return IdentityPath, root
}

// ProjectRoot returns the folder that stands for repo's project: the
// repository's main working tree, so a linked Git worktree (or jj
// workspace) and its main working copy are one project when the path
// is the identity, and project.json never names a workspace that may
// be removed; repo's own folder if the main one is bare. See
// docs/DESIGN.md, "Project: what you give the agent".
func ProjectRoot(ctx context.Context, repo *gitx.Repo) (string, error) {
	main, ok, err := repo.MainWorkTree(ctx)
	if err != nil {
		return "", err
	}
	if !ok {
		return repo.Dir, nil
	}
	return main, nil
}

// storedRemotes returns remotes as project.json stores them: never nil,
// and with each URL's credentials removed.
func storedRemotes(remotes []gitx.Remote) []gitx.Remote {
	out := make([]gitx.Remote, len(remotes))
	for i, r := range remotes {
		out[i] = gitx.Remote{Name: r.Name, URL: gitx.StripUserinfo(r.URL)}
	}
	return out
}

// ProjectID returns the ID of the project with the given identity:
// "proj_" and 12 characters derived from a SHA-256 of the identity. Every
// worktree create for the same identity finds the same project, without a
// search and without racing another create.
func ProjectID(kind, identity string) string {
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyz"
	sum := sha256.Sum256([]byte(kind + "\x00" + identity))
	b := []byte(store.PrefixProject + "_")
	for _, c := range sum[:12] {
		b = append(b, alphabet[int(c)%len(alphabet)])
	}
	return string(b)
}

// Project reads the project with the given ID.
func (e *Engine) Project(id string) (*Project, error) {
	dir, err := e.s.ProjectDir(id)
	if err != nil {
		return nil, err
	}
	var p Project
	if err := store.ReadJSON(filepath.Join(dir, ProjectFile), &p); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("project %s: %w", id, ErrNotFound)
		}
		return nil, err
	}
	return &p, nil
}

// findProject returns the project id, creating it with the identity
// kind and ident, root and remotes if it doesn't exist; a project pulled
// without an identity gets ident if its ID is ident's. The caller looked
// id up (lookupProject) and holds its lock in held.
func (e *Engine) findProject(held *store.Locks, id, kind, ident, root string, remotes []gitx.Remote) (*Project, bool, error) {
	if !held.HoldsIn(e.s, store.ProjectLock(id)) {
		return nil, false, fmt.Errorf("project %s: %w", id, store.ErrLockNotHeld)
	}
	own := ProjectID(kind, ident) == id
	p, err := e.Project(id)
	switch {
	case errors.Is(err, ErrNotFound):
	case err != nil:
		return nil, false, err
	case own && p.IdentityKind == kind && p.Identity == "":
		// Pulled from a remote, which doesn't carry an identity that
		// names a local path (docs/DESIGN.md, "What replicates"): the
		// ID matches, so this is it.
		q := *p
		q.Identity = ident
		if err := e.writeProject(&q); err != nil {
			return nil, false, err
		}
		return &q, false, nil
	case p.IdentityKind != kind || p.Identity != ident:
		return nil, false, fmt.Errorf("project %s belongs to %s %q, not %s %q", id, p.IdentityKind, p.Identity, kind, ident)
	default:
		return p, false, nil
	}
	if !own {
		return nil, false, fmt.Errorf("project %s: %s %q doesn't give its ID", id, kind, ident)
	}
	p = &Project{ID: id, IdentityKind: kind, Identity: ident, Root: root, Remotes: storedRemotes(remotes), Created: e.now()}
	if err := e.writeProject(p); err != nil {
		return nil, false, err
	}
	return p, true, nil
}

// updateProject sets p's root and remotes, if they differ, and saves it.
// p always ends up showing what is on disk: the saved project, or after
// a failed save the project as it reads then (unchanged if it can't be
// read).
// Remotes are compared as stored, so a document written with credentials
// in a URL is rewritten without them. The caller holds the project's lock
// in held.
func (e *Engine) updateProject(held *store.Locks, p *Project, root string, remotes []gitx.Remote) error {
	if !held.HoldsIn(e.s, store.ProjectLock(p.ID)) {
		return fmt.Errorf("project %s: %w", p.ID, store.ErrLockNotHeld)
	}
	remotes = storedRemotes(remotes)
	if p.Root == root && slices.Equal(p.Remotes, remotes) {
		return nil
	}
	next := *p
	next.Root, next.Remotes = root, remotes
	if err := e.writeProject(&next); err != nil {
		// The save may have replaced the document before it failed
		// (its folder's fsync, say): p becomes what can be read now.
		if q, rerr := e.Project(p.ID); rerr == nil {
			*p = *q
		}
		return err
	}
	*p = next
	return nil
}

func (e *Engine) writeProject(p *Project) error {
	dir, err := e.s.ProjectDir(p.ID)
	if err != nil {
		return err
	}
	return e.s.WriteJSON(filepath.Join(dir, ProjectFile), p)
}
