// Package cli implements the pair-tree commands. Results go to stdout and
// diagnostics to stderr; --json makes results machine-readable.
package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/store"
)

// app holds what every command shares.
type app struct {
	stdout, stderr io.Writer
	json           bool
	eng            *engine.Engine
}

// Execute runs pair-tree with args (without the program name) and returns
// the process exit code.
func Execute(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	root := NewRootCommand(stdout, stderr)
	root.SetArgs(args)
	if err := root.ExecuteContext(ctx); err != nil {
		fmt.Fprintf(stderr, "pair-tree: %v\n", err)
		return 1
	}
	return 0
}

// NewRootCommand returns the pair-tree command tree, writing results to
// stdout and diagnostics to stderr.
func NewRootCommand(stdout, stderr io.Writer) *cobra.Command {
	a := &app{stdout: stdout, stderr: stderr}
	root := &cobra.Command{
		Use:           "pair-tree",
		Short:         "Record every edit to a Git project with the conversation that caused it",
		Version:       buildVersion(),
		SilenceUsage:  true,
		SilenceErrors: true,
		// Open PairDB ($PAIRTREE_HOME) for every command that runs.
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Name() == "help" {
				return nil
			}
			s, err := store.OpenDefault()
			if err != nil {
				return err
			}
			a.eng = engine.New(s)
			return nil
		},
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetOut(stdout)
	root.SetErr(stderr)
	root.PersistentFlags().BoolVar(&a.json, "json", false, "print machine-readable JSON")
	root.AddCommand(a.worktreeCommand(), a.threadCommand(), a.syncCommand(), a.watchCommand(), a.addCommand(), a.statusCommand(), a.resolveCommand(),
		a.blameCommand(), a.gcCommand(), a.sessionCommand(), a.hookCommand())
	return root
}

// printJSON writes v to stdout as indented JSON.
func (a *app) printJSON(v any) error {
	enc := json.NewEncoder(a.stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// diag writes a diagnostic line to stderr.
func (a *app) diag(format string, args ...any) {
	fmt.Fprintf(a.stderr, format+"\n", args...)
}
