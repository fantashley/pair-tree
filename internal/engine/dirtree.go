package engine

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/fantashley/pair-tree/internal/store"
)

// dirTree works on entries below a top folder through file descriptors:
// each folder is opened relative to its parent with O_NOFOLLOW, and
// entries are renamed, created and removed with the *at system calls
// relative to those, so no symbolic link is ever followed, whatever is
// swapped in while it runs. Folders whose entries it changes are fsynced
// by sync.
//
// A descriptor dir returns stays valid until reset, forget or close.
// Writeback resets the tree before each operation, so every operation
// opens its folders afresh from the top: a folder moved away (and a link
// put in its place) after an earlier operation opened it is never used.
//
// On a file system that ignores letter case, a name is taken to be there
// only if the folder has an entry spelled exactly so: otherwise "foo"
// would find "Foo".
type dirTree struct {
	fds   map[string]int  // by slash-separated folder path; "" is the top
	dirty map[string]bool // folders with changed entries
	exact bool            // check spellings: the file system ignores case
}

func openDirTree(top string) (*dirTree, error) {
	fd, err := unix.Open(top, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: top, Err: err}
	}
	return &dirTree{fds: map[string]int{"": fd}, dirty: map[string]bool{}, exact: caseInsensitiveAt(fd)}, nil
}

// assumeCaseInsensitive makes tests treat every checkout as on a file
// system that ignores letter case, so names must match exactly.
var assumeCaseInsensitive bool

// caseInsensitiveAt reports whether the folder fd, a checkout's top, is on
// a file system that ignores letter case: its .git is found as .GIT too.
func caseInsensitiveAt(fd int) bool {
	if assumeCaseInsensitive {
		return true
	}
	var a, b unix.Stat_t
	if unix.Fstatat(fd, ".git", &a, unix.AT_SYMLINK_NOFOLLOW) != nil ||
		unix.Fstatat(fd, ".GIT", &b, unix.AT_SYMLINK_NOFOLLOW) != nil {
		return false
	}
	return a.Ino == b.Ino && a.Dev == b.Dev
}

// hasEntry reports whether the folder fd has an entry spelled exactly
// name.
func hasEntry(fd int, name string) (bool, error) {
	dfd, err := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	f := os.NewFile(uintptr(dfd), ".")
	defer f.Close()
	names, err := f.Readdirnames(-1)
	if err != nil {
		return false, err
	}
	return slices.Contains(names, name), nil
}

// close closes every open folder.
func (t *dirTree) close() {
	for _, fd := range t.fds {
		unix.Close(fd)
	}
	t.fds = nil
}

// reset closes the open folders below the top. Call it only between
// operations, when no descriptor is in use.
func (t *dirTree) reset() {
	for d, fd := range t.fds {
		if d != "" {
			unix.Close(fd)
			delete(t.fds, d)
		}
	}
}

// forget closes the folder d and the folders below it, after d is
// removed or moved.
func (t *dirTree) forget(d string) {
	for k, fd := range t.fds {
		if k != "" && (k == d || strings.HasPrefix(k, d+"/")) {
			unix.Close(fd)
			delete(t.fds, k)
		}
	}
	delete(t.dirty, d)
}

// openDirAt opens the folder name in the folder fd, failing if it is a
// symbolic link or anything but a folder.
func openDirAt(fd int, name string) (int, error) {
	for {
		nfd, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err == unix.EINTR {
			continue
		}
		return nfd, err
	}
}

// dir returns the open folder at the slash-separated path d. With create,
// missing folders are made with mkdir, which fails if anything is there.
// A path on the way that is a file or a symbolic link gives errNotFolder;
// a missing folder without create gives an error that is
// fs.ErrNotExist.
func (t *dirTree) dir(d string, create bool) (int, error) {
	if fd, ok := t.fds[d]; ok {
		return fd, nil
	}
	parentPath, name := splitPath(d)
	pfd, err := t.dir(parentPath, create)
	if err != nil {
		return -1, err
	}
	fd, err := openDirAt(pfd, name)
	if err == unix.ENOENT && create {
		if merr := unix.Mkdirat(pfd, name, 0o777); merr == nil {
			t.dirty[parentPath] = true
		} else if merr != unix.EEXIST {
			return -1, &os.PathError{Op: "mkdir", Path: d, Err: merr}
		}
		fd, err = openDirAt(pfd, name)
	}
	switch {
	case err == unix.ENOTDIR || err == unix.ELOOP:
		return -1, fmt.Errorf("%s %w", d, errNotFolder)
	case err != nil:
		return -1, &os.PathError{Op: "open", Path: d, Err: err}
	}
	if t.exact {
		// The folder opened may be another spelling's.
		if ok, herr := hasEntry(pfd, name); herr != nil || !ok {
			unix.Close(fd)
			if herr != nil {
				return -1, herr
			}
			return -1, fmt.Errorf("%s %w", d, errNotFolder)
		}
	}
	t.fds[d] = fd
	return fd, nil
}

// parent returns the open folder holding the slash-separated path p, and
// p's name in it. A missing folder, or one that isn't a folder, gives
// ok == false: nothing can be at p.
func (t *dirTree) parent(p string, create bool) (fd int, name string, ok bool, err error) {
	d, name := splitPath(p)
	fd, err = t.dir(d, create)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errNotFolder) {
		return -1, name, false, nil
	}
	if err != nil {
		return -1, name, false, err
	}
	return fd, name, true, nil
}

// sync fsyncs every folder with changed entries, deepest first, so a
// folder is durable after the folders in it. A folder that is gone has
// nothing to sync; its removal made its parent dirty.
func (t *dirTree) sync() error {
	dirs := make([]string, 0, len(t.dirty))
	for d := range t.dirty {
		dirs = append(dirs, d)
	}
	slices.SortFunc(dirs, func(a, b string) int { return strings.Compare(b, a) })
	for _, d := range dirs {
		fd, err := t.dir(d, false)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errNotFolder) {
			delete(t.dirty, d)
			continue
		}
		if err != nil {
			return err
		}
		if err := unix.Fsync(fd); err != nil {
			return &os.PathError{Op: "fsync", Path: d, Err: err}
		}
		delete(t.dirty, d)
	}
	return nil
}

// syncDir fsyncs the folder d and the folders above it that have new
// entries, at once.
func (t *dirTree) syncDir(d string) error {
	for {
		fd, err := t.dir(d, false)
		if err != nil {
			return err
		}
		if err := unix.Fsync(fd); err != nil {
			return &os.PathError{Op: "fsync", Path: d, Err: err}
		}
		delete(t.dirty, d)
		if d == "" {
			return nil
		}
		d, _ = splitPath(d)
		if !t.dirty[d] {
			return nil
		}
	}
}

// What a path holds, beyond file and symlink entries.
const (
	heldAbsent  = ""
	heldEntry   = "entry"
	heldFolder  = "folder"
	heldSpecial = "special file"
)

// readAt returns what is at name in the folder fd, without following a
// link: for a file or symbolic link, its entry (hash included) and
// contents; otherwise what kind of thing it is, or heldAbsent.
func readAt(fd int, name string) (held string, ent *Entry, data []byte, err error) {
	for attempt := 1; ; attempt++ {
		var st unix.Stat_t
		err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if err == unix.ENOENT || err == unix.ENOTDIR {
			return heldAbsent, nil, nil, nil
		}
		if err != nil {
			return "", nil, nil, err
		}
		switch uint32(st.Mode) & unix.S_IFMT {
		case unix.S_IFREG:
			ent, data, err := readFileAt(fd, name, &st)
			if errors.Is(err, errChanged) && attempt < maxAttempts {
				continue
			}
			if err != nil {
				return "", nil, nil, err
			}
			return heldEntry, ent, data, nil
		case unix.S_IFLNK:
			target, err := readlinkAt(fd, name)
			if err == unix.EINVAL && attempt < maxAttempts {
				continue // replaced by something that isn't a link
			}
			if err != nil {
				return "", nil, nil, err
			}
			ent := Symlink(store.HashBytes(target))
			return heldEntry, &ent, target, nil
		case unix.S_IFDIR:
			return heldFolder, nil, nil, nil
		default:
			return heldSpecial, nil, nil, nil
		}
	}
}

// readFileAt reads the regular file name in the folder fd that fstatat
// described as st, checking that the file opened is that one.
func readFileAt(fd int, name string, st *unix.Stat_t) (*Entry, []byte, error) {
	ffd, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if err == unix.ENOENT || err == unix.ELOOP {
			return nil, nil, errChanged
		}
		return nil, nil, err
	}
	f := os.NewFile(uintptr(ffd), name)
	defer f.Close()
	var now unix.Stat_t
	if err := unix.Fstat(ffd, &now); err != nil {
		return nil, nil, err
	}
	if uint32(now.Mode)&unix.S_IFMT != unix.S_IFREG || now.Ino != st.Ino || now.Dev != st.Dev {
		return nil, nil, errChanged
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, nil, err
	}
	mode := ModeFile
	if now.Mode&0o100 != 0 {
		mode = ModeExecutable
	}
	ent := File(mode, store.HashBytes(data))
	return &ent, data, nil
}

func readlinkAt(fd int, name string) ([]byte, error) {
	for size := 256; ; size *= 2 {
		buf := make([]byte, size)
		n, err := unix.Readlinkat(fd, name, buf)
		if err != nil {
			return nil, err
		}
		if n < size {
			return buf[:n], nil
		}
	}
}

// linkNoReplace moves oldname in the folder oldfd to newname in the folder
// newfd without replacing anything: link, which fails with EEXIST if
// newname exists, then unlink the old name. A symbolic link is linked
// itself, not followed.
func linkNoReplace(oldfd int, oldname string, newfd int, newname string) error {
	if err := unix.Linkat(oldfd, oldname, newfd, newname, 0); err != nil {
		return err
	}
	return unix.Unlinkat(oldfd, oldname, 0)
}

// readPath returns what is at the slash-separated path p, as readAt
// does; a path whose folder is missing, or not a folder, holds nothing.
func (t *dirTree) readPath(p string) (string, *Entry, error) {
	fd, name, ok, err := t.parent(p, false)
	if err != nil || !ok {
		return heldAbsent, nil, err
	}
	held, ent, _, err := readAt(fd, name)
	if err != nil || held == heldAbsent || !t.exact {
		return held, ent, err
	}
	if ok, err := hasEntry(fd, name); err != nil {
		return "", nil, err
	} else if !ok {
		return heldAbsent, nil, nil
	}
	return held, ent, nil
}

// removeAllAt removes name in the folder fd and, if it is a folder,
// everything in it, never following a link. A missing name is not an
// error.
func removeAllAt(fd int, name string) error {
	err := unix.Unlinkat(fd, name, 0)
	if err == nil || err == unix.ENOENT {
		return nil
	}
	if err != unix.EISDIR && err != unix.EPERM {
		return err
	}
	dfd, err := openDirAt(fd, name)
	if err == unix.ENOENT {
		return nil
	}
	if err != nil {
		return err
	}
	d := os.NewFile(uintptr(dfd), name)
	names, err := d.Readdirnames(-1)
	if err != nil {
		d.Close()
		return err
	}
	for _, n := range names {
		if err := removeAllAt(dfd, n); err != nil {
			d.Close()
			return err
		}
	}
	if err := d.Close(); err != nil {
		return err
	}
	if err := unix.Unlinkat(fd, name, unix.AT_REMOVEDIR); err != nil && err != unix.ENOENT {
		return err
	}
	return nil
}

// removeAll removes the slash-separated path p and everything below it,
// never following a link.
func (t *dirTree) removeAll(p string) error {
	fd, name, ok, err := t.parent(p, false)
	if err != nil || !ok {
		return err
	}
	t.forget(p)
	if err := removeAllAt(fd, name); err != nil {
		return &os.PathError{Op: "remove", Path: p, Err: err}
	}
	d, _ := splitPath(p)
	t.dirty[d] = true
	return nil
}
