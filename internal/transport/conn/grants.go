package conn

import (
	"context"
	"errors"
	"sync"
)

type grantKey struct{ kind, ref string }

// Grants are the channel grants of one connection: each Add admits exactly one peer
// OPEN of that kind and ref (EVENT-AUDIENCE: only a ref announced on this connection,
// single use). It implements mux.Grants and is safe for concurrent use.
type Grants struct {
	mu sync.Mutex
	n  map[grantKey]int
}

// NewGrants returns an empty grant table.
func NewGrants() *Grants { return &Grants{n: map[grantKey]int{}} }

// Add grants one OPEN of kind for ref.
func (g *Grants) Add(kind, ref string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.n[grantKey{kind, ref}]++
}

// Allow consumes the grant of kind for ref; false when there is none.
func (g *Grants) Allow(kind, ref string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	k := grantKey{kind, ref}
	if g.n[k] == 0 {
		return false
	}
	if g.n[k]--; g.n[k] == 0 {
		delete(g.n, k)
	}
	return true
}

var errNoConnection = errors.New("conn: not a handler context of a served connection")

// connKey carries the served connection in each handler context.
type connKey struct{}

func servedFrom(ctx context.Context) (*served, bool) {
	s, ok := ctx.Value(connKey{}).(*served)
	return s, ok
}

// Grant announces kind and ref on the connection whose handler context is ctx; an
// error when ctx is not a handler context of a served connection.
func Grant(ctx context.Context, kind, ref string) error {
	s, ok := servedFrom(ctx)
	if !ok {
		return errNoConnection
	}
	s.grants.Add(kind, ref)
	return nil
}
