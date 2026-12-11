package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/fantashley/pair-tree/internal/store"
)

// addAlias appends one alias log record to a project's log, as `commit
// alias` (or `remove`) does.
func addAlias(t *testing.T, m *machine, project string, rec CommitAlias) {
	t.Helper()
	ctx := context.Background()
	held, err := m.e.s.Lock(ctx, store.ProjectLock(project))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	log, err := m.e.s.ProjectLog(project, CommitAliasesLog)
	if err != nil {
		t.Fatal(err)
	}
	rec.Batch = store.NewID(store.PrefixBatch)
	rec.Time = m.e.now()
	if _, err := log.Append(held, rec.Batch, []any{&rec}); err != nil {
		t.Fatal(err)
	}
}

func alias(to, author string) CommitAlias {
	return CommitAlias{Kind: KindAlias, To: to, Author: author}
}

func unalias(to string) CommitAlias { return CommitAlias{Kind: KindUnalias, To: to} }

// liveAuthors returns a machine's live aliases as commit → author.
func liveAuthors(t *testing.T, m *machine, project string) map[string]string {
	t.Helper()
	live, err := m.e.liveAliases(project)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for to, al := range live {
		out[to] = al.Author
	}
	return out
}

func worktreeProject(t *testing.T, m *machine, wt string) string {
	t.Helper()
	w, err := m.e.Worktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	return w.Project
}

// divergeAliases makes the project's alias log diverge: both machines
// share c0 and c3, then a aliases c1, c2 and c3 again and pushes, while b
// aliases c2 and c4 and unaliases c3.
func divergeAliases(t *testing.T, a, b *machine, project string) {
	t.Helper()
	addAlias(t, a, project, alias("c0", "a"))
	addAlias(t, a, project, alias("c3", "a"))
	a.push(t)
	b.pull(t)
	addAlias(t, a, project, alias("c1", "a"))
	addAlias(t, a, project, alias("c2", "a"))
	addAlias(t, a, project, alias("c3", "a2"))
	a.push(t)
	addAlias(t, b, project, alias("c2", "b"))
	addAlias(t, b, project, unalias("c3"))
	addAlias(t, b, project, alias("c4", "b"))
}

var combinedAliases = map[string]string{"c0": "a", "c1": "a", "c2": "b", "c4": "b"}

var aliasOverlaps = []AliasOverlap{{To: "c2", Kind: KindAlias}, {To: "c3", Kind: KindUnalias}}

func checkOverlaps(t *testing.T, got []AliasOverlap, project string) {
	t.Helper()
	want := slices.Clone(aliasOverlaps)
	for i := range want {
		want[i].Project = project
	}
	if !slices.Equal(got, want) {
		t.Errorf("overlaps = %+v, want %+v", got, want)
	}
}

// TestRemoteAliasesCombine: a plain pull combines a diverged alias log,
// the remote's batches first, this machine's after them under new IDs,
// so this machine's record wins for a commit both changed; after a push
// both machines agree.
func TestRemoteAliasesCombine(t *testing.T) {
	a, b, _ := twoMachines(t)
	wt, _, _ := a.start(t)
	a.push(t)
	b.pull(t)
	project := worktreeProject(t, b, wt)
	divergeAliases(t, a, b, project)
	lk := aliasesKey(project)
	before, _ := b.e.readLocal()
	ours := before.logs[lk][2:]

	wantStates(t, b, map[string]string{projectKey(project): RemoteDiverged})
	res := b.pull(t)
	checkOverlaps(t, res.Aliases, project)
	if res.Appended[lk] != 6 {
		t.Errorf("appended %v", res.Appended)
	}
	if got := liveAuthors(t, b, project); !mapsEqual(got, combinedAliases) {
		t.Errorf("b's live aliases = %v, want %v", got, combinedAliases)
	}
	after, _ := b.e.readLocal()
	got := after.logs[lk]
	if len(got) != 8 {
		t.Fatalf("b's log has %d batches", len(got))
	}
	for i, ob := range ours {
		if nb := got[5+i]; nb.ID == ob.ID || len(nb.Records) != 1 {
			t.Errorf("batch %d: %s kept its ID %s", 5+i, nb.ID, ob.ID)
		}
	}
	wantStates(t, b, map[string]string{projectKey(project): RemoteAhead})

	b.push(t)
	a.pull(t)
	sameHistory(t, a, b)
	if got := liveAuthors(t, a, project); !mapsEqual(got, combinedAliases) {
		t.Errorf("a's live aliases = %v, want %v", got, combinedAliases)
	}
	if res := b.pull(t); !res.UpToDate {
		t.Errorf("b after the push: %+v", res)
	}
}

// TestRemoteAliasesCombineFork: with --fork, this machine's alias
// records keep their place after the remote's, and their spans naming
// the split worktree's local line name its fork.
func TestRemoteAliasesCombineFork(t *testing.T) {
	a, b, wt, _, _, _ := diverge(t)
	project := worktreeProject(t, b, wt)
	span := func(seq int64) map[string][]AliasSpan {
		return map[string][]AliasSpan{"b.txt": {{Line: 1, N: 1, Commit: "x", Path: "b.txt", SrcLine: 1, Hash: "h", Worktree: wt, Seq: seq}}}
	}
	addAlias(t, a, project, alias("c1", "a"))
	a.push(t)
	pb := headOf(t, b.e, wt).Seq
	rec := alias("c1", "b")
	rec.Paths = span(pb)
	addAlias(t, b, project, rec)

	if _, err := b.e.RemotePull(context.Background(), "shared", PullOptions{}); err == nil {
		t.Fatal("a plain pull took the diverged worktree")
	} else {
		var ref *RemoteRefusal
		if !errors.As(err, &ref) || slices.Contains(ref.Diverged, aliasesKey(project)) {
			t.Fatalf("plain pull: %v", err)
		}
	}
	res := b.pullWith(t, PullOptions{Fork: true})
	fork := forkOf(t, res, worktreeKey(wt))
	if len(res.Aliases) != 1 || res.Aliases[0].To != "c1" {
		t.Errorf("overlaps: %+v", res.Aliases)
	}
	live, err := b.e.liveAliases(project)
	if err != nil {
		t.Fatal(err)
	}
	al := live["c1"]
	if al == nil || al.Author != "b" {
		t.Fatalf("live c1: %+v", al)
	}
	var p int64
	for _, f := range res.Forked {
		if f.Fork == fork {
			p = f.At
		}
	}
	if sp := al.Paths["b.txt"]; len(sp) != 1 || sp[0].Worktree != fork || sp[0].Seq != pb-p {
		t.Errorf("span: %+v, want %s at %d", sp, fork, pb-p)
	}
	b.push(t)
	a.pull(t)
	sameHistory(t, a, b)
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// TestRemoteAliasesCombineInterrupted stops a combining pull at each
// step, plain and with --fork, and finishes it from the journal.
func TestRemoteAliasesCombineInterrupted(t *testing.T) {
	steps := []struct {
		name string
		nth  int
	}{
		{"remote-pull-journal", 1}, {"remote-aliases-cut", 1},
		{"remote-pull-append", 1}, {"remote-pull-append", 4}, {"remote-pull-append", 6},
		{"remote-pull-docs", 1}, {"remote-pull-receipt", 1}, {"remote-pull-clear", 1},
	}
	for _, fork := range []bool{false, true} {
		for i, st := range steps {
			name := st.name + "-" + string(rune('0'+st.nth))
			if fork {
				name = "fork-" + name
			}
			t.Run(name, func(t *testing.T) {
				a, b, _ := twoMachines(t)
				wt, thread, coA := a.start(t)
				a.work(t, thread, coA, "base.txt", "base\n")
				a.push(t)
				b.pull(t)
				project := worktreeProject(t, b, wt)
				divergeAliases(t, a, b, project)
				if fork {
					// The worktree and thread diverge too.
					create(t, b.e, CreateOptions{Repo: b.repo})
					coB := mount(t, b.e, MountOptions{Worktree: wt, Dir: filepath.Join(t.TempDir(), "cob")}).Path
					a.work(t, thread, coA, "a.txt", "from a\n")
					a.push(t)
					b.work(t, thread, coB, "b.txt", "from b\n")
				}
				ctx := context.Background()
				n := 0
				b.e.step = func(s string) error {
					if s == st.name {
						if n++; n == st.nth {
							return errors.New("stop")
						}
					}
					return nil
				}
				_, err := b.e.RemotePull(ctx, "shared", PullOptions{Fork: fork})
				b.e.step = nil
				if err == nil {
					t.Fatalf("%s didn't happen %d times", st.name, st.nth)
				}
				if _, err := os.Stat(b.e.s.PullPendingPath()); err != nil {
					t.Fatalf("no journal after stopping at %s", st.name)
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
					t.Errorf("pull didn't finish the combine: %+v", pr)
				}
				if !pr.UpToDate {
					t.Errorf("pull after finishing: %+v", pr)
				}
				if got := liveAuthors(t, b, project); !mapsEqual(got, combinedAliases) {
					t.Errorf("b's live aliases = %v, want %v", got, combinedAliases)
				}
				b.push(t)
				a.pull(t)
				sameHistory(t, a, b)
				if got := liveAuthors(t, a, project); !mapsEqual(got, combinedAliases) {
					t.Errorf("a's live aliases = %v, want %v", got, combinedAliases)
				}
			})
		}
	}
}

// TestRemoteAliasesTwoRemotes: a statement that reached a remote
// through another, under a new batch ID, keeps its identity, so it isn't
// appended again as this machine's after a later removal there.
func TestRemoteAliasesTwoRemotes(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	other := filepath.Join(t.TempDir(), "other")
	pushTo := func(m *machine, name string) {
		t.Helper()
		if _, err := m.e.RemotePush(ctx, name, PushOptions{}); err != nil {
			t.Fatalf("push to %s: %v", name, err)
		}
	}
	pullFrom := func(m *machine, name string) *PullResult {
		t.Helper()
		res, err := m.e.RemotePull(ctx, name, PullOptions{})
		if err != nil {
			t.Fatalf("pull from %s: %v", name, err)
		}
		return res
	}
	for _, m := range []*machine{a, b} {
		if _, err := m.e.RemoteAdd(ctx, "other", other); err != nil {
			t.Fatal(err)
		}
	}
	wt, _, _ := a.start(t)
	project := worktreeProject(t, a, wt)
	addAlias(t, a, project, alias("c0", "a"))
	pushTo(a, "shared")
	pushTo(a, "other")
	pullFrom(b, "shared")
	pullFrom(b, "other")

	// b publishes x to shared; a publishes y to other.
	addAlias(t, b, project, alias("x", "b"))
	pushTo(b, "shared")
	addAlias(t, a, project, alias("y", "a"))
	pushTo(a, "other")
	// b takes y from other: its x moves after it, under a new ID.
	if res := pullFrom(b, "other"); len(res.Aliases) != 0 {
		t.Errorf("overlaps from other: %+v", res.Aliases)
	}
	// a takes x from shared, removes it, and publishes that.
	pullFrom(a, "shared")
	addAlias(t, a, project, unalias("x"))
	pushTo(a, "shared")

	// b's moved x is the statement shared has: the removal stands.
	res := pullFrom(b, "shared")
	if len(res.Aliases) != 0 {
		t.Errorf("overlaps from shared: %+v", res.Aliases)
	}
	want := map[string]string{"c0": "a", "y": "a"}
	if got := liveAuthors(t, b, project); !mapsEqual(got, want) {
		t.Errorf("b's live aliases = %v, want %v", got, want)
	}
	lk := aliasesKey(project)
	count := func(m *machine) int {
		d, err := m.e.readLocal()
		if err != nil {
			t.Fatal(err)
		}
		return len(d.logs[lk])
	}
	if n := count(b); n != 4 {
		t.Errorf("b's log has %d batches, want 4 (c0, x, y, unalias)", n)
	}
	// Back and forth adds nothing new.
	pullFrom(b, "other")
	pushTo(b, "other")
	pullFrom(b, "shared")
	if got := liveAuthors(t, b, project); !mapsEqual(got, want) {
		t.Errorf("b's live aliases after other = %v, want %v", got, want)
	}
	if n := count(b); n != 4 {
		t.Errorf("b's log has %d batches after other, want 4", n)
	}
	pullFrom(a, "other")
	if got := liveAuthors(t, a, project); !mapsEqual(got, want) {
		t.Errorf("a's live aliases = %v, want %v", got, want)
	}
}

// TestRemoteAliasesOverlapOwnCopy: a remote batch that is a copy of a
// statement this machine holds (it reached the remote through another)
// isn't counted as the remote's change, so a commit this machine changed
// again isn't reported as changed on both sides (#90).
func TestRemoteAliasesOverlapOwnCopy(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	other := filepath.Join(t.TempDir(), "other")
	pushTo := func(m *machine, name string) {
		t.Helper()
		if _, err := m.e.RemotePush(ctx, name, PushOptions{}); err != nil {
			t.Fatalf("push to %s: %v", name, err)
		}
	}
	pullFrom := func(m *machine, name string) *PullResult {
		t.Helper()
		res, err := m.e.RemotePull(ctx, name, PullOptions{})
		if err != nil {
			t.Fatalf("pull from %s: %v", name, err)
		}
		return res
	}
	for _, m := range []*machine{a, b} {
		if _, err := m.e.RemoteAdd(ctx, "other", other); err != nil {
			t.Fatal(err)
		}
	}
	wt, _, _ := a.start(t)
	project := worktreeProject(t, a, wt)
	addAlias(t, a, project, alias("c0", "a"))
	pushTo(a, "shared")
	pushTo(a, "other")
	pullFrom(b, "shared")
	pullFrom(b, "other")

	// b states x on other; a states y on shared.
	addAlias(t, b, project, alias("x", "b"))
	pushTo(b, "other")
	addAlias(t, a, project, alias("y", "a"))
	pushTo(a, "shared")
	// b takes y from shared and publishes its x there, re-encoded.
	pullFrom(b, "shared")
	pushTo(b, "shared")
	// a takes x from other as it was, then changes x again.
	pullFrom(a, "other")
	addAlias(t, a, project, unalias("x"))

	// shared's x is a copy of the statement a holds: only a changed x.
	res := pullFrom(a, "shared")
	if len(res.Aliases) != 0 {
		t.Errorf("overlaps: %+v", res.Aliases)
	}
	want := map[string]string{"c0": "a", "y": "a"}
	if got := liveAuthors(t, a, project); !mapsEqual(got, want) {
		t.Errorf("a's live aliases = %v, want %v", got, want)
	}
}
