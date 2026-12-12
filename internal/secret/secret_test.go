package secret_test

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/secret"
	"github.com/shipafk/shipafk/internal/testkit"
)

// The store is what later slices hand to identity.Unwrap and Server.Wrap.
var _ identity.KeyWrapper = (*secret.Store)(nil)

const purpose = "test/purpose"

// fixedKey is a MasterKeyProvider returning a fixed key or error.
type fixedKey struct {
	key []byte
	err error
}

func (f fixedKey) MasterKey() ([]byte, error) { return bytes.Clone(f.key), f.err }

// recorder is a KeyWrapper that keeps the raw keys a Server hands it, so a test can scan
// for them without the package exposing private keys.
type recorder struct{ keys map[string][]byte }

func (r *recorder) Wrap(p string, key []byte) ([]byte, error) {
	r.keys[p] = bytes.Clone(key)
	return []byte{0}, nil
}

func (r *recorder) Unwrap(string, []byte) ([]byte, error) { return nil, errors.New("recorder") }

// register adds b to sec in the forms testkit covers plus the ones fmt prints for a byte
// slice or array (%v decimal list, %#v hex literal, %X).
func register(t *testing.T, sec *testkit.Secrets, label string, b []byte) {
	t.Helper()
	sec.Add(t, label, string(b))
	sec.Add(t, label+" (%v)", strings.Trim(fmt.Sprint(b), "[]"))
	sec.Add(t, label+" (%#v)", strings.TrimPrefix(fmt.Sprintf("%#v", b), "[]byte"))
	sec.Add(t, label+" (%X)", fmt.Sprintf("%X", b))
}

func randomKey(t *testing.T, sec *testkit.Secrets, label string) []byte {
	t.Helper()
	k := make([]byte, secret.MasterKeySize)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	register(t, sec, label, k)
	return k
}

// check fails t on err, printing the error only when it holds no fixture secret.
func check(t *testing.T, sec *testkit.Secrets, what string, err error) {
	t.Helper()
	if err == nil {
		return
	}
	if len(sec.Leaks([]byte(err.Error()))) > 0 {
		t.Fatalf("%s failed and its error holds a fixture secret", what)
	}
	t.Fatalf("%s: %v", what, err)
}

func newStore(t *testing.T, sec *testkit.Secrets, key []byte) *secret.Store {
	t.Helper()
	s, err := secret.New(fixedKey{key: key})
	check(t, sec, "New", err)
	return s
}

func wrap(t *testing.T, sec *testkit.Secrets, s *secret.Store, p string, key []byte) []byte {
	t.Helper()
	blob, err := s.Wrap(p, key)
	check(t, sec, "Wrap", err)
	if len(blob) < chacha20poly1305.NonceSizeX {
		t.Fatalf("blob is %d bytes, shorter than the %d-byte nonce", len(blob), chacha20poly1305.NonceSizeX)
	}
	return blob
}

// files returns every regular file under dir with its content.
func files(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(path)
		out[path] = b
		return err
	})
	if err != nil {
		t.Fatalf("walking %s: %v", dir, err)
	}
	return out
}

func TestF06_B_wrapUnwrapRoundTripXChaCha20Poly1305(t *testing.T) {
	sec := testkit.NewSecrets()
	mk := randomKey(t, sec, "master key")
	s := newStore(t, sec, mk)
	plain := []byte(sec.New(t, "plaintext key"))

	blob := wrap(t, sec, s, purpose, plain)
	sec.AssertAbsent(t, "wrapped blob", blob)
	if want := chacha20poly1305.NonceSizeX + len(plain) + chacha20poly1305.Overhead; len(blob) != want {
		t.Errorf("blob is %d bytes, want nonce, ciphertext and tag = %d", len(blob), want)
	}
	aead, err := chacha20poly1305.NewX(mk)
	if err != nil {
		t.Fatal("NewX rejected the fixture key")
	}
	n := chacha20poly1305.NonceSizeX
	if got, err := aead.Open(nil, blob[:n], blob[n:], []byte(purpose)); err != nil || !bytes.Equal(got, plain) {
		t.Error("blob does not open as XChaCha20-Poly1305 (nonce prefix, purpose as additional data) under the master key")
	}

	back, err := s.Unwrap(purpose, blob)
	check(t, sec, "Unwrap", err)
	if !bytes.Equal(back, plain) {
		t.Error("Unwrap did not return the wrapped bytes")
	}
	// A store made again from the same master key (a daemon restart) opens the blob.
	back, err = newStore(t, sec, mk).Unwrap(purpose, blob)
	check(t, sec, "Unwrap after restart", err)
	if !bytes.Equal(back, plain) {
		t.Error("a new store with the same master key did not return the wrapped bytes")
	}
}

func TestF06_B_newRejectsProviderErrorAndBadKeyLength(t *testing.T) {
	sec := testkit.NewSecrets()
	boom := errors.New("provider unavailable")
	if s, err := secret.New(fixedKey{err: boom}); !errors.Is(err, boom) || s != nil {
		t.Errorf("New with a failing provider: store %v, error %v; want nil and the provider's error", s != nil, err)
	}
	for _, n := range []int{0, 16, secret.MasterKeySize - 1, secret.MasterKeySize + 1} {
		k := make([]byte, n)
		if n >= 8 {
			_, _ = rand.Read(k)
			register(t, sec, fmt.Sprintf("short master key %d", n), k)
		}
		s, err := secret.New(fixedKey{key: k})
		if err == nil || s != nil {
			t.Errorf("New accepted a %d-byte master key", n)
			continue
		}
		sec.AssertAbsent(t, "New error", []byte(err.Error()))
	}
}

func TestF06_B_tamperAndWrongAADFail(t *testing.T) {
	sec := testkit.NewSecrets()
	mk := randomKey(t, sec, "master key")
	s := newStore(t, sec, mk)
	plain := []byte(sec.New(t, "plaintext key"))
	blob := wrap(t, sec, s, purpose, plain)

	fails := func(what, p string, b []byte) {
		t.Helper()
		out, err := s.Unwrap(p, b)
		if err == nil || out != nil {
			t.Errorf("%s: Unwrap succeeded", what)
			return
		}
		sec.AssertAbsent(t, what+" error", []byte(err.Error()))
	}
	for i := range blob {
		b := bytes.Clone(blob)
		b[i] ^= 0x01
		fails(fmt.Sprintf("bit flipped at byte %d", i), purpose, b)
	}
	for _, p := range []string{"", "test/purpos", purpose + "x", "TEST/PURPOSE", identity.PurposeSign} {
		fails(fmt.Sprintf("purpose %q", p), p, blob)
	}
	for _, n := range []int{0, 10, chacha20poly1305.NonceSizeX, chacha20poly1305.NonceSizeX + chacha20poly1305.Overhead - 1, len(blob) - 1} {
		fails(fmt.Sprintf("truncated to %d bytes", n), purpose, blob[:n])
	}
	fails("nil blob", purpose, nil)
	fails("byte appended", purpose, append(bytes.Clone(blob), 0))

	other, err := newStore(t, sec, randomKey(t, sec, "other master key")).Unwrap(purpose, blob)
	if err == nil || other != nil {
		t.Error("a store with another master key unwrapped the blob")
	} else {
		sec.AssertAbsent(t, "other key error", []byte(err.Error()))
	}

	signBlob := wrap(t, sec, s, identity.PurposeSign, plain)
	fails("sign blob as noise key", identity.PurposeNoise, signBlob)
}

func TestF06_B_nonceNeverReused(t *testing.T) {
	sec := testkit.NewSecrets()
	mk := randomKey(t, sec, "master key")
	plain := []byte(sec.New(t, "plaintext key"))
	n := chacha20poly1305.NonceSizeX

	var mu sync.Mutex
	seen := map[string]bool{}
	blobs := map[string]bool{}
	add := func(blob []byte) {
		mu.Lock()
		defer mu.Unlock()
		if seen[string(blob[:n])] {
			t.Error("nonce reused")
		}
		seen[string(blob[:n])] = true
		blobs[string(blob)] = true
	}

	s := newStore(t, sec, mk)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 250; i++ {
				blob, err := s.Wrap(purpose, plain)
				if err != nil || len(blob) < n {
					t.Error("Wrap failed during the concurrent run")
					return
				}
				add(blob)
			}
		}()
	}
	wg.Wait()
	// A restart under the same master key must not repeat a nonce either.
	s2 := newStore(t, sec, mk)
	for i := 0; i < 500; i++ {
		add(wrap(t, sec, s2, purpose, plain))
		add(wrap(t, sec, s2, identity.PurposeNoise, []byte(fmt.Sprint(i))))
	}
	if len(blobs) != 3000 || len(seen) != 3000 {
		t.Errorf("got %d distinct blobs and %d distinct nonces from 3000 wraps", len(blobs), len(seen))
	}
}

func TestF06_B_fileProviderRejectsCorruptKeyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "master.key")
	corrupt := []byte("short")
	if err := os.WriteFile(path, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	if k, err := secret.NewFileProvider(path).MasterKey(); err == nil || k != nil {
		t.Error("MasterKey accepted a key file that holds no valid key")
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, corrupt) {
		t.Error("MasterKey overwrote an existing key file: every wrapped key would be lost")
	}
	if _, err := secret.NewFileProvider(t.TempDir()).MasterKey(); err == nil {
		t.Error("MasterKey accepted a directory as the key file")
	}
	// Control: the same provider type does create a key on a fresh path.
	if k, err := secret.NewFileProvider(filepath.Join(filepath.Dir(path), "fresh.key")).MasterKey(); err != nil || len(k) != secret.MasterKeySize {
		t.Error("MasterKey on a fresh path gave no key, so the refusals above prove nothing")
	}
}

func TestF06_B_keysDirStoresWrappedKeysOnly(t *testing.T) {
	sec := testkit.NewSecrets()
	mk := randomKey(t, sec, "master key")
	dir := filepath.Join(t.TempDir(), "keys")

	srv, err := newStore(t, sec, mk).LoadOrCreate(dir)
	check(t, sec, "LoadOrCreate", err)
	rec := &recorder{keys: map[string][]byte{}}
	if _, _, err := srv.Wrap(rec); err != nil {
		t.Fatal("recording the private keys failed")
	}
	for p, k := range rec.keys {
		register(t, sec, "private key "+p, k)
	}
	if len(rec.keys) != 2 {
		t.Fatalf("recorded %d private keys, want the signing and the Noise key", len(rec.keys))
	}

	before := files(t, dir)
	if len(before) == 0 {
		t.Fatal("LoadOrCreate wrote no key file")
	}
	for path, b := range before {
		sec.AssertAbsent(t, "key file "+filepath.Base(path), b)
	}

	again, err := newStore(t, sec, mk).LoadOrCreate(dir)
	check(t, sec, "LoadOrCreate after restart", err)
	if again.ID() != srv.ID() || !bytes.Equal(again.NoisePublic(), srv.NoisePublic()) {
		t.Error("reloading keys/ gave another server identity")
	}

	wrong, err := newStore(t, sec, randomKey(t, sec, "other master key")).LoadOrCreate(dir)
	if err == nil || wrong != nil {
		t.Error("LoadOrCreate under another master key succeeded")
	} else {
		sec.AssertAbsent(t, "LoadOrCreate error", []byte(err.Error()))
	}
	after := files(t, dir)
	if len(after) != len(before) {
		t.Errorf("keys/ holds %d files after a failed load, %d before", len(after), len(before))
	}
	for path, b := range before {
		if !bytes.Equal(after[path], b) {
			t.Errorf("key file %s changed after a load under another master key", filepath.Base(path))
		}
	}
}

func TestF06_B_noKeyInFmtOrSlogOutput(t *testing.T) {
	sec := testkit.NewSecrets()
	mk := randomKey(t, sec, "master key")
	s := newStore(t, sec, mk)
	plain := []byte(sec.New(t, "plaintext key"))
	blob := wrap(t, sec, s, purpose, plain)
	if _, err := s.Unwrap(purpose, blob); err != nil {
		t.Fatal("Unwrap of a fresh blob failed")
	}
	_, unwrapErr := s.Unwrap("other/purpose", blob)

	p := secret.NewFileProvider(filepath.Join(t.TempDir(), "master.key"))
	fk, err := p.MasterKey()
	if err != nil || len(fk) != secret.MasterKeySize {
		t.Fatal("file provider gave no master key")
	}
	register(t, sec, "file master key", fk)
	fstore, err := secret.New(p)
	check(t, sec, "New from the file provider", err)

	for _, v := range []any{s, fstore, p} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%x", "%q"} {
			sec.AssertAbsent(t, "fmt "+verb+" output", []byte(fmt.Sprintf(verb, v)))
		}
	}
	c := sec.NewCapture()
	c.Logger().Info("store", "store", s, "file_store", fstore, "provider", p)
	c.Logger().Error("unwrap failed", "err", unwrapErr)
	c.AssertNoSecrets(t)
}

func TestF06_B_implementsIdentityKeyWrapper(t *testing.T) {
	sec := testkit.NewSecrets()
	s := newStore(t, sec, randomKey(t, sec, "master key"))
	srv, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	rec := &recorder{keys: map[string][]byte{}}
	if _, _, err := srv.Wrap(rec); err != nil {
		t.Fatal("recording the private keys failed")
	}
	for p, k := range rec.keys {
		register(t, sec, "private key "+p, k)
	}

	sign, noise, err := srv.Wrap(s)
	check(t, sec, "Server.Wrap", err)
	sec.AssertAbsent(t, "wrapped signing key", sign)
	sec.AssertAbsent(t, "wrapped Noise key", noise)
	back, err := identity.Unwrap(s, sign, noise)
	check(t, sec, "identity.Unwrap", err)
	if back.ID() != srv.ID() || !bytes.Equal(back.NoisePublic(), srv.NoisePublic()) {
		t.Error("identity unwrapped through the store differs from the original")
	}
	if _, err := identity.Unwrap(s, noise, sign); err == nil {
		t.Error("identity.Unwrap accepted the blobs swapped: purpose is not bound")
	}
	other := newStore(t, sec, randomKey(t, sec, "other master key"))
	if _, err := identity.Unwrap(other, sign, noise); err == nil {
		t.Error("identity.Unwrap succeeded under another master key")
	}
}
