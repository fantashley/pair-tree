package engine

import "golang.org/x/sys/unix"

// awaitExit blocks until the process pid, a child of this one, has
// exited, and leaves it unreaped: until it is waited for, its ID, and
// the ID of the process group it leads, belong to nothing else.
func awaitExit(pid int) error {
	kq, err := unix.Kqueue()
	if err != nil {
		return err
	}
	defer unix.Close(kq)
	watch := []unix.Kevent_t{{Ident: uint64(pid), Filter: unix.EVFILT_PROC, Flags: unix.EV_ADD | unix.EV_ONESHOT, Fflags: unix.NOTE_EXIT}}
	got := make([]unix.Kevent_t, 1)
	for {
		n, err := unix.Kevent(kq, watch, got, nil)
		switch {
		case err == unix.EINTR:
			continue
		case err == unix.ESRCH:
			// It had exited before it could be watched.
			return nil
		case err != nil:
			return err
		case n == 0:
			continue
		}
		if got[0].Flags&unix.EV_ERROR != 0 {
			if unix.Errno(got[0].Data) == unix.ESRCH {
				return nil
			}
			return unix.Errno(got[0].Data)
		}
		return nil
	}
}
