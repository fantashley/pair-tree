package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
)

// rewriteScene is a project folder (standing in for the repository a
// pull request is merged into) and a checkout where two turns wrote and
// committed lines of f.txt, pushed to the project folder as topic.
type rewriteScene struct {
	e                  *Engine
	r                  *gittest.Repo
	thread, wt, dir    string
	base, c1, c2       string
	agent1, agent2     string
	upstream, projFile string
}

const rewriteBase = "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\nk\nl\n"

func newRewriteScene(t *testing.T) *rewriteScene {
	t.Helper()
	sc := &rewriteScene{e: newEngine(t), r: gittest.Init(t)}
	sc.r.Write("f.txt", rewriteBase, 0o644)
	sc.r.Write("other.txt", "x\n", 0o644)
	sc.base = sc.r.Commit("first")
	sc.thread, sc.wt, sc.dir = threadWith(t, sc.e, sc.r.Dir)
	write(t, sc.dir, "f.txt", "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\nk\nl\nagent one\n", 0o644)
	doSync(t, sc.e, sc.dir, SyncOptions{Agent: "claude-code"})
	s1 := lastSeq(t, sc.e, sc.wt)
	git(t, sc.dir, "commit", "-qam", "one")
	sc.c1 = git(t, sc.dir, "rev-parse", "HEAD")
	doSync(t, sc.e, sc.dir, SyncOptions{Author: "Bob"})
	write(t, sc.dir, "f.txt", "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\nk\nl\nagent one\nagent two\n", 0o644)
	doSync(t, sc.e, sc.dir, SyncOptions{Agent: "codex"})
	s2 := lastSeq(t, sc.e, sc.wt)
	git(t, sc.dir, "commit", "-qam", "two")
	sc.c2 = git(t, sc.dir, "rev-parse", "HEAD")
	doSync(t, sc.e, sc.dir, SyncOptions{Author: "Bob"})
	git(t, sc.dir, "push", "-q", "local", "HEAD:refs/heads/topic")
	sc.agent1 = fmt.Sprintf("claude-code %s@%d", sc.wt, s1)
	sc.agent2 = fmt.Sprintf("codex %s@%d", sc.wt, s2)
	// Upstream moves on, changing f.txt far from the agents' lines.
	sc.r.Write("f.txt", "upstream\n"+rewriteBase, 0o644)
	sc.upstream = sc.r.Commit("upstream")
	sc.projFile = sc.r.Path("f.txt")
	return sc
}

func (sc *rewriteScene) blame(t *testing.T) *BlameResult {
	t.Helper()
	return blameFile(t, sc.e, sc.projFile, BlameOptions{Revision: "HEAD"})
}

func gitOnly(c string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "git " + c
	}
	return out
}

func followedOf(res *BlameResult, line int) *BlameFollow {
	if c := res.Lines[line-1].Commit; c != nil {
		return c.Followed
	}
	return nil
}

// A squash merge of the two turns' commits, onto a base that moved on,
// credits each line to its own turn.
func TestBlameFollowsSquash(t *testing.T) {
	sc := newRewriteScene(t)
	sc.r.Git("merge", "-q", "--squash", "topic")
	squash := sc.r.Commit("work (#1)")
	res := sc.blame(t)
	want := append([]string{"git " + sc.upstream}, gitOnly(sc.base, 12)...)
	wantWho(t, res, append(want, sc.agent1, sc.agent2)...)
	if f := followedOf(res, 14); f == nil || f.Commit != sc.c2 || f.How != FollowInferred {
		t.Errorf("followed %+v", f)
	}
	if c := res.Lines[13].Commit; c == nil || c.Commit != squash {
		t.Errorf("commit %+v, want the squash", c)
	}
}

// A rebase merge (each commit cherry-picked onto the moved base) is
// followed commit by commit.
func TestBlameFollowsRebase(t *testing.T) {
	sc := newRewriteScene(t)
	sc.r.Git("cherry-pick", sc.c1, sc.c2)
	res := sc.blame(t)
	want := append([]string{"git " + sc.upstream}, gitOnly(sc.base, 12)...)
	wantWho(t, res, append(want, sc.agent1, sc.agent2)...)
	if f := followedOf(res, 14); f == nil || f.Commit != sc.c1 {
		t.Errorf("followed %+v", f)
	}
}

// A squash that also changes another file the source didn't, adding a
// line an agent wrote elsewhere, doesn't correspond: nothing is
// followed, not even the file that matches exactly.
func TestBlameFollowNeedsTheWholeChange(t *testing.T) {
	sc := newRewriteScene(t)
	sc.r.Git("merge", "-q", "--squash", "topic")
	sc.r.Write("other.txt", "x\nagent one\n", 0o644)
	squash := sc.r.Commit("work and more")
	want := append([]string{"git " + sc.upstream}, gitOnly(sc.base, 12)...)
	wantWho(t, sc.blame(t), append(want, "git "+squash, "git "+squash)...)
	res := blameFile(t, sc.e, sc.r.Path("other.txt"), BlameOptions{Revision: "HEAD"})
	wantWho(t, res, "git "+sc.base, "git "+squash)
}

// An edited cherry-pick isn't inferred; an alias follows the change it
// kept, and keeps doing so once the source commits are pruned.
func TestCommitAlias(t *testing.T) {
	sc := newRewriteScene(t)
	ctx := context.Background()
	e := sc.e
	// Cherry-pick the first commit, then change a line it didn't touch.
	sc.r.Git("cherry-pick", "-n", sc.c1)
	sc.r.Write("f.txt", "upstream\na\nB\nc\nd\ne\nf\ng\nh\ni\nj\nk\nl\nagent one\n", 0o644)
	pick := sc.r.Commit("picked")
	want := append([]string{"git " + sc.upstream, "git " + sc.base, "git " + pick}, gitOnly(sc.base, 10)...)
	wantWho(t, sc.blame(t), append(want, "git "+pick)...)

	// Refusals: a range that shares no change, and one no sync recorded.
	if _, err := e.AddCommitAlias(ctx, sc.r.Dir, CommitAliasOptions{From: sc.upstream, To: pick}); !errors.Is(err, ErrAliasNoMatch) {
		t.Errorf("unrelated range: %v", err)
	}
	sc.r.Git("checkout", "-q", "-b", "side", sc.base)
	sc.r.Write("f.txt", rewriteBase+"agent one\n", 0o644)
	unrecorded := sc.r.Commit("same change, unrecorded")
	sc.r.Git("checkout", "-q", "-")
	if _, err := e.AddCommitAlias(ctx, sc.r.Dir, CommitAliasOptions{From: unrecorded, To: pick}); !errors.Is(err, ErrAliasUnrecorded) {
		t.Errorf("unrecorded range: %v", err)
	}

	// Interrupted before its record: nothing is aliased.
	stopAt(e, "commit-alias-append")
	if _, err := e.AddCommitAlias(ctx, sc.r.Dir, CommitAliasOptions{From: sc.c1 + "^.." + sc.c1, To: "HEAD"}); !isStopped(err) {
		t.Fatalf("stopped: %v", err)
	}
	e.step = nil
	if got, err := e.CommitAliases(ctx, sc.r.Dir); err != nil || len(got) != 0 {
		t.Fatalf("aliases after a stop: %+v, %v", got, err)
	}
	added, err := e.AddCommitAlias(ctx, sc.r.Dir, CommitAliasOptions{From: sc.c1 + "^.." + sc.c1, To: "HEAD", Author: "Ann"})
	if err != nil {
		t.Fatal(err)
	}
	if added.Alias.To != pick || added.Lines != 1 || added.Resolved != 1 || added.Replaced ||
		len(added.Alias.From) != 1 || added.Alias.From[0] != sc.c1 || added.Alias.Author != "Ann" {
		t.Errorf("added %+v", added)
	}
	check := func(what string) {
		t.Helper()
		res := sc.blame(t)
		wantWho(t, res, append(want, sc.agent1)...)
		if f := followedOf(res, 14); f == nil || f.Commit != sc.c1 || f.How != FollowAlias {
			t.Errorf("%s: followed %+v", what, f)
		}
	}
	check("aliased")

	// The index's rebuild leaves aliases alone.
	w, err := e.Worktree(sc.wt)
	if err != nil {
		t.Fatal(err)
	}
	pdir, err := e.s.ProjectDir(w.Project)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(pdir, CommitsIndexFile)); err != nil {
		t.Fatal(err)
	}
	check("index rebuilt")

	// A second alias replaces the first.
	again, err := e.AddCommitAlias(ctx, sc.r.Dir, CommitAliasOptions{From: sc.c1, To: pick})
	if err != nil {
		t.Fatal(err)
	}
	if !again.Replaced {
		t.Errorf("again %+v", again)
	}

	// Pruned: the project folder no longer has the source commits.
	sc.r.Git("branch", "-D", "topic")
	sc.r.Git("reflog", "expire", "--expire=now", "--all")
	sc.r.Git("gc", "-q", "--prune=now")
	if out, err := exec.Command("git", "-C", sc.r.Dir, "cat-file", "-e", sc.c1+"^{commit}").CombinedOutput(); err == nil {
		t.Fatalf("c1 still there: %s", out)
	}
	check("pruned")

	// Removing it leaves none.
	list, err := e.CommitAliases(ctx, sc.r.Dir)
	if err != nil || len(list) != 1 || list[0].Lines != 1 || list[0].Unresolved != 0 {
		t.Fatalf("list %+v, %v", list, err)
	}
	// A revision names its own commit: a branch named like the alias's
	// commit, on another commit, removes nothing.
	sc.r.Git("branch", pick[:10], sc.upstream)
	if _, err := e.RemoveCommitAlias(ctx, sc.r.Dir, pick[:10]); !errors.Is(err, ErrNoAlias) {
		t.Errorf("remove through a branch: %v", err)
	}
	sc.r.Git("branch", "-D", pick[:10])
	stopAt(e, "commit-unalias-append")
	if _, err := e.RemoveCommitAlias(ctx, sc.r.Dir, pick[:10]); !isStopped(err) {
		t.Fatalf("stopped: %v", err)
	}
	e.step = nil
	if list, _ := e.CommitAliases(ctx, sc.r.Dir); len(list) != 1 {
		t.Fatalf("list after a stop %+v", list)
	}
	if removed, err := e.RemoveCommitAlias(ctx, sc.r.Dir, pick[:10]); err != nil || removed.To != pick {
		t.Fatalf("removed %+v, %v", removed, err)
	}
	if _, err := e.RemoveCommitAlias(ctx, sc.r.Dir, pick); !errors.Is(err, ErrNoAlias) {
		t.Errorf("removed twice: %v", err)
	}
	wantWho(t, sc.blame(t), append(want, "git "+pick)...)
}

// A squash's source tip needn't have touched the file: the branch's
// earlier commits did.
func TestBlameFollowsSquashOfOtherTip(t *testing.T) {
	sc := newRewriteScene(t)
	write(t, sc.dir, "other.txt", "x\ny\n", 0o644)
	doSync(t, sc.e, sc.dir, SyncOptions{Agent: "codex"})
	s3 := lastSeq(t, sc.e, sc.wt)
	git(t, sc.dir, "commit", "-qam", "three")
	doSync(t, sc.e, sc.dir, SyncOptions{Author: "Bob"})
	git(t, sc.dir, "push", "-q", "local", "HEAD:refs/heads/topic")
	sc.r.Git("merge", "-q", "--squash", "topic")
	sc.r.Commit("work (#2)")
	want := append([]string{"git " + sc.upstream}, gitOnly(sc.base, 12)...)
	wantWho(t, sc.blame(t), append(want, sc.agent1, sc.agent2)...)
	res := blameFile(t, sc.e, sc.r.Path("other.txt"), BlameOptions{Revision: "HEAD"})
	wantWho(t, res, "git "+sc.base, fmt.Sprintf("codex %s@%d", sc.wt, s3))
}

// Two recorded commits made the same change in different worktrees:
// a cherry-pick corresponds to both, whose edits differ, so its line is
// credited to neither.
func TestBlameFollowAmbiguous(t *testing.T) {
	sc := newRewriteScene(t)
	_, _, dir2 := threadWith(t, sc.e, sc.r.Dir)
	git(t, dir2, "checkout", "-q", sc.base)
	write(t, dir2, "f.txt", rewriteBase+"agent one\n", 0o644)
	doSync(t, sc.e, dir2, SyncOptions{Agent: "pi"})
	git(t, dir2, "commit", "-qam", "same change")
	doSync(t, sc.e, dir2, SyncOptions{Author: "Bob"})
	git(t, dir2, "push", "-q", "local", "HEAD:refs/heads/other")
	sc.r.Git("cherry-pick", sc.c1)
	pick := sc.r.Git("rev-parse", "HEAD")
	want := append([]string{"git " + sc.upstream}, gitOnly(sc.base, 12)...)
	wantWho(t, sc.blame(t), append(want, "git "+pick)...)
	// A checkout that saw the pick only after changing f.txt records it
	// without an exact match, and its nearest version credits the line
	// to Bob: the disagreement still leaves it git-only.
	sc.r.Git("branch", "picked")
	sc.r.Git("checkout", "-q", "--detach", sc.upstream)
	_, _, dir3 := threadWith(t, sc.e, sc.r.Dir)
	sc.r.Git("checkout", "-q", "picked")
	git(t, dir3, "fetch", "-q", "local", "picked")
	git(t, dir3, "checkout", "-q", "FETCH_HEAD")
	write(t, dir3, "f.txt", "upstream\n"+rewriteBase+"agent one\nmore\n", 0o644)
	res := doSync(t, sc.e, dir3, SyncOptions{Author: "Bob"})
	if len(res.Commits) != 1 || res.Commits[0].Commit != pick || len(res.Commits[0].Paths) != 0 {
		t.Fatalf("commits %+v", res.Commits)
	}
	wantWho(t, sc.blame(t), append(want, "git "+pick)...)
}

// A commit recorded on top of a squash isn't taken for its source.
func TestBlameFollowNotDescendants(t *testing.T) {
	sc := newRewriteScene(t)
	sc.r.Git("merge", "-q", "--squash", "topic")
	sc.r.Commit("work (#1)")
	sc.r.Git("branch", "squashed")
	_, _, dir3 := threadWith(t, sc.e, sc.r.Dir)
	write(t, dir3, "other.txt", "x\nlater\n", 0o644)
	doSync(t, sc.e, dir3, SyncOptions{Agent: "pi"})
	git(t, dir3, "commit", "-qam", "later")
	doSync(t, sc.e, dir3, SyncOptions{Author: "Bob"})
	git(t, dir3, "push", "-q", "local", "HEAD:refs/heads/later")
	want := append([]string{"git " + sc.upstream}, gitOnly(sc.base, 12)...)
	wantWho(t, blameFile(t, sc.e, sc.projFile, BlameOptions{Revision: "later"}), append(want, sc.agent1, sc.agent2)...)
}

// An edit to the second of two identical blocks isn't credited to a
// recorded edit of the first: with the same old version, changes must
// be at the same place; with another, each change's window must occur
// once.
func TestBlameFollowPlacement(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	block := "p\nq\nr\ntarget\ns\nu\nv\n"
	changed := strings.Replace(block, "target", "changed", 1)
	r.Write("f.txt", block+block, 0o644)
	base := r.Commit("first")
	_, wt, dir := threadWith(t, e, r.Dir)
	write(t, dir, "f.txt", changed+block, 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	agent := fmt.Sprintf("claude-code %s@%d", wt, lastSeq(t, e, wt))
	git(t, dir, "commit", "-qam", "first block")
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	git(t, dir, "push", "-q", "local", "HEAD:refs/heads/topic")
	blame := func(prefix []string, first, second string) {
		t.Helper()
		want := append(prefix, gitOnly(base, 3)...)
		want = append(want, first)
		want = append(want, gitOnly(base, 6)...)
		want = append(want, second)
		want = append(want, gitOnly(base, 3)...)
		wantWho(t, blameFile(t, e, r.Path("f.txt"), BlameOptions{Revision: "HEAD"}), want...)
	}
	// From the same old version: the first block's change is the
	// recorded one, the second's isn't.
	r.Git("checkout", "-q", "-b", "same", base)
	r.Write("f.txt", changed+block, 0o644)
	r.Commit("first block again")
	blame(nil, agent, "git "+base)
	r.Git("reset", "-q", "--hard", base)
	r.Write("f.txt", block+changed, 0o644)
	second := r.Commit("second block")
	blame(nil, "git "+base, "git "+second)
	// From another old version, neither change can be placed.
	r.Git("checkout", "-q", "-b", "moved", base)
	r.Write("f.txt", "top\n"+block+block, 0o644)
	up := r.Commit("upstream")
	r.Write("f.txt", "top\n"+changed+block, 0o644)
	first := r.Commit("first block, moved")
	blame([]string{"git " + up}, "git "+first, "git "+base)
}

// An alias stays bound to the record it was verified through: another
// worktree's record of the same commit doesn't take over once the first
// worktree is deleted.
func TestCommitAliasBound(t *testing.T) {
	sc := newRewriteScene(t)
	ctx := context.Background()
	e := sc.e
	// Another checkout checks out c1: its sync records the agents'
	// lines as Bob's, and c1 with them.
	_, _, dir2 := threadWith(t, e, sc.r.Dir)
	git(t, dir2, "fetch", "-q", "local", "topic")
	git(t, dir2, "checkout", "-q", sc.c1)
	doSync(t, e, dir2, SyncOptions{Author: "Bob"})
	if idx, err := e.CommitIndex(ctx, projectOf(t, e, sc.wt)); err != nil || len(idx.Commits[sc.c1]) != 2 {
		t.Fatalf("index of c1: %+v, %v", idx, err)
	}
	sc.r.Git("cherry-pick", "-n", sc.c1)
	sc.r.Write("f.txt", "upstream\na\nB\nc\nd\ne\nf\ng\nh\ni\nj\nk\nl\nagent one\n", 0o644)
	pick := sc.r.Commit("picked")
	if _, err := e.AddCommitAlias(ctx, sc.r.Dir, CommitAliasOptions{From: sc.c1, To: pick}); err != nil {
		t.Fatal(err)
	}
	want := append([]string{"git " + sc.upstream, "git " + sc.base, "git " + pick}, gitOnly(sc.base, 10)...)
	// The first to write the line wrote it.
	wantWho(t, sc.blame(t), append(want, sc.agent1)...)
	if _, err := e.DeleteThread(ctx, sc.thread, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Worktree(sc.wt); !errors.Is(err, ErrNotFound) {
		t.Fatalf("worktree after delete: %v", err)
	}
	wantWho(t, sc.blame(t), append(want, "git "+pick)...)
	list, err := e.CommitAliases(ctx, sc.r.Dir)
	if err != nil || len(list) != 1 || list[0].Unresolved != 1 {
		t.Errorf("list %+v, %v", list, err)
	}
}

func projectOf(t *testing.T, e *Engine, wt string) string {
	t.Helper()
	w, err := e.Worktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	return w.Project
}

// An alias pairs each change with the one it matches, in any order: an
// edited cherry-pick onto a file whose blocks were reordered keeps both.
func TestCommitAliasReordered(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := gittest.Init(t)
	a := "a1\na2\na3\nta\na4\na5\na6\n"
	bl := "b1\nb2\nb3\ntb\nb4\nb5\nb6\n"
	ch := func(s string) string { return strings.NewReplacer("ta", "TA", "tb", "TB").Replace(s) }
	r.Write("f.txt", "top\n"+a+bl, 0o644)
	base := r.Commit("first")
	_, wt, dir := threadWith(t, e, r.Dir)
	write(t, dir, "f.txt", "top\n"+ch(a)+ch(bl), 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	agent := fmt.Sprintf("claude-code %s@%d", wt, lastSeq(t, e, wt))
	git(t, dir, "commit", "-qam", "both")
	src := git(t, dir, "rev-parse", "HEAD")
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	git(t, dir, "push", "-q", "local", "HEAD:refs/heads/topic")
	r.Write("f.txt", "top\n"+bl+a, 0o644)
	up := r.Commit("reordered")
	r.Write("f.txt", "TOP\n"+ch(bl)+ch(a), 0o644)
	pick := r.Commit("picked, edited")
	if _, err := e.AddCommitAlias(ctx, r.Dir, CommitAliasOptions{From: src, To: pick}); err != nil {
		t.Fatal(err)
	}
	want := []string{"git " + pick}
	want = append(want, gitOnly(up, 3)...)
	want = append(want, agent)
	want = append(want, gitOnly(up, 6)...)
	want = append(want, agent)
	want = append(want, gitOnly(up, 3)...)
	res := blameFile(t, e, r.Path("f.txt"), BlameOptions{Revision: "HEAD"})
	// Unchanged lines keep the commits git blame gives them.
	for i, l := range res.Lines {
		if l.Status == BlameGitOnly && l.Commit != nil && l.Commit.Commit == base {
			want[i] = "git " + base
		}
	}
	wantWho(t, res, want...)
}

// A change of mode only inserts no lines: there is nothing to alias.
func TestCommitAliasModeOnly(t *testing.T) {
	sc := newRewriteScene(t)
	ctx := context.Background()
	if err := os.Chmod(filepath.Join(sc.dir, "f.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	doSync(t, sc.e, sc.dir, SyncOptions{Agent: "claude-code"})
	git(t, sc.dir, "commit", "-qam", "executable")
	src := git(t, sc.dir, "rev-parse", "HEAD")
	doSync(t, sc.e, sc.dir, SyncOptions{Author: "Bob"})
	git(t, sc.dir, "push", "-q", "local", "HEAD:refs/heads/topic")
	sc.r.Git("reset", "-q", "--hard", sc.c2)
	if err := os.Chmod(sc.projFile, 0o755); err != nil {
		t.Fatal(err)
	}
	sc.r.Git("commit", "-qam", "executable too")
	if _, err := sc.e.AddCommitAlias(ctx, sc.r.Dir, CommitAliasOptions{From: src, To: "HEAD"}); !errors.Is(err, ErrAliasNoMatch) {
		t.Errorf("mode only: %v", err)
	}
}

// A commit placed at the follow depth, where the commits it rewrote
// aren't followed, is cached for that depth only: a shallower visit in
// the same blame follows them.
func TestBlameFollowDepthNotCached(t *testing.T) {
	sc := newRewriteScene(t)
	sc.r.Git("merge", "-q", "--squash", "topic")
	squash := sc.r.Commit("work (#1)")
	old := maxFollowDepth
	maxFollowDepth = 1
	t.Cleanup(func() { maxFollowDepth = old })
	b := sc.e.newBlamer(context.Background())
	if _, _, _, err := b.revision(sc.projFile, sc.base); err != nil {
		t.Fatal(err)
	}
	cut, err := b.commitFile(squash, "f.txt", 1)
	if err != nil {
		t.Fatal(err)
	} else if cut != nil && len(cut.attrs) > 13 && cut.attrs[13].o != nil && cut.attrs[13].o.edit != nil {
		t.Fatalf("followed at the follow depth")
	}
	// At the same depth it is cached.
	if got, ok := b.filesAt[depthKey{squash, "f.txt", 1}]; !ok || got != cut {
		t.Fatalf("not cached for its depth: %v %p", ok, got)
	}
	if _, ok := b.files[[2]string{squash, "f.txt"}]; ok {
		t.Fatal("cached for every depth")
	}
	// A caller placed from that cached entry met the cut too: it isn't
	// cached for every depth either.
	cuts := b.cuts
	if _, err := b.commitFile(squash, "f.txt", 1); err != nil {
		t.Fatal(err)
	}
	if b.cuts == cuts {
		t.Fatal("a hit in the depth's cache hid its cut")
	}
	cf, err := b.commitFile(squash, "f.txt", 0)
	if err != nil {
		t.Fatal(err)
	}
	if cf == nil || len(cf.attrs) < 15 || cf.attrs[13].o == nil || cf.attrs[13].o.edit == nil {
		t.Fatalf("a shallower visit didn't follow the squash: %+v", cf)
	}
}
