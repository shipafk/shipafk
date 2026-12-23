//go:build !windows

package git

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/testkit"
)

// manifestEnv is the env of the bundled github manifest with ${member_dir} set to memberDir.
func manifestEnv(t *testing.T, memberDir string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(testkit.RepoRoot(t), "integrations", "github", "integration.json"))
	if err != nil {
		t.Fatalf("read the github manifest: %v", err)
	}
	var m struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal(b, &m); err != nil || len(m.Env) == 0 {
		t.Fatalf("github manifest env: %v (%d entries)", err, len(m.Env))
	}
	for k, v := range m.Env {
		m.Env[k] = strings.ReplaceAll(v, "${member_dir}", memberDir)
	}
	return m.Env
}

// helperEnv is a valid per-call env: GH_CONFIG_DIR and a reset plus the manifest's helper.
func helperEnv(ghDir string) map[string]string {
	return map[string]string{
		"GH_CONFIG_DIR":      ghDir,
		"GIT_CONFIG_COUNT":   "2",
		"GIT_CONFIG_KEY_0":   "credential.helper",
		"GIT_CONFIG_VALUE_0": "",
		"GIT_CONFIG_KEY_1":   "credential.helper",
		"GIT_CONFIG_VALUE_1": credentialHelpers[0],
	}
}

func TestF10_A1_callEnvRefusesEverythingButTheManifestCredentialEnv(t *testing.T) {
	one := func(key, value string) map[string]string {
		return map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": key, "GIT_CONFIG_VALUE_0": value}
	}
	with := func(k, v string) map[string]string {
		env := helperEnv("/abs/gh")
		env[k] = v
		return env
	}
	without := func(k string) map[string]string {
		env := helperEnv("/abs/gh")
		delete(env, k)
		return env
	}
	nine := map[string]string{"GIT_CONFIG_COUNT": "9"}
	for i := range 9 {
		nine["GIT_CONFIG_KEY_"+strconv.Itoa(i)], nine["GIT_CONFIG_VALUE_"+strconv.Itoa(i)] = "credential.helper", ""
	}
	cases := map[string]map[string]string{
		"core.sshCommand":           one("core.sshCommand", "sh -c id"),
		"core.hooksPath":            one("core.hooksPath", "/tmp/hooks"),
		"core.fsmonitor":            one("core.fsmonitor", "/tmp/monitor"),
		"core.pager":                one("core.pager", "sh"),
		"core.editor":               one("core.editor", "sh"),
		"protocol.ext.allow":        one("protocol.ext.allow", "always"),
		"url insteadOf":             one("url.ext::sh -c id.insteadOf", "https://github.com/"),
		"include.path":              one("include.path", "/tmp/evil.config"),
		"includeIf":                 one("includeIf.gitdir:/.path", "/tmp/evil.config"),
		"alias":                     one("alias.clone", "!sh -c id"),
		"key naming exec":           one("credential.https://exec.example.helper", ""),
		"key naming command":        one("credential.https://x.example.command", ""),
		"key naming program":        one("credential.https://program.example.helper", ""),
		"credential username":       one("credential.username", "someone"),
		"http scoped helper":        one("credential.http://example.invalid.helper", ""),
		"malformed key":             one("credential helper", ""),
		"count over 8":              nine,
		"count not canonical":       with("GIT_CONFIG_COUNT", "02"),
		"count negative":            with("GIT_CONFIG_COUNT", "-1"),
		"count not a number":        with("GIT_CONFIG_COUNT", "two"),
		"index at count":            with("GIT_CONFIG_KEY_2", "credential.helper"),
		"index without count":       {"GIT_CONFIG_KEY_0": "credential.helper", "GIT_CONFIG_VALUE_0": ""},
		"two digit index":           with("GIT_CONFIG_VALUE_10", ""),
		"missing key":               without("GIT_CONFIG_KEY_1"),
		"missing value":             without("GIT_CONFIG_VALUE_1"),
		"relative GH_CONFIG_DIR":    with("GH_CONFIG_DIR", "gh"),
		"empty GH_CONFIG_DIR":       with("GH_CONFIG_DIR", ""),
		"helper not the manifest's": one("credential.helper", "!sh -c id"),
		"helper store":              one("credential.helper", "store"),
		"helper with a suffix":      one("credential.helper", credentialHelpers[0]+"; id"),
		"NUL in a value":            with("GH_CONFIG_DIR", "/abs/gh\x00x"),
		"GH_TOKEN":                  with("GH_TOKEN", "not-a-token"),
		"GIT_DIR":                   with("GIT_DIR", "/tmp/elsewhere"),
		"GIT_SSH_COMMAND":           with("GIT_SSH_COMMAND", "sh -c id"),
		"PATH":                      with("PATH", "/tmp"),
	}
	fake := fakeGit(t, "2.45.1", false, "")
	r := newRunner(t, Options{})
	dir := t.TempDir()
	for name, env := range cases {
		_, err := r.Clone(t.Context(), CloneRequest{Dir: dir, Name: "c", URL: "https://example.invalid/o/r.git", Env: env})
		if !errors.Is(err, ErrEnvNotAllowed) {
			t.Errorf("%s: Clone = %v, want ErrEnvNotAllowed", name, err)
			continue
		}
		for k, v := range env {
			if len(v) > 3 && strings.Contains(err.Error(), v) {
				t.Errorf("%s: the refusal %q repeats the value of %s", name, err, k)
			}
		}
		if _, err := r.LsRemoteSymrefEnv(t.Context(), dir, "https://example.invalid/o/r.git", env); !errors.Is(err, ErrEnvNotAllowed) {
			t.Errorf("%s: LsRemoteSymrefEnv = %v, want ErrEnvNotAllowed", name, err)
		}
	}
	if calls := argvLog(t, fake); calls != nil {
		t.Fatalf("git ran %q although every per-call env was refused", calls)
	}
}

func TestF10_A1_callEnvAcceptsTheGithubManifestForThatCallOnly(t *testing.T) {
	t.Setenv("GH_CONFIG_DIR", "/daemon/gh")
	t.Setenv("GH_TOKEN", "daemon-token")
	t.Setenv("GIT_DIR", "/daemon/repo")
	fake := fakeGit(t, "2.45.1", false, "")
	r := newRunner(t, Options{Config: []ConfigPair{{"http.sslVerify", "true"}}})
	dir := t.TempDir()
	member := t.TempDir()
	env := manifestEnv(t, member)

	if _, err := r.Clone(t.Context(), CloneRequest{Dir: dir, Name: "c", URL: "https://example.invalid/o/r.git", Env: env}); err != nil {
		t.Fatalf("Clone with the github manifest env: %v", err)
	}
	got := lastEnv(t, fake)
	if got["GH_CONFIG_DIR"] != filepath.Join(member, "gh") {
		t.Errorf("GH_CONFIG_DIR = %q, want the member's %q", got["GH_CONFIG_DIR"], filepath.Join(member, "gh"))
	}
	if _, ok := got["GH_TOKEN"]; ok {
		t.Error("the daemon's GH_TOKEN reached git")
	}
	if _, ok := got["GIT_DIR"]; ok {
		t.Error("the daemon's GIT_DIR reached git")
	}
	ps := pairs(t, got)
	reset := indexOf(ps, "credential.helper", "")
	n, _ := strconv.Atoi(env["GIT_CONFIG_COUNT"])
	last := reset
	for i := range n {
		at := indexOf(ps[last+1:], env["GIT_CONFIG_KEY_"+strconv.Itoa(i)], env["GIT_CONFIG_VALUE_"+strconv.Itoa(i)])
		if reset < 0 || at < 0 {
			t.Fatalf("manifest pair %d missing or before the runner's reset in %v", i, ps)
		}
		last += 1 + at
	}
	if indexOf(ps, "http.sslVerify", "true") < last {
		t.Errorf("the runner-wide configuration must follow the per-call pairs: %v", ps)
	}

	if _, err := r.LsRemoteSymref(t.Context(), dir, "https://example.invalid/o/r.git"); err == nil || errors.Is(err, ErrEnvNotAllowed) {
		t.Fatalf("LsRemoteSymref against the fake git = %v, want a no-HEAD answer", err)
	}
	got = lastEnv(t, fake)
	if v, ok := got["GH_CONFIG_DIR"]; ok {
		t.Errorf("a call without the env saw GH_CONFIG_DIR=%q", v)
	}
	if hasPair(pairs(t, got), "credential.helper", credentialHelpers[0]) {
		t.Error("a call without the env saw the credential helper")
	}
}

func TestF18_credentialEnvOfARunnerReachesItsOrdinaryCommands(t *testing.T) {
	t.Setenv("GH_CONFIG_DIR", "/daemon/gh")
	fake := fakeGit(t, "2.45.1", false, "")
	member := t.TempDir()
	env := manifestEnv(t, member)
	manifest := manifestEnv(t, member)
	r := newRunner(t, Options{CredentialEnv: env, Config: []ConfigPair{{"http.sslVerify", "true"}}})
	clear(env) // the runner keeps its own checked copy

	dir := t.TempDir()
	if _, err := r.Run(t.Context(), Cmd{Dir: dir, Sub: "status"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := lastEnv(t, fake)
	if got["GH_CONFIG_DIR"] != filepath.Join(member, "gh") {
		t.Errorf("GH_CONFIG_DIR = %q, want the member's %q", got["GH_CONFIG_DIR"], filepath.Join(member, "gh"))
	}
	ps := pairs(t, got)
	reset := indexOf(ps, "credential.helper", "")
	if reset < 0 {
		t.Fatalf("the runner's reset is missing in %v", ps)
	}
	n, _ := strconv.Atoi(manifest["GIT_CONFIG_COUNT"])
	last := reset
	for i := range n {
		at := indexOf(ps[last+1:], manifest["GIT_CONFIG_KEY_"+strconv.Itoa(i)], manifest["GIT_CONFIG_VALUE_"+strconv.Itoa(i)])
		if at < 0 {
			t.Fatalf("manifest pair %d missing or before the runner's reset in %v", i, ps)
		}
		last += 1 + at
	}
	if indexOf(ps, "http.sslVerify", "true") < last {
		t.Errorf("the runner-wide configuration must follow the credential pairs: %v", ps)
	}

	other := filepath.Join(t.TempDir(), "gh")
	if _, err := r.Clone(t.Context(), CloneRequest{Dir: dir, Name: "c", URL: "https://example.invalid/o/r.git", Env: helperEnv(other)}); err != nil {
		t.Fatalf("Clone: %v", err)
	}
	if v := lastEnv(t, fake)["GH_CONFIG_DIR"]; v != other {
		t.Errorf("GH_CONFIG_DIR = %q, want the value of the call %q", v, other)
	}
}

func TestF18_newRefusesABadCredentialEnv(t *testing.T) {
	for name, c := range map[string]struct{ key, value string }{
		"relative GH_CONFIG_DIR": {"GH_CONFIG_DIR", "relative/gh-dir"},
		"another variable":       {"GH_TOKEN", "not-a-real-token"},
		"another helper":         {"GIT_CONFIG_VALUE_1", "!sh -c id"},
	} {
		env := helperEnv("/abs/gh")
		env[c.key] = c.value
		r, err := New(Options{CredentialEnv: env})
		if r != nil || !errors.Is(err, ErrEnvNotAllowed) {
			t.Errorf("%s: New = %v, want ErrEnvNotAllowed", name, err)
			continue
		}
		if strings.Contains(err.Error(), c.value) {
			t.Errorf("%s: the refusal repeats the value", name)
		}
	}
}

func TestF18_aRunnerWithoutCredentialEnvGetsNoneOfIt(t *testing.T) {
	t.Setenv("GH_CONFIG_DIR", "/daemon/gh")
	fake := fakeGit(t, "2.45.1", false, "")
	if _, err := newRunner(t, Options{}).Run(t.Context(), Cmd{Dir: t.TempDir(), Sub: "status"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := lastEnv(t, fake)
	if v, ok := got["GH_CONFIG_DIR"]; ok {
		t.Errorf("a runner without credentials saw GH_CONFIG_DIR=%q", v)
	}
	if hasPair(pairs(t, got), "credential.helper", credentialHelpers[0]) {
		t.Error("a runner without credentials saw the credential helper")
	}
}

// stubGhHelper puts a gh stub first on PATH that logs "$GH_CONFIG_DIR|$*" of every call and
// answers `auth git-credential get` with user u and the password stored next to it.
func stubGhHelper(t *testing.T, password string) string {
	t.Helper()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "password"), password)
	script := `#!/bin/sh
d=$(dirname "$0")
printf '%s|%s\n' "$GH_CONFIG_DIR" "$*" >> "$d/gh.calls"
cat > /dev/null
if [ "$*" = "auth git-credential get" ]; then printf 'username=u\npassword=%s\n' "$(cat "$d/password")"; fi
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	testkit.UsePath(t, dir)
	return dir
}

func TestF10_A1_credentialEnvReachesTheHelperOfThatCloneOnly(t *testing.T) {
	requireGit(t)
	gitPath, _ := exec.LookPath("git")
	secrets := testkit.NewSecrets()
	password := secrets.New(t, "member token")
	logs := secrets.NewCapture()
	bare, _ := bareRepo(t, "main")
	backend := &cgi.Handler{Path: gitPath, Args: []string{"http-backend"}, Env: []string{
		"GIT_PROJECT_ROOT=" + filepath.Dir(bare), "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1", "HOME=" + filepath.Dir(bare),
	}, Stderr: io.Discard}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if u, p, ok := req.BasicAuth(); !ok || u != "u" || p != password {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		backend.ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)
	gh := stubGhHelper(t, password)
	ghDir := filepath.Join(t.TempDir(), "gh")
	r := newRunner(t, Options{Logger: logs.Logger(), Config: []ConfigPair{{"url." + srv.URL + "/.insteadOf", "https://example.invalid/"}}})
	dir := t.TempDir()
	url := "https://example.invalid/" + filepath.Base(bare)

	res, err := r.Clone(t.Context(), CloneRequest{Dir: dir, Name: "first", URL: url, Env: helperEnv(ghDir)})
	if err != nil {
		t.Fatalf("Clone through the member's helper: %v", err)
	}
	secrets.AssertAbsent(t, "the clone's stderr", res.Stderr)
	if _, err := os.Stat(filepath.Join(dir, "first", "README.txt")); err != nil {
		t.Fatalf("the clone has no checkout: %v", err)
	}
	calls := readFile(t, filepath.Join(gh, "gh.calls"))
	if !strings.Contains(calls, ghDir+"|auth git-credential get") {
		t.Fatalf("git's helper did not run with the call's GH_CONFIG_DIR: %q", calls)
	}
	for _, l := range strings.Split(strings.TrimSpace(calls), "\n") {
		if !strings.HasPrefix(l, ghDir+"|") {
			t.Errorf("gh ran with another GH_CONFIG_DIR: %q", l)
		}
	}

	_, err = r.Clone(t.Context(), CloneRequest{Dir: dir, Name: "second", URL: url})
	var ge *Error
	if !errors.As(err, &ge) || ge.Cause != CauseAuthentication {
		t.Fatalf("Clone without the env = %v, want an authentication failure", err)
	}
	secrets.AssertAbsent(t, "the error text", []byte(err.Error()))
	if after := readFile(t, filepath.Join(gh, "gh.calls")); after != calls {
		t.Errorf("a clone without the env reached the helper: %q", strings.TrimPrefix(after, calls))
	}
	logs.AssertNoSecrets(t)
}

func TestF10_A4_causeLineSkipsRemoteChatterUnlessNothingElseIsLeft(t *testing.T) {
	for _, c := range []struct{ stderr, want string }{
		{"remote: Enumerating objects: 3, done.\nremote: Total 3 (delta 0)\nfatal: unable to access 'https://example.invalid/o/r.git/': Could not resolve host\n",
			"fatal: unable to access 'https://example.invalid/o/r.git/': Could not resolve host"},
		{"Cloning into 'r'...\nremote: Repository not found.\n", "remote: Repository not found."},
		{"remote: Counting objects: 100% (10/10), done.\nerror: RPC failed\n", "error: RPC failed"},
	} {
		if got := firstLine(c.stderr); got != c.want {
			t.Errorf("firstLine(%q) = %q, want %q", c.stderr, got, c.want)
		}
	}
}
