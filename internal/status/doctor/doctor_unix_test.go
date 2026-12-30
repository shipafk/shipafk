//go:build !windows

package doctor_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/status/doctor"
)

// S36, unix legs: file modes and the control socket (a Windows named pipe has neither).

// serveCtl answers the status control command on the layout's socket, in the test's own
// temp home, until the test ends.
func serveCtl(t *testing.T, f *fx) {
	t.Helper()
	if err := os.MkdirAll(f.l.Run, 0o700); err != nil {
		t.Fatal(err)
	}
	srv := ctl.NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := srv.Handle("status", func(context.Context, json.RawMessage) (any, error) {
		return map[string]string{"version": "0.0.0-test"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	ln, err := ctl.Listen(f.l)
	if err != nil {
		t.Fatal(err)
	}
	srv.Start(ln)
	t.Cleanup(func() { srv.Close() })
}

// failFixFor returns the fix of the first failing check whose fix names path.
func failFixFor(f *fx, path string) (name, fix string, found bool) {
	for _, it := range f.report().Items {
		if it.Level == doctor.Fail && strings.Contains(it.Fix, path) {
			return it.Name, it.Fix, true
		}
	}
	return "", "", false
}

func TestF05_doctor_healthyMachineWithDaemonIsAllOKAndExitsZero(t *testing.T) {
	for _, goos := range []string{"linux", "darwin", "windows"} {
		t.Run(goos, func(t *testing.T) {
			f := newFx(t, goos)
			serveCtl(t, f)
			rep := f.report()
			for _, it := range rep.Items {
				if it.Level != doctor.OK {
					t.Errorf("check %q is not ok on a healthy machine: %+v", it.Name, it)
				}
			}
			for _, name := range []string{doctor.CheckGit, doctor.CheckService, doctor.CheckMasterKey, doctor.CheckKeys, doctor.CheckDatabase,
				doctor.CheckDaemon, doctor.CheckDisk, doctor.CheckConfig, doctor.CheckRelay, doctor.CheckClock} {
				find(t, rep, name)
			}
			code, out, errOut := f.command()
			if code != 0 {
				t.Errorf("exit code %d, want 0:\n%s%s", code, out, errOut)
			}
			for _, it := range rep.Items {
				if !lineWith(out, it.Name, "ok") {
					t.Errorf("no line shows %q as ok:\n%s", it.Name, out)
				}
			}
			if lineWith(out, "fail") {
				t.Errorf("a healthy machine prints a fail line:\n%s", out)
			}
		})
	}
}

func TestF05_doctor_warningAloneKeepsExitZeroAndFailureAloneExitsNonZero(t *testing.T) {
	f := newFx(t, "linux")
	serveCtl(t, f)
	warn := doctor.NewRegistry()
	warn.Register(doctor.Check{Name: "only-a-warning", Run: func(context.Context) doctor.Result {
		return doctor.Result{Level: doctor.Warn, Detail: "slightly odd", Fix: "optional: tidy up"}
	}})
	code, out, errOut := f.commandWith(warn)
	if code != 0 || !lineWith(out+errOut, "only-a-warning", "warn") {
		t.Errorf("a warning alone: exit %d, want 0 and a warn line:\n%s%s", code, out, errOut)
	}
	fail := doctor.NewRegistry()
	fail.Register(doctor.Check{Name: "only-a-failure", Run: func(context.Context) doctor.Result {
		return doctor.Result{Level: doctor.Fail, Detail: "broken", Fix: "run: repair-it"}
	}})
	if code, _, _ := f.commandWith(fail); code != 1 {
		t.Errorf("a failure alone: exit %d, want 1", code)
	}
}

func TestF05_doctor_noDaemonSaysSoAndStillRunsTheLocalChecks(t *testing.T) {
	f := newFx(t, "linux") // nothing listens on the control socket
	rep := f.report()
	it := find(t, rep, doctor.CheckDaemon)
	wantLevel(t, it, doctor.Fail)
	if !strings.Contains(lower(it.Detail), "not running") {
		t.Errorf("detail %q must say the daemon is not running", it.Detail)
	}
	for _, name := range []string{doctor.CheckGit, doctor.CheckService, doctor.CheckKeys, doctor.CheckDatabase, doctor.CheckConfig, doctor.CheckDisk} {
		if got := find(t, rep, name); got.Level != doctor.OK {
			t.Errorf("local check %q is %d without a daemon (%s), want ok", name, got.Level, got.Detail)
		}
	}
	code, out, errOut := f.command()
	if code != 1 || !lineWith(out+errOut, "not running") {
		t.Errorf("exit %d, want 1 and a line saying the daemon is not running:\n%s%s", code, out, errOut)
	}
}

func TestF05_doctor_controlSocketAnsweringIsOK(t *testing.T) {
	f := newFx(t, "linux")
	serveCtl(t, f)
	wantLevel(t, f.item(doctor.CheckDaemon), doctor.OK)
}

func TestF05_doctor_keyFilesAndKeysDirectoryWiderThanOwnerOnlyFailWithAChmodFix(t *testing.T) {
	sign := func(f *fx) string { return filepath.Join(f.l.Keys, "server_sign.key") }
	noise := func(f *fx) string { return filepath.Join(f.l.Keys, "server_noise.key") }
	cases := []struct {
		name  string
		path  func(*fx) string
		mode  os.FileMode
		fixed string
	}{
		{"sign key 0644", sign, 0o644, "600"},
		{"noise key 0640", noise, 0o640, "600"},
		{"noise key 0666", noise, 0o666, "600"},
		{"master key file 0644", func(f *fx) string { return f.masterFile() }, 0o644, "600"},
		{"keys directory 0755", func(f *fx) string { return f.l.Keys }, 0o755, "700"},
		{"keys directory 0750", func(f *fx) string { return f.l.Keys }, 0o750, "700"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFx(t, "linux")
			wantLevel(t, f.item(doctor.CheckKeys), doctor.OK) // the healthy layout first
			p := tc.path(f)
			if err := os.Chmod(p, tc.mode); err != nil {
				t.Fatal(err)
			}
			before := snapshot(t, f.home)
			_, fix, found := failFixFor(f, p)
			if !found {
				t.Fatalf("no failing check has a fix naming %s", p)
			}
			if !strings.Contains(fix, "chmod") || !strings.Contains(fix, tc.fixed) {
				t.Errorf("fix %q must be the chmod %s command for %s", fix, tc.fixed, p)
			}
			sameSnapshot(t, tc.name, before, snapshot(t, f.home)) // the mode was reported, not repaired
			if info, err := os.Stat(p); err != nil || info.Mode().Perm() != tc.mode {
				t.Errorf("%s mode is %v after doctor, want it left at %v", p, info.Mode().Perm(), tc.mode)
			}
		})
	}
}

func TestF05_doctor_halfPresentKeyPairIsAFailureNamingTheMissingFile(t *testing.T) {
	for _, missing := range []string{"server_sign.key", "server_noise.key"} {
		f := newFx(t, "linux")
		if err := os.Remove(filepath.Join(f.l.Keys, missing)); err != nil {
			t.Fatal(err)
		}
		before := snapshot(t, f.home)
		it := f.item(doctor.CheckKeys)
		wantLevel(t, it, doctor.Fail)
		if !strings.Contains(it.Detail+" "+it.Fix, missing) {
			t.Errorf("missing %s: detail %q fix %q must name the file", missing, it.Detail, it.Fix)
		}
		sameSnapshot(t, "half pair", before, snapshot(t, f.home)) // nothing is generated to complete the pair
	}
}

func TestF05_doctor_databaseWiderThan0600FailsWithAChmodFix(t *testing.T) {
	f := newFx(t, "linux")
	if err := os.Chmod(f.l.DB, 0o644); err != nil {
		t.Fatal(err)
	}
	it := f.item(doctor.CheckDatabase)
	wantLevel(t, it, doctor.Fail)
	if !strings.Contains(it.Fix, "chmod") || !strings.Contains(it.Fix, "600") || !strings.Contains(it.Fix, f.l.DB) {
		t.Errorf("fix %q must be the chmod 600 command for %s", it.Fix, f.l.DB)
	}
}

func TestF05_doctor_databaseReportsItsMigrationVersionWithoutWritingAnything(t *testing.T) {
	f := newFx(t, "linux")
	before := snapshot(t, f.home)
	it := f.item(doctor.CheckDatabase)
	wantLevel(t, it, doctor.OK)
	if !strings.Contains(it.Detail, "version 2") || !strings.Contains(it.Detail, filepath.Base(f.l.DB)) {
		t.Errorf("detail %q must name the database file and its migration version 2", it.Detail)
	}
	sameSnapshot(t, "database check", before, snapshot(t, f.home)) // no -wal, -shm or backup file appears
}

func TestF05_doctor_databaseThatIsNotSQLiteFailsWithoutBeingTouched(t *testing.T) {
	f := newFx(t, "linux")
	if err := os.WriteFile(f.l.DB, []byte("this is not a database, just text"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, f.home)
	wantLevel(t, f.item(doctor.CheckDatabase), doctor.Fail)
	sameSnapshot(t, "broken database", before, snapshot(t, f.home))
}
