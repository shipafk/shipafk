// Package redact replaces known secret values in session events before they are stored or
// sent. It knows no source of secrets itself: the services that hold them register one.
//
// Only exact values are found, in one event at a time: a value that is split over two
// events, or changed in any way other than the ones listed at addForms, is not. Nothing here
// logs or returns an error, so no value can leave through either.
package redact

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/clock"
)

const (
	mask     = "••••"
	// minRunes is the length of the shortest value that is replaced.
	minRunes = 8
	// askEvery is how long the answer of a source is used before it is asked again.
	askEvery = 10 * time.Second
	// askLimit is how long Mask waits for a source.
	askLimit = 200 * time.Millisecond
)

// harmless are words that are long enough to be replaced but say nothing.
var harmless = map[string]bool{
	"true": true, "false": true, "localhost": true,
	"production": true, "development": true, "staging": true,
}

type sourceFunc func(ctx context.Context, projectID, memberID string) []string

// scope is whose values are meant.
type scope struct{ projectID, memberID string }

// held is what is known for one scope.
type held struct {
	answers  map[string]*answer // by source name
	// replacer replaces the values of all answers; it is nil when there are none. It stands
	// until built is false again.
	replacer *strings.Replacer
	built    bool
}

// answer is what one source last said for one scope.
type answer struct {
	asked    time.Time
	answered bool // the source has returned in time at least once
	values   []string
	pending  *question // the call that has not returned yet, or nil
}

type question struct {
	done    chan struct{}   // closed when the source has returned and its values are kept
	expired <-chan struct{} // closed when the time limit has passed
}

// Masker replaces the values its sources name. It is safe for concurrent use.
type Masker struct {
	mu      sync.Mutex
	clock   clock.Clock
	sources map[string]sourceFunc
	scopes  map[scope]*held
}

// New returns a Masker.
func New() *Masker {
	return &Masker{clock: clock.Real{}, sources: map[string]sourceFunc{}, scopes: map[scope]*held{}}
}

// String and GoString keep the values out of any print of a Masker.
func (m *Masker) String() string   { return "redact.Masker{values hidden}" }
func (m *Masker) GoString() string { return m.String() }

// SetSource sets the function that returns the secret values of the source name for one
// project and member, in place of an earlier one of that name. A nil fn removes the source.
//
// fn must end when its context does. It returns nil when it cannot tell, which keeps the
// values it returned before, and an empty slice when there are no values any more.
func (m *Masker) SetSource(name string, fn func(ctx context.Context, projectID, memberID string) []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if fn == nil {
		delete(m.sources, name)
	} else {
		m.sources[name] = fn
	}
	for _, h := range m.scopes {
		delete(h.answers, name)
		h.built = false
	}
}

// Mask returns raw with the known values of the project and member replaced in every string
// that is not an object key. It returns JSON null when raw is not valid JSON, and when a
// source has not yet answered once for the project and member: what cannot be masked is
// dropped.
func (m *Masker) Mask(ctx context.Context, projectID, memberID string, raw json.RawMessage) json.RawMessage {
	null := json.RawMessage("null")
	if !json.Valid(raw) {
		return null
	}
	replacer, ok := m.replacer(ctx, scope{projectID, memberID})
	if !ok {
		return null
	}
	if replacer == nil {
		return raw
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber() // numbers keep their text
	var value any
	if decoder.Decode(&value) != nil {
		return null
	}
	// Always encoded again, also when nothing matched: of two equal keys only one was
	// looked at.
	out, err := json.Marshal(replace(value, replacer))
	if err != nil {
		return null
	}
	return out
}

func replace(value any, r *strings.Replacer) any {
	switch v := value.(type) {
	case string:
		return r.Replace(v)
	case []any:
		for i, e := range v {
			v[i] = replace(e, r)
		}
	case map[string]any:
		for k, e := range v {
			v[k] = replace(e, r)
		}
	}
	return value
}

// replacer asks the sources that are due, waits for them, and returns the replacer of the
// scope. It is false when a source has never answered.
func (m *Masker) replacer(ctx context.Context, sc scope) (*strings.Replacer, bool) {
	for _, q := range m.ask(ctx, sc) {
		select {
		case <-q.done:
		case <-q.expired:
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.scopes[sc]
	for name := range m.sources {
		if a := h.answers[name]; a == nil || !a.answered {
			return nil, false
		}
	}
	if !h.built {
		h.replacer, h.built = build(h.answers), true
	}
	return h.replacer, true
}

// ask starts a call of every source that is due for the scope, and returns the calls that
// have not returned, the earlier ones included. A source has at most one call per scope at a
// time, so one that ignores its context holds one goroutine and no more.
func (m *Masker) ask(ctx context.Context, sc scope) []*question {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.scopes[sc]
	if h == nil {
		h = &held{answers: map[string]*answer{}}
		m.scopes[sc] = h
	}
	now := m.clock.Now()
	var waiting []*question
	for name, fn := range m.sources {
		a := h.answers[name]
		if a == nil {
			a = &answer{}
			h.answers[name] = a
		}
		if a.pending == nil && (a.asked.IsZero() || now.Sub(a.asked) >= askEvery) {
			// Not cancelled with the caller: the answer is kept for later events too.
			limited, cancel := context.WithTimeout(context.WithoutCancel(ctx), askLimit)
			a.asked, a.pending = now, &question{done: make(chan struct{}), expired: limited.Done()}
			go m.receive(limited, cancel, sc, fn, h, a, a.pending)
		}
		if a.pending != nil {
			waiting = append(waiting, a.pending)
		}
	}
	return waiting
}

// receive calls one source and keeps what it returns.
func (m *Masker) receive(ctx context.Context, cancel context.CancelFunc, sc scope, fn sourceFunc, h *held, a *answer, q *question) {
	defer cancel()
	values, returned := call(ctx, sc, fn)
	late := ctx.Err() != nil

	m.mu.Lock()
	defer m.mu.Unlock()
	defer close(q.done)
	a.pending = nil
	// A late answer with values is used; a late empty one is a failure.
	if !returned || late && len(values) == 0 {
		return
	}
	a.answered = true
	if values == nil {
		return
	}
	values = slices.Sorted(slices.Values(values))
	if !slices.Equal(a.values, values) {
		a.values, h.built = values, false
	}
}

// call runs fn. A panic counts as no answer and is not printed: it may quote a value.
func call(ctx context.Context, sc scope, fn sourceFunc) (values []string, returned bool) {
	defer func() {
		if recover() != nil {
			values, returned = nil, false
		}
	}()
	return fn(ctx, sc.projectID, sc.memberID), true
}

// build makes the replacer of all values, or nil when there is nothing to replace. At one
// place in a text the longest form wins.
func build(answers map[string]*answer) *strings.Replacer {
	forms := map[string]bool{}
	for _, a := range answers {
		for _, v := range a.values {
			addForms(forms, v)
		}
	}
	if len(forms) == 0 {
		return nil
	}
	longestFirst := slices.SortedFunc(maps.Keys(forms), func(a, b string) int {
		return cmp.Or(cmp.Compare(len(b), len(a)), strings.Compare(a, b))
	})
	pairs := make([]string, 0, 2*len(longestFirst))
	for _, f := range longestFirst {
		pairs = append(pairs, f, mask)
	}
	return strings.NewReplacer(pairs...)
}

// addForms adds the ways value may appear in a string: as it is, without its trailing line
// break, each of its lines, and each of these as it is written inside a JSON string.
func addForms(forms map[string]bool, value string) {
	parts := []string{value, strings.TrimRight(value, "\r\n")}
	if strings.Contains(value, "\n") {
		for line := range strings.SplitSeq(value, "\n") {
			parts = append(parts, strings.TrimSuffix(line, "\r"))
		}
	}
	for _, p := range parts {
		bare := strings.TrimRight(p, "\r\n")
		if utf8.RuneCountInString(bare) < minRunes || harmless[bare] {
			continue
		}
		forms[p] = true
		// Writers differ in whether they escape <, > and &.
		for _, escapeHTML := range []bool{true, false} {
			if e, ok := escaped(p, escapeHTML); ok {
				forms[e] = true
			}
		}
	}
}

// escaped is s as it stands between the quotes of a JSON string.
func escaped(s string, escapeHTML bool) (string, bool) {
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(escapeHTML)
	if encoder.Encode(s) != nil {
		return "", false
	}
	quoted := strings.TrimSuffix(b.String(), "\n")
	return quoted[1 : len(quoted)-1], true
}
