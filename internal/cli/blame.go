package cli

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/fantashley/pair-tree/internal/engine"
)

func (a *app) blameCommand() *cobra.Command {
	var lines, revision string
	cmd := &cobra.Command{
		Use:   "blame FILE [-L A,B] [--revision REV]",
		Short: "Show which edit, agent or person, and conversation wrote each line",
		Long: `Show, for each line of FILE, the recorded edit that last wrote it: who
made it (a person or an agent), the thread and the event (its last message
before the edit: the turn of the conversation), the worktree and record,
and when.

FILE is a file in a checkout, as it is on disk. Its history is replayed
line by line from the worktree's records: renames are followed, a fork's
lines continue in the worktree it was forked from, lines a merge took
from another worktree are credited to that worktree's edits, and lines a
revert restored to the edits that first wrote them. Lines from before
Pairtree recorded the file are git-only, shown with the commit git blame
gives them; lines on disk that no sync has recorded are unrecorded.

--revision REV blames the file as Git commit REV has it, in any folder of
the project: git blame gives each line's commit, and a commit a sync
recorded leads to the edit that wrote the line. A commit that rewrote
recorded ones (a squash or rebase merge, a cherry-pick) is followed to
them when its changes match theirs exactly, or through its alias (see
"commit alias"); --json names the commit followed. Lines of other
commits no sync recorded are git-only.

-L A,B shows lines A to B only (A, alone or with a trailing comma, shows
from A to the end).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts := engine.BlameOptions{Revision: revision}
			if lines != "" {
				var err error
				if opts.Start, opts.End, err = parseLines(lines); err != nil {
					return err
				}
			}
			res, err := a.eng.Blame(cmd.Context(), args[0], opts)
			if err != nil {
				return err
			}
			for _, w := range res.Warnings {
				a.diag("warning: %s", w)
			}
			if a.json {
				return a.printJSON(res)
			}
			return writeBlame(a, res)
		},
	}
	cmd.Flags().StringVarP(&lines, "lines", "L", "", "show lines A to B only (A,B)")
	cmd.Flags().StringVar(&revision, "revision", "", "blame the file as this Git commit has it")
	return cmd
}

// parseLines parses -L's A,B (or A, or A,).
func parseLines(s string) (start, end int, err error) {
	as, bs, comma := strings.Cut(s, ",")
	bad := fmt.Errorf("-L %q: want A,B with 1 <= A <= B", s)
	if start, err = strconv.Atoi(as); err != nil || start < 1 {
		return 0, 0, bad
	}
	if comma && bs != "" {
		if end, err = strconv.Atoi(bs); err != nil || end < start {
			return 0, 0, bad
		}
	}
	return start, end, nil
}

// writeBlame prints one line per file line: who, where, when, the line
// number and the text.
func writeBlame(a *app, res *engine.BlameResult) error {
	type row struct{ who, where, when string }
	rows := make([]row, len(res.Lines))
	var ww, wh, wn int
	for i, l := range res.Lines {
		var r row
		switch {
		case l.Edit != nil:
			ed := l.Edit
			r.who = ed.Author.String()
			if ed.Origin != engine.OriginSync {
				r.who += " (" + ed.Origin + ")"
			}
			r.where = fmt.Sprintf("%s@%d", ed.Worktree, ed.Seq)
			// An edit made in a turn names the thread and the turn's
			// prompt; any other, the record.
			if ed.Thread != "" && ed.Event != nil {
				r.where = fmt.Sprintf("%s#%d", ed.Thread, *ed.Event)
			}
			if ed.Guest {
				r.who += " (guest)"
			}
			r.when = ed.Time.Local().Format("2006-01-02 15:04")
		case l.Status == engine.BlameUnrecorded:
			r.who, r.where, r.when = "unrecorded", "-", "-"
		case l.Commit != nil:
			r.who = l.Commit.Author
			r.where = "git " + short(l.Commit.Commit)
			r.when = l.Commit.Time.Local().Format("2006-01-02 15:04")
		default:
			r.who, r.where, r.when = "-", "git-only", "-"
		}
		rows[i] = r
		ww = max(ww, utf8.RuneCountInString(r.who))
		wh = max(wh, utf8.RuneCountInString(r.where))
		wn = max(wn, len(strconv.Itoa(l.Line)))
	}
	var b strings.Builder
	for i, l := range res.Lines {
		r := rows[i]
		fmt.Fprintf(&b, "%s  %s  %-16s %*d) %s\n", pad(r.who, ww), pad(r.where, wh), r.when, wn, l.Line, l.Text)
	}
	_, err := a.stdout.Write([]byte(b.String()))
	return err
}

func pad(s string, n int) string {
	return s + strings.Repeat(" ", max(0, n-utf8.RuneCountInString(s)))
}
