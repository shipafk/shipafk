package git

import (
	"errors"
	"github.com/shipafk/shipafk/internal/testkit"
	"strconv"
	"strings"
	"testing"
)

// F-10 AC4 (runner leg): the cause of a failed clone comes from git's stderr.
func TestF10_A4_gitRunnerCauseExtractionFromStderr(t *testing.T) {
	cases := []struct {
		name   string
		stderr string
		want   Cause
	}{
		{"auth failed", "fatal: Authentication failed for 'https://example.invalid/o/r.git/'\n", CauseAuthentication},
		{"prompts disabled", "fatal: could not read Username for 'https://example.invalid': terminal prompts disabled\n", CauseAuthentication},
		{"ssh publickey", "git@example.invalid: Permission denied (publickey).\nfatal: Could not read from remote repository.\n", CauseAuthentication},
		{"http 403", "fatal: unable to access 'https://example.invalid/o/r.git/': The requested URL returned error: 403\n", CauseAuthentication},
		{"invalid credentials", "remote: Invalid username or password.\nfatal: Authentication failed for 'https://example.invalid/o/r.git/'\n", CauseAuthentication},
		{"unresolved host", "fatal: unable to access 'https://example.invalid/o/r.git/': Could not resolve host: example.invalid\n", CauseNetwork},
		{"refused", "fatal: unable to access 'https://example.invalid/o/r.git/': Failed to connect to example.invalid port 443 after 12 ms: Connection refused\n", CauseNetwork},
		{"timed out", "ssh: connect to host example.invalid port 22: Operation timed out\nfatal: Could not read from remote repository.\n", CauseNetwork},
		{"unreachable", "ssh: connect to host example.invalid port 22: Network is unreachable\n", CauseNetwork},
		{"hung up", "fatal: the remote end hung up unexpectedly\n", CauseNetwork},
		{"no space", "fatal: write error: No space left on device\n", CauseDiskFull},
		{"no space on unpack", "error: unable to write file x: No space left on device\nfatal: unable to checkout working tree\n", CauseDiskFull},
		{"quota", "fatal: failed to write object: Disk quota exceeded\n", CauseDiskFull},
		{"repo not found", "remote: Repository not found.\nfatal: repository 'https://example.invalid/o/r.git/' not found\n", CauseNotFound},
		{"http 404", "fatal: unable to access 'https://example.invalid/o/r.git/': The requested URL returned error: 404\n", CauseNotFound},
		{"not a repo", "fatal: '/nope/r.git' does not appear to be a git repository\nfatal: Could not read from remote repository.\n", CauseNotFound},
		{"local repo missing", "fatal: repository '/nope/r.git' does not exist\n", CauseNotFound},
		{"unknown text", "fatal: something nobody planned for\n", CauseUnknown},
		{"empty", "", CauseUnknown},
	}
	for _, c := range cases {
		if got := CauseFromStderr(c.stderr); got != c.want {
			t.Errorf("%s: cause = %q, want %q", c.name, got, c.want)
		}
	}
}

// F-10 AC4: the URL is the one place user text reaches git as an argument.
func TestF10_A4_urlWithLeadingDashOrExtTransportRejected(t *testing.T) {
	secrets := testkit.NewSecrets()
	pw := secrets.New(t, "url password")
	bad := []string{
		"-oProxyCommand=touch-pwned",
		"--upload-pack=touch-pwned",
		"-u",
		"ext::sh -c touch% /tmp/pwned",
		"EXT::sh -c touch% /tmp/pwned",
		"fd::17/foo",
		"ssh://-oProxyCommand=touch-pwned/r.git",
		"-oProxyCommand=x:path",
		"file:///etc",
		"/abs/local/repo.git",
		"./relative/repo.git",
		"http://example.invalid/o/r.git",
		"ftp://example.invalid/o/r.git",
		"https://example.invalid/o/r.git\n--upload-pack=touch-pwned",
		"https://example.invalid/o/r.git\x00",
		"https://exam ple.invalid/o/r.git",
		"",
		"https://user:" + pw + "@example.invalid/o/r.git",
		"ftp://user:" + pw + "@example.invalid/o/r.git",
	}
	for i, u := range bad {
		err := ValidateURL(u)
		if !errors.Is(err, ErrInvalidURL) {
			// Some of these URLs hold the password: report the index, never the text.
			t.Errorf("bad URL #%d: ValidateURL did not answer ErrInvalidURL (err is nil: %v)", i, err == nil)
			continue
		}
		secrets.AssertAbsent(t, "the refusal of bad URL "+itoaIdx(i), []byte(err.Error()))
	}
	good := []string{
		"https://example.invalid/o/r.git",
		"https://example.invalid/o/r",
		"ssh://git@example.invalid/o/r.git",
		"ssh://example.invalid:2222/o/r.git",
		"git://example.invalid/o/r.git",
		"git@example.invalid:o/r.git",
		"example.invalid:o/r.git",
	}
	for _, u := range good {
		if err := ValidateURL(u); err != nil {
			t.Errorf("ValidateURL(%q) = %v, want nil", u, err)
		}
	}
}

// F-10 AC4 (no credentials leak): URLs in free text lose userinfo and token parameters.
func TestF10_A4_stripCredentialsFromUrlsInText(t *testing.T) {
	secrets := testkit.NewSecrets()
	s := secrets.New(t, "url token")
	strip := []string{
		"fatal: unable to access 'https://oauth2:" + s + "@example.invalid/o/r.git/': Could not resolve host",
		"fatal: unable to access 'https://" + s + "@example.invalid/o/r.git/': 403",
		"fatal: Authentication failed for 'https://user:" + s + "@example.invalid/o/r.git/'",
		"fatal: unable to access 'https://example.invalid/o/r.git/?access_token=" + s + "&x=1'",
		"see https://example.invalid/o/r.git?token=" + s,
		"see https://example.invalid/o/r.git?private_token=" + s + " for details",
	}
	for i, in := range strip {
		out := StripCredentials(in)
		if strings.Contains(out, s) {
			t.Errorf("strip text #%d: the output still holds the credential", i)
		}
		if !strings.Contains(out, "example.invalid/o/r.git") {
			t.Errorf("strip text #%d: the output lost the host and path", i)
		}
	}
	for _, keep := range []string{
		"git@example.invalid:o/r.git",
		"fatal: repository 'https://example.invalid/o/r.git/' not found",
		"Receiving objects:  45% (45/100)",
		"",
	} {
		if got := StripCredentials(keep); got != keep {
			t.Errorf("StripCredentials(%q) = %q, want it unchanged", keep, got)
		}
	}
}

// F-10 AC4: the version rule is the one doctor uses (git 2.40 or newer).
func TestF10_A4_versionParseAndLfsDetection(t *testing.T) {
	ok := []struct {
		in   string
		want Version
	}{
		{"git version 2.40.1\n", Version{2, 40, 1}},
		{"git version 2.39.5 (Apple Git-154)\n", Version{2, 39, 5}},
		{"git version 2.43.0.windows.1\n", Version{2, 43, 0}},
		{"git version 2.40\n", Version{2, 40, 0}},
		{"git version 2.45.0-rc1\n", Version{2, 45, 0}},
		{"git version 3.0.0\n", Version{3, 0, 0}},
	}
	for _, c := range ok {
		got, err := ParseVersion(c.in)
		if err != nil || got != c.want {
			t.Errorf("ParseVersion(%q) = %v, %v; want %v", c.in, got, err, c.want)
		}
	}
	for _, in := range []string{"", "hello", "git version", "git version x.y.z", "git-lfs/3.4.0 (GitHub)"} {
		if _, err := ParseVersion(in); err == nil {
			t.Errorf("ParseVersion(%q) succeeded, want an error", in)
		}
	}
	atLeast := []struct {
		v    Version
		want bool
	}{
		{Version{2, 40, 0}, true}, {Version{2, 40, 1}, true}, {Version{2, 39, 9}, false},
		{Version{2, 100, 0}, true}, {Version{3, 0, 0}, true}, {Version{1, 99, 0}, false},
	}
	for _, c := range atLeast {
		if got := c.v.AtLeast(2, 40); got != c.want {
			t.Errorf("%v.AtLeast(2, 40) = %v, want %v", c.v, got, c.want)
		}
	}
	if MinVersion != (Version{2, 40, 0}) {
		t.Errorf("MinVersion = %v, want 2.40.0", MinVersion)
	}
}

// F-10 AC1: clone progress is shown; git writes it to stderr with \r between updates.
func TestF10_A1_cloneProgressLineParsed(t *testing.T) {
	ok := []struct {
		line string
		want Progress
	}{
		{"Receiving objects:  45% (45/100), 1.20 MiB | 2.00 MiB/s", Progress{"Receiving objects", 45}},
		{"Receiving objects: 100% (100/100), 2.10 MiB | 2.00 MiB/s, done.", Progress{"Receiving objects", 100}},
		{"remote: Counting objects: 100% (10/10), done.", Progress{"Counting objects", 100}},
		{"remote: Compressing objects:  50% (5/10)", Progress{"Compressing objects", 50}},
		{"Resolving deltas:   7% (7/100)", Progress{"Resolving deltas", 7}},
		{"Updating files:  50% (5/10)", Progress{"Updating files", 50}},
	}
	for _, c := range ok {
		got, found := ParseProgress(c.line)
		if !found || got != c.want {
			t.Errorf("ParseProgress(%q) = %v, %v; want %v", c.line, got, found, c.want)
		}
	}
	for _, line := range []string{"", "Cloning into 'x'...", "fatal: repository not found", "warning: You appear to have cloned an empty repository.", "Submodule 'lib' (x) registered for path 'lib'"} {
		if p, found := ParseProgress(line); found {
			t.Errorf("ParseProgress(%q) = %v, want no progress", line, p)
		}
	}
}

// itoaIdx names a table row in failure text without quoting the row.
func itoaIdx(i int) string { return "#" + strconv.Itoa(i) }
