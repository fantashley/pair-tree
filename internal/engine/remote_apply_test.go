package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/store"
)

func (m *machine) applyDeletes(t *testing.T, dry bool) *PullResult {
	t.Helper()
	res, err := m.e.RemotePull(context.Background(), "shared", PullOptions{ApplyDeletes: true, DryRun: dry})
	if err != nil {
		t.Fatalf("pull --apply-deletes: %v", err)
	}
	return res
}

func unitKeys(us []DeleteUnit) []string {
	var out []string
	for _, u := range us {
		k := u.keys()
		out = append(out, strings.Join(k, "+"))
	}
	slices.Sort(out)
	return out
}

func wantUnits(t *testing.T, what string, got []DeleteUnit, want ...string) {
	t.Helper()
	slices.Sort(want)
	if g := unitKeys(got); !slices.Equal(g, want) {
		t.Fatalf("%s %v, want %v (%+v)", what, g, want, got)
	}
}

// keptWhy returns the reasons the unit holding key k was kept.
func keptWhy(t *testing.T, res *PullResult, k string) string {
	t.Helper()
	for _, u := range res.Kept {
		if slices.Contains(u.keys(), k) {
			return strings.Join(u.Why, "; ")
		}
	}
	t.Fatalf("%s wasn't kept: %+v", k, res.Kept)
	return ""
}

func gone(t *testing.T, m *machine, thread string, wts ...string) {
	t.Helper()
	if thread != "" {
		if _, err := m.e.Thread(thread); !errors.Is(err, ErrNotFound) {
			t.Errorf("thread %s is still here: %v", thread, err)
		}
	}
	for _, w := range wts {
		if _, err := m.e.Worktree(w); !errors.Is(err, ErrNotFound) {
			t.Errorf("worktree %s is still here: %v", w, err)
		}
	}
}

func here(t *testing.T, m *machine, thread string, wts ...string) {
	t.Helper()
	if thread != "" {
		if _, err := m.e.Thread(thread); err != nil {
			t.Errorf("thread %s: %v", thread, err)
		}
	}
	for _, w := range wts {
		if _, err := m.e.Worktree(w); err != nil {
			t.Errorf("worktree %s: %v", w, err)
		}
	}
}

// TestRemoteApplyDeletes: a machine that pulled a thread before another
// deleted it on the remote removes its copy with --apply-deletes; the
// machine with a checkout of it keeps its copy.
func TestRemoteApplyDeletes(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})

	// A plain pull removes nothing.
	b.pull(t)
	here(t, b, d.t1, d.wt1)
	st, err := b.e.RemoteStatus(context.Background(), "shared")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range st.Objects {
		if o.Key == threadKey(d.t1) && (o.State != RemoteDeletedRemote || !o.MatchesDeleted) {
			t.Fatalf("status of t1: %+v", o)
		}
	}

	dry := b.applyDeletes(t, true)
	wantUnits(t, "dry run applies", dry.Applied, worktreeKey(d.wt1)+"+"+threadKey(d.t1))
	here(t, b, d.t1, d.wt1)

	res := b.applyDeletes(t, false)
	wantUnits(t, "applies", res.Applied, worktreeKey(d.wt1)+"+"+threadKey(d.t1))
	gone(t, b, d.t1, d.wt1)
	here(t, b, d.t2, d.wt2)
	if _, err := os.Stat(b.e.s.PullPendingPath()); !os.IsNotExist(err) {
		t.Fatalf("the journal is left: %v", err)
	}
	// Nothing more to apply; push and pull carry on.
	if res := b.applyDeletes(t, false); len(res.Applied)+len(res.Kept) != 0 {
		t.Fatalf("again: %+v", res)
	}
	if _, err := b.e.AppendMessage(context.Background(), d.t2, MessageOptions{Role: RoleUser, Author: "bea", Text: "on"}); err != nil {
		t.Fatal(err)
	}
	b.push(t)

	// The deleting machine has checkouts of it: kept, and why.
	a.pull(t)
	res = a.applyDeletes(t, false)
	if why := keptWhy(t, res, threadKey(d.t1)); !strings.Contains(why, "has a checkout at") {
		t.Fatalf("why: %s", why)
	}
	here(t, a, d.t1, d.wt1)
}

// TestRemoteApplyKeepsChanged: a copy recorded in since the delete (or
// one that's busy) stays, with its whole unit.
func TestRemoteApplyKeepsChanged(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	ctx := context.Background()
	a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1, d.t2}})
	if _, err := b.e.AppendMessage(ctx, d.t1, MessageOptions{Role: RoleUser, Author: "bea", Text: "still here"}); err != nil {
		t.Fatal(err)
	}
	// t2 has an open turn.
	p, err := b.e.threadPath(d.t2, TurnFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(`{"open":{"event":1}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	res := b.applyDeletes(t, false)
	if len(res.Applied) != 0 {
		t.Fatalf("applied %+v", res.Applied)
	}
	if why := keptWhy(t, res, threadKey(d.t1)); !strings.Contains(why, "has history the remote didn't delete") {
		t.Fatalf("t1: %s", why)
	}
	if why := keptWhy(t, res, worktreeKey(d.wt2)); !strings.Contains(why, "an open turn or tool") {
		t.Fatalf("t2: %s", why)
	}
	here(t, b, d.t1, d.wt1)
	here(t, b, d.t2, d.wt2)
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	res = b.applyDeletes(t, false)
	wantUnits(t, "applies", res.Applied, worktreeKey(d.wt2)+"+"+threadKey(d.t2))
	gone(t, b, d.t2, d.wt2)
}

// TestRemoteApplyNeeded: a unit something kept here needs stays, to a
// fixed point: a kept child keeps its deleted parent, and a fork made
// here since keeps what it forked.
func TestRemoteApplyNeeded(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	ctx := context.Background()
	f, err := a.e.ForkThread(ctx, d.t1, ForkOptions{Author: "ashley"})
	if err != nil {
		t.Fatal(err)
	}
	fw := f.Worktrees[0].Worktree
	a.push(t)
	b.pull(t)
	a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1, f.Thread.ID}})

	// The child gains a message here: it stays, and so does its parent.
	if _, err := b.e.AppendMessage(ctx, f.Thread.ID, MessageOptions{Role: RoleUser, Author: "bea", Text: "more"}); err != nil {
		t.Fatal(err)
	}
	res := b.applyDeletes(t, false)
	if len(res.Applied) != 0 {
		t.Fatalf("applied %+v", res.Applied)
	}
	if why := keptWhy(t, res, threadKey(d.t1)); !strings.Contains(why, "needed: ") {
		t.Fatalf("t1: %s", why)
	}
	here(t, b, d.t1, d.wt1)
	here(t, b, f.Thread.ID, fw)
}

// TestRemoteApplyLocalFork: a fork recorded here after the delete keeps
// the unit it forked from; deleting the fork here lets it go.
func TestRemoteApplyLocalFork(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	ctx := context.Background()
	a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
	b.pull(t)
	f, err := b.e.ForkThread(ctx, d.t1, ForkOptions{Author: "bea"})
	if err != nil {
		t.Fatal(err)
	}
	res := b.applyDeletes(t, false)
	why := keptWhy(t, res, threadKey(d.t1))
	if !strings.Contains(why, threadKey(f.Thread.ID)) || !strings.Contains(why, "needed: ") {
		t.Fatalf("t1: %s", why)
	}
	if _, err := b.e.DeleteThread(ctx, f.Thread.ID, true); err != nil {
		t.Fatal(err)
	}
	// Nothing here needs it now.
	res = b.applyDeletes(t, false)
	wantUnits(t, "applies", res.Applied, worktreeKey(d.wt1)+"+"+threadKey(d.t1))
	gone(t, b, d.t1, d.wt1)
}

// TestRemoteApplyOwnerless: a worktree no thread owns is a unit of its
// own.
func TestRemoteApplyOwnerless(t *testing.T) {
	a, b, dir := twoMachines(t)
	_ = newDeleteScene(t, a, b, dir)
	c := create(t, a.e, CreateOptions{Repo: a.repo})
	w := c.Worktree.ID
	a.push(t)
	b.pull(t)
	a.remoteDelete(t, RemoteDeleteOptions{Worktrees: []string{w}})
	res := b.applyDeletes(t, false)
	wantUnits(t, "applies", res.Applied, worktreeKey(w))
	gone(t, b, "", w)
}

// TestRemoteApplyRefused: --apply-deletes is only for a whole pull of an
// unrestricted remote.
func TestRemoteApplyRefused(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	ctx := context.Background()
	a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
	_, err := b.e.RemotePull(ctx, "shared", PullOptions{ApplyDeletes: true, Select: PushSelection{Threads: []string{d.t2}}})
	if !errors.Is(err, ErrApplyNotWhole) {
		t.Fatalf("selected: %v", err)
	}
	proj := b.project(t, d.wt2)
	if _, err := b.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{proj}}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.RemotePull(ctx, "shared", PullOptions{ApplyDeletes: true}); !errors.Is(err, ErrApplyNotWhole) {
		t.Fatalf("restricted: %v", err)
	}
	here(t, b, d.t1, d.wt1)
}

// TestRemoteApplyOldView: a view cached without the deletions' proofs
// is replayed again, so the apply still has them.
func TestRemoteApplyOldView(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
	b.pull(t)
	rd, err := b.e.s.RemoteDir("shared")
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(rd, remoteView2File)
	var v map[string]json.RawMessage
	if err := store.ReadJSON(p, &v); err != nil {
		t.Fatal(err)
	}
	var del map[string]map[string]json.RawMessage
	if err := json.Unmarshal(v["deleted"], &del); err != nil {
		t.Fatal(err)
	}
	if len(del) == 0 {
		t.Fatalf("no deletions in the cached view: %s", v["deleted"])
	}
	for k := range del {
		if _, ok := del[k]["proof"]; !ok {
			t.Fatalf("%s has no proof in the view", k)
		}
		delete(del[k], "proof")
	}
	if v["deleted"], err = json.Marshal(del); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	res := b.applyDeletes(t, false)
	wantUnits(t, "applies", res.Applied, worktreeKey(d.wt1)+"+"+threadKey(d.t1))
}

// TestRemoteApplyInterrupted stops the apply at each step: until a pull
// finishes it, every other writer refuses; then the copy is gone.
func TestRemoteApplyInterrupted(t *testing.T) {
	for _, step := range []string{"remote-apply-plan", "remote-apply-journal", "remote-apply-remove", "remote-apply-done", "remote-apply-clear"} {
		t.Run(step, func(t *testing.T) {
			a, b, dir := twoMachines(t)
			d := newDeleteScene(t, a, b, dir)
			ctx := context.Background()
			a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
			n := 0
			b.e.step = func(name string) error {
				if name != step {
					return nil
				}
				n++
				if step == "remote-apply-remove" && n < 2 {
					return nil // stop after the worktree's removal
				}
				return errors.New("stop")
			}
			if _, err := b.e.RemotePull(ctx, "shared", PullOptions{ApplyDeletes: true}); err == nil {
				t.Fatal("the apply didn't stop")
			}
			b.e.step = nil
			if step != "remote-apply-plan" {
				// The journal is in place: writers refuse.
				_, err := b.e.AppendMessage(ctx, d.t2, MessageOptions{Role: RoleUser, Author: "bea", Text: "hi"})
				if !errors.Is(err, store.ErrPullPending) {
					t.Fatalf("append: %v", err)
				}
				// An older version can't read the journal.
				data, err := os.ReadFile(b.e.s.PullPendingPath())
				if err != nil {
					t.Fatal(err)
				}
				var old struct {
					Logs []journalLog `json:"logs"`
				}
				if err := json.Unmarshal(data, &old); err == nil {
					t.Fatalf("an older version reads the journal: %s", data)
				}
				// A plain pull finishes it.
				res := b.pull(t)
				if res.Recovered != "shared" {
					t.Fatalf("recovered %q", res.Recovered)
				}
				gone(t, b, d.t1, d.wt1)
			} else {
				here(t, b, d.t1, d.wt1)
				b.applyDeletes(t, false)
				gone(t, b, d.t1, d.wt1)
			}
			here(t, b, d.t2, d.wt2)
			if _, err := b.e.AppendMessage(ctx, d.t2, MessageOptions{Role: RoleUser, Author: "bea", Text: "hi"}); err != nil {
				t.Fatal(err)
			}
			b.push(t)
		})
	}
}

// TestRemoteApplyJournalBack: an apply's journal whose removal a crash
// undid is only removed, even after the thread came back from another
// remote.
func TestRemoteApplyJournalBack(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	ctx := context.Background()
	other := filepath.Join(t.TempDir(), "other")
	if _, err := a.e.RemoteAdd(ctx, "other", other); err != nil {
		t.Fatal(err)
	}
	if _, err := a.e.RemotePush(ctx, "other", PushOptions{}); err != nil {
		t.Fatal(err)
	}
	a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
	var journal []byte
	b.e.step = func(name string) error {
		if name == "remote-apply-clear" {
			var err error
			journal, err = os.ReadFile(b.e.s.PullPendingPath())
			return err
		}
		return nil
	}
	b.applyDeletes(t, false)
	b.e.step = nil
	gone(t, b, d.t1, d.wt1)
	if _, err := b.e.RemoteAdd(ctx, "other", other); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.RemotePull(ctx, "other", PullOptions{}); err != nil {
		t.Fatal(err)
	}
	here(t, b, d.t1, d.wt1)
	if err := os.WriteFile(b.e.s.PullPendingPath(), journal, 0o600); err != nil {
		t.Fatal(err)
	}
	if res := b.pull(t); res.Recovered != "shared" {
		t.Fatalf("recovered %q", res.Recovered)
	}
	here(t, b, d.t1, d.wt1)
}

// TestRemoteApplyRecheck: a remote restricted between the first check
// and the apply refuses under its lock; a dry run keeps what the pull
// itself would change first.
func TestRemoteApplyRecheck(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	ctx := context.Background()
	a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
	dry := b.applyDeletes(t, true)
	wantUnits(t, "dry run applies", dry.Applied, worktreeKey(d.wt1)+"+"+threadKey(d.t1))

	// What the pull would rewrite is decided after it.
	res := &PullResult{view: dry.view, Rewritten: []string{threadKey(d.t1)}}
	if err := b.e.applyDeletes(ctx, "shared", res, true); err != nil {
		t.Fatal(err)
	}
	if why := keptWhy(t, res, threadKey(d.t1)); !strings.Contains(why, "decided after the pull") {
		t.Fatalf("t1: %s", why)
	}

	proj := b.project(t, d.wt2)
	if _, err := b.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{proj}}); err != nil {
		t.Fatal(err)
	}
	if err := b.e.applyDeletes(ctx, "shared", &PullResult{view: dry.view}, false); !errors.Is(err, ErrApplyNotWhole) {
		t.Fatalf("restricted: %v", err)
	}
	here(t, b, d.t1, d.wt1)
}

// TestRemoteApplyAdoptIntent: an unfinished adopt naming a worktree
// keeps it.
func TestRemoteApplyAdoptIntent(t *testing.T) {
	a, b, dir := twoMachines(t)
	_ = newDeleteScene(t, a, b, dir)
	c := create(t, a.e, CreateOptions{Repo: a.repo})
	w := c.Worktree.ID
	a.push(t)
	b.pull(t)
	a.remoteDelete(t, RemoteDeleteOptions{Worktrees: []string{w}})
	p, err := b.e.s.AdoptPath("somefolder")
	if err != nil {
		t.Fatal(err)
	}
	if err := b.e.s.WriteJSON(p, adoptIntent{Path: "/somewhere", Worktree: w}); err != nil {
		t.Fatal(err)
	}
	res := b.applyDeletes(t, false)
	if why := keptWhy(t, res, worktreeKey(w)); !strings.Contains(why, "unfinished adopt") {
		t.Fatalf("why: %s", why)
	}
	if err := b.e.s.RemoveFile(p); err != nil {
		t.Fatal(err)
	}
	res = b.applyDeletes(t, false)
	wantUnits(t, "applies", res.Applied, worktreeKey(w))
}

// TestRemoteApplyGuestJoin: a live session of another thread that
// joined a deleted worktree's checkout as a guest keeps it; once its
// lease is gone, the delete applies.
func TestRemoteApplyGuestJoin(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	c := create(t, a.e, CreateOptions{Repo: a.repo})
	w := c.Worktree.ID
	a.push(t)
	b.pull(t)
	a.remoteDelete(t, RemoteDeleteOptions{Worktrees: []string{w}})
	now := b.e.now()
	sess := &Session{ID: "s1", Agent: "codex", Thread: d.t2, Bound: now, Started: now,
		Lease:  &Lease{ID: "l1", Seen: now},
		Guests: []GuestJoin{{Checkout: "co_x", Worktree: w, Lease: "l1", Joined: now}}}
	if err := b.e.SaveSession(sess); err != nil {
		t.Fatal(err)
	}
	res := b.applyDeletes(t, false)
	if why := keptWhy(t, res, worktreeKey(w)); !strings.Contains(why, "session s1 joined") {
		t.Fatalf("why: %s", why)
	}
	// A revert revoking the session (its thread's epoch past the
	// session's) frees it, though its lease is still live.
	th, err := b.e.Thread(d.t2)
	if err != nil {
		t.Fatal(err)
	}
	th.Epoch = sess.Epoch + 1
	if err := b.e.saveThread(th); err != nil {
		t.Fatal(err)
	}
	res = b.applyDeletes(t, false)
	wantUnits(t, "applies", res.Applied, worktreeKey(w))
}

// TestRemoteApplyGoneNeeder: history of a worktree no longer here
// keeps nothing.
func TestRemoteApplyGoneNeeder(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	ctx := context.Background()
	c := create(t, a.e, CreateOptions{Repo: a.repo})
	w := c.Worktree.ID
	if _, _, err := a.e.Attach(ctx, w, d.t1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.e.Detach(ctx, w, d.t1); err != nil {
		t.Fatal(err)
	}
	u, err := a.e.CreateThread(ctx, ThreadOptions{Prompt: "another", Author: "ashley", Worktree: w})
	if err != nil {
		t.Fatal(err)
	}
	a.push(t)
	b.pull(t)
	if _, err := b.e.DeleteThread(ctx, u.Thread.ID, true); err != nil {
		t.Fatal(err)
	}
	gone(t, b, u.Thread.ID, w)
	a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1, u.Thread.ID}})
	res := b.applyDeletes(t, false)
	wantUnits(t, "applies", res.Applied, worktreeKey(d.wt1)+"+"+threadKey(d.t1))
	gone(t, b, d.t1, d.wt1)
}
