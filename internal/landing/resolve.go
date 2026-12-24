// Conflicts: the session's agent resolves them and the session's member approves.
//
// The rebase is continued as soon as a resolution passes the checks here, so a rejected one
// is undone by abort, which puts the branch back where it was.
package landing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
)

const (
	resolveWait   = 30 * time.Minute // for the agent's turn
	resolveRounds = 5
	maxDiff       = 16 << 10 // of the diff as encoded JSON, so that a list of entries fits a frame
	maxResolved   = 16 << 20 // of one file or one git output
)

var (
	errNotOwner = &rpc.Error{Code: -32000, DataCode: "permission_denied", Message: "Only the member of this session can answer this."}
	errNoReview = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "This landing has no resolution to review."}
)

// resolveState is what a resolution holds.
type resolveState struct {
	listen sync.Once
	turnMu sync.Mutex
	turns  map[string]chan turnEnd // by session id
}

// turnEnd is an event that ends the wait for the agent.
type turnEnd struct {
	seq      int64
	finished bool
}

// Kept until the callers of these exist.
var _ = func(s *Service) []any {
	return []any{&s.resolveState, s.resolve, s.approve}
}

// resolve asks the agent of l's session to resolve the conflicts. It returns wait with the
// entry in awaiting_review, or stop with the entry in needs_attention and the rebase undone.
func (s *Service) resolve(ctx context.Context, l Landing) (step, error) {
	cur, err := s.get(ctx, l.ID)
	if err != nil || cur.State != StateConflict {
		return stop, err
	}
	v, err := s.cfg.Sessions.Get(ctx, cur.SessionID)
	if err != nil {
		return s.giveUp(ctx, cur, "The session could not be read.")
	}
	g, err := s.worktreeGit(v.Workdir)
	if err != nil {
		return s.giveUp(ctx, cur, "Git could not be started.")
	}
	files, err := g.unmerged(ctx)
	if err != nil || len(files) == 0 {
		return s.giveUp(ctx, cur, "The conflicting files could not be read.")
	}
	detail := cur.Detail
	detail.Files, detail.Diff, detail.DiffCut = files, "", false
	if err := s.move(ctx, cur.ID, StateConflict, StateResolving, detail); err != nil {
		return stop, err
	}
	cur.State, cur.Detail = StateResolving, detail

	var all []string
	var diff strings.Builder
	truncated := false
	for round := 1; ; round++ {
		if round > resolveRounds {
			return s.giveUp(ctx, cur, "The conflicts were not resolved after five rounds.")
		}
		all = append(all, files...)

		// What the worktree is at this stop, to compare the agent's work with.
		head, err := g.run(ctx, "rev-parse", "--verify", "HEAD")
		if err != nil {
			return s.giveUp(ctx, cur, "The rebase could not be read.")
		}
		automatic, err := g.run(ctx, "rev-parse", "--verify", "AUTO_MERGE")
		if err != nil {
			return s.giveUp(ctx, cur, "The automatic merge could not be read.")
		}
		untracked, err := g.untracked(ctx)
		if err != nil {
			return s.giveUp(ctx, cur, "The worktree could not be read.")
		}
		// Files the agent leaves without staging them are not part of the resolution.
		tidy := func() { s.trashNew(context.WithoutCancel(ctx), g, v.ProjectID, untracked) }

		if reason := s.askAgent(ctx, v.ID, files); reason != "" {
			if ctx.Err() != nil {
				// Whoever cancelled, or the next start, undoes the rebase. A cancel
				// also has to leave the worktree clean.
				if s.held(cur.ID) {
					tidy()
				}
				return stop, ctx.Err()
			}
			tidy()
			return s.giveUp(ctx, cur, reason)
		}
		// Someone else may have taken the entry over during the long wait.
		if now, err := s.get(ctx, cur.ID); err != nil || now.State != StateResolving {
			return stop, err
		}
		tidy()

		reason := g.checkResolution(ctx, head, files)
		if reason != "" {
			return s.giveUp(ctx, cur, reason)
		}
		if err := g.stage(ctx, files); err != nil {
			return s.giveUp(ctx, cur, "The resolved files could not be staged.")
		}
		res, err := g.exec(ctx, git.Cmd{Sub: "diff", Args: []string{"--cached", "--no-color", "--no-ext-diff", "--no-textconv",
			"--no-renames", "--src-prefix=a/", "--dst-prefix=b/", strings.TrimSpace(automatic), "--"}})
		if err != nil {
			return s.giveUp(ctx, cur, "The resolution could not be read.")
		}
		diff.Write(res.Stdout)
		truncated = truncated || res.StdoutTruncated

		name, email, err := s.cfg.Git.Identity(ctx, v.MemberID)
		if err != nil {
			return s.giveUp(ctx, cur, "The member's git identity could not be read.")
		}
		// The authors of the commits are kept by the rebase itself.
		_, continueErr := g.exec(ctx, git.Cmd{Sub: "rebase", Args: []string{"--continue"},
			Author: &git.Signature{Name: name, Email: email}})
		running, err := g.rebasing(ctx)
		if err != nil {
			return s.giveUp(ctx, cur, "The rebase could not be read.")
		}
		if continueErr == nil && !running {
			break
		}
		files, err = g.unmerged(ctx)
		if err != nil || !running || len(files) == 0 {
			return s.giveUp(ctx, cur, "The rebase could not be continued.")
		}
	}

	now, err := s.get(ctx, cur.ID)
	if err != nil || now.State != StateResolving {
		return stop, err
	}
	detail = now.Detail
	slices.Sort(all)
	detail.Files = slices.Compact(all)
	detail.Diff, detail.DiffCut = s.reviewDiff(ctx, v, diff.String())
	detail.DiffCut = detail.DiffCut || truncated
	if err := s.move(ctx, now.ID, StateResolving, StateAwaitingReview, detail); err != nil {
		return stop, err
	}
	return wait, nil
}

// approve takes the answer of the member memberID to the resolution of l. Only the member of
// the session may answer.
func (s *Service) approve(ctx context.Context, l Landing, memberID string, approve bool) (step, error) {
	v, err := s.cfg.Sessions.Get(ctx, l.SessionID)
	if err != nil {
		return stop, err
	}
	if memberID == "" || v.MemberID != memberID {
		return stop, errNotOwner
	}
	cur, err := s.get(ctx, l.ID)
	if err != nil {
		return stop, err
	}
	// An entry that is being cancelled or undone takes no answer any more.
	if cur.State != StateAwaitingReview || cur.SessionID != l.SessionID || s.held(cur.ID) {
		return stop, errNoReview
	}
	if !approve {
		return s.giveUp(ctx, cur, "The resolution was rejected.")
	}
	// Not beside an abort of this entry, or a cancel that has begun.
	u := s.leavingOf(cur.ID)
	u.mu.Lock()
	defer u.mu.Unlock()
	s.gate.Lock()
	defer s.gate.Unlock()
	if s.held(cur.ID) {
		return stop, errNoReview
	}
	if err := s.move(ctx, cur.ID, StateAwaitingReview, StateChecking, cur.Detail); err != nil {
		return stop, err
	}
	return next, nil
}

// giveUp undoes the rebase of l and moves it to needs_attention with reason, unless it has
// left the state of l meanwhile. While the undo fails, the entry stays as it is.
func (s *Service) giveUp(ctx context.Context, l Landing, reason string) (step, error) {
	ctx = context.WithoutCancel(ctx)
	cur, err := s.get(ctx, l.ID)
	if err != nil || cur.State != l.State {
		return stop, err
	}
	detail := cur.Detail
	detail.Reason = reason
	_ = s.leave(ctx, cur, StateNeedsAttention, detail) // logged and tried again there
	return stop, nil
}

// askAgent sends the prompt and waits for the end of the agent's turn. It returns "" when
// the turn finished, and otherwise why there is nothing to check.
func (s *Service) askAgent(ctx context.Context, sessionID string, files []string) string {
	v, err := s.cfg.Sessions.Get(ctx, sessionID)
	if err != nil {
		return "The session could not be read."
	}
	switch v.State {
	case session.StateParked, session.StateEnded, session.StateFailed:
		if _, err := s.cfg.Sessions.Resume(ctx, sessionID); err != nil {
			return "The session could not be resumed."
		}
	}

	ends := s.watchTurn(sessionID)
	defer s.unwatchTurn(sessionID)
	timer := s.cfg.Clock.NewTimer(resolveWait)
	defer timer.Stop()
	sent, err := s.cfg.Sessions.Prompt(ctx, sessionID, conflictPrompt(files), "")
	if err != nil {
		return "The agent could not be asked to resolve the conflicts."
	}
	for {
		select {
		case end := <-ends:
			switch {
			case end.seq <= sent: // of an earlier turn
			case end.finished:
				return ""
			default:
				return "The agent's turn failed."
			}
		case <-timer.C():
			return "The agent did not finish within 30 minutes."
		case <-ctx.Done():
			return "The landing was stopped."
		}
	}
}

// watchTurn returns where the ends of the session's turns arrive until unwatchTurn.
func (s *Service) watchTurn(sessionID string) <-chan turnEnd {
	s.listen.Do(func() { s.cfg.Sessions.OnEvent(s.turnEvent) })
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	if s.turns == nil {
		s.turns = map[string]chan turnEnd{}
	}
	ch := make(chan turnEnd, 16)
	s.turns[sessionID] = ch
	return ch
}

func (s *Service) unwatchTurn(sessionID string) {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	delete(s.turns, sessionID)
}

// turnEvent is the OnEvent callback. It never blocks.
func (s *Service) turnEvent(_ context.Context, v session.Session, seq int64, ev agent.Event) {
	switch ev.Kind {
	case "turn_finished", "turn_failed", "session_ended":
	default:
		return
	}
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	select {
	case s.turns[v.ID] <- turnEnd{seq: seq, finished: ev.Kind == "turn_finished"}:
	default: // nobody waits: a send to a nil channel is never ready
	}
}

// conflictPrompt is the one prompt of a resolution. It holds file names, quoted so that none
// can type anything else into the agent, and no file content.
func conflictPrompt(files []string) string {
	var b strings.Builder
	b.WriteString("A git rebase of this branch is in progress and has stopped with conflicts in these files:\n")
	for _, f := range files {
		b.WriteString("- " + strconv.Quote(f) + "\n")
	}
	b.WriteString("Resolve the conflict markers in these files, keeping what both sides meant to do, " +
		"and stage each file with git add, or with git rm if it should be deleted. " +
		"Do not run git rebase --continue, do not commit and do not push.")
	return b.String()
}

// reviewDiff is the diff as it is stored: masked, then cut at a line end to maxDiff. cut says
// that something is missing.
func (s *Service) reviewDiff(ctx context.Context, v session.Session, diff string) (string, bool) {
	raw, err := json.Marshal(strings.ToValidUTF8(diff, "\uFFFD"))
	if err != nil {
		return "", true
	}
	var masked *string
	if json.Unmarshal(s.cfg.Masker.Mask(ctx, v.ProjectID, v.MemberID, raw), &masked) != nil || masked == nil {
		return "", true // what cannot be masked is dropped
	}
	size, kept := 2, 0 // the quotes
	for line := range strings.SplitAfterSeq(*masked, "\n") {
		encoded, err := json.Marshal(line)
		if err != nil {
			return "", true
		}
		if size += len(encoded) - 2; size > maxDiff {
			return (*masked)[:kept], true
		}
		kept += len(line)
	}
	return *masked, false
}

// worktreeGit runs git in one worktree, with no hooks, no editor, no signing and no rerere.
type worktreeGit struct {
	runner *git.Runner
	dir    string
}

func (s *Service) worktreeGit(dir string) (worktreeGit, error) {
	runner, err := git.New(git.Options{
		MaxStdout: maxResolved,
		Logger:    s.cfg.Logger,
		Config: []git.ConfigPair{
			{Key: "core.editor", Value: ":"}, // git runs no program for ":"
			{Key: "core.hooksPath", Value: os.DevNull},
			{Key: "commit.gpgSign", Value: "false"},
			{Key: "rerere.enabled", Value: "false"},
		},
	})
	return worktreeGit{runner: runner, dir: dir}, err
}

func (g worktreeGit) exec(ctx context.Context, c git.Cmd) (git.Result, error) {
	c.Dir = g.dir
	return g.runner.Run(ctx, c)
}

func (g worktreeGit) run(ctx context.Context, sub string, args ...string) (string, error) {
	res, err := g.exec(ctx, git.Cmd{Sub: sub, Args: args})
	if err == nil && res.StdoutTruncated {
		err = errors.New("landing: git wrote too much")
	}
	return string(res.Stdout), err
}

// names runs a command that writes names ended by NUL.
func (g worktreeGit) names(ctx context.Context, sub string, args ...string) ([]string, error) {
	out, err := g.run(ctx, sub, args...)
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(out, "\x00"), "\x00"), nil
}

func (g worktreeGit) unmerged(ctx context.Context) ([]string, error) {
	return g.names(ctx, "diff", "--name-only", "-z", "--no-renames", "--diff-filter=U")
}

func (g worktreeGit) untracked(ctx context.Context) ([]string, error) {
	return g.names(ctx, "ls-files", "-z", "--others", "--exclude-standard")
}

func (g worktreeGit) rebasing(ctx context.Context) (bool, error) {
	for _, name := range []string{"rebase-merge", "rebase-apply"} {
		p, err := g.run(ctx, "rev-parse", "--git-path", name)
		if err != nil {
			return false, err
		}
		p = filepath.FromSlash(strings.TrimRight(p, "\r\n"))
		if !filepath.IsAbs(p) {
			p = filepath.Join(g.dir, p)
		}
		switch _, err := os.Stat(p); {
		case err == nil:
			return true, nil
		case !errors.Is(err, fs.ErrNotExist):
			return false, err
		}
	}
	return false, nil
}

// checkResolution returns "" when the rebase can be continued with what the agent left, and
// otherwise why not. head is the commit at which the rebase stopped.
func (g worktreeGit) checkResolution(ctx context.Context, head string, files []string) string {
	running, err := g.rebasing(ctx)
	if err != nil || !running {
		return "The rebase is no longer in progress."
	}
	if now, err := g.run(ctx, "rev-parse", "--verify", "HEAD"); err != nil || now != head {
		return "The agent changed the branch during the rebase."
	}
	if left, err := g.unmerged(ctx); err != nil || len(left) > 0 {
		return "The agent left files unresolved or unstaged."
	}
	for _, f := range files {
		marked, err := g.hasMarkers(ctx, f)
		if err != nil {
			return "A resolved file could not be checked."
		}
		if marked {
			return "The agent left conflict markers in the files."
		}
	}
	return ""
}

// hasMarkers says whether the file has a conflict marker line more often than either side of
// the conflict had it, so that a file that holds such lines of its own passes.
func (g worktreeGit) hasMarkers(ctx context.Context, name string) (bool, error) {
	root, err := os.OpenRoot(g.dir)
	if err != nil {
		return false, err
	}
	defer root.Close()
	info, err := root.Lstat(filepath.FromSlash(name))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return false, err
	}
	f, err := root.Open(filepath.FromSlash(name))
	if err != nil {
		return false, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxResolved+1))
	if err != nil {
		return false, err
	}
	if len(data) > maxResolved {
		return false, errors.New("landing: a resolved file is too large to check")
	}
	found := markerLines(string(data))
	if len(found) == 0 {
		return false, nil
	}
	sides := make([]map[string]int, 0, 2)
	for _, side := range []string{"HEAD", "REBASE_HEAD"} {
		// A side without the file has no lines of its own.
		text, err := g.run(ctx, "cat-file", "blob", side+":"+name)
		if _, missing := errors.AsType[*git.Error](err); err != nil && !missing {
			return false, err
		}
		sides = append(sides, markerLines(text))
	}
	for line, n := range found {
		if n > max(sides[0][line], sides[1][line]) {
			return true, nil
		}
	}
	return false, nil
}

// markerLines counts the lines of text that look like conflict markers.
func markerLines(text string) map[string]int {
	found := map[string]int{}
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSuffix(line, "\r")
		for _, m := range []string{"<<<<<<<", "|||||||", "=======", ">>>>>>>"} {
			if line == m || strings.HasPrefix(line, m+" ") {
				found[line]++
			}
		}
	}
	return found
}

// stage adds what the worktree has of files. A file the agent removed from the index has
// nothing left to add.
func (g worktreeGit) stage(ctx context.Context, files []string) error {
	literal := make([]string, len(files))
	for i, f := range files {
		literal[i] = ":(literal)" + f
	}
	indexed, err := g.names(ctx, "ls-files", append([]string{"-z", "--cached", "--"}, literal...)...)
	if err != nil || len(indexed) == 0 {
		return err
	}
	for i, f := range indexed {
		indexed[i] = ":(literal)" + f
	}
	_, err = g.run(ctx, "add", append([]string{"-A", "--"}, indexed...)...)
	return err
}

// trashNew moves the untracked files that were not there before to the trash, so that they
// can be got back and the worktree is clean.
func (s *Service) trashNew(ctx context.Context, g worktreeGit, projectID string, before []string) {
	now, err := g.untracked(ctx)
	if err != nil || s.cfg.DataDir == "" {
		return
	}
	trash := filepath.Join(s.cfg.DataDir, "trash", projectID)
	for _, name := range now {
		if slices.Contains(before, name) {
			continue
		}
		// The name starts with the time, by which the trash is purged.
		to := filepath.Join(trash, fmt.Sprintf("%d-%s-%s", s.cfg.Clock.Now().UnixMilli(), s.cfg.IDs.ULID(),
			path.Base(strings.TrimSuffix(name, "/"))))
		err := os.MkdirAll(trash, 0o700)
		if err == nil {
			err = os.Rename(filepath.Join(g.dir, filepath.FromSlash(name)), to)
		}
		if err != nil {
			s.cfg.Logger.Warn("a new file of a resolution was not moved to the trash", "error", err)
		}
	}
}
