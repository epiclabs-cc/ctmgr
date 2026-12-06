// Command ctmgr is the CLI entrypoint for the ctmgr container manager.
package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/epiclabs-cc/ctmgr/cmd"
)

// version is overridden at build time via -ldflags.
var version = "dev"

func main() {
	if err := cmd.Execute(version); err != nil {
		var ee cmd.ExitError
		if errors.As(err, &ee) {
			os.Exit(ee.Code)
		}
		fmt.Fprintln(os.Stderr, "ctmgr:", err)
		os.Exit(1)
	}
}
