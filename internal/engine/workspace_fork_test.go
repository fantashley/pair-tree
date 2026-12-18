package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/store"
)

// forkScene is a repository adopted as a checkout whose worktree a
// thread owns, with two messages and an uncommitted change.
type forkScene struct {
	e      *Engine
	r      *gittest.Repo
	thread string
	wt     string
	events int
}

func newForkScene(t *testing.T, jj bool) *forkScene {
	t.Helper()
	e, r := wsRepo(t)
	if jj {
		gittest.RequireJJ(t)
		gittest.JJ(t, r.Dir, "git", "init", "--colocate")
	}
	ctx := context.Background()
	ad, err := e.AdoptFolder(ctx, r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	created, err := e.CreateThread(ctx, ThreadOptions{Prompt: "add a feature", Author: "Ann", Worktree: ad.Worktree.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.AppendMessage(ctx, created.Thread.ID, MessageOptions{Role: RoleAgent, Author: "claude-code", Text: "working on it"}); err != nil {
		t.Fatal(err)
	}
	evs, err := e.Events(created.Thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	return &forkScene{e: e, r: r, thread: created.Thread.ID, wt: ad.Worktree.ID, events: len(evs)}
}

// checkFork checks the workspace add's fork: F copies T's conversation
// and owns the workspace's worktree, which starts at the base commit.
func (sc *forkScene) checkFork(t *testing.T, add *WorkspaceAdded, base string) {
	t.Helper()
	e := sc.e
	if add.Thread == "" || add.ForkedFrom == nil || *add.ForkedFrom != (ThreadParent{Thread: sc.thread, Event: int64(sc.events)}) {
		t.Fatalf("added %+v", add)
	}
	f, err := e.Thread(add.Thread)
	if err != nil {
		t.Fatal(err)
	}
	if f.Parent == nil || *f.Parent != *add.ForkedFrom || f.Title != "add a feature (fork)" {
		t.Errorf("fork %+v", f)
	}
	evs, err := e.Events(f.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != sc.events+1 {
		t.Fatalf("fork's events: %+v", evs)
	}
	for i, ev := range evs[:sc.events] {
		if ev.Seq != int64(i)+1 || ev.Batch != evs[0].Batch {
			t.Errorf("copy %d: %+v", i, ev)
		}
		if ev.Worktree == sc.wt || ev.Heads[sc.wt] != 0 {
			t.Errorf("copy %d names T's worktree: %+v", i, ev)
		}
	}
	note := evs[sc.events]
	if note.Role != RoleSystem || !strings.Contains(note.Text, base) || !strings.Contains(note.Text, "dirty.txt") || note.Batch != evs[0].Batch {
		t.Errorf("note %+v", note)
	}
	if owned := OwnedAt(evs, int64(sc.events)); len(owned) != 1 || owned[add.Worktree] != 0 {
		t.Errorf("the fork owns %v", owned)
	}
	w, err := e.Worktree(add.Worktree)
	if err != nil {
		t.Fatal(err)
	}
	if w.Owner != f.ID || w.ForkOrigin != nil || w.BaseCommit != base || w.Source != SourceCommit || w.PendingEvent != nil {
		t.Errorf("worktree %+v", w)
	}
	st, err := e.Head(w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.Manifest["dirty.txt"]; ok || st.Seq != 0 {
		t.Errorf("the worktree starts with %v at %d", st.Manifest, st.Seq)
	}
	if _, ok := st.Manifest["a.txt"]; !ok {
		t.Errorf("the worktree starts with %v", st.Manifest)
	}
	if _, ref, err := e.CheckoutAt(add.Path); err != nil || ref.ID != add.Checkout {
		t.Fatalf("checkout %+v %v", ref, err)
	}
	if status, err := e.Status(context.Background(), add.Path); err != nil || len(status.Local) != 0 {
		t.Errorf("status %+v %v", status, err)
	}
	// T is as it was.
	tevs, err := e.Events(sc.thread)
	if err != nil || len(tevs) != sc.events {
		t.Errorf("T's events %d %v", len(tevs), err)
	}
	if tw, err := e.Worktree(sc.wt); err != nil || tw.Owner != sc.thread {
		t.Errorf("T's worktree %+v %v", tw, err)
	}
	for _, d := range []string{"workspaces", "adopt"} {
		if left, err := os.ReadDir(filepath.Join(e.s.Root(), d)); err != nil || len(left) != 0 {
			t.Errorf("%s left: %v %v", d, left, err)
		}
	}
}

func TestWorkspaceAddFork(t *testing.T) {
	for _, jj := range []bool{false, true} {
		name := "git"
		if jj {
			name = "jj"
		}
		t.Run(name, func(t *testing.T) {
			sc := newForkScene(t, jj)
			e, ctx := sc.e, context.Background()
			base := strings.TrimSpace(gitOut(t, sc.r.Dir, "rev-parse", "HEAD"))
			add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: sc.r.Dir, Name: "f", Fork: true})
			if err != nil {
				t.Fatal(err)
			}
			if add.Base != base {
				t.Errorf("base %s, want %s", add.Base, base)
			}
			sc.checkFork(t, add, base)

			// The fork is a thread like any other once the add is done.
			write(t, add.Path, "new.txt", "new\n", 0o644)
			if _, err := e.Sync(ctx, add.Path, SyncOptions{Agent: "claude-code"}); err != nil {
				t.Fatal(err)
			}
			if ed := lastEditOf(t, e, add.Worktree); ed.Thread != add.Thread || ed.Path != "new.txt" {
				t.Errorf("edit %+v", ed)
			}
			if jj {
				gittest.JJ(t, add.Path, "commit", "-m", "new")
			} else {
				gitOut(t, add.Path, "add", "new.txt")
				gitOut(t, add.Path, "commit", "-q", "-m", "new")
				gitOut(t, add.Path, "branch", "f-work")
			}
			if _, err := e.Sync(ctx, add.Path, SyncOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := e.WorkspaceRemove(ctx, add.Path, WorkspaceRemoveOptions{Cwd: sc.r.Dir}); err != nil {
				t.Fatal(err)
			}
			checkGone(t, e, sc.r.Dir, add.Path, add.Worktree)
			if w, err := e.Worktree(add.Worktree); err != nil || w.Owner != add.Thread {
				t.Errorf("after remove: %+v %v", w, err)
			}
			if _, err := e.DeleteThread(ctx, add.Thread, true); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func lastEditOf(t *testing.T, e *Engine, wt string) Edit {
	t.Helper()
	eds := allEdits(t, e, wt)
	if len(eds) == 0 {
		t.Fatal("no edits")
	}
	return eds[len(eds)-1]
}

// --fork is refused, before anything is written, outside a checkout or
// in one whose worktree has no thread.
func TestWorkspaceAddForkRefused(t *testing.T) {
	e, r := wsRepo(t)
	ctx := context.Background()
	check := func(what string) {
		t.Helper()
		if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "f", Fork: true}); err == nil || !strings.Contains(err.Error(), "--fork") {
			t.Fatalf("%s: %v", what, err)
		}
		if _, err := os.Lstat(r.Dir + "-f"); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the folder was made", what)
		}
		if left, err := os.ReadDir(filepath.Join(e.s.Root(), "workspaces")); err != nil || len(left) != 0 {
			t.Errorf("%s: records %v %v", what, left, err)
		}
	}
	check("no checkout")
	if _, err := e.AdoptFolder(ctx, r.Dir); err != nil {
		t.Fatal(err)
	}
	check("detached")
}

// An add with a fork stopped at any step is finished by running it
// again, with the plan it began: the same fork, written once, even if
// the forked thread is deleted meanwhile. Until then the fork can't be
// deleted, nor the folder adopted, and a run without --fork is refused.
func TestWorkspaceAddForkInterrupted(t *testing.T) {
	steps := []string{"workspace-fork-plan", "workspace-record", "workspace-create",
		"workspace-fork-events", "workspace-fork-thread", "workspace-adopt", "adopt-intent",
		"start", "worktree", "adopt-mount", "register", "adopt-done", "workspace-done"}
	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			sc := newForkScene(t, false)
			e, ctx := sc.e, context.Background()
			base := strings.TrimSpace(gitOut(t, sc.r.Dir, "rev-parse", "HEAD"))
			opts := WorkspaceAddOptions{Dir: sc.r.Dir, Name: "f", Fork: true}
			dir := sc.r.Dir + "-f"
			stopAt(e, step)
			if _, err := e.WorkspaceAdd(ctx, opts); !errors.Is(err, errCrash) {
				t.Fatalf("stopped at %s: %v", step, err)
			}
			e.step = nil
			rec, _, err := e.readWorkspaceRecord(dir)
			if err != nil {
				t.Fatal(err)
			}
			planned := step != "workspace-fork-plan" && step != "workspace-record"
			if planned != (rec != nil && rec.Fork != nil) {
				t.Fatalf("record %+v", rec)
			}
			if planned {
				f := rec.Fork
				if _, err := e.Thread(f.Thread); err == nil {
					if _, err := e.DeleteThread(ctx, f.Thread, true); !errors.Is(err, ErrWorkspaceForking) {
						t.Fatalf("delete of the fork: %v", err)
					}
				}
				if _, err := os.Lstat(dir); err == nil {
					if _, _, err := e.CheckoutAt(dir); errors.Is(err, ErrNotFound) {
						if _, err := e.AdoptFolder(ctx, dir); !errors.Is(err, ErrWorkspaceForking) {
							t.Fatalf("adopt: %v", err)
						}
					}
				}
				if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: sc.r.Dir, Name: "f"}); err == nil || !strings.Contains(err.Error(), "--fork") {
					t.Fatalf("rerun without --fork: %v", err)
				}
				if step == "workspace-fork-events" {
					// The forked thread goes: the plan has its copy.
					if _, err := e.DeleteThread(ctx, sc.thread, true); err != nil {
						t.Fatal(err)
					}
				}
			}
			add, err := e.WorkspaceAdd(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			if planned && (add.Thread != rec.Fork.Thread || add.Worktree != rec.Fork.Worktree) {
				t.Errorf("added %+v, planned %+v", add, rec.Fork)
			}
			if step == "workspace-fork-events" {
				if _, err := e.Thread(add.Thread); err != nil {
					t.Fatal(err)
				}
				return
			}
			sc.checkFork(t, add, base)
			// The fork's log holds one batch.
			log, err := e.eventsLog(add.Thread)
			if err != nil {
				t.Fatal(err)
			}
			batches := 0
			if err := log.ReadBatches(func(store.Batch) error { batches++; return nil }); err != nil || batches != 1 {
				t.Errorf("fork's batches %d %v", batches, err)
			}
		})
	}
}

// Cancelling an add with a fork removes the fork while no one but the
// add has seen it, and leaves a published one.
func TestWorkspaceAddForkCancel(t *testing.T) {
	for _, step := range []string{"workspace-fork-events", "workspace-fork-thread", "workspace-adopt", "adopt-intent", "start", "worktree", "adopt-mount", "register"} {
		t.Run(step, func(t *testing.T) {
			sc := newForkScene(t, false)
			e, ctx := sc.e, context.Background()
			dir := sc.r.Dir + "-f"
			stopAt(e, step)
			if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: sc.r.Dir, Name: "f", Fork: true}); !errors.Is(err, errCrash) {
				t.Fatal(err)
			}
			e.step = nil
			rec, _, err := e.readWorkspaceRecord(dir)
			if err != nil || rec == nil || rec.Fork == nil {
				t.Fatalf("record %+v %v", rec, err)
			}
			f := rec.Fork.Thread
			rm, err := e.WorkspaceRemove(ctx, dir, WorkspaceRemoveOptions{Cwd: sc.r.Dir, Force: true})
			if err != nil {
				t.Fatal(err)
			}
			checkGone(t, e, sc.r.Dir, dir, "")
			published := step != "workspace-fork-events" && step != "workspace-fork-thread"
			left := strings.Contains(strings.Join(rm.Warnings, "\n"), "thread delete "+f)
			if left != published {
				t.Errorf("warnings %q", rm.Warnings)
			}
			tdir, err := e.s.ThreadDir(f)
			if err != nil {
				t.Fatal(err)
			}
			_, err = os.Lstat(tdir)
			if published != (err == nil) {
				t.Errorf("fork's folder: %v", err)
			}
			if published {
				// Deletable now that the add is gone.
				if _, err := e.DeleteThread(ctx, f, true); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := e.Thread(sc.thread); err != nil {
				t.Errorf("T: %v", err)
			}
			// The same add works again: the cancelled one left no adopt
			// of the folder planned.
			add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: sc.r.Dir, Name: "f", Fork: true})
			if err != nil {
				t.Fatalf("add again: %v", err)
			}
			if add.Path != dir {
				t.Errorf("added at %s", add.Path)
			}
		})
	}
}

// PendingForkAdd finds an unfinished add with a fork at a folder or
// above it, and only one with a fork.
func TestPendingForkAdd(t *testing.T) {
	sc := newForkScene(t, false)
	e, ctx := sc.e, context.Background()
	dir := sc.r.Dir + "-f"
	stopAt(e, "workspace-adopt")
	if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: sc.r.Dir, Name: "f", Fork: true}); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	e.step = nil
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{dir, sub} {
		if got, err := e.PendingForkAdd(d); err != nil || got != dir {
			t.Errorf("%s: %q %v", d, got, err)
		}
	}
	if got, err := e.PendingForkAdd(sc.r.Dir); err != nil || got != "" {
		t.Errorf("source: %q %v", got, err)
	}
	if err := os.Remove(sub); err != nil {
		t.Fatal(err)
	}
	if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: sc.r.Dir, Name: "f", Fork: true}); err != nil {
		t.Fatal(err)
	}
	if got, err := e.PendingForkAdd(dir); err != nil || got != "" {
		t.Errorf("after: %q %v", got, err)
	}
	// An add without a fork isn't waited for.
	stopAt(e, "workspace-adopt")
	if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: sc.r.Dir, Name: "g"}); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	e.step = nil
	if got, err := e.PendingForkAdd(sc.r.Dir + "-g"); err != nil || got != "" {
		t.Errorf("plain add: %q %v", got, err)
	}
}

// A retry accepts only the checkout the add planned; the planned
// worktree's owner can't change before the add finishes; an unnamed
// rerun names the add to finish rather than making another.
func TestWorkspaceAddForkGuards(t *testing.T) {
	ctx := context.Background()
	t.Run("other checkout", func(t *testing.T) {
		sc := newForkScene(t, false)
		e := sc.e
		stopAt(e, "workspace-create")
		if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: sc.r.Dir, Name: "f", Fork: true}); !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		e.step = nil
		dir := sc.r.Dir + "-f"
		if _, err := e.Mount(ctx, MountOptions{Worktree: sc.wt, Dir: dir}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: sc.r.Dir, Name: "f", Fork: true}); err == nil || !strings.Contains(err.Error(), "not of the worktree") {
			t.Fatalf("retry: %v", err)
		}
	})
	t.Run("owner", func(t *testing.T) {
		sc := newForkScene(t, false)
		e := sc.e
		stopAt(e, "workspace-done")
		if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: sc.r.Dir, Fork: true}); !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		e.step = nil
		rec, _, err := e.readWorkspaceRecord(sc.r.Dir + "-2")
		if err != nil || rec == nil || rec.Fork == nil {
			t.Fatalf("record %+v %v", rec, err)
		}
		if _, _, err := e.Detach(ctx, rec.Fork.Worktree, rec.Fork.Thread); !errors.Is(err, ErrWorkspaceForking) {
			t.Fatalf("detach: %v", err)
		}
		to := int64(0)
		if _, err := e.Revert(ctx, rec.Fork.Thread, RevertOptions{To: &to, Author: "Ann"}); !errors.Is(err, ErrWorkspaceForking) {
			t.Fatalf("revert: %v", err)
		}
		if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: sc.r.Dir, Fork: true}); err == nil || !strings.Contains(err.Error(), "workspace add 2 --fork") {
			t.Fatalf("unnamed rerun: %v", err)
		}
		add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: sc.r.Dir, Name: "2", Fork: true})
		if err != nil {
			t.Fatal(err)
		}
		sc.checkFork(t, add, add.Base)
	})
	t.Run("two repositories", func(t *testing.T) {
		// Each repository's unnamed rerun finds its own unfinished add,
		// whichever record comes first.
		sc := newForkScene(t, false)
		e := sc.e
		r2 := gittest.Init(t)
		r2.Write("b.txt", "b\n", 0o644)
		r2.Commit("one")
		ad, err := e.AdoptFolder(ctx, r2.Dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.CreateThread(ctx, ThreadOptions{Prompt: "other", Author: "Ann", Worktree: ad.Worktree.ID}); err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{sc.r.Dir, r2.Dir} {
			stopAt(e, "workspace-done")
			if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: dir, Fork: true}); !errors.Is(err, errCrash) {
				t.Fatal(err)
			}
			e.step = nil
		}
		for _, dir := range []string{sc.r.Dir, r2.Dir} {
			if _, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: dir, Fork: true}); err == nil || !strings.Contains(err.Error(), "remove --force "+dir+"-2") {
				t.Fatalf("unnamed rerun in %s: %v", dir, err)
			}
		}
	})
}

// A repository nested in a checkout, not adopted itself, has no thread
// to fork: the checkout around it isn't its.
func TestWorkspaceAddForkNestedRepo(t *testing.T) {
	sc := newForkScene(t, false)
	ctx := context.Background()
	nested := gittest.Init(t)
	nested.Write("n.txt", "n\n", 0o644)
	nested.Commit("nested")
	inner := filepath.Join(sc.r.Dir, "inner")
	if err := os.Rename(nested.Dir, inner); err != nil {
		t.Fatal(err)
	}
	_, err := sc.e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: inner, Name: "f", Fork: true})
	if !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "--fork") {
		t.Fatalf("add --fork in a nested repository: %v", err)
	}
	if _, err := os.Lstat(inner + "-f"); !errors.Is(err, os.ErrNotExist) {
		t.Error("the folder was made")
	}
}

// A cancel of an add stopped after its fork's worktree was published,
// itself stopped (or refused) before it recorded the remove, leaves the
// add to finish: run again, it resumes that worktree.
func TestWorkspaceAddForkCancelStopped(t *testing.T) {
	sc := newForkScene(t, false)
	e, ctx := sc.e, context.Background()
	dir := sc.r.Dir + "-f"
	opts := WorkspaceAddOptions{Dir: sc.r.Dir, Name: "f", Fork: true}
	stopAt(e, "adopt-mount")
	if _, err := e.WorkspaceAdd(ctx, opts); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	rec, _, err := e.readWorkspaceRecord(dir)
	if err != nil || rec == nil || rec.Fork == nil {
		t.Fatalf("record %+v %v", rec, err)
	}
	stopAt(e, "workspace-remove-record")
	if _, err := e.WorkspaceRemove(ctx, dir, WorkspaceRemoveOptions{Cwd: sc.r.Dir, Force: true}); !errors.Is(err, errCrash) {
		t.Fatalf("remove: %v", err)
	}
	e.step = nil
	add, err := e.WorkspaceAdd(ctx, opts)
	if err != nil {
		t.Fatalf("add again: %v", err)
	}
	if add.Thread != rec.Fork.Thread || add.Worktree != rec.Fork.Worktree {
		t.Errorf("added %+v, planned %+v", add, rec.Fork)
	}
}
