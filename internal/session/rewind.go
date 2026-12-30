// Rewind and fork (F-39). The files are the server's own work: a snapshot of the worktree is
// taken when a prompt reaches the agent, and before the agent acts on it. The conversation
// goes back through the agent's own menu.
//
// The agent keeps a rewind in memory only, until the next prompt. So after every start of its
// process the conversation is taken back again when no prompt came since (settle).
package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/worktree"
)

const (
	kindRewound   = "rewound"
	kindForked    = "forked"
	kindConfirmed = "prompt_confirmed"

	snapshotWait = 3 * time.Second // the hook of a prompt may take five
)

func precondition(message string) *rpc.Error {
	return &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: message}
}

var (
	errTurnRuns     = precondition("The agent is working. Wait for the end of its turn, or interrupt it.")
	errNoPrompt     = &rpc.Error{Code: serverError, DataCode: "not_found", Message: "There is no such prompt in this session."}
	errGonePrompt   = precondition("This prompt is no longer part of the conversation.")
	errNothingToDo  = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "Choose the conversation, the files, or both."}
	errOnlyFiles    = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "Only the files of a rewind can be undone."}
	errMainFiles    = precondition("This session works in the main checkout, so the server keeps no copies of its files. Only the conversation can go back.")
	errDialogFailed = precondition("The agent's own rewind menu did not answer as expected, so nothing was changed. Open the terminal and use /rewind there.")
	errHalfway      = precondition("The conversation went back, but the files could not. The files are as they were.")
	errLanding      = precondition("This session is landing. Wait until it is done, or cancel the landing.")
	errLandedSince  = precondition("The work of this session landed since, so its files cannot go back to that moment.")
	errNothingYet   = precondition("This session has no conversation to copy yet.")
)

// promptEntry is a prompt that is part of the conversation.
type promptEntry struct {
	seq, ts int64
	text    string
}

// conversation returns the prompts that the agent's conversation holds, in their order:
// those that were reported and that no rewind took back. upTo, when not 0, is the number of
// the first event to leave out.
func (s *Service) conversation(ctx context.Context, id string, upTo int64) ([]promptEntry, error) {
	rows, err := s.cfg.DB.QueryContext(ctx, `SELECT seq, ts, kind, payload FROM session_events
		WHERE session_id = ? AND kind IN ('user_prompt', ?, ?) AND (? = 0 OR seq < ?) ORDER BY seq`,
		id, kindRewound, kindConfirmed, upTo, upTo)
	if err != nil {
		return nil, fmt.Errorf("session: read the prompts: %w", err)
	}
	defer rows.Close()
	var out, unsure []promptEntry
	for rows.Next() {
		var e promptEntry
		var kind, payload string
		if err := rows.Scan(&e.seq, &e.ts, &kind, &payload); err != nil {
			return nil, fmt.Errorf("session: read a prompt: %w", err)
		}
		var p struct {
			Text         string `json:"text"`
			Unconfirmed  bool   `json:"unconfirmed"`
			PromptSeq    int64  `json:"prompt_seq"`
			ToSeq        int64  `json:"to_seq"`
			Conversation bool   `json:"conversation"`
		}
		if json.Unmarshal([]byte(payload), &p) != nil {
			continue
		}
		switch kind {
		case kindRewound:
			for p.Conversation && len(out) > 0 && out[len(out)-1].seq >= p.ToSeq {
				out = out[:len(out)-1]
			}
		case kindConfirmed:
			for _, u := range unsure {
				if u.seq == p.PromptSeq {
					out = append(out, u)
				}
			}
		default:
			e.text = p.Text
			if p.Unconfirmed {
				unsure = append(unsure, e)
			} else {
				out = append(out, e)
			}
		}
	}
	return out, rows.Err()
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return strings.TrimSpace(line)
}

// place finds a prompt in a conversation, and how many later ones begin with the same line,
// which is all that the agent's menu shows of them.
func place(prompts []promptEntry, seq int64) (p promptEntry, skip int, ok bool) {
	for i, e := range prompts {
		if e.seq != seq {
			continue
		}
		for _, later := range prompts[i+1:] {
			if samePrompt(firstLine(later.text), firstLine(e.text)) && (plain(firstLine(e.text)) != "" || firstLine(later.text) == firstLine(e.text)) {
				skip++
			}
		}
		return e, skip, true
	}
	return promptEntry{}, 0, false
}

func (s *Service) eventAt(ctx context.Context, id string, seq int64) (kind string, payload json.RawMessage, ts int64, err error) {
	var raw string
	err = s.cfg.DB.QueryRowContext(ctx, `SELECT kind, payload, ts FROM session_events WHERE session_id = ? AND seq = ?`, id, seq).
		Scan(&kind, &raw, &ts)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, 0, errNoPrompt
	}
	if err != nil {
		return "", nil, 0, fmt.Errorf("session: read an event: %w", err)
	}
	return kind, json.RawMessage(raw), ts, nil
}

// snapshotPrompt keeps the files of an isolated session as they are when a prompt reaches
// the agent. The agent waits meanwhile. A snapshot that takes too long is given up.
func (s *Service) snapshotPrompt(ctx context.Context, v Session, seq int64) {
	if !v.Isolated || v.Workdir == "" || s.cfg.Worktrees == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, snapshotWait)
	defer cancel()
	commit, err := s.cfg.Worktrees.Snapshot(ctx, v.Workdir)
	if err == nil {
		err = s.cfg.Worktrees.KeepSnapshot(ctx, v.Workdir, seq, commit)
	}
	if err != nil {
		s.log.Warn("the files before a prompt were not kept", "session_id", v.ID, "seq", seq, "error", err)
	}
}

// landingIn says whether the newest landing of a session is in one of states, and since when
// one has landed after the time ts.
func (s *Service) landingIn(ctx context.Context, id string, states ...string) (bool, error) {
	l, err := s.landing(ctx, id)
	if err != nil || l == nil {
		return false, err
	}
	for _, st := range states {
		if l.State == st {
			return true, nil
		}
	}
	return false, nil
}

// notLanding refuses while a landing works on the files of the session.
func (s *Service) notLanding(ctx context.Context, id string) error {
	busy, err := s.landingIn(ctx, id, "rebasing", "checking", "pushing")
	if err == nil && busy {
		err = errLanding
	}
	return err
}

func (s *Service) landedSince(ctx context.Context, id string, ts int64) (bool, error) {
	var n int
	if err := s.cfg.DB.QueryRowContext(ctx, `SELECT count(*) FROM landings WHERE session_id = ? AND state = 'landed' AND updated_at >= ?`,
		id, ts).Scan(&n); err != nil {
		return false, fmt.Errorf("session: read the landings: %w", err)
	}
	return n > 0, nil
}

// Rewind takes a session that waits for input back to just before the prompt with the number
// seq: the conversation, the files, or both. With the number of a rewound event it undoes the
// files of that rewind. When it refuses, nothing was changed, except for errHalfway.
func (s *Service) Rewind(ctx context.Context, id string, seq int64, conversation, files bool) (v Session, changed int, err error) {
	if !s.cfg.Features.On(feature.Sessions) {
		return Session{}, 0, errUnavailable
	}
	if !conversation && !files {
		return Session{}, 0, errNothingToDo
	}
	r, v, err := s.liveRun(ctx, id)
	if err != nil {
		return v, 0, err
	}
	if v.State != StateAwaitingInput || s.inBackground(id) {
		return v, 0, errTurnRuns
	}
	if err := s.notLanding(ctx, id); err != nil {
		return v, 0, err
	}
	kind, _, ts, err := s.eventAt(ctx, id, seq)
	if err != nil {
		return v, 0, err
	}
	var prompt promptEntry
	var skip int
	switch {
	case kind == kindRewound:
		if conversation {
			return v, 0, errOnlyFiles
		}
	case kind != "user_prompt":
		return v, 0, errNoPrompt
	case conversation:
		prompts, err := s.conversation(ctx, id, 0)
		if err != nil {
			return v, 0, err
		}
		var ok bool
		if prompt, skip, ok = place(prompts, seq); !ok {
			return v, 0, errGonePrompt
		}
	}

	// Nobody types while the files and the conversation change.
	ctx = context.WithoutCancel(ctx)
	r.typing.Lock()
	defer r.typing.Unlock()
	if v, err = s.Get(ctx, id); err != nil {
		return v, 0, err
	}
	if v.State != StateAwaitingInput || !s.alive(r) {
		return v, 0, errTurnRuns
	}
	var now, to string
	if files {
		if !v.Isolated {
			return v, 0, errMainFiles
		}
		if landed, err := s.landedSince(ctx, id, ts); err != nil {
			return v, 0, err
		} else if landed {
			return v, 0, errLandedSince
		}
		if to, err = s.cfg.Worktrees.SnapshotOf(ctx, v.Workdir, seq); err != nil {
			return v, 0, err
		}
		if now, err = s.cfg.Worktrees.Snapshot(ctx, v.Workdir); err != nil {
			return v, 0, s.stepError(id, err, "The present files could not be kept, so nothing was changed.")
		}
		if err := s.cfg.Worktrees.CanRestore(ctx, v.Workdir, now, to); err != nil {
			return v, 0, s.stepError(id, err, "The files cannot go back to that moment.")
		}
	}
	if conversation {
		if err := s.walk(ctx, r, r.adapter.RewindDialog(prompt.text, skip)); err != nil {
			s.log.Warn("a conversation was not taken back", "session_id", id, "error", err)
			return v, 0, errDialogFailed
		}
	}
	filesDone := files
	if files {
		if changed, err = s.cfg.Worktrees.Restore(ctx, v.Workdir, now, to); err != nil {
			s.log.Warn("the files of a session were not taken back", "session_id", id, "error", err)
			if !conversation {
				return v, 0, s.stepError(id, err, "The files cannot go back to that moment.")
			}
			filesDone = false
		}
	}
	if conversation || filesDone {
		payload, err := json.Marshal(map[string]any{"to_seq": seq, "conversation": conversation, "files": filesDone, "files_changed": changed})
		if err != nil {
			return v, 0, errEventPayload
		}
		at, err := s.Append(context.WithValue(ctx, ownEvent{}, true), id, agent.Event{Kind: kindRewound, Payload: payload})
		if err != nil {
			return v, changed, err
		}
		if filesDone {
			if err := s.cfg.Worktrees.KeepSnapshot(ctx, v.Workdir, at, now); err != nil {
				s.log.Warn("the files before a rewind were not kept", "session_id", id, "error", err)
			}
		}
	}
	if files && !filesDone {
		return v, 0, errHalfway
	}
	v, err = s.Get(ctx, id)
	return v, changed, err
}

// settle takes the conversation of an agent that has just started back to where the session
// is, when a rewind or a copy from an earlier prompt was the last thing that happened to it.
func (s *Service) settle(ctx context.Context, r *run) error {
	prompt, skip, due, err := s.settlePoint(ctx, r.id)
	if err != nil || !due {
		return err
	}
	r.typing.Lock()
	defer r.typing.Unlock()
	return s.walk(ctx, r, r.adapter.RewindDialog(prompt.text, skip))
}

func (s *Service) settlePoint(ctx context.Context, id string) (prompt promptEntry, skip int, due bool, err error) {
	var seq, ts int64
	var kind, raw string
	// An unconfirmed prompt never reached the agent, and a rewind of files alone moved nothing.
	err = s.cfg.DB.QueryRowContext(ctx, `SELECT seq, ts, kind, payload FROM session_events WHERE session_id = ? AND (
			kind = ? OR kind = 'user_prompt' AND json_extract(payload, '$.unconfirmed') IS NULL
			OR kind = ? AND json_extract(payload, '$.conversation')
			OR kind = ?)
		ORDER BY seq DESC LIMIT 1`, id, kindForked, kindRewound, kindConfirmed).Scan(&seq, &ts, &kind, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return promptEntry{}, 0, false, nil
	}
	if err != nil {
		return promptEntry{}, 0, false, fmt.Errorf("session: read where the conversation is: %w", err)
	}
	var p struct {
		ToSeq     int64  `json:"to_seq"`
		SessionID string `json:"session_id"`
		Seq       *int64 `json:"seq"`
	}
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return promptEntry{}, 0, false, errEventPayload
	}
	var prompts []promptEntry
	target := p.ToSeq
	switch kind {
	case kindRewound:
		prompts, err = s.conversation(ctx, id, seq)
	case kindForked:
		if prompts, err = s.conversation(ctx, p.SessionID, 0); err != nil {
			break
		}
		// The original may have gone on since the copy was made.
		target = 0
		for _, e := range prompts {
			if p.Seq != nil && e.seq >= *p.Seq || p.Seq == nil && e.ts > ts {
				target = e.seq
				break
			}
		}
		if target == 0 {
			return promptEntry{}, 0, false, nil
		}
	default:
		return promptEntry{}, 0, false, nil
	}
	if err != nil {
		return promptEntry{}, 0, false, err
	}
	prompt, skip, due = place(prompts, target)
	if !due {
		return promptEntry{}, 0, false, errGonePrompt
	}
	return prompt, skip, true, nil
}

// settled waits until the agent of r has started and takes its conversation to where the
// session is. An agent that cannot get there is stopped: it would go on from the wrong place.
func (s *Service) settled(r *run) bool {
	if !s.awaitStart(r) {
		return false
	}
	if err := s.settle(r.ctx, r); err != nil && r.ctx.Err() == nil {
		s.log.Warn("the conversation of a session could not be taken back after a start", "session_id", r.id, "error", err)
		return false
	}
	return r.ctx.Err() == nil
}

const unsettledReason = "The conversation could not be taken back to where it was. Resume to try again."

// prompted says whether the agent has a conversation of its own for this session. Without
// one it cannot be resumed, only started.
func (s *Service) prompted(ctx context.Context, id string) (bool, error) {
	var n int
	if err := s.cfg.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM session_events WHERE session_id = ? AND (kind = ? OR
		kind = 'user_prompt' AND json_extract(payload, '$.unconfirmed') IS NULL))`, id, kindConfirmed).Scan(&n); err != nil {
		return false, fmt.Errorf("session: read the prompts: %w", err)
	}
	return n > 0, nil
}

// forkPlan is what a new session is copied from.
type forkPlan struct {
	from     Session
	seq      *int64 // the prompt before which the copy starts; nil: the present
	snapshot string
}

// Fork starts a copy of a session, in a worktree and on a branch of its own.
func (s *Service) Fork(ctx context.Context, id string, seq *int64, name, prompt, byDevice string) (Session, error) {
	if !s.cfg.Features.On(feature.Sessions) {
		return Session{}, errUnavailable
	}
	v, err := s.Get(ctx, id)
	if err != nil {
		return Session{}, err
	}
	if v.EndReason == EndReasonConfiguration {
		return Session{}, errNothingYet
	}
	if v.State == StateStarting || v.State == StateWorking || v.State == StateAwaitingApproval {
		return Session{}, errTurnRuns
	}
	if err := s.notLanding(ctx, id); err != nil {
		return Session{}, err
	}
	prompts, err := s.conversation(ctx, id, 0)
	if err != nil {
		return Session{}, err
	}
	if len(prompts) == 0 {
		return Session{}, errNothingYet
	}
	if v.Workdir == "" {
		return Session{}, errFolderGone
	}
	plan := &forkPlan{from: v, seq: seq}
	if seq == nil {
		if plan.snapshot, err = s.cfg.Worktrees.Snapshot(ctx, v.Workdir); err != nil {
			return Session{}, s.stepError(id, err, "The files of this session could not be read.")
		}
	} else {
		if _, _, ok := place(prompts, *seq); !ok {
			return Session{}, errGonePrompt
		}
		if plan.snapshot, err = s.cfg.Worktrees.SnapshotOf(ctx, v.Workdir, *seq); err != nil {
			return Session{}, err
		}
	}
	return s.Start(ctx, StartRequest{
		ProjectID: v.ProjectID, MemberID: v.MemberID, Agent: v.Agent, Name: name, Prompt: prompt, ByDevice: byDevice,
		PermissionMode: launchMode(v), Model: v.Model, Effort: v.Effort, Isolated: true, fork: plan,
	})
}

// noteFork stores the first event of a copy.
func (s *Service) noteFork(ctx context.Context, id string, plan *forkPlan) error {
	payload, err := json.Marshal(map[string]any{"session_id": plan.from.ID, "name": plan.from.Name, "seq": plan.seq})
	if err != nil {
		return errEventPayload
	}
	_, err = s.Append(context.WithValue(ctx, ownEvent{}, true), id, agent.Event{Kind: kindForked, Payload: payload})
	return err
}

// Changes says what git.changes compares for a root of a project: the checkout, and two
// commits of which the second holds the files as they are now. since, when not nil, is the
// prompt after which the changes count.
func (s *Service) Changes(ctx context.Context, projectID, root string, since *int64) (dir, from, to string, err error) {
	project, err := s.loadProject(ctx, projectID)
	if err != nil {
		return "", "", "", err
	}
	tree := worktree.Tree{Dir: project.Dir}
	isolated := false
	if root != "main" {
		v, err := s.Get(ctx, root)
		if err != nil {
			return "", "", "", err
		}
		if v.ProjectID != projectID {
			return "", "", "", errNoSession
		}
		if v.Workdir == "" {
			return "", "", "", errFolderGone
		}
		tree, isolated = worktree.Tree{Dir: v.Workdir, Branch: v.Branch, BaseBranch: v.BaseBranch, BaseCommit: v.BaseCommit}, v.Isolated
	}
	if to, err = s.cfg.Worktrees.Snapshot(ctx, tree.Dir); err != nil {
		return "", "", "", s.stepError(root, err, "The files could not be read.")
	}
	switch {
	case since != nil && !isolated:
		return "", "", "", errMainFiles
	case since != nil:
		from, err = s.cfg.Worktrees.SnapshotOf(ctx, tree.Dir, *since)
	case isolated:
		from, err = s.cfg.Worktrees.Base(ctx, tree)
	default:
		from = to + "^1" // what is checked out
	}
	return tree.Dir, from, to, err
}

type rewindResult struct {
	Session      sessionView `json:"session"`
	FilesChanged int         `json:"files_changed"`
}

func (s *Service) handleRewind(ctx context.Context, req *rpc.Request) (any, error) {
	v, _, err := s.target(ctx, req, itsMember)
	if err != nil {
		return nil, err
	}
	var p struct {
		Seq          int64 `json:"seq"`
		Conversation bool  `json:"conversation"`
		Files        bool  `json:"files"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, errParams
	}
	v, changed, err := s.Rewind(ctx, v.ID, p.Seq, p.Conversation, p.Files)
	if err != nil {
		return nil, err
	}
	out, err := s.view(ctx, v)
	if err != nil {
		return nil, err
	}
	return rewindResult{out, changed}, nil
}

func (s *Service) handleFork(ctx context.Context, req *rpc.Request) (any, error) {
	v, c, err := s.target(ctx, req, itsMember)
	if err != nil {
		return nil, err
	}
	var p struct {
		Seq    *int64  `json:"seq"`
		Name   string  `json:"name"`
		Prompt *string `json:"prompt"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, errParams
	}
	device, err := s.callerDevice(ctx, c)
	if err != nil {
		return nil, err
	}
	prompt := ""
	if p.Prompt != nil {
		prompt = *p.Prompt
	}
	v, err = s.Fork(ctx, v.ID, p.Seq, p.Name, prompt, device)
	if err != nil {
		return nil, err
	}
	out, err := s.view(ctx, v)
	if err != nil {
		return nil, err
	}
	return struct {
		Session sessionView `json:"session"`
	}{out}, nil
}
