package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
)

// TestThreadReviewCLI: a review is started with a guide, given
// verdicts, and shown; the reviewed thread has a note of each verdict.
func TestThreadReviewCLI(t *testing.T) {
	gittest.Setup(t)
	t.Setenv("USER", "someone")
	r := repo(t)
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	out, _ = mustRun(t, "thread", "create", "--title", "cache", "--worktree", wt)
	thread := strings.TrimSpace(out)
	mustRun(t, "thread", "append", thread, "--role", "user", "--author", "Ann", "Bound the cache")

	guide := filepath.Join(t.TempDir(), "guide.md")
	if err := os.WriteFile(guide, []byte("# Bounding the cache\r\n\r\nStart with cache.go.\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, errs := mustRun(t, "thread", "review", "start", thread, "--guide", guide, "--author", "rev")
	review := strings.TrimSpace(out)
	if !strings.HasPrefix(review, "thread_") || !strings.Contains(errs, "reviewing "+thread+" at #2 as "+review) || !strings.Contains(errs, "pair-tree worktree mount wt_") {
		t.Fatalf("review start: %q %q", out, errs)
	}
	mustFail(t, "is not a review thread", "thread", "review", "show", thread)
	mustFail(t, "is not a review thread", "thread", "review", "guide", thread, "x")
	mustFail(t, "approve or request-changes", "thread", "review", "verdict", review, "fine")
	mustFail(t, "approve or request-changes", "thread", "review", "verdict", review)
	mustFail(t, "review's record", "thread", "note", review, "--ref", "pair-tree-review/1 approve review="+review, "--author", "rev")

	out, _ = mustRun(t, "thread", "review", "verdict", review, "request-changes", "--author", "rev", "the bound is never checked\nsee cache.go")
	if !strings.HasPrefix(out, "request-changes recorded as "+review+"#5: on wt_") || !strings.Contains(out, "@0, reviewing "+wt+"@0\n") {
		t.Errorf("verdict: %q", out)
	}
	// The guide replaced, from stdin; a verdict from stdin, as JSON.
	if code, out, errs := runIn(t, "Start with the test.\n", "thread", "review", "guide", review, "--author", "rev"); code != 0 || out != "guide recorded as #6 in "+review+"\n" {
		t.Errorf("guide from stdin: exit %d %q %q", code, out, errs)
	}
	code, out, errs := runIn(t, "checked now\n", "--json", "thread", "review", "verdict", review, "approve", "--at", "0", "--author", "rev", "-")
	var v engine.VerdictAdded
	if err := json.Unmarshal([]byte(out), &v); code != 0 || err != nil || v.Event.Seq != 7 || v.Of != thread || v.Note == nil ||
		v.NoteRef != review+"#7" || v.NoteText != "approve: checked now" || v.Base.Worktree != wt {
		t.Fatalf("verdict as JSON: exit %d %q %q %v", code, out, errs, err)
	}
	mustFail(t, "no record 3", "thread", "review", "verdict", review, "approve", "--at", "3", "--author", "rev")

	out, _ = mustRun(t, "thread", "review", "show", review)
	for _, want := range []string{
		"a review of " + thread + "#2: " + wt + " at record 0, with suggested changes in " + v.Candidate.Worktree + "\n",
		v.Candidate.Worktree + " is at record 0\n",
		"\nguide by rev (#6, ",
		"):\n    Start with the test.\n",
		"\nrequest-changes by rev (#5, ",
		" on " + v.Candidate.Worktree + "@0\n    the bound is never checked\n    see cache.go\n",
		"\napprove by rev (#7, ",
		"    checked now\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("review show lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Bounding the cache") || strings.Contains(out, "has changed since") {
		t.Errorf("review show:\n%s", out)
	}
	out, _ = mustRun(t, "--json", "thread", "review", "show", review)
	var rv engine.Review
	if err := json.Unmarshal([]byte(out), &rv); err != nil || len(rv.Verdicts) != 2 || rv.Guide == nil || rv.Start != 3 || rv.Of.Thread != thread {
		t.Errorf("review show as JSON: %v\n%s", err, out)
	}

	// The review's conversation: the copies, then its records.
	out, _ = mustRun(t, "thread", "show", review)
	for _, want := range []string{
		"a review of " + thread + "#2: ",
		"#3 review start by rev · of " + thread + "#2 · reviewing " + wt + "@0 · ",
		"#4 review guide by rev · ",
		"\n    # Bounding the cache\n    \n    Start with cache.go.\n",
		"#5 review request-changes by rev · on " + v.Candidate.Worktree + "@0 · reviewing " + wt + "@0 · ",
		"#7 review approve by rev · on ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("thread show of the review lacks %q:\n%s", want, out)
		}
	}
	// The reviewed thread: a note for each verdict, pointing at it.
	out, _ = mustRun(t, "thread", "show", thread)
	for _, want := range []string{
		"#3 note (review) by rev · " + review + "#5 · ",
		"\n    request-changes: the bound is never checked\n",
		"#4 note (review) by rev · " + review + "#7 · ",
		"\n    approve: checked now\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("thread show of the reviewed thread lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "a review of") {
		t.Errorf("the reviewed thread is shown as a review:\n%s", out)
	}
	// In prose, a record is headed by its kind.
	if prose, _ := mustRun(t, "thread", "show", review, "--format", "prose"); !strings.Contains(prose, "Review guide by rev:\n# Bounding the cache\n") ||
		!strings.Contains(prose, "Review approve by rev · on ") {
		t.Errorf("prose:\n%s", prose)
	}
	// A copy an older version wrote, without a note's fields, is shown
	// as the record its text says it is.
	bare := v.Event
	bare.Label, bare.Ref = "", ""
	if !isNote(&bare) || !strings.HasPrefix(noteHead(&bare), "review approve by rev · on "+v.Candidate.Worktree+"@0") || noteBody(&bare, "  ") != "  checked now\n" {
		t.Errorf("a record without its fields: %q %q", noteHead(&bare), noteBody(&bare, "  "))
	}
	// Without the note.
	mustRun(t, "thread", "review", "verdict", review, "approve", "--no-note", "--author", "rev")
	if out2, _ := mustRun(t, "thread", "show", thread); out2 != out {
		t.Errorf("--no-note changed the reviewed thread:\n%s", out2)
	}
}

// TestThreadReviewApplyCLI: thread review apply merges what a verdict
// was given on, named by the reference the verdict's note carries.
func TestThreadReviewApplyCLI(t *testing.T) {
	gittest.Setup(t)
	t.Setenv("USER", "someone")
	r := repo(t)
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	dir := filepath.Join(t.TempDir(), "co")
	mustRun(t, "worktree", "mount", wt, dir)
	out, _ = mustRun(t, "thread", "create", "--title", "cache", "--worktree", wt)
	thread := strings.TrimSpace(out)

	out, _ = mustRun(t, "--json", "thread", "review", "start", thread, "--author", "rev")
	var f engine.Forked
	if err := json.Unmarshal([]byte(out), &f); err != nil || len(f.Worktrees) != 1 {
		t.Fatalf("review start: %v\n%s", err, out)
	}
	review, cwt := f.Thread.ID, f.Worktrees[0].Worktree
	mustFail(t, "no verdict to apply", "thread", "review", "apply", review)

	cdir := filepath.Join(t.TempDir(), "review")
	mustRun(t, "worktree", "mount", cwt, cdir)
	if err := os.WriteFile(filepath.Join(cdir, "fix.txt"), []byte("suggested\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "sync", cdir, "--author", "rev")
	out, _ = mustRun(t, "--json", "thread", "review", "verdict", review, "request-changes", "--author", "rev", "take fix.txt")
	var v engine.VerdictAdded
	if err := json.Unmarshal([]byte(out), &v); err != nil || v.Note == nil {
		t.Fatalf("verdict: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(cdir, "fix.txt"), []byte("suggested, then changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "sync", cdir, "--author", "rev")

	mustFail(t, "a verdict is named R#EVENT", "thread", "review", "apply", review+"#x")
	// An event number alone names no verdict, whatever thread the
	// environment or the folder would give.
	t.Setenv("PAIRTREE_THREAD", review)
	mustFail(t, "a verdict is named R#EVENT", "thread", "review", "apply", "#"+strconv.FormatInt(v.Event.Seq, 10))
	mustFail(t, "a verdict is named R#EVENT", "thread", "review", "apply", "wt_x#3")
	t.Setenv("PAIRTREE_THREAD", "")
	if _, err := os.Stat(filepath.Join(dir, "fix.txt")); err == nil {
		t.Fatal("a refused apply merged")
	}
	mustFail(t, "is no verdict of it", "thread", "review", "apply", review+"#1")
	mustFail(t, "is not a review thread", "thread", "review", "apply", thread)
	// By the reference of the note the verdict left.
	out, errs := mustRun(t, "thread", "review", "apply", v.Note.Ref, "--author", "Ann")
	if !strings.Contains(errs, "applying request-changes by rev ("+v.NoteRef+") to "+thread) ||
		!strings.HasPrefix(out, "merged "+cwt+" (seq 1) into "+wt+" at seq ") || !strings.Contains(out, " fix.txt\n") {
		t.Errorf("apply: %q %q", out, errs)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "fix.txt")); err != nil || string(data) != "suggested\n" {
		t.Errorf("fix.txt in the reviewed checkout: %q, %v", data, err)
	}
	// The last verdict, by default, as JSON; here it is the same one.
	out, _ = mustRun(t, "--json", "thread", "review", "apply", review, "--author", "Ann")
	var ap engine.VerdictApplied
	if err := json.Unmarshal([]byte(out), &ap); err != nil || !ap.Merge.UpToDate || ap.Verdict.Event != v.Event.Seq || ap.Of != thread {
		t.Errorf("apply again: %v\n%s", err, out)
	}
}
