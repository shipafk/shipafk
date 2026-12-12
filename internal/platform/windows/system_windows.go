package windows

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"unsafe"

	xwin "golang.org/x/sys/windows"

	"github.com/shipafk/shipafk/internal/platform"
)

func init() {
	user := "" // empty on failure: Install then refuses to build the task
	if sid, err := currentSID(); err == nil {
		user = sid.String()
	}
	platform.RegisterServiceManager(NewServiceManager(Config{UserID: user, Run: run}))
	platform.RegisterMasterKeyProvider(&sealedKey{path: dataKeyPath, p: DPAPI()})
	platform.RegisterLocal(pipeLocal{})
	// The daemon refuses to run from an elevated (Administrator) token unless forced. Elevated
	// returns the token read error, so an unreadable token fails closed in the common layer.
	platform.RegisterElevationCheck(Elevated)
}

// dataKeyPath is <data directory>\master.key, resolved at call time like the other OSes.
func dataKeyPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("windows platform: home directory: %w", err)
	}
	return filepath.Join(platform.Paths("windows", os.Getenv, home).Data, "master.key"), nil
}

// run starts a program of the system directory directly (no shell, no PATH lookup). A
// non-zero exit is a code, not an error.
func run(name string, args ...string) ([]byte, int, error) {
	dir, err := xwin.GetSystemDirectory()
	if err != nil {
		return nil, -1, err
	}
	out, err := exec.Command(filepath.Join(dir, name), args...).CombinedOutput()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out, ee.ExitCode(), nil
	}
	if err != nil {
		return out, -1, err
	}
	return out, 0, nil
}

// currentSID is the user SID of the process token.
func currentSID() (*xwin.SID, error) {
	u, err := xwin.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("windows platform: read token user: %w", err)
	}
	return u.User.Sid, nil
}

// Elevated reports whether the current process token is elevated.
func Elevated() (bool, error) {
	var e, n uint32
	err := xwin.GetTokenInformation(xwin.GetCurrentProcessToken(), xwin.TokenElevation,
		(*byte)(unsafe.Pointer(&e)), uint32(unsafe.Sizeof(e)), &n)
	if err != nil {
		return false, fmt.Errorf("windows platform: read token elevation: %w", err)
	}
	return e != 0, nil
}

// DPAPI returns the user-scope DPAPI Protector (CryptProtectData, CryptUnprotectData): the
// blob opens only for the same user, with no prompt and no extra entropy.
func DPAPI() Protector { return dpapi{} }

type dpapi struct{}

func (dpapi) Protect(plain []byte) ([]byte, error) {
	if len(plain) == 0 {
		return nil, errors.New("windows platform: DPAPI: nothing to seal")
	}
	in := xwin.DataBlob{Size: uint32(len(plain)), Data: &plain[0]}
	var out xwin.DataBlob
	if err := xwin.CryptProtectData(&in, nil, nil, 0, nil, xwin.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, fmt.Errorf("windows platform: DPAPI seal: %w", err)
	}
	return takeBlob(&out, false), nil
}

func (dpapi) Unprotect(blob []byte) ([]byte, error) {
	if len(blob) == 0 {
		return nil, errors.New("windows platform: DPAPI: empty blob")
	}
	in := xwin.DataBlob{Size: uint32(len(blob)), Data: &blob[0]}
	var out xwin.DataBlob
	if err := xwin.CryptUnprotectData(&in, nil, nil, 0, nil, xwin.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, fmt.Errorf("windows platform: DPAPI open: %w", err)
	}
	return takeBlob(&out, true), nil
}

// takeBlob copies a DPAPI output blob into Go memory and frees it, wiping it first when it
// holds plaintext.
func takeBlob(b *xwin.DataBlob, wipe bool) []byte {
	if b.Data == nil {
		return nil
	}
	defer xwin.LocalFree(xwin.Handle(unsafe.Pointer(b.Data)))
	src := unsafe.Slice(b.Data, b.Size)
	out := append([]byte(nil), src...)
	if wipe {
		clear(src)
	}
	return out
}
