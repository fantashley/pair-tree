package cli

import (
	"fmt"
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
	return cmd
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
