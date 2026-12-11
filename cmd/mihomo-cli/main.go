package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/adaex/mihomo-cli/internal/cli"
)

// Version 在编译时经 -ldflags "-X main.Version=v26.12.x" 注入。
var Version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	app := &cli.App{Version: Version, Ctx: ctx}
	os.Exit(app.Run(os.Args[1:]))
}
