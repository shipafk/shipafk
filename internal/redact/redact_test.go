package redact

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/testkit"
)

// No failure message here carries a payload or a value.

func fixed(values ...string) sourceFunc {
	return func(context.Context, string, string) []string { return values }
}

func maskerOf(values ...string) *Masker {
	m := New()
	m.SetSource("test", fixed(values...))
	return m
}

func fakeTime(m *Masker) *clock.Fake {
	c := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	m.clock = c
	return c
}

func encode(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal("the fixture was not encoded")
	}
	return b
}

func masked(m *Masker, raw json.RawMessage) json.RawMessage {
	return m.Mask(context.Background(), "p", "m", raw)
}

// text masks one string and returns the string that comes out.
func text(t *testing.T, m *Masker, s string) string {
	t.Helper()
	var out string
	if json.Unmarshal(masked(m, encode(t, s)), &out) != nil {
		t.Fatal("the result is not a string")
	}
	return out
}

func TestF14_maskReplacesInEveryString(t *testing.T) {
	secrets := testkit.NewSecrets()
	value := secrets.New(t, "token")
	m := maskerOf(value)

	out := masked(m, encode(t, map[string]any{
		"command": "curl -H " + value,
		"output":  value + "\n" + value,
		"diff":    map[string]any{"hunks": []any{map[string]any{"lines": []any{"+TOKEN=" + value}}}},
		"a":       map[string]any{"b": []any{[]any{map[string]any{"c": value}}}},
		"number":  json.Number("12345678901234567890"),
		"ratio":   1.5,
		"yes":     true,
		"none":    nil,
	}))
	secrets.AssertAbsent(t, "masked event", out)
	if n := strings.Count(string(out), mask); n != 5 {
		t.Errorf("%d replacements, want 5", n)
	}
	for _, want := range []string{
		`"command":"curl -H ` + mask + `"`,
		`"+TOKEN=` + mask + `"`,
		`"number":12345678901234567890`,
		`"ratio":1.5`,
		`"yes":true`,
		`"none":null`,
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("the result lost %s", want)
		}
	}
}

func TestF14_maskLeavesObjectKeys(t *testing.T) {
	m := maskerOf("a-key-that-is-a-value")
	out := masked(m, json.RawMessage(`{"a-key-that-is-a-value":"a-key-that-is-a-value"}`))
	if string(out) != `{"a-key-that-is-a-value":"`+mask+`"}` {
		t.Error("want the key kept and the string replaced")
	}
}

func TestF14_maskLooksAtWhatItReturnsWhenKeysRepeat(t *testing.T) {
	secrets := testkit.NewSecrets()
	value := secrets.New(t, "token")
	out := masked(maskerOf(value), json.RawMessage(`{"a":"`+value+`","a":"x"}`))
	secrets.AssertAbsent(t, "masked event", out)
}

func TestF14_maskFindsOtherForms(t *testing.T) {
	quoted := `pa"ss\word<&>-value`
	trailing := "value-with-a-newline\n"
	lines := "-----first line-----\r\nsecond-line-of-key\nshort\n"
	m := maskerOf(quoted, trailing, lines)

	inJSON := string(encode(t, quoted))
	noHTML := `pa\"ss\\word<&>-value`
	for name, s := range map[string]string{
		"as it is":                 quoted,
		"escaped":                  inJSON[1 : len(inJSON)-1],
		"escaped, html left":       noHTML,
		"newline removed":          "value-with-a-newline",
		"escaped newline":          `value-with-a-newline\n`,
		"the first line alone":     "-----first line-----",
		"a middle line alone":      "second-line-of-key",
		"the whole value":          lines,
		"the whole value, escaped": `-----first line-----\r\nsecond-line-of-key\nshort\n`,
	} {
		got := text(t, m, "<"+s+">")
		if !strings.Contains(got, mask) || strings.Contains(got, "value") || strings.Contains(got, "line") {
			t.Errorf("%s: not replaced", name)
		}
	}
	if text(t, m, "short") != "short" {
		t.Error("a short line was replaced")
	}
}

func TestF14_maskTakesTheLongestValueFirst(t *testing.T) {
	m := maskerOf("abcdefgh", "abcdefgh-and-more")
	m.SetSource("other", fixed("abcdefgh-and"))
	if got := text(t, m, "[abcdefgh-and-more]"); got != "["+mask+"]" {
		t.Error("a part of the longest value is left")
	}
}

func TestF14_maskSkipsHarmlessValues(t *testing.T) {
	m := maskerOf("", "1234567", "ééééééé", "true", "false", "localhost", "production",
		"development", "staging", "localhost\n", "abcdefg\n")
	in := "1234567 ééééééé true false localhost\n production development staging abcdefg\n"
	if text(t, m, in) != in {
		t.Error("a harmless value was replaced")
	}
	if text(t, maskerOf("éééééééé"), "éééééééé") != mask {
		t.Error("a value of eight characters was not replaced")
	}
}

// A value that arrives in two pieces of a stream is in neither of them, so it is not found.
// This is a limit of masking one event at a time.
func TestF14_maskDoesNotFindASplitValue(t *testing.T) {
	value := "split-over-two-pieces"
	m := maskerOf(value)
	first, second := text(t, m, value[:10]), text(t, m, value[10:])
	if first+second != value {
		t.Error("a piece was replaced; the documented limit has changed")
	}
}

func TestF14_maskDropsInvalidJSON(t *testing.T) {
	for _, m := range []*Masker{New(), maskerOf("some-secret-value")} {
		for _, in := range []string{"", "{", `{"a":"some-secret-value"`, `"x" "some-secret-value"`, "some-secret-value"} {
			if string(masked(m, json.RawMessage(in))) != "null" {
				t.Errorf("invalid input of %d bytes was not dropped", len(in))
			}
		}
	}
}

func TestF14_maskWithoutValuesKeepsTheEvent(t *testing.T) {
	in := `{"b":1, "a":"text"}`
	for _, m := range []*Masker{New(), maskerOf(), maskerOf("short")} {
		if string(masked(m, json.RawMessage(in))) != in {
			t.Error("the event changed")
		}
	}
}

func TestF14_maskAsksForTheProjectAndMember(t *testing.T) {
	m := New()
	m.SetSource("test", func(_ context.Context, projectID, memberID string) []string {
		return []string{"value-of-" + projectID + "-" + memberID}
	})
	in := encode(t, "value-of-p1-m1 value-of-p2-m2")
	one := m.Mask(context.Background(), "p1", "m1", in)
	two := m.Mask(context.Background(), "p2", "m2", in)
	if string(one) != `"`+mask+` value-of-p2-m2"` || string(two) != `"value-of-p1-m1 `+mask+`"` {
		t.Error("the values of one scope were used for another")
	}
}

func TestF14_changedValueIsMaskedWithinTenSeconds(t *testing.T) {
	m := New()
	now := fakeTime(m)
	value, calls := "the-first-value", 0
	m.SetSource("test", func(context.Context, string, string) []string {
		calls++
		return []string{value}
	})
	if text(t, m, value) != mask {
		t.Fatal("the first value was not replaced")
	}

	value = "the-second-value"
	now.Advance(10*time.Second - time.Nanosecond)
	text(t, m, value)
	if calls != 1 {
		t.Fatalf("%d calls within ten seconds, want 1", calls)
	}
	now.Advance(time.Nanosecond)
	if text(t, m, value) != mask {
		t.Error("the changed value was not replaced after ten seconds")
	}
	if calls != 2 {
		t.Errorf("%d calls, want 2", calls)
	}
}

func TestF14_failingSourceKeepsItsValues(t *testing.T) {
	const value = "kept-through-failures"
	for name, fail := range map[string]sourceFunc{
		"no answer": fixed(),
		"a panic":   func(context.Context, string, string) []string { panic(value) },
		"too slow": func(ctx context.Context, _, _ string) []string {
			<-ctx.Done()
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := New()
			now := fakeTime(m)
			var failing atomic.Bool
			m.SetSource("test", func(ctx context.Context, p, mb string) []string {
				if failing.Load() {
					return fail(ctx, p, mb)
				}
				return []string{value}
			})
			text(t, m, "")
			failing.Store(true)
			now.Advance(10 * time.Second)
			if text(t, m, value) != mask {
				t.Error("the value was not replaced")
			}
		})
	}
}

func TestF14_emptyAnswerForgetsTheValues(t *testing.T) {
	m := New()
	now := fakeTime(m)
	values := []string{"a-value-that-goes"}
	m.SetSource("test", func(context.Context, string, string) []string { return values })
	text(t, m, "")
	values = []string{}
	now.Advance(10 * time.Second)
	if text(t, m, "a-value-that-goes") != "a-value-that-goes" {
		t.Error("a removed value is still replaced")
	}
}

func TestF14_sourceThatNeverAnsweredDropsTheEvent(t *testing.T) {
	for name, fail := range map[string]sourceFunc{
		"a panic": func(context.Context, string, string) []string { panic("no") },
		"too slow": func(ctx context.Context, _, _ string) []string {
			<-ctx.Done()
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := maskerOf("some-secret-value")
			m.SetSource("broken", fail)
			if string(masked(m, json.RawMessage(`"some-secret-value"`))) != "null" {
				t.Error("the event was let through")
			}
		})
	}
}

func TestF14_hangingSourceIsNotWaitedForOrAskedAgain(t *testing.T) {
	m := New()
	now := fakeTime(m)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var calls atomic.Int32
	m.SetSource("test", func(context.Context, string, string) []string {
		if calls.Add(1) == 1 {
			return []string{"from-before-the-hang"}
		}
		<-release
		return nil
	})
	text(t, m, "")
	for range 3 {
		now.Advance(10 * time.Second)
		start := time.Now()
		if text(t, m, "from-before-the-hang") != mask {
			t.Error("the value was not replaced")
		}
		if time.Since(start) > 5*time.Second {
			t.Error("Mask waited for a source that hangs")
		}
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("%d calls, want 2", n)
	}
}

func TestF14_cancelledCallerDoesNotFailTheSource(t *testing.T) {
	m := New()
	m.SetSource("test", func(ctx context.Context, _, _ string) []string {
		if ctx.Err() != nil {
			return nil
		}
		return []string{"some-secret-value"}
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if string(m.Mask(ctx, "p", "m", json.RawMessage(`"some-secret-value"`))) != `"`+mask+`"` {
		t.Error("the value was not replaced")
	}
}

func TestF14_setSourceReplacesTheSourceOfThatName(t *testing.T) {
	m := maskerOf("the-old-value")
	text(t, m, "")
	m.SetSource("test", fixed("the-new-value"))
	if got := text(t, m, "the-old-value the-new-value"); got != "the-old-value "+mask {
		t.Error("want only the new source")
	}
}

func TestF14_maskIsSafeForConcurrentUse(t *testing.T) {
	m := maskerOf("some-secret-value")
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			if string(masked(m, json.RawMessage(`"some-secret-value"`))) != `"`+mask+`"` {
				t.Error("the value was not replaced")
			}
		})
	}
	wg.Wait()
}

func TestF14_maskerPrintsNoValue(t *testing.T) {
	secrets := testkit.NewSecrets()
	m := maskerOf(secrets.New(t, "token"))
	text(t, m, "")
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		secrets.AssertAbsent(t, "printed masker", []byte(fmt.Sprintf(verb, m)))
	}
}
