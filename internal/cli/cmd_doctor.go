package cli

import (
	"fmt"
	"io"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/status/doctor"
)

func init() {
	Register(Command{Name: "doctor", Summary: "check the machine and print a fix for each problem", Run: runDoctor})
}

// runDoctor runs the default doctor registry, so checks registered by other packages run
// after the built-in ones, against the real machine of the current user.
func runDoctor(args []string, stdout, stderr io.Writer) int {
	env, err := doctor.SystemEnv()
	if err != nil {
		fmt.Fprintf(stderr, "%s doctor: %v\n", brand.CLIBinary, err)
		return 1
	}
	return doctor.Default.Command(args, stdout, stderr, env)
}
