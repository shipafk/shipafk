package direct

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/status/doctor"
)

// CheckPort443 is the name of the doctor check this package registers.
const CheckPort443 = "direct port 443"

const portStartFile = "/proc/sys/net/ipv4/ip_unprivileged_port_start"

func init() { doctor.Register(Port443Check(runtime.GOOS, configNeeds443, os.ReadFile)) }

// bindHint names the two Linux fixes for binding 443 without root, and the alternative.
func bindHint() string {
	return fmt.Sprintf("allow it with 'sudo setcap cap_net_bind_service=+ep \"$(command -v %s)\"' "+
		"or 'sudo sysctl -w net.ipv4.ip_unprivileged_port_start=443', or install with --behind-proxy", brand.DaemonBinary)
}

// configNeeds443 reports whether the current user's config.json asks for a TLS listener on
// :443 (a direct domain or certificate files, not behind a proxy).
func configNeeds443() bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	c, err := config.Load(platform.Paths(runtime.GOOS, os.Getenv, home).Config)
	return err == nil && !c.BehindProxy && (c.DirectDomain != "" || c.TLSCertFile != "")
}

// Port443Check is the Linux 443 hint: when the configuration needs a TLS listener on
// :443 (needs443) and net.ipv4.ip_unprivileged_port_start (read through readFile) is
// above 443, it names the setcap and sysctl fixes. Other systems pass. The level is warn,
// not fail: a daemon binary given cap_net_bind_service binds 443 whatever the sysctl says.
func Port443Check(goos string, needs443 func() bool, readFile func(string) ([]byte, error)) doctor.Check {
	return doctor.Check{Name: CheckPort443, Run: func(context.Context) doctor.Result {
		if goos != "linux" || !needs443() {
			return doctor.Result{Level: doctor.OK, Detail: "nothing to check"}
		}
		start := 1024 // kernels without the setting keep every port below 1024 privileged
		if b, err := readFile(portStartFile); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				start = n
			}
		}
		if start <= 443 {
			return doctor.Result{Level: doctor.OK, Detail: "unprivileged processes may bind port 443"}
		}
		return doctor.Result{
			Level:  doctor.Warn,
			Detail: fmt.Sprintf("ip_unprivileged_port_start is %d: the daemon binds port 443 only with cap_net_bind_service", start),
			Fix:    bindHint(),
		}
	}}
}
