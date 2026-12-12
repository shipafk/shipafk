package cli_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/cli"
)

// S36: the doctor command is registered by cmd_doctor.go. These tests never run the checks
// (they would use the real machine and reach a relay); the checks are tested in
// internal/status/doctor through an injected Env.

func TestF05_doctor_commandIsRegisteredAndListedInHelp(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := cli.Main([]string{"help"}, &out, &errOut); code != 0 {
		t.Fatalf("help exited %d: %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "doctor") {
		t.Errorf("help does not list the doctor command:\n%s", out.String())
	}
}

func TestF05_doctor_helpPrintsUsageAndExitsZeroWithoutRunningChecks(t *testing.T) {
	var out, errOut bytes.Buffer
	code := cli.Main([]string{"doctor", "--help"}, &out, &errOut)
	if code != 0 {
		t.Errorf("doctor --help exited %d, stderr %q, want 0", code, errOut.String())
	}
	if want := "Usage: " + brand.CLIBinary + " doctor"; !strings.Contains(out.String(), want) {
		t.Errorf("doctor --help prints %q, want it to hold %q", out.String(), want)
	}
	if strings.Contains(errOut.String(), "unknown command") {
		t.Errorf("doctor is not a registered command: %s", errOut.String())
	}
}
