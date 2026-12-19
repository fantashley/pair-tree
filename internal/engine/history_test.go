package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/store"
)

// readOnly returns an engine over e's PairDB through a read-only handle.
func readOnly(t *testing.T, e *Engine) *Engine {
	t.Helper()
	s, err := store.OpenReadOnly(e.s.Root())
	if err != nil {
		t.Fatal(err)
	}
	return New(s)
}

// TestBlameState: the blame of a recorded state is the blame of the
// file in a synced checkout, from a handle that can't write.
func TestBlameState(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\ntwo\nthree\n", 0o644)
	r.Commit("first")
	thread, wt, dir := threadWith(t, e, r.Dir)
	ap := appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: "add lines", Sync: true})
	setTurn(t, e, thread, &OpenTurn{Session: "s1", Agent: "claude-code", Prompt: ap.Event.Seq})
	write(t, dir, "f.txt", "one\nTWO\nthree\nfour\n", 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "claude-code", InTurn: true, Model: "model-x"})
	s1 := lastSeq(t, e, wt)
	appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Author: "claude-code", Text: "done"})
	setTurn(t, e, thread, nil)
	write(t, dir, "f.txt", "zero\none\nTWO\nthree\nfour\n", 0o644)
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	s2 := lastSeq(t, e, wt)
	f := fork(t, e, thread, ForkOptions{})
	fwt, fdir := forkedWorktree(t, e, f)
	write(t, fdir, "f.txt", "zero\none\nTWO\nthree\nfour\nfork\n", 0o644)
	doSync(t, e, fdir, SyncOptions{Agent: "codex"})

	ro := readOnly(t, e)
	ctx := context.Background()
	for _, c := range []struct {
		wt, dir string
	}{{wt, dir}, {fwt, fdir}} {
		want := blameFile(t, e, filepath.Join(c.dir, "f.txt"), BlameOptions{})
		got, err := ro.BlameState(ctx, StateRef{Worktree: c.wt, Seq: lastSeq(t, e, c.wt)}, "f.txt", 0)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Lines, want.Lines) {
			t.Errorf("worktree %s: state blame\n%+v\ndisk blame\n%+v", c.wt, who(got), who(want))
		}
	}
	// An earlier state.
	got, err := ro.BlameState(ctx, StateRef{Worktree: wt, Seq: s1}, "f.txt", 0)
	if err != nil {
		t.Fatal(err)
	}
	if texts(got) != "one\nTWO\nthree\nfour\n" || got.Lines[1].Edit == nil || got.Lines[1].Edit.Seq != s1 ||
		got.Lines[1].Edit.Author.Model != "model-x" || got.Lines[1].Edit.Event == nil || *got.Lines[1].Edit.Event != ap.Event.Seq {
		t.Errorf("at %d: %q %+v", s1, texts(got), got.Lines[1].Edit)
	}
	if got.Lines[0].Status != BlameGitOnly || got.Lines[0].Commit == nil {
		t.Errorf("a git-only line: %+v", got.Lines[0])
	}
	if _, err := ro.BlameState(ctx, StateRef{Worktree: wt, Seq: s2}, "nope.txt", 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("a missing path: %v", err)
	}
	if _, err := ro.BlameState(ctx, StateRef{Worktree: wt, Seq: s2 + 50}, "f.txt", 0); err == nil {
		t.Error("a state past the head was blamed")
	}
	// The commit index: a command's blame of a commit writes it; the
	// read-only handle can't.
	w, err := e.Worktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ro.CommitIndex(ctx, w.Project); !errors.Is(err, store.ErrReadOnly) {
		t.Errorf("a read-only handle caught up a commit index: %v", err)
	}
}

// TestHistoryView: the index follows a log that grows, starts over for
// one that was cut or replaced, and drops a worktree that is gone.
func TestHistoryView(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	r.Commit("first")
	thread, wt, dir := threadWith(t, e, r.Dir)
	ctx := context.Background()
	h := readOnly(t, e).NewHistory()
	view := func() *HistoryView {
		t.Helper()
		v, err := h.View(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(v.Warnings) > 0 {
			t.Fatalf("warnings %v", v.Warnings)
		}
		return v
	}
	if head, ok := view().Head(wt); !ok || head != 0 {
		t.Fatalf("head %d %v", head, ok)
	}
	for i := range 3 {
		write(t, dir, "f.txt", fmt.Sprintf("one\n%d\n", i), 0o644)
		doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	}
	v := view()
	if head, _ := v.Head(wt); head != 3 {
		t.Fatalf("head %d", head)
	}
	if got := v.Threads(wt); !reflect.DeepEqual(got, []string{thread}) {
		t.Errorf("threads %v", got)
	}
	b3 := v.BatchOf(wt, 3)
	if b3 == "" || v.BatchOf(wt, 0) != "" || v.BatchOf(wt, 4) != "" || b3 == v.BatchOf(wt, 2) {
		t.Errorf("batches %q %q", b3, v.BatchOf(wt, 2))
	}
	// The same view again reads no log anew: the same records.
	old := v.logs[wt]
	if view().logs[wt] != old {
		t.Error("an unchanged log was read again")
	}
	if n := v.Replaced(); n != 0 {
		t.Errorf("nothing was replaced yet: %d", n)
	}
	// It grows.
	write(t, dir, "g.txt", "g\n", 0o644)
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	v = view()
	if head, _ := v.Head(wt); head != 4 || v.BatchOf(wt, 3) != b3 {
		t.Fatalf("after an append: head %d", head)
	}
	if n := v.Replaced(); n != 0 {
		t.Errorf("an append replaced nothing: %d", n)
	}
	if rec, ok := v.Record(wt, 4); !ok || rec.Edit == nil || rec.Edit.Path != "g.txt" || rec.Edit.Author.Name != "Bob" {
		t.Errorf("record 4: %+v", rec)
	}
	if len(old.recs) != 3 {
		t.Errorf("an older view's records changed: %d", len(old.recs))
	}
	// Its tail is replaced by one as long: cut the last batch, append
	// another.
	log, err := e.s.WorktreeLog(wt, EditsLog)
	if err != nil {
		t.Fatal(err)
	}
	batches, err := log.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	held, err := e.s.Lock(ctx, store.WorktreeLock(wt))
	if err != nil {
		t.Fatal(err)
	}
	last := batches[len(batches)-1]
	if err := log.Truncate(held, last.Start); err != nil {
		t.Fatal(err)
	}
	var ed Edit
	rec, _ := v.Record(wt, 4)
	ed = *rec.Edit
	ed.Batch = ""
	ed.Author = Author{Kind: AuthorHuman, Name: "Eve"}
	nb := "b_" + last.ID[2:8] + "zzzzzz"
	if len(nb) != len(last.ID) {
		t.Fatalf("batch IDs %q %q", nb, last.ID)
	}
	if _, err := log.Append(held, nb, []any{&ed}); err != nil {
		t.Fatal(err)
	}
	held.Release()
	if end, _ := log.End(); end != last.End {
		t.Fatalf("the replaced tail ends at %d, not %d", end, last.End)
	}
	v = view()
	if rec, ok := v.Record(wt, 4); !ok || rec.Edit.Author.Name != "Eve" || rec.Batch != nb || v.BatchOf(wt, 3) != b3 {
		t.Errorf("after a replaced tail: %+v", rec)
	}
	if n := v.Replaced(); n != 1 {
		t.Errorf("a replaced tail counts once: %d", n)
	}
	if n := view().Replaced(); n != 1 {
		t.Errorf("and not again: %d", n)
	}
	// A worktree that is gone.
	if _, err := e.DeleteThread(ctx, thread, true); err != nil {
		t.Fatal(err)
	}
	v = view()
	if _, ok := v.Worktree(wt); ok {
		t.Error("a deleted worktree is still indexed")
	}
	if n := v.Replaced(); n != 2 {
		t.Errorf("a worktree gone counts: %d", n)
	}
}

// expiring is a context that is done after its Err was asked a number
// of times: a deadline that passes in the middle of some work.
type expiring struct {
	context.Context
	left int
}

func (c *expiring) Err() error {
	if c.left <= 0 {
		return context.DeadlineExceeded
	}
	c.left--
	return nil
}

// TestHistoryViewStops: bringing the index up to date stops with the
// context inside a log (before each of its lines is read), not only
// between worktrees, and the next view has everything.
func TestHistoryViewStops(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	r.Commit("first")
	_, wt, dir := threadWith(t, e, r.Dir)
	for i := range 6 {
		write(t, dir, "f.txt", fmt.Sprintf("one\n%d\n", i), 0o644)
		doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	}
	h := readOnly(t, e).NewHistory()
	// One worktree: were the context asked only between worktrees, a
	// few checks would do. It is asked before each line of the log
	// too: six batches of two lines.
	var v *HistoryView
	checks := 0
	for ; ; checks++ {
		if checks > 50 {
			t.Fatal("the view is never made")
		}
		got, err := h.View(&expiring{Context: context.Background(), left: checks})
		if err == nil {
			v = got
			break
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a context done after %d checks: %v", checks, err)
		}
	}
	if checks < 12 {
		t.Errorf("the context was asked %d times for a log of twelve lines", checks)
	}
	// A log that grew is read from where the index was, and stops the
	// same way.
	for i := range 3 {
		write(t, dir, "f.txt", fmt.Sprintf("two\n%d\n", i), 0o644)
		doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	}
	if _, err := h.View(&expiring{Context: context.Background(), left: 2}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("an extension under a context done: %v", err)
	}
	v, err := h.View(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if head, _ := v.Head(wt); head != 9 || v.Replaced() != 0 {
		t.Errorf("after the extension: head %d, replaced %d", head, v.Replaced())
	}
}

// TestGroupEdits: a turn's edits at one path read as one change only
// while nothing else wrote the path between them.
func TestGroupEdits(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	r.Commit("first")
	thread, wt, dir := threadWith(t, e, r.Dir)
	ap := appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: "go", Sync: true})
	setTurn(t, e, thread, &OpenTurn{Session: "s1", Agent: "claude-code", Prompt: ap.Event.Seq})
	agent := SyncOptions{Agent: "claude-code", InTurn: true}
	write(t, dir, "f.txt", "one\ntwo\n", 0o644)
	doSync(t, e, dir, agent) // 1
	write(t, dir, "f.txt", "one\ntwo\nthree\n", 0o644)
	write(t, dir, "g.txt", "g\n", 0o644)
	doSync(t, e, dir, agent) // 2, 3
	// A subagent of an earlier turn, say, writes between: another event.
	write(t, dir, "f.txt", "one\ntwo\nthree\nother\n", 0o644)
	other := int64(0)
	doSync(t, e, dir, SyncOptions{Author: "Bob", Event: &other}) // 4
	write(t, dir, "f.txt", "one\ntwo\nthree\nother\nfive\n", 0o644)
	doSync(t, e, dir, agent) // 5
	appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Author: "claude-code", Text: "done"})

	ro := readOnly(t, e)
	v, err := ro.NewHistory().View(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	th, err := v.ThreadHistory(thread)
	if err != nil {
		t.Fatal(err)
	}
	turn, ok := th.Turn(ap.Event.Seq)
	if !ok || len(turn.Replies) != 1 || turn.Replies[0].Text != "done" {
		t.Fatalf("turn %+v", turn)
	}
	type g struct {
		path        string
		first, last int64
		n           int
	}
	var got []g
	groups := v.GroupEdits(turn.Edits)
	for _, x := range groups {
		got = append(got, g{x.Path, x.First, x.Last, x.Count})
	}
	want := []g{{"f.txt", 1, 2, 2}, {"g.txt", 3, 3, 1}, {"f.txt", 5, 5, 1}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("groups %+v, want %+v (wt %s)", got, want, wt)
	}
	if len(th.Outside) != 1 || th.Outside[0].Edit.Seq != 4 {
		t.Errorf("outside any turn: %+v", th.Outside)
	}
	// The folded change's diff is from before its first edit to after
	// its last, and holds nothing of Bob's.
	fds, err := ro.DiffEntries(context.Background(), groups[0].Path, groups[0].From, groups[0].Before, groups[0].After, 0)
	if err != nil || len(fds) != 1 || len(fds[0].Hunks) != 1 {
		t.Fatalf("diff %+v %v", fds, err)
	}
	var added []string
	for _, l := range fds[0].Hunks[0].Lines {
		if l.Op == "+" {
			added = append(added, l.Text)
		}
	}
	if !reflect.DeepEqual(added, []string{"two", "three"}) {
		t.Errorf("added %q", added)
	}
}

// TestThreadHistoryOpenings: a system message opens a turn only on
// evidence, and a reply after an agent's notification that has none is
// matched to no prompt.
func TestThreadHistoryOpenings(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	r.Commit("first")
	thread, _, dir := threadWith(t, e, r.Dir)
	p := appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: "go", Sync: true})
	appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Author: "pi", Text: "first reply"})
	note := appendMsg(t, e, thread, MessageOptions{Role: RoleSystem, Author: "pi", Text: "a task finished"})
	late := appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Author: "pi", Text: "which prompt?"})
	// A notification that opened a turn: an edit names it.
	opened := appendMsg(t, e, thread, MessageOptions{Role: RoleSystem, Author: "pi", Text: "another task finished"})
	setTurn(t, e, thread, &OpenTurn{Session: "s1", Agent: "pi", Prompt: opened.Event.Seq})
	write(t, dir, "f.txt", "one\ntwo\n", 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "pi", InTurn: true})
	appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Author: "pi", Text: "handled it"})
	// Pairtree's own system messages end nothing.
	appendMsg(t, e, thread, MessageOptions{Role: RoleSystem, Author: "pair-tree", Text: "a sync failed"})
	appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Author: "pi", Text: "and more"})

	v, err := readOnly(t, e).NewHistory().View(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	th, err := v.ThreadHistory(thread)
	if err != nil {
		t.Fatal(err)
	}
	first, ok := th.Turn(p.Event.Seq)
	if !ok || len(first.Replies) != 1 || first.Replies[0].Text != "first reply" {
		t.Errorf("the prompt's turn: %+v", first)
	}
	if _, ok := th.Turn(note.Event.Seq); ok {
		t.Error("a notification no record ties to a turn opened one")
	}
	second, ok := th.Turn(opened.Event.Seq)
	if !ok || len(second.Replies) != 2 || second.Replies[1].Text != "and more" || len(second.Edits) != 1 {
		t.Errorf("the notification's turn: %+v", second)
	}
	var unmatched []int64
	for _, it := range th.Items {
		if it.Unmatched {
			unmatched = append(unmatched, it.Event.Seq)
		}
	}
	if !reflect.DeepEqual(unmatched, []int64{late.Event.Seq}) {
		t.Errorf("unmatched %v, want %d", unmatched, late.Event.Seq)
	}
	// A thread that is gone: its edits are orphans.
	if _, err := e.DeleteThread(context.Background(), thread, true); err != nil {
		t.Fatal(err)
	}
	gone, err := v.ThreadHistory(thread)
	if err != nil || gone.Thread != nil || len(gone.Orphans) != 1 || len(gone.OrphanTurn(opened.Event.Seq)) != 1 {
		t.Errorf("a deleted thread: %+v %v", gone, err)
	}
}

// TestThreadHistoryMarkedOpenings: a message that says it opened a turn
// did, with no other evidence, and a reply after a notification that
// says it opened none answers the turn before it. A notification that
// says nothing is read as before the field existed, wherever it is in
// the log: an older version may have appended it after marked events.
func TestThreadHistoryMarkedOpenings(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	r.Commit("first")
	thread, _, _ := threadWith(t, e, r.Dir)
	yes, no := OpensTurn(true), OpensTurn(false)
	// A turn opened before the field existed; a quiet notification
	// recorded since leaves its reply the turn's.
	first := appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: "go", Sync: true})
	appendMsg(t, e, thread, MessageOptions{Role: RoleSystem, Author: "pi", Text: "a monitor said something", OpensTurn: no})
	appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Author: "pi", Text: "first done"})
	p := appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: "again", Sync: true, OpensTurn: yes})
	appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Author: "pi", Text: "working"})
	quiet := appendMsg(t, e, thread, MessageOptions{Role: RoleSystem, Author: "pi", Text: "a monitor said more", OpensTurn: no})
	appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Author: "pi", Text: "done"})
	opened := appendMsg(t, e, thread, MessageOptions{Role: RoleSystem, Author: "pi", Text: "a task finished", OpensTurn: yes})
	appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Author: "pi", Text: "handled it"})
	// An older version's notification, after the marked events: it may
	// have opened a turn, so the reply after it is matched to nothing.
	appendMsg(t, e, thread, MessageOptions{Role: RoleSystem, Author: "pi", Text: "an old version's task finished"})
	old := appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Author: "pi", Text: "which prompt?"})

	evs, err := e.Events(thread)
	if err != nil {
		t.Fatal(err)
	}
	said := map[string]int{}
	for _, ev := range evs {
		switch {
		case ev.OpensTurn == nil:
			said["nothing"]++
		case ev.Opens():
			said["yes"]++
		default:
			said["no"]++
		}
		if ev.Opens() != (ev.Seq == p.Event.Seq || ev.Seq == opened.Event.Seq) {
			t.Errorf("event %d: opens %v", ev.Seq, ev.Opens())
		}
	}
	if said["yes"] != 2 || said["no"] != 2 {
		t.Errorf("events said %v", said)
	}
	v, err := readOnly(t, e).NewHistory().View(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	th, err := v.ThreadHistory(thread)
	if err != nil {
		t.Fatal(err)
	}
	if t1, ok := th.Turn(first.Event.Seq); !ok || len(t1.Replies) != 1 || t1.Replies[0].Text != "first done" {
		t.Errorf("the unmarked prompt's turn: %+v", t1)
	}
	second, ok := th.Turn(p.Event.Seq)
	if !ok || len(second.Replies) != 2 || second.Replies[1].Text != "done" {
		t.Errorf("the marked prompt's turn: %+v", second)
	}
	if _, ok := th.Turn(quiet.Event.Seq); ok {
		t.Error("a notification that says it opened no turn opened one")
	}
	third, ok := th.Turn(opened.Event.Seq)
	if !ok || len(third.Replies) != 1 || third.Replies[0].Text != "handled it" {
		t.Errorf("the marked notification's turn: %+v", third)
	}
	var unmatched []int64
	for _, it := range th.Items {
		if it.Unmatched {
			unmatched = append(unmatched, it.Event.Seq)
		}
	}
	if !reflect.DeepEqual(unmatched, []int64{old.Event.Seq}) {
		t.Errorf("unmatched %v, want only %d (after the notification that says nothing)", unmatched, old.Event.Seq)
	}
}

// TestEventOpensTurnJSON: an event written before the field reads as
// saying nothing and is written back without it; true and false read
// back as they were written.
func TestEventOpensTurnJSON(t *testing.T) {
	var old Event
	if err := json.Unmarshal([]byte(`{"seq":3,"kind":"message","role":"user","text":"hi"}`), &old); err != nil || old.OpensTurn != nil || old.Opens() {
		t.Fatalf("an old event: %+v %v", old, err)
	}
	out, err := json.Marshal(old)
	if err != nil || strings.Contains(string(out), "opens_turn") {
		t.Fatalf("an old event gained the field: %s %v", out, err)
	}
	for _, want := range []bool{true, false} {
		old.OpensTurn = OpensTurn(want)
		out, _ = json.Marshal(old)
		var back Event
		if err := json.Unmarshal(out, &back); err != nil || back.OpensTurn == nil || back.Opens() != want ||
			!strings.Contains(string(out), fmt.Sprintf(`"opens_turn":%v`, want)) {
			t.Fatalf("an event that says %v: %s %+v %v", want, out, back, err)
		}
	}
}

// TestBlameStateCheckoutEdit: a checked-out commit's lines are followed
// to the edit that wrote them through an index made in memory; the
// project's own, missing here, isn't rebuilt.
func TestBlameStateCheckoutEdit(t *testing.T) {
	sc := newMoveScene(t)
	e := sc.e
	sc.fastForward(t)
	doSync(t, e, sc.dir, SyncOptions{Author: "Bob"})
	want := blameFile(t, e, sc.f, BlameOptions{})
	wantWho(t, want, "git "+sc.base, "git "+sc.base, sc.agent)
	w, err := e.Worktree(sc.wt)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := e.s.ProjectDir(w.Project)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{CommitsLog, CommitsIndexFile} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := readOnly(t, e).BlameState(context.Background(), StateRef{Worktree: sc.wt, Seq: lastSeq(t, e, sc.wt)}, "f.txt", 0)
	if err != nil {
		t.Fatal(err)
	}
	wantWho(t, got, "git "+sc.base, "git "+sc.base, sc.agent)
	if len(got.Warnings) > 0 {
		t.Errorf("warnings %v", got.Warnings)
	}
	for _, name := range []string{CommitsLog, CommitsIndexFile} {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was made again: %v", name, err)
		}
	}
}

// TestBlameStateRunsNoFilter: the lines Git wrote get their commits
// without Git reading the file as a working file, which would run the
// clean filter the repository configures for the path.
func TestBlameStateRunsNoFilter(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\ntwo\nthree\n", 0o644)
	base := r.Commit("first")
	// Adopted with an uncommitted line: the start isn't the commit's
	// file.
	r.Write("f.txt", "zero\none\ntwo\nthree\n", 0o644)
	wt := create(t, e, CreateOptions{Repo: r.Dir, FromWorkingCopy: true}).Worktree.ID
	dir := mount(t, e, MountOptions{Worktree: wt, Dir: filepath.Join(tempDir(t), "co")}).Path
	write(t, dir, "f.txt", "zero\none\ntwo\nthree\nfour\n", 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	agent := fmt.Sprintf("claude-code %s@%d", wt, lastSeq(t, e, wt))
	want := blameFile(t, e, filepath.Join(dir, "f.txt"), BlameOptions{})
	wantWho(t, want, "git", "git "+base, "git "+base, "git "+base, agent)

	mark := filepath.Join(t.TempDir(), "ran")
	for _, repo := range []string{r.Dir, dir} {
		write(t, repo, ".git/info/attributes", "* filter=mark\n", 0o644)
		git(t, repo, "config", "filter.mark.clean", "sh -c 'echo ran >> "+mark+"; cat'")
	}
	got, err := readOnly(t, e).BlameState(context.Background(), StateRef{Worktree: wt, Seq: lastSeq(t, e, wt)}, "f.txt", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mark); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the path's filter ran: %v", err)
	}
	if !reflect.DeepEqual(got.Lines, want.Lines) {
		t.Errorf("state blame %v, a command's %v", who(got), who(want))
	}
	// The command's own blame does run it: the test's filter works.
	blameFile(t, e, filepath.Join(dir, "f.txt"), BlameOptions{})
	if _, err := os.Stat(mark); err != nil {
		t.Errorf("the filter never runs, so the check above shows nothing: %v", err)
	}
}

// TestHistoryViewDocument: a worktree's document can change with its
// log as it was; the view has the new document and the records it read.
func TestHistoryViewDocument(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	r.Write(".gitignore", "*.log\n", 0o644)
	r.Commit("first")
	_, wt, dir := threadWith(t, e, r.Dir)
	write(t, dir, "f.txt", "one\ntwo\n", 0o644)
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	ctx := context.Background()
	h := readOnly(t, e).NewHistory()
	v, err := h.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	old := v.logs[wt]
	write(t, dir, "x.log", "x\n", 0o644)
	if _, err := e.Include(ctx, dir, []string{"x.log"}, true); err != nil {
		t.Fatal(err)
	}
	if v, err = h.View(ctx); err != nil {
		t.Fatal(err)
	}
	w, _ := v.Worktree(wt)
	if len(w.Included) != 1 {
		t.Errorf("the view's document is the old one: %+v", w)
	}
	if lg := v.logs[wt]; len(lg.recs) != len(old.recs) || &lg.recs[0] != &old.recs[0] {
		t.Error("the log was read again for a changed document")
	}
}

// TestHistoryViewStat: a log whose file is what it was (the same file,
// size and time, written long enough ago) isn't read again, however
// large its last batch; one that changed is.
func TestHistoryViewStat(t *testing.T) {
	racy := HistoryRacy
	HistoryRacy = 0
	t.Cleanup(func() { HistoryRacy = racy })
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	r.Commit("first")
	_, wt, dir := threadWith(t, e, r.Dir)
	write(t, dir, "f.txt", "one\ntwo\n", 0o644)
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	ctx := context.Background()
	h := readOnly(t, e).NewHistory()
	v, err := h.View(ctx)
	if err != nil || len(v.Warnings) > 0 {
		t.Fatal(err, v.Warnings)
	}
	first := v.logs[wt]
	if first.stat == nil {
		t.Fatal("the log's stat wasn't kept")
	}
	// An append is seen: the size changed.
	write(t, dir, "f.txt", "one\ntwo\nthree\n", 0o644)
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	if v, err = h.View(ctx); err != nil || len(v.Warnings) > 0 {
		t.Fatal(err, v.Warnings)
	}
	second := v.logs[wt]
	if len(second.recs) != len(first.recs)+1 {
		t.Fatalf("%d records after an append to %d", len(second.recs), len(first.recs))
	}
	// The file as it was: nothing of it is read. To show that, its
	// bytes are replaced in place, with its size and time kept.
	log, err := e.s.WorktreeLog(wt, EditsLog)
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(log.Path())
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(log.Path())
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(log.Path(), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(bytes.Repeat([]byte("x"), len(data))); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := os.Chtimes(log.Path(), st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if v, err = h.View(ctx); err != nil || len(v.Warnings) > 0 {
		t.Fatal(err, v.Warnings)
	}
	if v.logs[wt] != second {
		t.Error("an unchanged log file was read again")
	}
	// A file written since is read: here, found to hold no batch.
	later := st.ModTime().Add(time.Second)
	if err := os.Chtimes(log.Path(), later, later); err != nil {
		t.Fatal(err)
	}
	if v, err = h.View(ctx); err != nil || v.logs[wt] == second || v.logs[wt] != nil && len(v.logs[wt].recs) > 0 {
		t.Fatalf("a changed log wasn't read again: %v, warnings %q", err, v.Warnings)
	}
	// A file written too recently to trust is checked every time.
	if err := os.WriteFile(log.Path(), data, 0o644); err != nil {
		t.Fatal(err)
	}
	HistoryRacy = time.Hour
	if v, err = h.View(ctx); err != nil || len(v.Warnings) > 0 || v.logs[wt] == nil || len(v.logs[wt].recs) != len(second.recs) {
		t.Fatal(err, v.Warnings)
	}
	if v.logs[wt].stat != nil {
		t.Error("the stat of a log just written was kept")
	}
}

// TestGroupEditsWriters: a change credits one writer; lists that share
// no turn aren't folded; a change too large isn't diffed.
func TestGroupEditsWriters(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	r.Commit("first")
	thread, _, dir := threadWith(t, e, r.Dir)
	write(t, dir, "f.txt", "one\nbob\n", 0o644)
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	write(t, dir, "f.txt", "one\nbob\neve\n", 0o644)
	doSync(t, e, dir, SyncOptions{Author: "Eve"})
	write(t, dir, "f.txt", "one\nbob\neve\neve again\n", 0o644)
	doSync(t, e, dir, SyncOptions{Author: "Eve"})
	ro := readOnly(t, e)
	v, err := ro.NewHistory().View(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	th, err := v.ThreadHistory(thread)
	if err != nil || len(th.Outside) != 3 {
		t.Fatalf("outside %+v %v", th, err)
	}
	var names []string
	for _, g := range v.GroupEdits(th.Outside) {
		names = append(names, fmt.Sprintf("%s %d-%d", g.Author.Name, g.First, g.Last))
	}
	if !reflect.DeepEqual(names, []string{"Bob 1-1", "Eve 2-3"}) {
		t.Errorf("folded %v", names)
	}
	if got := v.SingleEdits(th.Outside); len(got) != 3 || got[2].First != 3 || got[2].Author.Name != "Eve" {
		t.Errorf("single %+v", got)
	}
	ed := th.Outside[2].Edit
	if _, err := ro.DiffEntries(context.Background(), ed.Path, "", ed.Before, ed.After, 10); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a diff over the limit: %v", err)
	}
	if fds, err := ro.DiffEntries(context.Background(), ed.Path, "", ed.Before, ed.After, 1000); err != nil || len(fds) != 1 {
		t.Errorf("a diff under the limit: %v %v", fds, err)
	}
	done, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ro.DiffEntries(done, ed.Path, "", ed.Before, ed.After, 1000); err == nil {
		t.Error("a diff for a request that is over")
	}
}

// TestBlameStateCRLF: a checkout Git gives CRLF line endings keeps its
// lines' commits, and its recorded bytes; where Git reads the bytes as
// they are, a changed line ending is a changed line.
func TestBlameStateCRLF(t *testing.T) {
	for _, c := range []struct {
		name, attrs, autocrlf string
		converts              bool
	}{
		{"text eol=crlf", "f.txt text eol=crlf\n", "", true},
		{"-text", "f.txt -text\n", "", false},
		{"text=auto", "* text=auto\n", "", true},
		{"autocrlf", "", "true", true},
		{"autocrlf yes", "", "yes", true},
		{"autocrlf 1", "", "1", true},
		{"autocrlf True", "", "True", true},
		{"autocrlf input", "", "input", true},
		{"autocrlf false", "", "false", false},
		{"nothing said", "", "", false},
		{"-text over autocrlf", "f.txt -text\n", "true", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEngine(t)
			r := gittest.Init(t)
			r.Write("f.txt", "one\ntwo\nthree\n", 0o644)
			base := r.Commit("first")
			if c.attrs != "" {
				r.Write(".git/info/attributes", c.attrs, 0o644)
			}
			if c.autocrlf != "" {
				git(t, r.Dir, "config", "core.autocrlf", c.autocrlf)
			}
			text := "one\r\ntwo\r\nmore\r\nthree\r\n"
			r.Write("f.txt", text, 0o644)
			wt := create(t, e, CreateOptions{Repo: r.Dir, FromWorkingCopy: true}).Worktree.ID
			got, err := readOnly(t, e).BlameState(context.Background(), StateRef{Worktree: wt}, "f.txt", 0)
			if err != nil {
				t.Fatal(err)
			}
			if c.converts {
				wantWho(t, got, "git "+base, "git "+base, "git", "git "+base)
			} else {
				wantWho(t, got, "git", "git", "git", "git")
			}
			if texts(got) != text {
				t.Errorf("text %q", texts(got))
			}
			// As Git's own blame of the working file has it.
			out := git(t, r.Dir, "blame", "--line-porcelain", "f.txt")
			if zero := strings.Contains(out, strings.Repeat("0", 40)+" 1 1"); zero == c.converts {
				t.Errorf("git blame says line 1 is uncommitted: %v", zero)
			}
		})
	}
}

// TestBlameStateBudget: a state's blame reads Git within a budget. A
// file whose history holds a version larger than git may allocate at
// once keeps its recorded lines, the ones Git wrote without their
// commits; when a checked-out commit's blame would take that much, the
// blame is too large to make. The same holds when git can't even look
// a commit up within it (a commit message that large): that isn't a
// missing commit.
func TestBlameStateBudget(t *testing.T) {
	large := strings.Repeat("0123456789abcde\n", 3<<16)
	t.Run("a large earlier version", func(t *testing.T) { blameStateBudget(t, large, "small") })
	t.Run("large commit messages", func(t *testing.T) { blameStateBudget(t, "", large) })
}

// blameStateBudget blames f.txt in a worktree made at a base commit
// and in one that fast-forwarded to a commit made elsewhere, with git's
// allocations capped below what the history needs: an earlier version
// of the file (earlier), or the commits' own messages (message).
func blameStateBudget(t *testing.T, earlier, message string) {
	e := newEngine(t)
	ctx := context.Background()
	r := gittest.Init(t)
	msg := filepath.Join(tempDir(t), "message")
	if err := os.WriteFile(msg, []byte(message), 0o644); err != nil {
		t.Fatal(err)
	}
	if earlier != "" {
		r.Write("f.txt", earlier, 0o644)
		r.Commit("large")
	}
	r.Write("f.txt", "one\n", 0o644)
	git(t, r.Dir, "add", "-A")
	git(t, r.Dir, "commit", "-qF", msg)
	base := git(t, r.Dir, "rev-parse", "HEAD")
	_, wt, dir := threadWith(t, e, r.Dir)
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	w2 := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	dir2 := mount(t, e, MountOptions{Worktree: w2.ID, Dir: filepath.Join(tempDir(t), "co2")}).Path
	write(t, dir2, "f.txt", "one\nagent\n", 0o644)
	doSync(t, e, dir2, SyncOptions{Agent: "claude-code"})
	agent := fmt.Sprintf("claude-code %s@%d", w2.ID, editOf(t, e, w2.ID, "f.txt"))
	git(t, dir2, "add", "-A")
	upstream(t, func() { git(t, dir2, "commit", "-qF", msg) })
	doSync(t, e, dir2, SyncOptions{Author: "Bob"})
	git(t, dir2, "push", "-q", "local", "HEAD:refs/heads/topic")
	git(t, dir, "fetch", "-q", "local", "topic")
	git(t, dir, "merge", "-q", "--ff-only", "FETCH_HEAD")
	doSync(t, e, dir, SyncOptions{Author: "Bob"})

	ro := readOnly(t, e)
	forked := StateRef{Worktree: w2.ID, Seq: lastSeq(t, e, w2.ID)}
	moved := StateRef{Worktree: wt, Seq: lastSeq(t, e, wt)}
	// Within the budget both answer in full.
	for _, ref := range []StateRef{forked, moved} {
		got, err := ro.BlameState(ctx, ref, "f.txt", 0)
		if err != nil {
			t.Fatal(err)
		}
		wantWho(t, got, "git "+base, agent)
		if len(got.Warnings) > 0 {
			t.Errorf("warnings %v", got.Warnings)
		}
	}
	oldAlloc := maxCommitAlloc
	maxCommitAlloc = 1 << 20
	t.Cleanup(func() { maxCommitAlloc = oldAlloc })
	// The base commit's blame walks through 3 MiB: it isn't made, and
	// the line Git wrote has no commit.
	got, err := ro.BlameState(ctx, forked, "f.txt", 0)
	if err != nil {
		t.Fatal(err)
	}
	wantWho(t, got, "git", agent)
	if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "without their commits") {
		t.Errorf("warnings %v", got.Warnings)
	}
	// The checked-out commit's blame does too: no line of the file can
	// be told from it.
	if _, err := ro.BlameState(ctx, moved, "f.txt", 0); !errors.Is(err, ErrTooLarge) {
		t.Errorf("the blame through a checked-out commit when git may allocate 1 MiB at once: %v", err)
	}
	// A command's blame has no budget.
	wantWho(t, blameFile(t, e, filepath.Join(dir, "f.txt"), BlameOptions{}), "git "+base, agent)
}

// TestHistorySignatureReplaced: a worktree document replaced by one of
// the same size with the same modification time (a coarse clock's one
// tick) changes the signature.
func TestHistorySignatureReplaced(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Commit("first")
	_, wt, _ := threadWith(t, e, r.Dir)
	before, err := e.HistorySignature()
	if err != nil {
		t.Fatal(err)
	}
	doc := filepath.Join(e.s.Root(), "worktrees", wt, WorktreeFile)
	st, err := os.Stat(doc)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(doc)
	if err != nil {
		t.Fatal(err)
	}
	tmp := doc + ".new"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, doc); err != nil {
		t.Fatal(err)
	}
	after, err := e.HistorySignature()
	if err != nil {
		t.Fatal(err)
	}
	if after == before {
		t.Error("the signature didn't change when the document was replaced")
	}
}
