package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
)

// TestSessionList checks session list's table (short IDs, folders,
// titles), the sessions it shows by default and with --all and --here,
// its JSON, session release by prefix, and thread list's folders and
// untitled threads.
func TestSessionList(t *testing.T) {
	gittest.Setup(t)
	r1, r2 := repo(t), repo(t)
	d1, _ := filepath.EvalSymlinks(r1.Dir)
	d2, _ := filepath.EvalSymlinks(r2.Dir)
	// Both repositories are in the home folder, abbreviated as ~.
	t.Setenv("HOME", filepath.Dir(d1))
	if filepath.Dir(d2) != filepath.Dir(d1) {
		t.Fatalf("repositories in %s and %s", d1, d2)
	}
	tilde1 := "~/" + filepath.Base(d1)
	tilde2 := "~/" + filepath.Base(d2)
	mustRun(t, "adopt", d1)
	mustRun(t, "adopt", d2)

	hook := func(event, id, dir string, pid int, more ...any) {
		t.Helper()
		t.Setenv("PAIRTREE_AGENT_PID", strconv.Itoa(pid))
		in := map[string]any{"hook_event_name": event, "session_id": id, "cwd": dir}
		for i := 0; i+1 < len(more); i += 2 {
			in[more[i].(string)] = more[i+1]
		}
		hookIn(t, in)
	}
	me, parent := os.Getpid(), os.Getppid()
	hook("SessionStart", "aaaaaaaa-1111", d1, me, "source", "startup")
	// Another process's session in the same checkout isn't bound: it
	// keeps the folder it started in.
	hook("SessionStart", "aaaaaaaa-2222", d1, parent, "source", "startup")
	hook("SessionStart", "bbbbbbbb-3333", d2, me, "source", "startup")
	hook("SessionEnd", "bbbbbbbb-3333", d2, me, "reason", "other")
	hook("SessionStart", "cccccccc-4444", d2, me, "source", "startup")
	hook("SessionEnd", "cccccccc-4444", d2, me, "reason", "other")

	rows := func(args ...string) [][]string {
		t.Helper()
		out, _ := mustRun(t, append([]string{"session", "list"}, args...)...)
		var rows [][]string
		for i, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if line == "" {
				continue
			}
			f := strings.Fields(line)
			if i == 0 {
				if want := []string{"SESSION", "AGENT", "THREAD", "STATE", "PROCESS", "STARTED", "FOLDER", "TITLE"}; !slices.Equal(f, want) {
					t.Fatalf("header %q", line)
				}
				continue
			}
			rows = append(rows, f)
		}
		return rows
	}
	ids := func(rows [][]string) string {
		var out []string
		for _, r := range rows {
			out = append(out, r[0])
		}
		return strings.Join(out, " ")
	}
	// Untitled, a thread shows its folder's name.
	rs := rows()
	if ids(rs) != "aaaaaaaa-1 aaaaaaaa-2 bbbbbbbb cccccccc" {
		t.Fatalf("session list: %q", rs)
	}
	if r := rs[0]; r[1] != "claude-code" || r[3] != engine.LeaseLive || r[4] != "pid" || r[5] != strconv.Itoa(me) ||
		r[8] != tilde1 || r[9] != "("+filepath.Base(d1)+")" {
		t.Fatalf("live session: %q", r)
	}
	if r := rs[1]; r[2] != "-" || r[3] != engine.LeaseUnbound || r[4] != "-" || r[7] != tilde1 || r[8] != "-" || len(r) != 9 {
		t.Fatalf("unbound session: %q", r)
	}
	if r := rs[2]; r[3] != engine.LeaseReleased || r[7] != tilde2 {
		t.Fatalf("released session: %q", r)
	}
	hook("UserPromptSubmit", "aaaaaaaa-1111", d1, me, "prompt", "Fix the parser")
	if r := rows()[0]; strings.Join(r[9:], " ") != "Fix the parser" {
		t.Fatalf("titled: %q", r)
	}
	// The title is the session's own conversation's, its first prompt:
	// renaming its thread doesn't change it.
	mustRun(t, "thread", "rename", rs[0][2], "Fix   the parser's handling of empty files, which crashes on every platform we support")
	if r := rows()[0]; strings.Join(r[9:], " ") != "Fix the parser" {
		t.Fatalf("titled: %q", r)
	}

	// Sessions that ended over a day ago are left out without --all: one
	// whose record says when it was saved, and one from before records
	// said, by its file's time.
	s := testEngine(t)
	old := time.Now().Add(-25 * time.Hour)
	p, err := s.Store().SessionPath("claude-code", "bbbbbbbb-3333")
	if err != nil {
		t.Fatal(err)
	}
	rewrite(t, p, func(m map[string]any) { m["updated"] = old.Format(time.RFC3339Nano) })
	if p, err = s.Store().SessionPath("claude-code", "cccccccc-4444"); err != nil {
		t.Fatal(err)
	}
	rewrite(t, p, func(m map[string]any) { delete(m, "updated"); delete(m, "dir") })
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	if got := ids(rows()); got != "aaaaaaaa-1 aaaaaaaa-2" {
		t.Fatalf("default: %q", got)
	}
	rs = rows("--all")
	if got := ids(rs); got != "aaaaaaaa-1 aaaaaaaa-2 bbbbbbbb cccccccc" {
		t.Fatalf("--all: %q", got)
	}
	if r := rs[3]; r[7] != tilde2 {
		t.Fatalf("a record without dir shows its checkout: %q", r)
	}

	// --here: the sessions in the current checkout's project.
	t.Chdir(filepath.Join(d2, "sub"))
	if got := ids(rows("--here", "--all")); got != "bbbbbbbb cccccccc" {
		t.Fatalf("--here --all in %s: %q", d2, got)
	}
	if got := ids(rows("--here")); got != "" {
		t.Fatalf("--here in %s: %q", d2, got)
	}
	t.Chdir(d1)
	if got := ids(rows("--here", "--all")); got != "aaaaaaaa-1 aaaaaaaa-2" {
		t.Fatalf("--here in %s: %q", d1, got)
	}
	t.Chdir(t.TempDir())
	if code, _, errs := run(t, "session", "list", "--here"); code != ExitNotCheckout || !strings.Contains(errs, "not in a checkout") {
		t.Fatalf("--here outside a checkout: exit %d, %s", code, errs)
	}

	// JSON: every field the records have, and folder, project and title.
	out, _ := mustRun(t, "--json", "session", "list")
	var raw []map[string]any
	if err := json.Unmarshal([]byte(out), &raw); err != nil || len(raw) != 2 {
		t.Fatalf("--json: %v\n%s", err, out)
	}
	for _, k := range []string{"id", "agent", "thread", "epoch", "checkout", "bound", "lease", "started", "state", "dir", "updated", "folder", "project", "title"} {
		if _, ok := raw[0][k]; !ok {
			t.Errorf("--json: no %q in %v", k, raw[0])
		}
	}
	var ss []engine.SessionStatus
	if err := json.Unmarshal([]byte(out), &ss); err != nil || ss[0].ID != "aaaaaaaa-1111" || ss[0].Folder != d1 || ss[0].Dir != d1 ||
		ss[1].ID != "aaaaaaaa-2222" || ss[1].Thread != "" || ss[1].Folder != d1 || ss[1].Project != ss[0].Project || ss[1].Title != "" {
		t.Fatalf("--json: %v\n%s", err, out)
	}
	out, _ = mustRun(t, "--json", "session", "list", "--all")
	ss = nil
	if err := json.Unmarshal([]byte(out), &ss); err != nil || len(ss) != 4 || ss[3].Folder != d2 || ss[3].Dir != "" {
		t.Fatalf("--json --all: %v\n%s", err, out)
	}

	// A refused session's record from before dir shows the checkout it
	// was refused in.
	if p, err = s.Store().SessionPath("claude-code", "aaaaaaaa-2222"); err != nil {
		t.Fatal(err)
	}
	rewrite(t, p, func(m map[string]any) { delete(m, "dir") })
	out, _ = mustRun(t, "--json", "session", "list")
	ss = nil
	if err := json.Unmarshal([]byte(out), &ss); err != nil || len(ss) != 2 || ss[1].Shared == nil || ss[1].Dir != "" || ss[1].Folder != d1 {
		t.Fatalf("--json, refused without dir: %v\n%s", err, out)
	}

	// release takes a unique prefix.
	mustFail(t, "ambiguous", "session", "release", "aaaaaaaa")
	mustFail(t, "aaaaaaaa-2222", "session", "release", "aaaaaaaa-")
	mustFail(t, "not found", "session", "release", "zzz")
	if out, _ := mustRun(t, "session", "release", "aaaaaaaa-1"); !strings.Contains(out, "released session aaaaaaaa-1111's lease") {
		t.Fatalf("release: %q", out)
	}
	if out, _ := mustRun(t, "session", "release", "bbbb"); !strings.Contains(out, "session bbbbbbbb-3333 holds no lease") {
		t.Fatalf("release: %q", out)
	}

	// thread list: each thread's folder; an untitled one shows its
	// folder's name.
	out, _ = mustRun(t, "thread", "list")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 || !slices.Equal(strings.Fields(lines[0]), []string{"THREAD", "UPDATED", "FOLDER", "TITLE"}) {
		t.Fatalf("thread list:\n%s", out)
	}
	var titled, untitled bool
	for _, l := range lines[1:] {
		f := strings.Fields(l)
		titled = titled || f[3] == tilde1 && f[4] == "Fix"
		untitled = untitled || f[3] == tilde2 && f[4] == "("+filepath.Base(d2)+")"
	}
	if !titled || !untitled {
		t.Fatalf("thread list:\n%s", out)
	}

	// A session a revert revoked just now is shown, though its record
	// was older than a day; one an earlier revert revoked is not, after
	// another revert.
	thread := rs[0][2]
	if p, err = s.Store().SessionPath("claude-code", "aaaaaaaa-1111"); err != nil {
		t.Fatal(err)
	}
	age := func() {
		t.Helper()
		rewrite(t, p, func(m map[string]any) { m["updated"] = old.Format(time.RFC3339Nano) })
	}
	age()
	if got := ids(rows()); got != "aaaaaaaa-2" {
		t.Fatalf("aged: %q", got)
	}
	mustRun(t, "thread", "revert", thread, "--to", "1")
	if rs := rows(); len(rs) == 0 || rs[0][0] != "aaaaaaaa-1" || rs[0][3] != engine.LeaseRevoked {
		t.Fatalf("revoked: %q", rs)
	}
	age()
	mustRun(t, "thread", "revert", thread, "--to", "1")
	if got := ids(rows()); got != "aaaaaaaa-2" {
		t.Fatalf("revoked earlier: %q", got)
	}

	// A damaged session record doesn't stop a revert.
	damaged := filepath.Join(filepath.Dir(filepath.Dir(p)), "codex", "unrelated.json")
	if err := os.MkdirAll(filepath.Dir(damaged), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(damaged, []byte(`{"id":`), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "thread", "revert", thread, "--to", "1")
	if r, err := s.Reverting(thread); err != nil || r {
		t.Fatalf("reverting %v %v", r, err)
	}
}

// rewrite edits a JSON document in place.
func rewrite(t *testing.T, path string, edit func(map[string]any)) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	edit(m)
	if data, err = json.Marshal(m); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestListingCells(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	for _, c := range []struct{ got, want string }{
		{printable("a\tb\nc\x1b[31m"), `a\tb\nc\x1b[31m`},
		{printable("plain é"), "plain é"},
		{cut("one\ttwo\n three\x1b", 60), `one two three\x1b`},
		{cut("abcdefghij", 5), "abcd…"},
		{homePath("/home/me"), "~"},
		{homePath("/home/me/src/x"), "~/src/x"},
		{homePath("/home/meow"), "/home/meow"},
		{folders([]string{"/home/me/a", "/home/me/b", "/c"}), "~/a +2"},
		{untitled([]string{"/home/me/agent-bus"}), "(agent-bus)"},
	} {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
	short := shortIDs([]string{"0123456789", "01234567ab", "abcdefghijkl", "sess-1", "sess-10"})
	for id, want := range map[string]string{"0123456789": "012345678", "01234567ab": "01234567a", "abcdefghijkl": "abcdefgh", "sess-1": "sess-1", "sess-10": "sess-10"} {
		if short[id] != want {
			t.Errorf("short %s: %q, want %q", id, short[id], want)
		}
	}
}
