// Command locker is the command-line client for lockerd. It locks the system for exclusive use by the caller,
// releases the lock and reports the lock status.
package main

import (
	"os"

	"github.com/bgrewell/stencil"
)

// Build information, set at link time with -ldflags "-X main.version=...".
var (
	version   string
	builddate string
	commit    string
	branch    string
)

func main() {
	c := newCLI(
		withVersion(stencil.VersionInfo{Version: version, BuildDate: builddate, CommitHash: commit, Branch: branch}),
	)
	os.Exit(c.run(os.Args[1:]))
}
