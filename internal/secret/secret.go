// Package secret is the secret store (SPEC 3.6): key blobs wrapped with XChaCha20-Poly1305
// under a per-server master key that the OS protects, and the keys/ files of the server
// identity (SPEC 3.5, 5.3).
//
// Blob format: 24-byte random nonce followed by the XChaCha20-Poly1305 ciphertext and tag;
// the additional data is the purpose string. Errors and formatted output never carry key
// bytes.
package secret

import (
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/shipafk/shipafk/internal/identity"
)

// MasterKeySize is the length of the master key in bytes.
const MasterKeySize = chacha20poly1305.KeySize

// Names of the wrapped server keys under keys/.
const (
	signFile  = "server_sign.key"
	noiseFile = "server_noise.key"
)

var errUnwrap = errors.New("secret: blob does not open under this master key and purpose")

// MasterKeyProvider returns the per-server master key, protected by the OS. Each call
// returns a fresh slice, which the caller clears after use.
type MasterKeyProvider interface {
	MasterKey() ([]byte, error)
}

// Store wraps and unwraps key blobs under the master key. It implements
// identity.KeyWrapper and is safe for concurrent use.
type Store struct {
	aead cipher.AEAD
}

// New returns a Store keyed by the provider's master key.
func New(p MasterKeyProvider) (*Store, error) {
	key, err := p.MasterKey()
	defer clear(key)
	if err != nil {
		return nil, fmt.Errorf("secret: master key: %w", err)
	}
	if len(key) != MasterKeySize {
		return nil, fmt.Errorf("secret: master key is %d bytes, want %d", len(key), MasterKeySize)
	}
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, errors.New("secret: master key rejected by XChaCha20-Poly1305")
	}
	return &Store{aead: aead}, nil
}

// Format keeps the cipher state out of fmt and slog output.
func (*Store) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "secret.Store{key hidden}") }

// Wrap encrypts key with a fresh random nonce, binding purpose as additional data.
func (s *Store) Wrap(purpose string, key []byte) ([]byte, error) {
	n := chacha20poly1305.NonceSizeX
	nonce := make([]byte, n, n+len(key)+chacha20poly1305.Overhead)
	_, _ = rand.Read(nonce) // crypto/rand.Read never returns an error; it crashes instead
	return s.aead.Seal(nonce, nonce, key, []byte(purpose)), nil
}

// Unwrap decrypts a blob made by Wrap with the same purpose.
func (s *Store) Unwrap(purpose string, blob []byte) ([]byte, error) {
	n := chacha20poly1305.NonceSizeX
	if len(blob) < n+chacha20poly1305.Overhead {
		return nil, errUnwrap
	}
	key, err := s.aead.Open(nil, blob[:n], blob[n:], []byte(purpose))
	if err != nil {
		return nil, errUnwrap
	}
	return key, nil
}

// LoadOrCreate loads the server identity from the wrapped key files in dir, or generates
// one and stores it there when dir holds none. Existing key files are never overwritten:
// a load that fails, or a dir holding only one of the two files, is an error.
func (s *Store) LoadOrCreate(dir string) (*identity.Server, error) {
	signPath, noisePath := filepath.Join(dir, signFile), filepath.Join(dir, noiseFile)
	sign, errSign := os.ReadFile(signPath)
	noise, errNoise := os.ReadFile(noisePath)
	switch {
	case errSign == nil && errNoise == nil:
		return identity.Unwrap(s, sign, noise)
	case !errors.Is(errSign, fs.ErrNotExist) || !errors.Is(errNoise, fs.ErrNotExist):
		return nil, fmt.Errorf("secret: server keys in %s are incomplete or unreadable: %w", dir, errors.Join(errSign, errNoise))
	}

	srv, err := identity.Generate()
	if err != nil {
		return nil, err
	}
	if sign, noise, err = srv.Wrap(s); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("secret: create keys directory: %w", err)
	}
	if err := writeNew(signPath, sign); err != nil {
		return nil, err
	}
	if err := writeNew(noisePath, noise); err != nil {
		return nil, err
	}
	return srv, nil
}

// FileProvider keeps the master key in a 0600 file (Linux, SPEC 3.6).
type FileProvider struct {
	path string
}

// NewFileProvider returns a provider for the key file at path.
func NewFileProvider(path string) *FileProvider { return &FileProvider{path: path} }

// MasterKey reads the key file, creating it with a random key when it does not exist. A
// file that holds anything but a key is an error and is left as it is.
func (p *FileProvider) MasterKey() ([]byte, error) {
	key, err := os.ReadFile(p.path)
	if errors.Is(err, fs.ErrNotExist) {
		key = make([]byte, MasterKeySize)
		_, _ = rand.Read(key) // crypto/rand.Read never returns an error; it crashes instead
		if err := writeNew(p.path, key); err != nil {
			clear(key)
			return nil, err
		}
		return key, nil
	}
	if err != nil {
		return nil, fmt.Errorf("secret: read master key file: %w", err)
	}
	if len(key) != MasterKeySize {
		clear(key)
		return nil, fmt.Errorf("secret: master key file %s holds %d bytes, want %d", p.path, len(key), MasterKeySize)
	}
	return key, nil
}

// writeNew creates path with mode 0600 and writes b to it. It fails if path exists, so a
// key file is never overwritten; a failed write removes the partial file.
func writeNew(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("secret: create key file: %w", err)
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("secret: write key file %s: %w", path, err)
	}
	return nil
}
