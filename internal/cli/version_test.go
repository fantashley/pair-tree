package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// TestVersion prints the linked-in version without opening PairDB.
func TestVersion(t *testing.T) {
	home := filepath.Join(t.TempDir(), "file")
	t.Setenv("PAIRTREE_HOME", home)
	old := version
	version = "1.2.3-test"
	t.Cleanup(func() { version = old })
	out, _ := mustRun(t, "--version")
	if want := "pair-tree version 1.2.3-test\n"; out != want {
		t.Fatalf("--version printed %q, want %q", out, want)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("--version opened PairDB: %v", err)
	}
}
