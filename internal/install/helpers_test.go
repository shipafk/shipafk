package install_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/install"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/secret"
	"github.com/shipafk/shipafk/internal/testkit"
)

// S35 tests run install against a temp HOME, a fake service manager and a fake master key.
// Nothing here touches the real systemd, launchd, Task Scheduler, Keychain or home directory.

func exeName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// shortDir is a fresh directory short enough for a unix socket under it (macOS holds 103
// bytes), removed when the test ends.
func shortDir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return t.TempDir()
	}
	d, err := os.MkdirTemp("/tmp", "s35-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

// hookManager is the fake service manager with failure and start hooks.
type hookManager struct {
	*platform.FakeServiceManager
	installErr error
	onStart    func() error
	events     *eventLog
}

func (h *hookManager) Install(spec platform.ServiceSpec) error {
	h.events.add("service.install")
	if h.installErr != nil {
		return h.installErr
	}
	return h.FakeServiceManager.Install(spec)
}

func (h *hookManager) Start(name string) error {
	h.events.add("service.start")
	if err := h.FakeServiceManager.Start(name); err != nil {
		return err
	}
	if h.onStart != nil {
		return h.onStart()
	}
	return nil
}

// eventLog records the order of service and probe calls.
type eventLog struct {
	mu sync.Mutex
	l  []string
}

func (e *eventLog) add(s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.l = append(e.l, s)
}

func (e *eventLog) list() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.l)
}

// fixedKey is a master key provider with a random fixture key.
type fixedKey struct {
	key []byte
	err error
}

func (f *fixedKey) MasterKey() ([]byte, error) {
	if f.err != nil {
		return nil, f.err
	}
	return bytes.Clone(f.key), nil
}

type rig struct {
	t          *testing.T
	home       string
	src        string
	vars       map[string]string
	layout     platform.Layout
	binDir     string
	cliPath    string
	daemonPath string
	svc        *hookManager
	key        *fixedKey
	secrets    *testkit.Secrets
	out        *bytes.Buffer
	setenvs    map[string]string
	events     *eventLog
	env        install.Env
}

// newRig builds a temp HOME, a source directory holding a CLI and a daemon (as the
// installer's temp directory does) and an Env whose probe answers at once.
func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{
		t: t, home: shortDir(t), src: t.TempDir(), vars: map[string]string{},
		secrets: testkit.NewSecrets(), out: &bytes.Buffer{}, setenvs: map[string]string{}, events: &eventLog{},
	}
	if runtime.GOOS == "windows" {
		r.vars["LOCALAPPDATA"] = filepath.Join(r.home, "AppData", "Local")
	}
	getenv := func(k string) string { return r.vars[k] }
	r.layout = platform.Paths(runtime.GOOS, getenv, r.home)
	r.binDir = install.BinDir(runtime.GOOS, getenv, r.home)
	r.cliPath = filepath.Join(r.binDir, exeName(brand.CLIBinary))
	r.daemonPath = filepath.Join(r.binDir, exeName(brand.DaemonBinary))
	r.svc = &hookManager{FakeServiceManager: platform.NewFakeServiceManager(), events: r.events}

	raw := make([]byte, secret.MasterKeySize)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	r.key = &fixedKey{key: raw}
	r.secrets.Add(t, "master key", string(raw))

	r.writeSource("cli-v1", "daemon-v1")
	r.env = install.Env{
		Home:    r.home,
		Getenv:  getenv,
		Setenv:  func(k, v string) error { r.setenvs[k] = v; return nil },
		Geteuid: func() int { return 1000 },
		Executable: func() (string, error) {
			return filepath.Join(r.src, exeName(brand.CLIBinary)), nil
		},
		Service:   r.svc,
		MasterKey: r.key,
		Probe: func(_ context.Context, endpoint string) error {
			r.events.add("probe " + endpoint)
			return nil
		},
		Timeout:  2 * time.Second,
		Interval: time.Millisecond,
		Out:      r.out,
	}
	return r
}

// writeSource (re)writes the CLI and the daemon beside the running CLI path.
func (r *rig) writeSource(cliBody, daemonBody string) {
	r.t.Helper()
	for name, body := range map[string]string{
		exeName(brand.CLIBinary):    cliBody,
		exeName(brand.DaemonBinary): daemonBody,
	} {
		if err := os.WriteFile(filepath.Join(r.src, name), []byte(body), 0o755); err != nil {
			r.t.Fatal(err)
		}
	}
}

// removeSource deletes one binary from the source directory.
func removeSource(r *rig, binary string) error {
	return os.Remove(filepath.Join(r.src, exeName(binary)))
}

func (r *rig) run(opts install.Options) error {
	r.t.Helper()
	return install.Run(context.Background(), opts, r.env)
}

func (r *rig) uninstall(opts install.UninstallOptions) error {
	r.t.Helper()
	return install.Uninstall(context.Background(), opts, r.env)
}

func (r *rig) mustInstall(opts install.Options) {
	r.t.Helper()
	if err := r.run(opts); err != nil {
		r.t.Fatalf("install: %v", err)
	}
}

func (r *rig) serviceName() string { return platform.ServiceName(runtime.GOOS) }

// serverID loads the server identity from the key files, never creating one: it fails the
// test when install wrote no keys.
func (r *rig) serverID() string {
	r.t.Helper()
	before := snapshot(r.t, r.layout.Keys)
	if len(before) == 0 {
		r.t.Fatalf("no key files in %s", r.layout.Keys)
	}
	st, err := secret.New(r.key)
	if err != nil {
		r.t.Fatal(err)
	}
	srv, err := st.LoadOrCreate(r.layout.Keys)
	if err != nil {
		r.t.Fatalf("load server keys: %v", err)
	}
	if after := snapshot(r.t, r.layout.Keys); !equalSnap(before, after) {
		r.t.Fatalf("loading the keys changed the key directory")
	}
	return srv.ID()
}

// startFakeDaemon listens on the layout's control endpoint and answers "status", as the
// daemon does once the service has started.
func (r *rig) startFakeDaemon() error {
	if err := os.MkdirAll(r.layout.Run, 0o700); err != nil {
		return err
	}
	ln, err := ctl.Listen(r.layout)
	if err != nil {
		return err
	}
	srv := ctl.NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := srv.Handle("status", func(context.Context, json.RawMessage) (any, error) {
		return map[string]bool{"running": true}, nil
	}); err != nil {
		return err
	}
	srv.Start(ln)
	r.t.Cleanup(func() { srv.Close() })
	return nil
}

// entry is one file or directory of a snapshot.
type entry struct {
	mode  fs.FileMode
	mtime int64
	data  string
}

// snapshot lists everything under dir (nothing when dir is missing) with mode, mtime and
// content, keyed by slash-separated relative path.
func snapshot(t *testing.T, dir string) map[string]entry {
	t.Helper()
	out := map[string]entry{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		e := entry{mode: info.Mode(), mtime: info.ModTime().UnixNano()}
		if info.Mode().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			e.data = string(b)
		}
		rel, _ := filepath.Rel(dir, p)
		out[filepath.ToSlash(rel)] = e
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("snapshot %s: %v", dir, err)
	}
	return out
}

func equalSnap(a, b map[string]entry) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || v != w {
			return false
		}
	}
	return true
}

func names(m map[string]entry) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// makeAdopted writes a fake adopted project folder (a project file and a source file) under
// parent and returns its path.
func makeAdopted(t *testing.T, parent string) string {
	t.Helper()
	dir := filepath.Join(parent, "adopted-app")
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		brand.ProjectFile:             `{"shell":"sh"}`,
		filepath.Join("src", "a.txt"): "adopted content",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func mustContain(t *testing.T, what, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("%s = %q, want it to contain %q", what, got, w)
		}
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return fmt.Sprint(err)
}
