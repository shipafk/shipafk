package main_test

// Black-box tests of the static release verifier (F-05 AC3, S40): the binary is built with
// CGO_ENABLED=0 and run exactly as the generated installers call it,
// -key <base64> -sums FILE -sig FILE ARCHIVE. Keys are throwaway and never printed.

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/release"
)

const failText = "Signature check failed"

var verifyBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "verify-bin-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	verifyBin = filepath.Join(dir, "verify")
	if runtime.GOOS == "windows" {
		verifyBin += ".exe"
	}
	build := exec.Command("go", "build", "-trimpath", "-o", verifyBin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "building the verifier with CGO_ENABLED=0: %v\n%s", err, out)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// signedRelease is a release directory: SHA256SUMS listing the archive (and one other
// platform's archive), its raw 64-byte detached signature and the archive itself.
type signedRelease struct {
	dir, key, sums, sig, archive string
	archiveBytes, otherBytes     []byte
	otherName                    string
}

func newKey(t *testing.T) (string, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(pub), priv
}

func hexSum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func hostArchiveName(t *testing.T) string {
	t.Helper()
	name, err := release.ArchiveName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	return name
}

func otherArchiveName(t *testing.T) string {
	t.Helper()
	goos, goarch := "linux", "amd64"
	if runtime.GOOS == goos && runtime.GOARCH == goarch {
		goarch = "arm64"
	}
	name, err := release.ArchiveName(goos, goarch)
	if err != nil {
		t.Fatal(err)
	}
	return name
}

func writeFile(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// newRelease writes a correctly signed release into a fresh directory.
func newRelease(t *testing.T) signedRelease {
	t.Helper()
	key, priv := newKey(t)
	r := signedRelease{dir: t.TempDir(), key: key}
	r.archiveBytes = []byte("archive bytes for this platform\x00\x01\x02")
	r.otherBytes = []byte("archive bytes for another platform\x03\x04")
	r.otherName = otherArchiveName(t)
	host := hostArchiveName(t)
	sums := []byte(hexSum(r.archiveBytes) + "  " + host + "\n" + hexSum(r.otherBytes) + "  " + r.otherName + "\n")
	r.sums = filepath.Join(r.dir, "SHA256SUMS")
	r.sig = filepath.Join(r.dir, "SHA256SUMS.sig")
	r.archive = filepath.Join(r.dir, host)
	writeFile(t, r.sums, sums)
	writeFile(t, r.sig, ed25519.Sign(priv, sums))
	writeFile(t, r.archive, r.archiveBytes)
	return r
}

type result struct {
	code   int
	output string // stdout and stderr together
}

// runVerify runs the verifier with args from dir (empty: a fresh empty directory).
func runVerify(t *testing.T, dir string, args ...string) result {
	t.Helper()
	if dir == "" {
		dir = t.TempDir()
	}
	cmd := exec.Command(verifyBin, args...)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case errors.As(err, &ee):
		return result{ee.ExitCode(), out.String()}
	case err != nil:
		t.Fatal(err)
	}
	return result{0, out.String()}
}

func (r signedRelease) args() []string {
	return []string{"-key", r.key, "-sums", r.sums, "-sig", r.sig, r.archive}
}

func (r signedRelease) run(t *testing.T) result {
	t.Helper()
	return runVerify(t, "", r.args()...)
}

// wantFailed asserts a non-zero exit whose whole output is exactly the AC3 text.
func wantFailed(t *testing.T, res result) {
	t.Helper()
	if res.code == 0 {
		t.Fatalf("verifier exited 0, want non-zero")
	}
	if got := strings.TrimSuffix(res.output, "\n"); got != failText {
		t.Fatalf("verifier output = %q, want exactly %q", res.output, failText)
	}
}

func TestF05_A3_verifyGoodReleaseExitsZero(t *testing.T) {
	r := newRelease(t)
	if res := r.run(t); res.code != 0 {
		t.Fatalf("verifier exit %d on a correctly signed release, output %q", res.code, res.output)
	}
}

func TestF05_A3_verifyTamperedArchiveFails(t *testing.T) {
	r := newRelease(t)
	b := bytes.Clone(r.archiveBytes)
	b[0] ^= 0x01
	writeFile(t, r.archive, b)
	wantFailed(t, r.run(t))
}

func TestF05_A3_verifyTruncatedArchiveFails(t *testing.T) {
	r := newRelease(t)
	writeFile(t, r.archive, r.archiveBytes[:len(r.archiveBytes)/2])
	wantFailed(t, r.run(t))
}

func TestF05_A3_verifyEmptyArchiveFails(t *testing.T) {
	r := newRelease(t)
	writeFile(t, r.archive, nil)
	wantFailed(t, r.run(t))
}

func TestF05_A3_verifyTamperedManifestFails(t *testing.T) {
	r := newRelease(t)
	// The attacker's archive with a SHA256SUMS rewritten to match it, under the old signature.
	evil := []byte("attacker archive")
	writeFile(t, r.archive, evil)
	writeFile(t, r.sums, []byte(hexSum(evil)+"  "+filepath.Base(r.archive)+"\n"+hexSum(r.otherBytes)+"  "+r.otherName+"\n"))
	wantFailed(t, r.run(t))
}

func TestF05_A3_verifyManifestWithAddedLineFails(t *testing.T) {
	r := newRelease(t)
	sums, err := os.ReadFile(r.sums)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, r.sums, append(sums, []byte(hexSum([]byte("x"))+"  extra\n")...))
	wantFailed(t, r.run(t))
}

func TestF05_A3_verifyTamperedSignatureFails(t *testing.T) {
	r := newRelease(t)
	sig, err := os.ReadFile(r.sig)
	if err != nil {
		t.Fatal(err)
	}
	sig[len(sig)-1] ^= 0x80
	writeFile(t, r.sig, sig)
	wantFailed(t, r.run(t))
}

func TestF05_A3_verifyWrongKeyFails(t *testing.T) {
	r := newRelease(t)
	r.key, _ = newKey(t)
	wantFailed(t, r.run(t))
}

func TestF05_A3_verifyMissingSignatureFails(t *testing.T) {
	cases := map[string]func(t *testing.T, r signedRelease){
		"absent file": func(t *testing.T, r signedRelease) {
			if err := os.Remove(r.sig); err != nil {
				t.Fatal(err)
			}
		},
		"empty file": func(t *testing.T, r signedRelease) { writeFile(t, r.sig, nil) },
		"base64 text instead of raw bytes": func(t *testing.T, r signedRelease) {
			sig, err := os.ReadFile(r.sig)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, r.sig, []byte(base64.StdEncoding.EncodeToString(sig)+"\n"))
		},
		"signature with a trailing newline": func(t *testing.T, r signedRelease) {
			sig, err := os.ReadFile(r.sig)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, r.sig, append(sig, '\n'))
		},
	}
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRelease(t)
			spoil(t, r)
			wantFailed(t, r.run(t))
		})
	}
}

func TestF05_A3_verifyMissingInputFilesFail(t *testing.T) {
	for _, which := range []string{"sums", "archive"} {
		t.Run(which, func(t *testing.T) {
			r := newRelease(t)
			path := r.sums
			if which == "archive" {
				path = r.archive
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			wantFailed(t, r.run(t))
		})
	}
}

func TestF05_A3_verifyEmptyOrMalformedKeyFailsClosed(t *testing.T) {
	r := newRelease(t)
	pub, err := base64.StdEncoding.DecodeString(r.key)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]string{
		"empty":       "",
		"not base64":  "!!not-base64!!",
		"unpadded":    base64.RawStdEncoding.EncodeToString(pub),
		"31 bytes":    base64.StdEncoding.EncodeToString(pub[:31]),
		"33 bytes":    base64.StdEncoding.EncodeToString(append(bytes.Clone(pub), 0)),
		"hex instead": hex.EncodeToString(pub),
	}
	for name, key := range keys {
		t.Run(name, func(t *testing.T) {
			wantFailed(t, runVerify(t, "", "-key", key, "-sums", r.sums, "-sig", r.sig, r.archive))
		})
	}
}

func TestF05_A3_verifyArchiveNotListedFails(t *testing.T) {
	r := newRelease(t)
	renamed := filepath.Join(r.dir, "unlisted.tar.gz")
	if err := os.Rename(r.archive, renamed); err != nil {
		t.Fatal(err)
	}
	r.archive = renamed
	wantFailed(t, r.run(t))
}

// The archive is checked against its own SHA256SUMS line, not against any listed hash.
func TestF05_A3_verifyOtherPlatformsArchiveUnderThisNameFails(t *testing.T) {
	r := newRelease(t)
	writeFile(t, r.archive, r.otherBytes)
	wantFailed(t, r.run(t))
}

func TestF05_A3_verifyBadUsageFails(t *testing.T) {
	r := newRelease(t)
	cases := map[string][]string{
		"no arguments":   nil,
		"no archive":     {"-key", r.key, "-sums", r.sums, "-sig", r.sig},
		"two archives":   {"-key", r.key, "-sums", r.sums, "-sig", r.sig, r.archive, r.archive},
		"no key flag":    {"-sums", r.sums, "-sig", r.sig, r.archive},
		"no sums flag":   {"-key", r.key, "-sig", r.sig, r.archive},
		"no sig flag":    {"-key", r.key, "-sums", r.sums, r.archive},
		"unknown flag":   append([]string{"-skip-signature"}, r.args()...),
		"help requested": {"-h"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			wantFailed(t, runVerify(t, "", args...))
		})
	}
}

// The verifier writes nothing: its working directory, the release directory and the
// temporary directory are unchanged after a pass and after a failure.
func TestF05_A3_verifyWritesNothing(t *testing.T) {
	r := newRelease(t)
	cwd, tmp := t.TempDir(), t.TempDir()
	before := snapshot(t, r.dir)
	run := func() result {
		cmd := exec.Command(verifyBin, r.args()...)
		cmd.Dir = cwd
		cmd.Env = append(os.Environ(), "TMPDIR="+tmp, "TMP="+tmp, "TEMP="+tmp)
		out, err := cmd.CombinedOutput()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return result{ee.ExitCode(), string(out)}
		} else if err != nil {
			t.Fatal(err)
		}
		return result{0, string(out)}
	}
	if res := run(); res.code != 0 {
		t.Fatalf("verifier exit %d on a correctly signed release, output %q", res.code, res.output)
	}
	r.key, _ = newKey(t)
	wantFailed(t, run())
	for _, d := range []string{cwd, tmp} {
		if entries, err := os.ReadDir(d); err != nil || len(entries) != 0 {
			t.Errorf("verifier left %d entries in %s (err %v)", len(entries), d, err)
		}
	}
	if after := snapshot(t, r.dir); after != before {
		t.Errorf("release directory changed:\nbefore %s\nafter  %s", before, after)
	}
}

// snapshot lists every file under dir with its mode, size, modification time and SHA-256.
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
		fmt.Fprintf(&b, "%s %v %d %d %s\n", rel, info.Mode(), info.Size(), info.ModTime().UnixNano(), sum)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// The verifier is the installers' trust root: a CGO_ENABLED=0 build from the standard library
// and internal/release only, with no network, process or cgo package in its build graph.
func TestF05_A3_verifyIsStaticStdlibAndReleaseOnly(t *testing.T) {
	list := func(args ...string) []string {
		cmd := exec.Command("go", append([]string{"list"}, args...)...)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("go list %v: %v", args, err)
		}
		return strings.Fields(string(out))
	}
	self := list("-f", "{{.ImportPath}}", ".")[0]
	module := strings.TrimSuffix(self, "/cmd/verify")
	if module == self {
		t.Fatalf("unexpected import path %q", self)
	}
	allowed := map[string]bool{
		self:                         true,
		module + "/internal/release": true,
		module + "/internal/brand":   true,
	}
	forbidden := []string{"net", "net/http", "os/exec", "runtime/cgo", "plugin", "os/signal"}
	usesRelease := false
	for _, line := range list("-deps", "-f", "{{.ImportPath}}|{{.Standard}}", ".") {
		path, std, _ := strings.Cut(line, "|")
		if path == module+"/internal/release" {
			usesRelease = true
		}
		if std != "true" && !allowed[path] {
			t.Errorf("verifier depends on %s, want the standard library and internal/release only", path)
		}
		for _, f := range forbidden {
			if path == f {
				t.Errorf("verifier build graph holds %s", path)
			}
		}
	}
	if !usesRelease {
		t.Errorf("verifier does not use internal/release (S23 Verify), want it as the one verification path")
	}
	if cgo := list("-f", "{{len .CgoFiles}}", "."); cgo[0] != "0" {
		t.Errorf("verifier has %s cgo files", cgo[0])
	}
}
