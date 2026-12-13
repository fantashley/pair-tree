package cli

import (
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/fantashley/pair-tree/internal/engine"
)

func (a *app) worktreeCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "worktree",
		Short: "Create, mount, list, attach, diff, merge and export Pairtree worktrees",
	}
	cmd.AddCommand(a.worktreeCreateCommand(), a.worktreeMountCommand(), a.worktreeListCommand(),
		a.worktreeOwnerCommand(true), a.worktreeOwnerCommand(false), a.worktreeDiffCommand(), a.worktreeMergeCommand(),
		a.worktreeExportCommand(), a.worktreeExecCommand())
	return cmd
}

func (a *app) worktreeCreateCommand() *cobra.Command {
	var fromWC bool
	var project string
	cmd := &cobra.Command{
		Use:   "create [REPO] [REV] [--project ID]",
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

The repository's project is found by its remote URL's canonical form;
where several local projects are the repository, --project ID chooses
one (see pair-tree project endpoint).

Prints the new worktree's ID.`,
		Args: cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var opts engine.CreateOptions
			opts.FromWorkingCopy, opts.Project = fromWC, project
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
	cmd.Flags().StringVar(&project, "project", "", "the project to record into, where several are the repository")
	return cmd
}

func (a *app) worktreeMountCommand() *cobra.Command {
	var existing bool
	cmd := &cobra.Command{
		Use:   "mount REF [DIR] [--existing-checkout]",
		Short: "Materialize a worktree as a checkout, or adopt DIR as one",
		Long: `Make a checkout of the worktree REF: real files that Pairtree keeps in
sync with the worktree.

Without --existing-checkout, DIR (default
<project>/.pairtree/worktrees/<worktree ID>, or <checkout ID> if that is
taken) must be new or empty. It becomes a Git clone of the project folder
with the project's remotes under their names, plus a remote named local
for the project folder. HEAD is detached at the worktree's base commit and
the files are exactly the worktree's. Pairtree's generated folders
(.pairtree/worktrees/, staging/, displaced/, rescued/ and conflicts/) are
added to .git/info/exclude in the project and the checkout. The ignored files
listed in the project's .pairtree/linked (else .agents/linked) are
symlinked to the project's copies. Then the project's .pairtree/prepare
(else .agents/prepare) runs in the checkout; if it fails, the checkout
still exists, and the command fails.

With --existing-checkout, DIR must be the top level of a Git repository of
the same project. Nothing in it is written: whatever differs from the
worktree becomes a local change on the first sync.

Prints the checkout's folder.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts := engine.MountOptions{Worktree: args[0], Existing: existing, Output: a.stderr}
			if len(args) > 1 {
				if args[1] == "" {
					return errors.New("empty folder")
				}
				opts.Dir = args[1]
			}
			res, err := a.eng.Mount(cmd.Context(), opts)
			if res == nil {
				return err
			}
			for _, w := range res.Warnings {
				a.diag("warning: %s", w)
			}
			if res.Kind == engine.CheckoutAdopted {
				a.diag("adopted %s as checkout %s of %s; what differs from the worktree becomes a local change on the first sync",
					res.Path, res.ID, res.Worktree)
			} else {
				cloned := ""
				if res.Cloned > 0 {
					cloned = fmt.Sprintf(" (%d cloned)", res.Cloned)
				}
				a.diag("mounted %s at %s as checkout %s: %d %s%s and %d %s",
					res.Worktree, res.Path, res.ID,
					res.Files, plural(res.Files, "file", "files"), cloned,
					res.Symlinks, plural(res.Symlinks, "symlink", "symlinks"))
			}
			for _, p := range res.Linked {
				a.diag("linked %s", p)
			}
			if len(res.Conflicts) > 0 {
				a.diag("the worktree has unresolved conflicts, written as conflicts are (pair-tree status lists them): %s", strings.Join(res.Conflicts, ", "))
			}
			if res.Prepare != "" && err == nil {
				a.diag("ran %s", res.Prepare)
			}
			if a.json {
				if perr := a.printJSON(res); perr != nil {
					return perr
				}
			} else if _, perr := fmt.Fprintln(a.stdout, res.Path); perr != nil {
				return perr
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&existing, "existing-checkout", false, "adopt DIR as it is, without writing to it")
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
			fmt.Fprintln(tw, "WORKTREE\tPROJECT\tOWNER\tBASE\tSOURCE\tREPO\tCHECKOUTS")
			for _, w := range wts {
				var paths []string
				for _, c := range w.Checkouts {
					paths = append(paths, c.Path)
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", w.ID, w.Project,
					orDash(w.Owner), orDash(short(w.BaseCommit)), w.Source, w.Repo,
					orDash(strings.Join(paths, ", ")))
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
thread owns: detach it first. The thread must exist, and a thread with an
unfinished revert refuses both. The thread's log records the attach or
detach. --thread defaults to $PAIRTREE_THREAD, else to the owner thread of
the checkout that contains the current folder.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			thread, err := a.threadFor(thread, "--thread is required: pass it")
			if err != nil {
				return err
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
