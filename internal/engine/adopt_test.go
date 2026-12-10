package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/store"
)

func adoptRepo(t *testing.T) *gittest.Repo {
	t.Helper()
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Commit("one")
	r.Write("dirty.txt", "uncommitted\n", 0o644)
	return r
}

// checkAdopted checks that the folder is the only checkout of the only
// worktree, recorded from its working copy, with no adopt left
// unfinished and no worktree folder but that one's.
func checkAdopted(t *testing.T, e *Engine, dir string) *Worktree {
	t.Helper()
	wts, err := e.ListWorktrees("")
	if err != nil {
		t.Fatal(err)
	}
	if len(wts) != 1 {
		t.Fatalf("%d worktrees: %+v", len(wts), wts)
	}
	w, ref, err := e.CheckoutAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	if w.ID != wts[0].ID || len(w.Checkouts) != 1 || w.Checkouts[0] != *ref || w.Owner != "" {
		t.Fatalf("worktree %+v, checkout %+v", w, ref)
	}
	dirs, err := os.ReadDir(filepath.Join(e.s.Root(), "worktrees"))
	if err != nil || len(dirs) != 1 {
		t.Fatalf("worktree folders %v %v", dirs, err)
	}
	if left, err := os.ReadDir(filepath.Join(e.s.Root(), "adopt")); err != nil || len(left) != 0 {
		t.Fatalf("unfinished adopts %v %v", left, err)
	}
	st, err := e.Status(context.Background(), dir)
	if err != nil || len(st.Local) != 0 {
		t.Fatalf("status %+v %v", st, err)
	}
	return w
}

func TestAdoptFolderConcurrent(t *testing.T) {
	e := newEngine(t)
	r := adoptRepo(t)
	const n = 6
	type result struct {
		a   *Adopted
		err error
	}
	results := make(chan result, n)
	for range n {
		// Each its own engine, as separate hook processes are.
		other := New(e.s)
		go func() {
			a, err := other.AdoptFolder(context.Background(), r.Dir)
			results <- result{a, err}
		}()
	}
	made, co := 0, ""
	for range n {
		res := <-results
		if res.err != nil {
			t.Fatalf("adopt: %v", res.err)
		}
		if !res.a.Existing {
			made++
		}
		if co == "" {
			co = res.a.Checkout.ID
		} else if res.a.Checkout.ID != co {
			t.Errorf("checkouts %s and %s", co, res.a.Checkout.ID)
		}
	}
	if made != 1 {
		t.Errorf("%d adopts recorded a worktree", made)
	}
	checkAdopted(t, e, r.Dir)
}

func TestAdoptFolderInterrupted(t *testing.T) {
	steps := []string{"adopt-intent", "blobs", "project", "start", "head", "worktree",
		"adopt-mount", "record", "register", "adopt-done"}
	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			e := newEngine(t)
			r := adoptRepo(t)
			ctx := context.Background()
			stop := errors.New("stop")
			reached := false
			e.step = func(name string) error {
				if name == step {
					reached = true
					return stop
				}
				return nil
			}
			if _, err := e.AdoptFolder(ctx, r.Dir); !errors.Is(err, stop) || !reached {
				t.Fatalf("adopt stopped at %s: %v", step, err)
			}
			e.step = nil
			// The check sees the interrupted adopt and writes nothing.
			registered := step == "adopt-done"
			before := snapshot(t, e.s.Root())
			st, err := e.AdoptStatus(r.Dir)
			if err != nil {
				t.Fatal(err)
			}
			if st.Path != r.Dir || st.Adopted != registered || st.Pending != (step != "adopt-intent") {
				t.Errorf("status %+v", st)
			}
			if after := snapshot(t, e.s.Root()); !maps.Equal(before, after) {
				t.Errorf("the check changed PairDB:\n%v\n%v", before, after)
			}
			a, err := e.AdoptFolder(ctx, r.Dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(a.Warnings) != 0 {
				t.Errorf("warnings %q", a.Warnings)
			}
			w := checkAdopted(t, e, r.Dir)
			if a.Worktree.ID != w.ID || a.Checkout.Path != r.Dir {
				t.Errorf("adopted %+v", a)
			}
			// Interrupted after publishing, the adopt was finished with
			// its worktree; after the checkout was registered, it was
			// already adopted.
			// The worktree was published from the "adopt-mount" step on;
			// before, the adopt started afresh.
			published := step == "adopt-mount" || step == "record" || step == "register"
			if want := published; a.Resumed != want {
				t.Errorf("resumed %v", a.Resumed)
			}
			if a.Existing != registered {
				t.Errorf("existing %v", a.Existing)
			}
			st, err = e.AdoptStatus(r.Dir)
			if err != nil || !st.Adopted || st.Pending || *st.Checkout != a.Checkout || st.Worktree != w.ID {
				t.Errorf("status %+v %v", st, err)
			}
		})
	}
}

// snapshot returns every file and folder below root with its size,
// mode and modification time.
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
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAdoptStatus(t *testing.T) {
	e := newEngine(t)
	r := adoptRepo(t)
	st, err := e.AdoptStatus(r.Dir)
	if err != nil || st.Adopted || st.Pending || st.Checkout != nil {
		t.Fatalf("status %+v %v", st, err)
	}
	// Below a checkout is not a checkout.
	if _, err := e.AdoptFolder(context.Background(), r.Dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(r.Dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if st, err := e.AdoptStatus(filepath.Join(r.Dir, "sub")); err != nil || st.Adopted {
		t.Fatalf("status %+v %v", st, err)
	}
	if _, err := e.AdoptStatus(filepath.Join(r.Dir, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing folder: %v", err)
	}
	// FindCheckout's error says what it is.
	if _, _, err := e.FindCheckout(t.TempDir()); !errors.Is(err, ErrNotCheckout) || !errors.Is(err, ErrNotFound) {
		t.Fatalf("FindCheckout: %v", err)
	}
}

// An interrupted adopt's worktree that something else took up meanwhile
// is left alone, never mounted or removed.
func TestAdoptFolderIntentInUse(t *testing.T) {
	e := newEngine(t)
	r := adoptRepo(t)
	ctx := context.Background()
	stop := errors.New("stop")
	e.step = func(name string) error {
		if name == "adopt-mount" {
			return stop
		}
		return nil
	}
	if _, err := e.AdoptFolder(ctx, r.Dir); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	e.step = nil
	wts, err := e.ListWorktrees("")
	if err != nil || len(wts) != 1 {
		t.Fatalf("worktrees %+v %v", wts, err)
	}
	orphan := wts[0].ID
	th, err := e.CreateThread(ctx, ThreadOptions{Title: "took it", Author: "me", Worktree: orphan})
	if err != nil {
		t.Fatal(err)
	}
	a, err := e.AdoptFolder(ctx, r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if a.Worktree.ID == orphan || a.Resumed || len(a.Warnings) != 1 || !strings.Contains(a.Warnings[0], "in use") {
		t.Fatalf("adopted %+v", a)
	}
	w, err := e.Worktree(orphan)
	if err != nil || w.Owner != th.Thread.ID || len(w.Checkouts) != 0 {
		t.Fatalf("taken worktree %+v %v", w, err)
	}
	if left, err := os.ReadDir(filepath.Join(e.s.Root(), "adopt")); err != nil || len(left) != 0 {
		t.Fatalf("unfinished adopts %v %v", left, err)
	}
}

// A worktree taken up between an adopt's create and its mount (checked
// under the mount's locks) is left as it is, and the adopt starts afresh.
func TestAdoptFolderTakenBeforeMount(t *testing.T) {
	for _, how := range []string{"attach", "mount", "merge"} {
		t.Run(how, func(t *testing.T) {
			e := newEngine(t)
			r := adoptRepo(t)
			ctx := context.Background()
			var taken string
			var other string
			e.step = func(name string) error {
				if name != "adopt-mount" || taken != "" {
					return nil
				}
				wts, err := e.ListWorktrees("")
				if err != nil || len(wts) != 1 {
					t.Fatalf("worktrees %+v %v", wts, err)
				}
				taken = wts[0].ID
				switch how {
				case "attach":
					if _, err := e.CreateThread(ctx, ThreadOptions{Title: "took it", Author: "me", Worktree: taken}); err != nil {
						t.Fatal(err)
					}
				case "mount":
					if _, err := e.Mount(ctx, MountOptions{Worktree: taken, Dir: filepath.Join(t.TempDir(), "co")}); err != nil {
						t.Fatal(err)
					}
				case "merge":
					// A merge into it moves its head past the folder's files.
					r.Write("b.txt", "b\n", 0o644)
					r.Commit("two")
					c, err := e.CreateWorktree(ctx, CreateOptions{Repo: r.Dir})
					if err != nil {
						t.Fatal(err)
					}
					other = c.Worktree.ID
					if _, err := e.MergeWorktrees(ctx, other, taken, MergeOptions{Author: "me"}); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			}
			a, err := e.AdoptFolder(ctx, r.Dir)
			if err != nil {
				t.Fatal(err)
			}
			if a.Worktree.ID == taken || a.Worktree.ID == other || len(a.Warnings) != 1 || !strings.Contains(a.Warnings[0], "taken up") {
				t.Fatalf("adopted %+v (taken %s)", a, taken)
			}
			w, ref, err := e.CheckoutAt(r.Dir)
			if err != nil || w.ID != a.Worktree.ID || ref.ID != a.Checkout.ID {
				t.Fatalf("checkout %+v of %+v: %v", ref, w, err)
			}
			tw, err := e.Worktree(taken)
			if err != nil {
				t.Fatal(err)
			}
			for _, co := range tw.Checkouts {
				if co.Path == r.Dir {
					t.Fatalf("taken worktree mounted here: %+v", tw)
				}
			}
			if left, err := os.ReadDir(filepath.Join(e.s.Root(), "adopt")); err != nil || len(left) != 0 {
				t.Fatalf("unfinished adopts %v %v", left, err)
			}
		})
	}
}

// An adopt interrupted after registering its checkout leaves an intent
// that SettleAdopt (SessionStart, in the checkout) removes.
func TestSettleAdopt(t *testing.T) {
	e := newEngine(t)
	r := adoptRepo(t)
	ctx := context.Background()
	// Nothing to settle: no intent.
	if err := e.SettleAdopt(ctx, r.Dir); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("stop")
	e.step = func(name string) error {
		if name == "adopt-done" {
			return stop
		}
		return nil
	}
	if _, err := e.AdoptFolder(ctx, r.Dir); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	e.step = nil
	if left, _ := os.ReadDir(filepath.Join(e.s.Root(), "adopt")); len(left) != 1 {
		t.Fatalf("intents %v", left)
	}
	if err := e.SettleAdopt(ctx, r.Dir); err != nil {
		t.Fatal(err)
	}
	checkAdopted(t, e, r.Dir)
}

// An explicit adopt (worktree mount --existing-checkout) takes the
// folder's lock, so it waits for an adopt of the folder.
func TestExplicitMountWaitsForAdopt(t *testing.T) {
	e := newEngine(t)
	r := adoptRepo(t)
	ctx := context.Background()
	c := create(t, e, CreateOptions{Repo: r.Dir, FromWorkingCopy: true})
	held, err := e.s.Lock(ctx, store.FolderLock(store.FolderKey(r.Dir)))
	if err != nil {
		t.Fatal(err)
	}
	lctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := e.Mount(lctx, MountOptions{Worktree: c.Worktree.ID, Dir: r.Dir, Existing: true}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("mount while an adopt holds the folder: %v", err)
	}
	held.Release()
	if _, err := e.Mount(ctx, MountOptions{Worktree: c.Worktree.ID, Dir: r.Dir, Existing: true}); err != nil {
		t.Fatal(err)
	}
}

// An unpublished create's folder is removed before the adopt starts
// afresh, and a removal interrupted in its turn is finished by the next.
func TestAdoptFolderRemovesUnpublished(t *testing.T) {
	e := newEngine(t)
	r := adoptRepo(t)
	ctx := context.Background()
	stop := errors.New("stop")
	stopAt := func(step string) {
		e.step = func(name string) error {
			if name == step {
				return stop
			}
			return nil
		}
		if _, err := e.AdoptFolder(ctx, r.Dir); !errors.Is(err, stop) {
			t.Fatalf("stop at %s: %v", step, err)
		}
	}
	stopAt("worktree") // start.json and head.json written
	stopAt("adopt-remove")
	e.step = nil
	if _, err := e.AdoptFolder(ctx, r.Dir); err != nil {
		t.Fatal(err)
	}
	checkAdopted(t, e, r.Dir)
}

// An explicit adopt of the folder leaves an interrupted adopt's intent
// for SettleAdopt, which settles it whichever worktree was mounted.
func TestExplicitMountThenSettle(t *testing.T) {
	for _, tc := range []struct{ stop, mount, warn string }{
		{"adopt-mount", "same", ""},
		{"adopt-mount", "other", "left as it is"},
		{"head", "other", ""},
	} {
		t.Run(tc.stop+"-"+tc.mount, func(t *testing.T) {
			e := newEngine(t)
			r := adoptRepo(t)
			ctx := context.Background()
			e.step = func(name string) error {
				if name == tc.stop {
					return errors.New("stop")
				}
				return nil
			}
			if _, err := e.AdoptFolder(ctx, r.Dir); err == nil {
				t.Fatal("not stopped")
			}
			e.step = nil
			var intent adoptIntent
			p, _ := e.s.AdoptPath(store.FolderKey(r.Dir))
			if err := store.ReadJSON(p, &intent); err != nil {
				t.Fatal(err)
			}
			mount := intent.Worktree
			if tc.mount == "other" {
				mount = create(t, e, CreateOptions{Repo: r.Dir, FromWorkingCopy: true}).Worktree.ID
			}
			if _, err := e.Mount(ctx, MountOptions{Worktree: mount, Dir: r.Dir, Existing: true}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(p); err != nil {
				t.Fatalf("intent: %v", err)
			}
			err := e.SettleAdopt(ctx, r.Dir)
			if tc.warn == "" && err != nil || tc.warn != "" && (err == nil || !strings.Contains(err.Error(), tc.warn)) {
				t.Fatalf("settle: %v", err)
			}
			if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("intent left: %v", err)
			}
			if tc.warn != "" {
				// The published worktree stays, detached.
				if w, err := e.Worktree(intent.Worktree); err != nil || len(w.Checkouts) != 0 {
					t.Fatalf("worktree %+v %v", w, err)
				}
				return
			}
			checkAdopted(t, e, r.Dir)
		})
	}
}
