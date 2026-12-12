// Package id makes the identifiers of the data model (SPEC 5): ULID strings and the
// prefixed forms c_, b_ and pr_ used on the wire.
//
// A ULID is 26 characters of Crockford base32: a 48-bit Unix millisecond time followed
// by 80 random bits, so ids sort by creation time. It is implemented here because no
// ULID library is allowed (SPEC 3.3).
package id

import (
	"crypto/rand"
	"io"
	"strings"
	"sync"
	"time"
)

// Prefix is the leading tag of a typed id on the wire.
type Prefix string

const (
	PrefixConn    Prefix = "c_"  // a waiting relay client (SPEC 6.5)
	PrefixBlob    Prefix = "b_"  // a blob channel id (SPEC 6.2)
	PrefixPushReg Prefix = "pr_" // a push registration (SPEC 6.5)
)

const (
	alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ" // Crockford base32: no I, L, O, U
	ulidLen  = 26
	rawLen   = 16 // 6 bytes of time, 10 bytes of randomness
)

// Generator makes ULIDs that increase strictly, even for ids made in the same
// millisecond or after the clock steps backwards. It is safe for concurrent use.
type Generator struct {
	now  func() time.Time
	rand io.Reader // crypto/rand; tests in this package replace it

	mu   sync.Mutex
	last [rawLen]byte // the previous id, raw
	have bool
}

// NewGenerator returns a Generator that reads the time from now, for example
// clock.Clock.Now, and randomness from crypto/rand.
func NewGenerator(now func() time.Time) *Generator {
	return &Generator{now: now, rand: rand.Reader}
}

// ULID returns the next id. Within one millisecond (or when the clock has gone back) it
// adds one to the previous random part; if that part is full it carries into the time,
// so the order never breaks.
func (g *Generator) ULID() string {
	g.mu.Lock()
	defer g.mu.Unlock()

	ms := uint64(max(g.now().UnixMilli(), 0)) // a ULID cannot hold a time before 1970
	var next [rawLen]byte
	if g.have && ms <= g.lastMillis() {
		next = g.last
		for i := rawLen - 1; i >= 0; i-- { // add one, carrying through the time bytes
			next[i]++
			if next[i] != 0 {
				break
			}
		}
	} else {
		for i := 0; i < 6; i++ {
			next[i] = byte(ms >> (8 * (5 - i)))
		}
		if _, err := io.ReadFull(g.rand, next[6:]); err != nil {
			// crypto/rand does not fail on supported platforms; a broken entropy
			// source must stop the program rather than yield guessable ids.
			panic("id: no randomness: " + err.Error())
		}
	}
	g.last, g.have = next, true
	return encode(next)
}

func (g *Generator) lastMillis() uint64 {
	var ms uint64
	for _, b := range g.last[:6] {
		ms = ms<<8 | uint64(b)
	}
	return ms
}

// Prefixed returns p followed by a new ULID, for example c_01J...
func (g *Generator) Prefixed(p Prefix) string { return string(p) + g.ULID() }

// Valid reports whether s is a well-formed ULID: 26 uppercase Crockford characters whose
// first is at most 7 (a ULID holds 128 bits, not 130).
func Valid(s string) bool {
	if len(s) != ulidLen || s[0] > '7' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(alphabet, s[i]) < 0 {
			return false
		}
	}
	return true
}

// ValidPrefixed reports whether s is p followed by a well-formed ULID.
func ValidPrefixed(p Prefix, s string) bool {
	rest, ok := strings.CutPrefix(s, string(p))
	return ok && Valid(rest)
}

// encode writes the 128 bits as 26 five-bit groups, the first group holding only 3 bits.
func encode(b [rawLen]byte) string {
	var out [ulidLen]byte
	for i := range out {
		var v byte
		for j := 0; j < 5; j++ {
			pos := 5*i + j - 2 // bit index from the most significant end; negative = padding
			v <<= 1
			if pos >= 0 {
				v |= b[pos/8] >> (7 - pos%8) & 1
			}
		}
		out[i] = alphabet[v]
	}
	return string(out[:])
}
