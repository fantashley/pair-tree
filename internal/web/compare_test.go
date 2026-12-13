package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/store"
)

// compared is a scene for the comparison pages: on top of the open
// scene (two turns, a person's edit, a fork, a third turn), the
// worktree gets a rename and a binary file by a person and a fourth
// turn, and the fork's worktree edits of its own: a new file by an
// agent, the README (which the fourth turn changed elsewhere) and
// greet.go (which the third turn changed on the same line).
type compared struct {
	*scene
	// forked is the fork's worktree, at is the record it was forked at,
	// and renamed the worktree's head before the person's rename.
	forked      string
	at, renamed int64
	project     string
	forkDir     string
}

func (c *compared) head(wt string) int64 {
	c.t.Helper()
	h, err := c.eng.PeekHead(wt)
	if err != nil {
		c.t.Fatal(err)
	}
	return h.Seq
}

func newCompared(t *testing.T) *compared {
	t.Helper()
	sc := newOpenScene(t)
	c := &compared{scene: sc, forked: sc.fork.Worktrees[0].Worktree, at: sc.fork.Worktrees[0].From.Seq}
	ctx := context.Background()
	w, err := sc.eng.Worktree(sc.wt)
	if err != nil {
		t.Fatal(err)
	}
	c.project = w.Project
	c.renamed = c.head(sc.wt)
	if err := os.Rename(filepath.Join(sc.repo.Dir, "docs/notes.txt"), filepath.Join(sc.repo.Dir, "docs/todo.txt")); err != nil {
		t.Fatal(err)
	}
	sc.repo.Write("logo.bin", "\x89PNG\x00\x00binary", 0o644)
	sc.sync("Ashley")
	sc.turn("p4", prompt4, "It says more.", map[string]string{
		"README.md": "# demo\n\nA small project.\n\nIt greets by name.\n",
	})
	sc.event(map[string]any{"event": "session.end", "reason": "quit"})

	m, err := sc.eng.Mount(ctx, engine.MountOptions{Worktree: c.forked, Dir: filepath.Join(t.TempDir(), "fork")})
	if err != nil {
		t.Fatal(err)
	}
	c.forkDir = m.Path
	for p, data := range map[string]string{
		"alt.txt":   "an alternative\nof two lines\n",
		"README.md": "# demo, forked\n\nA small project.\n",
		"greet.go":  "package main\n\nfunc greet() string {\n\treturn \"hi\"\n}\n",
	} {
		if err := os.WriteFile(filepath.Join(m.Path, p), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := sc.eng.Sync(ctx, m.Path, engine.SyncOptions{Agent: "codex"}); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *compared) diff(wt string, from, to int64, sub, path string) string {
	p := "w/" + wt + "/diff"
	if sub != "" {
		p += "/" + sub
	}
	return c.srv.u(p, "from", strconv.FormatInt(from, 10), "to", strconv.FormatInt(to, 10), "path", path)
}

func (c *compared) merge(dest, src, sub, path string) string {
	p := "w/" + dest + "/merge"
	if sub != "" {
		p += "/" + sub
	}
	return c.srv.u(p, "src", src, "path", path)
}

// follow fetches every page a page links to: each must render, or lead
// on to one that does.
func (c *compared) follow(page string) {
	c.t.Helper()
	for _, l := range links(page) {
		c.scene.page(l)
	}
}

// TestCompareStates: two states of a worktree are compared by their
// files, each diff with the turn behind its added lines; nothing is
// written.
func TestCompareStates(t *testing.T) {
	c := newCompared(t)
	sc := c.scene
	sc.serve()
	before := snapshot(t, sc.home)
	gitBefore := snapshot(t, filepath.Join(sc.repo.Dir, ".git"))
	head := c.head(sc.wt)

	// Everything recorded since the worktree was made. A URL without
	// `to` leads to the one that names the head and its batch.
	res := sc.do(http.MethodGet, sc.srv.u("w/"+sc.wt+"/diff"), nil)
	res.Body.Close()
	loc := res.Header.Get("Location")
	if res.StatusCode != http.StatusFound || !strings.Contains(loc, "to="+strconv.FormatInt(head, 10)) || !strings.Contains(loc, "tb=") || !strings.Contains(loc, "from=0") {
		t.Fatalf("a comparison without its states: %d, to %q", res.StatusCode, loc)
	}
	page := sc.page(loc, "Changes", "record 0", "as the worktree was made", fmt.Sprintf("record %d", head), "the latest",
		"greet.go", "main.go", "README.md", "logo.bin", "docs/todo.txt", "docs/notes.txt", `class="lazy"`, "Files changed")
	if n := strings.Count(page, `<details class="lazy"`); n != 6 {
		t.Errorf("%d files listed, want 6:\n%s", n, page)
	}
	// greet.go, added: its lines are the third turn's, the agent's.
	file := sc.page(c.diff(sc.wt, 0, head, "file", "greet.go")+"&fragment=1",
		"panic(&#34;rewritten&#34;)", `class="d-add k-agent"`, `class="who k-agent">pi<`, prompt3, "model-a",
		fmt.Sprintf("/t/%s/turn/%d", sc.thread, sc.promptSeq(prompt3)))
	if strings.Contains(file, "<!doctype") {
		t.Error("a fragment has the page around it")
	}
	// The first turn wrote lines 1 to 3 and 5; the third, line 4: three
	// runs, each named once.
	if n := strings.Count(file, `class="run-link"`); n != 3 {
		t.Errorf("%d runs named in greet.go's diff, want 3:\n%s", n, file)
	}
	// main.go, modified by the first turn: the added line is the
	// turn's, the line it replaced (an empty function's closing brace
	// stays) is from before recording began, and unchanged lines name
	// no one.
	file = sc.page(c.diff(sc.wt, 0, head, "file", "main.go"), "println(greet())", "Add a greeting function &lt;script&gt;", `class="d-ctx"`, "<!doctype html>", "The comparison")
	if strings.Contains(file, "<script>alert") {
		t.Error("a prompt's text was written unescaped")
	}
	if n := strings.Count(file, `class="run-link"`); n != 1 || strings.Contains(file, `class="d-del`) {
		t.Errorf("%d runs named in main.go's diff, want 1 (it removes nothing):\n%s", n, file)
	}
	// A person's lines, outside any turn.
	sc.page(c.diff(sc.wt, 0, head, "file", "docs/todo.txt"), "remember the tests", `class="d-add k-human"`, `class="who k-human">Ashley<`, "outside any turn")
	sc.page(c.diff(sc.wt, 0, head, "file", "logo.bin"), "A binary file")
	// A deleted file's lines are credited as the earlier state credits
	// them: here to the commit the worktree was recorded from.
	file = sc.page(c.diff(sc.wt, 0, head, "file", "docs/notes.txt"), "deleted", `class="d-del k-git"`, "Git commit")
	if n := strings.Count(file, `class="run-link"`); n != 1 {
		t.Errorf("%d runs named in the deleted file's diff, want 1:\n%s", n, file)
	}

	// From before the rename: the file is renamed, with nothing else.
	page = sc.page(c.diff(sc.wt, c.renamed, head, "", ""), "renamed", "docs/notes.txt", "docs/todo.txt", "README.md", "logo.bin")
	if strings.Contains(page, "greet.go") {
		t.Errorf("a file that didn't change between the two is listed:\n%s", page)
	}
	sc.page(c.diff(sc.wt, c.renamed, head, "file", "docs/todo.txt"), "Renamed with the same contents.")
	// Backwards: what going back would change.
	sc.page(c.diff(sc.wt, head, c.renamed, "", ""), "docs/notes.txt", "README.md")
	// The lines going back would remove are the fourth turn's.
	sc.page(c.diff(sc.wt, head, c.renamed, "file", "README.md"), `class="d-del k-agent"`, "It greets by name.", prompt4[:12])
	// A file renamed and changed between the two: its removed lines
	// are credited under the name it had.
	file = sc.page(c.diff(sc.wt, 1, head, "file", "docs/todo.txt"), "remember the tests")
	if strings.Contains(file, "can&#39;t be shown") {
		t.Errorf("a renamed file's diff:\n%s", file)
	}
	// A state against itself.
	sc.page(c.diff(sc.wt, head, head, "", ""), "The two states hold the same files.")

	// The fork against the state it was forked at: what it changed
	// since. The project's page links to it.
	proj := sc.page(sc.srv.u("p/"+c.project), "what it changed since", "preview merging it back")
	var since string
	for _, l := range links(proj) {
		if strings.Contains(l, "/w/"+c.forked+"/diff") {
			since = l
		}
	}
	if since == "" {
		t.Fatalf("the project's page has no link to the fork's changes:\n%s", proj)
	}
	page = sc.page(since, "alt.txt", "greet.go", "README.md", "forked from", fmt.Sprintf("%s at %d", sc.wt, c.at), "Preview merging it into "+sc.wt)
	if strings.Contains(page, "main.go") {
		t.Errorf("the fork's changes list a file its parent wrote before the fork:\n%s", page)
	}
	sc.page(c.diff(c.forked, 0, c.head(c.forked), "file", "alt.txt"), "an alternative", `class="who k-agent">codex<`)

	// Limits: a version over the size limit isn't diffed; a long list
	// is cut.
	oldBytes, oldFiles := MaxBlameBytes, MaxDiffFiles
	t.Cleanup(func() { MaxBlameBytes, MaxDiffFiles = oldBytes, oldFiles })
	MaxBlameBytes = 20
	file = sc.page(c.diff(sc.wt, 0, head, "file", "greet.go"), "too large to show as a diff")
	if strings.Contains(file, "rewritten") {
		t.Errorf("a file over the limit was diffed:\n%s", file)
	}
	MaxBlameBytes = oldBytes
	MaxDiffFiles = 2
	page = sc.page(c.diff(sc.wt, 0, head, "", ""), "and 4 more files")
	if n := strings.Count(page, `<details class="lazy"`); n != 2 {
		t.Errorf("%d files listed over the limit of 2", n)
	}
	MaxDiffFiles = oldFiles

	// What isn't there.
	for u, want := range map[string]int{
		c.diff("wt_nosuchworktree", 0, 1, "", ""):                  http.StatusNotFound,
		c.diff(sc.wt, 0, head+1, "", ""):                           http.StatusNotFound,
		c.diff(sc.wt, head+1, head, "", ""):                        http.StatusNotFound,
		sc.srv.u("w/"+sc.wt+"/diff", "from", "x", "to", "1"):       http.StatusNotFound,
		sc.srv.u("w/"+sc.wt+"/diff", "from", "-1", "to", "1"):      http.StatusNotFound,
		c.diff(sc.wt, 0, head, "file", "no/such.txt"):              http.StatusNotFound,
		c.diff(sc.wt, 0, head, "file", "main.go") + "&tb=b_nosuch": http.StatusGone,
		c.diff(sc.wt, 1, head, "", "") + "&fb=b_nosuch":            http.StatusGone,
		sc.srv.u("w/"+sc.wt+"/history", "pick", "1", "pb", "b_no"): http.StatusGone,
		sc.srv.u("w/"+sc.wt+"/history", "pick", "999"):             http.StatusNotFound,
	} {
		if status, body := sc.get(u); status != want {
			t.Errorf("GET %s: %d, want %d\n%s", u, status, want, body)
		}
	}

	// Choosing two states from the timeline: every entry offers to be
	// compared, and once one is chosen, the others complete the pair,
	// the earlier state first.
	hist := sc.page(sc.srv.u("w/"+sc.wt+"/history"), "compare with…")
	var pick string
	for _, l := range links(hist) {
		if strings.HasSuffix(l, "&pick=3") {
			pick = l
		}
	}
	if pick == "" {
		t.Fatalf("the timeline has no link to compare record 3 with another:\n%s", hist)
	}
	picking := sc.page(pick, "Comparing with the state after record 3", "compare with this", "Compare with the worktree as it was made", "Compare with the latest", "Stop comparing")
	var pairs int
	for _, l := range links(picking) {
		if !strings.Contains(l, "/diff?") {
			continue
		}
		pairs++
		sc.page(l, "Changes")
		u, err := url.Parse(l)
		if err != nil {
			t.Fatal(err)
		}
		from, to := u.Query().Get("from"), u.Query().Get("to")
		if (from == "3") == (to == "3") || u.Query().Get("fb") == "" && from != "0" || u.Query().Get("tb") == "" {
			t.Errorf("a comparison from the chosen state: %s", l)
		}
		if a, _ := strconv.Atoi(from); a > 3 {
			t.Errorf("the later state comes first: %s", l)
		}
	}
	if pairs < 4 {
		t.Errorf("only %d comparisons offered:\n%s", pairs, picking)
	}
	// A state's own bar offers it too.
	sc.page(sc.srv.u("w/"+sc.wt+"/tree"), "compare with…")

	// Every link of the comparison leads somewhere, and nothing of
	// that wrote to PairDB or to the repository.
	c.follow(sc.page(c.diff(sc.wt, 0, head, "", "")))
	c.follow(sc.page(c.diff(sc.wt, head, c.renamed, "", "")))
	c.follow(picking)
	sameSnapshot(t, before, snapshot(t, sc.home))
	sameSnapshot(t, gitBefore, snapshot(t, filepath.Join(sc.repo.Dir, ".git")))
}

// TestMergePreview: what merging a fork back would change, with its
// conflicts, as `worktree diff DEST --merge SRC` shows it; bounded, and
// writing nothing.
func TestMergePreview(t *testing.T) {
	c := newCompared(t)
	sc := c.scene
	other := sc.second()
	sc.serve()
	before := snapshot(t, sc.home)
	gitBefore := snapshot(t, filepath.Join(sc.repo.Dir, ".git"))
	ctx := context.Background()

	// What the command shows.
	want, err := sc.eng.DiffWorktree(ctx, sc.wt, engine.DiffOptions{Merge: c.forked})
	if err != nil {
		t.Fatal(err)
	}
	if len(want.Conflicts) != 1 || want.Conflicts[0].Path != "greet.go" || len(want.Files) != 3 {
		t.Fatalf("the scene's merge: %+v", want)
	}

	proj := sc.page(sc.srv.u("p/"+c.project), "preview merging it back")
	var back string
	for _, l := range links(proj) {
		if strings.Contains(l, "/w/"+sc.wt+"/merge?") {
			back = l
		}
	}
	if back == "" || !strings.Contains(back, "sb=") || !strings.Contains(back, "b=") {
		t.Fatalf("the project's page has no pinned link to the merge preview:\n%s", proj)
	}
	page := sc.page(back, "Merge preview", "into "+`<a href=`, c.forked, "merge base", fmt.Sprintf("%s at %d", sc.wt, c.at),
		"Conflicts the merge would make", "greet.go", "text conflict", "alt.txt", "README.md", `class="badge warn">conflict<`,
		"Nothing is merged or stored here", "Preview the merge the other way")
	if n := strings.Count(page, `<details class="lazy"`); n != len(want.Files) {
		t.Errorf("%d files listed, the command shows %d:\n%s", n, len(want.Files), page)
	}
	for _, bad := range []string{"main.go", "logo.bin", "docs/todo.txt"} {
		if strings.Contains(page, bad) {
			t.Errorf("the preview lists %s, which the merge wouldn't change", bad)
		}
	}
	// Without the states, the URL leads to the one naming the heads.
	res := sc.do(http.MethodGet, c.merge(sc.wt, c.forked, "", ""), nil)
	res.Body.Close()
	if loc := res.Header.Get("Location"); res.StatusCode != http.StatusFound || !strings.Contains(loc, "sseq=") || !strings.Contains(loc, "sb=") {
		t.Errorf("a preview without its states: %d, to %q", res.StatusCode, loc)
	}
	// A file the merge takes whole from the fork: its lines are
	// credited as the fork's state credits them.
	sc.page(c.merge(sc.wt, c.forked, "file", "alt.txt"), "an alternative", `class="d-add k-agent"`, `class="who k-agent">codex<`, "The merge preview")
	// One both sides changed, merged: the line the merge takes from
	// the fork is the fork's agent's, the line it replaces is credited
	// as the destination credits it, and the destination's own change
	// (the last line) isn't part of the diff.
	file := sc.page(strings.Replace(back, "/merge?", "/merge/file?", 1)+"&path=README.md&fragment=1", "# demo, forked", `class="d-ctx"`, "merged from both sides",
		`class="d-add k-agent"`, `class="who k-agent">codex<`, `class="d-del k-git"`)
	if n := strings.Count(file, `class="run-link"`); n != 2 || strings.Contains(file, "<!doctype") {
		t.Errorf("a merged file's diff names %d runs, want 2:\n%s", n, file)
	}
	// The conflict, in its disk form: the fork's side is the fork's
	// agent's, the markers nobody's.
	file = sc.page(c.merge(sc.wt, c.forked, "file", "greet.go"), "&lt;&lt;&lt;&lt;&lt;&lt;&lt; ", "&gt;&gt;&gt;&gt;&gt;&gt;&gt; ", "return &#34;hi&#34;", "rewritten",
		`class="d-add k-agent"`, `class="who k-agent">codex<`, "merged from both sides")
	for _, l := range strings.Split(file, "\n") {
		if (strings.Contains(l, "&lt;&lt;&lt;&lt;&lt;&lt;&lt; ") || strings.Contains(l, "&gt;&gt;&gt;&gt;&gt;&gt;&gt; ") || strings.Contains(l, ">=======<")) && !strings.Contains(l, `<tr class="d-add">`) {
			t.Errorf("a conflict marker is credited: %s", l)
		}
	}

	// The other way round, and a state the destination already holds.
	sc.page(c.merge(c.forked, sc.wt, "", ""), "Merge preview", "logo.bin", "docs/todo.txt", "greet.go", "text conflict")
	sc.page(sc.srv.u("w/"+c.forked+"/merge", "src", sc.wt, "sseq", strconv.FormatInt(c.at, 10), "seq", strconv.FormatInt(c.head(c.forked), 10)), "Nothing to merge")

	// Scope: the source is another worktree of the same project.
	for u, wantStatus := range map[string]int{
		c.merge(sc.wt, other.ID, "", ""):                         http.StatusNotFound,
		c.merge(sc.wt, sc.wt, "", ""):                            http.StatusNotFound,
		c.merge(sc.wt, "wt_nosuchworktree", "", ""):              http.StatusNotFound,
		c.merge("wt_nosuchworktree", c.forked, "", ""):           http.StatusNotFound,
		c.merge(sc.wt, c.forked, "", "") + "&seq=999":            http.StatusNotFound,
		c.merge(sc.wt, c.forked, "", "") + "&sseq=1&sb=b_nosuch": http.StatusGone,
		c.merge(sc.wt, c.forked, "", "") + "&seq=1&b=b_nosuch":   http.StatusGone,
		c.merge(sc.wt, c.forked, "file", "main.go"):              http.StatusFound,
		back + "&path=x": http.StatusOK,
		strings.Replace(back, "/merge?", "/merge/file?", 1) + "&path=main.go":      http.StatusNotFound,
		strings.Replace(back, "/merge?", "/merge/file?", 1) + "&path=..%2Fx":       http.StatusNotFound,
		strings.Replace(back, "/merge?", "/merge/file?", 1) + "&path=README.md":    http.StatusOK,
		strings.Replace(back, "/merge?", "/merge/elsewhere?", 1) + "&path=main.go": http.StatusNotFound,
	} {
		if status, body := sc.get(u); status != wantStatus {
			t.Errorf("GET %s: %d, want %d\n%s", u, status, wantStatus, body)
		}
	}

	// Limits: it merges only so many files by their contents, and
	// reads no version over the size limit.
	oldMerges, oldBytes := MaxMerges, MaxBlameBytes
	t.Cleanup(func() { MaxMerges, MaxBlameBytes = oldMerges, oldBytes })
	MaxMerges = 1
	page = sc.page(back, "too large to preview here", "pair-tree worktree diff "+sc.wt+" --merge "+c.forked)
	if strings.Contains(page, `class="lazy"`) {
		t.Errorf("a preview over the limit lists files:\n%s", page)
	}
	MaxMerges = oldMerges
	MaxBlameBytes = 20
	sc.page(back, "too large to preview here")
	MaxBlameBytes = oldBytes

	c.follow(sc.page(back))
	c.follow(sc.page(c.merge(c.forked, sc.wt, "", "")))
	sameSnapshot(t, before, snapshot(t, sc.home))
	sameSnapshot(t, gitBefore, snapshot(t, filepath.Join(sc.repo.Dir, ".git")))

	// Merged for real, the conflict is the worktree's own: a later
	// state of the fork can't be previewed until it is resolved, as the
	// merge would refuse; and the worktree's changes list the conflict.
	if _, err := sc.eng.MergeWorktrees(ctx, c.forked, sc.wt, engine.MergeOptions{Author: "Ashley"}); err != nil {
		t.Fatal(err)
	}
	if page = sc.page(c.merge(sc.wt, c.forked, "", ""), "Nothing to merge"); strings.Contains(page, "Conflicts the merge would make") {
		t.Errorf("a merge with nothing to merge lists the worktree's own conflicts as its:\n%s", page)
	}
	if err := os.WriteFile(filepath.Join(c.forkDir, "alt.txt"), []byte("an alternative\nof three lines\nnow\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.eng.Sync(ctx, c.forkDir, engine.SyncOptions{Author: "Bob"}); err != nil {
		t.Fatal(err)
	}
	page = sc.page(c.merge(sc.wt, c.forked, "", ""), "A merge would refuse", "unresolved conflicts", "greet.go")
	if strings.Contains(page, `class="lazy"`) {
		t.Errorf("a refused preview lists files:\n%s", page)
	}
	sc.page(c.diff(sc.wt, 0, c.head(sc.wt), "", ""), "Unresolved conflicts in the later state", "text conflict")
}

// TestCompareBusy: the comparison pages wait for the blob guard only so
// long, and pass the checks every page passes.
func TestCompareBusy(t *testing.T) {
	c := newCompared(t)
	sc := c.scene
	sc.serve()
	head := c.head(sc.wt)
	urls := []string{
		c.diff(sc.wt, 0, head, "", ""),
		c.diff(sc.wt, 0, head, "file", "greet.go"),
		c.merge(sc.wt, c.forked, "", "") + "&seq=" + strconv.FormatInt(head, 10) + "&sseq=" + strconv.FormatInt(c.head(c.forked), 10),
		c.merge(sc.wt, c.forked, "file", "alt.txt") + "&seq=" + strconv.FormatInt(head, 10) + "&sseq=" + strconv.FormatInt(c.head(c.forked), 10),
	}
	for _, u := range urls {
		_, rest, _ := strings.Cut(u, sc.srv.token)
		if status, _ := sc.get(rest); status != http.StatusNotFound {
			t.Errorf("GET %s without the token: %d", rest, status)
		}
		if status, _ := sc.get("/" + strings.Repeat("x", 43) + rest); status != http.StatusNotFound {
			t.Errorf("GET %s with a wrong token: %d", rest, status)
		}
		res := sc.do(http.MethodGet, u, map[string]string{"Host": "evil.example"})
		res.Body.Close()
		if res.StatusCode != http.StatusMisdirectedRequest {
			t.Errorf("GET %s for another Host: %d", rest, res.StatusCode)
		}
		res = sc.do(http.MethodGet, u, map[string]string{"Origin": "http://evil.example"})
		res.Body.Close()
		if res.StatusCode != http.StatusForbidden {
			t.Errorf("GET %s from another origin: %d", rest, res.StatusCode)
		}
		res = sc.do(http.MethodPost, u, nil)
		res.Body.Close()
		if res.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: %d", rest, res.StatusCode)
		}
		body := sc.page(u)
		for _, bad := range []string{"<style", " style=", "onclick=", "javascript:", "http://", "https://"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s holds %q", rest, bad)
			}
		}
	}

	old := GuardWait
	GuardWait = 100 * time.Millisecond
	t.Cleanup(func() { GuardWait = old })
	gc, err := sc.eng.Store().LockGCExclusive(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range urls {
		start := time.Now()
		res := sc.do(http.MethodGet, u, nil)
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), "PairDB is busy") || res.Header.Get("Retry-After") == "" {
			t.Errorf("%s while gc holds the guard: %d\n%s", u, res.StatusCode, body)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%s waited %v", u, d)
		}
	}
	// The timeline, choosing a state, reads the index only.
	sc.page(sc.srv.u("w/"+sc.wt+"/history", "pick", "2"), "Comparing with the state after record 2")
	if err := gc.Release(); err != nil {
		t.Fatal(err)
	}
	for _, u := range urls {
		sc.page(u)
	}
}

// TestCompareConflictLinks: a conflict's path in the later state may
// be a file, or nothing (one side deleted it): the comparison links
// only to what the state has.
func TestCompareConflictLinks(t *testing.T) {
	c := newCompared(t)
	sc := c.scene
	ctx := context.Background()
	// The worktree deletes a file the fork changed, then merges it.
	if err := os.Remove(filepath.Join(sc.repo.Dir, "greet.go")); err != nil {
		t.Fatal(err)
	}
	sc.sync("Ashley")
	res, err := sc.eng.MergeWorktrees(ctx, c.forked, sc.wt, engine.MergeOptions{Author: "Ashley"})
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, cf := range res.Conflicts {
		kinds = append(kinds, cf.Path+":"+cf.Kind)
	}
	if len(kinds) != 1 || kinds[0] != "greet.go:"+engine.ConflictModifyDelete {
		t.Fatalf("the merge's conflicts: %v", kinds)
	}
	sc.serve()
	page := sc.page(c.diff(sc.wt, 0, c.head(sc.wt), "", ""), "Unresolved conflicts in the later state", "modify-delete conflict")
	c.follow(page)
	c.follow(sc.page(c.merge(sc.wt, c.forked, "", ""), "Nothing to merge"))
}

// TestCompareCreditLimit: the diff of two small versions is shown even
// when a version between them is too large to read for the blame; it
// then says who wrote the lines can't be shown.
func TestCompareCreditLimit(t *testing.T) {
	c := newCompared(t)
	sc := c.scene
	from := c.head(sc.wt)
	sc.repo.Write("main.go", strings.Repeat("// a long line of a large version\n", 4096), 0o644)
	sc.sync("Ashley")
	sc.repo.Write("main.go", "package main\n\nfunc main() { greet() }\n", 0o644)
	sc.sync("Ashley")
	sc.serve()
	old := MaxBlameBytes
	t.Cleanup(func() { MaxBlameBytes = old })
	MaxBlameBytes = 4096
	// The removed lines are the earlier state's, whose history is all
	// small: they are credited.
	page := sc.page(c.diff(sc.wt, from, c.head(sc.wt), "file", "main.go"), "greet()", "Who wrote the added lines can", `class="d-add"`, `class="d-del k-agent"`)
	if strings.Contains(page, `class="d-add k-`) {
		t.Errorf("lines are credited through a version over the limit:\n%s", page)
	}
	// Backwards, it is the removed lines that can't be.
	page = sc.page(c.diff(sc.wt, c.head(sc.wt), from, "file", "main.go"), "greet()", "Who wrote the removed lines can", `class="d-del"`, `class="d-add k-agent"`)
	if strings.Contains(page, `class="d-del k-`) || strings.Contains(page, "the added lines can") {
		t.Errorf("removed lines are credited through a version over the limit:\n%s", page)
	}
	// The file's own page falls back the same way.
	sc.page(sc.srv.u("w/"+sc.wt+"/file", "path", "main.go"), "greet()", "can&#39;t be shown here")
}

// TestFileGone: the page of a file the state no longer has says what
// became of it (deleted, or renamed away), and leads to the edit, to
// the file as it last was and, from a file page's "go to the latest",
// to the comparison with the state the reader came from.
func TestFileGone(t *testing.T) {
	c := newCompared(t)
	sc := c.scene
	if err := os.Remove(filepath.Join(sc.repo.Dir, "logo.bin")); err != nil {
		t.Fatal(err)
	}
	sc.sync("Ashley")
	sc.serve()
	head := c.head(sc.wt)
	// docs/notes.txt was renamed after record c.renamed. Its page
	// there links to the latest, saying where it comes from.
	old := sc.page(sc.srv.u("w/"+sc.wt+"/file", "seq", strconv.FormatInt(c.renamed, 10), "path", "docs/notes.txt"), "remember the tests", "go to the latest")
	var latest string
	for _, l := range links(old) {
		if strings.Contains(l, "was=") {
			latest = l
		}
	}
	if latest == "" || !strings.Contains(latest, "wb=") || strings.Contains(latest, "seq=") {
		t.Fatalf("the file page's link to the latest: %q in\n%s", latest, old)
	}
	res := sc.do(http.MethodGet, latest, nil)
	res.Body.Close()
	loc := res.Header.Get("Location")
	if res.StatusCode != http.StatusFound || !strings.Contains(loc, "seq="+strconv.FormatInt(head, 10)) || !strings.Contains(loc, "was="+strconv.FormatInt(c.renamed, 10)) || !strings.Contains(loc, "wb=") {
		t.Fatalf("the latest of a file: %d, to %q", res.StatusCode, loc)
	}
	status, gone := sc.get(loc)
	if status != http.StatusNotFound {
		t.Fatalf("a renamed file's old name at the head: %d\n%s", status, gone)
	}
	for _, want := range []string{"has no file docs/notes.txt at record " + strconv.FormatInt(head, 10), "It was renamed to docs/todo.txt at record",
		"The edit that renamed it", "docs/todo.txt after the rename", "The file as it last was, at record " + strconv.FormatInt(c.renamed, 10),
		fmt.Sprintf("What changed between record %d and record %d", c.renamed, head), "files at record"} {
		if !strings.Contains(gone, want) {
			t.Errorf("no %q in\n%s", want, gone)
		}
	}
	// Every link leads somewhere: the comparison lists the rename.
	c.follow(gone)
	for _, l := range links(gone) {
		if strings.Contains(l, "/diff?") {
			sc.page(l, "renamed", "docs/todo.txt", fmt.Sprintf("record %d", c.renamed))
		}
		if strings.Contains(l, "/file?") && strings.Contains(l, "notes.txt") {
			sc.page(l, "remember the tests")
		}
	}
	// A deleted file, asked for without saying where from: no
	// comparison is offered.
	status, gone = sc.get(sc.srv.u("w/"+sc.wt+"/file", "seq", strconv.FormatInt(head, 10), "path", "logo.bin"))
	if status != http.StatusNotFound || !strings.Contains(gone, fmt.Sprintf("It was deleted at record %d.", head)) || !strings.Contains(gone, "The edit that deleted it") ||
		!strings.Contains(gone, fmt.Sprintf("The file as it last was, at record %d", head-1)) || strings.Contains(gone, "What changed between") {
		t.Errorf("a deleted file at the head: %d\n%s", status, gone)
	}
	c.follow(gone)
	// A state from other history (its batch isn't the record's), one
	// past the head, or this very state: no comparison either.
	for _, extra := range []string{"&was=1&wb=b_nosuch", "&was=9999", "&was=" + strconv.FormatInt(head, 10), "&was=x"} {
		status, gone = sc.get(sc.srv.u("w/"+sc.wt+"/file", "seq", strconv.FormatInt(head, 10), "path", "logo.bin") + extra)
		if status != http.StatusNotFound || strings.Contains(gone, "What changed between") || !strings.Contains(gone, "It was deleted") {
			t.Errorf("with %s: %d\n%s", extra, status, gone)
		}
	}
	// A path the worktree never had says only that.
	status, gone = sc.get(sc.srv.u("w/"+sc.wt+"/file", "seq", strconv.FormatInt(head, 10), "path", "never/was.txt"))
	if status != http.StatusNotFound || !strings.Contains(gone, "has no file never/was.txt") || strings.Contains(gone, "It was") {
		t.Errorf("a path never there: %d\n%s", status, gone)
	}
	// A folder's "go to the latest" is as it was.
	tree := sc.page(sc.srv.u("w/"+sc.wt+"/tree", "seq", "1"), "go to the latest")
	for _, l := range links(tree) {
		if strings.Contains(l, "was=") {
			t.Errorf("a folder's page links with was: %s", l)
		}
	}
}

// TestMergeCreditExact: a both-sides merged file's added lines are
// credited by exact lines (a last line without a newline isn't the
// line with one), a line that reads as a conflict's marker names no
// one whoever wrote it, a file whose contents are the source's is the
// source's even under the destination's mode, and a file a resolved
// conflict above it took away is found by looking at the states.
func TestMergeCreditExact(t *testing.T) {
	sc := &scene{t: t, home: gittest.Setup(t)}
	sc.repo = gittest.Init(t)
	sc.repo.Write("sep.txt", "Title\n=======\n\nbody one\n", 0o644)
	sc.repo.Write("nonl.txt", "one\ntwo\n", 0o644)
	sc.repo.Write("mode.txt", "plain one\n", 0o644)
	sc.repo.Write("dir/file", "inside\n", 0o644)
	sc.repo.Commit("one")
	s, err := store.Open(sc.home)
	if err != nil {
		t.Fatal(err)
	}
	sc.eng = engine.New(s)
	ctx := context.Background()
	c, err := sc.eng.CreateWorktree(ctx, engine.CreateOptions{Repo: sc.repo.Dir, FromWorkingCopy: true})
	if err != nil {
		t.Fatal(err)
	}
	sc.wt = c.Worktree.ID
	if _, err := sc.eng.Mount(ctx, engine.MountOptions{Worktree: sc.wt, Dir: sc.repo.Dir, Existing: true}); err != nil {
		t.Fatal(err)
	}
	th, err := sc.eng.CreateThread(ctx, engine.ThreadOptions{Title: "exact", Prompt: "Go on.", Author: "Ashley", Worktree: sc.wt})
	if err != nil {
		t.Fatal(err)
	}
	fork, err := sc.eng.ForkThread(ctx, th.Thread.ID, engine.ForkOptions{Name: "another way"})
	if err != nil {
		t.Fatal(err)
	}
	src := fork.Worktrees[0].Worktree
	m, err := sc.eng.Mount(ctx, engine.MountOptions{Worktree: src, Dir: filepath.Join(t.TempDir(), "fork")})
	if err != nil {
		t.Fatal(err)
	}
	// The destination's changes.
	sc.repo.Write("sep.txt", "Title\n=======\n\nbody dest\n", 0o644)
	sc.repo.Write("nonl.txt", "one\nDEST\n", 0o644)
	if err := os.Chmod(sc.repo.Path("mode.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	sc.repo.Write("dir/file", "inside, changed\n", 0o644)
	sc.sync("Ashley")
	// The source's.
	if err := os.RemoveAll(filepath.Join(m.Path, "dir")); err != nil {
		t.Fatal(err)
	}
	for p, data := range map[string]string{
		"sep.txt":  "Title\n=======\n\nSub\n=======\nbody src\n",
		"nonl.txt": "one\nsource",
		"mode.txt": "plain two\n",
		"dir":      "a file now\n",
	} {
		if err := os.WriteFile(filepath.Join(m.Path, p), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := sc.eng.Sync(ctx, m.Path, engine.SyncOptions{Agent: "codex"}); err != nil {
		t.Fatal(err)
	}
	sc.serve()
	merge := func(p string) string {
		return sc.srv.u("w/"+sc.wt+"/merge/file", "src", src, "path", p, "fragment", "1")
	}
	// row is the table row of the diff's line with the text.
	row := func(page, text string) string {
		t.Helper()
		var found string
		for _, tr := range strings.Split(page, "<tr ")[1:] {
			if strings.Contains(tr, ">"+text+"<") {
				if found != "" {
					t.Fatalf("two rows read %q", text)
				}
				found = tr
			}
		}
		if found == "" {
			t.Fatalf("no row reads %q in\n%s", text, page)
		}
		return found
	}
	// The source's own "=======" isn't told from the conflict's: none
	// is named, and the source's other lines are.
	page := sc.page(merge("sep.txt"), "merged from both sides", "reads as a conflict", "body src")
	for _, tr := range strings.Split(page, "<tr ")[1:] {
		marker := strings.Contains(tr, ">=======<") || strings.Contains(tr, "&lt;&lt;&lt;&lt;&lt;&lt;&lt; ") || strings.Contains(tr, "&gt;&gt;&gt;&gt;&gt;&gt;&gt; ")
		if marker && strings.Contains(tr, `class="d-add k-`) {
			t.Errorf("a line that reads as a marker is named: %s", tr)
		}
	}
	for _, text := range []string{"Sub", "body src"} {
		if tr := row(page, text); !strings.HasPrefix(tr, `class="d-add k-agent"`) {
			t.Errorf("the source's line %q: %s", text, tr)
		}
	}
	if tr := row(page, "body dest"); !strings.HasPrefix(tr, `class="d-ctx"`) {
		t.Errorf("the destination's line: %s", tr)
	}
	// The source's last line has no newline; the merged file's has
	// one: not the same line, as blame would say after the merge.
	page = sc.page(merge("nonl.txt"), "merged from both sides")
	if tr := row(page, "source"); !strings.HasPrefix(tr, `class="d-add"`) {
		t.Errorf("the source's last line, given a newline by the merge: %s", tr)
	}
	// The source's contents under the destination's mode: the
	// source's file, credited as its state credits it.
	page = sc.page(merge("mode.txt"), "plain two")
	if tr := row(page, "plain two"); !strings.HasPrefix(tr, `class="d-add k-agent"`) || strings.Contains(page, "merged from both sides") {
		t.Errorf("a file with the source's contents: %s", page)
	}

	// Merged for real, the type conflict at dir still shows dir/file
	// (the destination's side); resolved to the source's, it doesn't.
	// No record of dir/file itself says so: the page finds the record
	// by the states.
	if _, err := sc.eng.MergeWorktrees(ctx, src, sc.wt, engine.MergeOptions{Author: "Ashley"}); err != nil && !errors.Is(err, engine.ErrMergeConflicted) {
		t.Fatal(err)
	}
	head := func() int64 {
		h, err := sc.eng.Head(sc.wt)
		if err != nil {
			t.Fatal(err)
		}
		return h.Seq
	}
	conflicted := head()
	sc.page(sc.srv.u("w/"+sc.wt+"/file", "seq", strconv.FormatInt(conflicted, 10), "path", "dir/file"), "inside, changed")
	if _, err := sc.eng.Resolve(ctx, sc.repo.Dir, map[string]string{"dir": engine.ResolveTheirs}, engine.SyncOptions{Author: "Ashley"}); err != nil {
		t.Fatal(err)
	}
	resolved := head()
	if resolved != conflicted+1 {
		t.Fatalf("the resolution is records %d to %d", conflicted+1, resolved)
	}
	status, gone := sc.get(sc.srv.u("w/"+sc.wt+"/file", "seq", strconv.FormatInt(resolved, 10), "path", "dir/file"))
	want := fmt.Sprintf("It was last there at record %d: record %d, an edit of dir, took it away.", conflicted, resolved)
	if status != http.StatusNotFound || !strings.Contains(gone, want) || !strings.Contains(gone, fmt.Sprintf("The file as it last was, at record %d", conflicted)) {
		t.Fatalf("a file a resolved conflict took away: %d, want %q in\n%s", status, want, gone)
	}
	for _, l := range links(gone) {
		if strings.Contains(l, "/file?") {
			sc.page(l, "inside, changed")
		} else {
			sc.page(l)
		}
	}
	// A file that came and went many times: the last record that
	// took it away is the one named. A path below it was never a
	// file: every one of those records bears on it, none of their
	// states shows it, and the page says no more.
	sc.repo.Write("flip.txt", "x\n", 0o644)
	sc.sync("Ashley")
	for range 17 {
		if err := os.Remove(sc.repo.Path("flip.txt")); err != nil {
			t.Fatal(err)
		}
		sc.sync("Ashley")
		sc.repo.Write("flip.txt", "x\n", 0o644)
		sc.sync("Ashley")
	}
	if err := os.Remove(sc.repo.Path("flip.txt")); err != nil {
		t.Fatal(err)
	}
	sc.sync("Ashley")
	status, gone = sc.get(sc.srv.u("w/"+sc.wt+"/file", "path", "flip.txt", "seq", strconv.FormatInt(head(), 10)))
	if status != http.StatusNotFound || !strings.Contains(gone, fmt.Sprintf("It was deleted at record %d.", head())) {
		t.Errorf("a file deleted last: %d\n%s", status, gone)
	}
	status, gone = sc.get(sc.srv.u("w/"+sc.wt+"/file", "path", "flip.txt/below", "seq", strconv.FormatInt(head(), 10)))
	if status != http.StatusNotFound || !strings.Contains(gone, "has no file flip.txt/below") || strings.Contains(gone, "It was") {
		t.Errorf("a path never there, below one often changed: %d\n%s", status, gone)
	}
	// A file deleted long ago, with many records bearing on its path
	// since (a file at its folder's path, coming and going): the
	// delete is still the record named, however many there were.
	sc.repo.Write("anc/f", "x\n", 0o644)
	sc.sync("Ashley")
	if err := os.RemoveAll(sc.repo.Path("anc")); err != nil {
		t.Fatal(err)
	}
	sc.sync("Ashley")
	deleted := head()
	for range 40 {
		sc.repo.Write("anc", "a file\n", 0o644)
		sc.sync("Ashley")
		if err := os.Remove(sc.repo.Path("anc")); err != nil {
			t.Fatal(err)
		}
		sc.sync("Ashley")
	}
	status, gone = sc.get(sc.srv.u("w/"+sc.wt+"/file", "path", "anc/f", "seq", strconv.FormatInt(head(), 10)))
	if status != http.StatusNotFound || !strings.Contains(gone, fmt.Sprintf("It was deleted at record %d.", deleted)) {
		t.Errorf("a file deleted many bearing records ago: %d\n%s", status, gone)
	}
}
