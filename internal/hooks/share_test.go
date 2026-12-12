package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/proc"
)

// TestSharedFork: a claim binds the next session started in the
// checkout to a shared fork, which records there as a guest, with its
// transcript as context; the claim is used once; a session after /clear
// in the same process stays the fork's; undoing the fork's edits puts
// the files back.
func TestSharedFork(t *testing.T) {
	e := newEnv(t)
	owner := e.bindContract("s0")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s0", "turn": "p0", "text": "owner's prompt"})
	e.mustEvent(map[string]any{"event": EventTurnEnd, "session": "s0", "reply": "owner's reply"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s0"})
	ctx := context.Background()

	f, err := e.eng.ForkThread(ctx, owner, engine.ForkOptions{Share: true, Author: "Test Author"})
	if err != nil {
		t.Fatal(err)
	}
	fork := f.Thread.ID
	if len(f.Worktrees) != 0 || len(f.Thread.Shares) != 1 || f.Thread.Shares[0] != e.wt {
		t.Fatalf("shared fork: %+v %+v", f.Worktrees, f.Thread)
	}
	if _, err := e.eng.ClaimCheckout(ctx, fork, e.repo.Dir); err != nil {
		t.Fatal(err)
	}

	// The claimed session binds to the fork, with its transcript.
	res, errs := e.event(map[string]any{"event": EventSessionStart, "session": "s1", "source": "startup"})
	if errs != "" || !strings.Contains(res.Context, "shared fork of thread") || !strings.Contains(res.Context, "as they are now") ||
		!strings.Contains(res.Context, "owner's prompt") {
		t.Fatalf("start: %+v %q", res, errs)
	}
	if s := e.contractSession("s1"); s.Thread != fork || s.Lease == nil {
		t.Fatalf("s1: %+v", s)
	}
	co := e.co
	if c, err := e.eng.ClaimAt(co); err != nil || c != nil {
		t.Fatalf("claim left: %+v %v", c, err)
	}

	// Its tools record in the checkout as its guest edits.
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "fork's prompt"})
	seq := promptSeq(t, e, fork, "fork's prompt")
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s1", "call": "c1", "tool": "bash"})
	e.repo.Write("fork.txt", "fork\n", 0o644)
	e.repo.Write("a.txt", "a\nfork\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "c1", "tool": "bash", "outcome": OutcomeCompleted})
	for _, p := range []string{"fork.txt", "a.txt"} {
		ed := e.lastEdit(e.wt, p)
		if ed.Thread != fork || !ed.Guest || ed.Event == nil || *ed.Event != seq {
			t.Fatalf("%s: %+v", p, ed)
		}
	}
	if o := e.ownerOf(e.wt); o != owner {
		t.Fatalf("owner %q, want %q", o, owner)
	}
	e.mustEvent(map[string]any{"event": EventTurnEnd, "session": "s1", "reply": "fork's reply"})

	// After /clear in the same process, the new session is a new
	// conversation: it doesn't follow the fork without a new claim, but
	// binds to the owner, pending a thread of its own.
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s2", "source": "clear"})
	if s := e.contractSession("s2"); s.Thread != owner || s.Lease == nil || s.Handover == "" {
		t.Fatalf("after /clear: %+v", s)
	}
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s2"})

	// Without a claim, a new session in another process binds to the
	// owner.
	p2 := proc2
	e.agent = &p2
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s3", "source": "startup"})
	if s := e.contractSession("s3"); s.Thread != owner {
		t.Fatalf("s3 bound to %q, want the owner %q", s.Thread, owner)
	}
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s3"})
	p1 := proc1
	e.agent = &p1

	// A claim can't be used while another live session records the
	// fork: it stays, with a warning.
	if _, err := e.eng.ClaimCheckout(ctx, fork, e.repo.Dir); err != nil {
		t.Fatal(err)
	}
	p3 := proc.Process{PID: 1003, Start: "300"}
	e.setAlive(p3, true)
	e.agent = &p3
	res, _ = e.event(map[string]any{"event": EventSessionStart, "session": "s4", "source": "startup"})
	if !strings.Contains(res.Warning, "wasn't used") {
		t.Fatalf("busy claim: %+v", res)
	}
	if c, err := e.eng.ClaimAt(co); err != nil || c == nil {
		t.Fatalf("claim gone: %+v %v", c, err)
	}
	e.agent = &p1

	// Undo the fork's edits.
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s2"})
	u, err := e.eng.UndoGuestEdits(ctx, fork, engine.UndoOptions{Author: "Test Author"})
	if err != nil || u.Refused() || len(u.Worktrees) != 1 || len(u.Worktrees[0].Edits) != 2 {
		t.Fatalf("undo: %+v %v", u, err)
	}
	if _, err := os.Stat(e.repo.Path("fork.txt")); err == nil {
		t.Fatal("fork.txt is still there after the undo")
	}
	if b, err := os.ReadFile(e.repo.Path("a.txt")); err != nil || string(b) != "a\n" {
		t.Fatalf("a.txt after the undo: %q %v", b, err)
	}
	if ed := e.lastEdit(e.wt, "a.txt"); ed.Thread != fork || !ed.Guest || ed.Origin != engine.OriginRevert || len(ed.Undo) != 1 {
		t.Fatalf("undo edit: %+v", ed)
	}
}

// TestClaimExpires: an expired claim is removed by the next session
// start, which binds to the owner.
func TestClaimExpires(t *testing.T) {
	e := newEnv(t)
	owner := e.bindContract("s0")
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s0"})
	ctx := context.Background()
	f, err := e.eng.ForkThread(ctx, owner, engine.ForkOptions{Share: true, Author: "Test Author"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.eng.ClaimCheckout(ctx, f.Thread.ID, e.repo.Dir); err != nil {
		t.Fatal(err)
	}
	e.advance(engine.ClaimTTL + time.Second)
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s1", "source": "startup"})
	if s := e.contractSession("s1"); s.Thread != owner {
		t.Fatalf("s1 bound to %q, want the owner %q", s.Thread, owner)
	}
	co := e.co
	if c, err := e.eng.ClaimAt(co); err != nil || c != nil {
		t.Fatalf("expired claim left: %+v %v", c, err)
	}
}

// TestClaimBindsUnboundSession: a session left unbound (another session
// took its thread) is bound by a claim when it starts again.
func TestClaimBindsUnboundSession(t *testing.T) {
	e := newEnv(t)
	owner := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s1"})
	p2 := proc2
	e.agent = &p2
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s2", "source": "startup"})
	p1 := proc1
	e.agent = &p1
	e.event(map[string]any{"event": EventSessionStart, "session": "s1", "source": "resume"})
	if s := e.contractSession("s1"); s.Unbound == "" || s.Thread != owner {
		t.Fatalf("s1 after the resume: %+v", s)
	}
	ctx := context.Background()
	f, err := e.eng.ForkThread(ctx, owner, engine.ForkOptions{Share: true, Author: "Test Author"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.eng.ClaimCheckout(ctx, f.Thread.ID, e.repo.Dir); err != nil {
		t.Fatal(err)
	}
	e.event(map[string]any{"event": EventSessionStart, "session": "s1", "source": "resume"})
	if s := e.contractSession("s1"); s.Thread != f.Thread.ID || s.Unbound != "" || s.Lease == nil {
		t.Fatalf("s1 with a claim: %+v", s)
	}
	if c, err := e.eng.ClaimAt(e.co); err != nil || c != nil {
		t.Fatalf("claim left: %+v %v", c, err)
	}
}

// TestClaimKeepsRevocation: a session revoked by a revert of its thread
// can't take a claim for another.
func TestClaimKeepsRevocation(t *testing.T) {
	e := newEnv(t)
	owner := e.bindContract("s1")
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s1"})
	p2 := proc2
	e.agent = &p2
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s2", "source": "startup"})
	p1 := proc1
	e.agent = &p1
	e.event(map[string]any{"event": EventSessionStart, "session": "s1", "source": "resume"})
	e.agent = &p2
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s2"})
	ctx := context.Background()
	one := int64(1)
	if _, err := e.eng.Revert(ctx, owner, engine.RevertOptions{To: &one, Author: "Test Author"}); err != nil {
		t.Fatal(err)
	}
	f, err := e.eng.ForkThread(ctx, owner, engine.ForkOptions{Share: true, Author: "Test Author"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.eng.ClaimCheckout(ctx, f.Thread.ID, e.repo.Dir); err != nil {
		t.Fatal(err)
	}
	e.agent = &p1
	e.event(map[string]any{"event": EventSessionStart, "session": "s1", "source": "resume"})
	if s := e.contractSession("s1"); s.Thread != owner || s.Lease != nil {
		t.Fatalf("a revoked session took the claim: %+v", s)
	}
	if c, err := e.eng.ClaimAt(e.co); err != nil || c == nil {
		t.Fatalf("claim: %+v %v", c, err)
	}
}

// TestClaimKeepsRevocationSameFork: a fork's session revoked by the
// fork's revert binds nowhere, the owner included, even with a claim
// for that fork.
func TestClaimKeepsRevocationSameFork(t *testing.T) {
	e := newEnv(t)
	owner := e.bindContract("s0")
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s0"})
	ctx := context.Background()
	f, err := e.eng.ForkThread(ctx, owner, engine.ForkOptions{Share: true, Author: "Test Author"})
	if err != nil {
		t.Fatal(err)
	}
	fork := f.Thread.ID
	claim := func() {
		t.Helper()
		if _, err := e.eng.ClaimCheckout(ctx, fork, e.repo.Dir); err != nil {
			t.Fatal(err)
		}
	}
	claim()
	e.event(map[string]any{"event": EventSessionStart, "session": "s1", "source": "startup"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s1"})
	claim()
	p2 := proc2
	e.agent = &p2
	e.event(map[string]any{"event": EventSessionStart, "session": "s2", "source": "startup"})
	if s := e.contractSession("s2"); s.Thread != fork {
		t.Fatalf("s2: %+v", s)
	}
	p1 := proc1
	e.agent = &p1
	e.event(map[string]any{"event": EventSessionStart, "session": "s1", "source": "resume"})
	if s := e.contractSession("s1"); s.Unbound == "" || s.Thread != fork {
		t.Fatalf("s1 after the resume: %+v", s)
	}
	e.agent = &p2
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s2"})
	one := int64(1)
	if _, err := e.eng.Revert(ctx, fork, engine.RevertOptions{To: &one, Author: "Test Author"}); err != nil {
		t.Fatal(err)
	}
	claim()
	e.agent = &p1
	res, _ := e.event(map[string]any{"event": EventSessionStart, "session": "s1", "source": "resume"})
	if s := e.contractSession("s1"); s.Lease != nil || s.Thread != fork || !strings.Contains(res.Context, "revert") {
		t.Fatalf("a revoked session bound again: %+v %+v", s, res)
	}
}

// TestClaimRevokedMeanwhile: a fork's session whose fork is reverted
// (and whose claim goes) while its start runs doesn't fall back to the
// owner.
func TestClaimRevokedMeanwhile(t *testing.T) {
	e := newEnv(t)
	owner := e.bindContract("s0")
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s0"})
	ctx := context.Background()
	f, err := e.eng.ForkThread(ctx, owner, engine.ForkOptions{Share: true, Author: "Test Author"})
	if err != nil {
		t.Fatal(err)
	}
	fork := f.Thread.ID
	claim := func() {
		t.Helper()
		if _, err := e.eng.ClaimCheckout(ctx, fork, e.repo.Dir); err != nil {
			t.Fatal(err)
		}
	}
	claim()
	e.event(map[string]any{"event": EventSessionStart, "session": "s1", "source": "startup"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s1"})
	claim()
	p2 := proc2
	e.agent = &p2
	e.event(map[string]any{"event": EventSessionStart, "session": "s2", "source": "startup"})
	p1 := proc1
	e.agent = &p1
	e.event(map[string]any{"event": EventSessionStart, "session": "s1", "source": "resume"})
	if s := e.contractSession("s1"); s.Unbound == "" || s.Thread != fork {
		t.Fatalf("s1 after the resume: %+v", s)
	}
	e.agent = &p2
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s2"})
	claim()
	// The start finds the session unrevoked and the claim there; then,
	// before it binds, the fork is reverted and the claim goes.
	data, err := json.Marshal(map[string]any{"v": ContractVersion, "agent": testAgent, "cwd": e.repo.Dir,
		"event": EventSessionStart, "session": "s1", "source": "resume"})
	if err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	RunEvent(ctx, e.eng, bytes.NewReader(data), &out, &errb, Options{FindAgent: func() *proc.Process {
		one := int64(1)
		if _, err := e.eng.Revert(ctx, fork, engine.RevertOptions{To: &one, Author: "Test Author"}); err != nil {
			t.Error(err)
		}
		path, err := e.eng.Store().ClaimPath(e.co)
		if err != nil {
			t.Error(err)
		}
		if err := os.Remove(path); err != nil {
			t.Error(err)
		}
		return &p1
	}})
	if s := e.contractSession("s1"); s.Lease != nil || s.Thread != fork {
		t.Fatalf("a revoked session bound to the owner: %+v; %s %s", s, out.String(), errb.String())
	}
}
