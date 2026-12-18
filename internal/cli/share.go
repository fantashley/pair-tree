package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/fantashley/pair-tree/internal/engine"
)

// claimHere claims the checkout around the current folder for a shared
// fork t, when that checkout's worktree is shared; nil otherwise, with
// the reason on stderr.
func (a *app) claimHere(cmd *cobra.Command, t *engine.Thread) *engine.Claimed {
	cwd, err := os.Getwd()
	if err != nil {
		return nil
	}
	c, err := a.eng.ClaimCheckout(cmd.Context(), t.ID, cwd)
	switch {
	case errors.Is(err, engine.ErrNotCheckout), errors.Is(err, engine.ErrNotShared):
		a.diag("nothing claimed here; `pair-tree thread claim %s DIR` claims a checkout of a worktree it shares", t.ID)
		return nil
	case err != nil:
		a.diag("warning: claiming this checkout: %v", err)
		return nil
	}
	return c
}

// reportClaim says what a claim does.
func (a *app) reportClaim(c *engine.Claimed) {
	a.diag("claimed the checkout at %s: the next agent session started there (until %s) records thread %s",
		c.Path, c.Claim.Expires.Local().Format(time.Kitchen), c.Claim.Thread)
}

func (a *app) threadClaimCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "claim F [DIR]",
		Short: "Make the next session in a checkout record a shared fork",
		Long: `Claim the checkout at or above DIR (default: the current folder) for
F, a shared fork (pair-tree thread fork --share) of the checkout's
worktree: the next agent session started there, within 10 minutes, is
bound to F instead of the worktree's owner, and records its edits as
F's guest edits. It replaces any claim on the checkout. Start the agent
right after: any new session there takes the claim.

Prints the checkout's folder.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) > 1 {
				dir = args[1]
			}
			c, err := a.eng.ClaimCheckout(cmd.Context(), args[0], dir)
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(c)
			}
			a.reportClaim(c)
			_, err = fmt.Fprintln(a.stdout, c.Path)
			return err
		},
	}
	return cmd
}

func (a *app) threadUndoCommand() *cobra.Command {
	var since int64
	var worktree, author string
	var edits []int64
	cmd := &cobra.Command{
		Use:   "undo [T] [--since EVENT] [--worktree W] [--edit SEQ]...",
		Short: "Undo a thread's guest edits in other threads' worktrees",
		Long: `Undo thread T's guest edits: the edits it recorded in worktrees it
doesn't own (a shared fork's, or a session's guest checkout's), path by
path, back to what each path was before T changed it, leaving what
others wrote there.

--since EVENT undoes only the edits recorded after T's event EVENT (the
ones a revert to EVENT lists as left); --worktree W only those in W;
--edit SEQ (with --worktree, repeatable, not with --since) only those
records.

Where others changed a path after T did, their later edits are replayed
onto the path as it was before T's, so their changes stay; where they
can't be merged cleanly (they overlap T's lines, or deleted the file),
were renamed, or the worktree was reverted since T's edit, or the
result is one a checkout couldn't hold, the undo of that
worktree is refused, recording nothing there (an undo never writes a
conflict), and the command exits 1, naming the paths. Each worktree's
undo is one batch of revert edits, written back to its checkouts.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			arg := ""
			if len(args) > 0 {
				arg = args[0]
			}
			id, err := a.threadFor(arg, "give a thread T")
			if err != nil {
				return err
			}
			opts := engine.UndoOptions{Worktree: worktree, Edits: edits, Author: author}
			if cmd.Flags().Changed("since") {
				opts.Since = &since
			}
			res, err := a.eng.UndoGuestEdits(cmd.Context(), id, opts)
			if res != nil {
				for _, w := range res.Worktrees {
					for i := range w.Synced {
						a.reportSync(&w.Synced[i])
					}
					for _, f := range w.Failed {
						a.diag("warning: %s", f)
					}
					for _, msg := range w.Warnings {
						a.diag("warning: %s", msg)
					}
				}
			}
			if err != nil {
				return err
			}
			if a.json {
				if err := a.printJSON(res); err != nil {
					return err
				}
			} else {
				var b strings.Builder
				if len(res.Worktrees) == 0 {
					fmt.Fprintf(&b, "thread %s has no guest edits to undo\n", id)
				}
				for _, w := range res.Worktrees {
					switch {
					case len(w.Refused) > 0:
						fmt.Fprintf(&b, "refused in %s; nothing was undone there:\n", w.Worktree)
						for _, r := range w.Refused {
							if r.Path == "" {
								fmt.Fprintf(&b, "  %s\n", r.Reason)
							} else {
								fmt.Fprintf(&b, "  %s: %s\n", r.Path, r.Reason)
							}
						}
					case len(w.Edits) == 0:
						fmt.Fprintf(&b, "nothing to undo in %s\n", w.Worktree)
					default:
						fmt.Fprintf(&b, "undid %d %s in %s (%d %s recorded)\n", len(w.Undone), plural(len(w.Undone), "edit", "edits"),
							w.Worktree, len(w.Edits), plural(len(w.Edits), "undo edit", "undo edits"))
						if len(w.Replayed) > 0 {
							fmt.Fprintf(&b, "  kept later changes by others in %s\n", strings.Join(w.Replayed, ", "))
						}
					}
				}
				if _, err := fmt.Fprint(a.stdout, b.String()); err != nil {
					return err
				}
			}
			if res.Refused() {
				return quietError{errors.New("some guest edits weren't undone")}
			}
			return nil
		},
	}
	cmd.Flags().Int64Var(&since, "since", 0, "undo only the edits recorded after this event of T")
	cmd.Flags().StringVar(&worktree, "worktree", "", "undo only in this worktree")
	cmd.Flags().Int64SliceVar(&edits, "edit", nil, "undo only this record of --worktree (repeatable)")
	cmd.Flags().StringVar(&author, "author", "", "who undoes (default: Git's user.name)")
	return cmd
}
