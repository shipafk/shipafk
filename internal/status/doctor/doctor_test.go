package doctor_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/platform/darwin"
	"github.com/shipafk/shipafk/internal/secret"
	"github.com/shipafk/shipafk/internal/status/doctor"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/testkit"
)

// S36: doctor is tested through its Env (every machine fact is injected), a temp layout
// and fake runners. No test starts a package manager, reaches a network or touches the real
// service manager.

var fixedNow = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

const (
	ubuntuRel = "NAME=\"Ubuntu\"\nID=ubuntu\nID_LIKE=debian\nVERSION_ID=\"22.04\"\n"
	debianRel = "PRETTY_NAME=\"Debian GNU/Linux 12 (bookworm)\"\nID=debian\nVERSION_ID=\"12\"\n"
	fedoraRel = "NAME=\"Fedora Linux\"\nID=fedora\nVERSION_ID=\"41\"\n"
	gib       = uint64(1) << 30
)

type memKey struct{ key []byte }

func (k memKey) MasterKey() ([]byte, error) { return bytes.Clone(k.key), nil }

type errKey struct{ err error }

func (k errKey) MasterKey() ([]byte, error) { return nil, k.err }

// fakeRun answers git and loginctl and refuses everything else, so a package manager or
// any other tool can never run. Every call is recorded.
type fakeRun struct {
	mu     sync.Mutex
	calls  []string
	git    string
	gitErr error
	linger string
}

func (f *fakeRun) run(name string, args ...string) ([]byte, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, strings.TrimSpace(name+" "+strings.Join(args, " ")))
	switch name {
	case "git":
		if f.gitErr != nil {
			return nil, -1, f.gitErr
		}
		return []byte(f.git), 0, nil
	case "loginctl":
		for _, a := range args {
			if a == "--value" {
				return []byte(f.linger + "\n"), 0, nil
			}
		}
		return []byte("Linger=" + f.linger + "\n"), 0, nil
	}
	return nil, -1, fmt.Errorf("fake runner: %q is not one of the tools doctor may run", name)
}

func (f *fakeRun) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// fakeGet is the only network doctor has in these tests.
type fakeGet struct {
	mu     sync.Mutex
	urls   []string
	status int
	skew   time.Duration
	err    error
}

func (g *fakeGet) do(_ context.Context, u string) (*http.Response, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.urls = append(g.urls, u)
	if g.err != nil {
		return nil, g.err
	}
	h := http.Header{}
	h.Set("Date", fixedNow.Add(g.skew).Format(http.TimeFormat))
	return &http.Response{StatusCode: g.status, Status: http.StatusText(g.status), Header: h, Body: io.NopCloser(strings.NewReader("ok"))}, nil
}

func (g *fakeGet) fetched() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.urls...)
}

// errStatus is a service manager whose Status fails.
type errStatus struct{ platform.ServiceManager }

func (errStatus) Status(string) (platform.ServiceStatus, error) {
	return platform.ServiceStatus{}, errors.New("the service manager does not answer")
}

// fx is a healthy machine for goos: keys, master key, config, database, an installed and
// running service, git 2.43, lingering on, a relay with the right time and plenty of disk.
// Nothing listens on the control endpoint (the unix tests add that).
type fx struct {
	t           *testing.T
	env         doctor.Env
	l           platform.Layout
	home        string
	sm          *platform.FakeServiceManager
	run         *fakeRun
	get         *fakeGet
	sec         *testkit.Secrets
	key         []byte
	free, total uint64
	baseCalls   int
}

func newFx(t *testing.T, goos string) *fx {
	t.Helper()
	root := "/tmp" // short: unix sockets of the ctl tests hold 103 bytes on macOS
	if runtime.GOOS == "windows" {
		root = ""
	}
	home, err := os.MkdirTemp(root, "dr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData"))
	f := &fx{t: t, home: home, l: platform.Paths(runtime.GOOS, os.Getenv, home), sec: testkit.NewSecrets(),
		run: &fakeRun{git: "git version 2.43.0\n", linger: "yes"}, get: &fakeGet{status: 200},
		free: 50 * gib, total: 100 * gib}
	f.key = make([]byte, secret.MasterKeySize)
	rand.Read(f.key)
	f.sec.Add(t, "master key", string(f.key))

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(f.l.Keys, 0o700))
	for _, name := range []string{"server_sign.key", "server_noise.key"} {
		b := make([]byte, 64)
		rand.Read(b)
		f.sec.Add(t, name, string(b))
		must(os.WriteFile(filepath.Join(f.l.Keys, name), b, 0o600))
	}
	must(os.WriteFile(f.masterFile(), f.key, 0o600))
	cfg := config.Default(home)
	cfg.SetRelays("wss://relay.test.invalid")
	must(config.Save(f.l.Config, cfg))
	db, err := store.Open(f.l.DB)
	must(err)
	must(db.Close())

	f.sm = platform.NewFakeServiceManager()
	name := platform.ServiceName(goos)
	must(f.sm.Install(platform.ServiceSpec{Name: name, Program: "daemon-under-test"}))
	must(f.sm.Start(name))
	f.baseCalls = len(f.sm.Calls())

	f.env = doctor.Env{
		GOOS: goos, User: "alice", Layout: f.l, Run: f.run.run,
		ReadFile: func(p string) ([]byte, error) {
			if strings.HasSuffix(p, "os-release") {
				return []byte(ubuntuRel), nil
			}
			return nil, fs.ErrNotExist
		},
		Services:  f.sm,
		MasterKey: memKey{f.key},
		Get:       f.get.do,
		Disk:      func(string) (uint64, uint64, error) { return f.free, f.total, nil },
		Now:       func() time.Time { return fixedNow },
	}
	return f
}

func (f *fx) masterFile() string { return filepath.Join(f.l.Data, "master.key") }

func (f *fx) report() doctor.Report {
	f.t.Helper()
	return f.reportWith(doctor.NewRegistry())
}

// reportWith runs r and applies the rules that hold for every report: a failure always
// carries its fix, and no secret appears in any line.
func (f *fx) reportWith(r *doctor.Registry) doctor.Report {
	f.t.Helper()
	rep := r.Run(context.Background(), f.env)
	var all strings.Builder
	for _, it := range rep.Items {
		if it.Level == doctor.Fail && strings.TrimSpace(it.Fix) == "" {
			f.t.Errorf("check %q fails with no fix", it.Name)
		}
		all.WriteString(it.Name + " " + it.Detail + " " + it.Fix + "\n")
	}
	f.sec.AssertAbsent(f.t, "doctor report", []byte(all.String()))
	return rep
}

func (f *fx) item(name string) doctor.Item {
	f.t.Helper()
	return find(f.t, f.report(), name)
}

func find(t *testing.T, rep doctor.Report, name string) doctor.Item {
	t.Helper()
	var names []string
	for _, it := range rep.Items {
		if it.Name == name {
			return it
		}
		names = append(names, it.Name)
	}
	t.Fatalf("no check named %q in the report %v", name, names)
	return doctor.Item{}
}

func (f *fx) command() (code int, out, errOut string) {
	f.t.Helper()
	return f.commandWith(doctor.NewRegistry())
}

func (f *fx) commandWith(r *doctor.Registry) (code int, out, errOut string) {
	f.t.Helper()
	var o, e bytes.Buffer
	code = r.Command(nil, &o, &e, f.env)
	f.sec.AssertAbsent(f.t, "doctor output", o.Bytes())
	f.sec.AssertAbsent(f.t, "doctor stderr", e.Bytes())
	return code, o.String(), e.String()
}

func wantLevel(t *testing.T, it doctor.Item, want doctor.Level) {
	t.Helper()
	if it.Level != want {
		t.Errorf("check %q: level %d (%s | fix %s), want %d", it.Name, it.Level, it.Detail, it.Fix, want)
	}
}

func lower(s string) string { return strings.ToLower(s) }

// lineWith reports whether some line of out holds every word (case-insensitive).
func lineWith(out string, words ...string) bool {
	for _, line := range strings.Split(lower(out), "\n") {
		ok := true
		for _, w := range words {
			ok = ok && strings.Contains(line, lower(w))
		}
		if ok {
			return true
		}
	}
	return false
}

// snapshot is the path, mode, size and content hash of everything under root.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	snap := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		sum := ""
		if info.Mode().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			h := sha256.Sum256(b)
			sum = fmt.Sprintf("%x", h[:8])
		}
		snap[rel] = fmt.Sprintf("%v %d %s", info.Mode(), info.Size(), sum)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func sameSnapshot(t *testing.T, what string, before, after map[string]string) {
	t.Helper()
	for p, v := range before {
		if after[p] != v {
			t.Errorf("%s: %s was %q, is now %q: doctor is read-only", what, p, v, after[p])
		}
	}
	for p := range after {
		if _, ok := before[p]; !ok {
			t.Errorf("%s: doctor created %s: doctor is read-only", what, p)
		}
	}
}

// ---- F-05 A4: git older than 2.40 ----

func TestF05_A4_doctorOldGitReportsFoundRequiredAndOSUpgradeCommand(t *testing.T) {
	cases := []struct{ name, goos, osRelease, tool string }{
		{"ubuntu", "linux", ubuntuRel, "apt"},
		{"debian", "linux", debianRel, "apt"},
		{"fedora", "linux", fedoraRel, "dnf"},
		{"macOS", "darwin", "", "brew"},
		{"windows", "windows", "", "winget"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFx(t, tc.goos)
			// A git that prints 2.39.5 is first on PATH, found by the real command runner.
			shim := t.TempDir()
			testkit.StubTool(t, shim, "git", testkit.StubSpec{Stdout: "git version 2.39.5\n"})
			testkit.UsePath(t, shim)
			// Only git runs for real (the shim above); any other tool, such as the macOS
			// security probe, is answered as "not runnable" and never touches the machine.
			f.env.Run = func(name string, args ...string) ([]byte, int, error) {
				if filepath.Base(name) == "git" {
					return doctor.ExecRunner(name, args...)
				}
				return nil, 127, nil
			}
			f.env.ReadFile = func(p string) ([]byte, error) {
				if strings.HasSuffix(p, "os-release") && tc.osRelease != "" {
					return []byte(tc.osRelease), nil
				}
				return nil, fs.ErrNotExist
			}

			it := f.item(doctor.CheckGit)
			wantLevel(t, it, doctor.Fail)
			if !strings.Contains(it.Detail, "2.39.5") || !strings.Contains(it.Detail, "2.40") {
				t.Errorf("detail %q must name the version found (2.39.5) and the version required (2.40)", it.Detail)
			}
			if !strings.Contains(lower(it.Fix), tc.tool) || !strings.Contains(lower(it.Fix), "git") {
				t.Errorf("fix %q must be the %s command that upgrades git", it.Fix, tc.tool)
			}
			if calls := testkit.Calls(t, shim, "git"); len(calls) == 0 || !strings.Contains(calls[0], "--version") {
				t.Errorf("the git on PATH was asked %q, want git --version", calls)
			}

			code, out, errOut := f.command()
			if code != 1 {
				t.Errorf("exit code %d, want 1 (a check failed)", code)
			}
			all := out + errOut
			for _, want := range []string{"2.39.5", "2.40", strings.TrimSpace(it.Fix)} {
				if !strings.Contains(all, want) {
					t.Errorf("doctor output lacks %q:\n%s", want, all)
				}
			}
			if !lineWith(all, doctor.CheckGit, "fail") {
				t.Errorf("no line shows the git check as fail:\n%s", all)
			}
		})
	}
}

func TestF05_A4_gitVersionAtLeast240PassesNumericCompare(t *testing.T) {
	cases := []struct {
		out  string
		want doctor.Level
	}{
		{"git version 2.40.0\n", doctor.OK},
		{"git version 2.40.1\n", doctor.OK},
		{"git version 2.100.0\n", doctor.OK}, // numeric, not text, comparison
		{"git version 3.0.0\n", doctor.OK},
		{"git version 2.45.1 (Apple Git-154)\n", doctor.OK},
		{"git version 2.43.0.windows.1\n", doctor.OK},
		{"git version 2.39.9\n", doctor.Fail},
		{"git version 2.9.5\n", doctor.Fail},
		{"git version 2.39.5 (Apple Git-154)\n", doctor.Fail},
		{"git version 1.8.3.1\n", doctor.Fail},
		{"something else entirely\n", doctor.Fail},
	}
	for _, tc := range cases {
		f := newFx(t, "linux")
		f.run.git = tc.out
		it := f.item(doctor.CheckGit)
		if it.Level != tc.want {
			t.Errorf("git output %q: level %d, want %d (%s)", strings.TrimSpace(tc.out), it.Level, tc.want, it.Detail)
		}
	}
}

func TestF05_A4_gitMissingIsAFailureWithTheInstallCommand(t *testing.T) {
	f := newFx(t, "linux")
	f.run.gitErr = errors.New("exec: \"git\": executable file not found in $PATH")
	it := f.item(doctor.CheckGit)
	wantLevel(t, it, doctor.Fail)
	if !strings.Contains(lower(it.Fix), "apt") || !strings.Contains(lower(it.Fix), "git") {
		t.Errorf("fix %q must be the apt command that installs git on Ubuntu", it.Fix)
	}
	if !strings.Contains(it.Detail, "2.40") {
		t.Errorf("detail %q must name the required version 2.40", it.Detail)
	}
}

func TestF05_A4_healthyGitIsOKAndRunsOnlyGitAndLoginctl(t *testing.T) {
	f := newFx(t, "linux")
	wantLevel(t, f.item(doctor.CheckGit), doctor.OK)
	for _, c := range f.run.seen() {
		name := strings.Fields(c)[0]
		if name != "git" && name != "loginctl" {
			t.Errorf("doctor ran %q: only git and loginctl may run, never a package manager", c)
		}
		if strings.Contains(c, "enable-linger") {
			t.Errorf("doctor ran %q: it only reads, it never changes the machine", c)
		}
	}
}

// ---- F-05 behavior: service state ----

func TestF05_doctor_serviceStateThroughServiceManagerWithPerOSStartCommand(t *testing.T) {
	cases := []struct{ goos, tool, name string }{
		{"linux", "systemctl", brand.SystemdUnit},
		{"darwin", "launchctl", brand.LaunchAgentLabel},
		{"windows", "schtasks", brand.ScheduledTaskName},
	}
	for _, tc := range cases {
		t.Run(tc.goos+" running", func(t *testing.T) {
			f := newFx(t, tc.goos)
			wantLevel(t, f.item(doctor.CheckService), doctor.OK)
			if got := len(f.sm.Calls()); got != f.baseCalls {
				t.Errorf("the service manager got %d operations, want none beyond the fixture's %d: doctor only reads", got, f.baseCalls)
			}
		})
		t.Run(tc.goos+" installed but stopped", func(t *testing.T) {
			f := newFx(t, tc.goos)
			f.sm.Stop(tc.name)
			f.baseCalls = len(f.sm.Calls())
			it := f.item(doctor.CheckService)
			wantLevel(t, it, doctor.Fail)
			if !strings.Contains(it.Fix, tc.tool) || !strings.Contains(it.Fix, tc.name) {
				t.Errorf("fix %q must be the %s start command naming %q", it.Fix, tc.tool, tc.name)
			}
			if got := len(f.sm.Calls()); got != f.baseCalls {
				t.Errorf("doctor called the service manager (%d operations): it must not start the service", got-f.baseCalls)
			}
		})
		t.Run(tc.goos+" not installed", func(t *testing.T) {
			f := newFx(t, tc.goos)
			f.env.Services = platform.NewFakeServiceManager()
			it := f.item(doctor.CheckService)
			wantLevel(t, it, doctor.Fail)
			if !strings.Contains(it.Fix, brand.CLIBinary+" install") {
				t.Errorf("fix %q must be %q", it.Fix, brand.CLIBinary+" install")
			}
		})
	}
	t.Run("no service manager on this OS", func(t *testing.T) {
		f := newFx(t, "linux")
		f.env.Services = nil
		if it := f.item(doctor.CheckService); it.Level == doctor.OK {
			t.Errorf("service check is OK without a service manager: %+v", it)
		}
	})
	t.Run("service manager error", func(t *testing.T) {
		f := newFx(t, "linux")
		f.env.Services = errStatus{f.sm}
		wantLevel(t, f.item(doctor.CheckService), doctor.Fail)
	})
}

// ---- F-05 behavior: lingering (Linux only) ----

func TestF05_doctor_lingerOnLinuxFailsWithTheExactSudoCommand(t *testing.T) {
	f := newFx(t, "linux")
	wantLevel(t, f.item(doctor.CheckLinger), doctor.OK)

	f.run.linger = "no"
	it := f.item(doctor.CheckLinger)
	wantLevel(t, it, doctor.Fail)
	if !strings.Contains(it.Fix, "sudo loginctl enable-linger alice") {
		t.Errorf("fix %q must be the exact command: sudo loginctl enable-linger alice", it.Fix)
	}
	for _, c := range f.run.seen() {
		if strings.Contains(c, "enable-linger") {
			t.Errorf("doctor ran %q: it must only read the lingering state", c)
		}
	}
}

func TestF05_doctor_lingerIsNotCheckedOnMacOSOrWindows(t *testing.T) {
	for _, goos := range []string{"darwin", "windows"} {
		f := newFx(t, goos)
		f.run.linger = "no"
		rep := f.report()
		for _, it := range rep.Items {
			if it.Name == doctor.CheckLinger && it.Level != doctor.OK {
				t.Errorf("%s: lingering check %+v: there is no lingering outside Linux", goos, it)
			}
		}
		for _, c := range f.run.seen() {
			if strings.HasPrefix(c, "loginctl") {
				t.Errorf("%s: doctor ran %q", goos, c)
			}
		}
	}
}

// ---- F-05 behavior: master key provider reachability ----

func TestF05_doctor_masterKeyProviderReadableIsOKAndNeverPrinted(t *testing.T) {
	f := newFx(t, "linux")
	it := f.item(doctor.CheckMasterKey)
	wantLevel(t, it, doctor.OK)
	_, out, errOut := f.command() // commandWith asserts the key bytes are in no line
	if !lineWith(out+errOut, doctor.CheckMasterKey, "ok") {
		t.Errorf("no line shows the master key check as ok:\n%s", out)
	}
}

func TestF05_doctor_masterKeyProviderErrorOrWrongSizeFailsWithAFix(t *testing.T) {
	f := newFx(t, "linux")
	f.env.MasterKey = errKey{errors.New("secret: read master key file: permission denied")}
	wantLevel(t, f.item(doctor.CheckMasterKey), doctor.Fail)

	f = newFx(t, "linux")
	f.env.MasterKey = memKey{[]byte("short")}
	wantLevel(t, f.item(doctor.CheckMasterKey), doctor.Fail)
}

func TestF05_doctor_macOSKeychainUnavailableNamesTheKeychainAndHowToUnlockIt(t *testing.T) {
	f := newFx(t, "darwin")
	f.env.MasterKey = errKey{fmt.Errorf("darwin platform: security find-generic-password: %w", darwin.ErrKeychainUnavailable)}
	it := f.item(doctor.CheckMasterKey)
	wantLevel(t, it, doctor.Fail)
	if !strings.Contains(lower(it.Detail+" "+it.Fix), "keychain") || !strings.Contains(lower(it.Fix), "keychain") {
		t.Errorf("detail %q and fix %q must name the keychain, the fix saying how to unlock or reach it", it.Detail, it.Fix)
	}
}

// ---- F-05 behavior: relay reachability and clock ----

func writeRelay(t *testing.T, f *fx, relays ...string) {
	t.Helper()
	cfg := config.Default(f.home)
	cfg.SetRelays(relays...)
	if err := config.Save(f.l.Config, cfg); err != nil {
		t.Fatal(err)
	}
}

func TestF05_doctor_relayHealthzDerivedFromTheRelayURL(t *testing.T) {
	cases := []struct{ relay, want string }{
		{"wss://relay.test.invalid", "https://relay.test.invalid/healthz"},
		{"ws://relay.test.invalid:8080", "http://relay.test.invalid:8080/healthz"},
	}
	for _, tc := range cases {
		f := newFx(t, "linux")
		writeRelay(t, f, tc.relay)
		it := f.item(doctor.CheckRelay)
		wantLevel(t, it, doctor.OK)
		urls := f.get.fetched()
		if len(urls) == 0 || urls[0] != tc.want {
			t.Errorf("relay %s: fetched %v, want %s first", tc.relay, urls, tc.want)
		}
		if !strings.Contains(it.Detail, "relay.test.invalid") {
			t.Errorf("detail %q must name the relay host", it.Detail)
		}
	}
}

func TestF05_doctor_relayDefaultsToBothBrandRelaysWhenConfigIsAbsent(t *testing.T) {
	f := newFx(t, "linux")
	os.Remove(f.l.Config)
	f.item(doctor.CheckRelay)
	want := []string{
		"https://" + relayHost(brand.DefaultRelayURL) + "/healthz",
		"https://" + relayHost(brand.SecondRelayURL) + "/healthz",
	}
	urls := f.get.fetched()
	slices.Sort(urls) // asked side by side, in no order
	slices.Sort(want)
	if !slices.Equal(urls, want) {
		t.Errorf("fetched %v, want %v from the brand default relays", urls, want)
	}
}

func relayHost(relay string) string { return strings.TrimPrefix(relay, "wss://") }

// healthz answers for the hosts in up, with a clock that is skew off, and fails for all others.
func healthz(skew time.Duration, up ...string) func(context.Context, string) (*http.Response, error) {
	return func(ctx context.Context, raw string) (*http.Response, error) {
		u, err := url.Parse(raw)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(up, u.Host) {
			return nil, errors.New("connection refused")
		}
		return (&fakeGet{status: 200, skew: skew}).do(ctx, raw)
	}
}

func TestF05_doctor_relayAllSomeOrNoneAnswer(t *testing.T) {
	first, second := relayHost(brand.DefaultRelayURL), relayHost(brand.SecondRelayURL)
	cases := []struct {
		name          string
		up            []string
		want          doctor.Level
		named, absent []string
	}{
		{"all", []string{first, second}, doctor.OK, []string{first, second}, nil},
		{"only the first", []string{first}, doctor.Warn, []string{second}, []string{first}},
		{"only the second", []string{second}, doctor.Warn, []string{first}, []string{second}},
		{"none", nil, doctor.Fail, []string{first, second}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFx(t, "linux")
			os.Remove(f.l.Config)
			f.env.Get = healthz(0, tc.up...)
			it := f.item(doctor.CheckRelay)
			wantLevel(t, it, tc.want)
			for _, host := range tc.named {
				if !strings.Contains(it.Detail, host) {
					t.Errorf("detail %q must name %s", it.Detail, host)
				}
			}
			for _, host := range tc.absent {
				if strings.Contains(it.Detail, host) {
					t.Errorf("detail %q must name only the relays that do not answer, not %s", it.Detail, host)
				}
			}
		})
	}
}

func TestF05_doctor_relayThatIsUnhealthyOrUnusableBesideAHealthyOneWarns(t *testing.T) {
	f := newFx(t, "linux")
	writeRelay(t, f, "wss://up.test.invalid", "wss://sick.test.invalid")
	f.env.Get = func(ctx context.Context, raw string) (*http.Response, error) {
		status := 200
		if strings.Contains(raw, "sick.") {
			status = 503
		}
		return (&fakeGet{status: status}).do(ctx, raw)
	}
	it := f.item(doctor.CheckRelay)
	wantLevel(t, it, doctor.Warn)
	if !strings.Contains(it.Detail, "sick.test.invalid") || !strings.Contains(it.Detail, "503") || strings.Contains(it.Detail, "up.test.invalid") {
		t.Errorf("detail %q must name only the unhealthy relay and its answer", it.Detail)
	}

	f = newFx(t, "linux")
	hidden := f.sec.New(t, "relay token")
	writeRelay(t, f, "wss://up.test.invalid", "no-scheme?token="+hidden)
	it = f.item(doctor.CheckRelay) // item() asserts no secret is in any line
	wantLevel(t, it, doctor.Warn)
	if !strings.Contains(it.Detail, "entry 2") {
		t.Errorf("detail %q must say which entry is not usable", it.Detail)
	}
}

func TestF05_doctor_clockUsesTheAnswerThatHasADate(t *testing.T) {
	f := newFx(t, "linux")
	os.Remove(f.l.Config)
	f.env.Get = healthz(time.Hour, relayHost(brand.SecondRelayURL))
	wantLevel(t, f.item(doctor.CheckClock), doctor.Fail)

	f.env.Get = healthz(0)
	wantLevel(t, f.item(doctor.CheckClock), doctor.Warn) // no answer, no time
}

// Relays that never answer are waited for side by side: two of them take the 10 seconds of
// one. This test takes those 10 seconds.
func TestF05_doctor_relaysThatNeverAnswerAreWaitedForSideBySide(t *testing.T) {
	f := newFx(t, "linux")
	os.Remove(f.l.Config)
	var mu sync.Mutex
	var limits []time.Duration
	f.env.Get = func(ctx context.Context, _ string) (*http.Response, error) {
		if end, ok := ctx.Deadline(); ok {
			mu.Lock()
			limits = append(limits, time.Until(end))
			mu.Unlock()
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	started := time.Now()
	it := f.item(doctor.CheckRelay)
	took := time.Since(started)
	wantLevel(t, it, doctor.Fail)
	if took >= 18*time.Second {
		t.Errorf("two relays that never answer took %v, want about 10s", took)
	}
	if len(limits) != 2 {
		t.Fatalf("%d requests with a time limit, want 2", len(limits))
	}
	for _, d := range limits {
		if d <= 8*time.Second || d > 10*time.Second {
			t.Errorf("request limit %v, want 10s for each relay", d)
		}
	}
}

func TestF05_doctor_relayCheckNamesTheHostOnlyNeverUserinfoPathOrQuery(t *testing.T) {
	f := newFx(t, "linux")
	pw := f.sec.New(t, "relay password")
	tok := f.sec.New(t, "relay token")
	writeRelay(t, f, "wss://svc:"+pw+"@relay.test.invalid/private-path?token="+tok)
	it := f.item(doctor.CheckRelay) // item() asserts no secret is in any line
	wantLevel(t, it, doctor.OK)
	urls := f.get.fetched()
	if len(urls) == 0 {
		t.Fatal("the relay was not asked")
	}
	u, err := url.Parse(urls[0])
	if err != nil || u.Scheme != "https" || u.Host != "relay.test.invalid" || u.User != nil || u.RawQuery != "" || !strings.HasSuffix(u.Path, "/healthz") {
		t.Errorf("fetched %q, want https://relay.test.invalid/.../healthz without userinfo or query", urls[0])
	}
	_, out, errOut := f.command()
	if strings.Contains(out+errOut, "private-path") {
		t.Errorf("output shows the relay path:\n%s", out)
	}
}

func TestF05_doctor_relayUnreachableOrUnhealthyFailsWithAFix(t *testing.T) {
	f := newFx(t, "linux")
	f.get.err = errors.New("dial tcp: lookup relay.test.invalid: no such host")
	wantLevel(t, f.item(doctor.CheckRelay), doctor.Fail)

	f = newFx(t, "linux")
	f.get.status = 503
	wantLevel(t, f.item(doctor.CheckRelay), doctor.Fail)
}

func TestF05_doctor_clockSkewFromRelayDateHeader(t *testing.T) {
	f := newFx(t, "linux")
	wantLevel(t, f.item(doctor.CheckClock), doctor.OK)
	f.get.skew = 2 * time.Second
	wantLevel(t, f.item(doctor.CheckClock), doctor.OK)
	for _, skew := range []time.Duration{time.Hour, -time.Hour} {
		f.get.skew = skew
		it := f.item(doctor.CheckClock)
		wantLevel(t, it, doctor.Fail) // SPEC 6.2: over 5 minutes of skew is reported
		if strings.TrimSpace(it.Fix) == "" || it.Detail == "" {
			t.Errorf("skew %v: detail %q and fix %q must both be set", skew, it.Detail, it.Fix)
		}
	}
}

// ---- F-05 behavior: disk ----

func TestF05_doctor_diskUnder10PercentOrUnder1GiBIsNotOK(t *testing.T) {
	cases := []struct {
		name        string
		free, total uint64
		ok          bool
	}{
		{"half free", 50 * gib, 100 * gib, true},
		{"20 percent and 2 GiB", 2 * gib, 10 * gib, true},
		{"5 percent of a big disk", 5 * gib, 100 * gib, false},
		{"under 1 GiB", gib / 2, 100 * gib, false},
		{"under 1 GiB of a small disk", gib / 2, 2 * gib, false},
	}
	for _, tc := range cases {
		f := newFx(t, "linux")
		f.free, f.total = tc.free, tc.total
		it := f.item(doctor.CheckDisk)
		if (it.Level == doctor.OK) != tc.ok {
			t.Errorf("%s: level %d (%s), want ok=%v", tc.name, it.Level, it.Detail, tc.ok)
		}
	}
	f := newFx(t, "linux")
	f.env.Disk = func(string) (uint64, uint64, error) { return 0, 0, errors.New("statfs failed") }
	if it := f.item(doctor.CheckDisk); it.Level == doctor.OK {
		t.Errorf("disk check is OK although the disk could not be read: %+v", it)
	}
}

// ---- F-05 behavior: config file ----

func TestF05_doctor_configParseOKOrFailureNamingTheFileNotItsContents(t *testing.T) {
	f := newFx(t, "linux")
	wantLevel(t, f.item(doctor.CheckConfig), doctor.OK)

	bad := f.sec.New(t, "config value")
	for name, body := range map[string]string{
		"invalid json": "{not json " + bad,
		"unknown key":  `{"relay_url":"wss://relay.test.invalid","api_token":"` + bad + `"}`,
	} {
		if err := os.WriteFile(f.l.Config, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		it := f.item(doctor.CheckConfig) // item() asserts the value is in no line
		if it.Level != doctor.Fail {
			t.Errorf("%s: level %d, want fail", name, it.Level)
		}
		if !strings.Contains(it.Detail+it.Fix, filepath.Base(f.l.Config)) {
			t.Errorf("%s: detail %q fix %q must name the config file", name, it.Detail, it.Fix)
		}
	}
}

// ---- F-05 behavior: doctor is read-only ----

func TestF05_doctor_neverCreatesKeysDirectoriesOrFilesOnAFreshMachine(t *testing.T) {
	f := newFx(t, "linux")
	os.RemoveAll(f.l.Data) // a machine where nothing is installed
	f.env.MasterKey = secret.NewFileProvider(f.masterFile())
	f.env.Services = platform.NewFakeServiceManager()
	code, out, _ := f.command()
	if code == 0 {
		t.Errorf("exit code 0 on a machine with nothing installed:\n%s", out)
	}
	if _, err := os.Stat(f.l.Data); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the data directory exists after doctor (stat err %v): doctor must create nothing, not a key, a database, a config or a directory", err)
	}
	for _, p := range []string{f.masterFile(), f.l.DB, f.l.Config, f.l.Keys} {
		if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s exists after doctor (stat err %v)", p, err)
		}
	}
	// No daemon, no database, no keys: it still says so and runs every local check.
	for _, name := range []string{doctor.CheckGit, doctor.CheckService, doctor.CheckKeys, doctor.CheckDatabase, doctor.CheckConfig, doctor.CheckDisk, doctor.CheckDaemon} {
		if !lineWith(out, name) {
			t.Errorf("no line for the %q check on a fresh machine:\n%s", name, out)
		}
	}
}

func TestF05_doctor_leavesTheWholeLayoutByteIdentical(t *testing.T) {
	f := newFx(t, "linux")
	f.env.MasterKey = secret.NewFileProvider(f.masterFile())
	before := snapshot(t, f.home)
	f.command()
	f.report()
	sameSnapshot(t, "healthy layout", before, snapshot(t, f.home))
}

// ---- F-05 behavior: registry, output, no agent knowledge ----

func TestF05_doctor_registeredChecksRunAfterBuiltinsAndTheirFixIsPrinted(t *testing.T) {
	f := newFx(t, "linux")
	r := doctor.NewRegistry()
	var ran []string
	r.Register(doctor.Check{Name: "extra-one", Run: func(context.Context) doctor.Result {
		ran = append(ran, "extra-one")
		return doctor.Result{Level: doctor.Fail, Detail: "something is wrong", Fix: "run: do-the-extra-fix --now"}
	}})
	r.Register(doctor.Check{Name: "extra-two", Run: func(context.Context) doctor.Result {
		ran = append(ran, "extra-two")
		return doctor.Result{Level: doctor.Warn, Detail: "something is odd"}
	}})
	rep := f.reportWith(r)
	n := len(rep.Items)
	if n < 4 || rep.Items[n-2].Name != "extra-one" || rep.Items[n-1].Name != "extra-two" {
		t.Fatalf("report %v: want the registered checks last, in registration order", rep.Items)
	}
	if rep.Items[n-2].Level != doctor.Fail || rep.Items[n-2].Fix != "run: do-the-extra-fix --now" {
		t.Errorf("registered result changed on the way: %+v", rep.Items[n-2])
	}
	for _, it := range rep.Items[:n-2] {
		if strings.HasPrefix(it.Name, "extra") {
			t.Errorf("registered check %q ran among the built-ins", it.Name)
		}
	}
	code, out, errOut := f.commandWith(r)
	if code != 1 {
		t.Errorf("exit code %d, want 1: a registered check failed", code)
	}
	all := out + errOut
	if !strings.Contains(all, "do-the-extra-fix --now") || !lineWith(all, "extra-one", "fail") || !lineWith(all, "extra-two", "warn") {
		t.Errorf("output lacks the registered fix or the fail and warn lines:\n%s", all)
	}
	if len(ran) < 2 {
		t.Errorf("registered checks ran %v", ran)
	}
}

var registerOnce sync.Once

func TestF05_doctor_packageRegisterAddsToTheDefaultRegistry(t *testing.T) {
	registerOnce.Do(func() {
		doctor.Register(doctor.Check{Name: "default-registry-check", Run: func(context.Context) doctor.Result {
			return doctor.Result{Level: doctor.OK, Detail: "registered through doctor.Register"}
		}})
	})
	f := newFx(t, "linux")
	it := find(t, f.reportWith(doctor.Default), "default-registry-check")
	wantLevel(t, it, doctor.OK)
}

func TestF05_doctor_registryHoldsNoAgentKnowledge(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		b, err := os.ReadFile(e.Name())
		if err != nil {
			t.Fatal(err)
		}
		src := lower(string(b))
		if strings.Contains(src, "cl"+"aude") || regexp.MustCompile(`"[^"]*/internal/agent[^"]*"`).MatchString(src) {
			t.Errorf("%s names an agent or imports internal/agent: other slices register the agent check", e.Name())
		}
	}
}

func TestF05_doctor_systemEnvDefaultsAreTheRealMachineOfTheCurrentUser(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	env, err := doctor.SystemEnv()
	if err != nil {
		t.Fatalf("SystemEnv: %v", err)
	}
	if env.GOOS != runtime.GOOS {
		t.Errorf("GOOS %q, want %q", env.GOOS, runtime.GOOS)
	}
	if want := platform.Paths(runtime.GOOS, os.Getenv, home); env.Layout != want {
		t.Errorf("layout %+v, want the one the daemon derives: %+v", env.Layout, want)
	}
	if env.Run == nil || env.ReadFile == nil || env.Get == nil || env.Disk == nil || env.Now == nil {
		t.Errorf("SystemEnv leaves a function unset: %+v", env)
	}
}
