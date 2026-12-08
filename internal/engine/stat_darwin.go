//go:build darwin

package engine

import "syscall"

// statTimes returns a file's modification and change times, in
// nanoseconds since the epoch.
func statTimes(st *syscall.Stat_t) (mtime, ctime int64) {
	return st.Mtimespec.Nano(), st.Ctimespec.Nano()
}
