package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/fs/confine"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/terminal"
)

const (
	maxIncludeSize = 10 << 20         // a larger file is not copied
	setupTimeout   = 15 * time.Minute // then the process tree of the setup command is killed
	setupPipeWait  = 2 * time.Second  // how long the output pipe may stay open after the shell ended
	tailLines      = 200
	tailChars      = 4096
	tailBytes      = tailChars * utf8.UTFMax // enough for tailChars characters of any width
	noExitCode     = -1
)

const (
	noShellText = "Setup did not run, because the shell set in the project file is not available on this server."
	noStartText = "Setup did not run, because the shell could not be started."
	timeoutText = "\nSetup was stopped, because it ran for more than 15 minutes."
)

// ResolveProjectShell resolves the shell of a project file on this system. The file is
// committed and shared by all systems, so on Windows "bash" means Git Bash.
func ResolveProjectShell(goos, shell string, lk terminal.Lookups) (terminal.Resolved, error) {
	if goos == "windows" && shell == "bash" {
		shell = "git-bash"
	}
	return terminal.ResolveShell(goos, shell, lk)
}

// Prepare copies the worktree_include files into a new worktree and runs the project's
// setup command with env. A setup command that fails gives a warning, not an error.
//
// The warning is "" or has one format: the first line is "exit <code>", and after the line
// break comes the log tail of at most 4,096 characters. The code is -1 when there is no
// exit code: the shell of the project file cannot be used or started (the tail then says
// so), or the command was stopped.
//
// An error means that a file could not be copied or that ctx ended.
func (s *Service) Prepare(ctx context.Context, p Project, t Tree, env []string) (warning string, err error) {
	if err := s.copyIncluded(ctx, p, t); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if p.Settings.Setup == "" {
		return "", nil
	}
	return s.setup(ctx, p, t, env)
}

// includeCopy is one run of the copy step.
type includeCopy struct {
	s        *Service
	from, to *confine.Root
	seen     map[string]bool // names already taken or reported
	found    []string
}

// skip writes the one log line of a file that is not copied.
func (c *includeCopy) skip(name, reason string) {
	c.s.log.Warn("worktree: file not copied", "path", name, "reason", reason)
}

// copyIncluded copies the files of the main checkout that match worktree_include and that
// git ignores.
func (s *Service) copyIncluded(ctx context.Context, p Project, t Tree) error {
	if len(p.Settings.WorktreeInclude) == 0 {
		return nil
	}
	from, err := confine.OpenRoot(p.Dir)
	if err != nil {
		return fmt.Errorf("worktree: opening the main checkout: %w", err)
	}
	defer from.Close()
	to, err := confine.OpenRoot(t.Dir)
	if err != nil {
		return fmt.Errorf("worktree: opening the worktree: %w", err)
	}
	defer to.Close()

	c := &includeCopy{s: s, from: from, to: to, seen: map[string]bool{}}
	for _, pattern := range p.Settings.WorktreeInclude {
		if err := c.match(ctx, "", strings.Split(path.Clean(pattern), "/")); err != nil {
			return err
		}
	}
	slices.Sort(c.found)
	for _, name := range c.found {
		if err := c.copy(ctx, p.Dir, name); err != nil {
			return err
		}
	}
	return nil
}

// match adds to found the files below dir that match parts, one pattern part per folder
// level. It never goes through a link or into .git or another repository.
func (c *includeCopy) match(ctx context.Context, dir string, parts []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := readDir(c.from, dir)
	if err != nil {
		if dir == "" {
			return fmt.Errorf("worktree: reading the main checkout: %w", err)
		}
		c.skip(dir, "the folder cannot be read")
		return nil
	}
	for _, e := range entries {
		if ok, _ := path.Match(parts[0], e.Name()); !ok || strings.EqualFold(e.Name(), ".git") {
			continue
		}
		name := path.Join(dir, e.Name())
		switch {
		// A Windows junction is reported as irregular.
		case e.Type()&(fs.ModeSymlink|fs.ModeIrregular) != 0:
			if !c.seen[name] {
				c.seen[name] = true
				c.skip(name, "it is a link")
			}
		case len(parts) > 1:
			if !e.IsDir() {
				continue
			}
			if _, err := c.from.Lstat(name + "/.git"); err == nil {
				continue // a submodule or another repository has its own ignore rules
			}
			if err := c.match(ctx, name, parts[1:]); err != nil {
				return err
			}
		case e.Type().IsRegular() && !c.seen[name]:
			c.seen[name] = true
			c.found = append(c.found, name)
		}
	}
	return nil
}

func readDir(r *confine.Root, name string) ([]fs.DirEntry, error) {
	f, err := r.OpenDir(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

// gitSays runs a read-only git command that answers with its exit status: 0 yes, 1 no.
func (s *Service) gitSays(ctx context.Context, dir, sub string, args ...string) (bool, error) {
	_, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: dir, Sub: sub, Args: args, ReadOnly: true})
	if ge, ok := errors.AsType[*git.Error](err); ok && ge.ExitCode == 1 {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("worktree: %w", err)
	}
	return true, nil
}

// copy copies one regular file of the main checkout, if git ignores it. It never
// overwrites a file of the worktree.
func (c *includeCopy) copy(ctx context.Context, mainDir, name string) error {
	// check-ignore does not report a tracked file, and it takes a plain path, not a pathspec.
	ignored, err := c.s.gitSays(ctx, mainDir, "check-ignore", "-q", "--", name)
	if err != nil {
		return err
	}
	if !ignored {
		tracked, err := c.s.gitSays(ctx, mainDir, "ls-files", "--error-unmatch", "--", ":(literal)"+name)
		if err != nil {
			return err
		}
		if tracked {
			c.skip(name, "it is tracked")
		}
		return nil
	}

	src, err := c.from.Open(name)
	if err != nil {
		c.skip(name, "it cannot be read")
		return nil
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		c.skip(name, "it cannot be read")
		return nil
	}
	if info.Size() > maxIncludeSize {
		c.skip(name, "it is larger than 10 MiB")
		return nil
	}

	// The folders of the worktree come from the base branch, where one may be a link or a file.
	parts := strings.Split(name, "/")
	for i := 1; i < len(parts); i++ {
		dir := strings.Join(parts[:i], "/")
		st, err := c.to.Lstat(dir)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := c.to.Mkdir(dir, 0o700); err != nil {
				return fmt.Errorf("worktree: creating a folder: %w", err)
			}
		case err != nil:
			return fmt.Errorf("worktree: reading the worktree: %w", err)
		case !st.IsDir():
			c.skip(name, "its folder in the worktree is not a folder")
			return nil
		}
	}

	dst, err := c.to.Create(name, 0o600)
	if errors.Is(err, fs.ErrExist) {
		c.skip(name, "it is already in the worktree")
		return nil
	}
	if err != nil {
		return fmt.Errorf("worktree: creating a file: %w", err)
	}
	// The limit holds also for a file that grows while it is read.
	n, err := io.Copy(dst, io.LimitReader(src, maxIncludeSize+1))
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err == nil && n <= maxIncludeSize {
		return nil
	}
	_ = c.to.Remove(name) // no part of a file stays
	if err != nil {
		return fmt.Errorf("worktree: copying a file: %w", err)
	}
	c.skip(name, "it is larger than 10 MiB")
	return nil
}

func setupWarning(code int, tail string) string {
	return "exit " + strconv.Itoa(code) + "\n" + tail
}

// setupArgs returns the arguments that make the shell run script without a terminal.
func setupArgs(goos string, r terminal.Resolved, script string) []string {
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

// setupEnv is the daemon's environment without the brand-prefixed variables, plus env.
func setupEnv(r terminal.Resolved, env []string) []string {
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

// setup runs the setup command in the worktree and reports how it ended. Its output is
// never logged.
func (s *Service) setup(ctx context.Context, p Project, t Tree, env []string) (string, error) {
	shell, err := ResolveProjectShell(runtime.GOOS, p.Settings.Shell, terminal.Lookups{})
	if err != nil {
		s.log.Warn("worktree: setup did not run", "key", "shell", "reason", "the shell is not available")
		return setupWarning(noExitCode, noShellText), nil
	}
	cmd := exec.Command(shell.Path, setupArgs(runtime.GOOS, shell, p.Settings.Setup)...)
	cmd.Dir = t.Dir
	cmd.Env = setupEnv(shell, env)
	out := &tailBuf{}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = setupPipeWait
	setCommandLine(cmd, shell, p.Settings.Setup)

	tr, err := startTree(cmd)
	if err != nil {
		s.log.Warn("worktree: setup did not run", "reason", "the shell could not be started")
		return setupWarning(noExitCode, noStartText), nil
	}
	// Nothing the command started outlives this call.
	defer tr.close()
	defer tr.kill()
	timer := s.cfg.Clock.NewTimer(setupTimeout)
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
		return "", ctx.Err()
	}

	code := noExitCode
	if cmd.ProcessState != nil && !timedOut {
		code = cmd.ProcessState.ExitCode()
	}
	if code == 0 {
		return "", nil
	}
	if timedOut {
		_, _ = out.Write([]byte(timeoutText))
	}
	return setupWarning(code, out.tail()), nil
}

// tailBuf keeps the end of what is written to it, so a chatty command cannot fill memory.
type tailBuf struct{ b []byte }

func (w *tailBuf) Write(p []byte) (int, error) {
	w.b = append(w.b, p...)
	if len(w.b) > 2*tailBytes {
		w.b = append(w.b[:0], w.b[len(w.b)-tailBytes:]...)
	}
	return len(p), nil
}

// tail is the last 200 lines, cut to the last 4,096 characters, as valid UTF-8.
func (w *tailBuf) tail() string {
	b := w.b
	end := len(bytes.TrimSuffix(b, []byte("\n")))
	for i, lines := end-1, 0; i >= 0; i-- {
		if b[i] != '\n' {
			continue
		}
		if lines++; lines == tailLines {
			b = b[i+1:]
			break
		}
	}
	s := strings.ToValidUTF8(string(b), string(utf8.RuneError))
	start := len(s)
	for n := 0; n < tailChars && start > 0; n++ {
		_, size := utf8.DecodeLastRuneInString(s[:start])
		start -= size
	}
	return s[start:]
}
