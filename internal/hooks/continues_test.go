package hooks

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
)

// TestEventContinues replays a conversation that goes on under a new
// session ID (session.start's continues): the new ID takes the old one's
// place in its thread, lease and open turn included, and the old ID's
// late events record nothing.
func TestEventContinues(t *testing.T) {
	e := newEnv(t)
	e.repo.Git("config", "user.name", "Test Author")
	var thread string
	e.replayEvents("continues", func(i int, line map[string]any) {
		if line["event"] == EventSessionStart && line["session"] == "s-first" {
			thread = e.owner()
		}
		if line["event"] == EventSessionStart && line["session"] == "s-second" {
			first, second := e.contractSession("s-first"), e.contractSession("s-second")
			if first.Lease != nil || first.Unbound == "" || first.Thread != thread {
				t.Fatalf("s-first after its continuation started: %+v", first)
			}
			if second.Thread != thread || second.Epoch != first.Epoch || second.Checkout != first.Checkout || second.Continues != "s-first" ||
				second.Label != "Write one file" || second.LabelNext || second.Handover != "" || second.Lease == nil || second.Unbound != "" {
				t.Fatalf("s-second: %+v", second)
			}
			if tr := e.turn(thread); tr.Open != nil {
				t.Fatalf("s-first's turn is still open: %+v", tr.Open)
			}
		}
	})
	if e.owner() != thread {
		t.Fatalf("the continuation handed the worktree over to %s", e.owner())
	}
	p2 := promptSeq(t, e, thread, "Write another")
	if eds := e.edits()["two.txt"]; len(eds) != 1 || eds[0].Author != piAuthor("model-a") || eds[0].Thread != thread || *eds[0].Event != p2 {
		t.Fatalf("two.txt: %+v", eds)
	}
	got := strings.Join(threadMessages(e, thread), "|")
	if got != "user: Write one file|user: Write another|agent: Wrote two.txt." {
		t.Fatalf("messages %q", got)
	}
	if tr := e.turn(thread); tr.Open != nil || len(tr.Windows) != 0 {
		t.Fatalf("turn after the end: %+v", tr)
	}
}

// TestEventContinuesRules: what a continuation's predecessor decides.
func TestEventContinuesRules(t *testing.T) {
	start := func(e *env, session, continues string) Result {
		e.t.Helper()
		res, _ := e.event(map[string]any{"event": EventSessionStart, "session": session, "source": "startup", "continues": continues})
		return res
	}
	prompted := func(t *testing.T) (*env, string) {
		e := newEnv(t)
		thread := e.bindContract("s1")
		e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "text": "hello"})
		return e, thread
	}

	t.Run("unknown", func(t *testing.T) {
		e, thread := prompted(t)
		e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s1"})
		start(e, "s2", "nope")
		if s := e.contractSession("s2"); s.Thread != thread || s.Handover == "" || s.Continues != "" {
			t.Fatalf("an unknown predecessor: %+v", s)
		}
	})
	t.Run("itself", func(t *testing.T) {
		e, _ := prompted(t)
		e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s1"})
		start(e, "s2", "s2")
		if s := e.contractSession("s2"); s.Handover == "" || s.Continues != "" {
			t.Fatalf("continuing itself: %+v", s)
		}
	})
	t.Run("pending", func(t *testing.T) {
		e, thread := prompted(t)
		e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s1"})
		start(e, "s2", "")
		pending := e.contractSession("s2").Handover
		e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s2"})
		start(e, "s3", "s2")
		s := e.contractSession("s3")
		if s.Thread != thread || s.Handover == "" || s.Handover == pending || s.Continues != "" {
			t.Fatalf("continuing a pending session: %+v", s)
		}
	})
	t.Run("known", func(t *testing.T) {
		// A session with a record of its own ignores continues.
		e, thread := prompted(t)
		e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s1"})
		start(e, "s2", "")
		start(e, "s2", "s1")
		if s := e.contractSession("s2"); s.Continues != "" || s.Thread != thread || s.Handover == "" {
			t.Fatalf("a known session: %+v", s)
		}
		if s := e.contractSession("s1"); s.Unbound != "" {
			t.Fatalf("s1 was taken over: %+v", s)
		}
	})
	t.Run("revoked", func(t *testing.T) {
		e, thread := prompted(t)
		to := promptEvent(e, thread, "hello")
		if _, err := e.eng.Revert(context.Background(), thread, engine.RevertOptions{To: &to}); err != nil {
			t.Fatal(err)
		}
		res := start(e, "s2", "s1")
		if !strings.Contains(res.Context, "revoked") {
			t.Fatalf("a revoked predecessor's continuation: %+v", res)
		}
		if s := e.contractSession("s2"); s.Lease != nil || s.Thread != thread {
			t.Fatalf("s2: %+v", s)
		}
		res, _ = e.event(map[string]any{"event": EventToolStart, "session": "s2", "call": "c1", "tool": "edit"})
		if !strings.Contains(res.Deny, "revoked") {
			t.Fatalf("its tool: %+v", res)
		}
	})
	t.Run("pending revoked", func(t *testing.T) {
		e, thread := prompted(t)
		e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s1"})
		start(e, "s2", "")
		if e.contractSession("s2").Handover == "" {
			t.Fatal("s2 isn't pending")
		}
		to := promptEvent(e, thread, "hello")
		if _, err := e.eng.Revert(context.Background(), thread, engine.RevertOptions{To: &to}); err != nil {
			t.Fatal(err)
		}
		e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s2"})
		res := start(e, "s3", "s2")
		if !strings.Contains(res.Context, "revoked") {
			t.Fatalf("a revoked pending predecessor's continuation: %+v", res)
		}
	})
	t.Run("live elsewhere", func(t *testing.T) {
		e, thread := prompted(t)
		other := proc2
		e.agent = &other
		res := start(e, "s2", "s1")
		if !strings.Contains(res.Warning, "another live session (s1,") {
			t.Fatalf("a predecessor live in another process: %+v", res)
		}
		if s := e.contractSession("s1"); s.Lease == nil || s.Unbound != "" {
			t.Fatalf("s1 lost its lease: %+v", s)
		}
		if s := e.contractSession("s2"); s.Lease != nil || s.Thread != thread || s.Shared == nil {
			t.Fatalf("s2: %+v", s)
		}
	})
	t.Run("stale", func(t *testing.T) {
		e, thread := prompted(t)
		e.setAlive(proc1, false)
		other := proc2
		e.agent = &other
		e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s2", "source": "resume", "continues": "s1"})
		if s := e.contractSession("s2"); s.Lease == nil || s.Lease.PID != proc2.PID || s.Thread != thread {
			t.Fatalf("s2: %+v", s)
		}
		if s := e.contractSession("s1"); s.Lease != nil || s.Unbound == "" {
			t.Fatalf("s1: %+v", s)
		}
	})
	t.Run("displaced", func(t *testing.T) {
		e, thread := prompted(t)
		// A new conversation takes the checkout over.
		e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s2", "source": "new"})
		e.mustEvent(map[string]any{"event": EventPrompt, "session": "s2", "text": "another"})
		e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s2"})
		if e.owner() == thread {
			t.Fatal("no handover")
		}
		rehandle(e)
		res := start(e, "s3", "s1")
		if !strings.Contains(res.Warning, "isn't recorded") || !strings.Contains(res.Warning, thread) || !strings.Contains(res.Warning, "by hand") {
			t.Fatalf("a displaced predecessor's continuation: %+v", res)
		}
		if s := e.contractSession("s3"); s.Thread != thread || s.Lease != nil || s.Unbound == "" || s.Return != nil {
			t.Fatalf("s3: %+v", s)
		}
	})
	t.Run("returning", func(t *testing.T) {
		e, thread := prompted(t)
		e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s2", "source": "new"})
		e.mustEvent(map[string]any{"event": EventPrompt, "session": "s2", "text": "another"})
		e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s2"})
		res := start(e, "s3", "s1")
		if !strings.Contains(res.Warning, "hands the checkout back to thread "+thread) {
			t.Fatalf("a displaced predecessor's continuation: %+v", res)
		}
		if s := e.contractSession("s3"); s.Thread != thread || s.Return == nil || s.Lease != nil {
			t.Fatalf("s3: %+v", s)
		}
		e.event(map[string]any{"event": EventPrompt, "session": "s3", "text": "back"})
		if e.owner() != thread || e.contractSession("s3").Lease == nil {
			t.Fatalf("owner %s", e.owner())
		}
	})
}

// TestEventContinuesRetire: the continuation's record commits it, and
// its predecessor is retired whenever it takes a lease, so a refused or
// interrupted continuation is finished later, and the predecessor's late
// events never record.
func TestEventContinuesRetire(t *testing.T) {
	prompted := func(t *testing.T) (*env, string) {
		e := newEnv(t)
		thread := e.bindContract("s1")
		e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "text": "hello"})
		return e, thread
	}
	late := func(e *env, thread string) {
		e.t.Helper()
		n := len(e.events(thread))
		p1 := proc1
		e.agent = &p1
		e.event(map[string]any{"event": EventPrompt, "session": "s1", "text": "late"})
		if len(e.events(thread)) != n {
			e.t.Fatal("the predecessor's late prompt was recorded")
		}
		if s := e.contractSession("s1"); s.Lease != nil || s.Unbound == "" {
			e.t.Fatalf("s1 after its late prompt: %+v", s)
		}
	}

	t.Run("refused then stale", func(t *testing.T) {
		e, thread := prompted(t)
		p2 := proc2
		e.agent = &p2
		e.event(map[string]any{"event": EventSessionStart, "session": "s2", "source": "startup", "continues": "s1"})
		if s := e.contractSession("s1"); s.Lease == nil {
			t.Fatal("s1 lost its live lease")
		}
		// s1's process ends; s2, resumed, takes the lease, then ends.
		e.setAlive(proc1, false)
		e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s2", "source": "resume"})
		e.mustEvent(map[string]any{"event": EventPrompt, "session": "s2", "text": "go on"})
		if s := e.contractSession("s2"); s.Lease == nil || s.Lease.PID != proc2.PID {
			t.Fatalf("s2: %+v", s)
		}
		if s := e.contractSession("s1"); s.Lease != nil || s.Unbound == "" {
			t.Fatalf("s1 not retired: %+v", s)
		}
		e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s2"})
		e.setAlive(proc1, true)
		late(e, thread)
	})
	t.Run("pending handover committed", func(t *testing.T) {
		// s1's first prompt (a new conversation's) committed its
		// handover and stopped; s2 starts outside the checkout.
		e, old := prompted(t)
		e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s1"})
		e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s3", "source": "new"})
		e.eng.Fail = func(n string) error {
			if n == "handover-commit" {
				return errors.New("interrupted")
			}
			return nil
		}
		e.event(map[string]any{"event": EventPrompt, "session": "s3", "text": "new one"})
		e.eng.Fail = nil
		nw := e.owner()
		if nw == old {
			t.Fatal("not committed")
		}
		e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s4", "source": "startup", "continues": "s3", "cwd": t.TempDir()})
		s := e.contractSession("s4")
		if s.Thread != nw || s.Continues != "s3" || s.Handover != "" || s.Lease == nil {
			t.Fatalf("s4: %+v", s)
		}
		if got := userMessages(e, nw); len(got) != 1 || got[0] != "new one" {
			t.Fatalf("new thread's prompts %q", got)
		}
	})
	t.Run("third session holds it", func(t *testing.T) {
		// s1 ended; another process's session holds the thread: the
		// continuation is refused, and s1 is left as it was.
		e, thread := prompted(t)
		e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s1"})
		p2 := proc2
		e.agent = &p2
		e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s2", "source": "startup"})
		if s := e.contractSession("s2"); s.Lease == nil || s.Thread != thread {
			t.Fatalf("s2: %+v", s)
		}
		p1 := proc1
		e.agent = &p1
		res, _ := e.event(map[string]any{"event": EventSessionStart, "session": "s3", "source": "startup", "continues": "s1"})
		if !strings.Contains(res.Warning, "another live session (s2,") {
			t.Fatalf("s3's start: %+v", res)
		}
		if s := e.contractSession("s1"); s.Unbound != "" {
			t.Fatalf("s1 retired by a refused continuation: %+v", s)
		}
	})
	t.Run("reverting", func(t *testing.T) {
		e, thread := prompted(t)
		dir, _ := e.eng.Store().ThreadDir(thread)
		if err := e.eng.Store().WriteJSON(filepath.Join(dir, engine.RevertFile), map[string]string{"op": "op_x"}); err != nil {
			t.Fatal(err)
		}
		res, _ := e.event(map[string]any{"event": EventSessionStart, "session": "s2", "source": "startup", "continues": "s1"})
		if !strings.Contains(res.Warning, "revert") {
			t.Fatalf("a continuation while reverting: %+v", res)
		}
		if s := e.contractSession("s1"); s.Lease == nil || s.Unbound != "" {
			t.Fatalf("s1 retired while reverting: %+v", s)
		}
		if tr := e.turn(thread); tr.Open == nil || tr.Open.Session != "s1" {
			t.Fatalf("s1's turn closed while reverting: %+v", tr)
		}
	})
	t.Run("interrupted", func(t *testing.T) {
		// The continuation's record was saved, nothing else: s1 holds
		// its lease and turn. s2's next hook finishes it.
		e, thread := prompted(t)
		th, _ := e.eng.Thread(thread)
		c := e.contractSession("s1")
		n := &engine.Session{ID: "s2", Agent: testAgent, Thread: thread, Epoch: th.Epoch, Checkout: c.Checkout, Continues: "s1",
			Started: time.Now(), Bound: time.Now()}
		if err := e.eng.SaveSession(n); err != nil {
			t.Fatal(err)
		}
		e.mustEvent(map[string]any{"event": EventPrompt, "session": "s2", "text": "go on"})
		if s := e.contractSession("s2"); s.Lease == nil {
			t.Fatalf("s2: %+v", s)
		}
		if got := userMessages(e, thread); got[len(got)-1] != "go on" {
			t.Fatalf("prompts %q", got)
		}
		late(e, thread)

		// Retired, but its turn left open: the next hook closes it.
		e, thread = prompted(t)
		c = e.contractSession("s1")
		c.Lease, c.Unbound = nil, "session s2 continues it"
		if err := e.eng.SaveSession(c); err != nil {
			t.Fatal(err)
		}
		n.Epoch = c.Epoch
		n.Thread, n.Checkout = thread, c.Checkout
		if err := e.eng.SaveSession(n); err != nil {
			t.Fatal(err)
		}
		e.mustEvent(map[string]any{"event": EventToolStart, "session": "s2", "call": "c1", "tool": "bash"})
		if tr := e.turn(thread); tr.Open != nil && tr.Open.Session == "s1" {
			t.Fatalf("s1's turn left open: %+v", tr.Open)
		}
	})
}

func TestValidateContinues(t *testing.T) {
	base := func() Event {
		return Event{V: ContractVersion, Event: EventSessionStart, Agent: "pi", Session: "s1", Cwd: "/x"}
	}
	ev := base()
	ev.Continues = "s0"
	if err := ev.Validate(); err != nil {
		t.Fatal(err)
	}
	ev.Continues = "../s0"
	if err := ev.Validate(); err == nil {
		t.Fatal("a bad ID passed")
	}
	ev = base()
	ev.Event, ev.Continues = EventPrompt, "s0"
	if err := ev.Validate(); err == nil {
		t.Fatal("continues on a prompt passed")
	}
}
