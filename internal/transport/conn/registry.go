package conn

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"

	"github.com/shipafk/shipafk/internal/rpc"
)

var errDeviceClosed = errors.New("conn: device connections closed")

// Registry holds the live connections of the daemon and fans events out to them by
// audience. It implements rpc.Notifier. A connection counts as its device's by the
// principal it runs as now, so one switched by Promote belongs to its new device id;
// a device may hold several connections.
type Registry struct {
	log *slog.Logger

	mu        sync.Mutex
	conns     map[*served]struct{}
	handlers  map[string]ChannelHandler // by channel kind, set by HandleChannel
	onConnect []func(deviceID string)   // set by OnConnect
	blocked   bool                      // set by Block: no connection is registered
	refused   int                       // connections turned away since the last Block
}

// Block turns every new connection away until Unblock and sets the refused count to 0.
// Registered connections stay.
func (r *Registry) Block() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blocked, r.refused = true, 0
}

// Unblock accepts new connections again.
func (r *Registry) Unblock() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blocked = false
}

// Refused reports how many connections were turned away since the last Block.
func (r *Registry) Refused() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.refused
}

// OnConnect adds fn, which runs each time a connection of a paired device is registered or
// a pairing connection is promoted, never for a pairing connection or a revoked device. fn
// runs outside the registry's lock, on the connection's goroutine, so it must not block.
func (r *Registry) OnConnect(fn func(deviceID string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onConnect = append(r.onConnect, fn)
}

// connected runs the OnConnect functions for deviceID.
func (r *Registry) connected(deviceID string) {
	r.mu.Lock()
	fns := slices.Clone(r.onConnect)
	r.mu.Unlock()
	for _, fn := range fns {
		fn(deviceID)
	}
}

// NewRegistry returns an empty registry. A nil logger means slog.Default().
func NewRegistry(log *slog.Logger) *Registry {
	if log == nil {
		log = slog.Default()
	}
	return &Registry{log: log, conns: map[*served]struct{}{}}
}

// Serve runs Serve with the connection registered for its whole life: under its device
// id, or under the new one once Promote switched it; unregistered on every close path
// before it returns. A rejected handshake is never registered.
func (r *Registry) Serve(ctx context.Context, sock *Socket, link Link, cfg ServeConfig) error {
	return serve(ctx, sock, link, cfg, r)
}

// CloseDevice closes every registered connection of deviceID at once. They are
// unregistered before it returns, so none of them receives another event. A connection
// of a revoked device that registers afterwards is closed at registration (serve, Promote).
func (r *Registry) CloseDevice(deviceID string) {
	for _, s := range r.take(deviceID) {
		r.closeDevice(s)
	}
}

// take unregisters and returns every registered connection of deviceID.
func (r *Registry) take(deviceID string) []*served {
	if deviceID == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var gone []*served
	for s := range r.conns {
		if c, ok := s.current().(rpc.Caller); ok && c.DeviceID() == deviceID {
			delete(r.conns, s)
			gone = append(gone, s)
		}
	}
	return gone
}

// closeDevice closes s, which belongs to a closed or revoked device.
func (r *Registry) closeDevice(s *served) {
	r.log.Info("conn: closing connection", "phase", "registry", "reason", errDeviceClosed.Error())
	s.end(errDeviceClosed)
}

// closeIfRevoked unregisters and closes s when p, its principal now, is a revoked device.
// The caller has made s visible to take under p first (registered it, or promoted it):
// a revoke stores revoked_at before it closes the device's connections, so either that
// close finds s or this read sees the revocation; no window lets s stay open.
func (r *Registry) closeIfRevoked(s *served, p rpc.Principal) bool {
	if !p.Revoked() {
		return false
	}
	r.remove(s)
	r.closeDevice(s)
	return true
}

// Len reports the number of registered connections.
func (r *Registry) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.conns)
}

// OnlineDevices reports how many distinct paired devices have at least one registered
// connection: a device's second connection and pairing connections (no device yet) do
// not count.
func (r *Registry) OnlineDevices() int { return len(r.Online()) }

// Online is the set of ids that OnlineDevices counts.
func (r *Registry) Online() map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := map[string]bool{}
	for s := range r.conns {
		if c, ok := s.current().(rpc.Caller); ok && !c.Pairing() && c.DeviceID() != "" {
			seen[c.DeviceID()] = true
		}
	}
	return seen
}

// add registers s; false while connections are blocked.
func (r *Registry) add(s *served) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.blocked {
		r.refused++
		return false
	}
	r.conns[s] = struct{}{}
	return true
}

func (r *Registry) remove(s *served) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.conns, s)
}

func (r *Registry) snapshot() []*served {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*served, 0, len(r.conns))
	for s := range r.conns {
		out = append(out, s)
	}
	return out
}

// PrincipalOf returns who the connection whose handler context is ctx runs as now; false
// outside a handler context of a served connection.
func PrincipalOf(ctx context.Context) (rpc.Principal, bool) {
	s, ok := servedFrom(ctx)
	if !ok {
		return nil, false
	}
	return s.current(), true
}

// LinkOf reports how the connection whose handler context is ctx reached the daemon;
// false outside a handler context of a served connection.
func LinkOf(ctx context.Context) (Link, bool) {
	s, ok := servedFrom(ctx)
	if !ok {
		return 0, false
	}
	return s.sc.Link(), true
}
