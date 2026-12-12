package engine

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
	"unicode/utf8"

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
	// Root is the project's folder, a working copy of it that managed
	// checkouts are cloned from, and Remotes that folder's remotes. A
	// create keeps a root that still holds (rootHolds) and replaces one
	// that doesn't with its own folder; pair-tree project root sets it.
	// Remote URLs are stored without credentials; managed checkouts take
	// their remotes from the project folder's Git config, not from here.
	Root    string        `json:"root"`
	Remotes []gitx.Remote `json:"remotes"`
	Created time.Time     `json:"created"`
}

// Name returns the name the project is shown by: its URL's repository
// (gitx.RepositoryName: OWNER/REPO), else its root folder's base name,
// else its identity, else its ID.
func (p *Project) Name() string {
	name, _ := p.names()
	return name
}

// ShortName is Name for where space is short: the repository's last
// path segment (REPO).
func (p *Project) ShortName() string {
	_, short := p.names()
	return short
}

func (p *Project) names() (name, short string) {
	if p.IdentityKind == IdentityRemote {
		if name, short, ok := gitx.RepositoryName(p.Identity); ok {
			return name, short
		}
	}
	if p.Root != "" {
		if b := filepath.Base(p.Root); b != "." && b != string(filepath.Separator) {
			return b, b
		}
	}
	if p.Identity != "" {
		return p.Identity, p.Identity
	}
	return p.ID, p.ID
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

// updateProject sets p's root and remotes, if they differ, and saves it;
// it refuses ones that aren't valid UTF-8, changing nothing.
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
	if err := checkRecordable(root, remotes); err != nil {
		return err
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

// rootHolds reports whether p's root still stands for the project: it
// exists, is the top level of a Git working copy and that repository's
// project folder (ProjectRoot: not a linked worktree), and finds p among
// its projects (ProjectLookup.Member). It returns the folder's remotes
// if so, else why not: only what is known (the folder is gone, isn't a
// repository's top level, is a linked worktree, is another project's).
// Anything that leaves it open (a folder that can't be read, a Git
// failure) is an error, so a root is never replaced on a guess.
func (e *Engine) rootHolds(ctx context.Context, p *Project) (remotes []gitx.Remote, why string, err error) {
	if p.Root == "" {
		return nil, "none is recorded", nil
	}
	st, err := os.Stat(p.Root)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, "the folder is gone", nil
	case err != nil:
		return nil, "", err
	case !st.IsDir():
		return nil, "it isn't a folder", nil
	}
	repo, err := gitx.Open(ctx, p.Root)
	if errors.Is(err, gitx.ErrNotRepo) || errors.Is(err, gitx.ErrNotTopLevel) {
		// Git says the same of a repository whose .git it can't read
		// (or finds the repository around it): only a folder with no
		// .git is known not to be one.
		if _, lerr := os.Lstat(filepath.Join(p.Root, ".git")); lerr == nil {
			return nil, "", fmt.Errorf("%w, though it has a .git that may be unreadable or damaged", err)
		} else if !errors.Is(lerr, fs.ErrNotExist) {
			return nil, "", lerr
		}
		if errors.Is(err, gitx.ErrNotRepo) {
			return nil, "it isn't a Git repository", nil
		}
		return nil, "it isn't the top level of its Git repository", nil
	}
	if err != nil {
		return nil, "", err
	}
	if remotes, err = repo.Remotes(ctx); err != nil {
		return nil, "", err
	}
	root, err := ProjectRoot(ctx, repo)
	if err != nil {
		return nil, "", err
	}
	if root != repo.Dir {
		return nil, fmt.Sprintf("it is a linked worktree of %s", root), nil
	}
	in, err := e.memberAt(root, remotes, p.ID)
	if err != nil {
		return nil, "", err
	}
	if !in {
		return nil, "it is no longer a repository of the project", nil
	}
	return remotes, "", nil
}

// rootCandidate is the folder a create would record as its project's
// root, with that folder's own remotes; err is set, and nothing else
// but root, if they can't be read or recorded.
type rootCandidate struct {
	root    string
	remotes []gitx.Remote
	err     error
}

// candidateRoot returns the root candidate of a create in repo, whose
// project folder is root and whose own remotes are given: the remotes
// are root's own, read from the main working copy if repo is a linked
// worktree, whose Git config may differ (extensions.worktreeConfig).
// The linked worktree's never stand in for them.
func candidateRoot(ctx context.Context, repo *gitx.Repo, root string, remotes []gitx.Remote) rootCandidate {
	c := rootCandidate{root: root, remotes: remotes}
	if root != repo.Dir {
		main, err := gitx.Open(ctx, root)
		if err == nil {
			c.remotes, err = main.Remotes(ctx)
		}
		if err != nil {
			return rootCandidate{root: root, err: fmt.Errorf("reading the remotes of the main working copy %s: %w", root, err)}
		}
	}
	if err := checkRecordable(c.root, c.remotes); err != nil {
		return rootCandidate{root: root, err: err}
	}
	return c
}

// refreshProject is what a create with the root candidate c does to its
// existing project's document: a root that still holds (rootHolds) is
// kept, its remotes read again from its own Git config; one that
// doesn't is replaced by the candidate. If the root can't be judged, or
// the candidate is needed and can't be recorded, nothing is written.
// The caller holds the project's lock in held.
func (e *Engine) refreshProject(ctx context.Context, held *store.Locks, p *Project, c rootCandidate) error {
	if p.Root != c.root {
		own, why, err := e.rootHolds(ctx, p)
		if err != nil {
			return fmt.Errorf("its root %s can't be checked, so it is kept: %w", p.Root, err)
		}
		if why == "" {
			return e.updateProject(held, p, p.Root, own)
		}
	}
	if c.err != nil {
		return c.err
	}
	return e.updateProject(held, p, c.root, c.remotes)
}

// checkRecordable refuses a root or remotes that project.json can't
// hold as they are: JSON would replace a byte that isn't UTF-8.
func checkRecordable(root string, remotes []gitx.Remote) error {
	if !utf8.ValidString(root) {
		return fmt.Errorf("%q: Pairtree can't record a folder whose path isn't valid UTF-8", root)
	}
	for _, r := range remotes {
		if !utf8.ValidString(r.Name) || !utf8.ValidString(r.URL) {
			return fmt.Errorf("remote %q of %s: Pairtree can't record a remote whose name or URL isn't valid UTF-8", r.Name, root)
		}
	}
	return nil
}

func (e *Engine) writeProject(p *Project) error {
	dir, err := e.s.ProjectDir(p.ID)
	if err != nil {
		return err
	}
	return e.s.WriteJSON(filepath.Join(dir, ProjectFile), p)
}
