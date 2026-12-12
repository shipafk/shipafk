package doctor_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform/darwin"
	"github.com/shipafk/shipafk/internal/status/doctor"
)

// countKey is a master key provider that counts its reads: the real Keychain provider
// creates a missing key on a read, so a read on a machine without the item is a creation.
type countKey struct {
	mu    sync.Mutex
	reads int
	key   []byte
	err   error
}

func (k *countKey) MasterKey() ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.reads++
	return append([]byte(nil), k.key...), k.err
}

func (k *countKey) count() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.reads
}

// withSecurity answers the security tool with status, and everything else as f.run does. It
// returns the recorded security argument lists.
func withSecurity(f *fx, status int) func() [][]string {
	var mu sync.Mutex
	var seen [][]string
	inner := f.env.Run
	f.env.Run = func(name string, args ...string) ([]byte, int, error) {
		if !strings.HasSuffix(name, "/security") {
			return inner(name, args...)
		}
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, args)
		return nil, status, nil
	}
	return func() [][]string {
		mu.Lock()
		defer mu.Unlock()
		return append([][]string(nil), seen...)
	}
}

func TestF05_doctor_macOSKeychainItemAbsentFailsAndNothingIsCreated(t *testing.T) {
	f := newFx(t, "darwin")
	p := &countKey{key: f.key}
	f.env.MasterKey = p
	calls := withSecurity(f, 44) // errSecItemNotFound
	it := f.item(doctor.CheckMasterKey)
	wantLevel(t, it, doctor.Fail)
	if !strings.Contains(lower(it.Detail+" "+it.Fix), "keychain") || !strings.Contains(it.Fix, brand.KeychainLabel) {
		t.Errorf("detail %q and fix %q must name the keychain and its item %q", it.Detail, it.Fix, brand.KeychainLabel)
	}
	if n := p.count(); n != 0 {
		t.Errorf("the provider was read %d times on a keychain without the item: its read creates the key", n)
	}
	got := calls()
	if len(got) == 0 {
		t.Fatal("doctor did not ask the security tool whether the item exists")
	}
	for _, args := range got {
		if args[0] != "find-generic-password" || slices.ContainsFunc(args, func(a string) bool { return a == "-w" || a == "-g" || a == "-i" }) {
			t.Errorf("security was run as %q: doctor may only look the item up, without reading its secret", strings.Join(args, " "))
		}
	}
	if code, out, _ := f.command(); code == 0 || !lineWith(out, doctor.CheckMasterKey, "fail") {
		t.Errorf("exit %d, want non-zero with a fail line for the master key:\n%s", code, out)
	}
}

func TestF05_doctor_macOSKeychainItemPresentOrKeychainLockedStillGoesThroughTheProvider(t *testing.T) {
	for _, status := range []int{0, 36} { // found; errSecAuthFailed, a locked keychain
		f := newFx(t, "darwin")
		p := &countKey{key: f.key}
		f.env.MasterKey = p
		withSecurity(f, status)
		if status == 0 {
			wantLevel(t, f.item(doctor.CheckMasterKey), doctor.OK)
		} else {
			p.err = fmt.Errorf("darwin platform: security find-generic-password: %w", darwin.ErrKeychainUnavailable)
			wantLevel(t, f.item(doctor.CheckMasterKey), doctor.Fail)
		}
		if p.count() != 1 {
			t.Errorf("status %d: the provider was read %d times, want 1", status, p.count())
		}
	}
}

func TestF05_doctor_macOSNoKeyFilesNeverAsksTheKeychain(t *testing.T) {
	f := newFx(t, "darwin")
	p := &countKey{key: f.key}
	f.env.MasterKey = p
	calls := withSecurity(f, 44)
	for _, n := range []string{"server_sign.key", "server_noise.key"} {
		if err := os.Remove(filepath.Join(f.l.Keys, n)); err != nil {
			t.Fatal(err)
		}
	}
	wantLevel(t, f.item(doctor.CheckMasterKey), doctor.Warn)
	if p.count() != 0 || len(calls()) != 0 {
		t.Errorf("no key files: the provider was read %d times and security run %d times, want neither", p.count(), len(calls()))
	}
}
