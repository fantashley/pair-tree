package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/store"
)

var errCrash = errors.New("crash")

// crashScenario sets up a worktree with checkouts A and B, records a mix
// of changes from A (a modification, deletions, a folder emptied, a new
// nested file, a symlink becoming a file, a mode change, a folder
// becoming a file), and makes local changes in B on other paths. B's
// next sync then has edits to record and every kind of operation to
// write back.
func crashScenario(t *testing.T) (e *Engine, wt, a, b string) {
	t.Helper()
	e = newEngine(t)
	r := syncRepo(t)
	r.Write("tofile/x", "x\n", 0o644)
	r.Commit("tofile")
	w, a, b := twoCheckouts(t, e, r)
	write(t, a, "mod.txt", "from a\n", 0o644)
	remove(t, a, "del.txt")
	remove(t, a, "dir")
	write(t, a, "new/deep/f.txt", "f\n", 0o644)
	remove(t, a, "link")
	write(t, a, "link", "a file now\n", 0o644)
	os.Chmod(filepath.Join(a, "exec.sh"), 0o644)
	remove(t, a, "tofile")
	write(t, a, "tofile", "a file now\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	write(t, b, "b-local.txt", "from b\n", 0o644)
	write(t, b, "keep.txt", "edited in b\n", 0o644)
	return e, w.ID, a, b
}

// wantRecovered checks the end state after B's sync and its recovery:
// both checkouts hold the head, and every edit is in the log exactly
// once.
func wantRecovered(t *testing.T, e *Engine, wt, a, b string) {
	t.Helper()
	wantSynced(t, e, wt, b)
	doSync(t, e, a, SyncOptions{})
	wantSynced(t, e, wt, a)
	count := map[string]int{}
	for _, ed := range allEdits(t, e, wt) {
		count[ed.Path]++
	}
	for _, p := range []string{"mod.txt", "del.txt", "dir/a", "dir/sub/b", "new/deep/f.txt", "link", "exec.sh", "tofile", "tofile/x", "b-local.txt", "keep.txt"} {
		if count[p] != 1 {
			t.Errorf("%s has %d edits, want 1", p, count[p])
		}
	}
	if len(count) != 11 {
		t.Errorf("edits: %v", count)
	}
	st := headOf(t, e, wt)
	wantFile(t, e, st.Manifest, "b-local.txt", ModeFile, "from b\n")
	wantFile(t, e, st.Manifest, "keep.txt", ModeFile, "edited in b\n")
	wantFile(t, e, st.Manifest, "mod.txt", ModeFile, "from a\n")
	wantFile(t, e, st.Manifest, "tofile", ModeFile, "a file now\n")
}

// crashAt returns a step hook that fails the n-th step, and the count of
// steps it saw.
func crashAt(n int) (func(string) error, *int, *string) {
	seen, at := 0, ""
	return func(name string) error {
		seen++
		if seen == n {
			at = name
			return errCrash
		}
		return nil
	}, &seen, &at
}

// TestSyncInterrupted stops B's sync before each of its steps in turn,
// then syncs again: the second sync must finish (or drop) the first, and
// end with every edit recorded once and both checkouts at the head.
func TestSyncInterrupted(t *testing.T) {
	for k := 1; ; k++ {
		done := false
		t.Run(strconv.Itoa(k), func(t *testing.T) {
			e, wt, a, b := crashScenario(t)
			hook, seen, at := crashAt(k)
			e.step = hook
			_, err := e.Sync(context.Background(), b, SyncOptions{})
			e.step = nil
			if *seen < k {
				done = true
				if err != nil {
					t.Fatal(err)
				}
				wantRecovered(t, e, wt, a, b)
				return
			}
			if !errors.Is(err, errCrash) {
				t.Fatalf("stopped at %s: %v", *at, err)
			}
			t.Logf("stopped before %s", *at)
			res := doSync(t, e, b, SyncOptions{})
			if co := checkoutAt(t, e, b); co.Pending != nil {
				t.Fatal("still pending")
			}
			// Stopped before the transaction, or after it finished
			// (cleaning up, recording commits): nothing to recover.
			after := *at == "clean" || strings.HasPrefix(*at, "commits-")
			if *at != "pending" && *at != "append" && !after && (res.Recovered == nil || !res.Recovered.Finished) {
				t.Errorf("stopped before %s: recovered %+v", *at, res.Recovered)
			}
			wantRecovered(t, e, wt, a, b)
		})
		if done || k > 200 {
			break
		}
	}
}

// TestSyncRecoveryInterrupted stops B's sync at one of several points
// that leave a transaction to recover, then stops the recovery before
// each of its steps in turn.
func TestSyncRecoveryInterrupted(t *testing.T) {
	for _, first := range []string{"head", "rmdir", "finish"} {
		for k := 1; ; k++ {
			done := false
			t.Run(fmt.Sprintf("%s/%d", first, k), func(t *testing.T) {
				e, wt, a, b := crashScenario(t)
				e.step = func(name string) error {
					if name == first {
						return errCrash
					}
					return nil
				}
				if _, err := e.Sync(context.Background(), b, SyncOptions{}); !errors.Is(err, errCrash) {
					t.Fatalf("first sync: %v", err)
				}
				hook, seen, at := crashAt(k)
				e.step = hook
				_, err := e.Sync(context.Background(), b, SyncOptions{})
				e.step = nil
				if *seen < k {
					done = true
				} else if !errors.Is(err, errCrash) {
					t.Fatalf("stopped at %s: %v", *at, err)
				}
				doSync(t, e, b, SyncOptions{})
				wantRecovered(t, e, wt, a, b)
			})
			if done || k > 200 {
				break
			}
		}
	}
}

// TestSyncKilled kills a process running B's sync before each of its
// steps in turn (os.Exit: no deferred cleanup runs), then syncs again.
func TestSyncKilled(t *testing.T) {
	if testing.Short() {
		t.Skip("runs a process per step")
	}
	for k := 1; ; k++ {
		done := false
		t.Run(strconv.Itoa(k), func(t *testing.T) {
			e, wt, a, b := crashScenario(t)
			cmd := exec.Command(os.Args[0], "-test.run=^TestSyncKillHelper$", "-test.count=1")
			cmd.Env = append(os.Environ(), "PAIRTREE_TEST_KILL_STEP="+strconv.Itoa(k), "PAIRTREE_TEST_KILL_DIR="+b)
			out, err := cmd.CombinedOutput()
			var ee *exec.ExitError
			switch {
			case err == nil:
				done = true
			case errors.As(err, &ee) && ee.ExitCode() == 3:
			default:
				t.Fatalf("child: %v\n%s", err, out)
			}
			doSync(t, e, b, SyncOptions{})
			wantRecovered(t, e, wt, a, b)
		})
		if done || k > 200 {
			break
		}
	}
}

// TestSyncKillHelper is the process TestSyncKilled kills.
func TestSyncKillHelper(t *testing.T) {
	stepEnv := os.Getenv("PAIRTREE_TEST_KILL_STEP")
	if stepEnv == "" {
		t.Skip("run by TestSyncKilled")
	}
	k, err := strconv.Atoi(stepEnv)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.OpenDefault()
	if err != nil {
		t.Fatal(err)
	}
	e := New(s)
	seen := 0
	e.step = func(string) error {
		seen++
		if seen == k {
			os.Exit(3)
		}
		return nil
	}
	if _, err := e.Sync(context.Background(), os.Getenv("PAIRTREE_TEST_KILL_DIR"), SyncOptions{}); err != nil {
		t.Fatal(err)
	}
}

// TestSyncRescueInterrupted saves mod.txt in B just before B's sync
// displaces it, and stops the sync before each step in turn: the save is
// rescued (or, stopped before the save, never made), and recorded
// exactly once.
func TestSyncRescueInterrupted(t *testing.T) {
	for k := 1; ; k++ {
		done := false
		t.Run(strconv.Itoa(k), func(t *testing.T) {
			e, wt, a, b := crashScenario(t)
			saved := false
			seen, at := 0, ""
			e.step = func(name string) error {
				seen++
				if seen == k {
					at = name
					return errCrash
				}
				if name == "displace" && !saved {
					saved = true
					write(t, b, "mod.txt", "saved during the sync\n", 0o644)
				}
				return nil
			}
			_, err := e.Sync(context.Background(), b, SyncOptions{})
			e.step = nil
			if seen < k {
				done = true
				if err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(err, errCrash) {
				t.Fatalf("stopped at %s: %v", at, err)
			}
			doSync(t, e, b, SyncOptions{})
			wantSynced(t, e, wt, b)
			st := headOf(t, e, wt)
			n := 0
			for _, ed := range allEdits(t, e, wt) {
				if ed.Path == "mod.txt" && ed.After != nil && blob(t, e, *ed.After) == "saved during the sync\n" {
					n++
				}
			}
			if saved {
				wantFile(t, e, st.Manifest, "mod.txt", ModeFile, "saved during the sync\n")
				if n != 1 {
					t.Errorf("stopped before %s: the save is recorded %d times", at, n)
				}
			} else {
				wantFile(t, e, st.Manifest, "mod.txt", ModeFile, "from a\n")
			}
			doSync(t, e, a, SyncOptions{})
			wantSynced(t, e, wt, a)
		})
		if done || k > 200 {
			break
		}
	}
}
