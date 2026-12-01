// Command skein bundles AI harness threads into tasks.
package main

import (
	"os"

	"github.com/allanclempe/skein/internal/cli"
)

// version is set at build time with -ldflags "-X main.version=...".
// Builds without it (such as `go install`) fall back to the module version.
var version = "dev"

func main() {
	os.Exit(cli.Execute(os.Args[1:], os.Stdout, os.Stderr, version))
}
