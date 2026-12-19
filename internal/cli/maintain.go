package cli

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/fantashley/pair-tree/internal/engine"
)

func (a *app) remoteMaintainCommand() *cobra.Command {
	var opts engine.MaintainOptions
	cmd := &cobra.Command{
		Use:   "maintain NAME [--gc] [--compact] [--every DUR] [--grace DUR] | NAME --off",
		Short: "Run remote gc and compaction automatically, or show whether they are",
		Long: `Turn on, for the remote NAME on this machine, the automatic running of
pair-tree remote gc (--gc), pair-tree remote compact (--compact) or
both, by the worker that does automatic push and pull. It is off unless
turned on here, for each remote name: a project's automatic push and
pull says nothing about collecting a whole remote. With no flags it
shows the setting, whether it is being run, and how the last runs went.

Each operation runs once when it is turned on, then every --every (7
days by default, at least 24h), with --grace (24h, the least an
automatic run keeps; run gc or compact by hand for less). The worker
starts at a sync, a watch or an agent's hook, and does maintenance only
when no push or pull is due.

Turning it on again replaces the setting and starts its schedule over;
--off removes it. The setting holds what the remote is now (its
location, endpoint and billing project): after any of those change it
does nothing until it is turned on again. It is refused for a remote
this machine restricts to some projects.

An automatic run never does what a person must decide: it doesn't
finish an interrupted push or pull (it waits for a manual one to), and
it never makes a remote's first compaction, which makes older versions
of pair-tree refuse the remote (run pair-tree remote compact NAME once,
by hand). A failure is reported once, as a warning at the next sync.

On Google Cloud Storage both need permission to delete objects, which
push and pull don't: turn maintenance on for a second remote name of
the same bucket whose --credentials carry it. See docs/DESIGN.md,
"Automatic maintenance".`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := a.eng.RemoteName(args[0])
			if err != nil {
				return err
			}
			set := opts.GC || opts.Compact || opts.Off || cmd.Flags().Changed("every") || cmd.Flags().Changed("grace")
			if opts.Off && (opts.GC || opts.Compact || cmd.Flags().Changed("every") || cmd.Flags().Changed("grace")) {
				return errors.New("--off takes no other flag")
			}
			// The engine takes 0 as unset; given, it is below the least.
			if cmd.Flags().Changed("every") && opts.Every < engine.MinMaintainEvery {
				return fmt.Errorf("--every: automatic maintenance runs at most every %s", strings.TrimSuffix(engine.MinMaintainEvery.String(), "0m0s"))
			}
			if cmd.Flags().Changed("grace") && opts.Grace < engine.MinMaintainGrace {
				return fmt.Errorf("--grace: automatic maintenance keeps a grace of at least %s: run pair-tree remote gc or compact by hand for less", strings.TrimSuffix(engine.MinMaintainGrace.String(), "0m0s"))
			}
			if set {
				m, err := a.eng.RemoteMaintain(cmd.Context(), name, opts)
				if err != nil {
					return a.remoteError(err)
				}
				if m == nil {
					if a.json {
						return a.printJSON(map[string]any{"remote": name, "setting": nil})
					}
					fmt.Fprintf(a.stdout, "automatic maintenance of %s is off\n", name)
					return nil
				}
				if !a.json && m.GC {
					a.diag("an automatic gc retires what it removes with a generation every machine using %s must be able to read (any pair-tree that has remote gc)", name)
				}
			}
			st, err := a.eng.RemoteMaintenanceStatus(name)
			if err != nil {
				return a.remoteError(err)
			}
			if a.json {
				if st == nil {
					return a.printJSON(map[string]any{"remote": name, "setting": nil})
				}
				return a.printJSON(st)
			}
			if st == nil {
				fmt.Fprintf(a.stdout, "automatic maintenance of %s is off (pair-tree remote maintain %s --gc --compact turns it on)\n", name, name)
				return nil
			}
			var b strings.Builder
			writeMaintenance(&b, st)
			_, err = fmt.Fprint(a.stdout, b.String())
			return err
		},
	}
	cmd.Flags().BoolVar(&opts.GC, "gc", false, "run remote gc automatically")
	cmd.Flags().BoolVar(&opts.Compact, "compact", false, "run remote compact automatically (once the remote has been compacted by hand)")
	cmd.Flags().DurationVar(&opts.Every, "every", engine.DefaultMaintainEvery, "the time between two runs of an operation (at least 24h)")
	cmd.Flags().DurationVar(&opts.Grace, "grace", engine.DefaultMaintainGrace, "the grace each run keeps (at least 24h)")
	cmd.Flags().BoolVar(&opts.Off, "off", false, "turn automatic maintenance of the remote off")
	return cmd
}

// writeMaintenance writes a remote's automatic maintenance, as remote
// maintain and remote status show it.
func writeMaintenance(b *strings.Builder, st *engine.MaintenanceStatus) {
	m := st.Setting
	var ops []string
	if m.GC {
		ops = append(ops, "gc")
	}
	if m.Compact {
		ops = append(ops, "compaction")
	}
	fmt.Fprintf(b, "automatic %s of %s every %s, with a grace of %s\n", strings.Join(ops, " and "), m.Remote, span(m.Every), span(m.Grace))
	if st.Disabled != "" {
		fmt.Fprintf(b, "  doing nothing: %s\n", st.Disabled)
	}
	for _, o := range []struct {
		what string
		on   bool
		run  *engine.MaintenanceRun
	}{{"gc", m.GC, st.GC}, {"compaction", m.Compact, st.Compact}} {
		switch {
		case !o.on:
		case o.run == nil:
			if st.Disabled == "" {
				fmt.Fprintf(b, "  %s: not run yet, due at the next sync\n", o.what)
			}
		default:
			if l := o.run.Last; l != nil {
				fmt.Fprintf(b, "  last %s: %s %s", o.what, l.Outcome, ago(l.Time))
				if l.Gen > 0 {
					fmt.Fprintf(b, ", generation %d", l.Gen)
				}
				if l.Outcome == engine.AutoOK {
					if o.what == "gc" {
						fmt.Fprintf(b, ", retired %d, removed %d, kept %d for their grace", l.Retired, l.Deleted, l.Kept)
					} else if l.Checkpoint > 0 {
						fmt.Fprintf(b, ", checkpoint %d, removed %d", l.Checkpoint, l.Deleted)
					}
				}
				if l.Message != "" {
					fmt.Fprintf(b, ": %s", l.Message)
				}
				fmt.Fprintln(b)
			}
			if st.Disabled == "" {
				fmt.Fprintf(b, "  next %s: %s\n", o.what, until(o.run.Next))
			}
		}
	}
}

// span prints a duration of whole days as days.
func span(d time.Duration) string {
	if d >= 48*time.Hour && d%(24*time.Hour) == 0 {
		return fmt.Sprintf("%d days", d/(24*time.Hour))
	}
	return d.String()
}
