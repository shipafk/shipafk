package linux

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
)

// Runner runs one command given as an argument list, never a shell string. It returns the
// combined output and the exit status; a non-nil error means the command could not be run.
type Runner func(name string, args ...string) (output []byte, code int, err error)

// Config is everything the service manager takes from the machine, injectable for tests.
type Config struct {
	Home       string // the user's home directory
	ConfigHome string // XDG_CONFIG_HOME; empty or relative means Home/.config
	User       string // login name, for loginctl enable-linger
	Euid       int
	Force      bool // run although Euid is 0
	Run        Runner
}

// DefaultConfig reads the machine: Euid from os.Geteuid, the real command runner, Force true
// when env(brand.EnvPrefix+"FORCE_ROOT") is not empty.
func DefaultConfig(env func(string) string, home string) Config {
	name := env("USER")
	if name == "" {
		name = env("LOGNAME")
	}
	if name == "" {
		if u, err := user.Current(); err == nil {
			name = u.Username
		}
	}
	return Config{
		Home:       home,
		ConfigHome: env("XDG_CONFIG_HOME"),
		User:       name,
		Euid:       os.Geteuid(),
		Force:      env(brand.EnvPrefix+"FORCE_ROOT") != "",
		Run:        run,
	}
}

// run starts the command directly (no shell). A non-zero exit is a code, not an error.
func run(name string, args ...string) ([]byte, int, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out, ee.ExitCode(), nil
	}
	if err != nil {
		return out, -1, err
	}
	return out, 0, nil
}

var safeUser = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._@-]*$`)

// EnableLinger runs "loginctl enable-linger <user>" through run, so the user manager and
// the daemon survive logout and start at boot. On failure the error holds the exact command
// to run by hand: "sudo loginctl enable-linger <user>".
func EnableLinger(run Runner, user string) error {
	if !safeUser.MatchString(user) {
		return fmt.Errorf("linux platform: refusing to enable lingering for the user name %q", user)
	}
	out, code, err := run("loginctl", "enable-linger", user)
	if err != nil || code != 0 {
		return fmt.Errorf("linux platform: lingering is not enabled (%s), so the daemon would stop at logout; run once: sudo loginctl enable-linger %s",
			detail(out, code, err), user)
	}
	return nil
}

var unitName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]*\.service$`)

// ServiceManager is the systemd user service manager.
type ServiceManager struct{ c Config }

var _ platform.ServiceManager = (*ServiceManager)(nil)

// NewServiceManager returns a manager that works through c.
func NewServiceManager(c Config) *ServiceManager {
	if c.Run == nil {
		c.Run = run
	}
	return &ServiceManager{c: c}
}

// unitFile is the path of the unit file of name; a name that is not a plain unit name is
// refused before any path is built.
func (m *ServiceManager) unitFile(name string) (string, error) {
	if !unitName.MatchString(name) {
		return "", fmt.Errorf("linux platform: %q is not a valid unit name", name)
	}
	cfg := m.c.ConfigHome
	if !filepath.IsAbs(cfg) {
		cfg = filepath.Join(m.c.Home, ".config")
	}
	return filepath.Join(cfg, "systemd", "user", name), nil
}

// systemctl runs "systemctl --user <args>" through the injected runner.
func (m *ServiceManager) systemctl(args ...string) ([]byte, int, error) {
	return m.c.Run("systemctl", append([]string{"--user"}, args...)...)
}

// do runs one systemctl verb and turns a failure into an error.
func (m *ServiceManager) do(verb string, args ...string) error {
	out, code, err := m.systemctl(append([]string{verb}, args...)...)
	if err != nil || code != 0 {
		return fmt.Errorf("linux platform: systemctl --user %s: %s", verb, detail(out, code, err))
	}
	return nil
}

// installed reports whether the unit file exists.
func installed(file string) (bool, error) {
	_, err := os.Stat(file)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// require returns the unit file of an installed service, or an error wrapping ErrNotInstalled.
func (m *ServiceManager) require(name string) (string, error) {
	file, err := m.unitFile(name)
	if err != nil {
		return "", err
	}
	ok, err := installed(file)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("%w: %s", platform.ErrNotInstalled, name)
	}
	return file, nil
}

// Install refuses root unless forced, writes the unit, enables it and enables lingering.
// A lingering failure keeps the unit and returns the sudo command to run by hand.
func (m *ServiceManager) Install(spec platform.ServiceSpec) error {
	if err := platform.CheckNotRoot(m.c.Euid, m.c.Force); err != nil {
		return err
	}
	file, err := m.unitFile(spec.Name)
	if err != nil {
		return err
	}
	text, err := UnitText(spec, m.c.Home)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return fmt.Errorf("linux platform: create unit directory: %w", err)
	}
	if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
		return fmt.Errorf("linux platform: write unit: %w", err)
	}
	if err := m.do("enable", spec.Name); err != nil {
		return err
	}
	return EnableLinger(m.c.Run, m.c.User)
}

// Uninstall stops and disables the unit, then removes its file. Lingering is left alone:
// other services of the user may need it.
func (m *ServiceManager) Uninstall(name string) error {
	file, err := m.require(name)
	if err != nil {
		return err
	}
	if err := m.do("disable", "--now", name); err != nil {
		return err
	}
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("linux platform: remove unit: %w", err)
	}
	return nil
}

func (m *ServiceManager) lifecycle(verb, name string) error {
	if _, err := m.require(name); err != nil {
		return err
	}
	return m.do(verb, name)
}

// Start starts the unit.
func (m *ServiceManager) Start(name string) error { return m.lifecycle("start", name) }

// Stop stops the unit.
func (m *ServiceManager) Stop(name string) error { return m.lifecycle("stop", name) }

// Restart clears a failed state first, best effort, because a unit at its start limit (a
// crash-looping new daemon) refuses even a manual restart and would block the rollback; then
// it restarts the unit.
func (m *ServiceManager) Restart(name string) error {
	if _, err := m.require(name); err != nil {
		return err
	}
	_, _, _ = m.systemctl("reset-failed", name) // a unit that has not failed is not an error
	return m.do("restart", name)
}

// Status reports whether the unit file exists and whether systemd says it is active
// (is-active exits 0 when active and 3 when not; anything else is an error).
func (m *ServiceManager) Status(name string) (platform.ServiceStatus, error) {
	file, err := m.unitFile(name)
	if err != nil {
		return platform.ServiceStatus{}, err
	}
	ok, err := installed(file)
	if err != nil || !ok {
		return platform.ServiceStatus{}, err
	}
	out, code, err := m.systemctl("is-active", name)
	switch {
	case err == nil && code == 0:
		return platform.ServiceStatus{Installed: true, Running: true}, nil
	case err == nil && code == 3:
		return platform.ServiceStatus{Installed: true}, nil
	}
	return platform.ServiceStatus{}, fmt.Errorf("linux platform: systemctl --user is-active: %s", detail(out, code, err))
}
