package platform_test

import (
	"errors"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
)

const wait = 5 * time.Second

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestF05_B_pathsPerOSFromOneHost(t *testing.T) {
	type tc struct {
		name, goos, sep, home, data string
		env                         map[string]string
	}
	cases := []tc{
		{"linux XDG_DATA_HOME", "linux", "/", "/home/u", "/xdg/data/" + brand.DataDir,
			map[string]string{"XDG_DATA_HOME": "/xdg/data"}},
		{"linux default", "linux", "/", "/home/u", "/home/u/.local/share/" + brand.DataDir, nil},
		{"linux empty XDG_DATA_HOME is unset", "linux", "/", "/home/u", "/home/u/.local/share/" + brand.DataDir,
			map[string]string{"XDG_DATA_HOME": ""}},
		{"darwin Application Support", "darwin", "/", "/Users/u", "/Users/u/Library/Application Support/" + brand.DataDir,
			nil},
		{"darwin ignores XDG_DATA_HOME", "darwin", "/", "/Users/u", "/Users/u/Library/Application Support/" + brand.DataDir,
			map[string]string{"XDG_DATA_HOME": "/xdg/data"}},
		{"windows LOCALAPPDATA", "windows", `\`, `C:\Users\pipeuser7`, `C:\Users\pipeuser7\AppData\Local\` + brand.DataDir,
			map[string]string{"LOCALAPPDATA": `C:\Users\pipeuser7\AppData\Local`, "USERNAME": "pipeuser7"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := platform.Paths(c.goos, envOf(c.env), c.home)
			s := c.sep
			want := platform.Layout{
				Data:   c.data,
				Config: c.data + s + "config.json",
				DB:     c.data + s + brand.DatabaseFile,
				Keys:   c.data + s + "keys",
				Run:    c.data + s + "run",
				Logs:   c.data + s + "logs",
				Log:    c.data + s + "logs" + s + brand.LogFile,
			}
			if c.goos == "windows" {
				// SPEC 5.3: named pipes on Windows (CTLWIN); the brand constant is the
				// prefix and the platform code adds the user.
				if !strings.HasPrefix(got.Ctl, brand.CtlPipe) || !strings.Contains(got.Ctl, "pipeuser7") {
					t.Errorf("Ctl = %q, want brand.CtlPipe prefix and the user name", got.Ctl)
				}
				if !strings.HasPrefix(got.Hook, brand.HookPipe) || !strings.Contains(got.Hook, "pipeuser7") {
					t.Errorf("Hook = %q, want brand.HookPipe prefix and the user name", got.Hook)
				}
				if got.Ctl == got.Hook {
					t.Errorf("Ctl and Hook are both %q", got.Ctl)
				}
				want.Ctl, want.Hook = got.Ctl, got.Hook
			} else {
				want.Ctl = want.Run + s + "ctl.sock"
				want.Hook = want.Run + s + "hook.sock"
			}
			if got != want {
				t.Errorf("Paths(%s) =\n  %+v\nwant\n  %+v", c.goos, got, want)
			}
		})
	}
}

func TestF05_B_serviceNamePerOSFromBrandConstants(t *testing.T) {
	for goos, want := range map[string]string{
		"linux":   brand.SystemdUnit,
		"darwin":  brand.LaunchAgentLabel,
		"windows": brand.ScheduledTaskName,
	} {
		if got := platform.ServiceName(goos); got != want {
			t.Errorf("ServiceName(%q) = %q, want %q", goos, got, want)
		}
	}
}

func TestF05_B_macSunPathLimitGuard(t *testing.T) {
	// A path of exactly n bytes.
	pathOf := func(n int) string { return "/" + strings.Repeat("a", n-1) }
	for _, c := range []struct {
		goos string
		n    int
		ok   bool
	}{
		{"darwin", 103, true}, {"darwin", 104, false}, {"darwin", 300, false},
		{"linux", 107, true}, {"linux", 108, false},
		{"windows", 500, true},
	} {
		err := platform.CheckSocketPath(c.goos, pathOf(c.n))
		switch {
		case c.ok && err != nil:
			t.Errorf("CheckSocketPath(%s, %d bytes) = %v, want nil", c.goos, c.n, err)
		case !c.ok && !errors.Is(err, platform.ErrSocketPathTooLong):
			t.Errorf("CheckSocketPath(%s, %d bytes) = %v, want ErrSocketPathTooLong", c.goos, c.n, err)
		}
	}

	short := platform.Paths("darwin", envOf(nil), "/Users/u")
	for _, p := range []string{short.Ctl, short.Hook} {
		if err := platform.CheckSocketPath("darwin", p); err != nil {
			t.Errorf("typical macOS socket %q (%d bytes): %v", p, len(p), err)
		}
	}
	long := platform.Paths("darwin", envOf(nil), "/Users/"+strings.Repeat("h", 80))
	if err := platform.CheckSocketPath("darwin", long.Ctl); !errors.Is(err, platform.ErrSocketPathTooLong) {
		t.Errorf("long-home macOS ctl socket (%d bytes): %v, want ErrSocketPathTooLong", len(long.Ctl), err)
	}
}

func TestF05_B_rootDetectionHookWithInjectedEuidAndForceFlag(t *testing.T) {
	for _, c := range []struct {
		euid    int
		force   bool
		refused bool
	}{
		{0, false, true},
		{0, true, false},
		{1000, false, false},
		{1000, true, false},
		{-1, false, false}, // os.Geteuid on Windows; elevation is checked by the windows package
	} {
		err := platform.CheckNotRoot(c.euid, c.force)
		if c.refused {
			if !errors.Is(err, platform.ErrRunAsRoot) {
				t.Errorf("CheckNotRoot(%d, %v) = %v, want ErrRunAsRoot", c.euid, c.force, err)
			} else if !strings.Contains(err.Error(), "--force-root") {
				t.Errorf("refusal %q does not name --force-root", err)
			}
		} else if err != nil {
			t.Errorf("CheckNotRoot(%d, %v) = %v, want nil", c.euid, c.force, err)
		}
	}
}

func TestF05_B_registryEmptyReturnsErrUnsupportedThenReturnsRegistered(t *testing.T) {
	if _, err := platform.CurrentServiceManager(); !errors.Is(err, platform.ErrUnsupported) {
		t.Fatalf("CurrentServiceManager with nothing registered = %v, want ErrUnsupported", err)
	}
	if _, err := platform.CurrentMasterKeyProvider(); !errors.Is(err, platform.ErrUnsupported) {
		t.Fatalf("CurrentMasterKeyProvider with nothing registered = %v, want ErrUnsupported", err)
	}

	fake := platform.NewFakeServiceManager()
	platform.RegisterServiceManager(fake)
	t.Cleanup(func() { platform.RegisterServiceManager(nil) })
	if got, err := platform.CurrentServiceManager(); err != nil || got != platform.ServiceManager(fake) {
		t.Errorf("CurrentServiceManager = %v, %v; want the registered fake", got, err)
	}

	// Embedding the interface satisfies it whatever its method set is.
	key := &struct{ platform.MasterKeyProvider }{}
	platform.RegisterMasterKeyProvider(key)
	t.Cleanup(func() { platform.RegisterMasterKeyProvider(nil) })
	if got, err := platform.CurrentMasterKeyProvider(); err != nil || got != platform.MasterKeyProvider(key) {
		t.Errorf("CurrentMasterKeyProvider = %v, %v; want the registered provider", got, err)
	}

	platform.RegisterServiceManager(nil)
	if _, err := platform.CurrentServiceManager(); !errors.Is(err, platform.ErrUnsupported) {
		t.Errorf("CurrentServiceManager after Register(nil) = %v, want ErrUnsupported", err)
	}
}

func TestF05_B_fakeServiceManagerRoundTrip(t *testing.T) {
	var sm platform.ServiceManager = platform.NewFakeServiceManager()
	fake := sm.(*platform.FakeServiceManager)
	name := platform.ServiceName("linux")
	spec := platform.ServiceSpec{Name: name, Program: "/opt/bin/daemon", Args: []string{"run", "--x"}}

	status := func(want platform.ServiceStatus, step string) {
		t.Helper()
		got, err := sm.Status(name)
		if err != nil || got != want {
			t.Fatalf("after %s: Status = %+v, %v; want %+v", step, got, err, want)
		}
	}
	do := func(step string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
	}

	status(platform.ServiceStatus{}, "nothing")
	do("Install", sm.Install(spec))
	status(platform.ServiceStatus{Installed: true}, "Install")
	if got, ok := fake.Spec(name); !ok || !reflect.DeepEqual(got, spec) {
		t.Errorf("Spec = %+v, %v; want %+v", got, ok, spec)
	}
	do("Start", sm.Start(name))
	status(platform.ServiceStatus{Installed: true, Running: true}, "Start")
	do("Restart", sm.Restart(name))
	status(platform.ServiceStatus{Installed: true, Running: true}, "Restart")
	do("Stop", sm.Stop(name))
	status(platform.ServiceStatus{Installed: true}, "Stop")
	do("Start again", sm.Start(name))
	do("Uninstall", sm.Uninstall(name))
	status(platform.ServiceStatus{}, "Uninstall")

	var ops []string
	for _, c := range fake.Calls() {
		if c.Op == "status" {
			continue
		}
		if c.Name != name {
			t.Errorf("call %+v names %q, want %q", c, c.Name, name)
		}
		ops = append(ops, c.Op)
	}
	want := []string{"install", "start", "restart", "stop", "start", "uninstall"}
	if !reflect.DeepEqual(ops, want) {
		t.Errorf("recorded ops = %v, want %v", ops, want)
	}

	for step, err := range map[string]error{
		"Start":   sm.Start(name),
		"Stop":    sm.Stop(name),
		"Restart": sm.Restart(name),
	} {
		if !errors.Is(err, platform.ErrNotInstalled) {
			t.Errorf("%s of an uninstalled service = %v, want ErrNotInstalled", step, err)
		}
	}
}

func TestF05_B_unixLocalRegisteredListenDialOwnerOnly(t *testing.T) {
	l, err := platform.CurrentLocal()
	if runtime.GOOS == "windows" {
		// The named-pipe Local is registered by the windows package (S32), which this
		// package never imports.
		if !errors.Is(err, platform.ErrUnsupported) {
			t.Fatalf("CurrentLocal on windows with no OS package = %v, want ErrUnsupported", err)
		}
		return
	}
	if err != nil {
		t.Fatalf("CurrentLocal: %v", err)
	}

	// A short directory: macOS holds 103 bytes of socket path.
	base, err := os.MkdirTemp("/tmp", "pl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	ep := filepath.Join(base, "run", "ctl.sock")

	ln, err := l.Listen(ep)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })

	if fi, err := os.Stat(filepath.Dir(ep)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("socket directory: %v, %v; want mode 0700", fi, err)
	}
	if fi, err := os.Stat(ep); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("socket: %v, %v; want mode 0600", fi, err)
	}

	done := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(wait))
		buf := make([]byte, 5)
		if _, err = io.ReadFull(c, buf); err == nil {
			_, err = c.Write(buf)
		}
		done <- err
	}()

	c, err := l.Dial(ep)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(wait))
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 5)
	if _, err := io.ReadFull(c, got); err != nil || string(got) != "hello" {
		t.Fatalf("echo = %q, %v; want hello", got, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("server side: %v", err)
		}
	case <-time.After(wait):
		t.Error("server side did not finish")
	}
}

// The root package holds interfaces and pure code only: it must not import an OS package
// (they import it and register in init) and, having no windows-tagged file, must not
// import x/sys/windows.
func TestF05_B_rootPackageImportsNoOSPackage(t *testing.T) {
	pkgPath := reflect.TypeOf(platform.Layout{}).PkgPath()
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("glob: %v, %d files", err, len(files))
	}
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(fset, f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		for _, imp := range af.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if strings.HasPrefix(p, pkgPath+"/") {
				t.Errorf("%s imports %s: the root package must not import a platform sub-package", f, p)
			}
			if p == "golang.org/x/sys/windows" {
				t.Errorf("%s imports %s: only windows-tagged packages may", f, p)
			}
		}
	}
}

// The Windows elevation check is registered by its OS package; the common layer only
// decides what an answer means (fail closed, force overrides).
func TestF05_B_checkNotElevatedHonoursTheRegisteredCheck(t *testing.T) {
	t.Cleanup(func() { platform.RegisterElevationCheck(nil) })
	boom := errors.New("token unreadable")
	cases := []struct {
		name     string
		check    func() (bool, error)
		force    bool
		wantErr  error
		wantNone bool
	}{
		{"nothing registered", nil, false, nil, true},
		{"not elevated", func() (bool, error) { return false, nil }, false, nil, true},
		{"elevated is refused", func() (bool, error) { return true, nil }, false, platform.ErrRunAsRoot, false},
		{"elevated with force runs", func() (bool, error) { return true, nil }, true, nil, true},
		{"unreadable token fails closed", func() (bool, error) { return false, boom }, false, boom, false},
		{"unreadable token with force runs", func() (bool, error) { return false, boom }, true, nil, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			platform.RegisterElevationCheck(c.check)
			err := platform.CheckNotElevated(c.force)
			if c.wantNone {
				if err != nil {
					t.Fatalf("CheckNotElevated = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("CheckNotElevated = %v, want %v", err, c.wantErr)
			}
		})
	}
}
