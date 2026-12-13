package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/gitx"
)

// TestThreadNoteCLI: thread note records a note, and thread show has
// it in every format.
func TestThreadNoteCLI(t *testing.T) {
	gittest.Setup(t)
	// Where a note's author comes from when none is named and Git has
	// no user.name: not every environment sets it (a build sandbox).
	t.Setenv("USER", "someone")
	r := repo(t)
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	out, _ = mustRun(t, "thread", "create", "--title", "notes", "--worktree", wt)
	thread := strings.TrimSpace(out)
	mustRun(t, "thread", "append", thread, "--role", "user", "--author", "Ann", "Bound the cache")

	out, _ = mustRun(t, "thread", "note", thread, "--kind", "review", "--ref", "https://example.com/r/12", "--author", "reviewer",
		"changes requested:\nthe cache must be bounded")
	if out != "noted #3 in "+thread+"\n" {
		t.Errorf("thread note: %q", out)
	}
	// The text from stdin; the label and the author by default.
	code, out, errs := runIn(t, "a decision made in a call\n", "--json", "thread", "note", thread)
	var ev engine.Event
	if err := json.Unmarshal([]byte(out), &ev); code != 0 || err != nil || !ev.IsNote() || ev.Seq != 4 ||
		ev.Label != engine.DefaultNoteLabel || ev.NoteBody() != "a decision made in a call" || !strings.HasPrefix(ev.Text, "[note] (a note recorded from outside this conversation") ||
		!strings.HasSuffix(ev.Text, "\n> a decision made in a call") || ev.Author == "" || ev.Ref != "" {
		t.Errorf("a note from stdin: exit %d %q %q %v", code, out, errs, err)
	}
	// With no author to be found, the note is refused, saying how to
	// name one.
	t.Setenv("USER", "")
	if _, ok, _ := gitx.UserConfig(t.Context(), "user.name"); !ok {
		mustFail(t, "name one (--author)", "thread", "note", thread, "nobody's")
	}
	t.Setenv("USER", "someone")
	// A reference alone needs no text, and stdin isn't read for one.
	mustRun(t, "thread", "note", thread, "--kind", "ticket", "--ref", "TICKET-7", "--author", "Ann")
	mustFail(t, "a text, a reference or both", "thread", "note", thread, "--kind", "ci", " ")
	mustFail(t, "at most 64 characters", "thread", "note", thread, "--kind", strings.Repeat("k", 65), "x")
	if code, _, errs := runIn(t, strings.Repeat("t", engine.MaxNoteText+10), "thread", "note", thread); code == 0 || !strings.Contains(errs, "at most 65536 bytes") {
		t.Errorf("a text too long from stdin: exit %d %q", code, errs)
	}

	out, _ = mustRun(t, "thread", "show", thread)
	for _, want := range []string{
		"#3 note (review) by reviewer · https://example.com/r/12 · ",
		"\n    changes requested:\n    the cache must be bounded\n",
		"#4 note (note) by ",
		"\n    a decision made in a call\n",
		"#5 note (ticket) by Ann · TICKET-7 · ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("thread show doesn't have %q:\n%s", want, out)
		}
	}
	// A note is a message: the other formats have it, under its own
	// header.
	out, _ = mustRun(t, "thread", "show", thread, "--format", "messages")
	if !strings.Contains(out, "#3 note (review) by reviewer · https://example.com/r/12\nchanges requested:\nthe cache must be bounded\n") ||
		!strings.Contains(out, "#5 note (ticket) by Ann · TICKET-7\n") {
		t.Errorf("--format messages:\n%s", out)
	}
	out, _ = mustRun(t, "thread", "show", thread, "--format", "prose")
	if !strings.Contains(out, "Note (review) by reviewer · https://example.com/r/12:\nchanges requested:\nthe cache must be bounded\n") {
		t.Errorf("--format prose:\n%s", out)
	}
	// Search finds a note's text, as any message's.
	if out, _ = mustRun(t, "thread", "search", "bounded"); !strings.Contains(out, thread) {
		t.Errorf("thread search: %q", out)
	}

	// Search finds the reference too: a note's text names it.
	if out, _ = mustRun(t, "thread", "search", "example.com/r/12"); !strings.Contains(out, thread) {
		t.Errorf("thread search for a reference: %q", out)
	}
	// A note holds no control characters but line ends and tabs, so
	// that whatever prints it is safe; a text's CRLF line ends are
	// taken as line ends.
	mustFail(t, "no control characters", "thread", "note", thread, "--kind", "ci", "ok\rFAILED \x1b[2Jhidden")
	code, out, errs = runIn(t, "line one\r\n\tline two\r\n", "--json", "thread", "note", thread, "--kind", "ci", "--author", "ci")
	ev = engine.Event{}
	if err := json.Unmarshal([]byte(out), &ev); code != 0 || err != nil || ev.NoteBody() != "line one\n\tline two" || ev.Seq != 6 {
		t.Errorf("a note with CRLF line ends: exit %d %q %q %v", code, out, errs, err)
	}
	// And what prints a note escapes them all the same, should one be
	// there (written by another program, on another machine).
	no := false
	odd := engine.Event{Kind: engine.EventMessage, Role: engine.RoleSystem, OpensTurn: &no, Author: "ci\x07", Label: "c\x1bi", Ref: "r\x1b[2J",
		Text: "[c\x1bi] r\x1b[2J\nok\rFAILED \x1b[2Jhidden\n\tindented\x07"}
	if got := noteHead(&odd) + "\n" + noteBody(&odd, "  "); strings.ContainsAny(got, "\r\x1b\x07") ||
		!strings.Contains(got, `ok\rFAILED \x1b[2Jhidden`) || !strings.Contains(got, "  \tindented\\a\n") {
		t.Errorf("a note with controls, printed: %q", got)
	}
	// A text from stdin that goes on past the limit is refused, also
	// when the limit falls among line ends.
	long := strings.Repeat("t", engine.MaxNoteText-1) + "\n\nand more"
	if code, _, errs := runIn(t, long, "thread", "note", thread); code == 0 || !strings.Contains(errs, "at most 65536 bytes") {
		t.Errorf("a text cut at its line ends: exit %d %q", code, errs)
	}
	if code, _, errs := runIn(t, strings.Repeat("t", engine.MaxNoteText)+"\n", "thread", "note", thread); code == 0 || !strings.Contains(errs, "at most 65536 bytes") {
		t.Errorf("a text of the limit and a line end, from stdin: exit %d %q", code, errs)
	}
	if code, _, errs := runIn(t, strings.Repeat("t", engine.MaxNoteText-1)+"\n", "thread", "note", thread); code != 0 {
		t.Errorf("a text within the limit with its line end: exit %d %q", code, errs)
	}
	out, _ = mustRun(t, "thread", "show", thread, "--json")
	var shown struct {
		Events []engine.Event
	}
	if err := json.Unmarshal([]byte(out), &shown); err != nil || len(shown.Events) < 5 || !shown.Events[2].IsNote() ||
		shown.Events[2].Label != "review" || shown.Events[2].Ref != "https://example.com/r/12" {
		t.Errorf("thread show --json: %v, %d events", err, len(shown.Events))
	}
}
