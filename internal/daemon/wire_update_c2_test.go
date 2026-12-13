package daemon

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/status"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/update"
	"github.com/shipafk/shipafk/internal/version"
)

type c2Notifier struct{}

func (c2Notifier) Notify(context.Context, string, any, rpc.Audience) {}

func c2Deps(t *testing.T) *Deps {
	t.Helper()
	d := NewDeps()
	d.Layout = platform.Paths(runtime.GOOS, func(string) string { return "" }, t.TempDir())
	return d
}

func TestF05_C_updateWiringUsesHandoff(t *testing.T) {
	d := c2Deps(t)
	sm := platform.NewFakeServiceManager()
	exe := filepath.Join(t.TempDir(), brand.DaemonBinary)
	cliName := brand.CLIBinary
	if runtime.GOOS == "windows" {
		cliName += ".exe"
	}
	c := newUpdateControl(d, sm, exe, c2Notifier{}, nil, &http.Client{})
	if c == nil || c.Updater == nil {
		t.Fatal("newUpdateControl returned no Control")
	}
	if c.Perform == nil {
		t.Error("Perform is nil: the daemon would apply in its own process, which a restart kills")
	}
	u := c.Updater
	if u.RunDir != d.Layout.Run || u.Ctl != d.Layout.Ctl {
		t.Errorf("RunDir, Ctl = %q, %q; want %q, %q", u.RunDir, u.Ctl, d.Layout.Run, d.Layout.Ctl)
	}
	if u.ServiceName != platform.ServiceName(runtime.GOOS) || u.Service != platform.ServiceManager(sm) {
		t.Errorf("service = %v %q, want the given manager and %q", u.Service, u.ServiceName, platform.ServiceName(runtime.GOOS))
	}
	if u.DaemonPath != exe || u.CLIPath != filepath.Join(filepath.Dir(exe), cliName) {
		t.Errorf("paths = %q, %q", u.DaemonPath, u.CLIPath)
	}
	if c.State != nil {
		t.Error("State set without a database")
	}
	db, err := store.Open(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if c := newUpdateControl(d, sm, exe, c2Notifier{}, db, &http.Client{}); c == nil || c.State == nil || c.Perform == nil {
		t.Error("with a database: want State and Perform set")
	}
}

func TestF05_C_initUpdateProvidesTheHandoffControlAsUpdateSource(t *testing.T) {
	d := c2Deps(t)
	if err := Provide[*rpc.Router](d, rpc.NewRouter(slog.New(slog.DiscardHandler))); err != nil {
		t.Fatal(err)
	}
	if err := Provide[rpc.Notifier](d, c2Notifier{}); err != nil {
		t.Fatal(err)
	}
	if err := initUpdate(d); err != nil {
		t.Fatalf("initUpdate: %v", err)
	}
	t.Cleanup(func() { d.stopAll() })
	src, ok := Lookup[status.UpdateSource](d)
	if !ok {
		t.Fatal("initUpdate provides no status.UpdateSource")
	}
	c, ok := src.(*update.Control)
	if !ok || c.Perform == nil {
		t.Errorf("UpdateSource = %T, want the update Control with Perform set", src)
	}
}

func TestF05_C_mainDispatchesUpdateSuperviseBeforeFlags(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData"))
	layout := platform.Paths(runtime.GOOS, os.Getenv, home)
	main := func(args ...string) (int, string, string) {
		t.Helper()
		var out, errb bytes.Buffer
		done := make(chan int, 1)
		go func() { done <- Main(args, &out, &errb) }()
		select {
		case code := <-done:
			return code, out.String(), errb.String()
		case <-time.After(10 * time.Second):
			t.Fatalf("Main(%q) did not return: it ran the daemon instead of the supervisor", args)
			return 0, "", ""
		}
	}
	noDaemonLog := func() {
		t.Helper()
		if _, err := os.Stat(layout.Log); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("daemon log %s created (%v)", layout.Log, err)
		}
	}
	if code, out, _ := main(update.SuperviseArg); code != 2 || out != "" {
		t.Errorf("Main(%s) = %d, stdout %q; want 2 and nothing", update.SuperviseArg, code, out)
	}
	noDaemonLog()
	code, out, errOut := main(update.SuperviseArg, filepath.Join(home, "missing", "update-job.json"))
	if code != 1 || out != "" {
		t.Errorf("Main(%s missing job) = %d, stdout %q; want 1 and nothing", update.SuperviseArg, code, out)
	}
	if line := strings.TrimRight(errOut, "\n"); line == "" || strings.Contains(line, "\n") {
		t.Errorf("stderr = %q, want exactly one line", errOut)
	}
	noDaemonLog()
	if code, out, _ := main("--version"); code != 0 || !strings.Contains(out, version.Version) {
		t.Errorf("Main(--version) = %d, %q", code, out)
	}
}
