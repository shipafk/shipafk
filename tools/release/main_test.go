package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/release"
)

const testTag = "v1.2.3"

// newKey returns a throwaway release key pair: the public key as the brand constant holds
// it, and the private key as a PEM file.
func newKey(t *testing.T) (public, pemPath string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pemPath = filepath.Join(t.TempDir(), "key.pem")
	writeFile(t, pemPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	return base64.StdEncoding.EncodeToString(pub), pemPath
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func entriesFor(t *testing.T, goos string) []entry {
	t.Helper()
	exe := ""
	if goos == "windows" {
		exe = ".exe"
	}
	return []entry{{brand.DaemonBinary + exe, []byte("daemon " + goos)}, {brand.CLIBinary + exe, []byte("cli " + goos)}}
}

// writeSums writes SHA256SUMS over the files of dir that a release lists.
func writeSums(t *testing.T, dir string) {
	t.Helper()
	names, err := assetNames()
	if err != nil {
		t.Fatal(err)
	}
	sums, err := sumList(dir, names)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, release.SumsName), sums)
}

// signedDir is a complete release of small stand-in files, signed with a new key.
func signedDir(t *testing.T) (dir, public, pemPath string) {
	t.Helper()
	public, pemPath = newKey(t)
	dir = t.TempDir()
	var sh, ps1 bytes.Buffer
	for _, p := range platforms {
		verifier, err := release.VerifierName(p.os, p.arch)
		if err != nil {
			t.Fatal(err)
		}
		data := []byte("verifier " + p.os + p.arch)
		writeFile(t, filepath.Join(dir, verifier), data)
		w := &sh
		if p.os == "windows" {
			w = &ps1
		}
		fmt.Fprintf(w, "pin '%x'\n", sha256.Sum256(data))
		archive, err := pack(p.os, entriesFor(t, p.os))
		if err != nil {
			t.Fatal(err)
		}
		name, err := release.ArchiveName(p.os, p.arch)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, name), archive)
	}
	writeFile(t, filepath.Join(dir, installSh), sh.Bytes())
	writeFile(t, filepath.Join(dir, installPs1), ps1.Bytes())
	writeFile(t, filepath.Join(dir, licenceName), []byte("licence\n"))
	writeFile(t, filepath.Join(dir, thirdPartyName), []byte("third party\n"))
	writeSums(t, dir)
	if err := sign(public, pemPath, filepath.Join(dir, release.SumsName), nil); err != nil {
		t.Fatal(err)
	}
	return dir, public, pemPath
}

// draft serves the files of dir as the assets of the draft.
func draft(t *testing.T, public, dir string) tools {
	t.Helper()
	return tools{publicKey: public, download: func(_, dest string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			data, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dest, e.Name()), data, 0o600); err != nil {
				return err
			}
		}
		return nil
	}}
}

// refused runs verify and requires that it fails and prints no publish command.
func refused(t *testing.T, tl tools, want string) {
	t.Helper()
	var out, diag bytes.Buffer
	if code := run(tl, []string{"verify", testTag}, nil, &out, &diag); code == 0 {
		t.Fatal("verify accepted the draft")
	}
	if out.Len() != 0 {
		t.Errorf("verify printed %q for a refused draft", out.String())
	}
	if !strings.Contains(diag.String(), want) {
		t.Errorf("diagnostic %q does not contain %q", diag.String(), want)
	}
}

func TestF37_3_sameInputGivesTheSameArchiveBytes(t *testing.T) {
	for _, goos := range []string{"linux", "darwin", "windows"} {
		entries := entriesFor(t, goos)
		first, err := pack(goos, entries)
		if err != nil {
			t.Fatal(err)
		}
		reversed := slices.Clone(entries)
		slices.Reverse(reversed)
		second, err := pack(goos, reversed)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(first, second) {
			t.Errorf("%s: the same input gives different bytes", goos)
		}
		// The updater's own unpacking accepts it.
		if err := release.Extract(goos, first, t.TempDir()); err != nil {
			t.Errorf("%s: %v", goos, err)
		}
	}
}

func TestF37_3_buildFlagsAreFixed(t *testing.T) {
	args := buildArgs("host/mod", "1.2.3", "out", "./cmd/cli")
	for _, want := range []string{"-trimpath", "-buildvcs=false", "-mod=readonly", "-s -w -X host/mod/internal/version.Version=1.2.3"} {
		if !slices.Contains(args, want) {
			t.Errorf("build arguments lack %q: %v", want, args)
		}
	}
	env := buildEnv("1.2.3", platform{"linux", "arm64"})
	for _, want := range []string{"GOTOOLCHAIN=go1.2.3", "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0", "GOFLAGS=", "GOWORK=off"} {
		if !slices.Contains(env, want) {
			t.Errorf("build environment lacks %q: %v", want, env)
		}
	}
}

func TestF37_3_verifyAcceptsACompleteSignedDraft(t *testing.T) {
	dir, public, _ := signedDir(t)
	for tag, want := range map[string]string{
		testTag:       "gh release edit v1.2.3 --draft=false --latest\n",
		"v1.2.3-rc.1": "gh release edit v1.2.3-rc.1 --draft=false --prerelease\n",
	} {
		var out, diag bytes.Buffer
		if code := run(draft(t, public, dir), []string{"verify", tag}, nil, &out, &diag); code != 0 {
			t.Fatalf("%s: verify failed: %s", tag, diag.String())
		}
		if !strings.Contains(out.String(), want) {
			t.Errorf("%s: output %q lacks %q", tag, out.String(), want)
		}
	}
}

func TestF37_3_verifyRefusesAChangedArchive(t *testing.T) {
	dir, public, _ := signedDir(t)
	name, err := release.ArchiveName("linux", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	entries := entriesFor(t, "linux")
	entries[0].data = []byte("changed")
	changed, err := pack("linux", entries)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, name), changed)
	refused(t, draft(t, public, dir), release.SignatureCheckFailed)
}

func TestF37_3_verifyRefusesAChangedList(t *testing.T) {
	dir, public, _ := signedDir(t)
	// The list follows a changed file, under the signature of the old list.
	writeFile(t, filepath.Join(dir, licenceName), []byte("other licence\n"))
	writeSums(t, dir)
	refused(t, draft(t, public, dir), release.SignatureCheckFailed)
}

func TestF37_3_verifyRefusesAForeignKey(t *testing.T) {
	dir, public, _ := signedDir(t)
	foreign, foreignPem := newKey(t)
	if err := sign(foreign, foreignPem, filepath.Join(dir, release.SumsName), nil); err != nil {
		t.Fatal(err)
	}
	refused(t, draft(t, public, dir), release.SignatureCheckFailed)
}

func TestF37_3_verifyRefusesAMissingOrExtraFile(t *testing.T) {
	names, err := assetNames()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range append([]string{release.SumsName, release.SigName}, names...) {
		dir, public, _ := signedDir(t)
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
		refused(t, draft(t, public, dir), name+" is missing")
	}
	dir, public, _ := signedDir(t)
	writeFile(t, filepath.Join(dir, "extra"), []byte("x"))
	refused(t, draft(t, public, dir), "does not belong")
}

func TestF37_3_verifyRefusesASignedListThatLacksALicence(t *testing.T) {
	dir, public, pemPath := signedDir(t)
	sumsPath := filepath.Join(dir, release.SumsName)
	var kept []string
	for _, line := range strings.SplitAfter(string(readFile(t, sumsPath)), "\n") {
		if !strings.HasSuffix(line, "  "+thirdPartyName+"\n") {
			kept = append(kept, line)
		}
	}
	writeFile(t, sumsPath, []byte(strings.Join(kept, "")))
	if err := sign(public, pemPath, sumsPath, nil); err != nil {
		t.Fatal(err)
	}
	refused(t, draft(t, public, dir), thirdPartyName)
}

func TestF37_3_verifyRefusesAnInstallerWithoutThePins(t *testing.T) {
	dir, public, pemPath := signedDir(t)
	writeFile(t, filepath.Join(dir, installSh), []byte("no pins\n"))
	writeSums(t, dir)
	if err := sign(public, pemPath, filepath.Join(dir, release.SumsName), nil); err != nil {
		t.Fatal(err)
	}
	refused(t, draft(t, public, dir), "does not pin")
}

func TestF37_3_verifyWithoutAReleaseKeyDownloadsNothing(t *testing.T) {
	refused(t, tools{download: func(string, string) error {
		t.Error("downloaded without a key")
		return nil
	}}, "release public key")
}

func TestF37_3_signRefusesAKeyThatTheProgramsDoNotAccept(t *testing.T) {
	dir, public, _ := signedDir(t)
	_, foreignPem := newKey(t)
	sumsPath := filepath.Join(dir, release.SumsName)
	before := readFile(t, filepath.Join(dir, release.SigName))
	if err := sign(public, foreignPem, sumsPath, nil); err == nil {
		t.Fatal("sign accepted a foreign key")
	}
	if !bytes.Equal(before, readFile(t, filepath.Join(dir, release.SigName))) {
		t.Error("a refused sign changed the signature")
	}
}

func TestF37_3_signReadsTheKeyFromStandardInput(t *testing.T) {
	dir, public, pemPath := signedDir(t)
	in := bytes.NewReader(readFile(t, pemPath))
	if err := sign(public, "-", filepath.Join(dir, release.SumsName), in); err != nil {
		t.Fatal(err)
	}
	if err := check(public, dir); err != nil {
		t.Fatal(err)
	}
}

func TestF37_3_signDoesNotQuoteABadKey(t *testing.T) {
	dir, public, _ := signedDir(t)
	const marked = "MARKED-KEY-MATERIAL"
	var out, diag bytes.Buffer
	code := run(tools{publicKey: public}, []string{"sign", "-key", "-", filepath.Join(dir, release.SumsName)},
		strings.NewReader(marked), &out, &diag)
	if code == 0 {
		t.Fatal("sign accepted a text that is no key")
	}
	if strings.Contains(out.String()+diag.String(), marked) {
		t.Error("the output quotes the key input")
	}
}

func TestF37_3_aTagThatIsNoVersionIsRefused(t *testing.T) {
	for _, tag := range []string{"", "latest", "v1.2", "v1.2.3;id", "../v1.2.3", "v1.2.3+build"} {
		if checkTag(tag) == nil {
			t.Errorf("tag %q accepted", tag)
		}
	}
}
