package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
)

func TestBlameCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	r.Write("f.txt", "one\ntwo\n", 0o644)
	base := r.Commit("first")
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	dir := filepath.Join(t.TempDir(), "co")
	mustRun(t, "worktree", "mount", wt, dir)
	out, _ = mustRun(t, "thread", "create", "--title", "blame", "--worktree", wt)
	thread := strings.TrimSpace(out)
	f := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(f, []byte("one\nTWO\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "sync", dir, "--agent", "claude-code")
	if err := os.WriteFile(f, []byte("one\nTWO\nthree\nfour\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, _ = mustRun(t, "blame", f)
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("blame:\n%s", out)
	}
	for i, want := range []string{
		// A manual sync makes its edits outside any turn: they name the
		// record, not the thread's event.
		"Test Author  git " + base[:12], "claude-code  " + wt + "@", "claude-code  " + wt + "@", "unrecorded   -",
	} {
		if !strings.HasPrefix(lines[i], want) {
			t.Errorf("line %d: %q, want it to start with %q", i+1, lines[i], want)
		}
	}
	if !strings.HasSuffix(lines[1], " 2) TWO") || !strings.HasSuffix(lines[3], " 4) four") {
		t.Errorf("blame:\n%s", out)
	}

	out, _ = mustRun(t, "blame", f, "-L", "2,3", "--json")
	var res engine.BlameResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("--json %s: %v", out, err)
	}
	if len(res.Lines) != 2 || res.Lines[0].Line != 2 || res.Lines[0].Status != engine.BlameRecorded ||
		res.Lines[0].Edit.Author.Name != "claude-code" || res.Lines[0].Edit.Thread != thread || res.Lines[0].Edit.Worktree != wt {
		t.Errorf("--json %s", out)
	}
	out, _ = mustRun(t, "blame", f, "-L", "4")
	if strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "4) four\n") {
		t.Errorf("-L 4: %q", out)
	}
	if code, _, _ := run(t, "blame", f, "-L", "3,2"); code == 0 {
		t.Error("-L 3,2 accepted")
	}

	// A commit made in the checkout, blamed in the project's folder after
	// a push.
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("commit", "-qam", "agent's lines")
	_, errs := mustRun(t, "sync", dir, "--author", "Ann")
	if !strings.Contains(errs, "recorded 1 new commit, matching 1 committed file ") {
		t.Errorf("sync: %s", errs)
	}
	git("push", "-q", "local", "HEAD:refs/heads/topic")
	out, _ = mustRun(t, "blame", filepath.Join(r.Dir, "f.txt"), "--revision", "topic", "--json")
	res = engine.BlameResult{}
	if err := json.Unmarshal([]byte(out), &res); err != nil || len(res.Lines) != 4 {
		t.Fatalf("--revision %s: %v", out, err)
	}
	if res.Lines[1].Status != engine.BlameRecorded || res.Lines[1].Edit.Author.Name != "claude-code" ||
		res.Lines[3].Status != engine.BlameRecorded || res.Lines[3].Edit.Author.Name != "Ann" ||
		res.Lines[0].Status != engine.BlameGitOnly || res.Lines[0].Commit.Commit != base {
		t.Errorf("--revision %s", out)
	}
}

func TestCommitAliasCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	r.Write("f.txt", "a\nb\nc\nd\ne\nf\ng\nh\n", 0o644)
	r.Commit("first")
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	dir := filepath.Join(t.TempDir(), "co")
	mustRun(t, "worktree", "mount", wt, dir)
	mustRun(t, "thread", "create", "--title", "alias", "--worktree", wt)
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("a\nb\nc\nd\ne\nf\ng\nh\nagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "sync", dir, "--agent", "claude-code")
	gitIn := func(d string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", d}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	gitIn(dir, "commit", "-qam", "agent")
	src := gitIn(dir, "rev-parse", "HEAD")
	mustRun(t, "sync", dir, "--author", "Ann")
	gitIn(dir, "push", "-q", "local", "HEAD:refs/heads/topic")
	// An edited cherry-pick in the project's folder.
	gitIn(r.Dir, "cherry-pick", "-n", src)
	r.Write("f.txt", "A\nb\nc\nd\ne\nf\ng\nh\nagent\n", 0o644)
	pick := r.Commit("picked")
	t.Chdir(r.Dir)
	blameLast := func() engine.BlameLine {
		t.Helper()
		out, _ := mustRun(t, "blame", "f.txt", "--revision", "HEAD", "--json")
		var res engine.BlameResult
		if err := json.Unmarshal([]byte(out), &res); err != nil || len(res.Lines) != 9 {
			t.Fatalf("blame %s: %v", out, err)
		}
		return res.Lines[8]
	}
	if l := blameLast(); l.Status != engine.BlameGitOnly {
		t.Errorf("before the alias: %+v", l)
	}
	out, _ = mustRun(t, "commit", "alias", "--from", src+"^.."+src, "--to", "HEAD")
	if !strings.HasPrefix(out, "aliased "+pick[:12]+" to ") || !strings.Contains(out, "1 of 1 matched line lead") {
		t.Errorf("alias: %q", out)
	}
	if l := blameLast(); l.Status != engine.BlameRecorded || l.Edit.Author.Name != "claude-code" ||
		l.Commit == nil || l.Commit.Followed == nil || l.Commit.Followed.Commit != src || l.Commit.Followed.How != engine.FollowAlias {
		t.Errorf("after the alias: %+v", l)
	}
	out, _ = mustRun(t, "commit", "alias", "list")
	if !strings.HasPrefix(out, pick[:12]+"  ") || !strings.Contains(out, "1 line") || !strings.Contains(out, "f.txt") {
		t.Errorf("list: %q", out)
	}
	out, _ = mustRun(t, "commit", "alias", "remove", "--to", "HEAD")
	if out != "removed the alias of "+pick[:12]+"\n" {
		t.Errorf("remove: %q", out)
	}
	if code, _, _ := run(t, "commit", "alias", "remove", "--to", "HEAD"); code == 0 {
		t.Error("removed twice")
	}
	out, _ = mustRun(t, "commit", "alias", "list", "--json")
	if strings.TrimSpace(out) != "[]" {
		t.Errorf("list --json: %q", out)
	}
	if code, _, _ := run(t, "commit", "alias", "--to", "HEAD"); code == 0 {
		t.Error("alias without --from")
	}
}
