//go:build !windows

package linux_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/platform/linux"
)

// Every test here injects a fake runner: nothing starts systemctl or loginctl.

type fixture struct {
	m        *linux.ServiceManager
	run      *fakeRun
	home     string
	unitDir  string
	unitPath string
	spec     platform.ServiceSpec
}

func newFixture(t *testing.T, euid int, force bool) *fixture {
	t.Helper()
	home := t.TempDir()
	f := &fixture{home: home, run: &fakeRun{}}
	f.unitDir = filepath.Join(home, ".config", "systemd", "user")
	f.unitPath = filepath.Join(f.unitDir, brand.SystemdUnit)
	f.run.unitPath = f.unitPath
	f.spec = unitSpec(home, "--flag")
	f.m = linux.NewServiceManager(linux.Config{Home: home, User: "alice", Euid: euid, Force: force, Run: f.run.run})
	return f
}

// installed returns a fixture whose unit is installed and whose call log is empty.
func installed(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, 1000, false)
	if err := f.m.Install(f.spec); err != nil {
		t.Fatalf("Install: %v", err)
	}
	f.run.reset()
	return f
}

func unitFiles(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

func TestF05_A1_installWritesUnitFileThenEnablesThroughUserSystemctl(t *testing.T) {
	f := newFixture(t, 1000, false)
	if err := f.m.Install(f.spec); err != nil {
		t.Fatalf("Install: %v", err)
	}
	want, err := linux.UnitText(f.spec, f.home)
	if err != nil {
		t.Fatalf("UnitText: %v", err)
	}
	got, err := os.ReadFile(f.unitPath)
	if err != nil {
		t.Fatalf("no unit file at %s: %v", f.unitPath, err)
	}
	if string(got) != want {
		t.Errorf("unit file differs from UnitText:\n%s\nwant:\n%s", got, want)
	}
	if info, err := os.Stat(f.unitPath); err != nil || info.Mode().Perm()&0o022 != 0 {
		t.Errorf("unit file mode = %v (err %v), want no group or world write", info.Mode().Perm(), err)
	}
	en := f.run.with("enable")
	if len(en) != 1 {
		t.Fatalf("enable calls = %v, want exactly one", en)
	}
	if _, unit, _ := en[0].userCtl(); unit != brand.SystemdUnit || !en[0].UnitExists {
		t.Errorf("%s: want the unit name, and the unit file written before it runs", en[0])
	}
	for _, c := range f.run.got() {
		if c.Name == "loginctl" {
			continue
		}
		if _, _, ok := c.userCtl(); !ok {
			t.Errorf("command %q is not an argument-list `systemctl --user ...` call", c)
		}
	}
	ll := f.run.named("loginctl")
	if len(ll) != 1 || !slices.Equal(ll[0].Args, []string{"enable-linger", "alice"}) {
		t.Errorf("loginctl calls = %v, want exactly [loginctl enable-linger alice]", ll)
	}
}

func TestF05_A1_installTwiceRewritesTheUnit(t *testing.T) {
	f := newFixture(t, 1000, false)
	if err := f.m.Install(f.spec); err != nil {
		t.Fatalf("Install: %v", err)
	}
	f.spec = unitSpec(f.home, "--changed")
	if err := f.m.Install(f.spec); err != nil {
		t.Fatalf("second Install: %v", err)
	}
	got, _ := os.ReadFile(f.unitPath)
	if !strings.Contains(string(got), "--changed") {
		t.Errorf("second Install did not rewrite the unit:\n%s", got)
	}
}

func TestF05_A1_installUsesConfigHomeForTheUnitDirectory(t *testing.T) {
	home, cfg := t.TempDir(), t.TempDir()
	f := &fakeRun{}
	m := linux.NewServiceManager(linux.Config{Home: home, ConfigHome: cfg, User: "alice", Euid: 1000, Run: f.run})
	if err := m.Install(unitSpec(home)); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg, "systemd", "user", brand.SystemdUnit)); err != nil {
		t.Errorf("unit not under ConfigHome: %v", err)
	}
	if names := unitFiles(t, filepath.Join(home, ".config", "systemd", "user")); len(names) != 0 {
		t.Errorf("unit also written under Home/.config: %v", names)
	}
}

func TestF05_A1_installRefusesUnsafeSpecsWithoutWritingOrRunningAnything(t *testing.T) {
	f := newFixture(t, 1000, false)
	bad := map[string]platform.ServiceSpec{
		"empty name":            {Program: f.spec.Program},
		"traversal in name":     {Name: "../escape.service", Program: f.spec.Program},
		"separator in name":     {Name: "a/b.service", Program: f.spec.Program},
		"newline in argument":   unitSpec(f.home, "x\n[Service]\nExecStartPost=/bin/evil"),
		"relative program":      {Name: brand.SystemdUnit, Program: "bin/" + brand.DaemonBinary},
		"name without .service": {Name: "plain", Program: f.spec.Program},
	}
	for name, spec := range bad {
		if err := f.m.Install(spec); err == nil {
			t.Errorf("%s: Install succeeded", name)
		}
	}
	if n := len(f.run.got()); n != 0 {
		t.Errorf("commands ran for refused specs: %v", f.run.got())
	}
	if names := unitFiles(t, f.unitDir); len(names) != 0 {
		t.Errorf("files written for refused specs: %v", names)
	}
	if _, err := os.Stat(filepath.Join(f.home, ".config", "systemd", "escape.service")); err == nil {
		t.Error("a name with .. escaped the unit directory")
	}
	if err := f.m.Install(f.spec); err != nil {
		t.Errorf("positive control: a plain spec is refused: %v", err)
	}
}

func TestF05_A1_installReportsLingerFailureWithSudoCommandAndKeepsUnit(t *testing.T) {
	f := newFixture(t, 1000, false)
	f.run.reply = func(c call) ([]byte, int, error) {
		if c.Name == "loginctl" {
			return []byte("Access denied"), 1, nil
		}
		return nil, 0, nil
	}
	err := f.m.Install(f.spec)
	if err == nil {
		t.Fatal("Install succeeded although lingering could not be enabled: the daemon would not survive a reboot")
	}
	if !strings.Contains(err.Error(), "sudo loginctl enable-linger alice") {
		t.Errorf("error %q does not hold the exact sudo command", err)
	}
	if _, statErr := os.Stat(f.unitPath); statErr != nil {
		t.Errorf("the unit was not kept: %v", statErr)
	}
	if len(f.run.with("enable")) != 1 {
		t.Errorf("enable was not run before the lingering step: %v", f.run.got())
	}
}

func TestF05_A1_installFailsWhenSystemctlEnableFails(t *testing.T) {
	f := newFixture(t, 1000, false)
	if err := f.m.Install(f.spec); err != nil {
		t.Fatalf("positive control: Install with a working systemctl: %v", err)
	}
	f.run.reply = func(c call) ([]byte, int, error) {
		if v, _, ok := c.userCtl(); ok && v == "enable" {
			return []byte("Failed to connect to bus: No medium found"), 1, nil
		}
		return nil, 0, nil
	}
	if err := f.m.Install(f.spec); err == nil {
		t.Error("Install succeeded although systemctl --user enable failed")
	}
}

func TestF05_A1_elevationCheck(t *testing.T) {
	cases := []struct {
		name    string
		euid    int
		force   bool
		refused bool
	}{
		{"root is refused", 0, false, true},
		{"root forced", 0, true, false},
		{"normal user", 1000, false, false},
		{"normal user with force", 1000, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, c.euid, c.force)
			err := f.m.Install(f.spec)
			if c.refused {
				if !errors.Is(err, platform.ErrRunAsRoot) {
					t.Fatalf("Install = %v, want an error wrapping platform.ErrRunAsRoot", err)
				}
				if n := len(f.run.got()); n != 0 {
					t.Errorf("a refused install ran commands: %v", f.run.got())
				}
				if _, statErr := os.Stat(f.unitPath); statErr == nil {
					t.Error("a refused install wrote the unit file")
				}
				return
			}
			if err != nil {
				t.Fatalf("Install: %v", err)
			}
		})
	}
}

func TestF05_A1_startStopRestartRunUserSystemctl(t *testing.T) {
	f := installed(t)
	ops := []struct {
		verb string
		fn   func(string) error
	}{
		{"start", f.m.Start},
		{"stop", f.m.Stop},
		{"restart", f.m.Restart},
	}
	for _, op := range ops {
		f.run.reset()
		if err := op.fn(brand.SystemdUnit); err != nil {
			t.Fatalf("%s: %v", op.verb, err)
		}
		calls := f.run.with(op.verb)
		if len(calls) != 1 {
			t.Fatalf("%s: calls = %v, want one `systemctl --user %s %s`", op.verb, f.run.got(), op.verb, brand.SystemdUnit)
		}
		if _, unit, _ := calls[0].userCtl(); unit != brand.SystemdUnit {
			t.Errorf("%s: unit = %q, want %q", op.verb, unit, brand.SystemdUnit)
		}
	}
}

func TestF05_A1_lifecycleOnANotInstalledServiceIsErrNotInstalled(t *testing.T) {
	f := newFixture(t, 1000, false)
	for name, fn := range map[string]func(string) error{
		"start": f.m.Start, "stop": f.m.Stop, "restart": f.m.Restart, "uninstall": f.m.Uninstall,
	} {
		if err := fn(brand.SystemdUnit); !errors.Is(err, platform.ErrNotInstalled) {
			t.Errorf("%s = %v, want an error wrapping platform.ErrNotInstalled", name, err)
		}
	}
	if n := len(f.run.got()); n != 0 {
		t.Errorf("commands ran for a service that is not installed: %v", f.run.got())
	}
	for _, bad := range []string{"", "../x.service", "a/b.service"} {
		if err := f.m.Start(bad); err == nil {
			t.Errorf("Start(%q) succeeded", bad)
		}
	}
	if n := len(f.run.got()); n != 0 {
		t.Errorf("commands ran for an invalid name: %v", f.run.got())
	}
}

func TestF05_A1_systemctlFailureIsReturned(t *testing.T) {
	f := installed(t)
	f.run.reply = func(c call) ([]byte, int, error) {
		return []byte("Failed to connect to bus"), 1, nil
	}
	err := f.m.Start(brand.SystemdUnit)
	if err == nil {
		t.Fatal("Start succeeded although systemctl exited 1")
	}
	if errors.Is(err, platform.ErrNotInstalled) {
		t.Errorf("a systemctl failure was reported as not installed: %v", err)
	}
	f.run.reply = func(c call) ([]byte, int, error) { return nil, 0, errors.New("exec: systemctl: not found") }
	if err := f.m.Stop(brand.SystemdUnit); err == nil {
		t.Error("Stop succeeded although systemctl could not run")
	}
}

func TestF05_A1_statusMapsSystemctlExitCodes(t *testing.T) {
	f := newFixture(t, 1000, false)
	st, err := f.m.Status(brand.SystemdUnit)
	if err != nil || st != (platform.ServiceStatus{}) {
		t.Errorf("Status before install = %+v, %v; want not installed and no error", st, err)
	}
	if n := len(f.run.got()); n != 0 {
		t.Errorf("Status of a service that is not installed ran commands: %v", f.run.got())
	}
	if err := f.m.Install(f.spec); err != nil {
		t.Fatalf("Install: %v", err)
	}
	f.run.reset()
	cases := []struct {
		name    string
		code    int
		runErr  error
		want    platform.ServiceStatus
		wantErr bool
	}{
		{"active", 0, nil, platform.ServiceStatus{Installed: true, Running: true}, false},
		{"inactive", 3, nil, platform.ServiceStatus{Installed: true, Running: false}, false},
		{"no user bus", 1, nil, platform.ServiceStatus{}, true},
		{"systemctl missing", 0, errors.New("exec: systemctl: not found"), platform.ServiceStatus{}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f.run.reply = func(call) ([]byte, int, error) { return []byte("out"), c.code, c.runErr }
			f.run.reset()
			st, err := f.m.Status(brand.SystemdUnit)
			if c.wantErr {
				if err == nil {
					t.Fatalf("Status = %+v, nil; want an error", st)
				}
				return
			}
			if err != nil || st != c.want {
				t.Errorf("Status = %+v, %v; want %+v", st, err, c.want)
			}
			if len(f.run.with("status"))+len(f.run.with("is-active")) != 1 {
				t.Errorf("calls = %v, want one systemctl --user status call", f.run.got())
			}
		})
	}
}

func TestF05_A1_uninstallDisablesBeforeRemovingTheUnit(t *testing.T) {
	f := installed(t)
	if err := f.m.Uninstall(brand.SystemdUnit); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	dis := f.run.with("disable")
	if len(dis) != 1 || !dis[0].UnitExists {
		t.Errorf("disable calls = %v, want one, run while the unit file still exists", dis)
	}
	if _, err := os.Stat(f.unitPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unit file still there after Uninstall: %v", err)
	}
	if n := len(f.run.named("loginctl")); n != 0 {
		t.Errorf("Uninstall touched lingering (%d loginctl calls): other services of the user may need it", n)
	}
	if st, err := f.m.Status(brand.SystemdUnit); err != nil || st.Installed {
		t.Errorf("Status after Uninstall = %+v, %v; want not installed", st, err)
	}
}

func TestF05_A1_defaultConfigReadsTheMachineAndTheEnvironment(t *testing.T) {
	env := map[string]string{"XDG_CONFIG_HOME": "/x/cfg"}
	c := linux.DefaultConfig(envOf(env), "/home/alice")
	if c.Home != "/home/alice" || c.ConfigHome != "/x/cfg" {
		t.Errorf("Home, ConfigHome = %q, %q; want /home/alice, /x/cfg", c.Home, c.ConfigHome)
	}
	if c.Euid != os.Geteuid() {
		t.Errorf("Euid = %d, want %d", c.Euid, os.Geteuid())
	}
	if c.Force {
		t.Error("Force is true without the force variable")
	}
	if c.Run == nil {
		t.Error("no command runner")
	}
	env[brand.EnvPrefix+"FORCE_ROOT"] = "1"
	if !linux.DefaultConfig(envOf(env), "/home/alice").Force {
		t.Errorf("Force is false although %sFORCE_ROOT is set", brand.EnvPrefix)
	}
}
