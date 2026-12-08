// Command pair-tree records every edit an agent or a person makes to a Git
// project, together with the conversation that caused it.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/fantashley/pair-tree/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Execute(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
