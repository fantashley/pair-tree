package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/fantashley/pair-tree/internal/engine"
)

func (a *app) blameCommand() *cobra.Command {
	var lines, revision string
	var why bool
	cmd := &cobra.Command{
		Use:   "blame FILE [-L A,B] [--revision REV] [--why]",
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
from A to the end).

--why shows the lines in runs, each the adjacent lines of one turn (or
one edit outside a turn, or one commit), under a header that says who
wrote them and why: the start of the prompt that opened the turn, or
the commit's subject. The thread and event are there to read the rest
(pair-tree thread show THREAD --messages EVENT-EVENT --all, which shows
a turn a revert hid too). With --json, the result has the runs too
("runs").`,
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
			if why {
				// A deleted thread has no events and no error: ask
				// for the thread first.
				events := func(ctx context.Context, id string) ([]engine.Event, error) {
					if _, err := a.eng.Thread(id); err != nil {
						return nil, err
					}
					return a.eng.EventsContext(ctx, id)
				}
				runs := blameRuns(cmd.Context(), res, events)
				if a.json {
					return a.printJSON(struct {
						*engine.BlameResult
						Runs []blameRun `json:"runs"`
					}{res, runs})
				}
				return writeBlameWhy(a, res, runs)
			}
			if a.json {
				return a.printJSON(res)
			}
			return writeBlame(a, res)
		},
	}
	cmd.Flags().StringVarP(&lines, "lines", "L", "", "show lines A to B only (A,B)")
	cmd.Flags().StringVar(&revision, "revision", "", "blame the file as this Git commit has it")
	cmd.Flags().BoolVar(&why, "why", false, "show runs of lines under the prompt or commit behind them")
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

// The most of a prompt a run's header shows: whyLines lines that
// aren't blank, each cut to whyWidth characters.
const (
	whyLines = 3
	whyWidth = 100
)

// blameRun is a run of adjacent lines with one origin: a turn, an edit
// made outside any turn, a commit, or no record at all.
type blameRun struct {
	// First and Last are the run's line numbers in the file.
	First int `json:"first"`
	Last  int `json:"last"`
	// Who wrote the lines: an agent or a person, or "" when nothing
	// says.
	Who    string `json:"who,omitempty"`
	Status string `json:"status"`
	// Thread and Event name the turn, Worktree and Seq the edit made
	// outside one, Commit the commit of lines no edit is known for.
	Thread   string `json:"thread,omitempty"`
	Event    *int64 `json:"event,omitempty"`
	Worktree string `json:"worktree,omitempty"`
	Seq      int64  `json:"seq,omitempty"`
	Commit   string `json:"commit,omitempty"`
	// Why is the start of the turn's prompt, or the commit's subject;
	// More says the prompt goes on. Note says why there is none.
	Why  []string `json:"why,omitempty"`
	More bool     `json:"more,omitempty"`
	Note string   `json:"note,omitempty"`
	// Notes are the thread's notes recorded in the turn before the
	// run's last edit: what from outside the conversation may have
	// shaped the lines. The last whyNotes of them, with Earlier saying
	// how many came before.
	Notes   []blameNote `json:"notes,omitempty"`
	Earlier int         `json:"earlier_notes,omitempty"`

	when  string
	where string
	// until is the time of the run's latest edit.
	until time.Time
}

// blameNote is a thread note in a run's header.
type blameNote struct {
	Event  int64  `json:"event"`
	Label  string `json:"label"`
	Ref    string `json:"ref,omitempty"`
	Author string `json:"author"`
	// Text is the first line of the note's text, cut to whyWidth.
	Text string `json:"text,omitempty"`
}

// whyNotes is the most notes a run's header shows.
const whyNotes = 5

// blameRuns groups a blame's lines into runs and finds what each
// run's header says, once per run. events reads a thread's events, and
// fails with engine.ErrNotFound for a thread that was deleted.
func blameRuns(ctx context.Context, res *engine.BlameResult, events func(context.Context, string) ([]engine.Event, error)) []blameRun {
	type thread struct {
		events map[int64]*engine.Event
		// list is the events in order, for a turn's notes.
		list []engine.Event
		note string
	}
	threads := map[string]*thread{}
	load := func(id string) *thread {
		if t := threads[id]; t != nil {
			return t
		}
		t := &thread{events: map[int64]*engine.Event{}}
		threads[id] = t
		evs, err := events(ctx, id)
		switch {
		case errors.Is(err, engine.ErrNotFound):
			t.note = "the conversation was deleted"
		case err != nil:
			t.note = "the conversation can't be read: " + err.Error()
		}
		for i := range evs {
			t.events[evs[i].Seq] = &evs[i]
		}
		t.list = evs
		return t
	}
	// notes fills in a turn's run with the notes recorded after the
	// turn opened, before it was answered or the next one opened, and
	// no later than the run's last edit.
	notes := func(r *blameRun) {
		if r.Thread == "" || r.Event == nil {
			return
		}
		var all []blameNote
		for _, ev := range load(r.Thread).list {
			if ev.Seq <= *r.Event {
				continue
			}
			// The turn is over at its reply (a subagent's report isn't
			// one) and at whatever opens the next: edits a background
			// task makes later are still the turn's, but a note
			// recorded by then wasn't recorded in it.
			if ev.Kind == engine.EventMessage && (ev.Role == engine.RoleUser || ev.OpensTurn != nil && *ev.OpensTurn ||
				ev.Role == engine.RoleAgent && ev.Subagent == "") || ev.Kind == engine.EventRevert {
				break
			}
			if !ev.IsNote() || ev.Time.After(r.until) {
				continue
			}
			text, _ := excerptLine(ev.NoteBody())
			all = append(all, blameNote{Event: ev.Seq, Label: ev.Label, Ref: ev.Ref, Author: ev.Author, Text: text})
		}
		if n := len(all) - whyNotes; n > 0 {
			all, r.Earlier = all[n:], n
		}
		r.Notes = all
	}
	who := func(ed *engine.BlameEdit) string {
		w := ed.Author.String()
		if ed.Origin != engine.OriginSync {
			w += " (" + ed.Origin + ")"
		}
		if ed.Guest {
			w += " (guest)"
		}
		return w
	}
	// key names a line's run: adjacent lines with one key are one run.
	// One turn's lines by two authors (an agent and its subagent) are
	// two runs.
	key := func(l *engine.BlameLine) string {
		switch {
		case l.Edit != nil && l.Edit.Thread != "" && l.Edit.Event != nil:
			return fmt.Sprintf("t/%s#%d/%s", l.Edit.Thread, *l.Edit.Event, who(l.Edit))
		case l.Edit != nil:
			return fmt.Sprintf("e/%s@%d/%s", l.Edit.Worktree, l.Edit.Seq, who(l.Edit))
		case l.Status == engine.BlameUnrecorded:
			return "u"
		case l.Commit != nil:
			return "c/" + l.Commit.Commit
		}
		return "g"
	}
	// start makes the run a line opens.
	start := func(l *engine.BlameLine) blameRun {
		r := blameRun{First: l.Line, Last: l.Line, Status: l.Status}
		switch {
		case l.Edit != nil:
			ed := l.Edit
			r.Who = who(ed)
			r.when, r.until = ed.Time.Local().Format("2006-01-02 15:04"), ed.Time
			if ed.Thread == "" || ed.Event == nil {
				r.Worktree, r.Seq = ed.Worktree, ed.Seq
				r.where = fmt.Sprintf("%s@%d", ed.Worktree, ed.Seq)
				r.Note = "outside any turn"
				break
			}
			r.Thread, r.Event = ed.Thread, ed.Event
			r.where = fmt.Sprintf("%s#%d", ed.Thread, *ed.Event)
			t := load(ed.Thread)
			switch ev := t.events[*ed.Event]; {
			case t.note != "":
				r.Note = t.note
			case ev == nil:
				r.Note = "its turn isn't in the conversation"
			default:
				r.Why, r.More = excerpt(ev.Text)
			}
		case l.Status == engine.BlameUnrecorded:
			r.Note = "not recorded yet: the next sync records it"
		case l.Commit != nil:
			r.Who, r.Commit = l.Commit.Author, l.Commit.Commit
			r.where = "git " + short(l.Commit.Commit)
			r.when = l.Commit.Time.Local().Format("2006-01-02 15:04")
			// The subject, whole: nothing else shows the rest of it.
			if sub, _, _ := strings.Cut(strings.TrimSpace(l.Commit.Summary), "\n"); sub != "" {
				r.Why = []string{sub}
			}
		default:
			r.Note = "from before Pairtree recorded the file, in no commit"
		}
		return r
	}
	var runs []blameRun
	last := ""
	for i := range res.Lines {
		l := &res.Lines[i]
		k := key(l)
		if n := len(runs); n > 0 && k == last {
			runs[n-1].Last = l.Line
			if l.Edit != nil && l.Edit.Time.After(runs[n-1].until) {
				runs[n-1].until = l.Edit.Time
			}
			continue
		}
		runs, last = append(runs, start(l)), k
	}
	for i := range runs {
		notes(&runs[i])
	}
	return runs
}

// excerptLine returns the first line of text that isn't blank, cut to
// whyWidth characters, and whether anything was left out.
func excerptLine(text string) (string, bool) {
	lines, more := excerpt(text)
	if len(lines) == 0 {
		return "", false
	}
	return lines[0], more || len(lines) > 1
}

// excerpt returns the first whyLines lines of text that aren't blank,
// each cut to whyWidth characters, and whether anything was left out.
func excerpt(text string) (lines []string, more bool) {
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(strings.ReplaceAll(l, "\t", " "))
		if l == "" {
			continue
		}
		if len(lines) == whyLines {
			return lines, true
		}
		if utf8.RuneCountInString(l) > whyWidth {
			l, more = string([]rune(l)[:whyWidth-1])+"…", true
		}
		lines = append(lines, l)
	}
	return lines, more
}

// writeBlameWhy prints each run under a header: who, where, when and
// which lines, then why.
func writeBlameWhy(a *app, res *engine.BlameResult, runs []blameRun) error {
	wn := 1
	if n := len(res.Lines); n > 0 {
		wn = len(strconv.Itoa(res.Lines[n-1].Line))
	}
	var b strings.Builder
	i := 0
	for n, r := range runs {
		if n > 0 {
			b.WriteByte('\n')
		}
		// What people and other machines wrote (names, prompts,
		// commit subjects) is printed with control characters escaped.
		head := []string{printable(r.Who), printable(r.where), r.when}
		head = slices.DeleteFunc(head, func(s string) bool { return s == "" })
		if len(head) == 0 {
			head = []string{r.Status}
		}
		span := fmt.Sprintf("line %d", r.First)
		if r.Last > r.First {
			span = fmt.Sprintf("lines %d-%d", r.First, r.Last)
		}
		fmt.Fprintf(&b, "%s  %s\n", strings.Join(head, "  "), span)
		for _, w := range r.Why {
			fmt.Fprintf(&b, "  > %s\n", printable(w))
		}
		switch {
		case r.More && r.Thread != "":
			// --all: a revert may have hidden the turn.
			fmt.Fprintf(&b, "  > … (pair-tree thread show %s --messages %d-%d --all)\n", printable(r.Thread), *r.Event, *r.Event)
		case r.Note != "":
			fmt.Fprintf(&b, "  (%s)\n", printable(r.Note))
		}
		if r.Earlier > 0 {
			fmt.Fprintf(&b, "  + %d earlier %s\n", r.Earlier, map[bool]string{true: "note", false: "notes"}[r.Earlier == 1])
		}
		for _, n := range r.Notes {
			line := "note #" + strconv.FormatInt(n.Event, 10) + " (" + n.Label + ") by " + n.Author
			if n.Ref != "" {
				line += " · " + n.Ref
			}
			if n.Text != "" {
				line += ": " + n.Text
			}
			fmt.Fprintf(&b, "  + %s\n", printable(line))
		}
		for ; i < len(res.Lines) && res.Lines[i].Line <= r.Last; i++ {
			fmt.Fprintf(&b, "%*d) %s\n", wn, res.Lines[i].Line, res.Lines[i].Text)
		}
	}
	_, err := a.stdout.Write([]byte(b.String()))
	return err
}
