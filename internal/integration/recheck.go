package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/terminal"
)

const (
	// recheckEvery is how often a connected row is checked in the background.
	recheckEvery = 6 * time.Hour
	// recheckTick is how often the background looks for rows that are due.
	recheckTick = time.Minute
	// recheckAfterError is the least time between two checks of one row that a failed
	// terminal asks for.
	recheckAfterError = 10 * time.Minute
	// maxRechecks bounds the background checks running at once, whatever asked for them.
	maxRechecks = 2
	// sharedPrefix starts the daemon's note, in the marked line of a server-scope row, of
	// the member who shared the connection.
	sharedPrefix = "shared-by:"
)

// check is integration.check: it runs the status command of one row now and answers the
// status. The router has already checked the role; a server-scope row is only for Owner and
// Admin, and only one that exists is checked. It runs under the row lock, so the same check
// runs once at a time, and a server-scope check gets no member's environment.
func (s *Service) check(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := callerOf(req)
	if err != nil {
		return nil, err
	}
	var p struct {
		ID    string `json:"id"`
		Scope Scope  `json:"scope"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, errInvalidParams
	}
	if p.Scope == ScopeServer && c.Role() < rpc.RoleAdmin {
		return nil, errDenied
	}
	m, ok := s.manifest(p.ID)
	if !ok {
		return nil, errNotFound
	}
	scopeID := c.MemberID()
	if p.Scope == ScopeServer {
		if scopeID, err = s.serverScopeID(ctx); err != nil {
			return nil, err
		}
		if scopeID == "" {
			return nil, errNotFound
		}
		_, had, err := s.cfg.Store.Get(ctx, m.ID, ScopeServer, scopeID)
		if err != nil {
			return nil, err
		}
		if !had {
			return nil, errNotFound
		}
	} else if len(m.Auth.Scope) > 0 && !slices.Contains(m.Auth.Scope, string(ScopeMember)) {
		return nil, errNoMember
	}
	st, err := s.refresh(ctx, m, p.Scope, scopeID, false)
	if err != nil {
		return nil, err
	}
	return struct {
		Status string `json:"status"`
	}{string(st.Status)}, nil
}

// rowKey names one integration_state row.
type rowKey struct {
	id      string
	scope   Scope
	scopeID string
}

func keyOf(st State) rowKey { return rowKey{st.IntegrationID, st.Scope, st.ScopeID} }

// rechecker runs the background status checks of one service.
type rechecker struct {
	s     *Service
	ctx   context.Context // ends with StartRechecks' context and with Close
	slots chan struct{}   // one per running check

	// tried is when the schedule last picked a row, so that a check that fails to store
	// anything is not repeated at every tick. Only the schedule goroutine uses it.
	tried map[rowKey]time.Time

	mu    sync.Mutex
	asked map[rowKey]time.Time // when a failed terminal last asked for a row
}

var (
	// signInPhrases, localSocketPhrases and networkPhrases are lower case. They are whole
	// phrases because words like token, login or timeout also occur in URLs and in messages
	// about something else.
	signInPhrases = []string{
		"unauthorized", "unauthorised", "unauthenticated", "forbidden", "authentication failed",
		"invalid token", "token expired", "expired token", "bad credentials", "not logged in",
		"sign in again",
	}
	localSocketPhrases = []string{"dial unix", "unix://", "npipe:"}
	networkPhrases     = []string{
		"no such host", "could not resolve host", "temporary failure in name resolution",
		"enotfound", "eai_again", "network is unreachable", "no route to host", "enetunreach",
		"ehostunreach", "connection refused", "econnrefused", "connection reset", "econnreset",
		"i/o timeout", "connection timed out", "operation timed out", "etimedout",
		"tls handshake timeout",
	}
)

// offlineFailure reports a failed status command that says nothing about the sign-in,
// because the network is down. A sign-in problem, a local service that does not answer and
// anything unclear are not: they make the row error.
func offlineFailure(res StatusResult) bool {
	if res.OK {
		return false
	}
	if res.TimedOut {
		return true
	}
	message := strings.ToLower(res.Detail)
	in := func(phrase string) bool { return strings.Contains(message, phrase) }
	if slices.ContainsFunc(signInPhrases, in) || slices.ContainsFunc(localSocketPhrases, in) {
		return false
	}
	return slices.ContainsFunc(networkPhrases, in)
}

// StartRechecks starts the background status checks and returns at once: every connected row
// is checked every 6 hours, and the connected rows of a member (with the shared ones) are
// checked when one of that member's terminals ends with an error. The checks end with ctx,
// and Close waits for them. From here on, a check that fails only for want of a network
// keeps the row as it was.
func (s *Service) StartRechecks(ctx context.Context) error {
	s.login.mu.Lock()
	defer s.login.mu.Unlock()
	if s.login.closed {
		return errors.New("integration: the service is closed")
	}
	s.chk.offline = offlineFailure
	run, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.login.ctx, cancel)
	r := &rechecker{
		s: s, ctx: run, slots: make(chan struct{}, maxRechecks),
		tried: map[rowKey]time.Time{}, asked: map[rowKey]time.Time{},
	}
	// Armed before this returns, so the first period starts now.
	ticker := s.cfg.Clock.NewTicker(recheckTick)
	s.login.bg.Add(1)
	go func() {
		defer s.login.bg.Done()
		defer cancel()
		defer stop()
		defer ticker.Stop()
		r.schedule(ticker.C())
	}()
	if s.cfg.Terminals != nil {
		s.cfg.Terminals.OnExit(r.exited)
	}
	return nil
}

func (r *rechecker) schedule(tick <-chan time.Time) {
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-tick:
			r.run(r.due())
		}
	}
}

// due returns the connected rows whose turn has come. Every row has its own fixed moment in
// each period, taken from its key, which spreads the checks over the period.
func (r *rechecker) due() []State {
	now := r.s.cfg.Clock.Now()
	var out []State
	for _, st := range r.connected() {
		k := keyOf(st)
		last := st.CheckedAt
		if t := r.tried[k]; t.After(last) {
			last = t
		}
		if turn(k, now) > turn(k, last) {
			r.tried[k] = now
			out = append(out, st)
		}
	}
	return out
}

// turn numbers the periods of one row: it grows by one at the row's moment in each period.
func turn(k rowKey, t time.Time) int64 {
	h := fnv.New64a()
	h.Write([]byte(k.id + "\x00" + string(k.scope) + "\x00" + k.scopeID))
	period := recheckEvery.Milliseconds()
	return (t.UnixMilli() - int64(h.Sum64()%uint64(period))) / period
}

// connected returns the connected rows.
func (r *rechecker) connected() []State {
	rows, err := r.s.cfg.Store.List(r.ctx)
	if err != nil {
		if r.ctx.Err() == nil {
			r.s.cfg.Logger.Warn("integration status checks could not read the state", "error", err)
		}
		return nil
	}
	var out []State
	for _, st := range rows {
		if st.Status == StatusConnected {
			out = append(out, st)
		}
	}
	return out
}

// run checks rows, each when a slot is free, and returns when they are done.
func (r *rechecker) run(rows []State) {
	var wg sync.WaitGroup
	defer wg.Wait()
	for _, st := range rows {
		m, ok := r.s.manifest(st.IntegrationID)
		if !ok {
			continue
		}
		select {
		case <-r.ctx.Done():
			return
		case r.slots <- struct{}{}:
		}
		wg.Add(1)
		go func() {
			defer func() { <-r.slots; wg.Done() }()
			ctx, cancel := context.WithTimeout(r.ctx, refreshTimeout)
			defer cancel()
			if _, err := r.s.refresh(ctx, m, st.Scope, st.ScopeID, false); err != nil && r.ctx.Err() == nil {
				r.s.cfg.Logger.Warn("integration status check failed", "integration", m.ID, "scope", st.Scope, "error", err)
			}
		}()
	}
}

// exited is the terminal exit hook: sessions, actions and services run in terminals too. A
// terminal does not say which tools it used, so a non-zero exit checks every connected row
// of its member and the shared ones. Login terminals are loginExited's. It returns at once.
func (r *rechecker) exited(info terminal.Info) {
	if info.Kind == terminal.KindLogin || info.ExitCode == nil || *info.ExitCode == 0 {
		return
	}
	s := r.s
	s.login.mu.Lock()
	defer s.login.mu.Unlock()
	if s.login.closed || r.ctx.Err() != nil {
		return
	}
	s.login.bg.Add(1)
	go func() {
		defer s.login.bg.Done()
		r.run(r.askedBy(info.MemberID))
	}()
}

// askedBy returns the rows a failed terminal of one member has checked now: those not asked
// for in the last 10 minutes.
func (r *rechecker) askedBy(memberID string) []State {
	rows := r.connected()
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.s.cfg.Clock.Now()
	var out []State
	for _, st := range rows {
		if st.Scope == ScopeMember && st.ScopeID != memberID {
			continue
		}
		k := keyOf(st)
		if last, ok := r.asked[k]; ok && now.Sub(last) < recheckAfterError {
			continue
		}
		r.asked[k] = now
		out = append(out, st)
	}
	return out
}

// markShared records memberID as the member who shared the server-scope connection of an
// integration, in the marked line of the row's detail, and keeps the tool's message. A
// missing row is an error. The caller holds the row lock; markShared does not take it.
func (s *Service) markShared(ctx context.Context, integrationID, memberID string) error {
	serverID, err := s.cfg.Store.ServerScopeID(ctx)
	if err != nil {
		return err
	}
	st, had, err := s.cfg.Store.Get(ctx, integrationID, ScopeServer, serverID)
	if err != nil {
		return err
	}
	if !had {
		return errors.New("integration: there is no shared connection to mark")
	}
	_, message := splitNotice(st.Detail)
	return s.cfg.Store.setDetail(ctx, st, joinNotice(sharedPrefix+memberID, message))
}

// sharedBy returns the display name of the member who shared the connection of a row, nil
// when the row is not a shared one that is connected or failing, or the member is not known.
func (s *Service) sharedBy(ctx context.Context, st State) (*string, error) {
	// A disconnect keeps the marked line, so the status decides too.
	if st.Scope != ScopeServer || (st.Status != StatusConnected && st.Status != StatusError) {
		return nil, nil
	}
	line, _ := splitNotice(st.Detail)
	memberID, ok := strings.CutPrefix(line, sharedPrefix)
	if !ok {
		return nil, nil
	}
	var name string
	err := s.cfg.Store.db.QueryRowContext(ctx, `SELECT display_name FROM members WHERE id = ?`, memberID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("integration: reading who shared a connection: %w", err)
	}
	return opt(name), nil
}
