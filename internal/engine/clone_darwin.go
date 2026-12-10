package engine

import (
	"fmt"
	"io/fs"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// sourceFlags are the flags a source mustn't have: its clone would carry
// them, and an immutable or append-only clone, or one with a system flag
// (which only root can clear), can't be made a written file's, or may not
// be removable.
const sourceFlags = unix.UF_IMMUTABLE | unix.UF_APPEND | unix.SF_SETTABLE

// keptFlags are the flags a clone may keep: transparent compression and
// document tracking don't change what the file holds, and clearing
// UF_COMPRESSED isn't how a file is decompressed.
const keptFlags = unix.UF_COMPRESSED | unix.UF_TRACKED

// afterFlagCheck, if set, runs between the source's flag check and the
// clone. Tests set it to change the source there.
var afterFlagCheck func(src int)

// cloneFile clones src as name in dir with fclonefileat, which creates
// the entry (and fails if anything is there) and copies the source's
// mode, flags and extended attributes, but not its owner or ACL. The
// clone is then made a written file's: no flags, no extended attributes,
// the umask's permissions, and the current time.
func cloneFile(src int, st *unix.Stat_t, dir *os.Root, name string, perm, umasked fs.FileMode) (*os.File, bool, error) {
	// The clone is the mount's (CLONE_NOOWNERCOPY) with the source's
	// mode and flags: only a source its owner may read, with no flag to
	// clear, gives a clone the mount can open and normalize.
	if st.Flags&(sourceFlags|unix.UF_SETTABLE)&^keptFlags != 0 ||
		int(st.Uid) != os.Geteuid() || st.Mode&0o400 == 0 {
		return nil, false, unix.EPERM
	}
	if afterFlagCheck != nil {
		afterFlagCheck(src)
	}
	d, err := dir.Open(".")
	if err != nil {
		return nil, false, err
	}
	defer d.Close()
	rc, err := d.SyscallConn()
	if err != nil {
		return nil, false, err
	}
	var (
		f       *os.File
		created bool
		cerr    error
	)
	if err := rc.Control(func(dfd uintptr) {
		if cerr = unix.Fclonefileat(src, int(dfd), name, unix.CLONE_NOFOLLOW|unix.CLONE_NOOWNERCOPY); cerr != nil {
			cerr = &os.PathError{Op: "fclonefileat", Path: name, Err: cerr}
			return
		}
		created = true
		f, cerr = normalizeClone(int(dfd), name, perm, umasked)
	}); err != nil && cerr == nil {
		cerr = err
	}
	if cerr != nil {
		if f != nil {
			f.Close()
		}
		return nil, created, cerr
	}
	return f, true, nil
}

// normalizeClone opens the clone name in the folder dfd without
// following a link and gives it a written file's metadata.
func normalizeClone(dfd int, name string, perm, umasked fs.FileMode) (*os.File, error) {
	open := func(flags int) (int, error) {
		for {
			fd, err := unix.Openat(dfd, name, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			if err != unix.EINTR {
				return fd, err
			}
		}
	}
	fd, err := open(unix.O_RDONLY)
	if err == unix.EACCES {
		// The source's owner (or root) took its owner's read permission
		// away between the check and the clone, which copied it: give
		// it back, by name in the folder. Had they made it immutable too,
		// this fails, and so does the clone's removal: the mount fails.
		if err = unix.Fchmodat(dfd, name, 0o600, unix.AT_SYMLINK_NOFOLLOW); err == nil {
			fd, err = open(unix.O_RDONLY)
		}
	}
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	f := os.NewFile(uintptr(fd), name)
	if err := normalizeOpenClone(fd); err != nil {
		f.Close()
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	want := uint32(perm & umasked)
	if perm&0o100 != 0 {
		want |= 0o100
	}
	if err := unix.Fchmod(fd, want); err != nil {
		f.Close()
		return nil, &os.PathError{Op: "chmod", Path: name, Err: err}
	}
	if err := unix.Futimes(fd, nil); err != nil {
		f.Close()
		return nil, &os.PathError{Op: "futimes", Path: name, Err: err}
	}
	return f, nil
}

// makeReadable clears the clone fd's user flags (but keptFlags) and lets
// its owner read and write it, which removing extended attributes needs.
func makeReadable(fd int) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return unix.EINVAL
	}
	if clear := st.Flags & unix.UF_SETTABLE &^ keptFlags; clear != 0 {
		if err := unix.Fchflags(fd, int(st.Flags&^clear)); err != nil {
			return err
		}
	}
	return unix.Fchmod(fd, 0o600)
}

// normalizeOpenClone checks the clone fd is a regular file, clears its
// flags, makes it writable by its owner (removing extended attributes
// needs it) and removes every extended attribute.
func normalizeOpenClone(fd int) error {
	if err := makeReadable(fd); err != nil {
		return err
	}
	names, err := listXattrs(fd)
	if err != nil {
		return err
	}
	for _, n := range names {
		if err := unix.Fremovexattr(fd, n); err != nil && err != unix.ENOATTR {
			return fmt.Errorf("removing extended attribute %s: %w", n, err)
		}
	}
	if left, err := listXattrs(fd); err != nil {
		return err
	} else if len(left) > 0 {
		return fmt.Errorf("extended attributes left: %s", strings.Join(left, ", "))
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Flags&(unix.UF_SETTABLE|unix.SF_SETTABLE)&^keptFlags != 0 {
		return fmt.Errorf("its flags %#x can't be cleared", st.Flags)
	}
	return nil
}

// listXattrs returns the names of the file fd's extended attributes.
func listXattrs(fd int) ([]string, error) {
	for {
		n, err := unix.Flistxattr(fd, nil)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, nil
		}
		buf := make([]byte, n)
		m, err := unix.Flistxattr(fd, buf)
		if err == unix.ERANGE {
			continue // grew meanwhile
		}
		if err != nil {
			return nil, err
		}
		var names []string
		for _, s := range strings.Split(string(buf[:m]), "\x00") {
			if s != "" {
				names = append(names, s)
			}
		}
		return names, nil
	}
}
