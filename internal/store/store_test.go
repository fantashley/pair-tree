package store

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "pairtree"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestDefaultHome(t *testing.T) {
	t.Setenv("HOME", "/home/someone")

	t.Setenv("PAIRTREE_HOME", "/data/pt")
	t.Setenv("XDG_DATA_HOME", "/xdg")
	if h, _ := DefaultHome(); h != "/data/pt" {
		t.Errorf("with PAIRTREE_HOME: got %q", h)
	}

	t.Setenv("PAIRTREE_HOME", "")
	if h, _ := DefaultHome(); h != "/xdg/pairtree" {
		t.Errorf("with XDG_DATA_HOME: got %q", h)
	}

	// A relative XDG_DATA_HOME is invalid by the spec and ignored.
	t.Setenv("XDG_DATA_HOME", "rel")
	if h, _ := DefaultHome(); h != "/home/someone/.local/share/pairtree" {
		t.Errorf("with relative XDG_DATA_HOME: got %q", h)
	}

	t.Setenv("XDG_DATA_HOME", "")
	if h, _ := DefaultHome(); h != "/home/someone/.local/share/pairtree" {
		t.Errorf("default: got %q", h)
	}
}

func TestOpenCreatesLayout(t *testing.T) {
	s := newStore(t)
	for _, d := range []string{"blobs", "projects", "threads", "worktrees", "checkouts", "sessions", "adopt", "locks"} {
		if st, err := os.Stat(filepath.Join(s.Root(), d)); err != nil || !st.IsDir() {
			t.Errorf("%s: not a folder (%v)", d, err)
		}
	}
}

func TestCheckID(t *testing.T) {
	for _, id := range []string{"thread_7k2m9q4x1c0p", "wt_x", "claude-code", "0"} {
		if err := CheckObjectID(id); err != nil {
			t.Errorf("CheckObjectID(%q) = %v", id, err)
		}
	}
	// Object IDs are lowercase, so no two name the same file on a
	// case-insensitive file system.
	for _, id := range []string{"", ".", "..", "../x", "a/b", "wt_A", "a.b", "_x", "-x", "a\x00b", strings.Repeat("a", 65)} {
		if err := CheckObjectID(id); !errors.Is(err, ErrInvalidID) {
			t.Errorf("CheckObjectID(%q) = %v, want ErrInvalidID", id, err)
		}
	}
	for _, id := range []string{"5f0c6b1e-2a9d-4c1e-9b7a-0d3f2e1c4b5a", "Session.A", "edits.jsonl"} {
		if err := CheckID(id); err != nil {
			t.Errorf("CheckID(%q) = %v", id, err)
		}
	}
	for _, id := range []string{"", ".", "..", "../x", "a/b", ".hidden", "-x", "a\x00b", strings.Repeat("a", 129)} {
		if err := CheckID(id); !errors.Is(err, ErrInvalidID) {
			t.Errorf("CheckID(%q) = %v, want ErrInvalidID", id, err)
		}
	}
}

func TestPaths(t *testing.T) {
	s := newStore(t)
	cases := []struct {
		got  func() (string, error)
		want string
	}{
		{func() (string, error) { return s.ProjectDir("proj_1") }, "projects/proj_1"},
		{func() (string, error) { return s.ThreadDir("thread_1") }, "threads/thread_1"},
		{func() (string, error) { return s.WorktreeDir("wt_1") }, "worktrees/wt_1"},
		{func() (string, error) { return s.CheckoutPath("co_1") }, "checkouts/co_1.json"},
		{func() (string, error) { return s.SessionPath("claude-code", "abc") }, "sessions/claude-code/abc.json"},
	}
	for _, c := range cases {
		got, err := c.got()
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(s.Root(), c.want); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	if _, err := s.WorktreeDir("../etc"); err == nil {
		t.Error("WorktreeDir accepted a path")
	}
	if _, err := s.SessionPath("../x", "abc"); err == nil {
		t.Error("SessionPath accepted a bad agent")
	}
	if _, err := s.SessionPath("claude-code", "../abc"); err == nil {
		t.Error("SessionPath accepted a bad session id")
	}
}

func TestNewID(t *testing.T) {
	seen := map[string]bool{}
	for range 1000 {
		id := NewID(PrefixThread)
		if !HasPrefix(id, PrefixThread) {
			t.Fatalf("NewID gave %q", id)
		}
		if CheckObjectID(id) != nil {
			t.Fatalf("NewID gave an id CheckObjectID rejects: %q", id)
		}
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
	}
	if HasPrefix("wt_3f8h2n5r0b6d", PrefixThread) || !HasPrefix("wt_3f8h2n5r0b6d", PrefixWorktree) {
		t.Error("HasPrefix confused prefixes")
	}
	if HasPrefix("wt_3F8H2N5R0B6D", PrefixWorktree) || HasPrefix("wt_short", PrefixWorktree) {
		t.Error("HasPrefix accepted a malformed id")
	}
}

func TestJSONDocuments(t *testing.T) {
	s := newStore(t)
	dir, _ := s.ThreadDir("thread_a")
	p := filepath.Join(dir, "thread.json")

	var got map[string]any
	if err := ReadJSON(p, &got); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("reading a missing document: %v", err)
	}
	if err := s.WriteJSON(p, map[string]any{"title": "one"}); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteJSON(p, map[string]any{"title": "two"}); err != nil {
		t.Fatal(err)
	}
	if err := ReadJSON(p, &got); err != nil || got["title"] != "two" {
		t.Fatalf("got %v, %v", got, err)
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if IsTemp(e.Name()) {
			t.Errorf("temporary file left behind: %s", e.Name())
		}
	}
	if err := s.RemoveFile(p); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveFile(p); err != nil {
		t.Fatalf("removing a missing file: %v", err)
	}
	outside := filepath.Join(t.TempDir(), "x.json")
	if err := s.WriteJSON(outside, 1); err == nil {
		t.Error("wrote a document outside the store")
	}
	if err := s.RemoveFile(outside); err == nil {
		t.Error("removed a file outside the store")
	}
}

func TestOpenCreatesMissingParents(t *testing.T) {
	root := filepath.Join(t.TempDir(), "a", "b", "pairtree")
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if s.Root() != root {
		t.Errorf("root %s", s.Root())
	}
	// Reopening an existing store works.
	if _, err := Open(root); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(t.TempDir(), "file")
	os.WriteFile(f, nil, 0o644)
	if _, err := Open(f); err == nil {
		t.Error("opened a file as a store")
	}
}

// guarded returns a lock set holding only the blob guard, released when
// the test ends.
func guarded(t *testing.T, s *Store) *Locks {
	t.Helper()
	held, err := s.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { held.Release() })
	return held
}

func TestBlobs(t *testing.T) {
	s := newStore(t)
	g := guarded(t, s)
	for _, data := range [][]byte{nil, []byte("hello\r\nworld\n"), bytes.Repeat([]byte{0, 1, 2, 255}, 100000)} {
		h, err := s.PutBlob(g, data)
		if err != nil {
			t.Fatal(err)
		}
		if h != HashBytes(data) {
			t.Fatalf("hash %s, want %s", h, HashBytes(data))
		}
		if h2, err := s.PutBlob(g, data); err != nil || h2 != h {
			t.Fatalf("second put: %s, %v", h2, err)
		}
		ok, err := s.HasBlob(h)
		if err != nil || !ok {
			t.Fatalf("HasBlob: %v, %v", ok, err)
		}
		got, err := s.GetBlob(h)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, data) {
			t.Fatal("contents differ")
		}
		if _, err := os.Stat(filepath.Join(s.Root(), "blobs", h[:2], h[2:])); err != nil {
			t.Fatalf("blob not at blobs/ab/cdef…: %v", err)
		}
	}
	if HashBytes(nil) != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Error("HashBytes is not SHA-256")
	}

	missing := HashBytes([]byte("nope"))
	if ok, _ := s.HasBlob(missing); ok {
		t.Error("HasBlob found a missing blob")
	}
	if _, err := s.GetBlob(missing); !errors.Is(err, ErrBlobNotFound) {
		t.Errorf("GetBlob(missing) = %v", err)
	}
	for _, bad := range []string{"", "../x", strings.Repeat("A", 64), strings.Repeat("a", 63)} {
		if _, err := s.GetBlob(bad); err == nil {
			t.Errorf("GetBlob(%q) accepted a bad hash", bad)
		}
	}
}

func TestBlobBatch(t *testing.T) {
	s := newStore(t)
	b := s.NewBlobBatch(guarded(t, s))
	var hashes []string
	for i := range 50 {
		h, err := b.Put([]byte(fmt.Sprint("blob ", i)))
		if err != nil {
			t.Fatal(err)
		}
		hashes = append(hashes, h)
	}
	// A blob that is already there is fine too.
	if _, err := b.Put([]byte("blob 3")); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(); err != nil {
		t.Fatalf("committing an empty batch: %v", err)
	}
	for i, h := range hashes {
		got, err := s.GetBlob(h)
		if err != nil || string(got) != fmt.Sprint("blob ", i) {
			t.Fatalf("blob %d: %q, %v", i, got, err)
		}
	}
	if _, err := os.Stat(filepath.Join(s.Root(), "blobs", hashes[0][:2])); err != nil {
		t.Fatal(err)
	}
}

func TestBlobPutStaged(t *testing.T) {
	s := newStore(t)
	stage := func(data string) (string, string) {
		var buf bytes.Buffer
		zw := zlib.NewWriter(&buf)
		zw.Write([]byte(data))
		zw.Close()
		p := filepath.Join(t.TempDir(), "staged")
		if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		return HashBytes([]byte(data)), p
	}
	h, p := stage("staged blob")
	if _, err := (&BlobBatch{s: s, held: &Locks{}, shards: map[string]bool{}}).PutStaged(h, p); !errors.Is(err, ErrNoGuard) {
		t.Fatalf("PutStaged without the guard: %v", err)
	}
	b := s.NewBlobBatch(guarded(t, s))
	if moved, err := b.PutStaged(h, p); err != nil || !moved {
		t.Fatalf("PutStaged: %v, %v", moved, err)
	}
	if err := b.Commit(); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetBlob(h); err != nil || string(got) != "staged blob" {
		t.Fatalf("GetBlob: %q, %v", got, err)
	}
	if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("staged file left: %v", err)
	}
	// One the store holds stays as it is; the staged file is left.
	_, p2 := stage("staged blob")
	if moved, err := b.PutStaged(h, p2); err != nil || moved {
		t.Fatalf("PutStaged of a stored blob: %v, %v", moved, err)
	}
	if _, err := os.Lstat(p2); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureDirStaysInStore(t *testing.T) {
	s := newStore(t)
	if err := s.WriteJSON(filepath.Join(s.Root(), "other", "x.json"), 1); err == nil {
		t.Error("wrote outside PairDB's folders")
	}
	if err := s.WriteJSON(filepath.Join(s.Root(), "threads", "thread_a", "sub", "x.json"), 1); err != nil {
		t.Fatal(err)
	}
}

func TestBlobCorrupt(t *testing.T) {
	s := newStore(t)
	g := guarded(t, s)
	h, _ := s.PutBlob(g, []byte("original"))
	other, _ := s.PutBlob(g, []byte("other"))
	p := filepath.Join(s.Root(), "blobs", h[:2], h[2:])
	op := filepath.Join(s.Root(), "blobs", other[:2], other[2:])
	os.Chmod(p, 0o644)

	// Valid zlib, wrong contents.
	data, _ := os.ReadFile(op)
	os.WriteFile(p, data, 0o644)
	if _, err := s.GetBlob(h); !errors.Is(err, ErrBlobCorrupt) {
		t.Errorf("swapped contents: %v", err)
	}
	// Not zlib at all.
	os.WriteFile(p, []byte("garbage"), 0o644)
	if _, err := s.GetBlob(h); !errors.Is(err, ErrBlobCorrupt) {
		t.Errorf("garbage: %v", err)
	}
}

func TestRemoveTree(t *testing.T) {
	s := newStore(t)
	dir := filepath.Join(s.Root(), "threads", "thread_x")
	if err := s.WriteFile(filepath.Join(dir, "sub", "a.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveTree(dir); err != nil {
		t.Fatal(err)
	}
	ents, err := os.ReadDir(filepath.Join(s.Root(), "threads"))
	if err != nil || len(ents) != 0 {
		t.Fatalf("left %v %v", ents, err)
	}
	if err := s.RemoveTree(dir); err != nil {
		t.Errorf("missing folder: %v", err)
	}
	for _, bad := range []string{s.Root(), filepath.Join(s.Root(), "threads"), filepath.Dir(s.Root())} {
		if err := s.RemoveTree(bad); err == nil {
			t.Errorf("%s: removed", bad)
		}
	}
	if _, err := os.Stat(filepath.Join(s.Root(), "threads")); err != nil {
		t.Error(err)
	}
}

func TestRemoveTreeFinishesLeftover(t *testing.T) {
	s := newStore(t)
	dir := filepath.Join(s.Root(), "worktrees", "wt_x")
	left := filepath.Join(s.Root(), "worktrees", RemoveTreeTemp(dir))
	if err := os.MkdirAll(filepath.Join(left, "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	// dir is gone; only an interrupted removal's leftover remains.
	if err := s.RemoveTree(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Errorf("leftover: %v", err)
	}
	// A leftover and a new folder of the same name.
	if err := os.MkdirAll(left, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteFile(filepath.Join(dir, "a"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveTree(dir); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(filepath.Dir(dir)); len(ents) != 0 {
		t.Errorf("left %v", ents)
	}
}

// TestOpenReadOnly: a read-only handle reads, takes the blob guard
// shared without creating its lock file, and refuses everything else.
func TestOpenReadOnly(t *testing.T) {
	dir := t.TempDir()
	ro, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := ro.Lock(ctx); !errors.Is(err, ErrNeverWritten) {
		t.Errorf("the guard of an empty folder: %v", err)
	}
	if _, err := ro.LockRemote(ctx, "shared"); !errors.Is(err, ErrReadOnly) {
		t.Errorf("a remote's lock: %v", err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("a read-only handle made %v", ents)
	}
	rw, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	held, err := rw.Lock(ctx, WorktreeLock("wt_aaaaaaaaaaaa"))
	if err != nil {
		t.Fatal(err)
	}
	hash, err := rw.PutBlob(held, []byte("data"))
	if err != nil {
		t.Fatal(err)
	}
	log, err := rw.WorktreeLog("wt_aaaaaaaaaaaa", "edits.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(held, "b_1", []any{map[string]any{"seq": 1}}); err != nil {
		t.Fatal(err)
	}
	doc := filepath.Join(dir, "worktrees", "wt_aaaaaaaaaaaa", "worktree.json")
	if err := rw.WriteJSON(doc, map[string]string{"id": "x"}); err != nil {
		t.Fatal(err)
	}
	held.Release()

	// Reads work, under the guard taken through a read-only descriptor.
	guard, err := ro.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	nested, err := ro.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	nested.Release()
	if data, err := ro.GetBlob(hash); err != nil || string(data) != "data" {
		t.Errorf("GetBlob: %q %v", data, err)
	}
	rlog, err := ro.WorktreeLog("wt_aaaaaaaaaaaa", "edits.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if bs, err := rlog.ReadAll(); err != nil || len(bs) != 1 {
		t.Errorf("ReadAll: %v %v", bs, err)
	}
	// While it is held shared, gc's exclusive hold waits.
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	if _, err := rw.LockGCExclusive(short); err == nil {
		t.Error("the guard was taken exclusive under a reader's hold")
	}
	cancel()
	// Every write refuses.
	refused := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, ErrReadOnly) {
			t.Errorf("%s: %v", name, err)
		}
	}
	refused("WriteJSON", ro.WriteJSON(doc, map[string]string{"id": "y"}))
	refused("WriteFile", ro.WriteFile(doc, []byte("{}"), 0o644))
	refused("RemoveFile", ro.RemoveFile(doc))
	refused("RemoveTree", ro.RemoveTree(filepath.Dir(doc)))
	_, err = ro.PutBlob(guard, []byte("more"))
	refused("PutBlob", err)
	_, err = ro.NewBlobBatch(guard).PutStaged(hash, doc)
	refused("PutStaged", err)
	_, err = rlog.Append(guard, "b_2", []any{map[string]any{"seq": 2}})
	refused("Append", err)
	refused("Truncate", rlog.Truncate(guard, 0))
	refused("Sync", rlog.Sync(guard))
	_, err = ro.Lock(ctx, WorktreeLock("wt_aaaaaaaaaaaa"))
	refused("Lock", err)
	_, err = ro.LockExclusive(ctx, false)
	refused("LockExclusive", err)
	_, err = ro.LockGCExclusive(ctx)
	if !errors.Is(err, ErrReadOnly) && !errors.Is(err, ErrGuardHeld) {
		t.Errorf("LockGCExclusive: %v", err)
	}
	_, err = ro.LockRemote(ctx, "origin")
	refused("LockRemote", err)
	_, err = ro.LockAuto(ctx)
	refused("LockAuto", err)
	guard.Release()
	_, err = ro.LockGCExclusive(ctx)
	refused("LockGCExclusive", err)
	if data, _ := os.ReadFile(doc); !strings.Contains(string(data), `"x"`) {
		t.Errorf("the document changed: %s", data)
	}
	// A pull's journal refuses the guard, and nothing recovers it.
	if err := os.WriteFile(rw.PullPendingPath(), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ro.Lock(ctx); !errors.Is(err, ErrPullPending) {
		t.Errorf("the guard under a pull journal: %v", err)
	}
}

func TestGetBlobMax(t *testing.T) {
	s := newStore(t)
	held, err := s.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	hash, err := s.PutBlob(held, bytes.Repeat([]byte("x"), 1000))
	if err != nil {
		t.Fatal(err)
	}
	if data, err := s.GetBlobMax(hash, 1000); err != nil || len(data) != 1000 {
		t.Errorf("at the limit: %d %v", len(data), err)
	}
	if _, err := s.GetBlobMax(hash, 999); !errors.Is(err, ErrBlobTooLarge) {
		t.Errorf("over the limit: %v", err)
	}
	if _, err := s.GetBlobMax(hash, 0); !errors.Is(err, ErrBlobTooLarge) {
		t.Errorf("over a limit of none: %v", err)
	}
}
