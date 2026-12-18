package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/gitx"
)

// moveScene is a project folder, a checkout of it (dir) that has synced
// once, and a second worktree's checkout (dir2) where an agent wrote and
// committed work, pushed to the project folder as topic. See
// docs/DESIGN.md, "Checked-out commits".
type moveScene struct {
	e               *Engine
	r               *gittest.Repo
	wt, dir         string
	wt2, dir2       string
	base, c         string
	agent, agentNew string // the agent's edits in wt2, as who shows them
	f, newf         string
}

func newMoveScene(t *testing.T) *moveScene {
	t.Helper()
	sc := &moveScene{e: newEngine(t), r: gittest.Init(t)}
	sc.r.Write("f.txt", "one\ntwo\n", 0o644)
	sc.r.Write("keep.txt", "k\n", 0o644)
	sc.base = sc.r.Commit("first")
	_, sc.wt, sc.dir = threadWith(t, sc.e, sc.r.Dir)
	doSync(t, sc.e, sc.dir, SyncOptions{Author: "Bob"})
	if co := checkoutAt(t, sc.e, sc.dir); co.Commit != sc.base || co.HeadLog == "" {
		t.Fatalf("first look: commit %s, head_log %q", co.Commit, co.HeadLog)
	}
	w2 := create(t, sc.e, CreateOptions{Repo: sc.r.Dir}).Worktree
	sc.wt2 = w2.ID
	sc.dir2 = mount(t, sc.e, MountOptions{Worktree: w2.ID, Dir: filepath.Join(tempDir(t), "co2")}).Path
	write(t, sc.dir2, "f.txt", "one\ntwo\nagent\n", 0o644)
	write(t, sc.dir2, "new.txt", "new\n", 0o644)
	doSync(t, sc.e, sc.dir2, SyncOptions{Agent: "claude-code"})
	sc.agent = fmt.Sprintf("claude-code %s@%d", sc.wt2, editOf(t, sc.e, sc.wt2, "f.txt"))
	sc.agentNew = fmt.Sprintf("claude-code %s@%d", sc.wt2, editOf(t, sc.e, sc.wt2, "new.txt"))
	git(t, sc.dir2, "add", "-A")
	upstream(t, func() { git(t, sc.dir2, "commit", "-qm", "agent's work") })
	sc.c = git(t, sc.dir2, "rev-parse", "HEAD")
	doSync(t, sc.e, sc.dir2, SyncOptions{Author: "Bob"})
	git(t, sc.dir2, "push", "-q", "local", "HEAD:refs/heads/topic")
	sc.f, sc.newf = filepath.Join(sc.dir, "f.txt"), filepath.Join(sc.dir, "new.txt")
	return sc
}

// upstream makes the commits fn makes someone else's: by another
// committer, as work brought from elsewhere is.
func upstream(t *testing.T, fn func()) {
	t.Helper()
	old := os.Getenv("GIT_COMMITTER_EMAIL")
	os.Setenv("GIT_COMMITTER_EMAIL", "upstream@example.com")
	defer os.Setenv("GIT_COMMITTER_EMAIL", old)
	fn()
}

// fastForward moves dir's HEAD onto the project folder's topic.
func (sc *moveScene) fastForward(t *testing.T) {
	t.Helper()
	git(t, sc.dir, "fetch", "-q", "local", "topic")
	git(t, sc.dir, "merge", "-q", "--ff-only", "FETCH_HEAD")
}

// editsOf returns the edits a sync recorded, by path.
func editsOf(res *SyncResult) map[string][]Edit {
	out := map[string][]Edit{}
	for _, b := range res.Batches {
		for _, ed := range b.Edits {
			out[ed.Path] = append(out[ed.Path], ed)
		}
	}
	return out
}

func wantCheckoutEdit(t *testing.T, eds []Edit, commit string) {
	t.Helper()
	if len(eds) != 1 {
		t.Fatalf("edits %+v, want one checkout edit", eds)
	}
	ed := eds[0]
	if ed.Origin != OriginCheckout || ed.Commit != commit || ed.Author.Kind != AuthorUnknown || ed.Thread != "" || ed.Guest || ed.Event == nil || *ed.Event != 0 {
		t.Errorf("edit %+v, want a checkout edit of %s", ed, commit)
	}
}

func wantSyncEdit(t *testing.T, eds []Edit, author string) {
	t.Helper()
	if len(eds) != 1 || eds[0].Origin != OriginSync || eds[0].Author.Name != author || eds[0].Commit != "" {
		t.Fatalf("edits %+v, want one sync edit by %s", eds, author)
	}
}

// commitRecords returns the worktree's commit records of commit.
func commitRecords(t *testing.T, e *Engine, wt, commit string) []CommitRecord {
	t.Helper()
	lg, err := e.readWorktreeLog(wt)
	if err != nil {
		t.Fatal(err)
	}
	var out []CommitRecord
	for _, r := range lg.recs {
		if r.commit != nil && r.commit.Commit == commit {
			out = append(out, *r.commit)
		}
	}
	return out
}

func TestCheckoutEditsFastForward(t *testing.T) {
	sc := newMoveScene(t)
	e := sc.e
	sc.fastForward(t)
	res := doSync(t, e, sc.dir, SyncOptions{Author: "Bob"})
	eds := editsOf(res)
	wantCheckoutEdit(t, eds["f.txt"], sc.c)
	wantCheckoutEdit(t, eds["new.txt"], sc.c)
	if len(eds) != 2 {
		t.Errorf("edits %+v", eds)
	}
	// The commit is recorded as brought, before the edits, matching
	// nothing.
	recs := commitRecords(t, e, sc.wt, sc.c)
	if len(recs) != 1 || !recs[0].Brought || len(recs[0].Paths) != 0 || recs[0].Seq > editOf(t, e, sc.wt, "f.txt") {
		t.Errorf("records of %s: %+v", sc.c, recs)
	}
	if co := checkoutAt(t, e, sc.dir); co.Commit != sc.c || co.HeadLog == "" {
		t.Errorf("checkout at %s, head_log %q", co.Commit, co.HeadLog)
	}
	wantSynced(t, e, sc.wt, sc.dir)
	// Blame follows the commit to the agent's edit in the other
	// worktree; the lines the version before had keep theirs.
	wantWho(t, blameFile(t, e, sc.f, BlameOptions{}), "git "+sc.base, "git "+sc.base, sc.agent)
	wantWho(t, blameFile(t, e, sc.newf, BlameOptions{}), sc.agentNew)
	// --revision of the commit takes the agent's record, never the
	// brought one.
	wantWho(t, blameFile(t, e, sc.f, BlameOptions{Revision: "HEAD"}), "git "+sc.base, "git "+sc.base, sc.agent)
	// Bob's own work on top stays his, and his commit of it matches it
	// (not the checkout edit).
	write(t, sc.dir, "f.txt", "one\ntwo\nagent\nbob\n", 0o644)
	doSync(t, e, sc.dir, SyncOptions{Author: "Bob"})
	bob := fmt.Sprintf("Bob %s@%d", sc.wt, editOf(t, e, sc.wt, "f.txt"))
	git(t, sc.dir, "commit", "-qam", "bob's line")
	d := git(t, sc.dir, "rev-parse", "HEAD")
	res = doSync(t, e, sc.dir, SyncOptions{Author: "Bob"})
	if len(res.Commits) != 1 || res.Commits[0].Brought || res.Commits[0].Paths["f.txt"] == 0 {
		t.Errorf("records %+v", res.Commits)
	}
	wantWho(t, blameFile(t, e, sc.f, BlameOptions{}), "git "+sc.base, "git "+sc.base, sc.agent, bob)
	wantWho(t, blameFile(t, e, sc.f, BlameOptions{Revision: d}), "git "+sc.base, "git "+sc.base, sc.agent, bob)
}

// A commit made here, then a fast-forward onto work on top of it that
// changes another part of the same file: the file is ordinary, and the
// agent's edit keeps its lines.
func TestCheckoutEditsLocalCommitFallsBack(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\ntwo\nthree\nfour\nfive\nsix\n", 0o644)
	r.Write("other.txt", "o\n", 0o644)
	base := r.Commit("first")
	_, wt, dir := threadWith(t, e, r.Dir)
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	write(t, dir, "f.txt", "one\ntwo\nthree\nfour\nfive\nsix\nagent\n", 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	agent := fmt.Sprintf("claude-code %s@%d", wt, editOf(t, e, wt, "f.txt"))
	git(t, dir, "commit", "-qam", "agent's line")
	c := git(t, dir, "rev-parse", "HEAD")
	git(t, dir, "push", "-q", "local", "HEAD:refs/heads/topic")
	// Upstream builds on it, changing the file's first line.
	git(t, r.Dir, "checkout", "-q", "topic")
	r.Write("f.txt", "ONE\ntwo\nthree\nfour\nfive\nsix\nagent\n", 0o644)
	r.Write("other.txt", "upstream\n", 0o644)
	var u string
	upstream(t, func() { u = r.Commit("upstream") })
	git(t, dir, "fetch", "-q", "local", "topic")
	git(t, dir, "merge", "-q", "--ff-only", "FETCH_HEAD")
	res := doSync(t, e, dir, SyncOptions{Author: "Bob"})
	eds := editsOf(res)
	wantSyncEdit(t, eds["f.txt"], "Bob")
	wantCheckoutEdit(t, eds["other.txt"], u)
	bob := fmt.Sprintf("Bob %s@%d", wt, editOf(t, e, wt, "f.txt"))
	wantWho(t, blameFile(t, e, filepath.Join(dir, "f.txt"), BlameOptions{}),
		bob, "git "+base, "git "+base, "git "+base, "git "+base, "git "+base, agent)
	// The local commit is recorded with its match; upstream's as brought.
	if recs := commitRecords(t, e, wt, c); len(recs) != 1 || recs[0].Brought || recs[0].Paths["f.txt"] == 0 {
		t.Errorf("records of %s: %+v", c, recs)
	}
	if recs := commitRecords(t, e, wt, u); len(recs) != 1 || !recs[0].Brought {
		t.Errorf("records of %s: %+v", u, recs)
	}
}

// The same, rebased: a rebase proves nothing, so the whole sync is
// ordinary and the agent's edit keeps its lines.
func TestCheckoutEditsRebaseFallsBack(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\ntwo\nthree\nfour\nfive\nsix\n", 0o644)
	base := r.Commit("first")
	_, wt, dir := threadWith(t, e, r.Dir)
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	write(t, dir, "f.txt", "one\ntwo\nthree\nfour\nfive\nsix\nagent\n", 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	agent := fmt.Sprintf("claude-code %s@%d", wt, editOf(t, e, wt, "f.txt"))
	git(t, dir, "commit", "-qam", "agent's line")
	r.Write("f.txt", "ONE\ntwo\nthree\nfour\nfive\nsix\n", 0o644)
	r.Write("up.txt", "up\n", 0o644)
	r.Commit("upstream")
	git(t, dir, "fetch", "-q", "local", "main")
	git(t, dir, "rebase", "-q", "FETCH_HEAD")
	res := doSync(t, e, dir, SyncOptions{Author: "Bob"})
	eds := editsOf(res)
	wantSyncEdit(t, eds["f.txt"], "Bob")
	wantSyncEdit(t, eds["up.txt"], "Bob")
	bob := fmt.Sprintf("Bob %s@%d", wt, editOf(t, e, wt, "f.txt"))
	wantWho(t, blameFile(t, e, filepath.Join(dir, "f.txt"), BlameOptions{}),
		bob, "git "+base, "git "+base, "git "+base, "git "+base, "git "+base, agent)
	for _, rec := range res.Commits {
		if rec.Brought {
			t.Errorf("brought record %+v", rec)
		}
	}
}

// Moves that prove nothing are recorded as before.
func TestCheckoutEditsUnproved(t *testing.T) {
	for _, tc := range []struct {
		name string
		move func(t *testing.T, sc *moveScene)
	}{
		{"reset", func(t *testing.T, sc *moveScene) {
			git(t, sc.dir, "fetch", "-q", "local", "topic")
			git(t, sc.dir, "reset", "-q", "--hard", "FETCH_HEAD")
		}},
		{"cherry-pick", func(t *testing.T, sc *moveScene) {
			git(t, sc.dir, "fetch", "-q", "local", "topic")
			git(t, sc.dir, "cherry-pick", "FETCH_HEAD")
		}},
		{"no anchor", func(t *testing.T, sc *moveScene) {
			co := checkoutAt(t, sc.e, sc.dir)
			co.HeadLog = ""
			if err := sc.e.saveCheckout(co); err != nil {
				t.Fatal(err)
			}
			sc.fastForward(t)
		}},
		{"reflog gone", func(t *testing.T, sc *moveScene) {
			sc.fastForward(t)
			git(t, sc.dir, "reflog", "expire", "--expire=all", "--all")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := newMoveScene(t)
			tc.move(t, sc)
			res := doSync(t, sc.e, sc.dir, SyncOptions{Author: "Bob"})
			eds := editsOf(res)
			wantSyncEdit(t, eds["f.txt"], "Bob")
			wantSyncEdit(t, eds["new.txt"], "Bob")
			for _, rec := range res.Commits {
				if rec.Brought {
					t.Errorf("brought record %+v", rec)
				}
			}
		})
	}
}

// A commit made here before the last look, on a branch no sync saw, is
// the person's when a later switch reaches it.
func TestCheckoutEditsEarlierLocalCommit(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	base := r.Commit("first")
	_, _, dir := threadWith(t, e, r.Dir)
	git(t, dir, "checkout", "-q", "-b", "topic")
	write(t, dir, "mine.txt", "mine\n", 0o644)
	git(t, dir, "add", "mine.txt")
	git(t, dir, "commit", "-qm", "mine")
	git(t, dir, "checkout", "-q", "--detach", base)
	doSync(t, e, dir, SyncOptions{Author: "Bob"}) // the first look, after the commit
	git(t, dir, "checkout", "-q", "topic")
	res := doSync(t, e, dir, SyncOptions{Author: "Bob"})
	wantSyncEdit(t, editsOf(res)["mine.txt"], "Bob")
	for _, rec := range res.Commits {
		if rec.Brought {
			t.Errorf("brought record %+v", rec)
		}
	}
}

// A file that differs from the destination's version is ordinary; one
// that has it is the move's, even beside the person's other work.
func TestCheckoutEditsMixed(t *testing.T) {
	sc := newMoveScene(t)
	e := sc.e
	// Unsynced work the switch keeps: a file the move doesn't touch.
	write(t, sc.dir, "keep.txt", "k\nmine\n", 0o644)
	sc.fastForward(t)
	write(t, sc.dir, "f.txt", "one\ntwo\nagent\nmore\n", 0o644)
	res := doSync(t, e, sc.dir, SyncOptions{Author: "Bob"})
	eds := editsOf(res)
	wantSyncEdit(t, eds["f.txt"], "Bob")
	wantSyncEdit(t, eds["keep.txt"], "Bob")
	wantCheckoutEdit(t, eds["new.txt"], sc.c)
}

// A sync interrupted at any step, then run again, records each checkout
// edit and the brought record once.
func TestCheckoutEditsInterrupted(t *testing.T) {
	for _, step := range []string{"brought-append", "brought-save", "pending", "append", "head", "finish", "commits-save"} {
		t.Run(step, func(t *testing.T) {
			sc := newMoveScene(t)
			e := sc.e
			sc.fastForward(t)
			stopAt(e, step)
			if _, err := e.Sync(context.Background(), sc.dir, SyncOptions{Author: "Bob"}); err == nil {
				t.Fatal("not stopped")
			}
			e.step = nil
			doSync(t, e, sc.dir, SyncOptions{Author: "Bob"})
			doSync(t, e, sc.dir, SyncOptions{Author: "Bob"})
			count := map[string][]Edit{}
			for _, ed := range allEdits(t, e, sc.wt) {
				count[ed.Path] = append(count[ed.Path], ed)
			}
			wantCheckoutEdit(t, count["f.txt"], sc.c)
			wantCheckoutEdit(t, count["new.txt"], sc.c)
			if recs := commitRecords(t, e, sc.wt, sc.c); len(recs) != 1 || !recs[0].Brought {
				t.Errorf("records of %s: %+v", sc.c, recs)
			}
			wantSynced(t, e, sc.wt, sc.dir)
			wantWho(t, blameFile(t, e, sc.f, BlameOptions{}), "git "+sc.base, "git "+sc.base, sc.agent)
		})
	}
}

// Interrupted after its checkout edits, then retried after a move that
// proves nothing: the brought commit isn't recorded again unmarked.
func TestCheckoutEditsInterruptedThenUnproved(t *testing.T) {
	sc := newMoveScene(t)
	e := sc.e
	sc.fastForward(t)
	stopAt(e, "commits-save")
	if _, err := e.Sync(context.Background(), sc.dir, SyncOptions{Author: "Bob"}); err == nil {
		t.Fatal("not stopped")
	}
	e.step = nil
	// A cherry-pick on top: the reflog no longer proves the move.
	sc.r.Write("side.txt", "side\n", 0o644)
	var side string
	upstream(t, func() { side = sc.r.Commit("side") })
	git(t, sc.dir, "fetch", "-q", "local", "main")
	git(t, sc.dir, "cherry-pick", side)
	res := doSync(t, e, sc.dir, SyncOptions{Author: "Bob"})
	wantSyncEdit(t, editsOf(res)["side.txt"], "Bob")
	if recs := commitRecords(t, e, sc.wt, sc.c); len(recs) != 1 || !recs[0].Brought {
		t.Errorf("records of %s: %+v", sc.c, recs)
	}
	head := git(t, sc.dir, "rev-parse", "HEAD")
	if recs := commitRecords(t, e, sc.wt, head); len(recs) != 1 || recs[0].Brought {
		t.Errorf("records of %s: %+v", head, recs)
	}
}

// A brought record stops only the checkout that wrote it: another
// checkout of the same worktree, where the commit was made, records it
// with its match.
func TestCheckoutEditsBroughtThenLocal(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	r.Commit("first")
	w, a, b := twoCheckouts(t, e, r)
	doSync(t, e, a, SyncOptions{Author: "Bob"})
	doSync(t, e, b, SyncOptions{Author: "Bob"})
	write(t, b, "f.txt", "one\nagent\n", 0o644)
	doSync(t, e, b, SyncOptions{Agent: "claude-code"})
	s := editOf(t, e, w.ID, "f.txt")
	upstream(t, func() { git(t, b, "commit", "-qam", "agent") })
	c := git(t, b, "rev-parse", "HEAD")
	git(t, b, "push", "-q", "local", "HEAD:refs/heads/topic")
	// A switches to it before B's next sync sees the commit.
	doSync(t, e, a, SyncOptions{Author: "Bob"})
	git(t, a, "fetch", "-q", "local", "topic")
	git(t, a, "checkout", "-q", "-f", "FETCH_HEAD") // its file is the worktree's already
	doSync(t, e, a, SyncOptions{Author: "Bob"})
	doSync(t, e, b, SyncOptions{Author: "Bob"})
	recs := commitRecords(t, e, w.ID, c)
	i := slices.IndexFunc(recs, func(r CommitRecord) bool { return !r.Brought })
	if i < 0 || recs[i].Paths["f.txt"] != s {
		t.Errorf("records of %s: %+v", c, recs)
	}
}

func jjCommit(t *testing.T, dir string) string {
	t.Helper()
	return gittest.JJ(t, dir, "log", "-r", "@-", "--no-graph", "-T", "commit_id")
}

// jj: work committed in another workspace and checked out here is
// brought; the person's own commits, however many and whatever
// bookmarks name them, are theirs.
func TestCheckoutEditsJJ(t *testing.T) {
	e := newEngine(t)
	gittest.RequireJJ(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	base := r.Commit("first")
	_, wt, dir := threadWith(t, e, r.Dir)
	gittest.JJ(t, dir, "git", "init", "--colocate")
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	ws2 := filepath.Join(tempDir(t), "ws2")
	gittest.JJ(t, dir, "workspace", "add", "--name", "ws2", ws2)
	write(t, ws2, "f.txt", "one\nelsewhere\n", 0o644)
	write(t, ws2, "theirs.txt", "theirs\n", 0o644)
	gittest.JJ(t, ws2, "commit", "-m", "elsewhere")
	c := jjCommit(t, ws2)
	gittest.JJ(t, dir, "new", c)
	if h := git(t, dir, "rev-parse", "HEAD"); h != c {
		t.Fatalf("HEAD %s, want %s", h, c)
	}
	res := doSync(t, e, dir, SyncOptions{Author: "Bob"})
	eds := editsOf(res)
	wantCheckoutEdit(t, eds["f.txt"], c)
	wantCheckoutEdit(t, eds["theirs.txt"], c)
	if recs := commitRecords(t, e, wt, c); len(recs) != 1 || !recs[0].Brought {
		t.Errorf("records of %s: %+v", c, recs)
	}
	wantWho(t, blameFile(t, e, filepath.Join(dir, "f.txt"), BlameOptions{}), "git "+base, "git "+c)
	// The person's own commits: two between syncs, the second
	// bookmarked, and a file changed only in them.
	write(t, dir, "mine.txt", "mine\n", 0o644)
	gittest.JJ(t, dir, "commit", "-m", "mine")
	write(t, dir, "mine.txt", "mine\nmore\n", 0o644)
	gittest.JJ(t, dir, "commit", "-m", "more")
	gittest.JJ(t, dir, "bookmark", "create", "mine", "-r", "@-")
	res = doSync(t, e, dir, SyncOptions{Author: "Bob"})
	wantSyncEdit(t, editsOf(res)["mine.txt"], "Bob")
	for _, rec := range res.Commits {
		if rec.Brought {
			t.Errorf("brought record %+v", rec)
		}
	}
	// A commit made here, left, then returned to is still the person's.
	write(t, dir, "back.txt", "back\n", 0o644)
	gittest.JJ(t, dir, "commit", "-m", "back")
	l := jjCommit(t, dir)
	gittest.JJ(t, dir, "new", base)
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	gittest.JJ(t, dir, "new", l)
	res = doSync(t, e, dir, SyncOptions{Author: "Bob"})
	eds = editsOf(res)
	wantSyncEdit(t, eds["back.txt"], "Bob")
	wantSyncEdit(t, eds["mine.txt"], "Bob")
	wantCheckoutEdit(t, eds["f.txt"], l)
	wantCheckoutEdit(t, eds["theirs.txt"], l)
}

// jj with a move whose commits jj can't place (made by git, here)
// proves nothing.
func TestCheckoutEditsJJGitCommit(t *testing.T) {
	e := newEngine(t)
	gittest.RequireJJ(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	r.Commit("first")
	_, _, dir := threadWith(t, e, r.Dir)
	gittest.JJ(t, dir, "git", "init", "--colocate")
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	r.Write("f.txt", "one\nupstream\n", 0o644)
	r.Commit("upstream")
	git(t, dir, "fetch", "-q", "local", "main")
	git(t, dir, "merge", "-q", "--ff-only", "FETCH_HEAD")
	res := doSync(t, e, dir, SyncOptions{Author: "Bob"})
	wantSyncEdit(t, editsOf(res)["f.txt"], "Bob")
	// Fetched by jj, it is someone else's.
	r.Write("f.txt", "one\nupstream\nfetched\n", 0o644)
	u := r.Commit("fetched")
	gittest.JJ(t, dir, "git", "fetch", "--remote", "local")
	gittest.JJ(t, dir, "new", u)
	res = doSync(t, e, dir, SyncOptions{Author: "Bob"})
	wantCheckoutEdit(t, editsOf(res)["f.txt"], u)
}

// A cherry-pick whose subject ends like a fast-forward's message is
// still a cherry-pick.
func TestCheckoutEditsFastForwardSubject(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	r.Commit("first")
	git(t, r.Dir, "checkout", "-q", "-b", "side")
	r.Write("side.txt", "side\n", 0o644)
	side := r.Commit("Import: Fast-forward")
	git(t, r.Dir, "checkout", "-q", "main")
	_, _, dir := threadWith(t, e, r.Dir)
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	git(t, dir, "fetch", "-q", "local", "side")
	// By another committer, so only the message tells.
	upstream(t, func() { git(t, dir, "cherry-pick", side) })
	res := doSync(t, e, dir, SyncOptions{Author: "Bob"})
	wantSyncEdit(t, editsOf(res)["side.txt"], "Bob")
	for _, msg := range []string{"pull: Fast-forward", "pull --ff-only local main: Fast-forward", "merge FETCH_HEAD: Fast-forward"} {
		if !isFastForward(msg) {
			t.Errorf("%q isn't a fast-forward", msg)
		}
	}
	for _, msg := range []string{"cherry-pick: Import: Fast-forward", "commit: merge x: Fast-forward", "rebase (finish): Fast-forward"} {
		if isFastForward(msg) {
			t.Errorf("%q is a fast-forward", msg)
		}
	}
}

// An amend of a commit made here before the last look keeps the whole
// commit the person's, not only what the amend added.
func TestCheckoutEditsAmendedEarlierCommit(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	base := r.Commit("first")
	_, _, dir := threadWith(t, e, r.Dir)
	git(t, dir, "checkout", "-q", "-b", "topic")
	write(t, dir, "first.txt", "first\n", 0o644)
	git(t, dir, "add", "first.txt")
	// By another committer, so only the reflog tells.
	upstream(t, func() { git(t, dir, "commit", "-qm", "first") })
	git(t, dir, "checkout", "-q", "--detach", base)
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	git(t, dir, "checkout", "-q", "topic")
	write(t, dir, "second.txt", "second\n", 0o644)
	git(t, dir, "add", "second.txt")
	upstream(t, func() { git(t, dir, "commit", "-q", "--amend", "-m", "first and second") })
	res := doSync(t, e, dir, SyncOptions{Author: "Bob"})
	eds := editsOf(res)
	wantSyncEdit(t, eds["first.txt"], "Bob")
	wantSyncEdit(t, eds["second.txt"], "Bob")
}

// Expired reflog entries may leave no gap: the person's commit they
// named still counts as theirs, by its committer, or because gc may have
// expired it.
func TestCheckoutEditsExpiredEntries(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	base := r.Commit("first")
	_, _, dir := threadWith(t, e, r.Dir)
	git(t, dir, "checkout", "-q", "-b", "topic")
	write(t, dir, "mine.txt", "mine\n", 0o644)
	git(t, dir, "add", "mine.txt")
	git(t, dir, "commit", "-qm", "mine")
	git(t, dir, "push", "-q", "local", "topic")
	git(t, dir, "checkout", "-q", "--detach", base)
	git(t, dir, "branch", "-q", "-D", "topic")
	git(t, dir, "update-ref", "-d", "refs/remotes/local/topic")
	git(t, dir, "reflog", "expire", "--expire-unreachable=now", "HEAD")
	if log := git(t, dir, "reflog", "--format=%gs"); strings.Contains(log, "commit: mine") {
		t.Fatalf("not expired:\n%s", log)
	}
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	git(t, dir, "fetch", "-q", "local", "topic")
	git(t, dir, "checkout", "-q", "FETCH_HEAD")
	res := doSync(t, e, dir, SyncOptions{Author: "Bob"})
	wantSyncEdit(t, editsOf(res)["mine.txt"], "Bob")
}

// The same, committed under another identity: gc's configured cutoff
// covers the commit, so nothing is proved.
func TestCheckoutEditsExpiredByConfig(t *testing.T) {
	for _, key := range []string{"gc.reflogExpireUnreachable", "gc.HEAD.reflogExpireUnreachable", "gc.[[:upper:]]EAD.reflogExpireUnreachable"} {
		t.Run(key, func(t *testing.T) {
			e := newEngine(t)
			r := gittest.Init(t)
			r.Write("f.txt", "one\n", 0o644)
			base := r.Commit("first")
			_, _, dir := threadWith(t, e, r.Dir)
			git(t, dir, "config", key, "now")
			git(t, dir, "checkout", "-q", "-b", "topic")
			write(t, dir, "mine.txt", "mine\n", 0o644)
			git(t, dir, "add", "mine.txt")
			upstream(t, func() { git(t, dir, "commit", "-qm", "mine") })
			git(t, dir, "push", "-q", "local", "topic")
			git(t, dir, "checkout", "-q", "--detach", base)
			git(t, dir, "branch", "-q", "-D", "topic")
			git(t, dir, "update-ref", "-d", "refs/remotes/local/topic")
			git(t, dir, "reflog", "expire", "HEAD")
			if log := git(t, dir, "reflog", "--format=%gs"); strings.Contains(log, "commit: mine") {
				t.Fatalf("not expired:\n%s", log)
			}
			doSync(t, e, dir, SyncOptions{Author: "Bob"})
			git(t, dir, "fetch", "-q", "local", "topic")
			git(t, dir, "checkout", "-q", "FETCH_HEAD")
			res := doSync(t, e, dir, SyncOptions{Author: "Bob"})
			wantSyncEdit(t, editsOf(res)["mine.txt"], "Bob")
		})
	}
}

// Rewrite inference looks only at commits some worktree recorded as its
// own: a commit only ever brought leads to no edit.
func TestCheckoutEditsBroughtNotRewriteSource(t *testing.T) {
	sc := newMoveScene(t)
	e := sc.e
	git(t, sc.r.Dir, "checkout", "-q", "topic")
	sc.r.Write("up.txt", "up\n", 0o644)
	var u string
	upstream(t, func() { u = sc.r.Commit("upstream") })
	git(t, sc.dir, "fetch", "-q", "local", "topic")
	git(t, sc.dir, "merge", "-q", "--ff-only", "FETCH_HEAD")
	doSync(t, e, sc.dir, SyncOptions{Author: "Bob"})
	w, err := e.Worktree(sc.wt)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := e.CommitIndex(context.Background(), w.Project)
	if err != nil {
		t.Fatal(err)
	}
	if ents := idx.Commits[u]; len(ents) != 1 || !ents[0].Brought {
		t.Fatalf("index of %s: %+v", u, ents)
	}
	repo, err := gitx.Open(context.Background(), sc.dir)
	if err != nil {
		t.Fatal(err)
	}
	b := &blamer{e: e, ctx: context.Background(), repo: repo, idx: idx}
	rf, err := b.finder()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rf.held[u]; ok {
		t.Errorf("brought-only %s is a rewrite candidate", u)
	}
	if _, ok := rf.held[sc.c]; !ok {
		t.Errorf("recorded %s isn't a rewrite candidate", sc.c)
	}
}

// A gap among old reflog entries (gc expires unreachable ones without
// rewriting the rest), however old its entries say they are, leaves the
// move unproved: reflog times can be set, so none bounds what the gap
// hides. The fast-forward's files are ordinary sync edits.
func TestCheckoutEditsOldReflogGap(t *testing.T) {
	sc := newMoveScene(t)
	e := sc.e
	logs := git(t, sc.dir, "rev-parse", "--git-path", "logs/HEAD")
	if !filepath.IsAbs(logs) {
		logs = filepath.Join(sc.dir, logs)
	}
	data, err := os.ReadFile(logs)
	if err != nil {
		t.Fatal(err)
	}
	// An old entry whose new commit isn't the next entry's old one, as
	// an expiry leaves it, ahead of the rest. The entries before the
	// last look's (whose hash is the anchor) are 40 days older, behind
	// gc's default cutoff, as a gap gc leaves is.
	zero, other := strings.Repeat("0", 40), strings.Repeat("1", 40)
	out := zero + " " + other + " Old <old@example.com> 1000000000 +0000\tcommit (initial): long ago\n"
	lines := strings.SplitAfter(strings.TrimSuffix(string(data), "\n"), "\n")
	stamp := regexp.MustCompile(`> (\d+) `)
	for i, l := range lines {
		if i < len(lines)-1 {
			l = stamp.ReplaceAllStringFunc(l, func(m string) string {
				n, _ := strconv.ParseInt(stamp.FindStringSubmatch(m)[1], 10, 64)
				return fmt.Sprintf("> %d ", n-40*24*3600)
			})
		}
		out += l
	}
	if err := os.WriteFile(logs, []byte(out+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sc.fastForward(t)
	res := doSync(t, e, sc.dir, SyncOptions{Author: "Bob"})
	eds := editsOf(res)
	wantSyncEdit(t, eds["f.txt"], "Bob")
	wantSyncEdit(t, eds["new.txt"], "Bob")
}

// A gap may hide a local commit's entry: a commit made here, dated ahead
// (so the committer check doesn't catch it), whose entry was deleted by
// hand, isn't taken as brought.
func TestCheckoutEditsRecentReflogGap(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	base := r.Commit("first")
	_, _, dir := threadWith(t, e, r.Dir)
	git(t, dir, "checkout", "-q", "-b", "topic")
	write(t, dir, "mine.txt", "mine\n", 0o644)
	git(t, dir, "add", "mine.txt")
	old := os.Getenv("GIT_COMMITTER_DATE")
	os.Setenv("GIT_COMMITTER_DATE", time.Now().Add(time.Hour).Format(time.RFC3339))
	git(t, dir, "commit", "-qm", "mine")
	os.Setenv("GIT_COMMITTER_DATE", old)
	mine := git(t, dir, "rev-parse", "HEAD")
	git(t, dir, "checkout", "-q", "--detach", base)
	git(t, dir, "reflog", "delete", "HEAD@{1}")
	if log := git(t, dir, "reflog", "--format=%gs"); strings.Contains(log, "commit: mine") {
		t.Fatalf("not deleted:\n%s", log)
	}
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	git(t, dir, "checkout", "-q", mine)
	res := doSync(t, e, dir, SyncOptions{Author: "Bob"})
	wantSyncEdit(t, editsOf(res)["mine.txt"], "Bob")
}

// A resolve refused after HEAD moved onto brought commits records
// nothing: the brought commits wait for the next sync.
func TestCheckoutEditsRefusedResolve(t *testing.T) {
	sc := newMoveScene(t)
	e := sc.e
	sc.fastForward(t)
	co := checkoutAt(t, e, sc.dir)
	before := co.Synced.Seq
	if _, err := e.Resolve(context.Background(), sc.dir, map[string]string{"f.txt": ResolveDisk}, SyncOptions{}); !errors.Is(err, ErrNotConflicted) {
		t.Fatalf("resolve: %v", err)
	}
	if recs := commitRecords(t, e, sc.wt, sc.c); len(recs) != 0 {
		t.Fatalf("a refused resolve recorded %+v", recs)
	}
	if co := checkoutAt(t, e, sc.dir); co.Synced.Seq != before {
		t.Fatalf("a refused resolve moved the checkout to %d from %d", co.Synced.Seq, before)
	}
	res := doSync(t, e, sc.dir, SyncOptions{Author: "Bob"})
	wantCheckoutEdit(t, editsOf(res)["f.txt"], sc.c)
	if recs := commitRecords(t, e, sc.wt, sc.c); len(recs) != 1 || !recs[0].Brought {
		t.Fatalf("records of %s: %+v", sc.c, recs)
	}
}
