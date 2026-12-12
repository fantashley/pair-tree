package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
)

// TestTimeline: a worktree's records as entries: runs of one credit
// across batches, commits with the turns they hold, pages that cut
// between entries only.
func TestTimeline(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Write("b.txt", "b\n", 0o644)
	r.Commit("first")
	thread, wt, dir := threadWith(t, e, r.Dir)
	ctx := context.Background()
	commit := func(msg string) string {
		t.Helper()
		git(t, dir, "add", "-A")
		git(t, dir, "commit", "-qm", msg)
		return git(t, dir, "rev-parse", "HEAD")
	}
	turn := func(prompt string, writes ...map[string]string) int64 {
		t.Helper()
		ap := appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: prompt, Sync: true})
		setTurn(t, e, thread, &OpenTurn{Session: "s1", Agent: "claude-code", Prompt: ap.Event.Seq})
		for _, files := range writes {
			for p, data := range files {
				write(t, dir, p, data, 0o644)
			}
			doSync(t, e, dir, SyncOptions{Agent: "claude-code", InTurn: true, Model: "model-x"})
		}
		appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Author: "claude-code", Text: "done"})
		setTurn(t, e, thread, nil)
		return ap.Event.Seq
	}
	// Turn one: three syncs, a.txt twice.
	t1 := turn("one", map[string]string{"a.txt": "a1\n"}, map[string]string{"b.txt": "b1\n"}, map[string]string{"a.txt": "a2\n"})
	// A person, outside any turn.
	write(t, dir, "a.txt", "a2\nbob\n", 0o644)
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	c1 := commit("commit one")
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	// Turn two writes a.txt; turn three b.txt and a new file.
	t2 := turn("two", map[string]string{"a.txt": "a3\nbob\n"})
	t3 := turn("three", map[string]string{"b.txt": "b2\n", "c.txt": "c\n"})
	c2 := commit("commit two")
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	// The same tree committed again (an amended message): it holds the
	// same edits.
	git(t, dir, "commit", "-q", "--amend", "-m", "commit two, reworded")
	c3 := git(t, dir, "rev-parse", "HEAD")
	doSync(t, e, dir, SyncOptions{Author: "Bob"})

	v, err := readOnly(t, e).NewHistory().View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	all, next, err := v.Timeline(ctx, wt, 0, 100)
	if err != nil || next != 0 {
		t.Fatalf("timeline: next %d, %v", next, err)
	}
	type row struct {
		kind    string
		event   int64
		author  string
		edits   int
		batches int
		commit  string
	}
	var got []row
	for _, en := range all {
		rw := row{kind: en.Kind, event: en.Event, author: en.Author.Name, edits: en.Edits, batches: en.Batches}
		if en.Commit != nil {
			rw.commit, rw.batches = en.Commit.Commit, 0
		}
		got = append(got, rw)
	}
	want := []row{
		{kind: TimelineCommit, commit: c3},
		{kind: TimelineCommit, commit: c2},
		{TimelineEdits, t3, "claude-code", 2, 1, ""},
		{TimelineEdits, t2, "claude-code", 1, 1, ""},
		{kind: TimelineCommit, commit: c1},
		{TimelineEdits, 0, "Bob", 1, 1, ""},
		{TimelineEdits, t1, "claude-code", 3, 3, ""},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("timeline\n%+v\nwant\n%+v", got, want)
	}
	// Turn one's paths: the last written first, a.txt counted twice.
	first := all[len(all)-1]
	if len(first.Paths) != 2 || first.Paths[0].Path != "a.txt" || first.Paths[0].Count != 2 || first.Paths[0].Seq != first.Last ||
		first.Paths[1].Path != "b.txt" || first.First != 1 || first.Last != 3 || first.Author.Model != "model-x" || first.Thread != thread {
		t.Errorf("turn one's entry: %+v", first)
	}
	// What the commits hold: the first, turn one's edits and Bob's; the
	// second, turns two and three, and nothing from before the first.
	turnsOf := func(en TimelineEntry) string {
		s := ""
		for _, ct := range en.Turns {
			s += fmt.Sprintf("%d%v ", ct.Event, ct.Paths)
		}
		return fmt.Sprintf("%s+%d", s, en.Outside)
	}
	if got, want := turnsOf(all[4]), fmt.Sprintf("%d[a.txt b.txt] +1", t1); got != want {
		t.Errorf("the first commit holds %s, want %s", got, want)
	}
	second := fmt.Sprintf("%d[b.txt c.txt] %d[a.txt] +0", t3, t2)
	if got := turnsOf(all[1]); got != second {
		t.Errorf("the second commit holds %s, want %s", got, second)
	}
	if got := turnsOf(all[0]); got != second {
		t.Errorf("the reworded commit holds %s, want %s", got, second)
	}

	// Pages of two: each entry once, whole, in the same order.
	var paged []TimelineEntry
	to := int64(0)
	for {
		page, next, err := v.Timeline(ctx, wt, to, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) > 2 || len(page) == 0 {
			t.Fatalf("a page of %d entries", len(page))
		}
		paged = append(paged, page...)
		if next == 0 {
			break
		}
		if next != page[len(page)-1].First-1 {
			t.Fatalf("the page ends at %d and the next starts at %d", page[len(page)-1].First, next)
		}
		to = next
	}
	if !reflect.DeepEqual(paged, all) {
		t.Errorf("paged\n%+v\nwhole\n%+v", paged, all)
	}
	// Out of time: the list, and what a commit holds, stop.
	done, cancelDone := context.WithCancel(ctx)
	cancelDone()
	fresh, err := readOnly(t, e).NewHistory().View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := fresh.Timeline(done, wt, 0, 100); !errors.Is(err, context.Canceled) {
		t.Errorf("a timeline under a cancelled context: %v", err)
	}
	if _, _, err := fresh.CommitTurns(done, wt, all[1].Commit); !errors.Is(err, context.Canceled) {
		t.Errorf("a commit's turns under a cancelled context: %v", err)
	}
	// From a record inside a run: the run's records up to it.
	mid, _, err := v.Timeline(ctx, wt, 2, 10)
	if err != nil || len(mid) != 1 || mid[0].First != 1 || mid[0].Last != 2 || mid[0].Edits != 2 {
		t.Errorf("from record 2 down: %+v, %v", mid, err)
	}
	if _, _, err := v.Timeline(ctx, "wt_000000000000", 0, 10); err == nil {
		t.Error("a timeline of no worktree")
	}
	// The commits' subjects, from a repository of the project here; a
	// commit none holds is left out, and so is everything when the
	// checkout that holds them is gone.
	w, err := e.Worktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	ro := readOnly(t, e)
	missing := "0123456789012345678901234567890123456789"
	sums, err := ro.CommitSummaries(ctx, w.Project, []string{c1, c3, missing, c1, "not-a-commit"})
	if err != nil || len(sums) != 2 || sums[c1].Subject != "commit one" || sums[c3].Subject != "commit two, reworded" ||
		sums[c1].Author != "Test Author <author@example.com>" || sums[c1].Time.IsZero() {
		t.Errorf("summaries %+v, %v", sums, err)
	}
	if _, err := ro.CommitSummaries(done, w.Project, []string{c1}); err == nil {
		t.Error("summaries under a cancelled context")
	}
	// A replacement ref doesn't change what a commit's ID shows; a
	// commit object too large to read is left out, the others kept; a
	// long subject is cut.
	git(t, dir, "replace", c1, c3)
	long := strings.Repeat("s", 500)
	git(t, dir, "commit", "-q", "--allow-empty", "-m", long)
	cLong := git(t, dir, "rev-parse", "HEAD")
	msg := filepath.Join(t.TempDir(), "message")
	if err := os.WriteFile(msg, []byte("huge\n\n"+strings.Repeat("x", 300<<10)), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "commit", "-q", "--allow-empty", "-F", msg)
	cHuge := git(t, dir, "rev-parse", "HEAD")
	sums, err = ro.CommitSummaries(ctx, w.Project, []string{c1, cLong, cHuge})
	if err != nil || len(sums) != 2 || sums[c1].Subject != "commit one" || len([]rune(sums[cLong].Subject)) != 201 {
		t.Errorf("summaries with a replacement, a long subject and a huge commit: %+v, %v", sums, err)
	}
	if err := os.Rename(dir, dir+".away"); err != nil {
		t.Fatal(err)
	}
	if sums, err := ro.CommitSummaries(ctx, w.Project, []string{c1}); err != nil || len(sums) != 0 {
		t.Errorf("summaries without the folder: %+v, %v", sums, err)
	}
}

// TestCommitTurnsLateMatch: what a commit holds is decided by the
// commit records before it, so a later commit that matches an older
// version of a file doesn't take a turn away from it.
func TestCommitTurnsLateMatch(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Commit("first")
	thread, wt, dir := threadWith(t, e, r.Dir)
	ctx := context.Background()
	turn := func(prompt, data string) int64 {
		t.Helper()
		ap := appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: prompt, Sync: true})
		setTurn(t, e, thread, &OpenTurn{Session: "s1", Agent: "claude-code", Prompt: ap.Event.Seq})
		write(t, dir, "a.txt", data, 0o644)
		doSync(t, e, dir, SyncOptions{Agent: "claude-code", InTurn: true})
		appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Author: "claude-code", Text: "done"})
		setTurn(t, e, thread, nil)
		return ap.Event.Seq
	}
	t1 := turn("one", "x\n")
	t2 := turn("two", "y\n")
	git(t, dir, "commit", "-qam", "both turns")
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	holds := func() string {
		t.Helper()
		v, err := readOnly(t, e).NewHistory().View(ctx)
		if err != nil {
			t.Fatal(err)
		}
		all, _, err := v.Timeline(ctx, wt, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		out := ""
		for i := len(all) - 1; i >= 0; i-- {
			if all[i].Commit == nil {
				continue
			}
			out += "["
			for _, ct := range all[i].Turns {
				out += fmt.Sprint(ct.Event, " ")
			}
			out += "]"
		}
		return out
	}
	want := fmt.Sprintf("[%d %d ]", t2, t1)
	if got := holds(); got != want {
		t.Fatalf("the commit holds %s, want %s", got, want)
	}
	// A commit of the first turn's version, made without the file on
	// disk changing between two syncs: its record matches the first
	// turn's edit.
	write(t, dir, "a.txt", "x\n", 0o644)
	git(t, dir, "commit", "-qam", "back to the first turn's")
	write(t, dir, "a.txt", "y\n", 0o644)
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	if got, want := holds(), want+fmt.Sprintf("[%d ]", t1); got != want {
		t.Errorf("after a later commit matched the older version, the commits hold %s, want %s", got, want)
	}
	// The first commit again, its message amended: the same content, so
	// the same turns, though a commit of the older version came between.
	git(t, dir, "commit", "-qam", "both turns, again")
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	if got, want := holds(), want+fmt.Sprintf("[%d ][%d %d ]", t1, t2, t1); got != want {
		t.Errorf("after the same content was committed again, the commits hold %s, want %s", got, want)
	}
	// The reverse: the first turn's edit is held by all three commits
	// (two of them matched the later version), the second turn's by the
	// two that matched its version.
	v, err := readOnly(t, e).NewHistory().View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for turn, want := range map[int64]int{t1: 3, t2: 2} {
		var edits []TurnEdit
		for seq := int64(1); ; seq++ {
			r, ok := v.Record(wt, seq)
			if !ok {
				break
			}
			if r.Edit != nil && r.Edit.Event != nil && *r.Edit.Event == turn {
				edits = append(edits, TurnEdit{Worktree: wt, Edit: r.Edit})
			}
		}
		tcs, err := v.TurnCommits(ctx, edits)
		if err != nil || len(edits) != 1 || len(tcs) != want {
			t.Errorf("turn %d (%d edits) is held by %d commits, want %d: %+v, %v", turn, len(edits), len(tcs), want, tcs, err)
		}
	}
}

// TestTurnSteps: the indexed lookup of an old edit's turn is
// derivedEvent's answer, for every sequence.
func TestTurnSteps(t *testing.T) {
	h := func(n int64) map[string]int64 { return map[string]int64{"wt_a": n} }
	p := func(n int64) *int64 { return &n }
	evs := []Event{
		{Seq: 1, Kind: EventAttach, Worktree: "wt_a", Head: p(0)},
		{Seq: 2, Kind: EventMessage, Role: RoleUser, Heads: h(0)},
		{Seq: 3, Kind: EventMessage, Role: RoleSystem, Heads: h(2)},
		{Seq: 4, Kind: EventMessage, Role: RoleAgent, Heads: h(4)},
		{Seq: 5, Kind: EventMessage, Role: RoleUser, Heads: map[string]int64{"wt_b": 9}},
		{Seq: 6, Kind: EventMessage, Role: RoleUser, Heads: h(6)},
		{Seq: 7, Kind: EventMessage, Role: RoleUser, Heads: h(6)},
		{Seq: 8, Kind: EventRevert, Heads: h(9)},
		{Seq: 9, Kind: EventMessage, Role: RoleUser, Heads: h(8)},
		{Seq: 10, Kind: EventDetach, Worktree: "wt_a", Head: p(12)},
		{Seq: 11, Kind: EventAttach, Worktree: "wt_b", Head: p(1)},
		{Seq: 12, Kind: EventMessage, Role: RoleUser, Heads: h(12)},
	}
	for _, wt := range []string{"wt_a", "wt_b", "wt_c"} {
		ts, err := newTurnSteps(context.Background(), evs, wt)
		if err != nil {
			t.Fatal(err)
		}
		for seq := int64(0); seq <= 15; seq++ {
			var want int64
			if at := derivedEvent(evs, wt, seq); at != nil {
				want = *at
			}
			if got := ts.event(seq); got != want {
				t.Errorf("%s record %d: turn %d, derivedEvent says %d", wt, seq, got, want)
			}
		}
	}
}

// TestTimelineMerge: a merge's edits and its record are one entry, and
// an edit recorded before edits named their turn gets the turn blame
// derives for it.
func TestTimelineMerge(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	r.Commit("first")
	thread, wt, dir := threadWith(t, e, r.Dir)
	ctx := context.Background()
	ap := appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: "go", Sync: true})
	write(t, dir, "f.txt", "one\ntwo\n", 0o644)
	// No InTurn: the edit records event 0, as one made outside a turn.
	doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	f := fork(t, e, thread, ForkOptions{})
	fwt, fdir := forkedWorktree(t, e, f)
	write(t, fdir, "g.txt", "g\n", 0o644)
	write(t, fdir, "h.txt", "h\n", 0o644)
	doSync(t, e, fdir, SyncOptions{Agent: "codex"})
	if _, err := e.MergeWorktrees(ctx, fwt, wt, MergeOptions{Author: "Bob"}); err != nil {
		t.Fatal(err)
	}
	v, err := readOnly(t, e).NewHistory().View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	all, _, err := v.Timeline(ctx, wt, 0, 10)
	if err != nil || len(all) != 2 {
		t.Fatalf("timeline %+v, %v", all, err)
	}
	m := all[0]
	if m.Kind != TimelineEdits || m.Merge == nil || m.Merge.Src.Worktree != fwt || m.Origin != OriginMerge || m.Edits != 2 || m.Batches != 1 ||
		m.Last != m.Merge.Seq || m.First != m.Last-2 || len(m.Paths) != 2 {
		t.Errorf("the merge's entry: %+v", m)
	}
	if all[1].Event != 0 || all[1].Thread != thread {
		t.Errorf("the edit outside a turn: %+v (prompt %d)", all[1], ap.Event.Seq)
	}
	// One page of one entry ends after the whole merge.
	page, next, err := v.Timeline(ctx, wt, 0, 1)
	if err != nil || len(page) != 1 || next != m.First-1 || !reflect.DeepEqual(page[0], m) {
		t.Errorf("a page of one: %+v, next %d, %v", page, next, err)
	}

	// A merge that leaves a conflict: its clean edits come first, under
	// origin merge, then the conflict and the record. Both entries name
	// the state merged: the first by its edits' source. A rename lists
	// the path it moved.
	write(t, dir, "f.txt", "ours\n", 0o644)
	if err := os.Rename(filepath.Join(dir, "g.txt"), filepath.Join(dir, "g2.txt")); err != nil {
		t.Fatal(err)
	}
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	write(t, fdir, "f.txt", "theirs\n", 0o644)
	write(t, fdir, "i.txt", "i\n", 0o644)
	doSync(t, e, fdir, SyncOptions{Agent: "codex"})
	mr, err := e.MergeWorktrees(ctx, fwt, wt, MergeOptions{Author: "Bob"})
	if err != nil || len(mr.Conflicts) != 1 {
		t.Fatalf("a merge with a conflict: %+v, %v", mr, err)
	}
	if v, err = readOnly(t, e).NewHistory().View(ctx); err != nil {
		t.Fatal(err)
	}
	all, _, err = v.Timeline(ctx, wt, 0, 3)
	if err != nil || len(all) != 3 {
		t.Fatalf("timeline %+v, %v", all, err)
	}
	conflict, clean, mine := all[0], all[1], all[2]
	if conflict.Origin != OriginConflict || conflict.Merge == nil || conflict.Merge.Src.Worktree != fwt || conflict.Paths[0].Path != "f.txt" {
		t.Errorf("the conflict's entry: %+v", conflict)
	}
	if clean.Origin != OriginMerge || clean.Merge != nil || clean.Src == nil || *clean.Src != conflict.Merge.Src || clean.Paths[0].Path != "i.txt" {
		t.Errorf("the clean edits' entry: %+v", clean)
	}
	var renamed *TimelinePath
	for i := range mine.Paths {
		if mine.Paths[i].Path == "g2.txt" {
			renamed = &mine.Paths[i]
		}
	}
	if renamed == nil || renamed.From != "g.txt" || renamed.Op != OpRename {
		t.Errorf("the rename's entry: %+v", mine)
	}
}
