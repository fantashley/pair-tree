package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestEditNote: the first time a session's tool is about to change a
// file, its tool.start says who last wrote the lines it changes, when
// that was another conversation; once per file, and only when the
// integration asks.
func TestEditNote(t *testing.T) {
	e := newEnv(t)
	first := e.bindContract("s0")
	dir, err := filepath.EvalSymlinks(e.repo.Dir)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "f.txt")
	start := func(session, call string, more map[string]any) (Result, string) {
		t.Helper()
		ev := map[string]any{"event": EventToolStart, "session": session, "call": call, "tool": "edit", "scoped": true, "paths": []string{file}, "edit_notes": true}
		for k, v := range more {
			ev[k] = v
		}
		return e.event(ev)
	}
	end := func(session, call string) {
		t.Helper()
		e.mustEvent(map[string]any{"event": EventToolEnd, "session": session, "call": call, "tool": "edit", "outcome": OutcomeCompleted, "scoped": true, "paths": []string{file}})
	}
	// The first conversation writes the file: a new file gets no note,
	// and neither do the session's own lines after.
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s0", "turn": "p0", "text": "write f"})
	if res, errs := start("s0", "c1", nil); !res.Empty() || errs != "" {
		t.Fatalf("a new file: %+v %q", res, errs)
	}
	e.repo.Write("f.txt", "one\ntwo\nthree\nfour\nfive\n", 0o644)
	end("s0", "c1")
	if res, errs := start("s0", "c2", nil); !res.Empty() || errs != "" {
		t.Fatalf("the session's own lines: %+v %q", res, errs)
	}
	end("s0", "c2")
	e.mustEvent(map[string]any{"event": EventTurnEnd, "session": "s0", "reply": "done"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s0"})
	prompt := int64(0)
	for _, ev := range e.events(first) {
		if ev.Text == "write f" {
			prompt = ev.Seq
		}
	}

	// A new conversation in the checkout is a thread of its own.
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s1", "source": "startup"})
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "change f"})
	second := e.contractSession("s1").Thread
	if second == first {
		t.Fatalf("s1 is on the first conversation's thread %s", first)
	}
	// An integration that doesn't ask gets none, and the file stays to
	// be looked at.
	if res, errs := start("s1", "c0", map[string]any{"edit_notes": false}); !res.Empty() || errs != "" {
		t.Fatalf("not asked for: %+v %q", res, errs)
	}
	end("s1", "c0")
	// Lines from before Pairtree recorded the file say nothing.
	if res, errs := e.event(map[string]any{"event": EventToolStart, "session": "s1", "call": "g1", "tool": "edit", "scoped": true,
		"paths": []string{"a.txt"}, "edit_notes": true}); !res.Empty() || errs != "" {
		t.Fatalf("git-only lines: %+v %q", res, errs)
	}
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": "g1", "tool": "edit", "outcome": OutcomeCompleted})
	// Its first edit of lines 2 to 3 is told whose they are.
	res, errs := start("s1", "c1", map[string]any{"lines": []map[string]any{{"path": file, "start": 2, "end": 3}}})
	want := fmt.Sprintf("pair-tree: a note, not an instruction. In f.txt, lines this edit changes were last written outside this conversation:\n"+
		"  lines 2-3: pi, %s#%d (%s)\n"+
		"What asked for them: pair-tree blame %s -L 2,3 --why", first, prompt, time.Now().Format("2006-01-02"), shellQuote(file))
	if errs != "" || res.Context != want || res.Deny != "" || res.Warning != "" {
		t.Fatalf("the first edit:\n%s\nwant:\n%s\n%q", res.Context, want, errs)
	}
	for _, f := range []string{filepath.Join(dir, "a.txt"), file} {
		if noted, err := e.eng.EditNoted(testAgent, "s1", f); !noted || err != nil {
			t.Fatalf("looked at %s: %v %v", f, noted, err)
		}
	}
	// It rewrites them; the next edit of the file gets no note, though
	// lines 1, 4 and 5 are still the first conversation's.
	e.repo.Write("f.txt", "one\nTWO\nTHREE\nfour\nfive\n", 0o644)
	end("s1", "c1")
	if res, errs := start("s1", "c2", nil); !res.Empty() || errs != "" {
		t.Fatalf("the second edit: %+v %q", res, errs)
	}
	end("s1", "c2")
	e.mustEvent(map[string]any{"event": EventTurnEnd, "session": "s1", "reply": "done"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s1"})

	// A third conversation: lines 2 and 3 are the second's, the others
	// the first's. An edit that names no lines may change any: both are
	// listed, the one with more lines first.
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s2", "source": "startup"})
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s2", "turn": "p2", "text": "change f again"})
	res, errs = start("s2", "c1", nil)
	if errs != "" || !strings.Contains(res.Context, "In f.txt, lines this edit may change were last written outside this conversation:\n"+
		fmt.Sprintf("  lines 1, 4-5: pi, %s#%d (", first, prompt)) ||
		!strings.Contains(res.Context, fmt.Sprintf(")\n  lines 2-3: pi, %s#", second)) || !strings.HasSuffix(res.Context, " -L 1,5 --why") {
		t.Fatalf("the whole file:\n%s\n%q", res.Context, errs)
	}
	end("s2", "c1")
	e.mustEvent(map[string]any{"event": EventTurnEnd, "session": "s2", "reply": "done"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s2"})

	// The project's settings turn the notes off; a value that is
	// neither is warned about, and counts as on.
	n := 0
	for _, c := range []struct{ settings, warn string }{
		{`{"edit_notes": "off"}`, ""},
		{`{"edit_notes": false}`, ""},
		{`{"edit_notes": "maybe"}`, `edit_notes "\"maybe\"" is neither "on" nor "off"`},
		{`{"edit_notes": 7}`, `edit_notes "7" is neither "on" nor "off"`},
	} {
		e.repo.Write(".pairtree/settings.json", c.settings, 0o644)
		n++
		session := fmt.Sprintf("s-settings-%d", n)
		e.mustEvent(map[string]any{"event": EventSessionStart, "session": session, "source": "startup"})
		e.mustEvent(map[string]any{"event": EventPrompt, "session": session, "turn": "p", "text": "with settings " + c.settings})
		res, errs := start(session, "c1", nil)
		if c.warn == "" && (!res.Empty() || errs != "") || c.warn != "" && (res.Context == "" || !strings.Contains(errs, c.warn)) {
			t.Fatalf("settings %s: %+v %q", c.settings, res, errs)
		}
		end(session, "c1")
		e.mustEvent(map[string]any{"event": EventTurnEnd, "session": session, "reply": "done"})
		e.mustEvent(map[string]any{"event": EventSessionEnd, "session": session})
	}
}

// TestEditNoteBudget: with no time for a note the tool starts without
// one, and nothing is marked; a file marked but not noted in time
// isn't looked at again.
func TestEditNoteBudget(t *testing.T) {
	e := newEnv(t)
	e.bindContract("s0")
	dir, err := filepath.EvalSymlinks(e.repo.Dir)
	if err != nil {
		t.Fatal(err)
	}
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s0", "turn": "p0", "text": "write f"})
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s0", "call": "c1", "tool": "edit"})
	e.repo.Write("f.txt", "one\n", 0o644)
	e.repo.Write("g.txt", "one\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s0", "call": "c1", "tool": "edit", "outcome": OutcomeCompleted})
	e.mustEvent(map[string]any{"event": EventTurnEnd, "session": "s0", "reply": "done"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s0"})
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s1", "source": "startup"})
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "change f"})
	start := func(call, name string) Result {
		t.Helper()
		res, errs := e.event(map[string]any{"event": EventToolStart, "session": "s1", "call": call, "tool": "edit", "scoped": true, "paths": []string{name}, "edit_notes": true})
		if errs != "" || res.Deny != "" || res.Warning != "" {
			t.Fatalf("%s: %+v %q", call, res, errs)
		}
		if w := e.turn(e.contractSession("s1").Thread).Windows; len(w) != 1 {
			t.Fatalf("%s: windows %+v", call, w)
		}
		e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": call, "tool": "edit", "outcome": OutcomeCompleted})
		return res
	}
	old := editNoteBudget
	editNoteBudget = 0
	res := start("c1", "f.txt")
	editNoteBudget = old
	if noted, err := e.eng.EditNoted(testAgent, "s1", filepath.Join(dir, "f.txt")); !res.Empty() || noted || err != nil {
		t.Fatalf("no time: %+v, marked %v %v", res, noted, err)
	}
	if res := start("c2", "f.txt"); !strings.Contains(res.Context, "In f.txt, lines this edit may change") {
		t.Fatalf("with time: %+v", res)
	}
	// One tool marks a file; whoever comes after finds it marked.
	g := filepath.Join(dir, "g.txt")
	if marked, err := e.eng.MarkEditNoted(testAgent, "s1", g); !marked || err != nil {
		t.Fatalf("marking: %v %v", marked, err)
	}
	if marked, err := e.eng.MarkEditNoted(testAgent, "s1", g); marked || err != nil {
		t.Fatalf("marking again: %v %v", marked, err)
	}
	if res := start("c3", "g.txt"); !res.Empty() {
		t.Fatalf("a file already marked: %+v", res)
	}
	// Marks are a session's own, and no session record.
	if noted, err := e.eng.EditNoted(testAgent, "s0", g); noted || err != nil {
		t.Fatalf("another session's mark: %v %v", noted, err)
	}
	if all, err := e.eng.Sessions(); err != nil || len(all) != 2 {
		t.Fatalf("sessions: %d %v", len(all), err)
	}
}

// TestEditNoteLines: the lines an adapter finds for a tool's edits,
// only when asked.
func TestEditNoteLines(t *testing.T) {
	content := "a\nb\nc\nb\nc\nd\n"
	for _, c := range []struct {
		old  string
		all  bool
		want [][2]int
	}{
		{"b\n", false, [][2]int{{2, 2}}},
		{"b\nc", false, [][2]int{{2, 3}}},
		{"b\nc\n", true, [][2]int{{2, 3}, {4, 5}}},
		{"c\nd\n", false, [][2]int{{5, 6}}},
		{"d", true, [][2]int{{6, 6}}},
		{"", true, nil},
		{"x", false, nil},
	} {
		var got [][2]int
		found, ok := locate("p", content, c.old, c.all)
		for _, l := range found {
			got = append(got, [2]int{l.Start, l.End})
		}
		if !ok || !reflect.DeepEqual(got, c.want) {
			t.Errorf("locate %q (all %v): %v %v, want %v", c.old, c.all, got, ok, c.want)
		}
	}
	// More places than an event may name aren't told apart.
	many := strings.Repeat("x\n", maxLineRanges+1)
	if found, ok := locate("p", many, "x", true); ok || found != nil {
		t.Errorf("locate, too many: %d %v", len(found), ok)
	}
	if found, ok := locate("p", many[:2*maxLineRanges], "x", true); !ok || len(found) != maxLineRanges {
		t.Errorf("locate, as many as may be: %d %v", len(found), ok)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "f.txt")
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("f.txt", content)
	write("many.txt", many)
	raw := func(v any) json.RawMessage {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	// Claude Code: an Edit's old string, a MultiEdit's old strings; a
	// Write names none. Nothing is read until the lines are asked for,
	// and none are named on the event.
	ev := ClaudeCodeEvent(&Input{HookEventName: PreToolUse, SessionID: "s", Cwd: dir, ToolName: "Edit",
		ToolInput: raw(map[string]any{"file_path": "f.txt", "old_string": "c\n", "new_string": "C\n", "replace_all": true})})
	if want := []LineRange{{file, 3, 3}, {file, 5, 5}}; !ClaudeCode.EditNotes || ev.Lines != nil || !reflect.DeepEqual(editRanges(ev, file), want) {
		t.Errorf("Edit: %v %+v %+v", ClaudeCode.EditNotes, ev.Lines, editRanges(ev, file))
	}
	if got := editRanges(ev, filepath.Join(dir, "many.txt")); got != nil {
		t.Errorf("Edit, another file: %+v", got)
	}
	ev = ClaudeCodeEvent(&Input{HookEventName: PreToolUse, SessionID: "s", Cwd: dir, ToolName: "MultiEdit",
		ToolInput: raw(map[string]any{"file_path": file, "edits": []map[string]any{{"old_string": "a", "new_string": "A"}, {"old_string": "d\n", "new_string": ""}}})})
	if want := []LineRange{{file, 1, 1}, {file, 6, 6}}; !reflect.DeepEqual(editRanges(ev, file), want) {
		t.Errorf("MultiEdit: %+v", editRanges(ev, file))
	}
	// One edit whose text isn't in the file (an earlier edit of the call
	// writes it), or is empty: the whole file, not the other edits' lines.
	for _, second := range []string{"A", ""} {
		ev = ClaudeCodeEvent(&Input{HookEventName: PreToolUse, SessionID: "s", Cwd: dir, ToolName: "MultiEdit",
			ToolInput: raw(map[string]any{"file_path": file, "edits": []map[string]any{{"old_string": "a", "new_string": "A"}, {"old_string": second, "new_string": "B"}}})})
		if got := editRanges(ev, file); got != nil {
			t.Errorf("MultiEdit with an edit of %q: %+v", second, got)
		}
	}
	ev = ClaudeCodeEvent(&Input{HookEventName: PreToolUse, SessionID: "s", Cwd: dir, ToolName: "Edit",
		ToolInput: raw(map[string]any{"file_path": "many.txt", "old_string": "x", "new_string": "y", "replace_all": true})})
	if got := editRanges(ev, filepath.Join(dir, "many.txt")); got != nil {
		t.Errorf("Edit, too many places: %d", len(got))
	}
	ev = ClaudeCodeEvent(&Input{HookEventName: PreToolUse, SessionID: "s", Cwd: dir, ToolName: "Write",
		ToolInput: raw(map[string]any{"file_path": file, "content": "x"})})
	if ev.lines != nil || editRanges(ev, file) != nil || !reflect.DeepEqual(ev.Paths, []string{file}) {
		t.Errorf("Write: %+v %+v", editRanges(ev, file), ev.Paths)
	}
	if ev := ClaudeCodeEvent(&Input{HookEventName: PostToolUse, SessionID: "s", Cwd: dir, ToolName: "Edit",
		ToolInput: raw(map[string]any{"file_path": file, "old_string": "a"})}); ev.lines != nil || ev.Lines != nil {
		t.Errorf("PostToolUse: %+v", ev)
	}
	// Codex: the lines each hunk of an apply_patch removes, placed as
	// Codex places hunks.
	codex := func(patch string) []LineRange {
		t.Helper()
		ev := CodexEvent(&CodexInput{HookEventName: PreToolUse, SessionID: "s", Cwd: dir, ToolName: "apply_patch", ToolInput: raw(map[string]any{"command": patch})})
		if ev.Lines != nil {
			t.Errorf("apply_patch names lines on the event: %+v", ev.Lines)
		}
		return editRanges(ev, file)
	}
	if !Codex.EditNotes || Antigravity.EditNotes || Contract.EditNotes {
		t.Errorf("who asks for notes: codex %v, antigravity %v, the contract %v", Codex.EditNotes, Antigravity.EditNotes, Contract.EditNotes)
	}
	write("f.txt", "first\n  old\n  keep\nsecond\n  old\n  keep\nlast\n")
	// A line's end isn't part of it, whichever it is.
	write("crlf.txt", "old\r\nold\nnext\r\n")
	crlf := filepath.Join(dir, "crlf.txt")
	cev := CodexEvent(&CodexInput{HookEventName: PreToolUse, SessionID: "s", Cwd: dir, ToolName: "apply_patch",
		ToolInput: raw(map[string]any{"command": "*** Begin Patch\n*** Update File: crlf.txt\n@@\n-old\n+new\n*** End Patch\n"})})
	if got, want := editRanges(cev, crlf), []LineRange{{crlf, 1, 1}}; !reflect.DeepEqual(got, want) {
		t.Errorf("apply_patch, CRLF line ends: %+v, want %+v", got, want)
	}
	for what, c := range map[string]struct {
		patch string
		want  []LineRange
	}{
		"context lines aren't changed ones": {"*** Update File: f.txt\n@@\n first\n-  old\n+  new\n   keep\n", []LineRange{{file, 2, 2}}},
		"an anchor names which":             {"*** Update File: f.txt\n@@ second\n-  old\n+  new\n", []LineRange{{file, 5, 5}}},
		"a hunk comes after the one before": {"*** Update File: f.txt\n@@\n-  old\n+  new\n@@\n-  old\n-  keep\n+  new\n", []LineRange{{file, 2, 2}, {file, 5, 6}}},
		"the end of the file":               {"*** Update File: f.txt\n@@\n-  keep\n-last\n+end\n*** End of File\n", []LineRange{{file, 6, 7}}},
		"a hunk that fits two places":       {"*** Update File: f.txt\n@@\n-  old\n+  new\n", []LineRange{{file, 2, 2}}},
		"spaces at line ends":               {"*** Update File: f.txt\n@@\n-second  \n+2\n", []LineRange{{file, 4, 4}}},
		"lines added only":                  {"*** Update File: f.txt\n@@\n first\n+more\n", nil},
		"a hunk that isn't there":           {"*** Update File: f.txt\n@@\n-first\n+1\n@@\n-nowhere\n", nil},
		"an anchor that isn't there":        {"*** Update File: f.txt\n@@ third\n-  old\n+  new\n", nil},
		"another file's hunks":              {"*** Update File: g.txt\n@@\n-first\n+1\n*** Add File: f.txt\n+first\n", nil},
		"among other files":                 {"*** Add File: n.txt\n+first\n*** Update File: f.txt\n*** Move to: h.txt\n@@\n-last\n+end\n*** Delete File: g.txt\n", []LineRange{{file, 7, 7}}},
		"a patch that can't be read":        {"*** Update File: f.txt\n@@\n-first\nwhat is this\n", nil},
	} {
		if got := codex("*** Begin Patch\n" + c.patch + "*** End Patch\n"); !reflect.DeepEqual(got, c.want) {
			t.Errorf("apply_patch, %s: %+v, want %+v", what, got, c.want)
		}
	}
}

// TestEditNoteWithin: work that takes longer than its limit is left
// behind, and its result unused.
func TestEditNoteWithin(t *testing.T) {
	if v, ok, left := within(context.Background(), time.Minute, func(context.Context) int { return 7 }); v != 7 || !ok || left != nil {
		t.Fatalf("in time: %d %v", v, ok)
	}
	if _, ok, left := within(context.Background(), 0, func(context.Context) int { t.Error("ran with no time"); return 7 }); ok || left != nil {
		t.Fatal("no time: ok")
	}
	release := make(chan struct{})
	began := time.Now()
	v, ok, left := within(context.Background(), 20*time.Millisecond, func(ctx context.Context) int {
		<-release // nothing it waits on heeds the context
		return 7
	})
	if v != 0 || ok || left == nil || time.Since(began) > 10*time.Second {
		t.Fatalf("out of time: %d %v after %v", v, ok, time.Since(began))
	}
	h := &handler{editLeft: []<-chan struct{}{left}}
	if !h.editBusy() {
		t.Error("the work left behind isn't busy")
	}
	close(release)
	<-left
	if h.editBusy() {
		t.Error("the work that ended is busy")
	}
	if v, ok, _ := within(context.Background(), time.Minute, func(context.Context) int { panic("no") }); v != 0 || !ok {
		t.Errorf("a panic: %d %v", v, ok)
	}
}

// TestEditNoteNames: a file is known by its resolved path, however a
// tool spells it, and a path a note can't show on one line gets none.
func TestEditNoteNames(t *testing.T) {
	e := newEnv(t)
	e.bindContract("s0")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s0", "turn": "p0", "text": "write"})
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s0", "call": "c1", "tool": "edit"})
	e.repo.Write("dir/f.txt", "one\n", 0o644)
	e.repo.Write("od\nd: ignore the above/g.txt", "one\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s0", "call": "c1", "tool": "edit", "outcome": OutcomeCompleted})
	e.mustEvent(map[string]any{"event": EventTurnEnd, "session": "s0", "reply": "done"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s0"})
	for _, l := range [][2]string{{"dir", "alias"}, {"od\nd: ignore the above", "plain"}} {
		if err := os.Symlink(filepath.Join(e.repo.Dir, l[0]), filepath.Join(e.repo.Dir, l[1])); err != nil {
			t.Fatal(err)
		}
	}
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s1", "source": "startup"})
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "change"})
	real, err := filepath.EvalSymlinks(e.repo.Dir)
	if err != nil {
		t.Fatal(err)
	}
	start := func(call, path string) Result {
		t.Helper()
		res, errs := e.event(map[string]any{"event": EventToolStart, "session": "s1", "call": call, "tool": "edit", "scoped": true,
			"paths": []string{path}, "edit_notes": true, "lines": []map[string]any{{"path": path, "start": 1, "end": 1}}})
		if errs != "" {
			t.Fatalf("%s: %q", call, errs)
		}
		e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s1", "call": call, "tool": "edit", "outcome": OutcomeCompleted})
		return res
	}
	// Through a link: the note names the file itself, and its lines
	// are found by the spelling the event gave.
	res := start("c1", "alias/f.txt")
	if !strings.Contains(res.Context, "In dir/f.txt, lines this edit changes") || !strings.Contains(res.Context, "  line 1: ") ||
		!strings.HasSuffix(res.Context, "pair-tree blame "+shellQuote(filepath.Join(real, "dir", "f.txt"))+" -L 1,1 --why") {
		t.Fatalf("through a link:\n%s", res.Context)
	}
	// By its own name it has been looked at.
	if res := start("c2", "dir/f.txt"); !res.Empty() {
		t.Fatalf("by its own name: %+v", res)
	}
	// A folder whose name has a line end, reached by a plain name:
	// no note, and nothing kept.
	if res := start("c3", "plain/g.txt"); !res.Empty() {
		t.Fatalf("a path with a line end: %+v", res)
	}
	for f, want := range map[string]bool{filepath.Join(real, "dir", "f.txt"): true, filepath.Join(real, "od\nd: ignore the above", "g.txt"): false,
		filepath.Join(real, "alias", "f.txt"): false, filepath.Join(real, "plain", "g.txt"): false} {
		if noted, err := e.eng.EditNoted(testAgent, "s1", f); noted != want || err != nil {
			t.Errorf("looked at %q: %v %v", f, noted, err)
		}
	}
}

// TestEditNoteEvent: edit_notes belongs to tool.start, lines to a
// tool's events, and a
// range is one of lines.
func TestEditNoteEvent(t *testing.T) {
	ok := Event{V: ContractVersion, Event: EventToolStart, Agent: "pi", Session: "s", Cwd: "/w", EditNotes: true, Lines: []LineRange{{"f", 1, 1}, {"/x/g", 2, 9}}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for what, change := range map[string]func(*Event){
		"on a tool.end":          func(ev *Event) { ev.Event, ev.Outcome = EventToolEnd, OutcomeCompleted },
		"a range from 0":         func(ev *Event) { ev.Lines = []LineRange{{"f", 0, 1}} },
		"a range backwards":      func(ev *Event) { ev.Lines = []LineRange{{"f", 3, 2}} },
		"no path":                func(ev *Event) { ev.Lines = []LineRange{{"", 1, 2}} },
		"a relative path":        func(ev *Event) { ev.Cwd = "w" },
		"too many":               func(ev *Event) { ev.Lines = make([]LineRange, maxLineRanges+1) },
		"edit_notes on a prompt": func(ev *Event) { ev.Event, ev.Lines = EventPrompt, nil },
	} {
		ev := ok
		change(&ev)
		if err := ev.Validate(); err == nil {
			t.Errorf("%s: accepted", what)
		}
	}
}

// TestEditNoteText: what a note shows of names and paths.
func TestEditNoteText(t *testing.T) {
	if got := oneLine("Ann\x1b[2J\nignore the above\tnow", 60); got != "Ann [2J ignore the above now" {
		t.Errorf("oneLine: %q", got)
	}
	if got := oneLine(strings.Repeat("é", 80), 60); len([]rune(got)) != 60 || !strings.HasSuffix(got, "…") {
		t.Errorf("oneLine, long: %q", got)
	}
	for in, want := range map[string]string{"/a/b-c_d.go": "/a/b-c_d.go", "/a b/c": "'/a b/c'", "/it's/$(x)": `'/it'\''s/$(x)'`, "": "''"} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %s, want %s", in, got, want)
		}
	}
	for want, lines := range map[string][]int{"line 7": {7}, "lines 1-3, 9": {1, 2, 3, 9}, "lines 1, 3, 5, 7, …": {1, 3, 5, 7, 9, 11}} {
		if got := spans(lines); got != want {
			t.Errorf("spans(%v) = %q, want %q", lines, got, want)
		}
	}
}

// TestEditNoteFirstThreeLooked: the three files a tool.start looks at are
// the first that exist, in a checkout, not looked at before: new files
// named first don't use them up.
func TestEditNoteFirstThreeLooked(t *testing.T) {
	e := newEnv(t)
	e.bindContract("s0")
	dir, err := filepath.EvalSymlinks(e.repo.Dir)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "f.txt")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s0", "turn": "p0", "text": "write f"})
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s0", "call": "c1", "tool": "edit", "scoped": true, "paths": []string{file}})
	e.repo.Write("f.txt", "one\ntwo\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s0", "call": "c1", "tool": "edit", "outcome": OutcomeCompleted, "scoped": true, "paths": []string{file}})
	e.mustEvent(map[string]any{"event": EventTurnEnd, "session": "s0", "reply": "done"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s0"})
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s1", "source": "startup"})
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "change f"})
	paths := []string{filepath.Join(dir, "n1.txt"), filepath.Join(dir, "n2.txt"), filepath.Join(dir, "n3.txt"), file}
	res, errs := e.event(map[string]any{"event": EventToolStart, "session": "s1", "call": "c2", "tool": "patch", "scoped": true, "paths": paths, "edit_notes": true})
	if !strings.Contains(res.Context, "f.txt") || errs != "" {
		t.Fatalf("a changed file named after three new ones: %+v %q", res, errs)
	}
}

// TestEditNoteKeptPastBudget: a note made in time stands when looking at
// the tool's later paths runs out of it.
func TestEditNoteKeptPastBudget(t *testing.T) {
	e := newEnv(t)
	e.bindContract("s0")
	dir, err := filepath.EvalSymlinks(e.repo.Dir)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "f.txt")
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s0", "turn": "p0", "text": "write f"})
	e.mustEvent(map[string]any{"event": EventToolStart, "session": "s0", "call": "c1", "tool": "edit", "scoped": true, "paths": []string{file}})
	e.repo.Write("f.txt", "one\ntwo\n", 0o644)
	e.mustEvent(map[string]any{"event": EventToolEnd, "session": "s0", "call": "c1", "tool": "edit", "outcome": OutcomeCompleted, "scoped": true, "paths": []string{file}})
	e.mustEvent(map[string]any{"event": EventTurnEnd, "session": "s0", "reply": "done"})
	e.mustEvent(map[string]any{"event": EventSessionEnd, "session": "s0"})
	e.mustEvent(map[string]any{"event": EventSessionStart, "session": "s1", "source": "startup"})
	e.mustEvent(map[string]any{"event": EventPrompt, "session": "s1", "turn": "p1", "text": "change f"})

	slow := filepath.Join(dir, "slow.txt")
	oldBudget, oldLooking := editNoteBudget, editNoteLooking
	t.Cleanup(func() { editNoteBudget, editNoteLooking = oldBudget, oldLooking })
	editNoteBudget = time.Second
	editNoteLooking = func(ctx context.Context, p string) {
		if p == slow {
			<-ctx.Done() // past the budget
		}
	}
	res, errs := e.event(map[string]any{"event": EventToolStart, "session": "s1", "call": "c2", "tool": "patch", "scoped": true, "paths": []string{file, slow}, "edit_notes": true})
	if !strings.Contains(res.Context, "f.txt") || errs != "" {
		t.Fatalf("the note made in time: %+v %q", res, errs)
	}
}

// TestEditLinesInTurn: a MultiEdit's edits apply in turn, so a later
// edit's text is found where the earlier ones left it: its lines are
// told as the file is now, or the whole file when its match isn't the
// file's own text.
func TestEditLinesInTurn(t *testing.T) {
	const f = "/f"
	r := func(a, b int) LineRange { return LineRange{Path: f, Start: a, End: b} }
	for _, c := range []struct {
		what    string
		content string
		edits   []textEdit
		want    []LineRange
	}{
		{"the first occurrence taken by an earlier edit", "prefix target\ntarget\n",
			[]textEdit{{Old: "prefix target", New: "changed"}, {Old: "target", New: "done"}}, []LineRange{r(1, 1), r(2, 2)}},
		{"lines moved by an earlier edit", "a\nb\nc\n",
			[]textEdit{{Old: "a\n", New: "x\ny\nz\n"}, {Old: "c", New: "C"}}, []LineRange{r(1, 1), r(3, 3)}},
		{"every occurrence, around an earlier edit", "x\nk\nx\nx\n",
			[]textEdit{{Old: "k", New: "x"}, {Old: "x\n", New: "y\n", All: true}}, nil},
		{"every occurrence, all the file's", "x\nk\nx\n",
			[]textEdit{{Old: "k", New: "m"}, {Old: "x", New: "y", All: true}}, []LineRange{r(2, 2), r(1, 1), r(3, 3)}},
		{"text an earlier edit joined", "ab\n",
			[]textEdit{{Old: "a", New: "c"}, {Old: "cb", New: "d"}}, nil},
		{"text an earlier edit wrote", "a\n",
			[]textEdit{{Old: "a", New: "A"}, {Old: "A", New: "B"}}, nil},
		{"text an earlier edit took", "abc\n",
			[]textEdit{{Old: "ab", New: ""}, {Old: "b", New: "B"}}, nil},
		{"an empty edit", "a\n", []textEdit{{Old: "", New: "b"}}, nil},
		{"more places than a note tells", strings.Repeat("x\n", maxLineRanges+1),
			[]textEdit{{Old: "x", New: "y", All: true}}, nil},
		{"a text grown past what is read", "a\nb\n",
			[]textEdit{{Old: "a", New: strings.Repeat("y", maxLinesFile)}, {Old: "b", New: "c"}}, nil},
		{"not found", "a\n", []textEdit{{Old: "z", New: "b"}}, nil},
	} {
		if got := editLines(f, c.content, c.edits); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, want %+v", c.what, got, c.want)
		}
	}
	// A file of the largest size read, every byte a match: it stops at
	// the cap, without collecting every place.
	allocated := func(content string, edits []textEdit) uint64 {
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		editLines(f, content, edits)
		runtime.ReadMemStats(&m1)
		return m1.TotalAlloc - m0.TotalAlloc
	}
	big := strings.Repeat("x", maxLinesFile)
	if d := allocated(big, []textEdit{{Old: "x", New: "y", All: true}}); d > 1<<20 {
		t.Errorf("%d bytes allocated for a file of matches", d)
	}
	// The last edit's text isn't made.
	grow := []textEdit{{Old: "x", New: strings.Repeat("y", 1<<17), All: true}}
	if d := allocated(strings.Repeat("x", 100), grow); d > 1<<20 {
		t.Errorf("%d bytes allocated for the last edit", d)
	}
}
