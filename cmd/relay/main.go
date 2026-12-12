// Command relay is the blind WebSocket relay between apps and daemons (SPEC 6.1, F-03).
// The release build names the binary brand.RelayBinary with -o.
package main

import (
	"os"

	"github.com/shipafk/shipafk/internal/transport/relay"
)

func main() { os.Exit(relay.Main(os.Args[1:], os.Stdout, os.Stderr)) }
