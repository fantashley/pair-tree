package hooks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/proc"
)

// threadMessages returns the thread's message texts, role first.
func threadMessages(e *env, thread string) []string {
	var out []string
	for _, ev := range e.events(thread) {
		if ev.Kind == engine.EventMessage {
			out = append(out, ev.Role+": "+ev.Text)
		}
	}
	return out
}

// TestNewConversationClear: Claude Code's /clear starts a new session ID
// in the same process: it takes the lease over and is pending; its first
// prompt hands the checkout's worktree over to a thread of its own,
// titled by that prompt, recorded as a detach and an attach at the same
// head. The old thread keeps its conversation and blame credit.
func TestNewConversationClear(t *testing.T) {
	e := newEnv(t)
	e.repo.Git("config", "user.name", "Test Author")
	e.start("s1")
	old := e.owner()
	if s := e.session("s1"); s.Handover != "" {
		t.Fatalf("the first session of a new thread is pending: %+v", s)
	}
	e.prompt("s1", "Write the parser")
	e.pre("s1", "toolu_1", "Write")
	e.repo.Write("parser.txt", "parser\n", 0o644)
	e.post("s1", "toolu_1", "Write")
	e.stop("s1", "Parser written.")
	if s := e.session("s1"); s.Label != "Write the parser" {
		t.Fatalf("s1's label %q", s.Label)
	}

	// /clear: same process, new session ID.
	out, _ := e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s2", "source": "clear"})
	s2 := e.session("s2")
	if s2.Thread != old || s2.Handover == "" || s2.Lease == nil || e.session("s1").Lease != nil {
		t.Fatalf("s2 after /clear: %+v", s2)
	}
	if out != nil && out.HookSpecificOutput != nil && out.HookSpecificOutput.AdditionalContext != "" {
		t.Fatalf("a pending session got context: %+v", out)
	}
	if st, _ := e.eng.ListSessions(); func() bool {
		for _, s := range st {
			if s.ID == "s2" {
				return s.Title != "(new conversation)"
			}
		}
		return true
	}() {
		t.Fatalf("session list %+v", st)
	}
	// The person edits before the first prompt: the old thread's,
	// the person's.
	e.repo.Write("between.txt", "between\n", 0o644)
	n := len(e.events(old))
	e.prompt("s2", "Now the lexer\nwith details")
	nw := e.owner()
	if nw == old || nw != s2.Handover {
		t.Fatalf("owner %s (old %s, pending %s)", nw, old, s2.Handover)
	}
	s2 = e.session("s2")
	if s2.Thread != nw || s2.Handover != "" || s2.Lease == nil || s2.Label != "Now the lexer" {
		t.Fatalf("s2 after its first prompt: %+v", s2)
	}
	th, err := e.eng.Thread(nw)
	if err != nil || th.Title != "Now the lexer" {
		t.Fatalf("new thread %+v %v", th, err)
	}
	oldEvs := e.events(old)
	if len(oldEvs) != n+1 || oldEvs[n].Kind != engine.EventDetach || oldEvs[n].To != nw {
		t.Fatalf("old thread's events after the handover: %+v", oldEvs[n:])
	}
	newEvs := e.events(nw)
	if len(newEvs) != 2 || newEvs[0].Kind != engine.EventAttach || newEvs[0].From != old || *newEvs[0].Head != *oldEvs[n].Head ||
		newEvs[1].Role != engine.RoleUser || newEvs[1].Text != "Now the lexer\nwith details" || newEvs[1].Author != "Test Author" {
		t.Fatalf("new thread's events %+v", newEvs)
	}
	if a := e.author("between.txt"); a != personAuthor {
		t.Fatalf("between.txt by %+v", a)
	}
	if ed := e.edits()["between.txt"]; ed[0].Thread != old {
		t.Fatalf("between.txt in thread %s", ed[0].Thread)
	}
	if tr := e.turn(nw); tr.Open == nil || tr.Open.Session != "s2" || tr.Open.Prompt != newEvs[1].Seq {
		t.Fatalf("new thread's turn %+v", tr)
	}
	// The new conversation's work is its own.
	e.pre("s2", "toolu_2", "Write")
	e.repo.Write("lexer.txt", "lexer\n", 0o644)
	e.post("s2", "toolu_2", "Write")
	e.stop("s2", "Lexer written.")
	if ed := e.edits()["lexer.txt"]; ed[0].Thread != nw || ed[0].Event == nil || *ed[0].Event != newEvs[1].Seq {
		t.Fatalf("lexer.txt: %+v", ed[0])
	}
	if got := strings.Join(threadMessages(e, old), "|"); got != "user: Write the parser|agent: Parser written." {
		t.Fatalf("old thread's messages %q", got)
	}
	if got := strings.Join(threadMessages(e, nw), "|"); got != "user: Now the lexer\nwith details|agent: Lexer written." {
		t.Fatalf("new thread's messages %q", got)
	}

	// Reverting the old thread rewinds its conversation, not the
	// checkout the new one took over.
	to := promptEvent(e, old, "Write the parser") - 1
	r, err := e.eng.Revert(context.Background(), old, engine.RevertOptions{To: &to})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Left) != 1 || r.Left[0] != e.wt || len(r.Heads) != 0 {
		t.Fatalf("revert of the old thread: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(e.repo.Dir, "lexer.txt")); err != nil {
		t.Fatal("the old thread's revert rewound the new one's edits")
	}
	if e.owner() != nw {
		t.Fatalf("owner %s", e.owner())
	}
}

// TestNewConversationStartup: a fresh process's session in a checkout
// whose thread holds a conversation is pending; one that only resumes
// another conversation (Claude Code's `claude` then /resume) moves
// nothing and leaves no thread behind.
func TestNewConversationStartup(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	old := e.owner()
	e.prompt("s1", "first conversation")
	e.stop("s1", "done")
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})

	threads := func() int {
		ts, err := e.eng.ListThreads(false)
		if err != nil {
			t.Fatal(err)
		}
		return len(ts)
	}
	before := threads()
	// `claude`, then /resume s1 in the same process.
	e.start("s2")
	if s := e.session("s2"); s.Handover == "" || s.Thread != old {
		t.Fatalf("s2 %+v", s)
	}
	// Its tools record nothing while it is pending.
	n := len(e.events(old))
	e.pre("s2", "toolu_x", "Bash")
	e.repo.Write("x.txt", "x\n", 0o644)
	e.post("s2", "toolu_x", "Bash")
	e.stop("s2", "nothing")
	if len(e.events(old)) != n || len(e.edits()["x.txt"]) != 0 || len(e.turn(old).Windows) != 0 {
		t.Fatal("a pending session recorded something")
	}
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	if s := e.session("s1"); s.Thread != old || s.Lease == nil {
		t.Fatalf("s1 resumed: %+v", s)
	}
	if e.session("s2").Lease != nil {
		t.Fatal("s2 kept its lease")
	}
	e.prompt("s1", "more of the first")
	if e.owner() != old || threads() != before {
		t.Fatalf("owner %s, %d threads (before %d)", e.owner(), threads(), before)
	}
	if got := userMessages(e, old); got[len(got)-1] != "more of the first" {
		t.Fatalf("prompts %q", got)
	}
	// /compact keeps the session ID: the same conversation.
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "compact"})
	e.prompt("s1", "after compacting")
	if e.owner() != old || e.session("s1").Thread != old {
		t.Fatalf("owner after /compact %s", e.owner())
	}
}

// rehandle detaches the worktree from its owner and attaches it again
// by hand: it no longer left an earlier thread only by handovers, so
// that thread's sessions can't return.
func rehandle(e *env) {
	e.t.Helper()
	owner := e.owner()
	ctx := context.Background()
	if _, _, err := e.eng.Detach(ctx, e.wt, owner); err != nil {
		e.t.Fatal(err)
	}
	if _, _, err := e.eng.Attach(ctx, e.wt, owner); err != nil {
		e.t.Fatal(err)
	}
}

// TestDisplacedResume: a session resumed after another conversation
// took its checkout over, which then changed hands by hand, stays
// unbound, saying how to go on recorded; it never records in the new
// conversation's thread.
func TestDisplacedResume(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	old := e.owner()
	e.prompt("s1", "first")
	e.stop("s1", "done")
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
	p := proc2
	e.agent = &p
	e.start("s2")
	e.prompt("s2", "second")
	nw := e.owner()
	e.stop("s2", "done too")
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s2", "reason": "other"})
	rehandle(e)

	p1 := proc1
	e.agent = &p1
	out, _ := e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	if out == nil || !strings.Contains(out.SystemMessage, "no longer owns this checkout") || !strings.Contains(out.SystemMessage, nw) ||
		!strings.Contains(out.SystemMessage, "by hand") {
		t.Fatalf("resume: %+v", out)
	}
	if s := e.session("s1"); s.Thread != old || s.Lease != nil || s.Unbound == "" {
		t.Fatalf("s1 %+v", s)
	}
	n := len(e.events(nw))
	e.prompt("s1", "resumed")
	if len(e.events(nw)) != n || e.owner() != nw {
		t.Fatal("the displaced session recorded in the new thread")
	}
}

// TestHandoverBlocked: a live guest window of another session on the
// checkout blocks the handover: the prompt isn't recorded, with a
// warning, and the session stays pending; once the window is abandoned,
// its next prompt hands over.
func TestHandoverBlocked(t *testing.T) {
	handoverRetry = 10 * time.Millisecond
	t.Cleanup(func() { handoverRetry = 250 * time.Millisecond })
	e := newEnv(t)
	e.start("s1")
	old := e.owner()
	e.prompt("s1", "first")
	e.stop("s1", "done")
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
	e.start("s2")
	// Another thread's session holds a guest window on the checkout.
	g := e.guestRepo(false)
	orig := e.repo
	dir := orig.Dir
	e.repo = g.repo
	p := proc2
	e.agent = &p
	e.start("g1")
	e.prompt("g1", "guest work")
	if len(e.turn(g.owner).Windows) != 0 {
		t.Fatal("windows before the guest tool")
	}
	e.hook(map[string]any{"hook_event_name": PreToolUse, "session_id": "g1", "tool_use_id": "toolu_g", "tool_name": "Write",
		"tool_input": map[string]any{"file_path": dir + "/g.txt"}, "cwd": g.repo.Dir})
	e.repo = orig
	p1 := proc1
	e.agent = &p1
	n := len(e.events(old))
	e.lockWait = blockedWait
	out, errs := e.hook(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": "s2", "prompt": "blocked", "cwd": dir})
	e.lockWait = 0
	if out == nil || !strings.Contains(out.SystemMessage, "wasn't recorded") || !strings.Contains(errs, "wasn't recorded") {
		t.Fatalf("blocked prompt: %+v %q", out, errs)
	}
	if e.owner() != old || len(e.events(old)) != n || e.session("s2").Handover == "" {
		t.Fatal("a blocked handover changed something")
	}
	// The guest's process dies mid-tool: its window is abandoned, and no
	// longer blocks; what it wrote is recorded as no one's, before the
	// handover.
	e.repo.Write("g.txt", "guest\n", 0o644)
	e.setAlive(p, false)
	e.prompt("s2", "unblocked")
	if ed := e.edits()["g.txt"]; len(ed) != 1 || ed[0].Author != unknownAuthor || ed[0].Seq > *e.events(e.owner())[0].Head {
		t.Fatalf("g.txt: %+v", ed)
	}
	if nw := e.owner(); nw == old || userMessages(e, nw)[0] != "unblocked" {
		t.Fatalf("owner %s", nw)
	}
}

// TestPendingResume: a session that never recorded a prompt is a new
// conversation still when it resumes after another took the checkout
// over: it binds afresh, pending, to the checkout's new owner.
func TestPendingResume(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	e.prompt("s1", "first")
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
	e.start("s2")
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s2", "reason": "other"})
	e.start("s3")
	e.prompt("s3", "third")
	nw := e.owner()
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s3", "reason": "other"})
	out, _ := e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s2", "source": "resume"})
	if out != nil && strings.Contains(out.SystemMessage, "isn't recorded") {
		t.Fatalf("resume of a pending session: %+v", out)
	}
	if s := e.session("s2"); s.Thread != nw || s.Handover == "" || s.Lease == nil || s.Unbound != "" {
		t.Fatalf("s2 %+v", s)
	}
	e.prompt("s2", "second, at last")
	if o := e.owner(); o == nw || userMessages(e, o)[0] != "second, at last" {
		t.Fatalf("owner %s", o)
	}
}

// TestHandoverInterruptedSessionStart: a handover its prompt's hook left
// unfinished (at each step up to the session's move) is finished by the
// next SessionStart in the checkout before it judges ownership or
// leases: the same session resuming continues the new thread, and
// another process's new session is refused while it holds it.
func TestHandoverInterruptedSessionStart(t *testing.T) {
	steps := []string{"handover-commit", "handover-detach", "handover-attach", "handover-prompt", "handover-thread", "handover-session"}
	for _, step := range steps {
		for _, other := range []bool{false, true} {
			name := step + "/resume"
			if other {
				name = step + "/other"
			}
			t.Run(name, func(t *testing.T) {
				e := newEnv(t)
				e.start("s1")
				old := e.owner()
				e.prompt("s1", "first")
				e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
				e.start("s2")
				pending := e.session("s2").Handover
				e.eng.Fail = func(n string) error {
					if n == step {
						return errors.New("interrupted")
					}
					return nil
				}
				e.prompt("s2", "second")
				e.eng.Fail = nil
				if w, _ := e.eng.Worktree(e.wt); w.Handover == nil || w.Owner != pending {
					t.Fatalf("not interrupted: %+v", w)
				}
				if other {
					p := proc2
					e.agent = &p
					e.start("s3")
					if s := e.session("s3"); s.Thread != "" {
						t.Fatalf("s3 bound: %+v", s)
					}
				} else {
					e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s2", "source": "resume"})
				}
				if w, _ := e.eng.Worktree(e.wt); w.Handover != nil || w.Owner != pending {
					t.Fatalf("worktree after SessionStart: %+v", w)
				}
				s := e.session("s2")
				if s.Thread != pending || s.Handover != "" || s.Lease == nil || s.Unbound != "" {
					t.Fatalf("s2 %+v", s)
				}
				if got := userMessages(e, pending); len(got) != 1 || got[0] != "second" {
					t.Fatalf("new thread's prompts %q", got)
				}
				if tr := e.turn(pending); tr.Open == nil || tr.Open.Session != "s2" {
					t.Fatalf("turn %+v", tr)
				}
				if evs := e.events(old); evs[len(evs)-1].Kind != engine.EventDetach {
					t.Fatalf("old thread ends with %+v", evs[len(evs)-1])
				}
			})
		}
	}
}

// TestDisplacedAdvice: the displaced session's advice forks its thread
// at an event that still owns the worktree.
func TestDisplacedAdvice(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	old := e.owner()
	e.prompt("s1", "first")
	e.stop("s1", "done")
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
	e.start("s2")
	e.prompt("s2", "second")
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s2", "reason": "other"})
	rehandle(e)
	out, _ := e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	evs := e.events(old)
	at := evs[len(evs)-1].Seq - 1
	if out == nil || !strings.Contains(out.SystemMessage, fmt.Sprintf("pair-tree thread fork %s --at %d", old, at)) {
		t.Fatalf("advice %+v", out)
	}
	f, err := e.eng.ForkThread(context.Background(), old, engine.ForkOptions{At: &at})
	if err != nil || len(f.Worktrees) != 1 {
		t.Fatalf("fork at %d: %+v %v", at, f, err)
	}
}

// TestPendingStrict: a pending session records no window, but strict
// mode in a target checkout still blocks its tool while another session
// writes there.
func TestPendingStrict(t *testing.T) {
	e := newEnv(t)
	g := e.guestRepo(false)
	g.repo.Write(".pairtree/settings.json", `{"shared_checkout": "deny"}`+"\n", 0o644)
	e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "go"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s1"})
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s4", "source": "startup"})
	if s := e.contractSession("s4"); s.Handover == "" {
		t.Fatalf("s4 isn't pending: %+v", s)
	}

	p2 := proc2
	e.agent = &p2
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s2", "source": "startup", "cwd": g.repo.Dir})
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s2", "turn": "q1", "text": "own", "cwd": g.repo.Dir})
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s2", "call": "d1", "tool": "bash", "cwd": g.repo.Dir})

	p1 := proc1
	e.agent = &p1
	res, _ := e.event(map[string]any{"event": EventToolStart, "session": "s4", "call": "c1", "tool": "write",
		"paths": []string{g.repo.Path("new.txt")}, "scoped": true})
	if !strings.Contains(res.Deny, "shared_checkout") {
		t.Fatalf("strict, pending: not denied: %+v", res)
	}
}

// TestHandoverCommittedDuringSessionStart: a handover committed after
// SessionStart's first check (by a prompt hook that then stopped) is
// finished under resume's and bind's own locks: the resuming session
// moves to the new thread, and another session doesn't take its lease.
func TestHandoverCommittedDuringSessionStart(t *testing.T) {
	for _, step := range []string{"handover-commit", "handover-thread", "handover-session"} {
		for _, other := range []bool{false, true} {
			name := step + "/resume"
			if other {
				name = step + "/other"
			}
			t.Run(name, func(t *testing.T) {
				e := newEnv(t)
				e.start("s1")
				old := e.owner()
				e.prompt("s1", "first")
				e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
				e.start("s2")
				pending := e.session("s2").Handover
				e.eng.Fail = func(n string) error {
					if n == step {
						return errors.New("interrupted")
					}
					return nil
				}
				e.prompt("s2", "second")
				e.eng.Fail = nil
				// SessionStart's own steps, past its first check.
				p := proc1
				ev := &Event{V: ContractVersion, Agent: Agent, Event: EventSessionStart, Session: "s2", Source: "resume", Cwd: e.repo.Dir}
				if other {
					p = proc2
					ev.Session, ev.Source = "s3", "startup"
				}
				h := &handler{ctx: context.Background(), eng: e.eng, ad: ClaudeCode, ev: ev, stderr: io.Discard,
					opts: Options{FindAgent: func() *proc.Process { return &p }}}
				var err error
				if other {
					err = h.bind()
				} else {
					var done bool
					done, err = h.resume(old)
					for errors.Is(err, errSessionMoved) {
						done, err = h.resume(e.session("s2").Thread)
					}
					if err == nil && !done {
						t.Fatal("resume not done")
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				if w, _ := e.eng.Worktree(e.wt); w.Handover != nil || w.Owner != pending {
					t.Fatalf("worktree %+v", w)
				}
				s := e.session("s2")
				if s.Thread != pending || s.Handover != "" || s.Lease == nil || s.Unbound != "" {
					t.Fatalf("s2 %+v", s)
				}
				if other {
					if s3, err := e.eng.Session(Agent, "s3"); err == nil && s3.Lease != nil && s3.Unbound == "" {
						t.Fatalf("s3 took a lease: %+v", s3)
					}
				}
				if tr := e.turn(pending); tr.Open == nil || tr.Open.Session != "s2" {
					t.Fatalf("turn %+v", tr)
				}
			})
		}
	}
}

// TestDisplacedAdviceAfterDelete: after the new conversation's thread is
// deleted (its checkout records with it), the old thread's handover
// still names the worktree it keeps, and the advice forks there.
func TestDisplacedAdviceAfterDelete(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	old := e.owner()
	e.prompt("s1", "first")
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
	e.start("s2")
	e.prompt("s2", "second")
	nw := e.owner()
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s2", "reason": "other"})
	if _, err := e.eng.DeleteThread(context.Background(), nw, true); err != nil {
		t.Fatal(err)
	}
	out, _ := e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	evs := e.events(old)
	at := evs[len(evs)-1].Seq - 1
	if out == nil || !strings.Contains(out.SystemMessage, fmt.Sprintf("pair-tree thread fork %s --at %d", old, at)) {
		t.Fatalf("advice %+v", out)
	}
	if f, err := e.eng.ForkThread(context.Background(), old, engine.ForkOptions{At: &at}); err != nil || len(f.Worktrees) != 1 {
		t.Fatalf("fork at %d: %+v %v", at, f, err)
	}
}

// TestHandoverCommittedThenSessionEnd: a session whose prompt committed
// a handover and stopped ends: SessionEnd finishes the handover, then
// ends the session in its new thread, leaving no lease and no open turn
// there.
func TestHandoverCommittedThenSessionEnd(t *testing.T) {
	for _, step := range []string{"handover-commit", "handover-thread"} {
		t.Run(step, func(t *testing.T) {
			e := newEnv(t)
			e.start("s1")
			e.prompt("s1", "first")
			e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
			e.start("s2")
			pending := e.session("s2").Handover
			e.eng.Fail = func(n string) error {
				if n == step {
					return errors.New("interrupted")
				}
				return nil
			}
			e.prompt("s2", "second")
			e.eng.Fail = nil
			e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s2", "reason": "other"})
			if w, _ := e.eng.Worktree(e.wt); w.Handover != nil || w.Owner != pending {
				t.Fatalf("worktree %+v", w)
			}
			if s := e.session("s2"); s.Thread != pending || s.Lease != nil {
				t.Fatalf("s2 %+v", s)
			}
			if tr := e.turn(pending); tr.Open != nil {
				t.Fatalf("turn left open: %+v", tr.Open)
			}
		})
	}
}
