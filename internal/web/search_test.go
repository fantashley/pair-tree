package web

import (
	"context"
	"fmt"
	"html"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
)

// search fetches a search page that must render and returns it with
// its entities decoded, so URLs and text read as they are.
func (sc *scene) search(kv ...string) string {
	sc.t.Helper()
	return html.UnescapeString(sc.page(sc.srv.u("search", kv...)))
}

// part returns the part of a search page that holds one kind's
// results ("" if it has none).
func part(page, kind string) string {
	_, rest, ok := strings.Cut(page, `<section class="results" id="`+kind+`">`)
	if !ok {
		return ""
	}
	out, _, _ := strings.Cut(rest, "</section>")
	return out
}

func wants(t *testing.T, what, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("%s: no %q in\n%s", what, w, got)
		}
	}
}

func lacks(t *testing.T, what, got string, bad ...string) {
	t.Helper()
	for _, b := range bad {
		if strings.Contains(got, b) {
			t.Errorf("%s: %q in\n%s", what, b, got)
		}
	}
}

// second records another project in the scene's PairDB and returns its
// worktree.
func (sc *scene) second() engine.Worktree {
	sc.t.Helper()
	repo := gittest.Init(sc.t)
	repo.Write("greet.txt", "a greeting from elsewhere\nprintln is mentioned here\n", 0o644)
	repo.Write("lib/other.go", "package lib\n\n// Other says hello.\nfunc Other() {}\n", 0o644)
	repo.Commit("one")
	c, err := sc.eng.CreateWorktree(context.Background(), engine.CreateOptions{Repo: repo.Dir, FromWorkingCopy: true})
	if err != nil {
		sc.t.Fatal(err)
	}
	return c.Worktree
}

func TestSearchKinds(t *testing.T) {
	sc := newScene(t)
	sc.serve()
	before := snapshot(t, sc.home)
	gitBefore := snapshot(t, filepath.Join(sc.repo.Dir, ".git"))
	w, err := sc.eng.Worktree(sc.wt)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := sc.eng.Events(sc.thread)
	if err != nil {
		t.Fatal(err)
	}
	batch := map[int64]string{}
	for _, ev := range evs {
		batch[ev.Seq] = ev.Batch
	}
	turn := func(prompt string) string {
		seq := sc.promptSeq(prompt)
		return sc.srv.u(fmt.Sprintf("t/%s/turn/%d", sc.thread, seq), "b", batch[seq])
	}
	st, err := sc.eng.PeekHead(sc.wt)
	if err != nil {
		t.Fatal(err)
	}
	head := st.Seq

	// The empty form says what a query searches.
	wants(t, "the form", sc.search(), `name="q"`, "wrote:PATH", "autofocus")

	// Conversations: a prompt's word, linked to its turn; the fork
	// copied the conversation, so it matches too.
	page := sc.search("q", "louder")
	conv := part(page, "threads")
	wants(t, "a prompt's word", conv, "Make the greeting <mark>louder</mark>", `href="`+turn(prompt2)+`"`, "Prompt", "an alternative", `href="`+sc.srv.u("t/"+sc.thread)+`"`, `<span class="count">2</span>`)
	wants(t, "nothing else", part(page, "files")+part(page, "code"), "Nothing found.")
	// A reply's word opens the turn of the prompt it answers; words
	// match whatever their case.
	conv = part(sc.search("q", "SHOUTS", "kind", "threads"), "threads")
	wants(t, "a reply's word", conv, "It <mark>shouts</mark> now.", `href="`+turn(prompt2)+`"`, "Reply", "model-a")
	// Each word must be somewhere in the conversation; a phrase must be whole.
	wants(t, "two words", part(sc.search("q", "risky louder", "kind", "threads"), "threads"), "<mark>louder</mark>", "<mark>risky</mark>")
	wants(t, "a phrase", part(sc.search("q", `"louder greeting"`, "kind", "threads"), "threads"), "Nothing found.")
	// Recorded text is escaped, marked or not.
	page = sc.page(sc.srv.u("search", "q", "greeting function"))
	wants(t, "escaping", page, "&lt;script&gt;alert(1)&lt;/script&gt;")
	lacks(t, "escaping", page, "<script>alert")
	page = sc.page(sc.srv.u("search", "q", `"><script>alert(2)</script>`))
	lacks(t, "the query's own text", page, "<script>alert")

	// wrote: lists the turns that wrote the path, and with lines only
	// those that changed them; files and code aren't searched.
	page = sc.search("q", "wrote:greet.go")
	conv = part(page, "threads")
	wants(t, "wrote:", conv, "Wrote greet.go", `href="`+turn(prompt1)+`"`, `href="`+turn(prompt2)+`"`, `href="`+turn(prompt3)+`"`)
	wants(t, "wrote: leaves files alone", part(page, "files"), "Not searched")
	wants(t, "wrote: leaves code alone", part(page, "code"), "Not searched")
	conv = part(sc.search("q", "wrote:main.go#L4"), "threads")
	wants(t, "wrote: with a line", conv, "Wrote main.go lines 4-4", `href="`+turn(prompt1)+`"`)
	lacks(t, "wrote: with a line", conv, `href="`+turn(prompt2)+`"`)
	wants(t, "model:", part(sc.search("q", "model:model-a"), "threads"), `href="`+sc.srv.u("t/"+sc.thread)+`"`)
	wants(t, "model: of no message", part(sc.search("q", "model:model-z"), "threads"), "Nothing found.")
	// A query that can't be parsed says so, and is still a code search.
	page = sc.search("q", `panic("`)
	wants(t, "an unclosed quote", part(page, "threads"), "unclosed quote")
	wants(t, "an unclosed quote in code", part(page, "code"), `<mark>panic("</mark>rewritten")`)
	// A qualifier's text can be searched for in code on the Code tab.
	wants(t, "a qualifier as text", part(sc.search("q", "wrote:greet.go", "kind", "code"), "code"), "Nothing found.")

	// Files: every word in the path; the fork holds the same main.go.
	files := part(sc.search("q", "main"), "files")
	wants(t, "a file", files, `<mark>main</mark>.go`, sc.srv.u("w/"+sc.wt+"/file", "seq", fmt.Sprint(head), "path", "main.go", "b", sc.batchOf(sc.wt, head)), "and 1 more worktree")
	files = part(sc.search("q", "NOTES docs", "kind", "files"), "files")
	wants(t, "two words of a path", files, `<mark>docs</mark>/<mark>notes</mark>.txt`)
	lacks(t, "two words of a path", files, "main.go")
	// The name's own match comes before a folder's.
	sc.page(sc.srv.u("search", "q", "greet", "kind", "files"), "greet")

	// Code: the query as typed, on a line; the hit opens the file at
	// that line.
	code := part(sc.search("q", "println(greet"), "code")
	file := sc.srv.u("w/"+sc.wt+"/file", "seq", fmt.Sprint(head), "path", "main.go", "b", sc.batchOf(sc.wt, head))
	wants(t, "code", code, `<mark>println(greet</mark>())`, `href="`+file+`#L4"`, `href="`+file+`"`, ">4</a>")
	// The file page it links to renders, with that line.
	sc.page(file, `id="L4"`, "println(greet())")
	// Case matters unless asked.
	wants(t, "another case", part(sc.search("q", "PRINTLN(", "kind", "code"), "code"), "Nothing found.")
	page = sc.search("q", "PRINTLN(", "kind", "code", "i", "1")
	wants(t, "ignoring case", part(page, "code"), `<mark>println(</mark>greet())`)
	wants(t, "ignoring case", page, "checked", `href="`+sc.srv.u("search", "q", "PRINTLN(", "kind", "files", "i", "1")+`"`)
	// The query is searched for as it was sent, its spaces too.
	wants(t, "a trailing space", part(sc.search("q", "greet ", "kind", "code"), "code"), "Nothing found.")
	wants(t, "a leading tab", part(sc.search("q", "\tprintln", "kind", "code"), "code"), "<mark>\tprintln</mark>(greet())")
	wants(t, "spaces only", sc.search("q", "  "), "the query has no word")
	// Two words are one string, not two.
	wants(t, "a string with a space", part(sc.search("q", "func greet", "kind", "code"), "code"), `<mark>func greet</mark>() string`)
	wants(t, "words apart", part(sc.search("q", "greet func", "kind", "code"), "code"), "Nothing found.")
	// The head's text: the fork still panics nowhere, the worktree does.
	code = part(sc.search("q", "rewritten", "kind", "code"), "code")
	wants(t, "the head", code, `panic("<mark>rewritten</mark>")`, sc.wt)
	wants(t, "the fork's own text", part(sc.search("q", `"HELLO"`, "kind", "code"), "code"), sc.fork.Worktrees[0].Worktree)

	// Every link of a results page renders.
	for _, u := range links(sc.page(sc.srv.u("search", "q", "greet", "p", w.Project))) {
		if status, body := sc.get(u); status != http.StatusOK && status != http.StatusFound {
			t.Errorf("GET %s: %d\n%s", u, status, body)
		}
	}
	// HEAD works as for any page.
	res := sc.do(http.MethodHead, sc.srv.u("search", "q", "greet"), nil)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Errorf("HEAD: %d", res.StatusCode)
	}
	if status, _ := sc.get(sc.srv.u("search", "q", "x", "kind", "nope")); status != http.StatusNotFound {
		t.Errorf("an unknown kind: %d", status)
	}
	sameSnapshot(t, before, snapshot(t, sc.home))
	sameSnapshot(t, gitBefore, snapshot(t, filepath.Join(sc.repo.Dir, ".git")))
}

func (sc *scene) batchOf(wt string, seq int64) string {
	sc.t.Helper()
	v, err := sc.srv.hist.View(context.Background())
	if err != nil {
		sc.t.Fatal(err)
	}
	return v.BatchOf(wt, seq)
}

// TestSearchScope: a search starts where its page is, and its results
// page links to the wider ones.
func TestSearchScope(t *testing.T) {
	sc := newScene(t)
	other := sc.second()
	sc.serve()
	w, err := sc.eng.Worktree(sc.wt)
	if err != nil {
		t.Fatal(err)
	}
	fork := sc.fork.Worktrees[0].Worktree

	// The box in each page's header starts from that page.
	box := func(u string) string {
		page := html.UnescapeString(sc.page(u))
		_, rest, ok := strings.Cut(page, `<form class="search"`)
		if !ok {
			t.Fatalf("%s has no search box:\n%s", u, page)
		}
		form, _, _ := strings.Cut(rest, "</form>")
		wants(t, u, form, `method="get"`, `action="`+sc.srv.u("search")+`"`, `name="q"`)
		return form
	}
	lacks(t, "the start page's box", box(sc.srv.u("")), "hidden")
	lacks(t, "a thread's box", box(sc.srv.u("t/"+sc.thread)), "hidden")
	wants(t, "a project's box", box(sc.srv.u("p/"+w.Project)), `name="p" value="`+w.Project+`"`, "Search "+filepath.Base(sc.repo.Dir))
	for _, u := range []string{sc.srv.u("w/" + sc.wt + "/tree"), sc.srv.u("w/"+sc.wt+"/file", "path", "main.go"), sc.srv.u("w/" + sc.wt + "/edit/1")} {
		form := box(u)
		wants(t, u, form, `name="w" value="`+sc.wt+`"`, "Search this worktree")
		lacks(t, u, form, `name="p"`)
	}
	// The search page has its own form, which keeps the scope and kind.
	page := sc.search("q", "greet", "w", sc.wt, "kind", "code")
	lacks(t, "the search page", page, `<form class="search"`)
	wants(t, "the search page", page, `<form class="search-form"`, `name="w" value="`+sc.wt+`"`, `name="kind" value="code"`, `value="greet"`,
		"Searching <strong>worktree "+sc.wt+"</strong>",
		`href="`+sc.srv.u("search", "q", "greet", "p", w.Project, "kind", "code")+`"`,
		`href="`+sc.srv.u("search", "q", "greet", "kind", "code")+`"`)

	// A worktree: its own files and code only.
	page = sc.search("q", "println", "w", sc.wt)
	wants(t, "a worktree's code", part(page, "code"), "main.go")
	lacks(t, "a worktree's code", page, "greet.txt", fork, "more worktree")
	page = sc.search("q", "HELLO", "w", fork, "kind", "code")
	wants(t, "the fork's code", part(page, "code"), `return "<mark>HELLO</mark>"`)
	wants(t, "the worktree's code", part(sc.search("q", "HELLO", "w", sc.wt, "kind", "code"), "code"), "Nothing found.")
	// A project: its worktrees, the same file listed once.
	page = sc.search("q", "greet", "p", w.Project)
	wants(t, "a project's files", part(page, "files"), `<mark>greet</mark>.go`)
	wants(t, "a project's page", page, "Searching <strong>"+filepath.Base(sc.repo.Dir)+"</strong>")
	lacks(t, "a project's results", page, "greet.txt", other.ID)
	wants(t, "a project's conversations", part(page, "threads"), "<mark>greet</mark>")
	// The other project has no conversation, and its own files.
	page = sc.search("q", "greet", "p", other.Project)
	wants(t, "the other project's conversations", part(page, "threads"), "Nothing found.")
	wants(t, "the other project's files", part(page, "files"), `<mark>greet</mark>.txt`, other.ID)
	lacks(t, "the other project's files", part(page, "files"), "greet.go")
	wants(t, "the other worktree's conversations", part(sc.search("q", "greet", "w", other.ID), "threads"), "Nothing found.")
	wants(t, "the worktree's conversations", part(sc.search("q", "louder", "w", sc.wt), "threads"), "<mark>louder</mark>")
	lacks(t, "the worktree's conversations", part(sc.search("q", "louder", "w", sc.wt), "threads"), "an alternative")
	// Everything: both, each named by its project.
	page = sc.search("q", "greet")
	wants(t, "everything", part(page, "files"), `<mark>greet</mark>.go`, `<mark>greet</mark>.txt`, other.ID, filepath.Base(sc.repo.Dir)+" · ")
	wants(t, "everything", page, "Searching <strong>everything</strong>")
	lacks(t, "everything", page, "widen to")
	wants(t, "everything's code", part(sc.search("q", "println", "kind", "code"), "code"), "main.go", "greet.txt")

	// A scope that isn't there.
	for _, kv := range [][]string{{"q", "x", "w", "wt_000000000000"}, {"q", "x", "p", "proj_000000000000"}, {"q", "x", "w", "../.."}} {
		if status, body := sc.get(sc.srv.u("search", kv...)); status != http.StatusNotFound {
			t.Errorf("%v: %d\n%s", kv, status, body)
		}
	}
}

// TestSearchLimits: a search shows so many results, reads files only
// so large and for so long, and says what it left out.
func TestSearchLimits(t *testing.T) {
	sc := newScene(t)
	var many strings.Builder
	for i := range 40 {
		fmt.Fprintf(&many, "needle %d\n", i)
	}
	sc.repo.Write("many.txt", many.String(), 0o644)
	sc.repo.Write("big.txt", strings.Repeat("needle in a big file\n", 400), 0o644)
	sc.repo.Write("bin.dat", "needle\x00\x01\x02", 0o644)
	sc.repo.Write("long.txt", strings.Repeat("x", 3000)+" needle "+strings.Repeat("y", 3000)+"\n", 0o644)
	for i := range 6 {
		sc.repo.Write(fmt.Sprintf("n/needle%d.txt", i), fmt.Sprintf("needle in file %d\n", i), 0o644)
	}
	if _, err := sc.eng.Sync(context.Background(), sc.repo.Dir, engine.SyncOptions{Author: "Ashley"}); err != nil {
		t.Fatal(err)
	}
	sc.serve()
	set := func(preview, results [3]int, perFile, perThread, bytes int, d time.Duration) {
		SearchPreview, SearchResults, MaxFileHits, MaxThreadHits, MaxSearchBytes, SearchTime = preview, results, perFile, perThread, bytes, d
	}
	op, or, of, ot, ob, od, oq := SearchPreview, SearchResults, MaxFileHits, MaxThreadHits, MaxSearchBytes, SearchTime, MaxQuery
	t.Cleanup(func() { set(op, or, of, ot, ob, od); MaxQuery = oq })
	set([3]int{1, 2, 3}, [3]int{2, 4, 12}, 5, 1, 7000, time.Minute)

	// The page of all kinds shows the first few of each and links to
	// the rest.
	page := sc.search("q", "needle", "w", sc.wt)
	files := part(page, "files")
	wants(t, "files", files, `<span class="count">2 of 6</span>`, `href="`+sc.srv.u("search", "q", "needle", "w", sc.wt, "kind", "files")+`"`)
	if n := strings.Count(files, "<mark>needle</mark>"); n != 2 {
		t.Errorf("%d files shown, want 2:\n%s", n, files)
	}
	code := part(page, "code")
	// long.txt's line, cut around its match; many.txt's first two,
	// which reach the limit; big.txt and bin.dat aren't read.
	wants(t, "code", code, "long.txt", "many.txt", "38 more matching lines in this file", `<span class="count">3 of 41+</span>`, "2 binary or over 6 KiB skipped", "…",
		`href="`+sc.srv.u("search", "q", "needle", "w", sc.wt, "kind", "code")+`"`)
	lacks(t, "code", code, "big.txt", "bin.dat", strings.Repeat("x", 300), "n/needle")
	if n := strings.Count(code, `<td class="src">`); n != 3 {
		t.Errorf("%d lines shown, want 3:\n%s", n, code)
	}
	// The kind's own page shows more, and still stops.
	files = part(sc.search("q", "needle", "w", sc.wt, "kind", "files"), "files")
	wants(t, "the files page", files, `<span class="count">4 of 6</span>`)
	lacks(t, "the files page", files, "Show more")
	// The kind's page: twelve lines, however many of one file match.
	code = part(sc.search("q", "needle", "w", sc.wt, "kind", "code"), "code")
	wants(t, "the code page", code, `<span class="count">12 of 47</span>`, "long.txt", "many.txt", "n/needle0.txt", "n/needle5.txt")
	if n := strings.Count(code, `<td class="src">`); n != 12 {
		t.Errorf("%d lines shown, want 12:\n%s", n, code)
	}
	// A file of many matches doesn't keep the files after it out.
	MaxFileHits = 2
	code = part(sc.search("q", "needle", "w", sc.wt, "kind", "code"), "code")
	wants(t, "few lines of each file", code, `<span class="count">9 of 47</span>`, "38 more matching lines", "n/needle5.txt")
	MaxFileHits = 5
	// A hit links to a line the file page shows: lines past its limit
	// aren't searched, and the page says so.
	oldLines := MaxLines
	MaxLines = 30
	code = part(sc.search("q", "needle", "w", sc.wt, "kind", "code"), "code")
	wants(t, "a long file", code, "25 more matching lines", "1 searched only to line 30")
	lacks(t, "a long file", code, "#L31")
	MaxLines = oldLines
	MaxSearchBytes = 1 << 20
	wants(t, "a larger limit", part(sc.search("q", "needle in a big", "w", sc.wt, "kind", "code"), "code"), "big.txt", "395 more matching lines")

	// Conversations: so many threads, so many messages of each.
	conv := part(sc.search("q", "greet", "kind", "threads"), "threads")
	wants(t, "conversations", conv, `<span class="count">2</span>`, "more matching messages in")
	if n := strings.Count(conv, `class="msg-hit`); n != 2 {
		t.Errorf("%d messages shown, want one of each thread:\n%s", n, conv)
	}
	conv = part(sc.search("q", "greet"), "threads")
	wants(t, "conversations on the page of all", conv, `<span class="count">1 of 2</span>`, `href="`+sc.srv.u("search", "q", "greet", "kind", "threads")+`"`)

	// Out of time: what was found is shown, and the page says so.
	SearchTime = 0
	code = part(sc.search("q", "needle", "w", sc.wt, "kind", "code"), "code")
	wants(t, "no time", code, "ran out of time", "0 files searched")
	wants(t, "no time for files", part(sc.search("q", "needle", "w", sc.wt, "kind", "files"), "files"), "ran out of time")
	SearchTime = time.Minute

	// A query only so long.
	MaxQuery = 20
	if status, _ := sc.get(sc.srv.u("search", "q", strings.Repeat("a", 21))); status != http.StatusBadRequest {
		t.Errorf("a long query: %d", status)
	}
	sc.page(sc.srv.u("search", "q", strings.Repeat("a", 20)))
}

// TestSearchBusy: a search that reads files or blobs waits for the blob
// guard only so long; a search of conversations' text doesn't need it.
func TestSearchBusy(t *testing.T) {
	sc := newScene(t)
	sc.serve()
	old := GuardWait
	GuardWait = 100 * time.Millisecond
	t.Cleanup(func() { GuardWait = old })
	gc, err := sc.eng.Store().LockGCExclusive(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, kv := range [][]string{
		{"q", "wrote:greet.go"},
		{"q", "wrote:greet.go#L1-L3", "kind", "threads"},
		{"q", "greet"},
		{"q", "greet", "kind", "files"},
		{"q", "greet", "kind", "code", "w", sc.wt},
	} {
		start := time.Now()
		res := sc.do(http.MethodGet, sc.srv.u("search", kv...), nil)
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), "PairDB is busy") || res.Header.Get("Retry-After") == "" {
			t.Errorf("%v while gc holds the guard: %d\n%s", kv, res.StatusCode, body)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%v waited %v", kv, d)
		}
	}
	wants(t, "conversations' text", sc.search("q", "louder", "kind", "threads"), "<mark>louder</mark>")
	wants(t, "a qualifier that reads no blob", sc.search("q", "model:model-a louder"), "<mark>louder</mark>", "Not searched")
	sc.page(sc.srv.u("search"), "Search")
	if err := gc.Release(); err != nil {
		t.Fatal(err)
	}
	wants(t, "afterwards", sc.search("q", "wrote:greet.go"), "Wrote greet.go")
}

// TestSearchAccess: the form's request is checked as every request is.
func TestSearchAccess(t *testing.T) {
	sc := newScene(t)
	sc.serve()
	if !strings.Contains(csp, "form-action 'self'") {
		t.Errorf("the policy lets no form be sent: %s", csp)
	}
	u := sc.srv.u("search", "q", "greet")
	host := strings.TrimPrefix(sc.http.URL, "http://")
	_, port, _ := strings.Cut(host, ":")
	for _, c := range []struct {
		name, method, url string
		header            map[string]string
		want              int
	}{
		{"the form's request", "GET", u, nil, 200},
		{"from its own page", "GET", u, map[string]string{"Origin": sc.http.URL}, 200},
		{"no token", "GET", "/search?q=greet", nil, 404},
		{"a wrong token", "GET", "/" + strings.Repeat("A", len(sc.srv.token)) + "/search?q=greet", nil, 404},
		{"another host", "GET", u, map[string]string{"Host": "evil.example:" + port}, 421},
		{"another origin", "GET", u, map[string]string{"Origin": "http://evil.example"}, 403},
		{"localhost's origin to the address", "GET", u, map[string]string{"Origin": "http://localhost:" + port}, 403},
		{"POST", "POST", u, nil, 405},
	} {
		res := sc.do(c.method, c.url, c.header)
		res.Body.Close()
		if res.StatusCode != c.want {
			t.Errorf("%s: %d, want %d", c.name, res.StatusCode, c.want)
		}
		if got := res.Header.Get("Content-Security-Policy"); got != csp {
			t.Errorf("%s: the policy is %q", c.name, got)
		}
	}
	// The results page holds no inline script or style either.
	for _, kv := range [][]string{{"q", "greet"}, {"q", "wrote:greet.go"}, {}} {
		body := sc.page(sc.srv.u("search", kv...))
		for _, bad := range []string{"<style", " style=", "onclick=", "javascript:", "http://", "https://"} {
			if strings.Contains(body, bad) {
				t.Errorf("search %v holds %q", kv, bad)
			}
		}
		if n := strings.Count(body, "<script"); n != 1 {
			t.Errorf("search %v has %d scripts", kv, n)
		}
	}
}

func TestMarking(t *testing.T) {
	text := func(segs []seg) string {
		var b strings.Builder
		for _, s := range segs {
			if s.Mark {
				b.WriteString("[" + s.Text + "]")
			} else {
				b.WriteString(s.Text)
			}
		}
		return b.String()
	}
	for _, c := range []struct {
		s     string
		terms []string
		fold  bool
		want  string
	}{
		{"func greet() string", []string{"greet"}, false, "func [greet]() string"},
		{"Greet greet GREET", []string{"greet"}, false, "Greet [greet] GREET"},
		{"Greet greet GREET", []string{"greet"}, true, "[Greet] [greet] [GREET]"},
		{"abcabc", []string{"bc", "abc"}, false, "[abc][abc]"},
		{"abcd", []string{"abc", "bcd"}, false, "[abcd]"},
		{"ÉCOLE école", []string{"école"}, true, "[ÉCOLE] [école]"},
		{"İstanbul x", []string{"x"}, true, "İstanbul [x]"},
		{"a\xffb", []string{"b"}, true, "a\xff[b]"},
		{"nothing", []string{"", "zz"}, true, "nothing"},
	} {
		if got := text(markAll(c.s, c.terms, c.fold)); got != c.want {
			t.Errorf("markAll(%q, %q, %v) = %q, want %q", c.s, c.terms, c.fold, got, c.want)
		}
	}
	long := strings.Repeat("é", 500) + " needle\nnext\tline " + strings.Repeat("ü", 500)
	got := text(excerpt(long, []string{"NEEDLE"}, true, 100, true))
	if !strings.HasPrefix(got, "…") || !strings.HasSuffix(got, "…") || !strings.Contains(got, " [needle] next line ") || len(got) > 120 || !strings.Contains(got, "é") {
		t.Errorf("excerpt = %q", got)
	}
	if strings.ContainsRune(got, '�') {
		t.Errorf("excerpt cut a character: %q", got)
	}
	if got := text(excerpt("short text", []string{"text"}, false, 100, true)); got != "short [text]" {
		t.Errorf("excerpt = %q", got)
	}
	// A match longer than the window is shown whole, and a line of code
	// keeps its tabs.
	needle := strings.Repeat("ab", 100)
	if got := text(excerpt("\t"+strings.Repeat("x", 300)+needle+strings.Repeat("y", 300), []string{needle}, false, 50, false)); !strings.Contains(got, "["+needle+"]") || len(got) > 300 {
		t.Errorf("excerpt = %q", got)
	}
	if got := text(excerpt("\t\tif x {", []string{"\tif"}, false, 100, false)); got != "\t[\tif] x {" {
		t.Errorf("excerpt = %q", got)
	}
}
