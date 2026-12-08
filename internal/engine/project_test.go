package engine

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/gitx"
)

func TestProjectIdentityWithoutCredentials(t *testing.T) {
	const clean = "https://example.com/team/app.git"
	for _, c := range []struct{ url, want string }{
		{"https://user:s3cret@example.com/team/app.git", clean},
		{"https://t0ken@example.com/team/app.git", clean},
		{clean, clean},
		// Unchanged, so identities recorded before stay the same.
		{"git@example.com:team/app.git", "git@example.com:team/app.git"},
		{"ssh://git@example.com/team/app.git", "ssh://git@example.com/team/app.git"},
		{"ssh://git:pw@example.com/team/app.git", "ssh://git@example.com/team/app.git"},
	} {
		for _, remotes := range [][]gitx.Remote{
			{{Name: "origin", URL: c.url}, {Name: "other", URL: "https://u:p@example.com/x"}},
			{{Name: "only", URL: c.url}},
		} {
			if kind, id := ProjectIdentity("/p", remotes); kind != IdentityRemote || id != c.want {
				t.Errorf("%v: %s %q, want %q", remotes, kind, id, c.want)
			}
		}
	}

	// Clones with and without credentials are one project, and neither
	// project.json nor the result holds the credentials.
	e := newEngine(t)
	mk := func(url string) *gittest.Repo {
		r := gittest.Init(t)
		r.Write("a.txt", "a\n", 0o644)
		r.Commit("one")
		r.Git("remote", "add", "origin", url)
		r.Git("remote", "add", "fork", "https://me:f0rk-tok@example.com/me/app.git")
		return r
	}
	withCreds := create(t, e, CreateOptions{Repo: mk("https://user:s3cret@example.com/team/app.git").Dir})
	token := create(t, e, CreateOptions{Repo: mk("https://t0ken@example.com/team/app.git").Dir})
	plain := create(t, e, CreateOptions{Repo: mk(clean).Dir})
	if !withCreds.ProjectCreated || token.ProjectCreated || plain.ProjectCreated ||
		token.Project.ID != withCreds.Project.ID || plain.Project.ID != withCreds.Project.ID {
		t.Errorf("projects: %s %s %s", withCreds.Project.ID, token.Project.ID, plain.Project.ID)
	}
	if withCreds.Project.ID != ProjectID(IdentityRemote, clean) || withCreds.Project.Identity != clean {
		t.Errorf("identity: %+v", withCreds.Project)
	}
	for _, res := range []*Created{withCreds, token, plain} {
		for _, r := range res.Project.Remotes {
			if strings.Contains(r.URL, "@") {
				t.Errorf("result remote %+v", r)
			}
		}
	}
	raw := readProjectJSON(t, e, withCreds.Project.ID)
	for _, secret := range []string{"s3cret", "t0ken", "f0rk-tok", "user:", "me:"} {
		if strings.Contains(raw, secret) {
			t.Errorf("project.json holds %q:\n%s", secret, raw)
		}
	}
}

func readProjectJSON(t *testing.T, e *Engine, id string) string {
	t.Helper()
	dir, err := e.s.ProjectDir(id)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, ProjectFile))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// A project.json written with credentials, as before they were removed,
// is cleaned the next time a create rewrites it.
func TestProjectJSONCleanedOnRewrite(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Commit("one")
	r.Git("remote", "add", "origin", "git@example.com:team/app.git")
	r.Git("remote", "add", "fork", "https://me:f0rk-tok@example.com/me/app.git")
	first := create(t, e, CreateOptions{Repo: r.Dir})

	p, err := e.Project(first.Project.ID)
	if err != nil {
		t.Fatal(err)
	}
	p.Remotes = []gitx.Remote{
		{Name: "fork", URL: "https://me:f0rk-tok@example.com/me/app.git"},
		{Name: "origin", URL: "git@example.com:team/app.git"},
	}
	if err := e.writeProject(p); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readProjectJSON(t, e, p.ID), "f0rk-tok") {
		t.Fatal("old document not written")
	}

	second := create(t, e, CreateOptions{Repo: r.Dir})
	if second.ProjectCreated || second.Project.ID != first.Project.ID || len(second.Warnings) != 0 {
		t.Fatalf("second create: %+v", second)
	}
	if raw := readProjectJSON(t, e, p.ID); strings.Contains(raw, "f0rk-tok") {
		t.Errorf("project.json not cleaned:\n%s", raw)
	}
	p, err = e.Project(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Remotes) != 2 || p.Remotes[0] != (gitx.Remote{Name: "fork", URL: "https://example.com/me/app.git"}) ||
		p.Remotes[1] != (gitx.Remote{Name: "origin", URL: "git@example.com:team/app.git"}) {
		t.Errorf("remotes: %+v", p.Remotes)
	}
}

// A managed checkout gets the project's remotes from its Git config,
// credentials included, so it can fetch from a server that needs them.
func TestMountKeepsRemoteCredentials(t *testing.T) {
	e := newEngine(t)
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	t.Setenv("GIT_ASKPASS", "")
	t.Setenv("SSH_ASKPASS", "")

	// A bare repository served over dumb HTTP, behind basic auth.
	up := gittest.Init(t)
	up.Write("a.txt", "a\n", 0o644)
	up.Commit("one")
	bare := filepath.Join(tempDir(t), "app.git")
	if out, err := exec.Command("git", "clone", "-q", "--bare", up.Dir, bare).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	git(t, bare, "update-server-info")
	files := http.StripPrefix("/app.git", http.FileServer(http.Dir(bare)))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if u, p, ok := req.BasicAuth(); !ok || u != "user" || p != "s3cret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		files.ServeHTTP(w, req)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	url := "http://user:s3cret@" + host + "/app.git"

	r := gittest.Init(t)
	r.Git("remote", "add", "origin", url)
	r.Git("fetch", "-q", "origin")
	r.Git("checkout", "-q", "-b", "main", "origin/main")
	res := create(t, e, CreateOptions{Repo: r.Dir})
	if want := "http://" + host + "/app.git"; res.Project.Identity != want {
		t.Errorf("identity %q, want %q", res.Project.Identity, want)
	}
	if raw := readProjectJSON(t, e, res.Project.ID); strings.Contains(raw, "s3cret") {
		t.Errorf("project.json holds the password:\n%s", raw)
	}

	m := mount(t, e, MountOptions{Worktree: res.Worktree.ID})
	if got := git(t, m.Path, "remote", "get-url", "origin"); got != url {
		t.Errorf("checkout origin %q, want %q", got, url)
	}
	if got := git(t, m.Path, "remote", "get-url", "--push", "origin"); got != url {
		t.Errorf("checkout origin push URL %q, want %q", got, url)
	}
	up.Write("b.txt", "b\n", 0o644)
	next := up.Commit("two")
	if out, err := exec.Command("git", "-C", up.Dir, "push", "-q", bare, "main").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	git(t, bare, "update-server-info")
	git(t, m.Path, "fetch", "-q", "origin")
	if got := git(t, m.Path, "rev-parse", "refs/remotes/origin/main"); got != next {
		t.Errorf("fetched origin/main %s, want %s", got, next)
	}

	// Without the credentials the server refuses: the checkout's fetch
	// worked because it kept them.
	if out, err := exec.Command("git", "-C", m.Path, "ls-remote", "http://"+host+"/app.git").CombinedOutput(); err == nil {
		t.Errorf("fetch without credentials worked:\n%s", out)
	}
}
