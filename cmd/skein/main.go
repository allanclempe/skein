// Command skein bundles AI harness threads into tasks.
package main

import (
	"fmt"
	"io"
	"os"
	"runtime/debug"
)

// version is set at build time with -ldflags "-X main.version=...".
// Builds without it (such as `go install`) fall back to the module version.
var version = "dev"

const usage = `skein bundles AI harness threads into tasks.

Usage:
  skein <command>

Commands:
  version   print the version
  help      show this help
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "version", "--version":
		fmt.Fprintf(stdout, "skein %s\n", resolveVersion(version, debug.ReadBuildInfo))
		return 0
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "skein: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

// resolveVersion returns v unless it is the "dev" default, in which case it
// uses the main module version from the build info when that names a release
// (as it does for `go install github.com/allanclempe/skein/cmd/skein@v1.2.3`).
func resolveVersion(v string, readBuildInfo func() (*debug.BuildInfo, bool)) string {
	if v != "dev" {
		return v
	}
	info, ok := readBuildInfo()
	if !ok || info == nil {
		return v
	}
	if mv := info.Main.Version; mv != "" && mv != "(devel)" {
		return mv
	}
	return v
}
