package engine

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
)

// TestCommitViewShallow: a shallow clone's boundary commit is shown
// without what it changed: its parent isn't there to compare with.
func TestCommitViewShallow(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := gittest.Init(t)
	r.Write("a.txt", "one\n", 0o644)
	r.Commit("first")
	r.Write("a.txt", "two\n", 0o644)
	head := r.Commit("second")
	shallow := filepath.Join(tempDir(t), "shallow")
	git(t, r.Dir, "clone", "-q", "--depth", "1", "file://"+r.Dir, shallow)
	w := create(t, e, CreateOptions{Repo: shallow}).Worktree
	ro := readOnly(t, e)
	gc, err := ro.GitCommit(ctx, w.Project, head)
	if err != nil || !gc.NoParent || len(gc.Changes) != 0 || len(gc.Parents) != 1 || !strings.HasPrefix(gc.Message, "second") {
		t.Fatalf("a shallow boundary commit: %+v, %v", gc, err)
	}
	if _, err := ro.CommitDiff(ctx, w.Project, head, "a.txt", 0); !errors.Is(err, ErrNoParent) {
		t.Errorf("its diff: %v", err)
	}
	if cb, err := ro.CommitBlob(ctx, w.Project, head, "a.txt", 0); err != nil || string(cb.Data) != "two\n" {
		t.Errorf("its file: %+v, %v", cb, err)
	}
	if ents, err := ro.CommitTree(ctx, w.Project, head, ""); err != nil || len(ents) != 1 {
		t.Errorf("its tree: %+v, %v", ents, err)
	}
	v, err := ro.NewHistory().View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := v.BlameCommit(ctx, w.Project, head, "a.txt", 0); err != nil || len(res.Lines) != 1 {
		t.Errorf("its blame: %+v, %v", res, err)
	}
}

// TestCommitViewBudget: blaming a small file of a commit never reads a
// large file the commit also changed: a rewritten copy whose source
// can't be checked within the budget isn't followed, and the blame
// still answers. Paths a commit can hold but PairDB wouldn't record
// are served; a path that leaves the tree isn't.
func TestCommitViewBudget(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	r := gittest.Init(t)
	r.Write("small.txt", "a\n", 0o644)
	r.Commit("first")
	thread, wt, dir := threadWith(t, e, r.Dir)
	ap := appendMsg(t, e, thread, MessageOptions{Role: RoleUser, Author: "Ann", Text: "grow", Sync: true})
	setTurn(t, e, thread, &OpenTurn{Session: "s1", Agent: "claude-code", Prompt: ap.Event.Seq})
	write(t, dir, "small.txt", "a\nb\n", 0o644)
	write(t, dir, "big.txt", strings.Repeat("0123456789abcde\n", 3<<16), 0o644)
	write(t, dir, "back\\slash.txt", "x\n", 0o644)
	doSync(t, e, dir, SyncOptions{Agent: "claude-code", InTurn: true})
	setTurn(t, e, thread, nil)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "grow")
	c := git(t, dir, "rev-parse", "HEAD")
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	// A copy of the commit with another large file, made elsewhere.
	other := filepath.Join(tempDir(t), "other")
	git(t, dir, "clone", "-q", dir, other)
	git(t, other, "checkout", "-q", c+"^")
	git(t, other, "cherry-pick", "-n", c)
	write(t, other, "big.txt", "more\n"+strings.Repeat("0123456789abcde\n", 3<<16), 0o644)
	git(t, other, "commit", "-qam", "grow, reworked")
	rewritten := git(t, other, "rev-parse", "HEAD")
	git(t, dir, "fetch", "-q", other, rewritten+":refs/heads/rewritten")
	w, err := e.Worktree(wt)
	if err != nil {
		t.Fatal(err)
	}
	ro := readOnly(t, e)
	v, err := ro.NewHistory().View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The recorded commit's lines are the turn's.
	res, err := v.BlameCommit(ctx, w.Project, c, "small.txt", 1<<20)
	if err != nil || len(res.Lines) != 2 || res.Lines[1].Edit == nil {
		t.Fatalf("the recorded commit's blame: %+v, %v", res, err)
	}
	// Whether its reworked copy is the same change can only be told by
	// comparing every path the two changed, the 3 MiB files included:
	// over the budget, so they are never read, it isn't followed, and
	// the blame still answers, the line Git's.
	res, err = v.BlameCommit(ctx, w.Project, rewritten, "small.txt", 1<<20)
	if err != nil || len(res.Lines) != 2 || res.Lines[1].Edit != nil || res.Lines[1].Commit == nil || res.Lines[1].Commit.Commit != rewritten {
		t.Fatalf("the rewritten commit's blame: %+v, %v", res, err)
	}
	if !slices.ContainsFunc(res.Warnings, func(w string) bool { return strings.Contains(w, "wasn't followed") }) {
		t.Errorf("the blame doesn't say the commit wasn't followed: %q", res.Warnings)
	}
	if cb, err := ro.CommitBlob(ctx, w.Project, c, "big.txt", 1<<20); err != nil || cb.Data != nil || cb.Size != 3<<20 {
		t.Errorf("a file over the limit: size %d, %d bytes read, %v", cb.Size, len(cb.Data), err)
	}
	if _, err := ro.CommitDiff(ctx, w.Project, c, "big.txt", 1<<20); !errors.Is(err, ErrTooLarge) {
		t.Errorf("its diff: %v", err)
	}
	if fds, err := ro.CommitDiff(ctx, w.Project, c, "small.txt", 1<<20); err != nil || len(fds) != 1 {
		t.Errorf("the small file's diff: %+v, %v", fds, err)
	}
	if cb, err := ro.CommitBlob(ctx, w.Project, c, "back\\slash.txt", 0); err != nil || string(cb.Data) != "x\n" {
		t.Errorf("a path with a backslash: %+v, %v", cb, err)
	}
	for _, p := range []string{"../small.txt", "", "a//b", "./small.txt"} {
		if _, err := ro.CommitBlob(ctx, w.Project, c, p, 0); !errors.Is(err, ErrNotFound) {
			t.Errorf("the path %q: %v", p, err)
		}
		if _, err := ro.CommitDiff(ctx, w.Project, c, p, 0); !errors.Is(err, ErrNotFound) {
			t.Errorf("the diff of %q: %v", p, err)
		}
	}
	// A blame walks the file's earlier versions, which git loads whole:
	// one larger than git may allocate at once stops it, and the blame
	// is too large to make, whatever the size of the version asked for.
	write(t, dir, "big.txt", "small now\n", 0o644)
	git(t, dir, "commit", "-qam", "shrink")
	shrunk := git(t, dir, "rev-parse", "HEAD")
	if res, err := v.BlameCommit(ctx, w.Project, shrunk, "big.txt", 1<<20); err != nil || len(res.Lines) != 1 {
		t.Errorf("a small file with a large past: %+v, %v", res, err)
	}
	oldAlloc := maxCommitAlloc
	maxCommitAlloc = 1 << 20
	t.Cleanup(func() { maxCommitAlloc = oldAlloc })
	if _, err := v.BlameCommit(ctx, w.Project, shrunk, "big.txt", 1<<20); !errors.Is(err, ErrTooLarge) {
		t.Errorf("the same blame when git may allocate 1 MiB at once: %v", err)
	}
	maxCommitAlloc = oldAlloc
	// The records that name a commit come latest first.
	git(t, dir, "commit", "-q", "--allow-empty", "-m", "another")
	doSync(t, e, dir, SyncOptions{Author: "Bob"})
	if recs := v.CommitRecords(w.Project, c); len(recs) != 1 || recs[0].Commit.Commit != c {
		t.Errorf("the commit's records: %+v", recs)
	}
}
