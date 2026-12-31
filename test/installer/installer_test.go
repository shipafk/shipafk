//go:build integration

package installer

// Shared harness of the installer tests (F-05 AC3, S40): builds cmd/verify (CGO_ENABLED=0) and the
// product repo's gen once, generates installers from a copy of product.json carrying a throwaway
// release key and verifier pins written through gen -verifier-sums, and serves a release from an
// httptest host that a fake curl (this test binary, re-executed) fetches from. Names are built at
// run time from the brand constants; keys are made at run time and never printed.

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/release"
	"github.com/shipafk/shipafk/internal/testkit"
)

const (
	failText = "Signature check failed"
	tag      = "v1.2.3"
	// fakeCurlEnv, set by the curl shim to the release host's URL, makes this binary act as curl.
	fakeCurlEnv = "INSTALLER_TEST_FAKE_CURL"
	// oldDaemonEnv makes this binary act as the already installed daemon: it only waits.
	oldDaemonEnv = "INSTALLER_TEST_OLD_DAEMON"
)

var (
	buildDir  string
	buildOnce sync.Once
	buildErr  error
	verifyBin string // the real verifier, built for this host
	genBin    string // the product repo's gen
)

func TestMain(m *testing.M) {
	if srv := os.Getenv(fakeCurlEnv); srv != "" {
		os.Exit(fakeCurl(srv, os.Args[1:]))
	}
	if os.Getenv(oldDaemonEnv) != "" {
		time.Sleep(time.Hour)
		os.Exit(0)
	}
	dir, err := os.MkdirTemp("", "installer-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	buildDir = dir
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// fakeCurl fetches the one https URL of a curl command line from the release host and writes it
// to the -o file; like curl -f it exits 22 when the host has no such file.
func fakeCurl(server string, args []string) int {
	var out, target string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-o":
			if i++; i < len(args) {
				out = args[i]
			}
		case a == "--proto" || a == "--proto-redir" || a == "--retry":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			target = a
		}
	}
	if out == "" || !strings.HasPrefix(target, "https://") {
		fmt.Fprintln(os.Stderr, "fake curl: want -o FILE and one https URL")
		return 2
	}
	resp, err := http.Get(server + "/?u=" + url.QueryEscape(target))
	if err != nil {
		return 7
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 22
	}
	f, err := os.Create(out)
	if err != nil {
		return 23
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		return 23
	}
	if err := f.Close(); err != nil {
		return 23
	}
	return 0
}

func exe(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// tools builds the verifier and gen once per test binary.
func tools(t *testing.T) {
	t.Helper()
	buildOnce.Do(func() {
		root := testkit.RepoRoot(t)
		verifyBin = filepath.Join(buildDir, exe("verify"))
		genBin = filepath.Join(buildDir, exe("gen"))
		for _, b := range []struct{ out, pkg string }{{verifyBin, "./cmd/verify"}, {genBin, "./product/gen"}} {
			cmd := exec.Command("go", "build", "-trimpath", "-o", b.out, b.pkg)
			cmd.Dir = root
			cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
			if out, err := cmd.CombinedOutput(); err != nil {
				buildErr = fmt.Errorf("go build %s: %v\n%s", b.pkg, err, out)
				return
			}
		}
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
}

func hexSum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func newKey(t *testing.T) (string, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(pub), priv
}

// verifierPairs are the six release platforms whose verifier gen -verifier-sums pins.
var verifierPairs = [][2]string{
	{"darwin", "amd64"}, {"darwin", "arm64"}, {"linux", "amd64"},
	{"linux", "arm64"}, {"windows", "amd64"}, {"windows", "arm64"},
}

// generate runs gen -repo core on a copy of product.json with release_public_key set to key
// (empty: none) and, when pins is not nil, -verifier-sums listing pins[goos/goarch]
// for every platform (a placeholder hash where pins has none). It returns the output directory.
func generate(t *testing.T, key string, pins map[string]string) string {
	t.Helper()
	tools(t)
	raw, err := os.ReadFile(filepath.Join(testkit.RepoRoot(t), "product", "product.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc["release_public_key"] = nil
	if key != "" {
		doc["release_public_key"] = key
	}
	if raw, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	dir, out := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "product.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"-repo", "core", "-out", out}
	if pins != nil {
		var sums strings.Builder
		for _, p := range verifierPairs {
			name, err := release.VerifierName(p[0], p[1])
			if err != nil {
				t.Fatal(err)
			}
			sum, ok := pins[p[0]+"/"+p[1]]
			if !ok {
				sum = hexSum([]byte("placeholder verifier " + p[0] + "/" + p[1]))
			}
			fmt.Fprintf(&sums, "%s  %s\n", sum, name)
		}
		file := filepath.Join(dir, "verifier-sums")
		if err := os.WriteFile(file, []byte(sums.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-verifier-sums", file)
	}
	cmd := exec.Command(genBin, args...)
	cmd.Dir = dir
	if outb, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("gen: %v\n%s", err, outb)
	}
	return out
}

// releaseHost serves release assets by their full https URL, as the installers request them,
// and records every URL asked for.
type releaseHost struct {
	srv   *httptest.Server
	mu    sync.Mutex
	files map[string][]byte
	asked []string
}

func newReleaseHost(t *testing.T) *releaseHost {
	t.Helper()
	h := &releaseHost{files: map[string][]byte{}}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := r.URL.Query().Get("u")
		h.mu.Lock()
		h.asked = append(h.asked, u)
		b, ok := h.files[u]
		h.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	t.Cleanup(h.srv.Close)
	h.files[brand.ReleaseAPIURL] = []byte(`{"url":"x","tag_name":"` + tag + `","name":"n"}`)
	return h
}

// put serves b as the release asset name of tag.
func (h *releaseHost) put(name string, b []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.files[brand.ReleaseDownloadURL+"/"+tag+"/"+name] = b
}

func (h *releaseHost) remove(name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.files, brand.ReleaseDownloadURL+"/"+tag+"/"+name)
}

func (h *releaseHost) requests() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.asked...)
}

// TestF05_A3_powershellInstallerVerifiesBeforeUnpacking checks install.ps1 statically: no pwsh
// here, so running it against a tampered release is a manual check (Windows runner or by hand).
func TestF05_A3_powershellInstallerVerifiesBeforeUnpacking(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(testkit.RepoRoot(t), "install", "install.ps1"))
	if err != nil {
		t.Fatal(err)
	}
	ps := string(b)
	if strings.Count(ps, "throw '"+failText+"'") != 2 {
		t.Errorf("install.ps1: want the verifier hash check and the verifier exit check each to throw exactly %q", failText)
	}
	order := []string{
		"if (-not $releaseKey -or -not $pin)",
		"Invoke-RestMethod",
		"Get-FileHash -Algorithm SHA256",
		"-key $releaseKey -sums",
		"if ($LASTEXITCODE -ne 0)",
		"Expand-Archive",
		"install @args",
	}
	at := -1
	for _, s := range order {
		i := strings.Index(ps, s)
		if i < 0 {
			t.Fatalf("install.ps1 lacks %q", s)
		}
		if i <= at {
			t.Errorf("install.ps1: %q comes before the step that must precede it", s)
		}
		at = i
	}
	if strings.Count(ps, "'amd64' = ''") != 1 || strings.Count(ps, "'arm64' = ''") != 1 {
		t.Errorf("tracked install.ps1 must pin no verifier, so it refuses to run")
	}
}

// The release process copy of install.ps1 pins the Windows verifiers named in -verifier-sums
// and embeds the release key.
func TestF05_A3_powershellInstallerPinsVerifierAndKey(t *testing.T) {
	key, _ := newKey(t)
	pins := map[string]string{
		"windows/amd64": hexSum([]byte("windows amd64 verifier")),
		"windows/arm64": hexSum([]byte("windows arm64 verifier")),
	}
	b, err := os.ReadFile(filepath.Join(generate(t, key, pins), "install", "install.ps1"))
	if err != nil {
		t.Fatal(err)
	}
	ps := string(b)
	for _, want := range []string{
		"$releaseKey = '" + key + "'",
		"'amd64' = '" + pins["windows/amd64"] + "'",
		"'arm64' = '" + pins["windows/arm64"] + "'",
	} {
		if !strings.Contains(ps, want) {
			t.Errorf("generated install.ps1 lacks a pinned value line (%d bytes searched)", len(ps))
		}
	}
}
