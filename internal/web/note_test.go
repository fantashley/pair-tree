package web

import (
	"context"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
)

// TestThreadNotePage: a thread's page shows its notes where they fall,
// with a link only for a reference that is a web address.
func TestThreadNotePage(t *testing.T) {
	sc := newScene(t)
	ctx := context.Background()
	for _, n := range []engine.NoteOptions{
		{Label: "review", Ref: "https://example.com/r/12?a=1&b=2", Text: "changes requested: <b>bound</b> the cache", Author: "reviewer"},
		{Label: "ticket", Ref: "javascript:alert(1)", Author: "Ann"},
		{Label: "ci", Ref: "run 77", Text: "passed", Author: "ci"},
		// Longer than a message is shown at: a note is shown whole.
		{Label: "log", Text: strings.Repeat("x", MaxMessage+500) + " the end of the note", Author: "ci"},
	} {
		if _, err := sc.eng.AddNote(ctx, sc.thread, n); err != nil {
			t.Fatal(err)
		}
	}
	sc.serve()
	body := sc.page(sc.srv.u("t/"+sc.thread),
		"Note: review", `<a href="https://example.com/r/12?a=1&amp;b=2" rel="noopener noreferrer">https://example.com/r/12?a=1&amp;b=2</a>`,
		"changes requested: &lt;b&gt;bound&lt;/b&gt; the cache", `class="who k-system">reviewer<`,
		"Note: ticket", `<span class="ref">javascript:alert(1)</span>`,
		"Note: ci", `<span class="ref">run 77</span>`, "passed", "Note: log", "the end of the note")
	if strings.Contains(body, `href="javascript:`) || strings.Contains(body, "<b>bound</b>") {
		t.Errorf("a note's reference or text reached the page unescaped:\n%s", body)
	}
}
