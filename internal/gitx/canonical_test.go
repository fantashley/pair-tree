package gitx

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCanonicalRemote(t *testing.T) {
	const gh = "https://github.com/fantashley/dotfiles"
	for in, want := range map[string]string{
		// One forge repository, every spelling.
		"git@github.com:fantashley/dotfiles":               gh,
		"git@github.com:fantashley/dotfiles.git":           gh,
		"git@github.com:fantashley/dotfiles.git/":          gh,
		"git@GitHub.com:fantashley/dotfiles":               gh,
		"github.com:fantashley/dotfiles":                   gh,
		"https://github.com/fantashley/dotfiles":           gh,
		"https://github.com/fantashley/dotfiles.git":       gh,
		"https://github.com/fantashley/dotfiles/":          gh,
		"https://github.com:443/fantashley/dotfiles":       gh,
		"http://github.com/fantashley/dotfiles":            gh,
		"git://github.com/fantashley/dotfiles.git":         gh,
		"ssh://git@github.com/fantashley/dotfiles.git":     gh,
		"ssh://git@github.com:22/fantashley/dotfiles":      "ssh://git@github.com:22/fantashley/dotfiles",
		"git+ssh://git@github.com/fantashley/dotfiles":     gh,
		"ssh+git://github.com/fantashley/dotfiles":         gh,
		"ssh://git@ssh.github.com:443/fantashley/dotfiles": gh,
		"git@gitlab.com:group/sub/proj.git":                "https://gitlab.com/group/sub/proj",
		"https://bitbucket.org/ws/repo.git":                "https://bitbucket.org/ws/repo",
		"git@codeberg.org:me/repo":                         "https://codeberg.org/me/repo",
		"https://github.com/Fantashley/DotFiles":           "https://github.com/Fantashley/DotFiles",
		"https://github.com/a%20b/c":                       "https://github.com/a%20b/c",
		// Other hosts keep what can tell repositories apart.
		"git@example.com:/srv/repo.git":         "ssh://git@example.com/srv/repo.git",
		"ssh://git@Example.COM:22/srv/repo.git": "ssh://git@example.com:22/srv/repo.git",
		"ssh://git@Example.COM/srv/repo.git":    "ssh://git@example.com/srv/repo.git",
		"git+ssh://me@example.com/srv/repo":     "ssh://me@example.com/srv/repo",
		"ssh://example.com:2222/srv/repo":       "ssh://example.com:2222/srv/repo",
		"https://example.com/srv/repo/":         "https://example.com/srv/repo/",
		"https://example.com:443/srv/repo":      "https://example.com/srv/repo",
		"https://example.com:8443/srv/repo":     "https://example.com:8443/srv/repo",
		"git://example.com:9418/repo":           "git://example.com/repo",
		"ssh://git@[::1]:2222/srv/repo":         "ssh://git@[::1]:2222/srv/repo",
		"git@[::1]:/srv/repo":                   "ssh://git@[::1]/srv/repo",
		"ssh://example.com/~me/repo":            "ssh://example.com/~me/repo",
		// A URL's path is never decoded: a server may tell %2F from "/".
		"https://git.example.com/scm/team%2Frepo.git": "https://git.example.com/scm/team%2Frepo.git",
		"https://git.example.com/scm/team/repo.git":   "https://git.example.com/scm/team/repo.git",
		"ssh://example.com/srv/a%20b":                 "ssh://example.com/srv/a%20b",
		// Git decodes an SSH URL's path: these are one repository.
		"ssh://git@example.com/team%2Frepo.git": "ssh://git@example.com/team/repo.git",
		"ssh://git@example.com/team/%72epo.git": "ssh://git@example.com/team/repo.git",
		"ssh://git@github.com/team%2Frepo.git":  "https://github.com/team/repo",
		// An scp-style path is literal.
		"me@example.com:/srv/a%2Fb":        "ssh://me@example.com/srv/a%252Fb",
		"ssh://me@example.com/srv/a%252Fb": "ssh://me@example.com/srv/a%252Fb",
		"https://github.com/o%2Fr":         "https://github.com/o%2Fr",
		// A forge with another login, or another port, isn't the forge.
		"ssh://me@github.com/fantashley/dotfiles":      "ssh://me@github.com/fantashley/dotfiles",
		"https://github.com:8443/fantashley/dotfiles":  "https://github.com:8443/fantashley/dotfiles",
		"ssh://git@ssh.github.com/fantashley/dotfiles": "ssh://git@ssh.github.com/fantashley/dotfiles",
	} {
		got, ok := CanonicalRemote(in)
		if !ok || got != want {
			t.Errorf("CanonicalRemote(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{
		"", "/srv/repo", "../repo", "./a:b", "file:///srv/repo", "file://host/srv/repo",
		"me@example.com:repo", "example.com:~me/repo", // relative off a forge
		"https://example.com/r?x=1", "https://example.com/r#f", "https://example.com/r?",
		"https://github.com/o/r#", "ssh://git@github.com/o/r#",
		"foo::https://example.com/r", "ext::ssh host", "ftp://example.com/r",
		"https:///r", "git@github.com:", "git@github.com:/", "https://github.com/",
		"ssh://example.com:abc/r", "host name:repo",
	} {
		if got, ok := CanonicalRemote(in); ok {
			t.Errorf("CanonicalRemote(%q) = %q, want none", in, got)
		}
	}
	// Distinct repositories on a generic host stay distinct.
	a, _ := CanonicalRemote("ssh://example.com/srv/repo")
	b, _ := CanonicalRemote("ssh://example.com/srv/repo.git")
	c, _ := CanonicalRemote("ssh://alice@example.com/srv/repo")
	if a == b || a == c {
		t.Errorf("generic host repositories joined: %q %q %q", a, b, c)
	}
}

func TestParseRemoteURLString(t *testing.T) {
	for in, want := range map[string]string{
		"git@github-personal:o/r":  "git@github-personal:o/r",
		"github-personal:o/r":      "github-personal:o/r",
		"ssh://me@host:2222/srv/r": "ssh://me@host:2222/srv/r",
		"git@host:/srv/r":          "ssh://git@host/srv/r",
		"git@[fe80::1]:o/r":        "git@[fe80::1]:o/r",
	} {
		u, ok := ParseRemoteURL(in)
		if !ok || u.String() != want {
			t.Errorf("ParseRemoteURL(%q).String() = %q, %v; want %q", in, u.String(), ok, want)
		}
	}
}

// fakeSSH puts an ssh on PATH that prints ssh -G's answer for an alias
// github-personal (and echoes any other host), recording its arguments.
func fakeSSH(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "args")
	script := `#!/bin/sh
echo "$@" > ` + log + `
host=""
user="me"
port=22
while [ $# -gt 0 ]; do
  case "$1" in
    -G) ;;
    -l) user="$2"; shift ;;
    -p) port="$2"; shift ;;
    --) host="$2"; shift ;;
  esac
  shift
done
case "$host" in
  github-personal) echo "hostname github.com"; echo "user git"; echo "port 22" ;;
  github-other) echo "hostname github.com"; echo "user git"; echo "port 2222" ;;
  broken) echo "no" >&2; exit 255 ;;
  *) echo "hostname $host"; echo "user $user"; echo "port $port" ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func TestResolveSSH(t *testing.T) {
	log := fakeSSH(t)
	ctx := context.Background()
	u, _ := ParseRemoteURL("github-personal:fantashley/dotfiles")
	r, err := ResolveSSH(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := r.Canonical(); !ok || c != "https://github.com/fantashley/dotfiles" {
		t.Fatalf("resolved %+v: %q", r, c)
	}
	u, _ = ParseRemoteURL("ssh://alice@Example.com:2222/srv/repo")
	r, err = ResolveSSH(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := r.Canonical(); c != "ssh://alice@example.com:2222/srv/repo" {
		t.Fatalf("resolved %+v: %q", r, c)
	}
	args, _ := os.ReadFile(log)
	if strings.TrimSpace(string(args)) != "-G -l alice -p 2222 -- example.com" {
		t.Fatalf("ssh args %q", args)
	}
	u, _ = ParseRemoteURL("ssh://example.com/srv/repo")
	r, _ = ResolveSSH(ctx, u)
	if c, _ := r.Canonical(); c != "ssh://me@example.com:22/srv/repo" {
		t.Fatalf("resolved %+v: %q", r, c)
	}
	// A forge's name on another port isn't the forge.
	u, _ = ParseRemoteURL("github-other:o/r")
	if r, err = ResolveSSH(ctx, u); err != nil {
		t.Fatal(err)
	}
	if c, ok := r.Canonical(); ok {
		t.Fatalf("github.com on port 2222 relative path: %q", c)
	}
	u, _ = ParseRemoteURL("ssh://github-other/o/r")
	r, _ = ResolveSSH(ctx, u)
	if c, _ := r.Canonical(); c != "ssh://git@github.com:2222/o/r" {
		t.Fatalf("github.com on port 2222: %q", c)
	}
	u, _ = ParseRemoteURL("git@broken:o/r")
	if _, err := ResolveSSH(ctx, u); err == nil {
		t.Fatal("a failing ssh -G resolved")
	}
	u, _ = ParseRemoteURL("https://github.com/o/r")
	if _, err := ResolveSSH(ctx, u); err == nil {
		t.Fatal("resolved an https URL")
	}
	if _, ok := ParseRemoteURL("-oProxyCommand=x:o/r"); ok {
		t.Fatal("parsed a host that is an option")
	}
	if _, ok := ParseRemoteURL("ssh://-oProxyCommand=x/o/r"); ok {
		t.Fatal("parsed a host that is an option")
	}
}

func TestRepositoryName(t *testing.T) {
	for _, c := range []struct {
		raw, name, short string
	}{
		{"git@github.com:fantashley/pair-tree.git", "fantashley/pair-tree", "pair-tree"},
		{"https://github.com/o/r/", "o/r", "r"},
		{"ssh://git@ssh.github.com:443/o/r.git", "o/r", "r"},
		{"https://gitlab.com/group/sub/app.git", "group/sub/app", "app"},
		{"ssh://me@host.example:2222/srv/git/team/app.git", "team/app", "app"},
		{"git://host.example/app", "app", "app"},
		{"me@host.example:/srv/app.git", "srv/app", "app"},
		{"github-personal:o/r", "", ""},
		{"/srv/git/app.git", "", ""},
		{"file:///srv/git/app.git", "", ""},
		{"https://github.com/", "", ""},
		{"https://host.example/", "", ""},
		{"", "", ""},
	} {
		name, short, ok := RepositoryName(c.raw)
		if name != c.name || short != c.short || ok != (c.name != "") {
			t.Errorf("%q: %q, %q, %v; want %q, %q", c.raw, name, short, ok, c.name, c.short)
		}
	}
}
