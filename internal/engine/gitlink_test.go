package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// submoduleProject builds a child repository with one commit and a
// project that has it as the submodule "sub" (checked out), and returns
// them with the child's commit.
func submoduleProject(t *testing.T) (proj, child *gittest.Repo, c1 string) {
	t.Helper()
	child = gittest.Init(t)
	child.Write("lib.txt", "one\n", 0o644)
	c1 = child.Commit("one")
	proj = gittest.Init(t)
	proj.Write("a.txt", "a\n", 0o644)
	proj.Git("-c", "protocol.file.allow=always", "submodule", "add", "-q", child.Dir, "sub")
	proj.Commit("with sub")
	return proj, child, c1
}

// subCommit commits a change in the submodule at dir/sub and returns the
// new commit.
func subCommit(t *testing.T, dir, file, data string) string {
	t.Helper()
	sub := filepath.Join(dir, "sub")
	write(t, sub, file, data, 0o644)
	git(t, sub, "add", "-A")
	git(t, sub, "commit", "-q", "-m", file)
	return git(t, sub, "rev-parse", "HEAD")
}

func adoptFolder(t *testing.T, e *Engine, dir string) *Adopted {
	t.Helper()
	res, err := e.AdoptFolder(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func wantGitlink(t *testing.T, m Manifest, p, oid string) {
	t.Helper()
	if got := entryAt(m, p); !got.Equal(&Entry{Type: TypeGitlink, OID: oid}) {
		t.Errorf("%s: %+v, want gitlink %s", p, got, oid)
	}
}

func gitlinkEdits(t *testing.T, e *Engine, wt string) []Edit {
	t.Helper()
	var out []Edit
	for _, ed := range allEdits(t, e, wt) {
		if ed.Path == "sub" {
			out = append(out, ed)
		}
	}
	return out
}

func TestGitlinkEntryJSON(t *testing.T) {
	oid := strings.Repeat("a", 40)
	g := Gitlink(oid)
	data, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"type":"gitlink","oid":"`+oid+`"}` {
		t.Errorf("marshalled as %s", data)
	}
	var back Entry
	if err := json.Unmarshal(data, &back); err != nil || !back.Equal(&g) {
		t.Errorf("read back %+v: %v", back, err)
	}
	other := Gitlink(strings.Repeat("b", 64))
	c := Entry{Type: TypeConflict, Kind: ConflictGitlink, Base: &g, Ours: &g, Theirs: &other}
	if data, err = json.Marshal(c); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &back); err != nil || !back.Equal(&c) {
		t.Errorf("conflict read back %+v: %v", back, err)
	}
	for _, bad := range []string{
		`{"type":"gitlink","oid":"abc"}`,
		`{"type":"gitlink","oid":"` + strings.Repeat("A", 40) + `"}`,
		`{"type":"gitlink","oid":"` + oid + `","hash":"` + strings.Repeat("c", 64) + `"}`,
		`{"type":"file","mode":"100644","hash":"` + strings.Repeat("c", 64) + `","oid":"` + oid + `"}`,
		`{"type":"conflict","kind":"gitlink","base":null,"ours":{"type":"gitlink","oid":"` + oid + `"},"theirs":null}`,
	} {
		if err := json.Unmarshal([]byte(bad), &back); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestMergeEntryGitlinks(t *testing.T) {
	e := newEngine(t)
	m := e.NewMerger(nil, MergeLabels{})
	a, b, c := Gitlink(strings.Repeat("a", 40)), Gitlink(strings.Repeat("b", 40)), Gitlink(strings.Repeat("c", 40))
	f := put(t, e, ModeFile, "x\n")
	ctx := context.Background()
	for _, tc := range []struct {
		name               string
		base, ours, theirs *Entry
		want               *Entry
		kind               string
	}{
		{"one side", &a, &b, &a, &b, ""},
		{"same", &a, &b, &b, &b, ""},
		{"both moved", &a, &b, &c, nil, ConflictGitlink},
		{"add/add", nil, &b, &c, nil, ConflictGitlink},
		{"moved and deleted", &a, &b, nil, nil, ConflictModifyDelete},
		{"file and gitlink", &a, f, &c, nil, ConflictType},
	} {
		got, _, err := m.MergeEntry(ctx, "sub", tc.base, tc.ours, tc.theirs)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if tc.kind != "" {
			if got == nil || got.Type != TypeConflict || got.Kind != tc.kind {
				t.Errorf("%s: %+v, want a %s conflict", tc.name, got, tc.kind)
			}
			continue
		}
		if !got.Equal(tc.want) {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
	// A gitlink side is never written in the conflicts folder.
	conflict := Entry{Type: TypeConflict, Kind: ConflictGitlink, Base: &a, Ours: &b, Theirs: &c}
	d := DiskForm("sub", conflict)
	if len(d.Theirs) != 0 || !entryAt(d.Files, "sub").Equal(&b) {
		t.Errorf("disk form: %+v", d)
	}
	st := conflictStatuses(Manifest{"sub": conflict})
	if len(st) != 1 || st[0].Theirs != "" || st[0].Commits == nil || st[0].Commits.Theirs != c.OID {
		t.Errorf("status: %+v", st)
	}
	// Nor is a tree of nothing but gitlinks: status shows no theirs.
	tree := Entry{Type: TypeTree, Tree: Manifest{"inner": c}}
	conflict = Entry{Type: TypeConflict, Kind: ConflictType, Ours: &b, Theirs: &tree}
	if d := DiskForm("sub", conflict); len(d.Theirs) != 0 {
		t.Errorf("disk form of a gitlink tree: %+v", d)
	}
	if st := conflictStatuses(Manifest{"sub": conflict}); len(st) != 1 || st[0].Theirs != "" {
		t.Errorf("status of a gitlink tree: %+v", st)
	}
}

// A commit in a submodule is an edit of its path, attributed like any;
// deinit records nothing; git rm deletes it.
func TestGitlinkSyncRecordsSubmoduleCommits(t *testing.T) {
	e := newEngine(t)
	proj, _, c1 := submoduleProject(t)
	ad := adoptFolder(t, e, proj.Dir)
	w, err := e.Worktree(ad.Worktree.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !w.Gitlinks {
		t.Fatal("a new worktree doesn't record gitlinks")
	}
	wantGitlink(t, headOf(t, e, w.ID).Manifest, "sub", c1)

	c2 := subCommit(t, proj.Dir, "lib.txt", "two\n")
	st, err := e.Status(context.Background(), proj.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Local) != 1 || st.Local[0].Path != "sub" {
		t.Errorf("status: %+v", st.Local)
	}
	doSync(t, e, proj.Dir, SyncOptions{Agent: "claude-code"})
	eds := gitlinkEdits(t, e, w.ID)
	if len(eds) != 1 || eds[0].Op != OpWrite || !eds[0].Before.Equal(&Entry{Type: TypeGitlink, OID: c1}) ||
		!eds[0].After.Equal(&Entry{Type: TypeGitlink, OID: c2}) || eds[0].Author.Kind != AuthorAgent {
		t.Fatalf("edits: %+v", eds)
	}
	// Files in the submodule are its own: nothing below it is recorded.
	write(t, filepath.Join(proj.Dir, "sub"), "scratch.txt", "dirty\n", 0o644)
	if res := doSync(t, e, proj.Dir, SyncOptions{IfChanged: true}); !res.UpToDate {
		t.Errorf("a file in the submodule was synced: %+v", res)
	}
	remove(t, filepath.Join(proj.Dir, "sub"), "scratch.txt")

	// Deinit: never a change.
	proj.Git("submodule", "deinit", "-q", "-f", "sub")
	if res := doSync(t, e, proj.Dir, SyncOptions{IfChanged: true}); !res.UpToDate {
		t.Errorf("deinit was recorded: %+v", res.Batches)
	}
	wantGitlink(t, headOf(t, e, w.ID).Manifest, "sub", c2)
	// git rm: removed.
	proj.Git("rm", "-q", "sub")
	doSync(t, e, proj.Dir, SyncOptions{})
	if _, ok := headOf(t, e, w.ID).Manifest["sub"]; ok {
		t.Error("git rm wasn't recorded")
	}
	if eds := gitlinkEdits(t, e, w.ID); len(eds) != 2 || eds[1].Op != OpDelete {
		t.Errorf("edits: %+v", eds)
	}
}

// A worktree created before gitlinks were recorded keeps skipping them.
func TestGitlinkLegacyWorktree(t *testing.T) {
	e := newEngine(t)
	proj, _, _ := submoduleProject(t)
	ad := adoptFolder(t, e, proj.Dir)
	w, err := e.Worktree(ad.Worktree.ID)
	if err != nil {
		t.Fatal(err)
	}
	// What an older Pairtree wrote: no gitlinks flag, and no gitlink.
	w.Gitlinks = false
	path, err := e.worktreePath(w.ID, WorktreeFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.WriteJSON(path, w); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "gitlinks") {
		t.Fatalf("worktree.json: %s", raw)
	}
	co := checkoutAt(t, e, proj.Dir)
	delete(co.Synced.Manifest, "sub")
	if err := e.saveCheckout(co); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{StartFile, HeadFile} {
		p, _ := e.worktreePath(w.ID, f)
		var st State
		if err := store.ReadJSON(p, &st); err != nil {
			t.Fatal(err)
		}
		delete(st.Manifest, "sub")
		if err := e.s.WriteJSON(p, st); err != nil {
			t.Fatal(err)
		}
	}
	subCommit(t, proj.Dir, "lib.txt", "two\n")
	if res := doSync(t, e, proj.Dir, SyncOptions{Agent: "claude-code", IfChanged: true}); !res.UpToDate {
		t.Errorf("a legacy worktree recorded its submodule: %+v", res.Batches)
	}
	// A merge with a worktree that records gitlinks is refused.
	nw := create(t, e, CreateOptions{Repo: proj.Dir}).Worktree
	if _, err := e.MergeWorktrees(context.Background(), nw.ID, w.ID, MergeOptions{}); !errors.Is(err, ErrGitlinkPolicy) {
		t.Errorf("mixed merge: %v", err)
	}
	if _, err := e.DiffWorktree(context.Background(), w.ID, DiffOptions{Merge: nw.ID}); !errors.Is(err, ErrGitlinkPolicy) {
		t.Errorf("mixed merge preview: %v", err)
	}
}

// A managed mount sets the submodule up at the recorded commit; a
// commit another checkout made leaves it awaiting, never switched, until
// the person checks it out; a third commit there conflicts.
func TestGitlinkMountAndAwaiting(t *testing.T) {
	e := newEngine(t)
	proj, _, c1 := submoduleProject(t)
	ad := adoptFolder(t, e, proj.Dir)
	b := mount(t, e, MountOptions{Worktree: ad.Worktree.ID, Dir: filepath.Join(tempDir(t), "b")}).Path
	sub := filepath.Join(b, "sub")
	if got := git(t, sub, "rev-parse", "HEAD"); got != c1 {
		t.Fatalf("mounted submodule at %s, want %s", got, c1)
	}
	if data, err := os.ReadFile(filepath.Join(sub, ".git")); err != nil || !strings.HasPrefix(string(data), "gitdir: ../.git/modules/") {
		t.Errorf("sub/.git: %q, %v", data, err)
	}
	if out := git(t, b, "status", "--porcelain", "--ignore-submodules=none"); out != "" {
		t.Errorf("git status in the checkout: %q", out)
	}
	if url := git(t, sub, "remote", "get-url", "origin"); url != git(t, proj.Dir, "config", "-f", ".gitmodules", "submodule.sub.url") {
		t.Errorf("submodule origin: %s", url)
	}

	c2 := subCommit(t, proj.Dir, "lib.txt", "two\n")
	doSync(t, e, proj.Dir, SyncOptions{})
	res := doSync(t, e, b, SyncOptions{})
	if len(res.Awaiting) != 1 || res.Awaiting[0] != (AwaitingStatus{Path: "sub", Has: c1, Index: c1, Wants: c2}) || !slices.Contains(res.NewlyAwaiting, "sub") {
		t.Fatalf("awaiting: %+v (new %v)", res.Awaiting, res.NewlyAwaiting)
	}
	if got := git(t, sub, "rev-parse", "HEAD"); got != c1 {
		t.Errorf("the sync switched the submodule to %s", got)
	}
	if again := doSync(t, e, b, SyncOptions{IfChanged: true}); !again.UpToDate || len(again.NewlyAwaiting) != 0 {
		t.Errorf("awaiting isn't idle: %+v", again)
	}
	st, err := e.Status(context.Background(), b)
	if err != nil {
		t.Fatal(err)
	}
	if cs := st; len(cs.Awaiting) != 1 || len(cs.Local) != 0 || len(cs.Remote) != 0 {
		t.Errorf("status: awaiting %+v, local %+v, remote %+v", cs.Awaiting, cs.Local, cs.Remote)
	}

	// The person reconciles: nothing is recorded, and it stops awaiting.
	git(t, sub, "fetch", "-q", filepath.Join(proj.Dir, "sub"), c2)
	git(t, sub, "checkout", "-q", "--detach", c2)
	st, err = e.Status(context.Background(), b)
	if err != nil {
		t.Fatal(err)
	}
	if cs := st; len(cs.Local) != 1 {
		t.Errorf("status doesn't show the reconciliation: %+v", cs.Local)
	}
	// A plain sync (not IfChanged) appends no batch for it either.
	n := len(allEdits(t, e, ad.Worktree.ID))
	logEnd := func() int64 {
		t.Helper()
		l, err := e.Store().WorktreeLog(ad.Worktree.ID, "edits.jsonl")
		if err != nil {
			t.Fatal(err)
		}
		end, err := l.End()
		if err != nil {
			t.Fatal(err)
		}
		return end
	}
	end := logEnd()
	if res := doSync(t, e, b, SyncOptions{}); len(res.Batches) != 0 || !res.UpToDate {
		t.Errorf("the reconciliation ran a transaction: %+v", res)
	}
	if co := checkoutAt(t, e, b); len(co.Synced.Awaiting) != 0 {
		t.Errorf("still awaiting: %v", co.Synced.Awaiting)
	}
	if got := len(allEdits(t, e, ad.Worktree.ID)); got != n {
		t.Errorf("the reconciliation recorded %d edits", got-n)
	}
	if got := logEnd(); got != end {
		t.Errorf("the reconciliation appended to the log: %d bytes, then %d", end, got)
	}

	// A third commit while awaiting: a gitlink conflict, resolved as it
	// is on disk.
	c3 := subCommit(t, proj.Dir, "lib.txt", "three\n")
	doSync(t, e, proj.Dir, SyncOptions{})
	doSync(t, e, b, SyncOptions{})
	c4 := subCommit(t, b, "other.txt", "b's\n")
	res = doSync(t, e, b, SyncOptions{})
	wantConflictsMade(t, res, "sub")
	c := headOf(t, e, ad.Worktree.ID).Manifest["sub"]
	if c.Kind != ConflictGitlink || c.Base.OID != c2 || c.Ours.OID != c4 || c.Theirs.OID != c3 {
		t.Fatalf("conflict: %+v", c)
	}
	if _, err := os.Lstat(filepath.Join(b, TheirsPath("sub"))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a gitlink side was written in the conflicts folder: %v", err)
	}
	doResolve(t, e, b, map[string]string{"sub": ResolveDisk})
	wantGitlink(t, headOf(t, e, ad.Worktree.ID).Manifest, "sub", c4)
	// The project folder now awaits b's commit.
	res = doSync(t, e, proj.Dir, SyncOptions{})
	if len(res.Awaiting) != 1 || res.Awaiting[0].Has != c3 || res.Awaiting[0].Wants != c4 {
		t.Errorf("project awaiting: %+v", res.Awaiting)
	}
}

// A mount takes a commit no other source has from another checkout of
// the worktree; with no source at all, the submodule is left
// uninitialized, which records nothing.
func TestGitlinkMountSources(t *testing.T) {
	e := newEngine(t)
	proj, _, c1 := submoduleProject(t)
	ad := adoptFolder(t, e, proj.Dir)
	b := mount(t, e, MountOptions{Worktree: ad.Worktree.ID, Dir: filepath.Join(tempDir(t), "b")}).Path
	c2 := subCommit(t, b, "lib.txt", "from b\n")
	doSync(t, e, b, SyncOptions{})
	c := mount(t, e, MountOptions{Worktree: ad.Worktree.ID, Dir: filepath.Join(tempDir(t), "c")}).Path
	if got := git(t, filepath.Join(c, "sub"), "rev-parse", "HEAD"); got != c2 {
		t.Errorf("c's submodule at %s, want %s from b", got, c2)
	}
	if got := git(t, c, "ls-files", "-s", "sub"); !strings.Contains(got, c2) {
		t.Errorf("c's index: %s", got)
	}

	// No source: the project's submodule is deinitialized, b's and c's
	// are gone.
	proj.Git("submodule", "deinit", "-q", "-f", "sub")
	for _, dir := range []string{b, c} {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	m := mount(t, e, MountOptions{Worktree: ad.Worktree.ID, Dir: filepath.Join(tempDir(t), "d")})
	if len(m.Warnings) == 0 || !strings.Contains(strings.Join(m.Warnings, "\n"), "isn't set up") {
		t.Errorf("warnings: %v", m.Warnings)
	}
	if names, err := os.ReadDir(filepath.Join(m.Path, "sub")); err != nil || len(names) != 0 {
		t.Errorf("sub: %v, %v", names, err)
	}
	if got := git(t, m.Path, "ls-files", "-s", "sub"); !strings.Contains(got, c2) {
		t.Errorf("d's index: %s", got)
	}
	if res := doSync(t, e, m.Path, SyncOptions{IfChanged: true}); !res.UpToDate || len(res.Awaiting) != 0 {
		t.Errorf("an uninitialized submodule was synced: %+v", res)
	}
	_ = c1
}

// A commit that moves a gitlink is matched to the edit that wrote it;
// the diff shows it as Git does.
func TestGitlinkCommitsAndDiff(t *testing.T) {
	e := newEngine(t)
	proj, _, c1 := submoduleProject(t)
	ad := adoptFolder(t, e, proj.Dir)
	c2 := subCommit(t, proj.Dir, "lib.txt", "two\n")
	doSync(t, e, proj.Dir, SyncOptions{})
	proj.Git("add", "sub")
	proj.Git("commit", "-q", "-m", "bump sub")
	res := doSync(t, e, proj.Dir, SyncOptions{})
	if len(res.Commits) != 1 || res.Commits[0].Paths["sub"] == 0 {
		t.Errorf("commits: %+v", res.Commits)
	}
	d, err := e.DiffWorktree(context.Background(), ad.Worktree.ID, DiffOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := d.WriteText(&b); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "-Subproject commit "+c1+"\n+Subproject commit "+c2+"\n") {
		t.Errorf("diff:\n%s", b.String())
	}
	if _, err := e.Blame(context.Background(), filepath.Join(proj.Dir, "sub"), BlameOptions{}); !errors.Is(err, ErrSubmodule) {
		t.Errorf("blame of a submodule: %v", err)
	}
	if res, err := e.GC(context.Background(), GCOptions{}); err != nil {
		t.Errorf("gc: %v", err)
	} else if len(res.Missing) != 0 {
		t.Errorf("gc: %+v", res)
	}
}

// A write back below a folder that became a repository after the plan
// (here, before an interrupted sync is recovered) is skipped, and the
// checkout's baseline keeps what it has there, so nothing is taken for a
// deletion once the repository goes.
func TestWritebackSkipsBelowNewRepository(t *testing.T) {
	for _, stop := range []string{"displace", "install"} {
		t.Run(stop, func(t *testing.T) {
			e := newEngine(t)
			w, a, b := twoCheckouts(t, e, syncRepo(t))
			write(t, a, "dir/a", "changed in a\n", 0o644)
			write(t, a, "dir/new", "new in a\n", 0o644)
			doSync(t, e, a, SyncOptions{})
			e.step = func(name string) error {
				if name == stop {
					return errCrash
				}
				return nil
			}
			if _, err := e.Sync(context.Background(), b, SyncOptions{}); !errors.Is(err, errCrash) {
				t.Fatalf("sync: %v", err)
			}
			e.step = nil
			// A save displaced after the plan: rescued, though the
			// operation is skipped.
			slots, _ := filepath.Glob(filepath.Join(b, ".pairtree", "displaced", "*", "*"))
			for _, s := range slots {
				if err := os.WriteFile(s, []byte("saved after the plan\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if stop == "install" && len(slots) == 0 {
				t.Fatal("nothing displaced")
			}
			git(t, filepath.Join(b, "dir"), "init", "-q")
			// The recovery finishes, skipping what is below the
			// repository; the sync's own transaction then refuses.
			if _, err := e.Sync(context.Background(), b, SyncOptions{}); !errors.Is(err, ErrCantSync) {
				t.Errorf("sync with the repository in the way: %v", err)
			}
			if co := checkoutAt(t, e, b); co.Pending != nil {
				t.Error("the recovery didn't finish")
			}
			if data, err := os.ReadFile(filepath.Join(b, "dir", "new")); err == nil {
				t.Errorf("written into the repository: %q", data)
			}
			rescued, _ := filepath.Glob(filepath.Join(b, ".pairtree", "rescued", "*", "*", "data"))
			if len(rescued) != len(slots) {
				t.Errorf("rescued %v, displaced %v", rescued, slots)
			}
			for _, r := range rescued {
				if data, _ := os.ReadFile(r); string(data) != "saved after the plan\n" {
					t.Errorf("rescued %q", data)
				}
			}
			if err := os.RemoveAll(filepath.Join(b, "dir", ".git")); err != nil {
				t.Fatal(err)
			}
			n := len(allEdits(t, e, w.ID))
			doSync(t, e, b, SyncOptions{})
			// Only the rescued save is recorded, no deletion.
			if got := len(allEdits(t, e, w.ID)); got != n+len(rescued) {
				t.Errorf("recorded %d edits once the repository went", got-n)
			}
			for _, ed := range allEdits(t, e, w.ID)[n:] {
				if ed.Op == OpDelete {
					t.Errorf("recorded a deletion: %+v", ed)
				}
			}
			wantSynced(t, e, w.ID, b)
		})
	}
}

func TestSetupSubmodulesRefusesOtherObjectFormat(t *testing.T) {
	e := newEngine(t)
	r := gittest.Init(t)
	r.Write("a", "a\n", 0o644)
	r.Commit("one")
	repo, err := gitx.Open(context.Background(), r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	w := &Worktree{ID: "wt_x", Gitlinks: true}
	_, err = e.setupSubmodules(context.Background(), repo, repo, w, Manifest{"sub": Gitlink(strings.Repeat("a", 64))})
	if !errors.Is(err, ErrCantSync) {
		t.Errorf("setup: %v", err)
	}
}

// A mount stopped before or after setting up submodules leaves nothing
// behind; the next one sets them up.
func TestGitlinkMountInterrupted(t *testing.T) {
	e := newEngine(t)
	proj, _, c1 := submoduleProject(t)
	ad := adoptFolder(t, e, proj.Dir)
	stop := errors.New("stopped")
	for _, step := range []string{"submodules", "link", "place"} {
		e.step = func(name string) error {
			if name == step {
				return stop
			}
			return nil
		}
		dir := filepath.Join(tempDir(t), "b")
		if _, err := e.Mount(context.Background(), MountOptions{Worktree: ad.Worktree.ID, Dir: dir}); !errors.Is(err, stop) {
			t.Fatalf("%s: %v", step, err)
		}
		if ents, _ := os.ReadDir(proj.Path(".pairtree/staging")); len(ents) != 0 {
			t.Errorf("%s: staging left behind: %v", step, ents)
		}
		if ents, _ := os.ReadDir(dir); len(ents) != 0 {
			t.Errorf("%s: left in the folder: %v", step, ents)
		}
	}
	e.step = nil
	b := mount(t, e, MountOptions{Worktree: ad.Worktree.ID, Dir: filepath.Join(tempDir(t), "b")}).Path
	if got := git(t, filepath.Join(b, "sub"), "rev-parse", "HEAD"); got != c1 {
		t.Errorf("submodule at %s", got)
	}
	if w, _ := e.Worktree(ad.Worktree.ID); len(w.Checkouts) != 2 {
		t.Errorf("checkouts: %+v", w.Checkouts)
	}
}

// A linked file at or below a submodule isn't linked; jj isn't set up
// for a project with submodules.
func TestGitlinkLinkedSkipped(t *testing.T) {
	e := newEngine(t)
	proj, _, _ := submoduleProject(t)
	proj.Write(".pairtree/linked", "sub\nsub/lib.txt\nlocal.env\n", 0o644)
	proj.Write(".gitignore", "local.env\n", 0o644)
	proj.Write("local.env", "secret\n", 0o644)
	proj.Commit("linked")
	ad := adoptFolder(t, e, proj.Dir)
	b := mount(t, e, MountOptions{Worktree: ad.Worktree.ID, Dir: filepath.Join(tempDir(t), "b")}).Path
	if fi, err := os.Lstat(filepath.Join(b, "sub")); err != nil || !fi.IsDir() {
		t.Errorf("sub: %v, %v", fi, err)
	}
	if fi, err := os.Lstat(filepath.Join(b, "sub", "lib.txt")); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Errorf("sub/lib.txt: %v, %v", fi, err)
	}
	if fi, err := os.Lstat(filepath.Join(b, "local.env")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("local.env isn't linked: %v, %v", fi, err)
	}
}

// A jj project whose worktree has a submodule is mounted with plain Git.
func TestGitlinkMountSkipsJJ(t *testing.T) {
	e := newEngine(t)
	gittest.RequireJJ(t)
	proj, _, c1 := submoduleProject(t)
	gittest.JJ(t, proj.Dir, "git", "init", "--colocate")
	w := create(t, e, CreateOptions{Repo: proj.Dir}).Worktree
	res := mount(t, e, MountOptions{Worktree: w.ID})
	if res.JJ || !hasWarning(res, "submodules") {
		t.Errorf("mount: jj %v, warnings %v", res.JJ, res.Warnings)
	}
	if got := git(t, filepath.Join(res.Path, "sub"), "rev-parse", "HEAD"); got != c1 {
		t.Errorf("submodule at %s", got)
	}
}

// A repository appearing during a sync, before a displacement or an
// install, is never written into, and nothing Pairtree moved away is
// taken for a deletion once it goes.
func TestWritebackGuardsEachMutation(t *testing.T) {
	for _, at := range []string{"displace", "install", "install-folders"} {
		t.Run(at, func(t *testing.T) {
			e := newEngine(t)
			w, a, b := twoCheckouts(t, e, syncRepo(t))
			// install-folders: the deep path is the only change, so the
			// repository appears right before its folders are made, and
			// only the guard on each of them can stop it.
			if at != "install-folders" {
				write(t, a, "dir/a", "changed in a\n", 0o644)
				write(t, a, "dir/new", "new in a\n", 0o644)
			}
			write(t, a, "dir/deep/er/f", "deep in a\n", 0o644)
			doSync(t, e, a, SyncOptions{})
			done := false
			e.step = func(name string) error {
				if name == at && !done {
					done = true
					git(t, filepath.Join(b, "dir"), "init", "-q")
				}
				return nil
			}
			res := doSync(t, e, b, SyncOptions{})
			e.step = nil
			if !strings.Contains(strings.Join(res.Warnings, "\n"), "isn't written back") {
				t.Errorf("warnings: %v", res.Warnings)
			}
			if data, err := os.ReadFile(filepath.Join(b, "dir", "a")); err == nil && string(data) == "changed in a\n" {
				t.Error("installed into the repository")
			}
			if _, err := os.Lstat(filepath.Join(b, "dir", "new")); err == nil {
				t.Error("dir/new installed into the repository")
			}
			if _, err := os.Lstat(filepath.Join(b, "dir", "deep")); err == nil {
				t.Error("a folder was made in the repository")
			}
			if err := os.RemoveAll(filepath.Join(b, "dir", ".git")); err != nil {
				t.Fatal(err)
			}
			n := len(allEdits(t, e, w.ID))
			doSync(t, e, b, SyncOptions{})
			if got := len(allEdits(t, e, w.ID)); got != n {
				t.Errorf("recorded %d edits once the repository went", got-n)
			}
			wantSynced(t, e, w.ID, b)
		})
	}
}

// A save made before an interrupted sync's displacement, below a
// repository that appeared since, is the person's: recorded once the
// repository goes, with its contents stored.
func TestWritebackSkippedSaveRecorded(t *testing.T) {
	e := newEngine(t)
	w, a, b := twoCheckouts(t, e, syncRepo(t))
	write(t, a, "dir/a", "changed in a\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	e.step = func(name string) error {
		if name == "displace" {
			return errCrash
		}
		return nil
	}
	if _, err := e.Sync(context.Background(), b, SyncOptions{}); !errors.Is(err, errCrash) {
		t.Fatalf("sync: %v", err)
	}
	e.step = nil
	write(t, b, "dir/a", "saved in b\n", 0o644)
	git(t, filepath.Join(b, "dir"), "init", "-q")
	doSync(t, e, b, SyncOptions{})
	co := checkoutAt(t, e, b)
	if co.Pending != nil {
		t.Fatal("still pending")
	}
	for p, ent := range co.Synced.Manifest {
		if has, err := e.s.HasBlob(ent.Hash); ent.Hash != "" && (err != nil || !has) {
			t.Errorf("%s: the checkout's entry names a missing blob", p)
		}
	}
	if err := os.RemoveAll(filepath.Join(b, "dir", ".git")); err != nil {
		t.Fatal(err)
	}
	doSync(t, e, b, SyncOptions{})
	wantFile(t, e, headOf(t, e, w.ID).Manifest, "dir/a", ModeFile, "saved in b\n")
}

// Removing a conflicted submodule with git rm makes the path ordinary:
// it resolves as it is on disk.
func TestGitlinkRemovedResolves(t *testing.T) {
	e := newEngine(t)
	proj, _, _ := submoduleProject(t)
	ad := adoptFolder(t, e, proj.Dir)
	b := mount(t, e, MountOptions{Worktree: ad.Worktree.ID, Dir: filepath.Join(tempDir(t), "b")}).Path
	// b replaces the submodule with a file; the project folder commits
	// in it: a type conflict, the submodule on disk here.
	git(t, b, "rm", "-q", "sub")
	write(t, b, "sub", "a file now\n", 0o644)
	doSync(t, e, b, SyncOptions{})
	subCommit(t, proj.Dir, "lib.txt", "two\n")
	res := doSync(t, e, proj.Dir, SyncOptions{})
	wantConflictsMade(t, res, "sub")
	proj.Git("add", ".gitmodules")
	proj.Git("rm", "-q", "-f", "sub")
	doResolve(t, e, proj.Dir, map[string]string{"sub": ResolveDisk})
	if _, ok := headOf(t, e, ad.Worktree.ID).Manifest["sub"]; ok {
		t.Errorf("sub: %+v", headOf(t, e, ad.Worktree.ID).Manifest["sub"])
	}
}

// A submodule replaced on disk by a repository of another object format
// is recorded at the index's commit.
func TestGitlinkCreateOtherObjectFormat(t *testing.T) {
	e := newEngine(t)
	proj, _, c1 := submoduleProject(t)
	proj.Git("submodule", "deinit", "-q", "-f", "sub")
	sub := proj.Path("sub")
	git(t, sub, "init", "-q", "--object-format=sha256")
	write(t, sub, "x", "x\n", 0o644)
	git(t, sub, "add", "x")
	git(t, sub, "commit", "-q", "-m", "x")
	res := create(t, e, CreateOptions{Repo: proj.Dir, FromWorkingCopy: true})
	wantGitlink(t, readStart(t, e, res.Worktree.ID), "sub", c1)
}

// Of two submodules whose names nest, the second isn't set up, and the
// first's repository stays.
func TestGitlinkMountNestedNames(t *testing.T) {
	e := newEngine(t)
	child := gittest.Init(t)
	child.Write("lib.txt", "one\n", 0o644)
	c1 := child.Commit("one")
	proj := gittest.Init(t)
	proj.Write("a.txt", "a\n", 0o644)
	proj.Git("-c", "protocol.file.allow=always", "submodule", "add", "-q", "--name", "group/first", child.Dir, "first")
	proj.Git("-c", "protocol.file.allow=always", "submodule", "add", "-q", child.Dir, "second")
	proj.Git("config", "-f", ".gitmodules", "--rename-section", "submodule.second", "submodule.group")
	proj.Commit("two subs")
	ad := adoptFolder(t, e, proj.Dir)
	m := mount(t, e, MountOptions{Worktree: ad.Worktree.ID, Dir: filepath.Join(tempDir(t), "b")})
	if got := git(t, filepath.Join(m.Path, "first"), "rev-parse", "HEAD"); got != c1 {
		t.Errorf("first at %s", got)
	}
	if !strings.Contains(strings.Join(m.Warnings, "\n"), "nests") {
		t.Errorf("warnings: %v", m.Warnings)
	}
	if out := git(t, filepath.Join(m.Path, "first"), "status", "--porcelain"); out != "" {
		t.Errorf("first: %q", out)
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"vendor/lib": "vendor/lib",
		"my lib":     "'my lib'",
		"it's":       `'it'\''s'`,
		"a*b":        "'a*b'",
		"":           "''",
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
	a := AwaitingStatus{Path: "-x y", Has: strings.Repeat("a", 40), Wants: strings.Repeat("b", 40)}
	if got := a.Advice(); !strings.Contains(got, "git -C './-x y' checkout") {
		t.Errorf("advice: %s", got)
	}
}

// A line-filtered search skips a submodule's edits, which have no lines.
func TestGitlinkSearchLines(t *testing.T) {
	e := newEngine(t)
	proj, _, _ := submoduleProject(t)
	ad := adoptFolder(t, e, proj.Dir)
	th, err := e.CreateThread(context.Background(), ThreadOptions{Title: "bump", Worktree: ad.Worktree.ID})
	if err != nil {
		t.Fatal(err)
	}
	subCommit(t, proj.Dir, "lib.txt", "two\n")
	doSync(t, e, proj.Dir, SyncOptions{Agent: "claude-code"})
	for q, n := range map[string]int{"wrote:sub": 1, "wrote:sub#L1-L2": 0} {
		pq, err := ParseQuery(q)
		if err != nil {
			t.Fatal(err)
		}
		ts, err := e.SearchThreads(pq)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if len(ts) != n || n == 1 && ts[0].ID != th.Thread.ID {
			t.Errorf("%s: %+v", q, ts)
		}
	}
}

// A deletion skipped below a repository stays to write: the next sync
// refuses while the repository is there, and once it goes the file is
// removed, not recorded as added again.
func TestWritebackSkippedDeletionKept(t *testing.T) {
	e := newEngine(t)
	w, a, b := twoCheckouts(t, e, syncRepo(t))
	remove(t, a, "dir/a")
	doSync(t, e, a, SyncOptions{})
	done := false
	e.step = func(name string) error {
		if name == "displace" && !done {
			done = true
			git(t, filepath.Join(b, "dir"), "init", "-q")
		}
		return nil
	}
	doSync(t, e, b, SyncOptions{})
	e.step = nil
	if _, err := e.Sync(context.Background(), b, SyncOptions{}); !errors.Is(err, ErrCantSync) {
		t.Errorf("sync with the repository there: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(b, "dir", ".git")); err != nil {
		t.Fatal(err)
	}
	n := len(allEdits(t, e, w.ID))
	doSync(t, e, b, SyncOptions{})
	if got := len(allEdits(t, e, w.ID)); got != n {
		t.Errorf("recorded %d edits: %+v", got-n, allEdits(t, e, w.ID)[n:])
	}
	if _, err := os.Lstat(filepath.Join(b, "dir", "a")); err == nil {
		t.Error("dir/a is still there")
	}
	wantSynced(t, e, w.ID, b)
}

// A submodule taken out of the index but left checked out (git rm
// --cached) is listed by Git as an untracked nested repository: it is
// still read as a submodule, at the commit checked out there.
func TestGitlinkUnstagedStillRead(t *testing.T) {
	e := newEngine(t)
	proj, _, c1 := submoduleProject(t)
	ad := adoptFolder(t, e, proj.Dir)
	proj.Git("rm", "-q", "--cached", "sub")
	if res := doSync(t, e, proj.Dir, SyncOptions{IfChanged: true}); !res.UpToDate {
		t.Errorf("unstaging was recorded: %+v", res.Batches)
	}
	wantGitlink(t, headOf(t, e, ad.Worktree.ID).Manifest, "sub", c1)
	c2 := subCommit(t, proj.Dir, "lib.txt", "two\n")
	doSync(t, e, proj.Dir, SyncOptions{})
	wantGitlink(t, headOf(t, e, ad.Worktree.ID).Manifest, "sub", c2)
}

// A .gitmodules that is a link is never followed, and one Git can't
// read doesn't stop the mount: its submodules are left uninitialized.
func TestGitlinkMountBadGitmodules(t *testing.T) {
	for _, tc := range []struct {
		name string
		bad  func(t *testing.T, proj *gittest.Repo)
	}{
		{"link", func(t *testing.T, proj *gittest.Repo) {
			target := filepath.Join(tempDir(t), "outside")
			data, err := os.ReadFile(proj.Path(".gitmodules"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, data, 0o644); err != nil {
				t.Fatal(err)
			}
			remove(t, proj.Dir, ".gitmodules")
			if err := os.Symlink(target, proj.Path(".gitmodules")); err != nil {
				t.Fatal(err)
			}
		}},
		{"malformed", func(t *testing.T, proj *gittest.Repo) {
			proj.Write(".gitmodules", "[submodule \"sub\"\n\tpath = sub\n", 0o644)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEngine(t)
			proj, _, _ := submoduleProject(t)
			tc.bad(t, proj)
			if tc.name != "link" {
				// Git checks out no commit holding a link there:
				// the link is only in what the worktree records.
				proj.Git("add", ".gitmodules")
				proj.Commit("bad .gitmodules")
			}
			ad := adoptFolder(t, e, proj.Dir)
			m := mount(t, e, MountOptions{Worktree: ad.Worktree.ID, Dir: filepath.Join(tempDir(t), "b")})
			if !strings.Contains(strings.Join(m.Warnings, "\n"), "reading .gitmodules") {
				t.Errorf("warnings: %v", m.Warnings)
			}
			if _, err := os.Stat(filepath.Join(m.Path, "sub", ".git")); err == nil {
				t.Error("sub was set up")
			}
		})
	}
}

// A submodule whose path Git would read as a pattern (s[u]b matches
// only "sub") is set up at that path.
func TestGitlinkMountLiteralPath(t *testing.T) {
	e := newEngine(t)
	child := gittest.Init(t)
	child.Write("lib.txt", "one\n", 0o644)
	c1 := child.Commit("one")
	proj := gittest.Init(t)
	proj.Write("a.txt", "a\n", 0o644)
	// sub, which the pattern s[u]b would match, sits beside it with no
	// source: setting s[u]b up mustn't touch it.
	for _, p := range []string{"s[u]b", "sub"} {
		proj.Git("-c", "protocol.file.allow=always", "submodule", "add", "-q", child.Dir, p)
	}
	proj.Commit("two subs")
	proj.Git("submodule", "deinit", "-q", "-f", "sub")
	ad := adoptFolder(t, e, proj.Dir)
	m := mount(t, e, MountOptions{Worktree: ad.Worktree.ID, Dir: filepath.Join(tempDir(t), "b")})
	if got := git(t, filepath.Join(m.Path, "s[u]b"), "rev-parse", "HEAD"); got != c1 {
		t.Errorf("s[u]b at %s", got)
	}
	if out, err := exec.Command("git", "-C", m.Path, "config", "--get", "submodule.sub.url").Output(); err == nil {
		t.Errorf("sub's url was set: %s", out)
	}
	if names, err := os.ReadDir(filepath.Join(m.Path, "sub")); err != nil || len(names) != 0 {
		t.Errorf("sub: %v, %v", names, err)
	}
	if w := strings.Join(m.Warnings, "\n"); strings.Contains(w, "s[u]b") || !strings.Contains(w, "sub") {
		t.Errorf("warnings: %s", w)
	}
}
