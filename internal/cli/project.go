package cli

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fantashley/pair-tree/internal/engine"
)

func (a *app) projectCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "project",
		Short: "How a clone finds its project",
	}
	cmd.AddCommand(a.projectEndpointCommand())
	cmd.AddCommand(a.projectListCommand())
	cmd.AddCommand(a.projectRootCommand())
	cmd.AddCommand(a.projectJoinCommand())
	return cmd
}

func (a *app) projectListCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the projects recorded here",
		Long: `List the projects this PairDB records: each one's ID, name (its
repository, OWNER/REPO, else its root folder's name), identity and how
many worktrees it has, its root folder (pair-tree project root sets
it) and the canonical form of its URL; which of them
are one repository recorded twice (pair-tree project join joins them);
the IDs earlier joins dropped, with the project each leads to; and an
interrupted join.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			l, err := a.eng.ListProjects()
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(l)
			}
			var b strings.Builder
			for _, p := range l.Projects {
				ident := p.Identity
				if ident == "" {
					ident = "(no identity here)"
				}
				fmt.Fprintf(&b, "%s  %s  %s %s  %d worktrees\n", p.ID, printable(p.Name), p.IdentityKind, printable(ident), p.Worktrees)
				if p.Root != "" {
					fmt.Fprintf(&b, "  root: %s\n", printable(homePath(p.Root)))
				}
				if p.Canonical != "" && p.Canonical != p.Identity {
					fmt.Fprintf(&b, "  canonical: %s\n", printable(p.Canonical))
				}
				switch {
				case p.JoinedInto != "":
					fmt.Fprintf(&b, "  joined into %s, and here again: pair-tree project join %s %s\n", p.JoinedInto, p.ID, p.JoinedInto)
				case len(p.Duplicates) > 0:
					fmt.Fprintf(&b, "  the same repository as %s: pair-tree project join %s %s\n", strings.Join(p.Duplicates, ", "), p.ID, p.Duplicates[0])
				}
			}
			for _, r := range l.Redirects {
				fmt.Fprintf(&b, "%s  joined into %s\n", r.ID, r.Into)
			}
			if len(l.Joining) == 2 {
				fmt.Fprintf(&b, "an interrupted join of %s into %s: run pair-tree project join to finish it\n", l.Joining[0], l.Joining[1])
			}
			_, err = fmt.Fprint(a.stdout, b.String())
			return err
		},
	}
}

func (a *app) projectRootCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "root [DIR]",
		Short: "Show a project's root folder, or make DIR it",
		Long: `A project's root is the working copy its managed checkouts are cloned
from (pair-tree worktree mount), whose Git config gives them their
remotes. The first create or adopt of a repository records its folder;
later ones leave the root alone while it is still a working copy of the
project, and move it to their own folder once it is gone or no longer
the project's.

With no DIR it shows the root of the current folder's project, and says
if it no longer holds. With DIR it makes DIR the root of DIR's project,
recording DIR's remotes: DIR must be the top level of a working copy of
the project, not a linked worktree (its main working copy can be the
root) and not a managed checkout.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var r *engine.ProjectRootInfo
			var err error
			if len(args) == 0 {
				r, err = a.eng.ProjectRootOf(cmd.Context(), ".")
			} else if args[0] == "" {
				return errors.New("empty folder")
			} else {
				r, err = a.eng.SetProjectRoot(cmd.Context(), args[0])
			}
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(r)
			}
			var b strings.Builder
			fmt.Fprintf(&b, "project: %s (%s)\n", r.Project, printable(r.Name))
			switch {
			case r.Root == "":
				fmt.Fprintf(&b, "root: none (the next adopt or worktree create records one; pair-tree project root DIR sets it)\n")
			case r.Problem != "":
				fmt.Fprintf(&b, "root: %s\n  %s: the next adopt or worktree create moves it to its folder; pair-tree project root DIR sets it\n", printable(r.Root), printable(r.Problem))
			case r.Unchecked != "":
				fmt.Fprintf(&b, "root: %s\n  it can't be checked, so creates leave it alone: %s\n", printable(r.Root), printable(r.Unchecked))
			case r.Previous != "":
				fmt.Fprintf(&b, "root: %s (was %s)\n", printable(r.Root), printable(r.Previous))
			default:
				fmt.Fprintf(&b, "root: %s\n", printable(r.Root))
			}
			for _, rm := range r.Remotes {
				fmt.Fprintf(&b, "remote %s: %s\n", printable(rm.Name), printable(rm.URL))
			}
			_, err = fmt.Fprint(a.stdout, b.String())
			return err
		},
	}
}

func (a *app) projectJoinCommand() *cobra.Command {
	var opts engine.ProjectJoinOptions
	cmd := &cobra.Command{
		Use:   "join [A B] [--clone DIR] [--dry-run]",
		Short: "Make two projects of one repository one",
		Long: `Join two projects that are one repository recorded twice: every
worktree, commit record and commit alias of one moves under the other's
ID, and the first is gone from this PairDB. A and B are project IDs
(taken as written) or folders in clones. Which one survives is computed
from the pair, the same on every machine: the one whose ID its URL's
canonical form gives, else the one whose ID sorts first.

The two must be shown to be one repository: their stored URLs have the
same canonical form (pair-tree project list says which do), or --clone
DIR names a clone whose endpoint (pair-tree project endpoint) connects
them, as for the project an SSH host alias made before it had one.

A join refuses, changing nothing, when a restricted remote's list holds
exactly one of the two (allow both or neither first: pair-tree remote
projects), and when their automatic mappings differ or only one has one
(pair-tree remote auto). It contacts no remote: the next push publishes
the moved worktrees, and other machines run the same join.

With no arguments it finishes an interrupted join; until then nothing
else is recorded. --dry-run shows what a join would do.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 && len(args) != 2 {
				return errors.New("give two projects, or none to finish an interrupted join")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 2 {
				var err error
				if opts.A, err = a.rawProjectRef(cmd, args[0]); err != nil {
					return err
				}
				if opts.B, err = a.rawProjectRef(cmd, args[1]); err != nil {
					return err
				}
			} else if opts.DryRun || opts.Clone != "" {
				return errors.New("--dry-run and --clone go with the two projects")
			}
			if opts.Clone != "" {
				dir, err := filepath.Abs(opts.Clone)
				if err != nil {
					return err
				}
				opts.Clone = dir
			}
			res, err := a.eng.JoinProjects(cmd.Context(), opts)
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(res)
			}
			_, err = fmt.Fprint(a.stdout, joinText(res))
			return err
		},
	}
	cmd.Flags().StringVar(&opts.Clone, "clone", "", "a clone whose endpoint connects the two projects (`DIR`)")
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "show what the join would do")
	return cmd
}

// joinText says what a join did (or, a dry run, would do).
func joinText(res *engine.ProjectJoin) string {
	var b strings.Builder
	verb := "joined"
	switch {
	case res.DryRun:
		verb = "would join"
	case res.Resumed:
		verb = "finished joining"
	}
	fmt.Fprintf(&b, "%s %s into %s (%s)\n", verb, res.Dropped, res.Survivor, joinEvidence(res.Evidence))
	fmt.Fprintf(&b, "worktrees moved: %d\n", len(res.Worktrees))
	if res.AliasBatches+res.AliasSkipped > 0 {
		fmt.Fprintf(&b, "commit alias batches: %d appended, %d already there\n", res.AliasBatches, res.AliasSkipped)
	}
	for _, o := range res.Overlaps {
		what := "its alias from " + res.Dropped + " holds"
		if o.Kind == engine.KindUnalias {
			what = "its alias is removed, as " + res.Dropped + " says"
		}
		fmt.Fprintf(&b, "commit %s is named by both logs: %s\n", o.To, what)
	}
	if res.Records > 0 {
		fmt.Fprintf(&b, "adopt and workspace records rewritten: %d\n", res.Records)
	}
	for _, r := range res.Remotes {
		fmt.Fprintf(&b, "remote %s: takes %s (was %s)\n", r.Name, strings.Join(r.After, ", "), strings.Join(r.Before, ", "))
	}
	if res.Auto != nil {
		fmt.Fprintf(&b, "automatic push and pull with remote %s: set up anew for %s\n", res.Auto.Remote, res.Survivor)
	}
	return b.String()
}

func joinEvidence(e string) string {
	switch e {
	case "canonical":
		return "their URLs have the same canonical form"
	case "clone":
		return "the clone's endpoint connects them"
	case "redirect":
		return "joined before"
	case "remote":
		return "the remote joined them"
	}
	return e
}

func (a *app) projectEndpointCommand() *cobra.Command {
	var opts engine.EndpointOptions
	cmd := &cobra.Command{
		Use:   "endpoint [DIR] [--ssh | --url URL | --remove]",
		Short: "Show or set the URL a clone's remote stands for on this machine",
		Long: `A clone finds its project by its remote URL's canonical form, so
git@github.com:o/r, https://github.com/o/r and ssh://git@github.com/o/r
are one project. An SSH host alias (github-personal:o/r, set up in
~/.ssh/config) isn't resolved by itself: an endpoint says what the
clone's URL stands for on this machine.

  --ssh       resolve the clone's URL with ssh -G (Git's effective fetch
              URL; refused if Git wouldn't run plain ssh, or the result
              has no canonical form)
  --url URL   take the URL given
  --remove    forget the endpoint

With none, it prints the clone's identity, its canonical form, any
endpoint and the project the folder finds. The endpoint is kept on this
machine only, and ignored once the clone's URL changes. Set it before
the clone is first adopted: an existing checkout keeps its worktree's
project.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := dirArg(args)
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("url") && opts.URL == "" {
				return errors.New("--url is empty: give the URL, or --remove to forget the endpoint")
			}
			var l *engine.ProjectLookup
			if opts.SSH || opts.URL != "" || opts.Remove {
				l, err = a.eng.SetProjectEndpoint(cmd.Context(), dir, opts)
			} else {
				l, err = a.eng.ProjectEndpoint(cmd.Context(), dir)
			}
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(l)
			}
			var b strings.Builder
			fmt.Fprintf(&b, "folder: %s\nidentity: %s %s\n", l.Root, l.Kind, l.Identity)
			if l.Canonical != "" {
				fmt.Fprintf(&b, "canonical: %s\n", l.Canonical)
			}
			switch {
			case l.Endpoint != nil:
				fmt.Fprintf(&b, "endpoint: %s (%s)\n", l.Endpoint.URL, l.Endpoint.Via)
			case l.StaleEndpoint != nil:
				fmt.Fprintf(&b, "endpoint: %s, made for %s, which isn't the clone's URL now: ignored\n", l.StaleEndpoint.URL, l.StaleEndpoint.Origin)
			}
			switch {
			case len(l.Ambiguous) > 0:
				fmt.Fprintf(&b, "project: ambiguous (%s): choose with --project\n", strings.Join(l.Ambiguous, ", "))
			case l.New:
				fmt.Fprintf(&b, "project: %s (new)\n", l.Project)
			default:
				fmt.Fprintf(&b, "project: %s\n", l.Project)
			}
			if others := otherCandidates(l); len(others) > 0 {
				fmt.Fprintf(&b, "also this repository: %s\n", strings.Join(others, ", "))
			}
			_, err = fmt.Fprint(a.stdout, b.String())
			return err
		},
	}
	cmd.Flags().BoolVar(&opts.SSH, "ssh", false, "resolve the clone's SSH URL with ssh -G")
	cmd.Flags().StringVar(&opts.URL, "url", "", "the URL the clone's remote stands for")
	cmd.Flags().BoolVar(&opts.Remove, "remove", false, "forget the endpoint")
	cmd.MarkFlagsMutuallyExclusive("ssh", "url", "remove")
	return cmd
}

func otherCandidates(l *engine.ProjectLookup) []string {
	var out []string
	for _, c := range l.Candidates {
		if c != l.Project {
			out = append(out, c)
		}
	}
	return out
}
