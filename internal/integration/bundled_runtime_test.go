package integration_test

import (
	"context"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/testkit"
)

// F-24, F-26: the bundled runtimes and containers manifests. The tools are stubs.

const (
	daemonDown    = "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?\n"
	daemonVersion = "27.3.1\n"
)

func TestF24_A4_runtimeManifestsLoadAndValidate(t *testing.T) {
	for _, id := range []string{"runtimes", "containers"} {
		file := filepath.Join("..", "..", "integrations", id, integration.FileName)
		if err := integration.Validate(file); err != nil {
			t.Errorf("Validate: %v", err)
		}
		if m := s54Bundled(t, id); len(m.Auth.Methods) != 0 || len(m.Auth.Logout) != 0 {
			t.Errorf("%s: methods %+v and logout %q, want no sign-in", id, m.Auth.Methods, m.Auth.Logout)
		}
	}

	rt := s54Bundled(t, "runtimes")
	if want := []string{"mise", "--version"}; !slices.Equal(rt.Detect.Command, want) {
		t.Errorf("runtimes: detect %q, want %q", rt.Detect.Command, want)
	}

	c := s54Bundled(t, "containers")
	if want := []string{"docker", "--version"}; !slices.Equal(c.Detect.Command, want) {
		t.Errorf("containers: detect %q, want %q", c.Detect.Command, want)
	}
	if want := []string{"docker", "info", "--format", "{{.ServerVersion}}"}; !slices.Equal(c.Auth.Status.Command, want) {
		t.Errorf("containers: status %q, want %q", c.Auth.Status.Command, want)
	}
	// Installing it needs an administrator.
	if len(c.Install) != 0 {
		t.Errorf("containers: install %v, want none", c.Install)
	}
}

func TestF24_A4_runtimeActions(t *testing.T) {
	m := s54Bundled(t, "runtimes")
	if want := []string{"mise", "--version"}; !slices.Equal(m.Auth.Status.Command, want) ||
		m.Auth.Status.OKExit != 0 || m.Auth.Status.IdentityRegex != "" {
		t.Errorf("status %+v, want %q with ok_exit 0 and no identity_regex", m.Auth.Status, want)
	}
	languages := []string{"node", "python", "go", "rust", "php", "ruby", "java"}
	if len(m.Actions) != len(languages) {
		t.Fatalf("%d actions, want %d: %+v", len(m.Actions), len(languages), m.Actions)
	}
	for i, lang := range languages {
		a := m.Actions[i]
		if a.ID != "install-"+lang || a.Command != "mise use --global" || len(a.Params) != 1 {
			t.Errorf("action %+v, want install-%s running `mise use --global` with one parameter", a, lang)
			continue
		}
		if p := a.Params[0]; p.Key != "version" || p.Prefix != lang+"@" || p.Flag != "" {
			t.Errorf("%s: parameter %+v, want key version, prefix %s@ and no flag", a.ID, p, lang)
		}
	}
}

func TestF24_A5_presentRuntimeManagerIsConnected(t *testing.T) {
	f := newS54(t)
	m := s54Bundled(t, "runtimes")
	s54Stubs(t, map[string]testkit.StubSpec{"mise": {Stdout: "2026.5.5 macos-arm64 (2026-06-12)\n"}})
	st, err := integration.NewChecker(f.store, f.clk).Check(context.Background(), m, integration.ScopeMember, f.member("member"), nil)
	if err != nil || st.Status != integration.StatusConnected || st.InstalledVer != "2026.5.5" {
		t.Errorf("Check = %+v, %v; want connected, version 2026.5.5", st, err)
	}
}

func TestF24_A5_runtimeVersionPatterns(t *testing.T) {
	for _, c := range []struct{ id, output, version string }{
		{"runtimes", "2026.5.5 macos-arm64 (2026-06-12)\n", "2026.5.5"},
		{"runtimes", "no version here\n", ""},
		{"containers", "Docker version 27.3.1, build ce12230\n", "27.3.1"},
		{"containers", "no version here\n", ""},
	} {
		m := s54Bundled(t, c.id)
		s54Stubs(t, map[string]testkit.StubSpec{m.Detect.Command[0]: {Stdout: c.output}})
		got, err := integration.RunDetect(context.Background(), m.Detect)
		if err != nil || got.Status != integration.StatusInstalled || got.Version != c.version {
			t.Errorf("%s with %q: RunDetect = %+v, %v; want installed version %q", c.id, c.output, got, err, c.version)
		}
	}
}

func TestF26_A5_missingRuntimeProgramIsMissing(t *testing.T) {
	for _, id := range []string{"runtimes", "containers"} {
		f := newS54(t)
		m := s54Bundled(t, id)
		t.Setenv("PATH", t.TempDir()) // no tool of the machine that runs the test
		st, err := integration.NewChecker(f.store, f.clk).Check(context.Background(), m, integration.ScopeMember, f.member("member"), nil)
		if err != nil || st.Status != integration.StatusMissing {
			t.Errorf("%s: Check = %+v, %v; want missing", id, st, err)
		}
	}
}

// A stub answers every call alike, so each prints its version line and its bare version.
var (
	dockerWorks = testkit.StubSpec{Stdout: "Docker version 27.3.1, build ce12230\n27.3.1\n"}
	podmanWorks = testkit.StubSpec{Stdout: "podman version 5.4.2\n5.4.2\n"}
	toolFails   = testkit.StubSpec{Exit: 1}
)

func TestF26_A5_podmanStandsInForDocker(t *testing.T) {
	m := s54Bundled(t, "containers")
	if len(m.Alternatives) != 1 {
		t.Fatalf("alternatives = %+v, want one", m.Alternatives)
	}
	alt := m.Alternatives[0]
	if want := []string{"podman", "--version"}; !slices.Equal(alt.Detect.Command, want) {
		t.Errorf("detect %q, want %q", alt.Detect.Command, want)
	}
	if want := []string{"podman", "info", "--format", "{{.Version.Version}}"}; !slices.Equal(alt.Status.Command, want) {
		t.Errorf("status %q, want %q", alt.Status.Command, want)
	}

	for _, c := range []struct {
		name           string
		docker, podman testkit.StubSpec
		status         integration.ConnStatus
		version        string // the installed version
		identity       string
		used           string // the program whose status command runs, "" for none
	}{
		{"docker works and podman is present", dockerWorks, podmanWorks, integration.StatusConnected, "27.3.1", "27.3.1", "docker"},
		{"docker fails", toolFails, podmanWorks, integration.StatusConnected, "5.4.2", "5.4.2", "podman"},
		{"docker is the podman shim", testkit.StubSpec{Stdout: "podman version 5.4.2\n"}, podmanWorks,
			integration.StatusConnected, "5.4.2", "5.4.2", "podman"},
		{"both fail", toolFails, toolFails, integration.StatusMissing, "", "", ""},
		{"unreadable docker version", testkit.StubSpec{Stdout: "Docker version unknown\n27.3.1\n"}, toolFails,
			integration.StatusConnected, "", "27.3.1", "docker"},
	} {
		f := newS54(t)
		dir := s54Stubs(t, map[string]testkit.StubSpec{"docker": c.docker, "podman": c.podman})
		st, err := integration.NewChecker(f.store, f.clk).Check(context.Background(), m, integration.ScopeMember, f.member("member"), nil)
		if err != nil || st.Status != c.status || st.InstalledVer != c.version || st.Identity != c.identity {
			t.Errorf("%s: Check = %+v, %v; want %q, version %q, identity %q", c.name, st, err, c.status, c.version, c.identity)
		}
		for _, program := range []string{"docker", "podman"} {
			asked := slices.ContainsFunc(testkit.Calls(t, dir, program), func(call string) bool { return strings.HasPrefix(call, "info") })
			if asked != (program == c.used) {
				t.Errorf("%s: status command of %s ran = %v", c.name, program, asked)
			}
		}
	}
}

func TestF26_A5_stoppedPodmanIsError(t *testing.T) {
	ctx := context.Background()
	f := newS54(t)
	chk := integration.NewChecker(f.store, f.clk)
	m := s54Bundled(t, "containers")
	member := f.member("member")

	s54Stubs(t, map[string]testkit.StubSpec{"docker": toolFails, "podman": podmanWorks})
	st, err := chk.Check(ctx, m, integration.ScopeMember, member, nil)
	if err != nil || st.Status != integration.StatusConnected {
		t.Fatalf("running = %+v, %v; want connected", st, err)
	}

	// Detection still finds the version line; the status command finds no bare version.
	s54Stubs(t, map[string]testkit.StubSpec{
		"docker": toolFails,
		"podman": {Stdout: "podman version 5.4.2\n", Stderr: "Cannot connect to Podman.\n"},
	})
	st, err = chk.Check(ctx, m, integration.ScopeMember, member, nil)
	if err != nil || st.Status != integration.StatusError || !strings.Contains(st.Detail, "Cannot connect") {
		t.Errorf("stopped = %+v, %v; want error with the tool's message", st, err)
	}
}

func TestF24_A4_installNeedsTheRequiredRuntime(t *testing.T) {
	install := s57Install(runtime.GOOS, "stubinstall", "-g", "pkg")
	const absent = `"requires":["runtime:stubruntime"],`
	for _, c := range []struct {
		name    string
		on      bool
		extra   string
		present bool
		refusal string // part of the failed_precondition message, "" when a terminal opens
	}{
		{"absent", true, absent + install, false, "This needs stubruntime. Install it first"},
		{"present", true, absent + install, true, ""},
		{"switch off", false, absent + install, false, ""},
		{"another form of entry", true, `"requires":["other:thing"],` + install, false, ""},
		{"no install command here", true, absent + s57Install(s57OtherOS(), "stubinstall"), false, "no install command"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newS57(t, map[string]string{"needy": s57Doc("needy", "Needy Tool", c.extra)})
			if c.present {
				testkit.StubTool(t, s.dir, "stubruntime", testkit.StubSpec{})
			}
			var on []string
			if c.on {
				on = []string{string(feature.Connect)}
			}
			manifests := integration.Load(s.emb, s.data, s.log)
			s.router = rpc.NewRouter(nil)
			svc := integration.NewService(integration.ServiceConfig{
				Store: s.store, Manifests: func() []integration.Manifest { return manifests }, Embedded: s.emb,
				DataDir: s.data, Notifier: s.notes, Clock: s.clk, Logger: s.log, Terminals: s.terms,
				Features: feature.New(on, nil),
			})
			svc.Register(s.router)
			t.Cleanup(func() { _ = svc.Close() })

			a := s.answer(s.principal(rpc.RoleMember), "integration.install", `{"id":"needy"}`)
			if c.refusal != "" {
				if a.Code != "failed_precondition" || !strings.Contains(errMessage(a.Raw), c.refusal) {
					t.Errorf("answer %q %q, want failed_precondition with %q", a.Code, errMessage(a.Raw), c.refusal)
				}
				if n := len(s.terms.opened()); n != 0 {
					t.Errorf("%d terminals opened, want none", n)
				}
				return
			}
			s57Terminal(t, a)
			opened := s.terms.opened()
			if want := []string{"stubinstall", "-g", "pkg"}; len(opened) != 1 || !slices.Equal(opened[0].Req.Argv, want) {
				t.Errorf("opened %+v, want one terminal running %q", opened, want)
			}
		})
	}
}

func TestF26_A5_stoppedContainerDaemonIsError(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name string
		exit int
	}{
		{"the client exits 1", 1},
		{"an older client exits 0", 0},
	} {
		f := newS54(t)
		chk := integration.NewChecker(f.store, f.clk)
		m := s54Bundled(t, "containers")
		m.Detect = integration.Detect{} // a stub answers every call alike; only the status step is under test
		member, fresh := f.member("owner"), f.member("member")

		s54Stubs(t, map[string]testkit.StubSpec{"docker": {Stdout: daemonVersion}})
		st, err := chk.Check(ctx, m, integration.ScopeMember, member, nil)
		if err != nil || st.Status != integration.StatusConnected || st.Identity != "27.3.1" {
			t.Fatalf("%s: running daemon = %+v, %v; want connected to 27.3.1", c.name, st, err)
		}

		s54Stubs(t, map[string]testkit.StubSpec{"docker": {Stdout: "\n", Stderr: daemonDown, Exit: c.exit}})
		st, err = chk.Check(ctx, m, integration.ScopeMember, member, nil)
		if err != nil || st.Status != integration.StatusError || !strings.Contains(st.Detail, "Cannot connect") {
			t.Errorf("%s: stopped daemon = %+v, %v; want error with the tool's message", c.name, st, err)
		}

		// A daemon that was never seen running is not an error yet, but says why.
		st, err = chk.Check(ctx, m, integration.ScopeMember, fresh, nil)
		if err != nil || st.Status != integration.StatusInstalled || !strings.Contains(st.Detail, "Cannot connect") {
			t.Errorf("%s: never running = %+v, %v; want installed with the tool's message", c.name, st, err)
		}
	}
}
