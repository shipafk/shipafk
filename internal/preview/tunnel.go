package preview

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/transport/conn"
)

const (
	tunnelKind   = "tunnel"         // the channel kind of schema/channels.json
	tunnelPrefix = "t_"             // common.json tunnel_id
	tunnelTTL    = 30 * time.Second // how long an id can be opened

	tunnelConnect = 3 * time.Second  // for both loopback addresses together
	tunnelIdle    = 10 * time.Minute // without a byte
	tunnelDrain   = 10 * time.Second // to hand over the last bytes of an ended channel

	// tunnelChunk is what one direction holds: one buffer, and towards the peer at most
	// the channel's send queue on top of it. Both together stay under 64 KiB.
	tunnelChunk = 32 << 10

	tunnelsPerDevice = 64
	tunnelsPerServer = 256
)

var (
	errTunnelLimit = &rpc.Error{Code: -32000, DataCode: "resource_exhausted", Message: "Too many previews are open. Close one and try again."}
	errNoDevice    = errors.New("preview: not the context of a device's connection")
)

// Channel is the server end of a tunnel channel; *conn.ServerChannel is one.
type Channel interface {
	io.ReadWriteCloser
	Ref() string // the tunnel id Dial returned
	Reset() error
}

// tunnelTable holds the tunnel ids not yet opened and the tunnels that are open.
type tunnelTable struct {
	mu      sync.Mutex
	entries map[string]*tunnel // by tunnel id
	closed  bool
	wg      sync.WaitGroup // one per running Tunnel

	// list replaces Service.Ports in tests; nil outside them.
	list func(ctx context.Context, projectID string) ([]Port, error)
}

// tunnel is one id of the table: first waiting to be opened, then open.
type tunnel struct {
	// Guarded by tunnelTable.mu. ch and cancel are set when open turns true.
	device  string
	port    int
	expires time.Time // of an id not yet opened
	open    bool
	ch      Channel
	cancel  context.CancelFunc // stops a connect in progress

	mu      sync.Mutex
	sock    net.Conn
	aborted bool
}

// abort ends the tunnel at once, both directions. It is safe to call more than once.
func (t *tunnel) abort() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.aborted {
		return
	}
	t.aborted = true
	t.cancel()
	if t.sock != nil {
		_ = t.sock.Close()
	}
	_ = t.ch.Reset() // fails when the channel has already ended
}

// attach hands the connected socket to the tunnel; false, with the socket closed, when
// the tunnel was aborted meanwhile.
func (t *tunnel) attach(sock net.Conn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.aborted {
		_ = sock.Close()
		return false
	}
	t.sock = sock
	return true
}

// add stores a new id for device, within the limits. Ids that expired unopened are
// dropped first; the others count like open tunnels.
func (tt *tunnelTable) add(ref, device string, port int, now time.Time) error {
	tt.mu.Lock()
	defer tt.mu.Unlock()
	if tt.closed {
		return errUnavailable
	}
	own := 0
	for r, t := range tt.entries {
		switch {
		case !t.open && !now.Before(t.expires):
			delete(tt.entries, r)
		case t.device == device:
			own++
		}
	}
	if own >= tunnelsPerDevice || len(tt.entries) >= tunnelsPerServer {
		return errTunnelLimit
	}
	if tt.entries == nil {
		tt.entries = map[string]*tunnel{}
	}
	tt.entries[ref] = &tunnel{device: device, port: port, expires: now.Add(tunnelTTL)}
	return nil
}

// take opens the id ref, once; nil when it is unknown, used or expired. The caller of a
// non-nil result calls done.
func (tt *tunnelTable) take(ref string, now time.Time, ch Channel, cancel context.CancelFunc) *tunnel {
	tt.mu.Lock()
	defer tt.mu.Unlock()
	t := tt.entries[ref]
	if tt.closed || t == nil || t.open {
		return nil
	}
	if !now.Before(t.expires) {
		delete(tt.entries, ref)
		return nil
	}
	t.open, t.ch, t.cancel = true, ch, cancel
	tt.wg.Add(1)
	return t
}

func (tt *tunnelTable) drop(ref string) {
	tt.mu.Lock()
	defer tt.mu.Unlock()
	delete(tt.entries, ref)
}

func (tt *tunnelTable) done(ref string) {
	tt.drop(ref)
	tt.wg.Done()
}

// close refuses new tunnels, ends the open ones and waits for them.
func (tt *tunnelTable) close() {
	tt.mu.Lock()
	tt.closed = true
	var open []*tunnel
	for _, t := range tt.entries {
		if t.open {
			open = append(open, t)
		}
	}
	tt.entries = nil
	tt.mu.Unlock()
	for _, t := range open {
		t.abort()
	}
	tt.wg.Wait()
}

// Dial returns a one-time id of a tunnel to a port of the project. ctx is the context of
// the caller's request: the id counts for its device and opens only on its connection.
func (s *Service) Dial(ctx context.Context, projectID string, port int) (string, error) {
	p, _ := conn.PrincipalOf(ctx)
	caller, ok := p.(rpc.Caller)
	if !ok || caller.DeviceID() == "" {
		return "", errNoDevice
	}
	list := s.tunnels.list
	if list == nil {
		list = s.Ports
	}
	ports, err := list(ctx, projectID)
	if err != nil {
		return "", err
	}
	listed := false
	for _, q := range ports {
		listed = listed || q.Port == port
	}
	if !listed {
		return "", &rpc.Error{Code: -32000, DataCode: "not_found", Message: fmt.Sprintf("Nothing is listening on %d.", port)}
	}
	ref := tunnelPrefix + s.cfg.IDs.ULID()
	if err := s.tunnels.add(ref, caller.DeviceID(), port, s.cfg.Clock.Now()); err != nil {
		return "", err
	}
	if s.cfg.Grant == nil {
		s.tunnels.drop(ref)
		return "", errUnavailable
	}
	if err := s.cfg.Grant(ctx, tunnelKind, ref); err != nil {
		s.tunnels.drop(ref)
		return "", err
	}
	return ref, nil
}

// Tunnel serves one tunnel channel until both directions have ended. ctx is the channel's
// context. An unknown, used or expired id and a port that does not answer reset the channel.
func (s *Service) Tunnel(ctx context.Context, ch Channel) {
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ref := ch.Ref()
	t := s.tunnels.take(ref, s.cfg.Clock.Now(), ch, cancel)
	if t == nil {
		_ = ch.Reset()
		return
	}
	defer s.tunnels.done(ref)

	// A reset or a lost connection ends the tunnel at once. A channel that both sides
	// closed may still hold bytes for the port, which get a short time to be written.
	finished, watched := make(chan struct{}), make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(watched)
		if errors.Is(context.Cause(ctx), conn.ErrChannelEnded) {
			drain := s.cfg.Clock.NewTimer(tunnelDrain)
			defer drain.Stop()
			select {
			case <-finished:
				return
			case <-drain.C():
			}
		}
		t.abort()
	})
	defer func() {
		close(finished)
		if !stop() {
			<-watched
		}
	}()

	sock := s.connect(dctx, t.port)
	if sock == nil {
		t.abort()
		return
	}
	if !t.attach(sock) {
		return
	}
	defer func() { _ = sock.Close() }()

	idle := s.cfg.Clock.AfterFunc(tunnelIdle, t.abort)
	defer idle.Stop()
	var wg sync.WaitGroup
	wg.Go(func() { toPeer(t, sock, ch, idle) })
	toPort(t, sock, ch, idle)
	wg.Wait()
}

// connect dials the port on the loopback addresses and nowhere else; nil when neither
// answers in time.
func (s *Service) connect(ctx context.Context, port int) net.Conn {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	limit := s.cfg.Clock.AfterFunc(tunnelConnect, cancel)
	defer limit.Stop()
	var d net.Dialer
	for _, host := range [...]string{"127.0.0.1", "::1"} {
		if c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port))); err == nil {
			return c
		}
	}
	return nil
}

// toPort copies the peer's bytes to the port and passes its CLOSE on as a half-close.
func toPort(t *tunnel, sock net.Conn, ch Channel, idle clock.Timer) {
	buf := make([]byte, tunnelChunk)
	broken := false // the port takes no more: the rest is discarded, the answer still flows
	for {
		n, err := ch.Read(buf)
		if n > 0 && !broken {
			idle.Reset(tunnelIdle)
			if _, werr := sock.Write(buf[:n]); werr != nil {
				broken = true
			}
		}
		switch {
		case errors.Is(err, io.EOF):
			if hc, ok := sock.(interface{ CloseWrite() error }); ok && !broken {
				_ = hc.CloseWrite() // fails when the port has already closed
			}
			return
		case err != nil:
			t.abort()
			return
		}
	}
}

// toPeer copies the port's bytes to the peer and passes its end on as a CLOSE.
func toPeer(t *tunnel, sock net.Conn, ch Channel, idle clock.Timer) {
	buf := make([]byte, tunnelChunk)
	for {
		n, err := sock.Read(buf)
		if n > 0 {
			idle.Reset(tunnelIdle)
			if _, werr := ch.Write(buf[:n]); werr != nil {
				t.abort()
				return
			}
		}
		switch {
		case errors.Is(err, io.EOF):
			_ = ch.Close() // fails when the channel has already ended
			return
		case err != nil:
			t.abort()
			return
		}
	}
}
