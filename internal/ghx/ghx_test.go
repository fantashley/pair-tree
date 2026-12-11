package ghx

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// fakeGH puts a gh first on PATH that logs its arguments and
// environment to files and answers with script, a POSIX shell body.
func fakeGH(t *testing.T, script string) (log string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("a shell script stands in for gh")
	}
	dir := t.TempDir()
	log = filepath.Join(dir, "log")
	body := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> " + log + "\nenv > " + log + ".env\n" + script + "\n"
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

var widget = Repository{Owner: "acme", Name: "widget"}

// The pull request call: what goes to gh, the environment it runs in,
// and the recorded shape read back.
func TestGetPullRequest(t *testing.T) {
	log := fakeGH(t, `cat <<'EOF'
{"url":"https://api.github.com/repos/acme/widget/pulls/38","html_url":"https://github.com/acme/widget/pull/38","number":38,"state":"closed","merged":true,"merged_at":"2026-12-09T04:12:02Z","merge_commit_sha":"29f7ea8b803d0934073617c1c062fa8ad74277f7","commits":2,"head":{"sha":"ed82de55268052843272b501717fc94f6a6454a7","ref":"renovate/x","repo":{"full_name":"acme/widget"}},"base":{"sha":"a759d5fcbf9484779baef6050223b6d5492fa2c5","ref":"main","repo":{"full_name":"acme/widget"}}}
EOF
echo 'hint: something gh says' >&2`)
	t.Setenv("GH_REPO", "evil/other")
	t.Setenv("GH_HOST", "example.com")
	pr, err := GetPullRequest(context.Background(), Exec, widget, 38)
	if err != nil {
		t.Fatal(err)
	}
	if pr.Number != 38 || pr.State != "closed" || !pr.Merged || pr.MergeCommit != "29f7ea8b803d0934073617c1c062fa8ad74277f7" ||
		pr.Commits != 2 || pr.Head.SHA != "ed82de55268052843272b501717fc94f6a6454a7" || pr.Base.Ref != "main" ||
		pr.Base.Repo.FullName != "acme/widget" || pr.URL != "https://github.com/acme/widget/pull/38" {
		t.Errorf("pr %+v", pr)
	}
	args, _ := os.ReadFile(log)
	if got := string(args); got != "api\n--hostname\ngithub.com\nrepos/acme/widget/pulls/38\n" {
		t.Errorf("args %q", got)
	}
	env, _ := os.ReadFile(log + ".env")
	for _, want := range []string{"GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "NO_COLOR=1"} {
		if !strings.Contains(string(env), want+"\n") {
			t.Errorf("env lacks %s", want)
		}
	}
	for _, gone := range []string{"GH_REPO=", "GH_HOST="} {
		if strings.Contains(string(env), gone) {
			t.Errorf("env has %s", gone)
		}
	}
}

// Pages print one JSON array each, as gh api --paginate does.
func TestPullRequestCommitsPages(t *testing.T) {
	log := fakeGH(t, `printf '%s' '[{"sha":"aaaa","parents":[{"sha":"p"}]},{"sha":"bbbb","parents":[{"sha":"aaaa"}]}]'
printf '%s\n' '[{"sha":"cccc","parents":[{"sha":"bbbb"},{"sha":"q"}]}]'`)
	cs, err := PullRequestCommits(context.Background(), Exec, widget, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 3 || cs[0].SHA != "aaaa" || cs[2].SHA != "cccc" || len(cs[2].Parents) != 2 || cs[1].Parents[0].SHA != "aaaa" {
		t.Errorf("commits %+v", cs)
	}
	args, _ := os.ReadFile(log)
	if got := string(args); got != "api\n--hostname\ngithub.com\n--paginate\nrepos/acme/widget/pulls/7/commits?per_page=100\n" {
		t.Errorf("args %q", got)
	}
	fakeGH(t, `printf '%s' '[{"sha":"aaaa"}] {'`)
	if _, err := PullRequestCommits(context.Background(), Exec, widget, 7); err == nil {
		t.Error("garbage read")
	}
}

// gh's failures: not logged in (exit 4, or HTTP 401), not found, other
// errors with gh's own message, and gh missing.
func TestGHFailures(t *testing.T) {
	ctx := context.Background()
	fakeGH(t, `echo 'To get started with GitHub CLI, please run:  gh auth login' >&2; exit 4`)
	if _, err := GetPullRequest(ctx, Exec, widget, 1); !errors.Is(err, ErrNotLoggedIn) {
		t.Errorf("exit 4: %v", err)
	}
	fakeGH(t, `echo 'gh: Bad credentials (HTTP 401)' >&2; exit 1`)
	if _, err := GetPullRequest(ctx, Exec, widget, 1); !errors.Is(err, ErrNotLoggedIn) {
		t.Errorf("401: %v", err)
	}
	fakeGH(t, `echo '{"message":"Not Found","status":"404"}'; echo 'gh: Not Found (HTTP 404)' >&2; exit 1`)
	if _, err := PullRequestCommits(ctx, Exec, widget, 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("404: %v", err)
	}
	fakeGH(t, `echo 'hint: wait with gh event listen' >&2; echo 'gh: Server Error (HTTP 502)' >&2; exit 1`)
	_, err := GetPullRequest(ctx, Exec, widget, 1)
	var ge *Error
	if !errors.As(err, &ge) || ge.Code != 1 || !strings.Contains(err.Error(), "Server Error (HTTP 502)") {
		t.Errorf("502: %v", err)
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := GetPullRequest(ctx, Exec, widget, 1); !errors.Is(err, ErrNoGH) {
		t.Errorf("no gh: %v", err)
	}
}

func TestParseRef(t *testing.T) {
	for in, want := range map[string]string{
		"12":                                     "#12",
		"#12":                                    "#12",
		"https://github.com/acme/widget/pull/12": "acme/widget#12",
		"https://github.com/acme/widget/pull/12/":     "acme/widget#12",
		"http://github.com/Acme/my.repo/pull/3/files": "Acme/my.repo#3",
	} {
		r, err := ParseRef(in)
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		got := "#" + strconv.Itoa(r.Number)
		if r.Repo != nil {
			got = r.Repo.String() + got
		}
		if got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
	for _, bad := range []string{"", "0", "#0", "012", "-1", "+1", "1.5", "pull/1", "https://github.com/acme/widget/issues/1",
		"https://github.com/acme/widget/pull/1?x", "https://example.com/acme/widget/pull/1", "https://github.com/acme/../pull/1",
		"https://github.com/-acme/widget/pull/1", "https://github.com/acme/widget/pull/x"} {
		if _, err := ParseRef(bad); err == nil {
			t.Errorf("%q read", bad)
		}
	}
}

func TestRepositoryOfURL(t *testing.T) {
	if r, ok := RepositoryOfURL("https://github.com/Acme/Widget"); !ok || !r.Same(widget) || r.String() != "Acme/Widget" {
		t.Errorf("got %v %v", r, ok)
	}
	for _, bad := range []string{"https://gitlab.com/acme/widget", "https://github.com/acme", "https://github.com/acme/widget/more", "https://github.com/acme/w%20x"} {
		if _, ok := RepositoryOfURL(bad); ok {
			t.Errorf("%q read", bad)
		}
	}
}
