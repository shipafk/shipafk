// The project's check command on the rebased code.
package landing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/project"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/worktree"
)

const (
	maxCheckLog   = 20 << 20 // of one log file
	checkLogKept  = 30 * 24 * time.Hour
	checkPipeWait = 2 * time.Second // how long the output pipe may stay open after the shell ended
	checkTail     = 4096            // characters of the output that the detail keeps
	// checkTailKept is what is held of the output for the tail. It is far more than the tail,
	// so that a secret is masked whole before the tail is cut.
	checkTailKept = 128 << 10
	maxCheckLine  = 256 << 10 // a longer line is not logged, because it cannot be masked in parts
)

const (
	logCutText        = "\nThe rest of the output was not kept.\n"
	logLongLineText   = "[A line was too long and is not shown.]\n"
	logUnmaskedText   = "[Some output could not be masked and is not shown.]\n"
	noChecksText      = "No checks configured"
	checksChangedText = "The checks changed files."
	agentWorkedText   = "The agent worked in this session while the checks ran, so nothing was landed. Its changes are still there."
	noCheckShellText  = "The checks did not run, because the shell set in the project file is not available on this server."
	noCheckStartText  = "The checks did not run, because the shell could not be started."
)

var errTreeNotClean = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "The worktree is not clean."}

// checkState is what the checks hold.
type checkState struct{}

// The type holds nothing yet.
var _ = func(s *Service) any { return &s.checkState }

// checkResult is how the check command ended.
type checkResult struct {
	exitCode *int   // nil when there is none
	tail     string // masked
	failure  string // "" when the command passed
}

// check runs the project's check command in the worktree of l. When it passes the entry goes
// on. When it does not, the rebase is undone and the entry is checks_failed; while the undo
// fails, the entry stays in checking.
func (s *Service) check(ctx context.Context, l Landing) (step, error) {
	s.purgeCheckLogs()
	sess, err := s.cfg.Sessions.Get(ctx, l.SessionID)
	if err != nil {
		return stop, err
	}
	// A missing worktree would read as a project without checks.
	if info, err := os.Stat(sess.Workdir); err != nil || !info.IsDir() {
		return stop, errors.New("landing: the worktree of the session is not there")
	}
	// Read after the rebase, so a session can change its own checks.
	settings := project.LoadSettings(sess.Workdir, s.cfg.Logger)
	if settings.Check == "" {
		if err := s.rememberChecked(ctx, l, sess); err != nil {
			return stop, err
		}
		detail := l.Detail
		detail.ExitCode, detail.LogTail, detail.Reason = nil, "", noChecksText
		if err := s.move(ctx, l.ID, StateChecking, StateChecking, detail); err != nil {
			return stop, err
		}
		return next, nil
	}

	runner, err := s.cfg.Git.Runner(ctx, sess.MemberID)
	if err != nil {
		return stop, err
	}
	head, changes, err := treeState(ctx, runner, sess.Workdir)
	if err != nil {
		return stop, err
	}
	// What is changed already is not the checks' to restore.
	if changes {
		return stop, errTreeNotClean
	}
	env, err := s.cfg.Env.MemberEnv(ctx, sess.MemberID)
	if err != nil {
		return stop, err
	}

	res, runErr := s.runCheck(ctx, l, sess.MemberID, sess.Workdir, settings, env)
	// What the agent did meanwhile is not the checks' to undo.
	if worked, err := s.workedSince(context.WithoutCancel(ctx), sess); err != nil {
		return stop, errors.Join(runErr, err)
	} else if worked {
		detail := l.Detail
		detail.Reason = agentWorkedText
		err := s.move(context.WithoutCancel(ctx), l.ID, StateChecking, StateNeedsAttention, detail)
		if errors.Is(err, errMoved) {
			err = nil
		}
		return stop, errors.Join(runErr, err)
	}
	// Also after a cancel, which has to leave the worktree clean.
	changed, restoreErr := restoreTree(context.WithoutCancel(ctx), runner, sess.Workdir, head)
	if err := errors.Join(runErr, restoreErr); err != nil {
		return stop, err
	}
	if res.failure == "" && !changed {
		s.setChecked(l.ID, head)
		return next, nil
	}
	if err := ctx.Err(); err != nil {
		return stop, err
	}

	detail := l.Detail
	detail.ExitCode, detail.LogTail, detail.Reason = res.exitCode, res.tail, res.failure
	if detail.Reason == "" {
		detail.Reason = checksChangedText
	}
	// checks_failed holds no slot and keeps no saved commit, so the rebase is undone first.
	l.State = StateChecking
	_ = s.leave(context.WithoutCancel(ctx), l, StateChecksFailed, detail) // logged and tried again there
	return stop, nil
}

// workedSince says whether the agent of a session has done anything since sess was read. An
// idle session gets no events.
func (s *Service) workedSince(ctx context.Context, sess session.Session) (bool, error) {
	now, err := s.cfg.Sessions.Get(ctx, sess.ID)
	if err != nil {
		return false, err
	}
	busy := func(st session.State) bool {
		return st == session.StateWorking || st == session.StateAwaitingApproval
	}
	return now.LastSeq != sess.LastSeq || busy(now.State) && !busy(sess.State), nil
}

func (s *Service) setChecked(landingID, commit string) {
	s.mergeMu.Lock()
	defer s.mergeMu.Unlock()
	if s.checked == nil {
		s.checked = map[string]string{}
	}
	s.checked[landingID] = commit
}

// rememberChecked is setChecked for a project without checks.
func (s *Service) rememberChecked(ctx context.Context, l Landing, sess session.Session) error {
	runner, err := s.cfg.Git.Runner(ctx, sess.MemberID)
	if err != nil {
		return err
	}
	head, err := runner.RevParse(ctx, sess.Workdir, "HEAD")
	if err != nil {
		return fmt.Errorf("landing: read the commit of the worktree: %w", err)
	}
	s.setChecked(l.ID, strings.TrimSpace(head))
	return nil
}

// treeState returns the commit that is checked out in dir and whether a tracked file is
// changed. A submodule that is not checked out at its recorded commit does not count: a
// rebase leaves it like that.
func treeState(ctx context.Context, runner *git.Runner, dir string) (head string, changes bool, err error) {
	head, err = runner.RevParse(ctx, dir, "HEAD")
	if err != nil {
		return "", false, fmt.Errorf("landing: read the commit of the worktree: %w", err)
	}
	res, err := runner.Run(ctx, git.Cmd{Dir: dir, Sub: "status", ReadOnly: true,
		Args: []string{"--porcelain", "-z", "--untracked-files=no", "--ignore-submodules=all"}})
	if err != nil {
		return "", false, fmt.Errorf("landing: read the state of the worktree: %w", err)
	}
	return head, len(res.Stdout) > 0, nil
}

// restoreTree puts the tracked files of dir back and reports whether the checks changed them
// or made a commit. It moves no branch: a commit of the checks is dropped when the rebase is
// undone.
func restoreTree(ctx context.Context, runner *git.Runner, dir, head string) (changed bool, err error) {
	now, changes, err := treeState(ctx, runner, dir)
	if err != nil {
		return false, err
	}
	if changes {
		if _, err := runner.Run(ctx, git.Cmd{Dir: dir, Sub: "reset", Args: []string{"-q", "--hard", "HEAD"}}); err != nil {
			return true, fmt.Errorf("landing: restore the files the checks changed: %w", err)
		}
	}
	return changes || now != head, nil
}

// checkLogDir is the folder of the check logs.
func (s *Service) checkLogDir() string { return filepath.Join(s.cfg.DataDir, "logs", "landing") }

// openCheckLog makes the empty log file of a landing.
func (s *Service) openCheckLog(landingID string) (*os.File, error) {
	if s.cfg.DataDir == "" {
		return nil, errors.New("landing: there is no data directory")
	}
	// The folder and the file are the daemon's own. A link in the place of either is
	// removed, never written through.
	if isLink(s.checkLogDir()) {
		if err := os.Remove(s.checkLogDir()); err != nil {
			return nil, fmt.Errorf("landing: remove a link in place of the log folder: %w", err)
		}
	}
	if err := os.MkdirAll(s.checkLogDir(), 0o700); err != nil {
		return nil, fmt.Errorf("landing: make the log folder: %w", err)
	}
	name := filepath.Join(s.checkLogDir(), landingID+".log")
	if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("landing: remove the old log file: %w", err)
	}
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("landing: make the log file: %w", err)
	}
	return f, nil
}

// isLink reports a symlink, or on Windows a junction, at name.
func isLink(name string) bool {
	info, err := os.Lstat(name)
	return err == nil && info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0
}

// purgeCheckLogs removes the logs that were last written more than 30 days ago.
func (s *Service) purgeCheckLogs() {
	if s.cfg.DataDir == "" || isLink(s.checkLogDir()) {
		return
	}
	entries, err := os.ReadDir(s.checkLogDir())
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.cfg.Logger.Warn("the check logs were not cleaned", "error", err)
		}
		return
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || filepath.Ext(e.Name()) != ".log" {
			continue
		}
		info, err := e.Info()
		if err != nil || s.cfg.Clock.Now().Sub(info.ModTime()) <= checkLogKept {
			continue
		}
		err = os.Remove(filepath.Join(s.checkLogDir(), e.Name()))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			s.cfg.Logger.Warn("a check log was not removed", "error", err)
		}
	}
}

// runCheck runs the check command in dir without a terminal and writes its output, masked, to
// the log of the landing. An error means that there is no log file or that ctx ended; a
// command that failed is in the result. The output goes nowhere else but, masked too, into
// the tail.
func (s *Service) runCheck(ctx context.Context, l Landing, memberID, dir string, settings project.Settings, env agent.Env) (checkResult, error) {
	file, err := s.openCheckLog(l.ID)
	if err != nil {
		return checkResult{}, err
	}
	defer file.Close()

	// No other shell stands in for the project's one: the checks then count as failed.
	shell, err := worktree.ResolveProjectShell(runtime.GOOS, settings.Shell, terminal.Lookups{})
	if err != nil {
		return checkResult{failure: noCheckShellText}, nil
	}
	cmd := exec.Command(shell.Path, checkArgs(runtime.GOOS, shell, settings.Check)...)
	cmd.Dir = dir
	cmd.Env = checkEnv(shell, env)
	out := newCheckOutput(file, maxCheckLog, s.checkMask(ctx, l.ProjectID, memberID))
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = checkPipeWait
	setCommandLine(cmd, shell, settings.Check)

	tr, err := startTree(cmd)
	if err != nil {
		return checkResult{failure: noCheckStartText}, nil
	}
	// Nothing the command started outlives this call.
	defer tr.close()
	defer tr.kill()
	timer := s.cfg.Clock.NewTimer(settings.CheckTimeout)
	defer timer.Stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cmd.Wait() // the exit code is read from ProcessState
	}()

	timedOut := false
	select {
	case <-done:
	case <-timer.C():
		tr.kill()
		<-done
		timedOut = true
	case <-ctx.Done():
		tr.kill()
		<-done
		out.finish()
		return checkResult{}, ctx.Err()
	}
	out.finish()

	var res checkResult
	code := -1
	if cmd.ProcessState != nil {
		code = cmd.ProcessState.ExitCode()
	}
	switch {
	case timedOut:
		res.failure = fmt.Sprintf("The checks were stopped, because they ran for more than %d seconds.",
			int(settings.CheckTimeout/time.Second))
	case code == 0:
		res.exitCode = &code
		// Shown only when the checks changed files.
	case code < 0:
		res.failure = "The checks were stopped before they ended."
	default:
		res.exitCode = &code
		res.failure = fmt.Sprintf("The checks failed with exit code %d.", code)
	}
	res.tail = s.maskedTail(ctx, l.ProjectID, memberID, out.end)
	return res, nil
}

// maskedTail is the last 4,096 characters of the output with the secrets masked. It is ""
// when the output cannot be masked. It masks before it cuts, so no part of a secret stays at
// the start of the tail.
func (s *Service) maskedTail(ctx context.Context, projectID, memberID string, output []byte) string {
	raw, err := json.Marshal(strings.ToValidUTF8(string(output), string(utf8.RuneError)))
	if err != nil {
		return ""
	}
	var text string
	if json.Unmarshal(s.cfg.Masker.Mask(ctx, projectID, memberID, raw), &text) != nil {
		return ""
	}
	start := len(text)
	for n := 0; n < checkTail && start > 0; n++ {
		_, size := utf8.DecodeLastRuneInString(text[:start])
		start -= size
	}
	return text[start:]
}

// checkMask returns the function that masks what goes into a check log. What cannot be masked
// becomes a note, never the text itself.
func (s *Service) checkMask(ctx context.Context, projectID, memberID string) func([]byte) []byte {
	mask := func(p []byte) []byte {
		raw, err := json.Marshal(string(p))
		if err != nil {
			return []byte(logUnmaskedText)
		}
		var text *string
		if json.Unmarshal(s.cfg.Masker.Mask(ctx, projectID, memberID, raw), &text) != nil || text == nil {
			return []byte(logUnmaskedText)
		}
		return []byte(*text)
	}
	// Asks the sources now, so that their answer is there at the first line.
	mask(nil)
	return mask
}

// checkOutput writes the start of the output to the log, masked line by line and up to its
// limit, and keeps the end in memory as it came.
type checkOutput struct {
	log      io.Writer
	mask     func([]byte) []byte
	room     int    // bytes, masked text and notes, that the log still takes
	partial  []byte // the line that has not ended yet, not masked
	skipping bool   // inside a line that is too long
	cut      bool
	end      []byte // not masked
}

func newCheckOutput(log io.Writer, limit int, mask func([]byte) []byte) *checkOutput {
	return &checkOutput{log: log, mask: mask, room: limit - len(logCutText)}
}

// Write never fails: a full disk must not decide how the checks ended.
func (o *checkOutput) Write(p []byte) (int, error) {
	o.addLines(p)
	o.end = append(o.end, p...)
	if len(o.end) > 2*checkTailKept {
		o.end = append(o.end[:0], o.end[len(o.end)-checkTailKept:]...)
	}
	return len(p), nil
}

// addLines logs the lines that end in p and holds back the one that does not, so that a
// secret split over two writes is masked whole. A carriage return ends a line too.
func (o *checkOutput) addLines(p []byte) {
	var lines []byte // ended, not logged yet
	for len(p) > 0 && o.room > 0 {
		part, ended := p, false
		if i := bytes.IndexAny(p, "\r\n"); i >= 0 {
			part, ended = p[:i+1], true
		}
		p = p[len(part):]
		switch {
		case o.skipping:
		case len(o.partial)+len(part) > maxCheckLine:
			o.logMasked(lines)
			o.append([]byte(logLongLineText))
			lines, o.partial, o.skipping = nil, nil, true
		default:
			o.partial = append(o.partial, part...)
		}
		if ended {
			lines = append(lines, o.partial...)
			o.partial, o.skipping = o.partial[:0], false
		}
	}
	o.logMasked(lines)
	if o.room <= 0 {
		// Nothing more is masked or held for a full log.
		o.cut = o.cut || len(p)+len(o.partial) > 0
		o.partial = nil
	}
}

// logMasked masks p, which holds whole lines, and logs it.
func (o *checkOutput) logMasked(p []byte) {
	if len(p) == 0 {
		return
	}
	if o.room <= 0 {
		o.cut = true
		return
	}
	o.append(o.mask(p))
}

// append logs masked text or a note. The limit cuts after the masking, so no part of a secret
// is left at the cut.
func (o *checkOutput) append(p []byte) {
	n := min(len(p), o.room)
	if n > 0 {
		_, _ = o.log.Write(p[:n])
		o.room -= n
	}
	o.cut = o.cut || n < len(p)
}

// finish logs the last line, which has no end, and says in the log that output is missing.
func (o *checkOutput) finish() {
	o.logMasked(o.partial)
	o.partial = nil
	if o.cut {
		_, _ = io.WriteString(o.log, logCutText)
	}
}

// checkArgs returns the arguments that make the shell run script without a terminal.
func checkArgs(goos string, r terminal.Resolved, script string) []string {
	switch {
	case goos != "windows":
		return []string{"-c", script}
	case r.ID == "cmd":
		return nil // setCommandLine writes the command line, which cmd reads in its own way
	case r.ID == "git-bash":
		return []string{"--login", "-c", script} // r.Args is for an interactive terminal
	case r.ID == "pwsh":
		// -Command ends with 1 for any failure; keep the code of the failed program.
		script += "\nif (-not $?) { if ($LASTEXITCODE) { exit $LASTEXITCODE }; exit 1 }"
		return []string{"-NoProfile", "-NonInteractive", "-Command", script}
	}
	return append(slices.Clone(r.Args), "--exec", "sh", "-c", script) // WSL
}

// checkEnv is the daemon's environment without the brand-prefixed variables, plus env.
func checkEnv(r terminal.Resolved, env []string) []string {
	var out []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, brand.EnvPrefix) {
			out = append(out, kv)
		}
	}
	out = append(out, env...) // the last entry of a name wins
	switch {
	case r.ID == "git-bash":
		out = append(out, "CHERE_INVOKING=1") // a login shell stays in the worktree
	case strings.HasPrefix(r.ID, "wsl:"):
		// Only the variables named in WSLENV reach the Linux side.
		var names []string
		if v := os.Getenv("WSLENV"); v != "" {
			names = append(names, v)
		}
		for _, kv := range env {
			if k, _, ok := strings.Cut(kv, "="); ok && k != "" && k != "WSLENV" {
				names = append(names, k+"/u")
			}
		}
		out = append(out, "WSLENV="+strings.Join(names, ":"))
	}
	return out
}

// FixPrompt is the text that asks the agent of l's session to fix failed checks. It is only
// returned: this package never sends it.
func (s *Service) FixPrompt(l Landing) string {
	var b strings.Builder
	b.WriteString("The checks failed when this branch was rebased onto the default branch. " +
		"Find the cause, fix it and commit the fix.\n")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if sess, err := s.cfg.Sessions.Get(ctx, l.SessionID); err == nil {
		if command := project.LoadSettings(sess.Workdir, s.cfg.Logger).Check; command != "" {
			fmt.Fprintf(&b, "\nCommand: %s\n", command)
		}
	}
	if l.Detail.ExitCode != nil {
		fmt.Fprintf(&b, "Exit code: %d\n", *l.Detail.ExitCode)
	}
	if l.Detail.Reason != "" {
		fmt.Fprintf(&b, "Result: %s\n", l.Detail.Reason)
	}
	if l.Detail.LogTail != "" {
		fmt.Fprintf(&b, "\nEnd of the output:\n%s\n", l.Detail.LogTail)
	}
	return b.String()
}
