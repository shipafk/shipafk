package session

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/rpc"
)

// moves is the table of states: the states each state may be followed by. Only a resume
// takes a session out of ended or failed.
var moves = map[State][]State{
	StateStarting:         {StateWorking, StateAwaitingInput, StateParked, StateFailed, StateEnded},
	StateWorking:          {StateAwaitingApproval, StateAwaitingInput, StateParked, StateEnded, StateFailed},
	StateAwaitingApproval: {StateWorking, StateAwaitingInput, StateParked, StateEnded, StateFailed},
	StateAwaitingInput:    {StateWorking, StateParked, StateEnded, StateFailed},
	StateParked:           {StateWorking, StateAwaitingInput, StateAwaitingApproval, StateEnded, StateFailed},
	StateEnded:            {StateStarting},
	StateFailed:           {StateStarting},
}

// machineState is what the state machine keeps in memory.
type machineState struct {
	// moveMu is held from the read of a session's state until session.updated is sent, so
	// that moves made at the same time form one history and are sent in its order.
	moveMu sync.Mutex

	stateMu sync.Mutex
	onState []func(ctx context.Context, was State, now Session)

	memoryWarning sync.Once
}

// SetState moves a session to another state, when the table of states allows the move, and
// sends session.updated. A move to the state the session is already in does nothing. The
// reason is kept as the end reason of a session that moves to ended or failed.
func (s *Service) SetState(ctx context.Context, id string, to State, reason string) error {
	was, now, moved, err := s.move(ctx, id, to, reason)
	if err != nil || !moved {
		return err
	}
	s.stateMu.Lock()
	callbacks := slices.Clone(s.onState)
	s.stateMu.Unlock()
	// The move is committed, so a caller that gives up now does not stop the callbacks.
	after := context.WithoutCancel(ctx)
	for _, fn := range callbacks {
		fn(after, was, now)
	}
	return nil
}

// move commits one change of state and sends it. moved is false when nothing changed.
func (s *Service) move(ctx context.Context, id string, to State, reason string) (was State, now Session, moved bool, err error) {
	s.moveMu.Lock()
	defer s.moveMu.Unlock()

	now, err = s.Get(ctx, id)
	if err != nil {
		return "", Session{}, false, err
	}
	was = now.State
	if was == to {
		return was, now, false, nil
	}
	if !slices.Contains(moves[was], to) {
		s.log.Warn("illegal session state move", "session_id", id, "from", string(was), "to", string(to))
		return was, now, false, &rpc.Error{Code: serverError, DataCode: "failed_precondition",
			Message: fmt.Sprintf("A session that is %s cannot become %s.", was, to)}
	}

	at := s.cfg.Clock.Now().UnixMilli()
	now.State, now.UpdatedAt = to, time.UnixMilli(at)
	now.EndedAt, now.EndReason = time.Time{}, ""
	var endedAt, endReason any // NULL unless the session ends
	if to == StateEnded || to == StateFailed {
		now.EndedAt, now.EndReason = now.UpdatedAt, reason
		endedAt = at
		if reason != "" {
			endReason = reason
		}
	}
	if _, err := s.cfg.DB.ExecContext(ctx,
		`UPDATE sessions SET state = ?, updated_at = ?, ended_at = ?, end_reason = ? WHERE id = ?`,
		string(to), at, endedAt, endReason, id); err != nil {
		return was, now, false, fmt.Errorf("session: store the state: %w", err)
	}
	s.cfg.Notifier.Notify(context.WithoutCancel(ctx), "session.updated",
		map[string]any{"session_id": id, "state": string(to), "updated_at": at},
		rpc.Audience{Kind: rpc.AudienceProject, ProjectID: now.ProjectID})
	return was, now, true, nil
}

// OnState adds a callback that runs after a change of state is committed. It must not block
// the caller of SetState for more than one second.
func (s *Service) OnState(fn func(ctx context.Context, was State, now Session)) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.onState = append(s.onState, fn)
}

// CanStart says whether another session may start. It refuses with resource_exhausted when
// the server runs as many sessions as it may, or has too little memory available. Memory
// that cannot be read refuses nothing.
func (s *Service) CanStart(ctx context.Context) error {
	var running int
	if err := s.cfg.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sessions WHERE state NOT IN (?, ?, ?)`,
		string(StateEnded), string(StateFailed), string(StateParked)).Scan(&running); err != nil {
		return fmt.Errorf("session: count the running sessions: %w", err)
	}

	read := s.cfg.Memory
	if read == nil {
		read = systemMemory
	}
	free, err := read()
	known := err == nil
	if !known {
		s.memoryWarning.Do(func() {
			s.log.Warn("available memory cannot be read; new sessions are not refused for it", "error", err)
		})
	}

	limits := s.cfg.Limits
	if running < limits.MaxSessions && (!known || free >= limits.MinFreeMemory) {
		return nil
	}
	available := "an unknown amount"
	if known {
		available = fmt.Sprintf("%d MiB", free>>20)
	}
	return &rpc.Error{Code: serverError, DataCode: "resource_exhausted", Message: fmt.Sprintf(
		"No new session can start: %d of %d sessions are running, and %s of memory is free where a new session needs %d MiB.",
		running, limits.MaxSessions, available, limits.MinFreeMemory>>20)}
}
