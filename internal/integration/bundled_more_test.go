package integration_test

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/integrations"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/testkit"
)

// F-24: the bundled Google Cloud, DigitalOcean and Jev manifests. The tools are stubs.

const (
	moreGcloudVersion = "Google Cloud SDK 550.0.0\nbq 2.1.25\ncore 2025.11.01\ngsutil 5.35\n"
	moreGcloudIn      = "[\n  {\n    \"account\": \"ada@example.com\",\n    \"status\": \"ACTIVE\"\n  }\n]\n"
	moreGcloudService = "[\n  {\n    \"account\": \"deploy@example-project.iam.gserviceaccount.com\",\n" +
		"    \"status\": \"ACTIVE\"\n  }\n]\n"
	moreGcloudOut = "[]\n"

	moreDoctlVersion = "doctl version 2.20.0-release\nGit commit hash: 0123abc\n"
	moreDoctlIn      = "ada@example.com\n"
	moreDoctlOut     = "Error: Unable to initialize DigitalOcean API client: access token is required.\n"
)

func TestF24_A4_moreManifestsLoadAndValidate(t *testing.T) {
	for _, id := range []string{"gcloud", "digitalocean", "jev"} {
		if err := integration.Validate(filepath.Join("..", "..", "integrations", id, integration.FileName)); err != nil {
			t.Errorf("Validate: %v", err)
		}
	}

	g := s54Bundled(t, "gcloud")
	if !slices.Equal(g.Detect.Command, []string{"gcloud", "--version"}) {
		t.Errorf("gcloud: detect command %q", g.Detect.Command)
	}
	if len(g.Install) != 0 {
		t.Errorf("gcloud: install %v, want none", g.Install)
	}
	if len(g.Auth.Methods) != 1 || g.Auth.Methods[0].Type != "pty" ||
		!slices.Equal(g.Auth.Methods[0].Command, []string{"gcloud", "auth", "login", "--no-launch-browser"}) {
		t.Errorf("gcloud: methods %+v", g.Auth.Methods)
	}
	if want := []string{"gcloud", "auth", "list", "--filter=status:ACTIVE", "--format=json"}; !slices.Equal(g.Auth.Status.Command, want) {
		t.Errorf("gcloud: status %q, want %q", g.Auth.Status.Command, want)
	}
	if want := []string{"gcloud", "auth", "revoke"}; !slices.Equal(g.Auth.Logout, want) {
		t.Errorf("gcloud: logout %q, want %q", g.Auth.Logout, want)
	}
	if len(g.Env) != 1 || g.Env["CLOUDSDK_CONFIG"] != "${member_dir}/gcloud" {
		t.Errorf("gcloud: env %v, want only CLOUDSDK_CONFIG=${member_dir}/gcloud", g.Env)
	}

	d := s54Bundled(t, "digitalocean")
	if !slices.Equal(d.Detect.Command, []string{"doctl", "version"}) {
		t.Errorf("digitalocean: detect command %q", d.Detect.Command)
	}
	wantInstall := map[string][]string{
		"darwin":  {"brew", "install", "doctl"},
		"windows": {"winget", "install", "--id", "DigitalOcean.Doctl", "--exact"},
	}
	if len(d.Install) != len(wantInstall) {
		t.Errorf("digitalocean: install %v, want %v", d.Install, wantInstall)
	}
	for goos, want := range wantInstall {
		if !slices.Equal(d.Install[goos], want) {
			t.Errorf("digitalocean: install on %s is %q, want %q", goos, d.Install[goos], want)
		}
	}
	if want := []string{"doctl", "account", "get", "--format", "Email", "--no-header"}; !slices.Equal(d.Auth.Status.Command, want) {
		t.Errorf("digitalocean: status %q, want %q", d.Auth.Status.Command, want)
	}
	moreSecretField(t, d, "DIGITALOCEAN_ACCESS_TOKEN")

	j := s54Bundled(t, "jev")
	if len(j.Detect.Command) != 0 || len(j.Install) != 0 || len(j.Auth.Status.Command) != 0 || len(j.Auth.Logout) != 0 {
		t.Errorf("jev: %+v, want no program", j)
	}
	moreSecretField(t, j, "JEV_API_KEY")
}

// moreSecretField requires the one sign-in method of m to be a secret one with one hidden field.
func moreSecretField(t *testing.T, m integration.Manifest, key string) {
	t.Helper()
	if len(m.Auth.Methods) != 1 || m.Auth.Methods[0].Type != "secret" {
		t.Errorf("%s: methods %+v, want one secret method", m.ID, m.Auth.Methods)
		return
	}
	f := m.Auth.Methods[0].Fields
	if len(f) != 1 || f[0].Key != key || !f[0].Secret {
		t.Errorf("%s: fields %+v, want one secret %s", m.ID, f, key)
	}
}

func TestF24_A5_moreVersionPatterns(t *testing.T) {
	for _, c := range []struct {
		id, output, version string
		exit                int
		status              integration.ConnStatus
	}{
		{"gcloud", moreGcloudVersion, "550.0.0", 0, integration.StatusInstalled},
		{"gcloud", strings.ReplaceAll(moreGcloudVersion, "\n", "\r\n"), "550.0.0", 0, integration.StatusInstalled},
		{"gcloud", "bq 2.1.25\n", "", 0, integration.StatusInstalled},
		{"gcloud", moreGcloudVersion, "", 1, integration.StatusMissing},
		{"digitalocean", moreDoctlVersion, "2.20.0", 0, integration.StatusInstalled},
		{"digitalocean", "release 2.20.0\n", "", 0, integration.StatusInstalled},
		{"digitalocean", moreDoctlVersion, "", 1, integration.StatusMissing},
	} {
		m := s54Bundled(t, c.id)
		s54Stubs(t, map[string]testkit.StubSpec{m.Detect.Command[0]: {Stdout: c.output, Exit: c.exit}})
		got, err := integration.RunDetect(context.Background(), m.Detect)
		if err != nil || got.Status != c.status || got.Version != c.version {
			t.Errorf("%s with %q: RunDetect = %+v, %v; want %q version %q", c.id, c.output, got, err, c.status, c.version)
		}
	}
}

func TestF24_A5_moreIdentityPatterns(t *testing.T) {
	f := newS54(t)
	for _, c := range []struct {
		name, id, stdout, stderr string
		exit                     int
		ok                       bool
		identity                 string
	}{
		{"account", "gcloud", moreGcloudIn, "", 0, true, "ada@example.com"},
		{"account with CRLF", "gcloud", strings.ReplaceAll(moreGcloudIn, "\n", "\r\n"), "", 0, true, "ada@example.com"},
		{"account with a warning", "gcloud", moreGcloudIn, "WARNING: updates are available.\n", 0, true, "ada@example.com"},
		{"service account", "gcloud", moreGcloudService, "", 0, true, "deploy@example-project.iam.gserviceaccount.com"},
		{"signed out", "gcloud", moreGcloudOut, "No credentialed accounts.\n", 0, false, ""},
		{"other text", "gcloud", "something else\n", "", 0, false, ""},
		{"wrong exit code", "gcloud", moreGcloudIn, "", 1, false, ""},
		{"account", "digitalocean", moreDoctlIn, "", 0, true, "ada@example.com"},
		{"account with CRLF", "digitalocean", "ada@example.com\r\n", "", 0, true, "ada@example.com"},
		{"signed out", "digitalocean", "", moreDoctlOut, 1, false, ""},
		{"other text", "digitalocean", "write to support@example.com for help\n", "", 0, false, ""},
		{"wrong exit code", "digitalocean", moreDoctlIn, "", 1, false, ""},
	} {
		m := s54Bundled(t, c.id)
		s54Stubs(t, map[string]testkit.StubSpec{m.Auth.Status.Command[0]: {Stdout: c.stdout, Stderr: c.stderr, Exit: c.exit}})
		res, err := integration.RunStatus(context.Background(), f.clk, m.Auth.Status, nil)
		if err != nil || res.OK != c.ok || res.Identity != c.identity {
			t.Errorf("%s, %s: RunStatus = %+v, %v; want ok %v identity %q", c.id, c.name, res, err, c.ok, c.identity)
		}
	}
}

func TestF24_A5_jevWithoutProgramIsInstalled(t *testing.T) {
	f := newS54(t)
	st, err := integration.NewChecker(f.store, f.clk).Check(context.Background(), s54Bundled(t, "jev"),
		integration.ScopeMember, f.member("member"), nil)
	if err != nil || st.Status != integration.StatusInstalled || st.InstalledVer != "" || st.Identity != "" {
		t.Errorf("Check = %+v, %v; want installed with no version and no identity", st, err)
	}
}

// moreUnsafe says why a command is not a plain call of one program, or "" when it is.
func moreUnsafe(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	program := strings.ToLower(argv[0])
	program = program[strings.LastIndexAny(program, `/\`)+1:]
	program = strings.TrimSuffix(strings.TrimSuffix(program, ".exe"), ".cmd")
	if slices.Contains([]string{"sh", "bash", "zsh", "dash", "fish", "cmd", "powershell", "pwsh", "env", "xargs"}, program) {
		return "runs a shell"
	}
	if slices.Contains([]string{"curl", "wget", "iwr", "irm", "invoke-webrequest", "invoke-restmethod"}, program) {
		return "downloads"
	}
	for _, a := range argv {
		switch low := strings.ToLower(a); {
		case slices.Contains([]string{"sudo", "doas", "su", "runas"}, low):
			return "raises privileges"
		case strings.ContainsAny(a, ";|&<>`\n\r") || strings.Contains(a, "$("):
			return "holds shell syntax"
		case strings.Contains(low, "://") || strings.HasSuffix(low, ".sh") || strings.HasSuffix(low, ".ps1"):
			return "names a download or a script"
		}
	}
	return ""
}

func TestF24_B_noBundledCommandUsesShellDownloadOrSudo(t *testing.T) {
	ms := integration.Load(integrations.FS, "", nil)
	for _, id := range []string{"gcloud", "digitalocean", "jev"} {
		if _, ok := byID(ms, id); !ok {
			t.Errorf("%s is not bundled", id)
		}
	}
	for _, m := range ms {
		cmds := isoCommands(m)
		for _, a := range m.Actions {
			cmds = append(cmds, strings.Fields(a.Command))
		}
		for _, c := range cmds {
			if why := moreUnsafe(c); why != "" {
				t.Errorf("%s: command %q %s", m.ID, c, why)
			}
		}
	}

	// The check itself must refuse what it is meant to refuse.
	for _, bad := range [][]string{
		{"sh", "-c", "doctl version"},
		{"/bin/bash", "install"},
		{"powershell.exe", "-Command", "x"},
		{"sudo", "snap", "install", "doctl"},
		{"curl", "example.com"},
		{"tool", "a | b"},
		{"tool", "https://example.com/get"},
		{"tool", "install.sh"},
	} {
		if moreUnsafe(bad) == "" {
			t.Errorf("command %q was not refused", bad)
		}
	}
}
