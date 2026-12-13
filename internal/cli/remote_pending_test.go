package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/fantashley/pair-tree/internal/store"
)

// TestRemotePullNamesPendingRemote: with another remote's interrupted
// pull waiting, a pull refuses and names the remote to pull, and so
// does a pull that names none among several.
func TestRemotePullNamesPendingRemote(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	t.Setenv("PAIRTREE_HOME", home)
	mustRun(t, "remote", "add", "one", filepath.Join(t.TempDir(), "one"))
	mustRun(t, "remote", "add", "two", filepath.Join(t.TempDir(), "two"))
	s, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	journal := []byte(`{"remote":"one","gen":1,"digest":"x"}`)
	if err := os.WriteFile(s.PullPendingPath(), journal, 0o600); err != nil {
		t.Fatal(err)
	}
	mustFail(t, "an interrupted pull from one must be finished first: run pair-tree remote pull one", "remote", "pull", "two")
	mustFail(t, "an interrupted pull from one is waiting: pair-tree remote pull one", "remote", "pull")
	if got, err := os.ReadFile(s.PullPendingPath()); err != nil || string(got) != string(journal) {
		t.Fatalf("the journal changed: %q %v", got, err)
	}
}
