package testkit

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"strconv"
	"strings"
	"sync"
)

// MinSecretLen is the shortest value Add accepts. A shorter value would match ordinary
// text and make the scan fail for the wrong reason.
const MinSecretLen = 8

// Secrets is the registry of fixture secrets of one test. It never prints a value:
// failures name the label given to Add and the place that was scanned.
type Secrets struct {
	mu    sync.Mutex
	items []secret
}

type secret struct {
	label string
	forms [][]byte // the value as it may appear in output
}

func NewSecrets() *Secrets { return &Secrets{} }

// String and GoString keep the values out of any %v, %+v, %s or %#v print of a registry.
func (s *Secrets) String() string   { return "testkit.Secrets{values hidden}" }
func (s *Secrets) GoString() string { return s.String() }

// Add registers value under label and returns value, so a fixture can be written as
// s.Add(t, "token", "...") and the registered text cannot drift from the used text. A
// value shorter than MinSecretLen is reported through t and not registered.
func (s *Secrets) Add(t Reporter, label, value string) string {
	t.Helper()
	if len(value) < MinSecretLen {
		t.Errorf("testkit: secret %q is shorter than %d bytes and was not registered", label, MinSecretLen)
		return value
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = append(s.items, secret{label: label, forms: forms(value)})
	return value
}

// FixturePrefix starts every value made by New. A scan of test output across whole runs,
// where no registry is at hand, searches for it: no run may print it.
const FixturePrefix = "fixture-secret-"

// New makes a random secret that starts with FixturePrefix, registers it under label and
// returns it.
func (s *Secrets) New(t Reporter, label string) string {
	t.Helper()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Errorf("testkit: no randomness for secret %q: %v", label, err)
	}
	return s.Add(t, label, FixturePrefix+hex.EncodeToString(b[:]))
}

// forms lists the ways a whole secret value shows up in output: as is, hex, base64 (both
// alphabets), and escaped the way strconv.Quote (slog text) and encoding/json (slog JSON)
// would write it. Fragments of a secret are not covered.
func forms(v string) [][]byte {
	inner := func(quoted string) string { return quoted[1 : len(quoted)-1] }
	js, _ := json.Marshal(v)
	seen := map[string]bool{}
	var out [][]byte
	for _, f := range []string{
		v,
		hex.EncodeToString([]byte(v)),
		base64.StdEncoding.EncodeToString([]byte(v)),
		base64.RawURLEncoding.EncodeToString([]byte(v)),
		inner(strconv.Quote(v)),
		inner(string(js)),
	} {
		if !seen[f] {
			seen[f] = true
			out = append(out, []byte(f))
		}
	}
	return out
}

// Leaks returns the labels of the registered secrets found in data, never the values.
func (s *Secrets) Leaks(data []byte) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var labels []string
	for _, it := range s.items {
		for _, f := range it.forms {
			if bytes.Contains(data, f) {
				labels = append(labels, it.label)
				break
			}
		}
	}
	return labels
}

// AssertAbsent fails t if data, which came from where (a log, an error, an event), holds
// a registered secret. The report carries where and the labels only.
func (s *Secrets) AssertAbsent(t Reporter, where string, data []byte) {
	t.Helper()
	if labels := s.Leaks(data); len(labels) > 0 {
		t.Errorf("testkit: %s contains fixture secret(s): %s", where, strings.Join(labels, ", "))
	}
}

// Capture records everything logged through its Logger, at every level, for the
// SPEC 8.3 log scan.
type Capture struct {
	secrets *Secrets
	out     lockedBuffer
	logger  *slog.Logger
}

// NewCapture returns a Capture whose scan uses the secrets registered in s, including
// those added after the Capture was made.
func (s *Secrets) NewCapture() *Capture {
	c := &Capture{secrets: s}
	c.logger = slog.New(slog.NewTextHandler(&c.out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return c
}

// Logger is the logger to hand to the code under test.
func (c *Capture) Logger() *slog.Logger { return c.logger }

// Text returns what was logged so far. A test that prints it may print a secret it
// should have caught; assert with AssertNoSecrets first.
func (c *Capture) Text() string { return c.out.String() }

// AssertNoSecrets fails t if anything logged so far holds a registered secret.
func (c *Capture) AssertNoSecrets(t Reporter) {
	t.Helper()
	c.secrets.AssertAbsent(t, "captured log", c.out.Bytes())
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.buf.Bytes())
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
