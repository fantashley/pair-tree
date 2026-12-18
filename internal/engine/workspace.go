package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/jjx"
	"github.com/fantashley/pair-tree/internal/store"
	"golang.org/x/sys/unix"
)

// Workspaces: another working copy of a project's repository (a jj
// workspace or a Git worktree) beside its main one, adopted as a
// checkout, so a parallel agent session has a recorded folder of its
// own. See docs/DESIGN.md, "Workspaces: a folder per agent session".

// The kinds of workspace.
const (
	WorkspaceJJ  = "jj"
	WorkspaceGit = "git"
)

// The operations a workspace record is for.
const (
	workspaceAdd    = "add"
	workspaceRemove = "remove"
)

// The phases of a remove: the last step it finished (in this order).
const (
	phaseUnlisted   = "unlisted"
	phaseForgetting = "forgetting"
	phaseForgotten  = "forgotten"
	phaseStaged     = "staged"
)

// The phases of an add: "" (recorded; nothing made yet), creating (jj
// or Git may have begun the folder), created (they finished it).
const (
	phaseCreating = "creating"
	phaseCreated  = "created"
)

var phaseOrder = map[string]int{"": 0, phaseUnlisted: 1, phaseForgetting: 2, phaseForgotten: 3, phaseStaged: 4}

// workspaceRecord is workspaces/<folder-key>.json: an unfinished
// `workspace add` or `workspace remove` of a folder, which running the
// command again finishes.
type workspaceRecord struct {
	Op   string `json:"op"`
	Path string `json:"path"`
	// Main is the repository's main working copy, where jj and Git run.
	Main string `json:"main"`
	Name string `json:"name"`
	VCS  string `json:"vcs"`
	// Base is the commit an add starts the workspace at.
	Base string `json:"base,omitempty"`
	// A remove's token names the file it puts in the folder
	// (.pairtree/staging/remove-<token>), which tells the folder from
	// one made at its path later, and Staged the hidden sibling it
	// renames the folder to before deleting it. Phase is the last step
	// it finished: "", unlisted, staged, forgotten. An add's phase is
	// "", creating or created.
	Token    string `json:"token,omitempty"`
	Staged   string `json:"staged,omitempty"`
	Phase    string `json:"phase,omitempty"`
	Checkout string `json:"checkout,omitempty"`
	Worktree string `json:"worktree,omitempty"`
	// GitDir is the workspace's Git registration: the worktree's
	// administrative folder (in the common folder's worktrees/), which
	// the folder's .git file named, and GitDirID the token Pairtree
	// wrote in it (gitAdminMark), which a registration made at the same
	// path later doesn't have. A remove records them at its start, an
	// add once Git made the folder.
	GitDir   string `json:"git_dir,omitempty"`
	GitDirID string `json:"git_dir_id,omitempty"`
	// Fork is an add's fork of the current thread (--fork), planned
	// before the workspace is made.
	Fork *workspaceFork `json:"fork,omitempty"`
	// Project is the project an add records the workspace's worktree
	// into: the forked worktree's, else the source folder's checkout's,
	// if it is one (docs/DESIGN.md, "One repository, many spellings").
	Project string `json:"project,omitempty"`
	// Force says a remove began with --force: its retries need it too.
	Force bool      `json:"force,omitempty"`
	Time  time.Time `json:"time"`
}

// ErrWorkspaceRemoving is wrapped by the error of an adopt, a mount
// --existing-checkout or a workspace add of a folder whose workspace
// remove is unfinished.
var ErrWorkspaceRemoving = errors.New("a workspace remove of it is unfinished")

// ErrWorkspaceHalfMade is wrapped by the error of an adopt, a mount
// --existing-checkout or a workspace add of a folder an add was making
// when it stopped: jj or Git may have left it half checked out.
var ErrWorkspaceHalfMade = errors.New("an add was interrupted while making it")

// ErrWorkspaceRefused is wrapped by WorkspaceRemove's error for a
// workspace it won't remove as it is.
var ErrWorkspaceRefused = errors.New("not removed")

var workspaceNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// CheckWorkspaceName refuses a name `workspace add` can't use.
func CheckWorkspaceName(name string) error {
	if !workspaceNameRE.MatchString(name) || name == "default" || len(name) > 64 {
		return fmt.Errorf("%q is not a workspace name: use lower-case letters, digits, '.', '_' and '-', starting with a letter or digit (and not \"default\")", name)
	}
	return nil
}

// readWorkspaceRecord reads the record of the folder path, if any.
func (e *Engine) readWorkspaceRecord(path string) (rec *workspaceRecord, recPath string, err error) {
	recPath, err = e.s.WorkspacePath(store.FolderKey(path))
	if err != nil {
		return nil, "", err
	}
	var r workspaceRecord
	if err := store.ReadJSON(recPath, &r); errors.Is(err, fs.ErrNotExist) {
		return nil, recPath, nil
	} else if err != nil {
		return nil, recPath, err
	}
	if r.Path != path || (r.Op != workspaceAdd && r.Op != workspaceRemove) {
		return nil, recPath, fmt.Errorf("%s doesn't record a workspace add or remove of %s", recPath, path)
	}
	return &r, recPath, nil
}

// checkNotRemoving refuses the folder path while a workspace remove of
// it is unfinished, or while an add's jj or Git command may have left it
// half made, or, unless forking (the add itself adopting it), while an
// add with a fork is unfinished: adopting it otherwise would publish
// its worktree without its owner. The caller holds the folder's lock.
func (e *Engine) checkNotRemoving(path string, forking bool) error {
	rec, _, err := e.readWorkspaceRecord(path)
	if err != nil {
		return err
	}
	switch {
	case rec != nil && rec.Op == workspaceRemove:
		return fmt.Errorf("%s: %w: run `pair-tree workspace remove %s` to finish it", path, ErrWorkspaceRemoving, path)
	case rec != nil && rec.Phase == phaseCreating:
		return fmt.Errorf("%s: %w: `pair-tree workspace remove --force %s` cancels it", path, ErrWorkspaceHalfMade, path)
	case rec != nil && rec.Fork != nil && !forking:
		return fmt.Errorf("%s: %w: run `pair-tree workspace add %s --fork` in %s again to finish it, or `pair-tree workspace remove --force %s` to cancel it",
			path, ErrWorkspaceForking, rec.Name, rec.Main, path)
	}
	return nil
}

// WorkspaceAddOptions say what WorkspaceAdd makes.
type WorkspaceAddOptions struct {
	// Dir is a folder of the repository to add a workspace to.
	Dir string
	// Name is the workspace's name; "" picks the lowest free number
	// from 2 up (or, with Target, the folder's name).
	Name string
	// Target is the new folder; "" means <parent>/<base>-<Name> beside
	// the main working copy.
	Target string
	// Revision is the commit to start at; "" means @- (jj) or HEAD.
	Revision string
	// Git makes a Git worktree even in a jj repository.
	Git bool
	// Fork makes the workspace's worktree a fork's: a new thread that
	// copies the conversation of the thread owning the checkout around
	// Dir, and owns the worktree from the start.
	Fork bool
	// OnPath, if set, is told the folder before anything is written.
	OnPath func(path string)
}

// WorkspaceAdded is the result of WorkspaceAdd.
type WorkspaceAdded struct {
	Path     string `json:"path"`
	Name     string `json:"name"`
	VCS      string `json:"vcs"`
	Base     string `json:"base"`
	Worktree string `json:"worktree"`
	Checkout string `json:"checkout"`
	// Thread is the fork's thread, with --fork, and ForkedFrom the
	// thread and event it copies.
	Thread     string        `json:"thread,omitempty"`
	ForkedFrom *ThreadParent `json:"forked_from,omitempty"`
	// Resumed says it finished an add that was interrupted.
	Resumed  bool     `json:"resumed,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// rootCommit is the commit ID jj gives its root commit.
var rootCommit = strings.Repeat("0", 40)

// workspaceVCS decides whether a workspace of src is a jj workspace or
// a Git worktree: jj in a colocated jj repository (with jj new enough),
// unless git. A jj repository jj can't make one in is refused.
func workspaceVCS(ctx context.Context, src *gitx.Repo, git bool) (*jjx.JJ, error) {
	if git {
		return nil, nil
	}
	fi, err := os.Lstat(filepath.Join(src.Dir, JJDir))
	if errors.Is(err, fs.ErrNotExist) || err == nil && !fi.IsDir() {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	refuse := func(why string) error {
		return fmt.Errorf("%s is a jj repository, but %s: upgrade jj (%s or later), pass --git for a Git worktree (where jj doesn't work), or use `pair-tree thread fork` and `pair-tree worktree mount` for a managed checkout",
			src.Dir, why, jjx.MinWorkspaceVersion)
	}
	j, err := findJJ(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, refuse(err.Error())
	}
	if j.Version.Less(jjx.MinWorkspaceVersion) {
		return nil, refuse(fmt.Sprintf("jj %s can't give a workspace a Git worktree", j.Version))
	}
	root, err := j.GitRoot(ctx, src.Dir)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, refuse(fmt.Sprintf("jj can't read it (%v)", err))
	}
	common, err := src.CommonDir(ctx)
	if err != nil {
		return nil, err
	}
	if !samePath(root, common, src.Dir) {
		return nil, refuse(fmt.Sprintf("it isn't colocated with its Git repository (jj uses %s)", root))
	}
	return j, nil
}

// canonicalTarget returns path absolute, with the symbolic links of its
// parent resolved (the folder itself may not exist).
func canonicalTarget(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(abs)), nil
}

func exists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// WorkspaceAdd makes a workspace of the repository at opts.Dir and
// adopts it as a checkout, under the new folder's lock. A record written
// before the workspace is made lets the same command, run again, finish
// an add that was interrupted.
func (e *Engine) WorkspaceAdd(ctx context.Context, opts WorkspaceAddOptions) (*WorkspaceAdded, error) {
	dir, err := ResolveFolder(cmpOr(opts.Dir, "."))
	if err != nil {
		return nil, err
	}
	top, err := gitx.TopLevel(ctx, dir)
	if err != nil {
		return nil, err
	}
	src, err := gitx.Open(ctx, top)
	if err != nil {
		return nil, err
	}
	main, ok, err := src.MainWorkTree(ctx)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%s: the repository's main working copy is bare, so there is no folder to put a workspace beside", src.Dir)
	}
	j, err := workspaceVCS(ctx, src, opts.Git)
	if err != nil {
		return nil, err
	}
	var jjNames []string
	gitList, err := src.Worktrees(ctx)
	if err != nil {
		return nil, err
	}
	if j != nil {
		ws, err := j.Workspaces(ctx, src.Dir)
		if err != nil {
			return nil, err
		}
		for _, w := range ws {
			jjNames = append(jjNames, w.Name)
		}
	}

	// The name and the folder.
	name := opts.Name
	if name != "" {
		if err := CheckWorkspaceName(name); err != nil {
			return nil, err
		}
	}
	var target string
	switch {
	case opts.Target != "":
		if target, err = canonicalTarget(opts.Target); err != nil {
			return nil, err
		}
		if name == "" {
			name = filepath.Base(target)
			if err := CheckWorkspaceName(name); err != nil {
				return nil, fmt.Errorf("%w; name the workspace", err)
			}
		}
	case name != "":
		target = workspaceFolder(main, name)
	default:
		if opts.Fork {
			// An interrupted add with a fork isn't left behind for a
			// new number: it would keep its folder's sessions waiting.
			rec, err := e.findForkAdd(func(r *workspaceRecord) bool { return samePath(r.Main, main, src.Dir) })
			if err != nil {
				return nil, err
			}
			if rec != nil {
				again := "pair-tree workspace add " + rec.Name + " --fork"
				if rec.Path != workspaceFolder(main, rec.Name) {
					again = fmt.Sprintf("pair-tree workspace add %s --dir %s --fork", rec.Name, rec.Path)
				}
				return nil, fmt.Errorf("an interrupted `workspace add --fork` of %s is unfinished: run `%s` to finish it (or `pair-tree workspace remove --force %s` to cancel it) first",
					rec.Path, again, rec.Path)
			}
		}
		for n := 2; ; n++ {
			if n > 1000 {
				return nil, errors.New("no free workspace name; name one")
			}
			cand := strconv.Itoa(n)
			p := workspaceFolder(main, cand)
			taken, err := exists(p)
			if err != nil {
				return nil, err
			}
			if !taken {
				rec, _, err := e.readWorkspaceRecord(p)
				if err != nil {
					return nil, err
				}
				taken = rec != nil || slices.Contains(jjNames, cand) ||
					slices.ContainsFunc(gitList, func(w gitx.Worktree) bool { return samePath(w.Path, p, src.Dir) })
			}
			if !taken {
				name, target = cand, p
				break
			}
		}
	}
	if target == main || target == src.Dir {
		return nil, fmt.Errorf("%s is the repository's own folder", target)
	}

	if opts.Fork {
		// Refused before anything is said or written, unless finishing
		// an add that planned its fork already (its thread may be gone).
		if rec, _, err := e.readWorkspaceRecord(target); err != nil {
			return nil, err
		} else if rec == nil || rec.Fork == nil {
			if _, _, err := e.forkSource(src.Dir); err != nil {
				return nil, err
			}
		}
	}
	if opts.OnPath != nil {
		opts.OnPath(target)
	}
	held, err := e.s.Lock(ctx, store.FolderLock(store.FolderKey(target)))
	if err != nil {
		return nil, err
	}
	defer held.Release()
	rec, recPath, err := e.readWorkspaceRecord(target)
	if err != nil {
		return nil, err
	}
	out := &WorkspaceAdded{Path: target, Name: name, VCS: WorkspaceGit}
	fresh := false
	if j != nil {
		out.VCS = WorkspaceJJ
	}
	// jjDir is where jj runs: the source folder if it is a jj workspace,
	// else (an add resumed from a Git worktree of the repository, where
	// jj doesn't work) the main working copy.
	jjDir := src.Dir
	switch {
	case rec != nil && rec.Op == workspaceRemove:
		return nil, fmt.Errorf("%s: %w: run `pair-tree workspace remove %s` to finish it", target, ErrWorkspaceRemoving, target)
	case rec != nil:
		// Finish it as it began: its kind and base, unless the command
		// asks for others explicitly.
		conflict := rec.Name != name || rec.Main != main || opts.Git && rec.VCS != WorkspaceGit || opts.Fork != (rec.Fork != nil)
		if !conflict {
			// Its kind first: a revision is resolved as the add
			// resolved its base (jj's revsets or Git's revisions).
			if rec.VCS == WorkspaceJJ {
				if j == nil {
					jjDir = rec.Main
					if j, err = findJJ(ctx); err != nil {
						return nil, err
					}
				}
			} else {
				j = nil
			}
		}
		if !conflict && opts.Revision != "" {
			base, _, err := e.workspaceBase(ctx, src, j, jjDir, opts.Revision)
			if err != nil {
				return nil, err
			}
			conflict = base != rec.Base
		}
		if conflict {
			fork := ""
			if rec.Fork != nil {
				fork = ", with --fork"
			}
			return nil, fmt.Errorf("an interrupted add of %s began workspace %q (%s, at %s%s): run it again with those, or cancel it with `pair-tree workspace remove --force %s`",
				target, rec.Name, rec.VCS, shortCommit(rec.Base), fork, target)
		}
		out.VCS, out.Base, out.Resumed = rec.VCS, rec.Base, true
	default:
		fresh = true
		// Listed again under the folder's lock: what is there now.
		if gitList, err = src.Worktrees(ctx); err != nil {
			return nil, err
		}
		if j != nil {
			ws, err := j.Workspaces(ctx, src.Dir)
			if err != nil {
				return nil, err
			}
			jjNames = jjNames[:0]
			for _, w := range ws {
				jjNames = append(jjNames, w.Name)
			}
		}
		if j != nil && slices.Contains(jjNames, name) {
			return nil, fmt.Errorf("the jj repository has a workspace named %q already", name)
		}
		if w, ref, err := e.CheckoutAt(target); err == nil {
			return nil, fmt.Errorf("%s is checkout %s of worktree %s already", target, ref.ID, w.ID)
		}
		if taken, err := exists(target); err != nil {
			return nil, err
		} else if taken {
			return nil, fmt.Errorf("%s exists already (`pair-tree adopt %s` adopts a workspace made by hand)", target, target)
		}
		if slices.ContainsFunc(gitList, func(w gitx.Worktree) bool { return samePath(w.Path, target, src.Dir) }) {
			// Only an add's own leftovers are cleaned up.
			return nil, fmt.Errorf("Git registers a worktree at %s already, whose folder is gone: `git worktree prune` drops it (unlock it first if it is locked)", target)
		}
		base, warning, err := e.workspaceBase(ctx, src, j, jjDir, opts.Revision)
		if err != nil {
			return nil, err
		}
		if warning != "" {
			out.Warnings = append(out.Warnings, warning)
		}
		out.Base = base
		rec = &workspaceRecord{Op: workspaceAdd, Path: target, Main: main, Name: name, VCS: out.VCS, Base: base, Time: e.now()}
		if w, _, err := e.CheckoutAt(src.Dir); err == nil {
			rec.Project = w.Project
		} else if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
		writeRecord := func() error {
			if err := e.atStep("workspace-record"); err != nil {
				return err
			}
			return e.s.WriteJSON(recPath, rec)
		}
		if opts.Fork {
			// The fork is planned, and the record written, holding the
			// forked thread's locks.
			warnings, err := e.planWorkspaceFork(ctx, src.Dir, target, base, func(f *workspaceFork) error {
				rec.Fork = f
				if w, err := e.Worktree(f.FromWorktree); err == nil {
					rec.Project = w.Project
				}
				return writeRecord()
			})
			out.Warnings = append(out.Warnings, warnings...)
			if err != nil {
				return nil, err
			}
		} else if err := writeRecord(); err != nil {
			return nil, err
		}
	}
	if rec.Fork != nil {
		out.Thread = rec.Fork.Thread
		out.ForkedFrom = &ThreadParent{Thread: rec.Fork.From, Event: rec.Fork.At}
	}

	// The workspace.
	if _, ref, err := e.CheckoutAt(target); err == nil {
		if there, err := exists(target); err != nil {
			return nil, err
		} else if !there {
			return nil, fmt.Errorf("checkout %s is registered at %s, but the folder is gone", ref.ID, target)
		}
	}
	if w, ref, err := e.CheckoutAt(target); err == nil {
		if rec.Fork != nil && w.ID != rec.Fork.Worktree {
			// Only the add adopts a folder it forks into: this checkout
			// is someone else's doing.
			return nil, fmt.Errorf("%s is checkout %s of worktree %s, not of the worktree %s the add planned for its fork: `pair-tree workspace remove --force %s` cancels the add",
				target, ref.ID, w.ID, rec.Fork.Worktree, target)
		}
		if rec.Fork != nil && w.Owner != rec.Fork.Thread {
			// Owner changes are refused while the record exists, so
			// this is a change the add can't account for.
			return nil, fmt.Errorf("worktree %s at %s isn't owned by the fork %s the add planned (its owner is %q): `pair-tree workspace remove --force %s` cancels the add",
				w.ID, target, rec.Fork.Thread, w.Owner, target)
		}
		// Adopted (by this add, interrupted, or by an agent session
		// started there): settle the adopt's intent, if left.
		settled, _, err := e.settleHeld(ctx, target)
		if err != nil {
			return nil, err
		}
		if settled != nil {
			out.Warnings = append(out.Warnings, settled.Warnings...)
		}
		out.Worktree, out.Checkout = w.ID, ref.ID
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	} else {
		taken, err := exists(target)
		if err != nil {
			return nil, err
		}
		switch {
		case !taken:
			// What an interrupted creation registered goes first: jj and
			// Git refuse a path they list. (A new add checked above that
			// nothing registers its folder.)
			if !fresh {
				unproved, err := e.forgetRegistrations(ctx, rec, j)
				if err != nil {
					return nil, err
				}
				if len(unproved) > 0 {
					return nil, fmt.Errorf("%s: %w, and %s still register it, which Pairtree can't tell from someone else's: if the add made them, drop them and run it again; or cancel the add with `pair-tree workspace remove --force %s`",
						target, ErrWorkspaceHalfMade, strings.Join(unproved, "; "), target)
				}
			}
			if err := e.saveRecord(rec, recPath, phaseCreating); err != nil {
				return nil, err
			}
			if err := e.atStep("workspace-create"); err != nil {
				return nil, err
			}
			if j != nil {
				ws, err := j.AddWorkspace(ctx, jjDir, name, out.Base, target)
				if err != nil {
					return nil, fmt.Errorf("making the workspace: %w", err)
				}
				out.Warnings = append(out.Warnings, ws...)
			} else if err := src.AddWorktree(ctx, target, out.Base); err != nil {
				return nil, fmt.Errorf("making the workspace: %w", err)
			}
			if err := e.atStep("workspace-created"); err != nil {
				return nil, err
			}
			rec.GitDirID = strings.TrimPrefix(store.NewID(store.PrefixOp), store.PrefixOp+"_")
			if rec.GitDir, err = gitRegistration(target, rec.GitDirID); err != nil {
				return nil, err
			}
			if err := e.saveRecord(rec, recPath, phaseCreated); err != nil {
				return nil, err
			}
		case rec.Phase == phaseCreating:
			return nil, fmt.Errorf("%s: %w (jj or Git may have left it half checked out): `pair-tree workspace remove --force %s` cancels it; then add it again", target, ErrWorkspaceHalfMade, target)
		case rec.Phase != phaseCreated:
			return nil, fmt.Errorf("%s is there, but the interrupted add hadn't begun making it: `pair-tree workspace remove --force %s` cancels that add", target, target)
		default:
			if err := e.checkMadeWorkspace(ctx, src, j, jjDir, target, name); err != nil {
				return nil, err
			}
		}
		var as adoptAs
		if rec.Fork != nil {
			// The fork's thread, then its worktree, owned by it from
			// the start, recorded from the base commit.
			if err := e.writeWorkspaceFork(ctx, rec.Fork); err != nil {
				return nil, err
			}
			as = adoptAs{worktree: rec.Fork.Worktree, owner: rec.Fork.Thread, rev: rec.Base}
		}
		if err := e.atStep("workspace-adopt"); err != nil {
			return nil, err
		}
		repo, err := gitx.Open(ctx, target)
		if err != nil {
			return nil, err
		}
		if as.project, err = e.workspaceProject(ctx, repo, rec); err != nil {
			return nil, err
		}
		adopted, err := e.adoptHeld(ctx, repo, as)
		if err != nil {
			return nil, err
		}
		out.Warnings = append(out.Warnings, adopted.Warnings...)
		out.Worktree, out.Checkout = adopted.Worktree.ID, adopted.Checkout.ID
	}
	if err := e.atStep("workspace-done"); err != nil {
		return nil, err
	}
	if err := e.s.RemoveFile(recPath); err != nil {
		if rec.Fork != nil {
			// The record would keep the folder's sessions waiting.
			return nil, fmt.Errorf("removing %s: %w; run the add again to finish it", recPath, err)
		}
		out.Warnings = append(out.Warnings, fmt.Sprintf("removing %s: %v", recPath, err))
	}
	return out, nil
}

// workspaceFolder is the folder `workspace add NAME` makes beside the
// main working copy main.
func workspaceFolder(main, name string) string {
	return filepath.Join(filepath.Dir(main), filepath.Base(main)+"-"+name)
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// workspaceBase resolves the commit a workspace of src starts at:
// revision, else @- (jj, run in jjDir) or HEAD. warning says if src
// has uncommitted changes, which stay behind.
func (e *Engine) workspaceBase(ctx context.Context, src *gitx.Repo, j *jjx.JJ, jjDir, revision string) (base, warning string, err error) {
	const behind = "%s has uncommitted changes; they stay there, and the new workspace starts at %s without them"
	if j != nil {
		rev := cmpOr(revision, "@-")
		commits, err := j.Commits(ctx, jjDir, rev)
		if err != nil {
			return "", "", err
		}
		switch {
		case len(commits) == 0:
			return "", "", fmt.Errorf("%s names no commit", rev)
		case len(commits) > 1:
			return "", "", fmt.Errorf("%s names %d commits; pick one with --revision", rev, len(commits))
		case commits[0] == rootCommit:
			return "", "", fmt.Errorf("%s is jj's root commit; pick a commit with --revision", rev)
		}
		empty, err := j.Empty(ctx, jjDir, "@")
		if err != nil {
			return "", "", err
		}
		if !empty {
			warning = fmt.Sprintf(behind, jjDir, shortCommit(commits[0]))
		}
		return commits[0], warning, nil
	}
	if revision != "" {
		base, err = src.ResolveCommit(ctx, revision)
	} else {
		base, err = src.Head(ctx)
	}
	if errors.Is(err, gitx.ErrNoCommits) {
		return "", "", fmt.Errorf("%s has no commits yet: commit first, or pass --revision", src.Dir)
	}
	if err != nil {
		return "", "", err
	}
	changes, err := src.StatusPorcelain(ctx)
	if err != nil {
		return "", "", err
	}
	if len(changes) > 0 {
		warning = fmt.Sprintf(behind, src.Dir, shortCommit(base))
	}
	return base, warning, nil
}

// checkMadeWorkspace refuses a folder an interrupted add finds at
// target unless jj (run in jjDir) or Git lists it as the workspace
// that add made.
func (e *Engine) checkMadeWorkspace(ctx context.Context, src *gitx.Repo, j *jjx.JJ, jjDir, target, name string) error {
	refuse := fmt.Errorf("%s is there, but jj or Git doesn't list it as the workspace an interrupted add began: `pair-tree workspace remove --force %s` cancels that add", target, target)
	if j != nil {
		ws, err := j.Workspaces(ctx, jjDir)
		if err != nil {
			return err
		}
		found := false
		for _, w := range ws {
			if w.Name == name && samePath(w.Root, target, jjDir) {
				found = true
			}
		}
		if !found {
			return refuse
		}
	}
	list, err := src.Worktrees(ctx)
	if err != nil {
		return err
	}
	for _, w := range list {
		if samePath(w.Path, target, src.Dir) {
			return nil
		}
	}
	return refuse
}

// forgetRegistrations removes what jj and Git register for the folder
// of the interrupted add rec, only while nothing is at its path, and
// only what the add can prove it made: in phase created, the Git
// registration it recorded, holding its token, and the jj workspace
// rec.Name at that root (j nil means jj isn't used). In phase creating
// the add may have registered the folder before it stopped, but so may
// anyone since: what registers the path then is listed as unproved,
// and left. Before phase creating the add made nothing.
func (e *Engine) forgetRegistrations(ctx context.Context, rec *workspaceRecord, j *jjx.JJ) (unproved []string, err error) {
	if there, err := exists(rec.Path); err != nil || there {
		return nil, err
	}
	if rec.Phase != phaseCreating && rec.Phase != phaseCreated {
		return nil, nil
	}
	proved := rec.Phase == phaseCreated && rec.GitDirID != ""
	if rec.VCS == WorkspaceJJ {
		// jj's workspace is the add's only while the Git registration
		// jj made with it still holds the add's token (jj's forget
		// removes it; a workspace made again under the name has another).
		jjProved := false
		if proved {
			mark, err := adminMark(rec.GitDir)
			if err != nil {
				return nil, err
			}
			if mark == rec.GitDirID {
				if jjProved, err = adminRegisters(rec.GitDir, rec.Path); err != nil {
					return nil, err
				}
			}
		}
		if j == nil {
			if j, err = findJJ(ctx); err != nil {
				return nil, fmt.Errorf("forgetting jj workspace %s: %w", rec.Name, err)
			}
		}
		ws, err := j.Workspaces(ctx, rec.Main)
		if err != nil {
			return nil, err
		}
		for _, w := range ws {
			if w.Name != rec.Name || !samePath(w.Root, rec.Path, rec.Main) {
				continue
			}
			if !jjProved {
				unproved = append(unproved, fmt.Sprintf("jj workspace %s (`jj workspace forget %s` in %s drops it)", rec.Name, rec.Name, rec.Main))
				continue
			}
			if err := j.ForgetWorkspace(ctx, rec.Main, rec.Name); err != nil {
				return nil, err
			}
		}
	}
	mainRepo, err := gitx.Open(ctx, rec.Main)
	if err != nil {
		return nil, err
	}
	common, err := mainRepo.CommonDir(ctx)
	if err != nil {
		return nil, err
	}
	admins, err := os.ReadDir(filepath.Join(common, "worktrees"))
	if errors.Is(err, fs.ErrNotExist) {
		return unproved, nil
	}
	if err != nil {
		return nil, err
	}
	if proved {
		// Proved the add's and being deleted when it stopped.
		if err := finishDeleting(gitDeleting(rec.GitDir, rec.GitDirID)); err != nil {
			return nil, err
		}
	}
	seen := map[string]bool{}
	for _, a := range admins {
		if strings.HasPrefix(a.Name(), gitDeletePrefix) {
			// Being deleted (this add's is finished above).
			continue
		}
		name := a.Name()
		if n, ok := asideOf(name); ok {
			name = n
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		admin := filepath.Join(common, "worktrees", name)
		asides, err := asidesOf(filepath.Dir(admin), name)
		if err != nil {
			return nil, err
		}
		// Only a registration of this folder is touched at all.
		var registers []string
		for _, d := range append([]string{admin}, asides...) {
			ok, err := adminRegisters(d, rec.Path)
			if err != nil {
				return nil, err
			}
			if ok {
				registers = append(registers, d)
			}
		}
		if len(registers) == 0 {
			continue
		}
		if !proved || !samePath(admin, rec.GitDir, rec.Main) {
			// Not the one it recorded, with its token.
			for _, d := range registers {
				unproved = append(unproved, fmt.Sprintf("Git registration %s (`git worktree prune` drops it, or remove that folder)", d))
			}
			continue
		}
		warning, err := removeGitAdmin(admin, rec.GitDirID, rec.GitDirID, rec.Path)
		if err != nil {
			return nil, err
		}
		if warning != "" {
			return nil, errors.New(warning)
		}
	}
	return unproved, nil
}

// The places a registration is moved to before removeGitAdmin decides
// on it, so a retry finds it and knows where it came from:
// worktrees/.pairtree-aside-<op>-<name>, named per operation (op is a
// remove's token, or the add's registration token), so one left aside
// by another operation never stands in its way. One proved to be the
// operation's is renamed to worktrees/.pairtree-delete-<op>-<name>
// before it is deleted, so a retry finishes deleting it without the
// files that proved it. Older versions used
// worktrees/.pairtree-forget-<name>.
const (
	gitAsidePrefix       = ".pairtree-aside-"
	gitDeletePrefix      = ".pairtree-delete-"
	gitLegacyAsidePrefix = ".pairtree-forget-"
)

// gitAside is the place operation op moves the registration admin to.
func gitAside(admin, op string) string {
	return filepath.Join(filepath.Dir(admin), gitAsidePrefix+op+"-"+filepath.Base(admin))
}

// gitDeleting is the place operation op deletes the registration admin
// from, once proved its.
func gitDeleting(admin, op string) string {
	return filepath.Join(filepath.Dir(admin), gitDeletePrefix+op+"-"+filepath.Base(admin))
}

// asideOf returns the name of the registration an entry of worktrees/
// holds aside, if it is an aside (or being deleted).
func asideOf(entry string) (string, bool) {
	for _, prefix := range []string{gitAsidePrefix, gitDeletePrefix} {
		if rest, ok := strings.CutPrefix(entry, prefix); ok {
			if _, name, ok := strings.Cut(rest, "-"); ok && name != "" {
				return name, true
			}
			return "", false
		}
	}
	if name, ok := strings.CutPrefix(entry, gitLegacyAsidePrefix); ok && name != "" {
		return name, true
	}
	return "", false
}

// asidesOf lists the asides of the registration name in the folder dir
// (a common folder's worktrees/), any operation's, sorted.
func asidesOf(dir, name string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), gitDeletePrefix) {
			continue
		}
		if n, ok := asideOf(ent.Name()); ok && n == name {
			out = append(out, filepath.Join(dir, ent.Name()))
		}
	}
	return out, nil
}

// removeGitAdmin removes the Git worktree registration admin (a folder
// in the common folder's worktrees/) if it is the one meant: what `git
// worktree prune` does for one entry. It never touches a working tree.
// It first renames admin aside (gitAside, for the operation op), so the
// folder it checks can't change under it, then checks it: it must hold
// the token id (if given; else nothing may be at path, since a
// registration of a folder that is there is that folder's), and still
// register path. One that is meant is renamed to gitDeleting, then
// deleted; one that isn't is moved back, unless a registration took
// its name meanwhile: then it stays aside, with a warning. A retry
// finishes a deletion, and settles a registration it left aside the
// same way. An older version's aside of admin's name
// (gitLegacyAsidePrefix) is deleted the same way if it is the one
// meant (an interrupted try of this very removal), and else left: it
// may be another removal's, in flight. Other operations' asides are
// never touched.
func removeGitAdmin(admin, op, id, path string) (warning string, err error) {
	aside, deleting := gitAside(admin, op), gitDeleting(admin, op)
	legacy := filepath.Join(filepath.Dir(admin), gitLegacyAsidePrefix+filepath.Base(admin))
	if err := finishDeleting(deleting); err != nil {
		return "", err
	}
	// A registration Git has locked (its folder may be on a disk that
	// isn't mounted, or someone locked it since the remove began) is
	// never removed.
	for _, d := range []string{admin, aside, legacy} {
		if locked, err := exists(filepath.Join(d, "locked")); err != nil {
			return "", err
		} else if locked {
			if ok, err := adminRegisters(d, path); err != nil {
				return "", err
			} else if ok {
				return "", fmt.Errorf("%s: %w: Git has locked its worktree registration (%s): `git worktree unlock %s` first, then run it again", path, ErrWorkspaceRefused, d, path)
			}
		}
	}
	there, err := exists(aside)
	if err != nil {
		return "", err
	}
	if !there {
		if there, err = exists(admin); err != nil {
			return "", err
		}
		if there {
			if err := os.Rename(admin, aside); err != nil {
				return "", err
			}
			if err := store.SyncDir(filepath.Dir(admin)); err != nil {
				return "", err
			}
		}
	}
	if there {
		meant, err := gitAdminMeant(aside, id, path)
		if err != nil {
			return "", err
		}
		if meant {
			if err := deleteAside(aside, deleting); err != nil {
				return "", err
			}
		} else if err := renameDirNoReplace(aside, admin); errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTEMPTY) {
			warning = fmt.Sprintf("Git registration %s isn't this workspace's, and another took its name meanwhile: it is left at %s", admin, aside)
		} else if err != nil {
			return "", err
		} else if err := store.SyncDir(filepath.Dir(admin)); err != nil {
			return "", err
		}
	}
	if id != "" {
		if ok, err := exists(legacy); err != nil {
			return "", err
		} else if ok {
			if meant, err := gitAdminMeant(legacy, id, path); err != nil {
				return "", err
			} else if meant {
				if err := deleteAside(legacy, deleting); err != nil {
					return "", err
				}
			}
		}
	}
	return warning, nil
}

// deleteAside renames the registration aside, proved to be the one
// meant, to deleting, then deletes it.
func deleteAside(aside, deleting string) error {
	if err := os.Rename(aside, deleting); err != nil {
		return err
	}
	return finishDeleting(deleting)
}

// finishDeleting deletes the registration being deleted at deleting,
// if there. Its folder is synced first: the rename that put it there
// may not be durable yet (a stop between it and its sync), and must be
// before anything in it goes.
func finishDeleting(deleting string) error {
	if there, err := exists(deleting); err != nil || !there {
		return err
	}
	if err := store.SyncDir(filepath.Dir(deleting)); err != nil {
		return err
	}
	if err := os.RemoveAll(deleting); err != nil {
		return err
	}
	return store.SyncDir(filepath.Dir(deleting))
}

func gitAdminMeant(admin, id, path string) (bool, error) {
	if id != "" {
		got, err := adminMark(admin)
		if err != nil || got != id {
			return false, err
		}
	} else if there, err := exists(path); err != nil || there {
		return false, err
	}
	return adminRegisters(admin, path)
}

// adminRegisters reports whether the Git registration admin registers
// the folder path: its gitdir file names path/.git (relative to admin
// when Git writes relative paths).
func adminRegisters(admin, path string) (bool, error) {
	data, err := os.ReadFile(filepath.Join(admin, "gitdir"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	g := strings.TrimSpace(string(data))
	if !filepath.IsAbs(g) {
		g = filepath.Join(admin, g)
	}
	return resolveExisting(g) == resolveExisting(filepath.Join(path, ".git")), nil
}

// gitAdminMark is the file Pairtree writes in a Git worktree's
// registration (Git ignores files it doesn't know there) to tell it from
// one made later under the same name.
const gitAdminMark = "pairtree-workspace"

// markGitAdmin writes token to the registration admin, durably.
func markGitAdmin(admin, token string) error {
	p := filepath.Join(admin, gitAdminMark)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(token + "\n"); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return store.SyncDir(admin)
}

// adminMark returns the token in the registration admin, if any.
func adminMark(admin string) (string, error) {
	data, err := os.ReadFile(filepath.Join(admin, gitAdminMark))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSpace(string(data)), err
}

// gitRegistration returns the Git registration the .git file of the
// folder path names, if it has one, and marks it with token.
func gitRegistration(path, token string) (gitDir string, err error) {
	gitDir, linked, err := gitx.GitDirFile(path)
	if err != nil || !linked {
		return "", err
	}
	if _, err := os.Lstat(gitDir); errors.Is(err, fs.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	if token != "" {
		if err := markGitAdmin(gitDir, token); err != nil {
			return "", err
		}
	}
	return gitDir, nil
}

// forgetHeld removes the registrations of the remove rec while its own
// folder (holding its token) is at the path, so they can't be another
// folder's: jj's workspace rec.Name if jj lists it with that root (jj
// removes its Git worktree too), then the Git registration recorded in
// rec.GitDir, if still there.
func (e *Engine) forgetHeld(ctx context.Context, rec *workspaceRecord, warnings *[]string) error {
	if rec.VCS == WorkspaceJJ {
		j, err := findJJ(ctx)
		if err != nil {
			return fmt.Errorf("forgetting jj workspace %s: %w", rec.Name, err)
		}
		ws, err := j.Workspaces(ctx, rec.Main)
		if err != nil {
			return err
		}
		for _, w := range ws {
			if w.Name == rec.Name && samePath(w.Root, rec.Path, rec.Main) {
				if err := j.ForgetWorkspace(ctx, rec.Main, rec.Name); err != nil {
					return err
				}
			}
		}
	}
	if rec.GitDir != "" && rec.GitDirID != "" {
		warning, err := removeGitAdmin(rec.GitDir, rec.Token, rec.GitDirID, rec.Path)
		if warning != "" {
			*warnings = append(*warnings, warning)
		}
		return err
	}
	return nil
}

// WorkspaceRemoveOptions say how WorkspaceRemove works.
type WorkspaceRemoveOptions struct {
	// Force removes the workspace despite work Pairtree hasn't synced,
	// unresolved conflicts, changes jj or Git hasn't committed, and
	// ignored files.
	Force bool
	// Cwd is the folder the command runs in, which it won't remove.
	Cwd string
}

// WorkspaceRemoved is the result of WorkspaceRemove.
type WorkspaceRemoved struct {
	Path     string `json:"path"`
	Name     string `json:"name,omitempty"`
	VCS      string `json:"vcs"`
	Checkout string `json:"checkout,omitempty"`
	Worktree string `json:"worktree,omitempty"`
	Thread   string `json:"thread,omitempty"`
	// Resumed says it finished a remove that was interrupted, or
	// cancelled an interrupted add.
	Resumed bool `json:"resumed,omitempty"`
	// Dropped is what --force removed that nothing recorded or
	// committed.
	Dropped  []string `json:"dropped,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// ResolveWorkspace returns the folder of the workspace target names: the
// name of a workspace of the repository around cwd (the folder
// `workspace add NAME` makes, else the root of the jj workspace of that
// name), or a folder. A folder that is gone is still found while a
// record of an add or a remove names it.
func (e *Engine) ResolveWorkspace(ctx context.Context, target, cwd string) (string, error) {
	if workspaceNameRE.MatchString(target) && !strings.ContainsRune(target, filepath.Separator) {
		if p, ok := e.workspaceByName(ctx, target, cwd); ok {
			return p, nil
		}
	}
	p := target
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	if real, err := ResolveFolder(p); err == nil {
		return real, nil
	}
	c, err := canonicalTarget(p)
	if err != nil {
		return "", fmt.Errorf("%s: no such workspace", target)
	}
	if rec, _, err := e.readWorkspaceRecord(c); err == nil && rec != nil {
		return c, nil
	}
	return "", fmt.Errorf("%s: no such workspace", target)
}

func (e *Engine) workspaceByName(ctx context.Context, name, cwd string) (string, bool) {
	top, err := gitx.TopLevel(ctx, cwd)
	if err != nil {
		return "", false
	}
	repo, err := gitx.Open(ctx, top)
	if err != nil {
		return "", false
	}
	main, ok, err := repo.MainWorkTree(ctx)
	if err != nil || !ok {
		return "", false
	}
	// jj's registration names the workspace's folder wherever it is.
	if j, err := workspaceVCS(ctx, repo, false); err == nil && j != nil {
		if ws, err := j.Workspaces(ctx, repo.Dir); err == nil {
			for _, w := range ws {
				if w.Name == name {
					// The folder may be staged, or gone, mid-remove.
					root := w.Root
					if !filepath.IsAbs(root) {
						root = filepath.Join(main, root)
					}
					return resolveExisting(root), true
				}
			}
		}
	}
	p := workspaceFolder(main, name)
	if ok, _ := exists(p); ok {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			return real, true
		}
	}
	if rec, _, err := e.readWorkspaceRecord(p); err == nil && rec != nil {
		return p, true
	}
	// An unfinished add or remove of a workspace by that name elsewhere
	// (--dir), which jj or Git may no longer list.
	if path, ok := e.workspaceRecordNamed(main, name); ok {
		return path, true
	}
	return "", false
}

// workspaceRecordNamed finds the folder of an unfinished add or remove
// of the workspace name of the repository whose main working copy is
// main.
func (e *Engine) workspaceRecordNamed(main, name string) (string, bool) {
	dir := filepath.Join(e.s.Root(), "workspaces")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return "", false
	}
	for _, ent := range ents {
		var rec workspaceRecord
		if !strings.HasSuffix(ent.Name(), ".json") || store.ReadJSON(filepath.Join(dir, ent.Name()), &rec) != nil {
			continue
		}
		if rec.Name == name && samePath(rec.Main, main, main) {
			// Only the record of its folder counts.
			if r, _, err := e.readWorkspaceRecord(rec.Path); err == nil && r != nil {
				return rec.Path, true
			}
		}
	}
	return "", false
}

// WorkspaceRemove removes the workspace at path (see ResolveWorkspace):
// it unregisters its checkout, renames the folder aside, has jj or Git
// forget it, and deletes it, keeping the recorded history. A record
// written first, with the phase each step reached, lets the command,
// run again, finish a remove that was interrupted. It also cancels an
// add that was interrupted, removing what it made.
func (e *Engine) WorkspaceRemove(ctx context.Context, path string, opts WorkspaceRemoveOptions) (*WorkspaceRemoved, error) {
	if opts.Cwd != "" {
		if cwd, err := filepath.EvalSymlinks(opts.Cwd); err == nil && (cwd == path || strings.HasPrefix(cwd, path+string(filepath.Separator))) {
			return nil, fmt.Errorf("%s: %w: the command runs in it; run it from another folder", path, ErrWorkspaceRefused)
		}
	}
	key := store.FolderKey(path)
	out := &WorkspaceRemoved{Path: path}
	plan := func() ([]store.LockKey, error) {
		keys := []store.LockKey{store.FolderLock(key)}
		rec, _, err := e.readWorkspaceRecord(path)
		if err != nil {
			return nil, err
		} else if rec != nil && rec.Checkout != "" {
			keys = append(keys, store.CheckoutLock(rec.Checkout))
		}
		if rec != nil && rec.Op == workspaceAdd && rec.Fork != nil {
			// A cancel removes the fork's folder while unpublished, and
			// the adopt it planned (with its worktree's folder while
			// unpublished).
			keys = append(keys, store.ThreadLock(rec.Fork.Thread), store.WorktreeLock(rec.Fork.Worktree))
		}
		w, _, err := e.CheckoutAt(path)
		if errors.Is(err, ErrNotFound) {
			// Unregistered by a remove that stopped: its project still
			// may name the folder.
			if rec != nil && rec.Worktree != "" {
				if rw, err := e.Worktree(rec.Worktree); err == nil {
					keys = append(keys, store.ProjectLock(rw.Project))
				} else if !errors.Is(err, ErrNotFound) {
					return nil, err
				}
			}
			return store.SortLockKeys(keys), nil
		}
		if err != nil {
			return nil, err
		}
		var more []store.LockKey
		if w.Owner != "" {
			more, err = e.ThreadLocks(w.Owner)
		} else {
			more, err = e.WorktreeLocks(w.ID)
		}
		if err != nil {
			return nil, err
		}
		keys = append(keys, store.ProjectLock(w.Project))
		return store.SortLockKeys(append(keys, more...)), nil
	}
	err := e.s.WithLocks(ctx, plan, func(held *store.Locks) error {
		rec, recPath, err := e.readWorkspaceRecord(path)
		if err != nil {
			return err
		}
		w, ref, err := e.CheckoutAt(path)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		registered := err == nil
		fresh, vcsCheck, gone := true, false, false
		switch {
		case rec != nil && rec.Op == workspaceRemove:
			out.Resumed, fresh = true, false
			if rec.Force && !opts.Force {
				return fmt.Errorf("%s: %w: this remove began with --force; run it again with --force to finish it", path, ErrWorkspaceRefused)
			}
			if opts.Force && !rec.Force {
				// Forced from here on: a later retry needs --force too.
				rec.Force = true
				if err := e.s.WriteJSON(recPath, rec); err != nil {
					return err
				}
			}
			if phaseOrder[rec.Phase] < phaseOrder[phaseUnlisted] {
				// Stopped before the checkout was unregistered (or just
				// after): check everything again first, as a new remove
				// does.
				there, err := exists(path)
				if err != nil {
					return err
				}
				ours, err := hasRemoveToken(path, rec.Token)
				if err != nil {
					return err
				}
				switch {
				case !there:
					// Deleted meanwhile: nothing in it is left to check
					// or lose; the checkout goes, its history stays.
					gone = true
				case !ours:
					out.Warnings = append(out.Warnings, fmt.Sprintf("%s isn't the folder this remove began on (it lacks its token): left as it is, with its checkout and what jj and Git register for it", path))
					return e.s.RemoveFile(recPath)
				default:
					// As a new remove checks it (Git's lock included).
					if _, err := e.checkRemovable(ctx, path); err != nil {
						return err
					}
					vcsCheck = true
				}
			}
		case rec != nil && !registered:
			// An interrupted add: cancel it, and its fork while no one
			// but the add has seen it.
			out.Resumed = true
			dropFork := func() error {
				if rec.Fork == nil {
					return nil
				}
				warning, err := e.dropDraftFork(rec.Fork)
				if warning != "" {
					out.Warnings = append(out.Warnings, warning)
				}
				if err != nil {
					return err
				}
				return e.dropForkAdopt(path, rec.Fork.Worktree)
			}
			there, err := exists(path)
			if err != nil {
				return err
			}
			if !there {
				if err := dropFork(); err != nil {
					return err
				}
				out.Name, out.VCS = rec.Name, rec.VCS
				unproved, err := e.forgetRegistrations(ctx, rec, nil)
				if err != nil {
					return err
				}
				if len(unproved) > 0 {
					out.Warnings = append(out.Warnings, fmt.Sprintf("the add is cancelled, but nothing proves it made what still registers %s, so it is left: %s", path, strings.Join(unproved, "; ")))
				}
				return e.s.RemoveFile(recPath)
			}
			if !opts.Force {
				return fmt.Errorf("%s: %w: an interrupted add left it; pass --force to remove it", path, ErrWorkspaceRefused)
			}
			if err := dropFork(); err != nil {
				return err
			}
			made, err := e.madeByAdd(ctx, rec)
			if err != nil {
				return err
			}
			if !made {
				// No proof the add made it: keep it, drop the add.
				out.Name, out.VCS = rec.Name, rec.VCS
				undo := fmt.Sprintf("`git worktree remove --force %s`", path)
				if rec.VCS == WorkspaceJJ {
					undo = fmt.Sprintf("`jj workspace forget %s` in %s, then delete the folder", rec.Name, rec.Main)
				}
				out.Warnings = append(out.Warnings, fmt.Sprintf("the add is cancelled, but nothing proves %s is the workspace it made (it may be half made, or someone else's): left as it is. If it is the add's, %s removes it", path, undo))
				return e.s.RemoveFile(recPath)
			}
			out.Dropped = append(out.Dropped, "the folder an interrupted add left")
			rec = &workspaceRecord{Op: workspaceRemove, Path: path, Main: rec.Main, Name: rec.Name, VCS: rec.VCS, GitDir: rec.GitDir, GitDirID: rec.GitDirID, Time: e.now()}
			e.newRemoveToken(rec)
		default:
			// A workspace (an add's record, if any, gives way).
			if rec, err = e.checkRemovable(ctx, path); err != nil {
				return err
			}
			vcsCheck = true
		}
		if registered {
			if err := e.checkRemoveHeld(ctx, held, w, ref, opts.Force, gone, out); err != nil {
				return err
			}
			rec.Checkout, rec.Worktree = ref.ID, w.ID
		}
		if err := e.checkNoNested(path, rec.Checkout); err != nil {
			return err
		}
		if vcsCheck {
			repo, err := gitx.Open(ctx, path)
			if err != nil {
				return err
			}
			if err := checkVCSKept(ctx, repo, rec.Main, rec.VCS, opts.Force, out); err != nil {
				return fmt.Errorf("%s: %w: %v", path, ErrWorkspaceRefused, err)
			}
		}
		out.Name, out.VCS, out.Checkout, out.Worktree = rec.Name, rec.VCS, rec.Checkout, rec.Worktree
		if fresh {
			rec.Force = opts.Force
			// A new remove: its token in the folder, then its record.
			if err := e.writeRemoveToken(ctx, rec); err != nil {
				return err
			}
			if err := e.atStep("workspace-remove-record"); err != nil {
				return err
			}
			if err := e.s.WriteJSON(recPath, rec); err != nil {
				return err
			}
		}
		if wt := rec.Worktree; wt != "" {
			if err := e.moveProjectRoot(ctx, held, wt, rec, out); err != nil {
				return err
			}
		}
		if registered {
			out.Thread = w.Owner
			if err := e.unregister(w, ref); err != nil {
				return err
			}
		} else if rec.Checkout != "" && phaseOrder[rec.Phase] < phaseOrder[phaseUnlisted] {
			// Unlisted before the remove stopped: what is left of the
			// checkout goes too.
			if err := e.unrecord(CheckoutRef{ID: rec.Checkout, Path: rec.Path}); err != nil {
				return err
			}
		}
		if phaseOrder[rec.Phase] < phaseOrder[phaseUnlisted] {
			if err := e.saveRecord(rec, recPath, phaseUnlisted); err != nil {
				return err
			}
		}
		// The blob guard stays too: the last nested-checkout check takes
		// worktree locks, which come after it in the global order.
		if err := held.Retain(store.FolderLock(key), store.GuardKey); err != nil {
			return err
		}
		return e.finishRemove(ctx, rec, recPath, opts.Force, !fresh && !vcsCheck && !gone, out)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// moveProjectRoot moves the root of worktree wt's project from the
// folder the remove rec deletes to the repository's main working copy,
// so managed checkouts can still be mounted: a project recorded from a
// linked worktree before projects were rooted at the main working copy
// names it. The caller holds the project's lock.
func (e *Engine) moveProjectRoot(ctx context.Context, held *store.Locks, wt string, rec *workspaceRecord, out *WorkspaceRemoved) error {
	w, err := e.Worktree(wt)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	p, err := e.Project(w.Project)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if p.Root != rec.Path && !samePath(p.Root, rec.Path, rec.Main) {
		return nil
	}
	if err := e.atStep("workspace-project"); err != nil {
		return err
	}
	main, err := gitx.Open(ctx, rec.Main)
	if err != nil {
		out.Warnings = append(out.Warnings, fmt.Sprintf("project %s's folder is %s, which this removes, and its main working copy %s can't take its place (%v): adopt or create a worktree from a folder of the project before mounting its worktrees", p.ID, rec.Path, rec.Main, err))
		return nil
	}
	remotes, err := main.Remotes(ctx)
	if err != nil {
		return err
	}
	if in, err := e.memberAt(main.Dir, remotes, p.ID); err != nil {
		return err
	} else if !in {
		out.Warnings = append(out.Warnings, fmt.Sprintf("project %s's folder is %s, which this removes, and its main working copy %s isn't a folder of the project: adopt or create a worktree from a folder of the project before mounting its worktrees", p.ID, rec.Path, rec.Main))
		return nil
	}
	return e.updateProject(held, p, main.Dir, remotes)
}

// newRemoveToken gives a new remove its token and staging name.
func (e *Engine) newRemoveToken(rec *workspaceRecord) {
	rec.Token = strings.TrimPrefix(store.NewID(store.PrefixOp), store.PrefixOp+"_")
	rec.Staged = filepath.Join(filepath.Dir(rec.Path), "."+filepath.Base(rec.Path)+stagedRemoveMark+rec.Token)
}

// stagedRemoveMark is in the name of every folder a remove stages.
const stagedRemoveMark = ".pairtree-removed-"

// isStagedRemove reports whether the folder p is named as a remove's
// staged folder is: .<base>.pairtree-removed-<token>.
func isStagedRemove(p string) bool {
	b := filepath.Base(p)
	return strings.HasPrefix(b, ".") && strings.Contains(b, stagedRemoveMark)
}

// removeTokenPath is the token file a remove puts in its folder.
func removeTokenPath(dir, token string) string {
	return filepath.Join(dir, PairtreeDir, "staging", "remove-"+token)
}

// hasRemoveToken reports whether the folder dir holds the remove's
// token file, following no symbolic link: dir, its .pairtree and
// .pairtree/staging must be folders, and the token a file. Anything
// else in the way (a link, a file, nothing) means it doesn't.
func hasRemoveToken(dir, token string) (bool, error) {
	p := removeTokenPath(dir, token)
	for _, d := range []string{dir, filepath.Join(dir, PairtreeDir), filepath.Dir(p)} {
		if ok, err := isRealDir(d); err != nil || !ok {
			return false, err
		}
	}
	fi, err := os.Lstat(p)
	if notThere(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return fi.Mode().IsRegular(), nil
}

// isRealDir reports whether p is a folder, not a link to one.
func isRealDir(p string) (bool, error) {
	fi, err := os.Lstat(p)
	if notThere(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return fi.IsDir(), nil
}

// notThere reports whether err says a path doesn't exist, or can't,
// because a part of it isn't a folder.
func notThere(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP)
}

// writeRemoveToken puts the remove's token file in its folder (in a
// folder Git is told to ignore), durably, following no symbolic link:
// a .pairtree or .pairtree/staging that isn't a folder is refused.
func (e *Engine) writeRemoveToken(ctx context.Context, rec *workspaceRecord) error {
	if err := e.atStep("workspace-token"); err != nil {
		return err
	}
	if repo, err := gitx.Open(ctx, rec.Path); err == nil {
		if _, err := EnsureExcluded(ctx, repo); err != nil {
			return err
		}
	}
	if rec.GitDir != "" && rec.GitDirID == "" {
		// The registration as it is now, marked, so a forget can tell it
		// from one made later under its name.
		if _, err := os.Lstat(rec.GitDir); err == nil {
			if err := markGitAdmin(rec.GitDir, rec.Token); err != nil {
				return err
			}
			rec.GitDirID = rec.Token
		}
	}
	p := removeTokenPath(rec.Path, rec.Token)
	for _, d := range []string{rec.Path, filepath.Join(rec.Path, PairtreeDir), filepath.Dir(p)} {
		if err := os.Mkdir(d, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		if ok, err := isRealDir(d); err != nil {
			return err
		} else if !ok {
			return fmt.Errorf("%s: %w: %s isn't a folder", rec.Path, ErrWorkspaceRefused, d)
		}
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(rec.Token + "\n"); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	for _, d := range []string{filepath.Dir(p), filepath.Dir(filepath.Dir(p)), rec.Path} {
		if err := store.SyncDir(d); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) saveRecord(rec *workspaceRecord, recPath, phase string) error {
	rec.Phase = phase
	return e.s.WriteJSON(recPath, rec)
}

// checkRemovable checks that path is a linked jj workspace or Git
// worktree of a repository, not its main working copy, and that Git
// hasn't locked it, and returns the remove's record. The caller holds the folder's lock.
func (e *Engine) checkRemovable(ctx context.Context, path string) (*workspaceRecord, error) {
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("%s: %w: %s", path, ErrWorkspaceRefused, fmt.Sprintf(format, args...))
	}
	gitDir, linked, err := gitx.GitDirFile(path)
	if err != nil {
		return nil, err
	} else if !linked {
		return nil, refuse("it isn't a linked jj workspace or Git worktree (a repository's main working copy, or no repository)")
	}
	repo, err := gitx.Open(ctx, path)
	if err != nil {
		return nil, refuse("%v", err)
	}
	main, ok, err := repo.MainWorkTree(ctx)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, refuse("the repository's main working copy is bare")
	}
	if main == path {
		return nil, refuse("it is the repository's main working copy")
	}
	mainRepo, err := gitx.Open(ctx, main)
	if err != nil {
		return nil, err
	}
	list, err := mainRepo.Worktrees(ctx)
	if err != nil {
		return nil, err
	}
	for _, w := range list {
		if samePath(w.Path, path, main) && w.Locked {
			return nil, refuse("Git has locked the worktree: `git worktree unlock %s` first", path)
		}
	}
	rec := &workspaceRecord{Op: workspaceRemove, Path: path, Main: main, VCS: WorkspaceGit, Name: filepath.Base(path), GitDir: gitDir, Time: e.now()}
	e.newRemoveToken(rec)
	if fi, err := os.Lstat(filepath.Join(path, JJDir)); err == nil && fi.IsDir() {
		// A jj workspace: jj must forget it too, so jj must work.
		j, err := workspaceVCS(ctx, mainRepo, false)
		if err != nil {
			return nil, refuse("%v", err)
		}
		if j == nil {
			return nil, refuse("it has a %s folder, but its repository isn't a jj repository", JJDir)
		}
		ws, err := j.Workspaces(ctx, main)
		if err != nil {
			return nil, refuse("jj can't list its workspaces: %v", err)
		}
		for _, w := range ws {
			if samePath(w.Root, path, main) {
				rec.VCS, rec.Name = WorkspaceJJ, w.Name
			}
		}
	}
	return rec, nil
}

// checkVCSKept refuses (unless force, which notes it in out.Dropped)
// changes jj or Git hasn't committed, ignored files, and, in a Git
// worktree, a HEAD no ref contains: what deleting the folder would lose
// for good.
func checkVCSKept(ctx context.Context, repo *gitx.Repo, main, vcs string, force bool, out *WorkspaceRemoved) error {
	var lost []string
	changes, err := repo.StatusPorcelain(ctx)
	if err != nil {
		return err
	}
	var mine []string
	for _, c := range changes {
		if len(c) > 3 && !IsGenerated(strings.TrimSuffix(c[3:], "/")) {
			mine = append(mine, c[3:])
		}
	}
	if len(mine) > 0 {
		hint := "commit them"
		if vcs == WorkspaceJJ {
			hint = "describe them and `jj new`"
		}
		lost = append(lost, fmt.Sprintf("%d uncommitted change(s) (%s): %s", len(mine), strings.Join(firstN(mine, 5), ", "), hint))
	}
	ignored, err := repo.IgnoredFiles(ctx)
	if err != nil {
		return err
	}
	var kept []string
	for _, p := range ignored {
		p0 := strings.TrimSuffix(p, "/")
		if IsGenerated(p0) || vcs == WorkspaceJJ && (p0 == JJDir || strings.HasPrefix(p0, JJDir+"/")) {
			continue
		}
		kept = append(kept, p)
	}
	if len(kept) > 0 {
		lost = append(lost, fmt.Sprintf("%d file(s) or folder(s) Git ignores, which nothing keeps (%s)", len(kept), strings.Join(firstN(kept, 5), ", ")))
	}
	subs, err := initializedSubmodules(ctx, repo)
	if err != nil {
		return err
	}
	if len(subs) > 0 {
		lost = append(lost, fmt.Sprintf("%d checked-out submodule(s), whose commits and work only this folder may hold (%s)", len(subs), strings.Join(firstN(subs, 5), ", ")))
	}
	saves, err := keptRescues(repo.Dir)
	if err != nil {
		return err
	}
	if len(saves) > 0 {
		lost = append(lost, fmt.Sprintf("%d save(s) to conflicted paths that no sync records, kept in %s (%s)", len(saves), filepath.Join(PairtreeDir, "rescued"), strings.Join(firstN(saves, 5), ", ")))
	}
	head, err := repo.Head(ctx)
	if err != nil && !errors.Is(err, gitx.ErrNoCommits) {
		return err
	}
	if head != "" {
		// What survives the folder: a ref of the main working copy's
		// (refs/worktree/ of this one go with it), or jj's history.
		kept := false
		if vcs == WorkspaceJJ {
			j, err := findJJ(ctx)
			if err != nil {
				return err
			}
			if kept, err = j.Keeps(ctx, main, head); err != nil {
				return err
			}
		}
		if !kept {
			mainRepo, err := gitx.Open(ctx, main)
			if err != nil {
				return err
			}
			if kept, err = mainRepo.ReachableFromRef(ctx, head); err != nil {
				return err
			}
		}
		if !kept {
			lost = append(lost, fmt.Sprintf("commit %s, which no branch or other ref (or jj's history) keeps: make a branch at it", shortCommit(head)))
		}
	}
	if len(lost) == 0 {
		return nil
	}
	if !force {
		return fmt.Errorf("%s; or pass --force", strings.Join(lost, "; "))
	}
	out.Dropped = append(out.Dropped, lost...)
	return nil
}

func firstN(s []string, n int) []string {
	if len(s) > n {
		return append(slices.Clone(s[:n]), "…")
	}
	return s
}

// checkRemoveHeld refuses to unregister the checkout ref of w while an
// agent session or a tool is live there, while a revert, a delete or a
// sync is unfinished, or (unless force) while it has work Pairtree
// hasn't recorded. The caller holds the folder's lock and the locks of
// the owner thread (or of the worktree, if detached).
func (e *Engine) checkRemoveHeld(ctx context.Context, held *store.Locks, w *Worktree, ref *CheckoutRef, force, gone bool, out *WorkspaceRemoved) error {
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("%s: %w: %s", ref.Path, ErrWorkspaceRefused, fmt.Sprintf(format, args...))
	}
	co, err := e.Checkout(ref.ID)
	if err != nil {
		return err
	}
	if co.Kind != CheckoutAdopted {
		return refuse("it is a managed checkout, not a workspace")
	}
	if gone {
		// No folder left: what only it held is gone already.
	} else if legacy, err := e.ownProject(ctx, co.Path, w); err != nil {
		return err
	} else if legacy {
		return refuse("worktree %s's project %s is this folder's own (it was recorded before a linked worktree shared its main working copy's project): removing it would leave the project without a folder to mount from", w.ID, w.Project)
	}
	if w.ReservedBy != "" {
		return refuse("worktree %s is reserved by an unfinished revert", w.ID)
	}
	if t := w.Owner; t != "" {
		if err := e.CheckThreadSettled(t); err != nil {
			return refuse("%v", err)
		}
		sessions, err := e.ThreadSessions(t)
		if err != nil {
			return err
		}
		if _, err := e.releaseStaleHeld(held, t, sessions); err != nil {
			return err
		}
		thread, err := e.Thread(t)
		if err != nil {
			return err
		}
		for _, s := range sessions {
			cur, err := e.Session(s.Agent, s.ID)
			if err != nil {
				return err
			}
			if cur.Thread != t {
				continue
			}
			state, err := e.LeaseState(cur, thread)
			if err != nil {
				return err
			}
			if state == LeaseLive {
				return refuse("session %s (%s) is recording thread %s: end it, or `pair-tree session release %s`", cur.ID, cur.Agent, t, cur.ID)
			}
		}
		turn, err := e.Turn(t)
		if err != nil {
			return err
		}
		if len(turn.Windows) > 0 || turn.Closing != nil {
			return refuse("thread %s has a tool window open (or a capture unfinished): `pair-tree sync %s` once the tool is done", t, ref.Path)
		}
	}
	if err := e.checkLiveGuests(w.ID); err != nil {
		return refuse("%v", err)
	}
	if err := e.checkSettled(*ref); err != nil {
		return refuse("%v", err)
	}
	if gone {
		return nil
	}
	head, err := e.Head(w.ID)
	if err != nil {
		return err
	}
	repo, err := gitx.Open(ctx, co.Path)
	if err != nil {
		return err
	}
	st := &CheckoutStatus{}
	if err := e.localStatus(ctx, co, w, head, repo, st); err != nil {
		return err
	}
	var unsynced []string
	if len(st.Local) > 0 {
		var paths []string
		for _, c := range st.Local {
			paths = append(paths, c.Path)
		}
		unsynced = append(unsynced, fmt.Sprintf("%d change(s) not synced (%s)", len(paths), strings.Join(firstN(paths, 5), ", ")))
	}
	if st.HeadMoved {
		unsynced = append(unsynced, fmt.Sprintf("commits not recorded (HEAD is at %s)", shortCommit(st.Commit)))
	}
	if len(unsynced) > 0 {
		if !force {
			return refuse("%s: `pair-tree sync %s` (with --agent NAME for an agent's work) records them, or pass --force", strings.Join(unsynced, "; "), ref.Path)
		}
		out.Dropped = append(out.Dropped, unsynced...)
	}
	var conflicted []string
	if len(st.Conflicts) > 0 {
		var paths []string
		for _, c := range st.Conflicts {
			paths = append(paths, c.Path)
		}
		conflicted = append(conflicted, fmt.Sprintf("%d unresolved conflict(s) (%s)", len(paths), strings.Join(firstN(paths, 5), ", ")))
	}
	if len(st.Unrecorded) > 0 {
		conflicted = append(conflicted, fmt.Sprintf("work on conflicted paths not recorded (%s)", strings.Join(firstN(st.Unrecorded, 5), ", ")))
	}
	if len(conflicted) > 0 {
		if !force {
			return refuse("%s: `pair-tree resolve` them, or pass --force (the conflicts stay in worktree %s)", strings.Join(conflicted, "; "), w.ID)
		}
		out.Dropped = append(out.Dropped, conflicted...)
	}
	return nil
}

// unregister removes the checkout ref from w: first from worktree.json's
// list (no reader finds it after that), then its record and any adopt
// intent of its folder. The caller holds the checkout's and worktree's
// locks.
func (e *Engine) unregister(w *Worktree, ref *CheckoutRef) error {
	if err := e.atStep("workspace-unlist"); err != nil {
		return err
	}
	wtPath, err := e.worktreePath(w.ID, WorktreeFile)
	if err != nil {
		return err
	}
	unlisted := *w
	unlisted.Checkouts = slices.DeleteFunc(slices.Clone(w.Checkouts), func(r CheckoutRef) bool { return r.ID == ref.ID })
	if err := e.s.WriteJSON(wtPath, &unlisted); err != nil {
		return err
	}
	if err := e.atStep("workspace-unrecord"); err != nil {
		return err
	}
	return e.unrecord(*ref)
}

// unrecord deletes an unlisted checkout's record and any adopt intent
// of its folder.
func (e *Engine) unrecord(ref CheckoutRef) error {
	if err := e.removeCheckoutRecords([]CheckoutRef{ref}); err != nil {
		return err
	}
	intentPath, err := e.s.AdoptPath(store.FolderKey(ref.Path))
	if err != nil {
		return err
	}
	if _, err := os.Lstat(intentPath); err == nil {
		return e.s.RemoveFile(intentPath)
	}
	return nil
}

// finishRemove does what is left of the remove rec once its checkout
// is unregistered, going by its phase: have jj and Git forget the
// folder while it still holds the token, rename it aside, delete it,
// and remove the record. The caller holds the folder's lock.
func (e *Engine) finishRemove(ctx context.Context, rec *workspaceRecord, recPath string, force, recheck bool, out *WorkspaceRemoved) error {
	stagedOurs, err := hasRemoveToken(rec.Staged, rec.Token)
	if err != nil {
		return err
	}
	if phaseOrder[rec.Phase] < phaseOrder[phaseStaged] && !stagedOurs {
		if there, err := exists(rec.Staged); err != nil {
			return err
		} else if there {
			return fmt.Errorf("%s: %w: %s is in the way, and isn't this remove's (it lacks its token): move it, then run remove again", rec.Path, ErrWorkspaceRefused, rec.Staged)
		}
		ours, err := hasRemoveToken(rec.Path, rec.Token)
		if err != nil {
			return err
		}
		if there, err := exists(rec.Path); err != nil {
			return err
		} else if !there {
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s was deleted while it was being removed: what jj or Git may still register for it is left (`git worktree prune`, or `jj workspace forget NAME`, drops it)", rec.Path))
			return e.s.RemoveFile(recPath)
		}
		if !ours {
			// Another folder now: what is at the path, and what jj and
			// Git register for it, isn't ours to touch.
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s isn't the folder this remove began on (it lacks its token): left as it is, with what jj and Git register for it", rec.Path))
			return e.s.RemoveFile(recPath)
		}
		if recheck {
			// Time passed since the checks: look again at what only the
			// folder holds, if jj and Git still know it.
			repo, err := gitx.Open(ctx, rec.Path)
			if err == nil {
				err = checkVCSKept(ctx, repo, rec.Main, rec.VCS, force, out)
				if err != nil {
					return fmt.Errorf("%s: %w: %v", rec.Path, ErrWorkspaceRefused, err)
				}
			} else if !force {
				return fmt.Errorf("%s: %w: jj and Git no longer know it, so what it holds can't be checked again: pass --force to finish removing it as it is", rec.Path, ErrWorkspaceRefused)
			} else {
				out.Dropped = append(out.Dropped, "whatever the folder held since the remove began (it couldn't be checked again)")
			}
		}
		if phaseOrder[rec.Phase] < phaseOrder[phaseForgotten] {
			// From here jj and Git may no longer know the folder.
			if err := e.saveRecord(rec, recPath, phaseForgetting); err != nil {
				return err
			}
			if err := e.atStep("workspace-forget"); err != nil {
				return err
			}
			if err := e.forgetHeld(ctx, rec, &out.Warnings); err != nil {
				return err
			}
			if err := e.atStep("workspace-forgot"); err != nil {
				return err
			}
			if err := e.saveRecord(rec, recPath, phaseForgotten); err != nil {
				return err
			}
		}
		if err := e.atStep("workspace-stage"); err != nil {
			return err
		}
		if err := renameDirNoReplace(rec.Path, rec.Staged); err != nil {
			return fmt.Errorf("staging %s: %w", rec.Path, err)
		}
		if err := store.SyncDir(filepath.Dir(rec.Path)); err != nil {
			return err
		}
		if err := e.atStep("workspace-staged"); err != nil {
			return err
		}
		if stagedOurs, err = hasRemoveToken(rec.Staged, rec.Token); err != nil {
			return err
		} else if !stagedOurs {
			// Replaced between the check and the rename: put it back.
			if err := renameDirNoReplace(rec.Staged, rec.Path); err != nil {
				return fmt.Errorf("%s replaced %s while it was being removed, and couldn't be put back: %w", rec.Staged, rec.Path, err)
			}
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s was replaced while it was being removed: the new folder is left as it is", rec.Path))
			return e.s.RemoveFile(recPath)
		}
	}
	if phaseOrder[rec.Phase] < phaseOrder[phaseStaged] {
		// A staged folder holding the token proves the steps before it
		// ran.
		if err := e.saveRecord(rec, recPath, phaseStaged); err != nil {
			return err
		}
	}
	// Last, under every worktree's lock: a checkout registered inside
	// the folder, at its first path or staged, stops even a forced
	// remove. A mount or adopt registers under its worktree's lock and
	// refuses a folder inside one being removed (checkNoRemoveAbove), so
	// one that registers after this check sees the record.
	if err := e.checkNoNestedLocked(ctx, rec.Path, rec.Staged); err != nil {
		return err
	}
	if err := e.atStep("workspace-delete"); err != nil {
		return err
	}
	deleted, err := deleteStaged(rec.Staged, rec.Token)
	if err != nil {
		return err
	}
	if !deleted {
		if there, err := exists(rec.Staged); err != nil {
			return err
		} else if there {
			if gone, err := removeSkeleton(rec.Staged); err != nil {
				return err
			} else if !gone {
				out.Warnings = append(out.Warnings, fmt.Sprintf("%s isn't this remove's (it lacks its token): left as it is", rec.Staged))
			}
		}
	}
	if err := e.atStep("workspace-removed"); err != nil {
		return err
	}
	return e.s.RemoveFile(recPath)
}

// deleteStaged deletes the folder staged if it holds the remove's token
// (else it reports false and changes nothing), its token file last (so
// a retry after a stop still finds the folder is the remove's), then
// the folders that held it. It works through folder descriptors opened
// without following a link, from staged's parent down: a link anywhere,
// staged itself included, is never followed, and the token is checked
// in the very folders it then empties.
func deleteStaged(staged, token string) (bool, error) {
	parent, err := unix.Open(filepath.Dir(staged), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	defer unix.Close(parent)
	// staged, .pairtree, staging: each opened in the one before.
	names := []string{filepath.Base(staged), PairtreeDir, "staging"}
	fds := []int{parent}
	defer func() {
		for _, fd := range fds[1:] {
			unix.Close(fd)
		}
	}()
	for _, n := range names {
		fd, err := openDirAt(fds[len(fds)-1], n)
		if notThere(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		fds = append(fds, fd)
	}
	tokenName := "remove-" + token
	var st unix.Stat_t
	if err := unix.Fstatat(fds[3], tokenName, &st, unix.AT_SYMLINK_NOFOLLOW); notThere(err) {
		return false, nil
	} else if err != nil {
		return false, err
	} else if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return false, nil
	}
	// Empty staged, .pairtree and staging but for the way to the token.
	keep := []string{PairtreeDir, "staging", tokenName}
	for i, fd := range fds[1:] {
		if err := clearAt(fd, keep[i]); err != nil {
			return false, err
		}
	}
	if err := unix.Unlinkat(fds[3], tokenName, 0); err != nil && err != unix.ENOENT {
		return false, err
	}
	for i := len(names) - 1; i >= 0; i-- {
		if err := unix.Unlinkat(fds[i], names[i], unix.AT_REMOVEDIR); err != nil && err != unix.ENOENT {
			return false, err
		}
	}
	return true, unix.Fsync(parent)
}

// clearAt removes everything in the folder fd but the entry keep, never
// following a link.
func clearAt(fd int, keep string) error {
	dfd, err := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(dfd), ".")
	names, err := f.Readdirnames(-1)
	f.Close()
	if err != nil {
		return err
	}
	for _, n := range names {
		if n == keep {
			continue
		}
		if err := removeAllAt(fd, n); err != nil {
			return err
		}
	}
	return nil
}

// removeSkeleton removes what a deleteStaged stopped after its token
// was gone may leave: the empty folders staged, .pairtree and staging.
// It removes only empty folders (rmdir never removes a link or a file),
// through folders opened without following a link, and reports whether
// staged is gone.
func removeSkeleton(staged string) (bool, error) {
	parent, err := unix.Open(filepath.Dir(staged), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	defer unix.Close(parent)
	names := []string{filepath.Base(staged), PairtreeDir, "staging"}
	fds := []int{parent}
	defer func() {
		for _, fd := range fds[1:] {
			unix.Close(fd)
		}
	}()
	for _, n := range names[:2] {
		fd, err := openDirAt(fds[len(fds)-1], n)
		if err != nil {
			break
		}
		fds = append(fds, fd)
	}
	for i := len(names) - 1; i >= 0; i-- {
		if i >= len(fds) {
			continue
		}
		if err := unix.Unlinkat(fds[i], names[i], unix.AT_REMOVEDIR); err != nil && err != unix.ENOENT {
			return false, nil
		}
	}
	return true, unix.Fsync(parent)
}

// renameDirNoReplace renames the folder from to to, failing with EEXIST
// if to exists. Where the file system can't rename without replacing,
// renameNoReplace's fallback links, which a folder can't be (EPERM):
// then, under the caller's folder lock, it checks to is free and
// renames.
func renameDirNoReplace(from, to string) error {
	err := renameNoReplace(unix.AT_FDCWD, from, unix.AT_FDCWD, to)
	if !errors.Is(err, unix.EPERM) {
		return err
	}
	if fi, lerr := os.Lstat(from); lerr != nil || !fi.IsDir() {
		return err
	}
	if there, lerr := exists(to); lerr != nil {
		return lerr
	} else if there {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: unix.EEXIST}
	}
	return os.Rename(from, to)
}

// keptRescues lists the rescue slots in the checkout folder dir marked
// kept: saves to conflicted paths, which no sync records (see
// Pending.Kept), as <batch>/<slot>.
func keptRescues(dir string) ([]string, error) {
	root := filepath.Join(dir, PairtreeDir, "rescued")
	batches, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, b := range batches {
		if !b.IsDir() {
			continue
		}
		slots, err := os.ReadDir(filepath.Join(root, b.Name()))
		if err != nil {
			return nil, err
		}
		for _, sl := range slots {
			if ok, err := exists(filepath.Join(root, b.Name(), sl.Name(), keptFile)); err != nil {
				return nil, err
			} else if ok {
				out = append(out, b.Name()+"/"+sl.Name())
			}
		}
	}
	return out, nil
}

// checkNoNested refuses to remove the folder path while another
// registered checkout is inside it: even --force doesn't delete a
// checkout from under its thread. self is the folder's own checkout.
func (e *Engine) checkNoNested(path, self string) error {
	wts, err := e.ListWorktrees("")
	if err != nil {
		return err
	}
	for _, w := range wts {
		for _, c := range w.Checkouts {
			if c.ID != self && strings.HasPrefix(c.Path, path+string(filepath.Separator)) {
				return fmt.Errorf("%s: %w: checkout %s of worktree %s is inside it (%s): unregister it first, or move it", path, ErrWorkspaceRefused, c.ID, w.ID, c.Path)
			}
		}
	}
	return nil
}

// checkNoNestedLocked runs checkNoNested on each of paths while holding
// every worktree's lock, so no checkout registers meanwhile. The caller
// holds only folder locks.
func (e *Engine) checkNoNestedLocked(ctx context.Context, paths ...string) error {
	wts, err := e.ListWorktrees("")
	if err != nil {
		return err
	}
	var keys []store.LockKey
	for _, w := range wts {
		keys = append(keys, store.WorktreeLock(w.ID))
	}
	held, err := e.s.Lock(ctx, keys...)
	if err != nil {
		return err
	}
	defer held.Release()
	for _, p := range paths {
		if err := e.checkNoNested(p, ""); err != nil {
			return err
		}
	}
	return nil
}

// checkNoRemoveAbove refuses to register a checkout at path while a
// workspace remove of a folder above it is unfinished: its folder is
// about to be deleted. The caller holds the checkout's worktree's lock.
func (e *Engine) checkNoRemoveAbove(path string) error {
	for d := filepath.Dir(path); ; d = filepath.Dir(d) {
		rec, _, err := e.readWorkspaceRecord(d)
		if err != nil {
			return err
		}
		if rec != nil && rec.Op == workspaceRemove || isStagedRemove(d) {
			return fmt.Errorf("%s: %w: it is inside %s, which a workspace remove is deleting", path, ErrWorkspaceRemoving, d)
		}
		if filepath.Dir(d) == d {
			return nil
		}
	}
}

// madeByAdd reports whether the folder of the interrupted add rec is
// the workspace it made: jj or Git finished making it (phase created,
// which records the Git registration they made), its .git file still
// names that registration, the very folder, and, in jj, jj lists
// rec.Name with that root. In phase creating there is no such proof.
func (e *Engine) madeByAdd(ctx context.Context, rec *workspaceRecord) (bool, error) {
	if rec.Phase != phaseCreated || rec.GitDirID == "" {
		return false, nil
	}
	gitDir, linked, err := gitx.GitDirFile(rec.Path)
	if err != nil || !linked || gitDir != rec.GitDir {
		return false, err
	}
	if mark, err := adminMark(gitDir); err != nil || mark != rec.GitDirID {
		return false, err
	}
	if rec.VCS == WorkspaceJJ {
		j, err := findJJ(ctx)
		if err != nil {
			return false, err
		}
		ws, err := j.Workspaces(ctx, rec.Main)
		if err != nil {
			return false, err
		}
		if !slices.ContainsFunc(ws, func(w jjx.Workspace) bool { return w.Name == rec.Name && samePath(w.Root, rec.Path, rec.Main) }) {
			return false, nil
		}
	}
	return true, nil
}

// initializedSubmodules lists the submodules checked out in the
// working tree of repo: their history and work live in its folder.
func initializedSubmodules(ctx context.Context, repo *gitx.Repo) ([]string, error) {
	files, err := repo.LsFiles(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, f := range files {
		if f.Mode != gitx.ModeGitlink {
			continue
		}
		if ok, err := exists(filepath.Join(repo.Dir, filepath.FromSlash(f.Path), ".git")); err != nil {
			return nil, err
		} else if ok {
			out = append(out, f.Path)
		}
	}
	return out, nil
}

// ownProject reports whether w's project is the folder dir's own rather
// than its main working copy's: a linked worktree of a repository
// without remotes, recorded before ProjectRoot.
func (e *Engine) ownProject(ctx context.Context, dir string, w *Worktree) (bool, error) {
	repo, err := gitx.Open(ctx, dir)
	if err != nil {
		return false, err
	}
	remotes, err := repo.Remotes(ctx)
	if err != nil {
		return false, err
	}
	root, err := ProjectRoot(ctx, repo)
	if err != nil {
		return false, err
	}
	if root == repo.Dir {
		return false, nil
	}
	inRoot, err := e.memberAt(root, remotes, w.Project)
	if err != nil || inRoot {
		return false, err
	}
	return e.memberAt(repo.Dir, remotes, w.Project)
}

// workspaceProject returns the project an add records the workspace
// folder repo's worktree into: the record's (for an older record of a
// fork, the forked worktree's) if it is one of the folder's projects,
// else "" (the folder's own lookup).
func (e *Engine) workspaceProject(ctx context.Context, repo *gitx.Repo, rec *workspaceRecord) (string, error) {
	p := rec.Project
	if p == "" && rec.Fork != nil {
		if w, err := e.Worktree(rec.Fork.FromWorktree); err == nil {
			p = w.Project
		}
	}
	if p == "" {
		return "", nil
	}
	look, _, err := e.folderLookup(ctx, repo)
	if err != nil {
		return "", err
	}
	if !look.Member(p) {
		return "", nil
	}
	return p, nil
}
