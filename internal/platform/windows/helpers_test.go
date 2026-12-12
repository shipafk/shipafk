package windows_test

import (
	"bytes"
	"encoding/xml"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
)

// Everything here is built at run time from the brand constants; no golden holds a product
// name (F-01 AC4). Nothing in this file needs Windows.

const (
	taskNS   = "http://schemas.microsoft.com/windows/2004/02/mit/task"
	userID   = `HOST\alice`
	userSID  = "S-1-5-21-1004336348-1177238915-682003330-1001"
	localBin = `C:\Users\alice\AppData\Local\Programs\`
)

// daemonExe is the installed daemon path, built from the brand constants.
func daemonExe() string { return localBin + brand.DaemonBinary + ".exe" }

func taskSpec(args ...string) platform.ServiceSpec {
	return platform.ServiceSpec{Name: brand.ScheduledTaskName, Program: daemonExe(), Args: args}
}

// taskDoc is the part of the Task Scheduler schema the tests read.
type taskDoc struct {
	XMLName  xml.Name
	Version  string `xml:"version,attr"`
	Triggers struct {
		Any []struct {
			XMLName xml.Name
			Enabled string `xml:"Enabled"`
			UserID  string `xml:"UserId"`
		} `xml:",any"`
	} `xml:"Triggers"`
	Principals struct {
		Principal []struct {
			ID        string `xml:"id,attr"`
			UserID    string `xml:"UserId"`
			LogonType string `xml:"LogonType"`
			RunLevel  string `xml:"RunLevel"`
		} `xml:"Principal"`
	} `xml:"Principals"`
	Settings struct {
		DisallowStartIfOnBatteries string `xml:"DisallowStartIfOnBatteries"`
		StopIfGoingOnBatteries     string `xml:"StopIfGoingOnBatteries"`
		ExecutionTimeLimit         string `xml:"ExecutionTimeLimit"`
		Hidden                     string `xml:"Hidden"`
		Enabled                    string `xml:"Enabled"`
		RestartOnFailure           *struct {
			Interval string `xml:"Interval"`
			Count    string `xml:"Count"`
		} `xml:"RestartOnFailure"`
	} `xml:"Settings"`
	Actions struct {
		Context string `xml:"Context,attr"`
		Any     []struct {
			XMLName   xml.Name
			Command   string `xml:"Command"`
			Arguments string `xml:"Arguments"`
		} `xml:",any"`
	} `xml:"Actions"`
}

// decodeTaskFile turns the bytes handed to schtasks /XML into text: UTF-16LE with a BOM or
// UTF-8 with or without a BOM.
func decodeTaskFile(t *testing.T, b []byte) string {
	t.Helper()
	switch {
	case bytes.HasPrefix(b, []byte{0xFF, 0xFE}):
		b = b[2:]
		if len(b)%2 != 0 {
			t.Fatalf("UTF-16 task file has an odd length %d", len(b))
		}
		u := make([]uint16, len(b)/2)
		for i := range u {
			u[i] = uint16(b[2*i]) | uint16(b[2*i+1])<<8
		}
		return string(utf16.Decode(u))
	case bytes.HasPrefix(b, []byte{0xEF, 0xBB, 0xBF}):
		return string(b[3:])
	}
	return string(b)
}

// parseTask parses task XML text; a declared UTF-16 encoding is accepted because the text
// is already decoded.
func parseTask(t *testing.T, text string) taskDoc {
	t.Helper()
	var doc taskDoc
	d := xml.NewDecoder(strings.NewReader(text))
	d.CharsetReader = func(label string, r io.Reader) (io.Reader, error) { return r, nil }
	if err := d.Decode(&doc); err != nil {
		t.Fatalf("task XML does not parse: %v\n%s", err, text)
	}
	return doc
}

// call is one command the fake runner saw.
type call struct {
	Name    string
	Args    []string
	XMLFile string // content of the /XML file at the time of the call, decoded
	XMLPath string
}

func (c call) String() string { return strings.Join(append([]string{c.Name}, c.Args...), " ") }

// isSchtasks reports whether c runs schtasks.exe (bare or by absolute path, any case).
func (c call) isSchtasks() bool {
	n := strings.ToLower(c.Name)
	n = n[strings.LastIndexAny(n, `\/`)+1:]
	return n == "schtasks" || n == "schtasks.exe"
}

// has reports whether the switch sw (for example "/Create") is present, in any case.
func (c call) has(sw string) bool {
	for _, a := range c.Args {
		if strings.EqualFold(a, sw) {
			return true
		}
	}
	return false
}

// value returns the argument after the switch sw.
func (c call) value(sw string) (string, bool) {
	for i, a := range c.Args {
		if strings.EqualFold(a, sw) && i+1 < len(c.Args) {
			return c.Args[i+1], true
		}
	}
	return "", false
}

// verb is the schtasks operation of c: create, delete, run, end, query or "".
func (c call) verb() string {
	for _, v := range []string{"create", "delete", "run", "end", "query", "change"} {
		if c.has("/" + v) {
			return v
		}
	}
	return ""
}

// fakeRun is the injected Runner: it records every call and never starts a process.
type fakeRun struct {
	mu    sync.Mutex
	calls []call
	reply func(c call) (out []byte, code int, err error) // nil: every command succeeds
}

func (f *fakeRun) run(t *testing.T) func(string, ...string) ([]byte, int, error) {
	return func(name string, args ...string) ([]byte, int, error) {
		c := call{Name: name, Args: append([]string(nil), args...)}
		if p, ok := c.value("/XML"); ok {
			c.XMLPath = p
			if b, err := os.ReadFile(p); err == nil {
				c.XMLFile = decodeTaskFile(t, b)
			}
		}
		f.mu.Lock()
		f.calls = append(f.calls, c)
		reply := f.reply
		f.mu.Unlock()
		if reply != nil {
			return reply(c)
		}
		return nil, 0, nil
	}
}

func (f *fakeRun) all() []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]call(nil), f.calls...)
}

// verbs lists the schtasks verbs in call order, failing on any other program.
func (f *fakeRun) verbs(t *testing.T) []string {
	t.Helper()
	var v []string
	for _, c := range f.all() {
		if !c.isSchtasks() {
			t.Errorf("unexpected command %q: only schtasks.exe may be run", c)
			continue
		}
		v = append(v, c.verb())
	}
	return v
}

var (
	aceRe = regexp.MustCompile(`^\(([^;()]*);([^;()]*);([^;()]*);([^;()]*);([^;()]*);([^;()]*)\)`)
	sidRe = regexp.MustCompile(`^S-1-\d+(-\d+)+$`)
)

// ace is one access control entry of an SDDL DACL.
type ace struct{ Type, Flags, Rights, Trustee string }

// dacl splits the D: part of an SDDL string into its flags and ACEs.
func dacl(t *testing.T, sddl string) (flags string, aces []ace) {
	t.Helper()
	i := strings.Index(sddl, "D:")
	if i < 0 {
		t.Fatalf("SDDL %q has no DACL (D:)", sddl)
	}
	rest := sddl[i+2:]
	j := strings.IndexAny(rest, "(")
	if j < 0 {
		t.Fatalf("SDDL %q has an empty DACL: nobody, not even the owner, could connect", sddl)
	}
	flags, rest = rest[:j], rest[j:]
	for strings.HasPrefix(rest, "(") {
		m := aceRe.FindStringSubmatch(rest)
		if m == nil {
			t.Fatalf("SDDL %q: malformed ACE at %q", sddl, rest)
		}
		aces = append(aces, ace{Type: m[1], Flags: m[2], Rights: m[3], Trustee: m[6]})
		rest = rest[len(m[0]):]
	}
	if rest != "" && !strings.HasPrefix(rest, "S:") {
		t.Fatalf("SDDL %q: unexpected text after the DACL: %q", sddl, rest)
	}
	return flags, aces
}

// checkOwnerOnly asserts that every allow ACE of the DACL names sid and nobody else, and that
// sid has at least one allow ACE. Deny ACEs only take access away and are accepted.
func checkOwnerOnly(t *testing.T, sddl, sid string) []ace {
	t.Helper()
	_, aces := dacl(t, sddl)
	var own []ace
	for _, a := range aces {
		if a.Type == "D" || a.Type == "OD" {
			continue
		}
		if a.Trustee != sid {
			t.Errorf("SDDL %q grants %q to %q: owner-only means only %s", sddl, a.Rights, a.Trustee, sid)
			continue
		}
		own = append(own, a)
	}
	if len(own) == 0 {
		t.Errorf("SDDL %q gives the owner %s no access", sddl, sid)
	}
	return own
}
