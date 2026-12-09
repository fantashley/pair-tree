package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func doResolve(t *testing.T, e *Engine, dir string, resolve map[string]string) *SyncResult {
	t.Helper()
	res, err := e.Resolve(context.Background(), dir, resolve, SyncOptions{})
	if err != nil {
		t.Fatalf("resolve %v in %s: %v", resolve, dir, err)
	}
	return res
}

// put stores data as a blob and returns a file entry for it.
func put(t *testing.T, e *Engine, mode, data string) *Entry {
	t.Helper()
	h, err := testPutBlob(e, []byte(data))
	if err != nil {
		t.Fatal(err)
	}
	ent := File(mode, h)
	return &ent
}

func symlinkEntry(t *testing.T, e *Engine, target string) *Entry {
	t.Helper()
	h, err := testPutBlob(e, []byte(target))
	if err != nil {
		t.Fatal(err)
	}
	ent := Symlink(h)
	return &ent
}

func TestMergeEntryTable(t *testing.T) {
	e := newEngine(t)
	guard, err := e.s.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Release()
	m := e.NewMerger(e.s.NewBlobBatch(guard), MergeLabels{Ours: "mine", Base: "old", Theirs: "yours"})
	ctx := context.Background()
	base := put(t, e, ModeFile, "1\n2\n3\n4\n5\n")
	ours := put(t, e, ModeFile, "one\n2\n3\n4\n5\n")
	theirs := put(t, e, ModeFile, "1\n2\n3\n4\nfive\n")
	clash := put(t, e, ModeFile, "uno\n2\n3\n4\n5\n")
	bin := put(t, e, ModeFile, "a\x00b")
	bin2 := put(t, e, ModeFile, "a\x00c")
	exec := put(t, e, ModeExecutable, "1\n2\n3\n4\n5\n")
	l1, l2, l3 := symlinkEntry(t, e, "x"), symlinkEntry(t, e, "y"), symlinkEntry(t, e, "z")

	type row struct {
		name               string
		base, ours, theirs *Entry
		kind               string // conflict kind, or "" for a result
		want               *Entry // the result, unless "merged"
		merged             string // the merged file's contents, if any
		warn               bool
	}
	rows := []row{
		{name: "only ours", base: base, ours: ours, theirs: base, want: ours},
		{name: "only theirs", base: base, ours: base, theirs: theirs, want: theirs},
		{name: "same change", base: base, ours: ours, theirs: ours, want: ours},
		{name: "both deleted", base: base, want: nil},
		{name: "text merged", base: base, ours: ours, theirs: theirs, merged: "one\n2\n3\n4\nfive\n"},
		{name: "text conflict", base: base, ours: ours, theirs: clash, kind: ConflictText,
			merged: "<<<<<<< mine:p\none\n=======\nuno\n>>>>>>> yours:p\n2\n3\n4\n5\n"},
		{name: "add/add text", ours: ours, theirs: clash, kind: ConflictText},
		{name: "add/add same", ours: ours, theirs: ours, want: ours},
		{name: "binary", base: base, ours: bin, theirs: bin2, kind: ConflictBinary},
		{name: "binary one side", base: base, ours: bin, theirs: theirs, kind: ConflictBinary},
		{name: "modified, deleted", base: base, ours: ours, kind: ConflictModifyDelete},
		{name: "deleted, modified", base: base, theirs: theirs, kind: ConflictModifyDelete},
		{name: "file and symlink", base: base, ours: ours, theirs: l1, kind: ConflictType},
		{name: "symlink and file", base: l1, ours: l2, theirs: ours, kind: ConflictType},
		{name: "symlinks", base: l1, ours: l2, theirs: l3, kind: ConflictSymlink},
		{name: "symlink one side", base: l1, ours: l2, theirs: l1, want: l2},
		{name: "mode and content", base: base, ours: exec, theirs: theirs, want: put(t, e, ModeExecutable, "1\n2\n3\n4\nfive\n")},
		{name: "mode diverges", ours: put(t, e, ModeFile, "same\n"), theirs: put(t, e, ModeExecutable, "same\n"), want: put(t, e, ModeFile, "same\n"), warn: true},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			got, warn, err := m.MergeEntry(ctx, "p", r.base, r.ours, r.theirs)
			if err != nil {
				t.Fatal(err)
			}
			if (len(warn) > 0) != r.warn {
				t.Errorf("warnings %q", warn)
			}
			if r.kind != "" {
				if got == nil || got.Type != TypeConflict || got.Kind != r.kind ||
					!got.Base.Equal(r.base) || !got.Ours.Equal(r.ours) || !got.Theirs.Equal(r.theirs) {
					t.Fatalf("got %+v, want a %s conflict", got, r.kind)
				}
				if err := got.Validate(); err != nil {
					t.Error(err)
				}
				if r.merged != "" && blob(t, e, File(ModeFile, got.Merged)) != r.merged {
					t.Errorf("merged %q", blob(t, e, File(ModeFile, got.Merged)))
				}
				if r.kind == ConflictText && !HasConflictMarkers([]byte(blob(t, e, File(ModeFile, got.Merged)))) {
					t.Error("no markers")
				}
				return
			}
			if r.merged != "" {
				if got == nil || got.Type != TypeFile || blob(t, e, *got) != r.merged {
					t.Fatalf("got %+v", got)
				}
				return
			}
			if !got.Equal(r.want) {
				t.Errorf("got %+v, want %+v", got, r.want)
			}
		})
	}
}

func TestMergeManifestsPrefixCollisions(t *testing.T) {
	e := newEngine(t)
	m := e.NewMerger(nil, MergeLabels{})
	a, a2, b, f := put(t, e, ModeFile, "a\n"), put(t, e, ModeFile, "a2\n"), put(t, e, ModeFile, "b\n"), put(t, e, ModeFile, "f\n")
	base := Manifest{"d/a": *a, "keep": *b}
	// Ours turned the folder into a file; theirs changed a file in it
	// and added another.
	ours := Manifest{"d": *f, "keep": *b}
	theirs := Manifest{"d/a": *a2, "d/sub/b": *b, "keep": *b}
	for _, swap := range []bool{false, true} {
		o, th := ours, theirs
		if swap {
			o, th = theirs, ours
		}
		res, err := m.MergeManifests(context.Background(), base, o, th)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(res.Conflicts, []string{"d"}) || len(res.Manifest) != 2 {
			t.Fatalf("swap %v: %+v", swap, res)
		}
		c := res.Manifest["d"]
		folder, file := c.Theirs, c.Ours
		if swap {
			folder, file = c.Ours, c.Theirs
		}
		wantTree := Tree(Manifest{"a": *a2, "sub/b": *b})
		if c.Kind != ConflictType || !c.Base.Equal(&Entry{Type: TypeTree, Tree: Manifest{"a": *a}}) ||
			!file.Equal(f) || !folder.Equal(&wantTree) {
			t.Errorf("swap %v: %+v", swap, c)
		}
		// It survives JSON.
		data, err := json.Marshal(res.Manifest)
		if err != nil {
			t.Fatal(err)
		}
		var back Manifest
		if err := json.Unmarshal(data, &back); err != nil {
			t.Fatal(err)
		}
		if got := back["d"]; !got.Equal(&c) {
			t.Errorf("JSON: %s", data)
		}
	}
	// A conflict can't be a side.
	if _, err := m.MergeManifests(context.Background(), base, Manifest{"d": {Type: TypeConflict, Kind: ConflictBinary, Ours: f}}, theirs); !errors.Is(err, ErrNestedConflict) {
		t.Errorf("nested: %v", err)
	}
}

func TestTreeSideJSON(t *testing.T) {
	h := strings.Repeat("ab", 32)
	for _, bad := range []string{
		`{"a":{"type":"tree","tree":{"x":{"type":"file","mode":"100644","hash":"` + h + `"}}}}`,
		`{"a":{"type":"conflict","kind":"type","base":null,"ours":{"type":"tree","tree":{}},"theirs":null}}`,
		`{"a":{"type":"conflict","kind":"type","base":null,"ours":{"type":"tree","tree":{"x":{"type":"file","mode":"100644","hash":"` + h + `"},"x/y":{"type":"file","mode":"100644","hash":"` + h + `"}}},"theirs":null}}`,
		`{"a":{"type":"conflict","kind":"text","base":null,"ours":{"type":"file","mode":"100644","hash":"` + h + `"},"theirs":{"type":"file","mode":"100644","hash":"` + h + `"}}}`,
		`{"a":{"type":"conflict","kind":"binary","base":null,"ours":null,"theirs":null,"merged":"` + h + `"}}`,
		`{"a":{"type":"conflict","kind":"other","base":null,"ours":null,"theirs":null}}`,
	} {
		var m Manifest
		if err := json.Unmarshal([]byte(bad), &m); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestOldCheckoutRecordReads(t *testing.T) {
	h := strings.Repeat("ab", 32)
	// A record from before conflicts: no disk entries.
	old := `{"id":"co_aaaaaaaaaaaa","worktree":"wt_aaaaaaaaaaaa","path":"/x","kind":"adopted",` +
		`"synced":{"seq":3,"manifest":{"a":{"type":"file","mode":"100644","hash":"` + h + `"}}},` +
		`"pending":null,"created":"2026-12-08T00:00:00Z"}`
	var co Checkout
	if err := json.Unmarshal([]byte(old), &co); err != nil {
		t.Fatal(err)
	}
	if co.Synced.Disk != nil || len(co.Synced.View()) != 1 {
		t.Errorf("%+v", co.Synced)
	}
	data, err := json.Marshal(co)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"disk"`) {
		t.Errorf("wrote %s", data)
	}
}

// conflictPair makes a worktree with checkouts A and B whose next sync
// of B conflicts on mod.txt: A changed it and synced, and B changed it
// otherwise.
func conflictPair(t *testing.T, aData, bData string) (e *Engine, wt, a, b string) {
	t.Helper()
	e = newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	write(t, a, "mod.txt", aData, 0o644)
	doSync(t, e, a, SyncOptions{})
	write(t, b, "mod.txt", bData, 0o644)
	return e, w.ID, a, b
}

func wantConflictsMade(t *testing.T, res *SyncResult, paths ...string) {
	t.Helper()
	if got := res.NewConflicts(); !slices.Equal(got, paths) {
		t.Fatalf("conflicts made: %v, want %v", got, paths)
	}
}

func read(t *testing.T, dir, p string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(p)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestSyncMergesText(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	r.Write("lines.txt", "1\n2\n3\n4\n5\n6\n", 0o644)
	r.Commit("lines")
	w, a, b := twoCheckouts(t, e, r)
	write(t, a, "lines.txt", "one\n2\n3\n4\n5\n6\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	write(t, b, "lines.txt", "1\n2\n3\n4\n5\nsix\n", 0o755)
	res := doSync(t, e, b, SyncOptions{})
	wantConflictsMade(t, res)
	eds := res.Batches[0].Edits
	if len(eds) != 1 || eds[0].Origin != OriginSync || blob(t, e, *eds[0].After) != "one\n2\n3\n4\n5\nsix\n" || eds[0].After.Mode != ModeExecutable {
		t.Fatalf("edits %+v", eds)
	}
	if !slices.Equal(res.Batches[0].Written, []string{"lines.txt"}) {
		t.Errorf("written %v", res.Batches[0].Written)
	}
	wantSynced(t, e, w.ID, b)
	doSync(t, e, a, SyncOptions{})
	wantSynced(t, e, w.ID, a)
}

func TestSyncTextConflict(t *testing.T) {
	e, wt, a, b := conflictPair(t, "from a\n", "from b\n")
	res := doSync(t, e, b, SyncOptions{})
	wantConflictsMade(t, res, "mod.txt")
	eds := res.Batches[0].Edits
	if len(eds) != 1 || eds[0].Origin != OriginConflict || eds[0].Op != OpWrite || eds[0].After.Kind != ConflictText {
		t.Fatalf("edits %+v", eds)
	}
	c := headOf(t, e, wt).Manifest["mod.txt"]
	if blob(t, e, *c.Ours) != "from b\n" || blob(t, e, *c.Theirs) != "from a\n" || blob(t, e, *c.Base) != "one\n" {
		t.Errorf("sides %+v", c)
	}
	marked := read(t, b, "mod.txt")
	if !strings.Contains(marked, "<<<<<<< disk (") || !strings.Contains(marked, ">>>>>>> worktree (seq 1):mod.txt") {
		t.Errorf("markers:\n%s", marked)
	}
	wantSynced(t, e, wt, b)
	// A shows the same file.
	doSync(t, e, a, SyncOptions{})
	wantSynced(t, e, wt, a)
	if got := read(t, a, "mod.txt"); got != marked {
		t.Errorf("A shows %q", got)
	}
	st, err := e.Status(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Conflicts) != 1 || st.Conflicts[0] != (ConflictStatus{Path: "mod.txt", Kind: ConflictText}) {
		t.Errorf("status conflicts %+v", st.Conflicts)
	}

	// Saved with markers still in it: still conflicted, nothing
	// recorded.
	write(t, a, "mod.txt", marked+"more\n", 0o644)
	if st, _ := e.Status(context.Background(), a); !slices.Equal(st.Unrecorded, []string{"mod.txt"}) || len(st.Local) != 0 {
		t.Errorf("status %+v", st)
	}
	res = doSync(t, e, a, SyncOptions{})
	if len(res.Batches[0].Edits) != 0 || !slices.Equal(res.Unrecorded, []string{"mod.txt"}) {
		t.Errorf("sync with markers: %+v", res)
	}
	if got := read(t, a, "mod.txt"); got != marked+"more\n" {
		t.Errorf("A's save was replaced: %q", got)
	}
	// Free of markers: resolved.
	write(t, a, "mod.txt", "from both\n", 0o644)
	if st, _ := e.Status(context.Background(), a); len(st.Unrecorded) != 0 || len(st.Local) != 1 {
		t.Errorf("status %+v", st)
	}
	res = doSync(t, e, a, SyncOptions{})
	eds = res.Batches[0].Edits
	if len(eds) != 1 || eds[0].Origin != OriginResolve || eds[0].Before.Type != TypeConflict || blob(t, e, *eds[0].After) != "from both\n" ||
		!slices.Equal(res.Batches[0].Resolved, []string{"mod.txt"}) {
		t.Fatalf("resolve edits %+v", eds)
	}
	if len(res.Conflicts) != 0 {
		t.Errorf("conflicts left %+v", res.Conflicts)
	}
	wantSynced(t, e, wt, a)
	doSync(t, e, b, SyncOptions{})
	wantSynced(t, e, wt, b)
}

func TestSyncBinaryConflictDiskForm(t *testing.T) {
	e, wt, a, b := conflictPair(t, "a\x00", "b\x00")
	res := doSync(t, e, b, SyncOptions{})
	wantConflictsMade(t, res, "mod.txt")
	if read(t, b, "mod.txt") != "b\x00" || read(t, b, ".pairtree/conflicts/mod.txt") != "a\x00" {
		t.Error("B's disk form")
	}
	if len(res.Batches[0].Written) != 0 {
		t.Errorf("wrote %v", res.Batches[0].Written)
	}
	wantSynced(t, e, wt, b)
	doSync(t, e, a, SyncOptions{})
	wantSynced(t, e, wt, a)
	// Both checkouts show it alike.
	if ga, gb := diskManifest(t, a, false), diskManifest(t, b, false); !reflect.DeepEqual(ga, gb) {
		t.Errorf("A %v\nB %v", ga, gb)
	}
	// A third checkout too.
	c := mount(t, e, MountOptions{Worktree: wt, Dir: filepath.Join(tempDir(t), "c")})
	if !slices.Equal(c.Conflicts, []string{"mod.txt"}) {
		t.Errorf("mounted %+v", c)
	}
	wantSynced(t, e, wt, c.Path)
	if ga, gc := diskManifest(t, a, false), diskManifest(t, c.Path, false); !reflect.DeepEqual(ga, gc) {
		t.Errorf("A %v\nC %v", ga, gc)
	}
	// Changes to a non-text conflict's files aren't recorded.
	write(t, a, "mod.txt", "edited\n", 0o644)
	res = doSync(t, e, a, SyncOptions{})
	if len(res.Batches[0].Edits) != 0 || !slices.Equal(res.Unrecorded, []string{"mod.txt"}) || read(t, a, "mod.txt") != "edited\n" {
		t.Errorf("sync %+v", res)
	}
	if st, _ := e.Status(context.Background(), a); !slices.Equal(st.Unrecorded, []string{"mod.txt"}) || len(st.Local) != 0 ||
		len(st.Conflicts) != 1 || st.Conflicts[0].Theirs != ".pairtree/conflicts/mod.txt" {
		t.Errorf("status %+v", st)
	}
	// Resolved as it is on disk.
	res = doResolve(t, e, a, map[string]string{"mod.txt": ResolveDisk})
	eds := res.Batches[0].Edits
	if len(eds) != 1 || eds[0].Origin != OriginResolve || blob(t, e, *eds[0].After) != "edited\n" {
		t.Fatalf("edits %+v", eds)
	}
	wantSynced(t, e, wt, a)
	for _, d := range []string{b, c.Path} {
		doSync(t, e, d, SyncOptions{})
		wantSynced(t, e, wt, d)
	}
}

func TestSyncModifyDelete(t *testing.T) {
	for _, ourDelete := range []bool{false, true} {
		t.Run(strconv.FormatBool(ourDelete), func(t *testing.T) {
			e := newEngine(t)
			r := syncRepo(t)
			w, a, b := twoCheckouts(t, e, r)
			if ourDelete {
				write(t, a, "mod.txt", "from a\n", 0o644)
				remove(t, b, "mod.txt")
			} else {
				remove(t, a, "mod.txt")
				write(t, b, "mod.txt", "from b\n", 0o644)
			}
			doSync(t, e, a, SyncOptions{})
			res := doSync(t, e, b, SyncOptions{})
			wantConflictsMade(t, res, "mod.txt")
			c := headOf(t, e, w.ID).Manifest["mod.txt"]
			if c.Kind != ConflictModifyDelete || (c.Ours == nil) != ourDelete || (c.Theirs == nil) == ourDelete {
				t.Fatalf("conflict %+v", c)
			}
			wantSynced(t, e, w.ID, b)
			doSync(t, e, a, SyncOptions{})
			wantSynced(t, e, w.ID, a)
			if ourDelete {
				if _, err := os.Lstat(filepath.Join(a, "mod.txt")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("A has mod.txt: %v", err)
				}
				if read(t, a, ".pairtree/conflicts/mod.txt") != "from a\n" {
					t.Error("theirs")
				}
			} else if read(t, a, "mod.txt") != "from b\n" {
				t.Error("ours")
			}
			// Taking theirs.
			doResolve(t, e, a, map[string]string{"mod.txt": ResolveTheirs})
			st := headOf(t, e, w.ID)
			if ourDelete {
				wantFile(t, e, st.Manifest, "mod.txt", ModeFile, "from a\n")
			} else {
				wantAbsent(t, st.Manifest, "mod.txt")
			}
			wantSynced(t, e, w.ID, a)
			doSync(t, e, b, SyncOptions{})
			wantSynced(t, e, w.ID, b)
		})
	}
}

func TestSyncTypeConflicts(t *testing.T) {
	t.Run("file and symlink", func(t *testing.T) {
		e, wt, a, b := conflictPair(t, "from a\n", "")
		remove(t, b, "mod.txt")
		symlink(t, b, "keep.txt", "mod.txt")
		res := doSync(t, e, b, SyncOptions{})
		wantConflictsMade(t, res, "mod.txt")
		c := headOf(t, e, wt).Manifest["mod.txt"]
		if c.Kind != ConflictType || c.Ours.Type != TypeSymlink || c.Theirs.Type != TypeFile {
			t.Fatalf("%+v", c)
		}
		wantSynced(t, e, wt, b)
		doSync(t, e, a, SyncOptions{})
		wantSynced(t, e, wt, a)
		if target, err := os.Readlink(filepath.Join(a, "mod.txt")); err != nil || target != "keep.txt" {
			t.Errorf("A: %q %v", target, err)
		}
		doResolve(t, e, a, map[string]string{"mod.txt": ResolveOurs})
		wantSymlink(t, e, headOf(t, e, wt).Manifest, "mod.txt", "keep.txt")
		doSync(t, e, b, SyncOptions{})
		wantSynced(t, e, wt, b)
	})
	// A folder becoming a file on one side while the other changes a
	// file in it: a prefix collision, folded into a type conflict that
	// holds the subtree, on either side.
	for _, fileInB := range []bool{false, true} {
		t.Run("folder and file, file in B "+strconv.FormatBool(fileInB), func(t *testing.T) {
			e := newEngine(t)
			r := syncRepo(t)
			w, a, b := twoCheckouts(t, e, r)
			fileSide, folderSide := a, b
			if fileInB {
				fileSide, folderSide = b, a
			}
			remove(t, fileSide, "dir")
			write(t, fileSide, "dir", "a file\n", 0o644)
			write(t, folderSide, "dir/a", "changed\n", 0o644)
			write(t, folderSide, "dir/new", "new\n", 0o644)
			doSync(t, e, a, SyncOptions{})
			res := doSync(t, e, b, SyncOptions{})
			wantConflictsMade(t, res, "dir")
			st := headOf(t, e, w.ID)
			c := st.Manifest["dir"]
			file, folder := c.Theirs, c.Ours
			if fileInB {
				file, folder = c.Ours, c.Theirs
			}
			if c.Kind != ConflictType || file.Type != TypeFile || folder.Type != TypeTree || len(folder.Tree) != 3 ||
				c.Base.Type != TypeTree || len(c.Base.Tree) != 2 {
				t.Fatalf("%+v", c)
			}
			for p := range st.Manifest {
				if strings.HasPrefix(p, "dir/") {
					t.Errorf("%s left beside the conflict", p)
				}
			}
			wantSynced(t, e, w.ID, b)
			doSync(t, e, a, SyncOptions{})
			wantSynced(t, e, w.ID, a)
			// Ours (B's side) is at the path in both, theirs below
			// .pairtree/conflicts/.
			if fileInB {
				if read(t, a, "dir") != "a file\n" || read(t, a, ".pairtree/conflicts/dir/new") != "new\n" {
					t.Error("disk form")
				}
			} else if read(t, a, "dir/new") != "new\n" || read(t, a, ".pairtree/conflicts/dir") != "a file\n" {
				t.Error("disk form")
			}
			if ga, gb := diskManifest(t, a, false), diskManifest(t, b, false); !reflect.DeepEqual(ga, gb) {
				t.Errorf("A %v\nB %v", ga, gb)
			}
			// Edits below a conflicted folder aren't recorded.
			if !fileInB {
				write(t, a, "dir/new", "newer\n", 0o644)
				write(t, a, "dir/another", "x\n", 0o644)
				res := doSync(t, e, a, SyncOptions{})
				if len(res.Batches[0].Edits) != 0 || !slices.Equal(res.Unrecorded, []string{"dir/another", "dir/new"}) {
					t.Errorf("sync %+v", res)
				}
				// Resolving as it is records the subtree on disk.
				doResolve(t, e, a, map[string]string{"dir": ResolveDisk})
				st := headOf(t, e, w.ID)
				wantFile(t, e, st.Manifest, "dir/new", ModeFile, "newer\n")
				wantFile(t, e, st.Manifest, "dir/another", ModeFile, "x\n")
				wantFile(t, e, st.Manifest, "dir/a", ModeFile, "changed\n")
			} else {
				doResolve(t, e, a, map[string]string{"dir": ResolveTheirs})
				st := headOf(t, e, w.ID)
				wantFile(t, e, st.Manifest, "dir/new", ModeFile, "new\n")
				wantAbsent(t, st.Manifest, "dir")
			}
			wantSynced(t, e, w.ID, a)
			doSync(t, e, b, SyncOptions{})
			wantSynced(t, e, w.ID, b)
		})
	}
}

func TestSyncModeDiverges(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	write(t, a, "new.sh", "same\n", 0o755)
	doSync(t, e, a, SyncOptions{})
	write(t, b, "new.sh", "same\n", 0o644)
	res := doSync(t, e, b, SyncOptions{})
	wantConflictsMade(t, res)
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "new.sh") {
		t.Errorf("warnings %q", res.Warnings)
	}
	wantFile(t, e, headOf(t, e, w.ID).Manifest, "new.sh", ModeFile, "same\n")
	wantSynced(t, e, w.ID, b)
}

func TestResolve(t *testing.T) {
	t.Run("ours", func(t *testing.T) {
		e, wt, _, b := conflictPair(t, "from a\n", "from b\n")
		doSync(t, e, b, SyncOptions{})
		res := doResolve(t, e, b, map[string]string{"mod.txt": ResolveOurs})
		if !slices.Equal(res.Batches[len(res.Batches)-1].Resolved, []string{"mod.txt"}) {
			t.Errorf("%+v", res)
		}
		wantFile(t, e, headOf(t, e, wt).Manifest, "mod.txt", ModeFile, "from b\n")
		wantSynced(t, e, wt, b)
	})
	t.Run("theirs", func(t *testing.T) {
		e, wt, _, b := conflictPair(t, "from a\n", "from b\n")
		doSync(t, e, b, SyncOptions{})
		doResolve(t, e, b, map[string]string{"mod.txt": ResolveTheirs})
		wantFile(t, e, headOf(t, e, wt).Manifest, "mod.txt", ModeFile, "from a\n")
		wantSynced(t, e, wt, b)
	})
	t.Run("nothing", func(t *testing.T) {
		e, wt, a, b := conflictPair(t, "a\x00", "b\x00")
		doSync(t, e, b, SyncOptions{})
		remove(t, b, "mod.txt")
		doResolve(t, e, b, map[string]string{"mod.txt": ResolveDisk})
		wantAbsent(t, headOf(t, e, wt).Manifest, "mod.txt")
		wantSynced(t, e, wt, b)
		doSync(t, e, a, SyncOptions{})
		wantSynced(t, e, wt, a)
	})
	t.Run("refusals", func(t *testing.T) {
		e, _, _, b := conflictPair(t, "a\x00", "b\x00")
		doSync(t, e, b, SyncOptions{})
		if _, err := e.Resolve(context.Background(), b, map[string]string{"keep.txt": ResolveDisk}, SyncOptions{}); !errors.Is(err, ErrNotConflicted) {
			t.Errorf("not conflicted: %v", err)
		}
		write(t, b, "mod.txt", "edited\n", 0o644)
		if _, err := e.Resolve(context.Background(), b, map[string]string{"mod.txt": ResolveTheirs}, SyncOptions{}); !errors.Is(err, ErrConflictChanged) {
			t.Errorf("changed: %v", err)
		}
		if read(t, b, "mod.txt") != "edited\n" {
			t.Error("the edit went")
		}
	})
	t.Run("not shown yet", func(t *testing.T) {
		// A resolves a conflict its last sync hasn't written: refused,
		// since what A has there may be A's own work.
		e, wt, a, b := conflictPair(t, "a\x00", "b\x00")
		doSync(t, e, b, SyncOptions{})
		write(t, a, "mod.txt", "a's work\n", 0o644)
		before := fullListing(t, a)
		if _, err := e.Resolve(context.Background(), a, map[string]string{"mod.txt": ResolveDisk}, SyncOptions{}); !errors.Is(err, ErrConflictNotShown) {
			t.Fatalf("resolve: %v", err)
		}
		if got := fullListing(t, a); !reflect.DeepEqual(got, before) {
			t.Error("disk changed")
		}
		doSync(t, e, a, SyncOptions{})
		doResolve(t, e, a, map[string]string{"mod.txt": ResolveTheirs})
		wantFile(t, e, headOf(t, e, wt).Manifest, "mod.txt", ModeFile, "a\x00")
		wantTree(t, e, a, headOf(t, e, wt).Manifest)
	})
	t.Run("ignored content", func(t *testing.T) {
		// A folder conflict resolved as it is on disk, with a file Git
		// ignores inside: refused, since the subtree would leave it out.
		e := newEngine(t)
		r := syncRepo(t)
		w, a, b := twoCheckouts(t, e, r)
		write(t, b, ".gitignore", "*.log\n", 0o644)
		doSync(t, e, b, SyncOptions{})
		doSync(t, e, a, SyncOptions{})
		remove(t, a, "dir")
		write(t, a, "dir", "a file\n", 0o644)
		doSync(t, e, a, SyncOptions{})
		write(t, b, "dir/a", "changed\n", 0o644)
		doSync(t, e, b, SyncOptions{})
		write(t, b, "dir/local.log", "ignored\n", 0o644)
		_, err := e.Resolve(context.Background(), b, map[string]string{"dir": ResolveDisk}, SyncOptions{})
		if !errors.Is(err, ErrCantSync) || !strings.Contains(err.Error(), "dir/local.log") {
			t.Fatalf("resolve: %v", err)
		}
		if c := headOf(t, e, w.ID).Manifest["dir"]; c.Type != TypeConflict {
			t.Errorf("resolved: %+v", c)
		}
		remove(t, b, "dir/local.log")
		doResolve(t, e, b, map[string]string{"dir": ResolveDisk})
	})
	t.Run("unrecordable content", func(t *testing.T) {
		e, wt, _, b := conflictPair(t, "a\x00", "b\x00")
		doSync(t, e, b, SyncOptions{})
		remove(t, b, "mod.txt")
		if err := syscall.Mkfifo(filepath.Join(b, "mod.txt"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Resolve(context.Background(), b, map[string]string{"mod.txt": ResolveDisk}, SyncOptions{}); !errors.Is(err, ErrCantSync) {
			t.Fatalf("resolve: %v", err)
		}
		if c := headOf(t, e, wt).Manifest["mod.txt"]; c.Type != TypeConflict {
			t.Errorf("resolved: %+v", c)
		}
	})
}

// TestConflictResolvedElsewhereRescues: B edits a conflicted file it
// can't record; A resolves the conflict. B's sync writes the resolution,
// moving B's edit to a rescue slot marked kept: nothing is lost, and
// nothing unrecorded is recorded over the resolution.
func TestConflictResolvedElsewhereRescues(t *testing.T) {
	e, wt, a, b := conflictPair(t, "a\x00", "b\x00")
	doSync(t, e, b, SyncOptions{})
	doSync(t, e, a, SyncOptions{})
	write(t, b, "mod.txt", "b's work\n", 0o644)
	doSync(t, e, b, SyncOptions{}) // unrecorded
	doResolve(t, e, a, map[string]string{"mod.txt": ResolveTheirs})
	res := doSync(t, e, b, SyncOptions{})
	if !slices.Equal(res.Batches[0].SetAside, []string{"mod.txt"}) || len(res.Batches[0].Rescued) != 0 {
		t.Fatalf("sync %+v", res)
	}
	wantKept(t, b, "b's work\n")
	if res := doSync(t, e, b, SyncOptions{IfChanged: true}); !res.UpToDate || !strings.Contains(strings.Join(res.Warnings, "\n"), "kept at") {
		t.Errorf("next sync %+v", res)
	}
	wantFile(t, e, headOf(t, e, wt).Manifest, "mod.txt", ModeFile, "a\x00")
	wantTree(t, e, b, headOf(t, e, wt).Manifest)
}

// wantKept checks that the checkout has one rescue slot, marked kept,
// holding data.
func wantKept(t *testing.T, dir, data string) {
	t.Helper()
	slots, _ := filepath.Glob(filepath.Join(dir, rescuedDir, "*", "*", "data"))
	if len(slots) != 1 {
		t.Fatalf("slots %v", slots)
	}
	if got, _ := os.ReadFile(slots[0]); string(got) != data {
		t.Errorf("rescued %q", got)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(slots[0]), keptFile)); err != nil {
		t.Errorf("not kept: %v", err)
	}
}

// TestConflictSubtreeResolvedElsewhere: a file B added below a
// conflicted folder is unrecorded; when A resolves the folder into a
// file, B's sync moves the new file aside (kept) so the folder can go.
func TestConflictSubtreeResolvedElsewhere(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	remove(t, a, "dir")
	write(t, a, "dir", "a file\n", 0o644)
	write(t, b, "dir/a", "changed\n", 0o644)
	doSync(t, e, a, SyncOptions{})
	doSync(t, e, b, SyncOptions{})
	doSync(t, e, a, SyncOptions{})
	write(t, b, "dir/new", "b's new file\n", 0o644)
	doSync(t, e, b, SyncOptions{})
	doResolve(t, e, a, map[string]string{"dir": ResolveTheirs})
	wantFile(t, e, headOf(t, e, w.ID).Manifest, "dir", ModeFile, "a file\n")
	doSync(t, e, b, SyncOptions{})
	wantKept(t, b, "b's new file\n")
	wantTree(t, e, b, headOf(t, e, w.ID).Manifest)
}

// TestConflictAdopted: adopting a folder writes nothing, so the first
// sync writes the conflicts: a missing file is installed, and a file of
// the folder's own in the way is kept, never taken for a resolution.
func TestConflictAdopted(t *testing.T) {
	for _, own := range []bool{false, true} {
		t.Run(strconv.FormatBool(own), func(t *testing.T) {
			e := newEngine(t)
			r := syncRepo(t)
			w, a, b := twoCheckouts(t, e, r)
			write(t, a, "mod.txt", "from a\n", 0o644)
			doSync(t, e, a, SyncOptions{})
			write(t, b, "mod.txt", "from b\n", 0o644)
			doSync(t, e, b, SyncOptions{})
			// The project folder still has the original mod.txt.
			if own {
				write(t, r.Dir, "mod.txt", "the folder's own, no markers\n", 0o644)
			} else {
				remove(t, r.Dir, "mod.txt")
			}
			mount(t, e, MountOptions{Worktree: w.ID, Dir: r.Dir, Existing: true})
			res := doSync(t, e, r.Dir, SyncOptions{})
			for _, br := range res.Batches {
				for _, ed := range br.Edits {
					t.Errorf("recorded %s %s (%s)", ed.Op, ed.Path, ed.Origin)
				}
			}
			st := headOf(t, e, w.ID)
			if c := st.Manifest["mod.txt"]; c.Type != TypeConflict {
				t.Fatalf("mod.txt: %+v", c)
			}
			if read(t, r.Dir, "mod.txt") != read(t, b, "mod.txt") {
				t.Errorf("mod.txt: %q", read(t, r.Dir, "mod.txt"))
			}
			if own {
				wantKept(t, r.Dir, "the folder's own, no markers\n")
			}
			if st, _ := e.Status(context.Background(), r.Dir); len(st.Unrecorded) != 0 || len(st.Local) != 0 {
				t.Errorf("status %+v", st)
			}
		})
	}
}

// TestConflictsFolderRepaired: every sync, even one with nothing to
// record, puts back what is missing from .pairtree/conflicts/.
func TestConflictsFolderRepaired(t *testing.T) {
	e, wt, _, b := conflictPair(t, "a\x00", "b\x00")
	doSync(t, e, b, SyncOptions{})
	remove(t, b, ConflictsDir+"/mod.txt")
	write(t, b, ConflictsDir+"/stray", "x", 0o644)
	res := doSync(t, e, b, SyncOptions{IfChanged: true})
	if !res.UpToDate {
		t.Errorf("not up to date: %+v", res)
	}
	wantConflictsFolder(t, e, b, headOf(t, e, wt).Manifest)
}

// TestConflictStatusOverNewConflict: status says a change on disk to a
// path the worktree made a conflict since the last sync won't be
// recorded.
func TestConflictStatusOverNewConflict(t *testing.T) {
	e, wt, _, b := conflictPair(t, "a\x00", "b\x00")
	c := mount(t, e, MountOptions{Worktree: wt, Dir: filepath.Join(tempDir(t), "c")}).Path
	doSync(t, e, b, SyncOptions{})
	write(t, c, "mod.txt", "c's work\n", 0o644)
	st, err := e.Status(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(st.Unrecorded, []string{"mod.txt"}) || len(st.Local) != 0 {
		t.Errorf("status %+v", st)
	}
}

// TestConflictSaveRacesWriteback: a save to a conflicted path while the
// sync that writes the conflict runs is rescued and kept, never lost.
func TestConflictSaveRacesWriteback(t *testing.T) {
	e, wt, _, b := conflictPair(t, "from a\n", "from b\n")
	saved := false
	e.step = func(name string) error {
		if name == "displace" && !saved {
			saved = true
			write(t, b, "mod.txt", "saved during the sync\n", 0o644)
		}
		return nil
	}
	res, err := e.Sync(context.Background(), b, SyncOptions{})
	e.step = nil
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Batches[0].Rescued, []string{"mod.txt"}) {
		t.Fatalf("batches %+v", res.Batches)
	}
	if len(res.Warnings) == 0 || !strings.Contains(strings.Join(res.Warnings, "\n"), "conflicted") {
		t.Errorf("warnings %q", res.Warnings)
	}
	// The rescue slot is kept.
	slots, _ := filepath.Glob(filepath.Join(b, rescuedDir, "*", "*", "data"))
	if len(slots) != 1 {
		t.Fatalf("slots %v", slots)
	}
	if data, _ := os.ReadFile(slots[0]); string(data) != "saved during the sync\n" {
		t.Errorf("rescued %q", data)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(slots[0]), keptFile)); err != nil {
		t.Errorf("slot not marked kept: %v", err)
	}
	// It is never recorded, not even once the conflict is resolved,
	// which it would undo: it stays, and every sync warns about it.
	doResolve(t, e, b, map[string]string{"mod.txt": ResolveOurs})
	res = doSync(t, e, b, SyncOptions{})
	if !strings.Contains(strings.Join(res.Warnings, "\n"), "kept at") {
		t.Errorf("warnings %q", res.Warnings)
	}
	if st, _ := e.Status(context.Background(), b); len(st.Rescued) != 0 || !strings.Contains(strings.Join(st.Warnings, "\n"), "kept at") {
		t.Errorf("status %+v", st)
	}
	if data, err := os.ReadFile(slots[0]); err != nil || string(data) != "saved during the sync\n" {
		t.Errorf("slot %q %v", data, err)
	}
	wantFile(t, e, headOf(t, e, wt).Manifest, "mod.txt", ModeFile, "from b\n")
	wantTree(t, e, b, headOf(t, e, wt).Manifest)
}

// TestConflictSyncInterrupted stops a sync that makes conflicts before
// each of its steps in turn; the next sync finishes it.
func TestConflictSyncInterrupted(t *testing.T) {
	for k := 1; ; k++ {
		done := false
		t.Run(strconv.Itoa(k), func(t *testing.T) {
			e := newEngine(t)
			r := syncRepo(t)
			w, a, b := twoCheckouts(t, e, r)
			write(t, a, "mod.txt", "from a\n", 0o644)
			write(t, a, "keep.txt", "a\x00", 0o644)
			remove(t, a, "dir")
			write(t, a, "dir", "a file\n", 0o644)
			doSync(t, e, a, SyncOptions{})
			write(t, b, "mod.txt", "from b\n", 0o644)
			write(t, b, "keep.txt", "b\x00", 0o644)
			write(t, b, "dir/a", "changed\n", 0o644)
			write(t, b, "other.txt", "b\n", 0o644)
			hook, seen, at := crashAt(k)
			e.step = hook
			_, err := e.Sync(context.Background(), b, SyncOptions{})
			e.step = nil
			if *seen < k {
				done = true
				if err != nil {
					t.Fatal(err)
				}
			} else {
				if !errors.Is(err, errCrash) {
					t.Fatalf("stopped at %s: %v", *at, err)
				}
				doSync(t, e, b, SyncOptions{})
			}
			wantSynced(t, e, w.ID, b)
			st := headOf(t, e, w.ID)
			if got := conflictPaths(st.Manifest); !slices.Equal(got, []string{"dir", "keep.txt", "mod.txt"}) {
				t.Fatalf("conflicts %v", got)
			}
			wantFile(t, e, st.Manifest, "other.txt", ModeFile, "b\n")
			count := map[string]int{}
			for _, ed := range allEdits(t, e, w.ID) {
				if ed.Origin == OriginConflict && ed.After != nil {
					count[ed.Path]++
				}
			}
			if !reflect.DeepEqual(count, map[string]int{"dir": 1, "keep.txt": 1, "mod.txt": 1}) {
				t.Errorf("conflict edits %v", count)
			}
			doSync(t, e, a, SyncOptions{})
			wantSynced(t, e, w.ID, a)
		})
		if done || k > 200 {
			break
		}
	}
}

// TestConflictMountedCheckoutsIdentical: every checkout of a worktree,
// a new mount included, shows its conflicts alike.
func TestConflictMountedCheckoutsIdentical(t *testing.T) {
	e, wt, a, b := conflictPair(t, "from a\n", "from b\n")
	write(t, a, "bin", "a\x00", 0o644)
	doSync(t, e, a, SyncOptions{})
	write(t, b, "bin", "b\x00", 0o644)
	doSync(t, e, b, SyncOptions{})
	c := mount(t, e, MountOptions{Worktree: wt, Dir: filepath.Join(tempDir(t), "c")})
	doSync(t, e, a, SyncOptions{})
	for _, d := range []string{a, c.Path} {
		if gb, gd := diskManifest(t, b, false), diskManifest(t, d, false); !reflect.DeepEqual(gb, gd) {
			t.Errorf("B %v\n%s %v", gb, d, gd)
		}
	}
	co := checkoutAt(t, e, c.Path)
	if len(co.Synced.Disk) != 2 || co.Synced.Disk["bin"].Conflict != "bin" {
		t.Errorf("disk entries %+v", co.Synced.Disk)
	}
}

// TestConflictOverLocalChange: C changed a path that, since C's last
// sync, became a conflict made by A and B. C's change can't be merged
// into the conflict: the writeback rescues it, and it is kept, never
// lost, while C shows the conflict like every other checkout.
func TestConflictOverLocalChange(t *testing.T) {
	e, wt, a, b := conflictPair(t, "a\x00", "b\x00")
	c := mount(t, e, MountOptions{Worktree: wt, Dir: filepath.Join(tempDir(t), "c")}).Path
	// Mounted after A's sync: C's last sync is at seq 1.
	doSync(t, e, b, SyncOptions{})
	write(t, c, "mod.txt", "c's work\n", 0o644)
	res := doSync(t, e, c, SyncOptions{})
	if !slices.Equal(res.Batches[0].SetAside, []string{"mod.txt"}) {
		t.Fatalf("sync %+v", res)
	}
	wantKept(t, c, "c's work\n")
	doSync(t, e, a, SyncOptions{})
	if ga, gc := diskManifest(t, a, true), diskManifest(t, c, true); !reflect.DeepEqual(ga, gc) {
		t.Errorf("A %v\nC %v", ga, gc)
	}
	wantConflictsFolder(t, e, c, headOf(t, e, wt).Manifest)
}

// TestConflictResolvedToRecordedEntry: B edits a conflicted file it
// can't record; A resolves the conflict to the side B shows at the path.
// B's sync moves the edit aside (kept) rather than leave it to be
// recorded over the resolution.
func TestConflictResolvedToRecordedEntry(t *testing.T) {
	e, wt, a, b := conflictPair(t, "a\x00", "b\x00")
	doSync(t, e, b, SyncOptions{})
	doSync(t, e, a, SyncOptions{})
	ours := read(t, a, "mod.txt")
	write(t, b, "mod.txt", "b's work\n", 0o644)
	doSync(t, e, b, SyncOptions{})
	doResolve(t, e, a, map[string]string{"mod.txt": ResolveOurs})
	res := doSync(t, e, b, SyncOptions{})
	if !slices.Equal(res.Batches[0].SetAside, []string{"mod.txt"}) {
		t.Fatalf("sync %+v", res)
	}
	wantKept(t, b, "b's work\n")
	doSync(t, e, b, SyncOptions{})
	wantFile(t, e, headOf(t, e, wt).Manifest, "mod.txt", ModeFile, ours)
	wantTree(t, e, b, headOf(t, e, wt).Manifest)
}

// TestConflictAdoptedResolveFirst: an adopted folder's conflicts aren't
// shown until its first sync, so resolve refuses them, and status lists
// them as the worktree's changes.
func TestConflictAdoptedResolveFirst(t *testing.T) {
	e := newEngine(t)
	r := syncRepo(t)
	w, a, b := twoCheckouts(t, e, r)
	write(t, a, "mod.txt", "from a\x00", 0o644)
	doSync(t, e, a, SyncOptions{})
	write(t, b, "mod.txt", "from b\x00", 0o644)
	doSync(t, e, b, SyncOptions{})
	mount(t, e, MountOptions{Worktree: w.ID, Dir: r.Dir, Existing: true})
	st, err := e.Status(context.Background(), r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(st.Remote, func(c Change) bool { return c.Path == "mod.txt" }) {
		t.Errorf("status %+v", st)
	}
	for _, side := range []string{ResolveDisk, ResolveOurs, ResolveTheirs} {
		if _, err := e.Resolve(context.Background(), r.Dir, map[string]string{"mod.txt": side}, SyncOptions{}); !errors.Is(err, ErrConflictNotShown) {
			t.Errorf("%s: %v", side, err)
		}
	}
	doSync(t, e, r.Dir, SyncOptions{IfChanged: true})
	doResolve(t, e, r.Dir, map[string]string{"mod.txt": ResolveTheirs})
	wantFile(t, e, headOf(t, e, w.ID).Manifest, "mod.txt", ModeFile, "from a\x00")
}

// TestConflictSetAsideInterrupted: a sync that sets unrecorded work on
// conflicted paths aside, interrupted at every step, finishes on
// recovery: the work is kept, never recorded, and the checkout matches
// the worktree.
func TestConflictSetAsideInterrupted(t *testing.T) {
	for k := 1; ; k++ {
		done := false
		t.Run(strconv.Itoa(k), func(t *testing.T) {
			e := newEngine(t)
			r := syncRepo(t)
			w, a, b := twoCheckouts(t, e, r)
			write(t, a, "mod.txt", "a\x00", 0o644)
			remove(t, a, "dir")
			write(t, a, "dir", "a file\n", 0o644)
			doSync(t, e, a, SyncOptions{})
			write(t, b, "mod.txt", "b\x00", 0o644)
			write(t, b, "dir/a", "changed\n", 0o644)
			doSync(t, e, b, SyncOptions{})
			doSync(t, e, a, SyncOptions{})
			write(t, b, "mod.txt", "b's work\n", 0o644)
			write(t, b, "dir/new", "b's new file\n", 0o644)
			doSync(t, e, b, SyncOptions{})
			doResolve(t, e, a, map[string]string{"mod.txt": ResolveTheirs, "dir": ResolveTheirs})
			hook, seen, at := crashAt(k)
			e.step = hook
			_, err := e.Sync(context.Background(), b, SyncOptions{})
			e.step = nil
			if *seen < k {
				done = true
				if err != nil {
					t.Fatal(err)
				}
			} else {
				if !errors.Is(err, errCrash) {
					t.Fatalf("stopped at %s: %v", *at, err)
				}
				doSync(t, e, b, SyncOptions{})
			}
			doSync(t, e, b, SyncOptions{})
			st := headOf(t, e, w.ID)
			wantFile(t, e, st.Manifest, "mod.txt", ModeFile, "a\x00")
			wantFile(t, e, st.Manifest, "dir", ModeFile, "a file\n")
			wantTree(t, e, b, st.Manifest)
			var kept []string
			slots, _ := filepath.Glob(filepath.Join(b, rescuedDir, "*", "*", "data"))
			for _, s := range slots {
				if _, err := os.Stat(filepath.Join(filepath.Dir(s), keptFile)); err != nil {
					t.Errorf("%s not kept", s)
				}
				data, _ := os.ReadFile(s)
				kept = append(kept, string(data))
			}
			slices.Sort(kept)
			if !slices.Equal(kept, []string{"b's new file\n", "b's work\n"}) {
				t.Errorf("kept %q", kept)
			}
		})
		if done || k > 200 {
			break
		}
	}
}
