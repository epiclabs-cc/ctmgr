// Command ctmgr is the CLI entrypoint for the ctmgr container manager.
package main

import (
	"fmt"
	"os"

	"github.com/epiclabs-cc/ctmgr/cmd"
)

// version is overridden at build time via -ldflags.
var version = "dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Printf("ctmgr %s\n", version)
		return
	}
	if err := cmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "ctmgr:", err)
		os.Exit(1)
	}
}
