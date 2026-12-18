package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/ghx"
)

// fakeGH answers for GitHub, in the shapes gh api prints (recorded from
// gh 2.106.1): a pull request object, and its commits as one JSON array
// per page.
type fakeGH struct {
	t     *testing.T
	pr    map[string]any
	pages [][]map[string]any
	err   error // returned by every call, if set
	calls [][]string
}

func (f *fakeGH) run(_ context.Context, args ...string) ([]byte, error) {
	f.calls = append(f.calls, args)
	if f.err != nil {
		return nil, f.err
	}
	if strings.HasSuffix(args[len(args)-1], "/commits?per_page=100") {
		var out []byte
		for _, p := range f.pages {
			b, err := json.Marshal(p)
			if err != nil {
				f.t.Fatal(err)
			}
			out = append(out, b...)
		}
		return out, nil
	}
	return json.Marshal(f.pr)
}

const ghRepo = "acme/widget"

// prJSON is a merged pull request's object, as GitHub gives it (the
// fields commit alias --github reads, and a few it doesn't).
func prJSON(number int, merge, head string, commits int) map[string]any {
	return map[string]any{
		"url":              fmt.Sprintf("https://api.github.com/repos/%s/pulls/%d", ghRepo, number),
		"html_url":         fmt.Sprintf("https://github.com/%s/pull/%d", ghRepo, number),
		"number":           number,
		"state":            "closed",
		"merged":           true,
		"merged_at":        "2026-12-09T04:12:02Z",
		"merge_commit_sha": merge,
		"commits":          commits,
		"head":             map[string]any{"sha": head, "ref": "topic", "repo": map[string]any{"full_name": ghRepo}},
		"base":             map[string]any{"sha": merge, "ref": "main", "repo": map[string]any{"full_name": ghRepo}},
	}
}

// commitsJSON lists commits as GitHub does, with their parents.
func commitsJSON(t *testing.T, dir string, ids ...string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, id := range ids {
		var parents []map[string]any
		for _, p := range strings.Fields(git(t, dir, "rev-list", "--parents", "-n1", id))[1:] {
			parents = append(parents, map[string]any{"sha": p})
		}
		out = append(out, map[string]any{"sha": id, "parents": parents, "commit": map[string]any{"message": "…"}})
	}
	return out
}

// prScene is a rewrite scene whose project folder has the GitHub
// repository acme/widget as a remote, with gh answered by a fakeGH.
type prScene struct {
	*rewriteScene
	gh *fakeGH
}

func newPRScene(t *testing.T) *prScene {
	t.Helper()
	sc := &prScene{rewriteScene: newRewriteScene(t)}
	// Two remotes, so the project's identity stays the folder's.
	sc.r.Git("remote", "add", "upstream", "git@github.com:Acme/Widget.git")
	sc.r.Git("remote", "add", "mirror", "/nowhere/mirror.git")
	sc.gh = &fakeGH{t: t}
	sc.e.gh = sc.gh.run
	return sc
}

// merged sets up gh's answers for pull request 1, merged into merge,
// with commits ids.
func (sc *prScene) merged(t *testing.T, merge string, ids ...string) {
	sc.gh.pr = prJSON(1, merge, ids[len(ids)-1], len(ids))
	sc.gh.pages = [][]map[string]any{commitsJSON(t, sc.r.Dir, ids...)}
	sc.gh.calls = nil
}

func (sc *prScene) alias(opts PullRequestAliasOptions) (*PullRequestAlias, error) {
	if opts.PR == "" {
		opts.PR = "#1"
	}
	return sc.e.AliasPullRequest(context.Background(), sc.r.Dir, opts)
}

func (sc *prScene) aliases(t *testing.T) []CommitAliasStatus {
	t.Helper()
	list, err := sc.e.CommitAliases(context.Background(), sc.r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// A squash merge: one alias, the merge commit rewriting the pull
// request's commits, each line credited to its turn. Only the
// repository and number went to GitHub.
func TestAliasPullRequestSquash(t *testing.T) {
	sc := newPRScene(t)
	sc.r.Git("merge", "-q", "--squash", "topic")
	squash := sc.r.Commit("work (#1)")
	sc.merged(t, squash, sc.c1, sc.c2)
	res, err := sc.alias(PullRequestAliasOptions{Author: "Ann"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Method != PRSquash || res.Repository != "Acme/Widget" || res.Number != 1 || res.MergeCommit != squash ||
		len(res.Aliases) != 1 || len(res.Skipped) != 0 || len(res.Suggested) != 0 {
		t.Fatalf("result %+v", res)
	}
	al := res.Aliases[0]
	if al.Alias.To != squash || al.Alias.Base != sc.base || !slices.Equal(al.Alias.From, []string{sc.c1, sc.c2}) ||
		al.Resolved != 2 || al.Lines != 2 || al.Alias.Author != "Ann" {
		t.Errorf("alias %+v", al)
	}
	want := [][]string{
		{"api", "--hostname", "github.com", "repos/Acme/Widget/pulls/1"},
		{"api", "--hostname", "github.com", "--paginate", "repos/Acme/Widget/pulls/1/commits?per_page=100"},
	}
	if !slices.EqualFunc(sc.gh.calls, want, slices.Equal) {
		t.Errorf("gh calls %q", sc.gh.calls)
	}
	res2 := sc.blame(t)
	wantWho(t, res2, append(append([]string{"git " + sc.upstream}, gitOnly(sc.base, 12)...), sc.agent1, sc.agent2)...)
	for _, l := range []int{14, 15} {
		if f := followedOf(res2, l); f == nil || f.How != FollowAlias {
			t.Errorf("line %d followed %+v", l, f)
		}
	}
	// Again: the alias is replaced.
	sc.merged(t, squash, sc.c1, sc.c2)
	if res, err := sc.alias(PullRequestAliasOptions{PR: "https://github.com/acme/widget/pull/1/files"}); err != nil || !res.Aliases[0].Replaced {
		t.Fatalf("again: %+v, %v", res, err)
	}
	if n := len(sc.aliases(t)); n != 1 {
		t.Errorf("%d aliases", n)
	}
}

// A squash of a pull request that merged its base branch in midway:
// the change is from the merge base, and the list includes the merge.
func TestAliasPullRequestSquashAfterMergingBase(t *testing.T) {
	sc := newPRScene(t)
	// The branch merges the moved base in.
	sc.r.Git("branch", "main-then", sc.upstream)
	git(t, sc.dir, "fetch", "-q", "local", "main-then")
	git(t, sc.dir, "merge", "-q", "--no-edit", "FETCH_HEAD")
	mergeIn := git(t, sc.dir, "rev-parse", "HEAD")
	git(t, sc.dir, "push", "-q", "local", "HEAD:refs/heads/topic")
	sc.r.Git("merge", "-q", "--squash", "topic")
	squash := sc.r.Commit("work (#1)")
	sc.merged(t, squash, sc.c1, sc.c2, mergeIn)
	res, err := sc.alias(PullRequestAliasOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Method != PRSquash || res.Aliases[0].Alias.Base != sc.upstream || res.Aliases[0].Resolved != 2 {
		t.Fatalf("result %+v %+v", res, res.Aliases[0])
	}
}

// A rebase merge: the merge commit's alias is recorded, the earlier
// pairs listed with their commands; --all-rebased records them too.
func TestAliasPullRequestRebase(t *testing.T) {
	sc := newPRScene(t)
	sc.r.Git("cherry-pick", sc.c1, sc.c2)
	r2 := sc.r.Git("rev-parse", "HEAD")
	r1 := sc.r.Git("rev-parse", "HEAD^")
	sc.merged(t, r2, sc.c1, sc.c2)
	res, err := sc.alias(PullRequestAliasOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Method != PRRebase || len(res.Aliases) != 1 || res.Aliases[0].Alias.To != r2 ||
		!slices.Equal(res.Aliases[0].Alias.From, []string{sc.c2}) || res.Aliases[0].Alias.Base != sc.c1 {
		t.Fatalf("result %+v", res)
	}
	if len(res.Suggested) != 1 || res.Suggested[0].To != r1 ||
		res.Suggested[0].Command != "pair-tree commit alias --from "+sc.c1+" --to "+r1 {
		t.Errorf("suggested %+v", res.Suggested)
	}
	if n := len(sc.aliases(t)); n != 1 {
		t.Errorf("%d aliases", n)
	}

	// Interrupted before its record: nothing more is aliased.
	sc.merged(t, r2, sc.c1, sc.c2)
	stopAt(sc.e, "commit-alias-append")
	if _, err := sc.alias(PullRequestAliasOptions{AllRebased: true}); !isStopped(err) {
		t.Fatalf("stopped: %v", err)
	}
	sc.e.step = nil
	if n := len(sc.aliases(t)); n != 1 {
		t.Errorf("%d aliases after a stop", n)
	}
	sc.merged(t, r2, sc.c1, sc.c2)
	res, err = sc.alias(PullRequestAliasOptions{AllRebased: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Aliases) != 2 || res.Aliases[0].Alias.To != r1 || res.Aliases[0].Replaced || !res.Aliases[1].Replaced ||
		res.Aliases[0].Alias.Batch != res.Aliases[1].Alias.Batch || len(res.Suggested) != 0 {
		t.Fatalf("all rebased %+v", res)
	}
	wantWho(t, sc.blame(t), append(append([]string{"git " + sc.upstream}, gitOnly(sc.base, 12)...), sc.agent1, sc.agent2)...)

	// An earlier commit with an alias of other commits keeps it.
	other := &CommitAliasAdded{Alias: CommitAlias{Kind: KindAlias, To: r1, From: []string{sc.upstream}, Base: sc.base, Time: sc.e.now()}}
	if err := sc.e.appendAliases(context.Background(), projectOf(t, sc.e, sc.wt), []*CommitAliasAdded{other}, nil); err != nil {
		t.Fatal(err)
	}
	sc.merged(t, r2, sc.c1, sc.c2)
	res, err = sc.alias(PullRequestAliasOptions{AllRebased: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Aliases) != 1 || res.Aliases[0].Alias.To != r2 || len(res.Skipped) != 1 || res.Skipped[0].To != r1 {
		t.Fatalf("kept %+v", res)
	}
	for _, s := range sc.aliases(t) {
		if s.Alias.To == r1 && !slices.Equal(s.Alias.From, []string{sc.upstream}) {
			t.Errorf("r1's alias replaced: %+v", s.Alias)
		}
	}
}

// A merge commit, or a head already on the base branch, needs no alias.
func TestAliasPullRequestNoAlias(t *testing.T) {
	sc := newPRScene(t)
	sc.merged(t, sc.c2, sc.c1, sc.c2)
	if res, err := sc.alias(PullRequestAliasOptions{}); err != nil || res.Method != PRNone || len(res.Aliases) != 0 {
		t.Fatalf("head: %+v, %v", res, err)
	}
	sc.r.Git("merge", "-q", "--no-ff", "-m", "Merge pull request #1", "topic")
	m := sc.r.Git("rev-parse", "HEAD")
	sc.merged(t, m, sc.c1, sc.c2)
	if res, err := sc.alias(PullRequestAliasOptions{}); err != nil || res.Method != PRMerge || len(res.Aliases) != 0 {
		t.Fatalf("merge: %+v, %v", res, err)
	}
	// The merge commit equal to an earlier commit of the list isn't
	// enough.
	sc.merged(t, sc.c1, sc.c1, sc.c2)
	if _, err := sc.alias(PullRequestAliasOptions{}); !errors.Is(err, ErrPRUnverified) && !errors.Is(err, ErrPRAmbiguous) {
		t.Errorf("earlier commit: %v", err)
	}
	if n := len(sc.aliases(t)); n != 0 {
		t.Errorf("%d aliases", n)
	}
}

// Refusals: each says why, and writes nothing.
func TestAliasPullRequestRefusals(t *testing.T) {
	sc := newPRScene(t)
	sc.r.Git("merge", "-q", "--squash", "topic")
	squash := sc.r.Commit("work (#1)")
	set := func() { sc.merged(t, squash, sc.c1, sc.c2) }
	cases := []struct {
		name  string
		setup func()
		opts  PullRequestAliasOptions
		want  error
		text  string
	}{
		{name: "open", setup: func() { set(); sc.gh.pr["state"], sc.gh.pr["merged"] = "open", false }, want: ErrPROpen},
		{name: "closed", setup: func() { set(); sc.gh.pr["merged"] = false }, want: ErrPRClosed},
		{name: "wrong repository", setup: set, opts: PullRequestAliasOptions{PR: "https://github.com/other/thing/pull/1"}, want: ErrWrongRepository},
		{name: "not logged in", setup: func() { set(); sc.gh.err = fmt.Errorf("%w (gh: exit 4)", ghx.ErrNotLoggedIn) }, want: ghx.ErrNotLoggedIn},
		{name: "no gh", setup: func() { set(); sc.gh.err = ghx.ErrNoGH }, want: ghx.ErrNoGH},
		{name: "another pull request", setup: func() { set(); sc.gh.pr["number"] = 2 }, text: "another pull request"},
		{name: "too many", setup: func() { set(); sc.gh.pr["commits"] = 251 }, text: "more than the 250"},
		{name: "list short", setup: func() { set(); sc.gh.pr["commits"] = 3 }, text: "gh listed 2 commits"},
		{name: "list empty", setup: func() { set(); sc.gh.pages = nil }, text: "gh listed 0 commits ending at nothing"},
		{name: "list not ending at head", setup: func() { set(); sc.gh.pr["head"].(map[string]any)["sha"] = sc.c1 }, text: "not its 2"},
		{name: "repeat", setup: func() {
			set()
			sc.gh.pages = append(sc.gh.pages, commitsJSON(t, sc.r.Dir, sc.c2))
			sc.gh.pr["commits"] = 3
		}, text: "twice"},
		{name: "bad id", setup: func() { set(); sc.gh.pages[0][0]["sha"] = "HEAD" }, text: "full commit id"},
		{name: "bad ref", setup: set, opts: PullRequestAliasOptions{PR: "pull/1"}, text: "want a pull request number"},
		{name: "unrelated merge commit", setup: func() {
			sc.r.Write("other.txt", "x\nunrelated\n", 0o644)
			c := sc.r.Commit("unrelated")
			sc.merged(t, c, sc.c1, sc.c2)
		}, want: ErrPRUnverified},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sc.gh.err = nil
			c.setup()
			_, err := sc.alias(c.opts)
			if err == nil || c.want != nil && !errors.Is(err, c.want) || c.text != "" && !strings.Contains(err.Error(), c.text) {
				t.Errorf("got %v, want %v %q", err, c.want, c.text)
			}
		})
	}
	sc.gh.err = nil
	if n := len(sc.aliases(t)); n != 0 {
		t.Errorf("%d aliases", n)
	}
}

// Missing commits refuse with the fetch commands, and nothing is
// fetched.
func TestAliasPullRequestMissingCommits(t *testing.T) {
	sc := newPRScene(t)
	sc.r.Git("merge", "-q", "--squash", "topic")
	squash := sc.r.Commit("work (#1)")
	sc.merged(t, squash, sc.c1, sc.c2)
	ghost := strings.Repeat("ab", 20)
	sc.gh.pages[0] = append(sc.gh.pages[0], map[string]any{"sha": ghost, "parents": []map[string]any{{"sha": sc.c2}}})
	sc.gh.pr["commits"] = 3
	sc.gh.pr["head"].(map[string]any)["sha"] = ghost
	sc.gh.pr["merge_commit_sha"] = strings.Repeat("cd", 20)
	sc.gh.pr["base"].(map[string]any)["ref"] = "release/it's"
	before := sc.r.Git("count-objects", "-v")
	_, err := sc.alias(PullRequestAliasOptions{})
	var me *PRCommitsMissingError
	if !errors.As(err, &me) || !errors.Is(err, ErrPRCommitsMissing) {
		t.Fatalf("got %v", err)
	}
	want := []string{"git fetch -- upstream refs/pull/1/head", `git fetch -- upstream 'refs/heads/release/it'\''s'`}
	if !slices.Equal(me.Commands, want) || len(me.Missing) != 2 {
		t.Errorf("missing %+v", me)
	}
	if after := sc.r.Git("count-objects", "-v"); after != before {
		t.Errorf("objects changed: %s\n%s", before, after)
	}
	// A base that isn't a plain branch name isn't shown: the merge
	// commit is fetched instead.
	for _, bad := range []string{"", "main:refs/heads/x", "a b", "-x", "a\nb", "a\x1b[31m", "topic/.hidden", "a.lock/b", ".x"} {
		sc.gh.pr["base"].(map[string]any)["ref"] = bad
		_, err := sc.alias(PullRequestAliasOptions{})
		if !errors.As(err, &me) || me.Commands[len(me.Commands)-1] != "git fetch -- upstream "+strings.Repeat("cd", 20) {
			t.Errorf("base %q: %v", bad, err)
		}
	}
}

// Placing the repository: the remotes decide, and several GitHub
// repositories need the URL.
func TestAliasPullRequestRepository(t *testing.T) {
	sc := newPRScene(t)
	sc.r.Git("merge", "-q", "--squash", "topic")
	squash := sc.r.Commit("work (#1)")
	sc.r.Git("remote", "add", "fork", "https://github.com/someone/widget")
	sc.merged(t, squash, sc.c1, sc.c2)
	if _, err := sc.alias(PullRequestAliasOptions{}); !errors.Is(err, ErrPRAmbiguous) || !strings.Contains(err.Error(), "someone/widget") {
		t.Errorf("several: %v", err)
	}
	if len(sc.gh.calls) != 0 {
		t.Errorf("asked GitHub: %q", sc.gh.calls)
	}
	if _, err := sc.alias(PullRequestAliasOptions{PR: "https://github.com/ACME/widget/pull/1"}); err != nil {
		t.Errorf("by URL: %v", err)
	}
	sc.r.Git("remote", "remove", "fork")
	sc.r.Git("remote", "remove", "upstream")
	sc.r.Git("remote", "add", "elsewhere", "https://gitlab.com/acme/widget")
	if _, err := sc.alias(PullRequestAliasOptions{}); !errors.Is(err, ErrNoGitHubRemote) {
		t.Errorf("none: %v", err)
	}
}

// A shallow repository or a partial clone refuses before asking GitHub.
func TestAliasPullRequestUnsafeHistory(t *testing.T) {
	sc := newPRScene(t)
	sc.merged(t, sc.c2, sc.c1, sc.c2)
	sc.r.Git("config", "remote.mirror.promisor", "true")
	if _, err := sc.alias(PullRequestAliasOptions{}); !errors.Is(err, ErrUnsafeHistory) || !strings.Contains(err.Error(), "partial clone") {
		t.Errorf("partial: %v", err)
	}
	sc.r.Git("config", "--unset", "remote.mirror.promisor")
	shallow := filepath.Join(sc.r.Dir, ".git", "shallow")
	if err := os.WriteFile(shallow, []byte(sc.base+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.alias(PullRequestAliasOptions{}); !errors.Is(err, ErrUnsafeHistory) || !strings.Contains(err.Error(), "git fetch --unshallow -- upstream") {
		t.Errorf("shallow: %v", err)
	}
	if len(sc.gh.calls) != 0 {
		t.Errorf("asked GitHub: %q", sc.gh.calls)
	}
}

// A rebase window that only partly matches, or that reaches a commit
// the merge can't have written, refuses as ambiguous.
func TestAliasPullRequestRebaseAmbiguous(t *testing.T) {
	sc := newPRScene(t)
	// Only the second commit was replayed, on another commit making
	// the first's change.
	sc.r.Write("f.txt", "upstream\n"+rewriteBase+"agent one\n", 0o644)
	sc.r.Commit("not the first commit")
	sc.r.Git("cherry-pick", sc.c2)
	r2 := sc.r.Git("rev-parse", "HEAD")
	sc.merged(t, r2, sc.c1, sc.c2)
	if _, err := sc.alias(PullRequestAliasOptions{}); !errors.Is(err, ErrPRAmbiguous) {
		t.Errorf("partial match: %v", err)
	}

	// An earlier copy of the first commit, committed long before.
	sc2 := newPRScene(t)
	sc2.r.Git("cherry-pick", sc2.c1)
	t.Setenv("GIT_COMMITTER_DATE", "2090-01-01T00:00:00Z")
	sc2.r.Git("cherry-pick", sc2.c2)
	r2 = sc2.r.Git("rev-parse", "HEAD")
	sc2.merged(t, r2, sc2.c1, sc2.c2)
	if _, err := sc2.alias(PullRequestAliasOptions{}); !errors.Is(err, ErrPRAmbiguous) || !strings.Contains(err.Error(), "this merge's") {
		t.Errorf("earlier copy: %v", err)
	}
}

// A copy of an earlier commit of the pull request on the base branch
// (cherry-picked, then reverted) doesn't veto a squash: only the merge
// commit being a copy of the last commit says rebase.
func TestAliasPullRequestSquashAfterEarlierCopy(t *testing.T) {
	sc := newPRScene(t)
	write(t, sc.dir, "other.txt", "x\nthird\n", 0o644)
	git(t, sc.dir, "commit", "-qam", "three")
	c3 := git(t, sc.dir, "rev-parse", "HEAD")
	git(t, sc.dir, "push", "-q", "local", "HEAD:refs/heads/topic")
	sc.r.Git("cherry-pick", sc.c1)
	sc.r.Git("revert", "--no-edit", "HEAD")
	sc.r.Git("merge", "-q", "--squash", "topic")
	squash := sc.r.Commit("work (#1)")
	sc.merged(t, squash, sc.c1, sc.c2, c3)
	res, err := sc.alias(PullRequestAliasOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Method != PRSquash || len(res.Aliases) != 1 || res.Aliases[0].Alias.To != squash {
		t.Fatalf("result %+v", res)
	}
}

// A replacement ref can't stand in for the commit GitHub named.
func TestAliasPullRequestIgnoresReplacements(t *testing.T) {
	sc := newPRScene(t)
	sc.r.Git("merge", "-q", "--squash", "topic")
	squash := sc.r.Commit("work (#1)")
	fake := sc.r.Git("commit-tree", squash+"^{tree}", "-p", sc.upstream, "-p", sc.c2, "-m", "a merge, supposedly")
	sc.r.Git("replace", squash, fake)
	if got := sc.r.Git("rev-list", "--parents", "-n1", squash); !strings.Contains(got, sc.c2) {
		t.Fatalf("replacement not in effect: %s", got)
	}
	sc.merged(t, squash, sc.c1, sc.c2)
	res, err := sc.alias(PullRequestAliasOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Method != PRSquash || len(res.Aliases) != 1 || res.Aliases[0].Resolved != 2 {
		t.Fatalf("result %+v", res)
	}
}

// A legacy grafts file can't change which commits are ancestors: with
// it, the squash merge would look like a merge of the head, and nothing
// would be recorded.
func TestAliasPullRequestIgnoresGrafts(t *testing.T) {
	sc := newPRScene(t)
	sc.r.Git("merge", "-q", "--squash", "topic")
	squash := sc.r.Commit("work (#1)")
	grafts := filepath.Join(sc.r.Dir, ".git", "info", "grafts")
	if err := os.MkdirAll(filepath.Dir(grafts), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(grafts, []byte(squash+" "+sc.upstream+" "+sc.c2+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sc.r.Git("config", "advice.graftFileDeprecated", "false")
	git(t, sc.r.Dir, "merge-base", "--is-ancestor", sc.c2, squash) // fails unless the graft is in effect
	sc.merged(t, squash, sc.c1, sc.c2)
	res, err := sc.alias(PullRequestAliasOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Method != PRSquash || len(res.Aliases) != 1 || res.Aliases[0].Resolved != 2 {
		t.Fatalf("result %+v", res)
	}
}

// A Git that ignores GIT_GRAFT_FILE reads the repository's own grafts
// file, so only nothing or an empty regular file there is accepted:
// a special file reports no size, yet Git could read grafts through it
// or block opening it.
func TestGraftFileProblem(t *testing.T) {
	dir := t.TempDir()
	file := func(name string, data string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	empty := file("empty", "")
	full := file("full", "a b\n")
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(empty, link); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(dir, "folder")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path, want string
		holds      bool
	}{
		{filepath.Join(dir, "missing"), "", false},
		{filepath.Join(dir, "missing", "grafts"), "", false},
		{filepath.Join(empty, "grafts"), "", false}, // ENOTDIR: no grafts for Git either
		{empty, "", false},
		{full, "isn't empty", true},
		{fifo, "a FIFO", false},
		{link, "a symbolic link", false},
		{folder, "a folder", false},
		{"/dev/null", "a device", false},
	} {
		got, holds := graftFileProblem(c.path)
		if c.want == "" && got != "" || !strings.Contains(got, c.want) || holds != c.holds {
			t.Errorf("%s: %q, %v, want %q, %v", c.path, got, holds, c.want, c.holds)
		}
	}
}

// With a Git that ignores GIT_GRAFT_FILE, an empty grafts file is
// accepted and a FIFO there refuses, without opening it.
func TestAliasPullRequestGraftsFallback(t *testing.T) {
	sc := newPRScene(t)
	sc.r.Git("merge", "-q", "--squash", "topic")
	squash := sc.r.Commit("work (#1)")
	sc.merged(t, squash, sc.c1, sc.c2)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	wrapper := "#!/bin/sh\nunset GIT_GRAFT_FILE\nexec " + shellQuote(realGit) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	grafts := filepath.Join(sc.r.Dir, ".git", "info", "grafts")
	if err := os.MkdirAll(filepath.Dir(grafts), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(grafts, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if res, err := sc.alias(PullRequestAliasOptions{}); err != nil || res.Method != PRSquash {
		t.Fatalf("empty grafts file: %+v, %v", res, err)
	}

	if err := os.WriteFile(grafts, []byte(squash+" "+sc.upstream+" "+sc.c2+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.alias(PullRequestAliasOptions{}); !errors.Is(err, ErrUnsafeHistory) || !strings.Contains(err.Error(), "isn't empty") ||
		!strings.Contains(err.Error(), "git replace --convert-graft-file") {
		t.Errorf("grafts: %v", err)
	}

	if err := os.Remove(grafts); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(grafts, 0o644); err != nil {
		t.Fatal(err)
	}
	// Should anything open the FIFO to read, writers opened after a
	// while let each reader go on, and the test fails instead of
	// hanging.
	done := make(chan struct{})
	opened := make(chan bool, 1)
	go func() {
		was := false
		wait := time.After(10 * time.Second)
		for {
			select {
			case <-done:
				opened <- was
				return
			case <-wait:
				if f, err := os.OpenFile(grafts, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
					f.Close()
					was = true
				}
				wait = time.After(20 * time.Millisecond)
			}
		}
	}()
	sc.gh.calls = nil
	_, err = sc.alias(PullRequestAliasOptions{})
	close(done)
	if <-opened {
		t.Error("the grafts FIFO was opened")
	}
	// Converting would open the FIFO too: the advice is to remove it.
	if !errors.Is(err, ErrUnsafeHistory) || !strings.Contains(err.Error(), "a FIFO") || !strings.Contains(err.Error(), "remove it") ||
		strings.Contains(err.Error(), "convert-graft-file") {
		t.Errorf("FIFO: %v", err)
	}
	if len(sc.gh.calls) != 0 {
		t.Errorf("asked GitHub: %q", sc.gh.calls)
	}
}
