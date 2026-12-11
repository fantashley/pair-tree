package hooks

import (
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
)

// TestEventPiRecorded replays the contract events the pi extension
// (integrations/pi) sent from pi 1.8.0 in RPC mode (test/live-rpc.ts),
// with the files its tools wrote: a write, the person's `!` command, two
// parallel writes, a follow-up queued during a reply, a steering message,
// an aborted bash tool, and /new, a new conversation in a thread of its
// own.
func TestEventPiRecorded(t *testing.T) {
	e := newEnv(t)
	e.repo.Git("config", "user.name", "Test Author")
	e.replayEvents("pi-1.8.0-rpc", nil)
	var pis = map[string]string{}
	if ss, err := e.eng.ListSessions(); err == nil {
		for _, s := range ss {
			if s.Agent == "pi" {
				pis[s.ID] = s.State
			}
		}
	}
	if len(pis) == 0 {
		t.Fatal("no pi session")
	}
	e.checkSessionDirs("pi", pis)
	thread := e.contractSession("pi-session-1").Thread
	second := e.contractSession("pi-session-2").Thread
	if second == thread || e.owner() != second {
		t.Fatalf("/new's session is in thread %s, the first in %s, the owner is %s", second, thread, e.owner())
	}
	faux := piAuthor("faux/faux-1")
	for path, want := range map[string]engine.Author{
		"notes.txt": faux,
		"human.txt": personAuthor,
		"a.txt":     faux,
		"b.txt":     faux,
	} {
		if a := e.author(path); a != want {
			t.Errorf("%s: %+v, want %+v", path, a, want)
		}
	}
	if ev := lastEvent(t, e, "notes.txt"); ev != promptSeq(t, e, thread, "Please write notes") {
		t.Errorf("notes.txt credited to event %d", ev)
	}
	if ev := lastEvent(t, e, "b.txt"); ev != promptSeq(t, e, thread, "Now two files") {
		t.Errorf("b.txt credited to event %d", ev)
	}
	var got []string
	for _, th := range []string{thread, second} {
		for _, ev := range e.events(th) {
			if ev.Kind != engine.EventMessage {
				continue
			}
			who := ev.Role
			if ev.Role == engine.RoleAgent {
				who += "(" + ev.Model + ")"
			}
			got = append(got, who+": "+ev.Text)
		}
	}
	want := []string{
		"user: Please write notes",
		"agent(faux/faux-1): notes written",
		"user: Now two files",
		"agent(faux/faux-1): two files written",
		"user: Something slow",
		"agent(faux/faux-1): slow done",
		"user: And then this",
		"agent(faux/faux-1): ok",
		"user: Slow again",
		"user: Steer this way",
		"agent(faux/faux-1): ok",
		"user: Go to sleep",
		"user: Hello in the new session",
		"agent(faux/faux-1): ok",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("messages:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, th := range []string{thread, second} {
		if turn := e.turn(th); turn.Open != nil || len(turn.Windows) != 0 {
			t.Errorf("turn %+v", turn)
		}
	}
	for _, id := range []string{"pi-session-1", "pi-session-2"} {
		if s := e.contractSession(id); s.Lease != nil {
			t.Errorf("session %s: %+v", id, s)
		}
	}
	if s := e.contractSession("pi-session-2"); s.Label != "Hello in the new session" {
		t.Errorf("label %q", s.Label)
	}
}
