package linux

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/secret"
)

// fileKey is the Linux master key provider: the 0600 file provider of internal/secret on
// <data directory>/master.key (SPEC 3.6). The directory is resolved when the key is asked for.
type fileKey struct{ dataDir func() (string, error) }

// NewMasterKeyProvider returns the 0600 file provider on dataDir/master.key.
func NewMasterKeyProvider(dataDir string) platform.MasterKeyProvider {
	return fileKey{func() (string, error) { return dataDir, nil }}
}

func (k fileKey) MasterKey() ([]byte, error) {
	dir, err := k.dataDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("linux platform: create data directory: %w", err)
	}
	return secret.NewFileProvider(filepath.Join(dir, "master.key")).MasterKey()
}

func init() {
	home, _ := os.UserHomeDir() // empty on failure: Install then refuses the relative home
	platform.RegisterServiceManager(NewServiceManager(DefaultConfig(os.Getenv, home)))
	platform.RegisterMasterKeyProvider(fileKey{func() (string, error) {
		h, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("linux platform: home directory: %w", err)
		}
		return platform.Paths("linux", os.Getenv, h).Data, nil
	}})
}
