// Command release builds, signs and checks the files of a release. docs/releasing.md says
// when to run each step.
//
//	go run ./tools/release build -tag v1.2.3 -out dist   build every file but the signature
//	go run ./tools/release sign -key FILE SHA256SUMS     write SHA256SUMS.sig beside the list
//	go run ./tools/release verify v1.2.3                 check the draft, print how to publish it
//
// The same commit and tag give the same bytes on any machine. The private key is read by
// sign alone; it is never written, printed or sent anywhere. Nothing here publishes.
package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/release"
)

// The licence files of the repository. They are assets beside the archives.
const (
	licenceName    = "LICENSE"
	thirdPartyName = "THIRD-PARTY-LICENSES.txt"
)

// The installers, as product/gen writes them.
const (
	installSh  = "install.sh"
	installPs1 = "install.ps1"
)

type platform struct{ os, arch string }

var platforms = []platform{
	{"linux", "amd64"}, {"linux", "arm64"},
	{"darwin", "amd64"}, {"darwin", "arm64"},
	{"windows", "amd64"}, {"windows", "arm64"},
}

// entry is one file inside an archive.
type entry struct {
	name string
	data []byte
}

// tools is what verify needs from outside; tests replace it.
type tools struct {
	publicKey string
	// download puts every asset of the release of tag into dir.
	download func(tag, dir string) error
}

func main() {
	t := tools{publicKey: brand.ReleasePublicKey, download: ghDownload}
	os.Exit(run(t, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

const usage = "usage: release build -tag TAG -out DIR | release sign -key FILE SHA256SUMS | release verify TAG"

func run(t tools, args []string, in io.Reader, out, diag io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(diag, usage)
		return 2
	}
	var err error
	flags := flag.NewFlagSet("release "+args[0], flag.ContinueOnError)
	flags.SetOutput(diag)
	switch args[0] {
	case "build":
		tag := flags.String("tag", "", "release tag, such as v1.2.3")
		dir := flags.String("out", "", "new or empty directory for the files")
		if flags.Parse(args[1:]) != nil || *tag == "" || *dir == "" || flags.NArg() != 0 {
			fmt.Fprintln(diag, usage)
			return 2
		}
		err = build(t.publicKey, *tag, *dir)
	case "sign":
		key := flags.String("key", "", "PEM file with the Ed25519 private key, - for standard input")
		if flags.Parse(args[1:]) != nil || *key == "" || flags.NArg() != 1 {
			fmt.Fprintln(diag, usage)
			return 2
		}
		err = sign(t.publicKey, *key, flags.Arg(0), in)
	case "verify":
		if flags.Parse(args[1:]) != nil || flags.NArg() != 1 {
			fmt.Fprintln(diag, usage)
			return 2
		}
		err = verify(t, flags.Arg(0), out)
	default:
		fmt.Fprintln(diag, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(diag, "release:", err)
		return 1
	}
	return 0
}

// checkTag refuses what the updater could not read as a version. It also keeps the tag
// free of characters that would mean something to a shell or in a path.
func checkTag(tag string) error {
	_, err := release.Compare(tag, tag)
	return err
}

func checkKey(publicKey string) (ed25519.PublicKey, error) {
	key, err := base64.StdEncoding.Strict().DecodeString(publicKey)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("this checkout has no release public key; set release_public_key in product.json and regenerate")
	}
	return ed25519.PublicKey(key), nil
}

// assetNames is every file of a release that SHA256SUMS lists, sorted.
func assetNames() ([]string, error) {
	names := []string{licenceName, thirdPartyName, installSh, installPs1}
	for _, p := range platforms {
		a, err := release.ArchiveName(p.os, p.arch)
		if err != nil {
			return nil, err
		}
		v, err := release.VerifierName(p.os, p.arch)
		if err != nil {
			return nil, err
		}
		names = append(names, a, v)
	}
	slices.Sort(names)
	return names, nil
}

// pack returns the release archive for goos: a zip on Windows, a tar.gz elsewhere. Entries
// are sorted by name and carry fixed times, modes and owners, so the bytes depend on the
// names, the contents and the Go version that compresses them, and on nothing else.
func pack(goos string, entries []entry) ([]byte, error) {
	entries = slices.Clone(entries)
	slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(a.name, b.name) })
	var buf bytes.Buffer
	if goos == "windows" {
		zw := zip.NewWriter(&buf)
		for _, e := range entries {
			// 1980 is the first year that a zip can name.
			h := &zip.FileHeader{Name: e.name, Method: zip.Deflate, Modified: time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)}
			h.SetMode(0o755)
			w, err := zw.CreateHeader(h)
			if err != nil {
				return nil, err
			}
			if _, err := w.Write(e.data); err != nil {
				return nil, err
			}
		}
		if err := zw.Close(); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}
	// The gzip header stays empty: no name and no time.
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{
			Typeflag: tar.TypeReg, Name: e.name, Size: int64(len(e.data)), Mode: 0o755,
			ModTime: time.Unix(0, 0).UTC(), Format: tar.FormatUSTAR,
		}
		if err := tw.WriteHeader(h); err != nil {
			return nil, err
		}
		if _, err := tw.Write(e.data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// sumList returns the SHA256SUMS lines of the named files of dir, in the order given.
func sumList(dir string, names []string) ([]byte, error) {
	var out bytes.Buffer
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&out, "%x  %s\n", sha256.Sum256(data), name)
	}
	return out.Bytes(), nil
}

// emptyDir creates dir, or accepts it when it holds nothing.
func emptyDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf("%s is not empty", dir)
	}
	return nil
}

// command runs a program with env added to this process's and returns its standard output.
func command(dir string, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", name, args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// buildEnv pins everything of the environment that changes what the compiler writes.
func buildEnv(goVersion string, p platform) []string {
	return []string{
		"GOTOOLCHAIN=go" + goVersion,
		"GOOS=" + p.os,
		"GOARCH=" + p.arch,
		"CGO_ENABLED=0",
		"GOAMD64=v1",
		"GOARM64=v8.0",
		"GOFLAGS=",
		"GOEXPERIMENT=",
		"GOFIPS140=off",
		"GOWORK=off",
	}
}

// buildArgs are the fixed flags of a release program. No VCS stamp, so that a build from a
// copy of the sources gives the same bytes as one from a clone.
func buildArgs(module, version, out, pkg string) []string {
	return []string{
		"build", "-mod=readonly", "-trimpath", "-buildvcs=false",
		"-ldflags", "-s -w -X " + module + "/internal/version.Version=" + version,
		"-o", out, pkg,
	}
}

// build writes every file of the release of tag but the signature into dir. It runs in the
// root of the repository, with the product submodule checked out.
func build(publicKey, tag, dir string) error {
	if err := checkTag(tag); err != nil {
		return err
	}
	if _, err := checkKey(publicKey); err != nil {
		return err
	}
	out, err := command("", nil, "go", "env", "GOMOD")
	if err != nil {
		return err
	}
	gomodPath := strings.TrimSpace(string(out))
	if gomodPath == "" || gomodPath == os.DevNull {
		return errors.New("run this inside the module")
	}
	root := filepath.Dir(gomodPath)
	if out, err = command(root, nil, "go", "mod", "edit", "-json"); err != nil {
		return err
	}
	var gomod struct {
		Module struct{ Path string }
		Go     string
	}
	if err := json.Unmarshal(out, &gomod); err != nil {
		return fmt.Errorf("reading go.mod: %w", err)
	}
	// This program compresses the archives, so it needs the same Go as the compiler.
	if running, _, _ := strings.Cut(runtime.Version(), " "); running != "go"+gomod.Go {
		return fmt.Errorf("running %s, go.mod asks for go%s; run again with GOTOOLCHAIN=go%s", running, gomod.Go, gomod.Go)
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err := emptyDir(dir); err != nil {
		return err
	}
	work, err := os.MkdirTemp("", "release-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)

	version := strings.TrimPrefix(tag, "v")
	var pins []string
	for _, p := range platforms {
		exe := ""
		if p.os == "windows" {
			exe = ".exe"
		}
		bin := filepath.Join(work, p.os+"_"+p.arch)
		compile := func(out, pkg string) error {
			_, err := command(root, buildEnv(gomod.Go, p), "go", buildArgs(gomod.Module.Path, version, out, pkg)...)
			if err != nil {
				return fmt.Errorf("%s/%s: %w", p.os, p.arch, err)
			}
			return nil
		}
		var entries []entry
		for _, program := range []struct{ name, pkg string }{
			{brand.CLIBinary + exe, "./cmd/cli"},
			{brand.DaemonBinary + exe, "./cmd/daemon"},
		} {
			path := filepath.Join(bin, program.name)
			if err := compile(path, program.pkg); err != nil {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			entries = append(entries, entry{program.name, data})
		}
		archive, err := pack(p.os, entries)
		if err != nil {
			return err
		}
		archiveName, err := release.ArchiveName(p.os, p.arch)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, archiveName), archive, 0o644); err != nil {
			return err
		}
		verifier, err := release.VerifierName(p.os, p.arch)
		if err != nil {
			return err
		}
		if err := compile(filepath.Join(dir, verifier), "./cmd/verify"); err != nil {
			return err
		}
		pins = append(pins, verifier)
	}
	if err := installers(root, work, dir, pins); err != nil {
		return err
	}
	for _, name := range []string{licenceName, thirdPartyName} {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			return err
		}
	}
	names, err := assetNames()
	if err != nil {
		return err
	}
	sums, err := sumList(dir, names)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, release.SumsName), sums, 0o644)
}

// installers writes install.sh and install.ps1 into dir, with the SHA-256 of each verifier
// of this release pinned in them.
func installers(root, work, dir string, verifiers []string) error {
	pins, err := sumList(dir, verifiers)
	if err != nil {
		return err
	}
	pinFile := filepath.Join(work, "verifier-sums")
	if err := os.WriteFile(pinFile, pins, 0o644); err != nil {
		return err
	}
	gen := filepath.Join(work, "gen")
	if err := os.Mkdir(gen, 0o755); err != nil {
		return err
	}
	if _, err := command(root, []string{"GOFLAGS="}, "go", "run", "./product/gen", "-repo", "core", "-out", gen, "-verifier-sums", pinFile); err != nil {
		return err
	}
	for _, name := range []string{installSh, installPs1} {
		data, err := os.ReadFile(filepath.Join(gen, "install", name))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// privateKey reads an unencrypted PKCS #8 PEM key. Its errors never quote what was read.
func privateKey(path string, stdin io.Reader) (ed25519.PrivateKey, error) {
	var data []byte
	var err error
	if path == "-" {
		data, err = io.ReadAll(io.LimitReader(stdin, 1<<16))
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, fmt.Errorf("reading the key: %w", err)
	}
	bad := errors.New("the key is not an unencrypted Ed25519 private key in PEM form")
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, bad
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, bad
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, bad
	}
	return key, nil
}

// sign writes the raw 64-byte signature of the list at sumsPath beside it. A key that the
// programs of this checkout would not accept is refused.
func sign(publicKey, keyPath, sumsPath string, stdin io.Reader) error {
	want, err := checkKey(publicKey)
	if err != nil {
		return err
	}
	if filepath.Base(sumsPath) != release.SumsName {
		return fmt.Errorf("the file to sign is called %s", release.SumsName)
	}
	sums, err := os.ReadFile(sumsPath)
	if err != nil {
		return err
	}
	key, err := privateKey(keyPath, stdin)
	if err != nil {
		return err
	}
	if !want.Equal(key.Public()) {
		return errors.New("this key does not belong to the release public key of this checkout")
	}
	return os.WriteFile(filepath.Join(filepath.Dir(sumsPath), release.SigName), ed25519.Sign(key, sums), 0o644)
}

// check accepts dir only when it holds exactly the files of one release, each listed in a
// SHA256SUMS signed with publicKey. It uses the checks of the updater and the installers.
func check(publicKey, dir string) error {
	names, err := assetNames()
	if err != nil {
		return err
	}
	allowed := append([]string{release.SumsName, release.SigName}, names...)
	present, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range present {
		if !e.Type().IsRegular() || !slices.Contains(allowed, e.Name()) {
			return fmt.Errorf("%q does not belong to a release", e.Name())
		}
	}
	files := map[string][]byte{}
	for _, name := range allowed {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("%s is missing or cannot be read: %w", name, err)
		}
		files[name] = data
	}
	sums, sig := files[release.SumsName], files[release.SigName]
	for _, name := range names {
		if err := release.Verify(publicKey, sums, sig, name, files[name]); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if n := bytes.Count(sums, []byte("\n")); n != len(names) {
		return fmt.Errorf("%s has %d lines, a release has %d files", release.SumsName, n, len(names))
	}
	for _, p := range platforms {
		if err := checkPlatform(publicKey, p, sums, sig, files); err != nil {
			return fmt.Errorf("%s/%s: %w", p.os, p.arch, err)
		}
	}
	return nil
}

// checkPlatform unpacks the archive as the updater does, and checks that the installer of
// this system pins the verifier of this release.
func checkPlatform(publicKey string, p platform, sums, sig []byte, files map[string][]byte) error {
	name, err := release.ArchiveName(p.os, p.arch)
	if err != nil {
		return err
	}
	dest, err := os.MkdirTemp("", "release-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dest)
	if err := release.VerifyAndExtract(publicKey, sums, sig, p.os, p.arch, files[name], dest); err != nil {
		return err
	}
	verifier, err := release.VerifierName(p.os, p.arch)
	if err != nil {
		return err
	}
	installer := installSh
	if p.os == "windows" {
		installer = installPs1
	}
	pin := fmt.Sprintf("'%x'", sha256.Sum256(files[verifier]))
	if !bytes.Contains(files[installer], []byte(pin)) {
		return fmt.Errorf("%s does not pin %s", installer, verifier)
	}
	return nil
}

// ghDownload fetches the assets with GitHub's command line tool, which can read a draft.
func ghDownload(tag, dir string) error {
	_, err := command("", nil, "gh", "release", "download", tag, "--dir", dir)
	return err
}

// verify downloads the release of tag, checks it and prints the command that publishes it.
func verify(t tools, tag string, out io.Writer) error {
	if err := checkTag(tag); err != nil {
		return err
	}
	if _, err := checkKey(t.publicKey); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "release-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := t.download(tag, dir); err != nil {
		return err
	}
	if err := check(t.publicKey, dir); err != nil {
		return err
	}
	// A pre-release must not become the latest release, which the installers and the
	// updater take.
	latest := "--latest"
	if strings.Contains(tag, "-") {
		latest = "--prerelease"
	}
	fmt.Fprintf(out, "The draft of %s is complete and its signature is good. Publish it with:\n\n  gh release edit %s --draft=false %s\n", tag, tag, latest)
	return nil
}
