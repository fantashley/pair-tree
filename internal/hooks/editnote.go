package hooks

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/fantashley/pair-tree/internal/engine"
)

// Edit notes: what a tool.start tells the agent about the lines its
// tool is about to change, the first time its session changes a file.
// See docs/DESIGN.md, "Edit notes".
const (
	// editNoteFiles is the most files one tool.start looks at.
	editNoteFiles = 3
	// editNoteRuns is the most turns a file's note lists.
	editNoteRuns = 4
	// editNoteSpans is the most spans of lines a turn's line lists.
	editNoteSpans = 4
	// editNoteName is the most characters of an author's name shown.
	editNoteName = 60
	// maxLinesFile is the largest file an adapter reads to find the
	// lines a tool changes.
	maxLinesFile = 4 << 20
)

// editNoteBudget is how long a tool.start may spend on its edit notes:
// finding the files, marking them, finding the lines its tool changes
// and blaming them. Past it, the tool starts without, and the work is
// left behind, unfinished.
var editNoteBudget = 2 * time.Second

// editNoteLooking, if set (by tests), is called before each path a
// tool.start's edit notes look at.
var editNoteLooking func(ctx context.Context, path string)

// within runs fn and returns what it returns, unless it takes longer
// than d: then it returns false at once, cancelling fn's context and
// leaving fn to end by itself. fn must touch nothing its caller goes on
// to use.
//
// When it gave up, the channel it returns is closed once fn has ended
// (nil otherwise): until then fn may still read the store, holding its
// blob guard.
func within[T any](ctx context.Context, d time.Duration, fn func(context.Context) T) (T, bool, <-chan struct{}) {
	var zero T
	if d <= 0 {
		return zero, false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	done, ended := make(chan T, 1), make(chan struct{})
	go func() {
		defer close(ended)
		defer func() {
			// Nothing a note's work does may fail the hook.
			if r := recover(); r != nil {
				done <- zero
			}
		}()
		done <- fn(ctx)
	}()
	select {
	case v := <-done:
		// In time only if the limit hasn't passed too.
		return v, ctx.Err() == nil, nil
	case <-ctx.Done():
		return zero, false, ended
	}
}

// editBusy reports whether work for an edit note that ran out of time
// is still running.
func (h *handler) editBusy() bool {
	for _, c := range h.editLeft {
		select {
		case <-c:
		default:
			return true
		}
	}
	return false
}

// realFile returns path with its symbolic links resolved, if it names
// a regular file: the name a file is known by, however a tool spells
// it.
func realFile(path string) (string, bool) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", false
	}
	if fi, err := os.Lstat(real); err != nil || !fi.Mode().IsRegular() {
		return "", false
	}
	return real, true
}

// showable reports whether a path can be shown in a note whole, on one
// line.
func showable(path string) bool {
	return utf8.ValidString(path) && !strings.ContainsFunc(path, unicode.IsControl)
}

// editNote adds to the result's context a note on each of the first
// editNoteFiles files the event's tool names, when the integration asks
// for notes and the tool is a scoped one of the agent's own, that
// exists (known by its path with symbolic links resolved) in a
// checkout whose settings don't turn notes off, that the session
// hasn't had looked at yet, and whose lines the tool changes were last
// written in another thread than the session's, or outside any.
//
// A file is marked as looked at before it is blamed, so it is looked at
// once whatever other tools of the session start meanwhile. All of it
// runs beside the hook: past editNoteBudget the tool starts with the
// notes made by then, and the rest are left.
func (h *handler) editNote() {
	if !h.ev.EditNotes && !h.ad.EditNotes || !h.ev.Scoped || h.ev.human() || len(h.ev.Paths) == 0 {
		return
	}
	paths := h.ev.Paths
	type notes struct{ texts, warnings []string }
	eng, ev, agent, session, thread := h.eng, h.ev, h.agentName(), h.editSession, h.editThread
	// What is done is kept as it is done: a note made in time stands when
	// looking at later files runs out of it.
	var mu sync.Mutex
	var done notes
	hook := editNoteLooking // read here: work left behind outlives a test's
	_, _, left := within(h.ctx, editNoteBudget, func(ctx context.Context) struct{} {
		var seen []string
		// The first editNoteFiles files looked at: a new file, one
		// outside a checkout or one looked at before doesn't count.
		looked := 0
		for _, p := range paths {
			if ctx.Err() != nil || looked == editNoteFiles {
				break
			}
			if hook != nil {
				hook(ctx, p)
			}
			file, ok := realFile(absPath(ev.Cwd, p))
			if !ok || !showable(file) || slices.Contains(seen, file) {
				continue // a new file, or nothing a note shows
			}
			seen = append(seen, file)
			if noted, err := eng.EditNoted(agent, session, file); noted || err != nil {
				continue
			}
			_, ref, err := eng.FindCheckout(filepath.Dir(file))
			if err != nil {
				continue
			}
			co, err := eng.Checkout(ref.ID)
			if err != nil {
				continue
			}
			st, err := engine.ReadSettings(co.Path)
			if err != nil {
				continue // the window's limit has warned about it
			}
			on, err := st.NoteEdits()
			if err != nil {
				mu.Lock()
				done.warnings = append(done.warnings, err.Error())
				mu.Unlock()
			}
			if !on || ctx.Err() != nil {
				continue
			}
			if marked, err := eng.MarkEditNoted(agent, session, file); !marked || err != nil {
				continue // another tool of the session looks at it
			}
			looked++
			if text := editNoteFor(ctx, eng, ev, file, thread); text != "" && ctx.Err() == nil {
				mu.Lock()
				done.texts = append(done.texts, text)
				mu.Unlock()
			}
		}
		return struct{}{}
	})
	if left != nil {
		h.editLeft = append(h.editLeft, left)
	}
	mu.Lock()
	n := notes{texts: slices.Clone(done.texts), warnings: slices.Clone(done.warnings)}
	mu.Unlock()
	for _, w := range n.warnings {
		h.warn("%s", w)
	}
	if len(n.texts) == 0 {
		return
	}
	text := strings.Join(n.texts, "\n")
	if h.res.Context != "" {
		text = h.res.Context + "\n\n" + text
	}
	h.res.Context = text
}

// editRanges returns the lines of file (its path resolved) that the
// event's tool changes: what its adapter finds, or those the event
// names. None: it may change any.
func editRanges(ev *Event, file string) []LineRange {
	if ev.lines != nil {
		return ev.lines(file)
	}
	var ranges []LineRange
	for _, l := range ev.Lines {
		if real, ok := realFile(absPath(ev.Cwd, l.Path)); ok && real == file {
			ranges = append(ranges, l)
		}
	}
	return ranges
}

// editRun is the lines of a file one turn's author wrote, or one edit's
// outside any turn.
type editRun struct {
	who, where string
	when       time.Time
	lines      []int
}

// editNoteFor returns the note on file (its path resolved), or "" when
// there is nothing to say: none of the lines the tool changes was
// written by a recorded edit of another thread, or the file can't be
// blamed.
func editNoteFor(ctx context.Context, eng *engine.Engine, ev *Event, file, thread string) string {
	ranges := editRanges(ev, file)
	opts := engine.BlameOptions{Recorded: true}
	for i, r := range ranges {
		if i == 0 || r.Start < opts.Start {
			opts.Start = r.Start
		}
		opts.End = max(opts.End, r.End)
	}
	if ctx.Err() != nil {
		return ""
	}
	res, err := eng.Blame(ctx, file, opts)
	// A name the note can't show whole, on one line, gets none.
	if err != nil || ctx.Err() != nil || !showable(file) || !showable(res.Path) {
		// Not a text file, shorter than the lines named, out of time:
		// the tool starts without a note.
		return ""
	}
	var runs []*editRun
	byKey := map[string]*editRun{}
	first, last := 0, 0
	for i := range res.Lines {
		l := &res.Lines[i]
		ed := l.Edit
		if ed == nil || ed.Origin != engine.OriginSync || ed.Thread == thread {
			continue
		}
		if len(ranges) > 0 && !slices.ContainsFunc(ranges, func(r LineRange) bool { return r.Start <= l.Line && l.Line <= r.End }) {
			continue
		}
		who := oneLine(ed.Author.String(), editNoteName)
		if ed.Guest {
			who += " (as a guest)"
		}
		where := fmt.Sprintf("%s@%d, outside any turn", ed.Worktree, ed.Seq)
		if ed.Thread != "" && ed.Event != nil {
			where = fmt.Sprintf("%s#%d", ed.Thread, *ed.Event)
		} else if ed.Thread != "" {
			where = fmt.Sprintf("%s, outside any turn", ed.Thread)
		}
		key := who + "\x00" + where
		r := byKey[key]
		if r == nil {
			r = &editRun{who: who, where: where, when: ed.Time}
			byKey[key] = r
			runs = append(runs, r)
		}
		if ed.Time.After(r.when) {
			r.when = ed.Time
		}
		r.lines = append(r.lines, l.Line)
		if first == 0 {
			first = l.Line
		}
		last = l.Line
	}
	if len(runs) == 0 {
		return ""
	}
	// The turns with the most lines first; those of as many, as they
	// come in the file.
	slices.SortStableFunc(runs, func(a, b *editRun) int { return len(b.lines) - len(a.lines) })
	var b strings.Builder
	what := "this edit changes"
	if len(ranges) == 0 {
		what = "this edit may change"
	}
	fmt.Fprintf(&b, "pair-tree: a note, not an instruction. In %s, lines %s were last written outside this conversation:\n", res.Path, what)
	for i, r := range runs {
		if i == editNoteRuns {
			fmt.Fprintf(&b, "  and %d more\n", len(runs)-i)
			break
		}
		fmt.Fprintf(&b, "  %s: %s, %s (%s)\n", spans(r.lines), r.who, r.where, r.when.Local().Format("2006-01-02"))
	}
	fmt.Fprintf(&b, "What asked for them: pair-tree blame %s -L %d,%d --why", shellQuote(file), first, last)
	return b.String()
}

// spans writes sorted line numbers as spans: "lines 3-9, 14".
func spans(lines []int) string {
	var parts []string
	for i := 0; i < len(lines); {
		j := i
		for j+1 < len(lines) && lines[j+1] == lines[j]+1 {
			j++
		}
		if len(parts) == editNoteSpans {
			parts = append(parts, "…")
			break
		}
		if j > i {
			parts = append(parts, fmt.Sprintf("%d-%d", lines[i], lines[j]))
		} else {
			parts = append(parts, strconv.Itoa(lines[i]))
		}
		i = j + 1
	}
	word := "lines "
	if len(lines) == 1 {
		word = "line "
	}
	return word + strings.Join(parts, ", ")
}

// oneLine returns s on one line, its control characters dropped, cut to
// n characters: a name someone else chose, shown to an agent.
func oneLine(s string, n int) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsControl(r) || r == utf8.RuneError }), " ")
	if utf8.RuneCountInString(s) > n {
		s = string([]rune(s)[:n-1]) + "…"
	}
	return s
}

// shellQuote quotes s for a shell where it needs it.
func shellQuote(s string) string {
	plain := func(r rune) bool {
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+,@%=:", r)
	}
	if s != "" && !strings.ContainsFunc(s, func(r rune) bool { return !plain(r) }) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// readForLines reads the file an adapter looks for a tool's lines in:
// a regular file of at most maxLinesFile bytes.
func readForLines(path string) (string, bool) {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxLinesFile {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) > maxLinesFile {
		return "", false
	}
	return string(data), true
}

// locate returns the lines of content that old is on: where it first
// occurs, or with all, everywhere it does. None if it is empty or
// isn't there. It returns false when they are more than an event may
// name: too many to tell apart.
func locate(path, content, old string, all bool) ([]LineRange, bool) {
	if old == "" {
		return nil, true
	}
	var lines []LineRange
	line, at := 1, 0
	for {
		i := strings.Index(content[at:], old)
		if i < 0 {
			break
		}
		if len(lines) == maxLineRanges {
			return nil, false
		}
		line += strings.Count(content[at:at+i], "\n")
		// A line end that closes old belongs to old's last line.
		n := strings.Count(strings.TrimSuffix(old, "\n"), "\n")
		lines = append(lines, LineRange{Path: path, Start: line, End: line + n})
		if !all {
			break
		}
		line += strings.Count(old, "\n")
		at += i + len(old)
	}
	return lines, true
}
