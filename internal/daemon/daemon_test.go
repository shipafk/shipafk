package daemon_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/platform"
	_ "github.com/shipafk/shipafk/internal/platform/all" // the providers cmd/daemon registers
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/version"
)

const (
	wait = 10 * time.Second
	root = "../.."
)

func layoutIn(dir string) platform.Layout {
	logs := filepath.Join(dir, "logs")
	return platform.Layout{
		Data: dir, DB: filepath.Join(dir, brand.DatabaseFile), Run: filepath.Join(dir, "run"),
		Logs: logs, Log: filepath.Join(logs, brand.LogFile),
	}
}

type rec struct {
	mu sync.Mutex
	ev []string
}

func (r *rec) add(s string) { r.mu.Lock(); r.ev = append(r.ev, s); r.mu.Unlock() }
func (r *rec) get() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.ev)
}

// mod records init and stop; its Init fails with initErr and its stop returns stopErr.
func mod(r *rec, name string, order int, initErr, stopErr error) daemon.Module {
	return daemon.Module{Name: name, Order: order, Init: func(d *daemon.Deps) error {
		r.add("init:" + name)
		if initErr != nil {
			return initErr
		}
		d.OnStop(func() error { r.add("stop:" + name); return stopErr })
		return nil
	}}
}

// startDaemon runs mods plus a last module that signals readiness, and returns a function
// that cancels the context and returns what Run returned.
func startDaemon(t *testing.T, opts daemon.Options, mods []daemon.Module) func() error {
	t.Helper()
	ready := make(chan struct{})
	all := append(slices.Clone(mods), daemon.Module{Name: "zz-ready", Order: 1 << 30,
		Init: func(*daemon.Deps) error { close(ready); return nil }})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- daemon.Run(ctx, opts, all) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("Run returned before every module started: %v", err)
	case <-time.After(wait):
		t.Fatal("daemon did not start every module in time")
	}
	return func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(wait):
			t.Fatal("Run did not return after the context ended")
			return nil
		}
	}
}

func TestF05_B_daemonRefusesRootOrAdministratorUnlessForced(t *testing.T) {
	cases := []struct {
		name    string
		euid    int
		force   bool
		refused bool
	}{
		{"root without force is refused", 0, false, true},
		{"root with force runs", 0, true, false},
		{"normal user runs", 1000, false, false},
		{"windows euid -1 is not refused here", -1, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var r rec
			l := layoutIn(t.TempDir())
			opts := daemon.Options{Layout: l, ForceRoot: c.force, Geteuid: func() int { return c.euid }}
			mods := []daemon.Module{mod(&r, "a", 10, nil, nil)}
			if c.refused {
				err := daemon.Run(context.Background(), opts, mods)
				if !errors.Is(err, platform.ErrRunAsRoot) {
					t.Fatalf("Run as root = %v, want platform.ErrRunAsRoot", err)
				}
				if !strings.Contains(err.Error(), "force-root") {
					t.Errorf("refusal %q does not name the --force-root flag", err)
				}
				if ev := r.get(); len(ev) != 0 {
					t.Errorf("a module started although the daemon refused: %v", ev)
				}
				if _, err := os.Stat(l.Logs); !os.IsNotExist(err) {
					t.Errorf("refused daemon touched the log directory (stat err %v)", err)
				}
				return
			}
			if err := startDaemon(t, opts, mods)(); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if got, want := r.get(), []string{"init:a", "stop:a"}; !slices.Equal(got, want) {
				t.Errorf("events = %v, want %v", got, want)
			}
		})
	}
}

// An elevated process (the Windows Administrator case, euid is -1 there) is refused like
// root, with nothing started and the log directory untouched, unless forced.
func TestF05_B_daemonRefusesAnElevatedProcessUnlessForced(t *testing.T) {
	t.Cleanup(func() { platform.RegisterElevationCheck(nil) })
	platform.RegisterElevationCheck(func() (bool, error) { return true, nil })
	var r rec
	l := layoutIn(t.TempDir())
	opts := daemon.Options{Layout: l, Geteuid: func() int { return -1 }}
	mods := []daemon.Module{mod(&r, "a", 10, nil, nil)}
	err := daemon.Run(context.Background(), opts, mods)
	if !errors.Is(err, platform.ErrRunAsRoot) || !strings.Contains(err.Error(), "force-root") {
		t.Fatalf("Run elevated = %v, want platform.ErrRunAsRoot naming --force-root", err)
	}
	if ev := r.get(); len(ev) != 0 {
		t.Errorf("a module started although the daemon refused: %v", ev)
	}
	if _, err := os.Stat(l.Logs); !os.IsNotExist(err) {
		t.Errorf("refused daemon touched the log directory (stat err %v)", err)
	}
	opts.ForceRoot = true
	if err := startDaemon(t, opts, mods)(); err != nil {
		t.Fatalf("Run with force: %v", err)
	}
}

func TestF05_B_daemonFlagsAndVersion(t *testing.T) {
	opts, err := daemon.ParseFlags([]string{"--force-root"})
	if err != nil || !opts.ForceRoot {
		t.Errorf("ParseFlags(--force-root) = %+v, %v; want ForceRoot true", opts, err)
	}
	opts, err = daemon.ParseFlags(nil)
	if err != nil || opts.ForceRoot {
		t.Errorf("ParseFlags() = %+v, %v; want ForceRoot false", opts, err)
	}
	if _, err = daemon.ParseFlags([]string{"--no-such-flag"}); err == nil {
		t.Error("ParseFlags accepted an unknown flag")
	}
	if _, err = daemon.ParseFlags([]string{"--force-root", "hook", "agent", "session"}); err == nil || !strings.Contains(err.Error(), `"hook"`) {
		t.Errorf("ParseFlags with a command = %v, want an error that names it", err)
	}
	var out, errOut bytes.Buffer
	if code := daemon.Main([]string{"--version"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), version.Version) || version.Version == "" {
		t.Errorf("Main(--version) = %d, stdout %q, stderr %q; want 0 and %q", code, out.String(), errOut.String(), version.Version)
	}
	out.Reset()
	errOut.Reset()
	if code := daemon.Main([]string{"--no-such-flag"}, &out, &errOut); code == 0 || !strings.Contains(errOut.String(), "no-such-flag") {
		t.Errorf("Main(unknown flag) = %d, stderr %q; want non-zero naming the flag", code, errOut.String())
	}
}

func TestF05_B_moduleOrderDeterministic(t *testing.T) {
	noop := func(*daemon.Deps) error { return nil }
	mods := []daemon.Module{
		{Name: "net", Order: 30, Init: noop}, {Name: "store", Order: 10, Init: noop},
		{Name: "audit", Order: 20, Init: noop}, {Name: "bus", Order: 20, Init: noop},
		{Name: "log", Order: 10, Init: noop},
	}
	want := []string{"log", "store", "audit", "bus", "net"} // by Order, ties by Name
	names := func(ms []daemon.Module) []string {
		var n []string
		for _, m := range ms {
			n = append(n, m.Name)
		}
		return n
	}
	var perm func(k int, a []daemon.Module)
	count := 0
	perm = func(k int, a []daemon.Module) {
		if k == len(a) {
			count++
			got, err := daemon.Sorted(slices.Clone(a))
			if err != nil || !slices.Equal(names(got), want) {
				t.Fatalf("Sorted(%v) = %v, %v; want %v", names(a), names(got), err, want)
			}
			return
		}
		for i := k; i < len(a); i++ {
			a[k], a[i] = a[i], a[k]
			perm(k+1, a)
			a[k], a[i] = a[i], a[k]
		}
	}
	perm(0, slices.Clone(mods))
	if count != 120 {
		t.Fatalf("checked %d permutations, want 120", count)
	}

	// Run starts in that order whatever order the caller lists, and stops in reverse.
	var r rec
	var in []daemon.Module
	for _, m := range mods {
		in = append(in, mod(&r, m.Name, m.Order, nil, nil))
	}
	if err := startDaemon(t, daemon.Options{Layout: layoutIn(t.TempDir()), Geteuid: func() int { return 1000 }}, in)(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	var wantEv []string
	for _, n := range want {
		wantEv = append(wantEv, "init:"+n)
	}
	for i := len(want) - 1; i >= 0; i-- {
		wantEv = append(wantEv, "stop:"+want[i])
	}
	if got := r.get(); !slices.Equal(got, wantEv) {
		t.Errorf("events = %v, want %v", got, wantEv)
	}

	for name, bad := range map[string][]daemon.Module{
		"duplicate name": {{Name: "x", Order: 1, Init: noop}, {Name: "x", Order: 2, Init: noop}},
		"empty name":     {{Name: "", Order: 1, Init: noop}},
		"nil Init":       {{Name: "y", Order: 1}},
	} {
		if _, err := daemon.Sorted(bad); err == nil {
			t.Errorf("Sorted accepted %s", name)
		}
	}
}

func TestF05_B_registerAddsOnceAndRejectsInvalid(t *testing.T) {
	func() {
		defer func() {
			if recover() == nil {
				t.Error("Register accepted a module without name and Init")
			}
		}()
		daemon.Register(daemon.Module{})
	}()
	name := "reg-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	m := daemon.Module{Name: name, Order: 5, Init: func(*daemon.Deps) error { return nil }}
	daemon.Register(m)
	n := 0
	for _, g := range daemon.Registered() {
		if g.Name == name {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("Registered lists %q %d times, want 1", name, n)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("Register accepted a duplicate module name")
			}
		}()
		daemon.Register(m)
	}()
}

type notifier interface{ Notify(string) string }
type sameShape interface{ Notify(string) string }
type fakeNotifier struct{ id string }

func (f fakeNotifier) Notify(s string) string { return f.id + s }

func TestF05_B_serviceRegistryProvideLookupByType(t *testing.T) {
	d := daemon.NewDeps()
	if v, ok := daemon.Lookup[notifier](d); ok || v != nil {
		t.Fatalf("Lookup before Provide = %v, %v; want zero and false", v, ok)
	}
	if err := daemon.Provide[notifier](d, fakeNotifier{"one"}); err != nil {
		t.Fatalf("Provide: %v", err)
	}
	got, ok := daemon.Lookup[notifier](d)
	if !ok || got.Notify("!") != "one!" {
		t.Fatalf("Lookup = %v, %v; want the provided value", got, ok)
	}
	// Keyed by the exact static type: a different interface with the same method set, and
	// the concrete type, are different keys.
	if v, ok := daemon.Lookup[sameShape](d); ok || v != nil {
		t.Errorf("Lookup of another interface type found %v", v)
	}
	if v, ok := daemon.Lookup[fakeNotifier](d); ok {
		t.Errorf("Lookup of the concrete type found %v", v)
	}
	// A second Provide of the same type fails and keeps the first value.
	if err := daemon.Provide[notifier](d, fakeNotifier{"two"}); err == nil {
		t.Error("Provide of an already provided type succeeded")
	}
	if got, _ := daemon.Lookup[notifier](d); got.Notify("!") != "one!" {
		t.Errorf("second Provide replaced the first value: %v", got)
	}
	// Plain types key too, and two Deps are independent.
	if err := daemon.Provide(d, 42); err != nil {
		t.Fatalf("Provide(int): %v", err)
	}
	if n, ok := daemon.Lookup[int](d); !ok || n != 42 {
		t.Errorf("Lookup[int] = %v, %v", n, ok)
	}
	if _, ok := daemon.Lookup[notifier](daemon.NewDeps()); ok {
		t.Error("a fresh Deps sees another Deps' services")
	}
	// Modules share services through the registry in start order, without importing each other.
	var seen string
	mods := []daemon.Module{
		{Name: "a", Order: 1, Init: func(d *daemon.Deps) error { return daemon.Provide[notifier](d, fakeNotifier{"mod"}) }},
		{Name: "b", Order: 2, Init: func(d *daemon.Deps) error {
			n, ok := daemon.Lookup[notifier](d)
			if !ok {
				return errors.New("service of the earlier module missing")
			}
			seen = n.Notify("?")
			return nil
		}},
	}
	if err := startDaemon(t, daemon.Options{Layout: layoutIn(t.TempDir()), Geteuid: func() int { return 1000 }}, mods)(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if seen != "mod?" {
		t.Errorf("module b saw %q, want %q", seen, "mod?")
	}
	// Concurrent use is safe (-race).
	d2 := daemon.NewDeps()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = daemon.Provide[notifier](d2, fakeNotifier{"c"})
			_, _ = daemon.Lookup[notifier](d2)
		}()
	}
	wg.Wait()
}

func TestF05_B_runWiresDepsLogAndLayout(t *testing.T) {
	l := layoutIn(filepath.Join(t.TempDir(), "fresh")) // neither Data nor Logs exist yet
	var gotLayout platform.Layout
	m := daemon.Module{Name: "logger", Order: 1, Init: func(d *daemon.Deps) error {
		gotLayout = d.Layout
		d.Log.Info("module-ran", "answer", 42)
		return nil
	}}
	if err := startDaemon(t, daemon.Options{Layout: l, Geteuid: func() int { return 1000 }}, []daemon.Module{m})(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if gotLayout != l {
		t.Errorf("module saw Layout %+v, want %+v", gotLayout, l)
	}
	f, err := os.Open(l.Log)
	if err != nil {
		t.Fatalf("log file not created at Layout.Log: %v", err)
	}
	defer f.Close()
	found := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var line map[string]any
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			t.Fatalf("log line is not JSON: %v: %q", err, sc.Text())
		}
		if line["msg"] == "module-ran" {
			found = line["answer"] == float64(42) && line["level"] == "INFO" && line["time"] != nil
		}
	}
	if !found {
		t.Error("the module's record is missing from the log file or lacks time, level, msg or attributes")
	}
}

func TestF05_B_logFileJSONRotation10MiBx5(t *testing.T) {
	if daemon.LogMaxBytes != 10<<20 || daemon.LogBackups != 5 {
		t.Fatalf("LogMaxBytes, LogBackups = %d, %d; want 10 MiB and 5", daemon.LogMaxBytes, daemon.LogBackups)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, brand.LogFile)
	log, closer, err := daemon.OpenLog(path)
	if err != nil {
		t.Fatalf("OpenLog: %v", err)
	}
	const rec = 16 << 10
	pad := strings.Repeat("x", rec)
	n := 7*daemon.LogMaxBytes/rec + 100 // more than the 6 files can hold
	for i := 0; i < n; i++ {
		log.Info("rec", "seq", i, "pad", pad)
	}
	if err := closer.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), brand.LogFile) {
			files = append(files, e.Name())
			info, err := e.Info()
			if err != nil {
				t.Fatal(err)
			}
			if info.Size() > daemon.LogMaxBytes {
				t.Errorf("%s is %d bytes, over the %d limit", e.Name(), info.Size(), daemon.LogMaxBytes)
			}
		}
	}
	if len(files) != 1+daemon.LogBackups {
		t.Fatalf("log files = %v, want the active file and %d rotated ones", files, daemon.LogBackups)
	}
	var seqs []int
	for _, name := range files {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		br := bufio.NewReaderSize(f, 1<<20)
		for {
			line, err := br.ReadBytes('\n')
			if len(line) > 0 {
				var m struct {
					Msg   string `json:"msg"`
					Level string `json:"level"`
					Time  string `json:"time"`
					Seq   int    `json:"seq"`
				}
				if jerr := json.Unmarshal(line, &m); jerr != nil || m.Msg != "rec" || m.Level != "INFO" || m.Time == "" {
					t.Fatalf("%s holds a line that is not a whole JSON record: %v", name, jerr)
				}
				seqs = append(seqs, m.Seq)
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		f.Close()
	}
	slices.Sort(seqs)
	if seqs[len(seqs)-1] != n-1 {
		t.Errorf("newest record is %d, want %d", seqs[len(seqs)-1], n-1)
	}
	if seqs[0] == 0 {
		t.Error("the oldest record survived: nothing was dropped after 5 rotations")
	}
	for i := 1; i < len(seqs); i++ {
		if seqs[i] != seqs[i-1]+1 {
			t.Fatalf("records %d and %d are not adjacent: rotation lost or duplicated records", seqs[i-1], seqs[i])
		}
	}
}

func TestF05_B_shutdownClosesConnectionsAndDatabase(t *testing.T) {
	l := layoutIn(t.TempDir())
	var r rec
	var db interface{ Ping() error }
	server, client := net.Pipe()
	mods := []daemon.Module{
		{Name: "store", Order: 10, Init: func(d *daemon.Deps) error {
			sdb, err := store.Open(l.DB)
			if err != nil {
				return err
			}
			db = sdb
			d.OnStop(func() error { r.add("db"); return sdb.Close() })
			return nil
		}},
		{Name: "conns", Order: 20, Init: func(d *daemon.Deps) error {
			d.OnStop(func() error { r.add("conns"); return server.Close() })
			return nil
		}},
	}
	stop := startDaemon(t, daemon.Options{Layout: l, Geteuid: func() int { return 1000 }}, mods)
	if err := db.Ping(); err != nil {
		t.Fatalf("database not usable while the daemon runs: %v", err)
	}
	if err := stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got, want := r.get(), []string{"conns", "db"}; !slices.Equal(got, want) {
		t.Errorf("shutdown order = %v, want %v (connections before the database)", got, want)
	}
	if err := db.Ping(); err == nil {
		t.Error("database is still open after Run returned")
	}
	_ = client.SetReadDeadline(time.Now().Add(wait))
	if _, err := client.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("peer read after shutdown = %v, want io.EOF (connection closed)", err)
	}
}

func TestF05_B_failingModuleStopsDaemonCleanly(t *testing.T) {
	boom := errors.New("boom")
	var r rec
	opts := daemon.Options{Layout: layoutIn(t.TempDir()), Geteuid: func() int { return 1000 }}
	mods := []daemon.Module{
		mod(&r, "first", 10, nil, nil), mod(&r, "broken", 20, boom, nil), mod(&r, "never", 30, nil, nil),
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	err := daemon.Run(ctx, opts, mods) // must return without the context ending
	if !errors.Is(err, boom) || !strings.Contains(err.Error(), "broken") {
		t.Fatalf("Run = %v, want an error wrapping the cause and naming module broken", err)
	}
	if got, want := r.get(), []string{"init:first", "init:broken", "stop:first"}; !slices.Equal(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}

	// A failing stop never keeps the later (earlier-started) modules from stopping.
	e1, e2 := errors.New("stop one"), errors.New("stop three")
	r = rec{}
	mods = []daemon.Module{mod(&r, "m1", 10, nil, e1), mod(&r, "m2", 20, nil, nil), mod(&r, "m3", 30, nil, e2)}
	err = startDaemon(t, opts, mods)()
	if !errors.Is(err, e1) || !errors.Is(err, e2) {
		t.Errorf("Run = %v, want both stop errors", err)
	}
	if got, want := r.get(), []string{"init:m1", "init:m2", "init:m3", "stop:m3", "stop:m2", "stop:m1"}; !slices.Equal(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
}

// mainHook is what the module of registerMainHook does in the current test; nil, as in
// every other test, does nothing.
var mainHook atomic.Pointer[func(*daemon.Deps)]

// registerMainHook adds, once per test process, a last module to the registered ones, which
// is how a test reaches the Deps of a daemon that Main runs.
var registerMainHook = sync.OnceFunc(func() {
	daemon.Register(daemon.Module{Name: "zz-main-hook", Order: 1 << 28, Init: func(d *daemon.Deps) error {
		if f := mainHook.Load(); f != nil {
			(*f)(d)
		}
		return nil
	}})
})

// runMain runs Main with every registered module in a temporary home and returns its code.
// started gets the Deps once every module is up.
func runMain(t *testing.T, started func(*daemon.Deps)) int {
	t.Helper()
	useMasterKey(t, newMasterKey(t))
	root := "/tmp" // macOS holds only 103 bytes of socket path
	if runtime.GOOS == "windows" {
		root = ""
	}
	home, err := os.MkdirTemp(root, "main")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData"))
	t.Setenv("USERNAME", fmt.Sprintf("main%d-%d", os.Getpid(), time.Now().UnixNano()%1_000_000))
	cfg := config.Default(home)
	cfg.SetRelays("wss://relay.test.invalid")
	if err := config.Save(platform.Paths(runtime.GOOS, os.Getenv, home).Config, cfg); err != nil {
		t.Fatal(err)
	}

	registerMainHook()
	ready := make(chan *daemon.Deps, 1)
	hook := func(d *daemon.Deps) { ready <- d }
	mainHook.Store(&hook)
	t.Cleanup(func() { mainHook.Store(nil) })

	var out, errOut bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- daemon.Main([]string{"--force-root"}, &out, &errOut) }()
	select {
	case d := <-ready:
		started(d)
	case code := <-done:
		t.Fatalf("Main returned %d before every module started: %s", code, errOut.String())
	case <-time.After(wait):
		t.Fatal("Main did not start every module in time")
	}
	select {
	case code := <-done:
		return code
	case <-time.After(wait):
		t.Fatal("Main did not return")
		return -1
	}
}

func TestF32_mainReturnsTheExitCode(t *testing.T) {
	var r rec
	code := runMain(t, func(d *daemon.Deps) {
		d.OnStop(func() error { r.add("stop"); return nil })
		d.Exit(91)
		d.Exit(12)
	})
	if code != 91 {
		t.Errorf("Main = %d, want 91", code)
	}
	if got := r.get(); !slices.Equal(got, []string{"stop"}) {
		t.Errorf("stop function ran %v, want once", got)
	}
}

func TestF32_mainReturnsZeroAfterASignal(t *testing.T) {
	code := runMain(t, func(d *daemon.Deps) {
		self, err := os.FindProcess(os.Getpid())
		if err == nil {
			err = self.Signal(os.Interrupt)
		}
		if err == nil {
			return
		}
		if runtime.GOOS != "windows" {
			t.Fatalf("signalling this process: %v", err)
		}
		// Windows cannot send a process an interrupt, so only the code 0 is checked there.
		d.Exit(0)
	})
	if code != 0 {
		t.Errorf("Main after a signal = %d, want 0", code)
	}
}

func readAll(t *testing.T, paths ...string) string {
	t.Helper()
	var b strings.Builder
	for _, p := range paths {
		d, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		b.Write(d)
	}
	return b.String()
}

func goModulePath(t *testing.T) string {
	t.Helper()
	for _, line := range strings.Split(readAll(t, filepath.Join(root, "go.mod")), "\n") {
		if m, ok := strings.CutPrefix(line, "module "); ok {
			return strings.TrimSpace(m)
		}
	}
	t.Fatal("go.mod has no module line")
	return ""
}

func nonTestGo(t *testing.T, dir string) []string {
	t.Helper()
	all, _ := filepath.Glob(filepath.Join(dir, "*.go"))
	var out []string
	for _, f := range all {
		if !strings.HasSuffix(f, "_test.go") {
			out = append(out, f)
		}
	}
	if len(out) == 0 {
		t.Fatalf("no Go source in %s", dir)
	}
	return out
}

func TestF05_B_mainsThinBlankImportPlatformAllNoBrandLiteral(t *testing.T) {
	mod := goModulePath(t)
	if _, err := os.Stat(filepath.Join(root, "cmd", ".gitkeep")); !os.IsNotExist(err) {
		t.Errorf("cmd/.gitkeep must be deleted (stat err %v)", err)
	}
	list := exec.Command("go", "list", "./cmd/...")
	list.Dir = root
	out, err := list.Output()
	if err != nil {
		t.Fatalf("go list ./cmd/...: %v", err)
	}
	for _, want := range []string{mod + "/cmd/daemon", mod + "/cmd/cli"} {
		if !slices.Contains(strings.Fields(string(out)), want) {
			t.Errorf("go list ./cmd/... does not list %s: %q", want, out)
		}
	}
	for _, c := range []struct{ dir, impl string }{{"cmd/daemon", "/internal/daemon"}, {"cmd/cli", "/internal/cli"}} {
		var blank, impl bool
		for _, f := range nonTestGo(t, filepath.Join(root, c.dir)) {
			af, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			if af.Name.Name != "main" {
				t.Errorf("%s is package %s, want main", f, af.Name.Name)
			}
			for _, im := range af.Imports {
				p, _ := strconv.Unquote(im.Path.Value)
				blank = blank || (p == mod+"/internal/platform/all" && im.Name != nil && im.Name.Name == "_")
				impl = impl || p == mod+c.impl
			}
		}
		if !blank {
			t.Errorf("%s does not blank-import internal/platform/all", c.dir)
		}
		if !impl {
			t.Errorf("%s does not call into %s", c.dir, c.impl)
		}
	}
	// No product name or slug literal in the daemon, the CLI mains or their packages.
	var files []string
	for _, d := range []string{"cmd/daemon", "cmd/cli", "internal/daemon", "internal/cli"} {
		files = append(files, nonTestGo(t, filepath.Join(root, d))...)
	}
	for _, f := range files {
		text := strings.ReplaceAll(readAll(t, f), mod, "")
		if strings.Contains(strings.ToLower(text), strings.ToLower(brand.Slug)) || strings.Contains(strings.ToLower(text), strings.ToLower(brand.Name)) {
			t.Errorf("%s holds a product name or slug literal; use the brand constants", f)
		}
	}
	// No logging library, web framework or cobra-like parser: log/slog and the stdlib only.
	for _, f := range files {
		af, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, im := range af.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			for _, bad := range []string{"spf13/", "urfave/", "uber.org/zap", "sirupsen/logrus", "rs/zerolog", "natefinch/lumberjack"} {
				if strings.Contains(p, bad) {
					t.Errorf("%s imports %s", f, p)
				}
			}
		}
	}
}
