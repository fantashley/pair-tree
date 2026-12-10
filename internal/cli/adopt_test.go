package cli

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/store"
)

// snapshot returns every file and folder below root with its size, mode
// and modification time, or nil if root doesn't exist.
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
		out[p] = fmt.Sprintf("%d %v %v", fi.Size(), fi.Mode(), fi.ModTime().UnixNano())
		return nil
	})
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// checkOnly runs adopt --check and checks its exit code and that it
// wrote nothing to PairDB.
func checkOnly(t *testing.T, home string, want int, args ...string) string {
	t.Helper()
	before := snapshot(t, home)
	code, out, errs := run(t, append([]string{"adopt", "--check"}, args...)...)
	if code != want || errs != "" {
		t.Errorf("adopt --check %v: exit %d (want %d)\nstdout: %s\nstderr: %s", args, code, want, out, errs)
	}
	if after := snapshot(t, home); !maps.Equal(before, after) {
		t.Errorf("adopt --check changed PairDB:\n%v\n%v", before, after)
	}
	return out
}

func TestAdoptCLI(t *testing.T) {
	home := gittest.Setup(t)
	r := repo(t)
	r.Write("wip.txt", "uncommitted\n", 0o644)

	// No PairDB yet: not a checkout, and the check doesn't make one.
	out := checkOnly(t, home, ExitNotCheckout, r.Dir)
	if !strings.Contains(out, "is not a checkout") {
		t.Errorf("check: %q", out)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("the check made PairDB: %v", err)
	}

	out, _ = mustRun(t, "adopt", r.Dir)
	if !strings.HasPrefix(out, "adopted "+r.Dir+" as checkout co_") {
		t.Errorf("adopt: %q", out)
	}
	out = checkOnly(t, home, 0, r.Dir)
	if !strings.HasPrefix(out, r.Dir+" is checkout co_") {
		t.Errorf("check: %q", out)
	}

	// Again: nothing to do.
	t.Chdir(r.Dir)
	out, _ = mustRun(t, "adopt")
	if !strings.Contains(out, "is already checkout") || !strings.Contains(out, "nothing to do") {
		t.Errorf("adopt again: %q", out)
	}
	out, _ = mustRun(t, "--json", "adopt")
	var a engine.Adopted
	if err := json.Unmarshal([]byte(out), &a); err != nil {
		t.Fatal(err)
	}
	if !a.Existing || a.Resumed || a.Checkout.Path != r.Dir || len(a.Worktree.Checkouts) != 1 {
		t.Errorf("adopt --json: %+v", a)
	}
	var st engine.AdoptState
	if err := json.Unmarshal([]byte(checkOnly(t, home, 0, "--json")), &st); err != nil {
		t.Fatal(err)
	}
	if !st.Adopted || st.Path != r.Dir || *st.Checkout != a.Checkout || st.Worktree != a.Worktree.ID || st.Pending {
		t.Errorf("check --json: %+v", st)
	}
	wts, err := engine.New(openStore(t)).ListWorktrees("")
	if err != nil || len(wts) != 1 {
		t.Fatalf("worktrees %+v %v", wts, err)
	}
	// The first sync records nothing: the worktree has the working copy.
	out, _ = mustRun(t, "sync")
	if !strings.Contains(out, "0 edits recorded") {
		t.Errorf("sync: %q", out)
	}

	// A folder below the checkout isn't one, and adopt refuses it.
	sub := filepath.Join(r.Dir, "sub")
	st = engine.AdoptState{}
	if err := json.Unmarshal([]byte(checkOnly(t, home, ExitNotCheckout, "--json", sub)), &st); err != nil {
		t.Fatal(err)
	}
	if st.Adopted || st.Path != sub || st.Checkout != nil {
		t.Errorf("check --json below: %+v", st)
	}
	if code, out, errs := run(t, "adopt", sub); code != ExitFailure || out != "" || !strings.Contains(errs, "top level") {
		t.Errorf("adopt below: exit %d %q %q", code, out, errs)
	}

	// Not in a checkout: exit 3, for any command that needs one.
	other := gittest.Init(t)
	for _, args := range [][]string{{"sync", other.Dir}, {"status", other.Dir}} {
		if code, out, errs := run(t, args...); code != ExitNotCheckout || out != "" || !strings.Contains(errs, "not in a checkout") {
			t.Errorf("%v: exit %d %q %q", args, code, out, errs)
		}
	}
	// Other failures still exit 1.
	if code, _, _ := run(t, "adopt", filepath.Join(r.Dir, "missing")); code != ExitFailure {
		t.Errorf("adopt of a missing folder exited %d", code)
	}
	if code, _, _ := run(t, "adopt", "--check", filepath.Join(r.Dir, "missing")); code != ExitFailure {
		t.Errorf("check of a missing folder exited %d", code)
	}
	// A file isn't a folder, with PairDB or without.
	file := filepath.Join(r.Dir, "main.go")
	for _, h := range []string{home, filepath.Join(t.TempDir(), "none")} {
		t.Setenv("PAIRTREE_HOME", h)
		if code, out, errs := run(t, "adopt", "--check", file); code != ExitFailure || out != "" || !strings.Contains(errs, "not a folder") {
			t.Errorf("check of a file: exit %d %q %q", code, out, errs)
		}
	}
	t.Setenv("PAIRTREE_HOME", home)
	// A checkout is one even while its repository can't be read.
	if err := os.Rename(filepath.Join(r.Dir, ".git"), filepath.Join(r.Dir, "git-aside")); err != nil {
		t.Fatal(err)
	}
	out, _ = mustRun(t, "adopt", r.Dir)
	if !strings.Contains(out, "is already checkout") {
		t.Errorf("adopt without .git: %q", out)
	}
	if err := os.Rename(filepath.Join(r.Dir, "git-aside"), filepath.Join(r.Dir, ".git")); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := run(t, "adopt", t.TempDir()); code != ExitFailure || !strings.Contains(errs, "not in a Git repository") {
		t.Errorf("adopt of a folder outside Git exited %d: %s", code, errs)
	}
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.OpenDefault()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// An adopt interrupted after recording its worktree (here: its intent
// written by hand, naming a worktree never published) is seen by the
// check, which changes nothing, and finished by the next adopt.
func TestAdoptCLIInterrupted(t *testing.T) {
	home := gittest.Setup(t)
	r := repo(t)
	s := openStore(t)
	intent, err := s.AdoptPath(store.FolderKey(r.Dir))
	if err != nil {
		t.Fatal(err)
	}
	unpublished := store.NewID(store.PrefixWorktree)
	if err := os.MkdirAll(filepath.Join(home, "worktrees", unpublished), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteJSON(intent, map[string]any{"path": r.Dir, "worktree": unpublished, "time": "2026-12-10T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	var st engine.AdoptState
	if err := json.Unmarshal([]byte(checkOnly(t, home, ExitNotCheckout, "--json", r.Dir)), &st); err != nil {
		t.Fatal(err)
	}
	if st.Adopted || !st.Pending {
		t.Errorf("check: %+v", st)
	}
	if out := checkOnly(t, home, ExitNotCheckout, r.Dir); !strings.Contains(out, "was interrupted") {
		t.Errorf("check: %q", out)
	}
	out, _ := mustRun(t, "--json", "adopt", r.Dir)
	var a engine.Adopted
	if err := json.Unmarshal([]byte(out), &a); err != nil {
		t.Fatal(err)
	}
	if a.Existing || a.Worktree.ID == unpublished || a.Checkout.Path != r.Dir {
		t.Errorf("adopt: %+v", a)
	}
	if _, err := os.Stat(filepath.Join(home, "worktrees", unpublished)); !os.IsNotExist(err) {
		t.Errorf("the unpublished worktree's folder is left: %v", err)
	}
	if _, err := os.Stat(intent); !os.IsNotExist(err) {
		t.Errorf("the intent is left: %v", err)
	}
	if out := checkOnly(t, home, 0, r.Dir); strings.Contains(out, "interrupted") {
		t.Errorf("check: %q", out)
	}
}

// Adopts of one folder running at once record one worktree between
// them; every one exits 0.
func TestAdoptCLIConcurrent(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	const n = 6
	type result struct {
		code     int
		out, err string
	}
	results := make(chan result, n)
	for range n {
		go func() {
			code, out, errs := run(t, "adopt", r.Dir)
			results <- result{code, out, errs}
		}()
	}
	adopted := 0
	for range n {
		res := <-results
		if res.code != 0 {
			t.Errorf("exit %d: %s", res.code, res.err)
		}
		if strings.HasPrefix(res.out, "adopted ") {
			adopted++
		} else if !strings.Contains(res.out, "already") {
			t.Errorf("adopt: %q", res.out)
		}
	}
	if adopted != 1 {
		t.Errorf("%d adopts recorded a worktree", adopted)
	}
	wts, err := engine.New(openStore(t)).ListWorktrees("")
	if err != nil || len(wts) != 1 || len(wts[0].Checkouts) != 1 {
		t.Fatalf("worktrees %+v %v", wts, err)
	}
}
