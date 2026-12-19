package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/hooks"
	"github.com/fantashley/pair-tree/internal/proc"
	"github.com/fantashley/pair-tree/internal/store"
)

// scene is a temporary PairDB with a recorded history: an agent's
// turns, a person's edits, a fork and a revert.
type scene struct {
	t      *testing.T
	home   string
	repo   *gittest.Repo
	eng    *engine.Engine // the writer's
	wt     string
	thread string
	fork   *engine.Forked
	// prompts are the events of the three prompts.
	prompts [3]int64

	srv  *Server
	http *httptest.Server
}

var agentProc = proc.Process{PID: 1001, Start: "100"}

func (sc *scene) event(fields map[string]any) {
	sc.t.Helper()
	for k, v := range map[string]any{"v": hooks.ContractVersion, "agent": "pi", "session": "s1", "cwd": sc.repo.Dir} {
		if _, ok := fields[k]; !ok {
			fields[k] = v
		}
	}
	data, err := json.Marshal(fields)
	if err != nil {
		sc.t.Fatal(err)
	}
	var out, errb bytes.Buffer
	p := agentProc
	hooks.RunEvent(context.Background(), sc.eng, bytes.NewReader(data), &out, &errb, hooks.Options{FindAgent: func() *proc.Process { return &p }})
	var res hooks.Result
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		sc.t.Fatalf("event %v: %q: %v", fields["event"], out.String(), err)
	}
	if !res.Empty() || errb.Len() > 0 {
		sc.t.Fatalf("event %v: %+v %s", fields["event"], res, errb.String())
	}
}

// turn records one turn: a prompt, a tool that writes the files, and
// the reply.
func (sc *scene) turn(id, prompt, reply string, files map[string]string) {
	sc.t.Helper()
	sc.event(map[string]any{"event": "prompt", "turn": id, "text": prompt})
	sc.event(map[string]any{"event": "tool.start", "turn": id, "call": "c-" + id, "tool": "write"})
	for p, data := range files {
		sc.repo.Write(p, data, 0o644)
	}
	sc.event(map[string]any{"event": "tool.end", "turn": id, "call": "c-" + id, "tool": "write", "outcome": "completed"})
	sc.event(map[string]any{"event": "turn.end", "turn": id, "reply": reply})
}

func (sc *scene) promptSeq(text string) int64 {
	sc.t.Helper()
	evs, err := sc.eng.Events(sc.thread)
	if err != nil {
		sc.t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.Role == engine.RoleUser && ev.Text == text {
			return ev.Seq
		}
	}
	sc.t.Fatalf("no prompt %q in %s", text, sc.thread)
	return 0
}

const (
	prompt1 = "Add a greeting function <script>alert(1)</script>"
	prompt2 = "Make the greeting louder"
	prompt3 = "Try a risky rewrite"
)

func newScene(t *testing.T) *scene {
	t.Helper()
	sc := newOpenScene(t)
	sc.event(map[string]any{"event": "session.end", "reason": "quit"})
	return sc
}

// newOpenScene is newScene with the agent's session still running, for
// tests that record more turns.
func newOpenScene(t *testing.T) *scene {
	t.Helper()
	sc := &scene{t: t, home: gittest.Setup(t)}
	sc.repo = gittest.Init(t)
	sc.repo.Write("README.md", "# demo\n\nA small project.\n", 0o644)
	sc.repo.Write("main.go", "package main\n\nfunc main() {\n}\n", 0o644)
	sc.repo.Write("docs/notes.txt", "notes\n", 0o644)
	sc.repo.Commit("one")
	s, err := store.Open(sc.home)
	if err != nil {
		t.Fatal(err)
	}
	sc.eng = engine.New(s)
	sc.eng.ProcessAlive = func(proc.Process) (bool, error) { return true, nil }
	ctx := context.Background()
	c, err := sc.eng.CreateWorktree(ctx, engine.CreateOptions{Repo: sc.repo.Dir, FromWorkingCopy: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sc.eng.Mount(ctx, engine.MountOptions{Worktree: c.Worktree.ID, Dir: sc.repo.Dir, Existing: true}); err != nil {
		t.Fatal(err)
	}
	sc.wt = c.Worktree.ID
	sc.event(map[string]any{"event": "session.start", "source": "startup", "model": "model-a"})
	sc.turn("p1", prompt1, "Added greet() in greet.go & called it.", map[string]string{
		"greet.go": "package main\n\nfunc greet() string {\n\treturn \"hello\"\n}\n",
		"main.go":  "package main\n\nfunc main() {\n\tprintln(greet())\n}\n",
	})
	w, err := sc.eng.Worktree(sc.wt)
	if err != nil {
		t.Fatal(err)
	}
	sc.thread = w.Owner
	if sc.thread == "" {
		t.Fatal("the session bound no thread")
	}
	// A person's edit, outside any turn.
	sc.repo.Write("docs/notes.txt", "notes\nremember the tests\n", 0o644)
	if _, err := sc.eng.Sync(ctx, sc.repo.Dir, engine.SyncOptions{Author: "Ashley"}); err != nil {
		t.Fatal(err)
	}
	sc.turn("p2", prompt2, "It shouts now.", map[string]string{
		"greet.go": "package main\n\nfunc greet() string {\n\treturn \"HELLO\"\n}\n",
	})
	if sc.fork, err = sc.eng.ForkThread(ctx, sc.thread, engine.ForkOptions{Name: "an alternative"}); err != nil {
		t.Fatal(err)
	}
	sc.turn("p3", prompt3, "Rewrote it.", map[string]string{
		"greet.go": "package main\n\nfunc greet() string {\n\tpanic(\"rewritten\")\n}\n",
	})
	return sc
}

// serve starts the UI over the scene's PairDB.
func (sc *scene) serve() {
	sc.t.Helper()
	s, err := store.OpenReadOnly(sc.home)
	if err != nil {
		sc.t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(nil)
	token, err := NewToken()
	if err != nil {
		sc.t.Fatal(err)
	}
	srv, err := New(engine.New(s), ts.Listener.Addr(), token)
	if err != nil {
		sc.t.Fatal(err)
	}
	ts.Config.Handler = srv
	ts.Start()
	sc.t.Cleanup(ts.Close)
	sc.srv, sc.http = srv, ts
}

var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// get fetches a URL of the UI (absolute, or a path from a page) and
// returns the status and body.
func (sc *scene) get(u string) (int, string) {
	sc.t.Helper()
	res := sc.do(http.MethodGet, u, nil)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		sc.t.Fatal(err)
	}
	return res.StatusCode, string(body)
}

func (sc *scene) do(method, u string, header map[string]string) *http.Response {
	sc.t.Helper()
	if strings.HasPrefix(u, "/") {
		u = sc.http.URL + u
	}
	req, err := http.NewRequest(method, u, nil)
	if err != nil {
		sc.t.Fatal(err)
	}
	for k, v := range header {
		if k == "Host" {
			req.Host = v
		} else {
			req.Header.Set(k, v)
		}
	}
	res, err := noRedirect.Do(req)
	if err != nil {
		sc.t.Fatal(err)
	}
	return res
}

// page fetches a page that must render, following redirects, and checks
// it holds each of want.
func (sc *scene) page(u string, want ...string) string {
	sc.t.Helper()
	for range 3 {
		res := sc.do(http.MethodGet, u, nil)
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode == http.StatusFound {
			u = res.Header.Get("Location")
			continue
		}
		if res.StatusCode != http.StatusOK {
			sc.t.Fatalf("GET %s: %d\n%s", u, res.StatusCode, body)
		}
		plain := code(string(body))
		for _, w := range want {
			if !strings.Contains(string(body), w) && !strings.Contains(plain, w) {
				sc.t.Errorf("GET %s: no %q in\n%s", u, w, body)
			}
		}
		return string(body)
	}
	sc.t.Fatalf("GET %s: too many redirects", u)
	return ""
}

var tokenRE = regexp.MustCompile(`<span class="t-[a-z]">([^<]*)</span>`)

// code returns a page with its code as it was before its syntax was
// marked: each token's text without the span around it.
func code(body string) string { return tokenRE.ReplaceAllString(body, "$1") }

var hrefRE = regexp.MustCompile(`(?:href|data-src|src)="([^"]+)"`)

// links returns the UI's URLs a page links to, fragments dropped.
func links(body string) []string {
	var out []string
	for _, m := range hrefRE.FindAllStringSubmatch(body, -1) {
		u := strings.ReplaceAll(m[1], "&amp;", "&")
		u, _, _ = strings.Cut(u, "#")
		if strings.HasPrefix(u, "/") {
			out = append(out, u)
		}
	}
	return out
}

// crawl fetches every page reachable from the start page, and each as a
// fragment where a script would, and fails on any that doesn't render.
func (sc *scene) crawl() map[string]string {
	sc.t.Helper()
	seen := map[string]string{}
	// from is the first page found linking to each URL.
	from := map[string]string{}
	todo := []string{sc.srv.u("")}
	for len(todo) > 0 {
		u := todo[0]
		todo = todo[1:]
		if _, ok := seen[u]; ok {
			continue
		}
		status, body := sc.get(u)
		if status == http.StatusFound {
			res := sc.do(http.MethodGet, u, nil)
			res.Body.Close()
			seen[u] = ""
			todo = append(todo, res.Header.Get("Location"))
			continue
		}
		if status != http.StatusOK {
			sc.t.Errorf("GET %s: %d (linked from %s)\n%s", u, status, from[u], body)
		}
		seen[u] = body
		for _, l := range links(body) {
			if _, ok := from[l]; !ok {
				from[l] = u
			}
		}
		todo = append(todo, links(body)...)
		if strings.Contains(u, "/turn/") && !strings.Contains(u, "fragment=") {
			sep := "?"
			if strings.Contains(u, "?") {
				sep = "&"
			}
			todo = append(todo, u+sep+"fragment=1")
		}
	}
	return seen
}

// snapshot lists every file and folder of PairDB with its size, mode
// and modification time.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		out[p] = fmt.Sprintf("%v %d %v", fi.Mode(), fi.Size(), fi.ModTime().UnixNano())
		if d.IsDir() {
			out[p] = fmt.Sprintf("%v %v", fi.Mode(), fi.ModTime().UnixNano())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sameSnapshot(t *testing.T, before, after map[string]string) {
	t.Helper()
	for p, v := range after {
		if b, ok := before[p]; !ok {
			t.Errorf("the server created %s", p)
		} else if b != v {
			t.Errorf("the server changed %s: %s, was %s", p, v, b)
		}
	}
	for p := range before {
		if _, ok := after[p]; !ok {
			t.Errorf("the server removed %s", p)
		}
	}
}

func TestPagesRender(t *testing.T) {
	sc := newScene(t)
	// Revert the third turn: its prompt is hidden, its edits undone.
	to := sc.promptSeq(prompt2)
	// The reply to the second prompt is the event after it.
	to++
	if _, err := sc.eng.Revert(context.Background(), sc.thread, engine.RevertOptions{To: &to, Author: "Ashley"}); err != nil {
		t.Fatal(err)
	}
	sc.serve()
	before := snapshot(t, sc.home)
	gitBefore := snapshot(t, filepath.Join(sc.repo.Dir, ".git"))

	escaped := "Add a greeting function &lt;script&gt;alert(1)&lt;/script&gt;"
	sc.page(sc.srv.u(""), "Projects", filepath.Base(sc.repo.Dir), escaped)
	w, err := sc.eng.Worktree(sc.wt)
	if err != nil {
		t.Fatal(err)
	}
	sc.page(sc.srv.u("p/"+w.Project), sc.wt, escaped, "an alternative", sc.repo.Dir, "forked from")
	sc.page(sc.srv.u("threads"), escaped, "an alternative")
	tree := sc.page(sc.srv.u("w/"+sc.wt+"/tree"), "greet.go", "main.go", "docs/", "latest")
	if strings.Contains(tree, "notes.txt") {
		t.Errorf("the top folder lists a file of docs/:\n%s", tree)
	}
	sc.page(sc.srv.u("w/"+sc.wt+"/tree", "dir", "docs"), "notes.txt")

	// The file with its blame: the agent's lines, with its model and
	// the prompt; Git's lines.
	file := sc.page(sc.srv.u("w/"+sc.wt+"/file", "path", "main.go"),
		"println(greet())", `class="who k-agent">pi<`, "model-a", escaped, "Git commit", "from Git", `data-panel="1"`, "agents")
	if strings.Contains(file, "<script>alert") {
		t.Error("a prompt's text was written unescaped")
	}
	sc.page(sc.srv.u("w/"+sc.wt+"/file", "path", "docs/notes.txt"), "remember the tests", `class="who k-human">Ashley<`, "outside any turn", "people")
	// The reverted turn's lines are gone from the head: the second
	// turn's are back, still credited to it.
	sc.page(sc.srv.u("w/"+sc.wt+"/file", "path", "greet.go"), "HELLO", "Make the greeting louder")

	// The turn behind a line, as a page and as the panel's fragment.
	p1 := sc.promptSeq(prompt1)
	turn := sc.srv.u(fmt.Sprintf("t/%s/turn/%d", sc.thread, p1))
	sc.page(turn, escaped, "Added greet() in greet.go &amp; called it.", "greet.go", "main.go", "What this turn changed", "<!doctype html>")
	frag := sc.page(sc.srv.u(fmt.Sprintf("t/%s/turn/%d", sc.thread, p1), "fragment", "1"), escaped, "greet.go", "details")
	if strings.Contains(frag, "<!doctype") {
		t.Error("a fragment has the page around it")
	}
	// Its diff of main.go.
	var diff string
	for _, l := range links(frag) {
		if strings.Contains(l, "/diff") {
			if body := sc.page(l+"&fragment=1", "diff-head"); strings.Contains(body, "main.go") {
				diff = body
			}
			sc.page(l, "<!doctype html>")
		}
	}
	for _, want := range []string{"println(greet())", `class="d-add"`, "@@ -1,4 &#43;1,5 @@"} {
		if !strings.Contains(code(diff), want) {
			t.Errorf("main.go's diff has no %q:\n%s", want, diff)
		}
	}

	// The conversation: turns, the person's edit outside them, the
	// revert and what it hid, the fork.
	sc.page(sc.srv.u("t/"+sc.thread), escaped, prompt2, "It shouts now.", "hidden by a revert", prompt3, "Reverted to event",
		"Edits outside any turn", "docs/notes.txt", "an alternative", "Forks:")
	sc.page(sc.srv.u("t/"+sc.fork.Thread.ID), "forked from", prompt2, "an alternative")
	// The fork's file is blamed through its parent worktree.
	sc.page(sc.srv.u("w/"+sc.fork.Worktrees[0].Worktree+"/file", "path", "greet.go"), "HELLO", "Make the greeting louder", `data-panel="1"`)

	// A record's page: the person's edit, with its diff.
	sc.page(sc.srv.u("w/"+sc.wt+"/edit/3"), "docs/notes.txt", "Ashley", "remember the tests", "outside any turn")

	// What the worktree changed since it was made, and a preview of
	// merging the fork back (it has changed nothing since it was made).
	sc.page(sc.srv.u("w/"+sc.wt+"/diff"), "Changes", "greet.go", "docs/notes.txt")
	sc.page(sc.srv.u("w/"+sc.wt+"/merge", "src", sc.fork.Worktrees[0].Worktree), "Merge preview", "The merge would change nothing")

	sc.page(sc.srv.u("static/app.css"), "--agent")
	sc.page(sc.srv.u("static/app.js"), "fragment")

	// Every link of every page leads to a page that renders.
	pages := sc.crawl()
	if len(pages) < 25 {
		t.Errorf("the crawl found only %d pages", len(pages))
	}
	for u, body := range pages {
		if strings.Contains(body, "<script>alert") {
			t.Errorf("%s holds recorded text unescaped", u)
		}
	}

	// Nothing of that wrote to PairDB or to the repository.
	sameSnapshot(t, before, snapshot(t, sc.home))
	sameSnapshot(t, gitBefore, snapshot(t, filepath.Join(sc.repo.Dir, ".git")))
}

func TestAccess(t *testing.T) {
	sc := newScene(t)
	sc.serve()
	home := sc.srv.u("")
	host := strings.TrimPrefix(sc.http.URL, "http://")
	_, port, _ := strings.Cut(host, ":")
	cases := []struct {
		name, method, url string
		header            map[string]string
		want              int
	}{
		{"the printed URL", "GET", sc.srv.URL(), nil, 200},
		{"HEAD", "HEAD", home, nil, 200},
		{"localhost", "GET", home, map[string]string{"Host": "localhost:" + port}, 200},
		{"its own origin", "GET", home, map[string]string{"Origin": sc.http.URL}, 200},
		{"localhost's own origin", "GET", home, map[string]string{"Host": "localhost:" + port, "Origin": "http://localhost:" + port}, 200},
		{"localhost's origin to the address", "GET", home, map[string]string{"Origin": "http://localhost:" + port}, 403},
		{"the address's origin to localhost", "GET", home, map[string]string{"Host": "localhost:" + port, "Origin": sc.http.URL}, 403},
		{"its origin with a path", "GET", home, map[string]string{"Origin": sc.http.URL + "/"}, 403},
		{"no token", "GET", "/", nil, 404},
		{"no token, a page", "GET", "/threads", nil, 404},
		{"no token, an asset", "GET", "/static/app.css", nil, 404},
		{"a wrong token", "GET", "/" + strings.Repeat("A", len(sc.srv.token)) + "/", nil, 404},
		{"a token's prefix", "GET", "/" + sc.srv.token[:20] + "/", nil, 404},
		{"the token without its slash", "GET", "/" + sc.srv.token, nil, 404},
		{"another host", "GET", home, map[string]string{"Host": "evil.example:" + port}, 421},
		{"another port", "GET", home, map[string]string{"Host": "127.0.0.1:1"}, 421},
		{"no port", "GET", home, map[string]string{"Host": "127.0.0.1"}, 421},
		{"another origin", "GET", home, map[string]string{"Origin": "http://evil.example"}, 403},
		{"a null origin", "GET", home, map[string]string{"Origin": "null"}, 403},
		{"an https origin", "GET", home, map[string]string{"Origin": "https://" + host}, 403},
		{"POST", "POST", home, nil, 405},
		{"DELETE", "DELETE", home, nil, 405},
		{"no such page", "GET", sc.srv.u("nope"), nil, 404},
		{"no such worktree", "GET", sc.srv.u("w/wt_000000000000/tree"), nil, 404},
		{"no raw files", "GET", sc.srv.u("w/"+sc.wt+"/raw", "path", "main.go"), nil, 404},
	}
	for _, c := range cases {
		res := sc.do(c.method, c.url, c.header)
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != c.want {
			t.Errorf("%s: %d, want %d", c.name, res.StatusCode, c.want)
		}
		if c.want == 404 && !strings.Contains(c.url, sc.srv.token) && strings.TrimSpace(string(body)) != "Not Found" {
			t.Errorf("%s: a request without the token got %q", c.name, body)
		}
		for h, want := range map[string]string{
			"Content-Security-Policy":      csp,
			"X-Content-Type-Options":       "nosniff",
			"Referrer-Policy":              "no-referrer",
			"Cache-Control":                "no-store",
			"Cross-Origin-Resource-Policy": "same-origin",
		} {
			if got := res.Header.Get(h); got != want {
				t.Errorf("%s: %s is %q", c.name, h, got)
			}
		}
	}
	// Pages hold no inline script or style, and nothing from elsewhere.
	for u, body := range sc.crawl() {
		for _, bad := range []string{"<style", " style=", "onclick=", "javascript:", "http://", "https://", "//"} {
			if bad == "//" {
				continue
			}
			if strings.HasSuffix(u, ".js") || strings.HasSuffix(u, ".css") {
				continue
			}
			if strings.Contains(body, bad) && !strings.Contains(prompt1+prompt2+prompt3, bad) {
				t.Errorf("%s holds %q", u, bad)
			}
		}
		if n := strings.Count(body, "<script"); n > 1 {
			t.Errorf("%s has %d scripts", u, n)
		}
	}
}

func TestListen(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:0", "192.0.2.1:0", "[::1]:0", "localhost:0", ":0", "example.com:80", "127.0.0.1"} {
		if ln, err := Listen(addr); err == nil {
			ln.Close()
			t.Errorf("Listen(%q) worked", addr)
		}
	}
	ln, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	s, err := store.Open(gittest.Setup(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(engine.New(s), ln.Addr(), strings.Repeat("x", 40)); err == nil {
		t.Error("a server over a writable PairDB handle")
	}
}

// TestStaleLinks: a link names the batch of its record; when the record
// isn't in that batch any more, the page says so instead of showing
// other history.
func TestStaleLinks(t *testing.T) {
	sc := newScene(t)
	sc.serve()
	p1 := sc.promptSeq(prompt1)
	for _, u := range []string{
		sc.srv.u("w/"+sc.wt+"/file", "seq", "2", "path", "main.go", "b", "b_000000000000"),
		sc.srv.u("w/"+sc.wt+"/tree", "seq", "2", "b", "b_000000000000"),
		sc.srv.u("w/"+sc.wt+"/edit/2", "b", "b_000000000000"),
		sc.srv.u(fmt.Sprintf("t/%s/turn/%d", sc.thread, p1), "b", "b_000000000000"),
		// A turn the thread no longer has, or whose event opens none now.
		sc.srv.u(fmt.Sprintf("t/%s/turn/%d", sc.thread, 999), "b", "b_000000000000"),
		sc.srv.u(fmt.Sprintf("t/%s/turn/%d", sc.thread, p1+1), "b", "b_000000000000"),
		sc.srv.u(fmt.Sprintf("t/%s/turn/%d/diff", sc.thread, 999), "b", "b_000000000000", "wt", sc.wt, "seq", "1"),
		sc.srv.u(fmt.Sprintf("t/%s/turn/%d/diff", sc.thread, p1), "eb", "b_000000000000", "wt", sc.wt, "seq", "1"),
	} {
		status, body := sc.get(u)
		if status != http.StatusGone || !strings.Contains(body, "This history was replaced") {
			t.Errorf("GET %s: %d\n%s", u, status, body)
		}
	}
	if status, _ := sc.get(sc.srv.u(fmt.Sprintf("t/%s/turn/%d", sc.thread, 999))); status != http.StatusNotFound {
		t.Errorf("a turn that never was, typed by hand: %d", status)
	}
	// The link is checked and the state read under one hold of the
	// guard: what replaces records (a pull's split) holds it exclusive,
	// so it can't come between them.
	checks := 0
	sc.srv.checked = func() {
		checks++
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if held, err := sc.eng.Store().LockGCExclusive(ctx); err == nil {
			held.Release()
			t.Error("the guard could be taken exclusive between a link's check and the state's read")
		}
	}
	sc.page(sc.srv.u("w/"+sc.wt+"/file", "seq", "2", "path", "main.go"), "package main")
	sc.page(sc.srv.u("w/"+sc.wt+"/tree", "seq", "2"), "main.go")
	sc.srv.checked = nil
	if checks != 2 {
		t.Errorf("%d checks", checks)
	}
	// Without a batch, and with the right one, it is served.
	sc.page(sc.srv.u("w/"+sc.wt+"/file", "seq", "2", "path", "main.go"), "package main")
	status, _ := sc.get(sc.srv.u("w/"+sc.wt+"/file", "seq", "99", "path", "main.go"))
	if status != http.StatusNotFound {
		t.Errorf("a sequence past the head: %d", status)
	}
}

// TestDeletedThread: edits keep their credit when their conversation is
// deleted; the UI says so and still shows the edit.
func TestDeletedThread(t *testing.T) {
	sc := newScene(t)
	main := sc.thread
	if _, err := sc.eng.DeleteThread(context.Background(), main, true); err != nil {
		t.Fatal(err)
	}
	sc.serve()
	forkWT := sc.fork.Worktrees[0].Worktree
	body := sc.page(sc.srv.u("w/"+forkWT+"/file", "path", "greet.go"), "HELLO")
	if !strings.Contains(body, "an alternative") && !strings.Contains(body, "conversation deleted") {
		t.Errorf("the fork's file credits neither its thread nor a deleted one:\n%s", body)
	}
	// The parent worktree is kept for history; its lines' thread is
	// gone.
	file := sc.page(sc.srv.u("w/"+sc.wt+"/file", "path", "main.go"), "println(greet())", "conversation deleted", main, "/edit/")
	if strings.Contains(file, `data-panel="1"`) {
		t.Errorf("a run of a deleted conversation opens a turn:\n%s", file)
	}
	p1 := int64(1)
	status, turn := sc.get(sc.srv.u(fmt.Sprintf("t/%s/turn/%d", main, p1)))
	if status != http.StatusOK && status != http.StatusNotFound {
		t.Errorf("a deleted thread's turn: %d\n%s", status, turn)
	}
	sc.page(sc.srv.u("t/"+main), "This conversation was deleted", "greet.go")
	sc.crawl()
}

// TestBusy: while another command holds the blob guard exclusive, pages
// that read files answer 503 soon, and the others still render; an
// interrupted pull's journal is reported the same way.
func TestBusy(t *testing.T) {
	sc := newScene(t)
	sc.serve()
	old := GuardWait
	GuardWait = 100 * time.Millisecond
	t.Cleanup(func() { GuardWait = old })
	ctx := context.Background()
	gc, err := sc.eng.Store().LockGCExclusive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	status, body := sc.get(sc.srv.u("w/"+sc.wt+"/file", "seq", "2", "path", "main.go"))
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "PairDB is busy") {
		t.Errorf("a file while gc holds the guard: %d\n%s", status, body)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("it waited %v", d)
	}
	if status, _ := sc.get(sc.srv.u("w/"+sc.wt+"/tree", "seq", "2")); status != http.StatusServiceUnavailable {
		t.Errorf("a folder while gc holds the guard: %d", status)
	}
	// A turn's diff loaded into its fold says so in place: the message's
	// fragment, not a whole page.
	var diffs int
	for _, l := range links(sc.page(sc.srv.u(fmt.Sprintf("t/%s/turn/%d", sc.thread, sc.promptSeq(prompt2)), "fragment", "1"))) {
		if !strings.Contains(l, "/diff") {
			continue
		}
		diffs++
		status, body := sc.get(l + "&fragment=1")
		if status != http.StatusServiceUnavailable || !strings.Contains(body, "PairDB is busy") || strings.Contains(strings.ToLower(body), "<!doctype") {
			t.Errorf("a turn's diff fragment while gc holds the guard: %d\n%s", status, body)
		}
	}
	if diffs == 0 {
		t.Error("the turn has no diff to load")
	}
	sc.page(sc.srv.u("t/"+sc.thread), prompt2)
	sc.page(sc.srv.u(""), "Projects")
	if err := gc.Release(); err != nil {
		t.Fatal(err)
	}
	sc.page(sc.srv.u("w/"+sc.wt+"/file", "seq", "2", "path", "main.go"), "package main")

	if err := os.WriteFile(sc.eng.Store().PullPendingPath(), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	status, body = sc.get(sc.srv.u("w/"+sc.wt+"/file", "seq", "2", "path", "main.go"))
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "pair-tree remote pull") {
		t.Errorf("a file under a pull journal: %d\n%s", status, body)
	}
	if _, err := os.Stat(sc.eng.Store().PullPendingPath()); err != nil {
		t.Errorf("the server touched the journal: %v", err)
	}
}

// TestServesWhileRecording: syncs and requests run together; the pages
// keep rendering, pinned pages don't change, and the index follows the
// log.
func TestServesWhileRecording(t *testing.T) {
	sc := newScene(t)
	sc.serve()
	pinned := sc.srv.u("w/"+sc.wt+"/file", "seq", "2", "path", "main.go")
	code := func() string {
		_, body := sc.get(pinned)
		_, body, _ = strings.Cut(body, `<table class="code blame">`)
		body, _, ok := strings.Cut(body, "</table>")
		if !ok {
			t.Fatalf("no blame in %s", body)
		}
		return body
	}
	first := code()
	ctx := context.Background()
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			sc.repo.Write("live.txt", fmt.Sprintf("line %d\n", i), 0o644)
			c, cancel := context.WithTimeout(ctx, 20*time.Second)
			_, err := sc.eng.Sync(c, sc.repo.Dir, engine.SyncOptions{Author: "Ashley"})
			cancel()
			if err != nil {
				t.Errorf("a sync beside the server: %v", err)
				return
			}
		}
	}()
	for range 15 {
		sc.page(sc.srv.u("w/"+sc.wt+"/file", "path", "greet.go"), "func greet()")
		sc.page(sc.srv.u("t/"+sc.thread), prompt2)
		if again := code(); again != first {
			t.Fatalf("a pinned page changed:\n%s\n---\n%s", first, again)
		}
	}
	close(stop)
	wg.Wait()
	sc.page(sc.srv.u("w/"+sc.wt+"/file", "path", "live.txt"), "line ", "Ashley")
	sc.page(sc.srv.u("t/"+sc.thread), "live.txt")
}

func TestNeverWritten(t *testing.T) {
	dir := t.TempDir()
	gittest.Setup(t)
	s, err := store.OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(nil)
	srv, err := New(engine.New(s), ts.Listener.Addr(), strings.Repeat("t", 43))
	if err != nil {
		t.Fatal(err)
	}
	ts.Config.Handler = srv
	ts.Start()
	defer ts.Close()
	res, err := http.Get(srv.URL())
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), "Nothing is recorded yet") {
		t.Errorf("an empty PairDB: %d\n%s", res.StatusCode, body)
	}
	res, err = http.Get(srv.URL() + "search?q=x")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound || !strings.Contains(string(body), "Nothing recorded yet") {
		t.Errorf("a search of an empty PairDB: %d\n%s", res.StatusCode, body)
	}
	ents, err := os.ReadDir(dir)
	if err != nil || len(ents) != 0 {
		t.Errorf("the server made %v in an empty folder (%v)", ents, err)
	}
	if u, err := url.Parse(srv.URL()); err != nil || u.Hostname() != "127.0.0.1" {
		t.Errorf("URL %s", srv.URL())
	}
}

// TestAttribution: what a revert hid inside a turn it left, edits of
// several people outside any turn, and a worktree whose owner changed.
func TestAttribution(t *testing.T) {
	sc := newScene(t)
	ctx := context.Background()
	// Two people, one file, no turn.
	for _, name := range []string{"Bob", "Eve"} {
		sc.repo.Write("docs/notes.txt", "notes by "+name+"\n", 0o644)
		if _, err := sc.eng.Sync(ctx, sc.repo.Dir, engine.SyncOptions{Author: name}); err != nil {
			t.Fatal(err)
		}
	}
	// Reverting to a prompt keeps it and hides its reply.
	to := sc.promptSeq(prompt3)
	if _, err := sc.eng.Revert(ctx, sc.thread, engine.RevertOptions{To: &to, Author: "Ashley"}); err != nil {
		t.Fatal(err)
	}
	// The thread no longer owns the worktree: its turns there weren't a
	// guest's.
	if _, _, err := sc.eng.Detach(ctx, sc.wt, sc.thread); err != nil {
		t.Fatal(err)
	}
	sc.serve()
	body := sc.page(sc.srv.u("t/"+sc.thread), prompt3, "Rewrote it.", `class="who k-human">Bob<`, `class="who k-human">Eve<`)
	_, after, _ := strings.Cut(body, prompt3)
	reply, _, _ := strings.Cut(after, "</article>")
	folded, _, _ := strings.Cut(reply, "Rewrote it.")
	if !strings.Contains(reply, "msg k-agent reverted") || !strings.Contains(folded, `<details class="hidden-msg"><summary>`) ||
		!strings.Contains(folded, "hidden by a revert") || strings.Contains(reply, "<details open") {
		t.Errorf("the reply a revert hid reads as part of the turn:\n%s", reply)
	}
	if strings.Contains(body, `class="badge">guest<`) {
		t.Errorf("an owner's turns read as a guest's after a detach:\n%s", body)
	}
	// A change too large to diff says so.
	old := MaxBlameBytes
	MaxBlameBytes = 8
	t.Cleanup(func() { MaxBlameBytes = old })
	sc.page(sc.srv.u("w/"+sc.wt+"/edit/1"), "too large to show as a diff")
	p1 := sc.promptSeq(prompt1)
	sc.page(sc.srv.u(fmt.Sprintf("t/%s/turn/%d/diff", sc.thread, p1), "wt", sc.wt, "seq", "1", "fragment", "1"), "too large to show as a diff")
}

// A project is named by its repository, with its root folder as
// secondary text; breadcrumbs use the short name.
func TestProjectNames(t *testing.T) {
	sc := newScene(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Commit("one")
	r.Git("remote", "add", "origin", "git@github.com:someone/widgets.git")
	c, err := sc.eng.CreateWorktree(context.Background(), engine.CreateOptions{Repo: r.Dir})
	if err != nil {
		t.Fatal(err)
	}
	sc.serve()
	// The scene's own project has no remote: its root folder's name.
	sc.page(sc.srv.u(""), ">someone/widgets</a>", `<div class="muted path">`+r.Dir+`</div>`, ">"+filepath.Base(sc.repo.Dir)+"</a>")
	sc.page(sc.srv.u("p/"+c.Project.ID), "<h1>someone/widgets</h1>", `<div class="muted path">`+r.Dir+`</div>`, "https://github.com/someone/widgets")
	tree := sc.page(sc.srv.u("w/"+c.Worktree.ID+"/tree"), ">widgets</a>", "a.txt")
	if strings.Contains(tree, "someone/widgets") {
		t.Errorf("the breadcrumbs use the long name:\n%s", tree)
	}
}

// TestOriginHeaders: an empty Origin header first doesn't hide a
// foreign one after it.
func TestOriginHeaders(t *testing.T) {
	sc := newScene(t)
	sc.serve()
	req, err := http.NewRequest(http.MethodGet, sc.http.URL+sc.srv.u(""), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header["Origin"] = []string{"", "http://evil.example"}
	res, err := sc.http.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("an empty Origin, then a foreign one: %d", res.StatusCode)
	}
	if sc.srv.HTTPServer().ErrorLog == nil {
		t.Error("net/http's errors go to the default logger")
	}
}

func TestParentDir(t *testing.T) {
	for p, want := range map[string]string{"main.go": "", "a/main.go": "a", "v1./main.go": "v1.", "a/b./c": "a/b."} {
		if got := parentDir(p); got != want {
			t.Errorf("parentDir(%q) = %q, want %q", p, got, want)
		}
	}
}
