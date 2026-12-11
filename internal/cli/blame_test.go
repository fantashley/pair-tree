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

// fakeGitHub puts a gh first on PATH that answers gh api from files in
// its folder: pr.json for the pull request, commits.json for its commits,
// and exits with the code in exit, if there is one, after printing
// stderr's contents to stderr.
func fakeGitHub(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
d=` + dir + `
printf '%s\n' "$*" >> "$d/calls"
if [ -f "$d/exit" ]; then cat "$d/stderr" >&2; exit "$(cat "$d/exit")"; fi
for a; do last=$a; done
case $last in
*/commits\?per_page=100) cat "$d/commits.json" ;;
*) cat "$d/pr.json" ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

func TestCommitAliasGitHubCLI(t *testing.T) {
	gittest.Setup(t)
	gh := fakeGitHub(t)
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
	// Squash-merged on GitHub, then fetched into the project's folder.
	r.Write("f.txt", "upstream\na\nb\nc\nd\ne\nf\ng\nh\n", 0o644)
	r.Commit("upstream")
	gitIn(r.Dir, "merge", "-q", "--squash", "topic")
	squash := r.Commit("agent (#7)")
	gitIn(r.Dir, "remote", "add", "upstream", "https://github.com/acme/widget.git")
	gitIn(r.Dir, "remote", "add", "mirror", "/nowhere/mirror.git")
	parent := gitIn(r.Dir, "rev-parse", src+"^")
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(gh, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pr := func(state string, merged bool, merge string) {
		write("pr.json", `{"html_url":"https://github.com/acme/widget/pull/7","number":7,"state":"`+state+`","merged":`+
			map[bool]string{true: "true", false: "false"}[merged]+`,"merge_commit_sha":"`+merge+`","commits":1,`+
			`"head":{"sha":"`+src+`","ref":"topic","repo":{"full_name":"acme/widget"}},"base":{"sha":"`+merge+`","ref":"main","repo":{"full_name":"acme/widget"}}}`)
	}
	write("commits.json", `[{"sha":"`+src+`","parents":[{"sha":"`+parent+`"}]}]`)
	pr("closed", true, squash)
	t.Chdir(r.Dir)

	out, _ = mustRun(t, "commit", "alias", "--github", "7")
	if !strings.HasPrefix(out, "aliased "+squash[:12]+" to ") || !strings.Contains(out, "(squash of acme/widget#7): 1 of 1 matched line lead") {
		t.Errorf("alias: %q", out)
	}
	calls, _ := os.ReadFile(filepath.Join(gh, "calls"))
	if string(calls) != "api --hostname github.com repos/acme/widget/pulls/7\n"+
		"api --hostname github.com --paginate repos/acme/widget/pulls/7/commits?per_page=100\n" {
		t.Errorf("gh calls %q", calls)
	}
	out, _ = mustRun(t, "blame", "f.txt", "--revision", "HEAD", "--json")
	var res engine.BlameResult
	if err := json.Unmarshal([]byte(out), &res); err != nil || len(res.Lines) != 10 {
		t.Fatalf("blame %s: %v", out, err)
	}
	if l := res.Lines[9]; l.Status != engine.BlameRecorded || l.Edit.Author.Name != "claude-code" ||
		l.Commit == nil || l.Commit.Followed == nil || l.Commit.Followed.How != engine.FollowAlias {
		t.Errorf("after the alias: %+v", l)
	}
	out, _ = mustRun(t, "commit", "alias", "--github", "https://github.com/acme/widget/pull/7", "--json")
	var got engine.PullRequestAlias
	if err := json.Unmarshal([]byte(out), &got); err != nil || got.Method != engine.PRSquash || len(got.Aliases) != 1 || !got.Aliases[0].Replaced {
		t.Errorf("--json %s: %v", out, err)
	}

	// A merge commit needs none.
	gitIn(r.Dir, "merge", "-q", "--no-ff", "-m", "Merge pull request #7", "topic")
	pr("closed", true, gitIn(r.Dir, "rev-parse", "HEAD"))
	out, _ = mustRun(t, "commit", "alias", "--github", "#7")
	if !strings.Contains(out, "was merged with merge commit") || !strings.Contains(out, "needs no alias") {
		t.Errorf("merge: %q", out)
	}

	// Refusals.
	refuse := func(want string, args ...string) {
		t.Helper()
		code, _, errs := run(t, append([]string{"commit", "alias"}, args...)...)
		if code == 0 || !strings.Contains(errs, want) {
			t.Errorf("%v: exit %d, %q, want %q", args, code, errs, want)
		}
	}
	pr("open", false, squash)
	refuse("it is open", "--github", "7")
	pr("closed", false, squash)
	refuse("closed without being merged", "--github", "7")
	refuse("not a repository this one has as a remote", "--github", "https://github.com/other/widget/pull/7")
	refuse("--github goes without --from and --to", "--github", "7", "--to", "HEAD")
	refuse("--all-rebased goes with --github", "--from", src, "--to", "HEAD", "--all-rebased")
	write("stderr", "To get started with GitHub CLI, please run:  gh auth login\n")
	write("exit", "4")
	refuse("gh isn't logged in to github.com", "--github", "7")
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	onlyGit := t.TempDir()
	if err := os.Symlink(gitPath, filepath.Join(onlyGit, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", onlyGit)
	refuse("the GitHub CLI, gh, isn't on PATH", "--github", "7")
}
