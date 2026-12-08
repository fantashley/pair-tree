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
// folder, which it returns. Tests that call it can't run in parallel.
func Setup(t *testing.T) string {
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
	return home
}

// Repo is a temporary Git repository.
type Repo struct {
	t   *testing.T
	Dir string
}

// Init creates an empty repository in a new temporary folder. Call Setup
// first.
func Init(t *testing.T) *Repo {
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
