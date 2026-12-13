package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/invite"
	"github.com/shipafk/shipafk/internal/pairing"
)

func init() {
	Register(Command{Name: "pair", Summary: "show a QR code and pairing string to pair a device", Run: runPair})
}

// runPair asks the daemon for a new invite and prints its QR code, pairing string,
// fingerprint and expiry. It takes no arguments: the secret arrives over the control
// socket, is printed once and is never logged or stored.
func runPair(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("pair", flag.ContinueOnError)
	if code, done := statusParse(fs, args, stdout, stderr); done {
		return code
	}
	l, err := statusLayout()
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", brand.CLIBinary, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), statusTimeout)
	defer cancel()
	var inv pairing.Invitation
	err = ctl.Call(ctx, l.Ctl, "pair.invite", nil, &inv)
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
	code, err := pairing.QR(inv.URI)
	if err != nil {
		fmt.Fprintf(stderr, "%s: the pairing string cannot be shown as a QR code\n", brand.CLIBinary)
		return 1
	}
	what := "Pairing makes this device the owner of the server."
	if inv.Kind == invite.KindDevice {
		what = "Pairing adds this device to the owner."
	}
	fmt.Fprintf(stdout, "Scan this code in the %s app, or paste the pairing string below.\n%s\n\n%s\n%s\n\n", brand.Name, what, code, inv.URI)
	fmt.Fprintf(stdout, "Server fingerprint: %s\nValid once, until %s. Run %s pair again for a new code.\n",
		inv.Fingerprint, inv.ExpiresAt.Local().Format("15:04:05"), brand.CLIBinary)
	return 0
}
