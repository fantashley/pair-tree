package cli

import (
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/fantashley/pair-tree/internal/engine"
)

func (a *app) gcCommand() *cobra.Command {
	var opts engine.GCOptions
	cmd := &cobra.Command{
		Use:   "gc [--dry-run] [--grace DUR] [--wait DUR]",
		Short: "Delete the blobs nothing references",
		Long: `Delete the stored file contents (blobs) that no worktree's history and no
checkout references any more: those of deleted threads, and of syncs and
creates that died before recording them. History is never deleted:
tombstoned worktrees stay, and so does everything blame and merges use.

gc marks what is referenced while other commands run, then takes the
blob guard exclusive (commands wait meanwhile; --wait bounds how long gc
waits for it), catches up with what changed, and sweeps. It deletes
nothing when it finds damage: a damaged log or document, or a blob that
history needs and the store doesn't hold.

Run it only once no pair-tree older than gc is running (a long-running
watch, say), since those don't take the blob guard.

--dry-run reports what would go, without the exclusive guard: an
estimate. --grace DUR keeps unreferenced blobs modified less than DUR ago.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			res, err := a.eng.GC(cmd.Context(), opts)
			for _, w := range res.Warnings {
				a.diag("warning: %s", w)
			}
			for _, m := range res.Missing {
				a.diag("missing: blob %s, named by %s", m.Hash, missingWhere(m))
			}
			if err != nil && (errors.Is(err, engine.ErrGCBusy) || errors.Is(err, engine.ErrGCDamaged)) && a.json {
				if perr := a.printJSON(res); perr != nil {
					return perr
				}
			}
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(res)
			}
			verb := "removed"
			if res.DryRun {
				verb = "would remove"
			}
			fmt.Fprintf(a.stdout, "%s %d %s (%s) of %d; %d referenced\n", verb, res.Removed,
				plural(res.Removed, "blob", "blobs"), sizeString(res.RemovedBytes), res.Blobs, res.Referenced)
			fmt.Fprintf(a.stdout, "read %d %s, %d %s, %d %s (%d with a pending sync)\n",
				res.Worktrees, plural(res.Worktrees, "worktree", "worktrees"),
				res.Tombstones, plural(res.Tombstones, "tombstone", "tombstones"),
				res.Checkouts, plural(res.Checkouts, "checkout", "checkouts"), res.PendingSyncs)
			if res.KeptByGrace > 0 {
				fmt.Fprintf(a.stdout, "kept %d unreferenced %s younger than %s\n", res.KeptByGrace, plural(res.KeptByGrace, "blob", "blobs"), opts.Grace)
			}
			if res.TempRemoved > 0 {
				fmt.Fprintf(a.stdout, "%s %d temporary %s\n", verb, res.TempRemoved, plural(res.TempRemoved, "file", "files"))
			}
			if !res.DryRun {
				fmt.Fprintf(a.stdout, "held the blob guard for %s\n", res.Locked.Round(time.Millisecond))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "report what would go, deleting nothing")
	cmd.Flags().DurationVar(&opts.Grace, "grace", 0, "keep unreferenced blobs modified less than this long ago")
	cmd.Flags().DurationVar(&opts.Wait, "wait", engine.DefaultGCWait, "how long to wait for the blob guard")
	return cmd
}

func missingWhere(m engine.MissingBlob) string {
	switch {
	case m.Checkout != "":
		return fmt.Sprintf("checkout %s (%s) at %s", m.Checkout, m.Source, m.Path)
	case m.Source == "edit":
		return fmt.Sprintf("worktree %s record %d at %s", m.Worktree, m.Seq, m.Path)
	}
	return fmt.Sprintf("worktree %s start.json at %s", m.Worktree, m.Path)
}

// sizeString formats a byte count.
func sizeString(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
