package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/integration"
)

func init() {
	Register(Command{Name: "integration", Summary: "list, reload and check integration manifests (list, reload, validate DIR)", Run: runIntegration})
}

// integrationTimeout bounds the exchange with the daemon: a reload checks the status of
// the rows of every changed manifest, each bounded by the status timeout.
const integrationTimeout = 30 * time.Second

// runIntegration dispatches the integration subcommands. validate works offline: it reads
// one manifest folder and needs neither the daemon nor the data directory. list and reload
// ask the running daemon over its control socket.
func runIntegration(args []string, stdout, stderr io.Writer) int {
	usage := func(w io.Writer) {
		fmt.Fprintf(w, "Usage: %[1]s integration list\n       %[1]s integration reload\n       %[1]s integration validate DIR\n\n"+
			"list shows the integrations the daemon serves. reload reads the manifest folders again, so a manifest added to\n"+
			"the integrations folder of the data directory appears without a restart. validate checks DIR/%[2]s: every\n"+
			"field is known and valid, and the id equals the name of DIR.\n", brand.CLIBinary, integration.FileName)
	}
	switch {
	case len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help"):
		usage(stdout)
		return 0
	case len(args) == 0:
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "list", "reload":
		if len(args) != 1 {
			fmt.Fprintf(stderr, "%s integration %s: takes no arguments\n", brand.CLIBinary, args[0])
			usage(stderr)
			return 2
		}
		return integrationCtl(args[0], stdout, stderr)
	case "validate":
		switch {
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
	fmt.Fprintf(stderr, "%s integration: unknown subcommand %q\n", brand.CLIBinary, args[0])
	usage(stderr)
	return 2
}

// integrationCtl runs list or reload on the daemon and prints the integrations it serves.
func integrationCtl(sub string, stdout, stderr io.Writer) int {
	l, err := statusLayout()
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", brand.CLIBinary, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), integrationTimeout)
	defer cancel()
	command := integration.CtlList
	if sub == "reload" {
		command = integration.CtlReload
	}
	var res integration.Listing
	err = ctl.Call(ctx, l.Ctl, command, nil, &res)
	var ce *ctl.Error
	switch {
	case errors.Is(err, ctl.ErrNotRunning):
		fmt.Fprintf(stderr, "%s: %s is not running. Start it with: %s\n", brand.CLIBinary, brand.Name, statusStartCommand())
		return 1
	case errors.As(err, &ce):
		fmt.Fprintf(stderr, "%s: the daemon answered: %s\n", brand.CLIBinary, ce.Message)
		return 1
	case err != nil:
		fmt.Fprintf(stderr, "%s: cannot reach the daemon: %v\n", brand.CLIBinary, err)
		return 1
	}
	if sub == "reload" {
		fmt.Fprintf(stdout, "Reloaded: %d integration(s) loaded.\n", len(res.Integrations))
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tCATEGORY\tINSTALL")
	for _, r := range res.Integrations {
		install := "-"
		if r.Install {
			install = "yes"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.ID, r.Name, r.Category, install)
	}
	if err := tw.Flush(); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", brand.CLIBinary, err)
		return 1
	}
	return 0
}
