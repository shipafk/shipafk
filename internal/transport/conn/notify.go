package conn

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/transport/frame"
)

// notification is one JSON-RPC 2.0 notification on channel 0 (PROTOCOL 6.3).
type notification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

// Notify sends event to every registered connection in the audience, read from each
// connection's principal now, through that connection's own mux, in call order per
// connection. It never blocks on a connection: a connection whose bounded channel-0
// queue (mux.ControlQueueCap) is full has stopped reading, so the event is dropped for
// it and it is unregistered and closed (drop-and-close). An event that cannot be
// encoded or does not fit one frame reaches nobody. Params are never logged.
func (r *Registry) Notify(_ context.Context, event string, params any, to rpc.Audience) {
	msg, ok := r.encode(event, params)
	if !ok {
		return
	}
	for _, s := range r.snapshot() {
		if c, ok := s.current().(rpc.Caller); ok && to.Includes(c) {
			r.send(s, msg)
		}
	}
}

// NotifyDevice is Notify for the connections of one device only. Each must also be in the
// audience to, so a device of a member outside it gets nothing.
func (r *Registry) NotifyDevice(_ context.Context, deviceID, event string, params any, to rpc.Audience) {
	msg, ok := r.encode(event, params)
	if !ok {
		return
	}
	for _, s := range r.snapshot() {
		if c, ok := s.current().(rpc.Caller); ok && c.DeviceID() == deviceID && to.Includes(c) {
			r.send(s, msg)
		}
	}
}

// encode is the notification of event; false, after logging why, when it reaches nobody.
func (r *Registry) encode(event string, params any) ([]byte, bool) {
	msg, err := json.Marshal(notification{JSONRPC: "2.0", Method: event, Params: params})
	if err != nil {
		r.log.Error("conn: event dropped", "event", event, "reason", "encode", "error_type", fmt.Sprintf("%T", err))
		return nil, false
	}
	if len(msg) > frame.MaxPayload {
		r.log.Error("conn: event dropped", "event", event, "reason", "over one frame")
		return nil, false
	}
	return msg, true
}

// send queues msg on channel 0 of s, or drops and closes s when its queue is full.
func (r *Registry) send(s *served, msg []byte) {
	s.mu.Lock()
	err := s.mux.Send(0, msg)
	s.mu.Unlock()
	if err != nil {
		r.remove(s)
		r.log.Warn("conn: closing connection", "phase", "event", "reason", err.Error())
		s.cancel(err) // the connection's own goroutines close the socket; Notify never waits
		return
	}
	s.wake()
}
