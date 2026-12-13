package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/store"
)

func (a *app) threadReviewCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "review",
		Short: "Review a thread's work in a thread of its own: a guide, verdicts",
		Long: `A review thread is a fork of the thread it reviews, with one worktree:
the reviewed files, where the reviewer's suggested changes are recorded
as anyone's edits are (pair-tree worktree mount makes a checkout of it).
Its records are notes in its conversation:

  start    what it reviews: a thread at an event, and the state of that
           thread's worktree there (the base)
  guide    a change guide, in its writer's words: what the change is
           for, what changed, where to look
  verdict  approve or request-changes, with the reasons and the two
           states it is about: the base, and the state of the review's
           worktree it was given on

A verdict also leaves a note in the reviewed thread that points at it,
so pair-tree thread show and pair-tree blame --why show it there.
pair-tree thread review apply merges the changes a verdict was given
on into the reviewed thread's worktree.

Pairtree writes none of a guide or a verdict and calls nothing to get
one: a person or an agent supplies the text.`,
	}
	cmd.AddCommand(a.reviewStartCommand(), a.reviewGuideCommand(), a.reviewVerdictCommand(), a.reviewApplyCommand(), a.reviewShowCommand())
	return cmd
}

// readText returns the text an argument names: itself, or stdin's for
// "-" (at most MaxNoteText bytes), with line ends as a note holds them.
func (a *app) readText(cmd *cobra.Command, arg, what string) (string, error) {
	text := arg
	if arg == "-" {
		data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), engine.MaxNoteText+1))
		if err != nil {
			return "", fmt.Errorf("reading %s from stdin: %w", what, err)
		}
		if len(data) > engine.MaxNoteText {
			return "", fmt.Errorf("%s has at most %d bytes", what, engine.MaxNoteText)
		}
		text = strings.TrimRight(string(data), "\r\n")
	}
	return strings.ReplaceAll(text, "\r\n", "\n"), nil
}

func (a *app) reviewStartCommand() *cobra.Command {
	var name, author, guide string
	var at int64
	cmd := &cobra.Command{
		Use:   "start [T] [--at EVENT] [--guide FILE|-] [--name N]",
		Short: "Start a review of a thread",
		Long: `Start a review of thread T at event EVENT (default: now): a fork of T
that is a review thread. T must own exactly one worktree at that point;
the review's worktree starts from that worktree's state there, which is
the state reviewed.

Reviewing now syncs T's checkouts first, and refuses if one can't be
synced (while an agent's tool runs, say): a review never starts from a
state that misses edits on disk.

--guide reads a change guide from a file, or from stdin for "-";
pair-tree thread review guide adds or replaces it later. --name names
the review thread (default: T's title, marked as a review).

Prints the review thread's ID.`,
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
			opts := engine.ReviewOptions{Name: name, Author: author}
			if cmd.Flags().Changed("at") {
				opts.At = &at
			}
			if cmd.Flags().Changed("guide") {
				opts.HasGuide = true
				if guide == "-" {
					opts.Guide, err = a.readText(cmd, "-", "a change guide")
				} else {
					opts.Guide, err = readGuideFile(guide)
				}
				if err != nil {
					return err
				}
			}
			res, err := a.eng.StartReview(cmd.Context(), id, opts)
			if res != nil {
				for i := range res.Synced {
					a.reportSync(&res.Synced[i])
				}
				for _, w := range res.Warnings {
					a.diag("warning: %s", w)
				}
			}
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(res)
			}
			w := res.Worktrees[0]
			a.diag("reviewing %s at #%d as %s: %s at record %d, forked as %s", id, res.Thread.Parent.Event, res.Thread.ID,
				w.From.Worktree, w.From.Seq, w.Worktree)
			a.diag("pair-tree worktree mount %s makes a checkout for suggested changes", w.Worktree)
			_, err = fmt.Fprintln(a.stdout, res.Thread.ID)
			return err
		},
	}
	cmd.Flags().Int64Var(&at, "at", 0, "the event to review at (default: now)")
	cmd.Flags().StringVar(&guide, "guide", "", `a file with the change guide ("-": stdin)`)
	cmd.Flags().StringVar(&name, "name", "", "the review thread's title")
	cmd.Flags().StringVar(&author, "author", "", "who starts the review (default: Git's user.name)")
	return cmd
}

// readGuideFile reads a change guide from a file, of at most
// MaxNoteText bytes.
func readGuideFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, engine.MaxNoteText+1))
	if err != nil {
		return "", err
	}
	if len(data) > engine.MaxNoteText {
		return "", fmt.Errorf("a change guide has at most %d bytes: %s has more", engine.MaxNoteText, path)
	}
	return strings.ReplaceAll(strings.TrimRight(string(data), "\r\n"), "\r\n", "\n"), nil
}

// reviewArgs splits a review command's arguments into the review
// thread, if the first names one, and the rest.
func reviewArgs(args []string) (string, []string) {
	if len(args) > 0 && store.HasPrefix(args[0], store.PrefixThread) {
		return args[0], args[1:]
	}
	return "", args
}

func (a *app) reviewGuideCommand() *cobra.Command {
	var author string
	cmd := &cobra.Command{
		Use:   "guide [R] [TEXT|-]",
		Short: "Add or replace a review's change guide",
		Long: `Record a change guide in review thread R: what the change is for, what
changed and where to look, in its writer's words (from stdin when TEXT
is omitted or "-"). The latest guide is the review's; earlier ones stay
in its conversation.`,
		Args: cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			arg, rest := reviewArgs(args)
			if len(rest) > 1 {
				return errors.New("give the guide as one argument, or on stdin")
			}
			id, err := a.threadFor(arg, "give a review thread R")
			if err != nil {
				return err
			}
			src := "-"
			if len(rest) == 1 {
				src = rest[0]
			}
			text, err := a.readText(cmd, src, "a change guide")
			if err != nil {
				return err
			}
			ev, err := a.eng.AddReviewGuide(cmd.Context(), id, text, author)
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(ev)
			}
			_, err = fmt.Fprintf(a.stdout, "guide recorded as #%d in %s\n", ev.Seq, id)
			return err
		},
	}
	cmd.Flags().StringVar(&author, "author", "", "who wrote it (default: Git's user.name)")
	return cmd
}

func (a *app) reviewVerdictCommand() *cobra.Command {
	var opts engine.VerdictOptions
	var at int64
	cmd := &cobra.Command{
		Use:   "verdict [R] approve|request-changes [--at SEQ] [TEXT|-]",
		Short: "Give a verdict in a review",
		Long: `Record a verdict in review thread R: approve or request-changes, the
reasons (TEXT; "-" reads stdin; it may be omitted), and the two states
it is about: the state reviewed, and the state of the review's worktree,
with whatever changes the reviewer suggests, at record SEQ.

--at names the record the reviewer looked at (pair-tree worktree diff
and pair-tree worktree exec show and run a recorded state). Without it
the verdict is on the worktree's recorded head, and is refused while a
checkout of it has changes no sync has recorded.

The reviewed thread gets a note that points at the verdict (label
"review", reference R#EVENT) unless --no-note. If that note can't be
added the verdict stands, and the command to add it later is printed.`,
		Args: cobra.RangeArgs(1, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			arg, rest := reviewArgs(args)
			if len(rest) == 0 || len(rest) > 2 {
				return errors.New("give a verdict, approve or request-changes, and at most one text")
			}
			id, err := a.threadFor(arg, "give a review thread R")
			if err != nil {
				return err
			}
			opts.Decision = rest[0]
			if len(rest) == 2 {
				if opts.Text, err = a.readText(cmd, rest[1], "a verdict's text"); err != nil {
					return err
				}
			}
			if cmd.Flags().Changed("at") {
				opts.At = &at
			}
			res, err := a.eng.AddVerdict(cmd.Context(), id, opts)
			if err != nil {
				return err
			}
			if res.NoteError != "" {
				a.diag("warning: the verdict is recorded, but %s has no note of it: %s", res.Of, res.NoteError)
				a.diag("to add it: pair-tree thread note %s --kind review --ref %s %s", res.Of, shellQuote(res.NoteRef), shellQuote(res.NoteText))
			}
			if a.json {
				return a.printJSON(res)
			}
			_, err = fmt.Fprintf(a.stdout, "%s recorded as %s#%d: on %s@%d, reviewing %s@%d\n", opts.Decision, id, res.Event.Seq,
				res.Candidate.Worktree, res.Candidate.Seq, res.Base.Worktree, res.Base.Seq)
			return err
		},
	}
	cmd.Flags().Int64Var(&at, "at", 0, "the record of the review's worktree the verdict is on (default: its recorded head)")
	cmd.Flags().StringVar(&opts.Author, "author", "", "who gives the verdict (default: Git's user.name)")
	cmd.Flags().BoolVar(&opts.NoNote, "no-note", false, "leave the reviewed thread without a note of the verdict")
	return cmd
}

func (a *app) reviewApplyCommand() *cobra.Command {
	var opts engine.MergeOptions
	cmd := &cobra.Command{
		Use:   "apply [R|R#EVENT]",
		Short: "Merge the changes a verdict was given on into the reviewed thread",
		Long: `Merge review R's suggested changes into the worktree of the thread it
reviews: the review's worktree at the record the verdict pinned, not at
its head, so what is merged is what the verdict was given on, whatever
was recorded in the review's worktree since.

R#EVENT names a verdict by its event in the review thread, which is the
reference of the note the verdict left in the reviewed thread; R alone,
or nothing in a checkout of the review's worktree, means the review's
last verdict.

It is pair-tree worktree merge with that source: the reviewed thread's
checkouts are synced first and get the result, conflicts are recorded
for pair-tree resolve, and blame credits the merged lines to whoever
wrote them in the review's worktree. The review's checkouts aren't
synced: nothing they hold is merged. It refuses if R isn't a review, if
the verdict isn't one of R's own, or if the reviewed thread no longer
owns the worktree reviewed.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			arg, event := "", int64(0)
			if len(args) > 0 {
				arg = args[0]
				if id, n, ok := strings.Cut(arg, "#"); ok {
					// A verdict named in full or not at all: no thread
					// is guessed for an event number.
					seq, err := strconv.ParseInt(n, 10, 64)
					if err != nil || seq < 1 || engine.CheckThreadID(id) != nil {
						return fmt.Errorf("%q: a verdict is named R#EVENT, as in thread_7k2m9q4x1c0p#9", args[0])
					}
					arg, event = id, seq
				}
			}
			id, err := a.threadFor(arg, "give a review thread R, or a verdict R#EVENT")
			if err != nil {
				return err
			}
			res, err := a.eng.ApplyVerdict(cmd.Context(), id, event, opts)
			if res == nil {
				return err
			}
			a.diag("applying %s by %s (%s#%d) to %s", res.Verdict.Decision, printable(res.Verdict.Author), id, res.Verdict.Event, res.Of)
			return a.reportMerge(res.Merge, err, res)
		},
	}
	cmd.Flags().StringVar(&opts.Author, "author", "", "the person the merge is attributed to (default: Git's user.name)")
	cmd.Flags().StringVar(&opts.Agent, "agent", "", "the agent the merge is attributed to")
	return cmd
}

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (a *app) reviewShowCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "show [R]",
		Short: "Show a review: what it reviews, its guide and its verdicts",
		Long: `Show review thread R: the thread and state it reviews, its worktree,
whether either changed since, the latest change guide and every verdict
(the last one stands). pair-tree thread show R shows the whole
conversation.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			arg := ""
			if len(args) > 0 {
				arg = args[0]
			}
			id, err := a.threadFor(arg, "give a review thread R")
			if err != nil {
				return err
			}
			rv, err := a.eng.Review(id)
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(rv)
			}
			var b strings.Builder
			b.WriteString(reviewLine(rv))
			if rv.BaseHead > rv.Base.Seq {
				fmt.Fprintf(&b, "%s has changed since: it is at record %d\n", rv.Base.Worktree, rv.BaseHead)
			}
			if rv.Head >= 0 {
				fmt.Fprintf(&b, "%s is at record %d\n", rv.Candidate, rv.Head)
			}
			if g := rv.Guide; g != nil {
				fmt.Fprintf(&b, "\nguide by %s (#%d, %s):\n%s", printable(g.Author), g.Event, g.Time.Local().Format("2006-01-02 15:04"), indentText(g.Text, "    "))
			}
			if len(rv.Verdicts) == 0 {
				b.WriteString("\nno verdict yet\n")
			}
			for _, v := range rv.Verdicts {
				fmt.Fprintf(&b, "\n%s by %s (#%d, %s) on %s@%d\n%s", v.Decision, printable(v.Author), v.Event,
					v.Time.Local().Format("2006-01-02 15:04"), v.Candidate.Worktree, v.Candidate.Seq, indentText(v.Text, "    "))
			}
			_, err = io.WriteString(a.stdout, b.String())
			return err
		},
	}
}

// reviewLine says what a review reviews, in one line.
func reviewLine(rv *engine.Review) string {
	return fmt.Sprintf("a review of %s#%d: %s at record %d, with suggested changes in %s\n",
		rv.Of.Thread, rv.Of.Event, rv.Base.Worktree, rv.Base.Seq, rv.Candidate)
}
