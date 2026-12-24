package cli

import (
	"flag"
	"fmt"
	"io"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/brand"
)

func init() {
	Register(Command{Name: "audit", Summary: "export the audit log as JSON lines (export [--since DATE])", Run: runAudit})
}

// runAudit dispatches the audit subcommands. export asks the running daemon over its
// control socket.
func runAudit(args []string, stdout, stderr io.Writer) int {
	usage := func(w io.Writer) {
		fmt.Fprintf(w, "Usage: %s audit export [--since DATE]\n\n"+
			"export prints the audit log as JSON lines, oldest first. DATE is YYYY-MM-DD (UTC).\n"+
			"Run it on the server as the user the server runs as. The export is itself logged.\n", brand.CLIBinary)
	}
	switch {
	case len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help"):
		usage(stdout)
		return 0
	case len(args) == 0:
		usage(stderr)
		return 2
	case args[0] != "export":
		fmt.Fprintf(stderr, "%s audit: unknown subcommand %q\n", brand.CLIBinary, args[0])
		usage(stderr)
		return 2
	}
	fs := flag.NewFlagSet("audit export", flag.ContinueOnError)
	since := fs.String("since", "", "export only the entries from `DATE` (YYYY-MM-DD, UTC) on")
	if code, done := statusParse(fs, args[1:], stdout, stderr); done {
		return code
	}
	var res audit.ExportResult
	if code := askDaemon(audit.CtlExport, audit.ExportParams{Since: *since}, &res, stderr); code != 0 {
		return code
	}
	if _, err := io.WriteString(stdout, res.Lines); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", brand.CLIBinary, err)
		return 1
	}
	return 0
}
