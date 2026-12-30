// Command picopaas deploys and manages PicoPaaS apps. Env: PICOPAAS_URL, PICOPAAS_TOKEN, PICOPAAS_PROJECT; see docs/CLI.md.
package main

import (
	"os"

	"github.com/seaburr/picopaas/cli/internal/cli"
)

var version = "dev" // release builds set it with -ldflags "-X main.version=..."

func main() { os.Exit(cli.Main(version, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }
