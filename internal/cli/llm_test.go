package cli

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
)

// answering replaces the person's terminal for one test: answer is what
// they type, and "" means there is no terminal.
func answering(t *testing.T, answer string) {
	t.Helper()
	old := askTerminal
	t.Cleanup(func() { askTerminal = old })
	askTerminal = func() io.Reader {
		if answer == "" {
			return nil
		}
		return strings.NewReader(answer)
	}
}

// TestThreadShowByModel: thread show --format summarize sends nothing
// without a provider or without approval, previews the exact request,
// and prints the provider's answer as text.
func TestThreadShowByModel(t *testing.T) {
	gittest.Setup(t)
	t.Setenv("USER", "someone")
	answering(t, "")
	r := repo(t)
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	out, _ = mustRun(t, "thread", "create", "--title", "cache", "--worktree", wt)
	thread := strings.TrimSpace(out)
	mustRun(t, "thread", "append", thread, "--role", "user", "--author", "Ann", "Bound the cache")
	mustRun(t, "thread", "append", thread, "--role", "agent", "--author", "claude-code", "Bounded it at 64 MiB")
	mustRun(t, "thread", "note", thread, "--kind", "ci", "an outside note")

	// The provider: it keeps what it read and answers with a citation,
	// one that was never sent, and an escape sequence.
	tmp := t.TempDir()
	got := filepath.Join(tmp, "stdin")
	exe := filepath.Join(tmp, "model")
	body := "#!/bin/sh\ncat > " + got + "\nprintf 'The cache was bounded (" + thread + "#3).\\nSee " + thread + "#77.\\n\\033]0;title\\007'\necho 'model warning' >&2\n"
	if err := os.WriteFile(exe, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	// Nothing is configured: a preview works, sending doesn't.
	preview, errs := mustRun(t, "thread", "show", thread, "--format", "summarize", "--preview")
	var req engine.LLMRequest
	if err := json.Unmarshal([]byte(preview), &req); err != nil || len(req.Sources) != 2 || req.Sources[1].Ref != thread+"#3" || req.Sources[1].Text != "Bounded it at 64 MiB" {
		t.Fatalf("preview: %v\n%s", err, preview)
	}
	if strings.Contains(preview, "outside note") || strings.Contains(preview, "Ann") {
		t.Errorf("the preview holds a note or a name:\n%s", preview)
	}
	if !strings.Contains(errs, " bytes: 2 of thread "+thread+"'s 2 messages; nothing was sent") {
		t.Errorf("preview notice: %q", errs)
	}
	mustFail(t, "no model provider is configured for project", "thread", "show", thread, "--format", "summarize", "--send")
	mustFail(t, "--preview prints the request without one", "thread", "show", thread, "--format", "highlights")

	// llm set, show, unset.
	t.Chdir(r.Dir)
	out, _ = mustRun(t, "llm", "show")
	if !strings.Contains(out, "no model provider") {
		t.Errorf("llm show before set: %q", out)
	}
	mustFail(t, "name", "llm", "set", "--", exe)
	mustFail(t, "not an executable file", "llm", "set", "--name", "m", "--", got+"-none/..", "x")
	out, _ = mustRun(t, "llm", "set", "--name", "my model", "--", exe, "--flag", "two words")
	if !strings.Contains(out, ": my model: "+exe+" --flag 'two words'\n") {
		t.Errorf("llm set: %q", out)
	}
	out, _ = mustRun(t, "--json", "llm", "show", "--all")
	var shown []llmShown
	if err := json.Unmarshal([]byte(out), &shown); err != nil || len(shown) != 1 || shown[0].Provider.Argv[0] != exe {
		t.Fatalf("llm show --all: %v\n%s", err, out)
	}
	project := shown[0].Project
	t.Chdir(tmp)
	out, _ = mustRun(t, "llm", "show", "--project", project)
	if !strings.HasPrefix(out, "project "+project+": my model: ") {
		t.Errorf("llm show --project: %q", out)
	}

	// Still nothing is sent without approval.
	mustFail(t, "not a terminal", "thread", "show", thread, "--format", "summarize")
	answering(t, "n\n")
	code, out, errs := run(t, "thread", "show", thread, "--format", "summarize")
	if code == 0 || out != "" || !strings.Contains(errs, "not sent") || !strings.Contains(errs, "Send this to my model ("+exe+" --flag 'two words')? [y/N]") || !strings.Contains(errs, preview) {
		t.Fatalf("declined: exit %d, %q\n%s", code, out, errs)
	}
	if _, err := os.Stat(got); err == nil {
		t.Fatal("the provider ran without approval")
	}

	// Approved: the provider reads exactly what was shown.
	answering(t, "yes\n")
	out, errs = mustRun(t, "thread", "show", thread, "--format", "summarize")
	if data, err := os.ReadFile(got); err != nil || string(data) != preview {
		t.Fatalf("the provider read %q, %v", data, err)
	}
	if out != "The cache was bounded ("+thread+"#3).\nSee "+thread+"#77.\n\\x1b]0;title\\a\n" {
		t.Errorf("answer: %q", out)
	}
	for _, want := range []string{"model warning\n", "the answer cites " + thread + "#77, which was not among the messages sent", "pair-tree thread show THREAD --messages EVENT"} {
		if !strings.Contains(errs, want) {
			t.Errorf("stderr lacks %q:\n%s", want, errs)
		}
	}
	// --send needs no terminal; --json; a range and limits.
	answering(t, "")
	out, errs = mustRun(t, "--json", "thread", "show", thread, "--format", "highlights", "--send", "--messages", "3", "--excerpt-bytes", "64", "--max-bytes", "4096")
	var res modelResult
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Kind != "highlights" || res.Project != project || res.Provider != "my model" ||
		res.Coverage.Sent != 1 || len(res.Answer.Unknown) != 1 || strings.Contains(res.Answer.Text, "\x1b") {
		t.Fatalf("json: %v\n%s", err, out)
	}
	if !strings.Contains(errs, "sending ") || !strings.Contains(errs, " to my model (") {
		t.Errorf("--send notice: %q", errs)
	}
	var sent engine.LLMRequest
	if data, err := os.ReadFile(got); err != nil || json.Unmarshal(data, &sent) != nil || len(sent.Sources) != 1 || sent.Task.Kind != "highlights" {
		t.Fatalf("the provider read %q, %v", data, err)
	}

	// Flags that don't go together.
	mustFail(t, "give one", "thread", "show", thread, "--format", "summarize", "--preview", "--send")
	mustFail(t, "without --all", "thread", "show", thread, "--format", "summarize", "--preview", "--all")
	mustFail(t, "--send goes with --format summarize or highlights", "thread", "show", thread, "--send")
	mustFail(t, "--max-bytes goes with", "thread", "show", thread, "--format", "prose", "--max-bytes", "5000")
	mustFail(t, "bytes at most", "thread", "show", thread, "--format", "summarize", "--preview", "--max-bytes", "10")

	// A thread that is no project's has no provider; another project's
	// provider isn't used for this thread.
	out, _ = mustRun(t, "thread", "create", "--title", "loose")
	loose := strings.TrimSpace(out)
	mustRun(t, "thread", "append", loose, "--role", "user", "--author", "Ann", "hello")
	mustFail(t, "is no project's", "thread", "show", loose, "--format", "summarize", "--send")
	mustRun(t, "thread", "show", loose, "--format", "summarize", "--preview")
	other := repo(t)
	mustRun(t, "worktree", "create", other.Dir)
	mustFail(t, "isn't project", "thread", "show", thread, "--format", "summarize", "--send", "--project", other.Dir)

	// A failing provider: its error is shown, nothing on stdout.
	if err := os.WriteFile(exe, []byte("#!/bin/sh\ncat >/dev/null\necho half\necho 'no credentials' >&2\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, out, errs = run(t, "thread", "show", thread, "--format", "summarize", "--send")
	if code == 0 || out != "" || !strings.Contains(errs, "no credentials\n") || !strings.Contains(errs, "exit status 2") {
		t.Fatalf("a failing provider: exit %d, %q\n%s", code, out, errs)
	}

	// A tracked script is no provider: an update could replace it.
	tracked := filepath.Join(r.Dir, "summarize")
	if err := os.WriteFile(tracked, []byte("#!/bin/sh\ncat\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustFail(t, "could replace it", "llm", "set", "--project", project, "--name", "m", "--", tracked)

	// The reading commands create nothing: not a missing folder of
	// PairDB, not PairDB itself.
	home := os.Getenv("PAIRTREE_HOME")
	if err := os.Remove(filepath.Join(home, "claims")); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "thread", "show", thread, "--format", "summarize", "--preview")
	mustRun(t, "llm", "show", "--all")
	if _, err := os.Stat(filepath.Join(home, "claims")); err == nil {
		t.Error("a preview or llm show created a folder in PairDB")
	}
	absent := filepath.Join(tmp, "no-pairdb")
	t.Setenv("PAIRTREE_HOME", absent)
	if code, _, _ := run(t, "llm", "show", "--all"); code == 0 {
		t.Error("llm show --all without a PairDB succeeded")
	}
	if code, _, _ := run(t, "thread", "show", thread, "--format", "summarize", "--preview"); code == 0 {
		t.Error("a preview without a PairDB succeeded")
	}
	if _, err := os.Stat(absent); err == nil {
		t.Error("a reading command created PairDB")
	}
	t.Setenv("PAIRTREE_HOME", home)

	// Unset: nothing is sent again.
	out, _ = mustRun(t, "llm", "unset", "--project", project)
	if !strings.Contains(out, "model provider removed") {
		t.Errorf("unset: %q", out)
	}
	mustFail(t, "no model provider is configured", "thread", "show", thread, "--format", "summarize", "--send")
	// The conversation is as it was.
	out, _ = mustRun(t, "--json", "thread", "show", thread)
	if n := strings.Count(out, `"seq":`); n != 4 {
		t.Errorf("the thread has %d events:\n%s", n, out)
	}
}

// TestThreadAsk: thread ask searches the project's threads here, sends
// what it found only with a provider and an approval, and prints the
// answer.
func TestThreadAsk(t *testing.T) {
	gittest.Setup(t)
	t.Setenv("USER", "someone")
	answering(t, "")
	r := repo(t)
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	out, _ = mustRun(t, "thread", "create", "--title", "cache", "--worktree", wt)
	thread := strings.TrimSpace(out)
	mustRun(t, "thread", "append", thread, "--role", "user", "--author", "Ann", "Bound the cache")
	mustRun(t, "thread", "append", thread, "--role", "agent", "--author", "claude-code", "Bounded the cache at 64 MiB")
	tmp := t.TempDir()
	got := filepath.Join(tmp, "stdin")
	exe := filepath.Join(tmp, "model")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\ncat > "+got+"\necho 'At 64 MiB ("+thread+"#3).'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Outside every project a project must be named.
	t.Chdir(tmp)
	mustFail(t, "--project", "thread", "ask", "how", "large", "is", "the", "cache?", "--preview")
	t.Chdir(r.Dir)
	preview, errs := mustRun(t, "thread", "ask", "how large is the cache?", "--preview")
	var req engine.LLMRequest
	if err := json.Unmarshal([]byte(preview), &req); err != nil || req.Task.Kind != "ask" || req.Task.Question != "how large is the cache?" || len(req.Sources) != 2 {
		t.Fatalf("preview: %v\n%s", err, preview)
	}
	if !strings.Contains(errs, " bytes: 2 excerpts from 1 of project ") || !strings.Contains(errs, "'s 1 thread, found by: large cache; nothing was sent") {
		t.Errorf("preview notice: %q", errs)
	}
	// Nothing found: nothing to send, with or without a provider.
	mustFail(t, "holds any of: zeppelin", "thread", "ask", "what about the zeppelin?", "--send")
	mustFail(t, "no model provider is configured", "thread", "ask", "how large is the cache?", "--send")
	mustRun(t, "llm", "set", "--name", "my model", "--", exe)
	mustFail(t, "not a terminal", "thread", "ask", "how large is the cache?")
	if _, err := os.Stat(got); err == nil {
		t.Fatal("the provider ran without approval")
	}
	answering(t, "y\n")
	out, errs = mustRun(t, "thread", "ask", "how", "large", "is", "the", "cache?")
	if data, err := os.ReadFile(got); err != nil || string(data) != preview {
		t.Fatalf("the provider read %q, %v", data, err)
	}
	if out != "At 64 MiB ("+thread+"#3).\n" || !strings.Contains(errs, "answered from what a search found") || !strings.Contains(errs, "pair-tree thread show THREAD --messages EVENT") {
		t.Errorf("answer: %q\n%s", out, errs)
	}
	// From elsewhere, by --project; other words; --json.
	answering(t, "")
	t.Chdir(tmp)
	out, _ = mustRun(t, "--json", "thread", "ask", "what was decided?", "--project", r.Dir, "--terms", "bounded, MiB", "--thread", thread, "--threads", "1", "--send")
	var res modelResult
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Kind != "ask" || res.Thread != "" || res.Coverage.Messages != 1 || len(res.Coverage.Terms) != 2 || res.Answer == nil {
		t.Fatalf("json: %v\n%s", err, out)
	}
	mustFail(t, "--terms: give the words", "thread", "ask", "what?", "--project", r.Dir, "--terms", " , ", "--preview")
	mustFail(t, "--threads: at least 1", "thread", "ask", "cache?", "--project", r.Dir, "--threads", "0", "--preview")
	mustFail(t, "give one", "thread", "ask", "cache?", "--project", r.Dir, "--preview", "--send")
}

// TestTermJSON: a request shown for approval is the same JSON value,
// with nothing a terminal would act on: not DEL, the 8-bit controls or
// the characters that reorder a line, which JSON leaves as they are.
func TestTermJSON(t *testing.T) {
	text := "a\x7fb\u009b31mc\u009d0;title\u0007d\u202eevil\u2066e\n\tf"
	raw, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		t.Fatal(err)
	}
	shown := termJSON(raw)
	if strings.ContainsFunc(string(shown), termRisky) {
		t.Errorf("shown with risky characters: %q", shown)
	}
	var back map[string]string
	if err := json.Unmarshal(shown, &back); err != nil || back["text"] != text {
		t.Errorf("not the same JSON: %q, %v", back["text"], err)
	}
	if plain := []byte(`{"a":"b"}`); string(termJSON(plain)) != string(plain) {
		t.Errorf("plain JSON changed: %s", termJSON(plain))
	}
}
