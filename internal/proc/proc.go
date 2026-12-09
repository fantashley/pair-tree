// Package proc reads what Pairtree needs to know about processes: a
// process's parent, its command line and its start time, which together
// with its PID identify it even after the PID is reused. Session leases
// use it (see docs/DESIGN.md, "Session leases").
package proc

import (
	"errors"
	"path/filepath"
	"strings"
)

// ErrNoProcess is returned for a PID that names no running process.
var ErrNoProcess = errors.New("no such process")

// Process identifies a running process: its PID and its start time, as
// the operating system reports it (an opaque string, compared whole).
type Process struct {
	PID   int    `json:"pid"`
	Start string `json:"start"`
}

// Info is what Lookup reports about a process.
type Info struct {
	Process
	PPID int
	// Exe is the executable's path, if it can be read; Args the command
	// line, if it can be read.
	Exe  string
	Args []string
}

// Lookup returns what the system says about the process pid, or an error
// wrapping ErrNoProcess.
func Lookup(pid int) (*Info, error) {
	if pid <= 0 {
		return nil, ErrNoProcess
	}
	return lookup(pid)
}

// Alive reports whether p is running: a process with p's PID exists and
// started when p did. A PID reused by another process doesn't count.
func Alive(p Process) (bool, error) {
	if p.PID <= 0 || p.Start == "" {
		return false, nil
	}
	start, err := startTime(p.PID)
	if errors.Is(err, ErrNoProcess) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return start == p.Start, nil
}

// FindAncestor walks up from the process pid through its parents (pid
// itself included) and returns the first whose Info match accepts. It
// returns nil if none does before the walk reaches PID 1 or a process it
// can't read.
func FindAncestor(pid int, match func(*Info) bool) *Info {
	for range 64 {
		if pid <= 1 {
			return nil
		}
		info, err := Lookup(pid)
		if err != nil {
			return nil
		}
		if match(info) {
			return info
		}
		if info.PPID == pid {
			return nil
		}
		pid = info.PPID
	}
	return nil
}

// IsClaudeCode reports whether a process is the Claude Code executable:
// its command name or executable is "claude", a versioned install
// (".../claude/versions/<version>"), a wrapper's renamed copy
// (".claude-wrapped", "claude-unwrapped"), or a JavaScript runtime
// running the claude-code package.
func IsClaudeCode(info *Info) bool {
	var names []string
	if len(info.Args) > 0 {
		names = append(names, info.Args[0])
	}
	if info.Exe != "" {
		names = append(names, info.Exe)
	}
	for _, n := range names {
		slash := filepath.ToSlash(n)
		if strings.Contains(slash, "/claude/versions/") {
			return true
		}
		base := strings.TrimPrefix(filepath.Base(n), ".")
		if base == "claude" || strings.HasPrefix(base, "claude-") && strings.HasSuffix(base, "wrapped") {
			return true
		}
	}
	for i, a := range info.Args {
		if i > 2 {
			break
		}
		a = filepath.ToSlash(a)
		if strings.Contains(a, "@anthropic-ai/claude-code") || strings.Contains(a, "/claude-code/cli.") {
			return true
		}
	}
	return false
}

// IsCodex reports whether a process is the Codex CLI executable: its
// command name or executable is "codex" (the native binary, which the
// npm and Nix packages run under their own wrappers), a wrapper's renamed
// copy (".codex-wrapped", "codex-unwrapped"), or a JavaScript runtime
// running the @openai/codex package. Codex's helpers
// ("codex-linux-sandbox", "codex-exec-server") are not.
func IsCodex(info *Info) bool {
	var names []string
	if len(info.Args) > 0 {
		names = append(names, info.Args[0])
	}
	if info.Exe != "" {
		names = append(names, info.Exe)
	}
	for _, n := range names {
		base := strings.TrimPrefix(filepath.Base(n), ".")
		if base == "codex" || strings.HasPrefix(base, "codex-") && strings.HasSuffix(base, "wrapped") {
			return true
		}
	}
	for i, a := range info.Args {
		if i > 2 {
			break
		}
		if strings.Contains(filepath.ToSlash(a), "@openai/codex/") {
			return true
		}
	}
	return false
}

// IsAntigravity reports whether a process is the Antigravity CLI
// executable: its command name or executable is "agy" (the native
// binary, which the Nix package runs under a shell wrapper that execs
// it), or a wrapper's renamed copy (".agy-wrapped", "agy-unwrapped").
// Antigravity runs its hooks as its own children, in a shell.
func IsAntigravity(info *Info) bool {
	var names []string
	if len(info.Args) > 0 {
		names = append(names, info.Args[0])
	}
	if info.Exe != "" {
		names = append(names, info.Exe)
	}
	for _, n := range names {
		base := strings.TrimPrefix(filepath.Base(n), ".")
		if base == "agy" || strings.HasPrefix(base, "agy-") && strings.HasSuffix(base, "wrapped") {
			return true
		}
	}
	return false
}
