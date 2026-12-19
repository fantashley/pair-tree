package gitx_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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

func TestStripUserinfo(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		// User and password, or a token alone, are removed.
		{"https://user:pass@example.com/team/app.git", "https://example.com/team/app.git"},
		{"https://ghp_t0ken@example.com/team/app.git", "https://example.com/team/app.git"},
		{"http://user:@example.com:8080/app", "http://example.com:8080/app"},
		{"HTTPS://x-access-token:t0k@example.com/app", "HTTPS://example.com/app"},
		{"ftps://user:pass@example.com/app.git", "ftps://example.com/app.git"},
		// A user name alone, outside ssh, is removed too.
		{"https://alice@example.com/app.git", "https://example.com/app.git"},
		// The userinfo runs to the last "@" before the path, so an "@"
		// in the password goes with it; one in the path stays.
		{"https://u:p@ss@example.com/a@b.git", "https://example.com/a@b.git"},
		{"https://u:p@example.com", "https://example.com"},
		{"https://u:p@example.com?q=a@b", "https://example.com?q=a@b"},
		{"https://u:p@[::1]:8443/app", "https://[::1]:8443/app"},
		// After a remote helper's transport.
		{"persistent-https::https://u:p@example.com/app", "persistent-https::https://example.com/app"},
		// ssh keeps its login, and loses only a password.
		{"ssh://git@example.com/team/app.git", "ssh://git@example.com/team/app.git"},
		{"ssh://git:secret@example.com:22/app.git", "ssh://git@example.com:22/app.git"},
		{"git+ssh://me:pw@example.com/app", "git+ssh://me@example.com/app"},
		{"ssh+git://me@example.com/app", "ssh+git://me@example.com/app"},
		{"ssh://:pw@example.com/app", "ssh://example.com/app"},
		// Unchanged: scp-style addresses, local paths, URLs without
		// userinfo.
		{"git@example.com:team/app.git", "git@example.com:team/app.git"},
		{"user@example.com:a@b.git", "user@example.com:a@b.git"},
		{"/srv/git/a@b.git", "/srv/git/a@b.git"},
		{"../upstream.git", "../upstream.git"},
		{"https://example.com/team/app.git", "https://example.com/team/app.git"},
		{"https://example.com/%7Euser/app.git", "https://example.com/%7Euser/app.git"},
		{"file:///srv/git/app.git", "file:///srv/git/app.git"},
		{"", ""},
	} {
		if got := gitx.StripUserinfo(c.in); got != c.want {
			t.Errorf("StripUserinfo(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestHistory(t *testing.T) {
	gittest.Setup(t)
	r := gittest.Init(t)
	repo, err := gitx.Open(ctx, r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	r.Write("a", "one\ntwo\n", 0o644)
	r.Write("sp ace\"q", "q\n", 0o644)
	c1 := r.Commit("one")
	r.Write("a", "one\nTWO\n", 0o644)
	r.Write("b", "b\n", 0o755)
	c2 := r.Commit("two")
	r.Git("rm", "-q", "b")
	r.Symlink("a", "l")
	c3 := r.Commit("three")

	commits, more, err := repo.RevList(ctx, "HEAD", []string{c1}, 10)
	if err != nil || more || len(commits) != 2 || commits[0].ID != c2 || commits[1].ID != c3 ||
		len(commits[1].Parents) != 1 || commits[1].Parents[0] != c2 {
		t.Fatalf("RevList = %+v, %v, %v", commits, more, err)
	}
	if commits, more, err := repo.RevList(ctx, "HEAD", nil, 2); err != nil || !more || len(commits) != 2 || commits[1].ID != c3 {
		t.Errorf("bounded RevList = %+v, %v, %v", commits, more, err)
	}
	have, err := repo.HasCommits(ctx, []string{c1, strings.Repeat("ab", 20), "HEAD"})
	if err != nil || !have[c1] || have[strings.Repeat("ab", 20)] || have["HEAD"] {
		t.Errorf("HasCommits = %v, %v", have, err)
	}

	all, _, err := repo.RevList(ctx, "HEAD", nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := repo.CommitChanges(ctx, all)
	if err != nil {
		t.Fatal(err)
	}
	desc := func(c string) string {
		var parts []string
		for _, x := range ch[c] {
			parts = append(parts, x.Status+" "+x.Path+" "+x.NewMode)
		}
		return strings.Join(parts, ", ")
	}
	if got := desc(c1); got != "A a 100644, A sp ace\"q 100644" {
		t.Errorf("c1: %s", got)
	}
	if got := desc(c2); got != "M a 100644, A b 100755" {
		t.Errorf("c2: %s", got)
	}
	if got := desc(c3); got != "D b 000000, A l 120000" || !ch[c3][0].Absent() {
		t.Errorf("c3: %s", got)
	}

	if ent, err := repo.FileAt(ctx, c2, "b"); err != nil || ent == nil || ent.Mode != "100755" {
		t.Errorf("FileAt(c2, b) = %+v, %v", ent, err)
	}
	if ent, err := repo.FileAt(ctx, c3, "b"); err != nil || ent != nil {
		t.Errorf("FileAt(c3, b) = %+v, %v", ent, err)
	}

	// One folder at a time, and any entry by its path; sizes without
	// reading the objects.
	if ents, err := repo.LsDir(ctx, c2, ""); err != nil || len(ents) != 3 || ents[0].Path != "a" || ents[2].Path != "sp ace\"q" {
		t.Errorf("LsDir(c2) = %+v, %v", ents, err)
	}
	if ents, err := repo.LsDir(ctx, c2, "a"); err != nil || len(ents) != 0 {
		t.Errorf("LsDir(c2, a file) = %+v, %v", ents, err)
	}
	if ent, err := repo.PathAt(ctx, c2, "*"); err != nil || ent != nil {
		t.Errorf("PathAt(c2, *) = %+v, %v", ent, err)
	}
	ent, err := repo.PathAt(ctx, c2, "b")
	if err != nil || ent == nil || ent.Type != "blob" {
		t.Fatalf("PathAt(c2, b) = %+v, %v", ent, err)
	}
	missing := strings.Repeat("1", len(c2))
	if sizes, err := repo.ObjectSizes(ctx, []string{ent.OID, c2, missing}); err != nil || len(sizes) != 2 || sizes[ent.OID] == 0 || sizes[c2] == 0 {
		t.Errorf("ObjectSizes = %+v, %v", sizes, err)
	}
	if _, err := repo.ObjectSizes(ctx, []string{"HEAD"}); err == nil {
		t.Error("ObjectSizes took a name that isn't an object's")
	}

	// Under ReadOnly a blame doesn't need the configured file of
	// revisions to ignore; a budget stops a command before it reads
	// too much.
	r.Git("config", "blame.ignoreRevsFile", "not-there")
	if _, err := repo.Blame(ctx, c2, "a", nil); err == nil {
		t.Error("a blame with a missing ignoreRevsFile worked: the test proves nothing")
	}
	if bl, err := repo.Blame(gitx.ReadOnly(ctx), c2, "a", nil); err != nil || len(bl) != 2 {
		t.Errorf("a read-only blame with a missing ignoreRevsFile: %+v, %v", bl, err)
	}
	r.Git("config", "--unset", "blame.ignoreRevsFile")
	small := gitx.WithBudget(ctx, &gitx.Budget{Object: 1})
	if err := repo.ReadBlobs(small, []string{ent.OID}, func(string, []byte) error { return nil }); !errors.Is(err, gitx.ErrBudget) {
		t.Errorf("a blob over the budget's object size: %v", err)
	}
	if _, err := repo.LsTree(gitx.WithBudget(ctx, &gitx.Budget{Output: 10}), c2); !errors.Is(err, gitx.ErrBudget) {
		t.Errorf("a listing over the budget's output: %v", err)
	}
	if _, err := repo.LsDir(gitx.WithBudget(ctx, &gitx.Budget{Total: 60}), c2, ""); !errors.Is(err, gitx.ErrBudget) {
		t.Errorf("a listing over the budget's total: %v", err)
	}
	if _, err := repo.LsDir(gitx.WithBudget(ctx, &gitx.Budget{Object: 1 << 20, Output: 1 << 20, Total: 1 << 20}), c2, ""); err != nil {
		t.Errorf("a listing within its budget: %v", err)
	}

	bl, err := repo.Blame(ctx, c2, "a", nil)
	if err != nil || len(bl) != 2 || bl[0].Commit != c1 || bl[1].Commit != c2 || bl[1].OrigLine != 2 ||
		bl[0].Author != "Test Author" || bl[1].Summary != "two" || bl[0].Path != "a" || bl[0].AuthorTime.IsZero() {
		t.Errorf("Blame = %+v, %v", bl, err)
	}
	bl, err = repo.Blame(ctx, c1, "a", []byte("new\none\n"))
	if err != nil || len(bl) != 2 || bl[0].Commit != "" || bl[1].Commit != c1 || bl[1].OrigLine != 1 {
		t.Errorf("Blame of contents = %+v, %v", bl, err)
	}
	bl, err = repo.Blame(ctx, c1, "sp ace\"q", nil)
	if err != nil || len(bl) != 1 || bl[0].Path != "sp ace\"q" {
		t.Errorf("Blame of a quoted path = %+v, %v", bl, err)
	}
}

// Under WithoutReplacements Git reads no grafts file, even one the
// environment names: commit alias --github relies on git rev-parse
// --git-path info/grafts saying so.
func TestWithoutReplacementsGrafts(t *testing.T) {
	gittest.Setup(t)
	r := gittest.Init(t)
	r.Commit("one")
	repo, err := gitx.Open(ctx, r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_GRAFT_FILE", r.Dir+"/grafts")
	if gp, err := repo.GitPath(ctx, "info/grafts"); err != nil || gp != r.Dir+"/grafts" {
		t.Fatalf("grafts file %q, %v", gp, err)
	}
	if gp, err := repo.GitPath(gitx.WithoutReplacements(ctx), "info/grafts"); err != nil || gp != gitx.NoGraftFile {
		t.Fatalf("grafts file without replacements %q, %v", gp, err)
	}
}

// TestReadOnlyRunsNoVerifier: listing signed commits under ReadOnly
// doesn't run the configured signature verifier, even with
// log.showSignature on.
func TestReadOnlyRunsNoVerifier(t *testing.T) {
	gittest.Setup(t)
	r := gittest.Init(t)
	ctx := context.Background()
	mark := filepath.Join(t.TempDir(), "verified")
	gpg := filepath.Join(t.TempDir(), "gpg")
	// It reads what Git writes to it before answering: Git fails a
	// commit whose signer closed the pipe first.
	script := "#!/bin/sh\ncat >/dev/null\ncase \"$*\" in *--verify*) : > '" + mark + "'; echo '[GNUPG:] GOODSIG 0 t'; exit 0;; esac\n" +
		"echo '[GNUPG:] SIG_CREATED D 1 8 00 0 9 0' >&2\nprintf -- '-----BEGIN PGP SIGNATURE-----\\n\\nabc\\n-----END PGP SIGNATURE-----\\n'\n"
	if err := os.WriteFile(gpg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r.Write("a", "1\n", 0o644)
	r.Git("add", "-A")
	r.Git("-c", "gpg.program="+gpg, "commit", "-q", "-S", "-m", "signed")
	c := r.Git("rev-parse", "HEAD")
	r.Git("config", "gpg.program", gpg)
	// Set where a setting is hardest to override: as an inherited
	// command-line one.
	t.Setenv("GIT_CONFIG_PARAMETERS", "'log.showSignature=true'")
	repo, err := gitx.Open(ctx, r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CommitInfo(ctx, []string{c}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mark); err != nil {
		t.Skipf("git didn't run the verifier for a plain log (%v): the test proves nothing here", err)
	}
	if err := os.Remove(mark); err != nil {
		t.Fatal(err)
	}
	info, err := repo.CommitInfo(gitx.ReadOnly(ctx), []string{c})
	if err != nil || len(info) != 1 {
		t.Fatalf("CommitInfo under ReadOnly = %+v, %v", info, err)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Error("a read-only log ran the signature verifier")
	}
}

// TestReadOnlyRunsNoFSMonitor: a tree diff under ReadOnly doesn't run
// the repository's file system monitor hook.
func TestReadOnlyRunsNoFSMonitor(t *testing.T) {
	gittest.Setup(t)
	r := gittest.Init(t)
	ctx := context.Background()
	r.Write("a", "1\n", 0o644)
	r.Commit("one")
	from := r.Git("rev-parse", "HEAD")
	r.Write("a", "2\n", 0o644)
	r.Commit("two")
	to := r.Git("rev-parse", "HEAD")
	mark := filepath.Join(t.TempDir(), "asked")
	hook := filepath.Join(t.TempDir(), "fsmonitor")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\n: > '"+mark+"'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.Git("config", "core.fsmonitor", hook)
	repo, err := gitx.Open(ctx, r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.TreeDiff(ctx, from, to); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mark); err != nil {
		t.Skipf("git didn't run the hook for a plain tree diff (%v): the test proves nothing here", err)
	}
	if err := os.Remove(mark); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.TreeDiff(gitx.ReadOnly(ctx), from, to); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Error("a read-only tree diff ran the fsmonitor hook")
	}
}

// TestBlameAllocLimit: a blame under a budget with an allocation limit
// stops when a version of the file in its history is larger, whatever
// the size of the version asked for.
func TestBlameAllocLimit(t *testing.T) {
	gittest.Setup(t)
	r := gittest.Init(t)
	ctx := context.Background()
	r.Write("f", strings.Repeat("0123456789abcdef\n", 1<<18), 0o644)
	r.Commit("large")
	r.Write("f", "small\n", 0o644)
	head := r.Commit("small")
	repo, err := gitx.Open(ctx, r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if bl, err := repo.Blame(gitx.ReadOnly(ctx), head, "f", nil); err != nil || len(bl) != 1 {
		t.Fatalf("Blame = %+v, %v", bl, err)
	}
	limited := gitx.WithBudget(gitx.ReadOnly(ctx), &gitx.Budget{Alloc: 1 << 20})
	if _, err := repo.Blame(limited, head, "f", nil); !errors.Is(err, gitx.ErrBudget) {
		t.Errorf("a blame through a 4 MiB version with 1 MiB allocations: %v", err)
	}
	roomy := gitx.WithBudget(gitx.ReadOnly(ctx), &gitx.Budget{Alloc: 64 << 20})
	if bl, err := repo.Blame(roomy, head, "f", nil); err != nil || len(bl) != 1 {
		t.Errorf("the same blame with 64 MiB allocations: %+v, %v", bl, err)
	}
}
