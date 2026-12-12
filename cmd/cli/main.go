// Command cli is the command-line client; the release build names its binary from the brand
// constants with go build -o.
package main

import (
	"os"

	"github.com/shipafk/shipafk/internal/cli"
	_ "github.com/shipafk/shipafk/internal/platform/all"
)

func main() { os.Exit(cli.Main(os.Args[1:], os.Stdout, os.Stderr)) }
