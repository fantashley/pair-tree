package remote_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/remote/remotetest"
)

func TestMemory(t *testing.T) {
	remotetest.Run(t, func(t *testing.T) remote.Remote { return remote.NewMemory() })
}

func TestFolder(t *testing.T) {
	remotetest.Run(t, func(t *testing.T) remote.Remote {
		f, err := remote.CreateFolder(filepath.Join(t.TempDir(), "remote"))
		if err != nil {
			t.Fatal(err)
		}
		return f
	})
}

func TestFolderCreate(t *testing.T) {
	dir := t.TempDir()
	// A folder that isn't empty and isn't a remote is refused.
	other := filepath.Join(dir, "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "x"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := remote.CreateFolder(other); !errors.Is(err, remote.ErrNotRemote) {
		t.Fatalf("CreateFolder(non-empty) = %v", err)
	}
	if _, err := remote.OpenFolder(other); !errors.Is(err, remote.ErrNotRemote) {
		t.Fatalf("OpenFolder(non-remote) = %v", err)
	}
	// So is one holding a file named as a remote's folders are.
	for _, name := range []string{"o", "tmp"} {
		d := filepath.Join(dir, "file-"+name)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := remote.CreateFolder(d); !errors.Is(err, remote.ErrNotRemote) {
			t.Fatalf("CreateFolder over a file %s = %v", name, err)
		}
	}
	// A missing folder is created, private, and opens again.
	p := filepath.Join(dir, "a", "b")
	f, err := remote.CreateFolder(p)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := f.PutIfAbsent(ctx, "x/y", bytes.NewReader([]byte("data"))); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(p, "o", "x", "y"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("object mode %v", st.Mode().Perm())
	}
	st, err = os.Stat(filepath.Join(p, "o", "x"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o700 {
		t.Errorf("folder mode %v", st.Mode().Perm())
	}
	if _, err := remote.CreateFolder(p); err != nil {
		t.Fatalf("CreateFolder of an existing remote: %v", err)
	}
	g, err := remote.OpenFolder(p)
	if err != nil {
		t.Fatal(err)
	}
	data, err := remote.ReadAll(ctx, g, "x/y")
	if err != nil || string(data) != "data" {
		t.Fatalf("read %q, %v", data, err)
	}
	// Temporary files are never listed, and none are left behind.
	ents, err := os.ReadDir(filepath.Join(p, "tmp"))
	if err != nil || len(ents) != 0 {
		t.Fatalf("tmp holds %v, %v", ents, err)
	}
	// An object in the way of a folder is an error, not "exists".
	if _, err := f.PutIfAbsent(ctx, "x/y/z", bytes.NewReader(nil)); err == nil {
		t.Fatal("put below an object succeeded")
	}
}

// A link swapped in for an object's folder never sends a delete outside
// the remote.
func TestFolderDeleteNoFollow(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "remote")
	f, err := remote.CreateFolder(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.PutIfAbsent(ctx, "w/a/b", bytes.NewReader([]byte("b"))); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	victim := filepath.Join(outside, "b")
	if err := os.WriteFile(victim, []byte("not the remote's"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := filepath.Join(dir, "o", "w", "a")
	if err := os.RemoveAll(a); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, a); err != nil {
		t.Fatal(err)
	}
	// It removes nothing outside: the link is no folder of objects.
	_ = f.Delete(ctx, "w/a/b")
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("the file outside the remote is gone: %v", err)
	}
	// A link higher up, with the folder below it outside.
	if err := os.Mkdir(filepath.Join(outside, "a"), 0o700); err != nil {
		t.Fatal(err)
	}
	deeper := filepath.Join(outside, "a", "b")
	if err := os.WriteFile(deeper, []byte("not the remote's"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := filepath.Join(dir, "o", "w")
	if err := os.RemoveAll(w); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, w); err != nil {
		t.Fatal(err)
	}
	_ = f.Delete(ctx, "w/a/b")
	if _, err := os.Stat(deeper); err != nil {
		t.Fatalf("the file outside the remote is gone: %v", err)
	}
	// A link to another object's folder, inside the remote.
	g, err := remote.CreateFolder(filepath.Join(t.TempDir(), "remote"))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"w/a/b", "w/x/b"} {
		if _, err := g.PutIfAbsent(ctx, k, bytes.NewReader([]byte(k))); err != nil {
			t.Fatal(err)
		}
	}
	ga := filepath.Join(g.Dir(), "o", "w", "a")
	if err := os.RemoveAll(ga); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("x", ga); err != nil {
		t.Fatal(err)
	}
	_ = g.Delete(ctx, "w/a/b")
	if ok, err := g.Exists(ctx, "w/x/b"); err != nil || !ok {
		t.Fatalf("w/x/b deleted through a link: %v, %v", ok, err)
	}
	// DIR/o itself replaced by a link.
	h, err := remote.CreateFolder(filepath.Join(t.TempDir(), "remote"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.PutIfAbsent(ctx, "w/a/b", bytes.NewReader([]byte("b"))); err != nil {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	if err := os.MkdirAll(filepath.Join(elsewhere, "w", "a"), 0o700); err != nil {
		t.Fatal(err)
	}
	far := filepath.Join(elsewhere, "w", "a", "b")
	if err := os.WriteFile(far, []byte("not the remote's"), 0o600); err != nil {
		t.Fatal(err)
	}
	ho := filepath.Join(h.Dir(), "o")
	if err := os.RemoveAll(ho); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, ho); err != nil {
		t.Fatal(err)
	}
	_ = h.Delete(ctx, "w/a/b")
	if _, err := os.Stat(far); err != nil {
		t.Fatalf("the file outside the remote is gone: %v", err)
	}
}
