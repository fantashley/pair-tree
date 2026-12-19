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

func (m *machine) pullWith(t *testing.T, opts PullOptions) *PullResult {
	t.Helper()
	res, err := m.e.RemotePull(context.Background(), "shared", opts)
	if err != nil {
		t.Fatalf("pull %+v: %v", opts, err)
	}
	return res
}

// diverge sets up a worktree and thread both machines recorded in
// since b's last pull: a pushed its work, b has its own.
func diverge(t *testing.T) (a, b *machine, wt, thread, coA, coB string) {
	t.Helper()
	a, b, _ = twoMachines(t)
	wt, thread, coA = a.start(t)
	a.work(t, thread, coA, "base.txt", "base\n")
	a.push(t)
	b.pull(t)
	create(t, b.e, CreateOptions{Repo: b.repo})
	coB = mount(t, b.e, MountOptions{Worktree: wt, Dir: filepath.Join(t.TempDir(), "cob")}).Path
	a.work(t, thread, coA, "a.txt", "from a\n")
	a.push(t)
	b.work(t, thread, coB, "b.txt", "from b\n")
	return a, b, wt, thread, coA, coB
}

func forkOf(t *testing.T, res *PullResult, key string) string {
	t.Helper()
	for _, f := range res.Forked {
		if f.Object == key {
			return f.Fork
		}
	}
	t.Fatalf("%s wasn't forked: %+v", key, res.Forked)
	return ""
}

func fileIn(t *testing.T, dir, p string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, p))
	if errors.Is(err, os.ErrNotExist) {
		return "<none>"
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func hasPath(t *testing.T, e *Engine, wt, p string) bool {
	t.Helper()
	_, ok := headOf(t, e, wt).Manifest[p]
	return ok
}

// TestRemoteSplit takes a divergence as a fork, merges the lines back
// both ways, and pushes and pulls after it.
func TestRemoteSplit(t *testing.T) {
	a, b, wt, thread, coA, coB := diverge(t)
	ctx := context.Background()

	// A dry run says what would fork and changes nothing.
	before, _ := b.e.readLocal()
	dry := b.pullWith(t, PullOptions{Fork: true, DryRun: true})
	if len(dry.Forked) != 2 {
		t.Fatalf("dry run: %+v", dry)
	}
	after, _ := b.e.readLocal()
	if len(after.threads) != len(before.threads) || len(after.worktrees) != len(before.worktrees) {
		t.Fatal("a dry run made objects")
	}

	res := b.pullWith(t, PullOptions{Fork: true})
	wf, tf := forkOf(t, res, worktreeKey(wt)), forkOf(t, res, threadKey(thread))
	if len(res.Moved) != 1 || !strings.HasPrefix(res.Moved[0], mustCheckoutAt(t, b.e, coB)) {
		t.Errorf("moved: %v", res.Moved)
	}
	// The originals are the remote's line.
	sameHistory(t, a, b)
	if !hasPath(t, b.e, wt, "a.txt") || hasPath(t, b.e, wt, "b.txt") {
		t.Error("the original isn't the remote's line")
	}
	// The fork is this machine's line, forked where they part.
	w, err := b.e.Worktree(wf)
	if err != nil {
		t.Fatal(err)
	}
	if w.Owner != tf || w.ForkOrigin == nil || w.ForkOrigin.Worktree != wt || len(w.Checkouts) != 1 {
		t.Errorf("fork: %+v", w)
	}
	if !hasPath(t, b.e, wf, "b.txt") || hasPath(t, b.e, wf, "a.txt") || !hasPath(t, b.e, wf, "base.txt") {
		t.Error("the fork isn't this machine's line")
	}
	ft, err := b.e.Thread(tf)
	if err != nil {
		t.Fatal(err)
	}
	if ft.Parent == nil || ft.Parent.Thread != thread || !strings.HasSuffix(ft.Title, "(diverged)") {
		t.Errorf("fork thread: %+v", ft)
	}
	evs, _ := b.e.Events(tf)
	if n := len(evs); n == 0 || evs[n-1].Text != "wrote b.txt" {
		t.Errorf("fork thread's events: %+v", evs)
	}
	if owned := OwnedAt(evs, evs[len(evs)-1].Seq); len(owned) != 1 || owned[wf] < 0 {
		t.Errorf("the fork thread owns %v", owned)
	}
	// The checkout follows the fork: it keeps its files, and work there
	// goes on in the fork.
	co, err := b.e.Checkout(mustCheckoutAt(t, b.e, coB))
	if err != nil || co.Worktree != wf {
		t.Fatalf("checkout: %+v, %v", co, err)
	}
	doSync(t, b.e, coB, SyncOptions{})
	if fileIn(t, coB, "b.txt") != "from b\n" || fileIn(t, coB, "a.txt") != "<none>" {
		t.Error("the checkout's files changed")
	}
	b.work(t, tf, coB, "c.txt", "more from b\n")
	if !hasPath(t, b.e, wf, "c.txt") || hasPath(t, b.e, wt, "c.txt") {
		t.Error("work after the split didn't go to the fork")
	}
	if again := b.pull(t); !again.UpToDate {
		t.Errorf("pull after the split: %+v", again)
	}

	// Push publishes the forks; the other machine gets them.
	b.push(t)
	a.pull(t)
	sameHistory(t, b, a)
	wantStates(t, b, map[string]string{worktreeKey(wt): RemoteInSync, worktreeKey(wf): RemoteInSync, threadKey(tf): RemoteInSync})

	// Bring the remote's line into the fork here...
	if _, err := b.e.MergeWorktrees(ctx, wt, wf, MergeOptions{Author: "ashley"}); err != nil {
		t.Fatal(err)
	}
	doSync(t, b.e, coB, SyncOptions{})
	if fileIn(t, coB, "a.txt") != "from a\n" || fileIn(t, coB, "b.txt") != "from b\n" {
		t.Error("the merge didn't bring a.txt in")
	}
	b.push(t)
	a.pull(t)
	sameHistory(t, a, b)
	// ...and the fork into the original there.
	if _, err := a.e.MergeWorktrees(ctx, wf, wt, MergeOptions{Author: "ashley"}); err != nil {
		t.Fatal(err)
	}
	doSync(t, a.e, coA, SyncOptions{})
	if fileIn(t, coA, "b.txt") != "from b\n" || fileIn(t, coA, "c.txt") != "more from b\n" {
		t.Error("the merge back didn't bring b's work")
	}
	a.push(t)
	b.pull(t)
	sameHistory(t, a, b)
	sameHistory(t, b, a)
}

func mustCheckoutAt(t *testing.T, e *Engine, dir string) string {
	t.Helper()
	_, ref, err := e.FindCheckout(dir)
	if err != nil {
		t.Fatal(err)
	}
	return ref.ID
}

// TestRemoteSplitStaleCheckout leaves a checkout that hadn't seen this
// machine's line with the original, and unbinds its sessions.
func TestRemoteSplitStaleCheckout(t *testing.T) {
	a, b, wt, thread, _, coB := diverge(t)
	// A second checkout on b, synced before b's work (at the prefix's
	// start): mount it, then roll its record back.
	co2 := mount(t, b.e, MountOptions{Worktree: wt, Dir: filepath.Join(t.TempDir(), "co2")}).Path
	id2 := mustCheckoutAt(t, b.e, co2)
	rec, _ := b.e.Checkout(id2)
	st0, err := b.e.StateAt(wt, 0)
	if err != nil {
		t.Fatal(err)
	}
	rec.Synced = newSynced(0, st0.Manifest)
	rec.Stat = nil
	if err := b.e.saveCheckout(rec); err != nil {
		t.Fatal(err)
	}
	// Its files are what it last synced.
	for _, p := range []string{"base.txt", "b.txt"} {
		if err := os.Remove(filepath.Join(co2, p)); err != nil {
			t.Fatal(err)
		}
	}
	// Sessions bound in each checkout.
	for _, s := range []*Session{
		{ID: "s-moves", Agent: "claude-code", Thread: thread, Checkout: mustCheckoutAt(t, b.e, coB)},
		{ID: "s-stays", Agent: "claude-code", Thread: thread, Checkout: id2},
	} {
		if err := b.e.SaveSession(s); err != nil {
			t.Fatal(err)
		}
	}
	res := b.pullWith(t, PullOptions{Fork: true})
	tf, wf := forkOf(t, res, threadKey(thread)), forkOf(t, res, worktreeKey(wt))
	if c, _ := b.e.Checkout(id2); c.Worktree != wt || c.Synced.Seq != 0 {
		t.Errorf("stale checkout: %+v", c)
	}
	if w, _ := b.e.Worktree(wt); len(w.Checkouts) != 1 || w.Checkouts[0].ID != id2 {
		t.Errorf("original's checkouts: %+v", w.Checkouts)
	}
	if s, _ := b.e.Session("claude-code", "s-moves"); s.Thread != tf {
		t.Errorf("moved session: %+v", s)
	}
	if s, _ := b.e.Session("claude-code", "s-stays"); s.Thread != thread || s.Unbound != UnboundSplit {
		t.Errorf("stayed session: %+v", s)
	}
	sameHistory(t, a, b)
	// The stale checkout's next sync brings the remote's line in.
	doSync(t, b.e, co2, SyncOptions{})
	if fileIn(t, co2, "a.txt") != "from a\n" || fileIn(t, co2, "base.txt") != "base\n" || fileIn(t, co2, "b.txt") != "<none>" {
		t.Error("the stale checkout didn't take the remote's line")
	}
	_ = wf
}

// TestRemoteSplitDetached splits a thread that detached a worktree here
// while the remote kept it attached and recorded more: the worktree
// joins the split (docs/DESIGN.md, "Divergence", rule 3).
func TestRemoteSplitDetached(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt, thread, coA := a.start(t)
	a.push(t)
	b.pull(t)
	if _, _, err := b.e.Detach(ctx, wt, thread); err != nil {
		t.Fatal(err)
	}
	a.work(t, thread, coA, "a.txt", "a\n")
	a.push(t)
	_, err := b.e.RemotePull(ctx, "shared", PullOptions{})
	var ref *RemoteRefusal
	if !errors.As(err, &ref) || !slices.Contains(ref.Diverged, threadKey(thread)) {
		t.Fatalf("pull: %v", err)
	}
	res := b.pullWith(t, PullOptions{Fork: true})
	tf, wf := forkOf(t, res, threadKey(thread)), forkOf(t, res, worktreeKey(wt))
	if w, _ := b.e.Worktree(wt); w.Owner != thread {
		t.Errorf("original owner: %q", w.Owner)
	}
	if w, _ := b.e.Worktree(wf); w.Owner != "" {
		t.Errorf("fork owner: %q", w.Owner)
	}
	evs, _ := b.e.Events(tf)
	if owned := OwnedAt(evs, evs[len(evs)-1].Seq); len(owned) != 0 {
		t.Errorf("the fork thread owns %v after its detach", owned)
	}
	sameHistory(t, a, b)
	b.push(t)
	a.pull(t)
	sameHistory(t, b, a)
}

// TestRemoteSplitOwnerConflict: both machines attach a detached
// worktree to different threads. The owner can't be settled with
// --ours or --theirs; --fork splits it.
func TestRemoteSplitOwnerConflict(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt, thread, _ := a.start(t)
	if _, _, err := a.e.Detach(ctx, wt, thread); err != nil {
		t.Fatal(err)
	}
	a.push(t)
	b.pull(t)
	ta, err := a.e.CreateThread(ctx, ThreadOptions{Prompt: "on a", Author: "ashley", Worktree: wt})
	if err != nil {
		t.Fatal(err)
	}
	a.push(t)
	tb, err := b.e.CreateThread(ctx, ThreadOptions{Prompt: "on b", Author: "ashley", Worktree: wt})
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.e.RemotePull(ctx, "shared", PullOptions{Theirs: []string{wt + ".owner"}})
	if err == nil || !strings.Contains(err.Error(), "--fork") {
		t.Fatalf("--theirs owner: %v", err)
	}
	// A spec that settles nothing, on a pull an owner conflict refuses:
	// the refusal is what is reported.
	_, err = b.e.RemotePull(ctx, "shared", PullOptions{Theirs: []string{"all"}})
	var refusal *RemoteRefusal
	if !errors.As(err, &refusal) || strings.Contains(err.Error(), "no conflicting field") {
		t.Fatalf("--theirs all on an owner conflict: %v", err)
	}
	res := b.pullWith(t, PullOptions{Fork: true})
	wf := forkOf(t, res, worktreeKey(wt))
	// b's thread is only here: it isn't forked, it is rewritten to name
	// the worktree's fork.
	if w, _ := b.e.Worktree(wt); w.Owner != ta.Thread.ID {
		t.Errorf("original owner %q, want a's %s", w.Owner, ta.Thread.ID)
	}
	if w, _ := b.e.Worktree(wf); w.Owner != tb.Thread.ID {
		t.Errorf("fork owner %q, want %s", w.Owner, tb.Thread.ID)
	}
	evs, _ := b.e.Events(tb.Thread.ID)
	if owned := OwnedAt(evs, evs[len(evs)-1].Seq); len(owned) != 1 || owned[wf] != 0 {
		t.Errorf("b's thread owns %v", owned)
	}
	b.push(t)
	a.pull(t)
	sameHistory(t, a, b)
	sameHistory(t, b, a)
}

// TestRemoteSplitRewritesLocalOnly: a worktree made here and owned by
// the diverged thread isn't on the remote: it is rewritten in place to
// name the thread's fork.
func TestRemoteSplitRewritesLocalOnly(t *testing.T) {
	a, b, _, thread, _, _ := diverge(t)
	ctx := context.Background()
	c := create(t, b.e, CreateOptions{Repo: b.repo})
	local := c.Worktree.ID
	if _, _, err := b.e.Attach(ctx, local, thread); err != nil {
		t.Fatal(err)
	}
	dir := mount(t, b.e, MountOptions{Worktree: local, Dir: filepath.Join(t.TempDir(), "local")}).Path
	b.work(t, thread, dir, "l.txt", "local\n")
	res := b.pullWith(t, PullOptions{Fork: true})
	tf := forkOf(t, res, threadKey(thread))
	if !slices.Contains(res.Rewritten, worktreeKey(local)) {
		t.Errorf("rewritten: %v", res.Rewritten)
	}
	w, _ := b.e.Worktree(local)
	if w.Owner != tf {
		t.Errorf("local worktree's owner %q, want %s", w.Owner, tf)
	}
	lg, err := b.e.readWorktreeLog(local)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range lg.recs {
		if r.edit != nil && r.edit.Thread == thread {
			t.Errorf("an edit still credits %s: %+v", thread, r.edit)
		}
	}
	if !hasPath(t, b.e, local, "l.txt") {
		t.Error("the rewritten worktree lost its file")
	}
	evs, _ := b.e.Events(tf)
	if owned := OwnedAt(evs, evs[len(evs)-1].Seq); len(owned) != 2 {
		t.Errorf("the fork thread owns %v", owned)
	}
	doSync(t, b.e, dir, SyncOptions{})
	b.push(t)
	a.pull(t)
	sameHistory(t, b, a)
}

// TestRemoteSettleFields settles a conflicting field both ways.
func TestRemoteSettleFields(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	_, thread, _ := a.start(t)
	a.push(t)
	b.pull(t)
	retitle := func(m *machine, title string) {
		th, _ := m.e.Thread(thread)
		th.Title = title
		if err := m.e.saveThread(th); err != nil {
			t.Fatal(err)
		}
	}
	retitle(a, "from a")
	a.push(t)
	retitle(b, "from b")
	for _, bad := range []PullOptions{
		{Theirs: []string{thread + "."}},
		{Ours: []string{"all"}, Theirs: []string{thread + ".title"}},
		{Ours: []string{thread + ".archived"}},
		{Ours: []string{"thread_nope0000000.title"}},
		{Ours: []string{thread}, Theirs: []string{thread + ".title"}},
	} {
		if _, err := b.e.RemotePull(ctx, "shared", bad); err == nil {
			t.Errorf("pull %+v: no error", bad)
		}
	}
	// Both sides naming the field: the refusal says so, not that a spec
	// settled nothing.
	_, err := b.e.RemotePull(ctx, "shared", PullOptions{Ours: []string{"all"}, Theirs: []string{thread + ".title"}})
	if err == nil || !strings.Contains(err.Error(), "both --ours and --theirs name it") || strings.Contains(err.Error(), "no conflicting field") {
		t.Errorf("--ours all --theirs T.title: %v", err)
	}
	// A spec on a pull with nothing new settles nothing: an error.
	if _, err := a.e.RemotePull(ctx, "shared", PullOptions{Ours: []string{"all"}}); err == nil {
		t.Error("--ours all on an up-to-date pull: no error")
	}
	// Theirs: the remote's value, agreed.
	res := b.pullWith(t, PullOptions{Theirs: []string{threadKey(thread) + ".title"}})
	if !slices.Contains(res.Settled, threadKey(thread)+".title=theirs") {
		t.Errorf("settled: %v", res.Settled)
	}
	if th, _ := b.e.Thread(thread); th.Title != "from a" {
		t.Errorf("title after --theirs: %q", th.Title)
	}
	if p := b.push(t); !p.UpToDate {
		t.Errorf("push after --theirs: %+v", p)
	}
	// Ours: this machine's value, published by the next push.
	retitle(a, "a again")
	a.push(t)
	retitle(b, "b again")
	b.pullWith(t, PullOptions{Ours: []string{"all"}})
	if th, _ := b.e.Thread(thread); th.Title != "b again" {
		t.Errorf("title after --ours: %q", th.Title)
	}
	wantStates(t, b, map[string]string{threadKey(thread): RemoteAhead})
	b.push(t)
	a.pull(t)
	if th, _ := a.e.Thread(thread); th.Title != "b again" {
		t.Errorf("a's title: %q", th.Title)
	}
	sameHistory(t, a, b)
}

// TestRemoteSplitAgainstAnotherRemote: after a split against one remote,
// another remote holding this machine's old line diverges with no new
// generation; pull says so and --fork splits there too.
func TestRemoteSplitAgainstAnotherRemote(t *testing.T) {
	a, b, wt, _, _, _ := diverge(t)
	ctx := context.Background()
	other := filepath.Join(t.TempDir(), "other")
	if _, err := b.e.RemoteAdd(ctx, "other", other); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.RemotePush(ctx, "other", PushOptions{}); err != nil {
		t.Fatal(err)
	}
	b.pullWith(t, PullOptions{Fork: true})
	_, err := b.e.RemotePull(ctx, "other", PullOptions{})
	var ref *RemoteRefusal
	if !errors.As(err, &ref) || !slices.Contains(ref.Diverged, worktreeKey(wt)) {
		t.Fatalf("pull from the other remote: %v", err)
	}
	res, err := b.e.RemotePull(ctx, "other", PullOptions{Fork: true})
	if err != nil || len(res.Forked) == 0 {
		t.Fatalf("split against the other remote: %+v, %v", res, err)
	}
	if res, err := b.e.RemotePull(ctx, "other", PullOptions{}); err != nil || !res.UpToDate {
		t.Errorf("pull again: %+v, %v", res, err)
	}
	if _, err := b.e.RemotePush(ctx, "other", PushOptions{}); err != nil {
		t.Errorf("push to the other remote: %v", err)
	}
	_ = a
}

// TestRemoteSplitInterrupted stops a split at each of its steps (and
// the pull's), then finishes it with the next pull: once with the remote
// gone, from the journal alone.
func TestRemoteSplitInterrupted(t *testing.T) {
	steps := []struct {
		name string
		nth  int
	}{
		{"remote-pull-journal", 1},
		{"remote-split-forks", 1}, {"remote-split-forks", 2}, {"remote-split-forks", 3},
		{"remote-pull-append", 1}, {"remote-pull-append", 2},
		{"remote-split-moves", 1}, {"remote-split-moves", 2},
		{"remote-split-cut", 1}, {"remote-split-cut", 2},
		{"remote-pull-docs", 1}, {"remote-pull-receipt", 1}, {"remote-pull-clear", 1},
	}
	for i, st := range steps {
		t.Run(st.name+"-"+string(rune('0'+st.nth)), func(t *testing.T) {
			a, b, wt, thread, _, coB := diverge(t)
			ctx := context.Background()
			if err := b.e.SaveSession(&Session{ID: "s1", Agent: "claude-code", Thread: thread, Checkout: mustCheckoutAt(t, b.e, coB)}); err != nil {
				t.Fatal(err)
			}
			n := 0
			b.e.step = func(name string) error {
				if name == st.name {
					if n++; n == st.nth {
						return errors.New("stop")
					}
				}
				return nil
			}
			_, err := b.e.RemotePull(ctx, "shared", PullOptions{Fork: true})
			b.e.step = nil
			if err == nil {
				t.Skipf("%s happens fewer than %d times", st.name, st.nth)
			}
			if _, err := os.Stat(b.e.s.PullPendingPath()); err != nil {
				t.Fatalf("no journal after stopping at %s", st.name)
			}
			if _, err := b.e.Sync(ctx, coB, SyncOptions{}); !errors.Is(err, store.ErrPullPending) {
				t.Errorf("sync during a pending split: %v", err)
			}
			j, _ := b.e.readJournal()
			wf, tf := "", ""
			for _, f := range j.Forks {
				if strings.HasPrefix(f.Key, "w/") {
					wf = strings.TrimPrefix(f.Key, "w/")
				} else {
					tf = strings.TrimPrefix(f.Key, "t/")
				}
			}
			if i%2 == 0 {
				// Finish without the remote: from the journal alone.
				dir := b.e.mustRemoteDir(t)
				if err := os.Rename(dir, dir+".gone"); err != nil {
					t.Fatal(err)
				}
				b.e.RemotePull(ctx, "shared", PullOptions{})
				if err := os.Rename(dir+".gone", dir); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(b.e.s.PullPendingPath()); err == nil {
					t.Fatal("the journal didn't finish without the remote")
				}
			}
			pr := b.pull(t)
			if i%2 == 1 && pr.Recovered != "shared" {
				t.Errorf("pull didn't finish the split: %+v", pr)
			}
			if !pr.UpToDate {
				t.Errorf("pull after finishing: %+v", pr)
			}
			sameHistory(t, a, b)
			if !hasPath(t, b.e, wf, "b.txt") || hasPath(t, b.e, wf, "a.txt") {
				t.Error("the fork isn't this machine's line")
			}
			if co, _ := b.e.Checkout(mustCheckoutAt(t, b.e, coB)); co.Worktree != wf {
				t.Errorf("checkout: %+v", co)
			}
			evs, _ := b.e.Events(tf)
			if len(evs) == 0 {
				t.Error("fork thread has no events")
			}
			if s, _ := b.e.Session("claude-code", "s1"); s.Thread != tf {
				t.Errorf("session: %+v", s)
			}
			doSync(t, b.e, coB, SyncOptions{})
			if fileIn(t, coB, "b.txt") != "from b\n" {
				t.Error("checkout lost b.txt")
			}
			b.push(t)
			a.pull(t)
			sameHistory(t, b, a)
			_, _ = wt, thread
		})
	}
}

// mustRemoteDir returns the folder of the remote "shared".
func (e *Engine) mustRemoteDir(t *testing.T) string {
	t.Helper()
	c, err := e.Remote("shared")
	if err != nil {
		t.Fatal(err)
	}
	return c.Path
}

// TestRemoteSplitJournalRoundTrip checks the journal names a split's
// cut with the batches it cuts.
func TestRemoteSplitJournalRoundTrip(t *testing.T) {
	_, b, wt, _, _, _ := diverge(t)
	b.e.step = func(name string) error {
		if name == "remote-pull-journal" {
			return errors.New("stop")
		}
		return nil
	}
	b.e.RemotePull(context.Background(), "shared", PullOptions{Fork: true})
	b.e.step = nil
	data, err := os.ReadFile(b.e.s.PullPendingPath())
	if err != nil {
		t.Fatal(err)
	}
	var j pullJournal
	if err := json.Unmarshal(data, &j); err != nil {
		t.Fatal(err)
	}
	if j.Op == "" || j.Receipt.Op != j.Op || len(j.Forks) != 2 || j.Moves == nil {
		t.Errorf("journal: op %q, receipt op %q, %d forks, moves %v", j.Op, j.Receipt.Op, len(j.Forks), j.Moves)
	}
	i := slices.IndexFunc(j.Logs, func(l journalLog) bool { return l.Key == worktreeKey(wt) })
	if i < 0 || len(j.Logs[i].Cut) == 0 || len(j.Logs[i].Batches) == 0 {
		t.Errorf("the worktree's log: %+v", j.Logs)
	}
}

// TestRemoteSplitRewritesReferrer: a worktree both machines have, into
// which this machine merged its line of the diverged worktree, isn't
// forked: its unpublished merge is rewritten to name the fork.
func TestRemoteSplitRewritesReferrer(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt, thread, coA := a.start(t)
	x := create(t, a.e, CreateOptions{Repo: a.repo}).Worktree.ID
	a.push(t)
	b.pull(t)
	create(t, b.e, CreateOptions{Repo: b.repo})
	coB := mount(t, b.e, MountOptions{Worktree: wt, Dir: filepath.Join(t.TempDir(), "cob")}).Path
	a.work(t, thread, coA, "a.txt", "from a\n")
	a.push(t)
	b.work(t, thread, coB, "b.txt", "from b\n")
	if _, err := b.e.MergeWorktrees(ctx, wt, x, MergeOptions{Author: "ashley"}); err != nil {
		t.Fatal(err)
	}
	res := b.pullWith(t, PullOptions{Fork: true})
	wf := forkOf(t, res, worktreeKey(wt))
	if !slices.Contains(res.Rewritten, worktreeKey(x)) {
		t.Fatalf("rewritten: %v (forked %v)", res.Rewritten, res.Forked)
	}
	for _, f := range res.Forked {
		if f.Object == worktreeKey(x) {
			t.Error("the referrer was forked")
		}
	}
	lg, err := b.e.readWorktreeLog(x)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range lg.recs {
		if r.merge != nil && r.merge.Src.Worktree != wf {
			t.Errorf("merge record names %+v, not the fork %s", r.merge.Src, wf)
		}
		if r.edit != nil && r.edit.Src != nil && r.edit.Src.Worktree != wf {
			t.Errorf("merge edit names %+v", r.edit.Src)
		}
	}
	if !hasPath(t, b.e, x, "b.txt") {
		t.Error("the rewritten worktree lost the merged file")
	}
	b.push(t)
	a.pull(t)
	sameHistory(t, b, a)
	// The DAG still sees the merge: merging the fork into x again has
	// nothing to do.
	m, err := a.e.MergeWorktrees(ctx, wf, x, MergeOptions{Author: "ashley"})
	if err != nil || !m.UpToDate {
		t.Errorf("merge again: %+v, %v", m, err)
	}
}

func TestSplitMapRecord(t *testing.T) {
	sp := &split{wt: map[string]splitWT{"wt_aaaaaaaaaaaa": {fork: "wt_ffffffffffff", p: 2}},
		th: map[string]string{"thread_aaaaaaaaaaaa": "thread_ffffffffffff"}, members: map[string]bool{}}
	own := &ownLog{p: 2, atP: Manifest{"x": File("100644", "h1")}, writes: map[int64]map[string]*Entry{
		1: {"x": ptrEntry(File("100644", "h1"))}, 2: {"y": ptrEntry(File("100644", "h2"))},
	}}
	raw := json.RawMessage(`{"batch":"b_1","seq":4,"kind":"commit","commit":"c","paths":{"x":1,"y":2,"z":3}}`)
	out, _, err := sp.mapRecord(raw, own)
	if err != nil {
		t.Fatal(err)
	}
	var cr CommitRecord
	json.Unmarshal(out, &cr)
	// x: same file at the split point → 0; y: deleted since → dropped;
	// z: past it → renumbered.
	if cr.Seq != 2 || len(cr.Paths) != 2 || cr.Paths["x"] != 0 || cr.Paths["z"] != 1 {
		t.Errorf("commit record: %+v", cr)
	}
	raw = json.RawMessage(`{"seq":5,"op":"write","path":"p","before":null,"after":null,"thread":"thread_aaaaaaaaaaaa","guest":true,"author":{"kind":"human","name":"x"},"origin":"revert","undo":[1,4],"src":{"worktree":"wt_aaaaaaaaaaaa","seq":3}}`)
	out, _, err = sp.mapRecord(raw, own)
	if err != nil {
		t.Fatal(err)
	}
	var ed Edit
	json.Unmarshal(out, &ed)
	if ed.Seq != 3 || ed.Thread != "thread_ffffffffffff" || !slices.Equal(ed.Undo, []int64{0, 2}) || *ed.Src != (StateRef{"wt_ffffffffffff", 1}) {
		t.Errorf("edit: %+v", ed)
	}
	// A path an earlier split bound to the start (sequence 0) stays bound
	// while the file is the same at this split point.
	own.writes[0] = map[string]*Entry{"w": ptrEntry(File("100644", "h3")), "v": ptrEntry(File("100644", "h4"))}
	own.atP["w"] = File("100644", "h3")
	raw = json.RawMessage(`{"seq":3,"kind":"commit","commit":"c","paths":{"w":0,"v":0}}`)
	out, _, err = sp.mapRecord(raw, own)
	if err != nil {
		t.Fatal(err)
	}
	cr = CommitRecord{}
	json.Unmarshal(out, &cr)
	if v, ok := cr.Paths["w"]; !ok || v != 0 || len(cr.Paths) != 1 {
		t.Errorf("start binding: %+v", cr.Paths)
	}
	// In place, an edit crediting the thread at a prefix event keeps the
	// thread; at a later event, or none, it takes the fork.
	sp.pseq = map[string]int64{threadKey("thread_aaaaaaaaaaaa"): 4}
	for ev, want := range map[string]string{`,"event":3`: "thread_aaaaaaaaaaaa", `,"event":5`: "thread_ffffffffffff", ``: "thread_ffffffffffff", `,"event":0`: "thread_ffffffffffff"} {
		raw = json.RawMessage(`{"seq":7,"op":"write","path":"p","before":null,"after":null,"thread":"thread_aaaaaaaaaaaa","author":{"kind":"human","name":"x"},"origin":"sync"` + ev + `}`)
		out, changed, err := sp.mapRecord(raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		var ed Edit
		json.Unmarshal(out, &ed)
		if ed.Thread != want || changed != (want != "thread_aaaaaaaaaaaa") {
			t.Errorf("event%s: thread %s, changed %v", ev, ed.Thread, changed)
		}
	}
	// In place: references to the prefix stay.
	raw = json.RawMessage(`{"seq":9,"kind":"merge","src":{"worktree":"wt_aaaaaaaaaaaa","seq":2},"author":{"kind":"human","name":"x"}}`)
	out, changed, err := sp.mapRecord(raw, nil)
	if err != nil || changed {
		t.Errorf("a prefix reference changed: %s, %v", out, err)
	}
	// Alias spans.
	al := json.RawMessage(`{"kind":"alias","batch":"b_aaaaaaaaaaaa","to":"c2","paths":{"f":[{"line":1,"n":1,"commit":"c","path":"f","src_line":1,"hash":"h","worktree":"wt_aaaaaaaaaaaa","seq":5},{"line":2,"n":1,"commit":"c","path":"f","src_line":2,"hash":"h","worktree":"wt_bbbbbbbbbbbb","seq":1},{"line":3,"n":1,"commit":"c","path":"f","src_line":3,"hash":"h","worktree":"wt_aaaaaaaaaaaa","seq":1}]}}`)
	db := &localDB{logs: map[string][]localBatch{}}
	out, changed, err = sp.mapAlias(al, db, nil)
	if err != nil || !changed {
		t.Fatalf("alias: %s, %v, %v", out, changed, err)
	}
	var ca CommitAlias
	json.Unmarshal(out, &ca)
	sp0 := ca.Paths["f"]
	if len(sp0) != 2 || sp0[0].Worktree != "wt_ffffffffffff" || sp0[0].Seq != 3 || sp0[1].Worktree != "wt_bbbbbbbbbbbb" {
		t.Errorf("spans: %+v", sp0)
	}
	if ca.FirstBatch != "b_aaaaaaaaaaaa" || ca.Batch != "" {
		t.Errorf("identity: first %q, batch %q", ca.FirstBatch, ca.Batch)
	}
}

func ptrEntry(e Entry) *Entry { return &e }

// TestRemoteSplitRestoresCut: a split against one remote cuts a
// worktree that joined it (owned by the diverged thread) back to the
// remote's end; another remote that has this machine's line of it at an
// unchanged generation isn't up to date: pull plans there again.
func TestRemoteSplitRestoresCut(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt, thread, _ := a.start(t)
	a.push(t)
	b.pull(t)
	create(t, b.e, CreateOptions{Repo: b.repo})
	coB := mount(t, b.e, MountOptions{Worktree: wt, Dir: filepath.Join(t.TempDir(), "cob")}).Path
	// a only renames the thread; b works in the worktree.
	if _, err := a.e.RenameThread(ctx, thread, "renamed on a"); err != nil {
		t.Fatal(err)
	}
	a.push(t)
	// b's edit (no thread event) goes to the other remote; then b
	// appends to the thread.
	write(t, coB, "b.txt", "from b\n", 0o644)
	doSync(t, b.e, coB, SyncOptions{Agent: "claude-code"})
	other := filepath.Join(t.TempDir(), "other")
	if _, err := b.e.RemoteAdd(ctx, "other", other); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.RemotePush(ctx, "other", PushOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.AppendMessage(ctx, thread, MessageOptions{Role: RoleAgent, Author: "claude-code", Text: "wrote b.txt"}); err != nil {
		t.Fatal(err)
	}
	res := b.pullWith(t, PullOptions{Fork: true})
	wf := forkOf(t, res, worktreeKey(wt))
	if hasPath(t, b.e, wt, "b.txt") || !hasPath(t, b.e, wf, "b.txt") {
		t.Fatal("the split didn't cut the worktree")
	}
	// The fork's origin, cut back here, is a prefix of the other
	// remote's history of it: the fork alone can go there (the origin's
	// common part covers it), but not everything, since the worktree
	// itself is behind there.
	if _, err := b.e.RemotePush(ctx, "other", PushOptions{DryRun: true, Select: PushSelection{Worktrees: []string{wf}}}); err != nil {
		t.Fatalf("push of the fork alone to the other remote: %v", err)
	}
	_, err := b.e.RemotePush(ctx, "other", PushOptions{DryRun: true, Select: PushSelection{All: true}})
	var behind *RemoteBehindError
	if !errors.As(err, &behind) || !slices.Contains(behind.Keys, worktreeKey(wt)) {
		t.Fatalf("push --all to the other remote: %v", err)
	}
	// The other remote has b's edit under the original IDs: the
	// worktree here is a strict prefix of its log there, and the thread
	// here extends the other remote's.
	pr, err := b.e.RemotePull(ctx, "other", PullOptions{})
	if err != nil || pr.UpToDate {
		t.Fatalf("pull from the other remote: %+v, %v", pr, err)
	}
	if !hasPath(t, b.e, wt, "b.txt") {
		t.Errorf("the cut worktree didn't get the other remote's line back: %+v", pr)
	}
	if pr, err := b.e.RemotePull(ctx, "other", PullOptions{}); err != nil || !pr.UpToDate {
		t.Errorf("pull again: %+v, %v", pr, err)
	}
}

// TestRemoteSplitBusyGuestInRewritten: a guest's suspect tool in a
// member worktree only this machine has makes the split busy.
func TestRemoteSplitBusyGuestInRewritten(t *testing.T) {
	_, b, _, thread, _, _ := diverge(t)
	ctx := context.Background()
	local := create(t, b.e, CreateOptions{Repo: b.repo}).Worktree.ID
	if _, _, err := b.e.Attach(ctx, local, thread); err != nil {
		t.Fatal(err)
	}
	p, err := b.e.worktreePath(local, GuestsFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(`{"suspects":{"k":{"checkout":"co_aaaaaaaaaaaa","thread":"thread_bbbbbbbbbbbb","session":"s","agent":"claude-code","call":"c","lease":{"id":"l"},"since":"2026-12-10T00:00:00Z"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = b.e.RemotePull(ctx, "shared", PullOptions{Fork: true})
	var ref *RemoteRefusal
	if !errors.As(err, &ref) || !slices.ContainsFunc(ref.Busy, func(s string) bool { return strings.HasPrefix(s, local) }) {
		t.Fatalf("pull --fork with a guest suspect: %v", err)
	}
}

// TestRemoteSplitFollowsOwner: a worktree a split against one remote
// left detached, which another remote's line of the diverged thread
// owns, takes that remote's owner when the next split restores its log
// (docs/DESIGN.md, "Divergence": a worktree the remote says a member
// thread owns).
func TestRemoteSplitFollowsOwner(t *testing.T) {
	for _, suspect := range []bool{false, true} {
		t.Run(map[bool]string{false: "follows", true: "guest-busy"}[suspect], func(t *testing.T) { followsOwner(t, suspect) })
	}
}

func followsOwner(t *testing.T, suspect bool) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt, thread, _ := a.start(t)
	if _, _, err := a.e.Detach(ctx, wt, thread); err != nil {
		t.Fatal(err)
	}
	a.push(t)
	b.pull(t)
	create(t, b.e, CreateOptions{Repo: b.repo})
	coB := mount(t, b.e, MountOptions{Worktree: wt, Dir: filepath.Join(t.TempDir(), "cob")}).Path
	if _, err := a.e.AppendMessage(ctx, thread, MessageOptions{Role: RoleUser, Author: "ashley", Text: "on a"}); err != nil {
		t.Fatal(err)
	}
	a.push(t)
	if _, _, err := b.e.Attach(ctx, wt, thread); err != nil {
		t.Fatal(err)
	}
	write(t, coB, "b.txt", "from b\n", 0o644)
	doSync(t, b.e, coB, SyncOptions{Agent: "claude-code"})
	other := filepath.Join(t.TempDir(), "other")
	if _, err := b.e.RemoteAdd(ctx, "other", other); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.RemotePush(ctx, "other", PushOptions{}); err != nil {
		t.Fatal(err)
	}
	b.pullWith(t, PullOptions{Fork: true})
	if w, _ := b.e.Worktree(wt); w.Owner != "" || hasPath(t, b.e, wt, "b.txt") {
		t.Fatalf("after the first split: %+v", w)
	}
	// A local field change (no log batch) survives the follow.
	w0, _ := b.e.Worktree(wt)
	w0.Included = []string{"vendor/"}
	if p, err := b.e.worktreePath(wt, WorktreeFile); err != nil {
		t.Fatal(err)
	} else if err := b.e.s.WriteJSON(p, w0); err != nil {
		t.Fatal(err)
	}
	if suspect {
		p, err := b.e.worktreePath(wt, GuestsFile)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(`{"suspects":{"k":{"checkout":"co_aaaaaaaaaaaa","thread":"thread_bbbbbbbbbbbb","session":"s","agent":"claude-code","call":"c","lease":{"id":"l"},"since":"2026-12-10T00:00:00Z"}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err = b.e.RemotePull(ctx, "other", PullOptions{Fork: true})
		var ref *RemoteRefusal
		if !errors.As(err, &ref) || !slices.ContainsFunc(ref.Busy, func(s string) bool { return strings.HasPrefix(s, wt) }) {
			t.Fatalf("pull with a guest suspect in the follower: %v", err)
		}
		return
	}
	if _, err := b.e.RemotePull(ctx, "other", PullOptions{Fork: true}); err != nil {
		t.Fatal(err)
	}
	w, _ := b.e.Worktree(wt)
	if !slices.Equal(w.Included, []string{"vendor/"}) {
		t.Errorf("the follow dropped a local field: included %v", w.Included)
	}
	evs, _ := b.e.Events(thread)
	owned := OwnedAt(evs, evs[len(evs)-1].Seq)
	if _, ok := owned[wt]; !ok || w.Owner != thread || !hasPath(t, b.e, wt, "b.txt") {
		t.Errorf("after the second split: owner %q, the thread owns %v", w.Owner, owned)
	}
	if pr, err := b.e.RemotePull(ctx, "other", PullOptions{}); err != nil || !pr.UpToDate {
		t.Errorf("pull again: %+v, %v", pr, err)
	}
	if _, err := b.e.RemotePush(ctx, "other", PushOptions{}); err != nil {
		t.Errorf("push: %v", err)
	}
	_ = a
}

// TestRemoteSplitReverted: a revert in this machine's forked part goes
// with it to the fork (Worktree.Reverts, at its place in the fork's
// log), and the original keeps only those in the common prefix.
func TestRemoteSplitReverted(t *testing.T) {
	_, b, wt, thread, _, _ := diverge(t)
	ctx := context.Background()
	events, err := b.e.Events(thread)
	if err != nil {
		t.Fatal(err)
	}
	last := events[len(events)-1].Seq
	if _, err := b.e.Revert(ctx, thread, RevertOptions{To: &last, Author: "Ann"}); err != nil {
		t.Fatal(err)
	}
	w, err := b.e.Worktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	if len(w.Reverts) != 1 {
		t.Fatalf("reverts %v", w.Reverts)
	}
	reverted := w.Reverts[0]
	if reverted == 0 {
		t.Fatal("the revert didn't mark the worktree")
	}
	res := b.pullWith(t, PullOptions{Fork: true})
	wf := forkOf(t, res, worktreeKey(wt))
	f, err := b.e.Worktree(wf)
	if err != nil {
		t.Fatal(err)
	}
	p := f.ForkOrigin.Seq
	if p >= reverted || !slices.Equal(f.Reverts, []int64{reverted - p}) {
		t.Errorf("fork reverts %v, want %d - %d", f.Reverts, reverted, p)
	}
	if w, err = b.e.Worktree(wt); err != nil {
		t.Fatal(err)
	}
	if len(w.Reverts) != 0 {
		t.Errorf("original reverts %v, though it never reverted", w.Reverts)
	}
}

// TestRemoteReverts: a worktree's reverts (Worktree.Reverts) travel with
// it, and two machines' additions are merged as a union, not a
// conflict.
func TestRemoteReverts(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt, thread, coA := a.start(t)
	a.work(t, thread, coA, "base.txt", "base\n")
	a.push(t)
	b.pull(t)
	revert := func(m *machine) []int64 {
		t.Helper()
		events, err := m.e.Events(thread)
		if err != nil {
			t.Fatal(err)
		}
		last := events[len(events)-1].Seq
		if _, err := m.e.Revert(ctx, thread, RevertOptions{To: &last, Author: "Ann"}); err != nil {
			t.Fatal(err)
		}
		w, err := m.e.Worktree(wt)
		if err != nil {
			t.Fatal(err)
		}
		return w.Reverts
	}
	got := revert(a)
	if len(got) != 1 {
		t.Fatalf("reverts on a: %v", got)
	}
	a.push(t)
	b.pull(t)
	w, err := b.e.Worktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(w.Reverts, got) {
		t.Fatalf("reverts on b %v, want %v", w.Reverts, got)
	}

	// Both sides adding one is merged as their union.
	// The remote's value is agreed: the merged union pushed over it
	// overwrites nothing (else every later push is refused as behind).
	merged, conflicts, agreed := merge3(doc{"reverts": json.RawMessage(`[1]`)}, doc{"reverts": json.RawMessage(`[1,3]`)}, doc{"reverts": json.RawMessage(`[1,2]`)})
	if len(conflicts) != 0 || string(merged["reverts"]) != `[1,2,3]` {
		t.Fatalf("merge3: %s %v", merged["reverts"], conflicts)
	}
	if string(agreed["reverts"]) != `[1,2]` {
		t.Fatalf("agreed reverts %s, want the remote's [1,2]", agreed["reverts"])
	}
	if _, _, agreed := merge3(nil, doc{"reverts": json.RawMessage(`[3]`)}, doc{"reverts": json.RawMessage(`[2]`)}); string(agreed["reverts"]) != `[2]` {
		t.Fatalf("agreed reverts from none %s, want [2]", agreed["reverts"])
	}
}

// TestRemoteSplitRewrittenThreadStaleCheckout: a session of a thread
// only here, rewritten in place by a split, bound in a checkout that
// stays with the original worktree, is unbound, as a forked thread's
// is.
func TestRemoteSplitRewrittenThreadStaleCheckout(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt, thread, coA := a.start(t)
	a.work(t, thread, coA, "base.txt", "base\n")
	if _, _, err := a.e.Detach(ctx, wt, thread); err != nil {
		t.Fatal(err)
	}
	a.push(t)
	b.pull(t)
	create(t, b.e, CreateOptions{Repo: b.repo})
	co := mount(t, b.e, MountOptions{Worktree: wt, Dir: filepath.Join(t.TempDir(), "co")}).Path
	id := mustCheckoutAt(t, b.e, co)
	if _, err := a.e.CreateThread(ctx, ThreadOptions{Prompt: "on a", Author: "ashley", Worktree: wt}); err != nil {
		t.Fatal(err)
	}
	a.push(t)
	tb, err := b.e.CreateThread(ctx, ThreadOptions{Prompt: "on b", Author: "ashley", Worktree: wt})
	if err != nil {
		t.Fatal(err)
	}
	// The checkout synced before the worktree's line splits: it stays.
	rec, _ := b.e.Checkout(id)
	st0, err := b.e.StateAt(wt, 0)
	if err != nil {
		t.Fatal(err)
	}
	rec.Synced = newSynced(0, st0.Manifest)
	rec.Stat = nil
	if err := b.e.saveCheckout(rec); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(co, "base.txt")); err != nil {
		t.Fatal(err)
	}
	if err := b.e.SaveSession(&Session{ID: "s-stays", Agent: "claude-code", Thread: tb.Thread.ID, Checkout: id}); err != nil {
		t.Fatal(err)
	}
	res := b.pullWith(t, PullOptions{Fork: true})
	forkOf(t, res, worktreeKey(wt))
	if c, _ := b.e.Checkout(id); c.Worktree != wt {
		t.Fatalf("the checkout moved to %s", c.Worktree)
	}
	if s, _ := b.e.Session("claude-code", "s-stays"); s.Thread != tb.Thread.ID || s.Unbound != UnboundSplit {
		t.Errorf("stayed session: %+v", s)
	}
}

// TestRemoteSplitReturning: a returning session whose return's worktree
// splits, its checkout going with this machine's line, returns to the
// worktree's fork when its thread forks too; when its thread doesn't, it
// returns no longer (the return would hand the remote's line back) and
// is unbound.
func TestRemoteSplitReturning(t *testing.T) {
	a, b, wt, thread, _, coB := diverge(t)
	other := threadOn(t, b, "something else", "")
	co := mustCheckoutAt(t, b.e, coB)
	for _, s := range []*Session{
		{ID: "s-forks", Agent: "claude-code", Thread: thread, Checkout: co, Return: &Return{Worktree: wt}, Unbound: "returning"},
		{ID: "s-stays", Agent: "claude-code", Thread: other, Checkout: co, Return: &Return{Worktree: wt}, Unbound: "returning"},
	} {
		if err := b.e.SaveSession(s); err != nil {
			t.Fatal(err)
		}
	}
	res := b.pullWith(t, PullOptions{Fork: true})
	tf, wf := forkOf(t, res, threadKey(thread)), forkOf(t, res, worktreeKey(wt))
	if c, _ := b.e.Checkout(co); c.Worktree != wf {
		t.Fatalf("the checkout is on %s, not the fork %s", c.Worktree, wf)
	}
	if s, _ := b.e.Session("claude-code", "s-forks"); s.Thread != tf || s.Return == nil || s.Return.Worktree != wf {
		t.Errorf("the session whose thread forked: %+v (return %+v)", s, s.Return)
	}
	if s, _ := b.e.Session("claude-code", "s-stays"); s.Thread != other || s.Return != nil || s.Unbound != UnboundSplitReturn {
		t.Errorf("the session whose thread stayed: %+v", s)
	}
	sameHistory(t, a, b)
}

// TestRemoteSplitReturningInPlace: a returning session of a thread here
// only, which the split rewrites in place to follow this machine's line
// under its own ID, keeps returning, to the worktree's fork.
func TestRemoteSplitReturningInPlace(t *testing.T) {
	a, b, wt, thread, _, coB := diverge(t)
	ctx := context.Background()
	if _, _, err := b.e.Detach(ctx, wt, thread); err != nil {
		t.Fatal(err)
	}
	local := threadOn(t, b, "carry on here", wt)
	co := mustCheckoutAt(t, b.e, coB)
	if err := b.e.SaveSession(&Session{ID: "s-local", Agent: "claude-code", Thread: local, Checkout: co, Return: &Return{Worktree: wt}, Unbound: "returning"}); err != nil {
		t.Fatal(err)
	}
	res := b.pullWith(t, PullOptions{Fork: true})
	wf := forkOf(t, res, worktreeKey(wt))
	if c, _ := b.e.Checkout(co); c.Worktree != wf {
		t.Fatalf("the checkout is on %s, not the fork %s", c.Worktree, wf)
	}
	s, _ := b.e.Session("claude-code", "s-local")
	if s.Thread != local || s.Return == nil || s.Return.Worktree != wf {
		t.Errorf("the session of the thread rewritten in place: %+v (return %+v)", s, s.Return)
	}
	sameHistory(t, a, b)
}
