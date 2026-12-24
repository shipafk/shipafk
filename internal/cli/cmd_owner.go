package cli

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/member"
)

func init() {
	Register(Command{Name: "owner", Summary: "hand the server to another member (transfer <member>)", Run: runOwner})
}

func runOwner(args []string, stdout, stderr io.Writer) int {
	return ownerCommand(args, os.Stdin, stdout, stderr)
}

// ownerCommand dispatches the owner subcommands. transfer reads the member's name a second
// time from stdin and asks the running daemon over its control socket, which checks it.
func ownerCommand(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	usage := func(w io.Writer) {
		fmt.Fprintf(w, "Usage: %s owner transfer <member>\n\ntransfer hands ownership of the server to another member, named by id or name.\nIt asks for the member's name again. You become an admin.\n", brand.CLIBinary)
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
	fmt.Fprint(stdout, "Type the member's name again to confirm: ")
	line, err := bufio.NewReader(stdin).ReadString('\n')
	typed := strings.TrimRight(line, "\r\n")
	if (err != nil && err != io.EOF) || typed == "" {
		fmt.Fprintf(stderr, "\n%s owner transfer: not confirmed, nothing was changed\n", brand.CLIBinary)
		return 1
	}
	code := askDaemon(member.CtlTransfer, member.TransferParams{Member: args[1], Confirm: typed}, nil, stderr)
	if code == 0 {
		fmt.Fprintf(stdout, "%s is now the owner.\n", typed)
	}
	return code
}
