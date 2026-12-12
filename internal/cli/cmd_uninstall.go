package cli

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/install"
)

func init() {
	Register(Command{Name: "uninstall", Summary: "stop and remove the service and the binaries", Run: runUninstall})
}

func runUninstall(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	var o install.UninstallOptions
	fs.BoolVar(&o.KeepData, "keep-data", false, "keep the data directory (keys, database, settings, logs); without it everything in it is deleted")
	if code, done := statusParse(fs, args, stdout, stderr); done {
		return code
	}
	if err := install.Uninstall(context.Background(), o, install.Env{Out: stdout}); err != nil {
		fmt.Fprintf(stderr, "%s uninstall: %v\n", brand.CLIBinary, err)
		return 1
	}
	return 0
}
