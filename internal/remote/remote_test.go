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
