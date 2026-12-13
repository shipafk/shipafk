package git

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Cause names why a git command failed (PROJECTS-DEFAULTS).
type Cause string

const (
	CauseAuthentication Cause = "authentication"
	CauseNetwork        Cause = "network"
	CauseDiskFull       Cause = "disk_full"
	CauseNotFound       Cause = "not_found"
	CauseUnknown        Cause = "unknown"
)

// causeMarkers lists lower-case stderr fragments per cause. The order of the entries is the
// order of the checks: a full disk and a refused login are specific, a lost connection is
// what is left.
var causeMarkers = []struct {
	cause   Cause
	markers []string
}{
	{CauseDiskFull, []string{"no space left on device", "disk quota exceeded"}},
	{CauseAuthentication, []string{
		"authentication failed", "terminal prompts disabled", "could not read username", "could not read password",
		"permission denied (publickey", "returned error: 401", "returned error: 403", "invalid username or password",
	}},
	{CauseNotFound, []string{"repository not found", "returned error: 404", "does not appear to be a git repository"}},
	{CauseNetwork, []string{
		"could not resolve host", "connection refused", "operation timed out", "connection timed out", "network is unreachable",
		"no route to host", "hung up unexpectedly", "connection reset", "failed to connect", "temporary failure in name resolution",
	}},
}

// CauseFromStderr classifies the stderr of a failed git command.
func CauseFromStderr(stderr string) Cause {
	s := strings.ToLower(stderr)
	for _, c := range causeMarkers {
		for _, m := range c.markers {
			if strings.Contains(s, m) {
				return c.cause
			}
		}
	}
	// "fatal: repository '<path or url>' not found" and "... does not exist", checked last so
	// that a network message that happens to mention a repository is still a network cause.
	if strings.Contains(s, "repository") && (strings.Contains(s, "not found") || strings.Contains(s, "does not exist")) {
		return CauseNotFound
	}
	return CauseUnknown
}

// Version is a parsed git version.
type Version struct{ Major, Minor, Patch int }

// MinVersion is the oldest git the product supports (the rule `doctor` applies too).
var MinVersion = Version{2, 40, 0}

// AtLeast reports whether v is major.minor or newer.
func (v Version) AtLeast(major, minor int) bool {
	return v.Major > major || v.Major == major && v.Minor >= minor
}

func (v Version) String() string { return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch) }

var versionRe = regexp.MustCompile(`(?m)^git version (\d+)\.(\d+)(?:\.(\d+))?`)

// ParseVersion reads the output of `git --version`.
func ParseVersion(out string) (Version, error) {
	m := versionRe.FindStringSubmatch(out)
	if m == nil {
		return Version{}, errors.New("git: cannot read a version from the output of git --version")
	}
	var n [3]int
	for i := range n {
		if m[i+1] == "" {
			continue
		}
		v, err := strconv.Atoi(m[i+1])
		if err != nil {
			return Version{}, errors.New("git: the version number is out of range")
		}
		n[i] = v
	}
	return Version{n[0], n[1], n[2]}, nil
}

var (
	transportRe = regexp.MustCompile(`^[A-Za-z0-9+.-]+::`) // ext::, fd:: and other remote helpers
	schemeRe    = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9+.-]*)://`)
	scpHostRe   = regexp.MustCompile(`^(?:[A-Za-z0-9_][A-Za-z0-9._-]*@)?([A-Za-z0-9][A-Za-z0-9._-]*)$`)
	urlHostRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$`)
)

func refuseURL(reason string) error { return fmt.Errorf("%w: %s", ErrInvalidURL, reason) }

// hasControl reports a control byte, which also covers NUL and line breaks.
func hasControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// ValidateURL applies the production clone-source rules (https, ssh, git and scp-like
// only; no leading '-', no ext:: transport, no password in the URL, no control bytes).
// The reasons it returns never repeat the URL, which may carry a secret.
func ValidateURL(raw string) error {
	switch {
	case raw == "":
		return refuseURL("empty")
	case hasControl(raw) || strings.ContainsAny(raw, " \t"):
		return refuseURL("control character or space")
	case raw[0] == '-':
		return refuseURL("starts with '-'")
	case transportRe.MatchString(raw):
		return refuseURL("remote helper transport")
	}
	if m := schemeRe.FindStringSubmatch(raw); m != nil {
		return validateSchemeURL(raw, strings.ToLower(m[1]))
	}
	host, path, ok := strings.Cut(raw, ":")
	hm := scpHostRe.FindStringSubmatch(host)
	if !ok || path == "" || hm == nil || len(hm[1]) < 2 { // a one-letter host reads as a Windows drive
		return refuseURL("not an https, ssh, git or scp-like address")
	}
	return nil
}

func validateSchemeURL(raw, scheme string) error {
	if scheme != "https" && scheme != "ssh" && scheme != "git" {
		return refuseURL("scheme " + strconv.Quote(scheme) + " is not allowed")
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return refuseURL("not a valid URL")
	case strings.ContainsAny(raw, "?#"):
		return refuseURL("query or fragment")
	case u.User != nil && scheme != "ssh":
		return refuseURL("user information in the URL")
	case u.User != nil:
		if _, has := u.User.Password(); has {
			return refuseURL("password in the URL")
		}
	}
	if h := u.Hostname(); h == "" || !urlHostRe.MatchString(h) {
		return refuseURL("invalid host")
	}
	return nil
}

var (
	userinfoRe = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s'"]*@`)
	tokenRe    = regexp.MustCompile(`(?i)([?&](?:access_token|private_token|oauth_token|token|auth|key|api_key|apikey|password|passwd|secret)=)[^&\s'"]*`)
	tailRe     = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s]*$`)
)

// StripCredentials removes URL userinfo and token query parameters from free text.
func StripCredentials(s string) string {
	if !strings.Contains(s, "://") {
		return s
	}
	s = userinfoRe.ReplaceAllString(s, "${1}")
	return tokenRe.ReplaceAllString(s, "${1}REDACTED")
}

// stripCut is StripCredentials for text that was cut at a byte limit: it also drops an
// authority that the cut left without its closing '/', whose userinfo could not be seen.
func stripCut(s string) string { return tailRe.ReplaceAllString(StripCredentials(s), "${1}") }

// Progress is one parsed progress line of git clone --progress.
type Progress struct {
	Phase   string // "Receiving objects", "Resolving deltas", ...
	Percent int
}

var progressRe = regexp.MustCompile(`^(?:remote: )?([A-Za-z][A-Za-z ]*?):\s+(\d{1,3})% \(`)

// ParseProgress parses one stderr line (no line terminator) of a clone.
func ParseProgress(line string) (Progress, bool) {
	m := progressRe.FindStringSubmatch(line)
	if m == nil {
		return Progress{}, false
	}
	pct, _ := strconv.Atoi(m[2])
	if pct > 100 {
		return Progress{}, false
	}
	return Progress{Phase: m[1], Percent: pct}, true
}

// firstLine is the first line of stderr that says something: not blank, not a progress
// update and not git's "Cloning into" banner. A "remote:" line (the server's informational
// output such as "Enumerating objects") is the answer only when nothing else is left. It is
// bounded and free of credentials.
func firstLine(stderr string) string {
	remote := ""
	for _, l := range strings.FieldsFunc(stderr, func(r rune) bool { return r == '\n' || r == '\r' }) {
		l = strings.TrimSpace(l)
		if _, progress := ParseProgress(l); l == "" || progress || strings.HasPrefix(l, "Cloning into ") {
			continue
		}
		if strings.HasPrefix(l, "remote:") {
			if remote == "" {
				remote = l
			}
			continue
		}
		return bound(l)
	}
	if remote != "" {
		return bound(remote)
	}
	return ""
}

// bound strips credentials from a cause line and cuts it at 300 characters.
func bound(l string) string {
	l = StripCredentials(l)
	if r := []rune(l); len(r) > 300 {
		l = string(r[:300])
	}
	return l
}
