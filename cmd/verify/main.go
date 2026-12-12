// Command verify is the static release verifier the one-line installers pin by SHA-256 (F-05):
//
//	verify -key <base64> -sums SHA256SUMS -sig SHA256SUMS.sig ARCHIVE
//
// It exits 0 only when the raw 64-byte Ed25519 signature in -sig covers -sums under -key and
// the SHA-256 of ARCHIVE equals the -sums line naming ARCHIVE's base name. Any other outcome,
// bad usage included, prints exactly "Signature check failed" and exits 1. It reads only the
// three named files and writes nothing.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/shipafk/shipafk/internal/release"
)

func main() {
	if run(os.Args[1:]) != nil {
		fmt.Fprintln(os.Stderr, release.SignatureCheckFailed)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	key := fs.String("key", "", "Base64 of the raw 32-byte Ed25519 release public key")
	sumsPath := fs.String("sums", "", "SHA256SUMS file")
	sigPath := fs.String("sig", "", "raw 64-byte detached signature over SHA256SUMS")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *sumsPath == "" || *sigPath == "" || fs.NArg() != 1 {
		return errors.New("usage")
	}
	archivePath := fs.Arg(0)
	sums, err := os.ReadFile(*sumsPath)
	if err != nil {
		return err
	}
	sig, err := os.ReadFile(*sigPath)
	if err != nil {
		return err
	}
	archive, err := os.ReadFile(archivePath)
	if err != nil {
		return err
	}
	// An empty or malformed key fails inside Verify: verification is never skipped.
	return release.Verify(*key, sums, sig, filepath.Base(archivePath), archive)
}
