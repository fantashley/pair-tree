package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/gittest"
)

// TestWorktreeExportExec: export writes a recorded state into a folder;
// exec runs a command there with the command's exit status, in a
// folder that is gone afterwards, while the checkout stays as it is.
func TestWorktreeExportExec(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	t.Setenv("PAIRTREE_HOME", filepath.Join(t.TempDir(), "home"))
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	dir := filepath.Join(t.TempDir(), "co")
	mustRun(t, "worktree", "mount", wt, dir)
	if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("recorded\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "sync", "--agent", "claude-code", dir)
	// What the checkout holds since isn't the state's.
	if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("unsynced\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// export: the worktree of the current folder's checkout.
	t.Chdir(dir)
	base := t.TempDir()
	if real, err := filepath.EvalSymlinks(base); err == nil {
		base = real
	}
	exp := filepath.Join(base, "exp")
	out, _ = mustRun(t, "worktree", "export", exp)
	if strings.TrimSpace(out) != exp {
		t.Errorf("export printed %q, want %q", out, exp)
	}
	if data, err := os.ReadFile(filepath.Join(exp, "note.txt")); err != nil || string(data) != "recorded\n" {
		t.Errorf("the exported file: %q %v", data, err)
	}
	mustFail(t, "exists already", "worktree", "export", exp)
	mustFail(t, "inside the checkout", "worktree", "export", filepath.Join(dir, "newsub"))
	mustFail(t, "inside PairDB", "worktree", "export", filepath.Join(os.Getenv("PAIRTREE_HOME"), "x"))
	mustFail(t, "inside the Git repository", "worktree", "export", filepath.Join(r.Dir, "x"))
	// The command isn't led to a repository by the environment either.
	t.Setenv("GIT_DIR", filepath.Join(r.Dir, ".git"))
	t.Setenv("GIT_WORK_TREE", r.Dir)
	if code, sout, _ := run(t, "worktree", "exec", "--", "git", "rev-parse", "--git-dir"); code == 0 {
		t.Errorf("git found a repository from the exported folder: %q", sout)
	}
	os.Unsetenv("GIT_DIR")
	os.Unsetenv("GIT_WORK_TREE")
	// For its owner only, also under the temporary folder.
	out, _ = mustRun(t, "worktree", "exec", "--", "sh", "-c", "ls -ld . | cut -c1-10")
	if strings.TrimSpace(out) != "drwx------" {
		t.Errorf("the folder's mode: %q", out)
	}
	start := filepath.Join(base, "start")
	mustRun(t, "worktree", "export", "--worktree", wt, "--at", "0", start)
	if _, err := os.Stat(filepath.Join(start, "note.txt")); err == nil {
		t.Error("the start has note.txt")
	}

	// exec: the command's output, in a folder of its own that is gone
	// afterwards; the command's flags are its own.
	out, _ = mustRun(t, "worktree", "exec", "--", "sh", "-c", `cat note.txt; pwd; echo "$PAIRTREE_EXEC_WORKTREE"`)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 || lines[0] != "recorded" || lines[2] != wt {
		t.Fatalf("exec printed %q", out)
	}
	if _, err := os.Stat(lines[1]); err == nil || strings.HasPrefix(lines[1], dir) {
		t.Errorf("the folder %s is still there, or in the checkout", lines[1])
	}
	out, _ = mustRun(t, "worktree", "exec", "ls", "-a")
	if !strings.Contains(out, "note.txt") || strings.Contains(out, ".git\n") {
		t.Errorf("exec ls -a: %q", out)
	}
	// What the command writes isn't recorded, and the checkout is as
	// it was.
	mustRun(t, "worktree", "exec", "--", "sh", "-c", "echo changed > note.txt; echo new > other.txt")
	if data, _ := os.ReadFile(filepath.Join(dir, "note.txt")); string(data) != "unsynced\n" {
		t.Errorf("the checkout's file: %q", data)
	}
	if _, err := os.Stat(filepath.Join(dir, "other.txt")); err == nil {
		t.Error("the command's file is in the checkout")
	}
	// The command's exit status is pair-tree's, with nothing added; a
	// signal's as a shell reports it.
	code, sout, serr := run(t, "worktree", "exec", "--", "sh", "-c", "echo out; echo err >&2; exit 7")
	if code != 7 || sout != "out\n" || serr != "err\n" {
		t.Errorf("exit %d, stdout %q, stderr %q", code, sout, serr)
	}
	if code, _, _ := run(t, "worktree", "exec", "--", "sh", "-c", "kill -TERM $$"); code != 143 {
		t.Errorf("a command ended by SIGTERM: exit %d, want 143", code)
	}

	// --dir: a named folder, made and removed; one that exists is
	// refused and left alone, empty or not.
	named := filepath.Join(base, "named")
	out, _ = mustRun(t, "worktree", "exec", "--dir", named, "--at", "0", "--", "sh", "-c", "pwd; ls")
	if !strings.HasPrefix(out, named+"\n") || strings.Contains(out, "note.txt") {
		t.Errorf("exec --dir --at 0: %q", out)
	}
	if _, err := os.Stat(named); err == nil {
		t.Error("the named folder is still there")
	}
	// A command that can't be started leaves no folder, kept or not.
	for _, args := range [][]string{{"--dir", named}, {"--dir", named, "--keep"}} {
		mustFail(t, "running no-such-command-here", append(append([]string{"worktree", "exec"}, args...), "no-such-command-here")...)
		if _, err := os.Lstat(named); err == nil {
			t.Errorf("a command that didn't start left %s (%v)", named, args)
		}
	}
	_, serr = mustRun(t, "worktree", "exec", "--dir", named, "--keep", "true")
	if _, err := os.Stat(filepath.Join(named, "note.txt")); err != nil || !strings.Contains(serr, "kept ") {
		t.Errorf("--keep: %v, stderr %q", err, serr)
	}
	mustFail(t, "exists already", "worktree", "exec", "--dir", named, "true")
	if _, err := os.Stat(filepath.Join(named, "note.txt")); err != nil {
		t.Errorf("a refused exec changed the folder that was there: %v", err)
	}
	empty := filepath.Join(base, "empty")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	mustFail(t, "exists already", "worktree", "exec", "--dir", empty, "true")
	if _, err := os.Stat(empty); err != nil {
		t.Errorf("a refused exec removed the empty folder it was given: %v", err)
	}
	// A link in the checkout to a folder outside it: refused, and the
	// link stays.
	if err := os.Symlink(empty, filepath.Join(dir, "way-out")); err != nil {
		t.Fatal(err)
	}
	mustFail(t, "exists already", "worktree", "exec", "--dir", filepath.Join(dir, "way-out"), "true")
	if fi, err := os.Lstat(filepath.Join(dir, "way-out")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the checkout's link: %v %v", fi, err)
	}
	// A command that moves its folder away and puts another there:
	// what is there is left, with a warning.
	moved := filepath.Join(base, "moved")
	swap := filepath.Join(base, "swap")
	code, _, serr = run(t, "worktree", "exec", "--dir", swap, "--", "sh", "-c",
		`cd / && mv "$0" "$1" && mkdir "$0" && echo theirs > "$0/keep.txt"`, swap, moved)
	if code != 0 || !strings.Contains(serr, "no longer the folder") {
		t.Errorf("a replaced folder: exit %d, stderr %q", code, serr)
	}
	if data, err := os.ReadFile(filepath.Join(swap, "keep.txt")); err != nil || string(data) != "theirs\n" {
		t.Errorf("what replaced the folder: %q %v", data, err)
	}
	// A command that removes its folder and makes another at the path
	// (which may get the same inode): what is there is left too.
	redo := filepath.Join(base, "redo")
	for range 20 {
		code, _, serr = run(t, "worktree", "exec", "--dir", redo, "--", "sh", "-c",
			`cd / && rm -rf "$0" && mkdir "$0" && echo theirs > "$0/keep.txt"`, redo)
		if code != 0 || !strings.Contains(serr, "no longer the folder") {
			t.Fatalf("a folder removed and made again: exit %d, stderr %q", code, serr)
		}
		if data, err := os.ReadFile(filepath.Join(redo, "keep.txt")); err != nil || string(data) != "theirs\n" {
			t.Fatalf("what was made at the folder's path: %q %v", data, err)
		}
		if err := os.RemoveAll(redo); err != nil {
			t.Fatal(err)
		}
	}
	// What the command left running is ended before the folder goes.
	pidFile := filepath.Join(base, "pid")
	mustRun(t, "worktree", "exec", "--", "sh", "-c", `sleep 300 & echo $! > "$0"`, pidFile)
	if data, err := os.ReadFile(pidFile); err != nil {
		t.Fatal(err)
	} else if pid, _ := strconv.Atoi(strings.TrimSpace(string(data))); pid <= 0 || !gone(pid) {
		t.Errorf("the process %q the command left is still running", data)
	}

	// --json: the state and the exit status after the command's output.
	code, sout, _ = run(t, "--json", "worktree", "exec", "--", "sh", "-c", "exit 2")
	var res struct {
		Worktree string
		Seq      int64
		Exit     int
	}
	if err := json.Unmarshal([]byte(sout), &res); err != nil || code != 2 || res.Exit != 2 || res.Worktree != wt || res.Seq < 1 {
		t.Errorf("--json: exit %d, %q, %v", code, sout, err)
	}

	// Outside a checkout, a worktree must be named.
	t.Chdir(base)
	mustFail(t, "--worktree", "worktree", "exec", "true")
	mustRun(t, "worktree", "exec", "--worktree", wt, "true")

	// A PairDB that isn't there isn't made.
	nowhere := filepath.Join(base, "nowhere")
	t.Setenv("PAIRTREE_HOME", nowhere)
	if code, _, _ := run(t, "worktree", "exec", "--worktree", wt, "true"); code == 0 {
		t.Error("exec without a PairDB succeeded")
	}
	if _, err := os.Lstat(nowhere); err == nil {
		t.Error("exec made a PairDB")
	}
}

// gone reports whether the process has ended, waiting a moment for it.
func gone(pid int) bool {
	for range 50 {
		if err := syscall.Kill(pid, 0); err != nil {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

// TestWorktreeExecTerminated: when pair-tree is told to end, the
// command and what it started are told to terminate, and killed after
// the grace; the folder is removed, and the exit status is the
// command's.
func TestWorktreeExecTerminated(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	t.Setenv("PAIRTREE_HOME", filepath.Join(t.TempDir(), "home"))
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	base := t.TempDir()
	old := execGrace
	execGrace = 500 * time.Millisecond
	defer func() { execGrace = old }()
	for name, script := range map[string]string{
		// Ends on the signal, with a status of its own.
		"heeds": `trap 'exit 5' TERM; sleep 300 & echo $! > "$0"; wait`,
		// Ignores it, and so does its child: both are killed.
		"ignores": `trap '' TERM; sh -c 'trap "" TERM; sleep 300' & echo $! > "$0"; wait`,
	} {
		t.Run(name, func(t *testing.T) {
			pidFile := filepath.Join(base, name+".pid")
			dir := filepath.Join(base, name)
			ctx, cancel := context.WithCancel(context.Background())
			go func() {
				// Once the command is running.
				for range 500 {
					if _, err := os.Stat(pidFile); err == nil {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				cancel()
			}()
			var sout, serr strings.Builder
			code := Execute(ctx, []string{"worktree", "exec", "--worktree", wt, "--dir", dir, "--", "sh", "-c", script, pidFile}, &sout, &serr)
			want := 5
			if name == "ignores" {
				want = 128 + int(syscall.SIGKILL)
			}
			if code != want {
				t.Errorf("exit %d, want %d (stderr %q)", code, want, serr.String())
			}
			if _, err := os.Lstat(dir); err == nil {
				t.Error("the folder is still there")
			}
			data, err := os.ReadFile(pidFile)
			if err != nil {
				t.Fatal(err)
			}
			if pid, _ := strconv.Atoi(strings.TrimSpace(string(data))); pid <= 0 || !gone(pid) {
				t.Errorf("the command's child %q is still running", data)
			}
		})
	}
}
