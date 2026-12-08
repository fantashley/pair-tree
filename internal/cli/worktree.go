package cli

import (
	"errors"
	"fmt"
	"os"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/fantashley/pair-tree/internal/engine"
)

func (a *app) worktreeCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "worktree",
		Short: "Create, list and attach Pairtree worktrees",
	}
	cmd.AddCommand(a.worktreeCreateCommand(), a.worktreeListCommand(),
		a.worktreeOwnerCommand(true), a.worktreeOwnerCommand(false))
	return cmd
}

func (a *app) worktreeCreateCommand() *cobra.Command {
	var fromWC bool
	cmd := &cobra.Command{
		Use:   "create [REPO] [REV]",
		Short: "Record a worktree from REV (default HEAD) of the repository at REPO (default .)",
		Long: `Record a new worktree from a Git repository's top-level folder.

Without --from-working-copy, the worktree records REV (default HEAD) from
Git's objects. A repository with no commits has no HEAD to record: use
--from-working-copy there.

With --from-working-copy, it records the folder as it is on disk: tracked
files and untracked files Git doesn't ignore, uncommitted changes included.
It can't be combined with REV. The base commit is HEAD, or none if the
repository has no commits yet.

Symbolic links are recorded as links, never followed. Submodules and
special files are not recorded.

Prints the new worktree's ID.`,
		Args: cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var opts engine.CreateOptions
			opts.FromWorkingCopy = fromWC
			if len(args) > 0 {
				opts.Repo = args[0]
			}
			if len(args) > 1 {
				opts.Rev = args[1]
				if opts.Rev == "" {
					return errors.New("empty revision")
				}
			}
			res, err := a.eng.CreateWorktree(cmd.Context(), opts)
			if err != nil {
				return err
			}
			for _, sk := range res.Skipped {
				a.diag("skipped %s (%s)", sk.Path, sk.Reason)
			}
			for _, w := range res.Warnings {
				a.diag("warning: %s", w)
			}
			from := "the working copy"
			if res.Worktree.Source == engine.SourceCommit {
				from = fmt.Sprintf("%s (%s)", short(res.Worktree.BaseCommit), res.Worktree.Rev)
			}
			proj := "project"
			if res.ProjectCreated {
				proj = "new project"
			}
			a.diag("recorded %d %s and %d %s from %s; %s %s at %s",
				res.Files, plural(res.Files, "file", "files"),
				res.Symlinks, plural(res.Symlinks, "symlink", "symlinks"),
				from, proj, res.Project.ID, res.Project.Root)
			if a.json {
				return a.printJSON(res)
			}
			_, err = fmt.Fprintln(a.stdout, res.Worktree.ID)
			return err
		},
	}
	cmd.Flags().BoolVar(&fromWC, "from-working-copy", false, "record the files on disk instead of a commit")
	return cmd
}

func (a *app) worktreeListCommand() *cobra.Command {
	var thread string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List worktrees",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if thread != "" {
				if err := engine.CheckThreadID(thread); err != nil {
					return err
				}
			}
			wts, err := a.eng.ListWorktrees(thread)
			if err != nil {
				return err
			}
			if a.json {
				if wts == nil {
					wts = []engine.Worktree{}
				}
				return a.printJSON(wts)
			}
			if len(wts) == 0 {
				return nil
			}
			tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "WORKTREE\tPROJECT\tOWNER\tBASE\tSOURCE\tREPO")
			for _, w := range wts {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", w.ID, w.Project,
					orDash(w.Owner), orDash(short(w.BaseCommit)), w.Source, w.Repo)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&thread, "thread", "", "only worktrees this thread owns")
	return cmd
}

func (a *app) worktreeOwnerCommand(attach bool) *cobra.Command {
	var thread string
	name, summary := "detach", "Leave a worktree without an owner thread"
	if attach {
		name, summary = "attach", "Make a thread the worktree's owner"
	}
	cmd := &cobra.Command{
		Use:   name + " REF --thread T",
		Short: summary,
		Long: summary + `.

A worktree has at most one owner thread. attach refuses a worktree another
thread owns: detach it first. --thread defaults to $PAIRTREE_THREAD.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if thread == "" {
				thread = os.Getenv("PAIRTREE_THREAD")
			}
			if thread == "" {
				return errors.New("--thread is required")
			}
			op := a.eng.Detach
			if attach {
				op = a.eng.Attach
			}
			w, changed, err := op(cmd.Context(), args[0], thread)
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(struct {
					Worktree *engine.Worktree `json:"worktree"`
					Changed  bool             `json:"changed"`
				}{w, changed})
			}
			switch {
			case attach && changed:
				_, err = fmt.Fprintf(a.stdout, "attached %s to %s\n", w.ID, thread)
			case attach:
				_, err = fmt.Fprintf(a.stdout, "%s is already attached to %s\n", w.ID, thread)
			case changed:
				_, err = fmt.Fprintf(a.stdout, "detached %s from %s\n", w.ID, thread)
			default:
				_, err = fmt.Fprintf(a.stdout, "%s is already detached\n", w.ID)
			}
			return err
		},
	}
	cmd.Flags().StringVar(&thread, "thread", "", "the thread (default $PAIRTREE_THREAD)")
	return cmd
}

func short(commit string) string {
	if len(commit) > 12 {
		return commit[:12]
	}
	return commit
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
