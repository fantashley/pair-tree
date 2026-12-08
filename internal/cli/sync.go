package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/fantashley/pair-tree/internal/engine"
)

func dirArg(args []string) (string, error) {
	if len(args) == 0 {
		return ".", nil
	}
	if args[0] == "" {
		return "", errors.New("empty folder")
	}
	return args[0], nil
}

func (a *app) syncCommand() *cobra.Command {
	var opts engine.SyncOptions
	cmd := &cobra.Command{
		Use:   "sync [DIR] [--author NAME | --agent NAME]",
		Short: "Record the checkout's changes and write back the worktree's",
		Long: `Sync the checkout at DIR (default: the checkout containing the current
folder) with its worktree.

Changes on disk since the last sync are recorded as edits in the worktree,
attributed to the person named by --author (default: Git's user.name in
the checkout) or to the agent named by --agent, and to the worktree's
owner thread. While an agent's tool is running (a tool window is open on
the owner thread), sync records nothing: the agent's hooks sync when the
tool finishes. Windows left open by a cancelled tool or a dead agent are
abandoned, and sync closes them, recording what changed as unknown. Changes the worktree has from elsewhere (another checkout of
it) are written to the checkout. Files saved while the sync writes are
never overwritten: they are kept, and recorded by the sync that follows.

A path changed both on disk and in the worktree is not merged yet: the
sync records and writes nothing, and says which paths to settle.

An interrupted sync is finished (or dropped, if it published nothing)
before anything else.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := dirArg(args)
			if err != nil {
				return err
			}
			res, err := a.eng.Sync(cmd.Context(), dir, opts)
			if res != nil {
				a.reportSync(res)
			}
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(res)
			}
			_, err = fmt.Fprintln(a.stdout, syncSummary(res))
			return err
		},
	}
	cmd.Flags().StringVar(&opts.Author, "author", "", "the person who made the changes (default: Git's user.name)")
	cmd.Flags().StringVar(&opts.Agent, "agent", "", "the agent that made the changes, instead of a person")
	cmd.MarkFlagsMutuallyExclusive("author", "agent")
	return cmd
}

// reportSync writes what a sync did, path by path, to stderr.
func (a *app) reportSync(res *engine.SyncResult) {
	if c := res.Abandoned; c != nil {
		for i := range c.Syncs {
			a.reportSync(&c.Syncs[i])
		}
		for _, w := range c.Closed {
			a.diag("closed the abandoned tool window %s (%s): %s", w.ToolUse, w.Tool, w.Abandoned)
		}
		for _, f := range c.Failed {
			a.diag("warning: %s", f)
		}
		for _, id := range c.Released {
			a.diag("released the stale lease of session %s", id)
		}
	}
	if r := res.Recovered; r != nil {
		if r.Finished {
			a.diag("finished an interrupted sync (batch %s)", r.Batch)
		} else {
			a.diag("dropped an interrupted sync that had published nothing (batch %s)", r.Batch)
		}
		for _, p := range r.Kept {
			a.diag("kept %s as it is on disk; the next sync records it", p)
		}
	}
	for _, b := range res.Batches {
		for _, ed := range b.Edits {
			switch ed.Op {
			case engine.OpRename:
				a.diag("R %s -> %s", ed.From, ed.Path)
			case engine.OpDelete:
				a.diag("D %s", ed.Path)
			default:
				if ed.Before == nil {
					a.diag("A %s", ed.Path)
				} else {
					a.diag("M %s", ed.Path)
				}
			}
		}
		for _, p := range b.Written {
			a.diag("wrote %s", p)
		}
		for _, p := range b.Kept {
			a.diag("warning: %s was saved during the sync, so the worktree's version wasn't written there; the next sync records the save", p)
		}
		for _, p := range b.Rescued {
			a.diag("%s was saved during the sync; the save was kept and recorded", p)
		}
	}
	for _, w := range res.Warnings {
		a.diag("warning: %s", w)
	}
}

func syncSummary(res *engine.SyncResult) string {
	if res.UpToDate {
		return fmt.Sprintf("%s is up to date at %s seq %d", res.Checkout, res.Worktree, res.Seq)
	}
	edits, written := 0, 0
	for _, b := range res.Batches {
		edits += len(b.Edits)
		written += len(b.Written)
	}
	return fmt.Sprintf("synced %s with %s at seq %d: %d %s recorded, %d %s written",
		res.Checkout, res.Worktree, res.Seq,
		edits, plural(edits, "edit", "edits"), written, plural(written, "path", "paths"))
}

func (a *app) watchCommand() *cobra.Command {
	var opts engine.SyncOptions
	var interval time.Duration
	cmd := &cobra.Command{
		Use:   "watch [DIR] [--author NAME | --agent NAME]",
		Short: "Sync the checkout continuously until interrupted",
		Long: `Watch the checkout at DIR (default: the checkout containing the current
folder) and sync it whenever it or its worktree changes, once the changes
have settled for one polling interval. While an agent's tool is running
(a tool window is open on the owner thread), it waits for every window to
close. Interrupt it (Ctrl-C) to stop: a sync in progress finishes first.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := dirArg(args)
			if err != nil {
				return err
			}
			if interval <= 0 {
				return errors.New("--interval must be positive")
			}
			opts.IfChanged = true
			return a.watch(cmd.Context(), dir, opts, interval)
		},
	}
	cmd.Flags().StringVar(&opts.Author, "author", "", "the person who makes the changes (default: Git's user.name)")
	cmd.Flags().StringVar(&opts.Agent, "agent", "", "the agent that makes the changes, instead of a person")
	cmd.Flags().DurationVar(&interval, "interval", time.Second, "how often to look for changes")
	cmd.MarkFlagsMutuallyExclusive("author", "agent")
	return cmd
}

func (a *app) watch(ctx context.Context, dir string, opts engine.SyncOptions, interval time.Duration) error {
	_, ref, err := a.eng.FindCheckout(dir)
	if err != nil {
		return err
	}
	a.diag("watching %s (checkout %s); interrupt to stop", ref.Path, ref.ID)
	var last, lastErr string
	waiting := false
	sync := func() {
		res, err := a.eng.Sync(ctx, ref.Path, opts)
		if res != nil {
			a.reportSync(res)
			switch {
			case res.UpToDate, err != nil: // nothing to say
			case a.json:
				a.printJSONLine(res)
			default:
				fmt.Fprintln(a.stdout, syncSummary(res))
			}
		}
		switch {
		case isToolRunning(err):
			// A window opened since the status: wait for it.
			if !waiting {
				a.diag("waiting for the agent's tools to finish: %v", err)
				waiting = true
			}
		case err != nil && ctx.Err() == nil:
			if msg := err.Error(); msg != lastErr {
				a.diag("pair-tree: %v", err)
				lastErr = msg
			}
		case err == nil:
			lastErr = ""
		}
	}
	// Sync at once: it finishes an interrupted sync, and sets up the
	// checkout's Git excludes, which the polling relies on, before
	// recording anything already changed.
	sync()
	for {
		st, err := a.eng.Status(ctx, ref.Path)
		switch {
		case ctx.Err() != nil:
		case err != nil:
			if msg := err.Error(); msg != lastErr {
				a.diag("pair-tree: %v", err)
				lastErr = msg
			}
			last = ""
		case st.ToolRunning():
			// The agent's hooks sync when its tools finish. Windows
			// abandoned meanwhile are closed by a sync, which records
			// nothing else while a tool runs.
			if !waiting {
				a.diag("waiting for the agent's tools to finish")
				waiting = true
			}
			last = ""
			if st.Abandoning() {
				sync()
			}
		case needsSync(st):
			waiting = false
			// Sync once the changes have settled for an interval.
			fp := fingerprint(st)
			if fp != last {
				last = fp
				break
			}
			last = ""
			sync()
		default:
			waiting = false
			last = ""
		}
		t := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			t.Stop()
			a.diag("stopped watching %s", ref.Path)
			return nil
		case <-t.C:
		}
	}
}

func needsSync(st *engine.CheckoutStatus) bool {
	return len(st.Local) > 0 || len(st.Remote) > 0 || len(st.Rescued) > 0 ||
		st.Pending != nil || st.SyncedSeq != st.HeadSeq || len(st.Windows) > 0 || st.Closing
}

// fingerprint identifies what a status says needs syncing, to tell
// whether it changed between two looks.
func fingerprint(st *engine.CheckoutStatus) string {
	data, _ := json.Marshal([]any{st.Local, st.Remote, st.Rescued, st.Pending, st.SyncedSeq, st.HeadSeq})
	sum := sha256.Sum256(data)
	return string(sum[:])
}

// printJSONLine writes v to stdout as one line of JSON.
func (a *app) printJSONLine(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		a.diag("pair-tree: %v", err)
		return
	}
	fmt.Fprintf(a.stdout, "%s\n", data)
}

func (a *app) addCommand() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "add PATH... [--force]",
		Short: "Record ignored paths, or untracked files over 10 MiB",
		Long: `Add paths to the worktree's included list, so every sync of its checkouts
records them. A folder includes everything below it.

Sync records tracked files and untracked files Git doesn't ignore without
an add. Use add for an untracked file over 10 MiB, which sync skips with
a warning, and with --force for paths Git ignores.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, ref, err := a.eng.FindCheckout(".")
			if err != nil {
				return err
			}
			var paths []string
			for _, arg := range args {
				p, err := checkoutRelative(ref.Path, arg)
				if err != nil {
					return err
				}
				paths = append(paths, p)
			}
			res, err := a.eng.Include(cmd.Context(), ref.Path, paths, force)
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(res)
			}
			for _, p := range res.Added {
				fmt.Fprintf(a.stdout, "included %s\n", p)
			}
			for _, p := range res.Already {
				fmt.Fprintf(a.stdout, "%s was already included\n", p)
			}
			if len(res.Added) > 0 {
				a.diag("the next sync records them")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "add paths that Git ignores")
	return cmd
}

// checkoutRelative returns the path arg, relative to the current folder,
// as a slash-separated path relative to the checkout folder top. Folders
// on the way are resolved, but not the path itself, which may be a link.
func checkoutRelative(top, arg string) (string, error) {
	if arg == "" {
		return "", errors.New("empty path")
	}
	abs, err := filepath.Abs(arg)
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(top, filepath.Join(parent, filepath.Base(abs)))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s is not inside the checkout %s", arg, top)
	}
	return filepath.ToSlash(rel), nil
}

func (a *app) statusCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "status [DIR]",
		Short: "Show the checkout, its owner thread, and what the next sync would do",
		Long: `Show the checkout at DIR (default: the checkout containing the current
folder): its worktree and owner thread, an interrupted sync, the changes
on disk the next sync would record, and the worktree's changes it would
write back; and the owner thread's open turn, tool windows and agent
sessions. It changes nothing, except that it releases the leases of
sessions whose process is gone.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := dirArg(args)
			if err != nil {
				return err
			}
			st, err := a.eng.Status(cmd.Context(), dir)
			if err != nil {
				return err
			}
			for _, w := range st.Warnings {
				a.diag("warning: %s", w)
			}
			if a.json {
				return a.printJSON(st)
			}
			var b strings.Builder
			fmt.Fprintf(&b, "checkout %s (%s) at %s\n", st.Checkout, st.Kind, st.Path)
			owner := "detached (no owner thread)"
			if st.Thread != "" {
				owner = "owned by " + st.Thread
			}
			fmt.Fprintf(&b, "worktree %s, %s\n", st.Worktree, owner)
			if st.Reverting {
				fmt.Fprintf(&b, "thread %s has an unfinished revert: `pair-tree thread revert %s` resumes it\n", st.Thread, st.Thread)
			}
			writeThreadStatus(&b, st)
			fmt.Fprintf(&b, "last synced at seq %d; the worktree is at seq %d\n", st.SyncedSeq, st.HeadSeq)
			if p := st.Pending; p != nil {
				fmt.Fprintf(&b, "an interrupted sync (batch %s, %d %s): the next sync finishes it\n",
					p.Batch, p.Ops, plural(p.Ops, "operation", "operations"))
			}
			list := func(title string, changes []engine.Change) {
				if len(changes) == 0 {
					return
				}
				fmt.Fprintf(&b, "%s:\n", title)
				for _, c := range changes {
					fmt.Fprintf(&b, "  %s %s\n", map[string]string{
						engine.ChangeAdded: "A", engine.ChangeModified: "M", engine.ChangeDeleted: "D",
					}[c.Kind], c.Path)
				}
			}
			list("changes on disk (the next sync records them)", st.Local)
			list("changes in the worktree (the next sync writes them)", st.Remote)
			if len(st.Rescued) > 0 {
				fmt.Fprintf(&b, "saves rescued from a sync (the next sync records them):\n")
				for _, p := range st.Rescued {
					fmt.Fprintf(&b, "  %s\n", p)
				}
			}
			if len(st.Local) == 0 && len(st.Remote) == 0 && len(st.Rescued) == 0 && st.Pending == nil {
				fmt.Fprintf(&b, "nothing to sync\n")
			}
			_, err = fmt.Fprint(a.stdout, b.String())
			return err
		},
	}
}
