package testkit

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const tokenValue = "tok-4f9a1c7e-fixture"

const bs = `\` // one backslash

func TestSecrets_AddReturnsValueAndLeaksNameTheLabel(t *testing.T) {
	s := NewSecrets()
	rec := &recorder{}
	if got := s.Add(rec, "api token", tokenValue); got != tokenValue {
		t.Fatalf("Add returned %q", got)
	}
	if len(rec.msgs) != 0 {
		t.Fatalf("Add reported %v", rec.msgs)
	}
	if got := s.Leaks([]byte("nothing here")); got != nil {
		t.Fatalf("Leaks on clean data = %v", got)
	}
	if got := s.Leaks([]byte("x " + tokenValue + " y")); len(got) != 1 || got[0] != "api token" {
		t.Fatalf("Leaks = %v, want [api token]", got)
	}
}

func TestSecrets_FindsEveryOutputForm(t *testing.T) {
	odd := "pa\"ss\\word wi<th> spaces\n"
	for name, text := range map[string]string{
		"raw":        tokenValue,
		"hex":        hex.EncodeToString([]byte(tokenValue)),
		"base64":     base64.StdEncoding.EncodeToString([]byte(tokenValue)),
		"base64 url": base64.RawURLEncoding.EncodeToString([]byte(tokenValue)),
		"quoted":     strconv.Quote(odd),
		// encoding/json writes < and > as backslash-u003c and backslash-u003e, which
		// strconv.Quote does not, so only the json form of odd can match this text.
		"json escape": `"pa\"ss\\word wi` + bs + `u003cth` + bs + `u003e spaces\n"`,
	} {
		s := NewSecrets()
		value := tokenValue
		if name == "quoted" || name == "json escape" {
			value = odd
		}
		s.Add(&recorder{}, "k", value)
		if got := s.Leaks([]byte("level=INFO msg=x v=" + text)); len(got) != 1 {
			t.Errorf("%s form not found", name)
		}
	}
}

func TestSecrets_ShortAndEmptyValuesAreRefusedNotRegistered(t *testing.T) {
	s := NewSecrets()
	rec := &recorder{}
	s.Add(rec, "empty", "")
	s.Add(rec, "short", "abcdefg") // one byte under MinSecretLen
	if len(rec.msgs) != 2 {
		t.Fatalf("got %d reports, want 2: %v", len(rec.msgs), rec.msgs)
	}
	if got := s.Leaks([]byte("abcdefg and anything")); got != nil {
		t.Fatalf("a refused value was registered: %v", got)
	}
	s.Add(rec, "ok", "abcdefgh")
	if len(rec.msgs) != 2 {
		t.Fatal("a value of MinSecretLen bytes was refused")
	}
}

func TestSecrets_FailureNamesWhereAndLabelButNeverTheValue(t *testing.T) {
	s := NewSecrets()
	s.Add(&recorder{}, "refresh token", tokenValue)
	rec := &recorder{}
	s.AssertAbsent(rec, "daemon log", []byte("connected with "+tokenValue))
	got := rec.text()
	if !strings.Contains(got, "refresh token") || !strings.Contains(got, "daemon log") {
		t.Fatal("report lacks label or place") // never print got: it may hold the secret
	}
	for _, f := range forms(tokenValue) {
		if strings.Contains(got, string(f)) {
			t.Fatal("report contains the secret") // report the fact, not the text
		}
	}
	clean := &recorder{}
	s.AssertAbsent(clean, "daemon log", []byte("all quiet"))
	if len(clean.msgs) != 0 {
		t.Fatalf("clean data reported: %v", clean.msgs)
	}
}

func TestSecrets_PrintingTheRegistryHidesValues(t *testing.T) {
	s := NewSecrets()
	s.Add(&recorder{}, "k", tokenValue)
	for _, verb := range []string{"%v", "%+v", "%s", "%#v"} {
		out := fmt.Sprintf(verb, s) + fmt.Sprintf(verb, struct{ R *Secrets }{s})
		for _, f := range forms(tokenValue) {
			if strings.Contains(out, string(f)) {
				t.Fatalf("%s print shows the secret", verb)
			}
		}
	}
}

func TestSecrets_RegistriesDoNotShareState(t *testing.T) {
	a, b := NewSecrets(), NewSecrets()
	a.Add(&recorder{}, "k", tokenValue)
	if got := b.Leaks([]byte(tokenValue)); got != nil {
		t.Fatalf("registry b saw a secret registered in a: %v", got)
	}
}

func TestCapture_FlagsSecretInMessageAttributeAndGroup(t *testing.T) {
	odd := "pa\"ss word\\1"
	for name, log := range map[string]func(c *Capture){
		"message":   func(c *Capture) { c.Logger().Info("token " + tokenValue) },
		"attribute": func(c *Capture) { c.Logger().Warn("x", "token", tokenValue) },
		"escaped":   func(c *Capture) { c.Logger().Error("x", "password", odd) },
		"derived": func(c *Capture) {
			c.Logger().With("a", 1).WithGroup("g").Debug("x", "token", tokenValue)
		},
		"error value": func(c *Capture) { c.Logger().Info("x", "err", fmt.Errorf("denied for %s", tokenValue)) },
	} {
		s := NewSecrets()
		c := s.NewCapture()
		s.Add(&recorder{}, "token", tokenValue)
		s.Add(&recorder{}, "password", odd)
		log(c)
		rec := &recorder{}
		c.AssertNoSecrets(rec)
		if len(rec.msgs) != 1 {
			t.Errorf("%s: %d reports, want 1", name, len(rec.msgs))
		}
	}
}

func TestCapture_CleanLogPassesAndTextKeepsAllLevels(t *testing.T) {
	s := NewSecrets()
	s.Add(&recorder{}, "token", tokenValue)
	c := s.NewCapture()
	c.Logger().Debug("debug line", "n", 1)
	c.Logger().Info("info line")
	rec := &recorder{}
	c.AssertNoSecrets(rec)
	if len(rec.msgs) != 0 {
		t.Fatalf("clean log reported: %v", rec.msgs)
	}
	if got := c.Text(); !strings.Contains(got, "debug line") || !strings.Contains(got, "info line") {
		t.Fatalf("Text = %q", got)
	}
}

func TestCapture_ConcurrentLogging(t *testing.T) {
	s := NewSecrets()
	c := s.NewCapture()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				c.Logger().Info("tick", "j", j)
				_ = c.Text()
			}
		}()
	}
	wg.Wait()
	if n := strings.Count(c.Text(), "msg=tick"); n != 800 {
		t.Fatalf("captured %d lines, want 800", n)
	}
}

func TestSecrets_NewMakesDistinctPrefixedRegisteredValues(t *testing.T) {
	s := NewSecrets()
	rec := &recorder{}
	a, b := s.New(rec, "a"), s.New(rec, "b")
	if len(rec.msgs) != 0 {
		t.Fatalf("New reported %v", rec.msgs)
	}
	if a == b || !strings.HasPrefix(a, FixturePrefix) || !strings.HasPrefix(b, FixturePrefix) {
		t.Fatal("values are not distinct fixture-prefixed strings")
	}
	if got := s.Leaks([]byte("log: " + b)); len(got) != 1 || got[0] != "b" {
		t.Fatalf("Leaks = %v, want [b]", got)
	}
}
