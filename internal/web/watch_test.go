package web

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
)

var watchRE = regexp.MustCompile(`<div id="grown" class="grown" data-watch="([^"]+)" data-mark="([0-9a-f]{16})" hidden>`)

// watched returns the URL a page's script polls and the mark the page
// was made with ("" and "": the page watches nothing).
func watched(page string) (url, mark string) {
	m := watchRE.FindStringSubmatch(page)
	if m == nil {
		return "", ""
	}
	return strings.ReplaceAll(m[1], "&amp;", "&"), m[2]
}

// poll asks what a page's script asks.
func (sc *scene) poll(u string) string {
	sc.t.Helper()
	res := sc.do(http.MethodGet, u, nil)
	defer res.Body.Close()
	status, body := sc.get(u)
	if status != http.StatusOK || res.Header.Get("Content-Type") != "text/plain; charset=utf-8" || !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(body) {
		sc.t.Fatalf("GET %s: %d %q %q", u, status, res.Header.Get("Content-Type"), body)
	}
	return body
}

// TestWatch: pages that show history as it is now say what to poll and
// the mark they were made with; the poll answers that mark until one of
// their logs grows, then another, and the page made afterwards has the
// new one. Pages that name a state watch nothing. The poll takes no
// lock: it answers while gc holds PairDB and under a pull's journal.
// Nothing is written.
func TestWatch(t *testing.T) {
	sc := newOpenScene(t)
	sc.serve()
	before := snapshot(t, sc.home)
	w, err := sc.eng.Worktree(sc.wt)
	if err != nil {
		t.Fatal(err)
	}
	p1 := sc.promptSeq(prompt1)
	live := map[string]string{
		"thread":   sc.srv.u("t/" + sc.thread),
		"turn":     sc.srv.u(fmt.Sprintf("t/%s/turn/%d", sc.thread, p1)),
		"timeline": sc.srv.u("w/" + sc.wt + "/history"),
		"project":  sc.srv.u("p/" + w.Project),
	}
	polls, marks := map[string]string{}, map[string]string{}
	for name, u := range live {
		polls[name], marks[name] = watched(sc.page(u))
		if polls[name] == "" {
			t.Fatalf("the %s page watches nothing", name)
		}
		if got := sc.poll(polls[name]); got != marks[name] {
			t.Errorf("the %s page was made with mark %s; nothing changed, and the poll says %s", name, marks[name], got)
		}
	}
	// Pages that name a state, a list, a fragment: nothing to watch.
	for name, u := range map[string]string{
		"file":           sc.srv.u("w/"+sc.wt+"/file", "path", "main.go"),
		"tree":           sc.srv.u("w/" + sc.wt + "/tree"),
		"older timeline": sc.srv.u("w/"+sc.wt+"/history", "to", "2"),
		"threads":        sc.srv.u("threads"),
		"projects":       sc.srv.u(""),
		"turn fragment":  sc.srv.u(fmt.Sprintf("t/%s/turn/%d", sc.thread, p1), "fragment", "1"),
		"edit":           sc.srv.u("w/" + sc.wt + "/edit/3"),
		"missing thread": sc.srv.u("t/thread_000000000000"),
	} {
		if u2, _ := watched(sc.page2(u)); u2 != "" {
			t.Errorf("the %s page watches %s", name, u2)
		}
	}
	sameSnapshot(t, before, snapshot(t, sc.home))

	// A person's edit: the worktree's log grows, the thread's doesn't.
	sc.repo.Write("docs/notes.txt", "notes\nmore\n", 0o644)
	if _, err := sc.eng.Sync(context.Background(), sc.repo.Dir, engine.SyncOptions{Author: "Ashley"}); err != nil {
		t.Fatal(err)
	}
	for name := range live {
		if got := sc.poll(polls[name]); got == marks[name] {
			t.Errorf("the worktree grew, and the %s page's poll still says %s", name, got)
		}
	}
	for name, u := range live {
		_, marks[name] = watched(sc.page(u))
		if got := sc.poll(polls[name]); got != marks[name] {
			t.Errorf("the %s page made after the edit has mark %s, the poll %s", name, marks[name], got)
		}
	}
	// A commit of what was recorded: a commit record and no edit. The
	// turn's page links its edits' commits, so it notices too.
	sc.repo.Commit("two")
	if res, err := sc.eng.Sync(context.Background(), sc.repo.Dir, engine.SyncOptions{Author: "Ashley"}); err != nil || len(res.Commits) == 0 || len(res.Batches) > 0 && len(res.Batches[0].Edits) > 0 {
		t.Fatalf("the sync after a commit: %+v, %v", res, err)
	}
	for name, u := range live {
		if got := sc.poll(polls[name]); got == marks[name] {
			t.Errorf("a commit was recorded, and the %s page's poll still says %s", name, got)
		}
		_, marks[name] = watched(sc.page(u))
		if got := sc.poll(polls[name]); got != marks[name] {
			t.Errorf("the %s page made after the commit has mark %s, the poll %s", name, marks[name], got)
		}
	}
	// A message: the thread's log grows, the worktree's doesn't.
	sc.event(map[string]any{"event": "prompt", "turn": "p9", "text": "One more thing"})
	for name := range live {
		got := sc.poll(polls[name])
		if grew := name == "thread" || name == "turn"; grew == (got == marks[name]) {
			t.Errorf("after a prompt the %s page's poll says %s, its mark was %s", name, got, marks[name])
		}
	}
	_, mark := watched(sc.page(live["thread"], "One more thing"))
	if got := sc.poll(polls["thread"]); got != mark {
		t.Errorf("the thread page made after the prompt has mark %s, the poll %s", mark, got)
	}

	// No lock: gc holding the guard, and a pull's journal, don't stop
	// the poll, and it doesn't touch the journal.
	gc, err := sc.eng.Store().LockGCExclusive(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := sc.poll(polls["thread"]); got != mark {
		t.Errorf("under gc the poll says %s, want %s", got, mark)
	}
	if err := gc.Release(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sc.eng.Store().PullPendingPath(), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := sc.poll(polls["thread"]); got != mark {
		t.Errorf("under a pull's journal the poll says %s, want %s", got, mark)
	}
	if data, err := os.ReadFile(sc.eng.Store().PullPendingPath()); err != nil || string(data) != "{}" {
		t.Errorf("the journal after a poll: %q %v", data, err)
	}
}

// page2 fetches a page whatever its status, following redirects.
func (sc *scene) page2(u string) string {
	sc.t.Helper()
	for range 3 {
		res := sc.do(http.MethodGet, u, nil)
		if res.StatusCode == http.StatusFound {
			u = res.Header.Get("Location")
			res.Body.Close()
			continue
		}
		res.Body.Close()
		_, body := sc.get(u)
		return body
	}
	return ""
}

// TestMarkAccess: the poll's URL is checked like any other, names only
// IDs, and a wrong one is a plain 404.
func TestMarkAccess(t *testing.T) {
	sc := newScene(t)
	sc.serve()
	u, _ := watched(sc.page(sc.srv.u("t/" + sc.thread)))
	if !strings.Contains(u, "/"+sc.srv.token+"/mark?") {
		t.Fatalf("the poll's URL %q", u)
	}
	if res := sc.do(http.MethodGet, strings.Replace(u, sc.srv.token, "wrong", 1), nil); res.StatusCode != http.StatusNotFound {
		t.Errorf("without the token: %d", res.StatusCode)
	}
	if res := sc.do(http.MethodPost, u, nil); res.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", res.StatusCode)
	}
	w, err := sc.eng.Worktree(sc.wt)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		sc.srv.u("mark"),
		sc.srv.u("mark", "t", "../../etc/passwd"),
		sc.srv.u("mark", "t", sc.wt),
		sc.srv.u("mark", "w", sc.thread),
		sc.srv.u("mark", "p", sc.wt),
		sc.srv.u("mark", "t", sc.thread, "w", sc.wt),
		sc.srv.u("mark", "w", sc.wt, "p", w.Project),
		sc.srv.u("mark", "w", "wt_../../x"),
	} {
		if status, _ := sc.get(bad); status != http.StatusNotFound {
			t.Errorf("GET %s: %d", bad, status)
		}
	}
	// A thread, worktree or project that isn't here has no history: a
	// mark all the same, and nothing made (no path is built from a
	// worktree's or a project's name).
	before := snapshot(t, sc.home)
	sc.poll(sc.srv.u("mark", "t", "thread_000000000000"))
	sc.poll(sc.srv.u("mark", "w", "wt_000000000000"))
	sc.poll(sc.srv.u("mark", "p", "proj_000000000000"))
	sameSnapshot(t, before, snapshot(t, sc.home))
	// The poll's answer has the headers every response has.
	res := sc.do(http.MethodGet, u, nil)
	res.Body.Close()
	if res.Header.Get("Cache-Control") != "no-store" || res.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("the poll's headers: %v", res.Header)
	}
}

// TestWatchElsewhere: a thread's pages notice an edit its agent made
// as a guest in another project's checkout, which changes neither the
// thread's events nor a worktree it owns; and a project's page notices
// a worktree made since.
func TestWatchElsewhere(t *testing.T) {
	sc := newOpenScene(t)
	sc.serve()
	ctx := context.Background()
	other := gittest.Init(t)
	other.Write("lib.txt", "one\n", 0o644)
	other.Commit("one")
	c, err := sc.eng.CreateWorktree(ctx, engine.CreateOptions{Repo: other.Dir, FromWorkingCopy: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sc.eng.Mount(ctx, engine.MountOptions{Worktree: c.Worktree.ID, Dir: other.Dir, Existing: true}); err != nil {
		t.Fatal(err)
	}
	sc.event(map[string]any{"event": "prompt", "turn": "g1", "text": "Fix the library too"})
	turn := sc.promptSeq("Fix the library too")
	pages := map[string]string{
		"thread": sc.srv.u("t/" + sc.thread),
		"turn":   sc.srv.u(fmt.Sprintf("t/%s/turn/%d", sc.thread, turn)),
	}
	polls, marks := map[string]string{}, map[string]string{}
	for name, u := range pages {
		polls[name], marks[name] = watched(sc.page(u))
		if got := sc.poll(polls[name]); got != marks[name] {
			t.Fatalf("the %s page: mark %s, poll %s", name, marks[name], got)
		}
	}
	ownPoll, ownMark := watched(sc.page(sc.srv.u("w/" + sc.wt + "/history")))
	events := len(sc.events())
	path := other.Path("lib.txt")
	sc.event(map[string]any{"event": "tool.start", "turn": "g1", "call": "c-g1", "tool": "write", "paths": []string{path}, "scoped": true})
	other.Write("lib.txt", "one\ntwo\n", 0o644)
	sc.event(map[string]any{"event": "tool.end", "turn": "g1", "call": "c-g1", "tool": "write", "outcome": "completed", "paths": []string{path}, "scoped": true})
	if n := len(sc.events()); n != events {
		t.Fatalf("the guest tool recorded %d events", n-events)
	}
	if got := sc.poll(ownPoll); got != ownMark {
		t.Fatalf("the guest tool changed the thread's own worktree")
	}
	for name, u := range pages {
		if got := sc.poll(polls[name]); got == marks[name] {
			t.Errorf("after a guest edit the %s page's poll still says %s", name, got)
		}
		_, mark := watched(sc.page(u))
		if got := sc.poll(polls[name]); got != mark {
			t.Errorf("the %s page made after the guest edit: mark %s, poll %s", name, mark, got)
		}
	}
	if !strings.Contains(sc.page(pages["turn"]), "lib.txt") {
		t.Errorf("the turn's page doesn't show the guest edit")
	}

	// A project: a worktree made since, the others as they were.
	w, err := sc.eng.Worktree(sc.wt)
	if err != nil {
		t.Fatal(err)
	}
	project := sc.srv.u("p/" + w.Project)
	poll, mark := watched(sc.page(project))
	if got := sc.poll(poll); got != mark {
		t.Fatalf("the project page: mark %s, poll %s", mark, got)
	}
	if _, err := sc.eng.CreateWorktree(ctx, engine.CreateOptions{Repo: sc.repo.Dir, FromWorkingCopy: true}); err != nil {
		t.Fatal(err)
	}
	if got := sc.poll(poll); got == mark {
		t.Errorf("after a new worktree the project page's poll still says %s", got)
	}
	_, mark = watched(sc.page(project))
	if got := sc.poll(poll); got != mark {
		t.Errorf("the project page made after: mark %s, poll %s", mark, got)
	}
	if got := sc.poll(ownPoll); got != ownMark {
		t.Errorf("the new worktree changed another's mark")
	}
}

func (sc *scene) events() []engine.Event {
	sc.t.Helper()
	evs, err := sc.eng.Events(sc.thread)
	if err != nil {
		sc.t.Fatal(err)
	}
	return evs
}
