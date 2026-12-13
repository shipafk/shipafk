package cli

import (
	"fmt"
	"io"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/integration"
)

func init() {
	Register(Command{Name: "integration", Summary: "check integration manifests (validate DIR)", Run: runIntegration})
}

// runIntegration dispatches the integration subcommands. validate works offline: it reads
// one manifest folder and needs neither the daemon nor the data directory.
func runIntegration(args []string, stdout, stderr io.Writer) int {
	usage := func(w io.Writer) {
		fmt.Fprintf(w, "Usage: %s integration validate DIR\n\nChecks DIR/%s: every field is known and valid, and the id equals the name of DIR.\n",
			brand.CLIBinary, integration.FileName)
	}
	switch {
	case len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help"):
		usage(stdout)
		return 0
	case len(args) == 0 || args[0] != "validate":
		if len(args) > 0 {
			fmt.Fprintf(stderr, "%s integration: unknown subcommand %q\n", brand.CLIBinary, args[0])
		}
		usage(stderr)
		return 2
	case len(args) == 2 && (args[1] == "--help" || args[1] == "-h"):
		usage(stdout)
		return 0
	case len(args) != 2:
		fmt.Fprintf(stderr, "%s integration validate: takes exactly one directory\n", brand.CLIBinary)
		usage(stderr)
		return 2
	}
	return integration.RunValidate(args[1], stderr)
}
