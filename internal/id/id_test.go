package id

import (
	"bytes"
	"errors"
	"math/big"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"
)

// refEncode is an independent encoder: big-integer division by 32.
func refEncode(b [rawLen]byte) string {
	n := new(big.Int).SetBytes(b[:])
	out := make([]byte, ulidLen)
	r, mod := new(big.Int), big.NewInt(32)
	for i := ulidLen - 1; i >= 0; i-- {
		n.DivMod(n, mod, r)
		out[i] = alphabet[r.Int64()]
	}
	return string(out)
}

func raw(ms uint64, entropy ...byte) [rawLen]byte {
	var b [rawLen]byte
	for i := 0; i < 6; i++ {
		b[i] = byte(ms >> (8 * (5 - i)))
	}
	copy(b[6:], entropy)
	return b
}

func TestULID_EncodeKnownVectors(t *testing.T) {
	ones := bytes.Repeat([]byte{0xff}, 10)
	for _, c := range []struct {
		name string
		in   [rawLen]byte
		want string
	}{
		{"zero", raw(0), "00000000000000000000000000"},
		{"one millisecond", raw(1), "00000000010000000000000000"},
		{"time 1e9 ms", raw(1000000000), "0000XSNJG00000000000000000"},
		{"time 1e9 ms, entropy one", raw(1000000000, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1), "0000XSNJG00000000000000001"},
		{"entropy full", raw(0, ones...), "0000000000ZZZZZZZZZZZZZZZZ"},
		{"max", raw(1<<48-1, ones...), "7ZZZZZZZZZZZZZZZZZZZZZZZZZ"},
	} {
		if got := encode(c.in); got != c.want {
			t.Errorf("%s: encode = %s, want %s", c.name, got, c.want)
		}
	}
}

func TestULID_EncodeMatchesBigIntReference(t *testing.T) {
	x := uint32(1) // a fixed linear congruential sequence: the inputs are arbitrary but reproducible
	for i := 0; i < 500; i++ {
		var b [rawLen]byte
		for j := range b {
			x = x*1664525 + 1013904223
			b[j] = byte(x >> 24)
		}
		if got, want := encode(b), refEncode(b); got != want {
			t.Fatalf("encode(%x) = %s, reference %s", b, got, want)
		}
	}
}

func fixedClock(ms int64) func() time.Time { return func() time.Time { return time.UnixMilli(ms) } }

func TestULID_LayoutIsTimeThenRandomness(t *testing.T) {
	g := NewGenerator(fixedClock(1000000000))
	g.rand = bytes.NewReader([]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 9})
	if got, want := g.ULID(), "0000XSNJG0"+strings.Repeat("0", 15)+"9"; got != want {
		t.Fatalf("ULID = %s, want %s", got, want)
	}
}

func TestULID_FormatAndTimePrefix(t *testing.T) {
	g := NewGenerator(fixedClock(1469918176385))
	u := g.ULID()
	if !Valid(u) {
		t.Fatalf("%q is not a valid ULID", u)
	}
	if u[:10] != "01ARYZ6S41" {
		t.Fatalf("time part = %s, want 01ARYZ6S41", u[:10])
	}
}

func TestULID_StrictlyIncreasingWithinOneMillisecond(t *testing.T) {
	g := NewGenerator(fixedClock(5000))
	prev := g.ULID()
	for i := 0; i < 5000; i++ {
		next := g.ULID()
		if next <= prev {
			t.Fatalf("id %d: %s does not sort after %s", i, next, prev)
		}
		prev = next
	}
}

func TestULID_IncreasingAcrossMillisecondsAndClockStepBack(t *testing.T) {
	now := int64(10_000)
	g := NewGenerator(func() time.Time { return time.UnixMilli(now) })
	a := g.ULID()
	now = 10_001
	b := g.ULID()
	now = 9_000 // the clock steps back
	c := g.ULID()
	if !(a < b && b < c) {
		t.Fatalf("order broken: %s %s %s", a, b, c)
	}
	if b[:10] != c[:10] {
		t.Fatalf("a backwards clock must keep the last time: %s vs %s", b[:10], c[:10])
	}
	now = 20_000
	if d := g.ULID(); d <= c {
		t.Fatalf("%s does not sort after %s", d, c)
	}
}

func TestULID_FullRandomPartCarriesIntoTime(t *testing.T) {
	g := NewGenerator(fixedClock(7))
	g.last, g.have = raw(7, bytes.Repeat([]byte{0xff}, 10)...), true
	prev := encode(g.last)
	next := g.ULID()
	if next <= prev {
		t.Fatalf("%s does not sort after %s", next, prev)
	}
	if want := encode(raw(8)); next != want {
		t.Fatalf("after a full random part got %s, want %s", next, want)
	}
}

func TestULID_NegativeTimeClampsToEpoch(t *testing.T) {
	g := NewGenerator(fixedClock(-5))
	if u := g.ULID(); !Valid(u) || u[:10] != "0000000000" {
		t.Fatalf("pre-1970 time gave %s", u)
	}
}

func TestULID_UniqueAndOrderedUnderConcurrency(t *testing.T) {
	g := NewGenerator(time.Now)
	const workers, each = 8, 1000
	ids := make([][]string, workers)
	var wg sync.WaitGroup
	for w := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < each; i++ {
				ids[w] = append(ids[w], g.ULID())
			}
		}()
	}
	wg.Wait()
	var all []string
	for _, s := range ids {
		if !sort.StringsAreSorted(s) {
			t.Fatal("ids from one goroutine are not increasing")
		}
		all = append(all, s...)
	}
	sort.Strings(all)
	for i := 1; i < len(all); i++ {
		if all[i] == all[i-1] {
			t.Fatalf("duplicate id %s", all[i])
		}
	}
	if len(all) != workers*each {
		t.Fatalf("got %d ids, want %d", len(all), workers*each)
	}
}

func TestULID_SeparateGeneratorsDoNotCollide(t *testing.T) {
	a, b := NewGenerator(fixedClock(42)), NewGenerator(fixedClock(42))
	if a.ULID() == b.ULID() {
		t.Fatal("two generators made the same id in one millisecond; the random part is not random")
	}
}

func TestULID_BrokenEntropyPanics(t *testing.T) {
	g := NewGenerator(fixedClock(1))
	g.rand = iotest.ErrReader(errors.New("no entropy"))
	defer func() {
		if recover() == nil {
			t.Fatal("a failing entropy source did not panic")
		}
	}()
	g.ULID()
}

func TestPrefixed(t *testing.T) {
	g := NewGenerator(time.Now)
	for _, p := range []Prefix{PrefixConn, PrefixBlob, PrefixPushReg} {
		s := g.Prefixed(p)
		if !strings.HasPrefix(s, string(p)) || len(s) != len(p)+ulidLen {
			t.Fatalf("Prefixed(%q) = %q", p, s)
		}
		if !ValidPrefixed(p, s) {
			t.Fatalf("ValidPrefixed(%q, %q) = false", p, s)
		}
	}
	if string(PrefixConn) != "c_" || string(PrefixBlob) != "b_" || string(PrefixPushReg) != "pr_" {
		t.Fatal("prefix constants changed")
	}
	if ValidPrefixed(PrefixBlob, g.Prefixed(PrefixConn)) {
		t.Fatal("a c_ id passed as b_")
	}
	if ValidPrefixed(PrefixConn, "c_") || ValidPrefixed(PrefixConn, g.ULID()) {
		t.Fatal("missing or empty body accepted")
	}
}

func TestValid(t *testing.T) {
	ok := "01ARYZ6S410000000000000000"
	if !Valid(ok) {
		t.Fatalf("%s rejected", ok)
	}
	for name, s := range map[string]string{
		"empty":         "",
		"short":         ok[:25],
		"long":          ok + "0",
		"lower case":    strings.ToLower(ok),
		"letter I":      "I" + ok[1:],
		"letter L":      ok[:5] + "L" + ok[6:],
		"letter O":      ok[:5] + "O" + ok[6:],
		"letter U":      ok[:5] + "U" + ok[6:],
		"first over 7":  "8" + ok[1:],
		"punctuation":   ok[:5] + "-" + ok[6:],
		"multibyte":     ok[:24] + "é",
		"prefixed form": "c_" + ok[2:],
	} {
		if Valid(s) {
			t.Errorf("%s: %q accepted", name, s)
		}
	}
}
