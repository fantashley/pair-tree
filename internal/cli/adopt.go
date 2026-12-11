package cli

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/spf13/cobra"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/store"
)

func (a *app) adoptCommand() *cobra.Command {
	var check bool
	var project string
	cmd := &cobra.Command{
		Use:   "adopt [DIR] [--check] [--project ID]",
		Short: "Adopt a Git repository's folder as a checkout, in one step",
		Long: `Adopt DIR (default: the current folder), the top level of a Git
repository, as a checkout of a new worktree recorded from its working
copy: tracked files and untracked files Git doesn't ignore, uncommitted
changes included. Nothing in DIR is written, as with worktree mount
--existing-checkout: what changes there later is recorded by the syncs
that follow (pair-tree sync, watch, or an agent's hooks).

adopt is safe to run again, and to run from scripts: if DIR is a checkout
already, it changes nothing and says so (exit 0). Adopts of one folder
take turns, so of two running at once only one records a worktree. An
adopt that was interrupted (or failed) is finished by the next one, with
the worktree it recorded.

The folder's project is found by its remote URL's canonical form, so
git@github.com:o/r and https://github.com/o/r are one project. When
several local projects are the repository (recorded under different
spellings before), the adopt is refused, naming them: --project ID
chooses one. An interrupted adopt keeps its choice.

With --check it only says whether DIR is a checkout, reading PairDB
without writing anything (not even creating it), and exits 0 if it is
and 3 if it isn't (1 if DIR isn't a folder); it also says if an adopt
of DIR is pending: running, or interrupted and left for the next adopt
to finish.

pair-tree exits 3 whenever a folder isn't in a checkout, here or in any
command that works in one (sync, status, add, resolve, watch, blame), and
1 for any other failure.`,
		Args:        cobra.MaximumNArgs(1),
		Annotations: map[string]string{opensStore: "yes"},
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := dirArg(args)
			if err != nil {
				return err
			}
			if check {
				return a.adoptCheck(dir)
			}
			s, err := store.OpenDefault()
			if err != nil {
				return err
			}
			a.eng = newEngine(s)
			res, err := a.eng.AdoptFolderWith(cmd.Context(), dir, engine.AdoptOptions{Project: project})
			if err != nil {
				return err
			}
			for _, w := range res.Warnings {
				a.diag("warning: %s", w)
			}
			if a.json {
				return a.printJSON(res)
			}
			var msg string
			switch {
			case res.Existing:
				msg = fmt.Sprintf("%s is already checkout %s of worktree %s: nothing to do", res.Checkout.Path, res.Checkout.ID, res.Worktree.ID)
			case res.Resumed:
				msg = fmt.Sprintf("finished an interrupted adopt: %s is checkout %s of worktree %s", res.Checkout.Path, res.Checkout.ID, res.Worktree.ID)
			default:
				msg = fmt.Sprintf("adopted %s as checkout %s of worktree %s", res.Checkout.Path, res.Checkout.ID, res.Worktree.ID)
			}
			_, err = fmt.Fprintln(a.stdout, msg)
			return err
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "only say whether DIR is a checkout (exit 0) or not (exit 3), writing nothing")
	cmd.Flags().StringVar(&project, "project", "", "the project to record into, where several are the repository")
	return cmd
}

// adoptCheck runs adopt --check: it opens PairDB without creating it,
// and fails quietly, wrapping engine.ErrNotCheckout, if dir isn't a
// checkout.
func (a *app) adoptCheck(dir string) error {
	h, err := store.DefaultHome()
	if err != nil {
		return err
	}
	var st *engine.AdoptState
	s, err := store.OpenExisting(h)
	switch {
	case err == nil:
		if st, err = engine.New(s).AdoptStatus(dir); err != nil {
			return err
		}
	case errors.Is(err, fs.ErrNotExist):
		// No PairDB yet: nothing is a checkout.
		real, err := engine.ResolveFolder(dir)
		if err != nil {
			return err
		}
		st = &engine.AdoptState{Path: real}
	default:
		return err
	}
	if a.json {
		if err := a.printJSON(st); err != nil {
			return err
		}
	} else {
		msg := fmt.Sprintf("%s is not a checkout: pair-tree adopt adopts it", st.Path)
		if st.Adopted {
			msg = fmt.Sprintf("%s is checkout %s of worktree %s", st.Path, st.Checkout.ID, st.Worktree)
		}
		if st.Pending {
			msg += "\nan adopt of it is running, or was interrupted: pair-tree adopt finishes it"
		}
		if _, err := fmt.Fprintln(a.stdout, msg); err != nil {
			return err
		}
	}
	if !st.Adopted {
		return quietError{fmt.Errorf("%s is not a checkout: %w", st.Path, engine.ErrNotCheckout)}
	}
	return nil
}
