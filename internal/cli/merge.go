package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fantashley/pair-tree/internal/engine"
)

func (a *app) worktreeDiffCommand() *cobra.Command {
	var since int64
	var merge string
	cmd := &cobra.Command{
		Use:   "diff REF [--merge SRC] [--since SEQ]",
		Short: "Show a worktree's changes as a unified diff",
		Long: `Show the changes of worktree REF's head as a unified diff.

Without a flag, the head is compared with the tree of the worktree's base
commit (with nothing, if it has none). --since SEQ compares it with the
worktree's state after record SEQ. --merge SRC previews merging worktree
SRC into REF: what pair-tree worktree merge SRC --into REF would change,
conflicts included, from the recorded states (unsynced changes in
checkouts aren't seen, and nothing is written).

Files are shown as a checkout shows them: a text conflict as its file
with conflict markers, any other conflict with this side at the path.
Renames (the same contents at a new path), mode changes and type changes
are shown as git diff shows them; binary files are reported as differing.
A summary (the merge base, the conflicts) comes before the first diff.
--json gives the files, their entries and their hunks.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts := engine.DiffOptions{Merge: merge}
			if cmd.Flags().Changed("since") {
				opts.Since = &since
			}
			d, err := a.eng.DiffWorktree(cmd.Context(), args[0], opts)
			if err != nil {
				return err
			}
			if d.Merge != nil {
				for _, w := range d.Merge.Warnings {
					a.diag("warning: %s", w)
				}
			}
			if a.json {
				return a.printJSON(d)
			}
			return d.WriteText(a.stdout)
		},
	}
	cmd.Flags().StringVar(&merge, "merge", "", "preview merging this worktree in")
	cmd.Flags().Int64Var(&since, "since", 0, "compare with the state after this record")
	cmd.MarkFlagsMutuallyExclusive("merge", "since")
	return cmd
}

func (a *app) worktreeMergeCommand() *cobra.Command {
	var into string
	var opts engine.MergeOptions
	cmd := &cobra.Command{
		Use:   "merge SRC --into DEST [--author NAME | --agent NAME]",
		Short: "Merge one worktree into another",
		Long: `Merge worktree SRC's head into worktree DEST.

The merge first syncs every checkout of both worktrees, so what is on disk
is recorded. It refuses while either worktree has an unresolved conflict,
or while a revert holds either of them. The merge base is the most recent
state both heads descend from (through forks and earlier merges); else,
for worktrees of the same project, the tree of git merge-base of their
base commits; else nothing, so every path both have is an add/add.

Each path is merged as a sync merges a checkout: text files with git
merge-file, and what can't be merged becomes a conflict, recorded in DEST
and written in its checkouts as a sync writes conflicts. The merge is
recorded as one batch in DEST: the merged paths, the conflicts, and a
record naming SRC's head, which a later merge from SRC uses as its base.
Then DEST's checkouts are written. The edits are attributed to the person
--author names (default: Git's user.name) or the agent --agent names, and
to DEST's owner thread.

A merge that makes conflicts exits 1. Merging a SRC that DEST already
holds records nothing.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if into == "" {
				return fmt.Errorf("--into DEST is required")
			}
			res, err := a.eng.MergeWorktrees(cmd.Context(), args[0], into, opts)
			return a.reportMerge(res, err, res)
		},
	}
	cmd.Flags().StringVar(&into, "into", "", "the worktree to merge into")
	cmd.Flags().StringVar(&opts.Author, "author", "", "who merges (default: Git's user.name)")
	cmd.Flags().StringVar(&opts.Agent, "agent", "", "the agent that merges, instead of a person")
	cmd.MarkFlagsMutuallyExclusive("author", "agent")
	return cmd
}

// mergeMark is a one-letter summary of a merge's edit.
func mergeMark(ed engine.Edit) string {
	switch {
	case ed.After != nil && ed.After.Type == engine.TypeConflict:
		return "C"
	case ed.Op == engine.OpDelete:
		return "D"
	case ed.Before == nil:
		return "A"
	}
	return "M"
}

// reportMerge prints what a worktree merge did: its syncs and warnings,
// then the merge and its edits (or out as JSON), and returns the
// merge's error, or the error that says it made conflicts.
func (a *app) reportMerge(res *engine.WorktreeMerge, err error, out any) error {
	if res != nil {
		for i := range res.Synced {
			a.reportSync(&res.Synced[i])
		}
		for i := range res.Written {
			a.reportSync(&res.Written[i])
		}
		for _, f := range res.Failed {
			a.diag("warning: %s", f)
		}
		for _, w := range res.Warnings {
			a.diag("warning: %s", w)
		}
	}
	if err != nil {
		return err
	}
	if a.json {
		if err := a.printJSON(out); err != nil {
			return err
		}
	} else {
		var b strings.Builder
		if res.UpToDate {
			fmt.Fprintf(&b, "%s already holds %s (seq %d): nothing to merge\n", res.Dest, res.Src.Worktree, res.Src.Seq)
		} else {
			fmt.Fprintf(&b, "merged %s (seq %d) into %s at seq %d, base %s: %d %s\n",
				res.Src.Worktree, res.Src.Seq, res.Dest, res.Record, res.Base,
				len(res.Edits), plural(len(res.Edits), "edit", "edits"))
			for _, ed := range res.Edits {
				fmt.Fprintf(&b, "%s %s\n", mergeMark(ed), ed.Path)
			}
		}
		if _, err := io.WriteString(a.stdout, b.String()); err != nil {
			return err
		}
	}
	var made []string
	for _, c := range res.Conflicts {
		made = append(made, c.Path)
	}
	return conflictsMade(made)
}

func (a *app) threadForkCommand() *cobra.Command {
	var name, author string
	var at int64
	var share bool
	cmd := &cobra.Command{
		Use:   "fork [T] [--name N] [--at EVENT] [--share]",
		Short: "Fork a thread and its worktrees",
		Long: `Fork thread T: a new thread whose conversation is a copy of T's up to
event EVENT (thread show numbers them; default: now), and, for each
worktree T owned at that point, a new worktree owned by the new thread
that starts from that worktree's state there. The new worktrees have no
checkouts: pair-tree worktree mount makes them. pair-tree worktree merge
brings a fork's work back.

Forking now syncs T's checkouts first, so edits not yet synced are in the
fork; a checkout that can't be synced (while an agent's tool runs, say)
keeps them out, with a warning.

--name names the new thread (default: T's title, marked as a fork). A
thread with an unfinished revert can't be forked.

--share makes a shared fork: it copies the conversation but no
worktree, and works in T's worktrees, as they are now, as a guest; its
edits are its own guest edits there, and pair-tree thread undo undoes
them. With --at, the conversation stops at EVENT while the files are
still today's: the copies end with a note listing the paths changed
since. If the current folder is in a checkout of one of them, it is
claimed: the next agent session started there is the fork's (pair-tree
thread claim claims a checkout later).

Prints the new thread's ID.`,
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
			opts := engine.ForkOptions{Name: name, Author: author, Share: share}
			if cmd.Flags().Changed("at") {
				opts.At = &at
			}
			res, err := a.eng.ForkThread(cmd.Context(), id, opts)
			if res != nil {
				for i := range res.Synced {
					a.reportSync(&res.Synced[i])
				}
				for _, f := range res.Failed {
					a.diag("warning: %s; its unsynced edits aren't in the fork", f)
				}
			}
			if err != nil {
				return err
			}
			var claimed *engine.Claimed
			if share {
				claimed = a.claimHere(cmd, res.Thread)
			}
			if a.json {
				return a.printJSON(struct {
					*engine.Forked
					Claimed *engine.Claimed `json:"claimed,omitempty"`
				}{res, claimed})
			}
			a.diag("forked %s at #%d as %s: %d %s copied", id, res.Thread.Parent.Event, res.Thread.ID,
				res.Events, plural(res.Events, "event", "events"))
			if share {
				if len(res.Thread.Shares) == 0 {
					a.diag("it shares no worktrees: %s has none", id)
				} else {
					a.diag("it shares %s", strings.Join(res.Thread.Shares, ", "))
				}
				if claimed != nil {
					a.reportClaim(claimed)
				}
			}
			for _, w := range res.Worktrees {
				a.diag("forked %s (seq %d) as %s; pair-tree worktree mount %s makes a checkout",
					w.From.Worktree, w.From.Seq, w.Worktree, w.Worktree)
			}
			_, err = fmt.Fprintln(a.stdout, res.Thread.ID)
			return err
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "the new thread's title")
	cmd.Flags().Int64Var(&at, "at", 0, "the event to fork at (default: now)")
	cmd.Flags().BoolVar(&share, "share", false, "share T's worktrees instead of copying them, and claim the current checkout")
	cmd.Flags().StringVar(&author, "author", "", "who the sync before forking attributes unsynced edits to (default: Git's user.name)")
	return cmd
}
