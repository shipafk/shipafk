package session

import (
	"context"
	"errors"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/terminal/screen"
)

const (
	// The size of the terminal while a dialog is walked through. It is an unusual one, so
	// that the agent sees a new size and draws everything again.
	dialogCols, dialogRows = 117, 47

	dialogQuiet = 150 * time.Millisecond // without output, the screen is taken as drawn
	dialogStep  = 6 * time.Second        // for one step to show
	dialogAll   = 45 * time.Second
)

var errDialog = errors.New("session: the agent's menu did not follow")

// walk goes through a menu of the agent in its terminal. When it fails, the menu is closed
// and nothing was chosen. The caller holds r.typing, so that nobody else types meanwhile.
func (s *Service) walk(ctx context.Context, r *run, d agent.Dialog) error {
	s.runMu.Lock()
	terminalID := r.terminalID
	s.runMu.Unlock()
	caller := callerOf(r.memberID, r.projectID)
	cols, rows := termCols, termRows
	list, err := s.cfg.Terminals.List(ctx, caller, r.projectID)
	if err != nil {
		return err
	}
	for _, info := range list {
		if info.ID == terminalID {
			cols, rows = info.Cols, info.Rows
		}
	}
	a, err := s.cfg.Terminals.Attach(ctx, caller, terminalID, terminal.AttachRequest{Cols: dialogCols, Rows: dialogRows})
	if err != nil {
		return err
	}
	defer func() {
		// Back to the size that others see it in.
		_ = a.Resize(cols, rows)
		a.Close()
	}()

	view := screen.New(dialogCols, dialogRows)
	all := s.cfg.Clock.NewTimer(dialogAll)
	defer all.Stop()
	leave := func(err error) error {
		_ = a.Write(d.Leave())
		return err
	}
	if err := a.Write(d.Open()); err != nil {
		return err
	}
	step := s.cfg.Clock.NewTimer(dialogStep)
	defer func() { step.Stop() }()
	for {
		quiet := s.cfg.Clock.NewTimer(dialogQuiet)
		select {
		case b, ok := <-a.Output:
			quiet.Stop()
			if !ok {
				return errDialog
			}
			_, _ = view.Write(b)
			continue
		case <-step.C():
			quiet.Stop()
			return leave(errDialog)
		case <-all.C():
			quiet.Stop()
			return leave(errDialog)
		case <-r.ctx.Done():
			quiet.Stop()
			return errNotLive
		case <-ctx.Done():
			quiet.Stop()
			return leave(ctx.Err())
		case <-quiet.C():
		}
		write, wait, done, err := d.Next(view.Rows())
		if err != nil {
			return leave(err)
		}
		if wait {
			continue
		}
		if len(write) > 0 {
			if err := a.Write(write); err != nil {
				return err
			}
		}
		if done {
			return nil
		}
		step.Stop()
		step = s.cfg.Clock.NewTimer(dialogStep)
	}
}
