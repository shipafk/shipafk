// Command daemon is the server process; the release build names its binary from the brand
// constants with go build -o.
package main

import (
	"os"

	"github.com/shipafk/shipafk/internal/daemon"
	_ "github.com/shipafk/shipafk/internal/platform/all"
)

func main() { os.Exit(daemon.Main(os.Args[1:], os.Stdout, os.Stderr)) }
