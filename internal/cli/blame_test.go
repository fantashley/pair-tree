package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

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

// TestBlameWhyCLI: --why shows a file's lines in runs, each under who
// wrote it and the prompt or commit behind it.
func TestBlameWhyCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	r.Git("config", "user.name", "Ann")
	r.Write("f.txt", "one\ntwo\n", 0o644)
	base := r.Commit("Start the list")
	t.Chdir(r.Dir)
	out, _ := mustRun(t, "worktree", "create", "--from-working-copy")
	wt := strings.TrimSpace(out)
	mustRun(t, "worktree", "mount", wt, ".", "--existing-checkout")
	t.Setenv("PAIRTREE_AGENT_PID", strconv.Itoa(os.Getpid()))
	hook := func(name string, more map[string]any) {
		t.Helper()
		fields := map[string]any{"hook_event_name": name, "session_id": "sess-1", "cwd": r.Dir}
		for k, v := range more {
			fields[k] = v
		}
		hookIn(t, fields)
	}
	long := strings.Repeat("x", 150)
	prompt := "Add three and four to the list.\n\n\tThey are missing.\n" + long + "\nAnd a fifth line of the prompt.\n"
	hook("SessionStart", map[string]any{"source": "startup"})
	hook("UserPromptSubmit", map[string]any{"prompt": prompt})
	// Something from outside arrives in the turn before the edit, and
	// something else after it.
	mustRun(t, "thread", "note", "--kind", "review", "--ref", "https://example.com/r/1", "--author", "reviewer",
		"changes requested: the list stops at two\nand more detail")
	hook("PreToolUse", map[string]any{"tool_use_id": "toolu_1", "tool_name": "Write", "tool_input": map[string]any{}})
	r.Write("f.txt", "one\ntwo\nthree\nfour\n", 0o644)
	hook("PostToolUse", map[string]any{"tool_use_id": "toolu_1", "tool_name": "Write", "tool_response": map[string]any{}})
	time.Sleep(10 * time.Millisecond)
	mustRun(t, "thread", "note", "--kind", "ci", "--ref", "run 77", "--author", "ci", "passed")
	hook("Stop", nil)
	// The person's line, outside any turn, and one not recorded yet.
	r.Write("f.txt", "one\ntwo\nthree\nfour\nfive\n", 0o644)
	mustRun(t, "sync")
	r.Write("f.txt", "one\ntwo\nthree\nfour\nfive\nsix\n", 0o644)

	out, _ = mustRun(t, "blame", "f.txt", "--why", "--json")
	var res struct {
		engine.BlameResult
		Runs []blameRun
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || len(res.Lines) != 6 || len(res.Runs) != 4 {
		t.Fatalf("--why --json: %v\n%s", err, out)
	}
	turn := res.Runs[1]
	if turn.First != 3 || turn.Last != 4 || turn.Who != "claude-code" || turn.Thread == "" || turn.Event == nil || !turn.More ||
		len(turn.Why) != 3 || turn.Why[0] != "Add three and four to the list." || turn.Why[1] != "They are missing." ||
		turn.Why[2] != strings.Repeat("x", 99)+"…" {
		t.Errorf("the turn's run: %+v", turn)
	}
	if len(turn.Notes) != 1 || turn.Earlier != 0 || turn.Notes[0] != (blameNote{Event: *turn.Event + 1, Label: "review", Ref: "https://example.com/r/1",
		Author: "reviewer", Text: "changes requested: the list stops at two"}) {
		t.Errorf("the turn's notes: %+v", turn.Notes)
	}
	if c := res.Runs[0]; c.First != 1 || c.Last != 2 || c.Commit != base || len(c.Why) != 1 || c.Why[0] != "Start the list" || c.More {
		t.Errorf("the commit's run: %+v", c)
	}
	if p := res.Runs[2]; p.First != 5 || p.Last != 5 || p.Who != "Ann" || p.Worktree != wt || p.Seq == 0 || p.Note != "outside any turn" || len(p.Why) != 0 {
		t.Errorf("the person's run: %+v", p)
	}
	if u := res.Runs[3]; u.First != 6 || u.Status != engine.BlameUnrecorded || u.Who != "" {
		t.Errorf("the unrecorded run: %+v", u)
	}

	out, _ = mustRun(t, "blame", "f.txt", "--why")
	where := fmt.Sprintf("%s#%d", turn.Thread, *turn.Event)
	for _, want := range []string{
		"Test Author  git " + base[:12] + "  ",
		"  lines 1-2\n  > Start the list\n1) one\n2) two\n\n",
		"claude-code  " + where + "  ",
		"  lines 3-4\n  > Add three and four to the list.\n  > They are missing.\n  > " + strings.Repeat("x", 99) + "…\n" +
			"  > … (pair-tree thread show " + turn.Thread + fmt.Sprintf(" --messages %d-%d --all)\n", *turn.Event, *turn.Event) +
			fmt.Sprintf("  + note #%d (review) by reviewer · https://example.com/r/1: changes requested: the list stops at two\n3) three\n4) four\n\n", *turn.Event+1),
		fmt.Sprintf("Ann  %s@%d  ", wt, res.Runs[2].Seq),
		"  line 5\n  (outside any turn)\n5) five\n\n",
		"unrecorded  line 6\n  (not recorded yet: the next sync records it)\n6) six\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("--why doesn't have %q:\n%s", want, out)
		}
	}
	// The command it names shows the prompt.
	msg, _ := mustRun(t, "thread", "show", turn.Thread, "--messages", fmt.Sprintf("%d-%d", *turn.Event, *turn.Event))
	if !strings.Contains(msg, "And a fifth line of the prompt.") {
		t.Errorf("thread show: %s", msg)
	}
	// -L cuts runs too.
	out, _ = mustRun(t, "blame", "f.txt", "--why", "-L", "4,5")
	if !strings.Contains(out, "  line 4\n") || !strings.Contains(out, "  line 5\n") || strings.Contains(out, "3) three") {
		t.Errorf("--why -L 4,5:\n%s", out)
	}
	// A turn whose conversation is gone says so.
	// A prompt, an author and a subject with terminal controls in them
	// are printed escaped; a subject is whole however long; and a
	// prompt is read once for a run however many lines it has.
	seven := int64(7)
	ed := &engine.BlameEdit{Worktree: wt, Seq: 3, Origin: engine.OriginSync, Author: engine.Author{Kind: "agent", Name: "bot\x1b[2J"},
		Thread: "thread_000000000000", Event: &seven}
	subject := strings.Repeat("s", 150) + "\x1b[31m"
	fake := &engine.BlameResult{}
	for i := 1; i <= 50; i++ {
		fake.Lines = append(fake.Lines, engine.BlameLine{Line: i, Text: "x", Status: engine.BlameRecorded, Edit: ed})
	}
	fake.Lines = append(fake.Lines, engine.BlameLine{Line: 51, Text: "y", Status: engine.BlameGitOnly,
		Commit: &engine.BlameCommit{Commit: base, Author: "Eve\x07", Summary: subject}})
	reads := 0
	runs := blameRuns(context.Background(), fake, func(context.Context, string) ([]engine.Event, error) {
		reads++
		return []engine.Event{{Seq: 7, Text: "clear\x1b[2Jthe screen\n"}}, nil
	})
	if len(runs) != 2 || reads != 1 || runs[0].Last != 50 || len(runs[1].Why) != 1 || runs[1].Why[0] != subject || runs[1].More {
		t.Fatalf("runs %+v after %d reads", runs, reads)
	}
	var sout, serr strings.Builder
	if err := writeBlameWhy(&app{stdout: &sout, stderr: &serr}, fake, runs); err != nil {
		t.Fatal(err)
	}
	if text := sout.String(); strings.ContainsAny(text, "\x1b\x07") ||
		!strings.Contains(text, `bot\x1b[2J`) || !strings.Contains(text, `> clear\x1b[2Jthe screen`) ||
		!strings.Contains(text, `Eve\a`) || !strings.Contains(text, strings.Repeat("s", 150)+`\x1b[31m`) {
		t.Errorf("controls in --why's output:\n%q", text)
	}

	// A turn's notes end at its reply: an edit a background task made
	// later is still the turn's, but a note recorded after the reply
	// wasn't recorded in the turn. A subagent's report is no reply.
	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	no := false
	note := func(seq int64, m int, label string) engine.Event {
		return engine.Event{Seq: seq, Time: at(m), Kind: engine.EventMessage, Role: engine.RoleSystem, Author: "bot", OpensTurn: &no, Label: label, Text: label + " says"}
	}
	late := &engine.BlameEdit{Worktree: wt, Seq: 9, Origin: engine.OriginSync, Author: engine.Author{Kind: "agent", Name: "bot"},
		Thread: "thread_000000000000", Event: &seven, Time: at(60)}
	early := *late
	early.Seq, early.Time = 4, at(3)
	bg := &engine.BlameResult{Lines: []engine.BlameLine{
		{Line: 1, Text: "a", Status: engine.BlameRecorded, Edit: late},
		{Line: 2, Text: "b", Status: engine.BlameRecorded, Edit: &early},
	}}
	bgEvents := []engine.Event{
		{Seq: 7, Time: at(0), Kind: engine.EventMessage, Role: engine.RoleUser, Text: "go"},
		note(8, 1, "first"),
		{Seq: 9, Time: at(2), Kind: engine.EventMessage, Role: engine.RoleAgent, Subagent: "sub", Turn: 7, Text: "report"},
		note(10, 4, "second"),
		{Seq: 11, Time: at(5), Kind: engine.EventMessage, Role: engine.RoleAgent, Text: "done"},
		note(12, 6, "after the reply"),
		{Seq: 13, Time: at(7), Kind: engine.EventMessage, Role: engine.RoleUser, Text: "next"},
		note(14, 8, "in the next turn"),
	}
	for name, lines := range map[string][]engine.BlameLine{"both": bg.Lines, "late": bg.Lines[:1], "early": bg.Lines[1:]} {
		got := blameRuns(context.Background(), &engine.BlameResult{Lines: lines}, func(context.Context, string) ([]engine.Event, error) {
			return bgEvents, nil
		})
		var labels []string
		for _, r := range got {
			for _, n := range r.Notes {
				labels = append(labels, n.Label)
			}
		}
		// The early edit alone was made before the second note.
		want := "first,second"
		if name == "early" {
			want = "first"
		}
		if len(got) != 1 || strings.Join(labels, ",") != want {
			t.Errorf("%s: notes %q in %d runs, want %q", name, labels, len(got), want)
		}
	}

	// A turn a revert hid is still what wrote a guest's lines elsewhere,
	// and the command printed shows it: checked here on the turn itself.
	msg, _ = mustRun(t, "thread", "show", turn.Thread, "--messages", fmt.Sprintf("%d-%d", *turn.Event, *turn.Event), "--all")
	if !strings.Contains(msg, "And a fifth line of the prompt.") {
		t.Errorf("thread show --all: %s", msg)
	}

	// The conversation deleted, its lines living on in a fork: the run
	// says so.
	hook("SessionEnd", map[string]any{"reason": "exit"})
	mustRun(t, "sync")
	out, _ = mustRun(t, "thread", "fork", turn.Thread)
	fork := strings.Fields(out)[0]
	list, _ := mustRun(t, "worktree", "list", "--thread", fork, "--json")
	var wts []engine.Worktree
	if err := json.Unmarshal([]byte(list), &wts); err != nil || len(wts) != 1 {
		t.Fatalf("the fork's worktrees %s: %v", list, err)
	}
	other := filepath.Join(t.TempDir(), "fork")
	mustRun(t, "worktree", "mount", wts[0].ID, other)
	mustRun(t, "thread", "delete", turn.Thread, "--force")
	out, _ = mustRun(t, "blame", filepath.Join(other, "f.txt"), "--why", "-L", "3,4")
	if !strings.Contains(out, "claude-code  "+where+"  ") || !strings.Contains(out, "  lines 3-4\n  (the conversation was deleted)\n3) three\n") {
		t.Errorf("--why after the conversation was deleted:\n%s", out)
	}
}
