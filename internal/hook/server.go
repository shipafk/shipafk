package hook

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/platform"
)

const (
	readTimeout   = 5 * time.Second // from connecting to the end of the request line
	answerTimeout = 4 * time.Second // for every event but permissionEvent
	writeTimeout  = time.Second     // for a caller that does not read its reply
	closeWait     = 1500 * time.Millisecond

	maxOpen       = 256
	maxPerSession = 32

	tokenBytes      = 32
	maxLoggedIDSize = 64

	// permissionEvent waits for a person, so the server sets it no time limit.
	permissionEvent = "PermissionRequest"
)

// emptyReply is the answer of every refusal.
var emptyReply = []byte("{}\n")

// past is a read deadline that has always expired.
var past = time.Unix(1, 0)

var errTooLarge = errors.New("request too large")

// Server serves the hook endpoint.
type Server struct {
	cfg    Config
	ctx    context.Context // ends when Close starts; every call context is its child
	cancel context.CancelFunc
	wg     sync.WaitGroup // the accept loop, the connections and the running handlers

	mu         sync.Mutex
	handler    Handler
	tokens     map[string][sha256.Size]byte // session id to the SHA-256 of its token
	perSession map[string]int               // calls a handler is answering
	conns      map[net.Conn]struct{}
	ln         net.Listener
	closed     bool
}

// New returns a Server that does not listen yet.
func New(cfg Config) *Server {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{
		cfg: cfg, ctx: ctx, cancel: cancel,
		tokens: map[string][sha256.Size]byte{}, perSession: map[string]int{}, conns: map[net.Conn]struct{}{},
	}
}

// Start listens on the endpoint and serves it in the background until Close.
func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.ln != nil {
		return errors.New("hook: the server was already started or closed")
	}
	endpoint, err := checkEndpoint(s.cfg.Layout)
	if err != nil {
		return err
	}
	loc, err := platform.CurrentLocal()
	if err != nil {
		return err
	}
	ln, err := loc.Listen(endpoint)
	if err != nil {
		return err
	}
	s.ln = ln
	s.wg.Add(1)
	go s.accept(ln)
	return nil
}

// Close stops accepting, answers {} to every waiting call and returns within 2 seconds.
// A handler that ignores its context is left behind.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	ln := s.ln
	s.mu.Unlock()

	s.cancel()
	s.mu.Lock()
	for c := range s.conns {
		c.SetReadDeadline(past) // ends a request still being read
	}
	s.mu.Unlock()
	var err error
	if ln != nil {
		err = ln.Close()
	}

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	limit := s.cfg.Clock.NewTimer(closeWait)
	defer limit.Stop()
	select {
	case <-done:
	case <-limit.C():
		s.mu.Lock()
		for c := range s.conns {
			c.Close()
		}
		s.mu.Unlock()
	}
	return err
}

// Issue returns a new token for a session and drops the one it had. Only the SHA-256 of
// the token is kept.
func (s *Server) Issue(sessionID string) (token string, err error) {
	if sessionID == "" {
		return "", errors.New("hook: a token needs a session id")
	}
	raw := make([]byte, tokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token = base64.RawURLEncoding.EncodeToString(raw)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[sessionID] = sha256.Sum256([]byte(token))
	return token, nil
}

// Forget drops a session's token.
func (s *Server) Forget(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tokens, sessionID)
}

// SetHandler sets who answers the calls. Without a handler every call gets {}.
func (s *Server) SetHandler(h Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handler = h
}

func (s *Server) accept(ln net.Listener) {
	defer s.wg.Done()
	for {
		c, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			s.cfg.Logger.Error("hook accept failed", "err", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			c.Close()
			return
		}
		if len(s.conns) >= maxOpen {
			s.mu.Unlock()
			s.reply(c, s.refuse("", "too many open calls"))
			c.Close()
			continue
		}
		s.conns[c] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go s.serve(c)
	}
}

// serve reads one request, answers it and closes the connection.
func (s *Server) serve(c net.Conn) {
	defer s.wg.Done()
	ctx, cancel := context.WithCancel(s.ctx)
	var watch sync.WaitGroup // the goroutine that waits for the caller to hang up
	defer func() {
		cancel()
		c.Close() // ends the watching read
		watch.Wait()
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
	}()
	s.reply(c, s.answer(ctx, cancel, c, &watch))
}

func (s *Server) reply(c net.Conn, line []byte) {
	// Closing is what unblocks a write on both a socket and a pipe.
	stop := s.cfg.Clock.AfterFunc(writeTimeout, func() { c.Close() })
	defer stop.Stop()
	_, _ = c.Write(line) // a caller that has gone needs no answer
}

// refuse writes the one log line of a refused call and returns its reply. The session id
// is the only part of a request that is logged.
func (s *Server) refuse(sessionID, reason string) []byte {
	s.cfg.Logger.Warn("hook call refused", "session", sessionID, "reason", reason)
	return emptyReply
}

// loggable returns the session id of a request unless it could carry a token: a caller
// may have put one in the wrong member.
func (s *Server) loggable(sessionID, token string) string {
	if len(sessionID) > maxLoggedIDSize || (token != "" && strings.Contains(sessionID, token)) {
		return ""
	}
	sum := sha256.Sum256([]byte(sessionID))
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, want := range s.tokens {
		if subtle.ConstantTimeCompare(sum[:], want[:]) == 1 {
			return ""
		}
	}
	return sessionID
}

type request struct {
	Token     string          `json:"token"`
	SessionID string          `json:"session_id"`
	Event     json.RawMessage `json:"event"`
}

// answer returns the reply line of the one request on c. It cancels ctx when the caller
// hangs up.
func (s *Server) answer(ctx context.Context, cancel context.CancelFunc, c net.Conn, watch *sync.WaitGroup) []byte {
	var mu sync.Mutex
	read := false
	slow := s.cfg.Clock.AfterFunc(readTimeout, func() {
		mu.Lock()
		defer mu.Unlock()
		if !read {
			c.SetReadDeadline(past)
		}
	})
	line, err := readLine(bufio.NewReader(c))
	mu.Lock()
	read = true
	mu.Unlock()
	slow.Stop()
	switch {
	case s.ctx.Err() != nil:
		return s.refuse("", "server closing")
	case errors.Is(err, errTooLarge):
		return s.refuse("", "request too large")
	case errors.Is(err, os.ErrDeadlineExceeded):
		return s.refuse("", "request too slow")
	case err != nil:
		return s.refuse("", "broken request")
	}

	// A decoding error is not logged: it can quote the request.
	var req request
	if json.Unmarshal(line, &req) != nil {
		return s.refuse("", "broken request")
	}
	id := s.loggable(req.SessionID, req.Token)
	var event struct {
		Name string `json:"hook_event_name"`
	}
	if json.Unmarshal(req.Event, &event) != nil || event.Name == "" {
		return s.refuse(id, "broken request")
	}

	sum := sha256.Sum256([]byte(req.Token))
	s.mu.Lock()
	want, known := s.tokens[req.SessionID]
	match := subtle.ConstantTimeCompare(sum[:], want[:]) == 1
	h := s.handler
	var reason string
	switch {
	case !known:
		reason = "unknown session"
	case !match:
		reason = "wrong token"
	case h == nil:
		reason = "no handler"
	case s.perSession[req.SessionID] >= maxPerSession:
		reason = "too many open calls for the session"
	default:
		s.perSession[req.SessionID]++
	}
	s.mu.Unlock()
	if reason != "" {
		return s.refuse(id, reason)
	}
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.perSession[req.SessionID]--; s.perSession[req.SessionID] == 0 {
			delete(s.perSession, req.SessionID)
		}
	}()

	c.SetReadDeadline(time.Time{})
	watch.Add(1)
	go func() {
		defer watch.Done()
		_, _ = io.Copy(io.Discard, c) // returns when either side closes
		cancel()
	}()

	var expired <-chan time.Time // stays nil, so never fires, for permissionEvent
	if event.Name != permissionEvent {
		timer := s.cfg.Clock.NewTimer(answerTimeout)
		defer timer.Stop()
		expired = timer.C()
	}

	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	s.wg.Add(1) // safe: the connection that adds is itself counted
	go func() {
		defer s.wg.Done()
		out, err := h.Hook(ctx, req.SessionID, agent.HookEvent{Name: event.Name, Raw: req.Event})
		done <- result{out, err}
	}()

	var res result
	select {
	case res = <-done:
	case <-expired:
		return s.refuse(id, "handler timed out")
	case <-ctx.Done():
	}
	switch {
	case s.ctx.Err() != nil:
		return s.refuse(id, "server closing")
	case ctx.Err() != nil:
		return emptyReply // the caller hung up
	case res.err != nil:
		return s.refuse(id, "handler failed")
	case len(res.out) == 0:
		return emptyReply
	}
	var out bytes.Buffer
	if json.Compact(&out, res.out) != nil {
		return s.refuse(id, "handler reply is not JSON")
	}
	out.WriteByte('\n')
	return out.Bytes()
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
