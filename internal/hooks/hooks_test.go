package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/proc"
	"github.com/fantashley/pair-tree/internal/store"
)

// env is a project adopted as a checkout, as when dog-fooding, with
// fake agent processes.
type env struct {
	t    *testing.T
	eng  *engine.Engine
	repo *gittest.Repo
	wt   string
	co   string

	mu    sync.Mutex
	skew  time.Duration
	alive map[proc.Process]bool
	agent *proc.Process // what FindAgent returns
	// lockWait, if set, is the hooks' lock wait.
	lockWait time.Duration
}

var (
	proc1 = proc.Process{PID: 1001, Start: "100"}
	proc2 = proc.Process{PID: 1002, Start: "200"}
)

func newEnv(t *testing.T) *env {
	t.Helper()
	home := gittest.Setup(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Commit("one")
	s, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, eng: engine.New(s), repo: r, alive: map[proc.Process]bool{proc1: true, proc2: true}}
	p := proc1
	e.agent = &p
	e.eng.Now = func() time.Time {
		e.mu.Lock()
		defer e.mu.Unlock()
		return time.Now().Add(e.skew)
	}
	e.eng.ProcessAlive = func(p proc.Process) (bool, error) {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.alive[p], nil
	}
	ctx := context.Background()
	c, err := e.eng.CreateWorktree(ctx, engine.CreateOptions{Repo: r.Dir, FromWorkingCopy: true})
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.eng.Mount(ctx, engine.MountOptions{Worktree: c.Worktree.ID, Dir: r.Dir, Existing: true})
	if err != nil {
		t.Fatal(err)
	}
	e.wt, e.co = c.Worktree.ID, m.ID
	return e
}

func (e *env) setAlive(p proc.Process, alive bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.alive[p] = alive
}

func (e *env) advance(d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.skew += d
}

// hook runs a hook with the given input fields and returns its output
// (nil if it printed nothing) and stderr.
func (e *env) hook(fields map[string]any) (*Output, string) {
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
	code := Run(context.Background(), e.eng, bytes.NewReader(data), &out, &errb, Options{
		FindAgent: func() *proc.Process { return agent }, LockWait: e.lockWait,
	})
	if code != 0 {
		e.t.Fatalf("hook %v exited %d", fields, code)
	}
	if out.Len() == 0 {
		return nil, errb.String()
	}
	var o Output
	dec := json.NewDecoder(&out)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&o); err != nil {
		e.t.Fatalf("hook output %q: %v", out.String(), err)
	}
	return &o, errb.String()
}

func (e *env) start(session string) (*Output, string) {
	e.t.Helper()
	return e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": session, "source": "startup",
		"transcript_path": filepath.Join(e.t.TempDir(), session+".jsonl")})
}

func (e *env) prompt(session, text string) (*Output, string) {
	e.t.Helper()
	return e.hook(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": session, "prompt": text})
}

func (e *env) pre(session, id, tool string) (*Output, string) {
	e.t.Helper()
	return e.hook(map[string]any{"hook_event_name": PreToolUse, "session_id": session, "tool_use_id": id,
		"tool_name": tool, "tool_input": map[string]any{}})
}

func (e *env) post(session, id, tool string) (*Output, string) {
	e.t.Helper()
	return e.hook(map[string]any{"hook_event_name": PostToolUse, "session_id": session, "tool_use_id": id,
		"tool_name": tool, "tool_response": map[string]any{}})
}

func (e *env) stop(session, reply string) (*Output, string) {
	e.t.Helper()
	return e.hook(map[string]any{"hook_event_name": Stop, "session_id": session, "stop_hook_active": false,
		"last_assistant_message": reply})
}

func (e *env) session(id string) *engine.Session {
	e.t.Helper()
	s, err := e.eng.Session(Agent, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *env) owner() string {
	e.t.Helper()
	w, err := e.eng.Worktree(e.wt)
	if err != nil {
		e.t.Fatal(err)
	}
	return w.Owner
}

func (e *env) turn(thread string) *engine.Turn {
	e.t.Helper()
	t, err := e.eng.Turn(thread)
	if err != nil {
		e.t.Fatal(err)
	}
	return t
}

func (e *env) events(thread string) []engine.Event {
	e.t.Helper()
	evs, err := e.eng.Events(thread)
	if err != nil {
		e.t.Fatal(err)
	}
	return evs
}

// edits returns the worktree's edits, by path, latest last.
func (e *env) edits() map[string][]engine.Edit {
	e.t.Helper()
	log, err := e.eng.Store().WorktreeLog(e.wt, "edits.jsonl")
	if err != nil {
		e.t.Fatal(err)
	}
	batches, err := log.ReadAll()
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string][]engine.Edit{}
	for _, b := range batches {
		for _, raw := range b.Records {
			var ed engine.Edit
			if err := json.Unmarshal(raw, &ed); err != nil {
				e.t.Fatal(err)
			}
			out[ed.Path] = append(out[ed.Path], ed)
		}
	}
	return out
}

func (e *env) author(path string) engine.Author {
	e.t.Helper()
	eds := e.edits()[path]
	if len(eds) == 0 {
		e.t.Fatalf("no edit of %s", path)
	}
	return eds[len(eds)-1].Author
}

var (
	agentAuthor   = engine.Author{Kind: engine.AuthorAgent, Name: Agent}
	personAuthor  = engine.Author{Kind: engine.AuthorHuman, Name: "Test Author"}
	unknownAuthor = engine.Author{Kind: engine.AuthorUnknown}
)

func TestParallelToolCalls(t *testing.T) {
	e := newEnv(t)
	e.repo.Git("config", "user.name", "Test Author")
	if out, errs := e.start("s1"); out != nil || errs != "" {
		t.Fatalf("SessionStart: %+v %q", out, errs)
	}
	thread := e.owner()
	if thread == "" {
		t.Fatal("SessionStart didn't attach the worktree to a new thread")
	}
	s := e.session("s1")
	if s.Thread != thread || s.Epoch != 0 || s.Checkout != e.co || s.Lease == nil || s.Lease.PID != proc1.PID || s.Lease.Start != proc1.Start {
		t.Fatalf("session %+v", s)
	}

	e.repo.Write("before.txt", "the person's\n", 0o644)
	if out, errs := e.prompt("s1", "Add two files\nplease"); out != nil || errs != "" {
		t.Fatalf("UserPromptSubmit: %+v %q", out, errs)
	}
	if got := e.author("before.txt"); got != personAuthor {
		t.Fatalf("before.txt by %+v", got)
	}
	if th, _ := e.eng.Thread(thread); th.Title != "Add two files" {
		t.Fatalf("title %q", th.Title)
	}
	turn := e.turn(thread)
	if turn.Open == nil || turn.Open.Session != "s1" {
		t.Fatalf("turn %+v", turn)
	}

	// Two tools run in parallel.
	e.pre("s1", "toolu_a", "Write")
	e.pre("s1", "toolu_b", "Bash")
	if w := e.turn(thread).Windows; len(w) != 2 || w["toolu_a"].Tool != "Write" || w["toolu_b"].Session != "s1" ||
		w["toolu_a"].Limit != int64(engine.DefaultToolWindowLimit/time.Second) {
		t.Fatalf("windows %+v", w)
	}
	e.repo.Write("x.txt", "x\n", 0o644)
	// sync and watch don't capture while a window is open.
	if _, err := e.eng.Sync(context.Background(), e.repo.Dir, engine.SyncOptions{}); !errors.Is(err, engine.ErrToolRunning) {
		t.Fatalf("sync during a tool: %v", err)
	}
	st, err := e.eng.Status(context.Background(), e.repo.Dir)
	if err != nil || !st.ToolRunning() || len(st.Windows) != 2 || st.Turn == nil || len(st.Sessions) != 1 || st.Sessions[0].State != engine.LeaseLive {
		t.Fatalf("status %+v %v", st, err)
	}
	e.post("s1", "toolu_a", "Write")
	if got := e.author("x.txt"); got != agentAuthor {
		t.Fatalf("x.txt by %+v", got)
	}
	if w := e.turn(thread).Windows; len(w) != 1 {
		t.Fatalf("windows %+v", w)
	}
	e.repo.Write("y.txt", "y\n", 0o644)
	e.hook(map[string]any{"hook_event_name": PostToolUseFailure, "session_id": "s1", "tool_use_id": "toolu_b",
		"tool_name": "Bash", "error": "exit 1", "is_interrupt": false})
	if got := e.author("y.txt"); got != agentAuthor {
		t.Fatalf("y.txt by %+v", got)
	}
	if w := e.turn(thread).Windows; len(w) != 0 {
		t.Fatalf("windows %+v", w)
	}

	// The person edits while the agent thinks; the reply's sync records it.
	e.repo.Write("after.txt", "the person's again\n", 0o644)
	if out, errs := e.stop("s1", "Added x and y."); out != nil || errs != "" {
		t.Fatalf("Stop: %+v %q", out, errs)
	}
	if got := e.author("after.txt"); got != personAuthor {
		t.Fatalf("after.txt by %+v", got)
	}
	evs := e.events(thread)
	last := evs[len(evs)-1]
	if last.Role != engine.RoleAgent || last.Author != Agent || last.Text != "Added x and y." || last.Heads[e.wt] == 0 {
		t.Fatalf("last event %+v", last)
	}
	if _, err := os.Stat(filepath.Join(e.eng.Store().Root(), "threads", thread, engine.TurnFile)); !os.IsNotExist(err) {
		t.Fatalf("turn.json after the turn: %v", err)
	}
	// Edits name the turn they were made in: the prompt's event for the
	// turn's, none (0) for before.txt, synced before the turn opened.
	prompt := turn.Open.Prompt
	for path, want := range map[string]int64{"before.txt": 0, "x.txt": prompt, "y.txt": prompt, "after.txt": prompt} {
		eds := e.edits()[path]
		if ev := eds[len(eds)-1].Event; ev == nil || *ev != want || prompt == 0 {
			t.Errorf("%s: event %v, want %d", path, ev, want)
		}
	}
	if res, err := e.eng.Sync(context.Background(), e.repo.Dir, engine.SyncOptions{IfChanged: true}); err != nil || !res.UpToDate {
		t.Fatalf("sync after the turn: %+v %v", res, err)
	}

	// SessionEnd releases the lease and keeps the record.
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
	if s := e.session("s1"); s.Lease != nil || s.Thread != thread {
		t.Fatalf("after SessionEnd: %+v", s)
	}
}

func TestCancelledTool(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.prompt("s1", "go")
	e.pre("s1", "toolu_a", "Bash")
	e.repo.Write("z.txt", "z\n", 0o644)
	// The tool is cancelled: no PostToolUse. The turn ends.
	e.stop("s1", "Interrupted.")
	if got := e.author("z.txt"); got != unknownAuthor {
		t.Fatalf("z.txt by %+v", got)
	}
	evs := e.events(thread)
	var sys *engine.Event
	for i := range evs {
		if evs[i].Role == engine.RoleSystem {
			sys = &evs[i]
		}
	}
	if sys == nil || !strings.Contains(sys.Text, "toolu_a") || !strings.Contains(sys.Text, "unknown") || !strings.Contains(sys.Text, "the turn ended") {
		t.Fatalf("system event %+v", sys)
	}
	if last := evs[len(evs)-1]; last.Role != engine.RoleAgent || last.Seq != sys.Seq+1 {
		t.Fatalf("last event %+v", last)
	}
	if w := e.turn(thread).Windows; len(w) != 0 {
		t.Fatalf("windows %+v", w)
	}

	// A tool the auto mode classifier denies didn't run: its window
	// closes without a sync.
	e.pre("s1", "toolu_d", "Bash")
	e.repo.Write("denied.txt", "the person's\n", 0o644)
	e.hook(map[string]any{"hook_event_name": PermissionDenied, "session_id": "s1", "tool_use_id": "toolu_d",
		"tool_name": "Bash", "reason": "denied"})
	if w := e.turn(thread).Windows; len(w) != 0 || len(e.edits()["denied.txt"]) != 0 {
		t.Fatalf("windows %+v, edits %+v", w, e.edits()["denied.txt"])
	}

	// The next prompt also closes what the last turn left open.
	e.prompt("s1", "again")
	e.pre("s1", "toolu_b", "Bash")
	e.repo.Write("w.txt", "w\n", 0o644)
	e.prompt("s1", "never mind")
	if got := e.author("w.txt"); got != unknownAuthor {
		t.Fatalf("w.txt by %+v", got)
	}
	if turn := e.turn(thread); len(turn.Windows) != 0 || turn.Open == nil || turn.Open.Prompt != e.events(thread)[len(e.events(thread))-1].Seq {
		t.Fatalf("turn %+v", turn)
	}
}

func TestCrashedSession(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.prompt("s1", "go")
	e.pre("s1", "toolu_a", "Bash")
	e.repo.Write("c.txt", "c\n", 0o644)
	// The agent's process dies: its lease is stale and its window
	// abandoned, so a plain sync closes it.
	e.setAlive(proc1, false)
	st, err := e.eng.Status(context.Background(), e.repo.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.ToolRunning() || len(st.Windows) != 1 || st.Windows[0].Abandoned == "" || len(st.Released) != 1 {
		t.Fatalf("status %+v", st)
	}
	if s := e.session("s1"); s.Lease != nil {
		t.Fatalf("status didn't release the stale lease: %+v", s)
	}
	res, err := e.eng.Sync(context.Background(), e.repo.Dir, engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Abandoned == nil || len(res.Abandoned.Closed) != 1 || res.Abandoned.Author != unknownAuthor {
		t.Fatalf("sync %+v", res)
	}
	if got := e.author("c.txt"); got != unknownAuthor {
		t.Fatalf("c.txt by %+v", got)
	}
	if w := e.turn(thread).Windows; len(w) != 0 {
		t.Fatalf("windows %+v", w)
	}

	// A window open longer than the limit is abandoned too.
	e.setAlive(proc1, true)
	e.start("s1") // resumed: takes its lease again
	if s := e.session("s1"); s.Lease == nil {
		t.Fatalf("resume didn't take the lease: %+v", s)
	}
	e.pre("s1", "toolu_b", "Bash")
	e.repo.Write("d.txt", "d\n", 0o644)
	if _, err := e.eng.Sync(context.Background(), e.repo.Dir, engine.SyncOptions{}); !errors.Is(err, engine.ErrToolRunning) {
		t.Fatalf("sync: %v", err)
	}
	e.advance(engine.DefaultToolWindowLimit + time.Minute)
	if _, err := e.eng.Sync(context.Background(), e.repo.Dir, engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := e.author("d.txt"); got != unknownAuthor {
		t.Fatalf("d.txt by %+v", got)
	}

	// A fallback lease (no process found) goes stale after 12 hours
	// without a hook.
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
	e.agent = nil
	e.start("s2")
	if s := e.session("s2"); s.Thread != thread || s.Lease == nil || s.Lease.PID != 0 {
		t.Fatalf("session %+v", s)
	}
	// /clear in that process: the new session takes the lease over,
	// though neither process could be found.
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s3", "source": "clear"})
	if s := e.session("s3"); s.Thread != thread || s.Lease == nil {
		t.Fatalf("s3 %+v", s)
	}
	if s := e.session("s2"); s.Lease != nil {
		t.Fatalf("s2 %+v", s)
	}
	e.advance(engine.LeaseFallback + time.Minute)
	st, err = e.eng.Status(context.Background(), e.repo.Dir)
	if err != nil || len(st.Released) != 1 || st.Released[0] != "s3" {
		t.Fatalf("status %+v %v", st, err)
	}
}

func TestLeaseTakeoverAndSecondSession(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.prompt("s1", "first")
	// /clear in the same process: a new session ID takes the lease over.
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s2", "source": "clear"})
	if s := e.session("s2"); s.Thread != thread || s.Lease == nil || s.Lease.PID != proc1.PID {
		t.Fatalf("s2 %+v", s)
	}
	if s := e.session("s1"); s.Lease != nil || s.Thread != thread {
		t.Fatalf("s1 %+v", s)
	}
	if turn := e.turn(thread); turn.Open != nil {
		t.Fatalf("s1's turn is still open: %+v", turn)
	}
	// s1's hooks record nothing now, as no lease is free.
	n := len(e.events(thread))
	e.prompt("s1", "ignored")
	if len(e.events(thread)) != n {
		t.Fatal("a session without the lease recorded a prompt")
	}

	// Another live process: warn, and leave the session unbound.
	p := proc2
	e.agent = &p
	out, errs := e.start("s3")
	if out == nil || !strings.Contains(out.SystemMessage, "another live session (s2,") || !strings.Contains(errs, "s2") ||
		out.HookSpecificOutput != nil {
		t.Fatalf("SessionStart s3: %+v %q", out, errs)
	}
	if s := e.session("s3"); s.Thread != "" || s.Lease != nil || !strings.Contains(s.Unbound, "s2") {
		t.Fatalf("s3 %+v", s)
	}
	if out, _ := e.pre("s3", "toolu_x", "Bash"); out != nil {
		t.Fatalf("PreToolUse of an unbound session: %+v", out)
	}
	if w := e.turn(thread).Windows; len(w) != 0 {
		t.Fatalf("an unbound session opened a window: %+v", w)
	}

	// Once s2's process is gone, s3 binds when it starts again.
	e.setAlive(proc1, false)
	if out, _ := e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s3", "source": "resume"}); out != nil {
		t.Fatalf("SessionStart s3 again: %+v", out)
	}
	if s := e.session("s3"); s.Thread != thread || s.Lease == nil || s.Lease.PID != proc2.PID {
		t.Fatalf("s3 %+v", s)
	}
	if s := e.session("s2"); s.Lease != nil {
		t.Fatalf("s2's stale lease wasn't released: %+v", s)
	}
	ss, err := e.eng.ListSessions()
	if err != nil || len(ss) != 3 {
		t.Fatalf("sessions %+v %v", ss, err)
	}
	states := map[string]string{}
	for _, s := range ss {
		states[s.ID] = s.State
	}
	if states["s1"] != engine.LeaseReleased || states["s2"] != engine.LeaseReleased || states["s3"] != engine.LeaseLive {
		t.Fatalf("states %v", states)
	}
}

// setEpoch raises the thread's revert epoch, as issue 7's revert will.
func (e *env) setEpoch(thread string, epoch int64) {
	e.t.Helper()
	th, err := e.eng.Thread(thread)
	if err != nil {
		e.t.Fatal(err)
	}
	th.Epoch = epoch
	dir, err := e.eng.Store().ThreadDir(thread)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.eng.Store().WriteJSON(filepath.Join(dir, engine.ThreadFile), th); err != nil {
		e.t.Fatal(err)
	}
}

func checkDeny(t *testing.T, out *Output, want string) {
	t.Helper()
	if out == nil || out.HookSpecificOutput == nil {
		t.Fatalf("no denial: %+v", out)
	}
	o := out.HookSpecificOutput
	if o.HookEventName != PreToolUse || o.PermissionDecision != "deny" || !strings.Contains(o.PermissionDecisionReason, want) ||
		o.AdditionalContext != "" {
		t.Fatalf("denial %+v", o)
	}
}

func TestPreToolUseDenyFormat(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	dir, _ := e.eng.Store().ThreadDir(thread)
	if err := e.eng.Store().WriteJSON(filepath.Join(dir, engine.RevertFile), map[string]string{"op": "op_x"}); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{"hook_event_name": PreToolUse, "session_id": "s1", "tool_use_id": "toolu_a",
		"tool_name": "Bash", "cwd": e.repo.Dir})
	var out, errb bytes.Buffer
	Run(context.Background(), e.eng, bytes.NewReader(data), &out, &errb, Options{FindAgent: func() *proc.Process { return &proc1 }})
	// Exactly one JSON object, as Claude Code reads it.
	var raw map[string]any
	dec := json.NewDecoder(bytes.NewReader(out.Bytes()))
	if err := dec.Decode(&raw); err != nil {
		t.Fatalf("output %q: %v", out.String(), err)
	}
	if dec.More() {
		t.Fatalf("more than one JSON value: %q", out.String())
	}
	hso, _ := raw["hookSpecificOutput"].(map[string]any)
	if len(hso) != 3 || hso["hookEventName"] != "PreToolUse" || hso["permissionDecision"] != "deny" ||
		!strings.Contains(hso["permissionDecisionReason"].(string), "being reverted") {
		t.Fatalf("output %s", out.String())
	}
	if msg, _ := raw["systemMessage"].(string); !strings.Contains(msg, thread) || len(raw) != 2 {
		t.Fatalf("output %s", out.String())
	}
	if w := e.turn(thread).Windows; len(w) != 0 {
		t.Fatalf("a denied tool opened a window: %+v", w)
	}
}

func TestResumeAfterRevert(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.prompt("s1", "Write the parser")
	e.stop("s1", "Parser written.")
	evs := e.events(thread)
	to := evs[len(evs)-1].Seq
	if _, err := e.eng.Revert(context.Background(), thread, engine.RevertOptions{To: &to}); err != nil {
		t.Fatal(err)
	}
	n := len(e.events(thread))

	// The old session is revoked: tools denied, nothing recorded.
	out, _ := e.pre("s1", "toolu_a", "Edit")
	checkDeny(t, out, "start a new Claude Code session")
	out, _ = e.prompt("s1", "more")
	if out == nil || !strings.Contains(out.SystemMessage, "revoked") || len(e.events(thread)) != n {
		t.Fatalf("prompt of a revoked session: %+v, %d events", out, len(e.events(thread)))
	}
	e.repo.Write("r.txt", "r\n", 0o644)
	e.post("s1", "toolu_a", "Edit")
	e.stop("s1", "ignored")
	if len(e.events(thread)) != n || len(e.edits()["r.txt"]) != 0 {
		t.Fatal("a revoked session recorded something")
	}
	// Resuming it never rebinds it.
	out, _ = e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	if out == nil || out.HookSpecificOutput == nil || !strings.Contains(out.HookSpecificOutput.AdditionalContext, "revoked") {
		t.Fatalf("resume of a revoked session: %+v", out)
	}
	if s := e.session("s1"); s.Epoch != 0 || s.Thread != thread {
		t.Fatalf("s1 %+v", s)
	}
	out, _ = e.pre("s1", "toolu_b", "Edit")
	checkDeny(t, out, "revoked")

	// A new session binds at the current epoch and gets the transcript.
	out, _ = e.start("s2")
	if out == nil || out.HookSpecificOutput == nil || out.HookSpecificOutput.HookEventName != SessionStart {
		t.Fatalf("SessionStart s2: %+v", out)
	}
	ctxText := out.HookSpecificOutput.AdditionalContext
	if !strings.Contains(ctxText, "Write the parser") || !strings.Contains(ctxText, "Parser written.") || !strings.Contains(ctxText, "reverted") {
		t.Fatalf("context %q", ctxText)
	}
	if s := e.session("s2"); s.Thread != thread || s.Epoch != 1 || s.Lease == nil {
		t.Fatalf("s2 %+v", s)
	}
	if s := e.session("s1"); s.Lease != nil {
		t.Fatalf("the revoked session kept its lease: %+v", s)
	}
	if out, _ := e.pre("s2", "toolu_c", "Edit"); out != nil {
		t.Fatalf("PreToolUse of s2: %+v", out)
	}
	e.repo.Write("r.txt", "r2\n", 0o644)
	e.post("s2", "toolu_c", "Edit")
	if got := e.author("r.txt"); got != agentAuthor {
		t.Fatalf("r.txt by %+v", got)
	}
}

func TestSyncFailureStillRecords(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	// A second checkout of the worktree whose folder is then removed:
	// every sync of it fails.
	m, err := e.eng.Mount(context.Background(), engine.MountOptions{Worktree: e.wt})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(m.Path); err != nil {
		t.Fatal(err)
	}
	e.repo.Write("p.txt", "p\n", 0o644)
	out, errs := e.prompt("s1", "keep going")
	if out != nil || !strings.Contains(errs, "warning") || !strings.Contains(errs, m.ID) {
		t.Fatalf("UserPromptSubmit: %+v %q", out, errs)
	}
	evs := e.events(thread)
	if len(evs) < 2 {
		t.Fatalf("events %+v", evs)
	}
	msg, sys := evs[len(evs)-2], evs[len(evs)-1]
	if msg.Role != engine.RoleUser || msg.Text != "keep going" || sys.Role != engine.RoleSystem || sys.Batch != msg.Batch ||
		!strings.Contains(sys.Text, m.ID) {
		t.Fatalf("events %+v %+v", msg, sys)
	}
	if e.author("p.txt").Kind != engine.AuthorHuman {
		t.Fatal("the checkout that could be synced wasn't")
	}
	if turn := e.turn(thread); turn.Open == nil {
		t.Fatal("no turn opened")
	}

	// Tool hooks still open and close windows, and record the failure
	// once, not at every hook.
	e.pre("s1", "toolu_a", "Bash")
	n := len(e.events(thread))
	e.post("s1", "toolu_a", "Bash")
	e.pre("s1", "toolu_b", "Bash")
	e.post("s1", "toolu_b", "Bash")
	if w := e.turn(thread).Windows; len(w) != 0 {
		t.Fatalf("windows %+v", w)
	}
	evs = e.events(thread)
	if last := evs[len(evs)-1]; last.Role != engine.RoleSystem || !strings.Contains(last.Text, m.ID) || len(evs) > n+1 {
		t.Fatalf("%d events after %d; last %+v", len(evs), n, last)
	}
	out, errs = e.stop("s1", "Done anyway.")
	if out != nil || !strings.Contains(errs, m.ID) {
		t.Fatalf("Stop: %+v %q", out, errs)
	}
	evs = e.events(thread)
	if msg, sys := evs[len(evs)-2], evs[len(evs)-1]; msg.Role != engine.RoleAgent || msg.Text != "Done anyway." || sys.Batch != msg.Batch {
		t.Fatalf("events %+v %+v", msg, sys)
	}
}

func TestStopReadsTranscript(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.prompt("s1", "explain")
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	lines := []string{
		`{"type":"user","message":{"role":"user","content":"explain"}}`,
		`{"type":"assistant","message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"Looking."},{"type":"tool_use","id":"toolu_1","name":"Read","input":{}}]}}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"..."}]}}`,
		`not json`,
		`{"type":"assistant","message":{"id":"msg_2","role":"assistant","content":[{"type":"thinking","thinking":"hm"}]}}`,
		`{"type":"assistant","message":{"id":"msg_2","role":"assistant","content":[{"type":"text","text":"It parses."}]}}`,
		`{"type":"assistant","message":{"id":"msg_2","role":"assistant","content":[{"type":"text","text":"Then it runs."}]}}`,
		`{"type":"system","subtype":"stop_hook_summary"}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.hook(map[string]any{"hook_event_name": Stop, "session_id": "s1", "transcript_path": path})
	evs := e.events(thread)
	if last := evs[len(evs)-1]; last.Role != engine.RoleAgent || last.Text != "It parses.\n\nThen it runs." {
		t.Fatalf("last event %+v", last)
	}
}

func TestAdoptMode(t *testing.T) {
	home := gittest.Setup(t)
	s, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	eng := engine.New(s)
	run := func(dir, session string) (*Output, string) {
		data, _ := json.Marshal(map[string]any{"hook_event_name": SessionStart, "session_id": session, "cwd": dir, "source": "startup"})
		var out, errb bytes.Buffer
		Run(context.Background(), eng, bytes.NewReader(data), &out, &errb, Options{FindAgent: func() *proc.Process { return nil }})
		if out.Len() == 0 {
			return nil, errb.String()
		}
		var o Output
		if err := json.Unmarshal(out.Bytes(), &o); err != nil {
			t.Fatal(err)
		}
		return &o, errb.String()
	}

	// A plain project folder: nothing happens.
	plain := gittest.Init(t)
	plain.Write("a.txt", "a\n", 0o644)
	plain.Commit("one")
	if out, errs := run(plain.Dir, "s0"); out != nil || errs != "" {
		t.Fatalf("SessionStart in a plain folder: %+v %q", out, errs)
	}
	if _, err := eng.Session(Agent, "s0"); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("session record in a plain folder: %v", err)
	}
	if wts, _ := eng.ListWorktrees(""); len(wts) != 0 {
		t.Fatalf("worktrees %+v", wts)
	}
	// Not even a Git repository.
	if out, errs := run(t.TempDir(), "s0"); out != nil || errs != "" {
		t.Fatalf("SessionStart outside Git: %+v %q", out, errs)
	}

	// With "adopt": true, starting in a subfolder adopts the project.
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Write("sub/b.txt", "b\n", 0o644)
	r.Write(engine.SettingsFile, `{"adopt": true, "tool_window_limit": "30m"}`+"\n", 0o644)
	r.Commit("one")
	r.Write("dirty.txt", "uncommitted\n", 0o644)
	if out, errs := run(r.Path("sub"), "s1"); out != nil || errs != "" {
		t.Fatalf("SessionStart: %+v %q", out, errs)
	}
	sess, err := eng.Session(Agent, "s1")
	if err != nil {
		t.Fatal(err)
	}
	w, ref, err := eng.FindCheckout(r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	co, err := eng.Checkout(ref.ID)
	if err != nil {
		t.Fatal(err)
	}
	if co.Kind != "adopted" || co.Path != r.Dir || w.Source != engine.SourceWorkingCopy || w.Owner == "" ||
		sess.Thread != w.Owner || sess.Checkout != ref.ID || sess.Lease == nil || sess.Lease.PID != 0 {
		t.Fatalf("checkout %+v, worktree %+v, session %+v", co, w, sess)
	}
	// Recorded from the working copy: nothing differs.
	st, err := eng.Status(context.Background(), r.Dir)
	if err != nil || len(st.Local) != 0 {
		t.Fatalf("status %+v %v", st, err)
	}
	// The window limit comes from the settings.
	data, _ := json.Marshal(map[string]any{"hook_event_name": PreToolUse, "session_id": "s1", "cwd": r.Dir, "tool_use_id": "toolu_a", "tool_name": "Bash"})
	Run(context.Background(), eng, bytes.NewReader(data), &bytes.Buffer{}, &bytes.Buffer{}, Options{FindAgent: func() *proc.Process { return nil }})
	turn, err := eng.Turn(w.Owner)
	if err != nil || turn.Windows["toolu_a"].Limit != 30*60 {
		t.Fatalf("turn %+v %v", turn, err)
	}
	// A second session in the folder finds the checkout and its thread.
	out, _ := run(r.Dir, "s2")
	if out == nil || !strings.Contains(out.SystemMessage, "another live session") {
		t.Fatalf("second session: %+v", out)
	}
	if wts, _ := eng.ListWorktrees(""); len(wts) != 1 {
		t.Fatalf("worktrees %+v", wts)
	}
}

func TestBadInput(t *testing.T) {
	e := newEnv(t)
	for _, in := range []string{"", "{", `{"hook_event_name":"PreToolUse","session_id":"../x"}`, `{"hook_event_name":"Notification","session_id":"s1"}`} {
		var out, errb bytes.Buffer
		if code := Run(context.Background(), e.eng, strings.NewReader(in), &out, &errb, Options{}); code != 0 || out.Len() != 0 {
			t.Fatalf("input %q: exit %d, output %q", in, code, out.String())
		}
	}
	// Hooks of a session Pairtree doesn't know do nothing.
	if out, errs := e.pre("unknown", "toolu_a", "Bash"); out != nil || errs != "" {
		t.Fatalf("%+v %q", out, errs)
	}
}

// A session whose lease ended takes a new one only if no other live
// session holds the thread; the windows of its earlier lease stay
// abandoned.
func TestLeaseArbitration(t *testing.T) {
	e := newEnv(t)
	e.agent = nil // fallback leases
	e.start("s2")
	thread := e.owner()
	e.pre("s2", "toolu_w", "Bash")
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s2", "reason": "other"})
	e.start("s1")
	if s := e.session("s1"); s.Thread != thread || s.Lease == nil {
		t.Fatalf("s1 %+v", s)
	}
	e.advance(engine.LeaseFallback + time.Minute) // s1's lease runs out
	// s2 comes back: s1's lease is stale, so s2 takes a new lease.
	e.pre("s2", "toolu_new", "Bash")
	if w := e.turn(thread).Windows; len(w) != 1 || w["toolu_new"].Session != "s2" {
		t.Fatalf("windows %+v", w)
	}
	if s := e.session("s1"); s.Lease != nil {
		t.Fatalf("s1's stale lease wasn't released: %+v", s)
	}
	e.post("s2", "toolu_new", "Bash")
	// s1 comes back too: s2 holds the thread, so s1 records nothing, at
	// SessionStart or at its hooks.
	n := len(e.events(thread))
	e.prompt("s1", "ignored")
	if len(e.events(thread)) != n || e.session("s1").Lease != nil {
		t.Fatal("s1 recorded while s2 holds the thread")
	}
	out, _ := e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	if out == nil || !strings.Contains(out.SystemMessage, "another live session (s2,") {
		t.Fatalf("SessionStart s1: %+v", out)
	}
}

// The same session resumed by a second process: the second takes the
// lease over, and the first process's hooks record nothing, its late
// SessionEnd included.
func TestSameSessionTwoProcesses(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.prompt("s1", "first")
	e.pre("s1", "toolu_1", "Bash")
	first := e.session("s1").Lease.ID
	p2 := proc2
	e.agent = &p2
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	if l := e.session("s1").Lease; l == nil || l.PID != proc2.PID || l.ID == first {
		t.Fatalf("lease %+v", l)
	}
	p1 := proc1
	e.agent = &p1
	n := len(e.events(thread))
	e.prompt("s1", "from the first process")
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
	if len(e.events(thread)) != n {
		t.Fatal("the first process recorded a prompt")
	}
	if l := e.session("s1").Lease; l == nil || l.PID != proc2.PID {
		t.Fatalf("the first process's SessionEnd released the lease: %+v", l)
	}
	e.agent = &p2
	e.pre("s1", "toolu_2", "Bash")
	if w := e.turn(thread).Windows; len(w) != 1 || w["toolu_2"].Session != "s1" {
		t.Fatalf("the first process's window wasn't abandoned: %+v", w)
	}
	evs := e.events(thread)
	if last := evs[len(evs)-1]; last.Role != engine.RoleSystem || !strings.Contains(last.Text, "earlier lease") {
		t.Fatalf("last event %+v", last)
	}
}

// A session that isn't recorded still can't use tools in a checkout
// whose thread is being reverted.
func TestUnboundSessionDeniedDuringRevert(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	p := proc2
	e.agent = &p
	e.start("s2") // refused: s1 holds the thread
	if s := e.session("s2"); s.Thread != "" {
		t.Fatalf("s2 %+v", s)
	}
	dir, _ := e.eng.Store().ThreadDir(thread)
	if err := e.eng.Store().WriteJSON(filepath.Join(dir, engine.RevertFile), map[string]string{"op": "op_x"}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"s2", "unknown-session"} {
		out, _ := e.pre(s, "toolu_x", "Bash")
		checkDeny(t, out, "being reverted")
	}
}

// A session whose worktree was detached while it was away records
// nothing for its thread, and stays unbound when it resumes: it never
// binds to another thread (docs/DESIGN.md, "New conversations").
func TestResumeAfterDetach(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.start("s1")
	old := e.owner()
	if _, _, err := e.eng.Detach(ctx, e.wt, old); err == nil {
		t.Fatal("detached the worktree of a live session")
	}
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
	if _, _, err := e.eng.Detach(ctx, e.wt, old); err != nil {
		t.Fatal(err)
	}
	n := len(e.events(old))
	_, errs := e.prompt("s1", "after the detach")
	if len(e.events(old)) != n || !strings.Contains(errs, "no longer belongs to thread "+old) {
		t.Fatalf("prompt after the detach: %q", errs)
	}
	// Unbound, it keeps its thread and epoch, for revocation.
	if s := e.session("s1"); s.Thread != old || s.Lease != nil || s.Unbound == "" {
		t.Fatalf("s1 %+v", s)
	}
	if st, _ := e.eng.ListSessions(); len(st) != 1 || st[0].State != engine.LeaseUnbound {
		t.Fatalf("sessions %+v", st)
	}
	out, _ := e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	if s, owner := e.session("s1"), e.owner(); owner != "" || s.Thread != old || s.Lease != nil || s.Unbound == "" {
		t.Fatalf("s1 %+v, owner %s", s, owner)
	}
	if out == nil || !strings.Contains(out.SystemMessage, "pair-tree thread fork "+old) {
		t.Fatalf("resume: %+v", out)
	}
}

// The Stop fallback reads only the current turn: an answer from an
// earlier turn isn't this turn's reply.
func TestStopTranscriptCurrentTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	lines := []string{
		`{"type":"user","message":{"role":"user","content":"first"}}`,
		`{"type":"assistant","message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"First answer."}]}}`,
		`{"type":"user","isMeta":true,"message":{"role":"user","content":"<command>caveat</command>"}}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"second"}]}}`,
		`{"type":"assistant","isSidechain":true,"message":{"id":"msg_s","role":"assistant","content":[{"type":"text","text":"A subagent's."}]}}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := LastAssistantText(path); err != nil || got != "" {
		t.Fatalf("got %q, %v", got, err)
	}
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"type":"assistant","message":{"id":"msg_2","role":"assistant","content":[{"type":"text","text":"Second answer."}]}}` + "\n")
	f.Close()
	if got, err := LastAssistantText(path); err != nil || got != "Second answer." {
		t.Fatalf("got %q, %v", got, err)
	}
}

// A session refused at resume keeps its binding's thread and epoch: a
// revert of that thread meanwhile revokes it for good.
func TestRefusedSessionStillRevoked(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
	p := proc2
	e.agent = &p
	e.start("s2")
	p1 := proc1
	e.agent = &p1
	out, _ := e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	if out == nil || !strings.Contains(out.SystemMessage, "another live session (s2,") {
		t.Fatalf("SessionStart s1: %+v", out)
	}
	if s := e.session("s1"); s.Thread != thread || s.Lease != nil || s.Unbound == "" {
		t.Fatalf("s1 %+v", s)
	}
	// Refused, it doesn't take the lease back at its hooks.
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s2", "reason": "other"})
	n := len(e.events(thread))
	e.prompt("s1", "ignored")
	if len(e.events(thread)) != n || e.session("s1").Lease != nil {
		t.Fatal("a refused session recorded")
	}
	e.setEpoch(thread, 1)
	out, _ = e.pre("s1", "toolu_x", "Bash")
	checkDeny(t, out, "revoked")
	out, _ = e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	if out == nil || !strings.Contains(out.SystemMessage, "revoked") || e.session("s1").Lease != nil {
		t.Fatalf("SessionStart s1 after the revert: %+v", out)
	}
}

// A session bound to another thread than the one its checkout's
// worktree belongs to now is still denied tools while that one is being
// reverted.
func TestStaleBindingDeniedDuringRevert(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.start("s1")
	old := e.owner()
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
	if _, _, err := e.eng.Detach(ctx, e.wt, old); err != nil {
		t.Fatal(err)
	}
	res, err := e.eng.CreateThread(ctx, engine.ThreadOptions{Worktree: e.wt})
	if err != nil {
		t.Fatal(err)
	}
	dir, _ := e.eng.Store().ThreadDir(res.Thread.ID)
	if err := e.eng.Store().WriteJSON(filepath.Join(dir, engine.RevertFile), map[string]string{"op": "op_x"}); err != nil {
		t.Fatal(err)
	}
	out, _ := e.pre("s1", "toolu_x", "Bash")
	checkDeny(t, out, "thread "+res.Thread.ID+" is being reverted")
}

// A lease on a process is owned only by that process: a hook whose
// process can't be found doesn't act on it, nor a found one on a lease
// without a process.
func TestLeaseOwnershipUnverified(t *testing.T) {
	e := newEnv(t)
	e.agent = nil
	e.start("s1") // a lease without a process
	thread := e.owner()
	p2 := proc2
	e.agent = &p2
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	if l := e.session("s1").Lease; l == nil || l.PID != proc2.PID {
		t.Fatalf("lease %+v", l)
	}
	// The first process, which can't be found, records nothing, and its
	// late SessionEnd releases nothing.
	e.agent = nil
	n := len(e.events(thread))
	e.prompt("s1", "from the first process")
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
	if len(e.events(thread)) != n {
		t.Fatal("the first process recorded a prompt")
	}
	if l := e.session("s1").Lease; l == nil || l.PID != proc2.PID {
		t.Fatalf("lease %+v", l)
	}
	// A session resumed without a process, on a lease without one, keeps
	// it, and warns that it can't tell copies apart.
	e.start("s2")
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s2", "reason": "other"})
	e.agent = &p2
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
	e.agent = nil
	e.start("s3")
	out, _ := e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s3", "source": "resume"})
	if out == nil || !strings.Contains(out.SystemMessage, "can't tell whether this session is still open") {
		t.Fatalf("resume: %+v", out)
	}
}

// A bound session's tool in a checkout of another thread, which is being
// reverted, is denied.
func TestToolInRevertingCheckout(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.start("s1")
	r := gittest.Init(t)
	r.Write("x.txt", "x\n", 0o644)
	r.Commit("one")
	c, err := e.eng.CreateWorktree(ctx, engine.CreateOptions{Repo: r.Dir, FromWorkingCopy: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.eng.Mount(ctx, engine.MountOptions{Worktree: c.Worktree.ID, Dir: r.Dir, Existing: true}); err != nil {
		t.Fatal(err)
	}
	res, err := e.eng.CreateThread(ctx, engine.ThreadOptions{Worktree: c.Worktree.ID})
	if err != nil {
		t.Fatal(err)
	}
	dir, _ := e.eng.Store().ThreadDir(res.Thread.ID)
	if err := e.eng.Store().WriteJSON(filepath.Join(dir, engine.RevertFile), map[string]string{"op": "op_x"}); err != nil {
		t.Fatal(err)
	}
	out, _ := e.hook(map[string]any{"hook_event_name": PreToolUse, "session_id": "s1", "tool_use_id": "toolu_x",
		"tool_name": "Bash", "cwd": r.Dir})
	checkDeny(t, out, "thread "+res.Thread.ID+" is being reverted")
	if w := e.turn(e.owner()).Windows; len(w) != 0 {
		t.Fatalf("windows %+v", w)
	}
}

// A real revert, end to end: refused while a tool runs; then the files
// go back, the old session is revoked, and a new one continues from the
// reverted conversation.
func TestRevertEndToEnd(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.start("s1") // #1 attach
	thread := e.owner()
	e.prompt("s1", "Write the parser") // #2
	e.pre("s1", "toolu_1", "Write")
	e.repo.Write("parser.go", "package parser\n", 0o644)
	e.post("s1", "toolu_1", "Write")
	e.stop("s1", "Parser written.") // #3
	target := int64(len(e.events(thread)))
	e.prompt("s1", "Now the lexer")
	e.pre("s1", "toolu_2", "Write")
	e.repo.Write("lexer.go", "package lexer\n", 0o644)

	// The tool is still running: the revert refuses, changing nothing.
	if _, err := e.eng.Revert(ctx, thread, engine.RevertOptions{To: &target}); !errors.Is(err, engine.ErrToolWindowOpen) {
		t.Fatalf("revert while a tool runs: %v", err)
	}
	if r, _ := e.eng.Reverting(thread); r {
		t.Fatal("a refused revert left a plan")
	}
	e.post("s1", "toolu_2", "Write")
	e.stop("s1", "Lexer written.")
	n := len(e.events(thread))

	res, err := e.eng.Revert(ctx, thread, engine.RevertOptions{To: &target})
	if err != nil {
		t.Fatal(err)
	}
	if res.Event == nil || res.Event.Seq != int64(n+1) {
		t.Fatalf("revert %+v", res)
	}
	if _, err := os.Stat(filepath.Join(e.repo.Dir, "lexer.go")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lexer.go: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(e.repo.Dir, "parser.go")); err != nil || string(data) != "package parser\n" {
		t.Fatalf("parser.go: %q %v", data, err)
	}
	// lexer.go stays in history, the agent's.
	if eds := e.edits()["lexer.go"]; len(eds) != 2 || eds[0].Author != agentAuthor || eds[1].Origin != engine.OriginRevert {
		t.Fatalf("lexer.go's edits %+v", eds)
	}

	// The old session is revoked: denied, and records nothing.
	out, _ := e.pre("s1", "toolu_3", "Edit")
	checkDeny(t, out, "start a new Claude Code session")
	e.prompt("s1", "ignored")
	e.repo.Write("late.txt", "late\n", 0o644)
	e.post("s1", "toolu_3", "Edit")
	e.stop("s1", "ignored")
	if got := len(e.events(thread)); got != n+1 {
		t.Fatalf("%d events after the revoked session's hooks, want %d", got, n+1)
	}
	// Resuming it never rebinds it.
	out, _ = e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	if out == nil || out.HookSpecificOutput == nil || !strings.Contains(out.HookSpecificOutput.AdditionalContext, "revoked") {
		t.Fatalf("resume: %+v", out)
	}
	out, _ = e.pre("s1", "toolu_4", "Edit")
	checkDeny(t, out, "revoked")

	// A new session gets the conversation as it stands.
	out, _ = e.start("s2")
	if out == nil || out.HookSpecificOutput == nil {
		t.Fatalf("SessionStart s2: %+v", out)
	}
	ctxText := out.HookSpecificOutput.AdditionalContext
	for _, want := range []string{"Write the parser", "Parser written.", fmt.Sprintf("reverted to #%d", target)} {
		if !strings.Contains(ctxText, want) {
			t.Errorf("context lacks %q:\n%s", want, ctxText)
		}
	}
	for _, hidden := range []string{"Now the lexer", "Lexer written."} {
		if strings.Contains(ctxText, hidden) {
			t.Errorf("context has the hidden %q", hidden)
		}
	}
	if s := e.session("s2"); s.Thread != thread || s.Epoch != 1 || s.Lease == nil {
		t.Fatalf("s2 %+v", s)
	}
	if out, _ := e.pre("s2", "toolu_5", "Edit"); out != nil {
		t.Fatalf("PreToolUse of s2: %+v", out)
	}
	e.repo.Write("late.txt", "later\n", 0o644)
	e.post("s2", "toolu_5", "Edit")
	if got := e.author("late.txt"); got != agentAuthor {
		t.Fatalf("late.txt by %+v", got)
	}
}

// A worktree an unfinished revert detached but still holds: no session
// binds to it, and tools are denied in its checkout.
func TestReservedCheckout(t *testing.T) {
	e := newEnv(t)
	w, err := e.eng.Worktree(e.wt)
	if err != nil {
		t.Fatal(err)
	}
	w.ReservedBy = "op_x"
	dir, _ := e.eng.Store().WorktreeDir(e.wt)
	if err := e.eng.Store().WriteJSON(filepath.Join(dir, engine.WorktreeFile), w); err != nil {
		t.Fatal(err)
	}
	out, _ := e.start("s1")
	if out == nil || !strings.Contains(out.SystemMessage, "isn't recorded") || e.owner() != "" {
		t.Fatalf("SessionStart: %+v, owner %q", out, e.owner())
	}
	if ts, _ := e.eng.ListThreads(false); len(ts) != 0 {
		t.Fatalf("threads %+v", ts)
	}
	out, _ = e.pre("s1", "toolu_1", "Edit")
	checkDeny(t, out, "held by an unfinished revert")
}

// Two sessions starting at once in a folder to adopt record one
// worktree, and both find its checkout.
func TestAdoptModeConcurrent(t *testing.T) {
	home := gittest.Setup(t)
	s, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Write(engine.SettingsFile, `{"adopt": true}`+"\n", 0o644)
	r.Commit("one")
	const n = 4
	done := make(chan string, n)
	for i := range n {
		go func() {
			data, _ := json.Marshal(map[string]any{"hook_event_name": SessionStart, "session_id": fmt.Sprintf("s%d", i),
				"cwd": r.Dir, "source": "startup"})
			var out, errb bytes.Buffer
			// Each its own engine, as separate hook processes are.
			Run(context.Background(), engine.New(s), bytes.NewReader(data), &out, &errb,
				Options{FindAgent: func() *proc.Process { return nil }})
			done <- errb.String()
		}()
	}
	for range n {
		// The sessions that lose the lease say so, and nothing else.
		if errs := <-done; errs != "" && !strings.Contains(errs, "another live session") {
			t.Errorf("stderr %q", errs)
		}
	}
	eng := engine.New(s)
	wts, err := eng.ListWorktrees("")
	if err != nil || len(wts) != 1 {
		t.Fatalf("worktrees %+v %v", wts, err)
	}
	w, ref, err := eng.FindCheckout(r.Dir)
	if err != nil || w.ID != wts[0].ID || w.Owner == "" {
		t.Fatalf("checkout %+v of %+v: %v", ref, w, err)
	}
	bound := 0
	for i := range n {
		sess, err := eng.Session(Agent, fmt.Sprintf("s%d", i))
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case sess.Lease != nil && sess.Thread == w.Owner:
			bound++
		case sess.Lease == nil && strings.Contains(sess.Unbound, w.Owner):
		default:
			t.Errorf("session %+v", sess)
		}
	}
	if bound != 1 {
		t.Errorf("%d sessions hold the lease", bound)
	}
}

// SessionStart in a checkout removes the intent an adopt of it left when
// it was interrupted after registering the checkout.
func TestSessionStartSettlesAdopt(t *testing.T) {
	e := newEnv(t)
	p, err := e.eng.Store().AdoptPath(store.FolderKey(e.repo.Dir))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.eng.Store().WriteJSON(p, map[string]any{"path": e.repo.Dir, "worktree": e.wt, "time": time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, errs := e.start("s1"); errs != "" {
		t.Fatalf("stderr %q", errs)
	}
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("intent left: %v", err)
	}
	if s := e.session("s1"); s.Lease == nil {
		t.Fatalf("session %+v", s)
	}
}

// A turn left open (no Stop) doesn't claim what is synced outside its
// tools: the next prompt's sync of the person's edits names no turn.
func TestInterruptedTurnEvents(t *testing.T) {
	e := newEnv(t)
	e.repo.Git("config", "user.name", "Test Author")
	e.start("s1")
	thread := e.owner()
	e.prompt("s1", "first")
	first := e.turn(thread).Open.Prompt
	if out, errs := e.pre("s1", "toolu_a", "Write"); out != nil || errs != "" {
		t.Fatalf("pre: %+v %q", out, errs)
	}
	e.repo.Write("tool.txt", "a\n", 0o644)
	if out, errs := e.post("s1", "toolu_a", "Write"); out != nil || errs != "" {
		t.Fatalf("post: %+v %q", out, errs)
	}
	// No Stop: the turn stays open. The person edits, then prompts.
	e.repo.Write("p.txt", "p\n", 0o644)
	e.prompt("s1", "second")
	for path, want := range map[string]int64{"tool.txt": first, "p.txt": 0} {
		eds := e.edits()[path]
		if len(eds) == 0 {
			t.Fatalf("no edit of %s", path)
		}
		if ev := eds[len(eds)-1].Event; ev == nil || *ev != want || first == 0 {
			t.Errorf("%s: event %v, want %d", path, ev, want)
		}
	}
}

// checkSessionDirs checks that the agent's sessions are the ones given,
// in those states, and that each recorded the repository's folder as
// the one it started in, which ListSessions shows as its folder.
func (e *env) checkSessionDirs(agent string, want map[string]string) {
	e.t.Helper()
	dir, err := filepath.EvalSymlinks(e.repo.Dir)
	if err != nil {
		e.t.Fatal(err)
	}
	ss, err := e.eng.ListSessions()
	if err != nil {
		e.t.Fatal(err)
	}
	got := map[string]string{}
	for _, s := range ss {
		if s.Agent != agent {
			continue
		}
		got[s.ID] = s.State
		if s.Dir != dir || s.Folder != dir || s.Project == "" {
			e.t.Errorf("session %s: dir %q, folder %q, project %q; want %q", s.ID, s.Dir, s.Folder, s.Project, dir)
		}
	}
	if !maps.Equal(got, want) {
		e.t.Errorf("sessions %v, want %v", got, want)
	}
}
