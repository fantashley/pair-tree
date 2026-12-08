package proc

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// stat reads /proc/<pid>/stat and returns the parent's PID and the start
// time: field 22, in clock ticks since boot, which never changes while
// the process runs.
func stat(pid int) (ppid int, start string, err error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	// ESRCH: the process exited between the open and the read.
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return 0, "", fmt.Errorf("pid %d: %w", pid, ErrNoProcess)
	}
	if err != nil {
		return 0, "", err
	}
	// The command name, field 2, is in parentheses and may hold spaces
	// and parentheses itself: the fields after it follow the last ")".
	s := string(data)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0, "", fmt.Errorf("/proc/%d/stat: unexpected format", pid)
	}
	f := strings.Fields(s[i+1:])
	// f[0] is field 3 (state), so field n is f[n-3].
	if len(f) < 20 {
		return 0, "", fmt.Errorf("/proc/%d/stat: unexpected format", pid)
	}
	if f[0] == "Z" || f[0] == "X" {
		return 0, "", fmt.Errorf("pid %d has exited: %w", pid, ErrNoProcess)
	}
	ppid, err = strconv.Atoi(f[1])
	if err != nil {
		return 0, "", fmt.Errorf("/proc/%d/stat: %w", pid, err)
	}
	return ppid, f[19], nil
}

func startTime(pid int) (string, error) {
	_, start, err := stat(pid)
	return start, err
}

func lookup(pid int) (*Info, error) {
	ppid, start, err := stat(pid)
	if err != nil {
		return nil, err
	}
	info := &Info{Process: Process{PID: pid, Start: start}, PPID: ppid}
	if exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); err == nil {
		info.Exe = strings.TrimSuffix(exe, " (deleted)")
	}
	if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid)); err == nil {
		args := strings.Split(strings.TrimRight(string(data), "\x00"), "\x00")
		if len(args) > 0 && args[0] != "" {
			info.Args = args
		}
	}
	return info, nil
}
