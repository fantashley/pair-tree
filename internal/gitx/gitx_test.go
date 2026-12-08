package gitx_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/gitx"
)

var ctx = context.Background()

func TestRepo(t *testing.T) {
	gittest.Setup(t)
	r := gittest.Init(t)
	repo, err := gitx.Open(ctx, r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Head(ctx); !errors.Is(err, gitx.ErrNoCommits) {
		t.Fatalf("Head of an empty repository: %v", err)
	}
	if rs, err := repo.Remotes(ctx); err != nil || len(rs) != 0 {
		t.Fatalf("remotes: %v %v", rs, err)
	}

	big := strings.Repeat("0123456789abcdef", 1<<16) // larger than a pipe buffer
	r.Write("big.bin", big, 0o644)
	r.Write("x", "same\n", 0o755)
	r.Write("dir/y", "same\n", 0o644)
	r.Write("tab\there", "tab\n", 0o644)
	r.Symlink("x", "l")
	commit := r.Commit("one")
	r.Git("remote", "add", "origin", "https://example.com/r.git")
	r.Git("remote", "add", "a.b", "https://example.com/ab.git")

	// GIT_DIR set by a hook must not redirect -C.
	t.Setenv("GIT_DIR", t.TempDir())
	if h, err := repo.Head(ctx); err != nil || h != commit {
		t.Fatalf("Head = %q, %v; want %s", h, err, commit)
	}
	rs, err := repo.Remotes(ctx)
	if err != nil || len(rs) != 2 || rs[0] != (gitx.Remote{Name: "a.b", URL: "https://example.com/ab.git"}) || rs[1].Name != "origin" {
		t.Fatalf("remotes: %+v %v", rs, err)
	}
	if c, err := repo.ResolveCommit(ctx, "main"); err != nil || c != commit {
		t.Fatalf("ResolveCommit(main) = %q, %v", c, err)
	}
	if _, err := repo.ResolveCommit(ctx, "main^{tree}"); err == nil {
		t.Fatal("a tree resolved as a commit")
	}

	entries, err := repo.LsTree(ctx, commit)
	if err != nil {
		t.Fatal(err)
	}
	byPath := map[string]gitx.TreeEntry{}
	for _, e := range entries {
		byPath[e.Path] = e
	}
	if len(entries) != 5 || byPath["x"].Mode != gitx.ModeExecutable || byPath["l"].Mode != gitx.ModeSymlink ||
		byPath["tab\there"].Type != "blob" || byPath["x"].OID != byPath["dir/y"].OID {
		t.Fatalf("ls-tree: %+v", entries)
	}

	oids := []string{byPath["big.bin"].OID, byPath["x"].OID, byPath["l"].OID}
	var got []string
	err = repo.ReadBlobs(ctx, oids, func(oid string, data []byte) error {
		got = append(got, string(data))
		return nil
	})
	if err != nil || len(got) != 3 || got[0] != big || got[1] != "same\n" || got[2] != "x" {
		t.Fatalf("ReadBlobs: %d blobs, %v", len(got), err)
	}
	missing := strings.Repeat("0", len(commit))
	if err := repo.ReadBlobs(ctx, []string{oids[1], missing}, func(string, []byte) error { return nil }); err == nil {
		t.Fatal("missing object: no error")
	}
	if err := repo.ReadBlobs(ctx, []string{commit}, func(string, []byte) error { return nil }); err == nil {
		t.Fatal("commit read as a blob")
	}
	stop := errors.New("stop")
	if err := repo.ReadBlobs(ctx, oids, func(string, []byte) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("callback error: %v", err)
	}

	r.Write("untracked", "u", 0o644)
	r.Write("ignored.log", "i", 0o644)
	r.Write(".git/info/exclude", "*.log\n", 0o644)
	files, err := repo.LsFiles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got2 []string
	for _, f := range files {
		got2 = append(got2, f.Path+"="+f.Mode)
	}
	if strings.Join(got2, ",") != "big.bin=100644,dir/y=100644,l=120000,tab\there=100644,untracked=,x=100755" {
		t.Fatalf("ls-files: %q", got2)
	}

	// A canceled context stops git.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := repo.LsTree(canceled, commit); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled ls-tree: %v", err)
	}
	if err := repo.ReadBlobs(canceled, oids, func(string, []byte) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled cat-file: %v", err)
	}
}

func TestRelativeRemotes(t *testing.T) {
	gittest.Setup(t)
	r := gittest.Init(t)
	r.Git("remote", "add", "origin", "../upstream.git")
	r.Git("remote", "add", "scp", "git@example.com:a/b.git")
	r.Git("remote", "add", "url", "ssh://example.com/a/b.git")
	r.Git("remote", "add", "abs", "/srv/git/../git/b.git/")
	repo, err := gitx.Open(ctx, r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	rs, err := repo.Remotes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		// Paths that don't exist are anchored but not cleaned.
		"origin": r.Dir + "/../upstream.git",
		"scp":    "git@example.com:a/b.git",
		"url":    "ssh://example.com/a/b.git",
		"abs":    "/srv/git/../git/b.git/",
	}
	for _, rm := range rs {
		if want[rm.Name] != rm.URL {
			t.Errorf("%s: %q, want %q", rm.Name, rm.URL, want[rm.Name])
		}
	}
	for url, local := range map[string]bool{
		"../a": true, "a": true, "./a:b": true, "/a:b": true, "a/b:c": true,
		"host:a": false, "git@host:a/b": false, "https://h/a": false, "file:///a": false, "": false,
	} {
		if gitx.IsLocalPath(url) != local {
			t.Errorf("IsLocalPath(%q) != %v", url, local)
		}
	}
}

func TestOpenRefuses(t *testing.T) {
	gittest.Setup(t)
	r := gittest.Init(t)
	r.Write("sub/a", "a", 0o644)
	if _, err := gitx.Open(ctx, r.Path("sub")); !errors.Is(err, gitx.ErrNotTopLevel) {
		t.Errorf("subfolder: %v", err)
	}
	if _, err := gitx.Open(ctx, t.TempDir()); !errors.Is(err, gitx.ErrNotRepo) {
		t.Errorf("plain folder: %v", err)
	}
	if _, err := gitx.Open(ctx, r.Path("sub/a")); err == nil {
		t.Error("file: no error")
	}
	if _, err := gitx.Open(ctx, r.Path("missing")); err == nil {
		t.Error("missing folder: no error")
	}
}
