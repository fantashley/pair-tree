package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/store"
)

func blameFile(t *testing.T, e *Engine, file string, opts BlameOptions) *BlameResult {
	t.Helper()
	res, err := e.Blame(context.Background(), file, opts)
	if err != nil {
		t.Fatalf("blame %s: %v", file, err)
	}
	return res
}

// who describes each line's origin: "NAME wt@SEQ" for a recorded line,
// "git COMMIT" or "git" for a git-only one, "unrecorded".
func who(res *BlameResult) []string {
	out := make([]string, len(res.Lines))
	for i, l := range res.Lines {
		switch l.Status {
		case BlameRecorded:
			out[i] = fmt.Sprintf("%s %s@%d", l.Edit.Author.Name, l.Edit.Worktree, l.Edit.Seq)
		case BlameGitOnly:
			out[i] = "git"
			if l.Commit != nil {
				out[i] += " " + l.Commit.Commit
			}
		default:
			out[i] = l.Status
		}
	}
	return out
}

func texts(res *BlameResult) string {
	var b strings.Builder
	for _, l := range res.Lines {
		b.WriteString(l.Text + "\n")
	}
	return b.String()
}

func wantWho(t *testing.T, res *BlameResult, want ...string) {
	t.Helper()
	if got := who(res); !reflect.DeepEqual(got, want) {
		t.Errorf("blame of %s:\n%s", res.Path, strings.Join(diffLines(got, want), "\n"))
	}
}

func diffLines(got, want []string) []string {
	var out []string
	for i := 0; i < max(len(got), len(want)); i++ {
		g, w := "-", "-"
		if i < len(got) {
			g = got[i]
		}
		if i < len(want) {
			w = want[i]
		}
		mark := "  "
		if g != w {
			mark = "! "
		}
		out = append(out, fmt.Sprintf("%s%d: got %q, want %q", mark, i+1, g, w))
	}
	return out
}

func lastSeq(t *testing.T, e *Engine, wt string) int64 { t.Helper(); return headOf(t, e, wt).Seq }

// editOf returns the sequence of the last edit to path.
func editOf(t *testing.T, e *Engine, wt, path string) int64 {
	t.Helper()
	eds := allEdits(t, e, wt)
	for i := len(eds) - 1; i >= 0; i-- {
		if eds[i].Path == path && eds[i].Op != "" {
			return eds[i].Seq
		}
	}
	t.Fatalf("no edit of %s in %s", path, wt)
	return 0
}

func TestBlameAuthors(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\ntwo\nthree\n", 0o644)
	base := r.Commit("first")
	thread, wt, dir := threadWith(t, e, r.Dir)
	ap := appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: "add lines", Sync: true})
	// A turn opens on the prompt, as the hooks open one.
	setTurn(t, e, thread, &OpenTurn{Session: "s1", Agent: "claude-code", Prompt: ap.Event.Seq})

	write(t, dir, "f.txt", "one\nTWO\nthree\nfour\n", 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "claude-code", InTurn: true})
	s1 := lastSeq(t, e, wt)
	write(t, dir, "f.txt", "one\nTWO\nthree\nfour\nfive\n", 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "codex", InTurn: true})
	s2 := lastSeq(t, e, wt)
	appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Author: "codex", Text: "done"})
	// The turn is left open, as a session that died without ending it
	// leaves it: a manual sync still makes its edits outside any turn.
	write(t, dir, "f.txt", "zero\none\nTWO\nthree\nfour\nfive\n", 0o644)
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	s3 := lastSeq(t, e, wt)
	// Not synced.
	write(t, dir, "f.txt", "zero\none\nTWO\nthree\nfour\nfive\nsix\n", 0o644)

	res := blameFile(t, e, filepath.Join(dir, "f.txt"), BlameOptions{})
	if res.Path != "f.txt" || res.Worktree != wt || res.Seq != s3 || res.Dir != dir {
		t.Errorf("result %+v", res)
	}
	at := func(name string, seq int64) string { return fmt.Sprintf("%s %s@%d", name, wt, seq) }
	wantWho(t, res, at("Bob", s3), "git "+base, at("claude-code", s1), "git "+base, at("claude-code", s1), at("codex", s2), "unrecorded")
	if texts(res) != "zero\none\nTWO\nthree\nfour\nfive\nsix\n" {
		t.Errorf("text %q", texts(res))
	}
	// The lines' events: the prompt of the turn each edit was made in;
	// none for Bob's, a manual sync.
	l := res.Lines
	if l[2].Edit.Thread != thread || l[2].Edit.Event == nil || *l[2].Edit.Event != ap.Event.Seq ||
		l[5].Edit.Event == nil || *l[5].Edit.Event != ap.Event.Seq ||
		l[0].Edit.Thread != thread || l[0].Edit.Event != nil {
		t.Errorf("events %+v %+v %+v", l[0].Edit, l[2].Edit, l[5].Edit)
	}
	for _, ed := range allEdits(t, e, wt) {
		want := int64(0)
		if ed.Seq == s1 || ed.Seq == s2 {
			want = ap.Event.Seq
		}
		if ed.Seq > ap.Event.Heads[wt] && (ed.Event == nil || *ed.Event != want) {
			t.Errorf("edit %d records event %v, want %d", ed.Seq, ed.Event, want)
		}
	}
	if l[2].Edit.Author != (Author{Kind: AuthorAgent, Name: "claude-code"}) || l[2].Edit.Line != 2 || l[2].Edit.Origin != OriginSync {
		t.Errorf("edit %+v", l[2].Edit)
	}
	if c := l[1].Commit; c.Author != "Test Author" || c.Summary != "first" || c.Line != 1 || c.Path != "f.txt" {
		t.Errorf("git-only commit %+v", c)
	}

	// -L limits the lines, numbered as in the file.
	part := blameFile(t, e, filepath.Join(dir, "f.txt"), BlameOptions{Start: 2, End: 3})
	if len(part.Lines) != 2 || part.Lines[0].Line != 2 || part.Lines[1].Text != "TWO" {
		t.Errorf("-L 2,3: %+v", part.Lines)
	}
	if _, err := e.Blame(context.Background(), filepath.Join(dir, "f.txt"), BlameOptions{Start: 9}); err == nil {
		t.Error("blame past the end")
	}
	// From a folder below, with a relative path.
	write(t, dir, "sub/g.txt", "g\n", 0o644)
	t.Chdir(filepath.Join(dir, "sub"))
	rel := blameFile(t, e, "g.txt", BlameOptions{})
	if rel.Path != "sub/g.txt" || !reflect.DeepEqual(who(rel), []string{"unrecorded"}) {
		t.Errorf("relative %+v", rel)
	}
	// Binary files and files outside a checkout are refused.
	write(t, dir, "bin", "\x00bin", 0o644)
	if _, err := e.Blame(context.Background(), filepath.Join(dir, "bin"), BlameOptions{}); err == nil {
		t.Error("blame of a binary file")
	}
	if _, err := e.Blame(context.Background(), filepath.Join(r.Dir, "f.txt"), BlameOptions{}); err == nil {
		t.Error("blame outside a checkout")
	}
	// JSON round trip.
	data, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var back BlameResult
	if err := json.Unmarshal(data, &back); err != nil || len(back.Lines) != 7 || back.Lines[6].Status != BlameUnrecorded || back.Lines[6].Edit != nil {
		t.Errorf("JSON %s: %v", data, err)
	}
}

func TestBlameRename(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("old.txt", "a\nb\n", 0o644)
	base := r.Commit("first")
	_, wt, dir := threadWith(t, e, r.Dir)
	write(t, dir, "old.txt", "a\nb\nagent\n", 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	s1 := lastSeq(t, e, wt)
	if err := os.Rename(filepath.Join(dir, "old.txt"), filepath.Join(dir, "new.txt")); err != nil {
		t.Fatal(err)
	}
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	if eds := allEdits(t, e, wt); eds[len(eds)-1].Op != OpRename {
		t.Fatalf("not a rename: %+v", eds[len(eds)-1])
	}
	write(t, dir, "new.txt", "a\nb\nagent\nafter\n", 0o644)
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	s3 := lastSeq(t, e, wt)
	res := blameFile(t, e, filepath.Join(dir, "new.txt"), BlameOptions{})
	wantWho(t, res, "git "+base, "git "+base, fmt.Sprintf("claude-code %s@%d", wt, s1), fmt.Sprintf("Bob %s@%d", wt, s3))
	if res.Lines[2].Edit.Path != "old.txt" || res.Lines[0].Commit.Path != "old.txt" {
		t.Errorf("paths %+v %+v", res.Lines[2].Edit, res.Lines[0].Commit)
	}
}

func TestBlameFork(t *testing.T) {
	sc := newMergeScene(t, map[string]string{"a.txt": "1\n2\n3\n"})
	e := sc.e
	// newMergeScene forked first: fork again after the parent's edits.
	write(t, sc.mainDir, "a.txt", "1\nparent\n3\n", 0o644)
	doSync(t, e, sc.mainDir, SyncOptions{Agent: "claude-code"})
	ps := lastSeq(t, e, sc.main)
	f := fork(t, e, sc.thread, ForkOptions{})
	wt, dir := forkedWorktree(t, e, f)
	write(t, dir, "a.txt", "1\nparent\n3\nfork\n", 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "codex"})
	fs := lastSeq(t, e, wt)
	res := blameFile(t, e, filepath.Join(dir, "a.txt"), BlameOptions{})
	base := git(t, sc.mainDir, "rev-parse", "HEAD")
	wantWho(t, res, "git "+base, fmt.Sprintf("claude-code %s@%d", sc.main, ps), "git "+base, fmt.Sprintf("codex %s@%d", wt, fs))
	if res.Lines[1].Edit.Thread != sc.thread || res.Lines[3].Edit.Thread != f.Thread.ID {
		t.Errorf("threads %+v %+v", res.Lines[1].Edit, res.Lines[3].Edit)
	}
}

func TestBlameMerge(t *testing.T) {
	sc := newMergeScene(t, map[string]string{"a.txt": "1\n2\n3\n4\n5\n6\n7\n", "c.txt": "x\ny\nz\n"})
	e := sc.e
	base := git(t, sc.mainDir, "rev-parse", "HEAD")
	write(t, sc.sideDir, "a.txt", "1\n2\n3\n4\n5\n6\nseven\n", 0o644)
	write(t, sc.sideDir, "b.txt", "new\nfile\n", 0o644)
	write(t, sc.sideDir, "c.txt", "x\nside\nz\n", 0o644)
	doSync(t, e, sc.sideDir, SyncOptions{Agent: "codex"})
	write(t, sc.mainDir, "a.txt", "one\n2\n3\n4\n5\n6\n7\n", 0o644)
	write(t, sc.mainDir, "c.txt", "x\nmain\nz\n", 0o644)
	doSync(t, e, sc.mainDir, SyncOptions{Agent: "claude-code"})
	side := func(p string) string { return fmt.Sprintf("codex %s@%d", sc.side, editOf(t, e, sc.side, p)) }
	main := func(p string) string { return fmt.Sprintf("claude-code %s@%d", sc.main, editOf(t, e, sc.main, p)) }
	sideA, sideB, sideC, mainA, mainC := side("a.txt"), side("b.txt"), side("c.txt"), main("a.txt"), main("c.txt")
	res := merge(t, e, sc.side, sc.main)
	if len(res.Conflicts) != 1 {
		t.Fatalf("conflicts %+v", res.Conflicts)
	}
	g := "git " + base
	wantWho(t, blameFile(t, e, filepath.Join(sc.mainDir, "a.txt"), BlameOptions{}), mainA, g, g, g, g, g, sideA)
	wantWho(t, blameFile(t, e, filepath.Join(sc.mainDir, "b.txt"), BlameOptions{}), sideB, sideB)
	// The conflict's file: each side's lines are their edits'; the
	// markers are the merge's.
	cres := blameFile(t, e, filepath.Join(sc.mainDir, "c.txt"), BlameOptions{})
	got := who(cres)
	var conflictEdit string
	for _, ed := range batchEdits(t, e, sc.main, res.Batch) {
		if ed.Path == "c.txt" {
			conflictEdit = fmt.Sprintf("Ann %s@%d", sc.main, ed.Seq)
		}
	}
	if len(got) != 7 || got[0] != g || got[1] != conflictEdit || got[2] != mainC || got[3] != conflictEdit || got[4] != sideC || got[5] != conflictEdit || got[6] != g {
		t.Errorf("conflict:\n%s\n%s", texts(cres), strings.Join(got, "\n"))
	}
	// Resolving keeps the lines that stay; the new ones are the
	// resolver's.
	write(t, sc.mainDir, "c.txt", "x\nmain\nside\nresolved\nz\n", 0o644)
	doSync(t, e, sc.mainDir, SyncOptions{Author: "Bob"})
	rs := lastSeq(t, e, sc.main)
	wantWho(t, blameFile(t, e, filepath.Join(sc.mainDir, "c.txt"), BlameOptions{}), g, mainC, sideC, fmt.Sprintf("Bob %s@%d", sc.main, rs), g)
}

func TestBlameRevert(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "a\nb\nc\n", 0o644)
	base := r.Commit("first")
	thread, wt, dir := threadWith(t, e, r.Dir)
	write(t, dir, "f.txt", "a\nann\nc\n", 0o644)
	ap := appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: "keep this", Sync: true})
	s1 := lastSeq(t, e, wt)
	write(t, dir, "f.txt", "a\nagent\nc\nmore\n", 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	appendMsg(t, e, thread, MessageOptions{Role: RoleAgent, Author: "claude-code", Text: "changed it"})
	to := ap.Event.Seq
	if _, err := e.Revert(context.Background(), thread, RevertOptions{To: &to, Author: "Ann"}); err != nil {
		t.Fatal(err)
	}
	eds := allEdits(t, e, wt)
	if last := eds[len(eds)-1]; last.Origin != OriginRevert {
		t.Fatalf("last edit %+v", last)
	}
	// The restored lines are the edits' that first wrote them.
	wantWho(t, blameFile(t, e, filepath.Join(dir, "f.txt"), BlameOptions{}), "git "+base, fmt.Sprintf("Ann %s@%d", wt, s1), "git "+base)
}

func TestBlameRevision(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\ntwo\n", 0o644)
	base := r.Commit("first")
	_, wt, dir := threadWith(t, e, r.Dir)
	write(t, dir, "f.txt", "one\ntwo\nagent\n", 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	s1 := lastSeq(t, e, wt)
	git(t, dir, "commit", "-qam", "agent's line")
	c1 := git(t, dir, "rev-parse", "HEAD")
	write(t, dir, "f.txt", "zero\none\ntwo\nagent\n", 0o644)
	res := doSync(t, e, dir, SyncOptions{Author: "Bob"})
	s2 := lastSeq(t, e, wt)
	if len(res.Commits) != 1 || res.Commits[0].Commit != c1 || res.Commits[0].Paths["f.txt"] != s1 || res.Commits[0].Seq != s2 {
		t.Errorf("records %+v", res.Commits)
	}
	// Partly staged: the committed file is one no sync saw.
	write(t, dir, "f.txt", "zero\none\ntwo\nagent\nstaged\n", 0o644)
	git(t, dir, "add", "f.txt")
	write(t, dir, "f.txt", "zero\none\ntwo\nagent\nchanged\nnot staged\n", 0o644)
	git(t, dir, "commit", "-qm", "partial")
	c2 := git(t, dir, "rev-parse", "HEAD")
	res = doSync(t, e, dir, SyncOptions{Author: "Bob"})
	if len(res.Commits) != 1 || res.Commits[0].Commit != c2 || len(res.Commits[0].Paths) != 0 {
		t.Errorf("records %+v", res.Commits)
	}
	if co := checkoutAt(t, e, dir); co.Commit != c2 || co.Synced.Seq != lastSeq(t, e, wt) {
		t.Errorf("checkout at %s, synced %d", co.Commit, co.Synced.Seq)
	}
	agent := fmt.Sprintf("claude-code %s@%d", wt, s1)
	bob := fmt.Sprintf("Bob %s@%d", wt, s2-1) // the sync's edit, then its commit record
	f := filepath.Join(dir, "f.txt")
	wantWho(t, blameFile(t, e, f, BlameOptions{Revision: "HEAD~1"}), "git "+base, "git "+base, agent)
	// The partial commit: lines a recorded version has get its edits;
	// the staged line only Git knows.
	rev := blameFile(t, e, f, BlameOptions{Revision: "HEAD"})
	wantWho(t, rev, bob, "git "+base, "git "+base, agent, "git "+c2)
	if rev.Revision != c2 || rev.Lines[3].Commit == nil || rev.Lines[3].Commit.Commit != c1 {
		t.Errorf("revision %+v", rev)
	}
	// A commit no sync recorded is git-only.
	other := filepath.Join(r.Dir, "f.txt")
	r.Write("f.txt", "one\ntwo\nupstream\n", 0o644)
	up := r.Commit("upstream")
	wantWho(t, blameFile(t, e, other, BlameOptions{Revision: "HEAD"}), "git "+base, "git "+base, "git "+up)
	// The project's folder resolves a pushed commit through the index.
	git(t, dir, "push", "-q", "local", "HEAD:refs/heads/topic")
	wantWho(t, blameFile(t, e, other, BlameOptions{Revision: "topic"}), bob, "git "+base, "git "+base, agent, "git "+c2)
	// HEAD hasn't moved: the next sync records nothing.
	if again := doSync(t, e, dir, SyncOptions{Author: "Bob"}); len(again.Commits) != 0 {
		t.Errorf("again %+v", again.Commits)
	}
	// An amended commit is new; its parent was recorded.
	git(t, dir, "commit", "-q", "--amend", "-m", "amended")
	if amended := doSync(t, e, dir, SyncOptions{Author: "Bob"}); len(amended.Commits) != 1 || amended.Commits[0].Commit != git(t, dir, "rev-parse", "HEAD") {
		t.Errorf("amended %+v", amended.Commits)
	}
}

// TestBlameRevisionJJ blames a commit made with jj in a colocated
// checkout.
func TestBlameRevisionJJ(t *testing.T) {
	if _, err := exec.LookPath("jj"); err != nil {
		t.Skip("jj is not installed")
	}
	e := newEngine(t)
	cfg := filepath.Join(t.TempDir(), "jj.toml")
	if err := os.WriteFile(cfg, []byte("user.name = \"JJ User\"\nuser.email = \"jj@example.com\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JJ_CONFIG", cfg)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	base := r.Commit("first")
	_, wt, dir := threadWith(t, e, r.Dir)
	jj := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("jj", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("jj %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	jj("git", "init", "--colocate")
	write(t, dir, "f.txt", "one\nagent\n", 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	s1 := lastSeq(t, e, wt)
	jj("describe", "-m", "agent's line")
	jj("new")
	res := doSync(t, e, dir, SyncOptions{Author: "Bob"})
	c := jj("log", "-r", "@-", "--no-graph", "-T", "commit_id")
	if len(res.Commits) != 1 || res.Commits[0].Commit != c || res.Commits[0].Paths["f.txt"] != s1 {
		t.Fatalf("records %+v (jj commit %s)", res.Commits, c)
	}
	wantWho(t, blameFile(t, e, filepath.Join(dir, "f.txt"), BlameOptions{Revision: c}), "git "+base, fmt.Sprintf("claude-code %s@%d", wt, s1))
}

func TestCommitRecordsBounded(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	r.Commit("first")
	_, wt, dir := threadWith(t, e, r.Dir)
	defer func(n int) { maxNewCommits = n }(maxNewCommits)
	maxNewCommits = 2
	for i := range 3 {
		write(t, dir, "f.txt", fmt.Sprintf("one\n%d\n", i), 0o644)
		git(t, dir, "commit", "-qam", fmt.Sprint(i))
	}
	res := doSync(t, e, dir, SyncOptions{Author: "Bob"})
	if len(res.Commits) != 2 || res.Commits[1].Commit != git(t, dir, "rev-parse", "HEAD") ||
		res.Commits[0].Commit != git(t, dir, "rev-parse", "HEAD~1") || len(res.Warnings) != 1 {
		t.Errorf("records %+v, warnings %q", res.Commits, res.Warnings)
	}
	// The oldest is an ancestor of the recorded ones: never walked again.
	git(t, dir, "commit", "-q", "--allow-empty", "-m", "more")
	again := doSync(t, e, dir, SyncOptions{Author: "Bob"})
	if len(again.Commits) != 1 || len(again.Warnings) != 0 {
		t.Errorf("again %+v, warnings %q", again.Commits, again.Warnings)
	}
	if st := headOf(t, e, wt); st.Seq != again.Seq {
		t.Errorf("head %d, synced %d", st.Seq, again.Seq)
	}
}

// TestCommitsFailed: a failure to record the commits made in a checkout
// is a warning naming the HEAD it was for, and the next sync records
// them and clears it.
func TestCommitsFailed(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	r.Commit("first")
	_, _, dir := threadWith(t, e, r.Dir)
	write(t, dir, "f.txt", "two\n", 0o644)
	git(t, dir, "commit", "-qam", "two")
	head := git(t, dir, "rev-parse", "HEAD")
	e.Fail = func(name string) error {
		if name == "commits" {
			return errors.New("injected")
		}
		return nil
	}
	res := doSync(t, e, dir, SyncOptions{Author: "Bob"})
	if res.CommitsFailed != head || len(res.Commits) != 0 || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "injected") {
		t.Errorf("failed sync: commits %+v, failed %q, warnings %q", res.Commits, res.CommitsFailed, res.Warnings)
	}
	e.Fail = nil
	res = doSync(t, e, dir, SyncOptions{Author: "Bob"})
	if res.CommitsFailed != "" || len(res.Commits) != 1 || res.Commits[0].Commit != head || len(res.Warnings) != 0 {
		t.Errorf("next sync: commits %+v, failed %q, warnings %q", res.Commits, res.CommitsFailed, res.Warnings)
	}
}

// TestStatusHeadMoved: a commit of what was synced changes no file;
// status says HEAD moved, and an IfChanged sync records the commit, after
// which both are back to nothing to do.
func TestStatusHeadMoved(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	r.Commit("first")
	_, _, dir := threadWith(t, e, r.Dir)
	status := func() *CheckoutStatus {
		t.Helper()
		st, err := e.Status(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	head := git(t, dir, "rev-parse", "HEAD")
	// Freshly mounted at the base commit: nothing to record.
	if st := status(); st.HeadMoved || st.Commit != head {
		t.Fatalf("after the mount: %+v", st)
	}
	write(t, dir, "f.txt", "two\n", 0o644)
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	if st := status(); st.HeadMoved || st.Commit != head || len(st.Local) != 0 {
		t.Fatalf("before the commit: %+v", st)
	}
	git(t, dir, "commit", "-qam", "two")
	head = git(t, dir, "rev-parse", "HEAD")
	if st := status(); !st.HeadMoved || st.Commit != head || len(st.Local) != 0 {
		t.Fatalf("after the commit: %+v", st)
	}
	res := doSync(t, e, dir, SyncOptions{Author: "Bob", IfChanged: true})
	if res.UpToDate || len(res.Commits) != 1 || res.Commits[0].Commit != head || len(res.Batches) != 0 {
		t.Fatalf("sync: %+v", res)
	}
	if st := status(); st.HeadMoved || st.SyncedSeq != st.HeadSeq {
		t.Errorf("after the sync: %+v", st)
	}
	if again := doSync(t, e, dir, SyncOptions{Author: "Bob", IfChanged: true}); !again.UpToDate || len(again.Commits) != 0 {
		t.Errorf("again: %+v", again)
	}
}

func readIndex(t *testing.T, e *Engine, project string) map[string][]CommitEntry {
	t.Helper()
	idx, err := e.CommitIndex(context.Background(), project)
	if err != nil {
		t.Fatal(err)
	}
	if len(idx.Warnings) > 0 {
		t.Errorf("warnings %q", idx.Warnings)
	}
	return idx.Commits
}

func TestCommitIndexRebuilt(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "one\n", 0o644)
	r.Commit("first")
	_, wt, dir := threadWith(t, e, r.Dir)
	_, wt2, dir2 := threadWith(t, e, r.Dir)
	w, err := e.Worktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	for i, d := range []string{dir, dir2, dir} {
		write(t, d, "f.txt", fmt.Sprintf("one\n%d\n", i), 0o644)
		doSync(t, e, d, SyncOptions{Author: "Bob"})
		git(t, d, "commit", "-qam", fmt.Sprint(i))
		doSync(t, e, d, SyncOptions{Author: "Bob"})
	}
	want := readIndex(t, e, w.Project)
	if len(want) != 3 {
		t.Fatalf("index %+v", want)
	}
	for c, ents := range want {
		if len(ents) != 1 || ents[0].Paths["f.txt"] == 0 || ents[0].Worktree != wt && ents[0].Worktree != wt2 {
			t.Errorf("%s: %+v", c, ents)
		}
	}
	pdir, err := e.s.ProjectDir(w.Project)
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(pdir, CommitsLog)
	marksPath := filepath.Join(pdir, CommitsIndexFile)
	check := func(what string) {
		t.Helper()
		if got := readIndex(t, e, w.Project); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: index %+v, want %+v", what, got, want)
		}
		// Caught up: reading again changes nothing.
		before, _ := os.ReadFile(logPath)
		readIndex(t, e, w.Project)
		if after, _ := os.ReadFile(logPath); string(after) != string(before) {
			t.Errorf("%s: a second read rewrote the index", what)
		}
	}
	check("caught up")
	os.Remove(logPath)
	check("log deleted")
	os.Remove(marksPath)
	check("marks deleted")
	os.WriteFile(logPath, []byte("garbage\n"), 0o644)
	check("log damaged")
	os.WriteFile(marksPath, []byte("{"), 0o644)
	check("marks damaged")
	// A crash between appending and saving the marks: rebuilt, no
	// duplicates.
	os.Remove(logPath)
	stopAt(e, "commits-index-marks")
	if _, err := e.CommitIndex(context.Background(), w.Project); err == nil {
		t.Fatal("not stopped")
	}
	e.step = nil
	check("interrupted")
	// A commit record whose index entry was lost: the next reader
	// catches up.
	write(t, dir2, "f.txt", "one\nlast\n", 0o644)
	doSync(t, e, dir2, SyncOptions{Author: "Bob"})
	git(t, dir2, "commit", "-qam", "last")
	stopAt(e, "commits-save")
	if _, err := e.Sync(context.Background(), dir2, SyncOptions{Author: "Bob"}); err == nil {
		t.Fatal("not stopped")
	}
	e.step = nil
	got := readIndex(t, e, w.Project)
	last := git(t, dir2, "rev-parse", "HEAD")
	if len(got) != 4 || len(got[last]) != 1 || got[last][0].Worktree != wt2 {
		t.Errorf("after a lost entry: %+v", got)
	}
	// The interrupted sync saved nothing: the next one records nothing
	// again.
	if res := doSync(t, e, dir2, SyncOptions{Author: "Bob"}); len(res.Commits) != 0 {
		t.Errorf("recorded again: %+v", res.Commits)
	}
	wantSynced(t, e, wt2, dir2)
}

// manyEdits appends n edits of one file to a worktree's log, directly:
// each changes one line of a 400-line file, or adds one, by one of three
// agents.
func manyEdits(tb testing.TB, e *Engine, wt, path string, n int) []string {
	tb.Helper()
	st, err := e.Head(wt)
	if err != nil {
		tb.Fatal(err)
	}
	lines := make([]string, 400)
	for i := range lines {
		lines[i] = fmt.Sprintf("line %d\n", i)
	}
	cur := st.Manifest[path]
	before := &cur
	if _, ok := st.Manifest[path]; !ok {
		before = nil
	}
	held, err := e.s.Lock(context.Background(), store.WorktreeLock(wt))
	if err != nil {
		tb.Fatal(err)
	}
	defer held.Release()
	log, err := e.s.WorktreeLog(wt, EditsLog)
	if err != nil {
		tb.Fatal(err)
	}
	seq := st.Seq
	agents := []string{"claude-code", "codex", "antigravity"}
	for i := range n {
		if i%5 == 4 {
			lines = slices.Insert(lines, (i*13)%len(lines), fmt.Sprintf("insert %d\n", i))
		}
		lines[(i*37)%len(lines)] = fmt.Sprintf("edit %d\n", i)
		hash, err := testPutBlob(e, []byte(strings.Join(lines, "")))
		if err != nil {
			tb.Fatal(err)
		}
		after := File(ModeFile, hash)
		seq++
		ed := Edit{Seq: seq, Time: time.Now().UTC(), Op: OpWrite, Path: path, Before: before, After: &after,
			Author: Author{Kind: AuthorAgent, Name: agents[i%3]}, Origin: OriginSync}
		if _, err := log.Append(held, store.NewID(store.PrefixBatch), []any{&ed}); err != nil {
			tb.Fatal(err)
		}
		before = &after
	}
	return lines
}

// TestBlameManyEdits checks blame stays interactive on a file with
// hundreds of edits.
func TestBlameManyEdits(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("f.txt", "x\n", 0o644)
	r.Commit("first")
	w := create(t, e, CreateOptions{Repo: r.Dir}).Worktree
	lines := manyEdits(t, e, w.ID, "f.txt", 500)
	dir := mount(t, e, MountOptions{Worktree: w.ID, Dir: filepath.Join(tempDir(t), "co")}).Path
	start := time.Now()
	res := blameFile(t, e, filepath.Join(dir, "f.txt"), BlameOptions{})
	took := time.Since(start)
	t.Logf("blame of %d lines over 500 edits took %v", len(res.Lines), took)
	if texts(res) != strings.Join(lines, "") {
		t.Fatal("blamed text differs")
	}
	for i, l := range res.Lines {
		var n int
		var want int64 = 1 // "line N": the first edit's
		if _, err := fmt.Sscanf(l.Text, "edit %d", &n); err == nil {
			want = int64(n) + 1
		} else if _, err := fmt.Sscanf(l.Text, "insert %d", &n); err == nil {
			want = int64(n) + 1
		}
		if l.Status != BlameRecorded || l.Edit.Seq != want {
			t.Errorf("line %d (%q): %s %+v, want edit %d", i+1, l.Text, l.Status, l.Edit, want)
		}
	}
	if took > 20*time.Second {
		t.Errorf("blame took %v", took)
	}
}

// BenchmarkBlame blames a 400-line file with 500 edits.
func BenchmarkBlame(b *testing.B) {
	e := newEngine(b)
	r := gittest.Init(b)
	r.Write("f.txt", "x\n", 0o644)
	r.Commit("first")
	ctx := context.Background()
	c, err := e.CreateWorktree(ctx, CreateOptions{Repo: r.Dir})
	if err != nil {
		b.Fatal(err)
	}
	manyEdits(b, e, c.Worktree.ID, "f.txt", 500)
	dir := filepath.Join(b.TempDir(), "co")
	if _, err := e.Mount(ctx, MountOptions{Worktree: c.Worktree.ID, Dir: dir}); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		if _, err := e.Blame(ctx, filepath.Join(dir, "f.txt"), BlameOptions{}); err != nil {
			b.Fatal(err)
		}
	}
}

// A revert is credited through the state it restores, not the last
// version that happens to have the same bytes.
func TestBlameRevertToTarget(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("other.txt", "o\n", 0o644)
	r.Commit("first")
	thread, wt, dir := threadWith(t, e, r.Dir)
	write(t, dir, "f.txt", "same\n", 0o644)
	ap := appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Alice", Text: "create", Sync: true})
	alice := editOf(t, e, wt, "f.txt")
	remove(t, dir, "f.txt")
	appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Bob", Text: "delete", Sync: true})
	write(t, dir, "f.txt", "same\n", 0o644)
	appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Carol", Text: "recreate", Sync: true})
	write(t, dir, "f.txt", "changed\n", 0o644)
	appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Dave", Text: "change", Sync: true})
	to := ap.Event.Seq
	if _, err := e.Revert(context.Background(), thread, RevertOptions{To: &to, Author: "Ann"}); err != nil {
		t.Fatal(err)
	}
	eds := allEdits(t, e, wt)
	last := eds[len(eds)-1]
	if last.Origin != OriginRevert || last.Src == nil || *last.Src != (StateRef{Worktree: wt, Seq: ap.Event.Heads[wt]}) {
		t.Fatalf("revert edit %+v", last)
	}
	wantWho(t, blameFile(t, e, filepath.Join(dir, "f.txt"), BlameOptions{}), fmt.Sprintf("Alice %s@%d", wt, alice))
}

// Resolving a merge's modify/delete conflict with the source's side keeps
// the source's attribution, and a file a conflict's disk form shows below
// the conflict is blamed through its side.
func TestBlameResolveSides(t *testing.T) {
	sc := newMergeScene(t, map[string]string{"a.txt": "1\n2\n"})
	e := sc.e
	write(t, sc.sideDir, "a.txt", "1\nside\n", 0o644)
	write(t, sc.sideDir, "dir", "a file\n", 0o644)
	doSync(t, e, sc.sideDir, SyncOptions{Agent: "codex"})
	sideA := fmt.Sprintf("codex %s@%d", sc.side, editOf(t, e, sc.side, "a.txt"))
	remove(t, sc.mainDir, "a.txt")
	write(t, sc.mainDir, "dir/file", "in a folder\n", 0o644)
	doSync(t, e, sc.mainDir, SyncOptions{Agent: "claude-code"})
	mainFile := fmt.Sprintf("claude-code %s@%d", sc.main, editOf(t, e, sc.main, "dir/file"))
	res := merge(t, e, sc.side, sc.main)
	kinds := map[string]string{}
	for _, c := range res.Conflicts {
		kinds[c.Path] = c.Kind
	}
	if kinds["a.txt"] != ConflictModifyDelete || kinds["dir"] != ConflictType {
		t.Fatalf("conflicts %+v", res.Conflicts)
	}
	// dir/file is ours, below the conflict at dir.
	wantWho(t, blameFile(t, e, filepath.Join(sc.mainDir, "dir/file"), BlameOptions{}), mainFile)
	if _, err := e.Resolve(context.Background(), sc.mainDir, map[string]string{"a.txt": ResolveTheirs}, SyncOptions{Author: "Bob"}); err != nil {
		t.Fatal(err)
	}
	wantWho(t, blameFile(t, e, filepath.Join(sc.mainDir, "a.txt"), BlameOptions{}), "git "+git(t, sc.mainDir, "rev-parse", "HEAD"), sideA)
}

// --revision blames a path the disk no longer has, and ignores textconv
// drivers; a wrong mark in the commit index makes it rebuild.
func TestBlameRevisionEdges(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("gone/f.txt", "one\n", 0o644)
	r.Write(".gitattributes", "*.txt diff=dbl\n", 0o644)
	base := r.Commit("first")
	r.Git("config", "diff.dbl.textconv", "sed p")
	_, wt, dir := threadWith(t, e, r.Dir)
	write(t, dir, "gone/f.txt", "one\nagent\n", 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "claude-code"})
	agent := fmt.Sprintf("claude-code %s@%d", wt, editOf(t, e, wt, "gone/f.txt"))
	git(t, dir, "commit", "-qam", "agent")
	git(t, dir, "config", "diff.dbl.textconv", "sed p")
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	c := git(t, dir, "rev-parse", "HEAD")
	remove(t, dir, "gone")
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	wantWho(t, blameFile(t, e, filepath.Join(dir, "gone/f.txt"), BlameOptions{Revision: c}), "git "+base, agent)

	// A mark inside a batch: the index starts over.
	w, err := e.Worktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	pdir, err := e.s.ProjectDir(w.Project)
	if err != nil {
		t.Fatal(err)
	}
	var marks commitsMarks
	if err := store.ReadJSON(filepath.Join(pdir, CommitsIndexFile), &marks); err != nil {
		t.Fatal(err)
	}
	marks.Worktrees[wt] = commitsMark{Seq: 1, Offset: 1}
	if err := e.s.WriteJSON(filepath.Join(pdir, CommitsIndexFile), &marks); err != nil {
		t.Fatal(err)
	}
	idx, err := e.CommitIndex(context.Background(), w.Project)
	if err != nil || !idx.Rebuilt || len(idx.Commits[c]) != 1 || len(idx.Warnings) != 0 {
		t.Errorf("index %+v, %v", idx, err)
	}
	// So does a mark at the start with a sequence past it.
	if err := store.ReadJSON(filepath.Join(pdir, CommitsIndexFile), &marks); err != nil {
		t.Fatal(err)
	}
	marks.Worktrees[wt] = commitsMark{Seq: 5}
	if err := e.s.WriteJSON(filepath.Join(pdir, CommitsIndexFile), &marks); err != nil {
		t.Fatal(err)
	}
	idx, err = e.CommitIndex(context.Background(), w.Project)
	if err != nil || !idx.Rebuilt || len(idx.Commits[c]) != 1 || len(idx.Warnings) != 0 {
		t.Errorf("index %+v, %v", idx, err)
	}
}

// --revision takes the path lexically in the current folder's
// repository: a folder that is a symlink or a nested repository now
// doesn't redirect it.
func TestBlameRevisionPathChanged(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("sub/f.txt", "one\n", 0o644)
	r.Write("other/f.txt", "other\n", 0o644)
	old := r.Commit("first")
	t.Chdir(r.Dir)
	r.Git("rm", "-rq", "sub")
	if err := os.Symlink("other", r.Path("sub")); err != nil {
		t.Fatal(err)
	}
	res := blameFile(t, e, "sub/f.txt", BlameOptions{Revision: old})
	if res.Path != "sub/f.txt" || texts(res) != "one\n" || res.Dir != r.Dir {
		t.Errorf("through a symlink: %+v", res)
	}
	os.Remove(r.Path("sub"))
	nested := gittest.Init(t)
	nested.Write("f.txt", "nested\n", 0o644)
	nested.Commit("nested")
	if err := os.Rename(nested.Dir, r.Path("sub")); err != nil {
		t.Fatal(err)
	}
	res = blameFile(t, e, filepath.Join(r.Dir, "sub/f.txt"), BlameOptions{Revision: old})
	if res.Path != "sub/f.txt" || texts(res) != "one\n" {
		t.Errorf("in a nested repository: %+v", res)
	}
}

// A sync that folds a prefix collision deletes the subtree in the batch
// that records the conflict: resolving for the subtree keeps its author,
// found in the state before that batch.
func TestBlameSyncTypeConflict(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Commit("first")
	_, wt, dirA := threadWith(t, e, r.Dir)
	dirB := mount(t, e, MountOptions{Worktree: wt, Dir: filepath.Join(tempDir(t), "b")}).Path
	write(t, dirA, "dir/file", "alice\n", 0o644)
	doSync(t, e, dirA, SyncOptions{Author: "Alice"})
	alice := fmt.Sprintf("Alice %s@%d", wt, editOf(t, e, wt, "dir/file"))
	write(t, dirB, "dir", "a file\n", 0o644)
	res, err := e.Sync(context.Background(), dirB, SyncOptions{Author: "Bob"})
	if err != nil || len(res.NewConflicts()) != 1 {
		t.Fatalf("sync %+v: %v", res, err)
	}
	if _, err := e.Resolve(context.Background(), dirB, map[string]string{"dir": ResolveTheirs}, SyncOptions{Author: "Carol"}); err != nil {
		t.Fatal(err)
	}
	wantWho(t, blameFile(t, e, filepath.Join(dirB, "dir/file"), BlameOptions{}), alice)
}

// A fork copies an open conflict into its start: the files its disk form
// shows are blamed through the parent's conflict.
func TestBlameForkedConflict(t *testing.T) {
	sc := newMergeScene(t, map[string]string{"a.txt": "1\n"})
	e := sc.e
	write(t, sc.sideDir, "dir", "a file\n", 0o644)
	doSync(t, e, sc.sideDir, SyncOptions{Agent: "codex"})
	write(t, sc.mainDir, "dir/file", "in a folder\n", 0o644)
	doSync(t, e, sc.mainDir, SyncOptions{Agent: "claude-code"})
	mainFile := fmt.Sprintf("claude-code %s@%d", sc.main, editOf(t, e, sc.main, "dir/file"))
	if res := merge(t, e, sc.side, sc.main); len(res.Conflicts) != 1 {
		t.Fatalf("conflicts %+v", res.Conflicts)
	}
	f := fork(t, e, sc.thread, ForkOptions{})
	_, dir := forkedWorktree(t, e, f)
	wantWho(t, blameFile(t, e, filepath.Join(dir, "dir/file"), BlameOptions{}), mainFile)
}

// A resolution that takes one side whole credits that side, even for
// lines both sides wrote the same way.
func TestBlameResolveTakesSide(t *testing.T) {
	sc := newMergeScene(t, map[string]string{"a.txt": "1\n2\n3\n"})
	e := sc.e
	write(t, sc.sideDir, "a.txt", "1\nshared\n2\nside\n", 0o644)
	doSync(t, e, sc.sideDir, SyncOptions{Agent: "codex"})
	side := fmt.Sprintf("codex %s@%d", sc.side, editOf(t, e, sc.side, "a.txt"))
	write(t, sc.mainDir, "a.txt", "1\nshared\n2\nmain\n", 0o644)
	doSync(t, e, sc.mainDir, SyncOptions{Agent: "claude-code"})
	if res := merge(t, e, sc.side, sc.main); len(res.Conflicts) != 1 {
		t.Fatalf("conflicts %+v", res.Conflicts)
	}
	if _, err := e.Resolve(context.Background(), sc.mainDir, map[string]string{"a.txt": ResolveTheirs}, SyncOptions{Author: "Bob"}); err != nil {
		t.Fatal(err)
	}
	git0 := "git " + git(t, sc.mainDir, "rev-parse", "HEAD")
	wantWho(t, blameFile(t, e, filepath.Join(sc.mainDir, "a.txt"), BlameOptions{}), git0, side, git0, side)
}

// From outside the project, an absolute path is taken lexically below
// the repository: a folder that is a symlink now isn't followed.
func TestBlameRevisionAbsoluteThroughSymlink(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("sub/inner/f.txt", "one\n", 0o644)
	r.Write("other/inner/f.txt", "other\n", 0o644)
	old := r.Commit("first")
	r.Git("rm", "-rq", "sub")
	if err := os.Symlink("other", r.Path("sub")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(tempDir(t))
	res := blameFile(t, e, filepath.Join(r.Dir, "sub/inner/f.txt"), BlameOptions{Revision: old})
	if res.Path != "sub/inner/f.txt" || texts(res) != "one\n" {
		t.Errorf("through a symlink: %+v", res)
	}
}

// A resolution that takes one side of a type conflict between a file and
// a symlink with the same bytes credits the side it took, matched by its
// entry, not by content alone.
//
// Each side replaces a folder b/ with b in one batch, whose edits are in
// path order: b's write comes before b/x's delete.
func TestBlameResolveTakesSideByType(t *testing.T) {
	sc := newMergeScene(t, map[string]string{"a.txt": "1\n", "b/x": "x\n"})
	e := sc.e
	remove(t, sc.sideDir, "b")
	symlink(t, sc.sideDir, "target", "b")
	doSync(t, e, sc.sideDir, SyncOptions{Agent: "codex"})
	side := fmt.Sprintf("codex %s@%d", sc.side, editOf(t, e, sc.side, "b"))
	remove(t, sc.mainDir, "b")
	write(t, sc.mainDir, "b", "target", 0o644)
	doSync(t, e, sc.mainDir, SyncOptions{Agent: "claude-code"})
	if res := merge(t, e, sc.side, sc.main); len(res.Conflicts) != 1 {
		t.Fatalf("conflicts %+v", res.Conflicts)
	}
	if _, err := e.Resolve(context.Background(), sc.mainDir, map[string]string{"b": ResolveTheirs}, SyncOptions{Author: "Bob"}); err != nil {
		t.Fatal(err)
	}
	wantWho(t, blameFile(t, e, filepath.Join(sc.mainDir, "b"), BlameOptions{}), side)
}

// setTurn opens (or, with nil, closes) the thread's turn, as the hooks do.
func setTurn(t *testing.T, e *Engine, thread string, open *OpenTurn) {
	t.Helper()
	held, err := e.s.Lock(context.Background(), store.ThreadLock(thread))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	turn, err := e.Turn(thread)
	if err != nil {
		t.Fatal(err)
	}
	turn.Open = open
	if err := e.SaveTurnHeld(held, thread, turn); err != nil {
		t.Fatal(err)
	}
}

// Edits recorded before edits named their turn take the event from the
// thread's events: the last user message before them, unless an agent
// message or a revert ended its turn first.
func TestBlameEventOfOldEdits(t *testing.T) {
	e := newEngine(t)
	const th, wt = "thread_aaaaaaaaaaaa", "wt_aaaaaaaaaaaa"
	b := e.newBlamer(context.Background())
	msg := func(seq int64, role string, head int64) Event {
		return Event{Seq: seq, Kind: EventMessage, Role: role, Heads: Heads{wt: head}}
	}
	b.events[th] = []Event{
		msg(1, RoleUser, 0),
		msg(2, RoleSystem, 3),
		msg(3, RoleAgent, 5),
		msg(4, RoleUser, 7),
		{Seq: 5, Kind: EventRevert, Heads: Heads{wt: 9}},
		msg(6, RoleUser, 10),
		{Seq: 7, Kind: EventMessage, Role: RoleUser, Heads: Heads{"wt_other": 1}},
		// Detached, the reply recorded without wt, then attached again.
		{Seq: 8, Kind: EventDetach, Worktree: wt, Head: ptr(int64(12))},
		{Seq: 9, Kind: EventMessage, Role: RoleAgent, Heads: Heads{}},
		{Seq: 10, Kind: EventAttach, Worktree: wt, Head: ptr(int64(14))},
	}
	zero, four := int64(0), int64(4)
	for _, tc := range []struct {
		ed   Edit
		want int64 // 0: none
	}{
		{Edit{Seq: 1, Thread: th}, 1},
		{Edit{Seq: 4, Thread: th}, 1}, // a system message doesn't end the turn
		{Edit{Seq: 5, Thread: th}, 1}, // synced before the reply
		{Edit{Seq: 6, Thread: th}, 0}, // after the reply: no turn
		{Edit{Seq: 8, Thread: th}, 4},
		{Edit{Seq: 8, Thread: th, Origin: OriginRevert}, 0},
		{Edit{Seq: 10, Thread: th}, 0}, // after the revert
		{Edit{Seq: 11, Thread: th}, 6},
		{Edit{Seq: 11}, 0},
		{Edit{Seq: 15, Thread: th}, 0}, // after the detach

		// An edit that records its turn says.
		{Edit{Seq: 6, Thread: th, Event: &four}, 4},
		{Edit{Seq: 8, Thread: th, Event: &zero}, 0},
	} {
		got := b.event(&tc.ed, wt)
		if tc.want == 0 && got != nil || tc.want != 0 && (got == nil || *got != tc.want) {
			t.Errorf("edit %+v: event %v, want %d", tc.ed, got, tc.want)
		}
	}
}

func ptr[T any](v T) *T { return &v }
