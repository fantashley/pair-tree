package hooks

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/proc"
)

// The Antigravity fixtures in testdata/antigravity were recorded from
// the Antigravity CLI 1.5.21 (`agy -p`, and the TUI) with
// PAIRTREE_HOOK_RECORD, the plugin loaded from the project's
// .agents/plugins/, then redacted: the project's folder is @CWD@, a
// conversation's folder @BRAIN@/<id> and its transcript
// @TRANSCRIPTS@/<id>.jsonl. The transcripts, in
// testdata/antigravity/transcripts, keep only the fields the adapter
// reads, and the person's input without the CLI's metadata. A line
// {"@transcript": ID, "lines": N} says the conversation's transcript
// held its first N lines when the next hook of that conversation ran;
// {"@write": …} lines write what the tool wrote. background.jsonl was
// recorded by a plain script before the adapter existed (its Stop hook
// asked the agent to continue once), so it has PostInvocation hooks,
// which the plugin doesn't register: they are dropped.
var antigravityFixtures = []string{"print", "session", "clear", "revoked", "after-revert", "interrupt", "background"}

const antigravityModel = "gemini-4-neon-high"

func antigravityAuthor() engine.Author {
	return engine.Author{Kind: engine.AuthorAgent, Name: AntigravityAgent, Model: antigravityModel}
}

// agFixture reads an Antigravity fixture, with its folders replaced:
// the project's by cwd, the transcripts' by tdir.
func agFixture(t *testing.T, name, cwd, tdir string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range fixture(t, "antigravity", name, cwd) {
		if line["hookEventName"] == PostInvocation {
			continue
		}
		if p, ok := line["transcriptPath"].(string); ok {
			line["transcriptPath"] = strings.Replace(p, "@TRANSCRIPTS@", tdir, 1)
		}
		out = append(out, line)
	}
	return out
}

// writeTranscript makes tdir/ID.jsonl hold the first n lines of the
// conversation's recorded transcript.
func writeTranscript(t *testing.T, tdir, id string, n int) {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "antigravity", "transcripts", id+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var b bytes.Buffer
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for i := 0; i < n && sc.Scan(); i++ {
		b.Write(sc.Bytes())
		b.WriteByte('\n')
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tdir, id+".jsonl"), b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// agHook runs one Antigravity hook through RunAntigravity and returns
// its stdout and stderr.
func (e *env) agHook(fields map[string]any) (string, string) {
	e.t.Helper()
	data, err := json.Marshal(fields)
	if err != nil {
		e.t.Fatal(err)
	}
	var out, errb bytes.Buffer
	agent := e.agent
	if code := RunAntigravity(context.Background(), e.eng, bytes.NewReader(data), &out, &errb, Options{
		FindAgent: func() *proc.Process { return agent },
	}); code != 0 {
		e.t.Fatalf("hook %v exited %d", fields, code)
	}
	return out.String(), errb.String()
}

// agQuiet is what a hook with nothing to say prints.
func agQuiet(hook string) string {
	if hook == PreToolUse {
		return `{"decision":"allow"}` + "\n"
	}
	return "{}\n"
}

// agReplay is one hook's answer in a replay.
type agReplay struct {
	line      map[string]any
	out, errs string
}

// replayAntigravity feeds an Antigravity fixture through
// RunAntigravity, writing its files and transcripts between hooks, and
// returns each hook's answer. Unless noisy, every hook must say nothing.
// after, if set, is called after each line.
func (e *env) replayAntigravity(name string, noisy func(r agReplay) bool, after func(i int, line map[string]any)) []agReplay {
	e.t.Helper()
	e.repo.Git("config", "user.name", "Test Author")
	tdir := e.t.TempDir()
	var res []agReplay
	for i, line := range agFixture(e.t, name, e.repo.Dir, tdir) {
		switch {
		case line["@write"] != nil:
			e.repo.Write(line["@write"].(string), line["content"].(string), 0o644)
		case line["@transcript"] != nil:
			writeTranscript(e.t, tdir, line["@transcript"].(string), int(line["lines"].(float64)))
		default:
			out, errs := e.agHook(line)
			r := agReplay{line, out, errs}
			hook, _ := line["hookEventName"].(string)
			if (noisy == nil || !noisy(r)) && (out != agQuiet(hook) || errs != "") {
				e.t.Fatalf("%s line %d (%s): output %q, stderr %q", name, i+1, hook, out, errs)
			}
			res = append(res, r)
		}
		if after != nil {
			after(i, line)
		}
	}
	return res
}

func (e *env) agSession(id string) *engine.Session {
	e.t.Helper()
	s, err := e.eng.Session(AntigravityAgent, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

// userMessages returns the thread's user messages' texts.
func userMessages(e *env, thread string) []string {
	var out []string
	for _, ev := range engine.Visible(e.events(thread)) {
		if ev.Kind == engine.EventMessage && ev.Role == engine.RoleUser {
			out = append(out, ev.Text)
		}
	}
	return out
}

// promptEvent returns the event of the thread's user message that
// starts with text.
func promptEvent(e *env, thread, text string) int64 {
	e.t.Helper()
	for _, ev := range e.events(thread) {
		if ev.Role == engine.RoleUser && strings.HasPrefix(ev.Text, text) {
			return ev.Seq
		}
	}
	e.t.Fatalf("no prompt %q", text)
	return 0
}

// editEvent returns the turn the last edit of path is credited to.
func editEvent(e *env, path string) int64 {
	e.t.Helper()
	eds := e.edits()[path]
	if len(eds) == 0 || eds[len(eds)-1].Event == nil {
		e.t.Fatalf("no edit of %s with a turn: %+v", path, eds)
	}
	return *eds[len(eds)-1].Event
}

// TestAntigravityTranslation checks the antigravity adapter's
// translation of the recorded payloads into contract events against
// testdata/golden/antigravity (go test -update rewrites them).
func TestAntigravityTranslation(t *testing.T) {
	for _, name := range antigravityFixtures {
		t.Run(name, func(t *testing.T) {
			tdir := t.TempDir()
			var b bytes.Buffer
			for _, line := range agFixture(t, name, "/@CWD@", tdir) {
				if line["@write"] != nil {
					continue
				}
				if id, ok := line["@transcript"].(string); ok {
					writeTranscript(t, tdir, id, int(line["lines"].(float64)))
					continue
				}
				data, _ := json.Marshal(line)
				var in AntigravityInput
				if err := json.Unmarshal(data, &in); err != nil {
					t.Fatal(err)
				}
				ev := AntigravityEvent(&in, func(format string, args ...any) { t.Errorf(format, args...) })
				if ev == nil {
					b.WriteString("null\n")
					continue
				}
				if err := ev.Validate(); err != nil {
					t.Fatalf("%s: %v", in.HookEventName, err)
				}
				out, _ := json.Marshal(ev)
				out = bytes.ReplaceAll(out, []byte("/@CWD@"), []byte("@CWD@"))
				b.Write(bytes.ReplaceAll(out, []byte(tdir), []byte("@TRANSCRIPTS@")))
				b.WriteByte('\n')
			}
			golden := filepath.Join("testdata", "golden", "antigravity", name+".jsonl")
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

// TestAntigravityPrint replays `agy -p`: the prompt, the file write_file
// wrote and the reply (read from the transcript) are Antigravity's, with
// its model. No hook ends the session: its lease ends with the process.
func TestAntigravityPrint(t *testing.T) {
	e := newEnv(t)
	const session = "8ffced59-5b08-40ae-a3dd-6c7eec90c5f7"
	e.replayAntigravity("print", nil, nil)
	thread := e.owner()
	if a := e.author("notes.txt"); a != antigravityAuthor() {
		t.Fatalf("notes.txt by %+v", a)
	}
	if got := userMessages(e, thread); len(got) != 1 || !strings.HasPrefix(got[0], "Create notes.txt") {
		t.Fatalf("prompts %q", got)
	}
	if got := agentMessages(e, thread); len(got) != 1 || got[0] != "notes written" {
		t.Fatalf("replies %q", got)
	}
	for _, ev := range e.events(thread) {
		if ev.Role == engine.RoleAgent && (ev.Author != AntigravityAgent || ev.Model != antigravityModel) {
			t.Fatalf("reply by %s (%s)", ev.Author, ev.Model)
		}
	}
	if s := e.agSession(session); s.Lease == nil || s.Lease.PID != proc1.PID || s.Model != antigravityModel ||
		!strings.HasSuffix(s.Transcript, session+".jsonl") {
		t.Fatalf("session %+v", s)
	}
	if tr := e.turn(thread); tr.Open != nil || len(tr.Windows) != 0 {
		t.Fatalf("turn %+v", tr)
	}
	// The process ends, and with it the lease.
	e.setAlive(proc1, false)
	st, err := e.eng.Status(context.Background(), e.repo.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Sessions) != 1 || st.Sessions[0].State == engine.LeaseLive {
		t.Fatalf("sessions %+v", st.Sessions)
	}
}

// TestAntigravitySession replays a TUI session: two identical prompts
// are two prompts, a failed read changes nothing, a shell command
// writes in the turn, and a subagent, a conversation of its own that the
// process runs while its parent's turn is open, isn't recorded as a
// session, but its file is Antigravity's, credited to the turn that
// launched it, whose window stays open in the background until a turn
// ends with nothing running. Its parent's model call after the
// subagent's message isn't a prompt.
func TestAntigravitySession(t *testing.T) {
	e := newEnv(t)
	const parent, sub = "866bb5c1-6775-48a1-9544-056186324964", "c40cc6b5-ecb8-4eea-820d-c27b68d0003f"
	var thread string
	e.replayAntigravity("session", func(r agReplay) bool {
		// The subagent's start: another live session holds the thread.
		return r.line["conversationId"] == sub && r.line["hookEventName"] == SessionStart &&
			strings.Contains(r.out, "isn't recorded") && strings.Contains(r.errs, "isn't recorded")
	}, func(i int, line map[string]any) {
		if thread == "" {
			thread = e.owner()
		}
		tc, _ := line["toolCall"].(map[string]any)
		switch {
		case line["hookEventName"] == PostToolUse && tc["name"] == AntigravityLaunchTool:
			w, ok := e.turn(thread).Windows[tc["id"].(string)]
			if !ok || !w.Background || !w.LaunchesSubagents {
				t.Fatalf("invoke_subagent's window %+v (%v)", w, ok)
			}
		case line["hookEventName"] == Stop && line["conversationId"] == parent && line["fullyIdle"] == false:
			if tr := e.turn(thread); tr.Open != nil || len(tr.Windows) != 1 {
				t.Fatalf("turn after a Stop with a subagent running: %+v", tr)
			}
		}
	})
	// The subagent's conversation isn't marked shared: strict mode
	// doesn't deny its tools.
	if s, err := e.eng.Session(AntigravityAgent, sub); err != nil || s.Shared != nil || !strings.Contains(s.Unbound, parent) {
		t.Fatalf("subagent session %+v %v", s, err)
	}
	// Unbound, it keeps the folder it started in, which session list
	// shows.
	e.checkSessionDirs(AntigravityAgent, map[string]string{parent: engine.LeaseLive, sub: engine.LeaseUnbound})
	for _, p := range []string{"a.txt", "b.txt", "bg.txt", "sub.txt"} {
		if a := e.author(p); a != antigravityAuthor() {
			t.Fatalf("%s by %+v", p, a)
		}
	}
	if _, ok := e.edits()["missing.txt"]; ok {
		t.Fatal("the failed read recorded an edit")
	}
	if got, want := editEvent(e, "sub.txt"), promptEvent(e, thread, "Use the invoke_subagent tool"); got != want {
		t.Fatalf("sub.txt credited to #%d, want #%d", got, want)
	}
	if got, want := editEvent(e, "bg.txt"), promptEvent(e, thread, "Run exactly this shell command"); got != want {
		t.Fatalf("bg.txt credited to #%d, want #%d", got, want)
	}
	prompts := userMessages(e, thread)
	if len(prompts) != 5 || prompts[0] != prompts[1] {
		t.Fatalf("prompts %q", prompts)
	}
	replies := agentMessages(e, thread)
	if want := []string{"one", "one", "two", "bg done", "", "three"}; len(replies) != len(want) {
		t.Fatalf("replies %q", replies)
	} else {
		for i, r := range replies {
			if want[i] != "" && r != want[i] || want[i] == "" && !strings.HasPrefix(r, "Waiting for the subagent") {
				t.Fatalf("replies %q", replies)
			}
		}
	}
	if s := e.agSession(sub); s.Thread != "" || s.Lease != nil {
		t.Fatalf("the subagent's session %+v", s)
	}
	if s := e.agSession(parent); s.Lease == nil || s.Thread != thread {
		t.Fatalf("session %+v", s)
	}
	if tr := e.turn(thread); tr.Open != nil || len(tr.Windows) != 0 {
		t.Fatalf("turn %+v", tr)
	}
}

// TestAntigravityClearRevertResume: after /clear, the process's new
// conversation takes the lease over from the idle one before, and its
// first prompt hands the checkout over to a thread of its own (its
// SessionStart names no source: an unseen conversation is a new one).
// A revert of that thread then revokes it: its next prompt is told so
// (a message shown to the person only), and its tool is denied. A new
// process's session after the revert continues the reverted thread
// with its conversation as context, and the person's input stays its
// prompt even with that context injected.
func TestAntigravityClearRevertResume(t *testing.T) {
	e := newEnv(t)
	const parent, cleared = "866bb5c1-6775-48a1-9544-056186324964", "0168eded-1391-49b4-8ad6-3713a2dee51c"
	e.replayAntigravity("session", func(r agReplay) bool { return r.line["hookEventName"] == SessionStart }, nil)
	first := e.owner()
	e.replayAntigravity("clear", nil, nil)
	if a := e.author("c.txt"); a != antigravityAuthor() {
		t.Fatalf("c.txt by %+v", a)
	}
	thread := e.owner()
	if thread == first {
		t.Fatalf("/clear's conversation stayed in thread %s", first)
	}
	if s := e.agSession(cleared); s.Lease == nil || s.Thread != thread || s.Handover != "" || !strings.HasPrefix(s.Label, "Create c.txt") {
		t.Fatalf("cleared session %+v", s)
	}
	if got := userMessages(e, thread); len(got) == 0 || !strings.HasPrefix(got[0], "Create c.txt") {
		t.Fatalf("the new thread's prompts %q", got)
	}
	if evs := e.events(first); evs[len(evs)-1].Kind != engine.EventDetach || evs[len(evs)-1].To != thread {
		t.Fatalf("the first thread ends with %+v", evs[len(evs)-1])
	}
	if s := e.agSession(parent); s.Lease != nil {
		t.Fatalf("the session before kept its lease %+v", s.Lease)
	}
	to := promptEvent(e, thread, "Create c.txt") - 1
	if _, err := e.eng.Revert(context.Background(), thread, engine.RevertOptions{To: &to}); err != nil {
		t.Fatal(err)
	}
	res := e.replayAntigravity("revoked", func(r agReplay) bool { return true }, nil)
	for _, r := range res {
		var out AntigravityOutput
		if err := json.Unmarshal([]byte(r.out), &out); err != nil {
			t.Fatal(err)
		}
		switch r.line["hookEventName"] {
		case PreToolUse:
			if out.Decision != "deny" || !strings.Contains(out.Reason, "revoked") {
				t.Fatalf("PreToolUse: %s", r.out)
			}
		case PreInvocation:
			if r.line["invocationNum"] == float64(0) && (len(out.InjectSteps) != 1 || out.InjectSteps[0].SystemMessage.Text != "" ||
				!strings.Contains(out.InjectSteps[0].SystemMessage.Metadata["user_markdown"], "revoked")) {
				t.Fatalf("prompt: %s", r.out)
			}
		}
	}
	if got := userMessages(e, thread); len(got) > 0 && strings.HasPrefix(got[len(got)-1], "Create d.txt") {
		t.Fatalf("the revoked session's prompt was recorded: %q", got)
	}
	e.agent = &proc2
	res = e.replayAntigravity("after-revert", func(r agReplay) bool { return r.line["hookEventName"] == SessionStart }, nil)
	var out AntigravityOutput
	if err := json.Unmarshal([]byte(res[0].out), &out); err != nil {
		t.Fatal(err)
	}
	// The reverted thread's conversation, not the first one's.
	if len(out.InjectSteps) != 1 || !strings.Contains(out.InjectSteps[0].SystemMessage.Text, "was reverted") ||
		strings.Contains(out.InjectSteps[0].SystemMessage.Text, "Use the invoke_subagent tool") || res[0].errs != "" {
		t.Fatalf("SessionStart after the revert: %s %q", res[0].out, res[0].errs)
	}
	got := userMessages(e, thread)
	if !strings.HasPrefix(got[len(got)-1], "What was the last file") {
		t.Fatalf("prompts %q", got)
	}
	if r := agentMessages(e, thread); !strings.Contains(r[len(r)-1], "sub.txt") {
		t.Fatalf("replies %q", r)
	}
}

// TestAntigravityInterrupt: Esc runs no hook, so the interrupted turn
// and its command's window stay open until the next prompt, which
// closes them (the window abandoned, its changes no one's).
func TestAntigravityInterrupt(t *testing.T) {
	e := newEnv(t)
	var thread string
	e.replayAntigravity("interrupt", nil, func(i int, line map[string]any) {
		if thread == "" {
			thread = e.owner()
		}
		if line["hookEventName"] == PreToolUse {
			if tr := e.turn(thread); tr.Open == nil || len(tr.Windows) != 1 {
				t.Fatalf("turn %+v", tr)
			}
		}
	})
	tr := e.turn(thread)
	if tr.Open == nil || len(tr.Windows) != 0 || tr.Open.Prompt != promptEvent(e, thread, "Think step by step") {
		t.Fatalf("turn %+v", tr)
	}
	if got := agentMessages(e, thread); len(got) != 0 {
		t.Fatalf("replies %q", got)
	}
}

// TestAntigravityBackground: a Stop hook that has the agent continue
// starts no new prompt; a command left running in the background when
// the turn ends (fullyIdle false) keeps its window, through the next
// prompt, until its PostToolUse, crediting its turn; the model call that
// follows a background task's end isn't a prompt, and its reply is
// recorded with no turn open.
func TestAntigravityBackground(t *testing.T) {
	e := newEnv(t)
	const sleep2 = "call_10699346559798194614"
	var thread string
	e.replayAntigravity("background", nil, func(i int, line map[string]any) {
		if thread == "" {
			thread = e.owner()
		}
		if line["hookEventName"] == Stop && line["fullyIdle"] == false {
			tr := e.turn(thread)
			if tr.Open != nil || len(tr.Windows) != 1 {
				t.Fatalf("turn after a Stop with a command running: %+v", tr)
			}
			for _, w := range tr.Windows {
				if !w.Background {
					t.Fatalf("window %+v", w)
				}
			}
		}
		if tc, _ := line["toolCall"].(map[string]any); line["hookEventName"] == PostToolUse && tc["id"] == sleep2 {
			if tr := e.turn(thread); len(tr.Windows) != 0 {
				t.Fatalf("turn %+v", tr)
			}
		}
	})
	for _, p := range []string{"c1.txt", "cont.txt", "q.txt"} {
		if a := e.author(p); a != antigravityAuthor() {
			t.Fatalf("%s by %+v", p, a)
		}
	}
	if got, want := editEvent(e, "q.txt"), promptEvent(e, thread, "Also create q.txt"); got != want {
		t.Fatalf("q.txt credited to #%d, want #%d", got, want)
	}
	if got := userMessages(e, thread); len(got) != 4 {
		t.Fatalf("prompts %q", got)
	}
	replies := agentMessages(e, thread)
	if len(replies) != 6 || replies[0] != "c1" || replies[1] != "continued" || replies[5] != "slept2" ||
		!strings.HasPrefix(replies[2], "Waiting for") {
		t.Fatalf("replies %q", replies)
	}
	if tr := e.turn(thread); tr.Open != nil || len(tr.Windows) != 0 {
		t.Fatalf("turn %+v", tr)
	}
}

// TestAntigravityOutput checks what each hook prints, PairDB or not:
// PreToolUse always a decision, SessionStart and PreInvocation context
// and warnings as an injected system message, the rest {}.
func TestAntigravityOutput(t *testing.T) {
	for _, c := range []struct {
		hook string
		res  Result
		want string
	}{
		{PreToolUse, Result{}, `{"decision":"allow"}`},
		{PreToolUse, Result{Deny: "no", Warning: "w"}, `{"decision":"deny","reason":"no"}`},
		{SessionStart, Result{}, `{}`},
		{SessionStart, Result{Context: "c"}, `{"injectSteps":[{"systemMessage":{"systemMessage":"c"}}]}`},
		{SessionStart, Result{Context: "c", Warning: "w"}, `{"injectSteps":[{"systemMessage":{"systemMessage":"c","metadata":{"user_markdown":"w"}}}]}`},
		{PreInvocation, Result{Warning: "w"}, `{"injectSteps":[{"systemMessage":{"systemMessage":"","metadata":{"user_markdown":"w"}}}]}`},
		{PostToolUse, Result{Warning: "w"}, `{}`},
		{Stop, Result{Warning: "w"}, `{}`},
	} {
		got, _ := json.Marshal(antigravityOutput(c.hook, c.res))
		if string(got) != c.want {
			t.Errorf("%s %+v: %s, want %s", c.hook, c.res, got, c.want)
		}
	}
	// Without PairDB, and with input it can't read, it still answers.
	for _, c := range []struct{ in, want string }{
		{`{"conversationId":"c1","hookEventName":"PreToolUse","toolCall":{"id":"t","name":"write_file"}}`, `{"decision":"allow"}`},
		{`{"conversationId":"c1","hookEventName":"Stop"}`, `{}`},
		{`{"conversationId":"../x","hookEventName":"PreToolUse"}`, `{"decision":"allow"}`},
		{`not json`, `{}`},
	} {
		var out, errb bytes.Buffer
		RunAntigravity(context.Background(), nil, strings.NewReader(c.in), &out, &errb, Options{})
		if strings.TrimSpace(out.String()) != c.want {
			t.Errorf("%s: %q", c.in, out.String())
		}
	}
}

// TestAntigravityTranscript checks reading prompts and replies from
// transcripts: a reply is the last model text since the last step the
// model didn't write, and a turn without text has none.
func TestAntigravityTranscript(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	steps := []string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"<USER_REQUEST>\nhi\n</USER_REQUEST>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","content":"first"}`,
		`{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","tool_calls":["write_file"]}`,
		`{"step_index":3,"source":"MODEL","type":"GENERIC","content":"Created file."}`,
		`{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","content":"done"}`,
		`{"step_index":5,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"task done"}`,
		`not json`,
	}
	write := func(n int) {
		if err := os.WriteFile(path, []byte(strings.Join(steps[:n], "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		n     int
		reply string
	}{{1, ""}, {2, "first"}, {4, "first"}, {5, "done"}, {6, ""}, {7, ""}} {
		write(c.n)
		if got, err := AntigravityReply(path); err != nil || got != c.reply {
			t.Errorf("%d steps: reply %q, %v", c.n, got, err)
		}
	}
	for step, want := range map[int]bool{0: true, 1: false, 5: false, 9: false} {
		if got, err := AntigravityUserInputAt(path, step); err != nil || got != want {
			t.Errorf("step %d: %v, %v", step, got, err)
		}
	}
	if _, err := AntigravityReply(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("a missing transcript read")
	}
	var warned bytes.Buffer
	in := &AntigravityInput{ConversationID: "c1", HookEventName: PreInvocation, InitialNumSteps: 1,
		TranscriptPath: filepath.Join(t.TempDir(), "missing")}
	if ev := AntigravityEvent(in, func(f string, a ...any) { io.WriteString(&warned, f) }); ev != nil || warned.Len() == 0 {
		t.Errorf("an unreadable transcript: %+v, warned %q", ev, warned.String())
	}
}
