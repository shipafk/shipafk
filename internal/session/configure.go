// The settings of a running session: permission mode, model and effort (F-14). The agent
// takes them only when it starts, so a change starts it again, on the same conversation and
// between two turns. Nothing is typed into it: its own command for the model would also
// change the member's default for every other session.
package session

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

const kindSettings = "settings_changed"

var errMode = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "This permission mode is not known."}

// Change holds the settings to change; nil leaves one as it is, "" is the agent's default.
type Change struct {
	PermissionMode *string `json:"permission_mode,omitempty"`
	Model          *string `json:"model,omitempty"`
	Effort         *string `json:"effort,omitempty"`
}

func (c Change) empty() bool { return c.PermissionMode == nil && c.Model == nil && c.Effort == nil }

// over puts c on top of the change under.
func (c Change) over(under Change) Change {
	if c.PermissionMode != nil {
		under.PermissionMode = c.PermissionMode
	}
	if c.Model != nil {
		under.Model = c.Model
	}
	if c.Effort != nil {
		under.Effort = c.Effort
	}
	return under
}

// without leaves out what v has already.
func (c Change) without(v Session) Change {
	drop := func(p *string, have string) *string {
		if p != nil && *p == have {
			return nil
		}
		return p
	}
	return Change{drop(c.PermissionMode, v.PermissionMode), drop(c.Model, v.Model), drop(c.Effort, v.Effort)}
}

func waitingChange(v Session) Change {
	var c Change
	if v.NextSettings != "" {
		_ = json.Unmarshal([]byte(v.NextSettings), &c)
	}
	return c
}

// Configure changes the settings of a session. While a turn or a background task of the
// agent runs, the change is kept and made when it ends; applied is false then.
func (s *Service) Configure(ctx context.Context, id string, c Change) (v Session, applied bool, err error) {
	if !s.cfg.Features.On(feature.Sessions) {
		return Session{}, false, errUnavailable
	}
	if c.PermissionMode != nil && !slices.Contains(startModes, *c.PermissionMode) {
		return Session{}, false, errMode
	}
	s.begin()
	ctx = context.WithoutCancel(ctx)
	unlock := s.lockLife(id)
	v, err = s.Get(ctx, id)
	if err != nil {
		unlock()
		return Session{}, false, err
	}
	if v.EndReason == EndReasonConfiguration {
		unlock()
		return v, false, errNotLive
	}
	next := c.over(waitingChange(v)).without(v)
	if next.empty() || over(v.State) || v.State == StateParked {
		// Nothing runs that would have to be started again.
		v, err = s.storeSettings(ctx, v, next, Change{})
		unlock()
		return v, err == nil, err
	}
	v, err = s.storeSettings(ctx, v, Change{}, next)
	unlock()
	if err != nil {
		return Session{}, false, err
	}
	applied, err = s.applyWaiting(ctx, id)
	if err != nil {
		return Session{}, false, err
	}
	v, err = s.Get(ctx, id)
	return v, applied, err
}

// startModes are the permission modes that a session is started in from here; "" is the
// agent's own default.
var startModes = []string{"", "default", "acceptEdits", "plan", "auto"}

// launchMode is the mode to start the agent of v in. A mode that checks nothing comes from the
// member's own settings or from their terminal, and is never passed on.
func launchMode(v Session) string {
	if slices.Contains(startModes, v.PermissionMode) {
		return v.PermissionMode
	}
	return ""
}

// storeSettings writes the settings now into the row, and those that wait beside them, and
// records a change. The caller holds the life lock.
func (s *Service) storeSettings(ctx context.Context, v Session, now, waiting Change) (Session, error) {
	v, changed, err := s.writeSettings(ctx, v, now, waiting)
	if err == nil && changed && !now.empty() {
		if err := s.noteSettings(ctx, v); err != nil {
			s.log.Warn("a change of settings was not recorded", "session_id", v.ID, "error", err)
		}
	}
	return v, err
}

func (s *Service) writeSettings(ctx context.Context, v Session, now, waiting Change) (_ Session, changed bool, err error) {
	next := ""
	if !waiting.empty() {
		b, err := json.Marshal(waiting)
		if err != nil {
			return Session{}, false, errEventPayload
		}
		next = string(b)
	}
	if now.empty() && next == v.NextSettings {
		return v, false, nil
	}
	set := now.over(Change{&v.PermissionMode, &v.Model, &v.Effort})
	// Held as for a change of state, so that session.updated never carries an old state.
	s.moveMu.Lock()
	defer s.moveMu.Unlock()
	v, err = scanSession(s.cfg.DB.QueryRowContext(ctx, `UPDATE sessions SET permission_mode = NULLIF(?, ''), model = NULLIF(?, ''),
			effort = NULLIF(?, ''), next_settings = NULLIF(?, ''), updated_at = ? WHERE id = ? RETURNING `+sessionColumns,
		*set.PermissionMode, *set.Model, *set.Effort, next, s.cfg.Clock.Now().UnixMilli(), v.ID))
	if err != nil {
		return Session{}, false, err
	}
	s.notifyUpdated(ctx, v)
	return v, true, nil
}

func (s *Service) noteSettings(ctx context.Context, v Session) error {
	payload, err := json.Marshal(map[string]any{
		"permission_mode": optional(v.PermissionMode), "model": optional(v.Model), "effort": optional(v.Effort),
	})
	if err != nil {
		return errEventPayload
	}
	_, err = s.Append(context.WithValue(ctx, ownEvent{}, true), v.ID, agent.Event{Kind: kindSettings, Payload: payload})
	return err
}

// applyWaiting makes the change that waits, when the agent has nothing to do.
func (s *Service) applyWaiting(ctx context.Context, id string) (applied bool, err error) {
	due := func(v Session) bool {
		return v.NextSettings != "" && v.State == StateAwaitingInput && !s.inBackground(id)
	}
	if v, err := s.Get(ctx, id); err != nil || !due(v) {
		return false, err
	}
	err = s.restart(ctx, id, func(v Session) (Session, bool, error) {
		if !due(v) {
			return v, false, nil
		}
		applied = true
		v, err := s.storeSettings(ctx, v, waitingChange(v), Change{})
		return v, err == nil, err
	})
	return applied && err == nil, err
}

// inBackground says whether the agent of a session has background tasks, which would end
// with its process.
func (s *Service) inBackground(id string) bool {
	now := s.cfg.Clock.Now()
	s.runMu.Lock()
	defer s.runMu.Unlock()
	r := s.runs[id]
	return r != nil && r.background > 0 && now.Sub(r.backgroundAt) < backgroundHold
}

// restart replaces the agent process of a session that waits for input, on the same
// conversation. The session keeps its state; prompts wait until the new process is ready.
// change runs between the two, under the life lock, and says whether to go on.
func (s *Service) restart(ctx context.Context, id string, change func(Session) (Session, bool, error)) error {
	v, unlock, err := s.lockStopped(ctx, id, func(st State) bool { return st == StateAwaitingInput })
	if err != nil {
		return err
	}
	defer unlock()
	if v.State != StateAwaitingInput {
		return nil
	}
	v, goOn, changeErr := change(v)
	if !goOn {
		s.log.Debug("an agent is started again without a change", "session_id", id)
	}
	adapter, ok := s.cfg.Agents(v.Agent)
	if !ok {
		s.finish(id, StateFailed, errNoAgent.Message, errNoAgent.Message, nil)
		return errNoAgent
	}
	r := s.newRun(v, adapter)
	s.addRun(r)
	if err := s.openAgent(r, v, true); err != nil {
		reason := s.reason(id, err)
		close(r.ready)
		close(r.done)
		s.release(r, true)
		s.finish(id, StateFailed, reason, reason, nil)
		return err
	}
	close(r.done)
	s.makeReady(r)
	return changeErr
}

// settingsAtRest is the OnState callback that makes a waiting change when a turn ends.
func (s *Service) settingsAtRest(_ context.Context, _ State, now Session) {
	if now.State != StateAwaitingInput || now.NextSettings == "" {
		return
	}
	s.spawn(func() {
		if _, err := s.applyWaiting(context.WithoutCancel(s.ctx), now.ID); err != nil && s.ctx.Err() == nil {
			s.log.Warn("the settings of a session were not changed", "session_id", now.ID, "error", err)
		}
	})
}

// followMode takes over the permission mode the agent reports: a member can change it in
// the terminal, and approving a plan changes it too. The caller holds the life lock.
func (s *Service) followMode(ctx context.Context, id, mode string) {
	if mode == "" {
		return
	}
	seen := false
	if r := s.currentRun(id); r != nil {
		seen, r.modeSeen = r.modeSeen, true
	}
	v, err := s.Get(ctx, id)
	have := v.PermissionMode
	if have == "" {
		have = "default"
	}
	if err != nil || have == mode {
		return
	}
	// A change of the mode that waits is newer than what the agent runs with.
	waiting := waitingChange(v)
	if v.PermissionMode == "" && !seen {
		// Nobody changed anything: this is only the default that the agent has by itself.
		_, _, err = s.writeSettings(ctx, v, Change{PermissionMode: &mode}, waiting)
	} else {
		_, err = s.storeSettings(ctx, v, Change{PermissionMode: &mode}, waiting)
	}
	if err != nil {
		s.log.Warn("the permission mode of a session was not followed", "session_id", id, "error", err)
	}
}

type configureResult struct {
	Session sessionView `json:"session"`
	Applied bool        `json:"applied"`
}

func (s *Service) handleConfigure(ctx context.Context, req *rpc.Request) (any, error) {
	v, _, err := s.target(ctx, req, itsMember)
	if err != nil {
		return nil, err
	}
	var p map[string]json.RawMessage
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, errParams
	}
	var c Change
	for name, to := range map[string]**string{"permission_mode": &c.PermissionMode, "model": &c.Model, "effort": &c.Effort} {
		raw, there := p[name]
		if !there {
			continue
		}
		var value *string
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, errParams
		}
		if value == nil {
			value = new(string)
		}
		*to = value
	}
	v, applied, err := s.Configure(ctx, v.ID, c)
	if err != nil {
		return nil, err
	}
	out, err := s.view(ctx, v)
	if err != nil {
		return nil, fmt.Errorf("session: after a change of settings: %w", err)
	}
	return configureResult{out, applied}, nil
}
