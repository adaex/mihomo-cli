package main

import (
	"os"

	"github.com/adaex/mihomo-cli/internal/cli"
)

// Version 在编译时经 -ldflags "-X main.Version=v26.12.x" 注入。
var Version = "dev"

func main() {
	app := &cli.App{Version: Version}
	os.Exit(app.Run(os.Args[1:]))
}
