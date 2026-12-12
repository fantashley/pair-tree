package cli

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/gittest"
)

// TestServeCLI: serve prints a URL with its token, serves PairDB
// read-only on 127.0.0.1 until its context ends, and refuses another
// address; it makes nothing in a folder that holds no PairDB.
func TestServeCLI(t *testing.T) {
	home := gittest.Setup(t)
	r := repo(t)
	t.Chdir(r.Dir)
	mustRun(t, "adopt")
	r.Write("main.go", "package main\n\n// by a person\n", 0o644)
	mustRun(t, "sync", "--author", "Ashley")

	mustFail(t, "loopback", "serve", "--addr", "0.0.0.0:0")
	mustFail(t, "loopback", "serve", "--addr", "[::1]:0")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pr, pw := io.Pipe()
	var errb bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- Execute(ctx, []string{"serve"}, pw, &errb)
		pw.Close()
	}()
	line, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil {
		t.Fatalf("no URL: %v (%s)", err, errb.String())
	}
	go io.Copy(io.Discard, pr)
	url := strings.TrimSpace(line)
	if !strings.HasPrefix(url, "http://127.0.0.1:") || !strings.HasSuffix(url, "/") || len(url) < 60 {
		t.Fatalf("URL %q", url)
	}
	get := func(u string) (int, string) {
		t.Helper()
		res, err := http.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(body)
	}
	status, body := get(url)
	if status != 200 || !strings.Contains(body, filepath.Base(r.Dir)) {
		t.Errorf("projects: %d\n%s", status, body)
	}
	// The project's worktree, its file, with the person's line.
	project, _, _ := strings.Cut(strings.SplitAfter(body, `<h2><a href="`)[1], `"`)
	_, pbody := get("http://" + strings.Split(url, "/")[2] + project)
	wt, _, _ := strings.Cut(strings.SplitAfter(pbody, "/w/")[1], "/")
	status, body = get(url + "w/" + wt + "/file?path=main.go")
	if status != 200 || !strings.Contains(body, "// by a person") || !strings.Contains(body, "Ashley") {
		t.Errorf("file: %d\n%s", status, body)
	}
	if status, _ := get(strings.TrimSuffix(url, "/") + "x/"); status != 404 {
		t.Errorf("a wrong token: %d", status)
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("serve exited %d: %s", code, errb.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve didn't stop")
	}
	if !strings.Contains(errb.String(), home) {
		t.Errorf("stderr %q doesn't name PairDB", errb.String())
	}

	// --open: the server answers while the opener still runs, and the
	// opener is given a private file that leads to the URL, never the
	// URL.
	bin := t.TempDir()
	seen := filepath.Join(bin, "seen")
	script := "#!/bin/sh\nprintf '%s' \"$1\" > " + seen + ".arg\ncat \"$1\" > " + seen + "\nexec sleep 20\n"
	for _, name := range []string{"xdg-open", "open"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	pr2, pw2 := io.Pipe()
	done2 := make(chan int, 1)
	go func() {
		done2 <- Execute(ctx2, []string{"serve", "--open"}, pw2, io.Discard)
		pw2.Close()
	}()
	line, err = bufio.NewReader(pr2).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	go io.Copy(io.Discard, pr2)
	url = strings.TrimSpace(line)
	var page []byte
	for range 100 {
		if page, err = os.ReadFile(seen); err == nil && len(page) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	arg, _ := os.ReadFile(seen + ".arg")
	if !strings.Contains(string(page), url) || strings.Contains(string(arg), "127.0.0.1") {
		t.Errorf("the opener got %q holding %q", arg, page)
	}
	if fi, err := os.Stat(string(arg)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the opener's file: %v %v", fi, err)
	}
	if status, _ := get(url); status != 200 {
		t.Errorf("while the opener runs: %d", status)
	}
	cancel2()
	select {
	case code := <-done2:
		if code != 0 {
			t.Errorf("serve --open exited %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve didn't stop while its opener ran")
	}
	if _, err := os.Stat(string(arg)); !os.IsNotExist(err) {
		t.Errorf("the opener's file is still there: %v", err)
	}

	// A folder with no PairDB: an error, and nothing made.
	empty := filepath.Join(t.TempDir(), "none")
	t.Setenv("PAIRTREE_HOME", empty)
	mustFail(t, "opening PairDB", "serve")
	if _, err := os.Stat(empty); !os.IsNotExist(err) {
		t.Errorf("serve made %s: %v", empty, err)
	}
}
