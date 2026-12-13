package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/install"
	_ "github.com/shipafk/shipafk/internal/transport/direct" // registers the Linux 443 hint the doctor command runs
)

func init() {
	Register(Command{Name: "install", Summary: "install the daemon as a per-user service and start it", Run: runInstall})
}

func runInstall(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	var o install.Options
	fs.StringVar(&o.WorkspaceRoot, "workspace-root", "", "directory new projects live in (default: workspaces in your home directory)")
	fs.StringVar(&o.Relay, "relay", "", "relay URL, ws:// or wss:// (default: the product relay)")
	fs.StringVar(&o.DirectDomain, "direct-domain", "", "serve direct connections on this domain with an automatic certificate; this flag, --tls-cert/--tls-key and --behind-proxy each replace the whole direct setup with what is given (anything not given is cleared), and without any of them it stays as it is")
	fs.StringVar(&o.TLSCert, "tls-cert", "", "certificate file for direct connections; needs --tls-key")
	fs.StringVar(&o.TLSKey, "tls-key", "", "private key file for direct connections; needs --tls-cert")
	fs.BoolVar(&o.BehindProxy, "behind-proxy", false, "serve plain HTTP on localhost for a reverse proxy")
	fs.IntVar(&o.BehindProxyPort, "behind-proxy-port", 0, fmt.Sprintf("localhost port for --behind-proxy (default %d); given alone it changes only the port", config.DefaultBehindProxyPort))
	fs.BoolVar(&o.ForceRoot, "force-root", false, "install although the user is root or Administrator")
	if code, done := statusParse(fs, args, stdout, stderr); done {
		return code
	}
	portSet := false
	fs.Visit(func(f *flag.Flag) { portSet = portSet || f.Name == "behind-proxy-port" })
	switch {
	case (o.TLSCert == "") != (o.TLSKey == ""):
		fmt.Fprintf(stderr, "%s install: --tls-cert and --tls-key come as a pair\n", brand.CLIBinary)
		return 2
	case o.BehindProxy && o.TLSCert != "":
		fmt.Fprintf(stderr, "%s install: --behind-proxy and --tls-cert/--tls-key exclude each other: the proxy terminates TLS\n", brand.CLIBinary)
		return 2
	case portSet && (o.BehindProxyPort < 1 || o.BehindProxyPort > 65535):
		fmt.Fprintf(stderr, "%s install: --behind-proxy-port %d is outside 1..65535\n", brand.CLIBinary, o.BehindProxyPort)
		return 2
	}
	if o.ForceRoot {
		if code, ok := rerunWithForcedRoot("install", args, stdout, stderr); ok {
			return code
		}
	}
	if err := install.Run(context.Background(), o, install.Env{Out: stdout}); err != nil {
		fmt.Fprintf(stderr, "%s install: %v\n", brand.CLIBinary, err)
		return 1
	}
	return 0
}

// rerunWithForcedRoot repeats the command in a child whose environment holds
// <EnvPrefix>FORCE_ROOT when this process is root without it: the platform service managers
// read that variable once when the process starts, so setting it later would not reach them.
// ok is false when nothing needs repeating.
func rerunWithForcedRoot(command string, args []string, stdout, stderr io.Writer) (code int, ok bool) {
	key := brand.EnvPrefix + "FORCE_ROOT"
	if os.Geteuid() != 0 || os.Getenv(key) != "" {
		return 0, false
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(stderr, "%s %s: %v\n", brand.CLIBinary, command, err)
		return 1, true
	}
	c := exec.Command(exe, append([]string{command}, args...)...)
	c.Env = append(os.Environ(), key+"=1")
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, stdout, stderr
	var ee *exec.ExitError
	switch err := c.Run(); {
	case err == nil:
		return 0, true
	case errors.As(err, &ee):
		return ee.ExitCode(), true
	default:
		fmt.Fprintf(stderr, "%s %s: %v\n", brand.CLIBinary, command, err)
		return 1, true
	}
}
