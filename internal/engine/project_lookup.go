package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// A folder finds its project by its identity's canonical form, not its
// spelling. See docs/DESIGN.md, "One repository, many spellings".

// ErrProjectAmbiguous is returned when several local projects are the
// folder's repository and nothing chooses one (--project).
var ErrProjectAmbiguous = errors.New("several projects are this repository")

// ErrNotCandidate is returned for a --project that isn't one of the
// folder's projects.
var ErrNotCandidate = errors.New("isn't a project of this repository")

// Endpoint is endpoints/<folder-key>.json: the canonical URL a clone's
// identity URL stands for on this machine (pair-tree project endpoint).
type Endpoint struct {
	// Path is the project folder (ProjectRoot) of the clone.
	Path string `json:"path"`
	// Origin is the identity URL it was made for: it applies only while
	// the clone's identity URL is still this.
	Origin string `json:"origin"`
	// URL is the canonical URL it stands for.
	URL string `json:"url"`
	// Via is how it was found: "ssh" (ssh -G) or "url" (given).
	Via  string    `json:"via"`
	Time time.Time `json:"time"`
}

// Endpoint sources.
const (
	EndpointSSH = "ssh"
	EndpointURL = "url"
)

// endpointOf returns the endpoint of the project folder root, or nil.
func (e *Engine) endpointOf(root string) (*Endpoint, error) {
	p, err := e.s.EndpointPath(store.FolderKey(root))
	if err != nil {
		return nil, err
	}
	var ep Endpoint
	if err := store.ReadJSON(p, &ep); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if ep.Path != root {
		return nil, nil
	}
	return &ep, nil
}

// ProjectLookup is what a folder finds its project by, and the projects
// it finds.
type ProjectLookup struct {
	// Root is the project folder; Kind and Identity its identity as
	// written (ProjectIdentity).
	Root     string `json:"root"`
	Kind     string `json:"identity_kind"`
	Identity string `json:"identity"`
	// Canonical is the canonical URL it stands for ("" if none): the
	// endpoint's, if one applies, else the identity's canonical form.
	Canonical string    `json:"canonical,omitempty"`
	Endpoint  *Endpoint `json:"endpoint,omitempty"`
	// StaleEndpoint is an endpoint made for another origin: ignored.
	StaleEndpoint *Endpoint `json:"stale_endpoint,omitempty"`
	// Candidates are the local projects that are this repository, in
	// order of preference.
	Candidates []string `json:"candidates,omitempty"`
	// Project is the one a create uses ("" if Ambiguous); New is set if
	// it doesn't exist yet.
	Project   string   `json:"project,omitempty"`
	New       bool     `json:"new,omitempty"`
	Ambiguous []string `json:"ambiguous,omitempty"`

	exactID, canonID string
	// rs are the redirects joins left: exactID and canonID are the
	// projects the derived IDs lead to, and a project ID that leads to a
	// member is one too.
	rs redirects
	// idents are the identity each candidate (or new ID) has, or is
	// given when it has none (pulled without one).
	idents map[string][2]string
}

// lookupProject finds the projects of the folder root with the given
// remotes, reading every project's document. It runs no command: an SSH
// alias counts only through an endpoint.
func (e *Engine) lookupProject(root string, remotes []gitx.Remote) (*ProjectLookup, error) {
	kind, ident := ProjectIdentity(root, remotes)
	l := &ProjectLookup{Root: root, Kind: kind, Identity: ident, idents: map[string][2]string{}}
	if kind == IdentityRemote {
		ep, err := e.endpointOf(root)
		if err != nil {
			return nil, err
		}
		switch {
		case ep != nil && ep.Origin == ident:
			l.Endpoint, l.Canonical = ep, ep.URL
		case ep != nil:
			l.StaleEndpoint = ep
		}
		if l.Endpoint == nil {
			if c, ok := gitx.CanonicalRemote(ident); ok {
				l.Canonical = c
			}
		}
	}
	rs, err := e.redirects()
	if err != nil {
		return nil, err
	}
	l.rs = rs
	// derived returns the project the ID an identity gives leads to
	// through the redirects, recording the identity a create gives it:
	// the survivor's stored one, if it was redirected.
	derived := func(kind, ident string) (string, error) {
		id := ProjectID(kind, ident)
		to := rs.resolve(id)
		if to != id {
			p, err := e.Project(to)
			if err == nil {
				l.idents[to] = [2]string{p.IdentityKind, p.Identity}
				return to, nil
			}
			if !errors.Is(err, ErrNotFound) {
				return "", err
			}
			// A redirect into a project that isn't here leads nowhere.
		}
		l.idents[id] = [2]string{kind, ident}
		return id, nil
	}
	// An endpoint says what the spelling stands for here: the spelling
	// itself, which another machine may have pointed elsewhere, is then
	// no candidate (redirected or not).
	if l.Endpoint == nil {
		if l.exactID, err = derived(kind, ident); err != nil {
			return nil, err
		}
	}
	if l.Canonical != "" {
		if l.canonID, err = derived(IdentityRemote, l.Canonical); err != nil {
			return nil, err
		}
	}
	exists := func(id string) (bool, error) {
		if id == "" {
			return false, nil
		}
		_, err := e.Project(id)
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return err == nil, err
	}
	exact, err := exists(l.exactID)
	if err != nil {
		return nil, err
	}
	canon := false
	if l.canonID != l.exactID {
		if canon, err = exists(l.canonID); err != nil {
			return nil, err
		}
	}
	if exact {
		l.Candidates = append(l.Candidates, l.exactID)
	}
	if canon {
		l.Candidates = append(l.Candidates, l.canonID)
	}
	var equiv []string
	if l.Canonical != "" {
		ps, err := e.projects()
		if err != nil {
			return nil, err
		}
		for _, p := range ps {
			if p.ID == l.exactID || p.ID == l.canonID || p.IdentityKind != IdentityRemote || p.Identity == "" {
				continue
			}
			if rs[p.ID] != nil {
				// A dropped project that came back: its survivor stands
				// for it.
				continue
			}
			if c, ok := gitx.CanonicalRemote(p.Identity); ok && c == l.Canonical {
				equiv = append(equiv, p.ID)
				l.idents[p.ID] = [2]string{p.IdentityKind, p.Identity}
			}
		}
		slices.Sort(equiv)
		l.Candidates = append(l.Candidates, equiv...)
	}
	switch {
	case exact:
		l.Project = l.exactID
	case canon:
		l.Project = l.canonID
	case len(equiv) == 1:
		l.Project = equiv[0]
	case len(equiv) > 1:
		l.Ambiguous = equiv
	case l.canonID != "":
		l.Project, l.New = l.canonID, true
	default:
		l.Project, l.New = l.exactID, true
	}
	return l, nil
}

// Member reports whether the project id is this folder's repository: a
// candidate, or the ID its identity (or canonical URL) gives.
func (l *ProjectLookup) Member(id string) bool {
	if id == "" {
		return false
	}
	// A dropped project's ID (on a worktree pulled since) stands for
	// its survivor.
	id = l.rs.resolve(id)
	return id == l.exactID || id == l.canonID || slices.Contains(l.Candidates, id)
}

// choose returns the project a create uses, with the identity it has or
// is given: project if set (it must be a Member), else the lookup's.
func (l *ProjectLookup) choose(project string) (id, kind, ident string, err error) {
	if project == "" {
		if len(l.Ambiguous) > 0 {
			return "", "", "", l.ambiguousError()
		}
		project = l.Project
	} else if project = l.rs.resolve(project); !l.Member(project) {
		return "", "", "", fmt.Errorf("project %s %w (%s): its projects are %s", project, ErrNotCandidate, l.describe(), l.listMembers())
	}
	ki, ok := l.idents[project]
	if !ok {
		return "", "", "", fmt.Errorf("project %s: no identity for it", project)
	}
	return project, ki[0], ki[1], nil
}

func (l *ProjectLookup) describe() string {
	if l.Canonical != "" && l.Canonical != l.Identity {
		return fmt.Sprintf("%s, %s", l.Identity, l.Canonical)
	}
	return l.Identity
}

func (l *ProjectLookup) listMembers() string {
	ids := slices.Clone(l.Candidates)
	for _, id := range []string{l.exactID, l.canonID} {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id+" (new)")
		}
	}
	return strings.Join(ids, ", ")
}

func (l *ProjectLookup) ambiguousError() error {
	return fmt.Errorf("%s: %w (%s): %s; choose one with --project", l.Root, ErrProjectAmbiguous, l.describe(), strings.Join(l.Ambiguous, ", "))
}

// lockIDs are the project locks a create of this folder takes: the
// chosen project's and the canonical URL's, so two creates of one
// repository under different spellings agree.
func (l *ProjectLookup) lockIDs(chosen string) []string {
	ids := []string{chosen}
	if l.canonID != "" && l.canonID != chosen {
		ids = append(ids, l.canonID)
	}
	return ids
}

// projects returns every local project's document; unreadable ones are
// skipped.
func (e *Engine) projects() ([]*Project, error) {
	ents, err := os.ReadDir(filepath.Join(e.s.Root(), "projects"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*Project
	for _, ent := range ents {
		if !ent.IsDir() || store.CheckObjectID(ent.Name()) != nil {
			continue
		}
		p, err := e.Project(ent.Name())
		if err != nil {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

// folderLookup opens the repository at dir and looks up its project.
func (e *Engine) folderLookup(ctx context.Context, repo *gitx.Repo) (*ProjectLookup, []gitx.Remote, error) {
	remotes, err := repo.Remotes(ctx)
	if err != nil {
		return nil, nil, err
	}
	root, err := ProjectRoot(ctx, repo)
	if err != nil {
		return nil, nil, err
	}
	l, err := e.lookupProject(root, remotes)
	if err != nil {
		return nil, nil, err
	}
	return l, remotes, nil
}

// memberAt reports whether the project id is the repository of the
// folder dir with the given remotes.
func (e *Engine) memberAt(dir string, remotes []gitx.Remote, id string) (bool, error) {
	l, err := e.lookupProject(dir, remotes)
	if err != nil {
		return false, err
	}
	return l.Member(id), nil
}

// EndpointOptions say what SetProjectEndpoint does: resolve the clone's
// SSH alias (SSH), take a URL given by hand (URL), or forget the
// endpoint (Remove).
type EndpointOptions struct {
	SSH    bool
	URL    string
	Remove bool
}

// ErrNoEndpoint is returned by SetProjectEndpoint when the clone's URL
// can't be given an endpoint the way asked; the error says to use --url.
var ErrNoEndpoint = errors.New("no endpoint")

// resolveSSH resolves an SSH URL's alias (tests replace it).
var resolveSSH = gitx.ResolveSSH

// ProjectEndpoint looks up the project of the clone around dir, its
// endpoint included. It writes nothing and runs no SSH.
func (e *Engine) ProjectEndpoint(ctx context.Context, dir string) (*ProjectLookup, error) {
	repo, err := openTop(ctx, dir)
	if err != nil {
		return nil, err
	}
	l, _, err := e.folderLookup(ctx, repo)
	return l, err
}

func openTop(ctx context.Context, dir string) (*gitx.Repo, error) {
	top, err := gitx.TopLevel(ctx, dir)
	if err != nil {
		return nil, err
	}
	return gitx.Open(ctx, top)
}

// SetProjectEndpoint sets (or with opts.Remove forgets) the endpoint of
// the clone around dir: the canonical URL its identity URL stands for on
// this machine. See docs/DESIGN.md, "One repository, many spellings".
func (e *Engine) SetProjectEndpoint(ctx context.Context, dir string, opts EndpointOptions) (*ProjectLookup, error) {
	n := 0
	for _, b := range []bool{opts.SSH, opts.URL != "", opts.Remove} {
		if b {
			n++
		}
	}
	if n != 1 {
		return nil, errors.New("give one of --ssh, --url URL or --remove")
	}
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
	kind, ident := ProjectIdentity(root, remotes)
	path, err := e.s.EndpointPath(store.FolderKey(root))
	if err != nil {
		return nil, err
	}
	held, err := e.s.Lock(ctx, store.FolderLock(store.FolderKey(root)))
	if err != nil {
		return nil, err
	}
	defer held.Release()
	if opts.Remove {
		if err := e.s.RemoveFile(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		return e.lookupProject(root, remotes)
	}
	if kind != IdentityRemote {
		return nil, fmt.Errorf("%s: %w: it is identified by its folder, not a remote URL", root, ErrNoEndpoint)
	}
	ep := &Endpoint{Path: root, Origin: ident, Time: e.now()}
	if opts.URL != "" {
		c, ok := gitx.CanonicalRemote(gitx.StripUserinfo(opts.URL))
		if !ok {
			return nil, fmt.Errorf("%s: %w: %q has no canonical form (a local path, a helper, a query, or a relative scp-style path off a forge)", root, ErrNoEndpoint, gitx.StripUserinfo(opts.URL))
		}
		ep.URL, ep.Via = c, EndpointURL
	} else {
		u, ok := gitx.ParseRemoteURL(ident)
		if !ok || u.Scheme != "ssh" {
			return nil, fmt.Errorf("%s: %w: its URL %s isn't SSH; give one with --url", root, ErrNoEndpoint, ident)
		}
		for _, v := range []string{"GIT_SSH_COMMAND", "GIT_SSH"} {
			if os.Getenv(v) != "" {
				return nil, fmt.Errorf("%s: %w: %s is set, so git may not run plain ssh; give the URL with --url", root, ErrNoEndpoint, v)
			}
		}
		if _, set, err := repo.Config(ctx, "core.sshCommand"); err != nil {
			return nil, err
		} else if set {
			return nil, fmt.Errorf("%s: %w: core.sshCommand is set, so git may not run plain ssh; give the URL with --url", root, ErrNoEndpoint)
		}
		r, err := resolveSSH(ctx, u)
		if err != nil {
			return nil, fmt.Errorf("%s: %w: %v; give the URL with --url", root, ErrNoEndpoint, err)
		}
		c, ok := r.Canonical()
		if !ok {
			return nil, fmt.Errorf("%s: %w: %s resolves to %s, which has no canonical form (a path relative to a login's home); give the URL with --url", root, ErrNoEndpoint, ident, r)
		}
		ep.URL, ep.Via = c, EndpointSSH
	}
	if err := e.s.WriteJSON(path, ep); err != nil {
		return nil, err
	}
	return e.lookupProject(root, remotes)
}

// ProjectDuplicate is a remote's project whose identity has the
// canonical form of a local project with another ID: one repository
// recorded as two projects (docs/DESIGN.md, "One repository, many
// spellings", Duplicates).
type ProjectDuplicate struct {
	// Remote is the remote's project, Local the local one.
	Remote    string `json:"remote"`
	Local     string `json:"local"`
	Canonical string `json:"canonical,omitempty"`
	// Joined is set when Remote was joined into Local here and is here
	// again (a pull brought it back): the join is to be run again.
	Joined bool `json:"joined,omitempty"`
}

// projectDuplicates returns the duplicates among the view's projects
// (keys, project object keys; nil is every project the view has).
func (e *Engine) projectDuplicates(view *remoteView, keys []string, imported bool) ([]ProjectDuplicate, error) {
	// imported: keys are what a pull brings in, here once it is
	// applied (else what the remote holds; nil, all of it).
	if keys == nil {
		for k := range view.Docs {
			keys = append(keys, k)
		}
	}
	var local map[string][]string
	var out []ProjectDuplicate
	rs, err := e.redirects()
	if err != nil {
		return nil, err
	}
	for _, k := range keys {
		kind, id, err := parseObjectKey(k)
		if err != nil || kind != objProject {
			continue
		}
		if to := rs.resolve(id); to != id {
			// A dropped project: a duplicate only while it is here
			// again.
			if _, err := e.Project(id); err == nil || imported && errors.Is(err, ErrNotFound) {
				out = append(out, ProjectDuplicate{Remote: id, Local: to, Joined: true})
			} else if !errors.Is(err, ErrNotFound) {
				return nil, err
			}
			continue
		}
		d, ok := view.Docs[k]
		if !ok || docString(d, "identity_kind") != IdentityRemote {
			continue
		}
		c, ok := gitx.CanonicalRemote(docString(d, "identity"))
		if !ok {
			continue
		}
		if local == nil {
			ps, err := e.projects()
			if err != nil {
				return nil, err
			}
			local = map[string][]string{}
			for _, p := range ps {
				if p.IdentityKind != IdentityRemote || rs[p.ID] != nil {
					continue
				}
				if pc, ok := gitx.CanonicalRemote(p.Identity); ok {
					local[pc] = append(local[pc], p.ID)
				}
			}
		}
		for _, l := range local[c] {
			if l != id {
				out = append(out, ProjectDuplicate{Remote: id, Local: l, Canonical: c})
			}
		}
	}
	slices.SortFunc(out, func(a, b ProjectDuplicate) int {
		return strings.Compare(a.Remote+" "+a.Local, b.Remote+" "+b.Local)
	})
	return out, nil
}
