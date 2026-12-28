package darwin

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/shipafk/shipafk/internal/platform"
)

const (
	// launchctlNotFound is the exit status of launchctl print for a service that is not loaded.
	launchctlNotFound = 113
	// launchctlIO is the exit status of launchctl bootstrap while launchd still takes the old
	// agent of that name down: bootout returns before that is done.
	launchctlIO = 5

	bootstrapWait  = 10 * time.Second // the longest wait for the old agent to be gone
	bootstrapPause = 200 * time.Millisecond
)

// ServiceManager is the LaunchAgent service manager. Stop unloads the agent (KeepAlive would
// restart a killed one); the plist stays, so launchd loads it again at the next login.
type ServiceManager struct{ c Config }

var _ platform.ServiceManager = (*ServiceManager)(nil)

// NewServiceManager returns a LaunchAgent manager for c.
func NewServiceManager(c Config) *ServiceManager { return &ServiceManager{c} }

// plistPath is the plist of label in the user's LaunchAgents directory; a label that is not
// a plain name is refused before any path is built.
func (m *ServiceManager) plistPath(label string) (string, error) {
	if !safeName.MatchString(label) {
		return "", fmt.Errorf("darwin platform: %q is not a valid LaunchAgent label", label)
	}
	if !filepath.IsAbs(m.c.Home) {
		return "", errors.New("darwin platform: the home directory must be an absolute path")
	}
	return filepath.Join(m.c.Home, "Library", "LaunchAgents", label+".plist"), nil
}

// run starts tool directly (no shell, no PATH lookup). A non-zero exit is a code, not an error.
func run(tool string, args ...string) ([]byte, int, error) {
	if !filepath.IsAbs(tool) {
		return nil, -1, fmt.Errorf("darwin platform: tool path %q is not absolute", tool)
	}
	out, err := exec.Command(tool, args...).CombinedOutput()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out, ee.ExitCode(), nil
	}
	if err != nil {
		return out, -1, err
	}
	return out, 0, nil
}

// detail describes a failed run: the error, or the exit status and at most 200 bytes of output.
func detail(out []byte, code int, err error) string {
	if err != nil {
		return err.Error()
	}
	s := strings.TrimSpace(string(out))
	if len(s) > 200 {
		s = strings.ToValidUTF8(s[:200], "")
	}
	if s == "" {
		return fmt.Sprintf("exit status %d", code)
	}
	return fmt.Sprintf("exit status %d: %s", code, s)
}

// do runs one launchctl command and turns a failure into an error.
func (m *ServiceManager) do(args []string) error {
	out, code, err := run(m.c.Launchctl, args...)
	if err != nil || code != 0 {
		return fmt.Errorf("darwin platform: launchctl %s: %s", args[0], detail(out, code, err))
	}
	return nil
}

// bootstrap loads the agent of file, and waits for an old one of the same name to be gone.
func (m *ServiceManager) bootstrap(file string) error {
	args := BootstrapArgs(m.c.UID, file)
	for end := time.Now().Add(bootstrapWait); ; time.Sleep(bootstrapPause) {
		out, code, err := run(m.c.Launchctl, args...)
		if err == nil && code == 0 {
			return nil
		}
		if err != nil || code != launchctlIO || time.Now().After(end) {
			return fmt.Errorf("darwin platform: launchctl %s: %s", args[0], detail(out, code, err))
		}
	}
}

// state asks launchd whether label is loaded in gui/<uid> and whether it runs.
func (m *ServiceManager) state(label string) (loaded, running bool, err error) {
	out, code, err := run(m.c.Launchctl, printArgs(m.c.UID, label)...)
	switch {
	case err == nil && code == 0:
		for _, line := range strings.Split(string(out), "\n") {
			if strings.TrimSpace(line) == "state = running" {
				return true, true, nil
			}
		}
		return true, false, nil
	case err == nil && code == launchctlNotFound:
		return false, false, nil
	}
	return false, false, fmt.Errorf("darwin platform: launchctl print: %s", detail(out, code, err))
}

// require returns the plist of an installed agent, or an error wrapping ErrNotInstalled.
func (m *ServiceManager) require(label string) (string, error) {
	file, err := m.plistPath(label)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("%w: %s", platform.ErrNotInstalled, label)
	} else if err != nil {
		return "", err
	}
	return file, nil
}

// writePlist replaces file atomically with text, mode 0644 whatever the umask or the old mode.
func writePlist(file, text string) error {
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("darwin platform: create LaunchAgents directory: %w", err)
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(file)+".*")
	if err != nil {
		return fmt.Errorf("darwin platform: write plist: %w", err)
	}
	_, err = f.WriteString(text)
	if err == nil {
		err = f.Chmod(0o644)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), file)
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return fmt.Errorf("darwin platform: write plist: %w", err)
	}
	return nil
}

// Install refuses root unless forced, writes the plist and loads it (RunAtLoad starts the
// daemon). An agent that is already loaded is unloaded first, so the new plist takes effect.
func (m *ServiceManager) Install(spec platform.ServiceSpec) error {
	if err := platform.CheckNotRoot(m.c.Euid, m.c.Force); err != nil {
		return err
	}
	text, err := PlistText(spec)
	if err != nil {
		return err
	}
	file, err := m.plistPath(spec.Name)
	if err != nil {
		return err
	}
	loaded, _, err := m.state(spec.Name)
	if err != nil {
		return err
	}
	if err := writePlist(file, text); err != nil {
		return err
	}
	if loaded {
		if err := m.do(BootoutArgs(m.c.UID, spec.Name)); err != nil {
			return err
		}
	}
	return m.bootstrap(file)
}

// Uninstall unloads the agent if it is loaded, then removes its plist.
func (m *ServiceManager) Uninstall(name string) error {
	file, err := m.require(name)
	if err != nil {
		return err
	}
	if err := m.Stop(name); err != nil {
		return err
	}
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("darwin platform: remove plist: %w", err)
	}
	return nil
}

// launch starts an installed agent: kickstart (with kill, a restart) when it is loaded,
// bootstrap when it is not.
func (m *ServiceManager) launch(name string, kill bool) error {
	file, err := m.require(name)
	if err != nil {
		return err
	}
	loaded, _, err := m.state(name)
	if err != nil {
		return err
	}
	if loaded {
		return m.do(KickstartArgs(m.c.UID, name, kill))
	}
	return m.bootstrap(file)
}

// Start starts the agent.
func (m *ServiceManager) Start(name string) error { return m.launch(name, false) }

// Restart kills and starts the agent.
func (m *ServiceManager) Restart(name string) error { return m.launch(name, true) }

// Stop unloads the agent; a stopped agent stays installed.
func (m *ServiceManager) Stop(name string) error {
	if _, err := m.require(name); err != nil {
		return err
	}
	loaded, _, err := m.state(name)
	if err != nil || !loaded {
		return err
	}
	return m.do(BootoutArgs(m.c.UID, name))
}

// Status reports whether the plist exists and whether launchd runs the agent.
func (m *ServiceManager) Status(name string) (platform.ServiceStatus, error) {
	if _, err := m.require(name); errors.Is(err, platform.ErrNotInstalled) {
		return platform.ServiceStatus{}, nil
	} else if err != nil {
		return platform.ServiceStatus{}, err
	}
	_, running, err := m.state(name)
	if err != nil {
		return platform.ServiceStatus{}, err
	}
	return platform.ServiceStatus{Installed: true, Running: running}, nil
}
