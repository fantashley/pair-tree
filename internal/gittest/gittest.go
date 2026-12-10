// Package gittest builds temporary Git repositories for tests.
package gittest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Setup isolates git and PairDB from the user's configuration and data:
// it points GIT_CONFIG_GLOBAL at /dev/null, ignores the system config, sets
// an author and committer, and sets PAIRTREE_HOME to a new temporary
// folder, which it returns. It also points jj's config (JJ_CONFIG and
// XDG_CONFIG_HOME) at an empty temporary folder, so a jj run by the code
// under test never reads or writes the user's. Tests that call it can't
// run in parallel.
func Setup(t testing.TB) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "Test Author")
	t.Setenv("GIT_AUTHOR_EMAIL", "author@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "Test Committer")
	t.Setenv("GIT_COMMITTER_EMAIL", "committer@example.com")
	t.Setenv("PAIRTREE_THREAD", "")
	home := filepath.Join(t.TempDir(), "pairtree")
	t.Setenv("PAIRTREE_HOME", home)
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("JJ_CONFIG", filepath.Join(cfg, "jj-config.toml"))
	return home
}

// JJConfig is the user config RequireJJ gives jj.
const JJConfig = `[user]
name = "Test JJ"
email = "jj@example.com"
`

// RequireJJ skips the test when jj isn't on PATH, or fails it if
// PAIRTREE_TEST_JJ is 1 (as in CI, so it never skips there). Call it
// after Setup: it isolates jj further, with a temporary HOME (jj keeps
// repository config below the user's config folder, which on macOS is
// under HOME) and a user config holding JJConfig, whose path it returns.
func RequireJJ(t testing.TB) string {
	t.Helper()
	if _, err := exec.LookPath("jj"); err != nil {
		if os.Getenv("PAIRTREE_TEST_JJ") == "1" {
			t.Fatalf("PAIRTREE_TEST_JJ=1, but jj is not on PATH: %v", err)
		}
		t.Skip("jj is not on PATH (set PAIRTREE_TEST_JJ=1 to fail instead)")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := filepath.Join(home, ".config")
	t.Setenv("XDG_CONFIG_HOME", cfg)
	path := filepath.Join(home, "jj-config.toml")
	if err := os.WriteFile(path, []byte(JJConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JJ_CONFIG", path)
	for _, v := range []string{"JJ_USER", "JJ_EMAIL", "JJ_EDITOR", "JJ_TIMESTAMP", "JJ_OP_TIMESTAMP", "JJ_OP_HOSTNAME", "JJ_OP_USERNAME", "JJ_RANDOMNESS_SEED"} {
		t.Setenv(v, "")
		os.Unsetenv(v)
	}
	return path
}

// JJ runs jj in dir and returns its trimmed output, failing the test on
// error.
func JJ(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("jj", append([]string{"--no-pager", "--color=never"}, args...)...)
	cmd.Dir = dir
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("jj %s in %s: %v\n%s%s", strings.Join(args, " "), dir, err, out, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

// Repo is a temporary Git repository.
type Repo struct {
	t   testing.TB
	Dir string
}

// Init creates an empty repository in a new temporary folder. Call Setup
// first.
func Init(t testing.TB) *Repo {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &Repo{t: t, Dir: dir}
	r.Git("-c", "init.defaultBranch=main", "init", "-q")
	return r
}

// Git runs git in the repository and returns its trimmed output, failing
// the test on error.
func (r *Repo) Git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", r.Dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// Path returns the absolute path of the slash-separated path p.
func (r *Repo) Path(p string) string { return filepath.Join(r.Dir, filepath.FromSlash(p)) }

// Write writes a file with the given permissions, creating folders.
func (r *Repo) Write(p, data string, perm os.FileMode) {
	r.t.Helper()
	full := r.Path(p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(data), perm); err != nil {
		r.t.Fatal(err)
	}
	if err := os.Chmod(full, perm); err != nil {
		r.t.Fatal(err)
	}
}

// Symlink creates a symbolic link at p pointing at target.
func (r *Repo) Symlink(target, p string) {
	r.t.Helper()
	full := r.Path(p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.Symlink(target, full); err != nil {
		r.t.Fatal(err)
	}
}

// Commit stages everything and commits, returning the commit's ID.
func (r *Repo) Commit(msg string) string {
	r.t.Helper()
	r.Git("add", "-A")
	r.Git("commit", "-q", "--allow-empty", "-m", msg)
	return r.Git("rev-parse", "HEAD")
}
