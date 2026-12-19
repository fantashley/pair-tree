package gitx

import (
	"context"
	"strings"
	"testing"
)

// TestReadOnlyConfig: a read-only command names its configuration on
// its command line, where nothing the environment carries overrides
// it; other commands don't.
func TestReadOnlyConfig(t *testing.T) {
	args := strings.Join(command(ReadOnly(context.Background()), "/x", "log").Args, " ")
	if args != "git -C /x -c log.showSignature=false -c core.fsmonitor= log" {
		t.Errorf("a read-only command: %s", args)
	}
	if args := strings.Join(command(context.Background(), "/x", "log").Args, " "); args != "git -C /x log" {
		t.Errorf("a command outside ReadOnly: %s", args)
	}
	env := strings.Join(command(WithBudget(context.Background(), &Budget{Alloc: 4096}), "/x", "blame").Env, "\n")
	if !strings.Contains(env, "GIT_ALLOC_LIMIT=4096") {
		t.Error("a command under a budget with an allocation limit doesn't carry it")
	}
}
