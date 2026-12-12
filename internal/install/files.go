package install

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// binaryPair is one binary to place: the copy to read and where it goes.
type binaryPair struct{ src, dst string }

// placeBinaries copies every src to a temporary file beside its dst, calls beforeSwap (which
// stops the running service) once all copies are complete, and then renames each copy over
// its dst. A failure before the renames leaves every dst as it was and removes the copies.
// A pair whose src already is dst (the installed CLI running install again) is left alone.
// ponytail: the renames are not one transaction; if the second fails after the first
// succeeded, the first stays replaced. Roll back with rename-aside as internal/update does if that matters.
func placeBinaries(pairs []binaryPair, beforeSwap func() error) error {
	staged := make([]string, len(pairs))
	defer func() {
		for _, t := range staged {
			if t != "" {
				os.Remove(t)
			}
		}
	}()
	for i, p := range pairs {
		if same(p.src, p.dst) {
			continue
		}
		t, err := copyBeside(p.src, p.dst)
		if err != nil {
			return err
		}
		staged[i] = t
	}
	if err := beforeSwap(); err != nil {
		return fmt.Errorf("stop the running service: %w", err)
	}
	for i, p := range pairs {
		if staged[i] == "" {
			continue
		}
		if err := os.Rename(staged[i], p.dst); err != nil {
			return fmt.Errorf("replace %s: %w", p.dst, err)
		}
		staged[i] = ""
	}
	return nil
}

// same reports whether a and b are the same existing file.
func same(a, b string) bool {
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(fa, fb)
}

// copyBeside copies src to a new temporary file in the directory of dst, mode 0755, and
// returns its name. The temporary file is removed when the copy fails.
func copyBeside(src, dst string) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", src, err)
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp-*")
	if err != nil {
		return "", fmt.Errorf("write beside %s: %w", dst, err)
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(out.Name(), 0o755)
	}
	if err != nil {
		os.Remove(out.Name())
		return "", fmt.Errorf("copy %s: %w", src, err)
	}
	return out.Name(), nil
}
