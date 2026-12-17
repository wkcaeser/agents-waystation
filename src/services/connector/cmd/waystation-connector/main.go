package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"waystation.dev/connector/internal"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(internal.NewCLI().Run(ctx, os.Args[1:]))
}
