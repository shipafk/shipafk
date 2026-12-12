//go:build !windows

package linux_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/platform/linux"
	"github.com/shipafk/shipafk/internal/secret"
)

// The key bytes are compared, never printed.

func TestF05_A1_masterKeyProviderKeepsA0600FileInTheDataDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "not", "yet", "there")
	p := linux.NewMasterKeyProvider(dir)
	k1, err := p.MasterKey()
	if err != nil {
		t.Fatalf("MasterKey: %v", err)
	}
	if len(k1) != secret.MasterKeySize || bytes.Equal(k1, make([]byte, len(k1))) {
		t.Fatalf("master key is %d bytes or all zero", len(k1))
	}
	info, err := os.Stat(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("no master.key in the data directory: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("master.key mode = %v, want 0600", info.Mode().Perm())
	}
	if d, err := os.Stat(dir); err != nil || d.Mode().Perm()&0o077 != 0 {
		t.Errorf("data directory created with mode %v (err %v), want no group or world access", d.Mode().Perm(), err)
	}
	k2, err := linux.NewMasterKeyProvider(dir).MasterKey()
	if err != nil || !bytes.Equal(k1, k2) {
		t.Errorf("a second provider on the same directory returned another key (err %v)", err)
	}
	k3, err := linux.NewMasterKeyProvider(t.TempDir()).MasterKey()
	if err != nil || bytes.Equal(k1, k3) {
		t.Errorf("another data directory returned the same key (err %v)", err)
	}
}

func TestF05_A1_importRegistersTheLinuxServiceManagerAndMasterKeyProvider(t *testing.T) {
	sm, err := platform.CurrentServiceManager()
	if err != nil {
		t.Fatalf("CurrentServiceManager: %v (nothing registered, so cmd/daemon would fail with ErrUnsupported)", err)
	}
	if _, ok := sm.(*linux.ServiceManager); !ok {
		t.Errorf("registered service manager is %T, want *linux.ServiceManager", sm)
	}
	kp, err := platform.CurrentMasterKeyProvider()
	if err != nil {
		t.Fatalf("CurrentMasterKeyProvider: %v", err)
	}
	// The data directory is resolved when the key is asked for, from the Linux layout.
	data, home := t.TempDir(), t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("HOME", home)
	key, err := kp.MasterKey()
	if err != nil || len(key) != secret.MasterKeySize {
		t.Fatalf("MasterKey = %d bytes, %v", len(key), err)
	}
	info, err := os.Stat(filepath.Join(data, brand.DataDir, "master.key"))
	if err != nil {
		t.Fatalf("no master.key in the Linux data directory: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("master.key mode = %v, want 0600", info.Mode().Perm())
	}
}
