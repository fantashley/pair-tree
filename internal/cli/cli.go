// Package cli implements the pair-tree commands. Results go to stdout and
// diagnostics to stderr; --json makes results machine-readable.
package cli

import (
	"context"
	"encoding/json"
	"errors"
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
	err := root.ExecuteContext(ctx)
	if err == nil {
		return 0
	}
	var ex exitError
	if errors.As(err, &ex) {
		// A command pair-tree ran failed, and said why itself.
		return ex.code
	}
	var q quietError
	if !errors.As(err, &q) {
		fmt.Fprintf(stderr, "pair-tree: %v\n", err)
	}
	if errors.Is(err, engine.ErrNotCheckout) {
		return ExitNotCheckout
	}
	return ExitFailure
}

// Exit codes. Every failure exits ExitFailure, conflicts a command made
// included, except a folder that isn't in a checkout (or, for adopt
// --check, isn't one), which exits ExitNotCheckout, so scripts needn't
// match the message.
const (
	ExitFailure     = 1
	ExitNotCheckout = 3
)

// quietError is a failure the command has already reported: Execute
// prints nothing more, and exits with err's code.
type quietError struct{ err error }

func (q quietError) Error() string { return q.err.Error() }
func (q quietError) Unwrap() error { return q.err }

// opensStore is the annotation of a command that opens PairDB itself,
// instead of the root opening (and creating) it before it runs.
const opensStore = "opens-store"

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
			if cmd.Name() == "help" || cmd.Annotations[opensStore] != "" {
				return nil
			}
			return a.openDefault()
		},
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetOut(stdout)
	root.SetErr(stderr)
	root.PersistentFlags().BoolVar(&a.json, "json", false, "print machine-readable JSON")
	root.AddCommand(a.adoptCommand(), a.projectCommand(), a.worktreeCommand(), a.threadCommand(), a.syncCommand(), a.watchCommand(), a.addCommand(), a.statusCommand(), a.resolveCommand(),
		a.blameCommand(), a.commitCommand(), a.serveCommand(), a.gcCommand(), a.remoteCommand(), a.sessionCommand(), a.workspaceCommand(), a.llmCommand(), a.hookCommand())
	return root
}

// openDefault opens PairDB ($PAIRTREE_HOME), creating what is missing.
func (a *app) openDefault() error {
	s, err := store.OpenDefault()
	if err != nil {
		return err
	}
	a.eng = newEngine(s)
	return nil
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
