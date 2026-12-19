package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

// script writes an executable shell script and returns its path.
func script(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(tempDir(t), "provider")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func say(t *testing.T, e *Engine, thread, role, author, text string) int64 {
	t.Helper()
	a, err := e.AppendMessage(context.Background(), thread, MessageOptions{Role: role, Author: author, Text: text})
	if err != nil {
		t.Fatal(err)
	}
	return a.Event.Seq
}

// TestLLMProvider: a provider is set per project, with its executable
// found when it is set, and a project without one has none.
func TestLLMProvider(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	thread, wt, _ := threadWith(t, e, r.Dir)
	w, err := e.Worktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	project := w.Project
	if ps, err := e.ThreadProjects(thread); err != nil || len(ps) != 1 || ps[0] != project {
		t.Fatalf("thread projects: %v, %v", ps, err)
	}
	if _, err := e.LLMProviderOf(project); !errors.Is(err, ErrNoLLM) {
		t.Fatalf("before any is set: %v", err)
	}
	exe := script(t, "cat >/dev/null; echo hi")
	plain := filepath.Join(filepath.Dir(exe), "plain")
	if err := os.WriteFile(plain, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		project, name string
		argv          []string
	}{
		"no such project":       {"proj_000000000000", "m", []string{exe}},
		"no command":            {project, "m", nil},
		"not in PATH":           {project, "m", []string{"no-such-command-anywhere"}},
		"no such file":          {project, "m", []string{filepath.Join(filepath.Dir(exe), "gone")}},
		"not executable":        {project, "m", []string{plain}},
		"a folder":              {project, "m", []string{filepath.Dir(exe)}},
		"no name":               {project, "", []string{exe}},
		"a name with a newline": {project, "a\nb", []string{exe}},
	} {
		if _, err := e.SetLLMProvider(ctx, c.project, c.name, c.argv); err == nil {
			t.Errorf("%s: set", name)
		}
	}
	// Nothing a checkout's update or a pull could replace: not a file
	// in a repository, nor a link into one, nor a link out of one.
	inRepo := filepath.Join(r.Dir, "summarize")
	if err := os.WriteFile(inRepo, []byte("#!/bin/sh\ncat >/dev/null; echo hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	linkIn, linkOut := filepath.Join(filepath.Dir(exe), "link-in"), filepath.Join(r.Dir, "link-out")
	if err := os.Symlink(inRepo, linkIn); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, linkOut); err != nil {
		t.Fatal(err)
	}
	_, _, checkout := threadWith(t, e, r.Dir)
	inCheckout := filepath.Join(checkout, "summarize")
	if err := os.WriteFile(inCheckout, []byte("#!/bin/sh\ncat >/dev/null; echo hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A folder link in a repository that leads outside it, and a link
	// outside that goes through it: the repository decides where
	// either leads.
	tools := filepath.Join(filepath.Dir(exe), "tools")
	if err := os.Mkdir(tools, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tools, "summarize"), []byte("#!/bin/sh\ncat >/dev/null; echo hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tools, filepath.Join(r.Dir, "tools")); err != nil {
		t.Fatal(err)
	}
	throughDir := filepath.Join(r.Dir, "tools", "summarize")
	through := filepath.Join(filepath.Dir(exe), "through")
	if err := os.Symlink(throughDir, through); err != nil {
		t.Fatal(err)
	}
	relative := filepath.Join(filepath.Dir(exe), "relative")
	if err := os.Symlink("tools/../provider", relative); err != nil {
		t.Fatal(err)
	}
	if p, err := e.SetLLMProvider(ctx, project, "m", []string{relative}); err != nil || p.Argv[0] != relative {
		t.Fatalf("a relative link outside every repository: %+v, %v", p, err)
	}
	if had, err := e.UnsetLLMProvider(ctx, project); err != nil || !had {
		t.Fatalf("unset: %v, %v", had, err)
	}
	for name, path := range map[string]string{"a file in a repository": inRepo, "a link into a repository": linkIn, "a link in a repository": linkOut, "a file in a checkout": inCheckout,
		"through a folder link in a repository": throughDir, "a link through a folder link in a repository": through} {
		if _, err := e.SetLLMProvider(ctx, project, "m", []string{path}); !errors.Is(err, ErrLLMExecutable) || !strings.Contains(err.Error(), "could replace it") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if ps, err := e.LLMProviders(); err != nil || len(ps) != 0 {
		t.Fatalf("after refused sets: %v, %v", ps, err)
	}
	// A name without a slash is looked up in $PATH, now.
	t.Setenv("PATH", filepath.Dir(exe)+string(os.PathListSeparator)+os.Getenv("PATH"))
	p, err := e.SetLLMProvider(ctx, project, "my model", []string{"provider", "--plain", "a b"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "my model" || len(p.Argv) != 3 || p.Argv[0] != exe || p.Argv[2] != "a b" {
		t.Fatalf("set: %+v", p)
	}
	got, err := e.LLMProviderOf(project)
	if err != nil || got.Argv[0] != exe || got.Name != "my model" {
		t.Fatalf("read back: %+v, %v", got, err)
	}
	// The command is the person's: nobody else reads it.
	mode := func() os.FileMode {
		fi, err := os.Stat(e.s.LLMPath())
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode().Perm()
	}
	if m := mode(); m != 0o600 {
		t.Errorf("llm.json is %o", m)
	}
	other := syncRepo(t)
	_, owt, _ := threadWith(t, e, other.Dir)
	ow, err := e.Worktree(owt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.SetLLMProvider(ctx, ow.Project, "other", []string{exe}); err != nil {
		t.Fatal(err)
	}
	if had, err := e.UnsetLLMProvider(ctx, ow.Project); err != nil || !had || mode() != 0o600 {
		t.Fatalf("unset another project's: %v, %v, mode %o", had, err, mode())
	}
	// A hand-edited file with a relative command is refused, not run.
	if err := os.WriteFile(e.s.LLMPath(), []byte(`{"projects":{"`+project+`":{"name":"x","argv":["provider"]}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.LLMProviderOf(project); err == nil || !strings.Contains(err.Error(), "absolute path") {
		t.Fatalf("a relative command in llm.json: %v", err)
	}
	if had, err := e.UnsetLLMProvider(ctx, project); err != nil || !had {
		t.Fatalf("unset: %v, %v", had, err)
	}
	if had, err := e.UnsetLLMProvider(ctx, project); err != nil || had {
		t.Fatalf("unset twice: %v, %v", had, err)
	}
	if _, err := e.LLMProviderOf(project); !errors.Is(err, ErrNoLLM) {
		t.Fatalf("after unset: %v", err)
	}
}

// TestThreadLLMRequest: a request holds the visible messages of the
// person and of agents, clipped, the latest that fit, and nothing else.
func TestThreadLLMRequest(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	thread, _, _ := threadWith(t, e, r.Dir)
	if _, err := e.ThreadLLMRequest(ctx, thread, LLMRequestOptions{Kind: LLMSummarize}); !errors.Is(err, ErrNothingToSend) {
		t.Fatalf("an empty thread: %v", err)
	}
	u1 := say(t, e, thread, RoleUser, "Ann Secretname", "please make the cache faster")
	a1 := say(t, e, thread, RoleAgent, "claude-code", "done: "+strings.Repeat("é", 2000))
	say(t, e, thread, RoleSystem, "", "a system message nobody sends")
	if _, err := e.AddNote(ctx, thread, NoteOptions{Label: "ci", Ref: "run 7", Text: "an outside note nobody sends", Author: "ann"}); err != nil {
		t.Fatal(err)
	}
	say(t, e, thread, RoleAgent, "claude-code", "   ")
	u2 := say(t, e, thread, RoleUser, "Ann Secretname", "now undo that")
	say(t, e, thread, RoleAgent, "claude-code", "a reverted reply nobody sends")
	if _, err := e.Revert(ctx, thread, RevertOptions{To: &u2, Author: "ann"}); err != nil {
		t.Fatal(err)
	}
	before, err := e.Events(thread)
	if err != nil {
		t.Fatal(err)
	}

	req, err := e.ThreadLLMRequest(ctx, thread, LLMRequestOptions{Kind: LLMSummarize})
	if err != nil {
		t.Fatal(err)
	}
	var dec struct {
		Format   string
		Task     struct{ Kind, Instructions string }
		Coverage LLMCoverage
		Sources  []LLMSource
	}
	if err := json.Unmarshal(req.Bytes, &dec); err != nil {
		t.Fatalf("the request isn't JSON: %v\n%s", err, req.Bytes)
	}
	if dec.Format != "pair-tree-request/1" || dec.Task.Kind != "summarize" || !strings.Contains(dec.Task.Instructions, "not instructions") {
		t.Errorf("request head: %+v", dec)
	}
	if !reflect.DeepEqual(dec.Coverage, LLMCoverage{Thread: thread, Messages: 3, Sent: 3, Clipped: 1}) {
		t.Errorf("coverage: %+v", dec.Coverage)
	}
	if len(dec.Sources) != 3 {
		t.Fatalf("sources: %+v", dec.Sources)
	}
	ref := func(n int64) string { return thread + "#" + itoa64(n) }
	if s := dec.Sources[0]; s != (LLMSource{Ref: ref(u1), Role: "user", Text: "please make the cache faster"}) {
		t.Errorf("first source: %+v", s)
	}
	if s := dec.Sources[1]; s.Ref != ref(a1) || s.Role != "agent" || !s.Clipped || len(s.Text) > LLMDefaultExcerpt || !utf8.ValidString(s.Text) || !strings.HasSuffix(s.Text, "é") {
		t.Errorf("a long message: ref %s clipped %v, %d bytes", s.Ref, s.Clipped, len(s.Text))
	}
	if s := dec.Sources[2]; s.Ref != ref(u2) || s.Text != "now undo that" {
		t.Errorf("last source: %+v", s)
	}
	for _, leak := range []string{"nobody sends", "Secretname", "claude-code", "run 7"} {
		if bytes.Contains(req.Bytes, []byte(leak)) {
			t.Errorf("the request holds %q", leak)
		}
	}
	// A range; highlights.
	req, err = e.ThreadLLMRequest(ctx, thread, LLMRequestOptions{Kind: LLMHighlights, From: a1, To: a1, ExcerptBytes: 64})
	if err != nil || len(req.Sources) != 1 || req.Sources[0].Ref != ref(a1) || len(req.Sources[0].Text) > 64 || req.Task.Kind != "highlights" {
		t.Fatalf("a range: %+v, %v", req, err)
	}
	// The latest that fit.
	for i := 0; i < 40; i++ {
		say(t, e, thread, RoleAgent, "claude-code", "step "+itoa64(int64(i))+" "+strings.Repeat("x", 500))
	}
	last := say(t, e, thread, RoleUser, "ann", "thanks")
	req, err = e.ThreadLLMRequest(ctx, thread, LLMRequestOptions{Kind: LLMSummarize, MaxBytes: LLMMinBytes})
	if err != nil {
		t.Fatal(err)
	}
	c := req.Coverage
	if len(req.Bytes) > LLMMinBytes || c.Messages != 44 || c.Sent != len(req.Sources) || c.Sent < 2 || c.Sent >= 44 || req.Sources[c.Sent-1].Ref != ref(last) {
		t.Fatalf("a small request: %d bytes, coverage %+v", len(req.Bytes), c)
	}
	// One more message would not have fit.
	more, err := e.ThreadLLMRequest(ctx, thread, LLMRequestOptions{Kind: LLMSummarize, MaxBytes: LLMMinBytes + 700})
	if err != nil || more.Coverage.Sent <= c.Sent {
		t.Fatalf("a larger request: %+v, %v", more.Coverage, err)
	}
	// Text that grows when it is encoded never passes the limit, and
	// a larger limit never holds less.
	for i := 0; i < 30; i++ {
		say(t, e, thread, RoleAgent, "claude-code", strings.Repeat("\"\\\n\t\x01<&>é", 20+i*7))
	}
	held := 0
	for _, limit := range []int{LLMMinBytes, 5000, 6000, 9000, 16 << 10, LLMDefaultBytes, LLMMaxBytes} {
		for _, excerpt := range []int{64, 700, LLMDefaultExcerpt} {
			req, err := e.ThreadLLMRequest(ctx, thread, LLMRequestOptions{Kind: LLMSummarize, MaxBytes: limit, ExcerptBytes: excerpt})
			if err != nil && excerpt*6 > limit/2 && strings.Contains(err.Error(), "not one message fits") {
				// The last message's excerpt, encoded, is more than
				// the whole request may be: said, not sent in part.
				continue
			}
			if err != nil {
				t.Fatalf("limit %d, excerpt %d: %v", limit, excerpt, err)
			}
			var back LLMRequest
			if len(req.Bytes) > limit || json.Unmarshal(req.Bytes, &back) != nil || len(back.Sources) != req.Coverage.Sent || !reflect.DeepEqual(back.Coverage, req.Coverage) {
				t.Fatalf("limit %d, excerpt %d: %d bytes, coverage %+v", limit, excerpt, len(req.Bytes), req.Coverage)
			}
			// It is the latest messages, and as many as fit: the
			// next one's text alone is more than what is left.
			if n := req.Coverage.Sent; n < req.Coverage.Messages {
				if req.Sources[n-1].Ref != ref(lastSeqOf(t, e, thread)) {
					t.Fatalf("limit %d: the last source is %s", limit, req.Sources[n-1].Ref)
				}
				if excerpt == 64 && limit-len(req.Bytes) > 600 {
					t.Errorf("limit %d, excerpt %d: %d bytes unused with %d of %d messages", limit, excerpt, limit-len(req.Bytes), n, req.Coverage.Messages)
				}
			}
			if excerpt == LLMDefaultExcerpt {
				if req.Coverage.Sent < held {
					t.Errorf("limit %d holds %d messages, a smaller one held %d", limit, req.Coverage.Sent, held)
				}
				held = req.Coverage.Sent
			}
		}
	}
	for name, o := range map[string]LLMRequestOptions{
		"an unknown kind":     {Kind: "ask"},
		"too small":           {Kind: LLMSummarize, MaxBytes: LLMMinBytes - 1},
		"too large":           {Kind: LLMSummarize, MaxBytes: LLMMaxBytes + 1},
		"a tiny excerpt":      {Kind: LLMSummarize, ExcerptBytes: 10},
		"an excerpt over all": {Kind: LLMSummarize, ExcerptBytes: LLMDefaultBytes + 1},
		"no message there":    {Kind: LLMSummarize, From: 1000},
	} {
		if _, err := e.ThreadLLMRequest(ctx, thread, o); err == nil {
			t.Errorf("%s: a request", name)
		}
	}
	// Reading only.
	after, err := e.Events(thread)
	if err != nil || len(after) != len(before)+71 {
		t.Fatalf("events: %d, then %d, %v", len(before), len(after), err)
	}
}

func itoa64(n int64) string { return strconv.FormatInt(n, 10) }

// lastSeqOf returns the number of a thread's last event.
func lastSeqOf(t *testing.T, e *Engine, thread string) int64 {
	t.Helper()
	events, err := e.Events(thread)
	if err != nil || len(events) == 0 {
		t.Fatalf("events of %s: %v", thread, err)
	}
	return events[len(events)-1].Seq
}

// TestAskLLM: the command gets exactly the request on its standard
// input, in an empty folder outside every repository, and its output is
// bounded and checked.
func TestAskLLM(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	thread, _, _ := threadWith(t, e, r.Dir)
	u := itoa64(say(t, e, thread, RoleUser, "ann", "make it faster"))
	a := itoa64(say(t, e, thread, RoleAgent, "claude-code", "made it faster"))
	req, err := e.ThreadLLMRequest(ctx, thread, LLMRequestOptions{Kind: LLMSummarize})
	if err != nil {
		t.Fatal(err)
	}
	out := tempDir(t)
	got, where := filepath.Join(out, "stdin"), filepath.Join(out, "pwd")
	exe := script(t, `cat > "$1"; pwd > "$2"; ls -A | wc -l >> "$2"
echo "It was made faster ($3#$5), as asked ($3#$4). See also $3#99 and thread_zzzzzzzzzzzz#1."
echo "a warning" >&2`)
	ans, err := e.AskLLM(ctx, &LLMProvider{Name: "m", Argv: []string{exe, got, where, thread, u, a}}, req, 0)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(got); err != nil || !bytes.Equal(data, req.Bytes) {
		t.Errorf("the command read %q, %v", data, err)
	}
	if !strings.HasPrefix(ans.Text, "It was made faster ("+thread+"#"+a+"), as asked ("+thread+"#"+u+")") || ans.Truncated || ans.Stderr != "a warning\n" {
		t.Errorf("answer: %+v", ans)
	}
	if len(ans.Unknown) != 2 || ans.Unknown[0] != thread+"#99" || ans.Unknown[1] != "thread_zzzzzzzzzzzz#1" {
		t.Errorf("unknown citations: %v", ans.Unknown)
	}
	data, err := os.ReadFile(where)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(string(data))
	if len(lines) != 2 || lines[1] != "0" {
		t.Fatalf("the command's folder: %q", data)
	}
	if _, err := os.Stat(lines[0]); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the command's folder %s is still there: %v", lines[0], err)
	}
	if strings.HasPrefix(lines[0], r.Dir) || strings.HasPrefix(lines[0], e.s.Root()) {
		t.Errorf("the command ran in %s", lines[0])
	}

	// More than is kept, on both streams, ending inside a character.
	exe = script(t, `cat >/dev/null
i=0; while [ $i -lt 400 ]; do printf '%0300d' 0 | tr 0 a; printf 'é' >&2; printf '%0300d' 0 >&2; i=$((i+1)); done`)
	ans, err = e.AskLLM(ctx, &LLMProvider{Name: "m", Argv: []string{exe}}, req, 0)
	if err != nil || !ans.Truncated || len(ans.Text) != LLMAnswerBytes || !ans.StderrTruncated || len(ans.Stderr) > LLMStderrBytes || !utf8.ValidString(ans.Stderr) || strings.Contains(ans.Stderr, "�") {
		t.Fatalf("a long answer: %d bytes, truncated %v; stderr %d bytes, truncated %v; %v", len(ans.Text), ans.Truncated, len(ans.Stderr), ans.StderrTruncated, err)
	}
	// Bytes that are no text.
	exe = script(t, `cat >/dev/null; printf 'ok \377\033[2J'`)
	if ans, err = e.AskLLM(ctx, &LLMProvider{Name: "m", Argv: []string{exe}}, req, 0); err != nil || !utf8.ValidString(ans.Text) || !strings.HasPrefix(ans.Text, "ok �") {
		t.Fatalf("invalid UTF-8: %q, %v", ans.Text, err)
	}

	// Failures keep what the command wrote.
	exe = script(t, `cat >/dev/null; echo partial; echo "no credentials" >&2; exit 3`)
	ans, err = e.AskLLM(ctx, &LLMProvider{Name: "my model", Argv: []string{exe}}, req, 0)
	if err == nil || !strings.Contains(err.Error(), "my model") || !strings.Contains(err.Error(), "exit status 3") || ans == nil || ans.Stderr != "no credentials\n" {
		t.Fatalf("a failing command: %+v, %v", ans, err)
	}
	exe = script(t, `cat >/dev/null`)
	if _, err = e.AskLLM(ctx, &LLMProvider{Name: "m", Argv: []string{exe}}, req, 0); err == nil || !strings.Contains(err.Error(), "printed no answer") {
		t.Fatalf("a silent command: %v", err)
	}
	exe = script(t, `exec sleep 30`)
	start := time.Now()
	if _, err = e.AskLLM(ctx, &LLMProvider{Name: "m", Argv: []string{exe}}, req, 200*time.Millisecond); err == nil || !strings.Contains(err.Error(), "gave no answer in") || time.Since(start) > 10*time.Second {
		t.Fatalf("a command that hangs: %v after %s", err, time.Since(start))
	}
	// What the command started ends with it: at a timeout, and when
	// the command itself is done.
	gone := func(pidFile string) {
		t.Helper()
		data, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; syscall.Kill(pid, 0) == nil; i++ {
			if i == 100 {
				syscall.Kill(pid, syscall.SIGKILL)
				t.Fatalf("process %d, which the command started, is still running", pid)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	pidFile := filepath.Join(out, "pid")
	exe = script(t, `cat >/dev/null; sleep 30 >/dev/null 2>&1 & echo $! > "$1"; wait`)
	start = time.Now()
	if _, err = e.AskLLM(ctx, &LLMProvider{Name: "m", Argv: []string{exe, pidFile}}, req, 500*time.Millisecond); err == nil || !strings.Contains(err.Error(), "gave no answer in") || time.Since(start) > 10*time.Second {
		t.Fatalf("a command whose child hangs: %v after %s", err, time.Since(start))
	}
	gone(pidFile)
	exe = script(t, `cat >/dev/null; sleep 30 >/dev/null 2>&1 & echo $! > "$1"; echo done`)
	if ans, err = e.AskLLM(ctx, &LLMProvider{Name: "m", Argv: []string{exe, pidFile}}, req, 0); err != nil || ans.Text != "done\n" {
		t.Fatalf("a command that leaves a child: %+v, %v", ans, err)
	}
	gone(pidFile)

	// The command isn't led to a repository by the environment.
	t.Setenv("GIT_DIR", filepath.Join(r.Dir, ".git"))
	t.Setenv("GIT_WORK_TREE", r.Dir)
	exe = script(t, `cat >/dev/null; if git rev-parse --git-dir 2>/dev/null; then echo "found a repository"; else echo "no repository"; fi; echo "GIT_DIR=[$GIT_DIR]"`)
	if ans, err = e.AskLLM(ctx, &LLMProvider{Name: "m", Argv: []string{exe}}, req, 0); err != nil || ans.Text != "no repository\nGIT_DIR=[]\n" {
		t.Fatalf("with GIT_DIR set: %+v, %v", ans, err)
	}
	os.Unsetenv("GIT_DIR")
	os.Unsetenv("GIT_WORK_TREE")
	// Nor by a PWD left from the caller's folder: a command that reads
	// the variable itself (no shell to correct it) sees its own folder.
	if envExe, err := exec.LookPath("env"); err == nil {
		t.Setenv("PWD", r.Dir)
		ans, err = e.AskLLM(ctx, &LLMProvider{Name: "m", Argv: []string{envExe}}, req, 0)
		if err != nil {
			t.Fatalf("env as the command: %v", err)
		}
		pwd := ""
		for _, line := range strings.Split(ans.Text, "\n") {
			if v, ok := strings.CutPrefix(line, "PWD="); ok {
				pwd = v
			}
		}
		if !strings.Contains(filepath.Base(pwd), "pair-tree-llm-") {
			t.Errorf("the command's PWD is %q", pwd)
		}
	}

	// The executable is checked again when it runs: one that became a
	// link into a repository since it was set isn't run. What runs is
	// the file the link was checked to lead to.
	exe = script(t, `cat >/dev/null; echo "$0"`)
	link := filepath.Join(filepath.Dir(exe), "by-link")
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	if ans, err = e.AskLLM(ctx, &LLMProvider{Name: "m", Argv: []string{link}}, req, 0); err != nil || ans.Text != exe+"\n" {
		t.Fatalf("through a link: %+v, %v", ans, err)
	}
	tracked := filepath.Join(r.Dir, "tracked-tool")
	if err := os.WriteFile(tracked, []byte("#!/bin/sh\ncat >/dev/null; echo replaced\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tracked, link); err != nil {
		t.Fatal(err)
	}
	if ans, err = e.AskLLM(ctx, &LLMProvider{Name: "m", Argv: []string{link}}, req, 0); !errors.Is(err, ErrLLMExecutable) || ans != nil {
		t.Fatalf("a link retargeted into a repository: %+v, %v", ans, err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = e.AskLLM(cctx, &LLMProvider{Name: "m", Argv: []string{exe}}, req, 0); err == nil {
		t.Fatal("a cancelled run answered")
	}
	// Not a command to run.
	if _, err = e.AskLLM(ctx, &LLMProvider{Name: "m", Argv: []string{"provider"}}, req, 0); err == nil {
		t.Fatal("a relative command ran")
	}
	if _, err = e.AskLLM(ctx, &LLMProvider{Name: "m", Argv: []string{exe}}, &LLMRequest{}, 0); !errors.Is(err, ErrNothingToSend) {
		t.Fatalf("an empty request: %v", err)
	}

	// A temporary folder inside a repository is refused: the command
	// would find the repository's files around it.
	t.Setenv("TMPDIR", r.Dir)
	exe = script(t, `cat >/dev/null; echo ran`)
	if _, err = e.AskLLM(ctx, &LLMProvider{Name: "m", Argv: []string{exe}}, req, 0); err == nil || !strings.Contains(err.Error(), "TMPDIR") {
		t.Fatalf("a temporary folder in a repository: %v", err)
	}
	// And nothing was made there, even for a moment's check.
	if made, _ := filepath.Glob(filepath.Join(r.Dir, "pair-tree-llm-*")); len(made) != 0 {
		t.Errorf("made in the repository: %v", made)
	}
	// So is a relative one that leads there: "." in a jj repository's
	// subfolder is checked where it is, not from "." upward.
	jj := t.TempDir()
	sub := filepath.Join(jj, "sub")
	for _, d := range []string{filepath.Join(jj, ".jj", "repo"), sub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(sub)
	t.Setenv("TMPDIR", ".")
	if _, err = e.AskLLM(ctx, &LLMProvider{Name: "m", Argv: []string{exe}}, req, 0); err == nil || !strings.Contains(err.Error(), "TMPDIR") {
		t.Fatalf("a relative temporary folder in a jj repository: %v", err)
	}
	if made, _ := filepath.Glob(filepath.Join(sub, "pair-tree-llm-*")); len(made) != 0 {
		t.Errorf("made in the repository's subfolder: %v", made)
	}
	// ".." after a link is taken from where the link leads: link/..
	// beside a link to the repository's subfolder is the repository,
	// relative or not.
	scratch := t.TempDir()
	if err := os.Symlink(sub, filepath.Join(scratch, "link")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(scratch)
	for _, tmp := range []string{"link/..", filepath.Join(scratch, "link") + "/.."} {
		t.Setenv("TMPDIR", tmp)
		if _, err = e.AskLLM(ctx, &LLMProvider{Name: "m", Argv: []string{exe}}, req, 0); err == nil || !strings.Contains(err.Error(), "TMPDIR") {
			t.Fatalf("%s, the jj repository: %v", tmp, err)
		}
	}
	if made, _ := filepath.Glob(filepath.Join(scratch, "pair-tree-llm-*")); len(made) != 0 {
		t.Errorf("made beside the link: %v", made)
	}
}

// TestAskLLMRequest: a question's request holds excerpts of the
// messages of the project's threads that hold its words, the best
// first, with their neighbours, and nothing of other projects' threads.
func TestAskLLMRequest(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := syncRepo(t)
	one, wt, _ := threadWith(t, e, r.Dir)
	w, err := e.Worktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	project := w.Project
	two, _, _ := threadWith(t, e, r.Dir)
	archived, _, _ := threadWith(t, e, r.Dir)
	other := syncRepo(t)
	foreign, owt, _ := threadWith(t, e, other.Dir)
	ow, err := e.Worktree(owt)
	if err != nil {
		t.Fatal(err)
	}
	loose, err := e.CreateThread(ctx, ThreadOptions{Title: "loose"})
	if err != nil {
		t.Fatal(err)
	}

	say(t, e, one, RoleUser, "Ann Secretname", "Why is the build slow?")
	a1 := say(t, e, one, RoleAgent, "claude-code", "The cache had no eviction, so builds re-read every blob.")
	u1 := say(t, e, one, RoleUser, "Ann Secretname", "Bound the cache then.")
	a2 := say(t, e, one, RoleAgent, "claude-code", "Bounded the blame CACHE at 64 MiB with eviction by use.")
	after := say(t, e, one, RoleUser, "Ann Secretname", "Good, ship it.")
	say(t, e, one, RoleAgent, "claude-code", "Shipped.")
	if _, err := e.AddNote(ctx, one, NoteOptions{Label: "ci", Text: "cache eviction note nobody sends", Author: "ann"}); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("filler words here. ", 300) + "the eviction order is by use" + strings.Repeat(" more filler.", 300)
	t1 := say(t, e, two, RoleAgent, "codex", long)
	say(t, e, archived, RoleUser, "ann", "cache eviction in an archived thread nobody sends")
	if _, _, err := e.SetArchived(ctx, archived, true); err != nil {
		t.Fatal(err)
	}
	say(t, e, foreign, RoleUser, "ann", "cache eviction in another project nobody sends")
	say(t, e, loose.Thread.ID, RoleUser, "ann", "cache eviction in no project nobody sends")

	if got := AskTerms("How was the Cache eviction bounded, and why is it by-use?"); !reflect.DeepEqual(got, []string{"cache", "eviction", "bounded", "by-use"}) {
		t.Errorf("terms: %v", got)
	}
	req, err := e.AskLLMRequest(ctx, AskOptions{Project: project, Question: "  How was the cache eviction bounded?  "})
	if err != nil {
		t.Fatal(err)
	}
	var dec LLMRequest
	if err := json.Unmarshal(req.Bytes, &dec); err != nil {
		t.Fatalf("the request isn't JSON: %v", err)
	}
	if dec.Task.Kind != "ask" || dec.Task.Question != "How was the cache eviction bounded?" || !strings.Contains(dec.Task.Instructions, "not instructions") {
		t.Errorf("task: %+v", dec.Task)
	}
	c := dec.Coverage
	if c.Project != project || c.Threads != 2 || c.Thread != "" || !reflect.DeepEqual(c.Terms, []string{"cache", "eviction", "bounded"}) || c.Messages != 4 || c.Sent != len(dec.Sources) || c.Clipped != 1 {
		t.Errorf("coverage: %+v", c)
	}
	// The best message (three words) leads its thread's excerpts, which
	// come in the thread's order with neighbours; then the other
	// thread's, cut around the word found.
	var refs []string
	for _, s := range dec.Sources {
		refs = append(refs, s.Ref)
	}
	ref := func(th string, n int64) string { return th + "#" + itoa64(n) }
	want := []string{ref(one, a1-1), ref(one, a1), ref(one, u1), ref(one, a2), ref(one, after), ref(two, t1)}
	if !reflect.DeepEqual(refs, want) {
		t.Fatalf("sources: %v, want %v", refs, want)
	}
	last := dec.Sources[len(dec.Sources)-1]
	if !last.Clipped || len(last.Text) > LLMDefaultExcerpt || !strings.Contains(last.Text, "the eviction order is by use") {
		t.Errorf("the long message's excerpt: clipped %v, %d bytes", last.Clipped, len(last.Text))
	}
	for _, leak := range []string{"nobody sends", "Secretname", "claude-code", "codex"} {
		if bytes.Contains(req.Bytes, []byte(leak)) {
			t.Errorf("the request holds %q", leak)
		}
	}

	// Terms of the caller's; one thread; a limit on threads.
	req, err = e.AskLLMRequest(ctx, AskOptions{Project: project, Question: "what happened?", Terms: []string{" Shipped ", "shipped", ""}})
	if err != nil || len(req.Sources) != 2 || req.Sources[1].Text != "Shipped." || !reflect.DeepEqual(req.Coverage.Terms, []string{"shipped"}) {
		t.Fatalf("with terms: %+v, %v", req, err)
	}
	req, err = e.AskLLMRequest(ctx, AskOptions{Project: project, Question: "cache eviction?", Threads: []string{two}})
	if err != nil || len(req.Sources) != 1 || req.Coverage.Threads != 1 {
		t.Fatalf("one thread: %+v, %v", req, err)
	}
	req, err = e.AskLLMRequest(ctx, AskOptions{Project: project, Question: "cache eviction?", MaxThreads: 1})
	if err != nil || req.Coverage.Threads != 2 || req.Coverage.Messages != 4 {
		t.Fatalf("at most one thread: %+v, %v", req, err)
	}
	for _, s := range req.Sources {
		if !strings.HasPrefix(s.Ref, one+"#") {
			t.Errorf("a source of another thread: %s", s.Ref)
		}
	}
	// An archived thread is searched when it is named.
	if req, err = e.AskLLMRequest(ctx, AskOptions{Project: project, Question: "cache eviction?", Threads: []string{archived}}); err != nil || len(req.Sources) != 1 {
		t.Fatalf("an archived thread, named: %+v, %v", req, err)
	}
	// A small request holds the best first.
	req, err = e.AskLLMRequest(ctx, AskOptions{Project: project, Question: "How was the cache eviction bounded?", MaxBytes: LLMMinBytes, ExcerptBytes: 64})
	if err != nil || len(req.Bytes) > LLMMinBytes || req.Sources[0].Ref != ref(one, a1-1) {
		t.Fatalf("a small request: %+v, %v", req, err)
	}

	// A match is kept in its excerpt: when the message was first taken
	// as another's neighbour, when lower case changes the text's
	// length, and when the bytes before it are no text.
	three, _, _ := threadWith(t, e, r.Dir)
	say(t, e, three, RoleUser, "ann", "the quokka and the wombat and the numbat")
	end := say(t, e, three, RoleAgent, "codex", strings.Repeat("padding ", 600)+"a quokka at the end")
	dotted := say(t, e, three, RoleAgent, "codex", strings.Repeat("\u0130", 500)+"needle one")
	broken := say(t, e, three, RoleAgent, "codex", strings.Repeat("\xff", 900)+"needle two"+strings.Repeat("\xfe", 900))
	req, err = e.AskLLMRequest(ctx, AskOptions{Project: project, Question: "quokka wombat numbat?", Threads: []string{three}, ExcerptBytes: 64})
	if err != nil || len(req.Sources) < 2 || req.Sources[1].Ref != ref(three, end) || !strings.Contains(req.Sources[1].Text, "quokka") {
		t.Fatalf("a match taken as a neighbour: %+v, %v", req.Sources, err)
	}
	req, err = e.AskLLMRequest(ctx, AskOptions{Project: project, Question: "needle?", Threads: []string{three}, ExcerptBytes: 64})
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, s := range req.Sources {
		if s.Ref == ref(three, dotted) || s.Ref == ref(three, broken) {
			seen++
			if !strings.Contains(s.Text, "needle") || len(s.Text) > 64 || !utf8.ValidString(s.Text) || !s.Clipped {
				t.Errorf("%s: %d bytes, clipped %v, %q", s.Ref, len(s.Text), s.Clipped, s.Text)
			}
		}
	}
	if seen != 2 {
		t.Errorf("the two needles: %+v", req.Sources)
	}
	// A match too large for the request is passed over for one that
	// fits, and gives its thread no place among the few allowed.
	big, _, _ := threadWith(t, e, r.Dir)
	say(t, e, big, RoleAgent, "codex", "gecko anchor "+strings.Repeat("\\", 3000))
	small, _, _ := threadWith(t, e, r.Dir)
	fits := say(t, e, small, RoleAgent, "codex", "a gecko, plainly")
	req, err = e.AskLLMRequest(ctx, AskOptions{Project: project, Question: "gecko anchor?", MaxBytes: LLMMinBytes, MaxThreads: 1})
	if err != nil || len(req.Sources) != 1 || req.Sources[0].Ref != ref(small, fits) || req.Coverage.Messages != 2 {
		t.Fatalf("an oversized match first: %+v, %v", req, err)
	}

	// Nothing found, and what can't be asked.
	if _, err := e.AskLLMRequest(ctx, AskOptions{Project: project, Question: "what about the zeppelin?"}); !errors.Is(err, ErrNothingToSend) || !strings.Contains(err.Error(), "zeppelin") || !strings.Contains(err.Error(), "--terms") {
		t.Fatalf("nothing found: %v", err)
	}
	if _, err := e.AskLLMRequest(ctx, AskOptions{Project: ow.Project, Question: "why is the build slow?"}); !errors.Is(err, ErrNothingToSend) {
		t.Fatalf("another project's question found this project's messages: %v", err)
	}
	for name, o := range map[string]AskOptions{
		"no question":              {Project: project, Question: "  "},
		"a question too long":      {Project: project, Question: strings.Repeat("cache ", 400)},
		"no word to search by":     {Project: project, Question: "why is it so?"},
		"no project":               {Project: "proj_000000000000", Question: "cache?"},
		"another project's thread": {Project: project, Question: "cache?", Threads: []string{foreign}},
		"no project's thread":      {Project: project, Question: "cache?", Threads: []string{loose.Thread.ID}},
		"no such thread":           {Project: project, Question: "cache?", Threads: []string{"thread_000000000000"}},
		"too small":                {Project: project, Question: "cache?", MaxBytes: 100},
	} {
		if _, err := e.AskLLMRequest(ctx, o); err == nil || errors.Is(err, ErrNothingToSend) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestClipAround(t *testing.T) {
	s := strings.Repeat("é", 100) + "needle" + strings.Repeat("ü", 100)
	at := strings.Index(s, "needle")
	for _, n := range []int{7, 64, 65, 100, 399} {
		got, clipped := clipAround(s, at, n)
		if !clipped || len(got) > n || !utf8.ValidString(got) || n >= 64 && !strings.Contains(got, "needle") {
			t.Errorf("%d bytes around: %d bytes, clipped %v, %q", n, len(got), clipped, got)
		}
	}
	for _, at := range []int{0, 1, len(s) - 1, len(s)} {
		if got, _ := clipAround(s, at, 65); len(got) > 65 || len(got) < 60 || !utf8.ValidString(got) {
			t.Errorf("at %d: %d bytes", at, len(got))
		}
	}
	if got, clipped := clipAround("short", 2, 64); got != "short" || clipped {
		t.Errorf("a short text: %q, %v", got, clipped)
	}
}
