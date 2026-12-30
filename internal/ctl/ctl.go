// Package ctl is the local control channel between the CLI and the daemon: a unix socket
// at platform Layout.Ctl on Linux and macOS, a per-user named pipe on Windows, both through
// platform.Local. Only the OS file permission (socket 0600 in a 0700 run directory) or the
// pipe's owner-only ACL authenticates a caller; no token travels in an argument or the
// environment.
//
// Wire format, newline-delimited JSON: a connection carries any number of requests, each
// answered by one response line before the next request is read.
//
//	request:  {"method":"<name>","params":<any JSON, optional>}\n
//	response: {"result":<JSON, absent when the handler returned nil>}\n
//	      or  {"error":{"code":"<code>","message":"<text>"}}\n
//
// A request line holds at most MaxRequestBytes bytes before its newline. A longer line is
// answered with request_too_large and the connection is closed; a line that is not a JSON
// object with a non-empty method is answered with invalid_request. Request and response
// bodies are never logged.
package ctl

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/shipafk/shipafk/internal/platform"
)

// MaxRequestBytes caps one request line, newline excluded.
const MaxRequestBytes = 1 << 20

// Error codes of the response "error" member. A handler may return its own codes.
const (
	CodeUnknownMethod   = "unknown_method"
	CodeInvalidRequest  = "invalid_request"
	CodeRequestTooLarge = "request_too_large"
	// CodeInternal carries a handler error that is not an *Error, or an unencodable result.
	CodeInternal = "internal"
)

// ErrNotRunning is returned by Dial and Call when no daemon answers at the endpoint.
var ErrNotRunning = errors.New("ctl: daemon not running")

// Handler answers one control command; params is the raw "params" member (nil if absent).
// A returned *Error reaches the caller with its code and message.
type Handler func(ctx context.Context, params json.RawMessage) (any, error)

// Error is the "error" member of a response.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

type request struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type response struct {
	Result any    `json:"result,omitempty"`
	Error  *Error `json:"error,omitempty"`
}

// Listen binds the control endpoint of l after checking it is the per-user one (inside
// l.Run on unix, the brand pipe on Windows).
func Listen(l platform.Layout) (net.Listener, error) {
	endpoint, err := checkEndpoint(l)
	if err != nil {
		return nil, err
	}
	loc, err := platform.CurrentLocal()
	if err != nil {
		return nil, err
	}
	return loc.Listen(endpoint)
}

// Server dispatches control requests to registered handlers. Handlers may be added before
// or after Start.
type Server struct {
	log *slog.Logger

	mu       sync.Mutex
	handlers map[string]Handler
	streams  map[string]StreamHandler
	ln       net.Listener
	conns    map[net.Conn]struct{}
	closed   bool
	wg       sync.WaitGroup
	ctx      context.Context
	cancel   context.CancelFunc
}

// NewServer returns a server without handlers; log receives accept failures only.
func NewServer(log *slog.Logger) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{log: log, handlers: map[string]Handler{}, conns: map[net.Conn]struct{}{}, ctx: ctx, cancel: cancel}
}

// Handle registers fn under name. An empty name, a nil fn or a name already taken is an error.
func (s *Server) Handle(name string, fn Handler) error {
	if name == "" || fn == nil {
		return errors.New("ctl: a command needs a name and a handler")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, dup := s.handlers[name]; dup || s.streams[name] != nil {
		return fmt.Errorf("ctl: command %q registered twice", name)
	}
	s.handlers[name] = fn
	return nil
}

// Start serves ln in the background, one goroutine per connection, until Close.
func (s *Server) Start(ln net.Listener) {
	s.mu.Lock()
	s.ln = ln
	s.mu.Unlock()
	s.wg.Add(1)
	go s.accept(ln)
}

// Close stops accepting, closes every open connection, cancels running handlers and waits
// for them to return.
func (s *Server) Close() error {
	s.mu.Lock()
	s.closed = true
	ln := s.ln
	for c := range s.conns {
		c.Close()
	}
	s.mu.Unlock()
	s.cancel()
	var err error
	if ln != nil {
		err = ln.Close()
	}
	s.wg.Wait()
	return err
}

func (s *Server) accept(ln net.Listener) {
	defer s.wg.Done()
	for {
		c, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			s.log.Error("ctl accept failed", "err", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			c.Close()
			return
		}
		s.conns[c] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go s.serve(c)
	}
}

var errTooLarge = errors.New("request too large")

func (s *Server) serve(c net.Conn) {
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
		c.Close()
	}()
	r := bufio.NewReader(c)
	ctx := context.WithValue(s.ctx, peerKey{}, peerPID(c))
	for {
		line, err := readLine(r)
		if errors.Is(err, errTooLarge) {
			writeResponse(c, response{Error: &Error{Code: CodeRequestTooLarge, Message: fmt.Sprintf("a request line holds at most %d bytes", MaxRequestBytes)}})
			return
		}
		if err != nil {
			return
		}
		if s.stream(ctx, c, r, line) {
			return
		}
		if writeResponse(c, s.dispatch(ctx, line)) != nil {
			return
		}
	}
}

// readLine returns the next line without its newline, or errTooLarge once the line passes
// MaxRequestBytes; it never buffers more than MaxRequestBytes plus one read chunk.
func readLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		line = append(line, chunk...)
		n := len(line)
		if err == nil {
			n--
		}
		if n > MaxRequestBytes {
			return nil, errTooLarge
		}
		if err == nil {
			return line[:n], nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
	}
}

func (s *Server) dispatch(ctx context.Context, line []byte) response {
	var req request
	if err := json.Unmarshal(line, &req); err != nil || req.Method == "" {
		return response{Error: &Error{Code: CodeInvalidRequest, Message: "a request is a JSON object with a non-empty method"}}
	}
	s.mu.Lock()
	fn := s.handlers[req.Method]
	s.mu.Unlock()
	if fn == nil {
		return response{Error: &Error{Code: CodeUnknownMethod, Message: "no such command"}}
	}
	return answer(fn(ctx, req.Params))
}

func answer(result any, err error) response {
	var ce *Error
	switch {
	case errors.As(err, &ce):
		return response{Error: ce}
	case err != nil:
		return response{Error: &Error{Code: CodeInternal, Message: err.Error()}}
	}
	return response{Result: result}
}

func writeResponse(c net.Conn, resp response) error {
	data, err := encode(resp)
	if err != nil {
		data, _ = encode(response{Error: &Error{Code: CodeInternal, Message: "the result cannot be encoded"}})
	}
	_, err = c.Write(data)
	return err
}

// encode is one JSON line without HTML escaping, so raw results pass through unchanged.
func encode(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	return b.Bytes(), err
}

// Dial connects to the daemon's control endpoint. A missing endpoint, or a socket nothing
// listens on, is ErrNotRunning.
func Dial(ctx context.Context, endpoint string) (net.Conn, error) {
	loc, err := platform.CurrentLocal()
	if err != nil {
		return nil, err
	}
	type dialed struct {
		c   net.Conn
		err error
	}
	ch := make(chan dialed, 1)
	go func() {
		c, err := loc.Dial(endpoint)
		ch <- dialed{c, err}
	}()
	select {
	case d := <-ch:
		if errors.Is(d.err, os.ErrNotExist) || errors.Is(d.err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("%w: %w", ErrNotRunning, d.err)
		}
		return d.c, d.err
	case <-ctx.Done():
		go func() {
			if d := <-ch; d.c != nil {
				d.c.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

// Call sends one request and decodes the result into result (nil discards it). A daemon
// error is returned as *Error; the context bounds the whole exchange.
func Call(ctx context.Context, endpoint, method string, params, result any) error {
	req := struct {
		Method string `json:"method"`
		Params any    `json:"params,omitempty"`
	}{method, params}
	data, err := encode(req)
	if err != nil {
		return fmt.Errorf("ctl: encode %s request: %w", method, err)
	}
	c, err := Dial(ctx, endpoint)
	if err != nil {
		return err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	var resp struct {
		Result json.RawMessage `json:"result"`
		Error  *Error          `json:"error"`
	}
	_, err = c.Write(data)
	var line []byte
	if err == nil {
		line, err = bufio.NewReader(c).ReadBytes('\n')
	}
	if err == nil {
		err = json.Unmarshal(line, &resp)
	}
	switch {
	case err != nil && ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		return fmt.Errorf("ctl: %s: %w", method, err)
	case resp.Error != nil:
		return resp.Error
	case result != nil && len(resp.Result) > 0:
		if err := json.Unmarshal(resp.Result, result); err != nil {
			return fmt.Errorf("ctl: %s result: %w", method, err)
		}
	}
	return nil
}
