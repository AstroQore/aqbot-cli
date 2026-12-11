package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/AstroQore/aqbot-cli/internal/app"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	app.SyncInstalledSkill()
	a := app.NewDefaultApp()
	os.Exit(a.Run(ctx, os.Args[1:]))
}
