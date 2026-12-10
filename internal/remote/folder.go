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
		if e.Name() != folderObjects && e.Name() != folderTemp {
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
	ok := false
	defer func() {
		if !ok {
			tmp.Close()
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return false, err
	}
	if _, err := io.Copy(tmp, ctxReader{ctx, r}); err != nil {
		return false, fmt.Errorf("object %s: %w", key, err)
	}
	if err := tmp.Sync(); err != nil {
		return false, err
	}
	ok = true
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := os.Link(name, p); err != nil {
		if errors.Is(err, fs.ErrExist) {
			if ok, err := f.exists(key); err != nil || ok {
				return false, err
			}
			return false, fmt.Errorf("object %s: something else is in the way", key)
		}
		return false, fmt.Errorf("object %s: %w", key, err)
	}
	if err := f.durable(key, nil); err != nil {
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

// exists reports whether key is an object, making it durable if so.
func (f *Folder) exists(key string) (bool, error) {
	st, err := os.Lstat(f.path(key))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !st.Mode().IsRegular() {
		return false, nil
	}
	return true, f.durable(key, nil)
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
