package darwin_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/platform/darwin"
)

// The LaunchAgent manager runs a fake launchctl (fakes_darwin_test.go); it never touches
// the owner's LaunchAgents or launchd.

const testUID = 501

type agentFixture struct {
	state string
	home  string
	cfg   darwin.Config
}

func newAgentFixture(t *testing.T) *agentFixture {
	t.Helper()
	f := &agentFixture{state: t.TempDir(), home: t.TempDir()}
	f.cfg = darwin.Config{
		Home:      f.home,
		UID:       testUID,
		Euid:      testUID,
		Security:  fakeTool(t, "security", f.state),
		Launchctl: fakeTool(t, "launchctl", f.state),
	}
	return f
}

func (f *agentFixture) manager() *darwin.ServiceManager { return darwin.NewServiceManager(f.cfg) }

func (f *agentFixture) plistPath() string {
	return filepath.Join(f.home, "Library", "LaunchAgents", brand.LaunchAgentLabel+".plist")
}

func (f *agentFixture) launchctlCalls(t *testing.T) [][]string {
	t.Helper()
	var out [][]string
	for _, c := range readCalls(t, f.state) {
		if c.Tool == "launchctl" {
			out = append(out, c.Args)
		}
	}
	return out
}

func (f *agentFixture) sawCall(t *testing.T, want []string) bool {
	t.Helper()
	for _, c := range f.launchctlCalls(t) {
		if reflect.DeepEqual(c, want) {
			return true
		}
	}
	return false
}

func (f *agentFixture) assertStatus(t *testing.T, m *darwin.ServiceManager, want platform.ServiceStatus) {
	t.Helper()
	got, err := m.Status(brand.LaunchAgentLabel)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if got != want {
		t.Errorf("Status = %+v, want %+v", got, want)
	}
}

// regularFiles lists the regular files under dir.
func regularFiles(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func assertPlist(t *testing.T, path string, spec platform.ServiceSpec) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("plist: %v", err)
	}
	want, err := darwin.PlistText(spec)
	if err != nil {
		t.Fatalf("PlistText: %v", err)
	}
	if string(b) != want {
		t.Errorf("plist on disk differs from PlistText(spec)")
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat plist: %v", err)
	}
	if st.Mode().Perm() != 0o644 {
		t.Errorf("plist mode = %v, want 0644", st.Mode().Perm())
	}
}

func TestF05_A1_installWritesPlist0644InUserLaunchAgentsAndBootstraps(t *testing.T) {
	f := newAgentFixture(t)
	m := f.manager()
	spec := agentSpec(f.home, "--flag")
	if err := m.Install(spec); err != nil {
		t.Fatalf("Install: %v", err)
	}
	assertPlist(t, f.plistPath(), spec)
	if files := regularFiles(t, f.home); !reflect.DeepEqual(files, []string{f.plistPath()}) {
		t.Errorf("files under home after Install = %q, want only %s", files, f.plistPath())
	}
	want := darwin.BootstrapArgs(testUID, f.plistPath())
	found := false
	for _, c := range readCalls(t, f.state) {
		if c.Tool == "launchctl" && reflect.DeepEqual(c.Args, want) {
			found = true
			if !c.Existed {
				t.Errorf("launchctl bootstrap ran before the plist was written")
			}
		}
	}
	if !found {
		t.Errorf("launchctl calls = %q, want one equal to %q", f.launchctlCalls(t), want)
	}
	f.assertStatus(t, m, platform.ServiceStatus{Installed: true, Running: true})
}

func TestF05_A1_reinstallWhileLoadedReplacesPlistAndStaysRunning(t *testing.T) {
	f := newAgentFixture(t)
	m := f.manager()
	if err := m.Install(agentSpec(f.home, "--first")); err != nil {
		t.Fatalf("first Install: %v", err)
	}
	if err := os.Chmod(f.plistPath(), 0o666); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	second := agentSpec(f.home, "--second")
	if err := m.Install(second); err != nil {
		t.Fatalf("second Install over a loaded agent: %v", err)
	}
	assertPlist(t, f.plistPath(), second)
	if running, ok := loaded(t, f.state)[brand.LaunchAgentLabel]; !ok || !running {
		t.Errorf("after re-install the agent is loaded=%v running=%v, want both", ok, running)
	}
	f.assertStatus(t, m, platform.ServiceStatus{Installed: true, Running: true})
}

func TestF05_A1_reinstallWaitsUntilTheOldAgentIsGone(t *testing.T) {
	f := newAgentFixture(t)
	m := f.manager()
	if err := m.Install(agentSpec(f.home, "--first")); err != nil {
		t.Fatalf("first Install: %v", err)
	}
	setMode(t, f.state, "leaving")
	if err := m.Install(agentSpec(f.home, "--second")); err != nil {
		t.Fatalf("Install while launchd takes the old agent down: %v", err)
	}
	f.assertStatus(t, m, platform.ServiceStatus{Installed: true, Running: true})
}

func TestF05_A1_installRefusesRootUnlessForced(t *testing.T) {
	f := newAgentFixture(t)
	f.cfg.Euid = 0
	err := f.manager().Install(agentSpec(f.home))
	if !errors.Is(err, platform.ErrRunAsRoot) {
		t.Fatalf("Install as root = %v, want an error wrapping platform.ErrRunAsRoot", err)
	}
	if files := regularFiles(t, f.home); len(files) != 0 {
		t.Errorf("Install as root wrote %q", files)
	}
	if calls := f.launchctlCalls(t); len(calls) != 0 {
		t.Errorf("Install as root ran launchctl %q", calls)
	}

	f.cfg.Force = true
	if err := f.manager().Install(agentSpec(f.home)); err != nil {
		t.Fatalf("forced Install as root: %v", err)
	}
	if _, err := os.Stat(f.plistPath()); err != nil {
		t.Errorf("forced Install wrote no plist: %v", err)
	}
}

func TestF05_A1_installRefusesUnsafeLabelOrProgram(t *testing.T) {
	f := newAgentFixture(t)
	m := f.manager()
	cases := map[string]platform.ServiceSpec{
		"empty label":        {Name: "", Program: f.home + "/bin/d"},
		"parent label":       {Name: "..", Program: f.home + "/bin/d"},
		"traversing label":   {Name: "../../evil", Program: f.home + "/bin/d"},
		"label with slash":   {Name: "a/b", Program: f.home + "/bin/d"},
		"relative program":   {Name: brand.LaunchAgentLabel, Program: "bin/d"},
		"NUL in an argument": {Name: brand.LaunchAgentLabel, Program: f.home + "/bin/d", Args: []string{"a\x00b"}},
	}
	for name, spec := range cases {
		if err := m.Install(spec); err == nil {
			t.Errorf("%s: Install = nil error, want a refusal", name)
		}
	}
	if files := regularFiles(t, f.home); len(files) != 0 {
		t.Errorf("refused installs wrote %q", files)
	}
	if calls := f.launchctlCalls(t); len(calls) != 0 {
		t.Errorf("refused installs ran launchctl %q", calls)
	}
}

func TestF05_A1_uninstallBootsOutAndRemovesPlist(t *testing.T) {
	f := newAgentFixture(t)
	m := f.manager()
	if err := m.Install(agentSpec(f.home)); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := m.Uninstall(brand.LaunchAgentLabel); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if want := darwin.BootoutArgs(testUID, brand.LaunchAgentLabel); !f.sawCall(t, want) {
		t.Errorf("launchctl calls = %q, want one equal to %q", f.launchctlCalls(t), want)
	}
	if _, err := os.Stat(f.plistPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("plist still there after Uninstall: %v", err)
	}
	if l := loaded(t, f.state); len(l) != 0 {
		t.Errorf("launchd still has %v loaded after Uninstall", l)
	}
	f.assertStatus(t, m, platform.ServiceStatus{})
	if err := m.Uninstall(brand.LaunchAgentLabel); !errors.Is(err, platform.ErrNotInstalled) {
		t.Errorf("second Uninstall = %v, want an error wrapping platform.ErrNotInstalled", err)
	}
}

func TestF05_A1_uninstallOfAStoppedAgentStillRemovesPlist(t *testing.T) {
	f := newAgentFixture(t)
	m := f.manager()
	if err := m.Install(agentSpec(f.home)); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := m.Stop(brand.LaunchAgentLabel); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := m.Uninstall(brand.LaunchAgentLabel); err != nil {
		t.Fatalf("Uninstall of a stopped agent: %v", err)
	}
	if _, err := os.Stat(f.plistPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("plist still there after Uninstall: %v", err)
	}
	f.assertStatus(t, m, platform.ServiceStatus{})
}

func TestF05_A1_restartKickstartsWithKill(t *testing.T) {
	f := newAgentFixture(t)
	m := f.manager()
	if err := m.Install(agentSpec(f.home)); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := m.Restart(brand.LaunchAgentLabel); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if want := darwin.KickstartArgs(testUID, brand.LaunchAgentLabel, true); !f.sawCall(t, want) {
		t.Errorf("launchctl calls = %q, want one equal to %q", f.launchctlCalls(t), want)
	}
	f.assertStatus(t, m, platform.ServiceStatus{Installed: true, Running: true})
}

func TestF05_A1_stopThenStartLeavesServiceRunning(t *testing.T) {
	f := newAgentFixture(t)
	m := f.manager()
	if err := m.Install(agentSpec(f.home)); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := m.Stop(brand.LaunchAgentLabel); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	f.assertStatus(t, m, platform.ServiceStatus{Installed: true, Running: false})
	if err := m.Start(brand.LaunchAgentLabel); err != nil {
		t.Fatalf("Start after Stop: %v", err)
	}
	f.assertStatus(t, m, platform.ServiceStatus{Installed: true, Running: true})
}

func TestF05_A1_lifecycleOnNotInstalledAgentIsErrNotInstalled(t *testing.T) {
	f := newAgentFixture(t)
	m := f.manager()
	for name, fn := range map[string]func(string) error{
		"start": m.Start, "stop": m.Stop, "restart": m.Restart, "uninstall": m.Uninstall,
	} {
		if err := fn(brand.LaunchAgentLabel); !errors.Is(err, platform.ErrNotInstalled) {
			t.Errorf("%s = %v, want an error wrapping platform.ErrNotInstalled", name, err)
		}
	}
	f.assertStatus(t, m, platform.ServiceStatus{})
}

func TestF05_A1_launchctlFailureIsReported(t *testing.T) {
	f := newAgentFixture(t)
	setMode(t, f.state, "fail")
	if err := f.manager().Install(agentSpec(f.home)); err == nil {
		t.Fatalf("Install with a failing launchctl = nil error, want the failure reported")
	}
}
