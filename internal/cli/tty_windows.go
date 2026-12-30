package cli

import (
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// ttySize is the size of the console f is, and whether it is one.
func ttySize(f *os.File) (cols, rows int, ok bool) {
	var info windows.ConsoleScreenBufferInfo
	if windows.GetConsoleScreenBufferInfo(windows.Handle(f.Fd()), &info) != nil {
		return 0, 0, false
	}
	w := info.Window
	return int(w.Right-w.Left) + 1, int(w.Bottom-w.Top) + 1, true
}

// ttyRaw passes every key on as it is typed, and lets the console draw what the agent
// sends, until restore.
func ttyRaw(in, out *os.File) (restore func(), err error) {
	hin, hout := windows.Handle(in.Fd()), windows.Handle(out.Fd())
	var oldIn, oldOut uint32
	if err := windows.GetConsoleMode(hin, &oldIn); err != nil {
		return nil, err
	}
	if err := windows.GetConsoleMode(hout, &oldOut); err != nil {
		return nil, err
	}
	raw := oldIn&^(windows.ENABLE_ECHO_INPUT|windows.ENABLE_LINE_INPUT|windows.ENABLE_PROCESSED_INPUT) | windows.ENABLE_VIRTUAL_TERMINAL_INPUT
	if err := windows.SetConsoleMode(hin, raw); err != nil {
		return nil, err
	}
	if err := windows.SetConsoleMode(hout, oldOut|windows.ENABLE_PROCESSED_OUTPUT|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING|windows.DISABLE_NEWLINE_AUTO_RETURN); err != nil {
		_ = windows.SetConsoleMode(hin, oldIn)
		return nil, err
	}
	return func() {
		_ = windows.SetConsoleMode(hin, oldIn)
		_ = windows.SetConsoleMode(hout, oldOut)
	}, nil
}

// ttyResized calls fn after each change of the console's size, until stop. The console
// sends no signal, so its size is looked at twice a second.
func ttyResized(fn func()) (stop func()) {
	done := make(chan struct{})
	go func() {
		cols, rows, _ := ttySize(os.Stdout)
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				if c, r, ok := ttySize(os.Stdout); ok && (c != cols || r != rows) {
					cols, rows = c, r
					fn()
				}
			case <-done:
				return
			}
		}
	}()
	return func() { close(done) }
}
