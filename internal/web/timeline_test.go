package web

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
)

const (
	prompt4 = "Greet by name"
	prompt5 = "Document the greeting"
)

// history is what historyScene recorded past the scene's own.
type history struct {
	*scene
	// first, second and brought are the commits recorded in the
	// worktree: two made here, one made elsewhere and fast-forwarded to.
	first, second, brought string
	// merged is the fork's worktree, merged into the scene's.
	merged string
}

func (sc *scene) sync(author string) {
	sc.t.Helper()
	if _, err := sc.eng.Sync(context.Background(), sc.repo.Dir, engine.SyncOptions{Author: author}); err != nil {
		sc.t.Fatal(err)
	}
}

func gitIn(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// newHistory records, on top of the scene: a commit of the first three
// turns' work; two more turns and a commit of theirs; a merge of the
// fork's worktree; and a commit made in another clone that the checkout
// fast-forwards to.
func newHistory(t *testing.T) *history {
	t.Helper()
	sc := newOpenScene(t)
	h := &history{scene: sc}
	ctx := context.Background()
	h.first = sc.repo.Commit("greet: add a greeting\n\nIt says hello.")
	sc.sync("Ashley")
	sc.turn("p4", prompt4, "It takes a name.", map[string]string{
		"greet.go": "package main\n\nfunc greet(name string) string {\n\treturn \"hello \" + name\n}\n",
	})
	sc.turn("p5", prompt5, "Documented.", map[string]string{
		"greet.go":  "package main\n\n// greet greets.\nfunc greet(name string) string {\n\treturn \"hello \" + name\n}\n",
		"README.md": "# demo\n\nA small project that greets.\n",
	})
	sc.event(map[string]any{"event": "session.end", "reason": "quit"})
	h.second = sc.repo.Commit("greet: by name <b>bold</b>")
	sc.sync("Ashley")

	// The fork's worktree gets a file of its own, and is merged back.
	h.merged = sc.fork.Worktrees[0].Worktree
	dir := filepath.Join(t.TempDir(), "fork")
	m, err := sc.eng.Mount(ctx, engine.MountOptions{Worktree: h.merged, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.Path, "alt.txt"), []byte("an alternative\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.eng.Sync(ctx, m.Path, engine.SyncOptions{Author: "Bob"}); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.eng.MergeWorktrees(ctx, h.merged, sc.wt, engine.MergeOptions{Author: "Ashley"}); err != nil {
		t.Fatal(err)
	}
	h.repo.Commit("merge the alternative")
	sc.sync("Ashley")

	// Someone else's commit, fast-forwarded to.
	other := filepath.Join(t.TempDir(), "other")
	gitIn(t, sc.repo.Dir, nil, "clone", "-q", sc.repo.Dir, other)
	if err := os.WriteFile(filepath.Join(other, "upstream.txt"), []byte("from upstream\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, other, nil, "add", "-A")
	gitIn(t, other, []string{"GIT_COMMITTER_EMAIL=upstream@example.com"}, "commit", "-qm", "upstream: a file of theirs")
	h.brought = gitIn(t, other, nil, "rev-parse", "HEAD")
	sc.repo.Git("fetch", "-q", other, "HEAD")
	sc.repo.Git("merge", "-q", "--ff-only", "FETCH_HEAD")
	sc.sync("Ashley")
	return h
}

func TestTimeline(t *testing.T) {
	h := newHistory(t)
	sc := h.scene
	sc.serve()
	before := snapshot(t, sc.home)
	gitBefore := snapshot(t, filepath.Join(sc.repo.Dir, ".git"))

	page := sc.page(sc.srv.u("w/"+sc.wt+"/history"),
		"History", prompt4, prompt5, "Make the greeting louder", `class="who k-agent">pi<`, "model-a", `class="who k-human">Ashley<`,
		"outside any turn", "greet.go", "README.md",
		// The commits, with their subjects, escaped; the brought one marked.
		h.first[:12], "greet: add a greeting", h.second[:12], "greet: by name &lt;b&gt;bold&lt;/b&gt;",
		h.brought[:12], "upstream: a file of theirs", "brought by a checkout",
		// The merge and its source.
		"merged", h.merged+" at ", "alt.txt",
		"files after it", "/edit/")
	if strings.Contains(page, "<b>bold</b>") {
		t.Error("a commit's subject was written unescaped")
	}
	// Newest first: the brought commit is above the second, which is
	// above the first.
	i, j, k := strings.Index(page, h.brought[:12]), strings.Index(page, h.second[:12]), strings.Index(page, h.first[:12])
	if !(i < j && j < k) {
		t.Errorf("the commits aren't newest first: %d %d %d", i, j, k)
	}
	// The second commit holds the fourth and fifth turns' edits, and not
	// the first's; the first commit holds the first three turns'.
	entry := func(sha string) string {
		_, rest, _ := strings.Cut(page, sha[:12])
		e, _, _ := strings.Cut(rest, "\n</li>")
		return e
	}
	second, first := entry(h.second), entry(h.first)
	for _, want := range []string{prompt4, prompt5} {
		if !strings.Contains(second, want) {
			t.Errorf("the second commit doesn't list the turn %q:\n%s", want, second)
		}
		if strings.Contains(first, want) {
			t.Errorf("the first commit lists the turn %q:\n%s", want, first)
		}
	}
	if strings.Contains(second, "Add a greeting function") || !strings.Contains(first, "Add a greeting function") || !strings.Contains(first, "Try a risky rewrite") {
		t.Errorf("the commits' turns:\n%s\n---\n%s", first, second)
	}
	if b := entry(h.brought); !strings.Contains(b, "no edits recorded here") || strings.Contains(b, "tl-turns") {
		t.Errorf("the brought commit:\n%s", b)
	}

	// Pages: two entries at a time, each page linking to the next, down
	// to the log's start; every entry is on exactly one page.
	old := HistoryPage
	HistoryPage = 2
	t.Cleanup(func() { HistoryPage = old })
	u := sc.srv.u("w/" + sc.wt + "/history")
	entries, pages := 0, 0
	for u != "" {
		body := sc.page(u)
		entries += strings.Count(body, `<li class="tl `)
		pages++
		if n := strings.Count(body, `<li class="tl `); n > 2 {
			t.Errorf("%s shows %d entries", u, n)
		}
		u = ""
		for _, l := range links(body) {
			if strings.Contains(l, "/history?") && strings.Contains(l, "to=") && strings.Contains(body, ">Older<") {
				u = l
			}
		}
		if pages > 50 {
			t.Fatal("the pages don't end")
		}
	}
	HistoryPage = old
	if all := strings.Count(page, `<li class="tl `); entries != all || pages < 4 {
		t.Errorf("%d entries on %d pages, %d on one", entries, pages, all)
	}

	// From a record down, and what a link made for other history gets.
	sc.page(sc.srv.u("w/"+sc.wt+"/history", "to", "3"), "from record 3 down", "go to the latest", "docs/notes.txt")
	if strings.Contains(sc.page(sc.srv.u("w/"+sc.wt+"/history", "to", "3")), prompt4) {
		t.Error("the history from record 3 down shows a later turn")
	}
	for u, want := range map[string]int{
		sc.srv.u("w/"+sc.wt+"/history", "to", "3", "b", "b_000000000000"): http.StatusGone,
		sc.srv.u("w/"+sc.wt+"/history", "to", "9999"):                     http.StatusNotFound,
		sc.srv.u("w/"+sc.wt+"/history", "to", "x"):                        http.StatusNotFound,
		sc.srv.u("w/wt_000000000000/history"):                             http.StatusNotFound,
	} {
		if status, body := sc.get(u); status != want {
			t.Errorf("GET %s: %d, want %d\n%s", u, status, want, body)
		}
	}
	// The fork's worktree has a history of its own, and the pages that
	// show a worktree link to its history.
	sc.page(sc.srv.u("w/"+h.merged+"/history"), "alt.txt", `class="who k-human">Bob<`)
	w, err := sc.eng.Worktree(sc.wt)
	if err != nil {
		t.Fatal(err)
	}
	sc.page(sc.srv.u("p/"+w.Project), "/w/"+sc.wt+"/history")
	sc.page(sc.srv.u("w/"+sc.wt+"/tree", "seq", "3"), "/w/"+sc.wt+"/history?")
	sc.page(sc.srv.u("w/"+sc.wt+"/edit/3"), "/w/"+sc.wt+"/history?")
	sc.crawl()

	// The timeline holds no lock: it renders while the guard is held
	// exclusive.
	gc, err := sc.eng.Store().LockGCExclusive(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	sc.page(sc.srv.u("w/"+sc.wt+"/history"), prompt4)
	if err := gc.Release(); err != nil {
		t.Fatal(err)
	}

	// Without the project's folder, the messages are read from another
	// checkout's repository (the fork's clone, made before the last
	// commit); a commit none has is listed by its ID.
	if err := os.Rename(sc.repo.Dir, sc.repo.Dir+".away"); err != nil {
		t.Fatal(err)
	}
	page = sc.page(sc.srv.u("w/"+sc.wt+"/history"), h.second[:12], "greet: by name", prompt4)
	if b := entry(h.brought); !strings.Contains(b, "its message isn't in a repository here") || strings.Contains(b, "upstream: a file") {
		t.Errorf("a commit no repository here holds:\n%s", b)
	}
	if err := os.Rename(sc.repo.Dir+".away", sc.repo.Dir); err != nil {
		t.Fatal(err)
	}

	sameSnapshot(t, before, snapshot(t, sc.home))
	sameSnapshot(t, gitBefore, snapshot(t, filepath.Join(sc.repo.Dir, ".git")))
}

// TestTimelineAccess: the timeline is behind the same checks as every
// page.
func TestTimelineAccess(t *testing.T) {
	sc := newScene(t)
	sc.serve()
	u := sc.srv.u("w/" + sc.wt + "/history")
	host := strings.TrimPrefix(sc.http.URL, "http://")
	_, port, _ := strings.Cut(host, ":")
	for name, c := range map[string]struct {
		method, url string
		header      map[string]string
		want        int
	}{
		"served":         {"GET", u, nil, 200},
		"no token":       {"GET", "/w/" + sc.wt + "/history", nil, 404},
		"a wrong token":  {"GET", "/" + strings.Repeat("A", len(sc.srv.token)) + "/w/" + sc.wt + "/history", nil, 404},
		"another host":   {"GET", u, map[string]string{"Host": "evil.example:" + port}, 421},
		"another origin": {"GET", u, map[string]string{"Origin": "http://evil.example"}, 403},
		"POST":           {"POST", u, nil, 405},
	} {
		res := sc.do(c.method, c.url, c.header)
		res.Body.Close()
		if res.StatusCode != c.want {
			t.Errorf("%s: %d, want %d", name, res.StatusCode, c.want)
		}
	}
	// A request that runs out of time says so.
	old := RequestTimeout
	RequestTimeout = time.Nanosecond
	t.Cleanup(func() { RequestTimeout = old })
	if status, body := sc.get(u); status != http.StatusServiceUnavailable {
		t.Errorf("a timeline out of time: %d\n%s", status, body)
	}
}

// TestTimelineMixedMerge: a merge that leaves a conflict is two
// entries, its clean edits and its conflict; both link to the state
// merged. A rename shows the path it moved.
func TestTimelineMixedMerge(t *testing.T) {
	sc := newScene(t)
	ctx := context.Background()
	src := sc.fork.Worktrees[0].Worktree
	m, err := sc.eng.Mount(ctx, engine.MountOptions{Worktree: src, Dir: filepath.Join(t.TempDir(), "fork")})
	if err != nil {
		t.Fatal(err)
	}
	for p, data := range map[string]string{"alt.txt": "an alternative\n", "docs/notes.txt": "their notes\n"} {
		if err := os.WriteFile(filepath.Join(m.Path, p), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := sc.eng.Sync(ctx, m.Path, engine.SyncOptions{Author: "Bob"}); err != nil {
		t.Fatal(err)
	}
	sc.repo.Write("docs/notes.txt", "our notes\n", 0o644)
	if err := os.Rename(sc.repo.Path("README.md"), sc.repo.Path("READ.md")); err != nil {
		t.Fatal(err)
	}
	sc.sync("Ashley")
	res, err := sc.eng.MergeWorktrees(ctx, src, sc.wt, engine.MergeOptions{Author: "Ashley"})
	if err != nil || len(res.Conflicts) != 1 {
		t.Fatalf("the merge: %+v, %v", res, err)
	}
	sc.serve()
	page := sc.page(sc.srv.u("w/"+sc.wt+"/history"), `class="badge">conflict<`, `class="badge">merge<`, "alt.txt",
		`<span class="path muted">README.md</span> → <a class="path"`)
	if n := strings.Count(page, "merged <a href="); n != 2 {
		t.Errorf("%d entries link to the state merged, want the clean edits' and the conflict's:\n%s", n, page)
	}
	// Every link of the page leads somewhere. (Not a crawl: "go to the
	// latest" of the renamed file's old states rightly finds no file.)
	for _, l := range links(page) {
		if status, body := sc.get(l); status != http.StatusOK && status != http.StatusFound {
			t.Errorf("GET %s: %d\n%s", l, status, body)
		}
	}
}

// TestStateBlameBudget: a state's file whose lines came from a commit
// with a very large earlier version of the file is shown without
// blame: git may not allocate what that blame would take.
func TestStateBlameBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("writes a 65 MiB file")
	}
	h := newHistory(t)
	sc := h.scene
	other := filepath.Join(t.TempDir(), "large")
	gitIn(t, sc.repo.Dir, nil, "clone", "-q", sc.repo.Dir, other)
	big := filepath.Join(other, "grown.txt")
	if err := os.WriteFile(big, []byte("start\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Over git's allocation limit under the budget (64 MiB); zeros, so
	// the repository stays small.
	if err := os.Truncate(big, 65<<20); err != nil {
		t.Fatal(err)
	}
	env := []string{"GIT_COMMITTER_EMAIL=upstream@example.com"}
	gitIn(t, other, nil, "add", "-A")
	gitIn(t, other, env, "commit", "-qm", "upstream: a large file")
	if err := os.WriteFile(big, []byte("small again\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, other, env, "commit", "-qam", "upstream: shrink it")
	sc.repo.Git("fetch", "-q", other, "HEAD")
	sc.repo.Git("merge", "-q", "--ff-only", "FETCH_HEAD")
	sc.sync("Ashley")
	sc.serve()
	before := snapshot(t, sc.home)
	gitBefore := snapshot(t, filepath.Join(sc.repo.Dir, ".git"))
	page := sc.page(sc.srv.u("w/"+sc.wt+"/file", "path", "grown.txt"),
		"small again", "can&#39;t be shown here", "more of the repository than a page reads")
	if strings.Contains(page, `class="run`) {
		t.Errorf("the file was blamed:\n%s", page)
	}
	// Another file of the same state is blamed as ever.
	sc.page(sc.srv.u("w/"+sc.wt+"/file", "path", "upstream.txt"), "from upstream", h.brought[:12])
	sameSnapshot(t, before, snapshot(t, sc.home))
	sameSnapshot(t, gitBefore, snapshot(t, filepath.Join(sc.repo.Dir, ".git")))
}
