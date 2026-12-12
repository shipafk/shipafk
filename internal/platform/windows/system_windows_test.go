package windows_test

import (
	"bytes"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"

	xwin "golang.org/x/sys/windows"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/platform/windows"
	"github.com/shipafk/shipafk/internal/secret"
)

// Windows runner only (CI-RUNNERS): registration, DPAPI and the process token. No test
// registers a real task; the registered master key provider is pointed at a temp directory.

func TestF05_A1_packageRegistersWindowsImplementations(t *testing.T) {
	sm, err := platform.CurrentServiceManager()
	if err != nil {
		t.Fatalf("no service manager registered: %v", err)
	}
	if _, ok := sm.(*windows.ServiceManager); !ok {
		t.Errorf("registered service manager is %T, want *windows.ServiceManager", sm)
	}
	if _, err := platform.CurrentMasterKeyProvider(); err != nil {
		t.Errorf("no master key provider registered: %v", err)
	}
	if _, err := platform.CurrentLocal(); err != nil {
		t.Errorf("no Local registered: %v", err)
	}
}

func TestF05_A1_dpapiRoundTripUserScope(t *testing.T) {
	plain := make([]byte, secret.MasterKeySize)
	if _, err := rand.Read(plain); err != nil {
		t.Fatal(err)
	}
	p := windows.DPAPI()
	blob, err := p.Protect(plain)
	if err != nil {
		t.Fatalf("Protect: %v", err)
	}
	if len(blob) == 0 || bytes.Contains(blob, plain) {
		t.Fatal("DPAPI blob is empty or holds the key in clear")
	}
	got, err := p.Unprotect(blob)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("Unprotect did not return the sealed bytes (err %v)", err)
	}
	bad := append([]byte(nil), blob...)
	bad[len(bad)/2] ^= 0xFF
	if _, err := p.Unprotect(bad); err == nil {
		t.Error("Unprotect accepted a tampered blob")
	}
	if _, err := p.Unprotect(nil); err == nil {
		t.Error("Unprotect accepted an empty blob")
	}
}

func TestF05_A1_dpapiMasterKeyProviderOnDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys", "master.key")
	k1, err := windows.NewMasterKeyProvider(path, windows.DPAPI()).MasterKey()
	if err != nil {
		t.Fatalf("MasterKey: %v", err)
	}
	if len(k1) != secret.MasterKeySize {
		t.Fatalf("master key is %d bytes, want %d", len(k1), secret.MasterKeySize)
	}
	stored, err := os.ReadFile(path)
	if err != nil || bytes.Contains(stored, k1) {
		t.Fatalf("key file missing or holds the key in clear (err %v)", err)
	}
	k2, err := windows.NewMasterKeyProvider(path, windows.DPAPI()).MasterKey()
	if err != nil || !bytes.Equal(k1, k2) {
		t.Errorf("reopening the DPAPI key file gave another key (err %v)", err)
	}
}

func TestF05_A1_registeredMasterKeyUsesDataDirectoryAtCallTime(t *testing.T) {
	base := t.TempDir()
	t.Setenv("LOCALAPPDATA", base)
	p, err := platform.CurrentMasterKeyProvider()
	if err != nil {
		t.Fatalf("no master key provider registered: %v", err)
	}
	k1, err := p.MasterKey()
	if err != nil {
		t.Fatalf("MasterKey: %v", err)
	}
	k2, err := p.MasterKey()
	if err != nil || !bytes.Equal(k1, k2) {
		t.Errorf("second MasterKey differs (err %v)", err)
	}
	entries, err := os.ReadDir(filepath.Join(base, brand.DataDir))
	if err != nil || len(entries) == 0 {
		t.Errorf("the registered provider kept nothing under LOCALAPPDATA\\%s (err %v)", brand.DataDir, err)
	}
}

func TestF05_A1_elevatedMatchesProcessToken(t *testing.T) {
	got, err := windows.Elevated()
	if err != nil {
		t.Fatalf("Elevated: %v", err)
	}
	want := xwin.GetCurrentProcessToken().IsElevated()
	if got != want {
		t.Fatalf("Elevated() = %v, token says %v", got, want)
	}
	if err := windows.CheckNotElevated(got, false); (err != nil) != want {
		t.Errorf("CheckNotElevated(%v, false) = %v", got, err)
	}
}
