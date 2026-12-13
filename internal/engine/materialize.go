package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"syscall"
)

// errNotFolder says a path's folder is something other than a folder (a
// file or a symbolic link) on disk.
var errNotFolder = errors.New("is not a folder")

// tree creates entries below a folder without following any symbolic
// link: every folder on the way is opened as an os.Root relative to its
// parent and checked to be the very folder Lstat found there, as the
// walker does when reading. Folders it creates entries in are fsynced
// when they are closed.
type tree struct {
	roots map[string]*os.Root // by slash-separated folder path; "" is the top
	dirty map[string]bool     // open folders with new entries
	made  map[string]bool     // folders this tree created
}

func newTree(top string) (*tree, error) {
	r, err := os.OpenRoot(top)
	if err != nil {
		return nil, err
	}
	return &tree{roots: map[string]*os.Root{"": r}, dirty: map[string]bool{}, made: map[string]bool{}}, nil
}

// closeDir fsyncs the folder d if it has new entries, and closes it.
func (t *tree) closeDir(d string) error {
	r := t.roots[d]
	delete(t.roots, d)
	var err error
	if t.dirty[d] {
		delete(t.dirty, d)
		err = syncRoot(r)
	}
	if cerr := r.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("%s: %w", d, err)
	}
	return nil
}

func syncRoot(r *os.Root) error {
	f, err := r.Open(".")
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// evict closes the open folders that aren't d or above it, deepest first,
// so a folder is synced after the folders in it. Given paths in sorted
// order, a folder's paths are contiguous, so one that is left is done.
func (t *tree) evict(d string) error {
	var gone []string
	for k := range t.roots {
		if k != "" && k != d && !strings.HasPrefix(d, k+"/") {
			gone = append(gone, k)
		}
	}
	slices.SortFunc(gone, func(a, b string) int { return strings.Compare(b, a) })
	for _, k := range gone {
		if err := t.closeDir(k); err != nil {
			return err
		}
	}
	return nil
}

// close syncs and closes every open folder, deepest first.
func (t *tree) close() error {
	var errs []error
	keys := make([]string, 0, len(t.roots))
	for k := range t.roots {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int { return strings.Compare(b, a) })
	for _, k := range keys {
		errs = append(errs, t.closeDir(k))
	}
	return errors.Join(errs...)
}

// dir returns the open folder at the slash-separated path d, creating it
// and missing folders above it if create is set. A path on the way that
// is a file or a symbolic link gives errNotFolder; a missing folder
// without create gives fs.ErrNotExist.
func (t *tree) dir(d string, create bool) (*os.Root, error) {
	if r, ok := t.roots[d]; ok {
		return r, nil
	}
	parentPath, name := splitPath(d)
	parent, err := t.dir(parentPath, create)
	if err != nil {
		return nil, err
	}
	for attempt := 1; ; attempt++ {
		st, err := parent.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) && create {
			if err := parent.Mkdir(name, 0o777); err != nil && !errors.Is(err, fs.ErrExist) {
				return nil, err
			}
			t.dirty[parentPath] = true
			t.made[d] = true
			st, err = parent.Lstat(name)
		}
		switch {
		case err != nil:
			return nil, err
		case !st.IsDir():
			return nil, fmt.Errorf("%s %w", d, errNotFolder)
		}
		r, err := parent.OpenRoot(name)
		if err != nil {
			return nil, err
		}
		opened, err := r.Stat(".")
		if err != nil {
			r.Close()
			return nil, err
		}
		if !os.SameFile(st, opened) {
			// Swapped for a link after Lstat.
			r.Close()
			if attempt < maxAttempts {
				continue
			}
			return nil, fmt.Errorf("%s: %w", d, errChanged)
		}
		t.roots[d] = r
		return r, nil
	}
}

// prune removes the folder d and the folders above it that this tree
// created, as long as they are empty: rmdir removes nothing else.
func (t *tree) prune(d string) error {
	for d != "" && t.made[d] {
		if _, ok := t.roots[d]; ok {
			if err := t.closeDir(d); err != nil {
				return err
			}
		}
		parentPath, name := splitPath(d)
		parent, err := t.dir(parentPath, false)
		if err != nil {
			return err
		}
		if err := parent.Remove(name); err != nil {
			return nil // not empty: keep it, and the folders above it
		}
		delete(t.made, d)
		t.dirty[parentPath] = true
		d = parentPath
	}
	return nil
}

// splitPath splits a slash-separated path into its folder ("" at the top)
// and name.
func splitPath(p string) (dir, name string) {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i], p[i+1:]
	}
	return "", p
}

// writeEntry creates the file or symbolic link ent at p, with contents
// data, creating its folders. It never replaces anything: a path that
// exists is an error.
func (t *tree) writeEntry(p string, ent Entry, data []byte) error {
	d, name := splitPath(p)
	if err := t.evict(d); err != nil {
		return err
	}
	r, err := t.dir(d, true)
	if err != nil {
		return err
	}
	switch ent.Type {
	case TypeSymlink:
		if err := r.Symlink(string(data), name); err != nil {
			return err
		}
	case TypeFile:
		perm := os.FileMode(0o666)
		if ent.Mode == ModeExecutable {
			perm = 0o777
		}
		// O_EXCL never follows a link, and never replaces anything.
		f, err := r.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, perm)
		if err != nil {
			return err
		}
		err = writeAndSync(f, data, ent.Mode == ModeExecutable)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
	default:
		return fmt.Errorf("%s: can't write a %s entry", p, ent.Type)
	}
	t.dirty[d] = true
	return nil
}

// writeAndSync writes data to the new file f and fsyncs it. The umask
// decides its permissions, as in Git, except that an executable keeps the
// owner's executable bit and a plain file never has it, so the file reads
// back with its mode.
func writeAndSync(f *os.File, data []byte, exec bool) error {
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := fixMode(f, exec); err != nil {
		return err
	}
	return f.Sync()
}

// fixMode gives the new file f the owner's executable bit if exec, and
// takes it away if not, leaving the rest of the umask's permissions.
func fixMode(f *os.File, exec bool) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	perm := st.Mode().Perm()
	if exec != (perm&0o100 != 0) {
		return f.Chmod(perm ^ 0o100)
	}
	return nil
}

// cloneEntry tries to clone the file ent at p with cl, creating its
// folders, and reports whether it did (see cloner.cloneEntry).
func (t *tree) cloneEntry(p string, ent Entry, cl *cloner) (bool, error) {
	d, name := splitPath(p)
	if err := t.evict(d); err != nil {
		return false, err
	}
	r, err := t.dir(d, true)
	if err != nil {
		return false, err
	}
	ok, err := cl.cloneEntry(r, p, name, ent)
	if ok || err != nil {
		t.dirty[d] = true
	}
	return ok, err
}

// materialize writes the manifest m into the folder top, which must hold
// none of its paths: files with their bytes and mode, and symbolic links
// as links. Nothing is written through a symbolic link, and nothing is
// replaced. Files and folders are fsynced. With cl, files may be cloned
// from other checkouts instead, except the paths in written (conflicts'
// disk forms); cloned counts them.
func (e *Engine) materialize(ctx context.Context, top string, m Manifest, written map[string]DiskEntry, cl *cloner) (files, symlinks, cloned int, err error) {
	r, err := os.OpenRoot(top)
	if err != nil {
		return 0, 0, 0, err
	}
	return e.materializeIn(ctx, r, m, written, cl)
}

// materializeIn is materialize into the folder top is open on, whatever
// its path is by now. It closes top.
func (e *Engine) materializeIn(ctx context.Context, top *os.Root, m Manifest, written map[string]DiskEntry, cl *cloner) (files, symlinks, cloned int, err error) {
	t := &tree{roots: map[string]*os.Root{"": top}, dirty: map[string]bool{}, made: map[string]bool{}}
	defer func() {
		if cerr := t.close(); err == nil && cerr != nil {
			err = cerr
		}
	}()
	paths := make([]string, 0, len(m))
	for p := range m {
		if !IsGenerated(p) { // never Pairtree's own folders
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return 0, 0, 0, err
		}
		ent := m[p]
		if ent.Type == TypeGitlink {
			// A submodule's folder, made empty: setupSubmodules sets it
			// up.
			if _, err := t.dir(p, true); err != nil {
				return 0, 0, 0, fmt.Errorf("making %s: %w", p, err)
			}
			continue
		}
		if _, ok := written[p]; !ok && cl != nil && ent.Type == TypeFile {
			ok, err := t.cloneEntry(p, ent, cl)
			if err != nil {
				return 0, 0, 0, fmt.Errorf("cloning %s: %w", p, err)
			}
			if ok {
				files++
				cloned++
				continue
			}
		}
		data, err := e.s.GetBlob(ent.Hash)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("%s: %w", p, err)
		}
		if err := t.writeEntry(p, ent, data); err != nil {
			return 0, 0, 0, fmt.Errorf("writing %s: %w", p, err)
		}
		if ent.Type == TypeSymlink {
			symlinks++
		} else {
			files++
		}
	}
	return files, symlinks, cloned, nil
}
