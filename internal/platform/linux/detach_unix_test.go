//go:build !windows

package linux_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/platform/linux"
)

// Every command here goes to the fake runner: no test runs systemd-run or systemctl.

// The real manager can start the update supervisor (F-05, D-56).
var _ platform.Detacher = (*linux.ServiceManager)(nil)

const (
	xdgRuntime = "/run/user/1000"
	// The session bus address can carry a guid; it must never reach an error text.
	dbusAddr = "unix:path=/run/user/1000/bus,guid=0123456789abcdef0123456789abcdef"
)

// helperSpec is the update supervisor as Handoff starts it: the installed daemon re-run with
// the hidden mode and an absolute job path (with a space and shell metacharacters).
func helperSpec(home string) platform.DetachSpec {
	return platform.DetachSpec{
		Name:    platform.UpdateHelperName("linux"),
		Program: daemonPath(home),
		Args:    []string{"update-supervise", home + "/state dir/$x;`id`/run/update-job.json"},
	}
}

// wantSystemdRun is the exact command: --user --collect --quiet --unit, the --setenv entries,
// then -- before the program and its arguments, each one a separate argument.
func wantSystemdRun(spec platform.DetachSpec, setenv ...string) []string {
	w := []string{"systemd-run", "--user", "--collect", "--quiet", "--unit=" + spec.Name}
	for _, kv := range setenv {
		w = append(w, "--setenv="+kv)
	}
	w = append(w, "--", spec.Program)
	return append(w, spec.Args...)
}

func TestF05_C_systemdRunArgsGolden(t *testing.T) {
	spec := helperSpec(userHome)
	for _, c := range []struct {
		name string
		env  []string
	}{
		{"no environment", nil},
		{"runtime dir and bus", []string{"XDG_RUNTIME_DIR=" + xdgRuntime, "DBUS_SESSION_BUS_ADDRESS=" + dbusAddr}},
		{"runtime dir only", []string{"XDG_RUNTIME_DIR=" + xdgRuntime}},
		{"bus only", []string{"DBUS_SESSION_BUS_ADDRESS=" + dbusAddr}},
	} {
		args := slices.Clone(spec.Args)
		env := slices.Clone(c.env)
		got := linux.SystemdRunArgs(spec.Name, spec.Program, args, env)
		// The function may or may not include the command name itself; the runner test
		// below pins the exact command that is run.
		if len(got) > 0 && got[0] != "systemd-run" {
			got = append([]string{"systemd-run"}, got...)
		}
		if want := wantSystemdRun(spec, c.env...); !slices.Equal(got, want) {
			t.Errorf("%s: SystemdRunArgs =\n  %q\nwant\n  %q", c.name, got, want)
		}
		if !slices.Equal(args, spec.Args) || !slices.Equal(env, c.env) {
			t.Errorf("%s: SystemdRunArgs modified its input", c.name)
		}
		again := linux.SystemdRunArgs(spec.Name, spec.Program, args, env)
		if len(again) > 0 && again[0] != "systemd-run" {
			again = append([]string{"systemd-run"}, again...)
		}
		if !slices.Equal(again, got) {
			t.Errorf("%s: SystemdRunArgs is not a pure function: %q then %q", c.name, got, again)
		}
	}
}

func TestF05_C_linuxStartDetachedRunsSystemdRunThroughTheRunner(t *testing.T) {
	for _, c := range []struct {
		name      string
		xdg, dbus string
		setenv    []string
	}{
		{"both set", xdgRuntime, dbusAddr, []string{"XDG_RUNTIME_DIR=" + xdgRuntime, "DBUS_SESSION_BUS_ADDRESS=" + dbusAddr}},
		{"runtime dir only", xdgRuntime, "", []string{"XDG_RUNTIME_DIR=" + xdgRuntime}},
		{"bus only", "", dbusAddr, []string{"DBUS_SESSION_BUS_ADDRESS=" + dbusAddr}},
		{"neither", "", "", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("XDG_RUNTIME_DIR", c.xdg)
			t.Setenv("DBUS_SESSION_BUS_ADDRESS", c.dbus)
			f := newFixture(t, 1000, false)
			spec := helperSpec(f.home)
			if err := f.m.StartDetached(spec); err != nil {
				t.Fatalf("StartDetached: %v", err)
			}
			calls := f.run.got()
			if len(calls) != 1 {
				t.Fatalf("calls = %v, want exactly one systemd-run", calls)
			}
			got := append([]string{calls[0].Name}, calls[0].Args...)
			if want := wantSystemdRun(spec, c.setenv...); !slices.Equal(got, want) {
				t.Errorf("ran\n  %q\nwant\n  %q", got, want)
			}
		})
	}

	t.Run("refused input runs nothing", func(t *testing.T) {
		f := newFixture(t, 1000, false)
		bad := map[string]platform.DetachSpec{}
		rel := helperSpec(f.home)
		rel.Program = brand.DaemonBinary
		bad["bare program name"] = rel
		rel2 := helperSpec(f.home)
		rel2.Program = ".local/bin/" + brand.DaemonBinary
		bad["relative program"] = rel2
		ctl := helperSpec(f.home)
		ctl.Program = f.home + "/.local/bin/a\nb"
		bad["control character in program"] = ctl
		del := helperSpec(f.home)
		del.Program = f.home + "/.local/bin/a\x7fb"
		bad["delete character in program"] = del
		for _, name := range []string{"", "x", "../x.service", "a/b.service", "--user.service", "a b.service"} {
			s := helperSpec(f.home)
			s.Name = name
			bad["unit name "+name] = s
		}
		for what, spec := range bad {
			if err := f.m.StartDetached(spec); err == nil {
				t.Errorf("%s: StartDetached(%q) returned no error", what, spec)
			}
		}
		if c := f.run.got(); len(c) != 0 {
			t.Errorf("refused input reached the runner: %v", c)
		}
	})

	t.Run("runner failure", func(t *testing.T) {
		t.Setenv("XDG_RUNTIME_DIR", xdgRuntime)
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", dbusAddr)
		f := newFixture(t, 1000, false)
		head := strings.Repeat("x", 200)
		f.run.reply = func(call) ([]byte, int, error) { return []byte(head + "TAIL-NOT-SHOWN"), 1, nil }
		err := f.m.StartDetached(helperSpec(f.home))
		if err == nil {
			t.Fatal("StartDetached returned no error although systemd-run exited 1")
		}
		msg := err.Error()
		if !strings.Contains(msg, "exit status 1") || !strings.Contains(msg, head) {
			t.Errorf("error %q does not carry the exit status and the first 200 bytes of output", msg)
		}
		if strings.Contains(msg, "TAIL-NOT-SHOWN") {
			t.Errorf("error %q carries output beyond the first 200 bytes", msg)
		}
		if strings.Contains(msg, dbusAddr) {
			t.Errorf("error %q carries the session bus address", msg)
		}

		f.run.reply = func(call) ([]byte, int, error) {
			return nil, -1, errors.New("exec: systemd-run: executable file not found in $PATH")
		}
		err = f.m.StartDetached(helperSpec(f.home))
		if err == nil {
			t.Fatal("StartDetached returned no error although systemd-run could not be run")
		}
		if !strings.Contains(err.Error(), "executable file not found") {
			t.Errorf("error %q does not carry the runner error", err)
		}
		if strings.Contains(err.Error(), dbusAddr) {
			t.Errorf("error %q carries the session bus address", err)
		}
	})
}

// ctlCalls returns "verb unit" for every call, failing on anything but systemctl --user.
func ctlCalls(t *testing.T, f *fakeRun) []string {
	t.Helper()
	var out []string
	for _, c := range f.got() {
		verb, unit, ok := c.userCtl()
		if !ok {
			t.Errorf("unexpected command %q", c)
			continue
		}
		out = append(out, verb+" "+unit)
	}
	return out
}

func TestF05_C_linuxRestartResetsFailedFirstBestEffort(t *testing.T) {
	want := []string{"reset-failed " + brand.SystemdUnit, "restart " + brand.SystemdUnit}

	f := installed(t)
	if err := f.m.Restart(brand.SystemdUnit); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if got := ctlCalls(t, f.run); !slices.Equal(got, want) {
		t.Errorf("Restart ran %q, want %q", got, want)
	}

	n := newFixture(t, 1000, false)
	if err := n.m.Restart(brand.SystemdUnit); !errors.Is(err, platform.ErrNotInstalled) {
		t.Errorf("Restart of a unit that is not installed = %v, want ErrNotInstalled", err)
	}
	if c := n.run.got(); len(c) != 0 {
		t.Errorf("Restart of a unit that is not installed ran %v", c)
	}

	for name, fail := range map[string]func() ([]byte, int, error){
		"exit status": func() ([]byte, int, error) { return []byte("Unit not loaded."), 1, nil },
		"runner":      func() ([]byte, int, error) { return nil, -1, errors.New("exec: systemctl: not found") },
	} {
		f := installed(t)
		f.run.reply = func(c call) ([]byte, int, error) {
			if v, _, _ := c.userCtl(); v == "reset-failed" {
				return fail()
			}
			return nil, 0, nil
		}
		if err := f.m.Restart(brand.SystemdUnit); err != nil {
			t.Errorf("%s: a failing reset-failed stopped Restart: %v", name, err)
		}
		if got := ctlCalls(t, f.run); !slices.Equal(got, want) {
			t.Errorf("%s: Restart ran %q, want %q", name, got, want)
		}
	}

	f = installed(t)
	f.run.reply = func(c call) ([]byte, int, error) {
		if v, _, _ := c.userCtl(); v == "restart" {
			return []byte("Job for unit failed."), 1, nil
		}
		return nil, 0, nil
	}
	err := f.m.Restart(brand.SystemdUnit)
	if err == nil {
		t.Fatal("Restart returned no error although systemctl --user restart exited 1")
	}
	if errors.Is(err, platform.ErrNotInstalled) {
		t.Errorf("a restart failure was reported as not installed: %v", err)
	}
	if got := ctlCalls(t, f.run); !slices.Equal(got, want) {
		t.Errorf("Restart ran %q, want %q", got, want)
	}
}
