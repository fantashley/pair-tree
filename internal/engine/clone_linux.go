package engine

import (
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// cloneFile creates name in dir as a written file is created, then fills
// it with FICLONE from src. FICLONE copies no metadata.
func cloneFile(src int, _ *unix.Stat_t, dir *os.Root, name string, perm, _ fs.FileMode) (*os.File, bool, error) {
	// O_EXCL never follows a link, and never replaces anything.
	f, err := dir.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, perm)
	if err != nil {
		return nil, false, err
	}
	rc, err := f.SyscallConn()
	if err != nil {
		f.Close()
		return nil, true, err
	}
	var cerr error
	if err := rc.Control(func(fd uintptr) { cerr = unix.IoctlFileClone(int(fd), src) }); err != nil {
		cerr = err
	}
	if cerr != nil {
		f.Close()
		return nil, true, &os.PathError{Op: "ficlone", Path: name, Err: cerr}
	}
	return f, true, nil
}
