package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/fantashley/pair-tree/internal/engine"
)

func (a *app) workspaceCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "workspace",
		Short: "Give a parallel agent session a recorded folder of its own",
		Long: `A thread records one live agent session at a time, so a second agent
started in the same folder isn't recorded. A workspace is a folder of its
own: another working copy of the repository (a jj workspace in a
colocated jj repository, else a Git worktree) beside the main one,
adopted as a checkout, so the first agent session started there is
recorded in a thread of its own.`,
	}
	cmd.AddCommand(a.workspaceAddCommand(), a.workspaceRemoveCommand())
	return cmd
}

func (a *app) workspaceAddCommand() *cobra.Command {
	var opts engine.WorkspaceAddOptions
	cmd := &cobra.Command{
		Use:   "add [NAME] [--dir DIR] [--revision REV] [--git] [--fork]",
		Short: "Make a workspace of the repository here and adopt it",
		Long: `Make a workspace of the repository around the current folder and adopt
it as a checkout. It prints the new folder's path on stdout and nothing
else, so this starts an agent there:

    cd "$(pair-tree workspace add)" && claude

The folder is <parent>/<repo>-NAME beside the repository's main working
copy (NAME defaults to the lowest free number from 2), or --dir DIR. It
starts at the parent of jj's working-copy commit (@-), or Git's HEAD, or
--revision REV; uncommitted changes stay where they are. A colocated jj
repository gets a jj workspace (jj 0.46 or later); --git makes a Git
worktree instead, where jj doesn't work.

With --fork, the new folder's worktree belongs to a fork of the thread
of the checkout here: a new thread with a copy of its conversation. The
first agent session started in the folder continues that thread, and is
given the conversation as context. Uncommitted changes here still stay
here: a message at the end of the fork's conversation lists them.

    cd "$(pair-tree workspace add --fork)" && claude

An add that was interrupted is finished by running the same command
again; pair-tree workspace remove --force DIR cancels it.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				opts.Name = args[0]
			}
			if !a.json {
				opts.OnPath = func(p string) { a.diag("making workspace %s", p) }
			}
			res, err := a.eng.WorkspaceAdd(cmd.Context(), opts)
			if err != nil {
				return err
			}
			for _, w := range res.Warnings {
				a.diag("warning: %s", w)
			}
			if a.json {
				return a.printJSON(res)
			}
			what := "added"
			if res.Resumed {
				what = "finished adding"
			}
			a.diag("%s %s workspace %q at %s: checkout %s of worktree %s.", what, res.VCS, res.Name, shortID(res.Base), res.Checkout, res.Worktree)
			if res.ForkedFrom != nil {
				a.diag("Its worktree belongs to thread %s, a fork of thread %s at #%d: the first agent session started there continues it, with its conversation.",
					res.Thread, res.ForkedFrom.Thread, res.ForkedFrom.Event)
			}
			ref := res.Path
			if cwd, err := os.Getwd(); err == nil {
				if p, err := a.eng.ResolveWorkspace(cmd.Context(), res.Name, cwd); err == nil && p == res.Path {
					ref = res.Name
				}
			}
			a.diag("Start the agent in it; when it is done, `pair-tree workspace remove %s` (from another folder) removes it, keeping what was recorded.", ref)
			_, err = fmt.Fprintln(a.stdout, res.Path)
			return err
		},
	}
	cmd.Flags().StringVar(&opts.Target, "dir", "", "the new folder (default: <parent>/<repo>-NAME beside the main working copy)")
	cmd.Flags().StringVar(&opts.Revision, "revision", "", "the commit to start at (default: @- in jj, else HEAD)")
	cmd.Flags().BoolVar(&opts.Git, "git", false, "make a Git worktree, even in a jj repository")
	cmd.Flags().BoolVar(&opts.Fork, "fork", false, "make the folder's worktree a fork's: a new thread copying this checkout's thread's conversation")
	return cmd
}

func (a *app) workspaceRemoveCommand() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "remove NAME|DIR [--force]",
		Short: "Remove a workspace, keeping what was recorded",
		Long: `Remove a workspace (by the NAME workspace add gave it, or its folder):
unregister its checkout, have jj or Git forget it, and delete the folder.
The worktree, its thread and their history stay.

It refuses while an agent session or a tool is live there, or a revert,
delete or sync is unfinished; and, unless --force, while it has changes
Pairtree hasn't synced (pair-tree sync DIR records them), unresolved
conflicts, changes jj or Git hasn't committed, or files Git ignores.
With --force, stderr names what was dropped. Run it from another folder.
A remove that was interrupted is finished by running it again.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cwd, err := os.Getwd()
			if err != nil {
				return err
			}
			path, err := a.eng.ResolveWorkspace(cmd.Context(), args[0], cwd)
			if err != nil {
				return err
			}
			res, err := a.eng.WorkspaceRemove(cmd.Context(), path, engine.WorkspaceRemoveOptions{Force: force, Cwd: cwd})
			if err != nil {
				return err
			}
			for _, d := range res.Dropped {
				a.diag("dropped: %s", d)
			}
			for _, w := range res.Warnings {
				a.diag("warning: %s", w)
			}
			if a.json {
				return a.printJSON(res)
			}
			msg := fmt.Sprintf("removed %s", res.Path)
			if res.Worktree != "" {
				msg += fmt.Sprintf("; worktree %s keeps its history", res.Worktree)
				if res.Thread != "" {
					msg += fmt.Sprintf(" (thread %s)", res.Thread)
				}
			}
			_, err = fmt.Fprintln(a.stdout, msg)
			return err
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "remove despite unsynced or uncommitted work, conflicts and ignored files")
	return cmd
}

func shortID(c string) string {
	if len(c) > 12 {
		return c[:12]
	}
	return c
}
