package hooks

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/proc"
	"github.com/fantashley/pair-tree/internal/store"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata/golden")

// testAgent is the agent the contract tests' events name.
const testAgent = "pi"

// event runs one contract event through `hook event` (RunEvent) and
// returns its result and stderr. Fields it doesn't give default to the
// contract's version, testAgent and the project's folder.
func (e *env) event(fields map[string]any) (Result, string) {
	e.t.Helper()
	for k, v := range map[string]any{"v": ContractVersion, "agent": testAgent, "cwd": e.repo.Dir} {
		if _, ok := fields[k]; !ok {
			fields[k] = v
		}
	}
	data, err := json.Marshal(fields)
	if err != nil {
		e.t.Fatal(err)
	}
	var out, errb bytes.Buffer
	agent := e.agent
	if code := RunEvent(context.Background(), e.eng, bytes.NewReader(data), &out, &errb, Options{
		FindAgent: func() *proc.Process { return agent }, LockWait: e.lockWait,
	}); code != 0 {
		e.t.Fatalf("event %v exited %d", fields, code)
	}
	var res Result
	dec := json.NewDecoder(&out)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&res); err != nil {
		e.t.Fatalf("result %q: %v", out.String(), err)
	}
	if dec.More() {
		e.t.Fatalf("more than one result: %q", out.String())
	}
	return res, errb.String()
}

// mustEvent runs an event that must say nothing and warn of nothing.
func (e *env) mustEvent(fields map[string]any) {
	e.t.Helper()
	if res, errs := e.event(fields); !res.Empty() || errs != "" {
		e.t.Fatalf("%v: %+v %q", fields["event"], res, errs)
	}
}

// fixture reads testdata/<agent>/<name>.jsonl, with its folder written
// as @CWD@. A line {"@write": PATH, "content": TEXT} writes a file of
// the project between events.
func fixture(t *testing.T, agent, name, cwd string) []map[string]any {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", agent, name+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []map[string]any
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal([]byte(strings.ReplaceAll(sc.Text(), "@CWD@", cwd)), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// replayEvents feeds a fixture's contract events through `hook event`,
// writing its files between them; each event must say nothing. after,
// if set, is called after each line.
func (e *env) replayEvents(name string, after func(i int, line map[string]any)) {
	e.t.Helper()
	for i, line := range fixture(e.t, "event", name, e.repo.Dir) {
		if p, ok := line["@write"].(string); ok {
			e.repo.Write(p, line["content"].(string), 0o644)
		} else if res, errs := e.event(line); !res.Empty() || errs != "" {
			e.t.Fatalf("%s line %d (%s): %+v %q", name, i+1, line["event"], res, errs)
		}
		if after != nil {
			after(i, line)
		}
	}
}

func (e *env) contractSession(id string) *engine.Session {
	e.t.Helper()
	s, err := e.eng.Session(testAgent, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func piAuthor(model string) engine.Author {
	return engine.Author{Kind: engine.AuthorAgent, Name: testAgent, Model: model}
}

// promptSeq returns the seq of the user message with the text.
func promptSeq(t *testing.T, e *env, thread, text string) int64 {
	t.Helper()
	for _, ev := range e.events(thread) {
		if ev.Role == engine.RoleUser && ev.Text == text {
			return ev.Seq
		}
	}
	t.Fatalf("no prompt %q", text)
	return 0
}

// TestEventTurn replays a turn through the contract: the prompt, two
// tools whose edits name their models, a reply, and the session's end.
func TestEventTurn(t *testing.T) {
	e := newEnv(t)
	e.replayEvents("turn", func(i int, line map[string]any) {
		if line["event"] == EventToolStart && line["call"] == "c2" {
			s := e.contractSession("s-turn")
			if s.Model != "model-b" || s.Lease == nil || s.Lease.PID != proc1.PID {
				t.Fatalf("session %+v", s)
			}
		}
	})
	thread := e.owner()
	p1 := promptSeq(t, e, thread, "Write two files")
	for path, want := range map[string]string{"one.txt": "model-a", "two.txt": "model-b"} {
		eds := e.edits()[path]
		if len(eds) != 1 || eds[0].Author != piAuthor(want) || eds[0].Event == nil || *eds[0].Event != p1 {
			t.Fatalf("%s: %+v", path, eds)
		}
	}
	evs := e.events(thread)
	last := evs[len(evs)-1]
	if last.Role != engine.RoleAgent || last.Author != testAgent || last.Model != "model-b" || last.Text != "Wrote one.txt and two.txt." ||
		last.Heads[e.wt] == 0 {
		t.Fatalf("reply %+v", last)
	}
	if th, _ := e.eng.Thread(thread); th.Title != "Write two files" {
		t.Fatalf("title %q", th.Title)
	}
	turn := e.turn(thread)
	if turn.Open != nil || len(turn.Windows) != 0 {
		t.Fatalf("turn %+v", turn)
	}
	if s := e.contractSession("s-turn"); s.Lease != nil {
		t.Fatalf("lease after session.end: %+v", s.Lease)
	}
}

// TestEventLateTurnEnd: turn A's end arriving after prompt B opened turn
// B only records A's reply; B's window and turn stay open, and B's edit
// is credited to B.
func TestEventLateTurnEnd(t *testing.T) {
	e := newEnv(t)
	e.replayEvents("late-turn-end", func(i int, line map[string]any) {
		if line["event"] == EventTurnEnd && line["turn"] == "pa" {
			turn := e.turn(e.owner())
			if turn.Open == nil || turn.Open.PromptID != "pb" {
				t.Fatalf("the late turn.end closed turn B: %+v", turn.Open)
			}
			if _, ok := turn.Windows["cb"]; !ok || len(turn.Windows) != 1 {
				t.Fatalf("windows %+v", turn.Windows)
			}
		}
	})
	thread := e.owner()
	if a := e.author("a.out"); a != unknownAuthor {
		t.Fatalf("a.out: %+v (turn A's window was abandoned by prompt B)", a)
	}
	pb := promptSeq(t, e, thread, "Second, while the first runs")
	if a := e.author("b.out"); a != piAuthor("") || lastEvent(t, e, "b.out") != pb {
		t.Fatalf("b.out: %+v", e.edits()["b.out"])
	}
	var replies []string
	for _, ev := range e.events(thread) {
		if ev.Role == engine.RoleAgent {
			replies = append(replies, ev.Text)
		}
	}
	if strings.Join(replies, "|") != "First done.|Second done." {
		t.Fatalf("replies %q", replies)
	}
	if turn := e.turn(thread); turn.Open != nil || len(turn.Windows) != 0 {
		t.Fatalf("turn %+v", turn)
	}
}

// TestEventAborted: an interrupt without stopped changes nothing; with
// it, the turn's windows are captured and the turn closed.
func TestEventAborted(t *testing.T) {
	e := newEnv(t)
	e.replayEvents("aborted", func(i int, line map[string]any) {
		if line["event"] == EventTurnAborted && line["stopped"] == nil {
			if turn := e.turn(e.owner()); turn.Open == nil || len(turn.Windows) != 1 {
				t.Fatalf("an interrupt without stopped changed the turn: %+v", turn)
			}
		}
	})
	if a := e.author("partial.txt"); a != unknownAuthor {
		t.Fatalf("partial.txt: %+v", a)
	}
	thread := e.owner()
	if turn := e.turn(thread); turn.Open != nil || len(turn.Windows) != 0 {
		t.Fatalf("turn %+v", turn)
	}
	evs := e.events(thread)
	if last := evs[len(evs)-1]; last.Role != engine.RoleSystem || !strings.Contains(last.Text, "abandoned tool window") {
		t.Fatalf("last event %+v", last)
	}
}

func (e *env) bindContract(session string) string {
	e.t.Helper()
	e.repo.Git("config", "user.name", "Test Author")
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": session, "source": "startup"})
	return e.owner()
}

// TestEventToolOutcomes: a skipped tool closes its window without a
// sync; a failed one syncs as the agent; unknown leaves the window to be
// abandoned.
func TestEventToolOutcomes(t *testing.T) {
	e := newEnv(t)
	thread := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "edit"})
	e.repo.Write("skipped.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "edit", "outcome": OutcomeSkipped})
	if len(e.turn(thread).Windows) != 0 || len(e.edits()["skipped.txt"]) != 0 {
		t.Fatalf("skipped: windows %+v, edits %+v", e.turn(thread).Windows, e.edits()["skipped.txt"])
	}
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c2", "tool": "edit"})
	// skipped.txt is the person's: the sync before c2's window took it.
	if a := e.author("skipped.txt"); a != personAuthor {
		t.Fatalf("skipped.txt: %+v", a)
	}
	e.repo.Write("failed.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c2", "tool": "edit", "outcome": OutcomeFailed})
	if a := e.author("failed.txt"); a != piAuthor("") {
		t.Fatalf("failed.txt: %+v", a)
	}
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c3", "tool": "edit"})
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c3", "tool": "edit", "outcome": OutcomeUnknown})
	if _, ok := e.turn(thread).Windows["c3"]; !ok {
		t.Fatal("an unknown outcome closed the window")
	}
}

// TestEventHumanTool: the person's tool opens a window that makes no
// sync the agent's, unless an agent's window is open too.
func TestEventHumanTool(t *testing.T) {
	e := newEnv(t)
	thread := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go", "model": "m"})
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "h1", "tool": "bash", "actor": ActorHuman})
	w := e.turn(thread).Windows["h1"]
	if w.Actor != engine.ActorHuman || w.Model != "" {
		t.Fatalf("human window %+v", w)
	}
	e.repo.Write("mine.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "h1", "tool": "bash", "actor": ActorHuman, "outcome": OutcomeCompleted})
	if a := e.author("mine.txt"); a != personAuthor {
		t.Fatalf("mine.txt: %+v", a)
	}
	// A reply while only a human window is open syncs as the person.
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "h2", "tool": "bash", "actor": ActorHuman})
	e.repo.Write("during.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p2", "text": "again"})
	// The prompt abandoned h2 (its turn ended): the capture names no one.
	if a := e.author("during.txt"); a != unknownAuthor {
		t.Fatalf("during.txt: %+v", a)
	}
	// With an agent's window open, the person's tool's sync is the
	// agent's.
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "a1", "tool": "edit"})
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "h3", "tool": "bash", "actor": ActorHuman})
	e.repo.Write("both.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "h3", "tool": "bash", "actor": ActorHuman, "outcome": OutcomeCompleted})
	if a := e.author("both.txt"); a != piAuthor("m") {
		t.Fatalf("both.txt: %+v", a)
	}
}

// TestEventModels: a window keeps the model it opened with; a sync names
// a model only when every agent window open agrees; a window-less
// tool.end names its own.
func TestEventModels(t *testing.T) {
	e := newEnv(t)
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s1", "source": "startup", "model": "m1"})
	thread := e.owner()
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "edit"})
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c2", "tool": "edit", "model": "m2"})
	if ws := e.turn(thread).Windows; ws["c1"].Model != "m1" || ws["c2"].Model != "m2" {
		t.Fatalf("windows %+v", ws)
	}
	e.repo.Write("mixed.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "edit", "outcome": OutcomeCompleted})
	if a := e.author("mixed.txt"); a != piAuthor("") {
		t.Fatalf("mixed.txt: %+v", a)
	}
	e.repo.Write("m2.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c2", "tool": "edit", "outcome": OutcomeCompleted})
	if a := e.author("m2.txt"); a != piAuthor("m2") {
		t.Fatalf("m2.txt: %+v", a)
	}
	// No window open: a tool.end whose window is gone names the model
	// its window would have recorded (the session's, now m2).
	e.repo.Write("lone.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "gone", "tool": "edit", "outcome": OutcomeCompleted})
	if a := e.author("lone.txt"); a != piAuthor("m2") {
		t.Fatalf("lone.txt: %+v", a)
	}
	e.mustEvent(map[string]any{"event": EventTurnEnd, "session": "s1", "turn": "p1", "reply": "done", "model": "m3"})
	evs := e.events(thread)
	if last := evs[len(evs)-1]; last.Model != "m3" {
		t.Fatalf("reply %+v", last)
	}
	if s := e.contractSession("s1"); s.Model != "m3" {
		t.Fatalf("session model %q", s.Model)
	}
}

// TestEventSubagents: a subagent credited through its launching call's
// window, its background launch said at the tool's end, and its report
// named with its model.
func TestEventSubagents(t *testing.T) {
	e := newEnv(t)
	thread := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "text": "delegate"})
	p := promptSeq(t, e, thread, "delegate")
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "t1", "tool": "task", "launches_subagents": true})
	e.mustEvent(map[string]any{"event": EventSubagentStart, "session": "s1", "subagent": "sub1", "type": "helper",
		"launch_call": "t1", "model": "small"})
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "t1", "tool": "task", "outcome": OutcomeCompleted,
		"launched": map[string]any{"subagent": "sub1", "background": true}})
	e.mustEvent(map[string]any{"event": EventTurnEnd, "session": "s1", "reply": "launched"})
	sa, ok := e.turn(thread).Subagents["sub1"]
	if !ok || sa.Event != p || !sa.Background || sa.Model != "small" {
		t.Fatalf("subagent %+v", sa)
	}
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "subagent": "sub1", "call": "t2", "tool": "write"})
	e.repo.Write("sub.txt", "x\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "subagent": "sub1", "call": "t2", "tool": "write", "outcome": OutcomeCompleted})
	if a := e.author("sub.txt"); a != piAuthor("small") || lastEvent(t, e, "sub.txt") != p {
		t.Fatalf("sub.txt: %+v", e.edits()["sub.txt"])
	}
	e.mustEvent(map[string]any{"event": EventSubagentEnd, "session": "s1", "subagent": "sub1", "report": "SUB DONE"})
	reps := subagentReports(e, thread)
	if len(reps) != 1 || reps[0].Text != "SUB DONE" || reps[0].Model != "small" || reps[0].Turn != p {
		t.Fatalf("reports %+v", reps)
	}
	// A notification that doesn't open a turn: a system message, no turn.
	e.mustEvent(map[string]any{"event": EventNotification, "session": "s1", "text": "task sub1 done", "task": "sub1", "status": "completed"})
	evs := e.events(thread)
	last := evs[len(evs)-1]
	if last.Role != engine.RoleSystem || last.Author != testAgent || !strings.Contains(last.Text, "Its report is event") {
		t.Fatalf("notification %+v", last)
	}
	if e.turn(thread).Open != nil {
		t.Fatal("a notification without opens_turn opened a turn")
	}
	// Resumed, it stops with no report: its next notification is kept
	// whole, not collapsed onto the earlier report.
	e.mustEvent(map[string]any{"event": EventSubagentStart, "session": "s1", "subagent": "sub1", "type": "helper"})
	e.mustEvent(map[string]any{"event": EventSubagentEnd, "session": "s1", "subagent": "sub1"})
	e.mustEvent(map[string]any{"event": EventNotification, "session": "s1", "text": "task sub1 done again", "task": "sub1"})
	evs = e.events(thread)
	if last := evs[len(evs)-1]; last.Text != "task sub1 done again" {
		t.Fatalf("notification after an empty report %+v", last)
	}
}

// TestEventProcess: the event's pid names the lease's process before
// $PAIRTREE_AGENT_PID and the matcher; a pid that doesn't exist counts
// as none.
func TestEventProcess(t *testing.T) {
	e := newEnv(t)
	self, err := proc.Lookup(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	e.setAlive(self.Process, true)
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s1", "source": "startup", "pid": os.Getpid()})
	if l := e.contractSession("s1").Lease; l == nil || l.PID != self.PID || l.Start != self.Start {
		t.Fatalf("lease %+v", l)
	}
	// From another process (FindAgent's), its tools aren't recorded.
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "edit"})
	if len(e.turn(e.owner()).Windows) != 0 {
		t.Fatal("a hook from another process opened a window")
	}
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "edit", "pid": os.Getpid()})
	if len(e.turn(e.owner()).Windows) != 1 {
		t.Fatal("the lease's process opened no window")
	}
	e2 := newEnv(t)
	e2.mustEvent(map[string]any{"event": EventSessionStart, "session": "s1", "source": "startup", "pid": 1 << 30})
	if l := e2.contractSession("s1").Lease; l == nil || l.PID != 0 {
		t.Fatalf("lease for a missing pid %+v", l)
	}
}

// TestEventTakeover: for an agent without the any-replacement rule, a
// new session from the same process takes the lease over only after
// clear, compact or new.
func TestEventTakeover(t *testing.T) {
	e := newEnv(t)
	e.bindContract("s1")
	if res, _ := e.event(map[string]any{"event": EventSessionStart, "session": "s2", "source": "startup"}); !strings.Contains(res.Warning, "another live session (s1,") {
		t.Fatalf("startup: %+v", res)
	}
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s3", "source": "new"})
	if s := e.contractSession("s3"); s.Lease == nil || e.contractSession("s1").Lease != nil {
		t.Fatalf("new: s3 %+v", s)
	}
	// Without a process, no takeover even after clear.
	e2 := newEnv(t)
	e2.agent = nil
	e2.bindContract("s1")
	if res, _ := e2.event(map[string]any{"event": EventSessionStart, "session": "s2", "source": "clear"}); !strings.Contains(res.Warning, "another live session") {
		t.Fatalf("clear without a process: %+v", res)
	}
}

// TestEventDeny: a revoked session's tool is denied, with a warning;
// a session that starts after a revert gets the conversation as context.
func TestEventDeny(t *testing.T) {
	e := newEnv(t)
	thread := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "text": "hello"})
	to := promptEvent(e, thread, "hello")
	if _, err := e.eng.Revert(context.Background(), thread, engine.RevertOptions{To: &to}); err != nil {
		t.Fatal(err)
	}
	res, _ := e.event(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "edit"})
	if !strings.Contains(res.Deny, "was revoked") || res.Warning != res.Deny || res.Context != "" || !strings.Contains(res.Deny, "new pi session") {
		t.Fatalf("revoked: %+v", res)
	}
	res, _ = e.event(map[string]any{"event": EventSessionStart, "session": "s1", "source": "resume"})
	if !strings.Contains(res.Context, "revoked") || res.Deny != "" {
		t.Fatalf("revoked resume: %+v", res)
	}
	res, _ = e.event(map[string]any{"event": EventSessionStart, "session": "s2", "source": "startup"})
	if !strings.Contains(res.Context, "hello") || res.Deny != "" {
		t.Fatalf("after a revert: %+v", res)
	}
}

// TestEventBadInput: bad events record nothing, warn, and still print
// one result.
func TestEventBadInput(t *testing.T) {
	e := newEnv(t)
	for _, in := range []string{"", "{", `{"v":2,"event":"prompt","agent":"pi","session":"s1"}`,
		`{"v":1,"event":"nope","agent":"pi","session":"s1"}`, `{"v":1,"event":"prompt","agent":"Pi","session":"s1"}`,
		`{"v":1,"event":"prompt","agent":"pi","session":"../x"}`, `{"v":1,"event":"prompt","agent":"pi","session":"s1","cwd":"rel"}`,
		`{"v":1,"event":"tool.end","agent":"pi","session":"s1","call":"c"}`} {
		var out, errb bytes.Buffer
		if code := RunEvent(context.Background(), e.eng, strings.NewReader(in), &out, &errb, Options{}); code != 0 {
			t.Fatalf("%q: exit %d", in, code)
		}
		var res Result
		if err := json.Unmarshal(out.Bytes(), &res); err != nil || !strings.Contains(errb.String(), "warning") {
			t.Fatalf("%q: %q %q", in, out.String(), errb.String())
		}
		if strings.Contains(in, `"v":2`) && !strings.Contains(res.Warning, "version 2") {
			t.Fatalf("version: %+v", res)
		}
	}
	if ss, _ := e.eng.Sessions(); len(ss) != 0 {
		t.Fatalf("sessions %+v", ss)
	}
}

// TestRecordPayloads: $PAIRTREE_HOOK_RECORD gets each payload, one line
// each.
func TestRecordPayloads(t *testing.T) {
	e := newEnv(t)
	file := filepath.Join(t.TempDir(), "rec.jsonl")
	t.Setenv(RecordEnv, file)
	e.start("s1")
	e.prompt("s1", "two\nlines")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("recorded %q", data)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &m); err != nil || m["prompt"] != "two\nlines" {
		t.Fatalf("line %q: %v", lines[1], err)
	}
}

// TestClaudeCodeTranslation checks the claude-code adapter's translation
// of the recorded Claude Code payloads into contract events against
// testdata/golden (go test -update rewrites them).
func TestClaudeCodeTranslation(t *testing.T) {
	for _, name := range []string{"background-command", "subagent-background", "subagent-nested", "handback-handwritten", "handback", "handback-claude", "handback-resumed"} {
		t.Run(name, func(t *testing.T) {
			var b bytes.Buffer
			// An absolute folder, so tools' paths resolve as they would.
			for _, in := range payloads(t, name+".jsonl", "/@CWD@") {
				data, _ := json.Marshal(in)
				var input Input
				if err := json.Unmarshal(data, &input); err != nil {
					t.Fatal(err)
				}
				ev := ClaudeCodeEvent(&input)
				if ev == nil {
					b.WriteString("null\n")
					continue
				}
				if err := ev.Validate(); err != nil {
					t.Fatalf("%s: %v", input.HookEventName, err)
				}
				out, _ := json.Marshal(ev)
				b.Write(bytes.ReplaceAll(out, []byte("/@CWD@"), []byte("@CWD@")))
				b.WriteByte('\n')
			}
			golden := filepath.Join("testdata", "golden", "claude-code", name+".jsonl")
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

// TestParseConcatenatedNotifications: two blocks are no notification,
// even after a first block's multiline result; a closing tag quoted in a
// result alone is still one.
func TestParseConcatenatedNotifications(t *testing.T) {
	block := "<task-notification>\n<task-id>a1</task-id>\n<status>completed</status>\n<result>line one\nline two</result>\n</task-notification>"
	for _, sep := range []string{"\n", "", "  \n\n"} {
		if ParseTaskNotification(block+sep+strings.Replace(block, "a1", "b2", 1)) != nil {
			t.Fatalf("two blocks separated by %q parsed as one", sep)
		}
	}
	quoted := strings.Replace(block, "line two", "line two\n</task-notification>\nquoted", 1)
	if n := ParseTaskNotification(quoted); n == nil || n.TaskID != "a1" {
		t.Fatalf("quoted closing tag: %+v", n)
	}
}

// TestSchema: the schema is JSON and names every event.
func TestSchema(t *testing.T) {
	var doc struct {
		Defs struct {
			Event struct {
				Properties map[string]struct {
					Enum []string `json:"enum"`
				} `json:"properties"`
			} `json:"event"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal([]byte(Schema), &doc); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, n := range doc.Defs.Event.Properties["event"].Enum {
		got[n] = true
	}
	for n := range events {
		if !got[n] {
			t.Errorf("schema lacks %s", n)
		}
	}
	for _, f := range []string{"v", "agent", "session", "cwd", "pid", "turn", "subagent", "model", "call", "outcome", "actor", "launched", "running_subagents", "continues"} {
		if _, ok := doc.Defs.Event.Properties[f]; !ok {
			t.Errorf("schema lacks %s", f)
		}
	}
}

// TestEventNestedLaunchCredit: a child that names only its launching
// call is credited to the turn the launching tool's work belongs to: a
// background subagent's tool, to the turn that launched that subagent,
// whatever turn is open, or none is. A duplicate stop keeps the report
// note; a subagent without a model falls back to the session's.
func TestEventNestedLaunchCredit(t *testing.T) {
	for _, openB := range []bool{true, false} {
		e := newEnv(t)
		thread := e.bindContract("s1")
		e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s1", "source": "resume", "model": "big"})
		e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "text": "A"})
		a := promptSeq(t, e, thread, "A")
		e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "t1", "tool": "task", "launches_subagents": true})
		e.mustEvent(map[string]any{"event": EventSubagentStart, "session": "s1", "subagent": "sub1", "launch_call": "t1", "background": true})
		e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "t1", "tool": "task", "outcome": OutcomeCompleted})
		e.mustEvent(map[string]any{"event": EventTurnEnd, "session": "s1", "reply": "launched"})
		if openB {
			e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "text": "B"})
		}
		e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "subagent": "sub1", "call": "t3", "tool": "task", "launches_subagents": true})
		if w := e.turn(thread).Windows["t3"]; w.Turn != a || w.Model != "big" {
			t.Fatalf("open B %v: window %+v", openB, w)
		}
		e.mustEvent(map[string]any{"event": EventSubagentStart, "session": "s1", "subagent": "sub2", "launch_call": "t3"})
		if sa := e.turn(thread).Subagents["sub2"]; sa.Event != a {
			t.Fatalf("open B %v: sub2 credited to %d, want %d", openB, sa.Event, a)
		}
		e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "subagent": "sub1", "call": "t3", "tool": "task", "outcome": OutcomeCompleted})
		// A stop seen twice with the same report: one report, and the
		// notification still points at it.
		e.mustEvent(map[string]any{"event": EventSubagentEnd, "session": "s1", "subagent": "sub1", "report": "R"})
		e.mustEvent(map[string]any{"event": EventSubagentEnd, "session": "s1", "subagent": "sub1", "report": "R"})
		if reps := subagentReports(e, thread); len(reps) != 1 {
			t.Fatalf("reports %+v", reps)
		}
		e.mustEvent(map[string]any{"event": EventNotification, "session": "s1", "text": "done", "task": "sub1"})
		evs := e.events(thread)
		if last := evs[len(evs)-1]; !strings.Contains(last.Text, "Its report is event") {
			t.Fatalf("notification after a duplicate stop %+v", last)
		}
	}
}

// TestEventTakeoverOtherAgent: a session of another agent is never
// taken over, even from a process neither can be told from.
func TestEventTakeoverOtherAgent(t *testing.T) {
	e := newEnv(t)
	e.agent = nil
	e.bindContract("p1")
	out, _ := e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "c1", "source": "clear"})
	if out == nil || !strings.Contains(out.SystemMessage, "another live session (p1,") {
		t.Fatalf("SessionStart: %+v", out)
	}
	if l := e.contractSession("p1").Lease; l == nil {
		t.Fatal("pi's lease was taken")
	}
}

// TestEventNestedForegroundOutlivesTurn: a foreground subagent a
// background one launched (credited through the launching call, with no
// prompt ID) keeps its tool window when a later turn ends; a resumed
// run's report is recorded even when it repeats the last one; a late
// turn end's model doesn't relabel the session.
func TestEventNestedForegroundOutlivesTurn(t *testing.T) {
	for _, bgTurn := range []string{"", "pa"} {
		e := newEnv(t)
		thread := e.bindContract("s1")
		e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "pa", "text": "A"})
		e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "t1", "tool": "task", "launches_subagents": true})
		e.mustEvent(map[string]any{"event": EventSubagentStart, "session": "s1", "subagent": "bg", "launch_call": "t1", "background": true, "turn": bgTurn})
		e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "t1", "tool": "task", "outcome": OutcomeCompleted})
		e.mustEvent(map[string]any{"event": EventTurnEnd, "session": "s1", "turn": "pa", "reply": "launched", "model": "a"})
		e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "subagent": "bg", "call": "t2", "tool": "task", "launches_subagents": true})
		e.mustEvent(map[string]any{"event": EventSubagentStart, "session": "s1", "subagent": "fg", "launch_call": "t2"})
		e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "subagent": "fg", "call": "t3", "tool": "write"})
		e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "pb", "text": "B", "model": "b"})
		e.mustEvent(map[string]any{"event": EventTurnEnd, "session": "s1", "turn": "pa", "reply": "late", "model": "a"})
		if m := e.contractSession("s1").Model; m != "b" {
			t.Fatalf("a late turn.end set the session's model to %q", m)
		}
		e.mustEvent(map[string]any{"event": EventTurnEnd, "session": "s1", "turn": "pb", "reply": "B done"})
		if ws := e.turn(thread).Windows; len(ws) != 2 {
			t.Fatalf("bg turn %q: the nested subagent's windows were abandoned: %+v", bgTurn, ws)
		}
		// bg reports, is resumed, and reports the same text again.
		e.mustEvent(map[string]any{"event": EventSubagentEnd, "session": "s1", "subagent": "bg", "report": "DONE"})
		e.mustEvent(map[string]any{"event": EventSubagentStart, "session": "s1", "subagent": "bg"})
		e.mustEvent(map[string]any{"event": EventSubagentEnd, "session": "s1", "subagent": "bg", "report": "DONE"})
		if reps := subagentReports(e, thread); len(reps) != 2 {
			t.Fatalf("reports %+v", reps)
		}
	}
}

// TestEventBackground: a tool a turn.end with running leaves in the
// background is credited to its own turn: what the next prompt finds,
// and what a turn.end finds; a tool.end of another turn's tool while it
// runs credits no turn; a late turn.end without running naming its
// turn, already closed, settles it.
func TestEventBackground(t *testing.T) {
	e := newEnv(t)
	e.replayEvents("background", func(i int, line map[string]any) {
		if line["event"] == EventTurnEnd && line["running"] == true {
			turn := e.turn(e.owner())
			if w, ok := turn.Windows["ca"]; turn.Open != nil || !ok || !w.Background || len(turn.Windows) != 1 {
				t.Fatalf("line %d: turn %+v", i+1, turn)
			}
		}
	})
	thread := e.owner()
	pa, pb := promptSeq(t, e, thread, "First"), promptSeq(t, e, thread, "Second")
	for p, want := range map[string]int64{"bg1.out": pa, "mixed.out": 0, "bg2.out": pa, "bg3.out": pa} {
		if a := e.author(p); a != piAuthor("") {
			t.Errorf("%s: %+v", p, a)
		}
		if got := lastEvent(t, e, p); got != want {
			t.Errorf("%s credited to #%d, want #%d (pa #%d, pb #%d)", p, got, want, pa, pb)
		}
	}
	if turn := e.turn(thread); turn.Open != nil || len(turn.Windows) != 0 {
		t.Fatalf("turn %+v", turn)
	}
}

// TestEventBackgroundLeaseEnded: a background window of a lease that
// ended isn't credited to its turn by the resumed session's idle
// turn.end: it is captured as abandoned, what it finds unknown.
func TestEventBackgroundLeaseEnded(t *testing.T) {
	e := newEnv(t)
	e.bindContract("s-bg")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s-bg", "turn": "pa", "text": "First"})
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s-bg", "turn": "pa", "call": "ca", "tool": "bash"})
	e.mustEvent(map[string]any{"event": EventTurnEnd, "session": "s-bg", "turn": "pa", "reply": "Started.", "running": true})
	e.repo.Write("late.out", "late\n", 0o644)
	// The process exits; the conversation resumes in another one, whose
	// first hook is an idle turn.end.
	e.setAlive(proc1, false)
	p := proc2
	e.agent = &p
	e.event(map[string]any{"event": EventTurnEnd, "session": "s-bg"})
	if a := e.author("late.out"); a != unknownAuthor {
		t.Fatalf("late.out: %+v", e.edits()["late.out"])
	}
	if turn := e.turn(e.owner()); len(turn.Windows) != 0 {
		t.Fatalf("turn %+v", turn)
	}
}

// TestEventBackgroundMixed: what windows of different turns may have
// written is credited to no turn: a background tool's end while the
// next turn's tool is open, and background tools of two turns closed
// together at the idle turn.end of the second.
func TestEventBackgroundMixed(t *testing.T) {
	e := newEnv(t)
	thread := e.bindContract("s-mix")
	ev := func(fields map[string]any) {
		t.Helper()
		fields["session"] = "s-mix"
		e.mustEvent(fields)
	}
	ev(map[string]any{"event": EventPrompt, "turn": "pa", "text": "First"})
	ev(map[string]any{"event": EventToolStart, "turn": "pa", "call": "ca", "tool": "bash"})
	ev(map[string]any{"event": EventTurnEnd, "turn": "pa", "reply": "A runs.", "running": true})
	ev(map[string]any{"event": EventPrompt, "turn": "pb", "text": "Second"})
	ev(map[string]any{"event": EventToolStart, "turn": "pb", "call": "cb", "tool": "write"})
	e.repo.Write("x.out", "x\n", 0o644)
	ev(map[string]any{"event": EventToolEnd, "turn": "pb", "call": "ca", "tool": "bash", "outcome": "completed"})
	ev(map[string]any{"event": EventToolEnd, "turn": "pb", "call": "cb", "tool": "write", "outcome": "completed"})
	ev(map[string]any{"event": EventToolStart, "turn": "pb", "call": "cc", "tool": "bash"})
	ev(map[string]any{"event": EventTurnEnd, "turn": "pb", "reply": "B runs.", "running": true})
	ev(map[string]any{"event": EventPrompt, "turn": "pc", "text": "Third"})
	ev(map[string]any{"event": EventToolStart, "turn": "pc", "call": "cd", "tool": "bash"})
	ev(map[string]any{"event": EventToolEnd, "turn": "pc", "call": "cd", "tool": "bash", "outcome": "completed", "running": true})
	e.repo.Write("y.out", "y\n", 0o644)
	ev(map[string]any{"event": EventTurnEnd, "turn": "pc", "reply": "All done."})
	// pc's end settles pc's tool only; pb's late end settles pb's.
	if turn := e.turn(thread); len(turn.Windows) != 1 || !turn.Windows["cc"].Background {
		t.Fatalf("turn %+v", turn)
	}
	ev(map[string]any{"event": EventTurnEnd, "turn": "pb"})
	for _, p := range []string{"x.out", "y.out"} {
		if a := e.author(p); a != piAuthor("") {
			t.Errorf("%s: %+v", p, a)
		}
		if got := lastEvent(t, e, p); got != 0 {
			t.Errorf("%s credited to #%d, want none", p, got)
		}
	}
	if turn := e.turn(thread); turn.Open != nil || len(turn.Windows) != 0 {
		t.Fatalf("turn %+v", turn)
	}
}

// TestEventBackgroundOnlyAgent: only the agent's own tool runs on in
// the background: the person's tool.end with running closes its window,
// and an interrupt that leaves tools running doesn't mark a background
// window interrupted.
func TestEventBackgroundOnlyAgent(t *testing.T) {
	e := newEnv(t)
	thread := e.bindContract("s-only")
	ev := func(fields map[string]any) {
		t.Helper()
		fields["session"] = "s-only"
		e.mustEvent(fields)
	}
	ev(map[string]any{"event": EventPrompt, "turn": "pa", "text": "First"})
	ev(map[string]any{"event": EventToolStart, "turn": "pa", "call": "h1", "tool": "bash", "actor": "human"})
	ev(map[string]any{"event": EventToolEnd, "turn": "pa", "call": "h1", "tool": "bash", "actor": "human", "outcome": "completed", "running": true})
	if turn := e.turn(thread); len(turn.Windows) != 0 {
		t.Fatalf("the person's tool stayed open: %+v", turn.Windows)
	}
	ev(map[string]any{"event": EventToolStart, "turn": "pa", "call": "ca", "tool": "bash"})
	ev(map[string]any{"event": EventTurnEnd, "turn": "pa", "reply": "A runs.", "running": true})
	ev(map[string]any{"event": EventPrompt, "turn": "pb", "text": "Second"})
	ev(map[string]any{"event": EventTurnAborted, "turn": "pb", "running": true})
	if w := e.turn(thread).Windows["ca"]; !w.Background || w.Interrupted {
		t.Fatalf("window %+v", w)
	}
}

// TestEventBackgroundLateOtherTurn: a late idle turn.end of an earlier
// turn doesn't settle a later turn's background tool.
func TestEventBackgroundLateOtherTurn(t *testing.T) {
	e := newEnv(t)
	thread := e.bindContract("s-late")
	ev := func(fields map[string]any) {
		t.Helper()
		fields["session"] = "s-late"
		e.mustEvent(fields)
	}
	ev(map[string]any{"event": EventPrompt, "turn": "pa", "text": "First"})
	ev(map[string]any{"event": EventTurnEnd, "turn": "pa", "reply": "A done."})
	ev(map[string]any{"event": EventPrompt, "turn": "pb", "text": "Second"})
	ev(map[string]any{"event": EventToolStart, "turn": "pb", "call": "cb", "tool": "bash"})
	ev(map[string]any{"event": EventTurnEnd, "turn": "pb", "reply": "B runs.", "running": true})
	ev(map[string]any{"event": EventTurnEnd, "turn": "pa"})
	if w, ok := e.turn(thread).Windows["cb"]; !ok || !w.Background {
		t.Fatalf("pa's late end closed pb's background tool: %+v", e.turn(thread))
	}
	e.repo.Write("b.out", "b\n", 0o644)
	ev(map[string]any{"event": EventToolEnd, "call": "cb", "tool": "bash", "outcome": "completed"})
	if got, want := lastEvent(t, e, "b.out"), promptSeq(t, e, thread, "Second"); got != want {
		t.Fatalf("b.out credited to #%d, want #%d", got, want)
	}
}

// TestEventPullPending: while an interrupted remote pull's journal
// exists nothing can be recorded, so a tool is denied and other events
// warn.
func TestEventPullPending(t *testing.T) {
	e := newEnv(t)
	e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	if err := os.WriteFile(e.eng.Store().PullPendingPath(), []byte(`{"remote":"shared"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	res, _ := e.event(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "edit"})
	if !strings.Contains(res.Deny, "pair-tree remote pull") {
		t.Fatalf("tool.start: %+v", res)
	}
	res, _ = e.event(map[string]any{"event": EventTurnEnd, "session": "s1", "turn": "p1", "text": "done"})
	if !strings.Contains(res.Warning, "pair-tree remote pull") || res.Deny != "" {
		t.Fatalf("turn.end: %+v", res)
	}
	// A session whose start met the journal isn't bound: its tools in
	// the checkout are denied too.
	res, _ = e.event(map[string]any{"event": EventSessionStart, "session": "s2", "source": "startup"})
	if res.Deny != "" {
		t.Fatalf("session.start: %+v", res)
	}
	res, _ = e.event(map[string]any{"event": EventToolStart, "session": "s2", "call": "c3", "tool": "edit"})
	if !strings.Contains(res.Deny, "pair-tree remote pull") {
		t.Fatalf("an unbound session's tool.start: %+v", res)
	}
	// Outside any checkout, naming a file in one: denied too.
	outside := t.TempDir()
	res, _ = e.event(map[string]any{"event": EventToolStart, "session": "s2", "call": "c4", "tool": "write",
		"cwd": outside, "paths": []string{e.repo.Path("new.txt")}, "scoped": true})
	if !strings.Contains(res.Deny, "pair-tree remote pull") {
		t.Fatalf("a tool.start naming a checkout's path: %+v", res)
	}
	res, _ = e.event(map[string]any{"event": EventToolStart, "session": "s2", "call": "c5", "tool": "bash", "cwd": outside})
	if res.Deny != "" {
		t.Fatalf("a tool.start outside any checkout: %+v", res)
	}
	os.Remove(e.eng.Store().PullPendingPath())
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c2", "tool": "edit"})
}

// TestEventJoinPending: while an interrupted project join's journal
// exists nothing can be recorded either.
func TestEventJoinPending(t *testing.T) {
	e := newEnv(t)
	e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	if err := os.WriteFile(e.eng.Store().JoinPendingPath(), []byte(`{"dropped":"proj_a","survivor":"proj_b"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	res, _ := e.event(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "edit"})
	if !strings.Contains(res.Deny, "pair-tree project join") {
		t.Fatalf("tool.start: %+v", res)
	}
	res, _ = e.event(map[string]any{"event": EventTurnEnd, "session": "s1", "turn": "p1", "text": "done"})
	if !strings.Contains(res.Warning, "pair-tree project join") || res.Deny != "" {
		t.Fatalf("turn.end: %+v", res)
	}
	os.Remove(e.eng.Store().JoinPendingPath())
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c2", "tool": "edit"})
}

// TestValidateRunningSubagents: running_subagents is turn.end's, and
// names subagents.
func TestValidateRunningSubagents(t *testing.T) {
	ids := func(s ...string) *[]string { return &s }
	for _, c := range []struct {
		event string
		ids   *[]string
		ok    bool
	}{
		{EventTurnEnd, nil, true},
		{EventTurnEnd, ids(), true},
		{EventTurnEnd, ids("a1", "a2"), true},
		{EventTurnEnd, ids("a1", ""), false},
		{EventTurnAborted, ids(), false},
		{EventSubagentEnd, ids("a1"), false},
	} {
		ev := Event{V: ContractVersion, Event: c.event, Agent: "pi", Session: "s1", Cwd: "/x", RunningSubagents: c.ids}
		if err := ev.Validate(); (err == nil) != c.ok {
			t.Errorf("%s %v: %v", c.event, c.ids, err)
		}
	}
}

// TestEventPullRunning: an unbound session's tool in a checkout, while a
// pull runs (holding the blob guard exclusive, its journal written),
// waits for it instead of being denied.
func TestEventPullRunning(t *testing.T) {
	e := newEnv(t)
	other, err := store.Open(e.eng.Store().Root())
	if err != nil {
		t.Fatal(err)
	}
	held, err := other.LockExclusive(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other.PullPendingPath(), []byte(`{"remote":"shared"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(300 * time.Millisecond)
		os.Remove(other.PullPendingPath())
		held.Release()
	}()
	res, _ := e.event(map[string]any{"event": EventToolStart, "session": "s2", "call": "c1", "tool": "edit"})
	<-done
	if res.Deny != "" {
		t.Fatalf("a tool.start while a pull runs: %+v", res)
	}
}

// TestEventJournalGuardTimeout: an unbound session's tool in a checkout,
// while the blob guard stays held past the hook's wait with a journal
// on disk, is denied: never let through on the timeout.
func TestEventJournalGuardTimeout(t *testing.T) {
	for _, c := range []struct {
		name, want string
		path       func(*store.Store) string
	}{
		{"pull", "pair-tree remote pull", (*store.Store).PullPendingPath},
		{"join", "pair-tree project join", (*store.Store).JoinPendingPath},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.lockWait = 200 * time.Millisecond
			other, err := store.Open(e.eng.Store().Root())
			if err != nil {
				t.Fatal(err)
			}
			held, err := other.LockExclusive(context.Background(), true)
			if err != nil {
				t.Fatal(err)
			}
			defer held.Release()
			if err := os.WriteFile(c.path(other), []byte(`{}`), 0o600); err != nil {
				t.Fatal(err)
			}
			res, _ := e.event(map[string]any{"event": EventToolStart, "session": "s2", "call": "c1", "tool": "edit"})
			if !strings.Contains(res.Deny, c.want) {
				t.Fatalf("a tool.start while the guard stays held: %+v", res)
			}
		})
	}
}
