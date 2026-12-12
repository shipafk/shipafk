package windows_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/shipafk/shipafk/internal/platform/windows"
	"github.com/shipafk/shipafk/internal/secret"
	"github.com/shipafk/shipafk/internal/testkit"
)

// The provider logic (create once, seal, frame, store, reopen, refuse a damaged file) is
// untagged and runs here over a fake Protector; the real DPAPI round trip is in
// system_windows_test.go. Key bytes are compared, never printed.

var fakeTag = []byte("FAKE-DPAPI")

// fakeProtector seals by tagging and XOR; a blob without the tag does not open.
type fakeProtector struct {
	mu         sync.Mutex
	protects   int
	unprotects int
	failSeal   bool
	failOpen   bool
	short      bool // Unprotect returns one byte less than was sealed
}

func xor(b []byte) []byte {
	out := make([]byte, len(b))
	for i, c := range b {
		out[i] = c ^ 0x5A
	}
	return out
}

func (f *fakeProtector) Protect(plain []byte) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.protects++
	if f.failSeal {
		return nil, errors.New("fake dpapi: protect failed")
	}
	return append(append([]byte(nil), fakeTag...), xor(plain)...), nil
}

func (f *fakeProtector) Unprotect(blob []byte) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unprotects++
	if f.failOpen || !bytes.HasPrefix(blob, fakeTag) {
		return nil, errors.New("fake dpapi: unprotect failed")
	}
	p := xor(blob[len(fakeTag):])
	if f.short && len(p) > 0 {
		p = p[:len(p)-1]
	}
	return p, nil
}

func (f *fakeProtector) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.protects, f.unprotects
}

// newKey creates a key file at a fresh nested path and returns the path and the key.
func newKey(t *testing.T) (string, []byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "not", "yet", "there", "master.key")
	k, err := windows.NewMasterKeyProvider(path, &fakeProtector{}).MasterKey()
	if err != nil {
		t.Fatalf("MasterKey: %v", err)
	}
	return path, k
}

func TestF05_A1_masterKeyCreatedOnceSealedAndReused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not", "yet", "there", "master.key")
	fp := &fakeProtector{}
	p := windows.NewMasterKeyProvider(path, fp)
	k1, err := p.MasterKey()
	if err != nil {
		t.Fatalf("MasterKey: %v", err)
	}
	if len(k1) != secret.MasterKeySize || bytes.Equal(k1, make([]byte, len(k1))) {
		t.Fatalf("master key is %d bytes or all zero, want %d random bytes", len(k1), secret.MasterKeySize)
	}
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("no key file at %s: %v", path, err)
	}
	if bytes.Contains(stored, k1) || !bytes.Contains(stored, fakeTag) {
		t.Error("the key file does not hold the sealed blob, or holds the key in clear")
	}
	k2, err := p.MasterKey()
	if err != nil || !bytes.Equal(k1, k2) {
		t.Errorf("second MasterKey differs or failed (err %v)", err)
	}
	fp2 := &fakeProtector{}
	k3, err := windows.NewMasterKeyProvider(path, fp2).MasterKey()
	if err != nil || !bytes.Equal(k1, k3) {
		t.Errorf("a new provider on the same file returned another key (err %v)", err)
	}
	if s, _ := fp.counts(); s != 1 {
		t.Errorf("Protect called %d times by the first provider, want 1", s)
	}
	if s, u := fp2.counts(); s != 0 || u < 1 {
		t.Errorf("reopening an existing key: Protect %d, Unprotect %d; want 0 and at least 1", s, u)
	}
}

func TestF05_A1_masterKeyConcurrentFirstUseCreatesOneKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "master.key")
	fp := &fakeProtector{}
	p := windows.NewMasterKeyProvider(path, fp)
	keys := make([][]byte, 8)
	var wg sync.WaitGroup
	for i := range keys {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			k, err := p.MasterKey()
			if err != nil {
				t.Errorf("MasterKey: %v", err)
			}
			keys[i] = k
		}(i)
	}
	wg.Wait()
	for i := range keys {
		if !bytes.Equal(keys[i], keys[0]) {
			t.Fatal("concurrent first calls returned different keys")
		}
	}
	if s, _ := fp.counts(); s != 1 {
		t.Errorf("Protect called %d times, want 1", s)
	}
}

func TestF05_A1_masterKeyDamagedFileIsAnErrorNeverANewKey(t *testing.T) {
	cases := map[string]struct {
		edit func(b []byte) []byte
		fp   *fakeProtector
	}{
		"truncated":       {func(b []byte) []byte { return b[:len(b)/2] }, &fakeProtector{}},
		"empty":           {func(b []byte) []byte { return nil }, &fakeProtector{}},
		"garbage":         {func(b []byte) []byte { return bytes.Repeat([]byte{0xA7}, len(b)) }, &fakeProtector{}},
		"unprotect fails": {func(b []byte) []byte { return b }, &fakeProtector{failOpen: true}},
		"wrong length":    {func(b []byte) []byte { return b }, &fakeProtector{short: true}},
	}
	for name, c := range cases {
		path, key := newKey(t)
		sec := testkit.NewSecrets()
		sec.Add(t, "master key", string(key))
		orig, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		damaged := c.edit(append([]byte(nil), orig...))
		if err := os.WriteFile(path, damaged, 0o600); err != nil {
			t.Fatal(err)
		}
		k, err := windows.NewMasterKeyProvider(path, c.fp).MasterKey()
		if err == nil {
			t.Errorf("%s: MasterKey returned a key (%d bytes) and no error", name, len(k))
			continue
		}
		sec.AssertAbsent(t, name+": error text", []byte(err.Error()))
		if after, _ := os.ReadFile(path); !bytes.Equal(after, damaged) {
			t.Errorf("%s: the key file was rewritten: every stored secret would be lost", name)
		}
		if s, _ := c.fp.counts(); s != 0 {
			t.Errorf("%s: Protect called %d times: a new key was sealed over the old one", name, s)
		}
	}
}

func TestF05_A1_masterKeySealFailureIsAnErrorAndLeavesNoFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "master.key")
	if k, err := windows.NewMasterKeyProvider(path, &fakeProtector{failSeal: true}).MasterKey(); err == nil {
		t.Fatalf("MasterKey returned %d bytes although Protect failed", len(k))
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("files left after a failed seal: %v", left)
	}
}
