package hooks

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/proc"
)

// pendingOn makes s2 a new conversation pending on the thread s1's first
// prompt made, which it returns.
func pendingOn(t *testing.T, e *env) string {
	t.Helper()
	e.start("s1")
	e.prompt("s1", "first")
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
	e.start("s2")
	s := e.session("s2")
	if s.Handover == "" || s.Thread == "" {
		t.Fatalf("s2 isn't pending: %+v", s)
	}
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s2", "reason": "other"})
	return s.Thread
}

func (e *env) deleteThread(thread string) {
	e.t.Helper()
	if _, err := e.eng.DeleteThread(context.Background(), thread, true); err != nil {
		e.t.Fatal(err)
	}
}

// TestPendingAfterDelete: a new conversation whose pending thread was
// deleted binds afresh when it resumes, unless a revert had revoked it:
// that one stays revoked, its tools denied. A session the delete left
// no record on (an older binary's delete) is displaced, as before.
func TestPendingAfterDelete(t *testing.T) {
	t.Run("current", func(t *testing.T) {
		e := newEnv(t)
		th := pendingOn(t, e)
		e.deleteThread(th)
		// The delete took the checkout with it: the folder asks to be
		// adopted again, so binding afresh records it anew.
		e.repo.Write(engine.SettingsFile, `{"adopt": true}`+"\n", 0o644)
		out, _ := e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s2", "source": "resume"})
		s := e.session("s2")
		if s.Thread == "" || s.Thread == th || s.Unbound != "" || s.Lease == nil || s.Deleted != nil {
			t.Fatalf("s2 wasn't bound afresh: %+v (%+v)", s, out)
		}
		if out != nil && strings.Contains(out.SystemMessage, "isn't recorded") {
			t.Fatalf("told it isn't recorded: %+v", out)
		}
	})
	t.Run("revoked", func(t *testing.T) {
		e := newEnv(t)
		th := pendingOn(t, e)
		e.setEpoch(th, 1)
		e.deleteThread(th)
		out, _ := e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s2", "source": "resume"})
		if out == nil || out.HookSpecificOutput == nil || !strings.Contains(out.HookSpecificOutput.AdditionalContext, "revoked") {
			t.Fatalf("not told it was revoked: %+v", out)
		}
		if s := e.session("s2"); s.Thread != th || s.Lease != nil {
			t.Fatalf("s2: %+v", s)
		}
		out, _ = e.pre("s2", "t1", "Write")
		if out == nil || out.HookSpecificOutput == nil || !strings.Contains(out.HookSpecificOutput.PermissionDecisionReason, "revoked") {
			t.Fatalf("its tool wasn't denied: %+v", out)
		}
	})
	t.Run("revoked, then an old copy back", func(t *testing.T) {
		// A copy of the thread from before the revert, pulled back
		// after the delete, revives nothing: made here by writing the
		// thread's record back at epoch 0.
		e := newEnv(t)
		th := pendingOn(t, e)
		saved, err := e.eng.Thread(th)
		if err != nil {
			t.Fatal(err)
		}
		e.setEpoch(th, 1)
		e.deleteThread(th)
		dir, err := e.eng.Store().ThreadDir(th)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.eng.Store().WriteJSON(filepath.Join(dir, engine.ThreadFile), saved); err != nil {
			t.Fatal(err)
		}
		out, _ := e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s2", "source": "resume"})
		if out == nil || out.HookSpecificOutput == nil || !strings.Contains(out.HookSpecificOutput.AdditionalContext, "revoked") {
			t.Fatalf("not told it was revoked: %+v", out)
		}
	})
	t.Run("no record", func(t *testing.T) {
		e := newEnv(t)
		th := pendingOn(t, e)
		e.deleteThread(th)
		s := e.session("s2")
		s.Deleted = nil
		if err := e.eng.SaveSession(s); err != nil {
			t.Fatal(err)
		}
		out, _ := e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s2", "source": "resume"})
		if out == nil || !strings.Contains(out.SystemMessage, "is gone") {
			t.Fatalf("not displaced: %+v", out)
		}
		if s := e.session("s2"); s.Thread != th || s.Unbound == "" {
			t.Fatalf("s2: %+v", s)
		}
	})
	t.Run("continued", func(t *testing.T) {
		// A continuation of the revoked session, under a new ID, is
		// revoked too: it carries what the delete left.
		start := func(e *env, session, continues string) Result {
			e.t.Helper()
			res, _ := e.event(map[string]any{"event": EventSessionStart, "session": session, "source": "startup", "continues": continues})
			return res
		}
		e := newEnv(t)
		thread := e.bindContract("s1")
		e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "text": "hello"})
		e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s1"})
		start(e, "s2", "")
		pending := e.contractSession("s2")
		if pending.Handover == "" || pending.Thread != thread {
			t.Fatalf("s2 isn't pending: %+v", pending)
		}
		e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s2"})
		e.setEpoch(thread, 1)
		e.deleteThread(thread)
		res := start(e, "s3", "s2")
		if !strings.Contains(res.Context, "revoked") {
			t.Fatalf("the continuation isn't revoked: %+v", res)
		}
		if s := e.contractSession("s3"); s.Thread != thread || s.Lease != nil || !engine.Revoked(s, nil) {
			t.Fatalf("s3: %+v", s)
		}
	})
	t.Run("revoked before displaced", func(t *testing.T) {
		// Revoked between resume's locks and displaced's: told so, its
		// record left as it was.
		e := newEnv(t)
		th := pendingOn(t, e)
		e.setEpoch(th, 1)
		before := e.session("s2")
		h := &handler{ctx: context.Background(), eng: e.eng, ad: ClaudeCode, stderr: io.Discard,
			ev:   &Event{V: ContractVersion, Agent: Agent, Event: EventSessionStart, Session: "s2", Source: "resume", Cwd: e.repo.Dir},
			opts: Options{FindAgent: func() *proc.Process { p := proc1; return &p }}}
		if err := h.displaced(th); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(h.res.Context, "revoked") {
			t.Fatalf("not told it was revoked: %+v", h.res)
		}
		if s := e.session("s2"); s.Handover != before.Handover || s.Unbound != before.Unbound {
			t.Fatalf("s2 changed: %+v", s)
		}
	})
}
