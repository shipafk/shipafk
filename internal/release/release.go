// Package release verifies signed releases, unpacks release archives, orders release
// versions and swaps installed binaries (F-05). It downloads nothing and logs nothing.
package release

import (
	"cmp"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"runtime"
	"strings"

	"github.com/shipafk/shipafk/internal/brand"
)

// SignatureCheckFailed is the exact text of every verification failure (SPEC F-05 AC3).
const SignatureCheckFailed = "Signature check failed"

// SumsName and SigName are the per-tag checksum list and its detached Ed25519 signature.
const (
	SumsName = "SHA256SUMS"
	SigName  = "SHA256SUMS.sig"
)

// sigError is the user-facing text fixed by SPEC F-05 AC3, shown verbatim and never wrapped,
// hence its capital letter.
type sigError struct{}

func (sigError) Error() string { return SignatureCheckFailed }

var (
	// ErrSignatureCheckFailed is matched by every Verify and VerifyAndExtract verification failure.
	ErrSignatureCheckFailed error = sigError{}
	// ErrDowngrade is returned by CheckUpgrade when the next version is older than the current one.
	ErrDowngrade = errors.New("release: downgrade refused")
)

// asideSuffix names the old binary that Replace moves aside on Windows.
const asideSuffix = ".old"

func checkPlatform(goos, goarch string) error {
	switch goos + "/" + goarch {
	case "linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64", "windows/amd64", "windows/arm64":
		return nil
	}
	return fmt.Errorf("release: unsupported platform %q/%q", goos, goarch)
}

// ArchiveName is the release archive for a supported OS and architecture.
func ArchiveName(goos, goarch string) (string, error) {
	if err := checkPlatform(goos, goarch); err != nil {
		return "", err
	}
	ext := ".tar.gz"
	if goos == "windows" {
		ext = ".zip"
	}
	return brand.CLIBinary + "_" + goos + "_" + goarch + ext, nil
}

// VerifierName is the static verifier asset for a supported OS and architecture.
func VerifierName(goos, goarch string) (string, error) {
	if err := checkPlatform(goos, goarch); err != nil {
		return "", err
	}
	name := brand.CLIBinary + "-verify_" + goos + "_" + goarch
	if goos == "windows" {
		name += ".exe"
	}
	return name, nil
}

// Verify checks sig (raw 64-byte Ed25519 signature) over sums with publicKey (Base64 of the
// raw 32-byte key), then that the SHA-256 of archive equals the sums line for name.
// An empty or malformed key fails like a bad signature: verification never gets skipped.
func Verify(publicKey string, sums, sig []byte, name string, archive []byte) error {
	key, err := base64.StdEncoding.Strict().DecodeString(publicKey)
	if err != nil || len(key) != ed25519.PublicKeySize || len(sig) != ed25519.SignatureSize ||
		!ed25519.Verify(ed25519.PublicKey(key), sums, sig) {
		return ErrSignatureCheckFailed
	}
	want, ok := sumFor(sums, name)
	if !ok || sha256.Sum256(archive) != want {
		return ErrSignatureCheckFailed
	}
	return nil
}

// sumFor returns the hash of the one sums line naming name. Every line must read
// "<64 lowercase hex>  <name>"; a malformed line or a name listed twice fails the whole file.
func sumFor(sums []byte, name string) (sum [sha256.Size]byte, ok bool) {
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSuffix(string(sums), "\n"), "\n") {
		h, n, cut := strings.Cut(line, "  ")
		if !cut || len(h) != 2*sha256.Size || strings.TrimLeft(h, "0123456789abcdef") != "" ||
			n == "" || strings.ContainsFunc(n, func(r rune) bool { return r <= ' ' || r == 0x7f }) || seen[n] {
			return sum, false
		}
		seen[n] = true
		if n == name {
			if _, err := hex.Decode(sum[:], []byte(h)); err != nil {
				return sum, false
			}
			ok = true
		}
	}
	return sum, ok
}

// VerifyAndExtract verifies archive as ArchiveName(goos, goarch) and only then extracts it into dest.
func VerifyAndExtract(publicKey string, sums, sig []byte, goos, goarch string, archive []byte, dest string) error {
	name, err := ArchiveName(goos, goarch)
	if err != nil {
		return err
	}
	if err := Verify(publicKey, sums, sig, name, archive); err != nil {
		return err
	}
	return Extract(goos, archive, dest)
}

// semver is a release tag: SemVer 2.0.0 core and pre-release, an optional leading "v", no build metadata.
var semver = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)` +
	`(?:-((?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*))?$`)

// Compare orders two release tags (^v?X.Y.Z(-pre)?$) by semantic version precedence.
func Compare(a, b string) (int, error) {
	ma, mb := semver.FindStringSubmatch(a), semver.FindStringSubmatch(b)
	if ma == nil {
		return 0, fmt.Errorf("release: malformed version tag %q", a)
	}
	if mb == nil {
		return 0, fmt.Errorf("release: malformed version tag %q", b)
	}
	for i := 1; i <= 3; i++ {
		if c := compareNum(ma[i], mb[i]); c != 0 {
			return c, nil
		}
	}
	return comparePre(ma[4], mb[4]), nil
}

// compareNum orders decimal strings without leading zeros, of any length.
func compareNum(a, b string) int {
	return cmp.Or(cmp.Compare(len(a), len(b)), strings.Compare(a, b))
}

func comparePre(a, b string) int {
	switch {
	case a == b:
		return 0
	case a == "":
		return 1
	case b == "":
		return -1
	}
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		an := strings.TrimLeft(as[i], "0123456789") == ""
		bn := strings.TrimLeft(bs[i], "0123456789") == ""
		var c int
		switch {
		case an && bn:
			c = compareNum(as[i], bs[i])
		case an:
			c = -1
		case bn:
			c = 1
		default:
			c = strings.Compare(as[i], bs[i])
		}
		if c != 0 {
			return c
		}
	}
	return cmp.Compare(len(as), len(bs))
}

// CheckUpgrade refuses with ErrDowngrade a next version older than current.
func CheckUpgrade(current, next string) error {
	c, err := Compare(current, next)
	if err != nil {
		return err
	}
	if c > 0 {
		return ErrDowngrade
	}
	return nil
}

// Replace atomically puts the file staged in place of target; staged must sit in target's
// directory. Unix renames over target. Windows cannot replace a running executable, so the
// old target is renamed aside first (removed by CleanupAside at the next start) and put
// back if the swap fails.
func Replace(target, staged string) error {
	if runtime.GOOS != "windows" {
		return os.Rename(staged, target)
	}
	aside := target + asideSuffix
	if err := CleanupAside(target); err != nil {
		return err
	}
	moved := true
	if err := os.Rename(target, aside); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		moved = false
	}
	if err := os.Rename(staged, target); err != nil {
		if moved {
			return errors.Join(err, os.Rename(aside, target))
		}
		return err
	}
	return nil
}

// CleanupAside removes what an earlier Replace of target left aside.
func CleanupAside(target string) error {
	if err := os.Remove(target + asideSuffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
