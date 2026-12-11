package cli

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/store"
)

// newEngine opens the engine on s, able to start the automatic push and
// pull worker.
func newEngine(s *store.Store) *engine.Engine {
	e := engine.New(s)
	root := s.Root()
	e.StartAuto = func() error { return spawnAuto(root) }
	return e
}

// spawnAuto starts `pair-tree remote auto-run` on the PairDB at root,
// detached: its own session, no standard input, output or error, nothing
// waiting for it but a goroutine that reaps it if this process lives
// longer (watch). Tests replace it.
var spawnAuto = func(root string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "remote", "auto-run")
	cmd.Env = append(os.Environ(), "PAIRTREE_HOME="+root)
	cmd.Dir = root
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

func (a *app) remoteAutoCommand() *cobra.Command {
	var opts engine.AutoOptions
	var project string
	cmd := &cobra.Command{
		Use:   "auto [NAME] [--project[=REF]] [--git-remote R]... [--push] [--pull] [--pull-all] | --off",
		Short: "Push and pull a project's history when its code is pushed and fetched",
		Long: `Set up this machine to push a project's history to the PairDB remote NAME
(the only remote if there is one) when the project's code is pushed, and
to pull from it when the code is fetched. It is off until set up, and
only on this machine: nothing is committed.

--project is the project (a project ID, or a folder in a clone of it;
default: the project of the current folder). --push pushes after a code
push, --pull pulls after a fetch; give either or both. --git-remote
names the Git remotes to watch (default: all). --pull-all lets an
automatic pull bring in other projects' history too (by default it skips
a pull that would). --off turns it off. With none of --push, --pull and
--off, it shows the project's setting.

What an automatic push publishes is what pair-tree remote push
--project publishes: the project's whole recorded history, its
conversations and uncommitted edits included.

Pairtree notices on sync (pair-tree sync, watch, and the agent hooks)
that the repository's remote-tracking refs moved, and tells a push from
a fetch by Git's reflog and jj's operation log. The transfer runs in the
background; a failure is a warning, never a failed command, and pair-tree
status shows how the last ones went.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 && strings.HasPrefix(args[0], "proj_") {
				if _, err := a.eng.Remote(args[0]); err != nil {
					return fmt.Errorf("a project ID goes after an equals sign: --project=%s", args[0])
				}
			}
			ref := project
			if ref == "" {
				ref = "."
			}
			id, err := a.projectRef(cmd, ref)
			if err != nil {
				return err
			}
			opts.Project = id
			if !opts.Push && !opts.Pull && !opts.Off {
				if len(args) > 0 || opts.PullAll || len(opts.GitRemotes) > 0 {
					return fmt.Errorf("give --push, --pull or both (or --off)")
				}
				return a.showAuto(cmd, id)
			}
			if opts.Off && (opts.Push || opts.Pull || opts.PullAll || len(opts.GitRemotes) > 0 || len(args) > 0) {
				return fmt.Errorf("--off takes no remote and no other switch")
			}
			if !opts.Off {
				if opts.Remote, err = a.eng.RemoteName(optName(args)); err != nil {
					return err
				}
				if cwd, err := os.Getwd(); err == nil {
					if pid, err := a.eng.ProjectOfFolder(cmd.Context(), cwd); err == nil && pid == id {
						opts.Dir = cwd
					}
				}
			}
			m, err := a.eng.AutoConfigure(cmd.Context(), opts)
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(m)
			}
			if m == nil {
				fmt.Fprintf(a.stdout, "automatic push and pull of %s is off\n", id)
				return nil
			}
			fmt.Fprintf(a.stdout, "%s: %s\n", id, describeMapping(m))
			if m.Push {
				fmt.Fprintf(a.stdout, "a push publishes the project's whole recorded history to %s, its conversations and uncommitted edits included\n", m.Remote)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "the project (`REF`: an ID or a folder; default: the current folder's)")
	cmd.Flags().Lookup("project").NoOptDefVal = "."
	cmd.Flags().StringArrayVar(&opts.GitRemotes, "git-remote", nil, "a Git remote whose refs to watch (default: all)")
	cmd.Flags().BoolVar(&opts.Push, "push", false, "push the project's history after its code is pushed")
	cmd.Flags().BoolVar(&opts.Pull, "pull", false, "pull after the code is fetched")
	cmd.Flags().BoolVar(&opts.PullAll, "pull-all", false, "let automatic pulls bring in other projects' history too")
	cmd.Flags().BoolVar(&opts.Off, "off", false, "turn automatic push and pull off for the project")
	return cmd
}

func (a *app) showAuto(cmd *cobra.Command, project string) error {
	st, err := a.eng.ProjectAutoStatus(cmd.Context(), project)
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(st)
	}
	var b strings.Builder
	if st == nil {
		fmt.Fprintf(&b, "automatic push and pull of %s is off\n", project)
	} else {
		writeAutoStatus(&b, st)
	}
	_, err = fmt.Fprint(a.stdout, b.String())
	return err
}

func (a *app) remoteAutoRunCommand() *cobra.Command {
	return &cobra.Command{
		Use:    "auto-run",
		Short:  "Run the automatic push and pull worker (started by Pairtree itself)",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.eng.AutoRun(cmd.Context())
		},
	}
}

func describeMapping(m *engine.AutoMapping) string {
	var dirs []string
	if m.Push {
		dirs = append(dirs, "push")
	}
	if m.Pull {
		pull := "pull"
		if m.PullAll {
			pull += " (all projects)"
		}
		dirs = append(dirs, pull)
	}
	watch := "every Git remote"
	if len(m.GitRemotes) > 0 {
		watch = "Git " + plural(len(m.GitRemotes), "remote ", "remotes ") + strings.Join(m.GitRemotes, ", ")
	}
	return fmt.Sprintf("automatic %s with remote %s, watching %s", strings.Join(dirs, " and "), m.Remote, watch)
}

// writeAutoStatus writes a project's automatic push and pull.
func writeAutoStatus(b *strings.Builder, st *engine.AutoStatus) {
	fmt.Fprintf(b, "%s\n", describeMapping(st.Mapping))
	if st.Disabled != "" {
		fmt.Fprintf(b, "  doing nothing: %s\n", st.Disabled)
	}
	if st.Running {
		fmt.Fprintf(b, "  the worker is running\n")
	}
	if t := st.Trigger; t != nil {
		fmt.Fprintf(b, "  last trigger: a %s moved %s (%s)\n", map[string]string{engine.DirPush: "push", engine.DirPull: "fetch"}[t.Direction], t.Ref, ago(t.Time))
	}
	for _, r := range []struct {
		dir string
		req *engine.AutoRequest
	}{{"push", st.Push}, {"pull", st.Pull}} {
		if r.req == nil {
			continue
		}
		switch {
		case r.req.Claimed != nil:
			fmt.Fprintf(b, "  %s: running\n", r.dir)
		case r.req.Polls > 0:
			fmt.Fprintf(b, "  %s: pulling again %s, for the other machine's history (until %s)\n", r.dir, until(r.req.Next), r.req.Until.Local().Format(time.Kitchen))
		default:
			fmt.Fprintf(b, "  %s: pending, %s\n", r.dir, until(r.req.Next))
		}
	}
	if st.Inspecting > 0 {
		fmt.Fprintf(b, "  refs moved: the worker looks at them next\n")
	}
	for _, l := range []struct {
		dir  string
		last *engine.AutoOutcome
	}{{"push", st.LastPush}, {"pull", st.LastPull}} {
		o := l.last
		if o == nil {
			continue
		}
		fmt.Fprintf(b, "  last %s: %s %s", l.dir, o.Outcome, ago(o.Time))
		if o.Gen > 0 {
			fmt.Fprintf(b, ", generation %d", o.Gen)
		}
		if o.Held > 0 {
			fmt.Fprintf(b, ", PairDB held %s", o.Held.Round(time.Millisecond))
		}
		if o.Message != "" {
			fmt.Fprintf(b, ": %s", o.Message)
		}
		if len(o.LeftOut) > 0 {
			fmt.Fprintf(b, "; left out, needing history deleted on the remote: %s", strings.Join(o.LeftOut, ", "))
		}
		fmt.Fprintln(b)
	}
	for _, g := range st.Gaps {
		fmt.Fprintf(b, "  not acted on: %s moved %s, and %s\n", g.Ref, ago(g.Time), g.Why)
	}
}

func ago(t time.Time) string {
	d := time.Since(t).Round(time.Second)
	if d < time.Second {
		return "just now"
	}
	return d.String() + " ago"
}

func until(t time.Time) string {
	d := time.Until(t).Round(time.Second)
	if d <= 0 {
		return "at the next sync"
	}
	return "in " + d.String() + " (at the next sync then)"
}
