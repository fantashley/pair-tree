package hooks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
)

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	return err == nil
}

// finalEvent returns the thread's last event.
func finalEvent(e *env, thread string) engine.Event {
	e.t.Helper()
	evs := e.events(thread)
	if len(evs) == 0 {
		e.t.Fatalf("thread %s has no events", thread)
	}
	return evs[len(evs)-1]
}

// twoConversations records a conversation (s1, thread first) and a
// second one (s2, by /clear in the same process, thread second) that
// takes the checkout over. Both sessions stay as Claude Code leaves
// blockedWait is the lock wait of a hook that a test expects to give
// up, blocked: how long its prompt goes on trying. Each try takes its
// locks within it, so it must be longer than that takes on a busy
// machine (a tenth of a second wasn't, in CI's nix check).
const blockedWait = time.Second

// them: s2 holding the lease.
func twoConversations(e *env) (first, second string) {
	e.t.Helper()
	e.repo.Git("config", "user.name", "Test Author")
	e.start("s1")
	first = e.owner()
	e.prompt("s1", "first")
	e.pre("s1", "toolu_1", "Write")
	e.repo.Write("one.txt", "one\n", 0o644)
	e.post("s1", "toolu_1", "Write")
	e.stop("s1", "one written")
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s2", "source": "clear"})
	e.prompt("s2", "second")
	second = e.owner()
	if second == first {
		e.t.Fatal("no handover")
	}
	e.pre("s2", "toolu_2", "Write")
	e.repo.Write("two.txt", "two\n", 0o644)
	e.post("s2", "toolu_2", "Write")
	e.stop("s2", "two written")
	return first, second
}

// TestReturnResume: Claude Code's /resume of the first conversation in
// the process that runs the second makes it returning: nothing moves
// until its first prompt, which hands the checkout back to its thread,
// taking the second's lease over; the second, resumed in turn, takes it
// back the same way. Reverting either thread leaves the other's work.
func TestReturnResume(t *testing.T) {
	e := newEnv(t)
	first, second := twoConversations(e)
	out, _ := e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	if out == nil || !strings.Contains(out.SystemMessage, "hands the checkout back to thread "+first) {
		t.Fatalf("resume: %+v", out)
	}
	s1 := e.session("s1")
	if s1.Return == nil || s1.Return.Worktree != e.wt || s1.Return.PID != proc1.PID || s1.Lease != nil || s1.Unbound == "" || s1.Thread != first {
		t.Fatalf("s1 returning: %+v", s1)
	}
	if e.owner() != second || e.session("s2").Lease == nil {
		t.Fatal("the resume alone moved something")
	}
	if st, err := e.eng.Status(context.Background(), e.repo.Dir); err != nil || len(st.Returning) != 1 || st.Returning[0].ID != "s1" {
		t.Fatalf("status %+v %v", st, err)
	}
	// Nothing is recorded before its first prompt.
	n := len(e.events(first))
	e.pre("s1", "toolu_x", "Write")
	if len(e.turn(first).Windows) != 0 || len(e.turn(second).Windows) != 0 || len(e.events(first)) != n {
		t.Fatal("a returning session's tool was recorded")
	}
	e.hook(map[string]any{"hook_event_name": PermissionDenied, "session_id": "s1", "tool_use_id": "toolu_x", "tool_name": "Write"})
	// The person's edit before it is the second thread's.
	e.repo.Write("between.txt", "between\n", 0o644)
	out, _ = e.prompt("s1", "back to the first")
	if out == nil || !strings.Contains(out.SystemMessage, "went back to this session's thread "+first) {
		t.Fatalf("return: %+v", out)
	}
	if e.owner() != first {
		t.Fatalf("owner %s", e.owner())
	}
	s1 = e.session("s1")
	if s1.Return != nil || s1.Unbound != "" || s1.Shared != nil || s1.Lease == nil || s1.Lease.PID != proc1.PID || s1.Thread != first {
		t.Fatalf("s1 after its return: %+v", s1)
	}
	if s := e.session("s2"); s.Lease != nil || s.Thread != second {
		t.Fatalf("s2 after the return: %+v", s)
	}
	det := finalEvent(e, second)
	if det.Kind != engine.EventDetach || det.To != first || det.Worktree != e.wt {
		t.Fatalf("second thread's last event %+v", det)
	}
	evs := e.events(first)
	att, msg := evs[len(evs)-2], evs[len(evs)-1]
	if att.Kind != engine.EventAttach || att.From != second || *att.Head != *det.Head {
		t.Fatalf("first thread's attach %+v", att)
	}
	if msg.Role != engine.RoleUser || msg.Text != "back to the first" || msg.Heads[e.wt] != *det.Head || msg.Author != "Test Author" {
		t.Fatalf("first thread's prompt %+v", msg)
	}
	if th, _ := e.eng.Thread(first); th.Title != "first" {
		t.Fatalf("title %q", th.Title)
	}
	if ed := e.edits()["between.txt"]; len(ed) != 1 || ed[0].Thread != second || ed[0].Author != personAuthor {
		t.Fatalf("between.txt: %+v", ed)
	}
	if tr := e.turn(first); tr.Open == nil || tr.Open.Session != "s1" || tr.Open.Prompt != msg.Seq {
		t.Fatalf("turn %+v", tr)
	}
	if w, _ := e.eng.Worktree(e.wt); w.Handover != nil {
		t.Fatalf("handover left %+v", w.Handover)
	}
	e.pre("s1", "toolu_3", "Write")
	e.repo.Write("three.txt", "three\n", 0o644)
	e.post("s1", "toolu_3", "Write")
	e.stop("s1", "three written")
	if ed := e.edits()["three.txt"]; ed[0].Thread != first || *ed[0].Event != msg.Seq {
		t.Fatalf("three.txt: %+v", ed[0])
	}

	// The second conversation, resumed, takes it back the same way.
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s2", "source": "resume"})
	if s := e.session("s2"); s.Return == nil {
		t.Fatalf("s2 isn't returning: %+v", s)
	}
	e.prompt("s2", "back to the second")
	if e.owner() != second || e.session("s1").Lease != nil || e.session("s2").Lease == nil {
		t.Fatalf("owner %s after the second's return", e.owner())
	}
	e.stop("s2", "ok")

	// Reverting the first conversation to before it lost the checkout
	// leaves the worktree, the second's now, alone.
	ctx := context.Background()
	to := promptEvent(e, first, "first")
	res, err := e.eng.Revert(ctx, first, engine.RevertOptions{To: &to})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Edits) != 0 || e.owner() != second {
		t.Fatalf("revert of the first: %+v", res)
	}
	for _, f := range []string{"two.txt", "three.txt", "between.txt"} {
		if !exists(t, e.repo.Path(f)) {
			t.Fatalf("%s gone", f)
		}
	}
	// Reverting the second to before it took the checkout back leaves
	// it alone too (detached since).
	to = promptEvent(e, second, "second")
	res, err = e.eng.Revert(ctx, second, engine.RevertOptions{To: &to})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(res.Left, e.wt) || !exists(t, e.repo.Path("three.txt")) || e.owner() != second {
		t.Fatalf("revert of the second: %+v", res)
	}
}

// TestReturnBlocked: while another process's live session records the
// checkout, a returning session is marked shared with it (in strict mode
// its tools are denied), and its prompt isn't recorded; once that
// session ends, its next prompt returns.
func TestReturnBlocked(t *testing.T) {
	handoverRetry = 10 * time.Millisecond
	t.Cleanup(func() { handoverRetry = 250 * time.Millisecond })
	e := newEnv(t)
	e.repo.Write(".pairtree/settings.json", `{"shared_checkout": "deny"}`+"\n", 0o644)
	e.repo.Git("config", "user.name", "Test Author")
	e.start("s1")
	first := e.owner()
	e.prompt("s1", "first")
	e.stop("s1", "done")
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
	p2 := proc2
	e.agent = &p2
	e.start("s2")
	e.prompt("s2", "second")
	second := e.owner()
	e.stop("s2", "done")

	p1 := proc1
	e.agent = &p1
	out, _ := e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	if out == nil || !strings.Contains(out.SystemMessage, "Session s2 (claude-code) records the checkout now") ||
		out.HookSpecificOutput == nil || !strings.Contains(out.HookSpecificOutput.AdditionalContext, "blocks this session's tools") {
		t.Fatalf("resume: %+v", out)
	}
	if s := e.session("s1"); s.Return == nil || s.Shared == nil || s.Shared.With != "s2" || s.Shared.PID != proc1.PID {
		t.Fatalf("s1: %+v", s)
	}
	out, _ = e.pre("s1", "toolu_x", "Write")
	if out == nil || out.HookSpecificOutput == nil || out.HookSpecificOutput.PermissionDecision != "deny" {
		t.Fatalf("strict: %+v", out)
	}
	e.lockWait = blockedWait
	out, _ = e.prompt("s1", "blocked")
	e.lockWait = 0
	if out == nil || !strings.Contains(out.SystemMessage, "hands this checkout back") || !strings.Contains(out.SystemMessage, "s2") {
		t.Fatalf("blocked prompt: %+v", out)
	}
	if e.owner() != second || e.session("s1").Return == nil || e.session("s2").Lease == nil || slices.Contains(userMessages(e, first), "blocked") {
		t.Fatal("a blocked return changed something")
	}
	// The holder ends: the mark is cleared at the next hook, and the next
	// prompt returns.
	e.agent = &p2
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s2", "reason": "other"})
	e.agent = &p1
	if out, _ := e.pre("s1", "toolu_y", "Read"); out != nil && out.HookSpecificOutput != nil && out.HookSpecificOutput.PermissionDecision == "deny" {
		t.Fatalf("denied once the holder ended: %+v", out)
	}
	if s := e.session("s1"); s.Shared != nil {
		t.Fatalf("mark kept: %+v", s.Shared)
	}
	e.prompt("s1", "unblocked")
	if e.owner() != first || userMessages(e, first)[1] != "unblocked" {
		t.Fatalf("owner %s, prompts %q", e.owner(), userMessages(e, first))
	}
}

// TestReturnTakeoverBusy: a session of the same process isn't taken over
// while it has a tool window open: the return is blocked.
func TestReturnTakeoverBusy(t *testing.T) {
	handoverRetry = 10 * time.Millisecond
	t.Cleanup(func() { handoverRetry = 250 * time.Millisecond })
	e := newEnv(t)
	first, second := twoConversations(e)
	e.prompt("s2", "more")
	e.pre("s2", "toolu_bg", "Bash")
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	e.lockWait = blockedWait
	out, _ := e.prompt("s1", "back")
	e.lockWait = 0
	if out == nil || !strings.Contains(out.SystemMessage, "wasn't recorded") || e.owner() != second || e.session("s2").Lease == nil {
		t.Fatalf("return past a running tool: %+v (owner %s, first %s)", out, e.owner(), first)
	}
}

// TestReturnUnrecoverable: a returning session whose return no longer
// holds at its prompt (the worktree changed hands by hand meanwhile) is
// displaced, its prompt unrecorded; a revoked one is told so.
func TestReturnUnrecoverable(t *testing.T) {
	e := newEnv(t)
	first, second := twoConversations(e)
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s2", "reason": "other"})
	rehandle(e)
	out, _ := e.prompt("s1", "lost")
	if out == nil || !strings.Contains(out.SystemMessage, "can't be handed back") {
		t.Fatalf("prompt: %+v", out)
	}
	if s := e.session("s1"); s.Return != nil || s.Unbound == "" || s.Lease != nil || e.owner() != second ||
		slices.Contains(userMessages(e, first), "lost") {
		t.Fatalf("s1 %+v", s)
	}

	e = newEnv(t)
	first, _ = twoConversations(e)
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	to := promptEvent(e, first, "first")
	if _, err := e.eng.Revert(context.Background(), first, engine.RevertOptions{To: &to}); err != nil {
		t.Fatal(err)
	}
	out, _ = e.prompt("s1", "revoked")
	if out == nil || !strings.Contains(out.SystemMessage, "revoked") || e.owner() == first {
		t.Fatalf("revoked returning prompt: %+v", out)
	}
}

// TestReturnChain: the walk back through handovers allows a thread to
// come up more than once: A to B to C, C back to B, and A's session
// still returns. One through a manual attach doesn't.
func TestReturnChain(t *testing.T) {
	e := newEnv(t)
	e.repo.Git("config", "user.name", "Test Author")
	conv := func(id, text string) string {
		e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": id, "source": "clear"})
		e.prompt(id, text)
		e.stop(id, "ok")
		return e.owner()
	}
	e.start("a")
	a := e.owner()
	e.prompt("a", "A")
	e.stop("a", "ok")
	b := conv("b", "B")
	c := conv("c", "C")
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "b", "source": "resume"})
	e.prompt("b", "B again")
	if e.owner() != b {
		t.Fatalf("owner %s, want b %s", e.owner(), b)
	}
	w, _ := e.eng.Worktree(e.wt)
	for thread, want := range map[string]bool{a: true, c: true, b: false} {
		if ok, err := e.eng.LeftByHandovers(w, thread); err != nil || ok != want {
			t.Fatalf("LeftByHandovers(%s) = %v %v, want %v", thread, ok, err, want)
		}
	}
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "a", "source": "resume"})
	e.prompt("a", "A again")
	if e.owner() != a {
		t.Fatalf("owner %s, want a %s", e.owner(), a)
	}

	// Detached and attached by hand: nothing left it only by handovers
	// any more.
	e.stop("a", "ok")
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "a", "reason": "other"})
	rehandle(e)
	w, _ = e.eng.Worktree(e.wt)
	for _, thread := range []string{b, c} {
		if ok, err := e.eng.LeftByHandovers(w, thread); err != nil || ok {
			t.Fatalf("after a manual attach: %v %v", ok, err)
		}
	}
}

// TestReturnWithoutSessionStart: an agent that runs no SessionStart on
// resume (a session whose lease ended, seen first at its next prompt)
// returns at that prompt.
func TestReturnWithoutSessionStart(t *testing.T) {
	e := newEnv(t)
	first := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "text": "first"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s1"})
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s2", "source": "new"})
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s2", "text": "second"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s2"})
	second := e.owner()
	res, _ := e.event(map[string]any{"event": EventPrompt, "session": "s1", "text": "first again"})
	if !strings.Contains(res.Warning, "went back") || e.owner() != first {
		t.Fatalf("return at a prompt: %+v (owner %s, second %s)", res, e.owner(), second)
	}
	if got := userMessages(e, first); got[len(got)-1] != "first again" {
		t.Fatalf("prompts %q", got)
	}
	if s := e.contractSession("s1"); s.Lease == nil || s.Return != nil {
		t.Fatalf("s1 %+v", s)
	}
}

// TestReturnAlreadyBack: a returning session whose thread got the
// checkout back meanwhile (through another of its sessions) returns no
// longer: its prompt goes through the ordinary lease rules.
func TestReturnAlreadyBack(t *testing.T) {
	e := newEnv(t)
	first := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "text": "first"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s1"})
	// s3 continues s1's conversation under a new ID, then ends.
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s3", "source": "startup", "continues": "s1"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s3"})
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s2", "source": "new"})
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s2", "text": "second"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s2"})
	e.event(map[string]any{"event": EventSessionStart, "session": "s1", "source": "resume"})
	p2 := proc2
	e.agent = &p2
	e.event(map[string]any{"event": EventSessionStart, "session": "s3", "source": "resume"})
	if e.contractSession("s1").Return == nil || e.contractSession("s3").Return == nil {
		t.Fatal("not both returning")
	}
	p1 := proc1
	e.agent = &p1
	e.mustEventWarned(map[string]any{"event": EventPrompt, "session": "s1", "text": "back"})
	if e.owner() != first {
		t.Fatalf("owner %s", e.owner())
	}
	e.agent = &p2
	e.mustEventWarned(map[string]any{"event": EventPrompt, "session": "s3", "text": "me too"})
	if s := e.contractSession("s3"); s.Return != nil || s.Lease != nil || s.Shared == nil || s.Shared.With != "s1" {
		t.Fatalf("s3 %+v", s)
	}
	if slices.Contains(userMessages(e, first), "me too") {
		t.Fatal("a refused session's prompt was recorded")
	}
}

// mustEventWarned runs an event that must deny nothing.
func (e *env) mustEventWarned(fields map[string]any) {
	e.t.Helper()
	if res, _ := e.event(fields); res.Deny != "" {
		e.t.Fatalf("%v denied: %+v", fields["event"], res)
	}
}

// TestReturnInterrupted: a return its prompt's hook left unfinished at
// each step is finished by whoever finds it (the session's next
// SessionStart, or a sync of the checkout), the session holding the
// lease it recorded, the prompt recorded once, its turn open.
func TestReturnInterrupted(t *testing.T) {
	steps := []string{"handover-commit", "handover-leases", "handover-detach", "handover-attach", "handover-prompt",
		"handover-thread", "handover-session", "handover-turn"}
	for _, step := range steps {
		for _, finisher := range []string{"resume", "sync"} {
			t.Run(step+"/"+finisher, func(t *testing.T) {
				e := newEnv(t)
				first, second := twoConversations(e)
				e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
				e.eng.Fail = func(n string) error {
					if n == step {
						return errors.New("interrupted")
					}
					return nil
				}
				e.prompt("s1", "back")
				e.eng.Fail = nil
				w, _ := e.eng.Worktree(e.wt)
				if w.Handover == nil || !w.Handover.Back || w.Owner != first || w.Handover.Lease == nil {
					t.Fatalf("not interrupted: %+v", w)
				}
				lease := w.Handover.Lease.ID
				switch finisher {
				case "resume":
					e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
				case "sync":
					if _, err := e.eng.Sync(context.Background(), e.repo.Dir, engine.SyncOptions{}); err != nil {
						t.Fatal(err)
					}
				}
				if w, _ := e.eng.Worktree(e.wt); w.Handover != nil || w.Owner != first {
					t.Fatalf("worktree after %s: %+v", finisher, w)
				}
				s := e.session("s1")
				if s.Return != nil || s.Unbound != "" || s.Lease == nil || s.Lease.ID != lease || s.Thread != first {
					t.Fatalf("s1 %+v", s)
				}
				if e.session("s2").Lease != nil {
					t.Fatal("s2 kept its lease")
				}
				if got := userMessages(e, first); len(got) != 2 || got[1] != "back" {
					t.Fatalf("first thread's prompts %q", got)
				}
				if ev := finalEvent(e, second); ev.Kind != engine.EventDetach || ev.To != first {
					t.Fatalf("second thread ends with %+v", ev)
				}
				if tr := e.turn(first); tr.Open == nil || tr.Open.Session != "s1" || tr.Open.Prompt != promptEvent(e, first, "back") {
					t.Fatalf("turn %+v", tr)
				}
				if tr := e.turn(second); tr.Open != nil {
					t.Fatalf("second thread's turn %+v", tr)
				}
			})
		}
	}
}

// TestReturnCodexBusy: with Codex, a return from the same app server
// takes over only an idle session: one still in its turn (no tool yet)
// blocks it; once that turn ends, the return goes through. A returning
// session's SessionEnd ends its return, the daemon living on.
func TestReturnCodexBusy(t *testing.T) {
	handoverRetry = 10 * time.Millisecond
	t.Cleanup(func() { handoverRetry = 250 * time.Millisecond })
	e := newEnv(t)
	e.repo.Git("config", "user.name", "Test Author")
	e.mustCodex(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "startup"})
	first := e.owner()
	e.mustCodex(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": "s1", "turn_id": "t1", "prompt": "first"})
	e.mustCodex(map[string]any{"hook_event_name": Stop, "session_id": "s1", "turn_id": "t1", "last_assistant_message": "done"})
	e.mustCodex(map[string]any{"hook_event_name": SessionStart, "session_id": "s2", "source": "startup"})
	e.mustCodex(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": "s2", "turn_id": "t2", "prompt": "second"})
	second := e.owner()
	if second == first {
		t.Fatal("no handover")
	}
	e.codexHook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	if s := e.codexSession("s1"); s.Return == nil {
		t.Fatalf("s1 isn't returning: %+v", s)
	}
	e.lockWait = blockedWait
	out, _ := e.codexHook(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": "s1", "turn_id": "t3", "prompt": "back"})
	e.lockWait = 0
	if !strings.Contains(out, "wasn't recorded") || e.owner() != second || e.codexSession("s2").Lease == nil || e.turn(second).Open == nil {
		t.Fatalf("a busy session was taken over: %q", out)
	}
	e.mustCodex(map[string]any{"hook_event_name": Stop, "session_id": "s2", "turn_id": "t2", "last_assistant_message": "done"})
	e.codexHook(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": "s1", "turn_id": "t4", "prompt": "back again"})
	if e.owner() != first || e.codexSession("s2").Lease != nil || e.codexSession("s1").Lease == nil {
		t.Fatalf("owner %s", e.owner())
	}

	// s2, resumed by the daemon, returning, ends without a prompt: it
	// returns no longer, and its late prompt moves nothing.
	e.codexHook(map[string]any{"hook_event_name": SessionStart, "session_id": "s2", "source": "resume"})
	if s := e.codexSession("s2"); s.Return == nil {
		t.Fatalf("s2 isn't returning: %+v", s)
	}
	e.codexHook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s2"})
	if s := e.codexSession("s2"); s.Return != nil || s.Unbound == "" {
		t.Fatalf("s2 after its end: %+v", s)
	}
	if st, err := e.eng.Status(context.Background(), e.repo.Dir); err != nil || len(st.Returning) != 0 {
		t.Fatalf("status %+v %v", st, err)
	}
	e.codexHook(map[string]any{"hook_event_name": UserPromptSubmit, "session_id": "s2", "turn_id": "t5", "prompt": "late"})
	if e.owner() != first {
		t.Fatal("an ended return moved the checkout")
	}
}

// TestReturnPendingOwnerChange: a return finds the worktree's next
// owner change (B to C) committed but unfinished: it finishes that one
// first, then walks the whole history, and returns.
func TestReturnPendingOwnerChange(t *testing.T) {
	for _, step := range []string{"handover-commit", "handover-detach", "handover-attach"} {
		t.Run(step, func(t *testing.T) {
			e := newEnv(t)
			first, _ := twoConversations(e)
			e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
			if e.session("s1").Return == nil {
				t.Fatal("s1 isn't returning")
			}
			// s2's process becomes a third conversation, whose first
			// prompt stops after committing its handover.
			e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s3", "source": "clear"})
			e.eng.Fail = func(n string) error {
				if n == step {
					return errors.New("interrupted")
				}
				return nil
			}
			e.prompt("s3", "third")
			e.eng.Fail = nil
			if w, _ := e.eng.Worktree(e.wt); w.Handover == nil {
				t.Fatalf("not interrupted: %+v", w)
			}
			e.prompt("s1", "back")
			if e.owner() != first || e.session("s1").Lease == nil {
				t.Fatalf("owner %s, s1 %+v", e.owner(), e.session("s1"))
			}
			if got := userMessages(e, first); got[len(got)-1] != "back" {
				t.Fatalf("prompts %q", got)
			}
		})
	}
}

// TestReturnUnsettled: a returning session's prompt while its thread is
// being reverted, or while the worktree is reserved, is blocked (warned,
// unrecorded, the session still returning), not displaced.
func TestReturnUnsettled(t *testing.T) {
	handoverRetry = 10 * time.Millisecond
	t.Cleanup(func() { handoverRetry = 250 * time.Millisecond })
	for _, what := range []string{"own revert", "reserved"} {
		t.Run(what, func(t *testing.T) {
			e := newEnv(t)
			first, second := twoConversations(e)
			e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
			var undo func()
			switch what {
			case "own revert":
				dir, _ := e.eng.Store().ThreadDir(first)
				path := filepath.Join(dir, engine.RevertFile)
				if err := e.eng.Store().WriteJSON(path, map[string]string{"op": "op_x"}); err != nil {
					t.Fatal(err)
				}
				undo = func() {
					if err := e.eng.Store().RemoveFile(path); err != nil {
						t.Fatal(err)
					}
				}
			case "reserved":
				w, _ := e.eng.Worktree(e.wt)
				w.ReservedBy = "op_x"
				saveWorktree(t, e, w)
				undo = func() {
					w, _ := e.eng.Worktree(e.wt)
					w.ReservedBy = ""
					saveWorktree(t, e, w)
				}
			}
			e.lockWait = blockedWait
			out, _ := e.prompt("s1", "blocked")
			e.lockWait = 0
			if out == nil || !strings.Contains(out.SystemMessage, "hands this checkout back") {
				t.Fatalf("prompt: %+v", out)
			}
			if s := e.session("s1"); s.Return == nil || e.owner() != second {
				t.Fatalf("s1 %+v", s)
			}
			undo()
			e.prompt("s1", "now")
			if e.owner() != first {
				t.Fatalf("owner %s", e.owner())
			}
		})
	}
}

func saveWorktree(t *testing.T, e *env, w *engine.Worktree) {
	t.Helper()
	dir, err := e.eng.Store().WorktreeDir(w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.eng.Store().WriteJSON(filepath.Join(dir, engine.WorktreeFile), w); err != nil {
		t.Fatal(err)
	}
}

// TestReturnClaimed: a returning session that a shared fork's claim
// binds returns no longer: its prompt records in the fork.
func TestReturnClaimed(t *testing.T) {
	e := newEnv(t)
	_, second := twoConversations(e)
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s2", "reason": "other"})
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	if e.session("s1").Return == nil {
		t.Fatal("s1 isn't returning")
	}
	ctx := context.Background()
	f, err := e.eng.ForkThread(ctx, second, engine.ForkOptions{Share: true, Author: "Test Author"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.eng.ClaimCheckout(ctx, f.Thread.ID, e.repo.Dir); err != nil {
		t.Fatal(err)
	}
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	s := e.session("s1")
	if s.Thread != f.Thread.ID {
		t.Fatalf("the claim didn't bind s1: %+v", s)
	}
	if s.Return != nil || s.Shared != nil || s.Lease == nil {
		t.Fatalf("s1 bound to the fork: %+v", s)
	}
	e.prompt("s1", "in the fork")
	if got := userMessages(e, f.Thread.ID); got[len(got)-1] != "in the fork" || e.owner() != second {
		t.Fatalf("fork's prompts %q, owner %s", got, e.owner())
	}
}

// TestReturnPendingDetach: a manual detach of the worktree, interrupted
// after its owner was cleared, is finished by the return's prompt,
// which then finds the history broken: displaced, warned.
func TestReturnPendingDetach(t *testing.T) {
	e := newEnv(t)
	first, second := twoConversations(e)
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s2", "reason": "other"})
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	h, err := e.eng.Head(e.wt)
	if err != nil {
		t.Fatal(err)
	}
	w, _ := e.eng.Worktree(e.wt)
	w.Owner = ""
	w.PendingEvent = &engine.OwnerEvent{Thread: second, Kind: engine.EventDetach, Head: h.Seq, Time: time.Now(), Batch: "b_detach0pending"}
	saveWorktree(t, e, w)
	out, _ := e.prompt("s1", "lost")
	if out == nil || !strings.Contains(out.SystemMessage, "can't be handed back") {
		t.Fatalf("prompt: %+v", out)
	}
	if ev := finalEvent(e, second); ev.Kind != engine.EventDetach || ev.Batch != "b_detach0pending" {
		t.Fatalf("second thread ends with %+v", ev)
	}
	if s := e.session("s1"); s.Return != nil || slices.Contains(userMessages(e, first), "lost") {
		t.Fatalf("s1 %+v", s)
	}
}

// TestReturnClosing: a capture left unfinished in either thread blocks
// the return before anything is captured.
func TestReturnClosing(t *testing.T) {
	handoverRetry = 100 * time.Millisecond
	t.Cleanup(func() { handoverRetry = 250 * time.Millisecond })
	e := newEnv(t)
	first, second := twoConversations(e)
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	dir, _ := e.eng.Store().ThreadDir(first)
	path := filepath.Join(dir, engine.TurnFile)
	if err := e.eng.Store().WriteJSON(path, engine.Turn{Closing: &engine.Closing{Batch: "b_closing0test"}}); err != nil {
		t.Fatal(err)
	}
	e.lockWait = blockedWait
	out, errs := e.prompt("s1", "blocked")
	e.lockWait = 0
	if out == nil || !strings.Contains(out.SystemMessage, "being recorded") || e.owner() != second || e.session("s1").Return == nil {
		t.Fatalf("prompt: %+v %q", out, errs)
	}
}

// TestReturnInterruptedEnd: a SessionEnd after a return its prompt left
// at handover-commit, -session or -turn finishes the return, then ends the session as any:
// its lease released, its turn closed.
func TestReturnInterruptedEnd(t *testing.T) {
	for _, step := range []string{"handover-commit", "handover-session", "handover-turn"} {
		t.Run(step, func(t *testing.T) { returnInterruptedEnd(t, step) })
	}
}

func returnInterruptedEnd(t *testing.T, step string) {
	e := newEnv(t)
	first, _ := twoConversations(e)
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	e.eng.Fail = func(n string) error {
		if n == step {
			return errors.New("interrupted")
		}
		return nil
	}
	e.prompt("s1", "back")
	e.eng.Fail = nil
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
	if w, _ := e.eng.Worktree(e.wt); w.Handover != nil || w.Owner != first {
		t.Fatalf("worktree %+v", w)
	}
	if s := e.session("s1"); s.Return != nil || s.Lease != nil || s.Thread != first {
		t.Fatalf("s1 %+v", s)
	}
	if got := userMessages(e, first); got[len(got)-1] != "back" {
		t.Fatalf("prompts %q", got)
	}
	if tr := e.turn(first); tr.Open != nil {
		t.Fatalf("turn %+v", tr.Open)
	}
	// Nothing reopens it later.
	if _, err := e.eng.Sync(context.Background(), e.repo.Dir, engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}
	if tr := e.turn(first); tr.Open != nil {
		t.Fatalf("turn after a sync %+v", tr.Open)
	}
}

// TestReturnRetiresPredecessor: a continuation that starts returning (its
// thread lost the checkout to a new conversation) and takes its lease
// back at its first prompt retires the session it continues, whose late
// prompt then isn't recorded.
func TestReturnRetiresPredecessor(t *testing.T) {
	e := newEnv(t)
	first := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "text": "first"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s1"})
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s2", "source": "new"})
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s2", "text": "second"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s2"})
	e.mustEventWarned(map[string]any{"event": EventSessionStart, "session": "s3", "source": "startup", "continues": "s1"})
	if s := e.contractSession("s3"); s.Return == nil {
		t.Fatalf("s3 isn't returning: %+v", s)
	}
	e.mustEventWarned(map[string]any{"event": EventPrompt, "session": "s3", "text": "back"})
	if e.owner() != first {
		t.Fatalf("owner %s", e.owner())
	}
	if s := e.contractSession("s3"); s.Lease == nil {
		t.Fatalf("s3 %+v", s)
	}
	if s := e.contractSession("s1"); s.Lease != nil || !strings.Contains(s.Unbound, "continues it") {
		t.Fatalf("s1 not retired: %+v", s)
	}
	n := len(e.events(first))
	e.event(map[string]any{"event": EventPrompt, "session": "s1", "text": "late"})
	if len(e.events(first)) != n {
		t.Fatal("the predecessor's late prompt was recorded")
	}
}

// TestReturnRetiresReturningPredecessor: the session a returning
// continuation continues, itself resumed returning meanwhile, is retired
// as the continuation takes the checkout back: its late prompt isn't
// recorded, though the checkout is its thread's again.
func TestReturnRetiresReturningPredecessor(t *testing.T) {
	e := newEnv(t)
	first := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "text": "first"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s1"})
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s2", "source": "new"})
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s2", "text": "second"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s2"})
	e.mustEventWarned(map[string]any{"event": EventSessionStart, "session": "s1", "source": "resume"})
	if e.contractSession("s1").Return == nil {
		t.Fatal("s1 isn't returning")
	}
	e.mustEventWarned(map[string]any{"event": EventSessionStart, "session": "s3", "source": "startup", "continues": "s1"})
	e.mustEventWarned(map[string]any{"event": EventPrompt, "session": "s3", "text": "back"})
	if e.owner() != first {
		t.Fatalf("owner %s", e.owner())
	}
	if s := e.contractSession("s1"); s.Return != nil || s.Lease != nil || !strings.Contains(s.Unbound, "continues it") {
		t.Fatalf("s1 not retired: %+v", s)
	}
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s3"})
	n := len(e.events(first))
	e.event(map[string]any{"event": EventPrompt, "session": "s1", "text": "late"})
	if len(e.events(first)) != n {
		t.Fatal("the predecessor's late prompt was recorded")
	}
}

// TestReturnPredecessorElsewhere: a returning continuation whose
// predecessor holds a live lease on the thread in another process isn't
// handed the checkout: that lease blocks it, as it blocks any
// continuation.
func TestReturnPredecessorElsewhere(t *testing.T) {
	e := newEnv(t)
	e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "text": "first"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s1"})
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s2", "source": "new"})
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s2", "text": "second"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s2"})
	second := e.owner()
	e.mustEventWarned(map[string]any{"event": EventSessionStart, "session": "s3", "source": "startup", "continues": "s1"})
	// s1 is live again in another process.
	s1 := e.contractSession("s1")
	p2 := proc2
	s1.Lease, s1.Unbound = e.eng.NewLease(&p2), ""
	if err := e.eng.SaveSession(s1); err != nil {
		t.Fatal(err)
	}
	e.setAlive(proc2, true)
	e.lockWait = blockedWait
	e.event(map[string]any{"event": EventPrompt, "session": "s3", "text": "back"})
	if e.owner() != second {
		t.Fatalf("the checkout went back past a live predecessor elsewhere: owner %s", e.owner())
	}
	if s := e.contractSession("s1"); s.Lease == nil {
		t.Fatalf("s1's live lease was taken: %+v", s)
	}
}
