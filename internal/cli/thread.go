package cli

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/store"
)

// threadFor returns the thread a command works on: arg if it isn't
// empty, else $PAIRTREE_THREAD, else the owner of the checkout that
// contains the current folder. hint says how to name one.
func (a *app) threadFor(arg, hint string) (string, error) {
	id := arg
	if id == "" {
		id = os.Getenv("PAIRTREE_THREAD")
	}
	if id != "" {
		return id, engine.CheckThreadID(id)
	}
	w, ref, err := a.eng.FindCheckout(".")
	if err != nil && !errors.Is(err, engine.ErrNotFound) {
		return "", err
	}
	if err != nil {
		return "", fmt.Errorf("%s, set $PAIRTREE_THREAD, or run it in a checkout whose worktree a thread owns", hint)
	}
	if w.Owner == "" {
		return "", fmt.Errorf("%s or set $PAIRTREE_THREAD: the worktree %s of the checkout at %s has no owner thread", hint, w.ID, ref.Path)
	}
	return w.Owner, nil
}

func (a *app) threadCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "thread",
		Short: "Create, show, append to, search, revert, fork, review and delete threads",
		Long: `A thread is a conversation with an agent, recorded with the heads of the
worktrees it owns at every message.

Commands that take a thread T default, when T is omitted, to
$PAIRTREE_THREAD, else to the owner thread of the checkout that contains
the current folder.`,
	}
	cmd.AddCommand(a.threadCreateCommand(), a.threadListCommand(), a.threadShowCommand(),
		a.threadAppendCommand(), a.threadNoteCommand(), a.threadSearchCommand(), a.threadAskCommand(), a.threadRevertCommand(), a.threadForkCommand(), a.threadReviewCommand(), a.threadClaimCommand(), a.threadUndoCommand(),
		a.threadRenameCommand(), a.threadArchiveCommand(true), a.threadArchiveCommand(false), a.threadDeleteCommand())
	return cmd
}

func (a *app) threadCreateCommand() *cobra.Command {
	var opts engine.ThreadOptions
	cmd := &cobra.Command{
		Use:   "create [--title T] [--prompt P] [--worktree REF]",
		Short: "Make a new thread",
		Long: `Make a new thread and print its ID.

--worktree attaches a worktree that no thread owns. --prompt appends the
first message, from the person --author names (default: Git's
user.name), after syncing the worktree's checkouts; without --title, its
first line is the title.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			res, err := a.eng.CreateThread(cmd.Context(), opts)
			if res != nil && res.Message != nil {
				a.reportAppend(res.Message)
			}
			if err != nil {
				if res != nil {
					a.diag("thread %s was made, but not finished", res.Thread.ID)
				}
				return err
			}
			if res.Attached != "" {
				a.diag("attached %s to %s", res.Attached, res.Thread.ID)
			}
			if a.json {
				return a.printJSON(res)
			}
			_, err = fmt.Fprintln(a.stdout, res.Thread.ID)
			return err
		},
	}
	cmd.Flags().StringVar(&opts.Title, "title", "", "the thread's title")
	cmd.Flags().StringVar(&opts.Prompt, "prompt", "", "the first message, from the person")
	cmd.Flags().StringVar(&opts.Author, "author", "", "who wrote the prompt (default: Git's user.name)")
	cmd.Flags().StringVar(&opts.Worktree, "worktree", "", "a worktree to attach")
	return cmd
}

// printThreads writes thread summaries as a table, or JSON.
func (a *app) printThreads(ts []engine.ThreadSummary) error {
	if a.json {
		if ts == nil {
			ts = []engine.ThreadSummary{}
		}
		return a.printJSON(ts)
	}
	if len(ts) == 0 {
		return nil
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "THREAD\tUPDATED\tFOLDER\tTITLE")
	for _, t := range ts {
		title := t.Title
		if title == "" {
			title = untitled(t.Folders)
		}
		title = printable(title)
		if t.Reverting {
			title = strings.TrimSpace(title + " (reverting)")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", t.ID, t.Updated.Local().Format("2006-01-02 15:04"),
			orDash(printable(folders(t.Folders))), orDash(title))
	}
	return tw.Flush()
}

func (a *app) threadListCommand() *cobra.Command {
	var archived bool
	cmd := &cobra.Command{
		Use:   "list [--archived]",
		Short: "List threads, most recently updated first",
		Long: `List the threads that aren't archived, most recently updated first; with
--archived, list the archived ones instead.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ts, err := a.eng.ListThreads(archived)
			if err != nil {
				return err
			}
			return a.printThreads(ts)
		},
	}
	cmd.Flags().BoolVar(&archived, "archived", false, "list archived threads instead")
	return cmd
}

// parseRange parses --messages: A-B, A-, -B or A.
func parseRange(s string) (from, to int64, err error) {
	bad := fmt.Errorf("--messages %q: want A-B, A-, -B or A (event numbers)", s)
	a, b, isRange := strings.Cut(s, "-")
	num := func(x string, def int64) (int64, error) {
		if x == "" {
			return def, nil
		}
		n, err := strconv.ParseInt(x, 10, 64)
		if err != nil || n < 1 {
			return 0, bad
		}
		return n, nil
	}
	if from, err = num(a, 1); err != nil {
		return 0, 0, err
	}
	if !isRange {
		if a == "" {
			return 0, 0, bad
		}
		return from, from, nil
	}
	if a == "" && b == "" {
		return 0, 0, bad
	}
	if to, err = num(b, 1<<62); err != nil {
		return 0, 0, err
	}
	if to < from {
		return 0, 0, bad
	}
	return from, to, nil
}

// Formats of thread show.
const (
	formatTranscript = "transcript"
	formatMessages   = "messages"
	formatProse      = "prose"
	formatJSON       = "json"
	// A model writes these two (llm.go).
	formatSummarize  = engine.LLMSummarize
	formatHighlights = engine.LLMHighlights
)

func (a *app) threadShowCommand() *cobra.Command {
	var format, messages string
	var all bool
	var model modelFlags
	cmd := &cobra.Command{
		Use:   "show [T] [--format transcript|messages|prose|json|summarize|highlights] [--messages A-B] [--all]",
		Short: "Show a thread's conversation",
		Long: `Show thread T's events. Events are numbered 1, 2, 3… in the order they
were recorded.

Formats:
  transcript  every event: messages with their role, author, time and the
              heads of the thread's worktrees, and attaches, detaches
              and reverts (the default)
  messages    the messages only, each under a numbered header
  prose       the messages only, as "Role (author): text" paragraphs
  json        the thread and its events (also --json)
  summarize   a summary written by a language model: what was asked
              for, what was done, what is left open
  highlights  the key decisions and results, written by a model

--messages A-B shows only events A to B (A-, -B and A work too). A revert
hides the events after the one it went back to; --all shows them, marked
as hidden.

summarize and highlights hand a request to the command you chose for
the thread's project on this machine (pair-tree llm set); without one
they send nothing. The request holds the text of the thread's messages
by the person and by agents, each cut to --excerpt-bytes, the latest
that fit --max-bytes: no notes or other system messages, nothing a
revert hid, no files, no edits, no names. --preview prints exactly that
request and sends nothing. Otherwise the request is shown and you are
asked before it is sent; where nobody can be asked (no terminal),
--send is needed. The answer is printed as text: nothing in it is run
or recorded, and each THREAD#EVENT it cites is checked against what
was sent. It is written anew each time and stored nowhere.`,
		Args: cobra.MaximumNArgs(1),
		// The formats a model writes only read PairDB, and open it so.
		Annotations: map[string]string{opensStore: "yes"},
		RunE: func(cmd *cobra.Command, args []string) error {
			byModel := format == formatSummarize || format == formatHighlights
			open := a.openDefault
			if byModel {
				open = a.openReadOnly
			}
			if err := open(); err != nil {
				return err
			}
			arg := ""
			if len(args) > 0 {
				arg = args[0]
			}
			id, err := a.threadFor(arg, "give a thread T")
			if err != nil {
				return err
			}
			if a.json && !byModel {
				format = formatJSON
			}
			switch format {
			case formatTranscript, formatMessages, formatProse, formatJSON, formatSummarize, formatHighlights:
			default:
				return fmt.Errorf("--format %q: want transcript, messages, prose, json, summarize or highlights", format)
			}
			var from, to int64 = 1, 1 << 62
			if messages != "" {
				if from, to, err = parseRange(messages); err != nil {
					return err
				}
			}
			if byModel {
				if all {
					return fmt.Errorf("--format %s never sends what a revert hid: give it without --all", format)
				}
				return a.showModel(cmd, id, format, from, to, &model)
			}
			if flag := model.set(cmd); flag != "" {
				return fmt.Errorf("%s goes with --format summarize or highlights", flag)
			}
			t, err := a.eng.Thread(id)
			if err != nil {
				return err
			}
			events, err := a.eng.Events(id)
			if err != nil {
				return err
			}
			reverting, err := a.eng.Reverting(id)
			if err != nil {
				return err
			}
			if reverting {
				a.diag("thread %s has an unfinished revert: `pair-tree thread revert %s` resumes it", id, id)
			}
			visible := map[int64]bool{}
			for _, ev := range engine.Visible(events) {
				visible[ev.Seq] = true
			}
			type shown struct {
				engine.Event
				Hidden bool `json:"hidden,omitempty"`
			}
			var out []shown
			for _, ev := range events {
				if ev.Seq < from || ev.Seq > to || !all && !visible[ev.Seq] {
					continue
				}
				if (format == formatMessages || format == formatProse) && ev.Kind != engine.EventMessage {
					continue
				}
				out = append(out, shown{ev, !visible[ev.Seq]})
			}
			var guests []engine.GuestEdits
			if format == formatJSON || format == formatTranscript {
				if guests, err = a.eng.GuestEditsOf(id, time.Time{}); err != nil {
					return err
				}
			}
			if format == formatJSON {
				if out == nil {
					out = []shown{}
				}
				return a.printJSON(struct {
					Thread    *engine.Thread      `json:"thread"`
					Reverting bool                `json:"reverting,omitempty"`
					Events    []shown             `json:"events"`
					Guests    []engine.GuestEdits `json:"guests,omitempty"`
				}{t, reverting, out, guests})
			}
			var b strings.Builder
			if format == formatTranscript {
				fmt.Fprintf(&b, "thread %s", t.ID)
				if t.Title != "" {
					fmt.Fprintf(&b, ": %s", t.Title)
				}
				if t.Archived {
					b.WriteString(" (archived)")
				}
				b.WriteString("\n")
				if len(t.Shares) > 0 {
					fmt.Fprintf(&b, "a shared fork: it works in %s as a guest\n", strings.Join(t.Shares, ", "))
				}
				switch rv, err := a.eng.Review(t.ID); {
				case err == nil:
					b.WriteString(reviewLine(rv))
				case !errors.Is(err, engine.ErrNotReview):
					return err
				}
			}
			for i, s := range out {
				hidden := ""
				if s.Hidden {
					hidden = " (hidden by a revert)"
				}
				switch format {
				case formatTranscript:
					b.WriteString("\n")
					writeTranscriptEvent(&b, s.Event, hidden)
				case formatMessages:
					if i > 0 {
						b.WriteString("\n")
					}
					if isNote(&s.Event) {
						fmt.Fprintf(&b, "#%d %s%s\n", s.Seq, noteHead(&s.Event), hidden)
						b.WriteString(noteBody(&s.Event, ""))
						break
					}
					fmt.Fprintf(&b, "#%d %s%s%s%s\n", s.Seq, s.Role, byAuthor(s.Author, s.Model), subagentOf(s.Event), hidden)
					b.WriteString(withNewline(s.Text))
				case formatProse:
					if i > 0 {
						b.WriteString("\n")
					}
					if isNote(&s.Event) {
						head := noteHead(&s.Event)
						fmt.Fprintf(&b, "%s%s%s:\n%s", strings.ToUpper(head[:1]), head[1:], hidden, noteBody(&s.Event, ""))
						break
					}
					role := strings.ToUpper(s.Role[:1]) + s.Role[1:]
					fmt.Fprintf(&b, "%s%s%s%s: %s", role, byAuthor(s.Author, s.Model), subagentOf(s.Event), hidden, withNewline(s.Text))
				}
			}
			if len(guests) > 0 {
				b.WriteString("\nedits recorded in other threads' (or detached) worktrees, as a guest:\n")
				for _, g := range guests {
					turn := "in no turn"
					if g.Event > 0 {
						turn = fmt.Sprintf("in turn #%d", g.Event)
					}
					fmt.Fprintf(&b, "  worktree %s: %d %s %s (records %d to %d)\n", g.Worktree, g.Edits, plural(g.Edits, "edit", "edits"), turn, g.First, g.Last)
				}
			}
			_, err = io.WriteString(a.stdout, b.String())
			return err
		},
	}
	cmd.Flags().StringVar(&format, "format", formatTranscript, "transcript, messages, prose, json, summarize or highlights")
	model.add(cmd, "summarize, highlights: ", "the project whose provider is used, when the thread has several")
	cmd.Flags().StringVar(&messages, "messages", "", "only events A to B (A-B, A-, -B or A)")
	cmd.Flags().BoolVar(&all, "all", false, "include events a revert hid")
	return cmd
}

func byAuthor(name, model string) string {
	if name == "" {
		return ""
	}
	if model != "" {
		name += ", " + model
	}
	return " (" + name + ")"
}

func withNewline(s string) string {
	if s == "" || strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}

func formatHeads(h engine.Heads) string {
	if len(h) == 0 {
		return "none"
	}
	var parts []string
	for _, id := range slices.Sorted(maps.Keys(h)) {
		parts = append(parts, fmt.Sprintf("%s@%d", id, h[id]))
	}
	return strings.Join(parts, ", ")
}

// subagentOf says whose report a background subagent's message is.
func subagentOf(ev engine.Event) string {
	if ev.Subagent == "" {
		return ""
	}
	if ev.Turn <= 0 {
		return fmt.Sprintf(" (subagent %s, launched in an unknown turn)", ev.Subagent)
	}
	return fmt.Sprintf(" (subagent %s, launched in turn #%d)", ev.Subagent, ev.Turn)
}

// noteHead is a note's one-line header: its label, author and
// reference. What a note says came from outside the conversation, and
// maybe from another machine: control characters are escaped.
func noteHead(ev *engine.Event) string {
	if r := engine.ReviewRecordOf(ev); r != nil {
		// A review's record: its reference is Pairtree's own line.
		head := fmt.Sprintf("review %s by %s", r.Kind, printable(ev.Author))
		if r.Kind == engine.ReviewStart {
			head += fmt.Sprintf(" · of %s#%d", r.Of.Thread, r.Of.Event)
		}
		if r.IsVerdict() {
			head += fmt.Sprintf(" · on %s@%d", r.Candidate.Worktree, r.Candidate.Seq)
		}
		if r.Base != nil {
			head += fmt.Sprintf(" · reviewing %s@%d", r.Base.Worktree, r.Base.Seq)
		}
		return head
	}
	head := fmt.Sprintf("note (%s) by %s", printable(ev.Label), printable(ev.Author))
	if ev.Ref != "" {
		head += " · " + printable(ev.Ref)
	}
	return head
}

// noteBody is a note's text, each line after indent, with control
// characters other than tabs escaped; "" for a note without text.
func noteBody(ev *engine.Event, indent string) string {
	if engine.ReviewRecordOf(ev) != nil {
		return indentText(engine.ReviewBody(ev), indent)
	}
	return indentText(ev.NoteBody(), indent)
}

// isNote reports whether the event is shown as a note: a note, or a
// review's record, which is one even in a copy without a note's fields
// (its text says so).
func isNote(ev *engine.Event) bool {
	return ev.IsNote() || engine.ReviewRecordOf(ev) != nil
}

// indentText is text with each line after indent and control
// characters other than tabs escaped, ending in a line end; "" for no
// text.
func indentText(text, indent string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	var b strings.Builder
	for line := range strings.SplitSeq(strings.TrimRight(text, "\r\n"), "\n") {
		b.WriteString(indent)
		for i, part := range strings.Split(strings.TrimSuffix(line, "\r"), "\t") {
			if i > 0 {
				b.WriteByte('\t')
			}
			b.WriteString(printable(part))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func writeTranscriptEvent(b *strings.Builder, ev engine.Event, hidden string) {
	when := ev.Time.Local().Format(time.DateTime)
	head := func() string {
		if ev.Head == nil {
			return ""
		}
		return fmt.Sprintf(" at seq %d", *ev.Head)
	}
	switch {
	case isNote(&ev):
		fmt.Fprintf(b, "#%d %s · %s · heads %s%s\n", ev.Seq, noteHead(&ev), when, formatHeads(ev.Heads), hidden)
		b.WriteString(noteBody(&ev, "    "))
		return
	}
	switch ev.Kind {
	case engine.EventMessage:
		fmt.Fprintf(b, "#%d %s%s%s · %s · heads %s%s\n", ev.Seq, ev.Role, byAuthor(ev.Author, ev.Model), subagentOf(ev), when, formatHeads(ev.Heads), hidden)
		for line := range strings.SplitSeq(strings.TrimSuffix(ev.Text, "\n"), "\n") {
			fmt.Fprintf(b, "    %s\n", line)
		}
	case engine.EventAttach:
		from := ""
		if ev.From != "" {
			from = " · handed over from " + ev.From
		}
		fmt.Fprintf(b, "#%d attached %s%s%s · %s%s\n", ev.Seq, ev.Worktree, head(), from, when, hidden)
	case engine.EventDetach:
		to := ""
		if ev.To != "" {
			to = " · handed over to " + ev.To + " (a new conversation)"
		}
		fmt.Fprintf(b, "#%d detached %s%s%s · %s%s\n", ev.Seq, ev.Worktree, head(), to, when, hidden)
	case engine.EventRevert:
		fmt.Fprintf(b, "#%d reverted to #%d · %s · heads %s%s\n", ev.Seq, ev.Target, when, formatHeads(ev.Heads), hidden)
		if len(ev.Detached) > 0 {
			fmt.Fprintf(b, "    detached %s\n", strings.Join(ev.Detached, ", "))
		}
		if len(ev.Guests) > 0 {
			fmt.Fprintf(b, "    guest edits left in %s\n", strings.Join(ev.Guests, ", "))
		}
		if len(ev.Left) > 0 {
			fmt.Fprintf(b, "    left alone %s\n", strings.Join(ev.Left, ", "))
		}
	default:
		fmt.Fprintf(b, "#%d %s · %s%s\n", ev.Seq, ev.Kind, when, hidden)
	}
}

// reportAppend writes what an append did besides the message to stderr.
func (a *app) reportAppend(ap *engine.Appended) {
	for i := range ap.Syncs {
		a.reportSync(&ap.Syncs[i])
	}
	for _, f := range ap.Failed {
		a.diag("warning: %s", f)
	}
	if ap.System != nil {
		a.diag("warning: the message was recorded with the heads as they were; event #%d says so", ap.System.Seq)
	}
}

func (a *app) threadAppendCommand() *cobra.Command {
	var opts engine.MessageOptions
	cmd := &cobra.Command{
		Use:   "append [T] --role user|agent [--author NAME] [TEXT]",
		Short: "Append a message to a thread",
		Long: `Append a message to thread T, with the heads of the worktrees it owns.
TEXT is read from stdin when it is omitted. With a single argument, it is
T if it is a thread ID, else TEXT.

--role user first syncs every checkout of the thread's worktrees as the
person --author names (default: Git's user.name), so the message's heads
include their edits. If a sync fails, the message is still recorded, with
the heads as they were, followed by a system event that says so.

--role agent records an agent's message without syncing; --author is the
agent's name (lowercase letters, digits, '-' and '_').

A thread with an unfinished revert refuses new messages.`,
		Args: cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			arg, text, hasText := "", "", false
			switch {
			case len(args) == 2:
				arg, text, hasText = args[0], args[1], true
			case len(args) == 1 && store.HasPrefix(args[0], store.PrefixThread):
				arg = args[0]
			case len(args) == 1:
				text, hasText = args[0], true
			}
			switch opts.Role {
			case engine.RoleUser:
				opts.Sync = true
			case engine.RoleAgent:
			case "":
				return errors.New("--role is required: user or agent")
			default:
				return fmt.Errorf("--role %q: want user or agent", opts.Role)
			}
			id, err := a.threadFor(arg, "give a thread T")
			if err != nil {
				return err
			}
			if !hasText {
				data, err := io.ReadAll(cmd.InOrStdin())
				if err != nil {
					return fmt.Errorf("reading the message from stdin: %w", err)
				}
				text = strings.TrimRight(string(data), "\r\n")
			}
			if strings.TrimSpace(text) == "" {
				return errors.New("empty message")
			}
			opts.Text = text
			res, err := a.eng.AppendMessage(cmd.Context(), id, opts)
			if res != nil {
				a.reportAppend(res)
			}
			if err != nil {
				return err
			}
			if a.json {
				err = a.printJSON(res)
			} else {
				_, err = fmt.Fprintf(a.stdout, "appended #%d to %s\n", res.Event.Seq, id)
			}
			if err != nil {
				return err
			}
			var made []string
			for i := range res.Syncs {
				made = append(made, res.Syncs[i].NewConflicts()...)
			}
			return conflictsMade(made)
		},
	}
	cmd.Flags().StringVar(&opts.Role, "role", "", "user or agent")
	cmd.Flags().StringVar(&opts.Author, "author", "", "who wrote it (default for user: Git's user.name)")
	return cmd
}

func (a *app) threadNoteCommand() *cobra.Command {
	var opts engine.NoteOptions
	cmd := &cobra.Command{
		Use:   "note [T] [--kind LABEL] [--ref REF] [--author NAME] [TEXT]",
		Short: "Record something from outside Pairtree in a thread",
		Long: `Add a note to thread T: a record of something that happened outside
Pairtree and shaped the work, where it happened in the conversation. A
review's verdict, a failed CI run, a ticket, a decision made in a call.

  pair-tree thread note --kind review --ref https://example.com/r/12 \
      "changes requested: the cache must be bounded"

--kind is a label in your own words (default "note"; one line of at most
64 characters), --ref names the thing itself (a URL, an ID, a commit: one
line of at most 2048 bytes), and TEXT says what matters about it (at most
64 KiB, without control characters other than line ends and tabs; read
from stdin when it is omitted and there is no --ref). A note
needs a text, a reference or both. --author says who or what wrote it
(default: Git's user.name).

Pairtree gives a note no meaning and knows no tool it may come from. A
note is recorded as a system message that opens no turn, with the heads
of the thread's worktrees as they are (nothing is synced), and changes
no file. thread show, the web UI's conversation and blame --why show it
where it falls, and search finds its text. With a single
argument, it is T if it is a thread ID, else TEXT.

A thread with an unfinished revert refuses notes, as it does messages.`,
		Args: cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			arg, text, hasText := "", "", false
			switch {
			case len(args) == 2:
				arg, text, hasText = args[0], args[1], true
			case len(args) == 1 && store.HasPrefix(args[0], store.PrefixThread):
				arg = args[0]
			case len(args) == 1:
				text, hasText = args[0], true
			}
			id, err := a.threadFor(arg, "give a thread T")
			if err != nil {
				return err
			}
			if !hasText && opts.Ref == "" {
				// One byte past the limit shows a text too long without
				// reading whatever is piped in to its end. Checked on
				// what was read, before anything is trimmed: nothing
				// that wasn't read is taken for the text's end.
				data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), engine.MaxNoteText+1))
				if err != nil {
					return fmt.Errorf("reading the note from stdin: %w", err)
				}
				if len(data) > engine.MaxNoteText {
					return fmt.Errorf("a note's text has at most %d bytes: put the rest where the reference leads", engine.MaxNoteText)
				}
				text = strings.TrimRight(string(data), "\r\n")
			}
			// Line ends as they are written here: a note holds no
			// carriage returns.
			opts.Text = strings.ReplaceAll(text, "\r\n", "\n")
			ev, err := a.eng.AddNote(cmd.Context(), id, opts)
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(ev)
			}
			_, err = fmt.Fprintf(a.stdout, "noted #%d in %s\n", ev.Seq, id)
			return err
		},
	}
	cmd.Flags().StringVar(&opts.Label, "kind", "", `what kind of thing the note is about, in your words (default "note")`)
	cmd.Flags().StringVar(&opts.Ref, "ref", "", "the thing itself: a URL, an ID, a commit")
	cmd.Flags().StringVar(&opts.Author, "author", "", "who or what wrote it (default: Git's user.name)")
	return cmd
}

func (a *app) threadRevertCommand() *cobra.Command {
	var to int64
	var author string
	cmd := &cobra.Command{
		Use:   "revert [T] [--to EVENT]",
		Short: "Revert a thread and its worktrees to an earlier event",
		Long: `Restore thread T and the worktrees it owns to the state recorded at event
EVENT (thread show numbers them; 0 is before the first).

The revert first syncs every checkout, so edits not yet synced are
recorded and can be recovered from history; then it appends revert edits
that turn each worktree back into its files at EVENT and writes them to
the checkouts. A worktree attached after EVENT is detached, its files
left alone; one detached since EVENT is left alone. The events after
EVENT are hidden from thread show (--all shows them).

Sessions bound to the thread before the revert are revoked: their tools
are blocked, and they record nothing. Start a new session to continue
from the reverted conversation.

It refuses while an agent's tool is running (stop the agent first), and
while a conflicted path has changes on disk that no sync records
(resolve the conflict first). There is no --force.

Without --to, it resumes an interrupted revert. While one is unfinished,
the thread can't change otherwise.`,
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
			opts := engine.RevertOptions{Author: author}
			if cmd.Flags().Changed("to") {
				opts.To = &to
			}
			res, err := a.eng.Revert(cmd.Context(), id, opts)
			if res != nil {
				a.reportRevert(res)
			}
			if err != nil {
				if res != nil && res.Op != "" {
					a.diag("the revert stopped; `pair-tree thread revert %s` resumes it", id)
				}
				return err
			}
			if a.json {
				return a.printJSON(res)
			}
			var b strings.Builder
			verb := "reverted"
			if res.Resumed {
				verb = "finished reverting"
			}
			fmt.Fprintf(&b, "%s %s to #%d", verb, id, res.Target)
			if res.Event != nil {
				fmt.Fprintf(&b, " (event #%d)", res.Event.Seq)
			}
			b.WriteString("\n")
			for _, w := range slices.Sorted(maps.Keys(res.Heads)) {
				fmt.Fprintf(&b, "restored %s at seq %d", w, res.Heads[w])
				if n, ok := res.Edits[w]; ok {
					fmt.Fprintf(&b, " (%d %s)", n, plural(n, "edit", "edits"))
				}
				b.WriteString("\n")
			}
			for _, w := range res.Detached {
				fmt.Fprintf(&b, "detached %s (attached after #%d); its files are left as they are\n", w, res.Target)
			}
			for _, w := range res.Left {
				fmt.Fprintf(&b, "left %s alone: the thread no longer owns it\n", w)
			}
			for _, w := range res.Guests {
				fmt.Fprintf(&b, "left %s alone: the thread wrote there as a guest after #%d, and its edits stay\n", w, res.Target)
			}
			if len(res.Guests) > 0 {
				fmt.Fprintf(&b, "`pair-tree thread undo %s --since %d` undoes those guest edits\n", id, res.Target)
			}
			b.WriteString("sessions started before the revert are revoked; start a new one to continue\n")
			_, err = io.WriteString(a.stdout, b.String())
			return err
		},
	}
	cmd.Flags().Int64Var(&to, "to", 0, "the event to revert to; omit it to resume an interrupted revert")
	cmd.Flags().StringVar(&author, "author", "", "who reverts (default: Git's user.name)")
	return cmd
}

// reportRevert writes what a revert did besides its result to stderr.
func (a *app) reportRevert(res *engine.RevertResult) {
	if c := res.Abandoned; c != nil {
		a.reportSync(&engine.SyncResult{Abandoned: c})
	}
	for i := range res.Captured {
		a.reportSync(&res.Captured[i])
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

func (a *app) threadSearchCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "search QUERY",
		Short: "Find threads",
		Long: `List the threads that match every part of QUERY, most recently updated
first. Words match the title or any message; "double quotes" group words.
Text matches ignore case. Qualifiers:

  title:TEXT        the title contains TEXT
  body:TEXT         a message contains TEXT
  model:TEXT        an agent's message names a model containing TEXT
  repo:TEXT         a worktree the thread owns or attached comes from a
                    project whose ID is TEXT, or whose identity (origin
                    URL or folder) or folder contains TEXT
  is:archived       archived threads, instead of the others
  after:DATE        the thread was created or recorded an event after DATE
  before:DATE       ... before DATE (with after:, both at once)
  wrote:PATH        the thread's recorded edits wrote, deleted or renamed
                    PATH (relative to the project's top folder)
  wrote:PATH#La-Lb  ... and changed a line from a to b

DATE is YYYY-MM-DD (local time; after: means after that day) or an RFC
3339 time. For wrote: with lines, an edit's changed lines are the span
from the first to the last line of its new contents that differs from
the old, so an edit with two changes far apart also matches the lines
between them; deleting the file matches any lines.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			q, err := engine.ParseQuery(strings.Join(args, " "))
			if err != nil {
				return err
			}
			ts, err := a.eng.SearchThreads(q)
			if err != nil {
				return err
			}
			return a.printThreads(ts)
		},
	}
}

func (a *app) threadRenameCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "rename [T] TITLE",
		Short: "Give a thread a new title",
		Long: `Give thread T the title TITLE (one line), recording the rename as a
system message in the thread. A thread takes its first prompt's title
only while it has none, so a renamed thread keeps its title. A thread
with an unfinished revert or delete can't be renamed.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			arg, title := "", args[len(args)-1]
			if len(args) == 2 {
				arg = args[0]
			}
			id, err := a.threadFor(arg, "give a thread T")
			if err != nil {
				return err
			}
			r, err := a.eng.RenameThread(cmd.Context(), id, title)
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(r)
			}
			if !r.Changed {
				_, err = fmt.Fprintf(a.stdout, "%s is already titled %q\n", id, r.Thread.Title)
				return err
			}
			_, err = fmt.Fprintf(a.stdout, "renamed %s to %q\n", id, r.Thread.Title)
			return err
		},
	}
}

func (a *app) threadArchiveCommand(archive bool) *cobra.Command {
	name, summary := "unarchive", "Bring an archived thread back into thread list"
	if archive {
		name, summary = "archive", "Hide a thread from thread list and search"
	}
	return &cobra.Command{
		Use:   name + " [T]",
		Short: summary,
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			arg := ""
			if len(args) > 0 {
				arg = args[0]
			}
			id, err := a.threadFor(arg, "give a thread T")
			if err != nil {
				return err
			}
			t, changed, err := a.eng.SetArchived(cmd.Context(), id, archive)
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(struct {
					Thread  *engine.Thread `json:"thread"`
					Changed bool           `json:"changed"`
				}{t, changed})
			}
			switch {
			case changed:
				_, err = fmt.Fprintf(a.stdout, "%sd %s\n", name, id)
			default:
				_, err = fmt.Fprintf(a.stdout, "%s is already %sd\n", id, name)
			}
			return err
		},
	}
}

func (a *app) threadDeleteCommand() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "delete [T] [--force]",
		Short: "Delete a thread and the worktrees it owns",
		Long: `Delete thread T and the worktrees it owns. Without --force, print what
would go and change nothing.

A worktree that a surviving worktree names as its fork origin or a merge
source, directly or through other tombstoned worktrees, is tombstoned
instead: hidden, with its history kept. Tombstones that nothing surviving
reaches any more are removed. The checkouts of these worktrees stop being
checkouts, but their folders are left on disk as they are.

A thread with an unfinished revert can't be deleted, nor one whose
checkouts have an interrupted sync or rescued saves not yet recorded:
sync them first. An interrupted delete is finished by running it again.`,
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
			p, err := a.eng.DeleteThread(cmd.Context(), id, force)
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(p)
			}
			verb := func(would, did string) string {
				if p.Done {
					return did
				}
				return "would " + would
			}
			var b strings.Builder
			fmt.Fprintf(&b, "%s thread %s\n", verb("delete", "deleted"), id)
			for _, w := range p.Deleted {
				fmt.Fprintf(&b, "%s worktree %s\n", verb("delete", "deleted"), w)
			}
			for _, w := range p.Tombstoned {
				fmt.Fprintf(&b, "%s worktree %s: a surviving worktree reaches it\n", verb("tombstone", "tombstoned"), w)
			}
			for _, w := range p.Removed {
				fmt.Fprintf(&b, "%s tombstoned worktree %s: nothing surviving reaches it\n", verb("remove", "removed"), w)
			}
			for _, c := range p.Checkouts {
				fmt.Fprintf(&b, "%s %s (checkout %s) as it is; it is no longer a checkout\n", verb("leave", "left"), c.Path, c.ID)
			}
			if !p.Done {
				b.WriteString("run again with --force to delete\n")
			}
			_, err = io.WriteString(a.stdout, b.String())
			return err
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "delete, instead of printing what would go")
	return cmd
}
