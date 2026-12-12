// Package darwin is the macOS platform (F-05): the per-user LaunchAgent service manager and
// the login Keychain master key provider, both driven through the system tools launchctl and
// security run by absolute path. Plist text and the launchctl argument lists are pure and
// compile everywhere; only register_darwin.go registers the providers, on macOS.
package darwin

import (
	"encoding/xml"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
)

// Config is everything the darwin platform takes from the machine, injectable for tests.
type Config struct {
	Home      string // the user's home directory; LaunchAgents live in Home/Library/LaunchAgents
	UID       int    // the user id of the gui/<uid> launchd domain
	Euid      int
	Force     bool         // run although Euid is 0
	Security  string       // absolute path of the security tool
	Launchctl string       // absolute path of launchctl
	Logger    *slog.Logger // nil means slog.Default()
}

// DefaultConfig reads the machine: the system tools by absolute path (never from PATH), the
// real and effective user ids, Force true when env(brand.EnvPrefix+"FORCE_ROOT") is not empty.
func DefaultConfig(env func(string) string, home string) Config {
	return Config{
		Home:      home,
		UID:       os.Getuid(),
		Euid:      os.Geteuid(),
		Force:     env(brand.EnvPrefix+"FORCE_ROOT") != "",
		Security:  "/usr/bin/security",
		Launchctl: "/bin/launchctl",
	}
}

// safeName is a LaunchAgent label or Keychain name: no path separator, no leading dot, no
// space or quote, so it is safe as a file name and as one token on the security -i stdin.
var safeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// fixedPath follows the install directory in the agent's PATH: Homebrew (Apple silicon,
// then Intel) and launchd's own default.
var fixedPath = []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"}

// plistSafe reports whether s is valid UTF-8 holding only characters a plist string keeps
// as they are: no control character and no XML non-character.
func plistSafe(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	return strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f || r == 0xfffe || r == 0xffff }) < 0
}

// PlistText returns the LaunchAgent property list for spec: started at load, kept alive,
// restarted no sooner than 5 s (launchd's default is 10 s), with an explicit PATH that
// starts with the program's directory. A label that is not a plain name, a relative program
// or one holding a colon (it would split PATH), and a control character or invalid UTF-8 in
// the program or an argument are refused. Every string is XML-escaped.
func PlistText(spec platform.ServiceSpec) (string, error) {
	if !safeName.MatchString(spec.Name) {
		return "", fmt.Errorf("darwin platform: %q is not a valid LaunchAgent label", spec.Name)
	}
	if !strings.HasPrefix(spec.Program, "/") || strings.Contains(spec.Program, ":") {
		return "", errors.New("darwin platform: the program must be an absolute path without a colon")
	}
	words := append([]string{spec.Program}, spec.Args...)
	for _, w := range words {
		if !plistSafe(w) {
			return "", errors.New("darwin platform: plist text refuses control characters and invalid UTF-8")
		}
	}
	var b strings.Builder
	str := func(indent, s string) {
		b.WriteString(indent + "<string>")
		_ = xml.EscapeText(&b, []byte(s)) // a strings.Builder never fails
		b.WriteString("</string>\n")
	}
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString("<plist version=\"1.0\">\n<dict>\n")
	b.WriteString("\t<key>Label</key>\n")
	str("\t", spec.Name)
	b.WriteString("\t<key>ProgramArguments</key>\n\t<array>\n")
	for _, w := range words {
		str("\t\t", w)
	}
	b.WriteString("\t</array>\n")
	b.WriteString("\t<key>EnvironmentVariables</key>\n\t<dict>\n\t\t<key>PATH</key>\n")
	str("\t\t", strings.Join(append([]string{path.Dir(spec.Program)}, fixedPath...), ":"))
	b.WriteString("\t</dict>\n")
	b.WriteString("\t<key>RunAtLoad</key>\n\t<true/>\n")
	b.WriteString("\t<key>KeepAlive</key>\n\t<true/>\n")
	b.WriteString("\t<key>ThrottleInterval</key>\n\t<integer>5</integer>\n")
	b.WriteString("</dict>\n</plist>\n")
	return b.String(), nil
}

func domain(uid int) string { return "gui/" + strconv.Itoa(uid) }

func target(uid int, label string) string { return domain(uid) + "/" + label }

// BootstrapArgs is the launchctl argument list that loads plist into gui/<uid>.
func BootstrapArgs(uid int, plist string) []string {
	return []string{"bootstrap", domain(uid), plist}
}

// BootoutArgs is the launchctl argument list that unloads label from gui/<uid>.
func BootoutArgs(uid int, label string) []string {
	return []string{"bootout", target(uid, label)}
}

// KickstartArgs is the launchctl argument list that starts label in gui/<uid>; kill
// restarts a running instance.
func KickstartArgs(uid int, label string, kill bool) []string {
	if kill {
		return []string{"kickstart", "-k", target(uid, label)}
	}
	return []string{"kickstart", target(uid, label)}
}

// printArgs is the launchctl argument list that describes label in gui/<uid>.
func printArgs(uid int, label string) []string {
	return []string{"print", target(uid, label)}
}
