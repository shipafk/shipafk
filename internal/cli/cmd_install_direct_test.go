package cli_test

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/cli"
)

// S51 (F-04, D-54, D-57): install gets --behind-proxy-port N; the direct flags are no
// longer refused. The install flow itself (config keys written) is tested in
// internal/install; here only the command's flag handling.

func TestF04_A1_installHelpListsBehindProxyPort(t *testing.T) {
	safeMachine(t)
	var out, errOut bytes.Buffer
	if code := cli.Main([]string{"install", "--help"}, &out, &errOut); code != 0 {
		t.Fatalf("install --help exited %d, stderr %q, want 0", code, errOut.String())
	}
	if !strings.Contains(out.String(), "behind-proxy-port") {
		t.Errorf("install --help does not list --behind-proxy-port:\n%s", out.String())
	}
}

// D-57 (a): a --behind-proxy-port outside 1..65535 is the command's own usage error,
// before any work.
func TestF04_A1_installRefusesBehindProxyPortOutOfRange(t *testing.T) {
	for _, port := range []string{"0", "65536", "-1"} {
		t.Run(port, func(t *testing.T) {
			home := safeMachine(t)
			args := []string{"install", "--behind-proxy", "--behind-proxy-port", port}
			var out, errOut bytes.Buffer
			code := cli.Main(args, &out, &errOut)
			if code != 2 || !strings.Contains(errOut.String(), "behind-proxy-port") {
				t.Errorf("%v exited %d, stderr %q; want the usage error 2 naming behind-proxy-port", args, code, errOut.String())
			}
			if left, _ := os.ReadDir(home); len(left) != 0 {
				t.Errorf("%v left %d entries in HOME, want a usage error before any work", args, len(left))
			}
		})
	}
}

// D-54 and D-57: the direct flags pass flag validation and reach the install flow. In this
// test process the daemon binary is not beside the CLI, so the install itself fails later
// (exit 1); what matters is that the flags are not refused as unsupported or conflicting.
func TestF04_A1_installAcceptsDirectFlags(t *testing.T) {
	cases := map[string][]string{
		"domain":                 {"install", "--direct-domain", "direct.example.invalid"},
		"certificate files":      {"install", "--tls-cert", "c.pem", "--tls-key", "k.pem"},
		"domain and certificate": {"install", "--direct-domain", "direct.example.invalid", "--tls-cert", "c.pem", "--tls-key", "k.pem"},
		"behind proxy":           {"install", "--behind-proxy"},
		"behind proxy and port":  {"install", "--behind-proxy", "--behind-proxy-port", "9443", "--direct-domain", "direct.example.invalid"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			safeMachine(t)
			var out, errOut bytes.Buffer
			code := cli.Main(args, &out, &errOut)
			low := strings.ToLower(errOut.String())
			if code == 2 || strings.Contains(low, "not supported") || strings.Contains(low, "cannot be combined") {
				t.Errorf("%v exited %d, stderr %q; want the flags accepted (D-54, D-57)", args, code, errOut.String())
			}
		})
	}
}
