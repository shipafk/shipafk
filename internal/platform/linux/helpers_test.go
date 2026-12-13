package linux_test

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
)

// userHome is the home directory of the unit text tests; nothing touches it on disk.
const userHome = "/home/alice"

// daemonPath is the installed daemon under home, built from the brand constants.
func daemonPath(home string) string { return home + "/.local/bin/" + brand.DaemonBinary }

func unitSpec(home string, args ...string) platform.ServiceSpec {
	return platform.ServiceSpec{Name: brand.SystemdUnit, Program: daemonPath(home), Args: args}
}

// call is one command the fake runner saw.
type call struct {
	Name       string
	Args       []string
	UnitExists bool // the unit file existed when the command ran
}

func (c call) String() string { return strings.Join(append([]string{c.Name}, c.Args...), " ") }

// fakeRun is the injected Runner: it records every call and never starts a process.
type fakeRun struct {
	mu       sync.Mutex
	unitPath string
	calls    []call
	reply    func(c call) (out []byte, code int, err error) // nil: every command succeeds
}

func (f *fakeRun) run(name string, args ...string) ([]byte, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := call{Name: name, Args: append([]string(nil), args...)}
	if f.unitPath != "" {
		_, err := os.Stat(f.unitPath)
		c.UnitExists = err == nil
	}
	f.calls = append(f.calls, c)
	if f.reply == nil {
		return nil, 0, nil
	}
	return f.reply(c)
}

func (f *fakeRun) got() []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]call(nil), f.calls...)
}

type section map[string][]string

// parseUnit reads unit text: every non-blank, non-comment line must be a [Section] header or
// a Key=Value line inside a section, and no section may appear twice.
func parseUnit(t *testing.T, text string) ([]string, map[string]section) {
	t.Helper()
	var order []string
	secs := map[string]section{}
	var cur section
	for i, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		switch {
		case strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";"):
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			name := line[1 : len(line)-1]
			if _, dup := secs[name]; dup {
				t.Fatalf("line %d: section [%s] appears twice", i+1, name)
			}
			cur = section{}
			secs[name] = cur
			order = append(order, name)
		default:
			k, v, ok := strings.Cut(line, "=")
			if !ok || cur == nil || k == "" || strings.ContainsAny(k, " \t") {
				t.Fatalf("line %d is not a Key=Value line inside a section: %q", i+1, line)
			}
			cur[k] = append(cur[k], v)
		}
	}
	return order, secs
}

// one asserts that key has exactly one value, want.
func one(t *testing.T, s section, key, want string) {
	t.Helper()
	if len(s[key]) != 1 || s[key][0] != want {
		t.Errorf("%s = %q, want exactly one value %q", key, s[key], want)
	}
}

// splitUnitWords splits a systemd command line or Environment= value the way systemd does:
// whitespace separates words, single or double quotes group, a backslash escapes a backslash
// or a quote, %% is a literal percent and $$ a literal dollar. A lone % or $ would be a
// specifier or a variable and is an error: that is how an unescaped path injects meaning.
func splitUnitWords(s string) ([]string, error) { return splitWords(s, true) }

// splitEnvWords is splitUnitWords for an Environment= value: systemd does no variable
// expansion there, so $ is an ordinary character (and $$ stays two dollars).
func splitEnvWords(s string) ([]string, error) { return splitWords(s, false) }

func splitWords(s string, dollarSpecial bool) ([]string, error) {
	var words []string
	var cur strings.Builder
	inWord := false
	var quote byte
	flush := func() {
		if inWord {
			words = append(words, cur.String())
			cur.Reset()
			inWord = false
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\':
			if i+1 >= len(s) || !strings.ContainsRune(`\"'`, rune(s[i+1])) {
				return nil, fmt.Errorf("unsupported escape at %d in %q", i, s)
			}
			i++
			cur.WriteByte(s[i])
			inWord = true
		case c == '%' || (c == '$' && dollarSpecial):
			if i+1 >= len(s) || s[i+1] != c {
				return nil, fmt.Errorf("unescaped %q at %d in %q", c, i, s)
			}
			i++
			cur.WriteByte(c)
			inWord = true
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
		case c == '"' || c == '\'':
			quote = c
			inWord = true
		case c == ' ' || c == '\t':
			flush()
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote in %q", s)
	}
	flush()
	return words, nil
}

// execWords returns the one ExecStart of svc, split into program and arguments.
func execWords(t *testing.T, svc section) []string {
	t.Helper()
	if len(svc["ExecStart"]) != 1 {
		t.Fatalf("ExecStart lines = %q, want exactly one", svc["ExecStart"])
	}
	w, err := splitUnitWords(svc["ExecStart"][0])
	if err != nil {
		t.Fatalf("ExecStart is not valid systemd syntax: %v", err)
	}
	return w
}

// environment returns the variables of every Environment= line of svc.
func environment(t *testing.T, svc section) map[string]string {
	t.Helper()
	env := map[string]string{}
	for _, line := range svc["Environment"] {
		w, err := splitEnvWords(line)
		if err != nil {
			t.Fatalf("Environment is not valid systemd syntax: %v", err)
		}
		for _, kv := range w {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				t.Fatalf("Environment word %q is not NAME=value", kv)
			}
			env[k] = v
		}
	}
	return env
}
