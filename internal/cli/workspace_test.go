package cli

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
)

func TestWorkspaceCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	t.Chdir(r.Dir)
	code, out, errs := run(t, "workspace", "add")
	path := strings.TrimSpace(out)
	if code != 0 || path != r.Dir+"-2" || !strings.Contains(errs, "workspace remove 2") {
		t.Fatalf("add: exit %d\nstdout: %s\nstderr: %s", code, out, errs)
	}
	if _, err := os.Stat(path + "/.git"); err != nil {
		t.Fatal(err)
	}
	code, out, errs = run(t, "workspace", "add", "agent", "--json")
	var added struct{ Path, Name, VCS, Checkout string }
	if code != 0 || json.Unmarshal([]byte(out), &added) != nil || added.Name != "agent" || added.VCS != "git" || added.Checkout == "" {
		t.Fatalf("add --json: exit %d\nstdout: %s\nstderr: %s", code, out, errs)
	}
	// Not from inside it.
	t.Chdir(path)
	if code, _, errs := run(t, "workspace", "remove", path); code != 1 || !strings.Contains(errs, "runs in it") {
		t.Fatalf("remove from inside: exit %d: %s", code, errs)
	}
	t.Chdir(r.Dir)
	if err := os.WriteFile(path+"/new.txt", []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := run(t, "workspace", "remove", "2"); code != 1 || !strings.Contains(errs, "not synced") {
		t.Fatalf("remove with unsynced work: exit %d: %s", code, errs)
	}
	code, out, errs = run(t, "workspace", "remove", "2", "--force")
	if code != 0 || !strings.Contains(out, "removed "+path) || !strings.Contains(errs, "dropped:") {
		t.Fatalf("remove --force: exit %d\nstdout: %s\nstderr: %s", code, out, errs)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("%s: %v", path, err)
	}
	if code, out, errs := run(t, "workspace", "remove", "agent"); code != 0 {
		t.Fatalf("remove agent: exit %d\nstdout: %s\nstderr: %s", code, out, errs)
	}
}

func TestWorkspaceForkCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	t.Chdir(r.Dir)
	if code, _, errs := run(t, "workspace", "add", "--fork"); code != 3 || !strings.Contains(errs, "not in a checkout") {
		t.Fatalf("add --fork outside a checkout: exit %d: %s", code, errs)
	}
	code, out, errs := run(t, "adopt", "--json")
	var adopted struct {
		Worktree struct{ ID string }
	}
	if code != 0 || json.Unmarshal([]byte(out), &adopted) != nil || adopted.Worktree.ID == "" {
		t.Fatalf("adopt: exit %d\nstdout: %s\nstderr: %s", code, out, errs)
	}
	if code, out, errs := run(t, "thread", "create", "--prompt", "first prompt", "--worktree", adopted.Worktree.ID); code != 0 {
		t.Fatalf("thread create: exit %d\nstdout: %s\nstderr: %s", code, out, errs)
	}
	code, out, errs = run(t, "workspace", "add", "f", "--fork")
	path := strings.TrimSpace(out)
	if code != 0 || path != r.Dir+"-f" || !strings.Contains(errs, "a fork of thread") {
		t.Fatalf("add --fork: exit %d\nstdout: %s\nstderr: %s", code, out, errs)
	}
	code, out, errs = run(t, "workspace", "add", "g", "--fork", "--json")
	var added struct {
		Thread     string
		ForkedFrom struct{ Thread string } `json:"forked_from"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &added) != nil || added.Thread == "" || added.ForkedFrom.Thread == "" {
		t.Fatalf("add --fork --json: exit %d\nstdout: %s\nstderr: %s", code, out, errs)
	}
}
