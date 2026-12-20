package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/proc"
)

// windowThread makes a worktree with a checkout and an owner thread,
// and returns the thread and the checkout's folder.
func windowThread(t *testing.T, e *Engine) (w Worktree, thread, dir string) {
	t.Helper()
	r := syncRepo(t)
	w = create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	dir = mount(t, e, MountOptions{Worktree: w.ID}).Path
	res, err := e.CreateThread(context.Background(), ThreadOptions{Worktree: w.ID})
	if err != nil {
		t.Fatal(err)
	}
	return w, res.Thread.ID, dir
}

func saveTurn(t *testing.T, e *Engine, thread string, turn *Turn) {
	t.Helper()
	p, err := e.threadPath(thread, TurnFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.WriteJSON(p, turn); err != nil {
		t.Fatal(err)
	}
}

func systemEvents(t *testing.T, e *Engine, thread string) []Event {
	t.Helper()
	var out []Event
	for _, ev := range events(t, e, thread) {
		if ev.Role == RoleSystem {
			out = append(out, ev)
		}
	}
	return out
}

// An interrupted capture of abandoned windows is finished by the next
// one as planned: its edits stay unknown, its system event says what it
// found and is appended once.
func TestCaptureInterrupted(t *testing.T) {
	for _, step := range []string{"capture-sync", "capture-event", "capture-close"} {
		t.Run(step, func(t *testing.T) {
			e := newEngine(t)
			w, thread, dir := windowThread(t, e)
			saveTurn(t, e, thread, &Turn{Windows: map[string]Window{
				"toolu_old": {Session: "s1", Agent: "claude-code", Tool: "Bash", Opened: e.now().Add(-time.Hour)},
			}})
			write(t, dir, "mod.txt", "while the tool ran\n", 0o644)
			crash := errors.New("crash")
			e.step = func(name string) error {
				if name == step {
					return crash
				}
				return nil
			}
			if _, err := e.Sync(context.Background(), dir, SyncOptions{Author: "Sam"}); !errors.Is(err, crash) {
				t.Fatalf("sync: %v", err)
			}
			turn, err := e.Turn(thread)
			if err != nil || turn.Closing == nil || len(turn.Windows) != 1 {
				t.Fatalf("turn after the crash: %+v %v", turn, err)
			}
			st, err := e.Status(context.Background(), dir)
			if err != nil || !st.Abandoning() || st.ToolRunning() {
				t.Fatalf("status: %+v %v", st, err)
			}
			// The person edits after the crash. A capture that hadn't
			// recorded its event yet syncs again and finds it; one that
			// had leaves it to the person's sync.
			write(t, dir, "after.txt", "the person's\n", 0o644)
			found, after := "The 2 changes found then were recorded as unknown", Author{Kind: AuthorUnknown}
			if step == "capture-close" {
				found, after = "The 1 change found then was recorded as unknown", Author{Kind: AuthorHuman, Name: "Sam"}
			}
			e.step = nil
			res := doSync(t, e, dir, SyncOptions{Author: "Sam"})
			if res.Abandoned == nil || len(res.Abandoned.Closed) != 1 {
				t.Fatalf("result: %+v", res)
			}
			sys := systemEvents(t, e, thread)
			if len(sys) != 1 || !strings.Contains(sys[0].Text, found) ||
				!strings.Contains(sys[0].Text, "Bash (toolu_old, session s1") {
				t.Fatalf("system events: %+v", sys)
			}
			if a := lastEdit(t, e, w.ID, "mod.txt").Author; a.Kind != AuthorUnknown {
				t.Errorf("mod.txt by %+v", a)
			}
			if a := lastEdit(t, e, w.ID, "after.txt").Author; a != after {
				t.Errorf("after.txt by %+v", a)
			}
			if turn, err := e.Turn(thread); err != nil || turn.Closing != nil || len(turn.Windows) != 0 {
				t.Fatalf("turn: %+v %v", turn, err)
			}
			doSync(t, e, dir, SyncOptions{Author: "Sam"})
			if sys := systemEvents(t, e, thread); len(sys) != 1 {
				t.Fatalf("system events: %+v", sys)
			}
		})
	}
}

func lastEdit(t *testing.T, e *Engine, wt, path string) Edit {
	t.Helper()
	log, err := e.s.WorktreeLog(wt, EditsLog)
	if err != nil {
		t.Fatal(err)
	}
	batches, err := log.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	var last *Edit
	for _, b := range batches {
		for _, raw := range b.Records {
			var ed Edit
			if err := json.Unmarshal(raw, &ed); err != nil {
				t.Fatal(err)
			}
			if ed.Path == path {
				last = &ed
			}
		}
	}
	if last == nil {
		t.Fatalf("no edit of %s", path)
	}
	return *last
}

// A sync decides on one look at the windows: a window that is live when
// the capture looks isn't skipped because its process died by the time
// the sync looked again.
func TestSyncClassifiesWindowsOnce(t *testing.T) {
	e := newEngine(t)
	_, thread, dir := windowThread(t, e)
	p := proc.Process{PID: 4242, Start: "1"}
	lease := e.NewLease(&p)
	if err := e.SaveSession(&Session{ID: "s1", Agent: "claude-code", Thread: thread, Lease: lease, Started: e.now()}); err != nil {
		t.Fatal(err)
	}
	saveTurn(t, e, thread, &Turn{Windows: map[string]Window{
		"toolu_1": {Session: "s1", Agent: "claude-code", Tool: "Bash", Opened: e.now(), Lease: lease.ID},
	}})
	calls := 0
	e.ProcessAlive = func(proc.Process) (bool, error) {
		calls++
		return calls == 1, nil
	}
	write(t, dir, "mod.txt", "by the tool\n", 0o644)
	if _, err := e.Sync(context.Background(), dir, SyncOptions{Author: "Sam"}); !errors.Is(err, ErrToolRunning) {
		t.Fatalf("sync: %v", err)
	}
	// The process is gone now: the next sync captures it as unknown.
	res := doSync(t, e, dir, SyncOptions{Author: "Sam"})
	if res.Abandoned == nil || len(res.Abandoned.Closed) != 1 || !strings.Contains(res.Abandoned.Closed[0].Abandoned, "process is gone") {
		t.Fatalf("result: %+v", res)
	}
}

// A window opened under an earlier lease of its session is abandoned.
func TestWindowFromEarlierLease(t *testing.T) {
	e := newEngine(t)
	_, thread, _ := windowThread(t, e)
	if err := e.SaveSession(&Session{ID: "s1", Agent: "claude-code", Thread: thread, Lease: e.NewLease(nil), Started: e.now()}); err != nil {
		t.Fatal(err)
	}
	saveTurn(t, e, thread, &Turn{Windows: map[string]Window{
		"toolu_1": {Session: "s1", Agent: "claude-code", Opened: e.now(), Lease: "lease_earlier"},
		"toolu_2": {Session: "s1", Agent: "claude-code", Opened: e.now()}, // written before leases had IDs
	}})
	ws, _, err := e.Windows(thread, "")
	if err != nil || len(ws) != 2 {
		t.Fatal(ws, err)
	}
	for _, w := range ws {
		if got, want := w.Abandoned != "", w.ToolUse == "toolu_1"; got != want {
			t.Errorf("%s abandoned: %q", w.ToolUse, w.Abandoned)
		}
	}
}

// A worktree isn't detached while its thread has a tool window open, or
// a live session records it.
func TestDetachWhileAgentWorks(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	w, thread, _ := windowThread(t, e)
	saveTurn(t, e, thread, &Turn{Windows: map[string]Window{
		"toolu_1": {Session: "s1", Agent: "claude-code", Opened: e.now()},
	}})
	if _, _, err := e.Detach(ctx, w.ID, thread); !errors.Is(err, ErrToolRunning) {
		t.Fatalf("detach during a window: %v", err)
	}
	saveTurn(t, e, thread, &Turn{})
	if err := e.SaveSession(&Session{ID: "s1", Agent: "claude-code", Thread: thread, Lease: e.NewLease(nil), Started: e.now()}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.Detach(ctx, w.ID, thread); err == nil || !strings.Contains(err.Error(), "live claude-code session s1") {
		t.Fatalf("detach during a session: %v", err)
	}
	if _, _, err := e.ReleaseSession(ctx, "claude-code", "s1"); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := e.Detach(ctx, w.ID, thread); err != nil || !changed {
		t.Fatalf("detach: %v %v", changed, err)
	}
}

// With one window abandoned and another still running, status says
// both (watch then syncs to close the abandoned one), and a sync closes
// it, attributing what it finds to the running tool's agent, then
// refuses.
func TestMixedWindows(t *testing.T) {
	e := newEngine(t)
	_, thread, dir := windowThread(t, e)
	saveTurn(t, e, thread, &Turn{Windows: map[string]Window{
		"toolu_old": {Session: "s1", Agent: "claude-code", Opened: e.now().Add(-time.Hour)},
		"toolu_new": {Session: "s1", Agent: "claude-code", Opened: e.now(), Limit: 3600},
	}})
	if err := e.SaveSession(&Session{ID: "s1", Agent: "claude-code", Thread: thread, Lease: e.NewLease(nil), Started: e.now()}); err != nil {
		t.Fatal(err)
	}
	st, err := e.Status(context.Background(), dir)
	if err != nil || !st.ToolRunning() || !st.Abandoning() {
		t.Fatalf("status: %+v %v", st, err)
	}
	res, err := e.Sync(context.Background(), dir, SyncOptions{})
	if !errors.Is(err, ErrToolRunning) || res == nil || res.Abandoned == nil || len(res.Abandoned.Closed) != 1 ||
		res.Abandoned.Author.Kind != AuthorAgent {
		t.Fatalf("sync: %+v %v", res, err)
	}
	if st, err = e.Status(context.Background(), dir); err != nil || !st.ToolRunning() || st.Abandoning() {
		t.Fatalf("status: %+v %v", st, err)
	}
}

// Finishing an interrupted capture also closes windows abandoned since.
func TestCaptureResumedThenMore(t *testing.T) {
	e := newEngine(t)
	_, thread, dir := windowThread(t, e)
	saveTurn(t, e, thread, &Turn{Windows: map[string]Window{
		"toolu_old": {Session: "s1", Agent: "claude-code", Tool: "Bash", Opened: e.now().Add(-time.Hour)},
	}})
	crash := errors.New("crash")
	e.step = func(name string) error {
		if name == "capture-close" {
			return crash
		}
		return nil
	}
	if _, err := e.Sync(context.Background(), dir, SyncOptions{}); !errors.Is(err, crash) {
		t.Fatalf("sync: %v", err)
	}
	e.step = nil
	turn, err := e.Turn(thread)
	if err != nil || turn.Closing == nil {
		t.Fatal(turn, err)
	}
	turn.Windows["toolu_two"] = Window{Session: "s1", Agent: "claude-code", Tool: "Edit", Opened: e.now().Add(-time.Hour)}
	saveTurn(t, e, thread, turn)
	res := doSync(t, e, dir, SyncOptions{})
	if res.Abandoned == nil || len(res.Abandoned.Closed) != 2 {
		t.Fatalf("result: %+v", res.Abandoned)
	}
	if turn, err := e.Turn(thread); err != nil || turn.Closing != nil || len(turn.Windows) != 0 {
		t.Fatalf("turn: %+v %v", turn, err)
	}
	if sys := systemEvents(t, e, thread); len(sys) != 2 || !strings.Contains(sys[1].Text, "toolu_two") {
		t.Fatalf("system events: %+v", sys)
	}
}

// TestCaptureCreditsBackgroundTurns: a capture of an abandoned window
// of the open turn while an earlier turn's background window is open
// credits what it finds to no turn, since either tool may have written
// it; a background window captured alone credits the turn it opened
// in; with only the open turn's windows, the open turn, as before.
func TestCaptureCreditsBackgroundTurns(t *testing.T) {
	old := func(e *Engine) time.Time { return e.now().Add(-time.Hour) }
	for _, tc := range []struct {
		name    string
		windows func(e *Engine) map[string]Window
		want    int64
	}{
		{"background open", func(e *Engine) map[string]Window {
			return map[string]Window{
				"fg": {Session: "s1", Agent: "codex", Tool: "Bash", Opened: old(e), Lease: "l1", Turn: 5},
				"bg": {Session: "s1", Agent: "codex", Tool: "Bash", Opened: e.now(), Lease: "l1", Turn: 3, Background: true},
			}
		}, 0},
		{"background alone", func(e *Engine) map[string]Window {
			return map[string]Window{
				"bg": {Session: "s1", Agent: "codex", Tool: "Bash", Opened: old(e), Lease: "l1", Turn: 3, Background: true},
			}
		}, 3},
		{"background subagent open", func(e *Engine) map[string]Window {
			return map[string]Window{
				"fg":  {Session: "s1", Agent: "codex", Tool: "Bash", Opened: old(e), Lease: "l1", Turn: 5},
				"sub": {Session: "s1", Agent: "codex", Tool: "Bash", Subagent: "sub1", Opened: e.now(), Lease: "l1", Turn: 3},
			}
		}, 0},
		{"open turn only", func(e *Engine) map[string]Window {
			return map[string]Window{
				"fg": {Session: "s1", Agent: "codex", Tool: "Bash", Opened: old(e), Lease: "l1", Turn: 5},
			}
		}, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEngine(t)
			w, thread, dir := windowThread(t, e)
			sess := &Session{ID: "s1", Agent: "codex", Thread: thread, Bound: e.now(), Lease: &Lease{ID: "l1", Seen: e.now()}, Started: e.now()}
			if err := e.SaveSession(sess); err != nil {
				t.Fatal(err)
			}
			saveTurn(t, e, thread, &Turn{
				Open:    &OpenTurn{Session: "s1", Agent: "codex", Started: e.now(), Prompt: 5},
				Windows: tc.windows(e),
				Subagents: map[string]Subagent{
					"sub1": {Session: "s1", Agent: "codex", Event: 3, Background: true, Lease: "l1", Started: old(e)},
				},
			})
			write(t, dir, "found.txt", "found by the capture\n", 0o644)
			res, err := e.Sync(context.Background(), dir, SyncOptions{Author: "Sam"})
			if err != nil && !errors.Is(err, ErrToolRunning) {
				t.Fatal(err)
			}
			if res == nil || res.Abandoned == nil || len(res.Abandoned.Closed) == 0 {
				t.Fatalf("nothing captured: %+v", res)
			}
			ed := lastEdit(t, e, w.ID, "found.txt")
			if ed.Event == nil || *ed.Event != tc.want {
				t.Fatalf("found.txt credited to %v, want %d", ed.Event, tc.want)
			}
		})
	}
}

// ExpireSubagents treats silent subagents as stopped, but not one with a
// window open or whose group (the same prompt) shows a sign of life, and
// keeps the latest MaxStoppedSubagents stops (and any holding a report
// for its launching tool's result).
func TestExpireSubagents(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { x := now.Add(-d); return &x }
	sub := func(prompt string, started time.Duration) Subagent {
		return Subagent{Session: "s1", Agent: "claude-code", Lease: "l1", PromptID: prompt, Event: 3, Background: true, Started: *at(started)}
	}
	silent := sub("p1", 3*time.Hour)
	windowed := sub("p2", 3*time.Hour)
	grouped := sub("p3", 3*time.Hour)
	sibling := sub("p3", 3*time.Hour)
	sibling.Seen = at(time.Minute)
	recent := sub("p4", 3*time.Hour)
	recent.Seen = at(SubagentIdleLimit - time.Minute)
	held := sub("p7", 50*time.Hour)
	held.Stopped, held.Report = at(50*time.Hour), "REPORT"
	tu := &Turn{
		Subagents: map[string]Subagent{"silent": silent, "windowed": windowed, "grouped": grouped, "sibling": sibling,
			"recent": recent, "held": held},
		Windows: map[string]Window{"toolu_1": {Session: "s1", Agent: "claude-code", Subagent: "windowed", Opened: *at(3 * time.Hour)}},
	}
	// More stops than are kept: the oldest go.
	for i := range MaxStoppedSubagents + 1 {
		sa := sub(fmt.Sprintf("q%d", i), 48*time.Hour)
		sa.Stopped = at(time.Duration(i+2) * time.Hour)
		tu.Subagents[fmt.Sprintf("old%02d", i)] = sa
	}
	x, err := tu.ExpireSubagents(now, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(x.Idle) != 1 || !x.Idle["silent"].Equal(silent.Started) {
		t.Errorf("idle %v", x.Idle)
	}
	// silent's stop (now) is the latest: old63 and old64 go.
	want := fmt.Sprintf("[old%02d old%02d]", MaxStoppedSubagents-1, MaxStoppedSubagents)
	if fmt.Sprint(x.Forgot) != want {
		t.Errorf("forgot %v, want %s", x.Forgot, want)
	}
	if sa := tu.Subagents["silent"]; sa.Running() || !sa.Stopped.Equal(now) {
		t.Errorf("silent: %+v", sa)
	}
	for _, id := range []string{"windowed", "grouped", "sibling", "recent"} {
		if sa := tu.Subagents[id]; !sa.Running() {
			t.Errorf("%s stopped: %+v", id, sa)
		}
	}
	for _, id := range []string{"held", "old00"} {
		if _, ok := tu.Subagents[id]; !ok {
			t.Errorf("%s forgotten", id)
		}
	}
	if x, _ := tu.ExpireSubagents(now, nil); x.Changed() {
		t.Errorf("a second pass changed %+v", x)
	}
	// What keep says to keep isn't forgotten.
	for i := range MaxStoppedSubagents + 1 {
		sa := sub(fmt.Sprintf("r%d", i), 48*time.Hour)
		sa.Stopped = at(time.Duration(i+100) * time.Hour)
		tu.Subagents[fmt.Sprintf("very%02d", i)] = sa
	}
	extra := sub("x", 400*time.Hour)
	extra.Stopped = at(300 * time.Hour)
	tu.Subagents["extra"] = extra
	x, err = tu.ExpireSubagents(now, func(id string, _ *Subagent) (bool, error) { return strings.HasPrefix(id, "very"), nil })
	if err != nil || fmt.Sprint(x.Forgot) != "[extra]" || len(tu.Subagents) != 2*MaxStoppedSubagents+6 {
		t.Errorf("with keep: forgot %v (%v)", x.Forgot, err)
	}
	// What keep writes on a record is kept, and listed as updated, even
	// when nothing is forgotten.
	x, err = tu.ExpireSubagents(now, func(id string, sa *Subagent) (bool, error) {
		if id == "very00" {
			sa.LegacyChecked, sa.Legacy = sa.Event, true
		}
		return strings.HasPrefix(id, "very"), nil
	})
	if err != nil || len(x.Forgot) != 0 || fmt.Sprint(x.Updated) != "[very00]" || !x.Changed() {
		t.Errorf("updating keep: %+v (%v)", x, err)
	}
	if sa := tu.Subagents["very00"]; !sa.Legacy || sa.LegacyChecked != 3 {
		t.Errorf("very00's record: %+v", sa)
	}

	// Stops younger than StopGrace are kept, however many.
	fresh := &Turn{Subagents: map[string]Subagent{}}
	for i := range MaxStoppedSubagents + 2 {
		sa := sub(fmt.Sprintf("n%d", i), time.Hour)
		sa.Stopped = at(StopGrace - time.Duration(i+1)*time.Second)
		fresh.Subagents[fmt.Sprintf("new%02d", i)] = sa
	}
	if x, err := fresh.ExpireSubagents(now, nil); err != nil || x.Changed() {
		t.Errorf("recent stops: %+v (%v)", x, err)
	}
	// The oldest two go.
	x, err = fresh.ExpireSubagents(now.Add(StopGrace), nil)
	want = "[new00 new01]"
	if err != nil || fmt.Sprint(x.Forgot) != want {
		t.Errorf("past the grace: forgot %v, want %s (%v)", x.Forgot, want, err)
	}
}

// TestSyncUnknownLeavesWindows: a sync that credits no one refuses while
// the owner thread has tool windows, abandoned ones included, leaving
// them and the checkout's changes for the capture that closes them.
func TestSyncUnknownLeavesWindows(t *testing.T) {
	e := newEngine(t)
	w, thread, dir := windowThread(t, e)
	sess := &Session{ID: "s1", Agent: "codex", Thread: thread, Bound: e.now(), Lease: &Lease{ID: "l1", Seen: e.now()}, Started: e.now()}
	if err := e.SaveSession(sess); err != nil {
		t.Fatal(err)
	}
	saveTurn(t, e, thread, &Turn{
		Open:    &OpenTurn{Session: "s1", Agent: "codex", Started: e.now(), Prompt: 5},
		Windows: map[string]Window{"fg": {Session: "s1", Agent: "codex", Tool: "Bash", Opened: e.now().Add(-time.Hour), Lease: "l1", Turn: 5}},
	})
	write(t, dir, "found.txt", "found\n", 0o644)
	res, err := e.Sync(context.Background(), dir, SyncOptions{Unknown: true})
	if !errors.Is(err, ErrToolRunning) || !strings.Contains(err.Error(), "sync --unknown records nothing") {
		t.Fatalf("sync --unknown: %v", err)
	}
	if res != nil && res.Abandoned != nil {
		t.Fatalf("it closed windows: %+v", res.Abandoned)
	}
	if tu, err := e.Turn(thread); err != nil || len(tu.Windows) != 1 {
		t.Fatalf("windows %+v, %v", tu, err)
	}
	log, err := e.s.WorktreeLog(w.ID, EditsLog)
	if err != nil {
		t.Fatal(err)
	}
	batches, err := log.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range batches {
		for _, raw := range b.Records {
			if strings.Contains(string(raw), "found.txt") {
				t.Fatalf("recorded: %s", raw)
			}
		}
	}
}
