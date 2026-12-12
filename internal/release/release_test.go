package release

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
	"path/filepath"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
)

var pairs = [][2]string{
	{"linux", "amd64"}, {"linux", "arm64"},
	{"darwin", "amd64"}, {"darwin", "arm64"},
	{"windows", "amd64"}, {"windows", "arm64"},
}

// newKey makes a throwaway Ed25519 key at run time; never a committed key.
func newKey(t *testing.T) (string, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(pub), priv
}

func hexSum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// archiveName mirrors the asset contract with the brand constants (independent of ArchiveName).
func archiveName(goos, goarch string) string {
	ext := ".tar.gz"
	if goos == "windows" {
		ext = ".zip"
	}
	return brand.CLIBinary + "_" + goos + "_" + goarch + ext
}

// release is a signed fixture: every archive of the six pairs listed in SHA256SUMS.
type release struct {
	key      string
	priv     ed25519.PrivateKey
	archives map[string][]byte
	sums     []byte
	sig      []byte
}

func newRelease(t *testing.T) *release {
	t.Helper()
	r := &release{archives: map[string][]byte{}}
	r.key, r.priv = newKey(t)
	var b strings.Builder
	for _, p := range pairs {
		name := archiveName(p[0], p[1])
		a := makeArchive(t, p[0], pairEntries(p[0], p[1]))
		r.archives[name] = a
		fmt.Fprintf(&b, "%s  %s\n", hexSum(a), name)
	}
	r.sums = []byte(b.String())
	r.sig = ed25519.Sign(r.priv, r.sums)
	return r
}

// pairEntries gives every pair distinct binaries, so no two archives share a hash.
func pairEntries(goos, goarch string) []entry {
	cli, daemon := binNames(goos)
	return []entry{reg(cli, "cli for "+goos+"/"+goarch), reg(daemon, "daemon for "+goos+"/"+goarch)}
}

// resign returns sums signed with the release key (a signed but bad manifest).
func (r *release) resign(sums string) []byte { return ed25519.Sign(r.priv, []byte(sums)) }

func wantSigFailure(t *testing.T, err error, what string) {
	t.Helper()
	if !errors.Is(err, ErrSignatureCheckFailed) {
		t.Fatalf("%s: err = %v, want ErrSignatureCheckFailed", what, err)
	}
}

func wantExactText(t *testing.T, err error, what string) {
	t.Helper()
	wantSigFailure(t, err, what)
	if err.Error() != "Signature check failed" {
		t.Fatalf("%s: error text %q, want exactly %q", what, err.Error(), "Signature check failed")
	}
}

func TestF05_A3_goodSignatureAndHashAccepted(t *testing.T) {
	r := newRelease(t)
	for name, a := range r.archives {
		if err := Verify(r.key, r.sums, r.sig, name, a); err != nil {
			t.Errorf("Verify(%s): %v", name, err)
		}
	}
}

func TestF05_A3_primitiveTamperedArchiveManifestSignatureTruncatedWrongKeyRejected(t *testing.T) {
	r := newRelease(t)
	name := archiveName("linux", "amd64")
	good := r.archives[name]

	tampered := bytes.Clone(good)
	tampered[len(tampered)/2] ^= 0x01
	otherKey, _ := newKey(t)
	flipped := bytes.Clone(r.sig)
	flipped[0] ^= 0x80
	tamperedSums := strings.Replace(string(r.sums), hexSum(good), hexSum(tampered), 1)

	cases := []struct {
		name    string
		key     string
		sums    []byte
		sig     []byte
		archive []byte
	}{
		{"tampered archive", r.key, r.sums, r.sig, tampered},
		{"truncated archive", r.key, r.sums, r.sig, good[:len(good)-1]},
		{"archive of another pair", r.key, r.sums, r.sig, r.archives[archiveName("darwin", "amd64")]},
		{"tampered manifest hash", r.key, []byte(tamperedSums), r.sig, tampered},
		{"manifest with appended line", r.key, append(bytes.Clone(r.sums), []byte(hexSum(tampered)+"  extra\n")...), r.sig, good},
		{"manifest truncated", r.key, r.sums[:len(r.sums)-1], r.sig, good},
		{"signature bit flipped", r.key, r.sums, flipped, good},
		{"signature truncated", r.key, r.sums, r.sig[:ed25519.SignatureSize-1], good},
		{"signature extended", r.key, r.sums, append(bytes.Clone(r.sig), 0), good},
		{"signature empty", r.key, r.sums, nil, good},
		{"wrong key", otherKey, r.sums, r.sig, good},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := Verify(c.key, c.sums, c.sig, name, c.archive)
			wantExactText(t, err, c.name)
			if strings.Contains(err.Error(), c.key) || strings.Contains(err.Error(), r.key) {
				t.Fatalf("%s: error carries the key", c.name)
			}
		})
	}
}

func TestF05_A3_emptyOrMalformedKeyFailsClosed(t *testing.T) {
	r := newRelease(t)
	name := archiveName("linux", "arm64")
	raw, err := base64.StdEncoding.DecodeString(r.key)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]string{
		"empty (development build)": "",
		"brand constant when empty": brand.ReleasePublicKey,
		"not base64":                "!!not-base64!!",
		"31 bytes":                  base64.StdEncoding.EncodeToString(raw[:31]),
		"33 bytes":                  base64.StdEncoding.EncodeToString(append(bytes.Clone(raw), 0)),
		"hex instead of base64":     hex.EncodeToString(raw),
	}
	for label, key := range keys {
		if label == "brand constant when empty" && key != "" {
			continue
		}
		t.Run(label, func(t *testing.T) {
			wantSigFailure(t, Verify(key, r.sums, r.sig, name, r.archives[name]), label)
		})
	}
}

func TestF05_A3_sumsLineMissingDuplicateOrMalformedRejected(t *testing.T) {
	r := newRelease(t)
	name := archiveName("darwin", "arm64")
	a := r.archives[name]
	h := hexSum(a)
	other := archiveName("linux", "amd64")
	oh := hexSum(r.archives[other])
	bad := hexSum([]byte("not the archive"))

	cases := map[string]string{
		"missing line":                    oh + "  " + other + "\n",
		"empty manifest":                  "",
		"name is a prefix":                h + "  " + name + ".old\n",
		"name is a suffix":                h + "  x" + name + "\n",
		"name with directory":             h + "  dist/" + name + "\n",
		"duplicate identical lines":       h + "  " + name + "\n" + h + "  " + name + "\n",
		"duplicate good then bad":         h + "  " + name + "\n" + bad + "  " + name + "\n",
		"duplicate bad then good":         bad + "  " + name + "\n" + h + "  " + name + "\n",
		"uppercase hex":                   strings.ToUpper(h) + "  " + name + "\n",
		"63 hex digits":                   h[:63] + "  " + name + "\n",
		"65 hex digits":                   h + "0  " + name + "\n",
		"non-hex digit":                   "g" + h[1:] + "  " + name + "\n",
		"single space":                    h + " " + name + "\n",
		"tab separator":                   h + "\t" + name + "\n",
		"binary-mode marker":              h + " *" + name + "\n",
		"three spaces":                    h + "   " + name + "\n",
		"leading space":                   " " + h + "  " + name + "\n",
		"trailing space":                  h + "  " + name + " \n",
		"CRLF line end":                   h + "  " + name + "\r\n",
		"no name":                         h + "  \n",
		"malformed line beside good line": h + "  " + name + "\n" + "garbage\n",
	}
	for label, sums := range cases {
		t.Run(label, func(t *testing.T) {
			// Signed with the release key: the manifest itself is what is wrong.
			wantSigFailure(t, Verify(r.key, []byte(sums), r.resign(sums), name, a), label)
		})
	}
}

func TestF05_A3_exactTextSignatureCheckFailed(t *testing.T) {
	if ErrSignatureCheckFailed.Error() != "Signature check failed" {
		t.Fatalf("ErrSignatureCheckFailed = %q", ErrSignatureCheckFailed.Error())
	}
	r := newRelease(t)
	name := archiveName("windows", "amd64")
	tampered := bytes.Clone(r.archives[name])
	tampered[len(tampered)-30] ^= 0xff
	wantExactText(t, Verify(r.key, r.sums, r.sig, name, tampered), "Verify of a tampered release file")
	wantExactText(t, VerifyAndExtract(r.key, r.sums, r.sig, "windows", "amd64", tampered, t.TempDir()),
		"VerifyAndExtract of a tampered release file")
}

func TestF05_A3_verifyAndExtractGoodRelease(t *testing.T) {
	r := newRelease(t)
	for _, p := range pairs {
		t.Run(p[0]+"/"+p[1], func(t *testing.T) {
			_, dest := layout(t)
			if err := VerifyAndExtract(r.key, r.sums, r.sig, p[0], p[1], r.archives[archiveName(p[0], p[1])], dest); err != nil {
				t.Fatalf("VerifyAndExtract: %v", err)
			}
			assertExtracted(t, p[0], dest, pairEntries(p[0], p[1]))
		})
	}
}

func TestF05_A3_verifyBeforeAnyWrite(t *testing.T) {
	r := newRelease(t)
	goos, goarch := "linux", "amd64"
	cli, daemon := binNames(goos)
	hostile := makeArchive(t, goos, []entry{reg(cli, "a"), reg("../../"+daemon, "b")})
	unsigned := makeArchive(t, goos, []entry{reg(cli, "unsigned cli"), reg(daemon, "unsigned daemon")})
	otherKey, _ := newKey(t)

	t.Run("unsigned well-formed archive", func(t *testing.T) {
		root, dest := layout(t)
		wantExactText(t, VerifyAndExtract(r.key, r.sums, r.sig, goos, goarch, unsigned, dest), "unsigned archive")
		assertNothingWritten(t, root, dest)
	})
	t.Run("unsigned hostile archive fails on the signature, not on extraction", func(t *testing.T) {
		root, dest := layout(t)
		wantExactText(t, VerifyAndExtract(r.key, r.sums, r.sig, goos, goarch, hostile, dest), "hostile unsigned archive")
		assertNothingWritten(t, root, dest)
	})
	t.Run("wrong key", func(t *testing.T) {
		root, dest := layout(t)
		wantExactText(t, VerifyAndExtract(otherKey, r.sums, r.sig, goos, goarch, r.archives[archiveName(goos, goarch)], dest), "wrong key")
		assertNothingWritten(t, root, dest)
	})
	t.Run("empty key", func(t *testing.T) {
		root, dest := layout(t)
		wantSigFailure(t, VerifyAndExtract("", r.sums, r.sig, goos, goarch, r.archives[archiveName(goos, goarch)], dest), "empty key")
		assertNothingWritten(t, root, dest)
	})
	t.Run("signed hostile archive is still refused by extraction", func(t *testing.T) {
		sums := hexSum(hostile) + "  " + archiveName(goos, goarch) + "\n"
		root, dest := layout(t)
		err := VerifyAndExtract(r.key, []byte(sums), r.resign(sums), goos, goarch, hostile, dest)
		wantRefusal(t, err, "signed hostile archive")
		if errors.Is(err, ErrSignatureCheckFailed) {
			t.Fatalf("a correctly signed archive reported %v", err)
		}
		assertNothingWritten(t, root, dest)
	})
}

func TestF05_A3_releaseFileNamesForSixPairs(t *testing.T) {
	if SumsName != "SHA256SUMS" || SigName != "SHA256SUMS.sig" {
		t.Fatalf("SumsName, SigName = %q, %q", SumsName, SigName)
	}
	for _, p := range pairs {
		got, err := ArchiveName(p[0], p[1])
		if err != nil || got != archiveName(p[0], p[1]) {
			t.Errorf("ArchiveName(%s, %s) = %q, %v; want %q", p[0], p[1], got, err, archiveName(p[0], p[1]))
		}
		want := brand.CLIBinary + "-verify_" + p[0] + "_" + p[1]
		if p[0] == "windows" {
			want += ".exe"
		}
		got, err = VerifierName(p[0], p[1])
		if err != nil || got != want {
			t.Errorf("VerifierName(%s, %s) = %q, %v; want %q", p[0], p[1], got, err, want)
		}
	}
	for _, p := range [][2]string{{"linux", "386"}, {"windows", "arm"}, {"freebsd", "amd64"}, {"", ""}, {"Linux", "amd64"}} {
		if got, err := ArchiveName(p[0], p[1]); err == nil {
			t.Errorf("ArchiveName(%q, %q) = %q, want an error", p[0], p[1], got)
		}
		if got, err := VerifierName(p[0], p[1]); err == nil {
			t.Errorf("VerifierName(%q, %q) = %q, want an error", p[0], p[1], got)
		}
	}
}

func TestF05_A3_versionCompareAndTagFormat(t *testing.T) {
	less := [][2]string{
		{"1.2.3", "1.2.4"},
		{"1.2.3", "1.3.0"},
		{"1.9.0", "1.10.0"},
		{"1.2.3", "2.0.0"},
		{"1.2.3-rc.1", "1.2.3"},
		{"1.0.0-rc.2", "1.0.0-rc.10"},
		{"1.0.0-alpha", "1.0.0-beta"},
		{"0.0.0-dev", "0.0.1"},
		{"v1.2.3", "1.2.4"},
	}
	for _, c := range less {
		if got, err := Compare(c[0], c[1]); err != nil || got >= 0 {
			t.Errorf("Compare(%q, %q) = %d, %v; want < 0", c[0], c[1], got, err)
		}
		if got, err := Compare(c[1], c[0]); err != nil || got <= 0 {
			t.Errorf("Compare(%q, %q) = %d, %v; want > 0", c[1], c[0], got, err)
		}
	}
	for _, c := range [][2]string{{"v1.2.3", "1.2.3"}, {"1.2.3-rc.1", "v1.2.3-rc.1"}} {
		if got, err := Compare(c[0], c[1]); err != nil || got != 0 {
			t.Errorf("Compare(%q, %q) = %d, %v; want 0", c[0], c[1], got, err)
		}
	}
	for _, bad := range []string{"", "v", "1.2", "1.2.3.4", "V1.2.3", "1.2.3-", "1.2.3+build", " 1.2.3", "1.2.3 ", "1.a.3", "latest", "v1.2.3-rc 1"} {
		if _, err := Compare(bad, "1.0.0"); err == nil {
			t.Errorf("Compare(%q, ...) accepted a malformed tag", bad)
		}
		if _, err := Compare("1.0.0", bad); err == nil {
			t.Errorf("Compare(..., %q) accepted a malformed tag", bad)
		}
	}
}

func TestF05_A3_downgradeRefused(t *testing.T) {
	for _, c := range [][2]string{{"1.2.3", "1.2.2"}, {"v2.0.0", "1.9.9"}, {"1.2.3", "1.2.3-rc.1"}, {"1.10.0", "v1.9.0"}} {
		if err := CheckUpgrade(c[0], c[1]); !errors.Is(err, ErrDowngrade) {
			t.Errorf("CheckUpgrade(%q, %q) = %v, want ErrDowngrade", c[0], c[1], err)
		}
	}
	for _, c := range [][2]string{{"1.2.3", "1.2.4"}, {"0.0.0-dev", "1.0.0"}, {"1.2.3-rc.1", "v1.2.3"}} {
		if err := CheckUpgrade(c[0], c[1]); err != nil {
			t.Errorf("CheckUpgrade(%q, %q) = %v, want nil", c[0], c[1], err)
		}
	}
	if err := CheckUpgrade("1.2.3", "not-a-version"); err == nil {
		t.Errorf("CheckUpgrade accepted a malformed next version")
	}
}

func TestF05_A2_replaceSwapsBinaryAndCleansAside(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, brand.DaemonBinary)
	staged := filepath.Join(dir, "staged-new")
	if err := os.WriteFile(target, []byte("old"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, []byte("new"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Replace(target, staged); err != nil {
		t.Fatalf("Replace: %v", err)
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "new" {
		t.Fatalf("target after Replace = %q, %v; want the new bytes", b, err)
	}
	if _, err := os.Lstat(staged); !os.IsNotExist(err) {
		t.Fatalf("staged file still present after Replace: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := CleanupAside(target); err != nil {
			t.Fatalf("CleanupAside (run %d): %v", i+1, err)
		}
	}
	if got := dirNames(t, dir); len(got) != 1 || got[0] != brand.DaemonBinary {
		t.Fatalf("directory after cleanup holds %v, want only the target", got)
	}
}
