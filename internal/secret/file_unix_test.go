//go:build !windows

package secret_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/shipafk/shipafk/internal/secret"
	"github.com/shipafk/shipafk/internal/testkit"
)

func TestF06_B_fileProviderMode0600(t *testing.T) {
	sec := testkit.NewSecrets()
	path := filepath.Join(t.TempDir(), "master.key")

	k1, err := secret.NewFileProvider(path).MasterKey()
	check(t, sec, "MasterKey", err)
	if len(k1) != secret.MasterKeySize {
		t.Fatalf("master key is %d bytes, want %d", len(k1), secret.MasterKeySize)
	}
	register(t, sec, "master key", k1)
	if bytes.Equal(k1, make([]byte, secret.MasterKeySize)) {
		t.Error("master key is all zero")
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("key file not created: %v", err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		t.Errorf("key file mode %v, want a regular file with 0600", fi.Mode())
	}

	k2, err := secret.NewFileProvider(path).MasterKey()
	check(t, sec, "MasterKey reload", err)
	if !bytes.Equal(k1, k2) {
		t.Error("a second provider on the same file returned another key")
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Error("key file mode changed on reload")
	}
	k3, err := secret.NewFileProvider(filepath.Join(t.TempDir(), "master.key")).MasterKey()
	check(t, sec, "MasterKey on a second file", err)
	if bytes.Equal(k1, k3) {
		t.Error("two new key files hold the same key")
	}
}

func TestF06_B_keyFilesMode0600(t *testing.T) {
	sec := testkit.NewSecrets()
	dir := filepath.Join(t.TempDir(), "keys")
	if _, err := newStore(t, sec, randomKey(t, sec, "master key")).LoadOrCreate(dir); err != nil {
		check(t, sec, "LoadOrCreate", err)
	}
	got := files(t, dir)
	if len(got) == 0 {
		t.Fatal("LoadOrCreate wrote no key file")
	}
	for path := range got {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("key file %s has mode %v, want 0600", filepath.Base(path), fi.Mode().Perm())
		}
	}
}
