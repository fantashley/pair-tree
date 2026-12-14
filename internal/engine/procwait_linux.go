package engine

import "golang.org/x/sys/unix"

// awaitExit blocks until the process pid, a child of this one, has
// exited, and leaves it unreaped: until it is waited for, its ID, and
// the ID of the process group it leads, belong to nothing else.
func awaitExit(pid int) error {
	for {
		err := unix.Waitid(unix.P_PID, pid, nil, unix.WEXITED|unix.WNOWAIT, nil)
		if err != unix.EINTR {
			return err
		}
	}
}
