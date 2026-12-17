package main

import (
	"os"
	"slices"
	"strings"

	"github.com/plexusorg/IBConverter/internal/cli"
	"github.com/plexusorg/IBConverter/internal/gui"
)

// Set at build time with -ldflags.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	attachConsole()
	ver := cli.VersionInfo{
		Version: version,
		Commit:  commit,
		Date:    date,
	}
	// macOS can pass a -psn_ process serial number to apps that Finder opens.
	args := slices.DeleteFunc(os.Args[1:], func(a string) bool { return strings.HasPrefix(a, "-psn_") })
	os.Exit(cli.Run(args, os.Stdin, os.Stdout, os.Stderr, gui.Launcher(ver.Version), ver))
}
