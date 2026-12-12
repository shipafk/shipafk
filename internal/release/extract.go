package release

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/shipafk/shipafk/internal/brand"
)

// maxFileSize caps the uncompressed size of each extracted file; tests lower it.
var maxFileSize int64 = 256 << 20

// maxTrailer caps what may follow the tar end marker inside the gzip stream (block padding).
const maxTrailer = 1 << 20

// binaryNames are the only two entries a release archive for goos may hold, at its top level.
func binaryNames(goos string) (cli, daemon string, err error) {
	switch goos {
	case "linux", "darwin":
		return brand.CLIBinary, brand.DaemonBinary, nil
	case "windows":
		return brand.CLIBinary + ".exe", brand.DaemonBinary + ".exe", nil
	}
	return "", "", fmt.Errorf("release: unsupported OS %q", goos)
}

// Extract unpacks a release archive for goos (zip on windows, tar.gz elsewhere) into the
// existing empty directory dest. The whole archive is read and checked before anything is
// written: exactly the two binaries as regular top-level files, each within the size cap.
// Files are created new (never overwritten) with mode 0755; a failed write removes them.
func Extract(goos string, archive []byte, dest string) error {
	cli, daemon, err := binaryNames(goos)
	if err != nil {
		return err
	}
	if err := checkEmptyDir(dest); err != nil {
		return err
	}
	files := map[string][]byte{cli: nil, daemon: nil}
	if goos == "windows" {
		err = readZip(archive, files)
	} else {
		err = readTarGz(archive, files)
	}
	if err != nil {
		return err
	}
	for name, b := range files {
		if b == nil {
			return fmt.Errorf("release: archive lacks %q", name)
		}
	}
	var written []string
	for _, name := range []string{cli, daemon} {
		p := filepath.Join(dest, name)
		if err := writeNew(p, files[name]); err != nil {
			for _, w := range written {
				_ = os.Remove(w)
			}
			return err
		}
		written = append(written, p)
	}
	return nil
}

func checkEmptyDir(dest string) error {
	fi, err := os.Lstat(dest)
	if err != nil {
		return fmt.Errorf("release: destination: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("release: destination %q is not a directory", dest)
	}
	des, err := os.ReadDir(dest)
	if err != nil {
		return fmt.Errorf("release: destination: %w", err)
	}
	if len(des) != 0 {
		return fmt.Errorf("release: destination %q is not empty", dest)
	}
	return nil
}

// take reads one regular-file entry into files, which holds the expected names (nil until seen).
func take(files map[string][]byte, name string, r io.Reader) error {
	b, ok := files[name]
	if !ok {
		return fmt.Errorf("release: unexpected archive entry %q", name)
	}
	if b != nil {
		return fmt.Errorf("release: duplicate archive entry %q", name)
	}
	b, err := io.ReadAll(io.LimitReader(r, maxFileSize+1))
	if err != nil {
		return fmt.Errorf("release: archive entry %q: %w", name, err)
	}
	if int64(len(b)) > maxFileSize {
		return fmt.Errorf("release: archive entry %q exceeds %d bytes", name, maxFileSize)
	}
	files[name] = b
	return nil
}

func readTarGz(archive []byte, files map[string][]byte) error {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return fmt.Errorf("release: not a tar.gz archive: %w", err)
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("release: bad tar.gz archive: %w", err)
		}
		if h.Typeflag != tar.TypeReg {
			return fmt.Errorf("release: archive entry %q is not a regular file", h.Name)
		}
		if err := take(files, h.Name, tr); err != nil {
			return err
		}
	}
	// Read to the end of the gzip stream so its length and CRC trailer get checked.
	n, err := io.Copy(io.Discard, io.LimitReader(gz, maxTrailer+1))
	if err != nil {
		return fmt.Errorf("release: bad tar.gz archive: %w", err)
	}
	if n > maxTrailer {
		return errors.New("release: data after the tar end marker")
	}
	return nil
}

func readZip(archive []byte, files map[string][]byte) error {
	zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return fmt.Errorf("release: not a zip archive: %w", err)
	}
	for _, f := range zr.File {
		if !f.Mode().IsRegular() {
			return fmt.Errorf("release: archive entry %q is not a regular file", f.Name)
		}
		rc, err := f.Open()
		if err != nil {
			return fmt.Errorf("release: archive entry %q: %w", f.Name, err)
		}
		err = take(files, f.Name, rc)
		_ = rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// writeNew creates path, which must not exist, holding b with mode 0755.
func writeNew(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return fmt.Errorf("release: %w", err)
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Chmod(0o755)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("release: %w", err)
	}
	return nil
}
