package hosted

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/brand"
)

// The two variables of a hosted machine for its first start and a pairing reset.
const (
	EnvBootstrapToken = brand.EnvPrefix + "BOOTSTRAP_TOKEN"
	EnvControlURL     = brand.EnvPrefix + "CONTROL_URL"
)

// EnvServerName is the variable with the name that the owner gave the workspace. A machine
// has it at every start.
const EnvServerName = brand.EnvPrefix + "SERVER_NAME"

// maxServerName is the longest name that is taken, in characters.
const maxServerName = 64

// ServerName is the name of the workspace, or "" when the machine was given none that can be
// shown.
func ServerName() string {
	name := strings.TrimSpace(os.Getenv(EnvServerName))
	if !utf8.ValidString(name) || utf8.RuneCountInString(name) > maxServerName || strings.ContainsFunc(name, unicode.IsControl) {
		return ""
	}
	return name
}

// MetaControlURL is the meta key holding the https origin of the control plane. It is set
// by the first successful contact; without it a server sends no reports.
const MetaControlURL = "control_url"

// Credentials are the one-time token and the control plane address the machine was started
// with. The token is unexported and no print of a Credentials shows it.
type Credentials struct {
	token      string
	controlURL string
}

// Format prints no member, whatever the verb.
func (Credentials) Format(f fmt.State, _ rune) { fmt.Fprint(f, "hosted.Credentials{}") }

// TakeEnv reads the two variables and removes both from the process environment, also when
// only one is set, so that no child process inherits them. It reports false unless both
// have a value.
func TakeEnv() (*Credentials, bool) {
	c := &Credentials{token: os.Getenv(EnvBootstrapToken), controlURL: os.Getenv(EnvControlURL)}
	// Unsetenv fails only for a malformed name, and both names are constants.
	_ = os.Unsetenv(EnvBootstrapToken)
	_ = os.Unsetenv(EnvControlURL)
	if c.token == "" || c.controlURL == "" {
		return nil, false
	}
	return c, true
}

// Transport carries the requests to the control plane. The daemon uses its own, which
// verifies certificates against the system roots, unless a module provides this one.
type Transport interface{ http.RoundTripper }
