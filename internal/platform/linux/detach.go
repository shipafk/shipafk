package linux

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/shipafk/shipafk/internal/platform"
)

// detachEnv are the variables of the daemon's own environment the update helper needs to
// reach the user manager; each is passed only when the daemon has a value for it.
var detachEnv = []string{"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"}

// SystemdRunArgs returns the arguments of systemd-run that start program with args as the
// transient user unit unit, collected even after a failure: one --setenv per KEY=VALUE entry
// of env, then -- before the program, so no argument is read as an option.
func SystemdRunArgs(unit, program string, args, env []string) []string {
	out := make([]string, 0, 6+len(env)+len(args))
	out = append(out, "--user", "--collect", "--quiet", "--unit="+unit)
	for _, kv := range env {
		out = append(out, "--setenv="+kv)
	}
	out = append(out, "--", program)
	return append(out, args...)
}

// StartDetached runs spec as its own transient systemd user unit (F-05, D-56). A transient
// unit has its own control group, so restarting the daemon's unit never kills it, and its
// fixed name refuses a second helper while one runs.
func (m *ServiceManager) StartDetached(spec platform.DetachSpec) error {
	if !unitName.MatchString(spec.Name) {
		return fmt.Errorf("linux platform: %q is not a valid unit name", spec.Name)
	}
	if !strings.HasPrefix(spec.Program, "/") {
		return errors.New("linux platform: the update helper program must be an absolute path")
	}
	ctl := func(s string) bool {
		return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
	}
	if ctl(spec.Program) || slices.ContainsFunc(spec.Args, ctl) {
		return errors.New("linux platform: the update helper command refuses control characters")
	}
	var env []string
	for _, k := range detachEnv {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	out, code, err := m.c.Run("systemd-run", SystemdRunArgs(spec.Name, spec.Program, spec.Args, env)...)
	if err != nil || code != 0 {
		return fmt.Errorf("linux platform: systemd-run: %s", detail(out, code, err))
	}
	return nil
}
