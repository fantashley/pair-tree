package cli

import (
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// exitError is a failure that sets the process's exit code and was
// already reported (a command pair-tree ran printed its own errors).
type exitError struct{ code int }

func (e exitError) Error() string { return "exit status " + strconv.Itoa(e.code) }

// stateFlags are --worktree and --at of the commands that read a
// recorded state.
type stateFlags struct {
	worktree string
	at       int64
}

func (f *stateFlags) add(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.worktree, "worktree", "", "the worktree (default: the current folder's checkout's)")
	cmd.Flags().Int64Var(&f.at, "at", 0, "the record whose state to use (default: the worktree's head)")
}

// openReadOnly opens PairDB for a command that only reads it: nothing
// is created, and taking the blob guard finishes no interrupted pull.
func (a *app) openReadOnly() error {
	home, err := store.DefaultHome()
	if err != nil {
		return err
	}
	s, err := store.OpenReadOnly(home)
	if err != nil {
		return err
	}
	a.eng = engine.New(s)
	return nil
}

// options opens PairDB read-only and resolves the flags into the state
// to export to dir.
func (f *stateFlags) options(a *app, cmd *cobra.Command, dir string) (engine.ExportOptions, error) {
	opts := engine.ExportOptions{Worktree: f.worktree, Dir: dir}
	if err := a.openReadOnly(); err != nil {
		return opts, err
	}
	if opts.Worktree == "" {
		w, _, err := a.eng.FindCheckout(".")
		if err != nil {
			return opts, fmt.Errorf("%w: name a worktree with --worktree", err)
		}
		opts.Worktree = w.ID
	}
	if cmd.Flags().Changed("at") {
		opts.Seq = &f.at
	}
	return opts, nil
}

func (a *app) worktreeExportCommand() *cobra.Command {
	var st stateFlags
	cmd := &cobra.Command{
		Use:   "export DIR [--worktree REF] [--at SEQ]",
		Short: "Write a worktree's recorded files into a new folder that isn't a checkout",
		Long: `Make the folder DIR and write into it the files of a worktree's
recorded state: the state after record SEQ, or the worktree's head (what
the last sync recorded; unsynced changes in checkouts aren't seen).

The files are what a checkout would show: plain files and symbolic
links, a conflict as its file with markers (or this side at the path),
a submodule as an empty folder. DIR is not a checkout and not a
repository: it has no .git, nothing in it is linked or prepared,
Pairtree keeps no record of it, and what changes there is never
recorded. It is made for you only (mode 0700). Remove it when you are
done.

DIR must not exist, and the folder it is made in must. It appears
complete or not at all: the files are written beside it, in
.NAME.exporting-RANDOM, which becomes DIR at the end (after a kill, only
that is left: remove it). DIR must be outside PairDB, every checkout
(whose next sync would record the files as changes) and every Git or
jj repository (which a command run in DIR would find). PairDB is only
read.

Prints the folder. To run one command on a state and remove the folder
afterwards, use pair-tree worktree exec.`,
		Args:        cobra.ExactArgs(1),
		Annotations: map[string]string{opensStore: "yes"},
		RunE: func(cmd *cobra.Command, args []string) error {
			opts, err := st.options(a, cmd, args[0])
			if err != nil {
				return err
			}
			res, err := a.eng.ExportState(cmd.Context(), opts)
			if err != nil {
				return err
			}
			defer res.Close()
			a.exportNotes(res)
			if a.json {
				return a.printJSON(res)
			}
			fmt.Fprintln(a.stdout, res.Path)
			return nil
		},
	}
	st.add(cmd)
	return cmd
}

// exportNotes says on stderr what an export holds that isn't a plain
// file.
func (a *app) exportNotes(res *engine.Exported) {
	for _, p := range res.Conflicts {
		a.diag("warning: %s is an unresolved conflict, written as a checkout shows it", p)
	}
	for _, p := range res.Submodules {
		a.diag("warning: the submodule %s is an empty folder", p)
	}
}

// execResult is what worktree exec --json prints once the command has
// ended.
type execResult struct {
	*engine.Exported
	Exit int  `json:"exit"`
	Kept bool `json:"kept,omitempty"`
}

// execGrace is how long a command told to end (pair-tree was
// interrupted or terminated) has before it and what it started are
// killed.
var execGrace = 10 * time.Second

func (a *app) worktreeExecCommand() *cobra.Command {
	var st stateFlags
	var dir string
	var keep bool
	cmd := &cobra.Command{
		Use:   "exec [--worktree REF] [--at SEQ] [--dir DIR] [--keep] -- COMMAND [ARG...]",
		Short: "Run a command on a worktree's recorded files, in a folder of its own",
		Long: `Write the files of a worktree's recorded state into a new folder, as
pair-tree worktree export does, run COMMAND there, and remove the
folder.

The state is the one after record SEQ, or the worktree's head: what the
last sync recorded. In an agent's recorded session that is every edit
made before the tool that runs this started. The checkout isn't
touched, and can go on changing while the command runs: a long test
run, say, on exactly the files a review saw.

The folder is a new one under the system's temporary folder, or DIR,
which must not exist (a fixed DIR lets build tools that key their
caches by path reuse them from one run to the next). It must be outside
PairDB, every checkout and every Git or jj repository; it is not a
repository itself, so a command that needs .git won't find one. It is
removed when the command ends, unless --keep is given (its path is then
printed on stderr), or the command put something else in its place
(that is left, with a warning). Nothing the command writes there is
recorded. A command that can't be started leaves no folder.

The command runs with the folder as its working directory, this
process's input, output and environment (without GIT_DIR and the other
variables that point Git at a repository), and PAIRTREE_EXEC_WORKTREE
and PAIRTREE_EXEC_SEQ set to the state's, in a process group of its own.
When pair-tree is interrupted or terminated, the whole group is told to
terminate, and killed ten seconds later; whatever the command left
running when it ends is killed before the folder goes.

The exit status is the command's; for a command a signal ended, 128
plus the signal's number, as a shell reports it. --json prints the
state and the exit status on stdout, after the command's own output.`,
		Args:        cobra.MinimumNArgs(1),
		Annotations: map[string]string{opensStore: "yes"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if dir == "" {
				// A name no one else has; the export makes the folder.
				dir = filepath.Join(os.TempDir(), "pair-tree-exec-"+rand.Text())
			}
			opts, err := st.options(a, cmd, dir)
			if err != nil {
				return err
			}
			res, err := a.eng.ExportState(cmd.Context(), opts)
			if err != nil {
				return err
			}
			return a.execIn(cmd, res, args, keep)
		},
	}
	st.add(cmd)
	// The command's own flags aren't pair-tree's, with or without "--".
	cmd.Flags().SetInterspersed(false)
	cmd.Flags().StringVar(&dir, "dir", "", "the folder to make and use (default: a new one under the temporary folder)")
	cmd.Flags().BoolVar(&keep, "keep", false, "leave the folder in place afterwards")
	return cmd
}

// execIn runs args in an export's folder, which this process made, and
// removes it.
func (a *app) execIn(cmd *cobra.Command, res *engine.Exported, args []string, keep bool) error {
	a.exportNotes(res)
	// The export's handle on its folder is kept until the folder is
	// dealt with: nothing made meanwhile can then be taken for it.
	defer res.Close()
	// The folder is removed only while it is still the one the export
	// made: a command may have moved or removed it and put something
	// else there.
	remove := func() {
		if !res.Is(res.Path) {
			a.diag("warning: %s is no longer the folder the files were written to: left as it is", res.Path)
		} else if err := os.RemoveAll(res.Path); err != nil {
			a.diag("warning: removing %s: %v", res.Path, err)
		}
	}
	c := exec.Command(args[0], args[1:]...)
	c.Dir = res.Path
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, a.stdout, a.stderr
	// Without the variables that point Git at a repository or an index
	// (GIT_DIR and the like): the folder is in no repository, and the
	// command must not be led to one.
	c.Env = append(gitx.Env(), "PAIRTREE_EXEC_WORKTREE="+res.Worktree, "PAIRTREE_EXEC_SEQ="+strconv.FormatInt(res.Seq, 10))
	// A process group of its own, so that the command and what it
	// starts can be signalled together; in the foreground of the
	// terminal when pair-tree is, so that it can read from it and the
	// terminal's interrupt reaches it.
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	tty := int(os.Stdin.Fd())
	foreground := false
	if fg, err := unix.IoctlGetInt(tty, unix.TIOCGPGRP); err == nil && fg == unix.Getpgrp() {
		foreground = true
		c.SysProcAttr.Foreground, c.SysProcAttr.Ctty = true, tty
	}
	// regain makes the terminal pair-tree's again. A process outside
	// the foreground group that says so is stopped unless it ignores
	// the signal for that.
	regain := func() {
		if foreground {
			signal.Ignore(unix.SIGTTOU)
			unix.IoctlSetPointerInt(tty, unix.TIOCSPGRP, unix.Getpgrp())
			signal.Reset(unix.SIGTTOU)
		}
	}
	// What copies the command's output ends with it, whatever it left
	// running.
	c.WaitDelay = time.Second
	if err := c.Start(); err != nil {
		// Nothing ran: no folder is left, kept or not. The child may
		// have taken the terminal before it failed to become the
		// command.
		regain()
		remove()
		return fmt.Errorf("running %s: %w", args[0], err)
	}
	pgid := c.Process.Pid
	// Told to end, pair-tree tells the command's group, and kills it
	// after the grace. That is over before execIn goes on: no signal
	// is sent once the command has been dealt with.
	done, stopped, grace := make(chan struct{}), make(chan struct{}), execGrace
	go func() {
		defer close(stopped)
		select {
		case <-done:
			return
		case <-cmd.Context().Done():
		}
		unix.Kill(-pgid, unix.SIGTERM)
		select {
		case <-done:
		case <-time.After(grace):
			unix.Kill(-pgid, unix.SIGKILL)
		}
	}()
	c.Wait() // the outcome is in ProcessState
	close(done)
	<-stopped
	// Nothing the command started outlives it in the folder.
	unix.Kill(-pgid, unix.SIGKILL)
	regain()
	if keep {
		a.diag("kept %s", res.Path)
	} else {
		remove()
	}
	code := c.ProcessState.ExitCode()
	if ws, ok := c.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		code = 128 + int(ws.Signal())
	}
	if a.json {
		if err := a.printJSON(execResult{Exported: res, Exit: code, Kept: keep}); err != nil {
			return err
		}
	}
	if code != 0 {
		return exitError{code}
	}
	return nil
}
