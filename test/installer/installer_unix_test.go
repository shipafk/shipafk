//go:build integration && unix

package installer

// The generated install.sh run through sh against a release served from an httptest host
// (F-05 AC3, installer half): the real verifier, a throwaway key, a PATH shim for curl and a
// logging shim for tar. The archive's CLI is a stub that records its arguments.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/release"
	"github.com/shipafk/shipafk/internal/testkit"
)

const (
	cliStub    = "#!/bin/sh\nprintf '%s\\n' \"$@\" >\"$LOG/cli-args\"\n"
	daemonStub = "#!/bin/sh\nexit 0\n"
	// marks a verifier that must never run: it would let anything through
	evilVerifier = "#!/bin/sh\n: >\"$LOG/tampered-verifier-ran\"\nexit 0\n"
)

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func tarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		body := files[n]
		if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// shRelease is a correctly signed release for this host and an install.sh generated with its key
// and the real verifier's SHA-256 pinned.
type shRelease struct {
	host                      *releaseHost
	script                    []byte
	priv                      ed25519.PrivateKey
	verifierName, archiveName string
	verifier, archive, sums   []byte
}

func newShRelease(t *testing.T) *shRelease {
	t.Helper()
	tools(t)
	verifier, err := os.ReadFile(verifyBin)
	if err != nil {
		t.Fatal(err)
	}
	key, priv := newKey(t)
	pair := runtime.GOOS + "/" + runtime.GOARCH
	out := generate(t, key, map[string]string{pair: hexSum(verifier)})
	script, err := os.ReadFile(filepath.Join(out, "install", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	r := &shRelease{host: newReleaseHost(t), script: script, priv: priv, verifier: verifier}
	if r.verifierName, err = release.VerifierName(runtime.GOOS, runtime.GOARCH); err != nil {
		t.Fatal(err)
	}
	if r.archiveName, err = release.ArchiveName(runtime.GOOS, runtime.GOARCH); err != nil {
		t.Fatal(err)
	}
	r.archive = tarGz(t, map[string]string{brand.CLIBinary: cliStub, brand.DaemonBinary: daemonStub})
	r.sums = []byte(hexSum(r.archive) + "  " + r.archiveName + "\n")
	r.host.put(r.verifierName, r.verifier)
	r.host.put(r.archiveName, r.archive)
	r.host.put(release.SumsName, r.sums)
	r.host.put(release.SigName, ed25519.Sign(priv, r.sums))
	return r
}

type shRun struct {
	code           int
	stdout, stderr string
	log            string
	asked          []string
}

func (r shRun) logged(t *testing.T, name string) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.log, name))
	if errors.Is(err, os.ErrNotExist) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b), true
}

// run executes script with sh in a fresh HOME that already holds an old CLI and daemon, with an
// old daemon process running. Whatever happens, HOME must end as it started (the installer's work
// directory is removed and nothing is placed outside the stub CLI's control) and the old daemon
// must still be running.
func (r *shRelease) run(t *testing.T, script []byte, args ...string) shRun {
	t.Helper()
	stubs, home, logDir, scriptDir := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	realTar, err := exec.LookPath("tar")
	if err != nil {
		t.Fatal(err)
	}
	shims := map[string]string{
		"curl": "#!/bin/sh\n" + fakeCurlEnv + "=" + shQuote(r.host.srv.URL) + " GORACE='atexit_sleep_ms=0' exec " + shQuote(self) + " \"$@\"\n",
		"tar":  "#!/bin/sh\nprintf '%s\\n' \"$*\" >>" + shQuote(filepath.Join(logDir, "tar")) + "\nexec " + shQuote(realTar) + " \"$@\"\n",
	}
	for name, body := range shims {
		if err := os.WriteFile(filepath.Join(stubs, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{brand.CLIBinary, brand.DaemonBinary} {
		if err := os.WriteFile(filepath.Join(bin, n), []byte("#!/bin/sh\necho old\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	before := snapshot(t, home)

	old := exec.Command(self)
	old.Env = append(os.Environ(), oldDaemonEnv+"=1", "GORACE=atexit_sleep_ms=0")
	if err := old.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { old.Wait(); close(exited) }()
	t.Cleanup(func() { old.Process.Kill(); <-exited })

	path := filepath.Join(scriptDir, "install.sh")
	if err := os.WriteFile(path, script, 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", append([]string{path}, args...)...)
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + stubs + ":/usr/bin:/bin", "HOME=" + home, "LOG=" + logDir}
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	err = cmd.Run()
	res := shRun{stdout: so.String(), stderr: se.String(), log: logDir, asked: r.host.requests()}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		res.code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}

	if after := snapshot(t, home); after != before {
		t.Errorf("HOME changed by the installer:\nbefore:\n%safter:\n%s", before, after)
	}
	select {
	case <-exited:
		t.Errorf("the old daemon stopped while the installer ran")
	default:
		if err := old.Process.Signal(syscall.Signal(0)); err != nil {
			t.Errorf("the old daemon is gone: %v", err)
		}
	}
	return res
}

// snapshot lists every path under dir with its mode and content hash.
func snapshot(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		sum := ""
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum = hexSum(data)
		}
		b.WriteString(rel + " " + info.Mode().String() + " " + sum + "\n")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// wantStopped asserts the installer failed with exactly the AC3 text (every output line is that
// text), never unpacked the archive and never ran the CLI.
func wantStopped(t *testing.T, res shRun) {
	t.Helper()
	if res.code == 0 {
		t.Errorf("installer exited 0, want a failure")
	}
	lines := strings.Split(strings.TrimRight(res.stdout+res.stderr, "\n"), "\n")
	for _, l := range lines {
		if l != failText {
			t.Errorf("installer output %q, want only %q", res.stdout+res.stderr, failText)
			break
		}
	}
	wantNothingRan(t, res)
}

func wantNothingRan(t *testing.T, res shRun) {
	t.Helper()
	if calls, ok := res.logged(t, "tar"); ok {
		t.Errorf("installer unpacked before a passing verification: tar %q", calls)
	}
	if args, ok := res.logged(t, "cli-args"); ok {
		t.Errorf("installer ran the CLI from an unverified release with %q", args)
	}
}

func TestF05_A3_shellInstallerGoodReleaseRunsCliInstall(t *testing.T) {
	r := newShRelease(t)
	res := r.run(t, r.script, "--flag", "two words")
	if res.code != 0 {
		t.Fatalf("installer exit %d on a correctly signed release\nstdout %q\nstderr %q", res.code, res.stdout, res.stderr)
	}
	args, ok := res.logged(t, "cli-args")
	if !ok {
		t.Fatalf("the CLI from the verified archive never ran")
	}
	if want := "install\n--flag\ntwo words\n"; args != want {
		t.Errorf("CLI arguments %q, want %q", args, want)
	}
	if _, ok := res.logged(t, "tar"); !ok {
		t.Errorf("archive not unpacked through tar")
	}
	for _, u := range res.asked {
		if !strings.HasPrefix(u, "https://") {
			t.Errorf("installer fetched a non-https URL %q", u)
		}
	}
	if len(res.asked) != 5 || res.asked[0] != brand.ReleaseAPIURL {
		t.Errorf("installer fetched %d URLs (first %q), want the release API then the four assets", len(res.asked), res.asked)
	}
}

func TestF05_A3_shellInstallerTamperedArchiveStops(t *testing.T) {
	r := newShRelease(t)
	evil := tarGz(t, map[string]string{brand.CLIBinary: cliStub + "# tampered\n", brand.DaemonBinary: daemonStub})
	r.host.put(r.archiveName, evil)
	wantStopped(t, r.run(t, r.script))
}

func TestF05_A3_shellInstallerTruncatedArchiveStops(t *testing.T) {
	r := newShRelease(t)
	r.host.put(r.archiveName, r.archive[:len(r.archive)/2])
	wantStopped(t, r.run(t, r.script))
}

func TestF05_A3_shellInstallerTamperedManifestStops(t *testing.T) {
	r := newShRelease(t)
	evil := tarGz(t, map[string]string{brand.CLIBinary: cliStub + "# tampered\n", brand.DaemonBinary: daemonStub})
	r.host.put(r.archiveName, evil)
	r.host.put(release.SumsName, []byte(hexSum(evil)+"  "+r.archiveName+"\n"))
	wantStopped(t, r.run(t, r.script))
}

func TestF05_A3_shellInstallerTamperedSignatureStops(t *testing.T) {
	r := newShRelease(t)
	sig := ed25519.Sign(r.priv, r.sums)
	sig[0] ^= 0x01
	r.host.put(release.SigName, sig)
	wantStopped(t, r.run(t, r.script))
}

func TestF05_A3_shellInstallerWrongKeyStops(t *testing.T) {
	r := newShRelease(t)
	_, other := newKey(t)
	r.host.put(release.SigName, ed25519.Sign(other, r.sums))
	wantStopped(t, r.run(t, r.script))
}

func TestF05_A3_shellInstallerEmptySignatureStops(t *testing.T) {
	r := newShRelease(t)
	r.host.put(release.SigName, nil)
	wantStopped(t, r.run(t, r.script))
}

// A release without SHA256SUMS.sig fails at the download, before the verifier: the text is the
// download failure, and still nothing is unpacked, placed or run.
func TestF05_A3_shellInstallerSignatureNotPublishedStops(t *testing.T) {
	r := newShRelease(t)
	r.host.remove(release.SigName)
	res := r.run(t, r.script)
	if res.code == 0 {
		t.Errorf("installer exited 0 without a signature")
	}
	wantNothingRan(t, res)
}

// A served verifier whose SHA-256 differs from the pin is never executed.
func TestF05_A3_shellInstallerTamperedVerifierNeverRuns(t *testing.T) {
	r := newShRelease(t)
	r.host.put(r.verifierName, []byte(evilVerifier))
	res := r.run(t, r.script)
	wantStopped(t, res)
	if _, ok := res.logged(t, "tampered-verifier-ran"); ok {
		t.Errorf("the installer executed a verifier that does not match its pin")
	}
}

// Without a release key or without the verifier pins the installer refuses before any download.
func TestF05_A3_shellInstallerWithoutPinsOrKeyRefuses(t *testing.T) {
	tracked, err := os.ReadFile(filepath.Join(testkit.RepoRoot(t), "install", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	r := newShRelease(t)
	key, _ := newKey(t)
	pair := runtime.GOOS + "/" + runtime.GOARCH
	readSh := func(dir string) []byte {
		b, err := os.ReadFile(filepath.Join(dir, "install", "install.sh"))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	scripts := map[string][]byte{
		"tracked copy":       tracked,
		"key without pins":   readSh(generate(t, key, nil)),
		"pins without a key": readSh(generate(t, "", map[string]string{pair: hexSum(r.verifier)})),
	}
	for name, script := range scripts {
		t.Run(name, func(t *testing.T) {
			before := len(r.host.requests())
			res := r.run(t, script)
			if res.code == 0 {
				t.Errorf("installer exited 0 without a key or pins")
			}
			if !strings.Contains(res.stderr, "no release key or no pinned verifier SHA-256") {
				t.Errorf("installer stderr %q, want the refusal", res.stderr)
			}
			if n := len(res.asked) - before; n != 0 {
				t.Errorf("installer made %d requests before refusing", n)
			}
			wantNothingRan(t, res)
		})
	}
}
