package hooks

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func denied(out *Output) bool {
	return out != nil && out.HookSpecificOutput != nil && out.HookSpecificOutput.PermissionDecision == "deny"
}

// A second live session in a checkout is told to make a workspace, and
// marked shared: by default it runs unrecorded, and with
// "shared_checkout": "deny" its tools are denied, in its own process
// only, until a SessionStart binds it.
func TestSharedSession(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	thread := e.owner()
	p := proc2
	e.agent = &p
	out, _ := e.start("s2")
	if out == nil || !strings.Contains(out.SystemMessage, "another live session (s1, claude-code) is recording thread "+thread) ||
		!strings.Contains(out.SystemMessage, "run `pair-tree workspace add` in "+e.repo.Dir+" and start Claude Code") ||
		out.HookSpecificOutput != nil {
		t.Fatalf("SessionStart s2: %+v", out)
	}
	sh := e.session("s2").Shared
	if sh == nil || sh.With != "s1" || sh.Agent != "claude-code" || sh.Thread != thread || sh.Checkout != e.co || sh.PID != proc2.PID || sh.Start != proc2.Start {
		t.Fatalf("shared %+v", sh)
	}
	st, err := e.eng.Status(context.Background(), e.repo.Dir)
	if err != nil || len(st.Shared) != 1 || st.Shared[0].ID != "s2" {
		t.Fatalf("status %+v %v", st, err)
	}
	// warn (the default): its tools run.
	if out, _ := e.pre("s2", "toolu_1", "Bash"); out != nil {
		t.Fatalf("PreToolUse in warn mode: %+v", out)
	}

	e.repo.Write(".pairtree/settings.json", `{"shared_checkout": "deny"}`, 0o644)
	out, _ = e.pre("s2", "toolu_2", "Read")
	if !denied(out) || !strings.Contains(out.HookSpecificOutput.PermissionDecisionReason, "pair-tree workspace add") {
		t.Fatalf("PreToolUse in deny mode: %+v", out)
	}
	// Whatever folder the tool runs in.
	out, _ = e.hook(map[string]any{"hook_event_name": PreToolUse, "session_id": "s2", "tool_use_id": "toolu_3",
		"tool_name": "Bash", "tool_input": map[string]any{}, "cwd": t.TempDir()})
	if !denied(out) {
		t.Fatalf("PreToolUse elsewhere: %+v", out)
	}
	// Not from another process (the same session resumed there).
	p1 := proc1
	e.agent = &p1
	if out, _ := e.pre("s2", "toolu_4", "Bash"); denied(out) {
		t.Fatalf("another process was denied: %+v", out)
	}
	// The holder's tools run.
	if out, _ := e.pre("s1", "toolu_5", "Bash"); denied(out) {
		t.Fatalf("the holder was denied: %+v", out)
	}
	e.post("s1", "toolu_5", "Bash")

	// A third session, refused in deny mode, is told in its context.
	e.agent = &p
	out, _ = e.start("s3")
	if out == nil || out.HookSpecificOutput == nil || !strings.Contains(out.HookSpecificOutput.AdditionalContext, "blocks this session's tools") {
		t.Fatalf("SessionStart s3: %+v", out)
	}

	// Once the holder ends, a SessionStart binds it, and it may work.
	e.agent = &p1
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "exit"})
	e.agent = &p
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s2", "source": "resume"})
	if s := e.session("s2"); s.Lease == nil || s.Shared != nil {
		t.Fatalf("s2 %+v", s)
	}
	if out, _ := e.pre("s2", "toolu_6", "Bash"); denied(out) {
		t.Fatalf("a bound session was denied: %+v", out)
	}
}

// An unknown shared_checkout value warns and counts as "warn".
func TestSharedSessionBadSetting(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	p := proc2
	e.agent = &p
	e.start("s2")
	e.repo.Write(".pairtree/settings.json", `{"shared_checkout": "block"}`, 0o644)
	out, errs := e.pre("s2", "toolu_1", "Bash")
	if denied(out) || !strings.Contains(errs, "shared_checkout") {
		t.Fatalf("PreToolUse: %+v %q", out, errs)
	}
}

// In strict mode, a process running a session whose live lease names
// another process (it was resumed there) has its tools denied.
func TestSharedDisplacedProcess(t *testing.T) {
	e := newEnv(t)
	e.repo.Write(".pairtree/settings.json", `{"shared_checkout": "deny"}`, 0o644)
	e.start("s1")
	p := proc2
	e.agent = &p
	e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume"})
	if s := e.session("s1"); s.Lease == nil || s.Lease.PID != proc2.PID {
		t.Fatalf("s1 %+v", s)
	}
	if out, _ := e.pre("s1", "toolu_1", "Bash"); denied(out) {
		t.Fatalf("the lease's process was denied: %+v", out)
	}
	e.post("s1", "toolu_1", "Bash")
	p1 := proc1
	e.agent = &p1
	if out, _ := e.pre("s1", "toolu_2", "Bash"); !denied(out) {
		t.Fatalf("the displaced process wasn't denied: %+v", out)
	}
}

// In strict mode, a bound session whose lease another session took is
// denied from its first tool, and records again once the thread is free.
func TestSharedLostLease(t *testing.T) {
	e := newEnv(t)
	e.repo.Write(".pairtree/settings.json", `{"shared_checkout": "deny"}`, 0o644)
	e.start("s1")
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
	p2 := proc2
	e.agent = &p2
	e.start("s2")
	if s := e.session("s2"); s.Lease == nil {
		t.Fatalf("s2 %+v", s)
	}
	p1 := proc1
	e.agent = &p1
	if out, _ := e.pre("s1", "toolu_1", "Bash"); !denied(out) {
		t.Fatalf("first tool after losing the lease: %+v", out)
	}
	if s := e.session("s1"); s.Shared == nil || s.Shared.Checkout != e.co {
		t.Fatalf("s1 %+v", s)
	}
	e.agent = &p2
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s2", "reason": "exit"})
	e.agent = &p1
	if out, _ := e.pre("s1", "toolu_2", "Bash"); denied(out) {
		t.Fatalf("denied once the thread is free: %+v", out)
	}
	if s := e.session("s1"); s.Lease == nil || s.Shared != nil {
		t.Fatalf("s1 %+v", s)
	}
}

// In strict mode, a bound session resumed from outside its checkout
// while another session holds its thread is marked with its own
// checkout, so its tools are denied wherever they run.
func TestSharedResumedElsewhere(t *testing.T) {
	e := newEnv(t)
	e.repo.Write(".pairtree/settings.json", `{"shared_checkout": "deny"}`, 0o644)
	e.start("s1")
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s1", "reason": "other"})
	p2 := proc2
	e.agent = &p2
	e.start("s2")
	p1 := proc1
	e.agent = &p1
	elsewhere := t.TempDir()
	out, _ := e.hook(map[string]any{"hook_event_name": SessionStart, "session_id": "s1", "source": "resume", "cwd": elsewhere})
	if out == nil || out.HookSpecificOutput == nil || !strings.Contains(out.HookSpecificOutput.AdditionalContext, "blocks this session's tools") {
		t.Fatalf("SessionStart s1: %+v", out)
	}
	if s := e.session("s1"); s.Shared == nil || s.Shared.Checkout != e.co {
		t.Fatalf("s1 %+v", s)
	}
	// It keeps the folder this start ran in, not its first one's.
	real, _ := filepath.EvalSymlinks(elsewhere)
	if ss, err := e.eng.ListSessions(); err != nil || len(ss) != 2 || ss[0].ID != "s1" || ss[0].Dir != real || ss[0].Folder != real || ss[0].Project != "" {
		t.Fatalf("sessions %+v %v", ss, err)
	}
	out, _ = e.hook(map[string]any{"hook_event_name": PreToolUse, "session_id": "s1", "tool_use_id": "toolu_1",
		"tool_name": "Bash", "tool_input": map[string]any{}, "cwd": elsewhere})
	if !denied(out) {
		t.Fatalf("PreToolUse elsewhere: %+v", out)
	}
}

// A refused session that ends no longer counts as sharing the checkout,
// even if its process lives on.
func TestSharedSessionEnds(t *testing.T) {
	e := newEnv(t)
	e.start("s1")
	p := proc2
	e.agent = &p
	e.start("s2")
	if e.session("s2").Shared == nil {
		t.Fatal("s2 isn't shared")
	}
	e.hook(map[string]any{"hook_event_name": SessionEnd, "session_id": "s2", "reason": "exit"})
	if sh := e.session("s2").Shared; sh != nil {
		t.Fatalf("s2 still shared: %+v", sh)
	}
	st, err := e.eng.Status(context.Background(), e.repo.Dir)
	if err != nil || len(st.Shared) != 0 {
		t.Fatalf("status %+v %v", st.Shared, err)
	}
}
