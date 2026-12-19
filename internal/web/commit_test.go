package web

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
)

// commits is the history scene with two rewritten copies of its second
// commit, neither ever checked out: one nothing names (its lines are
// followed by inference), one a commit alias names.
type commits struct {
	*history
	project            string
	rewritten, aliased string
}

func newCommits(t *testing.T) *commits {
	t.Helper()
	h := newHistory(t)
	c := &commits{history: h}
	w, err := h.eng.Worktree(h.wt)
	if err != nil {
		t.Fatal(err)
	}
	c.project = w.Project
	later := []string{"GIT_COMMITTER_DATE=2030-01-01T00:00:00Z", "GIT_AUTHOR_DATE=2030-01-01T00:00:00Z"}
	c.rewritten = gitIn(t, h.repo.Dir, later, "commit-tree", h.second+"^{tree}", "-p", h.first, "-m", "greet: by name, reworded")
	c.aliased = gitIn(t, h.repo.Dir, later, "commit-tree", h.second+"^{tree}", "-p", h.first, "-m", "greet: by name, aliased")
	// Keep both from being collected, as a branch would.
	h.repo.Git("update-ref", "refs/heads/rewritten", c.rewritten)
	h.repo.Git("update-ref", "refs/heads/aliased", c.aliased)
	if _, err := h.eng.AddCommitAlias(context.Background(), h.repo.Dir, engine.CommitAliasOptions{From: h.second + "^.." + h.second, To: c.aliased, Author: "Ashley"}); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *commits) u(commit string, sub string, kv ...string) string {
	p := "p/" + c.project + "/commit/" + commit
	if sub != "" {
		p += "/" + sub
	}
	return c.srv.u(p, kv...)
}

func TestCommitPages(t *testing.T) {
	c := newCommits(t)
	sc := c.scene
	sc.serve()
	before := snapshot(t, sc.home)
	gitBefore := snapshot(t, filepath.Join(sc.repo.Dir, ".git"))

	// A recorded commit: its message (escaped), author, parent, where it
	// was recorded, the turns it holds and the files it changed.
	page := sc.page(c.u(c.second, ""),
		"greet: by name &lt;b&gt;bold&lt;/b&gt;", c.second, "/commit/"+c.first, "seen in worktree", sc.wt, "/w/"+sc.wt+"/history?",
		prompt4, prompt5, "Files changed", "greet.go", "README.md", "modified", "/commit/"+c.second+"/diff?", "/commit/"+c.second+"/tree", "/commit/"+c.second+"/file?")
	if strings.Contains(page, "<b>bold</b>") {
		t.Error("a commit's subject was written unescaped")
	}
	if strings.Contains(page, "Add a greeting function") {
		t.Errorf("the second commit lists the first commit's turn:\n%s", page)
	}
	first := sc.page(c.u(c.first, ""), "greet: add a greeting", "It says hello.", "Add a greeting function", "added")
	if strings.Contains(first, prompt4) {
		t.Error("the first commit lists a later turn")
	}
	root := sc.repo.Git("rev-list", "--max-parents=0", "HEAD")
	sc.page(c.u(root, ""), "none: the first commit", "added")
	// A brought commit holds no turns; its page says a checkout brought
	// it.
	brought := sc.page(c.u(c.brought, ""), "upstream: a file of theirs", "brought by a checkout", "upstream.txt")
	if strings.Contains(brought, "Turns it holds") {
		t.Errorf("the brought commit lists turns:\n%s", brought)
	}
	// A rewritten commit no sync saw, and one an alias names.
	sc.page(c.u(c.rewritten, ""), "greet: by name, reworded", "No sync on this machine recorded this commit")
	sc.page(c.u(c.aliased, ""), "greet: by name, aliased", "An alias", "by Ashley", "/commit/"+c.second, prompt4, prompt5)

	// The diff of one file, made here from the two versions.
	sc.page(c.u(c.second, "diff", "path", "greet.go"), "greet greets", `class="d-add"`, `class="d-del"`)
	frag := sc.page(c.u(c.second, "diff", "path", "greet.go", "fragment", "1"), "greet greets")
	if strings.Contains(frag, "<html") {
		t.Error("a diff fragment is a whole page")
	}
	sc.page(c.u(c.first, "diff", "path", "main.go"), "package main")

	// Its files: one folder at a time.
	tree := sc.page(c.u(c.second, "tree"), "greet.go", "README.md", "docs/", "/commit/"+c.second+"/tree?dir=docs")
	if strings.Contains(tree, "notes.txt") {
		t.Error("the top folder lists a file of a folder below")
	}
	sc.page(c.u(c.second, "tree", "dir", "docs"), "notes.txt", "/commit/"+c.second+"/file?path=docs%2Fnotes.txt")

	// Blame at the commit: lines by the turns that wrote them, and
	// links to the turns; Git-only lines link to their commit.
	file := sc.page(c.u(c.second, "file", "path", "greet.go"),
		"greet greets", `class="who k-agent">pi<`, prompt4, prompt5, "/t/"+sc.thread+"/turn/", `data-panel="1"`, "Who wrote the lines")
	if strings.Contains(file, "k-git") {
		t.Errorf("a recorded commit's file has Git-only lines:\n%s", file)
	}
	// The same lines through a rewritten copy: found by following it,
	// and, for the aliased one, by its alias.
	sc.page(c.u(c.rewritten, "file", "path", "greet.go"), prompt4, prompt5, "found through commit "+c.second[:12])
	sc.page(c.u(c.aliased, "file", "path", "greet.go"), prompt4, prompt5, "by an alias, through commit "+c.second[:12])
	// A commit made elsewhere: its lines are Git's, linked to the commit.
	sc.page(c.u(c.brought, "file", "path", "upstream.txt"), "from upstream", "Git commit "+c.brought[:12], "/commit/"+c.brought)

	// Links to commits: the timeline's entries, a commit record's page,
	// and the turns whose edits a commit holds.
	sc.page(sc.srv.u("w/"+sc.wt+"/history"), "/commit/"+c.second, "/commit/"+c.brought)
	var turn string
	for _, l := range links(page) {
		if strings.Contains(l, "/t/"+sc.thread+"/turn/") {
			turn = l
			break
		}
	}
	if turn == "" {
		t.Fatalf("the commit's page links to no turn:\n%s", page)
	}
	sc.page(turn, "Commits that hold its edits", "/commit/"+c.second, "greet: by name")

	// A prefix redirects to the full ID; other names are not found.
	res := sc.do(http.MethodGet, c.u(c.second[:10], "file", "path", "greet.go"), nil)
	res.Body.Close()
	if loc := res.Header.Get("Location"); res.StatusCode != http.StatusFound || !strings.Contains(loc, "/commit/"+c.second+"/file?") || !strings.Contains(loc, "path=greet.go") {
		t.Errorf("a prefix: %d to %q", res.StatusCode, loc)
	}
	for u, want := range map[string]int{
		c.u(strings.Repeat("0", 40), ""):                          http.StatusNotFound,
		c.u("HEAD", ""):                                           http.StatusNotFound,
		c.u("main", "tree"):                                       http.StatusNotFound,
		c.u("-x1234567", ""):                                      http.StatusNotFound,
		c.u(c.second, "file", "path", "nope.go"):                  http.StatusNotFound,
		c.u(c.second, "file", "path", "docs"):                     http.StatusNotFound,
		c.u(c.second, "file", "path", "../greet.go"):              http.StatusNotFound,
		c.u(c.second, "tree", "dir", "nope"):                      http.StatusNotFound,
		c.u(c.second, "tree", "dir", ".."):                        http.StatusNotFound,
		c.u(c.second, "diff", "path", "main.go"):                  http.StatusNotFound,
		sc.srv.u("p/proj_000000000000/commit/" + c.second):        http.StatusNotFound,
		sc.srv.u("p/" + c.project + "/commit/" + c.second + "/x"): http.StatusNotFound,
	} {
		if status, body := sc.get(u); status != want {
			t.Errorf("GET %s: %d, want %d\n%s", u, status, want, body)
		}
	}
	sc.crawl()

	sameSnapshot(t, before, snapshot(t, sc.home))
	sameSnapshot(t, gitBefore, snapshot(t, filepath.Join(sc.repo.Dir, ".git")))
}

// TestCommitLimits: large files and long lists are cut, not read.
func TestCommitLimits(t *testing.T) {
	c := newCommits(t)
	sc := c.scene
	sc.repo.Write("big.txt", strings.Repeat("0123456789abcdef\n", 4096), 0o644)
	sc.repo.Write("bin.dat", "a\x00b", 0o644)
	sc.repo.Symlink("greet.go", "link")
	big := sc.repo.Commit("add a large file")
	msg := filepath.Join(t.TempDir(), "message")
	if err := os.WriteFile(msg, []byte("huge\n\n"+strings.Repeat("x", 2<<20)), 0o644); err != nil {
		t.Fatal(err)
	}
	sc.repo.Git("commit", "-q", "--allow-empty", "-F", msg)
	huge := sc.repo.Git("rev-parse", "HEAD")
	sc.serve()

	oldBytes, oldFiles, oldTree, oldLines := MaxBlameBytes, MaxCommitFiles, MaxTreeEntries, MaxLines
	t.Cleanup(func() {
		MaxBlameBytes, MaxCommitFiles, MaxTreeEntries, MaxLines = oldBytes, oldFiles, oldTree, oldLines
	})
	MaxBlameBytes = 1024
	sc.page(c.u(big, "file", "path", "big.txt"), "This file is large", "shown here")
	sc.page(c.u(big, "diff", "path", "big.txt"), "too large")
	sc.page(c.u(big, "file", "path", "bin.dat"), "A binary file of 3 bytes")
	sc.page(c.u(big, "file", "path", "link"), "a symbolic link to", "greet.go")
	MaxBlameBytes = oldBytes
	MaxLines = 100
	long := sc.page(c.u(big, "file", "path", "big.txt"), "it is shown without blame")
	if n := strings.Count(long, `<tr id="L`); n != 100 {
		t.Errorf("a long file shows %d lines", n)
	}
	MaxCommitFiles = 2
	sc.page(c.u(big, ""), "and 1 more files")
	MaxTreeEntries = 2
	sc.page(c.u(big, "tree"), " more</td>")
	// A commit object too large to read is refused, never read.
	if status, body := sc.get(c.u(huge, "")); status != http.StatusRequestEntityTooLarge || strings.Contains(body, "xxxxxxxx") {
		t.Errorf("a commit with a 2 MiB message: %d", status)
	}
	// A replacement ref changes nothing a commit's pages show, and a
	// configured list of revisions for blame to ignore isn't read (this
	// one isn't there).
	sc.repo.Git("config", "blame.ignoreRevsFile", ".git-blame-ignore-revs")
	sc.repo.Git("replace", c.second, c.first)
	sc.page(c.u(c.second, ""), "greet: by name", prompt4)
	sc.page(c.u(c.second, "file", "path", "greet.go"), "greet greets", prompt5)
}

// TestCommitAccess: a commit's pages need the token and a loopback Host
// like every page, change nothing with other methods, and only the
// blame waits for the guard.
func TestCommitAccess(t *testing.T) {
	c := newCommits(t)
	sc := c.scene
	sc.serve()
	for _, sub := range []string{"", "tree", "file?path=greet.go", "diff?path=greet.go"} {
		p := "/p/" + c.project + "/commit/" + c.second
		if sub != "" {
			p += "/" + sub
		}
		if status, _ := sc.get(p); status != http.StatusNotFound {
			t.Errorf("GET %s without the token: %d", p, status)
		}
		if status, _ := sc.get("/" + strings.Repeat("x", 43) + p); status != http.StatusNotFound {
			t.Errorf("GET %s with a wrong token: %d", p, status)
		}
	}
	u := c.u(c.second, "")
	res := sc.do(http.MethodGet, u, map[string]string{"Host": "evil.example"})
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden && res.StatusCode != http.StatusMisdirectedRequest && res.StatusCode != http.StatusBadRequest {
		t.Errorf("another Host: %d", res.StatusCode)
	}
	res = sc.do(http.MethodPost, u, nil)
	res.Body.Close()
	if res.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", res.StatusCode)
	}

	old := GuardWait
	GuardWait = 100 * time.Millisecond
	t.Cleanup(func() { GuardWait = old })
	gc, err := sc.eng.Store().LockGCExclusive(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	status, body := sc.get(c.u(c.second, "file", "path", "greet.go"))
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "PairDB is busy") {
		t.Errorf("a commit's file while gc holds the guard: %d\n%s", status, body)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("it waited %v", d)
	}
	// What reads Git only is served meanwhile.
	sc.page(c.u(c.second, ""), "greet: by name")
	sc.page(c.u(c.second, "tree"), "greet.go")
	sc.page(c.u(c.second, "diff", "path", "greet.go"), "greet greets")
	if err := gc.Release(); err != nil {
		t.Fatal(err)
	}
	sc.page(c.u(c.second, "file", "path", "greet.go"), prompt4)
}

// TestCommitRecordsLatestFirst: a commit recorded twice lists its latest
// record first, and when the list is cut, keeps the latest.
func TestCommitRecordsLatestFirst(t *testing.T) {
	c := newCommits(t)
	sc := c.scene
	// Another worktree of the project, adopted at the first commit,
	// moves to the second: a later record of it.
	ctx := context.Background()
	lw := filepath.Join(t.TempDir(), "lw")
	sc.repo.Git("worktree", "add", "-q", "--detach", lw, c.first)
	ad, err := sc.eng.AdoptFolder(ctx, lw)
	if err != nil {
		t.Fatal(err)
	}
	later := ad.Worktree.ID
	gitIn(t, lw, nil, "checkout", "-q", "--detach", c.second)
	if _, err := sc.eng.Sync(ctx, lw, engine.SyncOptions{Author: "Ashley"}); err != nil {
		t.Fatal(err)
	}
	sc.serve()
	page := sc.page(c.u(c.second, ""), "seen in worktree")
	if got := recordWorktrees(page, later, sc.wt); !slices.Equal(got, []string{later, sc.wt}) {
		t.Fatalf("records listed %v, want the latest (%s) first:\n%s", got, later, page)
	}
	old := MaxCommitRecords
	t.Cleanup(func() { MaxCommitRecords = old })
	MaxCommitRecords = 1
	cut := sc.page(c.u(c.second, ""), "and 1 earlier records")
	if got := recordWorktrees(cut, later, sc.wt); !slices.Equal(got, []string{later}) {
		t.Fatalf("the cut list keeps %v, want the latest, %s", got, later)
	}
}

// recordWorktrees returns which of the worktrees each commit record a
// commit's page lists is in, in order.
func recordWorktrees(page string, wts ...string) []string {
	var out []string
	for _, part := range strings.Split(page, "seen in worktree")[1:] {
		row, _, _ := strings.Cut(part, "</li>")
		for _, wt := range wts {
			if strings.Contains(row, wt) {
				out = append(out, wt)
				break
			}
		}
	}
	return out
}

// TestCommitDir: a file's folder, kept whole, "" for the top folder.
func TestCommitDir(t *testing.T) {
	for at, want := range map[string]string{"main.go": "", "v1./main.go": "v1.", "a/b/c.go": "a/b", ".x/y": ".x"} {
		if got := commitDir(at); got != want {
			t.Errorf("commitDir(%q) = %q, want %q", at, got, want)
		}
	}
}
