package darwin

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/secret"
)

// ErrKeychainUnavailable is wrapped by every master key error that comes from the
// Keychain itself (locked, missing, not reachable from this session, tool missing).
var ErrKeychainUnavailable = errors.New("darwin platform: keychain unavailable")

// errBadItem reports a Keychain item that holds no master key; it is never replaced.
var errBadItem = errors.New("darwin platform: the keychain item does not hold a master key; it was left as it is")

// secItemNotFound is the exit status of security for errSecItemNotFound (-25300).
const secItemNotFound = 44

// KeychainProvider keeps the master key in the user's default (login) Keychain as a
// generic password whose service, account and label are brand.KeychainLabel, stored as
// standard Base64 text. It runs the security tool by absolute path: the key is written only
// on the standard input of "security -i", never in an argument or the environment, and is
// read from the standard output of find-generic-password. A key is created only when the
// Keychain answers that the item does not exist; it never deletes, replaces or falls back
// to a file.
type KeychainProvider struct{ c Config }

var _ platform.MasterKeyProvider = (*KeychainProvider)(nil)

// NewKeychainProvider returns a Keychain master key provider for c.
func NewKeychainProvider(c Config) *KeychainProvider { return &KeychainProvider{c} }

// MasterKey returns the stored master key, creating it on first use. The caller clears it.
func (p *KeychainProvider) MasterKey() ([]byte, error) {
	if !safeName.MatchString(brand.KeychainLabel) {
		return nil, fmt.Errorf("darwin platform: %q is not a valid keychain label", brand.KeychainLabel)
	}
	key, found, err := p.read()
	if err != nil || found {
		return key, err
	}
	// The stored item decides, whatever the add reported: a key another process added in
	// the meantime wins (the add then fails as a duplicate), and security -i may exit 0
	// although its add failed.
	addErr := p.create()
	key, found, err = p.read()
	if err != nil {
		return nil, err
	}
	if !found {
		if addErr != nil {
			return nil, addErr
		}
		return nil, fmt.Errorf("%w: the new master key was not stored", ErrKeychainUnavailable)
	}
	if addErr != nil {
		return key, nil
	}
	logger := p.c.Logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Info("darwin platform: created the master key in the login keychain", "label", brand.KeychainLabel)
	return key, nil
}

// security starts the tool with stdin and returns its stdout, stderr and exit status; err
// means the tool could not be run.
func (p *KeychainProvider) security(stdin []byte, args ...string) (stdout, stderr []byte, code int, err error) {
	if !filepath.IsAbs(p.c.Security) {
		return nil, nil, -1, fmt.Errorf("%w: security tool path %q is not absolute", ErrKeychainUnavailable, p.c.Security)
	}
	var out, errb bytes.Buffer
	cmd := exec.Command(p.c.Security, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out.Bytes(), errb.Bytes(), ee.ExitCode(), nil
	}
	if err != nil {
		clear(out.Bytes())
		return nil, nil, -1, fmt.Errorf("%w: run security: %v", ErrKeychainUnavailable, err)
	}
	return out.Bytes(), errb.Bytes(), 0, nil
}

// read returns the stored key; found is false only when the Keychain says the item is absent.
func (p *KeychainProvider) read() (key []byte, found bool, err error) {
	l := brand.KeychainLabel
	out, errOut, code, err := p.security(nil, "find-generic-password", "-s", l, "-a", l, "-w")
	defer clear(out)
	switch {
	case err != nil:
		return nil, false, err
	case code == secItemNotFound:
		return nil, false, nil
	case code != 0:
		return nil, false, fmt.Errorf("%w: security find-generic-password: %s", ErrKeychainUnavailable, detail(errOut, code, nil))
	}
	text := bytes.TrimSpace(out)
	key = make([]byte, base64.StdEncoding.DecodedLen(len(text)))
	n, err := base64.StdEncoding.Decode(key, text)
	if err != nil || n != secret.MasterKeySize {
		clear(key)
		return nil, true, errBadItem
	}
	return key[:n], true, nil
}

// create stores a fresh random key through the stdin of "security -i". No -U: an existing
// item is never replaced.
func (p *KeychainProvider) create() error {
	key := make([]byte, secret.MasterKeySize)
	_, _ = rand.Read(key) // crypto/rand.Read never returns an error; it crashes instead
	l := brand.KeychainLabel
	head := strings.Join([]string{"add-generic-password", "-s", l, "-a", l, "-l", l, "-w", ""}, " ")
	line := make([]byte, 0, len(head)+base64.StdEncoding.EncodedLen(len(key))+1)
	line = append(line, head...)
	line = base64.StdEncoding.AppendEncode(line, key)
	line = append(line, '\n')
	clear(key)
	out, errOut, code, err := p.security(line, "-i")
	clear(line)
	clear(out)
	clear(errOut)
	if err != nil {
		return err
	}
	if code != 0 { // the output is not quoted: it could echo the stdin line
		return fmt.Errorf("%w: security -i add-generic-password: exit status %d", ErrKeychainUnavailable, code)
	}
	return nil
}
