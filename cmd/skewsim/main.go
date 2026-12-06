// Command skewsim is the Phase 1 CLI.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/deployskew/skewsim/internal/app"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	application := &app.Application{
		Stdout:  os.Stdout,
		Stderr:  os.Stderr,
		RepoDir: ".",
	}

	os.Exit(application.Run(ctx, os.Args[1:]))
}
