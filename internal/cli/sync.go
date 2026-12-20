package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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
		Use:   "sync [DIR] [--author NAME | --agent NAME | --unknown]",
		Short: "Record the checkout's changes and write back the worktree's",
		Long: `Sync the checkout at DIR (default: the checkout containing the current
folder) with its worktree.

Changes on disk since the last sync are recorded as edits in the worktree,
attributed to the person named by --author (default: Git's user.name in
the checkout) or to the agent named by --agent, and to the worktree's
owner thread. With --unknown they are attributed to no one and to no
turn: for changes no one can vouch for, such as those an unrecorded
agent session made. A sync with --unknown closes no tool windows: while
the owner thread has any, open or abandoned, it records nothing and
exits with an error (a plain sync, or the agent's next hook, closes
abandoned ones, crediting what they wrote as usual). While an agent's tool is running (a tool window is open on
the owner thread), sync records nothing: the agent's hooks sync when the
tool finishes. Windows left open by a cancelled tool or a dead agent are
abandoned, and sync closes them, recording what changed as unknown. Changes the worktree has from elsewhere (another checkout of
it) are written to the checkout. Files saved while the sync writes are
never overwritten: they are kept, and recorded by the sync that follows.

A path changed both on disk and in the worktree is merged: text files with
git merge-file. What can't be merged becomes a conflict, recorded in the
worktree and written the same way in every checkout: a text conflict as
a file with conflict markers, anything else with this side at the path
and the other side in .pairtree/conflicts/PATH. A sync that makes a
conflict exits 1. Saving a text conflict's file without markers resolves
it; pair-tree resolve resolves any conflict. Until then, changes to a
conflict's files stay on disk and aren't recorded.

An interrupted sync is finished (or dropped, if it published nothing)
before anything else.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := dirArg(args)
			if err != nil {
				return err
			}
			res, err := a.eng.Sync(cmd.Context(), dir, opts)
			return a.finishSync(res, err)
		},
	}
	cmd.Flags().StringVar(&opts.Author, "author", "", "the person who made the changes (default: Git's user.name)")
	cmd.Flags().StringVar(&opts.Agent, "agent", "", "the agent that made the changes, instead of a person")
	cmd.Flags().BoolVar(&opts.Unknown, "unknown", false, "attribute the changes to no one (made by someone unknown)")
	cmd.MarkFlagsMutuallyExclusive("author", "agent", "unknown")
	return cmd
}

// finishSync reports a sync (or resolve) and prints its result. A sync
// that made conflicts fails, so the command exits 1.
func (a *app) finishSync(res *engine.SyncResult, err error) error {
	if res != nil {
		a.reportSync(res)
	}
	if err != nil {
		return err
	}
	if a.json {
		err = a.printJSON(res)
	} else {
		_, err = fmt.Fprintln(a.stdout, syncSummary(res))
	}
	if err != nil {
		return err
	}
	return conflictsMade(res.NewConflicts())
}

// conflictsMade returns an error naming the conflicts a command made, if
// any, so it exits 1.
func conflictsMade(paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	return fmt.Errorf("%d %s: %s; edit the files, then sync (a text conflict's file without markers resolves it), or run pair-tree resolve",
		len(paths), plural(len(paths), "conflict", "conflicts"), strings.Join(paths, ", "))
}

func (a *app) resolveCommand() *cobra.Command {
	var opts engine.SyncOptions
	var ours, theirs bool
	cmd := &cobra.Command{
		Use:   "resolve PATH... [--ours | --theirs] [--author NAME | --agent NAME]",
		Short: "Resolve conflicts",
		Long: `Resolve the conflicts on PATH... in the checkout containing the current
folder, recording the result in its worktree; every other checkout then
writes it.

Without a flag, each PATH is recorded as it is on disk: a file, a folder's
files, or nothing. --ours records the side at the path when the conflict
was made (what is at PATH, as the conflict wrote it), --theirs the other
side (kept in .pairtree/conflicts/PATH, or for a text conflict the
worktree's version); either refuses if the conflict's files changed on
disk since, since that would replace the change.

resolve syncs the checkout too, recording its other changes, attributed
to the person --author names (default: Git's user.name) or the agent
--agent names.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, ref, err := a.eng.FindCheckout(".")
			if err != nil {
				return err
			}
			side := engine.ResolveDisk
			switch {
			case ours:
				side = engine.ResolveOurs
			case theirs:
				side = engine.ResolveTheirs
			}
			resolve := map[string]string{}
			for _, arg := range args {
				p, err := checkoutRelative(ref.Path, arg)
				if err != nil {
					return err
				}
				resolve[strings.TrimSuffix(p, "/")] = side
			}
			res, err := a.eng.Resolve(cmd.Context(), ref.Path, resolve, opts)
			return a.finishSync(res, err)
		},
	}
	cmd.Flags().BoolVar(&ours, "ours", false, "record the side at the path")
	cmd.Flags().BoolVar(&theirs, "theirs", false, "record the other side")
	cmd.Flags().StringVar(&opts.Author, "author", "", "the person resolving (default: Git's user.name)")
	cmd.Flags().StringVar(&opts.Agent, "agent", "", "the agent resolving, instead of a person")
	cmd.MarkFlagsMutuallyExclusive("ours", "theirs")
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
			switch {
			case ed.Origin == engine.OriginConflict:
				// A conflict entry replaces what the worktree had
				// there (and below it, for a folded subtree).
				if ed.After != nil && ed.After.Type == engine.TypeConflict {
					a.diag("C %s (%s conflict)", ed.Path, ed.After.Kind)
				}
				continue
			case ed.Origin == engine.OriginResolve:
				if ed.Before != nil && ed.Before.Type == engine.TypeConflict {
					a.diag("resolved %s", ed.Path)
				}
				continue
			}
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
		for _, p := range b.SetAside {
			a.diag("warning: %s changed while conflicted, and the sync had to replace it: the change was moved to %s, and isn't recorded", p, ".pairtree/rescued/")
		}
	}
	for _, p := range res.Unrecorded {
		a.diag("%s changed while conflicted: not recorded until the conflict is resolved", p)
	}
	for _, aw := range res.Awaiting {
		a.diag("warning: a submodule awaits you, since Pairtree never switches one: %s", aw.Advice())
	}
	if n := len(res.Commits); n > 0 {
		matched := 0
		for _, c := range res.Commits {
			matched += len(c.Paths)
		}
		a.diag("recorded %d new %s, matching %d committed %s to edits", n, plural(n, "commit", "commits"), matched, plural(matched, "file", "files"))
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
	w, ref, err := a.eng.FindCheckout(dir)
	if err != nil {
		return err
	}
	project := w.Project
	a.diag("watching %s (checkout %s); interrupt to stop", ref.Path, ref.ID)
	var last, lastErr string
	// failed is the HEAD whose new commits the last sync failed to
	// record (it warned): a moved HEAD alone doesn't sync again for it,
	// so a lasting failure doesn't repeat every interval.
	var failed string
	waiting := false
	sync := func() {
		res, err := a.eng.Sync(ctx, ref.Path, opts)
		if err == nil {
			failed = res.CommitsFailed
		}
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
		// idle: nothing waits to be recorded, so the refs may be looked
		// at (a sync looks at them itself once it has recorded).
		idle := false
		switch {
		case ctx.Err() != nil:
		case err != nil:
			if msg := err.Error(); msg != lastErr {
				a.diag("pair-tree: %v", err)
				lastErr = msg
			}
			last = ""
		case st.Reverting || st.ReservedBy != "":
			// Syncs refuse until the revert finishes.
			if !waiting {
				a.diag("waiting for the unfinished revert to finish (`pair-tree thread revert` resumes it)")
				waiting = true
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
		case needsSync(st) || st.HeadMoved && st.Commit != failed:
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
			idle = true
		}
		if idle && ctx.Err() == nil {
			// A code push or fetch changes no file: look at the refs
			// every idle tick (docs/DESIGN.md, "Automatic push and
			// pull"). A tick with changes waiting doesn't, so a push
			// isn't acted on before the edits and commits that went
			// with it are recorded.
			for _, w := range a.eng.AutoDispatch(ctx, project, ref.Path) {
				a.diag("pair-tree: warning: %s", w)
			}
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
	data, _ := json.Marshal([]any{st.Local, st.Remote, st.Rescued, st.Pending, st.SyncedSeq, st.HeadSeq, st.Commit})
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
	// The path may not exist (a conflict whose ours side is absent),
	// nor its folders: resolve the nearest folder that does.
	dir, rest := filepath.Dir(abs), filepath.Base(abs)
	parent, err := filepath.EvalSymlinks(dir)
	for errors.Is(err, fs.ErrNotExist) && dir != filepath.Dir(dir) {
		dir, rest = filepath.Dir(dir), filepath.Join(filepath.Base(dir), rest)
		parent, err = filepath.EvalSymlinks(dir)
	}
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(top, filepath.Join(parent, rest))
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
write back; the worktree's unresolved conflicts, and the conflicted files
changed on disk, which no sync records until they are resolved; and the
owner thread's open turn, tool windows and agent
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
			} else if st.ReservedBy != "" {
				fmt.Fprintf(&b, "the worktree is held by an unfinished revert (%s) until it finishes\n", st.ReservedBy)
			}
			if c := st.Claim; c != nil {
				fmt.Fprintf(&b, "claimed for thread %s (a shared fork) until %s: the next agent session started here records it\n",
					c.Thread, c.Expires.Local().Format(time.Kitchen))
			}
			writeThreadStatus(&b, st)
			writeGuestStatus(&b, st)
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
			if len(st.Conflicts) > 0 {
				fmt.Fprintf(&b, "unresolved conflicts (pair-tree resolve PATH):\n")
				for _, c := range st.Conflicts {
					fmt.Fprintf(&b, "  %s (%s)", c.Path, c.Kind)
					if c.Theirs != "" {
						fmt.Fprintf(&b, ", the other side in %s", c.Theirs)
					}
					if g := c.Commits; g != nil {
						fmt.Fprintf(&b, ", submodule commits: ours %s, theirs %s, base %s", orDash(short(g.Ours)), orDash(short(g.Theirs)), orDash(short(g.Base)))
					}
					fmt.Fprintln(&b)
				}
			}
			if len(st.Unrecorded) > 0 {
				fmt.Fprintf(&b, "changed while conflicted (not recorded until the conflict is resolved):\n")
				for _, p := range st.Unrecorded {
					fmt.Fprintf(&b, "  %s\n", p)
				}
			}
			if len(st.Awaiting) > 0 {
				fmt.Fprintf(&b, "submodules awaiting the worktree's commit (Pairtree never switches one):\n")
				for _, aw := range st.Awaiting {
					fmt.Fprintf(&b, "  %s\n", aw.Advice())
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
			if st.HeadMoved {
				fmt.Fprintf(&b, "HEAD moved to %s: the next sync records the new commits\n", short(st.Commit))
			}
			if len(st.Local) == 0 && len(st.Remote) == 0 && len(st.Rescued) == 0 && st.Pending == nil && !st.HeadMoved {
				fmt.Fprintf(&b, "nothing to sync\n")
			}
			if st.Auto != nil {
				writeAutoStatus(&b, st.Auto)
			}
			_, err = fmt.Fprint(a.stdout, b.String())
			return err
		},
	}
}
