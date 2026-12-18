package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// ErrNotRemote is returned for a folder that isn't a folder remote.
var ErrNotRemote = errors.New("not a folder remote")

// Folder is a Remote in a folder: objects at DIR/o/<key>, temporary files
// in DIR/tmp. A put writes a temporary file, fsyncs it, links it into
// place (which fails if the key exists) and fsyncs the folders up to
// DIR/o. Before reporting an object that exists it fsyncs the file and
// those folders too, since the put that linked it may have stopped before
// its own fsyncs. Folders are 0700 and files 0600.
type Folder struct {
	dir string
}

const (
	folderObjects = "o"
	folderTemp    = "tmp"
)

// OpenFolder opens the folder remote at dir, which must exist.
func OpenFolder(dir string) (*Folder, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	for _, d := range []string{folderObjects, folderTemp} {
		st, err := os.Stat(filepath.Join(abs, d))
		if err != nil || !st.IsDir() {
			return nil, fmt.Errorf("%s: %w", abs, ErrNotRemote)
		}
	}
	return &Folder{dir: abs}, nil
}

// CreateFolder makes dir a folder remote, creating it if it is missing,
// and opens it. A folder that is a folder remote already is opened as it
// is; any other folder that isn't empty is refused with ErrNotRemote.
func CreateFolder(dir string) (*Folder, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if f, err := OpenFolder(abs); err == nil {
		return f, nil
	}
	if err := mkdirAllDurable(abs); err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		if e.Name() != folderObjects && e.Name() != folderTemp || !e.IsDir() {
			return nil, fmt.Errorf("%s isn't empty: %w", abs, ErrNotRemote)
		}
	}
	for _, d := range []string{folderObjects, folderTemp} {
		if err := os.Mkdir(filepath.Join(abs, d), 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	if err := syncDir(abs); err != nil {
		return nil, err
	}
	return &Folder{dir: abs}, nil
}

// mkdirAllDurable creates dir and its missing parents (0700), fsyncing
// each new folder's parent.
func mkdirAllDurable(dir string) error {
	if st, err := os.Stat(dir); err == nil {
		if !st.IsDir() {
			return fmt.Errorf("%s isn't a folder", dir)
		}
		return nil
	}
	parent := filepath.Dir(dir)
	if parent != dir {
		if err := mkdirAllDurable(parent); err != nil {
			return err
		}
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return syncDir(parent)
}

// Dir returns the remote's folder.
func (f *Folder) Dir() string { return f.dir }

func (f *Folder) path(key string) string {
	return filepath.Join(f.dir, folderObjects, filepath.FromSlash(key))
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) {
		return err
	}
	return nil
}

// durable makes the object at key durable: the file, then every folder
// from its own up to DIR/o and DIR itself.
func (f *Folder) durable(key string, file *os.File) error {
	if file != nil {
		if err := file.Sync(); err != nil {
			return err
		}
	} else {
		fh, err := os.Open(f.path(key))
		if err != nil {
			return err
		}
		err = fh.Sync()
		fh.Close()
		if err != nil {
			return err
		}
	}
	top := filepath.Join(f.dir, folderObjects)
	for d := filepath.Dir(f.path(key)); ; d = filepath.Dir(d) {
		if err := syncDir(d); err != nil {
			return err
		}
		if d == top {
			break
		}
	}
	return syncDir(f.dir)
}

// ctxReader stops reading once ctx is done.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// PutIfAbsent implements Remote.
func (f *Folder) PutIfAbsent(ctx context.Context, key string, r io.Reader) (bool, error) {
	if err := CheckKey(key); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	p := f.path(key)
	if ok, err := f.exists(key); err != nil || ok {
		return false, err
	}
	if err := f.mkdirs(filepath.Dir(p)); err != nil {
		return false, fmt.Errorf("object %s: %w", key, err)
	}
	tmp, err := os.CreateTemp(filepath.Join(f.dir, folderTemp), "put-*")
	if err != nil {
		return false, err
	}
	name := tmp.Name()
	defer os.Remove(name)
	defer tmp.Close()
	if err := tmp.Chmod(0o600); err != nil {
		return false, err
	}
	if _, err := io.Copy(tmp, ctxReader{ctx, r}); err != nil {
		return false, fmt.Errorf("object %s: %w", key, err)
	}
	if err := tmp.Sync(); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// Twice at most: an object found in the way and gone when looked at
	// was deleted meanwhile (a remote gc's).
	for try := 0; ; try++ {
		err := os.Link(name, p)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) {
			return false, fmt.Errorf("object %s: %w", key, err)
		}
		if ok, err := f.exists(key); err != nil || ok {
			return false, err
		}
		if try > 0 {
			return false, fmt.Errorf("object %s: something else is in the way", key)
		}
	}
	// The temp file is the object's inode: making it durable through it
	// never reopens the path, which a delete may have removed since.
	if err := f.durable(key, tmp); err != nil {
		return true, err
	}
	return true, nil
}

// mkdirs creates the folders down to dir, below DIR/o.
func (f *Folder) mkdirs(dir string) error {
	top := filepath.Join(f.dir, folderObjects)
	rel, err := filepath.Rel(top, dir)
	if err != nil || rel == "." {
		return err
	}
	cur := top
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, seg)
		err := os.Mkdir(cur, 0o700)
		if err == nil || errors.Is(err, fs.ErrExist) {
			st, serr := os.Lstat(cur)
			if serr != nil {
				return serr
			}
			if !st.IsDir() {
				return fmt.Errorf("%s is an object", filepath.ToSlash(rel))
			}
			continue
		}
		return err
	}
	return nil
}

// exists reports whether key is an object, making it durable if so. The
// file is opened once, so an object removed meanwhile (a remote gc's
// delete) is absent, never an error.
func (f *Folder) exists(key string) (bool, error) {
	fh, err := os.OpenFile(f.path(key), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return false, err
	}
	if !st.Mode().IsRegular() {
		return false, nil
	}
	return true, f.durable(key, fh)
}

// Get implements Remote.
func (f *Folder) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if err := CheckKey(key); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fh, err := os.OpenFile(f.path(key), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, fmt.Errorf("%s: %w", key, ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	st, err := fh.Stat()
	if err != nil || !st.Mode().IsRegular() {
		fh.Close()
		if err == nil {
			err = fmt.Errorf("%s: %w", key, ErrNotFound)
		}
		return nil, err
	}
	if err := f.durable(key, fh); err != nil {
		fh.Close()
		return nil, err
	}
	return fh, nil
}

// Exists implements Remote.
func (f *Folder) Exists(ctx context.Context, key string) (bool, error) {
	if err := CheckKey(key); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return f.exists(key)
}

// Delete implements Remote: it unlinks the object's file and fsyncs its
// folder, also when the file is already gone (an earlier delete may
// have stopped before its fsync). A key that is a folder of other
// objects is no object: nothing is removed.
func (f *Folder) Delete(ctx context.Context, key string) error {
	if err := CheckKey(key); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Each folder from DIR/o down to the object's is opened without
	// following a link, so a link swapped in for one can't send the
	// unlink elsewhere, outside the remote or to another object, and
	// the folder unlinked in is the one fsynced.
	fd, err := unix.Open(f.dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return &fs.PathError{Op: "open", Path: f.dir, Err: err}
	}
	defer func() { unix.Close(fd) }()
	segs := strings.Split(key, "/")
	for _, seg := range append([]string{folderObjects}, segs[:len(segs)-1]...) {
		next, err := unix.Openat(fd, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err == unix.ENOENT || err == unix.ENOTDIR {
			return nil // its folder isn't there (or a file is): neither is it
		}
		if err != nil {
			return &fs.PathError{Op: "open", Path: f.path(key), Err: err}
		}
		unix.Close(fd)
		fd = next
	}
	base := segs[len(segs)-1]
	var st unix.Stat_t
	err = unix.Fstatat(fd, base, &st, unix.AT_SYMLINK_NOFOLLOW)
	switch {
	case err == unix.ENOENT:
	case err != nil:
		return &fs.PathError{Op: "stat", Path: f.path(key), Err: err}
	case st.Mode&unix.S_IFMT == unix.S_IFDIR:
		return nil // a folder of other objects: no object
	default:
		if err := unix.Unlinkat(fd, base, 0); err != nil && err != unix.ENOENT {
			return &fs.PathError{Op: "unlink", Path: f.path(key), Err: err}
		}
	}
	if err := unix.Fsync(fd); err != nil && err != unix.EINVAL {
		return &fs.PathError{Op: "fsync", Path: filepath.Dir(f.path(key)), Err: err}
	}
	return nil
}

// List implements Remote.
func (f *Folder) List(ctx context.Context, prefix string) ([]string, error) {
	if err := checkPrefix(prefix); err != nil {
		return nil, err
	}
	top := filepath.Join(f.dir, folderObjects)
	start := top
	if prefix != "" {
		start = f.path(prefix)
	}
	var out []string
	err := filepath.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && p == start {
				return filepath.SkipAll
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(top, p)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		if CheckKey(key) == nil {
			out = append(out, key)
		}
		return nil
	})
	if errors.Is(err, syscall.ENOTDIR) {
		err = nil
	}
	if err != nil {
		return nil, err
	}
	slices.Sort(out)
	return out, nil
}
