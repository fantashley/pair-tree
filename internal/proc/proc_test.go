package proc

import (
	"errors"
	"os"
	"os/exec"
	"testing"
)

func TestLookupAndAlive(t *testing.T) {
	self, err := Lookup(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if self.PID != os.Getpid() || self.PPID != os.Getppid() || self.Start == "" {
		t.Fatalf("self = %+v", self)
	}
	again, err := Lookup(os.Getpid())
	if err != nil || again.Start != self.Start {
		t.Fatalf("start time changed: %q then %q (%v)", self.Start, again.Start, err)
	}
	if ok, err := Alive(self.Process); err != nil || !ok {
		t.Fatalf("Alive(self) = %v, %v", ok, err)
	}
	// The same PID with another start time is a reused PID: not alive.
	if ok, err := Alive(Process{PID: self.PID, Start: self.Start + "1"}); err != nil || ok {
		t.Fatalf("Alive(reused PID) = %v, %v", ok, err)
	}

	// A process that has exited.
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	child, err := Lookup(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if child.PPID != os.Getpid() {
		t.Fatalf("child's parent = %d", child.PPID)
	}
	if ok, err := Alive(child.Process); err != nil || !ok {
		t.Fatalf("Alive(child) = %v, %v", ok, err)
	}
	cmd.Process.Kill()
	cmd.Wait()
	if ok, err := Alive(child.Process); err != nil || ok {
		t.Fatalf("Alive(dead child) = %v, %v", ok, err)
	}
	if _, err := Lookup(cmd.Process.Pid); !errors.Is(err, ErrNoProcess) {
		t.Fatalf("Lookup(dead child) = %v", err)
	}
	if ok, err := Alive(Process{}); err != nil || ok {
		t.Fatalf("Alive(zero) = %v, %v", ok, err)
	}
}

func TestFindAncestor(t *testing.T) {
	got := FindAncestor(os.Getpid(), func(i *Info) bool { return i.PID == os.Getppid() })
	if got == nil || got.PID != os.Getppid() {
		t.Fatalf("found %+v", got)
	}
	if got := FindAncestor(os.Getpid(), func(*Info) bool { return false }); got != nil {
		t.Fatalf("found %+v", got)
	}
}

func TestIsClaudeCode(t *testing.T) {
	for _, c := range []struct {
		info Info
		want bool
	}{
		{Info{Args: []string{"claude"}}, true},
		{Info{Args: []string{"/usr/local/bin/claude", "--resume"}}, true},
		{Info{Exe: "/home/u/.local/share/claude/versions/2.1.337"}, true},
		{Info{Args: []string{"claude"}, Exe: "/nix/store/x-claude-code/bin/.claude-unwrapped"}, true},
		{Info{Exe: "/nix/store/x-claude-code/bin/.claude-unwrapped"}, true},
		{Info{Args: []string{"node", "/usr/lib/node_modules/@anthropic-ai/claude-code/cli.js"}}, true},
		{Info{Args: []string{"bash", "-c", "claude"}}, false},
		{Info{Args: []string{"/bin/sh"}, Exe: "/bin/dash"}, false},
		{Info{Args: []string{"claude-helper"}}, false},
		{Info{}, false},
	} {
		if got := IsClaudeCode(&c.info); got != c.want {
			t.Errorf("IsClaudeCode(%+v) = %v", c.info, got)
		}
	}
}

func TestIsCodex(t *testing.T) {
	for _, c := range []struct {
		info Info
		want bool
	}{
		{Info{Args: []string{"/nix/store/x-codex-0.174.0/lib/codex/bin/codex", "exec", "hi"}}, true},
		{Info{Args: []string{"codex"}}, true},
		{Info{Exe: "/usr/lib/node_modules/@openai/codex/vendor/x86_64-unknown-linux-musl/codex/codex"}, true},
		{Info{Args: []string{"codex", "app-server"}, Exe: "/nix/store/x/bin/.codex-wrapped"}, true},
		{Info{Args: []string{"node", "/usr/lib/node_modules/@openai/codex/bin/codex.js"}}, true},
		{Info{Args: []string{"codex-linux-sandbox", "--sandbox-policy-cwd", "/w"}}, false},
		{Info{Args: []string{"/x/codex-exec-server"}}, false},
		{Info{Args: []string{"bash", "-c", "codex"}}, false},
		{Info{Args: []string{"claude"}}, false},
		{Info{}, false},
	} {
		if got := IsCodex(&c.info); got != c.want {
			t.Errorf("IsCodex(%+v) = %v", c.info, got)
		}
	}
}

func TestIsAntigravity(t *testing.T) {
	for _, c := range []struct {
		info Info
		want bool
	}{
		{Info{Args: []string{"/nix/store/x-antigravity-cli-1.5.21/bin/agy", "--mode", "accept-edits"}}, true},
		{Info{Args: []string{"agy", "-p", "hi"}}, true},
		{Info{Exe: "/nix/store/x-antigravity-cli-1.5.21/bin/agy"}, true},
		{Info{Args: []string{"agy"}, Exe: "/nix/store/x/bin/.agy-wrapped"}, true},
		{Info{Args: []string{"/bin/sh", "/x/scripts/pair-tree-hook"}}, false},
		{Info{Args: []string{"bash", "-c", "agy"}}, false},
		{Info{Args: []string{"agy-helper"}}, false},
		{Info{Args: []string{"codex"}}, false},
		{Info{}, false},
	} {
		if got := IsAntigravity(&c.info); got != c.want {
			t.Errorf("IsAntigravity(%+v) = %v", c.info, got)
		}
	}
}
