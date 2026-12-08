package proc

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// ps runs ps for one process with the given output columns (headers
// suppressed) and returns its trimmed output, or ErrNoProcess if ps
// reports nothing for it.
func ps(pid int, columns string) (string, error) {
	cmd := exec.Command("ps", "-ww", "-o", columns, "-p", strconv.Itoa(pid))
	// lstart's format follows the locale and the time zone: keep them
	// the same everywhere.
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	text := strings.TrimSpace(string(out))
	var exit *exec.ExitError
	if text == "" && (err == nil || errors.As(err, &exit)) {
		return "", fmt.Errorf("pid %d: %w", pid, ErrNoProcess)
	}
	if err != nil {
		return "", fmt.Errorf("ps -p %d: %w: %s", pid, err, strings.TrimSpace(stderr.String()))
	}
	return text, nil
}

// splitStat parses "PPID LSTART..." where lstart is five words, such as
// "Tue Dec  8 09:13:23 2026", and returns the rest of the line too.
func splitStat(pid int, line string) (ppid int, start, rest string, err error) {
	f := strings.Fields(line)
	if len(f) < 6 {
		return 0, "", "", fmt.Errorf("ps -p %d: unexpected output %q", pid, line)
	}
	if ppid, err = strconv.Atoi(f[0]); err != nil {
		return 0, "", "", fmt.Errorf("ps -p %d: %w", pid, err)
	}
	start = strings.Join(f[1:6], " ")
	// The rest of the line, spaces kept, after the sixth word.
	rest = line
	for range 6 {
		rest = strings.TrimLeft(rest, " \t")
		if i := strings.IndexAny(rest, " \t"); i >= 0 {
			rest = rest[i:]
		} else {
			rest = ""
		}
	}
	return ppid, start, strings.TrimSpace(rest), nil
}

// startTime returns the process's start time as `ps -o lstart=` prints
// it, to the second.
func startTime(pid int) (string, error) {
	out, err := ps(pid, "ppid=,lstart=")
	if err != nil {
		return "", err
	}
	_, start, _, err := splitStat(pid, out)
	return start, err
}

func lookup(pid int) (*Info, error) {
	out, err := ps(pid, "ppid=,lstart=,comm=")
	if err != nil {
		return nil, err
	}
	ppid, start, comm, err := splitStat(pid, out)
	if err != nil {
		return nil, err
	}
	info := &Info{Process: Process{PID: pid, Start: start}, PPID: ppid, Exe: comm}
	if args, err := ps(pid, "args="); err == nil {
		info.Args = strings.Fields(args)
	}
	return info, nil
}
