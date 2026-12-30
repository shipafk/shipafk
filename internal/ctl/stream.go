package ctl

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// A stream command is asked for like any other. After its response line, when that is not an
// error, the connection carries frames in both directions until one side closes it:
//
//	1 byte kind, 4 bytes length (big endian), the payload
const (
	FrameData   byte = 0 // bytes of a terminal
	FrameResize byte = 1 // columns and rows, 2 bytes each
	FrameEnd    byte = 2 // the terminal has ended; the payload is empty
)

// maxFrame bounds the payload of a frame.
const maxFrame = 1 << 20

// Stream is the connection of a stream command after its response.
type Stream struct {
	c  net.Conn
	r  *bufio.Reader
	mu sync.Mutex
}

// Read returns the next frame.
func (s *Stream) Read() (kind byte, payload []byte, err error) {
	var head [5]byte
	if _, err := io.ReadFull(s.r, head[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(head[1:])
	if n > maxFrame {
		return 0, nil, fmt.Errorf("ctl: a frame of %d bytes", n)
	}
	payload = make([]byte, n)
	_, err = io.ReadFull(s.r, payload)
	return head[0], payload, err
}

// Write sends one frame. It may be called from several goroutines.
func (s *Stream) Write(kind byte, payload []byte) error {
	b := make([]byte, 5, 5+len(payload))
	b[0] = kind
	binary.BigEndian.PutUint32(b[1:], uint32(len(payload)))
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.c.Write(append(b, payload...))
	return err
}

// Close ends the stream.
func (s *Stream) Close() error { return s.c.Close() }

// Size is the payload of a FrameResize.
func Size(cols, rows int) []byte {
	b := binary.BigEndian.AppendUint16(nil, uint16(min(max(cols, 0), 65535)))
	return binary.BigEndian.AppendUint16(b, uint16(min(max(rows, 0), 65535)))
}

// ParseSize reads the payload of a FrameResize.
func ParseSize(b []byte) (cols, rows int, ok bool) {
	if len(b) != 4 {
		return 0, 0, false
	}
	return int(binary.BigEndian.Uint16(b)), int(binary.BigEndian.Uint16(b[2:])), true
}

// StreamHandler answers one stream command. What it returns first is the response; run then
// serves the stream, and the connection is closed when it returns.
type StreamHandler func(ctx context.Context, params json.RawMessage) (result any, run func(*Stream), err error)

// HandleStream registers fn under name, which no other command may have.
func (s *Server) HandleStream(name string, fn StreamHandler) error {
	if name == "" || fn == nil {
		return errors.New("ctl: a command needs a name and a handler")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, dup := s.streams[name]; dup || s.handlers[name] != nil {
		return fmt.Errorf("ctl: command %q registered twice", name)
	}
	if s.streams == nil {
		s.streams = map[string]StreamHandler{}
	}
	s.streams[name] = fn
	return nil
}

// stream serves line when it asks for a stream command. handled is false for any other.
func (s *Server) stream(ctx context.Context, c net.Conn, r *bufio.Reader, line []byte) (handled bool) {
	var req request
	if json.Unmarshal(line, &req) != nil {
		return false
	}
	s.mu.Lock()
	fn := s.streams[req.Method]
	s.mu.Unlock()
	if fn == nil {
		return false
	}
	result, run, err := fn(ctx, req.Params)
	if err != nil {
		_ = writeResponse(c, answer(nil, err))
		return true
	}
	if writeResponse(c, response{Result: result}) == nil && run != nil {
		run(&Stream{c: c, r: r})
	}
	return true
}

// OpenStream asks for a stream command and decodes its response into result.
func OpenStream(ctx context.Context, endpoint, method string, params, result any) (*Stream, error) {
	data, err := encode(struct {
		Method string `json:"method"`
		Params any    `json:"params,omitempty"`
	}{method, params})
	if err != nil {
		return nil, fmt.Errorf("ctl: encode %s request: %w", method, err)
	}
	c, err := Dial(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { c.SetDeadline(time.Unix(1, 0)) })
	r := bufio.NewReader(c)
	var resp struct {
		Result json.RawMessage `json:"result"`
		Error  *Error          `json:"error"`
	}
	_, err = c.Write(data)
	var line []byte
	if err == nil {
		line, err = r.ReadBytes('\n')
	}
	if err == nil {
		err = json.Unmarshal(line, &resp)
	}
	if err == nil && resp.Error != nil {
		err = resp.Error
	}
	if err == nil && result != nil && len(resp.Result) > 0 {
		err = json.Unmarshal(resp.Result, result)
	}
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	return &Stream{c: c, r: r}, nil
}

type peerKey struct{}

// PeerPID is the process that sent the command of ctx, or 0 when the system does not say.
func PeerPID(ctx context.Context) int {
	pid, _ := ctx.Value(peerKey{}).(int)
	return pid
}
