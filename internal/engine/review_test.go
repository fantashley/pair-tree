package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// reviewScene is a thread with one worktree and a checkout, an edit
// recorded, and a review of it started now.
func reviewScene(t *testing.T, opts ReviewOptions) (e *Engine, parent, wt, dir string, f *Forked) {
	t.Helper()
	e = newEngine(t)
	r := syncRepo(t)
	parent, wt, dir = threadWith(t, e, r.Dir)
	write(t, dir, "mod.txt", "the change\n", 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	if opts.Author == "" {
		opts.Author = "rev"
	}
	f, err := e.StartReview(context.Background(), parent, opts)
	if err != nil {
		t.Fatal(err)
	}
	return e, parent, wt, dir, f
}

// TestReviewStart: a review is a fork with one worktree whose first
// event of its own says what it reviews; a guide given with it follows.
func TestReviewStart(t *testing.T) {
	e, parent, wt, dir, f := reviewScene(t, ReviewOptions{Guide: "Read mod.txt first.\nThen the rest.", HasGuide: true})
	ctx := context.Background()
	head := lastSeq(t, e, wt)
	rv, err := e.Review(f.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rv.Of != *f.Thread.Parent || rv.Of.Thread != parent || rv.Base != (StateRef{wt, head}) ||
		rv.Candidate != f.Worktrees[0].Worktree || rv.Head != 0 || rv.BaseHead != head || len(rv.Verdicts) != 0 {
		t.Fatalf("review: %+v", rv)
	}
	if g := rv.Guide; g == nil || g.Text != "Read mod.txt first.\nThen the rest." || g.Author != "rev" || g.Event != rv.Start+1 {
		t.Fatalf("guide: %+v", rv.Guide)
	}
	if f.Thread.Title != "work (review)" {
		t.Errorf("title %q", f.Thread.Title)
	}
	events, err := e.Events(f.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	start := events[rv.Start-1]
	if !start.IsNote() || start.Opens() || start.Heads[rv.Candidate] != 0 || events[len(events)-1].Batch != events[0].Batch {
		t.Errorf("start record %+v, in batch %s of %s", start, start.Batch, events[0].Batch)
	}
	// The parent moves on: the review says so, and still names its base.
	write(t, dir, "mod.txt", "later\n", 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	if rv, err = e.Review(f.Thread.ID); err != nil || rv.Base.Seq != head || rv.BaseHead != head+1 {
		t.Fatalf("after the parent moved: %+v, %v", rv, err)
	}
	// A later guide is the review's.
	if _, err := e.AddReviewGuide(ctx, f.Thread.ID, "Second thoughts.", "other"); err != nil {
		t.Fatal(err)
	}
	if rv, err = e.Review(f.Thread.ID); err != nil || rv.Guide.Text != "Second thoughts." || rv.Guide.Author != "other" {
		t.Fatalf("after a second guide: %+v, %v", rv.Guide, err)
	}
	if _, err := e.AddReviewGuide(ctx, f.Thread.ID, " \n", "other"); err == nil {
		t.Error("an empty guide was recorded")
	}

	// Neither the parent nor a fork of the review is a review: the
	// copied records name the review they were written in.
	if _, err := e.Review(parent); !errors.Is(err, ErrNotReview) {
		t.Errorf("the parent: %v", err)
	}
	ff, err := e.ForkThread(ctx, f.Thread.ID, ForkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Review(ff.Thread.ID); !errors.Is(err, ErrNotReview) {
		t.Errorf("a fork of the review: %v", err)
	}
	if _, err := e.AddReviewGuide(ctx, ff.Thread.ID, "x", "rev"); !errors.Is(err, ErrNotReview) {
		t.Errorf("a guide in a fork of the review: %v", err)
	}
	if _, err := e.AddVerdict(ctx, ff.Thread.ID, VerdictOptions{Decision: ReviewApprove, Author: "rev"}); !errors.Is(err, ErrNotReview) {
		t.Errorf("a verdict in a fork of the review: %v", err)
	}
}

// TestReviewStartRefuses: a review needs exactly one worktree, a guide
// that says something, and, now, checkouts that sync; refused, nothing
// is made.
func TestReviewStartRefuses(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	parent, _, dir := threadWith(t, e, r.Dir)
	count := func() int {
		ts, err := e.ListThreads(true)
		if err != nil {
			t.Fatal(err)
		}
		return len(ts)
	}
	n := count()
	zero := int64(0)
	if _, err := e.StartReview(ctx, parent, ReviewOptions{Author: "rev", At: &zero}); err == nil || !strings.Contains(err.Error(), "one worktree to review") {
		t.Errorf("before the worktree was attached: %v", err)
	}
	if _, err := e.StartReview(ctx, parent, ReviewOptions{Author: "rev", HasGuide: true, Guide: "\n"}); err == nil {
		t.Error("an empty guide started a review")
	}
	if _, err := e.StartReview(ctx, parent, ReviewOptions{Author: "rev", HasGuide: true, Guide: "bell \a"}); err == nil {
		t.Error("a guide with a control character started a review")
	}
	if _, err := e.StartReview(ctx, parent, ReviewOptions{Author: "rev", HasGuide: true, Guide: strings.Repeat("x", MaxNoteText+1)}); err == nil {
		t.Error("a guide past a note's limit started a review")
	}
	// A checkout that can't be synced: its folder is no repository any
	// more.
	write(t, dir, "mod.txt", "unsynced\n", 0o644)
	gone := dir + ".away"
	if err := os.Rename(filepath.Join(dir, ".git"), gone); err != nil {
		t.Fatal(err)
	}
	if _, err := e.StartReview(ctx, parent, ReviewOptions{Author: "rev"}); err == nil || !strings.Contains(err.Error(), "isn't reviewed as it is now") {
		t.Errorf("with a checkout that can't be synced: %v", err)
	}
	if err := os.Rename(gone, filepath.Join(dir, ".git")); err != nil {
		t.Fatal(err)
	}
	if got := count(); got != n {
		t.Fatalf("%d threads after refused reviews, %d before", got, n)
	}
	if _, err := e.StartReview(ctx, parent, ReviewOptions{Author: "rev"}); err != nil {
		t.Fatal(err)
	}
}

// TestReviewVerdict: a verdict pins the state reviewed and a state of
// the review's worktree, the recorded head unless one is named, and
// leaves a note in the reviewed thread.
func TestReviewVerdict(t *testing.T) {
	e, parent, wt, _, f := reviewScene(t, ReviewOptions{})
	ctx := context.Background()
	review := f.Thread.ID
	cwt, cdir := forkedWorktree(t, e, f)
	base := StateRef{wt, lastSeq(t, e, wt)}

	// On the review as it started.
	v, err := e.AddVerdict(ctx, review, VerdictOptions{Decision: ReviewRequestChanges, Text: "\nmod.txt says too little\nmore below", Author: "rev"})
	if err != nil {
		t.Fatal(err)
	}
	if v.Base != base || v.Candidate != (StateRef{cwt, 0}) || v.Of != parent || v.NoteError != "" || v.Note == nil {
		t.Fatalf("verdict: %+v", v)
	}
	if n := v.Note; !n.IsNote() || n.Label != "review" || n.Ref != review+"#"+strconv.FormatInt(v.Event.Seq, 10) ||
		n.NoteBody() != "request-changes: mod.txt says too little" || n.Author != "rev" {
		t.Errorf("the parent's note: %+v", n)
	}
	pe, err := e.Events(parent)
	if err != nil {
		t.Fatal(err)
	}
	if last := pe[len(pe)-1]; last.Seq != v.Note.Seq || ReviewRecordOf(&last) != nil {
		t.Errorf("the parent's last event: %+v", last)
	}

	// A suggested change, not synced: the head isn't what was looked at.
	write(t, cdir, "mod.txt", "the change, said better\n", 0o644)
	if _, err := e.AddVerdict(ctx, review, VerdictOptions{Decision: ReviewApprove, Author: "rev"}); err == nil || !strings.Contains(err.Error(), "no sync has recorded") {
		t.Fatalf("with unsynced changes: %v", err)
	}
	zero, far := int64(0), int64(9)
	if _, err := e.AddVerdict(ctx, review, VerdictOptions{Decision: ReviewApprove, Author: "rev", At: &far}); err == nil || !strings.Contains(err.Error(), "no record 9") {
		t.Fatalf("at a record it doesn't have: %v", err)
	}
	if v, err = e.AddVerdict(ctx, review, VerdictOptions{Decision: ReviewRequestChanges, Author: "rev", At: &zero, NoNote: true}); err != nil || v.Candidate.Seq != 0 || v.Note != nil {
		t.Fatalf("at a named record: %+v, %v", v, err)
	}
	doSync(t, e, cdir, SyncOptions{Author: "rev"})
	if v, err = e.AddVerdict(ctx, review, VerdictOptions{Decision: ReviewApprove, Author: "rev"}); err != nil || v.Candidate != (StateRef{cwt, 1}) || v.Base != base {
		t.Fatalf("after the sync: %+v, %v", v, err)
	}
	if _, err := e.AddVerdict(ctx, review, VerdictOptions{Decision: "maybe", Author: "rev"}); err == nil {
		t.Error("a verdict that is neither was recorded")
	}

	rv, err := e.Review(review)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, n := range rv.Verdicts {
		got = append(got, n.Decision+"@"+strconv.FormatInt(n.Candidate.Seq, 10))
	}
	if want := "request-changes@0 request-changes@0 approve@1"; strings.Join(got, " ") != want || rv.Head != 1 {
		t.Errorf("verdicts %v at head %d, want %s", got, rv.Head, want)
	}

	// A record's line is what is read: a copy without a note's fields
	// reads the same, and a copy in another thread is no verdict there.
	re, err := e.Events(review)
	if err != nil {
		t.Fatal(err)
	}
	last := re[len(re)-1]
	bare := last
	bare.Label, bare.Ref = "", ""
	if r := ReviewRecordOf(&bare); r == nil || r.Kind != ReviewApprove || r.Review != review || *r.Candidate != (StateRef{cwt, 1}) || *r.Base != base {
		t.Errorf("a record without its fields: %+v", r)
	}
	if ReviewBody(&bare) != "" {
		t.Errorf("body %q", ReviewBody(&bare))
	}
	for _, text := range []string{
		strings.Replace(last.Text, reviewRefV1, reviewRefPrefix+"2", 1),
		strings.Replace(last.Text, "approve", "shrug", 1),
		strings.Replace(last.Text, " base=", " was=", 1),
		strings.Replace(last.Text, "[verdict]", "[guide]", 1),
		strings.TrimSuffix(strings.SplitN(last.Text, "\n", 2)[0], noteSays),
	} {
		ev := bare
		ev.Text = text
		if r := ReviewRecordOf(&ev); r != nil {
			t.Errorf("%q read as a record: %+v", text, r)
		}
	}
	user := bare
	user.Role = RoleUser
	if ReviewRecordOf(&user) != nil {
		t.Error("a user's message read as a record")
	}

	// Nobody writes a record but the review commands: not thread note
	// with the record's reference, not a message whose text is a
	// record's, and a note whose label and reference together spell
	// something like one is a note and no verdict.
	if _, err := e.AddNote(ctx, review, NoteOptions{Label: "verdict", Ref: last.Ref, Author: "rev"}); err == nil || !strings.Contains(err.Error(), "review's record") {
		t.Errorf("a record written as a note: %v", err)
	}
	if _, err := e.AppendMessage(ctx, review, MessageOptions{Role: RoleSystem, Author: "x", Text: bare.Text}); err == nil || !strings.Contains(err.Error(), "written by pair-tree thread review") {
		t.Errorf("a record written as a message: %v", err)
	}
	_, pins, _ := strings.Cut(last.Ref, " approve ")
	forged, err := e.AddNote(ctx, review, NoteOptions{Label: "verdict] " + reviewRefV1 + " approve z=", Ref: pins, Author: "rev"})
	if err != nil {
		t.Fatal(err)
	}
	if r := ReviewRecordOf(forged); r != nil {
		t.Errorf("a note read as a record: %+v (%q)", r, forged.Text)
	}
	for _, ref := range []string{
		last.Ref + " z=1",
		last.Ref + " review=" + review,
		strings.Replace(last.Ref, " base=", "  base=", 1),
		last.Ref + " of=" + parent + "#1",
		strings.Replace(last.Ref, "@1", "@01", 1),
	} {
		if r := parseReviewRef(ref); r != nil {
			t.Errorf("%q read as a record's reference: %+v", ref, r)
		}
	}
	if rv2, err := e.Review(review); err != nil || len(rv2.Verdicts) != len(rv.Verdicts) {
		t.Errorf("verdicts after the forgeries: %+v, %v", rv2, err)
	}

	// Detached, the worktree's states aren't the review's to pin.
	if _, _, err := e.Detach(ctx, cwt, review); err != nil {
		t.Fatal(err)
	}
	if _, err := e.AddVerdict(ctx, review, VerdictOptions{Decision: ReviewApprove, Author: "rev"}); err == nil || !strings.Contains(err.Error(), "no longer owns") {
		t.Errorf("after a detach: %v", err)
	}
}

// TestReviewVerdictNote: the verdict is recorded before the reviewed
// thread's note, and stands without it: interrupted between the two,
// and when the note can't be added.
func TestReviewVerdictNote(t *testing.T) {
	e, parent, _, _, f := reviewScene(t, ReviewOptions{})
	ctx := context.Background()
	review := f.Thread.ID
	before, err := e.Events(parent)
	if err != nil {
		t.Fatal(err)
	}
	e.step = func(n string) error {
		if n == "review-note" {
			return errors.New("stop")
		}
		return nil
	}
	if _, err := e.AddVerdict(ctx, review, VerdictOptions{Decision: ReviewApprove, Text: "fine", Author: "rev"}); err == nil {
		t.Fatal("not interrupted")
	}
	e.step = nil
	rv, err := e.Review(review)
	if err != nil || len(rv.Verdicts) != 1 || rv.Verdicts[0].Text != "fine" {
		t.Fatalf("after the interruption: %+v, %v", rv, err)
	}
	if after, err := e.Events(parent); err != nil || len(after) != len(before) {
		t.Fatalf("the parent has %d events, %d before (%v)", len(after), len(before), err)
	}

	// Cancelled once the verdict is recorded: it is the result, with
	// the note that is missing, and no error.
	cctx, cancel := context.WithCancel(ctx)
	e.step = func(n string) error {
		if n == "review-note" {
			cancel()
		}
		return nil
	}
	c, err := e.AddVerdict(cctx, review, VerdictOptions{Decision: ReviewApprove, Text: "again", Author: "rev"})
	e.step = nil
	cancel()
	if err != nil || c == nil || c.Note != nil || c.NoteError == "" || c.NoteRef != review+"#"+strconv.FormatInt(c.Event.Seq, 10) {
		t.Fatalf("cancelled after the verdict: %+v, %v", c, err)
	}
	if after, err := e.Events(parent); err != nil || len(after) != len(before) {
		t.Fatalf("the parent has %d events, %d before (%v)", len(after), len(before), err)
	}
	// Reasons of one long line: the reviewed thread's note quotes its
	// start, and is a note that fits.
	long := strings.Repeat("é", MaxNoteText/2)
	l, err := e.AddVerdict(ctx, review, VerdictOptions{Decision: ReviewRequestChanges, Text: long, Author: "rev"})
	if err != nil || l.Note == nil || l.NoteError != "" || l.NoteText != "request-changes: "+strings.Repeat("é", maxVerdictLine)+"…" {
		t.Fatalf("a long reason: %+v, %v", l, err)
	}

	// The reviewed thread is gone: the verdict stands, and says what
	// note is missing.
	if _, err := e.DeleteThread(ctx, parent, true); err != nil {
		t.Fatal(err)
	}
	v, err := e.AddVerdict(ctx, review, VerdictOptions{Decision: ReviewRequestChanges, Text: "no", Author: "rev"})
	if err != nil {
		t.Fatal(err)
	}
	if v.Note != nil || v.NoteError == "" || v.NoteRef != review+"#"+strconv.FormatInt(v.Event.Seq, 10) || v.NoteText != "request-changes: no" {
		t.Errorf("verdict: %+v", v)
	}
	// (The reviewed worktree is kept: the review's is forked from it.)
	if rv, err = e.Review(review); err != nil || len(rv.Verdicts) != 4 {
		t.Fatalf("after the parent was deleted: %+v, %v", rv, err)
	}
}

// TestReviewVerdictCheckout: without a record named, a verdict is on
// the recorded head only when every checkout of the review's worktree
// holds exactly it: not behind it, and without work on a conflict,
// which no sync records.
func TestReviewVerdictCheckout(t *testing.T) {
	e, _, _, _, f := reviewScene(t, ReviewOptions{})
	ctx := context.Background()
	review := f.Thread.ID
	cwt, a := forkedWorktree(t, e, f)
	b := mount(t, e, MountOptions{Worktree: cwt, Dir: filepath.Join(tempDir(t), "second")}).Path
	approve := func() error {
		_, err := e.AddVerdict(ctx, review, VerdictOptions{Decision: ReviewApprove, Author: "rev"})
		return err
	}
	if err := approve(); err != nil {
		t.Fatal(err)
	}
	// One checkout is behind what the other recorded.
	write(t, a, "mod.txt", "from a\n", 0o644)
	doSync(t, e, a, SyncOptions{Author: "rev"})
	if err := approve(); err == nil || !strings.Contains(err.Error(), "doesn't have the worktree's latest records") {
		t.Fatalf("with a checkout behind: %v", err)
	}
	// Both saved the file: a conflict. Work on it isn't recorded.
	write(t, b, "mod.txt", "from b\n", 0o644)
	doSync(t, e, b, SyncOptions{Author: "rev"})
	doSync(t, e, a, SyncOptions{Author: "rev"})
	if err := approve(); err != nil {
		t.Fatalf("with a conflict both checkouts show: %v", err)
	}
	write(t, a, "mod.txt", read(t, a, "mod.txt")+"half resolved\n", 0o644)
	if err := approve(); err == nil || !strings.Contains(err.Error(), "conflicted files") || !strings.Contains(err.Error(), "mod.txt") {
		t.Fatalf("with work on a conflict: %v", err)
	}
	head := lastSeq(t, e, cwt)
	if v, err := e.AddVerdict(ctx, review, VerdictOptions{Decision: ReviewRequestChanges, Author: "rev", At: &head}); err != nil || v.Candidate.Seq != head {
		t.Fatalf("at the head, named: %+v, %v", v, err)
	}
}

// TestReviewStartInterrupted: a start that stops before its records
// leaves a fork like any interrupted fork, no review and not titled as
// one; past them, a whole review.
func TestReviewStartInterrupted(t *testing.T) {
	for _, at := range []string{"fork-start", "fork-thread", "fork-worktree", "fork-events", "review-title"} {
		t.Run(at, func(t *testing.T) {
			e := newEngine(t)
			ctx := context.Background()
			r := syncRepo(t)
			parent, _, _ := threadWith(t, e, r.Dir)
			e.step = func(name string) error {
				if name == at {
					return errors.New("crash")
				}
				return nil
			}
			if _, err := e.StartReview(ctx, parent, ReviewOptions{Author: "rev", HasGuide: true, Guide: "look"}); err == nil {
				t.Fatal("not stopped")
			}
			e.step = nil
			all, err := e.ListThreads(false)
			if err != nil {
				t.Fatal(err)
			}
			for _, th := range all {
				if th.ID == parent {
					continue
				}
				rv, err := e.Review(th.ID)
				if at == "review-title" {
					if err != nil || rv.Guide == nil || rv.Head != 0 || th.Title != "work (fork)" {
						t.Errorf("stopped before its title: %q %+v, %v", th.Title, rv, err)
					}
					continue
				}
				if !errors.Is(err, ErrNotReview) || strings.Contains(th.Title, "review") {
					t.Errorf("left: %q, %v", th.Title, err)
				}
				if _, err := e.DeleteThread(ctx, th.ID, true); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := e.StartReview(ctx, parent, ReviewOptions{Author: "rev"}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestReviewRemoteSplit: a pull that takes this machine's line of the
// reviewed thread and worktree as forks maps what a review's records
// name with them: the review still agrees with where it was forked
// from, and its verdicts pin the same files.
func TestReviewRemoteSplit(t *testing.T) {
	_, b, wt, thread, _, _ := diverge(t)
	ctx := context.Background()
	f, err := b.e.StartReview(ctx, thread, ReviewOptions{Author: "rev", HasGuide: true, Guide: "b.txt is new"})
	if err != nil {
		t.Fatal(err)
	}
	review := f.Thread.ID
	if _, err := b.e.AddVerdict(ctx, review, VerdictOptions{Decision: ReviewApprove, Text: "fine", Author: "rev", NoNote: true}); err != nil {
		t.Fatal(err)
	}
	before, err := b.e.Review(review)
	if err != nil || before.Of.Thread != thread || before.Base.Worktree != wt {
		t.Fatalf("before the pull: %+v, %v", before, err)
	}
	baseFiles := headOf(t, b.e, wt).Manifest

	res := b.pullWith(t, PullOptions{Fork: true})
	wf, tf := forkOf(t, res, worktreeKey(wt)), forkOf(t, res, threadKey(thread))
	rv, err := b.e.Review(review)
	if err != nil {
		t.Fatalf("after the pull: %v", err)
	}
	if rv.Of.Thread != tf || rv.Of.Event != before.Of.Event || rv.Base.Worktree != wf || rv.Candidate != before.Candidate ||
		rv.Guide == nil || rv.Guide.Text != "b.txt is new" || len(rv.Verdicts) != 1 || *rv.Verdicts[0].Base != rv.Base {
		t.Fatalf("after the pull: %+v (was %+v)", rv, before)
	}
	// The base is the same files, in the fork.
	st, err := b.e.StateAt(rv.Base.Worktree, rv.Base.Seq)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Manifest) != len(baseFiles) {
		t.Errorf("the base has %d files, %d before", len(st.Manifest), len(baseFiles))
	}
	for p, ent := range baseFiles {
		if got, ok := st.Manifest[p]; !ok || !got.Equal(&ent) {
			t.Errorf("the base's %s changed", p)
		}
	}
	// The records say so in their text and their fields alike.
	events, err := b.e.Events(review)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		r := ReviewRecordOf(&ev)
		if r == nil {
			continue
		}
		if ev.Ref != r.ref() || !strings.HasPrefix(ev.Text, noteHeader(ev.Label, ev.Ref)) {
			t.Errorf("#%d: reference %q, text %q", ev.Seq, ev.Ref, ev.Text)
		}
		if r.Base != nil && r.Base.Worktree != wf {
			t.Errorf("#%d names %+v", ev.Seq, r.Base)
		}
	}
	// And a verdict is still given there.
	if _, err := b.e.AddVerdict(ctx, review, VerdictOptions{Decision: ReviewRequestChanges, Author: "rev", NoNote: true}); err != nil {
		t.Fatal(err)
	}
}

// TestReviewRemoteSplitOwn: a review both machines gave a verdict in
// diverged. The remote's line stays the review; this machine's line
// is its fork, and the reviewed thread's note of this machine's
// verdict follows the verdict there, instead of pointing at the
// remote's verdict of the same number.
func TestReviewRemoteSplitOwn(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	_, thread, coA := a.start(t)
	a.work(t, thread, coA, "base.txt", "base\n")
	f, err := a.e.StartReview(ctx, thread, ReviewOptions{Author: "rev"})
	if err != nil {
		t.Fatal(err)
	}
	review := f.Thread.ID
	a.push(t)
	b.pull(t)
	va, err := a.e.AddVerdict(ctx, review, VerdictOptions{Decision: ReviewApprove, Author: "ann"})
	if err != nil {
		t.Fatal(err)
	}
	a.push(t)
	vb, err := b.e.AddVerdict(ctx, review, VerdictOptions{Decision: ReviewRequestChanges, Text: "not yet", Author: "bob"})
	if err != nil || vb.Note == nil || vb.Event.Seq != va.Event.Seq {
		t.Fatalf("b's verdict: %+v, %v (a's is #%d)", vb, err, va.Event.Seq)
	}
	res := b.pullWith(t, PullOptions{Fork: true})
	rf, tf := forkOf(t, res, threadKey(review)), forkOf(t, res, threadKey(thread))

	// The review is the remote's line, with its verdict.
	rv, err := b.e.Review(review)
	if err != nil || len(rv.Verdicts) != 1 || rv.Verdicts[0].Decision != ReviewApprove {
		t.Fatalf("the review after the pull: %+v, %v", rv, err)
	}
	// This machine's line is a fork of it: its records are history.
	if _, err := b.e.Review(rf); !errors.Is(err, ErrNotReview) {
		t.Errorf("the review's fork: %v", err)
	}
	fe, err := b.e.Events(rf)
	if err != nil {
		t.Fatal(err)
	}
	mine := fe[vb.Event.Seq-1]
	if r := ReviewRecordOf(&mine); r == nil || r.Kind != ReviewRequestChanges || r.Review != review {
		t.Fatalf("the fork's #%d: %+v", mine.Seq, mine)
	}
	// The note of it, now in the reviewed thread's fork, points there.
	pe, err := b.e.Events(tf)
	if err != nil {
		t.Fatal(err)
	}
	var note *Event
	for i := range pe {
		if pe[i].IsNote() && pe[i].Author == "bob" {
			note = &pe[i]
		}
	}
	want := rf + "#" + strconv.FormatInt(vb.Event.Seq, 10)
	if note == nil || note.Ref != want || !strings.HasPrefix(note.Text, noteHeader(reviewLabel, want)+"\n") || note.NoteBody() != "request-changes: not yet" {
		t.Fatalf("b's note: %+v, want a reference to %s", note, want)
	}
	// The remote's note points at the remote's verdict, as it did.
	oe, err := b.e.Events(thread)
	if err != nil {
		t.Fatal(err)
	}
	if last := oe[len(oe)-1]; !last.IsNote() || last.Author != "ann" || last.Ref != review+"#"+strconv.FormatInt(va.Event.Seq, 10) {
		t.Errorf("a's note: %+v", last)
	}
}

// TestReviewStartUntitled: a review whose title can't be written is
// made all the same, and StartReview returns it with a warning: its
// records are recorded by then.
func TestReviewStartUntitled(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to a folder without write permission")
	}
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	parent, _, _ := threadWith(t, e, r.Dir)
	var dir string
	e.step = func(name string) error {
		if name != "review-title" {
			return nil
		}
		all, err := e.ListThreads(false)
		if err != nil {
			return err
		}
		for _, th := range all {
			if th.ID != parent {
				if dir, err = e.s.ThreadDir(th.ID); err != nil {
					return err
				}
			}
		}
		return os.Chmod(dir, 0o555)
	}
	f, err := e.StartReview(ctx, parent, ReviewOptions{Author: "rev"})
	e.step = nil
	if dir != "" {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err != nil || f == nil || len(f.Warnings) != 1 || !strings.Contains(f.Warnings[0], "thread rename") || f.Thread.Title != "work (fork)" {
		t.Fatalf("start: %+v, %v", f, err)
	}
	if rv, err := e.Review(f.Thread.ID); err != nil || rv.Candidate != f.Worktrees[0].Worktree {
		t.Fatalf("the review: %+v, %v", rv, err)
	}
}

// TestReviewApply: applying a verdict merges the review's worktree at
// the record the verdict pinned, not at its head, into the reviewed
// thread's worktree, and credits the lines to their writer.
func TestReviewApply(t *testing.T) {
	e, parent, wt, dir, f := reviewScene(t, ReviewOptions{})
	ctx := context.Background()
	review := f.Thread.ID
	cwt, cdir := forkedWorktree(t, e, f)

	// The reviewer suggests a change, gives a verdict on it, and goes
	// on editing; the reviewed thread goes on too.
	write(t, cdir, "mod.txt", "the change, said better\n", 0o644)
	doSync(t, e, cdir, SyncOptions{Author: "rev"})
	v1, err := e.AddVerdict(ctx, review, VerdictOptions{Decision: ReviewRequestChanges, Text: "say it better", Author: "rev"})
	if err != nil || v1.Candidate != (StateRef{cwt, 1}) {
		t.Fatalf("verdict: %+v, %v", v1, err)
	}
	write(t, cdir, "mod.txt", "a later thought\n", 0o644)
	doSync(t, e, cdir, SyncOptions{Author: "rev"})
	write(t, cdir, "mod.txt", "not even synced\n", 0o644)
	write(t, dir, "other.txt", "the thread's own work\n", 0o644)

	// No verdict of it: an event that is none, and another thread's.
	if _, err := e.ApplyVerdict(ctx, review, v1.Event.Seq-1, MergeOptions{Author: "ann"}); err == nil || !strings.Contains(err.Error(), "is no verdict of it") {
		t.Fatalf("an event that is no verdict: %v", err)
	}
	if _, err := e.ApplyVerdict(ctx, parent, 0, MergeOptions{Author: "ann"}); !errors.Is(err, ErrNotReview) {
		t.Fatalf("applying a thread that is no review: %v", err)
	}
	ff, err := e.ForkThread(ctx, review, ForkOptions{At: &v1.Event.Seq})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.ApplyVerdict(ctx, ff.Thread.ID, v1.Event.Seq, MergeOptions{Author: "ann"}); !errors.Is(err, ErrNotReview) {
		t.Fatalf("applying a copied verdict: %v", err)
	}

	res, err := e.ApplyVerdict(ctx, review, v1.Event.Seq, MergeOptions{Author: "ann"})
	if err != nil {
		t.Fatal(err)
	}
	m := res.Merge
	if res.Of != parent || res.Verdict.Event != v1.Event.Seq || m.Src != (StateRef{cwt, 1}) || m.Dest != wt || m.UpToDate || len(m.Conflicts) != 0 {
		t.Fatalf("applied: %+v, merge %+v", res, m)
	}
	// The pinned state, with the thread's own work, on disk and
	// recorded; nothing of the review's checkout was synced.
	if got := read(t, dir, "mod.txt"); got != "the change, said better\n" {
		t.Errorf("mod.txt in the reviewed checkout: %q", got)
	}
	if got := read(t, dir, "other.txt"); got != "the thread's own work\n" || !hasPath(t, e, wt, "other.txt") {
		t.Errorf("other.txt: %q", got)
	}
	if head := lastSeq(t, e, cwt); head != 2 {
		t.Errorf("the review's worktree is at %d: its checkout was synced", head)
	}
	if got := read(t, cdir, "mod.txt"); got != "not even synced\n" {
		t.Errorf("the review's checkout: %q", got)
	}
	// Blame: the line is the reviewer's, written in the review.
	bl, err := e.Blame(ctx, filepath.Join(dir, "mod.txt"), BlameOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(bl.Lines) != 1 || bl.Lines[0].Edit == nil || bl.Lines[0].Edit.Worktree != cwt || bl.Lines[0].Edit.Author.Name != "rev" {
		t.Errorf("blame: %+v", bl.Lines)
	}

	// Again: nothing to merge. The last verdict, by default: the head
	// it was given on.
	if res, err = e.ApplyVerdict(ctx, review, v1.Event.Seq, MergeOptions{Author: "ann"}); err != nil || !res.Merge.UpToDate {
		t.Fatalf("applied twice: %+v, %v", res, err)
	}
	two := int64(2)
	v2, err := e.AddVerdict(ctx, review, VerdictOptions{Decision: ReviewApprove, Author: "rev", At: &two, NoNote: true})
	if err != nil {
		t.Fatal(err)
	}
	if res, err = e.ApplyVerdict(ctx, review, 0, MergeOptions{Agent: "claude-code"}); err != nil || res.Verdict.Event != v2.Event.Seq || res.Merge.Src != (StateRef{cwt, 2}) {
		t.Fatalf("the last verdict: %+v, %v", res, err)
	}
	if got := read(t, dir, "mod.txt"); got != "a later thought\n" {
		t.Errorf("mod.txt after the last verdict: %q", got)
	}
	if _, err := e.ApplyVerdict(ctx, review, 0, MergeOptions{Author: "ann", Agent: "claude-code"}); err == nil {
		t.Error("a merge by a person and an agent")
	}

	// The reviewed thread gave its worktree up: the verdict's changes
	// were for that thread's files.
	if _, _, err := e.Detach(ctx, wt, parent); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ApplyVerdict(ctx, review, 0, MergeOptions{Author: "ann"}); err == nil || !strings.Contains(err.Error(), "no longer owns") {
		t.Fatalf("after the reviewed thread detached: %v", err)
	}
}

// TestReviewApplyNone: a review without a verdict has nothing to apply.
func TestReviewApplyNone(t *testing.T) {
	e, _, _, _, f := reviewScene(t, ReviewOptions{})
	if _, err := e.ApplyVerdict(context.Background(), f.Thread.ID, 0, MergeOptions{Author: "ann"}); err == nil || !strings.Contains(err.Error(), "no verdict to apply") {
		t.Fatalf("without a verdict: %v", err)
	}
}

// TestReviewRemoteSplitJoint: a review here only whose reviewed thread
// and base both fork, with only one of them past the common prefix when
// the review started, follows this machine's line as one: its parent,
// records, base and candidate's fork_origin all name the forks, so its
// verdicts are noted in the reviewed thread's fork and applied there.
func TestReviewRemoteSplitJoint(t *testing.T) {
	for _, past := range []string{"worktree", "thread"} {
		t.Run(past, func(t *testing.T) {
			a, b, _ := twoMachines(t)
			ctx := context.Background()
			wt, thread, coA := a.start(t)
			a.work(t, thread, coA, "base.txt", "base\n")
			a.push(t)
			b.pull(t)
			create(t, b.e, CreateOptions{Repo: b.repo})
			coB := mount(t, b.e, MountOptions{Worktree: wt, Dir: filepath.Join(t.TempDir(), "cob")}).Path
			a.work(t, thread, coA, "a.txt", "from a\n")
			a.push(t)
			edit := func() {
				write(t, coB, "b.txt", "from b\n", 0o644)
				doSync(t, b.e, coB, SyncOptions{Author: "bob"})
			}
			if past == "worktree" {
				edit() // the worktree moves on, the thread has no event of it
			} else if _, err := b.e.AppendMessage(ctx, thread, MessageOptions{Role: RoleUser, Author: "bob", Text: "look at it"}); err != nil {
				t.Fatal(err)
			}
			f, err := b.e.StartReview(ctx, thread, ReviewOptions{Author: "rev"})
			if err != nil {
				t.Fatal(err)
			}
			review := f.Thread.ID
			cwt, cdir := forkedWorktree(t, b.e, f)
			write(t, cdir, "c.txt", "suggested\n", 0o644)
			doSync(t, b.e, cdir, SyncOptions{Author: "rev"})
			// The verdict's note makes the thread move on here too.
			v, err := b.e.AddVerdict(ctx, review, VerdictOptions{Decision: ReviewApprove, Author: "rev"})
			if err != nil {
				t.Fatal(err)
			}
			if past == "thread" {
				edit()
			}

			res := b.pullWith(t, PullOptions{Fork: true})
			wf, tf := forkOf(t, res, worktreeKey(wt)), forkOf(t, res, threadKey(thread))
			rv, err := b.e.Review(review)
			if err != nil {
				t.Fatalf("after the pull: %v", err)
			}
			if rv.Of.Thread != tf || rv.Base.Worktree != wf {
				t.Fatalf("the review straddles the lines: of %+v, base %+v (forks %s, %s)", rv.Of, rv.Base, tf, wf)
			}
			if c, err := b.e.Worktree(cwt); err != nil || c.ForkOrigin == nil || *c.ForkOrigin != rv.Base {
				t.Fatalf("the candidate's fork_origin: %+v, %v", c, err)
			}
			if _, err := b.e.ApplyVerdict(ctx, review, v.Event.Seq, MergeOptions{Author: "ann"}); err != nil {
				t.Fatalf("applying the verdict: %v", err)
			}
			if !hasPath(t, b.e, wf, "c.txt") {
				t.Error("the suggestion wasn't merged into the worktree's fork")
			}
		})
	}
}

// TestReviewRemoteSplitBaseBeforePrefix (#161): a review here only of
// an event past the thread's common prefix, whose base is before the
// worktree's (a worktree-only push published later work): the split
// moves the review to the thread's fork and keeps its exact pin, and
// its verdict is applied to the worktree's fork, which the reviewed
// event names there, with the pinned state as the merge base. Once the
// fork no longer holds that worktree the verdict is refused.
func TestReviewRemoteSplitBaseBeforePrefix(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt, thread, coA := a.start(t)
	a.work(t, thread, coA, "base.txt", "base\n")
	a.push(t)
	b.pull(t)
	create(t, b.e, CreateOptions{Repo: b.repo})
	coB := mount(t, b.e, MountOptions{Worktree: wt, Dir: filepath.Join(t.TempDir(), "cob")}).Path
	// The reviewed event, here only, at the pinned state s.
	msg, err := b.e.AppendMessage(ctx, thread, MessageOptions{Role: RoleUser, Author: "bob", Text: "look at it"})
	if err != nil {
		t.Fatal(err)
	}
	s := headOf(t, b.e, wt).Seq
	// Later work on the worktree, published alone: the worktree's
	// common prefix passes s, the thread's stays before the event.
	write(t, coB, "mid.txt", "mid\n", 0o644)
	doSync(t, b.e, coB, SyncOptions{Author: "bob"})
	if _, err := b.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Worktrees: []string{wt}}}); err != nil {
		t.Fatal(err)
	}
	// Both diverge.
	a.pull(t)
	a.work(t, thread, coA, "a.txt", "from a\n")
	a.push(t)
	write(t, coB, "b.txt", "from b\n", 0o644)
	doSync(t, b.e, coB, SyncOptions{Author: "bob"})
	at := msg.Event.Seq
	f, err := b.e.StartReview(ctx, thread, ReviewOptions{Author: "rev", At: &at})
	if err != nil {
		t.Fatal(err)
	}
	review := f.Thread.ID
	cwt, cdir := forkedWorktree(t, b.e, f)
	write(t, cdir, "c.txt", "suggested\n", 0o644)
	doSync(t, b.e, cdir, SyncOptions{Author: "rev"})
	v, err := b.e.AddVerdict(ctx, review, VerdictOptions{Decision: ReviewApprove, Author: "rev"})
	if err != nil {
		t.Fatal(err)
	}

	res := b.pullWith(t, PullOptions{Fork: true})
	wf, tf := forkOf(t, res, worktreeKey(wt)), forkOf(t, res, threadKey(thread))
	rv, err := b.e.Review(review)
	if err != nil {
		t.Fatalf("after the pull: %v", err)
	}
	pin := StateRef{Worktree: wt, Seq: s}
	if rv.Of.Thread != tf || rv.Base != pin {
		t.Fatalf("the review: of %+v, base %+v (forks %s, %s; pinned %+v)", rv.Of, rv.Base, tf, wf, pin)
	}
	if c, err := b.e.Worktree(cwt); err != nil || c.ForkOrigin == nil || *c.ForkOrigin != pin {
		t.Fatalf("the candidate's fork_origin: %+v, %v", c, err)
	}
	if len(rv.Verdicts) != 1 || rv.Verdicts[0].Base == nil || *rv.Verdicts[0].Base != pin {
		t.Fatalf("the verdicts: %+v", rv.Verdicts)
	}
	remoteLine := headOf(t, b.e, wt).Seq
	ap, err := b.e.ApplyVerdict(ctx, review, v.Event.Seq, MergeOptions{Author: "ann"})
	if err != nil {
		t.Fatalf("applying the verdict: %v", err)
	}
	if ap.Merge.Dest != wf || ap.Merge.Base == nil || ap.Merge.Base.State == nil || *ap.Merge.Base.State != pin {
		t.Fatalf("the merge: into %s, base %+v (want %s, %+v)", ap.Merge.Dest, ap.Merge.Base, wf, pin)
	}
	for _, p := range []string{"c.txt", "mid.txt", "b.txt"} {
		if !hasPath(t, b.e, wf, p) {
			t.Errorf("the worktree's fork lacks %s", p)
		}
	}
	if headOf(t, b.e, wt).Seq != remoteLine || hasPath(t, b.e, wt, "c.txt") {
		t.Error("the remote's line of the worktree changed")
	}
	if again, err := b.e.ApplyVerdict(ctx, review, v.Event.Seq, MergeOptions{Author: "ann"}); err != nil || !again.Merge.UpToDate {
		t.Fatalf("applying it again: %+v, %v", again, err)
	}

	// The thread's fork takes the pinned worktree too: the verdict is
	// still for the worktree's fork, which the event named.
	if _, _, err := b.e.Detach(ctx, wt, thread); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.e.Attach(ctx, wt, tf); err != nil {
		t.Fatal(err)
	}
	if again, err := b.e.ApplyVerdict(ctx, review, v.Event.Seq, MergeOptions{Author: "ann"}); err != nil || again.Merge.Dest != wf {
		t.Fatalf("applying it with the pinned worktree held too: %+v, %v", again, err)
	}
	if hasPath(t, b.e, wt, "c.txt") {
		t.Error("the suggestion went to the pinned worktree")
	}
	// Once the thread's fork lets go of the worktree's fork, the
	// verdict is refused, though it holds the pinned worktree.
	if _, _, err := b.e.Detach(ctx, wf, tf); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.ApplyVerdict(ctx, review, v.Event.Seq, MergeOptions{Author: "ann"}); err == nil || !strings.Contains(err.Error(), "no longer owns worktree "+wf) {
		t.Fatalf("applying it once the fork let go: %v", err)
	}
}

// TestReviewApplyPinnedWorktree: a review of a thread that owns the
// worktree it pinned is applied there, whatever worktree the reviewed
// event names (owner events still pending when it started): only a
// split of diverged history moves a verdict to a fork of it.
func TestReviewApplyPinnedWorktree(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	t0, b, _ := threadWith(t, e, r.Dir)
	f, err := e.ForkThread(ctx, t0, ForkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t1, fw := f.Thread.ID, f.Worktrees[0].Worktree
	// t1 lets go of its fork and takes b, both interrupted before their
	// events: the events still say t1 holds the fork.
	stopAt(e, "owner-event")
	if _, _, err := e.Detach(ctx, fw, t1); !errors.Is(err, errCrash) {
		t.Fatalf("the detach: %v", err)
	}
	e.step = nil
	if _, _, err := e.Detach(ctx, b, t0); err != nil {
		t.Fatal(err)
	}
	stopAt(e, "owner-event")
	if _, _, err := e.Attach(ctx, b, t1); !errors.Is(err, errCrash) {
		t.Fatalf("the attach: %v", err)
	}
	e.step = nil
	rs, err := e.StartReview(ctx, t1, ReviewOptions{Author: "rev"})
	if err != nil {
		t.Fatal(err)
	}
	review := rs.Thread.ID
	if rv, err := e.Review(review); err != nil || rv.Base.Worktree != b {
		t.Fatalf("the review pins %+v, %v; want %s", rv, err, b)
	}
	_, cdir := forkedWorktree(t, e, rs)
	write(t, cdir, "c.txt", "suggested\n", 0o644)
	doSync(t, e, cdir, SyncOptions{Author: "rev"})
	v, err := e.AddVerdict(ctx, review, VerdictOptions{Decision: ReviewApprove, Author: "rev"})
	if err != nil {
		t.Fatal(err)
	}
	// t1 holds the fork again too.
	if _, _, err := e.Attach(ctx, fw, t1); err != nil {
		t.Fatal(err)
	}
	ap, err := e.ApplyVerdict(ctx, review, v.Event.Seq, MergeOptions{Author: "ann"})
	if err != nil || ap.Merge.Dest != b {
		t.Fatalf("applied %+v, %v; want into %s", ap, err, b)
	}
	if hasPath(t, e, fw, "c.txt") || !hasPath(t, e, b, "c.txt") {
		t.Error("the suggestion went to the fork")
	}
	// Handed back to the thread t1 was forked from, b is refused, and
	// nothing goes to the fork t1 holds.
	if _, _, err := e.Detach(ctx, b, t1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.Attach(ctx, b, t0); err != nil {
		t.Fatal(err)
	}
	if ap, err := e.ApplyVerdict(ctx, review, v.Event.Seq, MergeOptions{Author: "ann"}); err == nil || !strings.Contains(err.Error(), "no longer owns worktree "+b) {
		t.Fatalf("applied once b went back: %+v, %v", ap, err)
	}
}
