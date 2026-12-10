package cli

import (
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fantashley/pair-tree/internal/engine"
)

func (a *app) commitCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "commit",
		Short: "Say how Git commits relate to recorded ones",
		Args:  cobra.NoArgs,
	}
	cmd.AddCommand(a.commitAliasCommand())
	return cmd
}

func (a *app) commitAliasCommand() *cobra.Command {
	var opts engine.CommitAliasOptions
	cmd := &cobra.Command{
		Use:   "alias --from RANGE --to REV",
		Short: "Say that a commit rewrites recorded commits, for blame --revision",
		Long: `Say that commit REV rewrites the commits of RANGE (A^..A, or A alone for
A^..A; a linear range), as a cherry-pick, squash or rebase does, so that
blame --revision credits REV's lines to the edits that wrote them.

Use it for what blame can't infer by itself: an edited cherry-pick, or a
commit whose source commits will be pruned. RANGE's change (from its base
to its tip) and REV's are paired change by change; each line REV added in
a paired change is traced, through git blame at RANGE's tip, to the
recorded commit and edit that wrote it, and the alias keeps those lines.
Lines REV changed itself stay git-only. The commits must be in the
repository of the current folder (any folder of the project) when the
alias is made; after that it doesn't need them.

A commit has one alias: a new one replaces it. "commit alias list" shows
them, "commit alias remove --to REV" removes one.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.From == "" || opts.To == "" {
				return fmt.Errorf("commit alias needs --from RANGE and --to REV")
			}
			res, err := a.eng.AddCommitAlias(cmd.Context(), ".", opts)
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(res)
			}
			verb := "aliased"
			if res.Replaced {
				verb = "re-aliased"
			}
			fmt.Fprintf(a.stdout, "%s %s to %s: %d of %d %s lead to recorded edits\n", verb, shortID(res.Alias.To),
				aliasRange(res.Alias), res.Resolved, res.Lines, plural(res.Lines, "matched line", "matched lines"))
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.From, "from", "", "the commits rewritten: A^..A, or A")
	cmd.Flags().StringVar(&opts.To, "to", "", "the commit that rewrites them")
	cmd.Flags().StringVar(&opts.Author, "author", "", "who says so (default: Git's user.name)")
	cmd.AddCommand(a.commitAliasListCommand(), a.commitAliasRemoveCommand())
	return cmd
}

// aliasRange describes an alias's source commits as a range.
func aliasRange(al engine.CommitAlias) string {
	if len(al.From) == 0 {
		return "?"
	}
	return shortID(al.Base) + ".." + shortID(al.From[len(al.From)-1])
}

func (a *app) commitAliasListCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the project's commit aliases",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			list, err := a.eng.CommitAliases(cmd.Context(), ".")
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(list)
			}
			for _, s := range list {
				var paths []string
				for p := range s.Alias.Paths {
					paths = append(paths, p)
				}
				line := fmt.Sprintf("%s  %s  %d %s", shortID(s.Alias.To), aliasRange(s.Alias), s.Lines, plural(s.Lines, "line", "lines"))
				if s.Unresolved > 0 {
					line += fmt.Sprintf(" (%d no longer resolve)", s.Unresolved)
				}
				if s.Alias.Author != "" {
					line += "  by " + s.Alias.Author
				}
				fmt.Fprintln(a.stdout, line+"  "+strings.Join(slices.Sorted(slices.Values(paths)), " "))
			}
			return nil
		},
	}
}

func (a *app) commitAliasRemoveCommand() *cobra.Command {
	var to string
	cmd := &cobra.Command{
		Use:   "remove --to REV",
		Short: "Remove a commit's alias",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if to == "" {
				return fmt.Errorf("commit alias remove needs --to REV")
			}
			removed, err := a.eng.RemoveCommitAlias(cmd.Context(), ".", to)
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(removed)
			}
			fmt.Fprintf(a.stdout, "removed the alias of %s\n", shortID(removed.To))
			return nil
		},
	}
	cmd.Flags().StringVar(&to, "to", "", "the aliased commit (a revision, or its id)")
	return cmd
}
