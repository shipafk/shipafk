// Command schema checks the protocol schemas and fixtures. Run it from the
// repository root: go run ./protocol/cmd/schema --check-fixtures
package main

import (
	"fmt"
	"os"

	"github.com/shipafk/shipafk/internal/jsonschema"
)

func main() {
	if len(os.Args) != 2 || os.Args[1] != "--check-fixtures" {
		fmt.Fprintln(os.Stderr, "usage: schema --check-fixtures")
		os.Exit(2)
	}
	if err := jsonschema.CheckFixtures("protocol/schema", "protocol/fixtures"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
