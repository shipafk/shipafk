// Package linux is the Linux platform (F-05): the systemd user unit, lingering, the root
// check and the master key in a 0600 file. Unit generation and the command runner are
// untagged so they compile and are tested on every host; no test starts systemd.
// Importing the package registers the service manager and the master key provider.
package linux

import (
	"errors"
	"fmt"
	"strings"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
)

// UnitText returns the systemd user unit for spec; home is the user's home directory.
// Program, arguments and home are quoted for systemd (no specifier or variable is
// expanded, no word splits); a control character, a relative program or home, or a home
// that would split the service PATH is refused.
func UnitText(spec platform.ServiceSpec, home string) (string, error) {
	if !strings.HasPrefix(spec.Program, "/") {
		return "", errors.New("linux platform: the program must be an absolute path")
	}
	if !strings.HasPrefix(home, "/") || strings.Contains(home, ":") {
		return "", errors.New("linux platform: the home directory must be an absolute path without a colon")
	}
	words := append([]string{spec.Program, home}, spec.Args...)
	for _, w := range words {
		if strings.IndexFunc(w, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
			return "", errors.New("linux platform: unit text refuses control characters")
		}
	}
	exec := make([]string, 0, len(spec.Args)+1)
	for _, w := range append([]string{spec.Program}, spec.Args...) {
		exec = append(exec, quote(w))
	}
	// A user manager does not read the login shell, so the PATH is explicit and expanded.
	path := strings.Join([]string{home + "/.local/bin", "/usr/local/bin", "/usr/bin", "/bin"}, ":")
	var b strings.Builder
	b.WriteString("[Unit]\nDescription=" + strings.ReplaceAll(brand.Name, "%", "%%") + " daemon\n\n")
	b.WriteString("[Service]\nExecStart=" + strings.Join(exec, " ") + "\n")
	b.WriteString("Environment=" + quoteEnv("PATH="+path) + "\n")
	b.WriteString("Restart=always\nRestartSec=2\n\n")
	b.WriteString("[Install]\nWantedBy=default.target\n")
	return b.String(), nil
}

var unitQuote = strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`, `$`, `$$`)

// quote is one systemd word in double quotes: a backslash or quote is escaped, and %%
// and $$ keep specifiers and variables literal.
func quote(s string) string { return `"` + unitQuote.Replace(s) + `"` }

var envQuote = strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`)

// quoteEnv is one Environment= word: a backslash or quote is escaped and % stays literal,
// but $ is NOT doubled, because systemd.exec does no variable expansion in Environment=
// (a doubled dollar would stay two dollars).
func quoteEnv(s string) string { return `"` + envQuote.Replace(s) + `"` }

func detail(out []byte, code int, err error) string {
	if err != nil {
		return err.Error()
	}
	s := strings.TrimSpace(string(out))
	if len(s) > 200 {
		s = strings.ToValidUTF8(s[:200], "")
	}
	if s == "" {
		return fmt.Sprintf("exit status %d", code)
	}
	return fmt.Sprintf("exit status %d: %s", code, s)
}
