package install_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/install"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/store"
)

func TestF05_A1_binDirIsPerUserBin(t *testing.T) {
	home := "/home/dev"
	for _, goos := range []string{"linux", "darwin"} {
		if got, want := install.BinDir(goos, func(string) string { return "" }, home), home+"/.local/bin"; got != want {
			t.Errorf("BinDir(%s) = %q, want %q", goos, got, want)
		}
	}
	local := `C:\Users\dev\AppData\Local`
	got := install.BinDir("windows", func(k string) string {
		if k == "LOCALAPPDATA" {
			return local
		}
		return ""
	}, `C:\Users\dev`)
	if !strings.HasPrefix(got, local) {
		t.Errorf("BinDir(windows) = %q, want a directory under LOCALAPPDATA %q", got, local)
	}
}

func TestF05_A1_installAgainstFakeServiceManagerThenCtlStatusRunning(t *testing.T) {
	r := newRig(t)
	r.env.Probe = nil // the default probe asks the control socket the fake daemon opens on Start
	r.svc.onStart = r.startFakeDaemon

	r.mustInstall(install.Options{})

	st, err := r.svc.Status(r.serviceName())
	if err != nil || !st.Installed || !st.Running {
		t.Fatalf("service status = %+v, %v; want installed and running", st, err)
	}
	var ops []string
	for _, c := range r.svc.Calls() {
		ops = append(ops, c.Op)
	}
	if i, j := slices.Index(ops, "install"), slices.Index(ops, "start"); i < 0 || j < i {
		t.Errorf("service calls %v: want install, then start", ops)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ctl.Call(ctx, r.layout.Ctl, "status", nil, nil); err != nil {
		t.Errorf("ctl status after install: %v, want the daemon to answer", err)
	}
	mustContain(t, "install output", r.out.String(), brand.CLIBinary+" pair")
}

func TestF05_A1_installCreatesKeysConfigDirsAndRegistersService(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		r := newRig(t)
		r.mustInstall(install.Options{})

		for _, d := range []string{r.layout.Data, r.layout.Keys, r.layout.Run, r.layout.Logs} {
			if !exists(d) {
				t.Errorf("directory %s was not created", d)
			}
		}
		_ = r.serverID() // key files exist and load under the master key without being created
		cfg, err := config.Load(r.layout.Config)
		if err != nil {
			t.Fatalf("config.json: %v", err)
		}
		if want := config.Default(r.home); cfg != want {
			t.Errorf("config.json = %+v, want the defaults %+v", cfg, want)
		}
		if got := readFile(t, r.cliPath); got != "cli-v1" {
			t.Errorf("installed CLI holds %q, want a copy of the source", got)
		}
		if got := readFile(t, r.daemonPath); got != "daemon-v1" {
			t.Errorf("installed daemon holds %q, want a copy of the source", got)
		}
		for _, name := range []string{brand.CLIBinary, brand.DaemonBinary} {
			if !exists(filepath.Join(r.src, exeName(name))) {
				t.Errorf("source %s was removed; install copies, the installer deletes its own temp directory", name)
			}
		}
		spec, ok := r.svc.Spec(r.serviceName())
		if !ok {
			t.Fatalf("service %q was not registered", r.serviceName())
		}
		if spec.Program != r.daemonPath {
			t.Errorf("service program = %q, want the installed daemon %q", spec.Program, r.daemonPath)
		}
		if slices.Contains(spec.Args, "--force-root") || r.setenvs[brand.EnvPrefix+"FORCE_ROOT"] != "" {
			t.Errorf("a normal install must not force root: args %v, env %v", spec.Args, r.setenvs)
		}
	})

	t.Run("flags", func(t *testing.T) {
		r := newRig(t)
		ws := filepath.Join(r.home, "my-workspaces")
		r.mustInstall(install.Options{WorkspaceRoot: ws, Relay: "wss://relay.flag.invalid"})

		cfg, err := config.Load(r.layout.Config)
		if err != nil {
			t.Fatalf("config.json: %v", err)
		}
		want := config.Default(r.home)
		want.WorkspaceRoot = ws
		want.SetRelays("wss://relay.flag.invalid")
		if cfg != want {
			t.Errorf("config.json = %+v, want %+v", cfg, want)
		}
	})
}

// --relay replaces the whole list, so no default relay stays beside the one given.
func TestF05_A1_installRelayFlagLeavesExactlyOneRelay(t *testing.T) {
	const flagRelay = "wss://relay.flag.invalid"
	wantOnly := func(t *testing.T, r *rig) {
		t.Helper()
		cfg, err := config.Load(r.layout.Config)
		if err != nil {
			t.Fatalf("config.json: %v", err)
		}
		if got, want := cfg.Relays(), []string{flagRelay}; !slices.Equal(got, want) {
			t.Errorf("relays = %q, want only %q", got, want)
		}
		if body := readFile(t, r.layout.Config); strings.Contains(body, brand.DefaultRelayURL) || strings.Contains(body, brand.SecondRelayURL) {
			t.Errorf("config.json still names a default relay:\n%s", body)
		}
	}

	t.Run("first install", func(t *testing.T) {
		r := newRig(t)
		r.mustInstall(install.Options{Relay: flagRelay})
		wantOnly(t, r)
	})

	t.Run("later install over the defaults", func(t *testing.T) {
		r := newRig(t)
		r.mustInstall(install.Options{})
		r.mustInstall(install.Options{Relay: flagRelay})
		wantOnly(t, r)
	})

	t.Run("later install over a list, then one without the flag", func(t *testing.T) {
		r := newRig(t)
		r.mustInstall(install.Options{})
		cfg, err := config.Load(r.layout.Config)
		if err != nil {
			t.Fatalf("config.json: %v", err)
		}
		cfg.SetRelays("wss://one.example.invalid", "wss://two.example.invalid", "wss://three.example.invalid")
		if err := config.Save(r.layout.Config, cfg); err != nil {
			t.Fatal(err)
		}
		r.mustInstall(install.Options{Relay: flagRelay})
		wantOnly(t, r)
		r.mustInstall(install.Options{})
		wantOnly(t, r)
	})
}

func TestF05_A1_installRefusesRootUnlessForced(t *testing.T) {
	t.Run("root", func(t *testing.T) {
		r := newRig(t)
		r.env.Geteuid = func() int { return 0 }
		err := r.run(install.Options{})
		if !errors.Is(err, platform.ErrRunAsRoot) {
			t.Fatalf("install as root = %v, want platform.ErrRunAsRoot", err)
		}
		if calls := r.svc.Calls(); len(calls) != 0 {
			t.Errorf("service calls after a refusal: %v, want none", calls)
		}
		if left := names(snapshot(t, r.home)); len(left) != 0 {
			t.Errorf("a refused install left files behind: %v", left)
		}
	})

	t.Run("elevated administrator", func(t *testing.T) {
		platform.RegisterElevationCheck(func() (bool, error) { return true, nil })
		t.Cleanup(func() { platform.RegisterElevationCheck(nil) })
		r := newRig(t)
		err := r.run(install.Options{}) // euid 1000, but the token is elevated
		if !errors.Is(err, platform.ErrRunAsRoot) {
			t.Fatalf("install while elevated = %v, want platform.ErrRunAsRoot", err)
		}
		if calls := r.svc.Calls(); len(calls) != 0 {
			t.Errorf("service calls after a refusal: %v, want none", calls)
		}
	})

	t.Run("forced", func(t *testing.T) {
		r := newRig(t)
		r.env.Geteuid = func() int { return 0 }
		if err := r.run(install.Options{ForceRoot: true}); err != nil {
			t.Fatalf("install --force-root as root: %v", err)
		}
		if r.setenvs[brand.EnvPrefix+"FORCE_ROOT"] == "" {
			t.Errorf("--force-root must set %sFORCE_ROOT for the platform managers; set: %v", brand.EnvPrefix, r.setenvs)
		}
		spec, ok := r.svc.Spec(r.serviceName())
		if !ok || !slices.Contains(spec.Args, "--force-root") {
			t.Errorf("a forced install registers the daemon with --force-root (it refuses root otherwise); spec %+v, registered %v", spec, ok)
		}
	})
}

func TestF05_A1_installWaitsForControlSocketAndPrintsPairingStep(t *testing.T) {
	r := newRig(t)
	n := 0
	r.env.Probe = func(_ context.Context, endpoint string) error {
		r.events.add("probe " + endpoint)
		if n++; n < 4 {
			return ctl.ErrNotRunning
		}
		return nil
	}
	r.mustInstall(install.Options{})

	ev := r.events.list()
	start := slices.Index(ev, "service.start")
	first := slices.IndexFunc(ev, func(s string) bool { return strings.HasPrefix(s, "probe ") })
	if start < 0 || first < start {
		t.Errorf("events %v: want the service started before the first probe", ev)
	}
	if n < 4 {
		t.Errorf("probed %d times, want install to keep probing until the endpoint answers", n)
	}
	for _, e := range ev {
		if strings.HasPrefix(e, "probe ") && e != "probe "+r.layout.Ctl {
			t.Errorf("probe on %q, want the control endpoint %q", strings.TrimPrefix(e, "probe "), r.layout.Ctl)
		}
	}
	mustContain(t, "install output", r.out.String(), brand.CLIBinary+" pair")
}

func TestF05_A1_installFailsWhenControlEndpointNeverAnswers(t *testing.T) {
	r := newRig(t)
	r.env.Probe = func(_ context.Context, endpoint string) error {
		r.events.add("probe " + endpoint)
		return ctl.ErrNotRunning
	}
	r.env.Timeout, r.env.Interval = 100*time.Millisecond, 5*time.Millisecond

	began := time.Now()
	err := r.run(install.Options{})
	if err == nil || errText(err) == "" {
		t.Fatal("install returned no error although the daemon never answered")
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("install waited %v, want it bounded by Env.Timeout", took)
	}
	if strings.Contains(r.out.String(), brand.CLIBinary+" pair") {
		t.Errorf("the pairing next step was printed although the daemon is not answering:\n%s", r.out.String())
	}
	ev := r.events.list()
	if !slices.Contains(ev, "service.start") || !slices.Contains(ev, "probe "+r.layout.Ctl) {
		t.Errorf("events %v: want the service started and the control endpoint probed before giving up", ev)
	}
}

func TestF05_edge_reinstallKeepsKeysServerIdAndPairedDevices(t *testing.T) {
	r := newRig(t)
	r.mustInstall(install.Options{})
	id := r.serverID()
	keys := snapshot(t, r.layout.Keys)

	// A paired device, as the daemon would have stored it.
	db, err := store.Open(r.layout.DB)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	pub := make([]byte, 32)
	pub[0] = 1
	if _, err := db.Exec(`INSERT INTO members(id, display_name, role, created_at) VALUES ('m1', 'Owner', 'owner', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO devices(id, member_id, name, platform, noise_pubkey, sign_pubkey, proof_pubkey, created_at)
		VALUES ('d1', 'm1', 'phone', 'ios', ?, x'00', x'00', 1)`, pub); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	r.writeSource("cli-v2", "daemon-v2") // the one-liner run again with a newer release
	r.mustInstall(install.Options{})

	if got := r.serverID(); got != id {
		t.Errorf("server_id after reinstall = %q, want %q", got, id)
	}
	if after := snapshot(t, r.layout.Keys); !equalSnap(keys, after) {
		t.Errorf("key files changed by a reinstall: before %v, after %v", names(keys), names(after))
	}
	db, err = store.Open(r.layout.DB)
	if err != nil {
		t.Fatalf("reopen database: %v", err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM devices WHERE id = 'd1' AND revoked_at IS NULL`).Scan(&n); err != nil || n != 1 {
		t.Errorf("paired device after reinstall: count %d, %v; want it kept", n, err)
	}
	if got := readFile(t, r.daemonPath); got != "daemon-v2" {
		t.Errorf("daemon after reinstall holds %q, want the new copy", got)
	}
	if got := readFile(t, r.cliPath); got != "cli-v2" {
		t.Errorf("CLI after reinstall holds %q, want the new copy", got)
	}
	st, _ := r.svc.Status(r.serviceName())
	if !st.Installed || !st.Running {
		t.Errorf("service after reinstall = %+v, want installed and running", st)
	}
}

func TestF05_edge_failedInstallStepLeavesPreviousBinariesIntact(t *testing.T) {
	r := newRig(t)
	r.mustInstall(install.Options{})
	before := snapshot(t, r.binDir)
	if len(before) < 2 {
		t.Fatalf("first install left %v in %s, want both binaries", names(before), r.binDir)
	}

	// The new release is incomplete: the daemon is missing beside the CLI.
	r.writeSource("cli-v2", "daemon-v2")
	if err := removeSource(r, brand.DaemonBinary); err != nil {
		t.Fatal(err)
	}
	if err := r.run(install.Options{}); err == nil {
		t.Fatal("install succeeded although the daemon binary is missing")
	}
	if after := snapshot(t, r.binDir); !equalSnap(before, after) {
		t.Errorf("a failed install changed the binary directory: before %v, after %v (no half-written binaries, no temp files)", names(before), names(after))
	}
}

func TestF05_edge_installFailsClearlyWhenMasterKeyUnavailable(t *testing.T) {
	r := newRig(t)
	locked := errors.New("keychain is locked")
	r.key.err = locked

	err := r.run(install.Options{})
	if !errors.Is(err, locked) {
		t.Fatalf("install = %v, want the master key error carried through", err)
	}
	for _, c := range r.svc.Calls() {
		if c.Op == "install" || c.Op == "start" {
			t.Errorf("service %s was called although no key could be made", c.Op)
		}
	}
	if keys := snapshot(t, r.layout.Keys); len(keys) != 0 {
		t.Errorf("key files written without a master key: %v", names(keys))
	}
}

func TestF05_edge_installOutputAndErrorsCarryNoSecret(t *testing.T) {
	r := newRig(t)
	r.mustInstall(install.Options{})
	r.secrets.AssertAbsent(t, "install output", r.out.Bytes())
	r.secrets.AssertAbsent(t, "config.json", []byte(readFile(t, r.layout.Config)))
	spec, _ := r.svc.Spec(r.serviceName())
	r.secrets.AssertAbsent(t, "service program and arguments", []byte(spec.Program+" "+strings.Join(spec.Args, " ")))

	// A failing run must not print the key either.
	r2 := newRig(t)
	r2.env.Probe = func(context.Context, string) error { return ctl.ErrNotRunning }
	r2.env.Timeout, r2.env.Interval = 50*time.Millisecond, 5*time.Millisecond
	err := r2.run(install.Options{})
	r2.secrets.AssertAbsent(t, "install error", []byte(errText(err)))
	r2.secrets.AssertAbsent(t, "install output on failure", r2.out.Bytes())
}
