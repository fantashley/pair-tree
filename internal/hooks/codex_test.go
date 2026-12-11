package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/proc"
	"github.com/fantashley/pair-tree/internal/store"
)

// The Codex fixtures in testdata/codex were recorded from Codex CLI
// 0.174.0 (`codex exec`, and the TUI both running sessions itself and
// through its app-server daemon) with PAIRTREE_HOOK_RECORD, then
// redacted: the project's folder is @CWD@, Codex's home @CODEX_HOME@, and
// a spawned subagent's encrypted message @REDACTED@. {"@write": …} lines
// write what the tool wrote.
var codexFixtures = []string{"exec", "subagent", "interrupt", "new-session", "failed-patch"}

func codexAuthor(model string) engine.Author {
	return engine.Author{Kind: engine.AuthorAgent, Name: CodexAgent, Model: model}
}

const codexModel = "gpt-6.2-sol"

// codexHook runs one Codex hook through RunCodex and returns its stdout
// and stderr.
func (e *env) codexHook(fields map[string]any) (string, string) {
	e.t.Helper()
	if _, ok := fields["cwd"]; !ok {
		fields["cwd"] = e.repo.Dir
	}
	data, err := json.Marshal(fields)
	if err != nil {
		e.t.Fatal(err)
	}
	var out, errb bytes.Buffer
	agent := e.agent
	if code := RunCodex(context.Background(), e.eng, bytes.NewReader(data), &out, &errb, Options{
		FindAgent: func() *proc.Process { return agent }, LockWait: e.lockWait,
	}); code != 0 {
		e.t.Fatalf("hook %v exited %d", fields, code)
	}
	return out.String(), errb.String()
}

// checkCodexQuiet checks what a hook with nothing to say prints: {}
// for the hooks Codex needs JSON from, else nothing.
func checkCodexQuiet(t *testing.T, hook, out, errs string) {
	t.Helper()
	want := ""
	switch hook {
	case Stop, SubagentStop, Interrupt:
		want = "{}\n"
	}
	if out != want || errs != "" {
		t.Fatalf("%s: output %q, stderr %q", hook, out, errs)
	}
}

// replayCodex feeds a Codex fixture through RunCodex, writing its files
// between hooks; each hook must say nothing. after, if set, is called
// after each line.
func (e *env) replayCodex(name string, after func(i int, line map[string]any)) {
	e.t.Helper()
	e.repo.Git("config", "user.name", "Test Author")
	for i, line := range fixture(e.t, "codex", name, e.repo.Dir) {
		if p, ok := line["@write"].(string); ok {
			e.repo.Write(p, line["content"].(string), 0o644)
		} else {
			hook, _ := line["hook_event_name"].(string)
			out, errs := e.codexHook(line)
			checkCodexQuiet(e.t, hook, out, errs)
		}
		if after != nil {
			after(i, line)
		}
	}
}

func (e *env) codexSession(id string) *engine.Session {
	e.t.Helper()
	s, err := e.eng.Session(CodexAgent, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

// agentMessages returns the thread's agent messages' texts.
func agentMessages(e *env, thread string) []string {
	var out []string
	for _, ev := range e.events(thread) {
		if ev.Kind == engine.EventMessage && ev.Role == engine.RoleAgent {
			out = append(out, ev.Text)
		}
	}
	return out
}

// TestCodexTranslation checks the codex adapter's translation of the
// recorded Codex payloads into contract events against
// testdata/golden/codex (go test -update rewrites them).
func TestCodexTranslation(t *testing.T) {
	for _, name := range codexFixtures {
		t.Run(name, func(t *testing.T) {
			var b bytes.Buffer
			for _, line := range fixture(t, "codex", name, "/@CWD@") {
				if _, ok := line["@write"]; ok {
					continue
				}
				data, _ := json.Marshal(line)
				var in CodexInput
				if err := json.Unmarshal(data, &in); err != nil {
					t.Fatal(err)
				}
				ev := CodexEvent(&in)
				if ev == nil {
					b.WriteString("null\n")
					continue
				}
				if err := ev.Validate(); err != nil {
					t.Fatalf("%s: %v", in.HookEventName, err)
				}
				out, _ := json.Marshal(ev)
				b.Write(bytes.ReplaceAll(out, []byte("/@CWD@"), []byte("@CWD@")))
				b.WriteByte('\n')
			}
			golden := filepath.Join("testdata", "golden", "codex", name+".jsonl")
			if *update {
				if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(golden, b.Bytes(), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			if b.String() != string(want) {
				t.Fatalf("translation differs from %s:\n%s", golden, b.String())
			}
		})
	}
}

// TestCodexExec replays a `codex exec` session: the prompt, the file
// apply_patch wrote and the reply are Codex's, with its model, and the
// session's end releases its lease.
func TestCodexExec(t *testing.T) {
	e := newEnv(t)
	const session = "01a25b61-fc69-7401-a974-c233d3a5fed8"
	e.replayCodex("exec", func(i int, line map[string]any) {
		if line["hook_event_name"] == Stop {
			s := e.codexSession(session)
			if s.Lease == nil || s.Lease.PID != proc1.PID || s.Model != codexModel {
				t.Fatalf("session %+v", s)
			}
		}
	})
	thread := e.owner()
	if a := e.author("notes.txt"); a != codexAuthor(codexModel) {
		t.Fatalf("notes.txt by %+v", a)
	}
	var prompt bool
	for _, ev := range e.events(thread) {
		if ev.Role == engine.RoleUser && strings.HasPrefix(ev.Text, "Use apply_patch to create notes.txt") {
			prompt = true
		}
	}
	if msgs := agentMessages(e, thread); !prompt || len(msgs) != 1 || msgs[0] != "notes written" {
		t.Fatalf("prompt %v, replies %q", prompt, msgs)
	}
	for _, ev := range e.events(thread) {
		if ev.Role == engine.RoleAgent && (ev.Author != CodexAgent || ev.Model != codexModel) {
			t.Fatalf("reply by %s (%s)", ev.Author, ev.Model)
		}
	}
	if s := e.codexSession(session); s.Lease != nil {
		t.Fatalf("SessionEnd kept the lease %+v", s.Lease)
	}
	e.checkSessionDirs(CodexAgent, map[string]string{session: engine.LeaseReleased})
	if tr := e.turn(thread); tr.Open != nil || len(tr.Windows) != 0 {
		t.Fatalf("turn %+v", tr)
	}
}

// TestCodexSubagent: a subagent, whose hooks carry its parent's session
// and a turn ID of its own, is credited to the turn that spawned it; its
// file is Codex's and its report is recorded.
func TestCodexSubagent(t *testing.T) {
	e := newEnv(t)
	const sub = "01a25b66-149d-7172-89eb-6c6f7ef22062"
	var thread string
	e.replayCodex("subagent", func(i int, line map[string]any) {
		if line["hook_event_name"] == SubagentStart {
			thread = e.owner()
			sa, ok := e.turn(thread).Subagents[sub]
			prompt := e.turn(thread).Open.Prompt
			if !ok || sa.Event != prompt || !sa.Background || sa.Model != codexModel {
				t.Fatalf("subagent %+v (prompt %d)", sa, prompt)
			}
		}
	})
	for _, p := range []string{"second.txt", "third.txt"} {
		if a := e.author(p); a != codexAuthor(codexModel) {
			t.Fatalf("%s by %+v", p, a)
		}
	}
	if eds := e.edits()["third.txt"]; eds[0].Thread != thread {
		t.Fatalf("third.txt edit %+v", eds[0])
	}
	if msgs := agentMessages(e, thread); len(msgs) != 2 || msgs[0] != "third done" || msgs[1] != "both done" {
		t.Fatalf("agent messages %q", msgs)
	}
	if ws := e.turn(thread).Windows; len(ws) != 0 {
		t.Fatalf("windows left open %+v", ws)
	}
}

// TestCodexInterrupt: Codex's Interrupt doesn't stop the turn's shell
// command, which runs on and writes after it, and no PostToolUse
// follows: the turn closes, but the command's window stays open; once
// its session has ended, a new session's prompt captures what it wrote,
// as unknown.
func TestCodexInterrupt(t *testing.T) {
	e := newEnv(t)
	var thread string
	e.replayCodex("interrupt", func(i int, line map[string]any) {
		if line["hook_event_name"] == Interrupt {
			thread = e.owner()
			tr := e.turn(thread)
			if len(tr.Windows) != 1 || tr.Open != nil {
				t.Fatalf("after Interrupt: %+v", tr)
			}
			for _, w := range tr.Windows {
				if !w.Interrupted {
					t.Fatalf("window %+v", w)
				}
			}
		}
	})
	if ws := e.turn(thread).Windows; len(ws) != 1 {
		t.Fatalf("windows %+v", ws)
	}
	e.codexHook(map[string]any{"hook_event_name": SessionStart, "session_id": "s2", "source": "startup", "model": codexModel})
	out, errs := e.codexHook(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": "s2", "turn_id": "t2", "prompt": "next", "model": codexModel})
	checkCodexQuiet(t, UserPromptSubmit, out, errs)
	if a := e.author("late.txt"); a != unknownAuthor {
		t.Fatalf("late.txt by %+v", a)
	}
	if ws := e.turn(thread).Windows; len(ws) != 0 {
		t.Fatalf("windows %+v", ws)
	}
}

// TestCodexNewSession replays a TUI's /new through its app-server: the
// new session starts before the old one ends, from the same process, and
// takes the lease over; the old one's late SessionEnd changes nothing;
// after the server restarts, the session resumes and binds again. Each
// /new is a new conversation, a thread of its own from its first
// prompt; the resumed session continues its own.
func TestCodexNewSession(t *testing.T) {
	e := newEnv(t)
	const (
		s1 = "01a25b66-9a8a-7822-817d-6926ba78eb87"
		s2 = "01a25b67-9704-7513-9e9d-e6f6e76a564f"
		s3 = "01a25b69-ad21-7941-8dfe-f41343171a4b"
	)
	live := func(id string) bool {
		s, err := e.eng.Session(CodexAgent, id)
		return err == nil && s.Lease != nil && s.Unbound == ""
	}
	e.replayCodex("new-session", func(i int, line map[string]any) {
		id, _ := line["session_id"].(string)
		switch line["hook_event_name"] {
		case SessionStart, UserPromptSubmit, Stop:
			if !live(id) {
				t.Fatalf("line %d: session %s isn't recording: %+v", i+1, id, e.codexSession(id))
			}
			for _, o := range []string{s1, s2, s3} {
				if o != id && live(o) {
					t.Fatalf("line %d: session %s still holds a lease", i+1, o)
				}
			}
		}
	})
	for _, p := range []string{"fourth.txt", "fifth.txt", "sixth.txt"} {
		if a := e.author(p); a != codexAuthor(codexModel) {
			t.Fatalf("%s by %+v", p, a)
		}
	}
	threads := map[string]bool{}
	for id, want := range map[string]string{s1: "four done", s2: "first", s3: "five done,six done"} {
		s := e.codexSession(id)
		threads[s.Thread] = true
		if msgs := agentMessages(e, s.Thread); strings.Join(msgs, ",") != want {
			t.Fatalf("session %s's thread %s: replies %q", id, s.Thread, msgs)
		}
	}
	if len(threads) != 3 || e.owner() != e.codexSession(s3).Thread {
		t.Fatalf("threads %v, owner %s", threads, e.owner())
	}
}

// TestCodexFailedPatch: an apply_patch that doesn't apply runs no
// PostToolUse, so its window waits for the turn's end; the subagent
// spawned meanwhile is credited to the turn.
func TestCodexFailedPatch(t *testing.T) {
	e := newEnv(t)
	var thread string
	e.replayCodex("failed-patch", func(i int, line map[string]any) {
		if line["hook_event_name"] == SubagentStart {
			thread = e.owner()
			if ws := e.turn(thread).Windows; len(ws) != 1 {
				t.Fatalf("windows %+v", ws)
			}
		}
	})
	if a := e.author("sub.txt"); a != codexAuthor(codexModel) {
		t.Fatalf("sub.txt by %+v", a)
	}
	if ws := e.turn(thread).Windows; len(ws) != 0 {
		t.Fatalf("windows %+v", ws)
	}
	if msgs := agentMessages(e, thread); strings.Join(msgs, ",") != "sub done,all done" {
		t.Fatalf("agent messages %q", msgs)
	}
}

// TestCodexOutput checks what Codex is told: a revoked session's tool is
// denied in PreToolUse's shape and its start gets context; SessionEnd
// prints nothing; a hook without PairDB still answers Stop with {}.
func TestCodexOutput(t *testing.T) {
	e := newEnv(t)
	e.repo.Git("config", "user.name", "Test Author")
	e.codexHook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "startup"})
	thread := e.owner()
	e.setEpoch(thread, 1)
	out, _ := e.codexHook(map[string]any{"hook_event_name": PreToolUse, "session_id": "s1", "turn_id": "t1",
		"tool_name": "Bash", "tool_use_id": "exec-1"})
	var o Output
	dec := json.NewDecoder(strings.NewReader(out))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&o); err != nil {
		t.Fatalf("output %q: %v", out, err)
	}
	checkDeny(t, &o, "reverted")
	out, _ = e.codexHook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	if !strings.Contains(out, `"hookEventName":"SessionStart","additionalContext":"`) {
		t.Fatalf("SessionStart output %q", out)
	}
	out, _ = e.codexHook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
	if out != "" {
		t.Fatalf("SessionEnd output %q", out)
	}
	for _, hook := range []string{Stop, SubagentStop, Interrupt} {
		var b, errb bytes.Buffer
		data, _ := json.Marshal(map[string]any{"hook_event_name": hook, "session_id": "s1", "cwd": e.repo.Dir})
		RunCodex(context.Background(), nil, bytes.NewReader(data), &b, &errb, Options{})
		if b.String() != "{}\n" {
			t.Fatalf("%s without PairDB: %q", hook, b.String())
		}
	}
	var b, errb bytes.Buffer
	RunCodex(context.Background(), e.eng, strings.NewReader("not json"), &b, &errb, Options{})
	if b.String() != "" || !strings.Contains(errb.String(), "reading the hook input") {
		t.Fatalf("bad input: %q %q", b.String(), errb.String())
	}
}

// TestCodexTakeoverNeedsProcess: without Codex's process, a new session
// doesn't take another's lease, whatever its source.
func TestCodexTakeoverNeedsProcess(t *testing.T) {
	e := newEnv(t)
	e.agent = nil
	e.repo.Git("config", "user.name", "Test Author")
	e.codexHook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "startup"})
	out, _ := e.codexHook(map[string]any{"hook_event_name": SessionStart, "session_id": "s2", "source": "clear"})
	if !strings.Contains(out, "another live session (s1,") {
		t.Fatalf("SessionStart: %q", out)
	}
	if s := e.codexSession("s1"); s.Lease == nil {
		t.Fatal("s1's lease was taken")
	}
}

// codexLines returns the fixture's payloads (its writes left out) up to
// and including the first hook named until.
func codexLines(t *testing.T, e *env, name, until string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range fixture(t, "codex", name, e.repo.Dir) {
		if _, ok := line["@write"]; ok {
			continue
		}
		out = append(out, line)
		if line["hook_event_name"] == until {
			return out
		}
	}
	t.Fatalf("%s has no %s", name, until)
	return nil
}

func (e *env) mustCodex(fields map[string]any) {
	e.t.Helper()
	hook, _ := fields["hook_event_name"].(string)
	out, errs := e.codexHook(fields)
	checkCodexQuiet(e.t, hook, out, errs)
}

// TestCodexInterruptNextPrompt: the interrupted command writes only
// after the session's next prompt. Its window outlives that prompt and
// the next turn's end; while it is open, what a sync finds can't be
// told from its writes, so it is no one's and no turn's (nor is the
// person's edit then); once the window passes its limit, a capture
// closes it.
func TestCodexInterruptNextPrompt(t *testing.T) {
	e := newEnv(t)
	e.repo.Git("config", "user.name", "Test Author")
	for _, line := range codexLines(t, e, "interrupt", Interrupt) {
		e.mustCodex(line)
	}
	thread := e.owner()
	session := codexLines(t, e, "interrupt", SessionStart)[0]["session_id"]
	e.mustCodex(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": session, "turn_id": "t2", "prompt": "next", "model": codexModel})
	if ws := e.turn(thread).Windows; len(ws) != 1 {
		t.Fatalf("the next prompt closed the interrupted window: %+v", ws)
	}
	e.repo.Write("late.txt", "late\n", 0o644)
	e.mustCodex(map[string]any{"hook_event_name": PreToolUse, "session_id": session, "turn_id": "t2", "tool_name": "Bash", "tool_use_id": "exec-2", "model": codexModel})
	e.mustCodex(map[string]any{"hook_event_name": PostToolUse, "session_id": session, "turn_id": "t2", "tool_name": "Bash", "tool_use_id": "exec-2", "model": codexModel})
	if eds := e.edits()["late.txt"]; len(eds) != 1 || eds[0].Author != unknownAuthor || eds[0].Event != nil && *eds[0].Event != 0 {
		t.Fatalf("late.txt: %+v", eds)
	}
	// The person's edit between turns isn't Codex's either.
	e.repo.Write("mine.txt", "mine\n", 0o644)
	e.mustCodex(map[string]any{"hook_event_name": Stop, "session_id": session, "turn_id": "t2", "last_assistant_message": "done", "model": codexModel})
	if a := e.author("mine.txt"); a != unknownAuthor {
		t.Fatalf("mine.txt by %+v", a)
	}
	if ws := e.turn(thread).Windows; len(ws) != 1 {
		t.Fatalf("the next turn's end closed the interrupted window: %+v", ws)
	}
	e.advance(engine.DefaultToolWindowLimit + time.Minute)
	e.mustCodex(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": session, "turn_id": "t3", "prompt": "later", "model": codexModel})
	if ws := e.turn(thread).Windows; len(ws) != 0 {
		t.Fatalf("windows past their limit %+v", ws)
	}
}

// TestCodexSubagentAfterStop: the subagent's SubagentStart comes after
// its parent turn has ended and the next prompt opened another: it is
// still credited to the turn whose tool spawned it, and its report is
// recorded.
func TestCodexSubagentAfterStop(t *testing.T) {
	e := newEnv(t)
	e.repo.Git("config", "user.name", "Test Author")
	lines := codexLines(t, e, "subagent", SubagentStart)
	start := lines[len(lines)-1]
	for _, line := range lines[:len(lines)-1] {
		e.mustCodex(line)
	}
	thread := e.owner()
	session := start["session_id"]
	promptA := e.turn(thread).Open.Prompt
	e.mustCodex(map[string]any{"hook_event_name": Stop, "session_id": session, "turn_id": lines[1]["turn_id"], "last_assistant_message": "spawned", "model": codexModel})
	e.mustCodex(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": session, "turn_id": "tb", "prompt": "B", "model": codexModel})
	e.mustCodex(start)
	sub := start["agent_id"].(string)
	if sa := e.turn(thread).Subagents[sub]; sa.Event != promptA {
		t.Fatalf("subagent credited to %d, want %d", sa.Event, promptA)
	}
	e.repo.Write("third.txt", "three\n", 0o644)
	e.mustCodex(map[string]any{"hook_event_name": PreToolUse, "session_id": session, "turn_id": start["turn_id"], "agent_id": sub, "agent_type": "default", "tool_name": "apply_patch", "tool_use_id": "exec-s", "model": codexModel})
	e.mustCodex(map[string]any{"hook_event_name": PostToolUse, "session_id": session, "turn_id": start["turn_id"], "agent_id": sub, "agent_type": "default", "tool_name": "apply_patch", "tool_use_id": "exec-s", "model": codexModel})
	e.mustCodex(map[string]any{"hook_event_name": SubagentStop, "session_id": session, "turn_id": start["turn_id"], "agent_id": sub, "agent_type": "default", "last_assistant_message": "third done", "model": codexModel})
	var report *engine.Event
	for _, ev := range e.events(thread) {
		if ev.Subagent == sub {
			report = &ev
		}
	}
	if report == nil || report.Text != "third done" || report.Turn != promptA {
		t.Fatalf("report %+v", report)
	}
}

// TestCodexBusyNotReplaced: a second session from the same app server
// doesn't take the lease from one still working (another client's); it
// takes it from one that is idle (a /new after its turn ended).
func TestCodexBusyNotReplaced(t *testing.T) {
	e := newEnv(t)
	e.repo.Git("config", "user.name", "Test Author")
	e.mustCodex(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "startup"})
	e.mustCodex(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": "s1", "turn_id": "t1", "prompt": "work"})
	out, _ := e.codexHook(map[string]any{"hook_event_name": SessionStart, "session_id": "s2", "source": "startup"})
	if !strings.Contains(out, "another live session (s1,") {
		t.Fatalf("a busy session was replaced: %q", out)
	}
	if s := e.codexSession("s1"); s.Lease == nil {
		t.Fatal("s1 lost its lease")
	}
	e.mustCodex(map[string]any{"hook_event_name": Stop, "session_id": "s1", "turn_id": "t1", "last_assistant_message": "done"})
	e.mustCodex(map[string]any{"hook_event_name": SessionStart, "session_id": "s3", "source": "startup"})
	if s := e.codexSession("s1"); s.Lease != nil {
		t.Fatalf("an idle session kept its lease: %+v", s.Lease)
	}
	if s := e.codexSession("s3"); s.Lease == nil || s.Unbound != "" {
		t.Fatalf("s3 %+v", s)
	}
}

// TestCodexBusySubagent: a session whose turn has ended but whose
// subagent still runs keeps its lease; an Interrupt leaves the running
// subagent's tool window as it was.
func TestCodexBusySubagent(t *testing.T) {
	e := newEnv(t)
	e.repo.Git("config", "user.name", "Test Author")
	e.mustCodex(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "startup"})
	e.mustCodex(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": "s1", "turn_id": "t1", "prompt": "spawn"})
	e.mustCodex(map[string]any{"hook_event_name": PreToolUse, "session_id": "s1", "turn_id": "t1", "tool_name": "collaborationspawn_agent", "tool_use_id": "spawn-1"})
	e.mustCodex(map[string]any{"hook_event_name": PostToolUse, "session_id": "s1", "turn_id": "t1", "tool_name": "collaborationspawn_agent", "tool_use_id": "spawn-1"})
	e.mustCodex(map[string]any{"hook_event_name": SubagentStart, "session_id": "s1", "turn_id": "ts", "agent_id": "sub-1", "agent_type": "default"})
	e.mustCodex(map[string]any{"hook_event_name": PreToolUse, "session_id": "s1", "turn_id": "ts", "agent_id": "sub-1", "agent_type": "default", "tool_name": "Bash", "tool_use_id": "sub-exec"})
	e.mustCodex(map[string]any{"hook_event_name": Interrupt, "session_id": "s1", "turn_id": "t1"})
	thread := e.owner()
	if w := e.turn(thread).Windows["sub-exec"]; w.Interrupted {
		t.Fatalf("the subagent's window was marked interrupted: %+v", w)
	}
	e.mustCodex(map[string]any{"hook_event_name": PostToolUse, "session_id": "s1", "turn_id": "ts", "agent_id": "sub-1", "agent_type": "default", "tool_name": "Bash", "tool_use_id": "sub-exec"})
	out, _ := e.codexHook(map[string]any{"hook_event_name": SessionStart, "session_id": "s2", "source": "startup"})
	if !strings.Contains(out, "another live session (s1,") {
		t.Fatalf("a session with a running subagent was replaced: %q", out)
	}
	if s := e.codexSession("s1"); s.Lease == nil {
		t.Fatal("s1 lost its lease")
	}
}

// TestCodexOverlappingLaunches: turn A's spawn and turn B's are both
// pending when the first subagent starts: which one it came from can't
// be told, so it, its edits and its report are credited to no turn, and
// so is the second.
func TestCodexOverlappingLaunches(t *testing.T) {
	e := newEnv(t)
	e.repo.Git("config", "user.name", "Test Author")
	e.mustCodex(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "startup"})
	spawn := func(turn, call string) {
		e.mustCodex(map[string]any{"hook_event_name": PreToolUse, "session_id": "s1", "turn_id": turn, "tool_name": "collaborationspawn_agent", "tool_use_id": call})
		e.mustCodex(map[string]any{"hook_event_name": PostToolUse, "session_id": "s1", "turn_id": turn, "tool_name": "collaborationspawn_agent", "tool_use_id": call})
	}
	e.mustCodex(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": "s1", "turn_id": "ta", "prompt": "A"})
	spawn("ta", "spawn-a")
	e.mustCodex(map[string]any{"hook_event_name": Stop, "session_id": "s1", "turn_id": "ta", "last_assistant_message": "a"})
	e.mustCodex(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": "s1", "turn_id": "tb", "prompt": "B"})
	spawn("tb", "spawn-b")
	thread := e.owner()
	for i, sub := range []string{"sub-1", "sub-2"} {
		e.mustCodex(map[string]any{"hook_event_name": SubagentStart, "session_id": "s1", "turn_id": "own-" + sub, "agent_id": sub, "agent_type": "default"})
		sa := e.turn(thread).Subagents[sub]
		if !sa.NoTurn || sa.Event != 0 {
			t.Fatalf("subagent %d: %+v", i, sa)
		}
	}
	e.mustCodex(map[string]any{"hook_event_name": PreToolUse, "session_id": "s1", "turn_id": "own-sub-1", "agent_id": "sub-1", "agent_type": "default", "tool_name": "apply_patch", "tool_use_id": "sub-exec"})
	e.repo.Write("sub.txt", "sub\n", 0o644)
	e.mustCodex(map[string]any{"hook_event_name": PostToolUse, "session_id": "s1", "turn_id": "own-sub-1", "agent_id": "sub-1", "agent_type": "default", "tool_name": "apply_patch", "tool_use_id": "sub-exec"})
	if eds := e.edits()["sub.txt"]; len(eds) != 1 || eds[0].Author.Kind != engine.AuthorAgent || eds[0].Event == nil || *eds[0].Event != 0 {
		t.Fatalf("sub.txt: %+v", eds)
	}
	e.mustCodex(map[string]any{"hook_event_name": SubagentStop, "session_id": "s1", "turn_id": "own-sub-1", "agent_id": "sub-1", "agent_type": "default", "last_assistant_message": "sub-1 done"})
	var report *engine.Event
	for _, ev := range e.events(thread) {
		if ev.Subagent == "sub-1" {
			report = &ev
		}
	}
	if report == nil || report.Text != "sub-1 done" || report.Turn != 0 {
		t.Fatalf("report %+v", report)
	}
	if ls := e.turn(thread).Launches; len(ls) != 0 {
		t.Fatalf("launches left %+v", ls)
	}
}

// TestCodexInterruptedBusy: a session whose interrupted command may
// still run keeps its lease against a new session from the same server.
func TestCodexInterruptedBusy(t *testing.T) {
	e := newEnv(t)
	e.repo.Git("config", "user.name", "Test Author")
	e.mustCodex(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "startup"})
	e.mustCodex(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": "s1", "turn_id": "t1", "prompt": "run"})
	e.mustCodex(map[string]any{"hook_event_name": PreToolUse, "session_id": "s1", "turn_id": "t1", "tool_name": "Bash", "tool_use_id": "exec-1"})
	e.mustCodex(map[string]any{"hook_event_name": Interrupt, "session_id": "s1", "turn_id": "t1"})
	out, _ := e.codexHook(map[string]any{"hook_event_name": SessionStart, "session_id": "s2", "source": "startup"})
	if !strings.Contains(out, "another live session (s1,") {
		t.Fatalf("a session with an interrupted command running was replaced: %q", out)
	}
	e.advance(engine.DefaultToolWindowLimit + time.Minute)
	e.mustCodex(map[string]any{"hook_event_name": SessionStart, "session_id": "s3", "source": "startup"})
	if s := e.codexSession("s3"); s.Lease == nil || s.Unbound != "" {
		t.Fatalf("once the window passed its limit, s3 wasn't bound: %+v", s)
	}
}

// TestCodexInterruptedCapture: the interrupted command's write is first
// found by the capture that closes its window past its limit, while the
// next turn is open and has a tool of its own running (the capture runs
// as that tool ends): it is unknown, in no turn.
func TestCodexInterruptedCapture(t *testing.T) {
	e := newEnv(t)
	e.repo.Git("config", "user.name", "Test Author")
	e.mustCodex(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "startup"})
	e.mustCodex(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": "s1", "turn_id": "t1", "prompt": "run"})
	e.mustCodex(map[string]any{"hook_event_name": PreToolUse, "session_id": "s1", "turn_id": "t1", "tool_name": "Bash", "tool_use_id": "exec-1"})
	e.mustCodex(map[string]any{"hook_event_name": Interrupt, "session_id": "s1", "turn_id": "t1"})
	e.advance(engine.DefaultToolWindowLimit - time.Minute)
	e.mustCodex(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": "s1", "turn_id": "t2", "prompt": "next"})
	e.mustCodex(map[string]any{"hook_event_name": PreToolUse, "session_id": "s1", "turn_id": "t2", "tool_name": "Bash", "tool_use_id": "exec-2"})
	e.advance(2 * time.Minute)
	e.repo.Write("late.txt", "late\n", 0o644)
	thread := e.owner()
	// exec-2's end captures exec-1 first, while exec-2 is still open.
	e.mustCodex(map[string]any{"hook_event_name": PostToolUse, "session_id": "s1", "turn_id": "t2", "tool_name": "Bash", "tool_use_id": "exec-2"})
	if eds := e.edits()["late.txt"]; len(eds) != 1 || eds[0].Author != unknownAuthor || eds[0].Event == nil || *eds[0].Event != 0 {
		t.Fatalf("late.txt: %+v", eds)
	}
	if ws := e.turn(thread).Windows; len(ws) != 0 {
		t.Fatalf("windows %+v", ws)
	}
}

// TestCodexNestedLaunchNoTurn: a subagent credited to no turn spawns
// one of its own; the child is credited to no turn as well, not dropped,
// and its edits and report are recorded.
func TestCodexNestedLaunchNoTurn(t *testing.T) {
	e := newEnv(t)
	e.repo.Git("config", "user.name", "Test Author")
	e.mustCodex(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "startup"})
	spawn := func(turn, call string, sub string) {
		pre := map[string]any{"hook_event_name": PreToolUse, "session_id": "s1", "turn_id": turn, "tool_name": "collaborationspawn_agent", "tool_use_id": call}
		post := map[string]any{"hook_event_name": PostToolUse, "session_id": "s1", "turn_id": turn, "tool_name": "collaborationspawn_agent", "tool_use_id": call}
		if sub != "" {
			pre["agent_id"], pre["agent_type"] = sub, "default"
			post["agent_id"], post["agent_type"] = sub, "default"
		}
		e.mustCodex(pre)
		e.mustCodex(post)
	}
	// Two turns' spawns pending: sub-1 and sub-2 are credited to no turn.
	e.mustCodex(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": "s1", "turn_id": "ta", "prompt": "A"})
	spawn("ta", "spawn-a", "")
	e.mustCodex(map[string]any{"hook_event_name": Stop, "session_id": "s1", "turn_id": "ta", "last_assistant_message": "a"})
	e.mustCodex(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": "s1", "turn_id": "tb", "prompt": "B"})
	spawn("tb", "spawn-b", "")
	e.mustCodex(map[string]any{"hook_event_name": Stop, "session_id": "s1", "turn_id": "tb", "last_assistant_message": "b"})
	thread := e.owner()
	for _, sub := range []string{"sub-1", "sub-2"} {
		e.mustCodex(map[string]any{"hook_event_name": SubagentStart, "session_id": "s1", "turn_id": "own-" + sub, "agent_id": sub, "agent_type": "default"})
		if sa := e.turn(thread).Subagents[sub]; !sa.NoTurn {
			t.Fatalf("%s: %+v", sub, sa)
		}
	}
	// sub-1 spawns sub-3: its launch is the only one pending.
	spawn("own-sub-1", "spawn-nested", "sub-1")
	if ls := e.turn(thread).Launches; len(ls) != 1 || ls[0].Event != -1 {
		t.Fatalf("launches %+v", ls)
	}
	e.mustCodex(map[string]any{"hook_event_name": SubagentStart, "session_id": "s1", "turn_id": "own-sub-3", "agent_id": "sub-3", "agent_type": "default"})
	sa, ok := e.turn(thread).Subagents["sub-3"]
	if !ok || !sa.NoTurn || sa.Event != 0 || !sa.Running() {
		t.Fatalf("nested subagent %+v (recorded %v)", sa, ok)
	}
	if ls := e.turn(thread).Launches; len(ls) != 0 {
		t.Fatalf("launches left %+v", ls)
	}
	e.mustCodex(map[string]any{"hook_event_name": PreToolUse, "session_id": "s1", "turn_id": "own-sub-3", "agent_id": "sub-3", "agent_type": "default", "tool_name": "apply_patch", "tool_use_id": "sub3-exec", "model": codexModel})
	e.repo.Write("nested.txt", "nested\n", 0o644)
	e.mustCodex(map[string]any{"hook_event_name": PostToolUse, "session_id": "s1", "turn_id": "own-sub-3", "agent_id": "sub-3", "agent_type": "default", "tool_name": "apply_patch", "tool_use_id": "sub3-exec", "model": codexModel})
	if eds := e.edits()["nested.txt"]; len(eds) != 1 || eds[0].Author.Kind != engine.AuthorAgent || eds[0].Event == nil || *eds[0].Event != 0 {
		t.Fatalf("nested.txt: %+v", eds)
	}
	e.mustCodex(map[string]any{"hook_event_name": SubagentStop, "session_id": "s1", "turn_id": "own-sub-3", "agent_id": "sub-3", "agent_type": "default", "last_assistant_message": "sub-3 done"})
	var report *engine.Event
	for _, ev := range e.events(thread) {
		if ev.Subagent == "sub-3" {
			report = &ev
		}
	}
	if report == nil || report.Text != "sub-3 done" || report.Turn != 0 {
		t.Fatalf("report %+v", report)
	}
}

// TestCodexLegacyLaunchEventZero: a launch a Pairtree from before no-turn
// launches named -1 saved with event 0 (a tool in no turn) still has its
// subagent recorded, credited to no turn, rather than dropped.
func TestCodexLegacyLaunchEventZero(t *testing.T) {
	e := newEnv(t)
	e.repo.Git("config", "user.name", "Test Author")
	e.mustCodex(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "startup"})
	e.mustCodex(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": "s1", "turn_id": "ta", "prompt": "A"})
	e.mustCodex(map[string]any{"hook_event_name": PreToolUse, "session_id": "s1", "turn_id": "ta", "tool_name": "collaborationspawn_agent", "tool_use_id": "spawn-a"})
	e.mustCodex(map[string]any{"hook_event_name": PostToolUse, "session_id": "s1", "turn_id": "ta", "tool_name": "collaborationspawn_agent", "tool_use_id": "spawn-a"})
	e.mustCodex(map[string]any{"hook_event_name": Stop, "session_id": "s1", "turn_id": "ta", "last_assistant_message": "a"})
	thread := e.owner()
	// As the older binary saved it.
	tu := e.turn(thread)
	if len(tu.Launches) != 1 {
		t.Fatalf("launches %+v", tu.Launches)
	}
	tu.Launches[0].Event = 0
	err := e.eng.Store().WithLocks(context.Background(), func() ([]store.LockKey, error) { return e.eng.ThreadLocks(thread) },
		func(held *store.Locks) error { return e.eng.SaveTurnHeld(held, thread, tu) })
	if err != nil {
		t.Fatal(err)
	}
	e.mustCodex(map[string]any{"hook_event_name": SubagentStart, "session_id": "s1", "turn_id": "own-sub", "agent_id": "sub", "agent_type": "default"})
	sa, ok := e.turn(thread).Subagents["sub"]
	if !ok || !sa.NoTurn || sa.Event != 0 || !sa.Running() {
		t.Fatalf("subagent %+v (recorded %v)", sa, ok)
	}
	if ls := e.turn(thread).Launches; len(ls) != 0 {
		t.Fatalf("launches left %+v", ls)
	}
}
