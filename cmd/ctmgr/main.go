// Command ctmgr is the CLI entrypoint for the ctmgr container manager.
package main

import "fmt"

// version is overridden at build time via -ldflags.
var version = "dev"

func main() {
	fmt.Printf("ctmgr %s\n", version)
}
