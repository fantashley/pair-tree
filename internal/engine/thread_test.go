package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/store"
)

// newThread makes an empty thread and returns its ID.
func newThread(t *testing.T, e *Engine) string {
	t.Helper()
	res, err := e.CreateThread(context.Background(), ThreadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return res.Thread.ID
}

func events(t *testing.T, e *Engine, thread string) []Event {
	t.Helper()
	evs, err := e.Events(thread)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func appendMsg(t *testing.T, e *Engine, thread string, opts MessageOptions) *Appended {
	t.Helper()
	res, err := e.AppendMessage(context.Background(), thread, opts)
	if err != nil {
		t.Fatalf("append %+v: %v", opts, err)
	}
	return res
}

// startReverting writes a revert.json, as an interrupted revert leaves.
func startReverting(t *testing.T, e *Engine, thread string) string {
	t.Helper()
	p, err := e.threadPath(thread, RevertFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.WriteJSON(p, map[string]string{"op": store.NewID(store.PrefixOp)}); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestThreadCreateListArchive(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	e.Now = func() time.Time { now = now.Add(time.Minute); return now }

	res, err := e.CreateThread(ctx, ThreadOptions{Title: "Fix the parser"})
	if err != nil {
		t.Fatal(err)
	}
	a := res.Thread.ID
	if !store.HasPrefix(a, store.PrefixThread) || res.Thread.Title != "Fix the parser" || res.Thread.Epoch != 0 ||
		res.Attached != "" || res.Message != nil {
		t.Fatalf("created %+v", res)
	}
	got, err := e.Thread(a)
	if err != nil || !reflect.DeepEqual(got, res.Thread) {
		t.Fatalf("read back %+v %v", got, err)
	}
	b := newThread(t, e)
	if len(events(t, e, b)) != 0 {
		t.Error("a new thread has events")
	}

	ts, err := e.ListThreads(false)
	if err != nil || len(ts) != 2 || ts[0].ID != b || ts[1].ID != a {
		t.Fatalf("list (newest first): %+v %v", ts, err)
	}
	if !reflect.DeepEqual(ts[0].Worktrees, []string{}) {
		t.Errorf("worktrees: %#v", ts[0].Worktrees)
	}
	// Appending to a makes it the most recently updated.
	appendMsg(t, e, a, MessageOptions{Role: RoleAgent, Author: "claude-code", Text: "hello"})
	if ts, _ := e.ListThreads(false); ts[0].ID != a || !ts[0].Updated.After(ts[0].Created) {
		t.Errorf("list after append: %+v", ts)
	}

	if _, changed, err := e.SetArchived(ctx, a, true); err != nil || !changed {
		t.Fatalf("archive: %v %v", changed, err)
	}
	if _, changed, err := e.SetArchived(ctx, a, true); err != nil || changed {
		t.Fatalf("archive again: %v %v", changed, err)
	}
	if ts, _ := e.ListThreads(false); len(ts) != 1 || ts[0].ID != b {
		t.Errorf("list hides archived: %+v", ts)
	}
	if ts, _ := e.ListThreads(true); len(ts) != 1 || ts[0].ID != a || !ts[0].Archived {
		t.Errorf("list --archived: %+v", ts)
	}
	if _, changed, err := e.SetArchived(ctx, a, false); err != nil || !changed {
		t.Fatalf("unarchive: %v %v", changed, err)
	}
	if ts, _ := e.ListThreads(false); len(ts) != 2 {
		t.Errorf("list after unarchive: %+v", ts)
	}

	// A thread folder without thread.json is not a thread.
	dir, _ := e.s.ThreadDir(store.NewID(store.PrefixThread))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if ts, _ := e.ListThreads(false); len(ts) != 2 {
		t.Errorf("list with an unfinished folder: %+v", ts)
	}
	for _, bad := range []string{"", "thread_", "wt_7k2m9q4x1c0p", "../x"} {
		if _, err := e.Thread(bad); err == nil {
			t.Errorf("thread %q: no error", bad)
		}
	}
	if _, err := e.Thread(store.NewID(store.PrefixThread)); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown thread: %v", err)
	}
	if _, _, err := e.SetArchived(ctx, store.NewID(store.PrefixThread), true); !errors.Is(err, ErrNotFound) {
		t.Errorf("archive unknown thread: %v", err)
	}
	if _, err := e.AppendMessage(ctx, store.NewID(store.PrefixThread), MessageOptions{Role: RoleUser, Text: "x"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("append to unknown thread: %v", err)
	}
}

func TestThreadCreateWithWorktreeAndPrompt(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	w, a, _ := twoCheckouts(t, e, r)
	write(t, a, "mod.txt", "changed before the prompt\n", 0o644)

	prompt := "Make the parser faster\n\nIt is slow on big files."
	res, err := e.CreateThread(ctx, ThreadOptions{Prompt: prompt, Author: "Pat", Worktree: w.ID})
	if err != nil {
		t.Fatal(err)
	}
	id := res.Thread.ID
	if res.Thread.Title != "Make the parser faster" || res.Attached != w.ID {
		t.Fatalf("created %+v", res)
	}
	if got, _ := e.Worktree(w.ID); got.Owner != id {
		t.Errorf("owner %q", got.Owner)
	}
	evs := events(t, e, id)
	if len(evs) != 2 {
		t.Fatalf("events %+v", evs)
	}
	if evs[0].Kind != EventAttach || evs[0].Worktree != w.ID || evs[0].Head == nil || *evs[0].Head != 0 || evs[0].Seq != 1 {
		t.Errorf("attach event %+v", evs[0])
	}
	// The prompt's heads include the edit the sync before it recorded.
	m := evs[1]
	if m.Kind != EventMessage || m.Role != RoleUser || m.Author != "Pat" || m.Text != prompt || m.Seq != 2 ||
		!reflect.DeepEqual(m.Heads, Heads{w.ID: 1}) {
		t.Errorf("message %+v", m)
	}
	eds := allEdits(t, e, w.ID)
	if len(eds) != 1 || eds[0].Path != "mod.txt" || eds[0].Thread != id || eds[0].Author != (Author{Kind: AuthorHuman, Name: "Pat"}) {
		t.Errorf("edits %+v", eds)
	}

	// A worktree another thread owns can't start a thread; no thread is made.
	if _, err := e.CreateThread(ctx, ThreadOptions{Title: "x", Worktree: w.ID}); !errors.Is(err, ErrOwned) {
		t.Errorf("create with an owned worktree: %v", err)
	}
	if ts, _ := e.ListThreads(false); len(ts) != 1 {
		t.Errorf("threads: %+v", ts)
	}
	if _, err := e.CreateThread(ctx, ThreadOptions{Worktree: store.NewID(store.PrefixWorktree)}); !errors.Is(err, ErrNotFound) {
		t.Errorf("create with an unknown worktree: %v", err)
	}
	if _, err := e.CreateThread(ctx, ThreadOptions{Worktree: "nope"}); err == nil {
		t.Error("create with a bad worktree ID: no error")
	}
	if titleFrom(strings.Repeat("x", 100)) != strings.Repeat("x", maxTitle-1)+"…" || titleFrom("\n \n  hi \n") != "hi" {
		t.Error("titleFrom")
	}
}

func TestAppendUserSyncsFirst(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	git(t, a, "config", "user.name", "Pat Person")
	thread := newThread(t, e)
	if _, _, err := e.Attach(context.Background(), w.ID, thread); err != nil {
		t.Fatal(err)
	}
	// A second worktree, of another project, without checkouts.
	r2 := syncRepo(t)
	w2 := create(t, e, CreateOptions{Repo: r2.Dir}).Worktree
	if _, _, err := e.Attach(context.Background(), w2.ID, thread); err != nil {
		t.Fatal(err)
	}

	// The person edits both checkouts, then writes a message.
	write(t, a, "mod.txt", "from a\n", 0o644)
	write(t, b, "new.txt", "from b\n", 0o644)
	res := appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Text: "please review", Sync: true})
	if len(res.Syncs) != 2 || len(res.Failed) != 0 || res.System != nil {
		t.Fatalf("append: %+v", res)
	}
	if res.Event.Author != "Pat Person" {
		t.Errorf("author %q: want the first checkout's user.name", res.Event.Author)
	}
	if !reflect.DeepEqual(res.Event.Heads, Heads{w.ID: 2, w2.ID: 0}) {
		t.Errorf("heads %v", res.Event.Heads)
	}
	for _, ed := range allEdits(t, e, w.ID) {
		if ed.Thread != thread || ed.Author.Kind != AuthorHuman {
			t.Errorf("edit %+v", ed)
		}
	}
	// Both checkouts hold both edits: the sync ran over every checkout.
	wantSynced(t, e, w.ID, b)

	// An agent's message doesn't sync: its heads are what is recorded.
	write(t, a, "mod.txt", "agent edit\n", 0o644)
	res = appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Author: "claude-code", Text: "done"})
	if len(res.Syncs) != 0 || !reflect.DeepEqual(res.Event.Heads, Heads{w.ID: 2, w2.ID: 0}) || res.Event.Author != "claude-code" {
		t.Errorf("agent append: %+v", res)
	}
	if _, err := e.AppendMessage(context.Background(), thread, MessageOptions{Role: RoleAgent, Author: "Claude Code", Text: "x"}); err == nil {
		t.Error("an agent name that isn't an object ID was accepted")
	}
	if _, err := e.AppendMessage(context.Background(), thread, MessageOptions{Role: "boss", Text: "x"}); err == nil {
		t.Error("an unknown role was accepted")
	}

	// --author names the person for the sync and the message.
	res = appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Sam", Text: "next", Sync: true})
	if res.Event.Author != "Sam" || res.Event.Heads[w.ID] != 3 {
		t.Errorf("append as Sam: %+v", res.Event)
	}
	if eds := allEdits(t, e, w.ID); eds[len(eds)-1].Author != (Author{Kind: AuthorHuman, Name: "Sam"}) {
		t.Errorf("last edit %+v", eds[len(eds)-1])
	}

	// An agent's message can sync first too (as the Stop hook does): as
	// the person SyncAuthor names, not as the agent.
	write(t, b, "mod.txt", "the person again\n", 0o644)
	res = appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Author: "claude-code", Text: "reply", Sync: true, SyncAuthor: "Sam"})
	if len(res.Syncs) != 2 || res.Event.Author != "claude-code" || res.Event.Heads[w.ID] != 4 {
		t.Errorf("agent append with a sync: %+v", res)
	}
	if eds := allEdits(t, e, w.ID); eds[len(eds)-1].Author != (Author{Kind: AuthorHuman, Name: "Sam"}) {
		t.Errorf("last edit %+v", eds[len(eds)-1])
	}
	evs := events(t, e, thread)
	if len(evs) != 6 {
		t.Fatalf("events %+v", evs)
	}
	for i, ev := range evs {
		if ev.Seq != int64(i+1) || ev.Batch == "" || ev.Time.IsZero() {
			t.Errorf("event %d: %+v", i, ev)
		}
	}

	// A system message (a task notification the hook records) can sync
	// first too, as the person.
	write(t, a, "sys.txt", "person edit\n", 0o644)
	res = appendMsg(t, e, thread, MessageOptions{Role: RoleSystem, Author: "claude-code", Text: "x", Sync: true})
	if len(res.Syncs) != 2 || res.Event.Role != RoleSystem || res.Event.Author != "claude-code" || res.Event.Heads[w.ID] != 5 {
		t.Errorf("system append with a sync: %+v", res)
	}
	if eds := allEdits(t, e, w.ID); eds[len(eds)-1].Author != (Author{Kind: AuthorHuman, Name: "Pat Person"}) {
		t.Errorf("last edit %+v", eds[len(eds)-1])
	}
}

func TestAppendRecordsFailedSync(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	thread := newThread(t, e)
	if _, _, err := e.Attach(context.Background(), w.ID, thread); err != nil {
		t.Fatal(err)
	}
	// B has a file where Pairtree keeps its folder: its sync refuses.
	write(t, a, "mod.txt", "a\n", 0o644)
	write(t, b, ".pairtree", "in the way\n", 0o644)
	res := appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Pat", Text: "hi", Sync: true})
	if len(res.Syncs) != 1 || len(res.Failed) != 1 || !strings.Contains(res.Failed[0], b) || res.System == nil {
		t.Fatalf("append: %+v", res)
	}
	evs := events(t, e, thread)
	last := evs[len(evs)-1]
	if last.Role != RoleSystem || !strings.Contains(last.Text, ".pairtree") || last.Seq != 3 ||
		!reflect.DeepEqual(last.Heads, Heads{w.ID: 1}) {
		t.Errorf("system event %+v", last)
	}
	// The message and the warning are one batch: recorded together or not at all.
	if msg := evs[len(evs)-2]; msg.Text != "hi" || msg.Batch != last.Batch {
		t.Errorf("message %+v, warning batch %s", msg, last.Batch)
	}
}

func TestAppendConcurrent(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, _, _ := twoCheckouts(t, e, r)
	thread := newThread(t, e)
	if _, _, err := e.Attach(context.Background(), w.ID, thread); err != nil {
		t.Fatal(err)
	}
	const writers, each = 8, 5
	var wg sync.WaitGroup
	errs := make(chan error, writers*each)
	for g := range writers {
		wg.Go(func() {
			for i := range each {
				role, sync := RoleAgent, false
				if i%2 == 0 {
					role, sync = RoleUser, true
				}
				_, err := e.AppendMessage(context.Background(), thread, MessageOptions{
					Role: role, Author: "w", Text: fmt.Sprintf("%d/%d", g, i), Sync: sync,
				})
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	log, _ := e.s.ThreadLog(thread, EventsLog)
	batches, err := log.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(batches) != writers*each+1 {
		t.Fatalf("%d batches", len(batches))
	}
	seen := map[string]bool{}
	for i, b := range batches {
		if len(b.Records) != 1 {
			t.Errorf("batch %s has %d records", b.ID, len(b.Records))
		}
		var ev Event
		if err := json.Unmarshal(b.Records[0], &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Seq != int64(i+1) || ev.Batch != b.ID {
			t.Errorf("batch %d: event %+v", i, ev)
		}
		if ev.Kind == EventMessage {
			seen[ev.Text] = true
		}
	}
	if len(seen) != writers*each {
		t.Errorf("%d distinct messages", len(seen))
	}
}

func TestAttachDetachEvents(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	w, a, _ := twoCheckouts(t, e, r)
	thread := newThread(t, e)
	if _, _, err := e.Attach(ctx, w.ID, thread); err != nil {
		t.Fatal(err)
	}
	write(t, a, "mod.txt", "x\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	if _, _, err := e.Attach(ctx, w.ID, thread); err != nil { // no change, no event
		t.Fatal(err)
	}
	if _, _, err := e.Detach(ctx, w.ID, thread); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.Detach(ctx, w.ID, thread); err != nil {
		t.Fatal(err)
	}
	evs := events(t, e, thread)
	if len(evs) != 2 || evs[0].Kind != EventAttach || *evs[0].Head != 0 ||
		evs[1].Kind != EventDetach || evs[1].Worktree != w.ID || *evs[1].Head != 1 {
		t.Fatalf("events %+v", evs)
	}
	// worktree list --thread follows ownership.
	if wts, _ := e.ListWorktrees(thread); len(wts) != 0 {
		t.Errorf("owned after detach: %+v", wts)
	}
	// A thread that doesn't exist can't detach either.
	if _, _, err := e.Detach(ctx, w.ID, store.NewID(store.PrefixThread)); !errors.Is(err, ErrNotFound) {
		t.Errorf("detach for an unknown thread: %v", err)
	}
}

func TestThreadLocks(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	thread := newThread(t, e)
	if keys, err := e.ThreadLocks(thread); err != nil || !reflect.DeepEqual(keys, []store.LockKey{store.ThreadLock(thread)}) {
		t.Fatalf("locks of an empty thread: %v %v", keys, err)
	}
	if _, _, err := e.Attach(context.Background(), w.ID, thread); err != nil {
		t.Fatal(err)
	}
	keys, err := e.ThreadLocks(thread)
	if err != nil {
		t.Fatal(err)
	}
	want := store.SortLockKeys([]store.LockKey{
		store.CheckoutLock(checkoutAt(t, e, a).ID), store.CheckoutLock(checkoutAt(t, e, b).ID),
		store.WorktreeLock(w.ID), store.ThreadLock(thread),
	})
	if !reflect.DeepEqual(keys, want) {
		t.Errorf("locks %v, want %v", keys, want)
	}
	// Without the checkouts' locks, AppendMessageHeld refuses.
	held, err := e.s.Lock(context.Background(), store.WorktreeLock(w.ID), store.ThreadLock(thread))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	if _, err := e.AppendMessageHeld(context.Background(), held, thread, MessageOptions{Role: RoleUser, Text: "x"}); !errors.Is(err, store.ErrLockNotHeld) {
		t.Errorf("append without the checkout locks: %v", err)
	}
}

func TestRevertRefusals(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	w, _, _ := twoCheckouts(t, e, r)
	w2 := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	thread := newThread(t, e)
	if _, _, err := e.Attach(ctx, w.ID, thread); err != nil {
		t.Fatal(err)
	}
	p := startReverting(t, e, thread)
	if ok, err := e.Reverting(thread); err != nil || !ok {
		t.Fatalf("reverting: %v %v", ok, err)
	}
	for name, f := range map[string]func() error{
		"append": func() error {
			_, err := e.AppendMessage(ctx, thread, MessageOptions{Role: RoleUser, Text: "x", Sync: true})
			return err
		},
		"attach": func() error { _, _, err := e.Attach(ctx, w2.ID, thread); return err },
		"detach": func() error { _, _, err := e.Detach(ctx, w.ID, thread); return err },
		"delete": func() error { _, err := e.DeleteThread(ctx, thread, true); return err },
		"plan":   func() error { _, err := e.DeleteThread(ctx, thread, false); return err },
	} {
		err := f()
		if !errors.Is(err, ErrReverting) || !strings.Contains(err.Error(), "thread revert "+thread) {
			t.Errorf("%s while reverting: %v", name, err)
		}
	}
	if ts, _ := e.ListThreads(false); len(ts) != 1 || !ts[0].Reverting {
		t.Errorf("list: %+v", ts)
	}
	if got, _ := e.Worktree(w.ID); got.Owner != thread {
		t.Errorf("owner changed: %q", got.Owner)
	}
	if got, _ := e.Worktree(w2.ID); got.Owner != "" {
		t.Errorf("attached while reverting: %q", got.Owner)
	}
	if n := len(events(t, e, thread)); n != 1 {
		t.Errorf("%d events", n)
	}
	// The revert itself still records its event.
	held, err := e.s.Lock(ctx, store.ThreadLock(thread))
	if err != nil {
		t.Fatal(err)
	}
	ev := Event{Kind: EventRevert, Op: "op_x", Target: 1, Heads: Heads{w.ID: 0}}
	err = e.AppendEventHeld(held, thread, &ev)
	held.Release()
	if err != nil || ev.Seq != 2 {
		t.Fatalf("revert event: %+v %v", ev, err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Text: "after"})
}

func TestVisible(t *testing.T) {
	ev := func(seq int64) Event { return Event{Seq: seq, Kind: EventMessage} }
	rev := func(seq, target int64) Event { return Event{Seq: seq, Kind: EventRevert, Target: target} }
	seqs := func(evs []Event) []int64 {
		var out []int64
		for _, e := range evs {
			out = append(out, e.Seq)
		}
		return out
	}
	for _, tc := range []struct {
		name string
		in   []Event
		want []int64
	}{
		{"none", nil, nil},
		{"no revert", []Event{ev(1), ev(2)}, []int64{1, 2}},
		{"one revert", []Event{ev(1), ev(2), ev(3), rev(4, 1), ev(5)}, []int64{1, 4, 5}},
		{"to the start", []Event{ev(1), ev(2), rev(3, 0), ev(4)}, []int64{3, 4}},
		{"nested", []Event{ev(1), ev(2), ev(3), rev(4, 2), ev(5), rev(6, 5), ev(7)}, []int64{1, 2, 4, 5, 6, 7}},
		// Going back to before a revert undoes its hiding.
		{"before a revert", []Event{ev(1), ev(2), ev(3), rev(4, 1), ev(5), rev(6, 3)}, []int64{1, 2, 3, 6}},
		// To a hidden event: the conversation as it stood then.
		{"to a hidden event", []Event{ev(1), ev(2), rev(3, 1), ev(4), rev(5, 2)}, []int64{1, 2, 5}},
		{"unknown target", []Event{ev(1), rev(2, 9)}, []int64{1, 2}},
	} {
		if got := seqs(Visible(tc.in)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// writeWorktree replaces a worktree's document.
func writeWorktree(t *testing.T, e *Engine, w *Worktree) {
	t.Helper()
	p, err := e.worktreePath(w.ID, WorktreeFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.WriteJSON(p, w); err != nil {
		t.Fatal(err)
	}
}

// appendMergeRecord records in dst's log a merge from src.
func appendMergeRecord(t *testing.T, e *Engine, dst, src string) {
	t.Helper()
	log, err := e.s.WorktreeLog(dst, EditsLog)
	if err != nil {
		t.Fatal(err)
	}
	held, err := e.s.Lock(context.Background(), store.WorktreeLock(dst))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	seq := headOf(t, e, dst).Seq + 1
	rec := map[string]any{"seq": seq, "kind": KindMerge, "time": time.Now().UTC(), "src": StateRef{src, 0}}
	if _, err := log.Append(held, store.NewID(store.PrefixBatch), []any{rec}); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteThread(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	mk := func() *Worktree {
		w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
		return &w
	}
	thread, other := newThread(t, e), newThread(t, e)
	// The thread owns A, B, C and D. A live worktree L, which another
	// thread owns, forked from B; B merged from C. D is reached only by
	// X, an old tombstone nothing live reaches; Y, an old tombstone, is
	// a merge source of L.
	A, B, C, D, L, X, Y := mk(), mk(), mk(), mk(), mk(), mk(), mk()
	for _, w := range []*Worktree{A, B, C, D} {
		if _, _, err := e.Attach(ctx, w.ID, thread); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := e.Attach(ctx, L.ID, other); err != nil {
		t.Fatal(err)
	}
	L, _ = e.Worktree(L.ID)
	L.ForkOrigin = &StateRef{Worktree: B.ID, Seq: 0}
	writeWorktree(t, e, L)
	appendMergeRecord(t, e, B.ID, C.ID)
	appendMergeRecord(t, e, X.ID, D.ID)
	appendMergeRecord(t, e, L.ID, Y.ID)
	X.Tombstone, Y.Tombstone = true, true
	writeWorktree(t, e, X)
	writeWorktree(t, e, Y)
	// Checkouts of A and B.
	ca := mount(t, e, MountOptions{Worktree: A.ID})
	cb := mount(t, e, MountOptions{Worktree: B.ID, Dir: filepath.Join(t.TempDir(), "b")})
	appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Text: "hi"})

	plan, err := e.DeleteThread(ctx, thread, false)
	if err != nil {
		t.Fatal(err)
	}
	sorted := func(ids ...string) []string { return slices.Sorted(slices.Values(ids)) }
	if plan.Done || !slices.Equal(sorted(plan.Deleted...), sorted(A.ID, D.ID)) ||
		!slices.Equal(sorted(plan.Tombstoned...), sorted(B.ID, C.ID)) ||
		!slices.Equal(plan.Removed, []string{X.ID}) || len(plan.Checkouts) != 2 {
		t.Fatalf("plan %+v", plan)
	}
	// Planning changed nothing.
	if _, err := e.Thread(thread); err != nil {
		t.Fatal(err)
	}
	if wts, _ := e.ListWorktrees(thread); len(wts) != 4 {
		t.Fatalf("owned after the plan: %d", len(wts))
	}

	done, err := e.DeleteThread(ctx, thread, true)
	if err != nil {
		t.Fatal(err)
	}
	if !done.Done || !reflect.DeepEqual(done.Deleted, plan.Deleted) || !reflect.DeepEqual(done.Tombstoned, plan.Tombstoned) {
		t.Errorf("done %+v", done)
	}
	if _, err := e.Thread(thread); !errors.Is(err, ErrNotFound) {
		t.Errorf("thread after delete: %v", err)
	}
	tdir, _ := e.s.ThreadDir(thread)
	if _, err := os.Stat(tdir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("thread folder: %v", err)
	}
	for _, id := range []string{A.ID, D.ID, X.ID} {
		dir, _ := e.s.WorktreeDir(id)
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: folder %v", id, err)
		}
		if _, err := e.Worktree(id); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", id, err)
		}
	}
	for _, id := range []string{B.ID, C.ID, Y.ID} {
		w, err := e.Worktree(id)
		if err != nil || !w.Tombstone || w.Owner != "" || len(w.Checkouts) != 0 {
			t.Errorf("%s: %+v %v", id, w, err)
		}
		if _, err := e.Replay(id); err != nil {
			t.Errorf("%s: the tombstone's log: %v", id, err)
		}
	}
	if wts, _ := e.ListWorktrees(""); len(wts) != 1 || wts[0].ID != L.ID {
		t.Errorf("live worktrees: %+v", wts)
	}
	// The checkouts' folders stay, but they are checkouts no more.
	for _, m := range []*Mounted{ca, cb} {
		if _, err := os.Stat(filepath.Join(m.Path, "keep.txt")); err != nil {
			t.Errorf("%s: %v", m.Path, err)
		}
		if _, _, err := e.FindCheckout(m.Path); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s is still a checkout: %v", m.Path, err)
		}
		if _, err := e.Checkout(m.ID); !errors.Is(err, ErrNotFound) {
			t.Errorf("checkout record %s: %v", m.ID, err)
		}
	}
	// No temporary folder is left behind.
	for _, top := range []string{"threads", "worktrees"} {
		ents, _ := os.ReadDir(filepath.Join(e.s.Root(), top))
		for _, ent := range ents {
			if store.IsTemp(ent.Name()) {
				t.Errorf("%s/%s left", top, ent.Name())
			}
		}
	}
	if _, err := e.DeleteThread(ctx, thread, true); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete again: %v", err)
	}

	// Once L goes too, nothing reaches the tombstones: deleting its
	// thread removes them all.
	plan, err = e.DeleteThread(ctx, other, true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(plan.Deleted, []string{L.ID}) || !slices.Equal(sorted(plan.Removed...), sorted(B.ID, C.ID, Y.ID)) {
		t.Errorf("second delete %+v", plan)
	}
	if wts, _ := e.listWorktrees("", true); len(wts) != 0 {
		t.Errorf("worktrees left: %+v", wts)
	}
}

func TestDeleteThreadTransitiveThroughDetached(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	thread := newThread(t, e)
	a := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	b := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	live := create(t, e, CreateOptions{Repo: r.Dir}).Worktree // detached: it survives
	for _, w := range []Worktree{a, b} {
		if _, _, err := e.Attach(ctx, w.ID, thread); err != nil {
			t.Fatal(err)
		}
	}
	// live merged from b, which forked from a.
	appendMergeRecord(t, e, live.ID, b.ID)
	bw, _ := e.Worktree(b.ID)
	bw.ForkOrigin = &StateRef{Worktree: a.ID, Seq: 0}
	writeWorktree(t, e, bw)
	plan, err := e.DeleteThread(ctx, thread, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Deleted) != 0 || len(plan.Tombstoned) != 2 {
		t.Errorf("plan %+v", plan)
	}
}

func TestSearchThreads(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	r2 := syncRepo(t)
	day := func(d int) time.Time { return time.Date(2026, 11, d, 12, 0, 0, 0, time.Local) }
	now := day(1)
	e.Now = func() time.Time { return now }

	lines := func(n int, change int) string {
		var b strings.Builder
		for i := 1; i <= n; i++ {
			if i == change {
				fmt.Fprintf(&b, "changed %d\n", i)
			} else {
				fmt.Fprintf(&b, "line %d\n", i)
			}
		}
		return b.String()
	}

	// Parser, on r, writes lines in big.txt; created on day 1, active day 3.
	wa := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	ca := mount(t, e, MountOptions{Worktree: wa.ID}).Path
	parser, err := e.CreateThread(ctx, ThreadOptions{Title: "Parser speedup", Worktree: wa.ID})
	if err != nil {
		t.Fatal(err)
	}
	write(t, ca, "big.txt", lines(20, 0), 0o644)
	doSync(t, e, ca, SyncOptions{})
	now = day(3)
	write(t, ca, "big.txt", lines(20, 12), 0o644)
	doSync(t, e, ca, SyncOptions{})
	appendMsg(t, e, parser.Thread.ID, MessageOptions{Role: RoleUser, Author: "Pat", Text: "Make the Tokenizer faster"})

	// Docs, on r2, created day 5, archived later.
	now = day(5)
	wb := create(t, e, CreateOptions{Repo: r2.Dir}).Worktree
	docs, err := e.CreateThread(ctx, ThreadOptions{Title: "Write docs", Prompt: "explain the tokenizer", Worktree: wb.ID})
	if err != nil {
		t.Fatal(err)
	}
	// Empty, made day 7.
	now = day(7)
	empty := newThread(t, e)

	search := func(q string) []string {
		t.Helper()
		pq, err := ParseQuery(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		ts, err := e.SearchThreads(pq)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		var out []string
		for _, s := range ts {
			out = append(out, s.ID)
		}
		slices.Sort(out)
		return out
	}
	want := func(q string, ids ...string) {
		t.Helper()
		slices.Sort(ids)
		if got := search(q); !slices.Equal(got, ids) {
			t.Errorf("%s: %v, want %v", q, got, ids)
		}
	}
	P, D := parser.Thread.ID, docs.Thread.ID
	want("tokenizer", P, D)
	want("TOKENIZER faster", P)
	want("title:parser", P)
	want(`title:"write docs"`, D)
	want(`"write docs"`, D)
	want("body:explain", D)
	want("body:speedup") // the title isn't the body
	want("repo:"+r2.Dir, D)
	want("repo:"+wa.Project, P)
	want("after:2026-11-04", D, empty)
	want("before:2026-11-02", P)
	want("after:2026-11-02 before:2026-11-04", P)
	want("after:2026-11-05 before:2026-11-07") // day 5 ends before day 6
	want("wrote:big.txt", P)
	want("wrote:./big.txt#L12", P)
	want("wrote:big.txt#L10-L14", P)
	want("wrote:big.txt#L1-20", P) // the first write
	want("wrote:mod.txt")
	want("wrote:big.txt is:archived")
	// A caller's scope: the threads tied to a project or a worktree.
	scoped := func(q, project, worktree string, ids ...string) {
		t.Helper()
		pq, err := ParseQuery(q)
		if err != nil {
			t.Fatal(err)
		}
		pq.InProject, pq.InWorktree = project, worktree
		ts, err := e.SearchThreadsContext(ctx, pq)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, s := range ts {
			got = append(got, s.ID)
		}
		slices.Sort(got)
		slices.Sort(ids)
		if !slices.Equal(got, ids) {
			t.Errorf("%s in %s %s: %v, want %v", q, project, worktree, got, ids)
		}
	}
	scoped("tokenizer", wa.Project, "", P)
	scoped("tokenizer", wb.Project, "", D)
	scoped("tokenizer", "", wa.ID, P)
	scoped("tokenizer", wb.Project, wa.ID)
	scoped("", "", wb.ID, D)
	scoped("tokenizer", "proj_000000000000", "")
	// A search stops when its caller's time is up.
	done, cancel := context.WithCancel(ctx)
	cancel()
	for _, q := range []string{"tokenizer", "wrote:big.txt", "repo:x"} {
		pq, err := ParseQuery(q)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.SearchThreadsContext(done, pq); !errors.Is(err, context.Canceled) {
			t.Errorf("%s with a cancelled context: %v", q, err)
		}
	}
	if _, _, err := e.SetArchived(ctx, D, true); err != nil {
		t.Fatal(err)
	}
	want("tokenizer", P)
	want("tokenizer is:archived", D)

	// Only the second edit touched line 12, and the first wrote every
	// line: a thread that made only the second edit matches 12, not 13.
	wc := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	cc := mount(t, e, MountOptions{Worktree: wc.ID}).Path
	write(t, cc, "big.txt", lines(20, 0), 0o644)
	doSync(t, e, cc, SyncOptions{})
	second, err := e.CreateThread(ctx, ThreadOptions{Title: "second", Worktree: wc.ID})
	if err != nil {
		t.Fatal(err)
	}
	write(t, cc, "big.txt", lines(20, 12), 0o644)
	doSync(t, e, cc, SyncOptions{})
	want("title:second wrote:big.txt#L12", second.Thread.ID)
	want("title:second wrote:big.txt#L13-L20")
	want("wrote:big.txt#L13", P)
}

func TestParseQuery(t *testing.T) {
	q, err := ParseQuery(`fix "two words" title:"a b" body:x repo:r is:archived after:2026-01-02 before:2026-02-01T00:00:00Z wrote:src/a.go#L3-L9 http://example.com`)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(q.Words, []string{"fix", "two words", "http://example.com"}) || !slices.Equal(q.Title, []string{"a b"}) ||
		!slices.Equal(q.Body, []string{"x"}) || !slices.Equal(q.Repo, []string{"r"}) || !q.Archived ||
		!q.After.Equal(time.Date(2026, 1, 3, 0, 0, 0, 0, time.Local)) ||
		!q.Before.Equal(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)) ||
		!slices.Equal(q.Wrote, []WroteFilter{{"src/a.go", 3, 9}}) {
		t.Errorf("%+v", q)
	}
	for _, s := range []string{`"open`, "is:open", "after:yesterday", "wrote:../x", "wrote:a#L0", "wrote:a#L9-L3", "title:", "wrote:"} {
		if _, err := ParseQuery(s); err == nil {
			t.Errorf("%q: no error", s)
		}
	}
	for in, want := range map[string]WroteFilter{
		"wrote:a#L4":         {"a", 4, 4},
		"wrote:a#L4-7":       {"a", 4, 7},
		"wrote:notes#2.md":   {"notes#2.md", 0, 0},
		"wrote:x#y.md#L2-L3": {"x#y.md", 2, 3},
		"wrote:a#x":          {"a#x", 0, 0},
	} {
		if q, err := ParseQuery(in); err != nil || q.Wrote[0] != want {
			t.Errorf("%s: %+v %v", in, q, err)
		}
	}
}

func TestChangedSpan(t *testing.T) {
	for _, tc := range []struct {
		before, after string
		from, to      int
	}{
		{"", "a\nb\n", 1, 2},
		{"a\nb\nc\n", "a\nX\nc\n", 2, 2},
		{"a\nb\nc\n", "a\nc\n", 2, 2}, // a deletion: the line after it
		{"a\nb\nc\nd\n", "X\nb\nc\nY\n", 1, 4},
		{"a\nb\n", "a\nb\nc\n", 3, 3},
		{"a\nb", "a\nb\n", 2, 2},
	} {
		from, to := changedSpan([]byte(tc.before), []byte(tc.after))
		if from != tc.from || to != tc.to {
			t.Errorf("%q -> %q: %d-%d, want %d-%d", tc.before, tc.after, from, to, tc.from, tc.to)
		}
	}
}

func TestDeleteRefusesUnsettledCheckout(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	w, a, _ := twoCheckouts(t, e, r)
	thread := newThread(t, e)
	if _, _, err := e.Attach(ctx, w.ID, thread); err != nil {
		t.Fatal(err)
	}
	co := checkoutAt(t, e, a)
	saved := *co
	co.Pending = &Pending{Batch: store.NewID(store.PrefixBatch)}
	if err := e.saveCheckout(co); err != nil {
		t.Fatal(err)
	}
	for _, force := range []bool{false, true} {
		if _, err := e.DeleteThread(ctx, thread, force); !errors.Is(err, ErrUnsettled) || !strings.Contains(err.Error(), "pair-tree sync") {
			t.Errorf("force %v with a pending sync: %v", force, err)
		}
	}
	if err := e.saveCheckout(&saved); err != nil {
		t.Fatal(err)
	}
	// A rescued save no sync has recorded.
	slot := filepath.Join(a, filepath.FromSlash(rescuedDir), store.NewID(store.PrefixBatch), "0")
	write(t, slot, "data", "save\n", 0o644)
	if _, err := e.DeleteThread(ctx, thread, true); !errors.Is(err, ErrUnsettled) {
		t.Errorf("with a rescued save: %v", err)
	}
	if got, err := e.Worktree(w.ID); err != nil || got.Owner != thread || len(got.Checkouts) != 2 {
		t.Fatalf("changed by a refused delete: %+v %v", got, err)
	}
	// Kept, it is never recorded: no reason to refuse.
	write(t, slot, keptFile, "", 0o644)
	if _, err := e.DeleteThread(ctx, thread, false); err != nil {
		t.Errorf("with a kept slot: %v", err)
	}
	remove(t, a, rescuedDir)
	// Stray files and empty slot folders hold no save.
	write(t, filepath.Join(a, filepath.FromSlash(rescuedDir)), ".DS_Store", "x", 0o644)
	write(t, filepath.Join(a, filepath.FromSlash(rescuedDir), "b_x"), ".DS_Store", "x", 0o644)
	if err := os.MkdirAll(filepath.Join(a, filepath.FromSlash(rescuedDir), "b_x", "1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := e.DeleteThread(ctx, thread, true); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteThreadInterrupted(t *testing.T) {
	steps := []string{"delete-record", "unlist", "unlist-write", "remove wt", "remove wt-renamed", "remove thread", "remove thread-renamed"}
	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			e := newEngine(t)
			ctx := context.Background()
			r := syncRepo(t)
			thread := newThread(t, e)
			gone := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
			kept := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
			live := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
			for _, w := range []Worktree{gone, kept} {
				if _, _, err := e.Attach(ctx, w.ID, thread); err != nil {
					t.Fatal(err)
				}
			}
			appendMergeRecord(t, e, live.ID, kept.ID)
			cg := mount(t, e, MountOptions{Worktree: gone.ID})
			ck := mount(t, e, MountOptions{Worktree: kept.ID, Dir: filepath.Join(t.TempDir(), "k")})

			crash := errors.New("crash")
			e.step = func(name string) error {
				// "-renamed": stop after RemoveTree's rename, before the
				// folder is gone.
				base, renamed := strings.CutSuffix(step, "-renamed")
				var target string
				switch {
				case name == "remove "+gone.ID && base == "remove wt":
					target, _ = e.s.WorktreeDir(gone.ID)
				case name == "remove "+thread && base == "remove thread":
					target, _ = e.s.ThreadDir(thread)
				case name == step:
				default:
					return nil
				}
				if renamed {
					if err := os.Rename(target, filepath.Join(filepath.Dir(target), store.RemoveTreeTemp(target))); err != nil {
						t.Fatal(err)
					}
				}
				return crash
			}
			if _, err := e.DeleteThread(ctx, thread, true); !errors.Is(err, crash) {
				t.Fatalf("delete: %v", err)
			}
			e.step = nil
			if step != "delete-record" && step != "remove thread-renamed" {
				if _, _, err := e.Detach(ctx, kept.ID, thread); strings.HasPrefix(step, "unlist") && !errors.Is(err, ErrDeleting) {
					t.Errorf("detach during the delete: %v", err)
				}
				if _, err := e.AppendMessage(ctx, thread, MessageOptions{Role: RoleAgent, Text: "x"}); !errors.Is(err, ErrDeleting) {
					t.Errorf("append during the delete: %v", err)
				}
			}
			p, err := e.DeleteThread(ctx, thread, true)
			if err != nil || !p.Done {
				t.Fatalf("retry: %+v %v", p, err)
			}
			if _, err := e.Thread(thread); !errors.Is(err, ErrNotFound) {
				t.Errorf("thread: %v", err)
			}
			if _, err := e.Worktree(gone.ID); !errors.Is(err, ErrNotFound) {
				t.Errorf("deleted worktree: %v", err)
			}
			if w, err := e.Worktree(kept.ID); err != nil || !w.Tombstone || w.Owner != "" || len(w.Checkouts) != 0 {
				t.Errorf("tombstone: %+v %v", w, err)
			}
			for _, m := range []*Mounted{cg, ck} {
				if _, err := e.Checkout(m.ID); !errors.Is(err, ErrNotFound) {
					t.Errorf("checkout record %s: %v", m.ID, err)
				}
			}
			for _, top := range []string{"threads", "worktrees"} {
				ents, _ := os.ReadDir(filepath.Join(e.s.Root(), top))
				for _, ent := range ents {
					if store.IsTemp(ent.Name()) {
						t.Errorf("%s/%s left", top, ent.Name())
					}
				}
			}
			if _, err := e.DeleteThread(ctx, thread, true); !errors.Is(err, ErrNotFound) {
				t.Errorf("delete once more: %v", err)
			}
		})
	}
}

func TestOwnerEventRecovered(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	w, a, _ := twoCheckouts(t, e, r)
	ta, tb := newThread(t, e), newThread(t, e)
	crash := errors.New("crash")
	crashAt := func(step string) {
		e.step = func(name string) error {
			if name == step {
				return crash
			}
			return nil
		}
	}

	// An attach that stopped after writing the owner, before its event:
	// a retry records the event once, with the head it had then.
	crashAt("owner-event")
	if _, _, err := e.Attach(ctx, w.ID, ta); !errors.Is(err, crash) {
		t.Fatalf("attach: %v", err)
	}
	e.step = nil
	write(t, a, "mod.txt", "moved on\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	if _, changed, err := e.Attach(ctx, w.ID, ta); err != nil || changed {
		t.Fatalf("attach again: %v %v", changed, err)
	}
	evs := events(t, e, ta)
	if len(evs) != 1 || evs[0].Kind != EventAttach || *evs[0].Head != 0 {
		t.Fatalf("events %+v", evs)
	}

	// Stopped after appending the event, before clearing the record: the
	// event isn't appended twice.
	crashAt("owner-clear")
	if _, _, err := e.Detach(ctx, w.ID, ta); !errors.Is(err, crash) {
		t.Fatalf("detach: %v", err)
	}
	e.step = nil
	if got, _ := e.Worktree(w.ID); got.Owner != "" || got.PendingEvent == nil {
		t.Fatalf("after the stopped detach: %+v", got)
	}
	// Another thread attaching it next records ta's detach first.
	if _, changed, err := e.Attach(ctx, w.ID, tb); err != nil || !changed {
		t.Fatalf("attach to tb: %v %v", changed, err)
	}
	evs = events(t, e, ta)
	if len(evs) != 2 || evs[1].Kind != EventDetach || *evs[1].Head != 1 {
		t.Fatalf("ta events %+v", evs)
	}
	if evs := events(t, e, tb); len(evs) != 1 || evs[0].Kind != EventAttach {
		t.Fatalf("tb events %+v", evs)
	}
	if got, _ := e.Worktree(w.ID); got.Owner != tb || got.PendingEvent != nil {
		t.Errorf("worktree %+v", got)
	}

	// A detach that stopped before its event, then another thread takes
	// the worktree: the first thread's log still gets its detach.
	crashAt("owner-event")
	if _, _, err := e.Detach(ctx, w.ID, tb); !errors.Is(err, crash) {
		t.Fatalf("detach: %v", err)
	}
	e.step = nil
	if _, _, err := e.Attach(ctx, w.ID, ta); err != nil {
		t.Fatal(err)
	}
	if evs := events(t, e, tb); len(evs) != 2 || evs[1].Kind != EventDetach {
		t.Fatalf("tb events %+v", evs)
	}
	if evs := events(t, e, ta); len(evs) != 3 || evs[2].Kind != EventAttach {
		t.Fatalf("ta events %+v", evs)
	}
}

func TestDetachOwnerWithoutThread(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	// A worktree.json written by a version that recorded any well-formed
	// thread ID as the owner, with no thread document.
	dir, _ := e.s.WorktreeDir(w.ID)
	var doc map[string]any
	if err := store.ReadJSON(filepath.Join(dir, WorktreeFile), &doc); err != nil {
		t.Fatal(err)
	}
	old := store.NewID(store.PrefixThread)
	doc["owner"] = old
	if err := e.s.WriteJSON(filepath.Join(dir, WorktreeFile), doc); err != nil {
		t.Fatal(err)
	}
	thread := newThread(t, e)
	if _, _, err := e.Attach(ctx, w.ID, thread); !errors.Is(err, ErrOwned) {
		t.Fatalf("attach: %v", err)
	}
	if got, changed, err := e.Detach(ctx, w.ID, old); err != nil || !changed || got.Owner != "" {
		t.Fatalf("detach the old owner: %+v %v %v", got, changed, err)
	}
	if _, changed, err := e.Attach(ctx, w.ID, thread); err != nil || !changed {
		t.Fatalf("attach after: %v %v", changed, err)
	}
	// Only the old owner's ID can be cleared that way.
	if _, _, err := e.Detach(ctx, w.ID, store.NewID(store.PrefixThread)); !errors.Is(err, ErrNotFound) {
		t.Errorf("detach for another missing thread: %v", err)
	}
}

func TestThreadRename(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	res, err := e.CreateThread(ctx, ThreadOptions{Prompt: "Reply with exactly: smoke test"})
	if err != nil {
		t.Fatal(err)
	}
	id := res.Thread.ID
	if res.Thread.Title != "Reply with exactly: smoke test" {
		t.Fatalf("title %q", res.Thread.Title)
	}
	for _, bad := range []string{"", "  ", "two\nlines", "tab\there"} {
		if _, err := e.RenameThread(ctx, id, bad); err == nil {
			t.Errorf("rename to %q: no error", bad)
		}
	}

	// Interrupted after the event: running it again finishes it, without
	// a second event.
	e.step = func(name string) error {
		if name == "rename-event" {
			return errors.New("stop")
		}
		return nil
	}
	if _, err := e.RenameThread(ctx, id, "Pairtree development"); err == nil {
		t.Fatal("not stopped")
	}
	e.step = nil
	if th, _ := e.Thread(id); th.Title != res.Thread.Title {
		t.Fatalf("title saved early: %q", th.Title)
	}
	r, err := e.RenameThread(ctx, id, "  Pairtree development ")
	if err != nil || !r.Changed || r.Thread.Title != "Pairtree development" || r.Event != nil {
		t.Fatalf("rename: %+v %v", r, err)
	}
	evs := events(t, e, id)
	last := evs[len(evs)-1]
	if len(evs) != 2 || last.Kind != EventMessage || last.Role != RoleSystem ||
		last.Text != `Renamed the thread from "Reply with exactly: smoke test" to "Pairtree development".` {
		t.Fatalf("events: %+v", evs)
	}
	if th, _ := e.Thread(id); th.Title != "Pairtree development" {
		t.Fatalf("saved title %q", th.Title)
	}

	// Again: nothing changes.
	r, err = e.RenameThread(ctx, id, "Pairtree development")
	if err != nil || r.Changed || r.Event != nil || len(events(t, e, id)) != 2 {
		t.Fatalf("rename again: %+v %v", r, err)
	}

	// A later prompt doesn't replace it.
	held, err := e.s.Lock(ctx, store.ThreadLock(id))
	if err != nil {
		t.Fatal(err)
	}
	err = e.TitleFromPromptHeld(held, id, "another prompt")
	held.Release()
	if err != nil {
		t.Fatal(err)
	}
	if th, _ := e.Thread(id); th.Title != "Pairtree development" {
		t.Errorf("prompt retitled it: %q", th.Title)
	}

	// A rename with a new title records the event.
	r, err = e.RenameThread(ctx, id, "Pairtree")
	if err != nil || !r.Changed || r.Event == nil || r.Event.Seq != 3 {
		t.Fatalf("second rename: %+v %v", r, err)
	}

	// Interrupted before its event, then another message, then a
	// rename to another title: the first finishes, then the second.
	for _, stop := range []string{"rename-intent", "rename-title"} {
		before := len(events(t, e, id))
		e.step = func(name string) error {
			if name == stop {
				return errors.New("stop")
			}
			return nil
		}
		if _, err := e.RenameThread(ctx, id, "First "+stop); err == nil {
			t.Fatalf("%s: not stopped", stop)
		}
		e.step = nil
		appendMsg(t, e, id, MessageOptions{Role: RoleAgent, Author: "claude-code", Text: "meanwhile"})
		r, err = e.RenameThread(ctx, id, "Second "+stop)
		if err != nil || !r.Changed || r.Thread.Title != "Second "+stop || r.Event == nil {
			t.Fatalf("%s: rename after an interrupted one: %+v %v", stop, r, err)
		}
		var renames []string
		for _, ev := range events(t, e, id)[before:] {
			if ev.Role == RoleSystem {
				renames = append(renames, ev.Text)
			}
		}
		if len(renames) != 2 || !strings.Contains(renames[0], `to "First `+stop) || !strings.Contains(renames[1], `from "First `+stop) {
			t.Errorf("%s: renames %q", stop, renames)
		}
		if ip, _ := e.threadPath(id, RenameFile); fileExists(ip) {
			t.Errorf("%s: rename.json left", stop)
		}
	}

	// Refused while a revert is unfinished.
	p := startReverting(t, e, id)
	if _, err := e.RenameThread(ctx, id, "Other"); !errors.Is(err, ErrReverting) {
		t.Errorf("rename while reverting: %v", err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RenameThread(ctx, store.NewID(store.PrefixThread), "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing thread: %v", err)
	}
}

func fileExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// A prompt that arrives while a rename of an untitled thread is
// unfinished finishes the rename instead of titling the thread itself.
func TestTitleFromPromptFinishesRename(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	res, err := e.CreateThread(ctx, ThreadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	id := res.Thread.ID
	if res.Thread.Title != "" {
		t.Fatalf("title %q", res.Thread.Title)
	}
	e.step = func(name string) error {
		if name == "rename-event" {
			return errors.New("stop")
		}
		return nil
	}
	if _, err := e.RenameThread(ctx, id, "Renamed"); err == nil {
		t.Fatal("not stopped")
	}
	e.step = nil
	before := len(events(t, e, id))
	err = e.s.WithLocks(ctx, func() ([]store.LockKey, error) { return e.ThreadLocks(id) }, func(held *store.Locks) error {
		return e.TitleFromPromptHeld(held, id, "a prompt")
	})
	if err != nil {
		t.Fatal(err)
	}
	if th, _ := e.Thread(id); th.Title != "Renamed" {
		t.Errorf("title %q, want the rename's", th.Title)
	}
	if n := len(events(t, e, id)); n != before {
		t.Errorf("%d events, want %d: the rename's event was repeated", n, before)
	}
	if ip, _ := e.threadPath(id, RenameFile); fileExists(ip) {
		t.Error("rename.json left")
	}
	// A rename after it changes nothing more than it would have.
	if r, err := e.RenameThread(ctx, id, "Renamed"); err != nil || r.Changed {
		t.Errorf("rename again: %+v %v", r, err)
	}
}
