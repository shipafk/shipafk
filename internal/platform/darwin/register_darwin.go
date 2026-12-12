package darwin

import (
	"os"

	"github.com/shipafk/shipafk/internal/platform"
)

// init registers the LaunchAgent manager and the Keychain provider. It reads the machine
// only: neither launchd nor the Keychain is touched until a method is called.
func init() {
	home, _ := os.UserHomeDir() // empty on failure: the manager then refuses the relative home
	c := DefaultConfig(os.Getenv, home)
	platform.RegisterServiceManager(NewServiceManager(c))
	platform.RegisterMasterKeyProvider(NewKeychainProvider(c))
}
