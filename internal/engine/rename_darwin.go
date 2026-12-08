//go:build darwin

package engine

import "golang.org/x/sys/unix"

// renameNoReplace renames oldname in the folder oldfd to newname in the
// folder newfd, failing with EEXIST if newname exists: renameatx_np with
// RENAME_EXCL, else (a file system without it) link then unlink.
func renameNoReplace(oldfd int, oldname string, newfd int, newname string) error {
	err := unix.RenameatxNp(oldfd, oldname, newfd, newname, unix.RENAME_EXCL)
	if err == unix.ENOSYS || err == unix.EINVAL || err == unix.ENOTSUP {
		return linkNoReplace(oldfd, oldname, newfd, newname)
	}
	return err
}
