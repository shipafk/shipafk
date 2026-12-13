package cli_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/cli"
)

// S51b (F-04, D-60): the install usage text says that any direct flag replaces the whole
// direct configuration, and states the lone --behind-proxy-port rule (a port given alone
// changes only the port).
func TestF04_A1_installHelpDocumentsDirectFlagReplacement(t *testing.T) {
	safeMachine(t)
	var out, errOut bytes.Buffer
	if code := cli.Main([]string{"install", "--help"}, &out, &errOut); code != 0 {
		t.Fatalf("install --help exited %d, stderr %q, want 0", code, errOut.String())
	}
	low := strings.ToLower(out.String())
	for _, want := range []string{"replace", "alone"} {
		if !strings.Contains(low, want) {
			t.Errorf("install --help does not mention %q (D-60 replacement and the lone-port rule):\n%s", want, out.String())
		}
	}
}
