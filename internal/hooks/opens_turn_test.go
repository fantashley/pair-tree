package hooks

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
)

// history reads a thread's conversation as the web UI does.
func history(t *testing.T, e *env, thread string) *engine.ThreadHistory {
	t.Helper()
	v, err := e.eng.NewHistory().View(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	th, err := v.ThreadHistory(thread)
	if err != nil {
		t.Fatal(err)
	}
	return th
}

// checkOpenings: the thread's events that say they opened a turn are
// exactly the messages in opened, those that say they opened none
// exactly those in quiet (nil: none), and reading it leaves no message
// unmatched.
func checkOpenings(t *testing.T, e *env, thread string, opened, quiet func(ev engine.Event) bool) *engine.ThreadHistory {
	t.Helper()
	marked := 0
	for _, ev := range e.events(thread) {
		msg := ev.Kind == engine.EventMessage
		if want := msg && opened(ev); ev.Opens() != want {
			t.Errorf("event %d (%s %s %q): opens a turn %v, want %v", ev.Seq, ev.Kind, ev.Role, firstWords(ev.Text), ev.Opens(), want)
		}
		if got, want := ev.OpensTurn != nil && !*ev.OpensTurn, msg && quiet != nil && quiet(ev); got != want {
			t.Errorf("event %d (%s %s %q): says it opened no turn %v, want %v", ev.Seq, ev.Kind, ev.Role, firstWords(ev.Text), got, want)
		}
		if ev.Opens() {
			marked++
		}
	}
	if marked == 0 {
		t.Error("no event is marked")
	}
	th := history(t, e, thread)
	for _, it := range th.Items {
		if it.Unmatched {
			t.Errorf("event %d (%q) is matched to no prompt", it.Event.Seq, firstWords(it.Event.Text))
		}
	}
	return th
}

func firstWords(s string) string {
	if len(s) > 40 {
		return s[:40]
	}
	return s
}

// TestOpensTurnHandback replays the hand-back session: the prompt, the
// hand-back and the task notification each say they opened a turn, and
// each reply is read as its turn's.
func TestOpensTurnHandback(t *testing.T) {
	e := newEnv(t)
	ins := payloads(t, "handback-handwritten.jsonl", e.repo.Dir)
	e.replay(ins, nil)
	thread := e.owner()
	th := checkOpenings(t, e, thread, func(ev engine.Event) bool {
		return ev.Role == engine.RoleUser || ev.Role == engine.RoleSystem && ev.Author == Agent
	}, nil)
	turns, handbacks := 0, 0
	for _, it := range th.Items {
		if it.Turn == nil {
			continue
		}
		turns++
		if strings.HasPrefix(it.Turn.Opening.Text, "<agent-message") {
			handbacks++
			if it.Turn.Opening.Role != engine.RoleSystem {
				t.Errorf("the hand-back's turn opens on %+v", it.Turn.Opening)
			}
		}
	}
	if turns != 3 || handbacks != 1 {
		t.Errorf("%d turns, %d opened by a hand-back; want 3 and 1", turns, handbacks)
	}
}

// TestOpensTurnHandbackRecorded replays the hand-backs recorded from
// Claude Code 2.1.351: the prompt and the hand-back each open a turn (no
// task notification follows).
func TestOpensTurnHandbackRecorded(t *testing.T) {
	for _, name := range []string{"handback.jsonl", "handback-claude.jsonl"} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.replay(payloads(t, name, e.repo.Dir), func(i int, in map[string]any) {
				if in["hook_event_name"] == PostToolUse && in["tool_name"] == "Bash" {
					if err := os.WriteFile(filepath.Join(e.repo.Dir, "sub.txt"), []byte("hello"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			})
			th := checkOpenings(t, e, e.owner(), func(ev engine.Event) bool {
				return ev.Role == engine.RoleUser || ev.Role == engine.RoleSystem && ev.Author == Agent
			}, nil)
			turns := 0
			for _, it := range th.Items {
				if it.Turn != nil {
					turns++
				}
			}
			if turns != 2 {
				t.Errorf("%d turns, want 2", turns)
			}
		})
	}
}

// TestOpensTurnBackgroundCommand replays a background command's
// session: its notification opened a turn and says so.
func TestOpensTurnBackgroundCommand(t *testing.T) {
	e := newEnv(t)
	e.repo.Git("config", "user.name", "Test Author")
	e.replay(payloads(t, "background-command.jsonl", e.repo.Dir), nil)
	checkOpenings(t, e, e.owner(), func(ev engine.Event) bool {
		return ev.Role == engine.RoleUser || ev.Role == engine.RoleSystem && ev.Author == Agent
	}, nil)
}

// TestOpensTurnHandover: the prompt that hands a checkout over to a new
// thread is that thread's first opening.
func TestOpensTurnHandover(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	old := e.owner()
	e.prompt("s1", "Write the parser")
	e.stop("s1", "Parser written.")
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s2", "source": "clear"})
	e.prompt("s2", "Now the lexer")
	e.stop("s2", "Lexer written.")
	nw := e.owner()
	if nw == old {
		t.Fatal("no handover")
	}
	user := func(ev engine.Event) bool { return ev.Role == engine.RoleUser }
	checkOpenings(t, e, old, user, nil)
	th := checkOpenings(t, e, nw, user, nil)
	if len(th.Items) == 0 || th.Items[len(th.Items)-1].Turn == nil || len(th.Items[len(th.Items)-1].Turn.Replies) != 1 {
		t.Errorf("the new thread's turn: %+v", th.Items)
	}
}

// TestOpensTurnQuietNotification: a notification that opens no turn
// says so, and the reply after it is the open turn's.
func TestOpensTurnQuietNotification(t *testing.T) {
	e := newEnv(t)
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s1", "source": "startup"})
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "text": "go"})
	e.mustEvent(map[string]any{"event": EventNotification, "session": "s1", "text": "a monitor said something"})
	e.mustEvent(map[string]any{"event": EventTurnEnd, "session": "s1", "reply": "done"})
	e.mustEvent(map[string]any{"event": EventNotification, "session": "s1", "text": "a task finished", "opens_turn": true})
	e.mustEvent(map[string]any{"event": EventTurnEnd, "session": "s1", "reply": "handled"})
	thread := e.owner()
	th := checkOpenings(t, e, thread, func(ev engine.Event) bool {
		return ev.Role == engine.RoleUser || ev.Text == "a task finished"
	}, func(ev engine.Event) bool { return ev.Text == "a monitor said something" })
	var replies []string
	for _, it := range th.Items {
		if it.Turn != nil {
			for _, r := range it.Turn.Replies {
				replies = append(replies, it.Turn.Opening.Text+" -> "+r.Text)
			}
		}
	}
	if got := strings.Join(replies, "; "); got != "go -> done; a task finished -> handled" {
		t.Errorf("replies %q", got)
	}
}
