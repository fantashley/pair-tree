package engine

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/fantashley/pair-tree/internal/gitx"
)

// ExportOptions say which state ExportState writes, and where.
type ExportOptions struct {
	// Worktree is the worktree's ID.
	Worktree string
	// Seq is the record whose state is written; nil is the worktree's
	// head.
	Seq *int64
	// Dir is the folder to make: it must not exist, in a folder that
	// does.
	Dir string
}

// Exported is the result of ExportState.
type Exported struct {
	Worktree string `json:"worktree"`
	Seq      int64  `json:"seq"`
	// Path is the folder made, with symbolic links resolved.
	Path     string `json:"path"`
	Files    int    `json:"files"`
	Symlinks int    `json:"symlinks"`
	// Conflicts are the paths of the state's unresolved conflicts,
	// written in their disk form.
	Conflicts []string `json:"conflicts,omitempty"`
	// Submodules are the paths of the state's submodules, written as
	// empty folders.
	Submodules []string `json:"submodules,omitempty"`

	// held is open on the folder made, until Close: while it is, the
	// folder stays what it is even when removed, so nothing made later
	// can pass for it.
	held *os.File
}

// Is reports whether path still names the folder the export made. Only
// before Close.
func (x *Exported) Is(path string) bool {
	if x.held == nil {
		return false
	}
	made, err := x.held.Stat()
	if err != nil {
		return false
	}
	there, err := os.Lstat(path)
	return err == nil && os.SameFile(made, there)
}

// Close lets go of the folder made (it stays). Every export is closed.
func (x *Exported) Close() error {
	if x.held == nil {
		return nil
	}
	held := x.held
	x.held = nil
	return held.Close()
}

// ErrExportDir is wrapped by ExportState's refusal of a place to
// export to.
var ErrExportDir = errors.New("can't export there")

// ErrExportWritable is returned by ExportState for an engine whose
// PairDB isn't open read-only.
var ErrExportWritable = errors.New("an export reads PairDB through a read-only handle")

// ExportState writes the files of a worktree's recorded state into a
// folder it makes, as a checkout would show them: plain files and
// symbolic links, a conflict in its disk form (without its other
// side), a submodule as an empty folder. The folder is not a checkout:
// it has no repository, nothing in it is linked or prepared, Pairtree
// keeps no record of it and never syncs it. It is made for its owner
// only (mode 0700): recorded files may be anyone's to read in a
// checkout, but not in a shared temporary folder.
//
// It only ever makes the folder: Dir must not exist (not even empty),
// and its parent must. The files are written into a sibling made for
// the purpose (.NAME.exporting-RANDOM), which is renamed to Dir, never
// over anything, once complete; a failure removes the sibling, and an
// export that was killed leaves only that, which nothing mistakes for
// an export. The sibling is followed by what it is, not by its name,
// and so is the folder it is made in: files are written, the sibling
// renamed and a failure cleaned up through open handles on both, so
// if something else is at either's name by then, the export fails and
// touches nothing of it. A file system that
// can't rename a folder without replacing is refused.
//
// The place, with symbolic links resolved, must be outside PairDB (by
// the folders' identity, not their spelling), every checkout and every
// Git repository (bare ones included) or jj repository: a checkout's
// next sync would record the files as changes, and a command run there
// would find the repository around it.
//
// The engine's PairDB must be open read-only (ErrExportWritable): the
// blob guard is then taken without finishing any interrupted pull, and
// nothing in PairDB is written or made. See docs/DESIGN.md, "Exports".
func (e *Engine) ExportState(ctx context.Context, opts ExportOptions) (*Exported, error) {
	if !e.s.ReadOnly() {
		return nil, ErrExportWritable
	}
	if opts.Dir == "" {
		return nil, fmt.Errorf("%w: no folder given", ErrExportDir)
	}
	abs, err := filepath.Abs(opts.Dir)
	if err != nil {
		return nil, err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return nil, fmt.Errorf("%w: the folder to make %s in: %v", ErrExportDir, filepath.Base(abs), err)
	}
	name := filepath.Base(abs)
	if name == "." || name == ".." || name == string(filepath.Separator) {
		return nil, fmt.Errorf("%w: %s isn't a folder to make", ErrExportDir, opts.Dir)
	}
	dir := filepath.Join(parent, name)
	if _, err := os.Lstat(dir); err == nil {
		return nil, fmt.Errorf("%w: %s exists already", ErrExportDir, dir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := e.exportPlace(ctx, parent, dir); err != nil {
		return nil, err
	}
	guard, err := e.s.Lock(ctx)
	if err != nil {
		return nil, err
	}
	defer guard.Release()
	if _, err := e.Worktree(opts.Worktree); err != nil {
		return nil, err
	}
	var st *State
	if opts.Seq == nil {
		st, err = e.PeekHead(opts.Worktree)
	} else {
		st, err = e.StateAtContext(ctx, opts.Worktree, *opts.Seq)
	}
	if err != nil {
		return nil, err
	}
	files, owned := diskFiles(st.Manifest)
	res := &Exported{Worktree: opts.Worktree, Seq: st.Seq, Path: dir, Conflicts: conflictPaths(st.Manifest)}
	slices.Sort(res.Conflicts)
	for p, ent := range files {
		if ent.Type == TypeGitlink {
			res.Submodules = append(res.Submodules, p)
		}
	}
	slices.Sort(res.Submodules)

	// Everything from here goes through the folder the export is made
	// in as it is open now, not through its path: if that folder is
	// moved and another put at its path meanwhile, nothing is written
	// to or removed from the other.
	root, err := os.OpenRoot(parent)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	// A folder of this export's own, made here, for its owner only
	// whatever the umask, and held open: it is what that handle names,
	// whatever is at its name later.
	tmp := "." + name + ".exporting-" + rand.Text()
	staging := filepath.Join(parent, tmp)
	if err := root.Mkdir(tmp, 0o700); err != nil {
		return nil, err
	}
	// The staging folder tells whether this file system ignores letter
	// case (the folder it is made in may have no name that does): if
	// it does, a gone checkout's place in other letters is refused too.
	if foundInOtherCase(staging) {
		if err := e.goneCheckoutAt(dir, true); err != nil {
			unlinkDir(root, tmp)
			return nil, err
		}
	}
	top, held, made, err := exportOpen(root, tmp)
	if err != nil {
		// Made a moment ago and empty: nothing but an empty folder is
		// removed by this.
		unlinkDir(root, tmp)
		return nil, err
	}
	// Handed to the caller with the result, closed otherwise.
	defer func() {
		if res.held == nil {
			held.Close()
		}
	}()
	// at reports whether the folder made is what the folder it was
	// made in holds under n.
	at := func(n string) bool {
		there, err := root.Lstat(n)
		return err == nil && os.SameFile(made, there)
	}
	fail := func(err error) (*Exported, error) {
		// Only the folder made is removed: something else at its name
		// isn't this export's.
		if at(tmp) {
			root.RemoveAll(tmp)
		}
		return nil, err
	}
	// Closes top.
	if res.Files, res.Symlinks, _, err = e.materializeIn(ctx, top, files, owned, nil); err != nil {
		return fail(err)
	}
	if err := e.atStep("export-rename"); err != nil {
		return fail(err)
	}
	if !at(tmp) {
		return nil, fmt.Errorf("%w: %s is no longer the folder the files were written to", ErrExportDir, staging)
	}
	in, err := root.Open(".")
	if err != nil {
		return fail(err)
	}
	defer in.Close()
	fd := int(in.Fd())
	switch err := renameNoReplace(fd, tmp, fd, name); {
	case errors.Is(err, unix.EEXIST):
		return fail(fmt.Errorf("%w: %s exists already", ErrExportDir, dir))
	case err != nil:
		// No fallback: a rename that might replace isn't used.
		return fail(fmt.Errorf("%w: %s can't be made complete in one step on this file system (%v)", ErrExportDir, dir, err))
	}
	if !at(name) {
		return nil, fmt.Errorf("%w: %s is no longer the folder the files were written to", ErrExportDir, dir)
	}
	// The path returned must name the folder made. It doesn't when the
	// folder it was made in was moved meanwhile: the export is then
	// taken away again, from where it is.
	if there, err := os.Lstat(dir); err != nil || !os.SameFile(made, there) {
		root.RemoveAll(name)
		return nil, fmt.Errorf("%w: %s was moved or replaced while the files were written", ErrExportDir, parent)
	}
	res.held = held
	return res, nil
}

// exportOpen opens the folder just made as name in root, for its owner
// only: as a root to write into, as a handle that keeps it this very
// folder for comparisons after the root is closed, and as what it is.
func exportOpen(root *os.Root, name string) (*os.Root, *os.File, os.FileInfo, error) {
	// Before opening: a umask may have left it with no access at all.
	if err := root.Chmod(name, 0o700); err != nil {
		return nil, nil, nil, err
	}
	top, err := root.OpenRoot(name)
	if err != nil {
		return nil, nil, nil, err
	}
	held, err := top.Open(".")
	if err != nil {
		top.Close()
		return nil, nil, nil, err
	}
	made, err := held.Stat()
	if err == nil && (!made.IsDir() || made.Mode().Perm() != 0o700) {
		err = fmt.Errorf("%s isn't the folder just made", name)
	}
	if err != nil {
		held.Close()
		top.Close()
		return nil, nil, nil, err
	}
	return top, held, made, nil
}

// unlinkDir removes the empty folder name in root, and nothing else.
func unlinkDir(root *os.Root, name string) {
	if in, err := root.Open("."); err == nil {
		unix.Unlinkat(int(in.Fd()), name, unix.AT_REMOVEDIR)
		in.Close()
	}
}

// exportPlace refuses a folder to export into, dir in parent (both
// with symbolic links resolved), that is inside PairDB, a checkout or
// a Git or jj repository.
func (e *Engine) exportPlace(ctx context.Context, parent, dir string) error {
	if err := e.exportAround(ctx, parent, dir); err != nil {
		return err
	}
	// A checkout whose folder is gone (deleted, not unmounted) is still
	// recorded there: an export at or above its path would be taken for
	// it by a later hook or sync. A folder that is there already tells
	// whether its file system ignores letter case; for one still to be
	// made, ExportState asks its staging folder before writing.
	_, err := os.Lstat(dir)
	return e.goneCheckoutAt(dir, err == nil && foundInOtherCase(dir))
}

// goneCheckoutAt refuses dir where a checkout is recorded at or below
// it, compared as the file system finds paths: by the folder dir is in,
// whatever its spelling, and by dir's name, folded when folds says the
// file system ignores letter case.
func (e *Engine) goneCheckoutAt(dir string, folds bool) error {
	pfi, err := os.Stat(filepath.Dir(dir))
	if err != nil {
		return err
	}
	name := filepath.Base(dir)
	wts, err := e.listWorktrees("", false)
	if err != nil {
		return err
	}
	for _, w := range wts {
		for _, c := range w.Checkouts {
			if c.Path == dir || strings.HasPrefix(c.Path, dir+string(filepath.Separator)) || recordedIn(c.Path, pfi, name, folds) {
				return fmt.Errorf("%w: %s is where the checkout %s of worktree %s is recorded (its folder is gone: unmount it first)", ErrExportDir, dir, c.ID, w.ID)
			}
		}
	}
	return nil
}

// recordedIn reports whether the recorded path c is the entry name of
// the folder pfi, or below it: c's nearest ancestor that is that
// folder, by what it is, is followed by name (compared folded when
// folds). Ancestors that are gone are passed over, so a checkout below
// an absent folder is found too.
func recordedIn(c string, pfi os.FileInfo, name string, folds bool) bool {
	for up := c; ; {
		next := filepath.Dir(up)
		if next == up {
			return false
		}
		if fi, err := os.Stat(next); err == nil && os.SameFile(fi, pfi) {
			n := filepath.Base(up)
			return n == name || folds && sameFolded(n, name)
		}
		up = next
	}
}

// exportAround is exportPlace's check of what parent is inside, for a
// folder that is already there and kept, so checkouts recorded below it
// are its own business: the temporary folder a model's command gets a
// new folder in.
func (e *Engine) exportAround(ctx context.Context, parent, dir string) error {
	kind, where, err := e.placeIn(ctx, parent)
	if err != nil {
		return err
	}
	switch kind {
	case placePairDB:
		return fmt.Errorf("%w: %s is inside PairDB (%s)", ErrExportDir, dir, where)
	case placeCheckout:
		return fmt.Errorf("%w: %s is inside the checkout %s, whose next sync would record the files as changes", ErrExportDir, dir, where)
	case placeJJ, placeGit:
		return fmt.Errorf("%w: %s is inside the %s %s, which a command run there would find", ErrExportDir, dir, kind, where)
	}
	return nil
}

// What placeIn finds around a folder.
const (
	placePairDB   = "PairDB"
	placeJJ       = "jj repository"
	placeCheckout = "checkout"
	placeGit      = "Git repository"
)

// placeIn says what the folder at (symbolic links resolved) is inside:
// PairDB, a jj repository, a checkout or a Git repository (a working
// tree, a bare repository or a Git directory), and where that is; ""
// when it is outside them all.
func (e *Engine) placeIn(ctx context.Context, at string) (kind, where string, err error) {
	// PairDB by what it is: on a file system that ignores case, two
	// spellings are one folder.
	root, err := os.Stat(e.s.Root())
	if err != nil {
		return "", "", err
	}
	for up := at; ; up = filepath.Dir(up) {
		if fi, err := os.Stat(up); err != nil {
			return "", "", err
		} else if os.SameFile(root, fi) {
			return placePairDB, e.s.Root(), nil
		}
		if _, err := os.Stat(filepath.Join(up, ".jj", "repo")); err == nil {
			return placeJJ, up, nil
		}
		if up == filepath.Dir(up) {
			break
		}
	}
	if _, ref, err := e.FindCheckout(at); err == nil {
		return placeCheckout, ref.Path, nil
	} else if !errors.Is(err, ErrNotCheckout) {
		return "", "", err
	}
	if gitDir, err := gitx.GitDir(ctx, at); err == nil {
		return placeGit, gitDir, nil
	} else if !errors.Is(err, gitx.ErrNotRepo) {
		return "", "", err
	}
	return "", "", nil
}
