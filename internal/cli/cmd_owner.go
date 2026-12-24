package cli

import (
	"fmt"
	"io"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/member"
)

func init() {
	Register(Command{Name: "owner", Summary: "hand the server to another member (transfer <member>)", Run: runOwner})
}

// runOwner dispatches the owner subcommands. transfer asks the running daemon over its
// control socket.
func runOwner(args []string, stdout, stderr io.Writer) int {
	usage := func(w io.Writer) {
		fmt.Fprintf(w, "Usage: %s owner transfer <member>\n\ntransfer hands ownership of the server to another member.\n", brand.CLIBinary)
	}
	switch {
	case len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help"):
		usage(stdout)
		return 0
	case len(args) == 0:
		usage(stderr)
		return 2
	case args[0] != "transfer":
		fmt.Fprintf(stderr, "%s owner: unknown subcommand %q\n", brand.CLIBinary, args[0])
		usage(stderr)
		return 2
	case len(args) == 2 && (args[1] == "--help" || args[1] == "-h"):
		usage(stdout)
		return 0
	case len(args) != 2 || args[1] == "":
		fmt.Fprintf(stderr, "%s owner transfer: takes exactly one member\n", brand.CLIBinary)
		usage(stderr)
		return 2
	}
	return askDaemon(member.CtlTransfer, member.TransferParams{Member: args[1]}, nil, stderr)
}
