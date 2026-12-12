package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// CreateOptions say what a new worktree records.
type CreateOptions struct {
	// Repo is the top-level folder of a Git repository; "" means the
	// current folder.
	Repo string
	// Rev is the commit to record, from Git objects; "" means HEAD.
	Rev string
	// FromWorkingCopy records the files on disk instead: tracked files and
	// untracked files Git doesn't ignore. It can't be combined with Rev.
	FromWorkingCopy bool
	// Project, if set, is the project to record into: one of the
	// repository's (docs/DESIGN.md, "One repository, many spellings"),
	// chosen where several are.
	Project string
	// id, if set, is the new worktree's ID, chosen beforehand by an adopt
	// (see AdoptFolder), which records it in its intent first. A create
	// refuses an ID that is already published.
	id string
	// owner, if set, is the thread that owns the worktree from its first
	// worktree.json: a `workspace add --fork`'s fork, whose events
	// record the attach already.
	owner string
}

// Skipped is a path a create didn't record, and why.
type Skipped struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Reasons a path is skipped.
const (
	SkipSubmodule = "submodule"
	SkipUnmerged  = "unmerged submodule, not checked out"
	SkipFolder    = "folder"     // a tracked path that is a folder on disk
	SkipNested    = "repository" // an untracked nested repository
	SkipSpecial   = "special file"
	SkipUnderLink = "under a symbolic link"
	SkipGenerated = "in Pairtree's generated folders"
	SkipJJ        = "in jj's .jj folder"
)

// Created is the result of CreateWorktree.
type Created struct {
	Worktree       Worktree  `json:"worktree"`
	Project        Project   `json:"project"`
	ProjectCreated bool      `json:"project_created"`
	Files          int       `json:"files"`
	Symlinks       int       `json:"symlinks"`
	Gitlinks       int       `json:"gitlinks,omitempty"`
	Skipped        []Skipped `json:"skipped"`
	// Warnings are problems after the worktree was published, which
	// didn't stop the create.
	Warnings []string `json:"warnings,omitempty"`
}

// ErrNoCommits is returned when a worktree is created from the HEAD of a
// repository that has no commits yet. --from-working-copy works there.
var ErrNoCommits = errors.New("the repository has no commits yet; use --from-working-copy to record its files")

// CreateWorktree records a new worktree from a Git repository's top-level
// folder: from the commit opts.Rev names (HEAD by default), read from Git
// objects, or with opts.FromWorkingCopy from the files on disk. It finds or
// creates the repository's project. The worktree starts detached, with an
// empty log.
//
// Blobs are made durable first; then, under the project's lock, a new
// project.json if there is none, start.json, head.json, and worktree.json,
// which publishes the worktree. Only after that does it bring the
// project's root and remotes up to date, so a create that fails or is
// interrupted before publishing changes nothing that others read.
func (e *Engine) CreateWorktree(ctx context.Context, opts CreateOptions) (*Created, error) {
	if opts.FromWorkingCopy && opts.Rev != "" {
		return nil, errors.New("--from-working-copy records the files on disk and can't be combined with a revision")
	}
	dir := opts.Repo
	if dir == "" {
		dir = "."
	}
	repo, err := gitx.Open(ctx, dir)
	if err != nil {
		return nil, err
	}
	// The blob guard, from the first blob to worktree.json, which names
	// them: gc can't delete one in between (see "Garbage collection").
	guard, err := e.s.Lock(ctx)
	if err != nil {
		return nil, err
	}
	defer guard.Release()
	if !utf8.ValidString(repo.Dir) {
		return nil, fmt.Errorf("%q: Pairtree can't record a folder whose path isn't valid UTF-8", repo.Dir)
	}
	remotes, err := repo.Remotes(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range remotes {
		if !utf8.ValidString(r.Name) || !utf8.ValidString(r.URL) {
			return nil, fmt.Errorf("remote %q: Pairtree can't record a remote whose name or URL isn't valid UTF-8", r.Name)
		}
	}

	w := Worktree{ID: opts.id, Repo: repo.Dir, Gitlinks: true, Owner: opts.owner}
	if w.ID == "" {
		w.ID = store.NewID(store.PrefixWorktree)
	} else if !store.HasPrefix(w.ID, store.PrefixWorktree) {
		return nil, fmt.Errorf("%q is not a worktree ID", w.ID)
	}
	out := &Created{Skipped: []Skipped{}}
	blobs := e.s.NewBlobBatch(guard)
	var m Manifest
	if opts.FromWorkingCopy {
		w.Source = SourceWorkingCopy
		w.BaseCommit, err = repo.Head(ctx)
		if errors.Is(err, gitx.ErrNoCommits) {
			w.BaseCommit, err = "", nil
		}
		if err != nil {
			return nil, err
		}
		m, err = recordWorkingCopy(ctx, repo, blobs, out)
	} else {
		w.Source = SourceCommit
		w.Rev = opts.Rev
		if w.Rev == "" {
			w.Rev = "HEAD"
			w.BaseCommit, err = repo.Head(ctx)
			if errors.Is(err, gitx.ErrNoCommits) {
				err = fmt.Errorf("%s: %w", repo.Dir, ErrNoCommits)
			}
		} else {
			if !utf8.ValidString(w.Rev) {
				return nil, fmt.Errorf("revision %q isn't valid UTF-8", w.Rev)
			}
			w.BaseCommit, err = repo.ResolveCommit(ctx, w.Rev)
		}
		if err != nil {
			return nil, err
		}
		m, err = recordCommit(ctx, repo, w.BaseCommit, true, blobs, out)
	}
	if err != nil {
		return nil, err
	}
	// The blobs must be durable before any document names them.
	if err := e.atStep("blobs"); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := blobs.Commit(); err != nil {
		return nil, err
	}
	for _, ent := range m {
		switch ent.Type {
		case TypeSymlink:
			out.Symlinks++
		case TypeGitlink:
			out.Gitlinks++
		default:
			out.Files++
		}
	}

	root, err := ProjectRoot(ctx, repo)
	if err != nil {
		return nil, err
	}
	// The project: looked up, locked (with the canonical URL's, so two
	// creates of one repository agree), and looked up again, until the
	// choice holds under the locks.
	var held *store.Locks
	var pid, kind, ident string
	for attempt := 0; ; attempt++ {
		look, err := e.lookupProject(root, remotes)
		if err != nil {
			return nil, err
		}
		if pid, kind, ident, err = look.choose(opts.Project); err != nil {
			return nil, err
		}
		// The identity decides the ID and is stored: a path identity is
		// the project folder's, which for a linked worktree is its main
		// working copy's, not checked above. (As a root it is checked
		// only if it is recorded: candidateRoot.)
		if !utf8.ValidString(ident) {
			return nil, fmt.Errorf("%q: Pairtree can't record a project identified by a path that isn't valid UTF-8", ident)
		}
		keys := []store.LockKey{store.WorktreeLock(w.ID)}
		for _, id := range look.lockIDs(pid) {
			keys = append(keys, store.ProjectLock(id))
		}
		if held, err = e.s.Lock(ctx, keys...); err != nil {
			return nil, err
		}
		again, err := e.lookupProject(root, remotes)
		if err != nil {
			held.Release()
			return nil, err
		}
		id2, _, _, err := again.choose(opts.Project)
		if err == nil && id2 == pid && slices.Equal(again.lockIDs(pid), look.lockIDs(pid)) {
			break
		}
		held.Release()
		if attempt >= 3 {
			if err == nil {
				err = fmt.Errorf("%s: its project keeps changing (%s, then %s)", root, pid, id2)
			}
			return nil, err
		}
	}
	defer held.Release()
	if err := e.atStep("project"); err != nil {
		return nil, err
	}
	// Last chance to give up: nothing is written yet but blobs, which
	// nothing names.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.id != "" {
		// An interrupted create of this ID left at most an unpublished
		// folder, which this one overwrites.
		if _, err := e.Worktree(w.ID); !errors.Is(err, ErrNotFound) {
			if err == nil {
				err = fmt.Errorf("worktree %s already exists", w.ID)
			}
			return nil, err
		}
	}
	// The remotes recorded with the root are the root's own: a linked
	// worktree's Git config may differ from its main working copy's. A
	// candidate that can't be read or recorded isn't: a new project
	// then has no root until a later create or pair-tree project root
	// gives it one, and an existing one keeps its document.
	cand := candidateRoot(ctx, repo, root, remotes)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	newRoot, newRemotes := cand.root, cand.remotes
	if cand.err != nil {
		newRoot, newRemotes = "", nil
	}
	p, created, err := e.findProject(held, pid, kind, ident, newRoot, newRemotes)
	if err != nil {
		return nil, err
	}
	if created && cand.err != nil {
		out.Warnings = append(out.Warnings, fmt.Sprintf("project %s is recorded without a root folder: %v", p.ID, cand.err))
	}
	w.Project = p.ID
	w.Created = e.now()

	startPath, err := e.worktreePath(w.ID, StartFile)
	if err != nil {
		return nil, err
	}
	if err := e.atStep("start"); err != nil {
		return nil, err
	}
	if err := e.s.WriteJSON(startPath, Start{Manifest: m}); err != nil {
		return nil, err
	}
	headPath, err := e.worktreePath(w.ID, HeadFile)
	if err != nil {
		return nil, err
	}
	if err := e.atStep("head"); err != nil {
		return nil, err
	}
	if err := e.s.WriteJSON(headPath, State{Manifest: m}); err != nil {
		return nil, err
	}
	wtPath, err := e.worktreePath(w.ID, WorktreeFile)
	if err != nil {
		return nil, err
	}
	if err := e.atStep("worktree"); err != nil {
		return nil, err
	}
	if err := e.s.WriteJSON(wtPath, w); err != nil {
		return nil, err
	}
	if !created {
		// The worktree is published: a failure here leaves the project's
		// previous root and remotes, which still work, and is a warning.
		// A root that is still a working copy of the project stays.
		err := e.atStep("update-project")
		if err == nil {
			err = e.refreshProject(ctx, held, p, cand)
		}
		if err != nil {
			out.Warnings = append(out.Warnings, fmt.Sprintf("updating project %s's folder and remotes: %v", p.ID, err))
		}
	}
	out.Worktree, out.Project, out.ProjectCreated = w, *p, created
	return out, nil
}

// recordCommit returns the manifest of commit's tree, storing each blob
// once. Submodules are gitlink entries if gitlinks is set (a worktree
// that records them), else skipped.
func recordCommit(ctx context.Context, repo *gitx.Repo, commit string, gitlinks bool, blobs *store.BlobBatch, out *Created) (Manifest, error) {
	entries, err := repo.LsTree(ctx, commit)
	if err != nil {
		return nil, err
	}
	m := Manifest{}
	byOID := map[string][]gitx.TreeEntry{}
	var oids []string
	for _, te := range entries {
		switch {
		case te.Mode == gitx.ModeGitlink && te.Type == "commit":
			if err := CheckPath(te.Path); err != nil {
				return nil, fmt.Errorf("commit %s: %w", commit, err)
			}
			switch {
			case !gitlinks:
				out.Skipped = append(out.Skipped, Skipped{te.Path, SkipSubmodule})
			case IsJJ(te.Path):
				out.Skipped = append(out.Skipped, Skipped{te.Path, SkipJJ})
			case IsGenerated(te.Path):
				out.Skipped = append(out.Skipped, Skipped{te.Path, SkipGenerated})
			case !ValidOID(te.OID):
				return nil, fmt.Errorf("%s in commit %s is a submodule at %q, not a commit id", te.Path, commit, te.OID)
			default:
				m[te.Path] = Gitlink(te.OID)
			}
			continue
		case te.Type != "blob" || te.Mode != gitx.ModeFile && te.Mode != gitx.ModeExecutable && te.Mode != gitx.ModeSymlink:
			return nil, fmt.Errorf("%s in commit %s has unsupported mode %s (%s)", te.Path, commit, te.Mode, te.Type)
		}
		if err := CheckPath(te.Path); err != nil {
			return nil, fmt.Errorf("commit %s: %w", commit, err)
		}
		if IsJJ(te.Path) {
			out.Skipped = append(out.Skipped, Skipped{te.Path, SkipJJ})
			continue
		}
		if IsGenerated(te.Path) {
			out.Skipped = append(out.Skipped, Skipped{te.Path, SkipGenerated})
			continue
		}
		if byOID[te.OID] == nil {
			oids = append(oids, te.OID)
		}
		byOID[te.OID] = append(byOID[te.OID], te)
	}
	err = repo.ReadBlobs(ctx, oids, func(oid string, data []byte) error {
		hash, err := blobs.Put(data)
		if err != nil {
			return err
		}
		for _, te := range byOID[oid] {
			if te.Mode == gitx.ModeSymlink {
				m[te.Path] = Symlink(hash)
			} else {
				m[te.Path] = File(te.Mode, hash)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return m, nil
}

// recordWorkingCopy returns the manifest of the files on disk that are in
// the index or that are untracked and not ignored, storing their contents.
// Indexed submodules are gitlink entries whatever is on disk: the commit
// checked out there, else the index's (see readGitlink). Symbolic
// links are recorded, never followed: a path under a symbolically linked
// folder is skipped. Indexed paths missing from disk are absent. Folders
// (nested repositories) and special files are skipped.
func recordWorkingCopy(ctx context.Context, repo *gitx.Repo, blobs *store.BlobBatch, out *Created) (Manifest, error) {
	files, err := repo.LsFiles(ctx)
	if err != nil {
		return nil, err
	}
	w, err := newWalker(repo.Dir)
	if err != nil {
		return nil, err
	}
	defer w.close()
	m := Manifest{}
	oidLen := 0
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p := f.Path
		if f.Mode == "" && strings.HasSuffix(p, "/") {
			p = strings.TrimSuffix(p, "/")
			if err := CheckPath(p); err != nil {
				return nil, err
			}
			out.Skipped = append(out.Skipped, Skipped{p, SkipNested})
			continue
		}
		if err := CheckPath(p); err != nil {
			return nil, err
		}
		if IsJJ(p) {
			out.Skipped = append(out.Skipped, Skipped{p, SkipJJ})
			continue
		}
		if IsGenerated(p) {
			out.Skipped = append(out.Skipped, Skipped{p, SkipGenerated})
			continue
		}
		if f.Mode == gitx.ModeGitlink {
			state, oid, err := readGitlink(ctx, w, repo.Dir, p)
			if err == nil && state == gitlinkInitialized {
				if oidLen == 0 {
					oidLen, err = repo.OIDLength(ctx)
				}
				// A repository of another object format there is
				// obstructing the submodule, as the scan reads it: the
				// index's commit is recorded.
				if err == nil && len(oid) != oidLen {
					state = gitlinkOther
				}
			}
			switch {
			case err != nil:
				return nil, err
			case state == gitlinkInitialized:
				m[p] = Gitlink(oid)
			case f.Unmerged || !ValidOID(f.OID):
				out.Skipped = append(out.Skipped, Skipped{p, SkipUnmerged})
			default:
				m[p] = Gitlink(f.OID)
			}
			continue
		}
		ent, data, reason, err := w.read(p)
		if err != nil {
			return nil, err
		}
		switch {
		case reason != "":
			out.Skipped = append(out.Skipped, Skipped{p, reason})
		case ent == nil:
			// Missing from disk.
		default:
			hash, err := blobs.Put(data)
			if err != nil {
				return nil, err
			}
			ent.Hash = hash
			m[p] = *ent
		}
	}
	return m, nil
}

// walker reads paths below a folder without following any symbolic link:
// every folder on the way is opened as an os.Root, relative to its parent,
// and checked to be the very folder that Lstat found there, so a folder
// swapped for a link while it runs is noticed rather than followed.
type walker struct {
	roots map[string]*os.Root // by slash-separated folder path; "" is the top
	bad   map[string]string   // folders that can't be entered, and why
	// exact makes a name count only if its folder has an entry spelled
	// exactly so, on a file system that ignores letter case.
	exact bool
	names map[string]map[string]bool // folder listings, for exact
}

// spelled reports whether the folder d has an entry spelled exactly name.
// It is always true unless the walker is exact.
func (w *walker) spelled(d, name string) (bool, error) {
	if !w.exact {
		return true, nil
	}
	names, err := w.entries(d)
	return names[name], err
}

// entries returns the names in the folder d; none if it can't be
// entered.
func (w *walker) entries(d string) (map[string]bool, error) {
	if names, ok := w.names[d]; ok {
		return names, nil
	}
	r, _, err := w.dir(d)
	if err != nil || r == nil {
		return nil, err
	}
	f, err := r.Open(".")
	if err != nil {
		return nil, err
	}
	list, err := f.Readdirnames(-1)
	f.Close()
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, n := range list {
		names[n] = true
	}
	if w.names == nil {
		w.names = map[string]map[string]bool{}
	}
	w.names[d] = names
	return names, nil
}

// actual returns the path on disk that p names on a file system that
// ignores letter case: each name as its folder spells it. ok is false if
// nothing is there.
func (w *walker) actual(p string) (string, bool, error) {
	out := ""
	for _, name := range strings.Split(p, "/") {
		names, err := w.entries(out)
		if err != nil || names == nil {
			return "", false, err
		}
		found := names[name]
		if !found {
			var alike []string
			for n := range names {
				// Full folding only where the file system is known to
				// ignore case.
				if w.exact && sameFolded(n, name) || !w.exact && strings.EqualFold(n, name) {
					alike = append(alike, n)
				}
			}
			if len(alike) == 0 {
				return "", false, nil
			}
			slices.Sort(alike)
			name = alike[0]
		}
		if out != "" {
			out += "/"
		}
		out += name
	}
	return out, true, nil
}

func newWalker(top string) (*walker, error) {
	r, err := os.OpenRoot(top)
	if err != nil {
		return nil, err
	}
	return &walker{roots: map[string]*os.Root{"": r}, bad: map[string]string{}, exact: caseInsensitive(top)}, nil
}

func (w *walker) close() {
	for _, r := range w.roots {
		r.Close()
	}
}

// evict closes the open folders that aren't d or above it. Paths come
// sorted, so a folder's paths are contiguous: one that is left is not
// needed again, and at most one folder per level stays open.
func (w *walker) evict(d string) {
	for k, r := range w.roots {
		if k != "" && k != d && !strings.HasPrefix(d, k+"/") {
			r.Close()
			delete(w.roots, k)
		}
	}
}

// maxAttempts bounds how often the walker looks at a path again when it
// changes between Lstat and open (an editor saving by rename, say).
const maxAttempts = 4

// errChanged says a path kept changing while the walker read it.
var errChanged = errors.New("changed while it was being read; try again")

// changed reports whether name in r is no longer what st describes.
func changed(r *os.Root, name string, st fs.FileInfo) bool {
	now, err := r.Lstat(name)
	return err != nil || now.Mode().Type() != st.Mode().Type() || !os.SameFile(st, now)
}

// dir returns the open folder at the slash-separated path d, or the
// reason it can't be entered: SkipUnderLink, or "" if it doesn't exist
// (as a folder) on disk.
func (w *walker) dir(d string) (*os.Root, string, error) {
	if r, ok := w.roots[d]; ok {
		return r, "", nil
	}
	if reason, ok := w.bad[d]; ok {
		return nil, reason, nil
	}
	parentPath, name := "", d
	if i := strings.LastIndexByte(d, '/'); i >= 0 {
		parentPath, name = d[:i], d[i+1:]
	}
	parent, reason, err := w.dir(parentPath)
	if err != nil || parent == nil {
		return nil, reason, err
	}
	fail := func(reason string) (*os.Root, string, error) {
		w.bad[d] = reason
		return nil, reason, nil
	}
	for attempt := 1; ; attempt++ {
		st, err := parent.Lstat(name)
		switch {
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
			return fail("")
		case err != nil:
			return nil, "", err
		case st.Mode()&fs.ModeSymlink != 0:
			return fail(SkipUnderLink)
		case !st.IsDir():
			return fail("")
		}
		if ok, err := w.spelled(parentPath, name); err != nil {
			return nil, "", err
		} else if !ok {
			return fail("") // another spelling's folder
		}
		r, err := parent.OpenRoot(name)
		if err != nil {
			if attempt < maxAttempts && changed(parent, name, st) {
				continue // look again: it was replaced or removed
			}
			return nil, "", err
		}
		opened, err := r.Stat(".")
		if err != nil {
			r.Close()
			return nil, "", err
		}
		if !os.SameFile(st, opened) {
			// OpenRoot followed a link swapped in after Lstat.
			r.Close()
			if attempt < maxAttempts {
				continue
			}
			return nil, "", fmt.Errorf("%s: %w", d, errChanged)
		}
		w.roots[d] = r
		return r, "", nil
	}
}

// read returns the entry (without its hash) and contents of the
// slash-separated path p: a regular file or a symbolic link. A path missing
// from disk gives a nil entry; one that can't be recorded gives a reason.
// A file that can't be read is an error.
func (w *walker) read(p string) (ent *Entry, data []byte, reason string, err error) {
	d, name := "", p
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		d, name = p[:i], p[i+1:]
	}
	w.evict(d)
	r, reason, err := w.dir(d)
	if err != nil || r == nil {
		return nil, nil, reason, err
	}
	for attempt := 1; ; attempt++ {
		st, err := r.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil, nil, "", nil
		}
		if err != nil {
			return nil, nil, "", err
		}
		switch {
		case st.Mode().IsRegular():
			ent, data, err := readFile(r, name, st)
			if errors.Is(err, errChanged) && attempt < maxAttempts {
				continue
			}
			if err != nil {
				return nil, nil, "", fmt.Errorf("%s: %w", p, err)
			}
			return ent, data, "", nil
		case st.Mode()&fs.ModeSymlink != 0:
			// The name has no folder part, so nothing is followed.
			target, err := r.Readlink(name)
			if err != nil {
				if attempt < maxAttempts && changed(r, name, st) {
					continue
				}
				return nil, nil, "", err
			}
			return &Entry{Type: TypeSymlink}, []byte(target), "", nil
		case st.IsDir():
			return nil, nil, SkipFolder, nil
		default:
			return nil, nil, SkipSpecial, nil
		}
	}
}

// readFile reads the regular file name in r that Lstat described as st.
// os.Root follows a link inside the root, so the opened file is checked to
// be st itself; errChanged says it was replaced in between.
func readFile(r *os.Root, name string, st fs.FileInfo) (*Entry, []byte, error) {
	f, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if changed(r, name, st) {
			return nil, nil, errChanged
		}
		return nil, nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(st, opened) {
		return nil, nil, errChanged
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, nil, err
	}
	// Git keeps one executable bit: the owner's.
	mode := ModeFile
	if opened.Mode().Perm()&0o100 != 0 {
		mode = ModeExecutable
	}
	return &Entry{Type: TypeFile, Mode: mode}, data, nil
}
