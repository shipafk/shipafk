package windows

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/secret"
)

// Protector seals and opens the master key blob (DPAPI on Windows).
type Protector interface {
	Protect(plain []byte) ([]byte, error)
	Unprotect(blob []byte) ([]byte, error)
}

// keyMagic starts the key file; the sealed blob follows it.
var keyMagic = []byte("DPAPI-MK1\n")

// sealedKey keeps the master key sealed by a Protector in one file. The path is resolved
// when the key is asked for.
type sealedKey struct {
	mu   sync.Mutex // one first-use creation per provider
	path func() (string, error)
	p    Protector
}

// NewMasterKeyProvider returns the master key provider keeping the sealed key in path.
func NewMasterKeyProvider(path string, p Protector) platform.MasterKeyProvider {
	return &sealedKey{path: func() (string, error) { return path, nil }, p: p}
}

// MasterKey opens the key file, creating it with a sealed random key when it does not exist.
// A file that does not open to a key is an error and is never replaced: a new key would lose
// every secret wrapped by the old one.
func (k *sealedKey) MasterKey() ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	path, err := k.path()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return k.create(path)
	}
	if err != nil {
		return nil, fmt.Errorf("windows platform: read master key file: %w", err)
	}
	return k.open(path, b)
}

func (k *sealedKey) open(path string, b []byte) ([]byte, error) {
	if !bytes.HasPrefix(b, keyMagic) || len(b) == len(keyMagic) {
		return nil, fmt.Errorf("windows platform: master key file %s is damaged", path)
	}
	key, err := k.p.Unprotect(b[len(keyMagic):])
	if err != nil {
		return nil, fmt.Errorf("windows platform: master key file %s does not open for this user: %w", path, err)
	}
	if len(key) != secret.MasterKeySize {
		clear(key)
		return nil, fmt.Errorf("windows platform: master key file %s holds %d key bytes, want %d", path, len(key), secret.MasterKeySize)
	}
	return key, nil
}

func (k *sealedKey) create(path string) ([]byte, error) {
	key := make([]byte, secret.MasterKeySize)
	_, _ = rand.Read(key) // crypto/rand.Read never returns an error; it crashes instead
	blob, err := k.p.Protect(key)
	if err != nil {
		clear(key)
		return nil, fmt.Errorf("windows platform: seal master key: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		clear(key)
		return nil, fmt.Errorf("windows platform: create key directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		// Another process created it first: use its key.
		clear(key)
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("windows platform: read master key file: %w", err)
		}
		return k.open(path, b)
	}
	if err != nil {
		clear(key)
		return nil, fmt.Errorf("windows platform: create master key file: %w", err)
	}
	_, err = f.Write(append(append([]byte(nil), keyMagic...), blob...))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		clear(key)
		_ = os.Remove(path)
		return nil, fmt.Errorf("windows platform: write master key file %s: %w", path, err)
	}
	return key, nil
}
