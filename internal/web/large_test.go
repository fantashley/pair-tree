package web

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/store"
)

// largeScene is a PairDB whose worktree holds big.md: lines lines,
// written by edits syncs of three agents, each changing a few adjacent
// lines and now and then adding one.
func largeScene(tb testing.TB, lines, edits int) (home, wt string) {
	tb.Helper()
	home = gittest.Setup(tb)
	repo := gittest.Init(tb)
	text := make([]string, lines)
	for i := range text {
		text[i] = fmt.Sprintf("Line %d of the design, with enough words to be a line of prose.\n", i)
	}
	repo.Write("big.md", strings.Join(text, ""), 0o644)
	repo.Commit("one")
	s, err := store.Open(home)
	if err != nil {
		tb.Fatal(err)
	}
	eng := engine.New(s)
	ctx := context.Background()
	c, err := eng.CreateWorktree(ctx, engine.CreateOptions{Repo: repo.Dir, FromWorkingCopy: true})
	if err != nil {
		tb.Fatal(err)
	}
	if _, err := eng.Mount(ctx, engine.MountOptions{Worktree: c.Worktree.ID, Dir: repo.Dir, Existing: true}); err != nil {
		tb.Fatal(err)
	}
	agents := []string{"claude-code", "codex", "pi"}
	for i := range edits {
		// One place changed, as most edits do; every tenth edit
		// changes a second place far from it.
		at := (i * 37) % (len(text) - 3)
		for k := range 3 {
			text[at+k] = fmt.Sprintf("Edit %d wrote this line, number %d of its three.\n", i, k)
		}
		if i%10 == 9 {
			text[(at+len(text)/2)%len(text)] = fmt.Sprintf("Edit %d wrote this line too, far from the others.\n", i)
		}
		if i%4 == 3 {
			at := (i * 13) % len(text)
			text = append(text[:at], append([]string{fmt.Sprintf("Edit %d added this line.\n", i)}, text[at:]...)...)
		}
		repo.Write("big.md", strings.Join(text, ""), 0o644)
		if _, err := eng.Sync(ctx, repo.Dir, engine.SyncOptions{Agent: agents[i%3]}); err != nil {
			tb.Fatal(err)
		}
	}
	return home, c.Worktree.ID
}

// serveHome starts the UI over a PairDB.
func serveHome(tb testing.TB, home string) (*Server, *httptest.Server) {
	tb.Helper()
	s, err := store.OpenReadOnly(home)
	if err != nil {
		tb.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(nil)
	token, err := NewToken()
	if err != nil {
		tb.Fatal(err)
	}
	srv, err := New(engine.New(s), ts.Listener.Addr(), token)
	if err != nil {
		tb.Fatal(err)
	}
	ts.Config.Handler = srv
	ts.Start()
	tb.Cleanup(ts.Close)
	return srv, ts
}

// fetch gets a page, following redirects, and returns its final URL
// and body.
func fetch(tb testing.TB, u string) (string, string) {
	tb.Helper()
	res, err := http.Get(u)
	if err != nil {
		tb.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		tb.Fatal(err)
	}
	if res.StatusCode != http.StatusOK {
		tb.Fatalf("%s: status %d: %s", u, res.StatusCode, body)
	}
	return res.Request.URL.String(), string(body)
}

// TestLargeFile: a long file with a long history is shown with every
// line credited to the edit that wrote it.
func TestLargeFile(t *testing.T) {
	home, wt := largeScene(t, 3000, 40)
	srv, _ := serveHome(t, home)
	_, body := fetch(t, srv.URL()+"w/"+wt+"/file?path="+url.QueryEscape("big.md"))
	for _, want := range []string{"3010 lines", "Edit 39 wrote this line, number 2 of its three.", "Edit 3 added this line.", "Line 2999 of the design"} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q in the page", want)
		}
	}
}

// TestKeptBlame: the blame of a state's file is made once and served
// again to the pages that need it, until its time is up or the index
// sees history replaced; never under an exclusive guard.
func TestKeptBlame(t *testing.T) {
	sc := newScene(t)
	sc.serve()
	var made atomic.Int64
	sc.srv.blamed = func() { made.Add(1) }
	now := time.Now()
	var clock atomic.Pointer[time.Time]
	clock.Store(&now)
	sc.srv.Now = func() time.Time { return *clock.Load() }
	wants := func(what string, n int64) {
		t.Helper()
		if got := made.Load(); got != n {
			t.Errorf("%s: %d blames made, want %d", what, got, n)
		}
	}
	head := sc.srv.u("w/"+sc.wt+"/file", "path", "greet.go")
	first := sc.page(head, "rewritten", prompt3[:10])
	wants("the first page", 1)
	if again := sc.page(head, "rewritten", prompt3[:10]); again != first {
		t.Errorf("the page from the kept blame differs:\n%s\n---\n%s", again, first)
	}
	wants("the same page again", 1)
	// Another path and another state are other blames.
	sc.page(sc.srv.u("w/"+sc.wt+"/file", "path", "main.go"), "println")
	wants("another path", 2)
	sc.page(sc.srv.u("w/"+sc.wt+"/file", "seq", "2", "path", "greet.go"), "hello")
	wants("another state", 3)
	// A comparison's diff credits the later state's lines from the
	// blame kept for it.
	v, err := sc.srv.hist.View(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	seq, _ := v.Head(sc.wt)
	sc.page(sc.srv.compareURL(v, sc.wt, 0, seq, "file", "greet.go"), "rewritten", prompt3[:10])
	wants("a comparison to the kept state", 3)

	// Under an exclusive guard the page is refused, kept blame or not.
	old := GuardWait
	GuardWait = 100 * time.Millisecond
	t.Cleanup(func() { GuardWait = old })
	gc, err := sc.eng.Store().LockGCExclusive(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status, body := sc.get(sc.srv.stateURL(v, "file", sc.wt, seq, "path", "greet.go")); status != http.StatusServiceUnavailable {
		t.Errorf("a kept file while gc holds the guard: %d\n%s", status, body)
	}
	if err := gc.Release(); err != nil {
		t.Fatal(err)
	}
	sc.page(head, "rewritten")
	wants("after the guard", 3)

	// Its time is up.
	later := now.Add(KeepBlameFor)
	clock.Store(&later)
	sc.page(head, "rewritten")
	wants("after its time", 4)
	sc.page(head, "rewritten")
	wants("kept again", 4)

	// History the index had read is gone (here a fork's worktree; a
	// pull's split replaces records the same way): nothing kept is
	// served.
	if _, err := sc.eng.DeleteThread(context.Background(), sc.fork.Thread.ID, true); err != nil {
		t.Fatal(err)
	}
	sc.page(head, "rewritten")
	wants("after history was replaced", 5)
	sc.page(head, "rewritten")
	wants("kept after that", 5)

	// More recorded changes nothing of an earlier state: its blame is
	// still served.
	sc.repo.Write("docs/notes.txt", "notes\nmore\n", 0o644)
	if _, err := sc.eng.Sync(context.Background(), sc.repo.Dir, engine.SyncOptions{Author: "Ashley"}); err != nil {
		t.Fatal(err)
	}
	sc.page(sc.srv.stateURL(v, "file", sc.wt, seq, "path", "greet.go"), "rewritten")
	wants("after an append", 5)

	// History that goes while a blame is being made: the blame may
	// have read it, so it isn't kept.
	fork, err := sc.eng.ForkThread(context.Background(), sc.thread, engine.ForkOptions{Name: "another"})
	if err != nil {
		t.Fatal(err)
	}
	sc.srv.blamed = func() {
		if made.Add(1) == 6 {
			if _, err := sc.eng.DeleteThread(context.Background(), fork.Thread.ID, true); err != nil {
				t.Error(err)
			}
		}
	}
	readme := sc.srv.u("w/"+sc.wt+"/file", "path", "README.md")
	sc.page(readme, "A small project.")
	wants("a blame made while a worktree went", 6)
	sc.page(readme, "A small project.")
	wants("which wasn't kept", 7)
	sc.page(readme, "A small project.")
	wants("and is, made again", 7)

	// A blame is kept only if the view made after it holds every log
	// the blame read, as far as it read it: a worktree made and
	// deleted while the blame ran is in neither view, and the count
	// never moves for it.
	before, err := sc.srv.hist.View(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	after, err := sc.srv.hist.View(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	now2, _ := after.Head(sc.wt)
	for _, c := range []struct {
		what string
		read map[string]int64
		want bool
	}{
		{"the logs the view holds", map[string]int64{sc.wt: now2}, true},
		{"an earlier end of a log", map[string]int64{sc.wt: now2 - 1}, true},
		{"a worktree the view doesn't hold", map[string]int64{sc.wt: now2, "wt_madeanddeleted": 1}, false},
		{"more of a log than the view read", map[string]int64{sc.wt: now2 + 1}, false},
	} {
		if got := keepable(before, after, &engine.BlameResult{Read: c.read}); got != c.want {
			t.Errorf("a blame that read %s: keepable %v", c.what, got)
		}
	}
	// What a real blame read is what the view holds.
	res, err := sc.srv.eng.BlameState(context.Background(), engine.StateRef{Worktree: sc.wt, Seq: now2}, "README.md", MaxBlameBytes)
	if err != nil || res.Read[sc.wt] != now2 || !keepable(before, after, res) {
		t.Errorf("a blame's logs: %v, %v", res.Read, err)
	}
}

// TestKeptLimits: the blames kept are bounded in number and in memory
// (text, and what each line's credit holds), the ones used longest ago
// dropped first, and the ones whose time is up dropped at any use.
func TestKeptLimits(t *testing.T) {
	oldN, oldB := KeepBlames, KeepBlameBytes
	KeepBlames, KeepBlameBytes = 3, 10*blameLineBytes
	t.Cleanup(func() { KeepBlames, KeepBlameBytes = oldN, oldB })
	// A blame of n empty lines counts n lines' credit.
	res := func(n int) *engine.BlameResult {
		return &engine.BlameResult{Lines: make([]engine.BlameLine, n)}
	}
	if got := blameSize(&engine.BlameResult{Lines: []engine.BlameLine{{Text: "abc"}, {Text: "de"}}, Warnings: []string{"w"}}); got != 2*blameLineBytes+6 {
		t.Errorf("a blame of two lines counts %d bytes", got)
	}
	key := func(p string) blameKey { return blameKey{wt: "wt_a", seq: 1, path: p} }
	now := time.Now()
	var k kept
	has := func(want string) {
		t.Helper()
		got, bytes := "", 0
		for _, p := range []string{"a", "b", "c", "d", "e"} {
			// Look without touching the order.
			for _, b := range k.blames {
				if b.key == key(p) {
					got += p
					bytes += b.size
				}
			}
		}
		if got != want || bytes != k.bytes {
			t.Errorf("kept %q, want %q (%d bytes counted, %d held)", got, want, k.bytes, bytes)
		}
	}
	for _, p := range []string{"a", "b", "c"} {
		k.put(key(p), res(1), 0, now)
	}
	has("abc")
	if k.get(key("a"), 0, now) == nil {
		t.Fatal("a isn't kept")
	}
	k.put(key("d"), res(1), 0, now)
	has("acd") // b was used longest ago
	k.put(key("e"), res(9), 0, now)
	has("de") // 1 + 9 lines fit, a third blame doesn't
	k.put(key("a"), res(11), 0, now)
	has("de") // too large to keep at all
	// A blame from before history was replaced isn't served, and is
	// dropped.
	if k.get(key("d"), 1, now) != nil {
		t.Error("a blame from other history was served")
	}
	has("e")
	// Time: one made later outlives the others, whichever is asked
	// for; and a clock gone back keeps nothing.
	k.put(key("a"), res(1), 0, now.Add(time.Minute))
	has("ae")
	if k.get(key("b"), 0, now.Add(KeepBlameFor)) != nil {
		t.Error("a blame never kept was served")
	}
	has("a")
	if k.get(key("a"), 0, now) != nil {
		t.Error("a blame from the future was served")
	}
	has("")
	k.put(key("c"), res(1), 0, now)
	k.put(key("d"), res(1), 0, now.Add(KeepBlameFor))
	has("d")
}

// BenchmarkLargeFile fetches the page of a file of 9,000 lines with a
// history of 600 edits, its blame made anew each time.
func BenchmarkLargeFile(b *testing.B) {
	home, wt := largeScene(b, 9000, 600)
	srv, _ := serveHome(b, home)
	old := KeepBlames
	KeepBlames = 0
	b.Cleanup(func() { KeepBlames = old })
	u, body := fetch(b, srv.URL()+"w/"+wt+"/file?path="+url.QueryEscape("big.md"))
	b.Logf("%d bytes", len(body))
	for b.Loop() {
		fetch(b, u)
	}
}

// BenchmarkLargeFileKept is the same page from the blame kept.
func BenchmarkLargeFileKept(b *testing.B) {
	home, wt := largeScene(b, 9000, 600)
	srv, _ := serveHome(b, home)
	u, _ := fetch(b, srv.URL()+"w/"+wt+"/file?path="+url.QueryEscape("big.md"))
	for b.Loop() {
		fetch(b, u)
	}
}
