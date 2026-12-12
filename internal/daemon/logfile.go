package daemon

import (
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
)

const (
	// LogMaxBytes is the size of one log file before it rotates.
	LogMaxBytes = 10 << 20
	// LogBackups is the number of rotated files kept next to the active one.
	LogBackups = 5
)

// OpenLog opens the rotating slog JSON log file at path (SPEC 5.3: JSON lines, 10 MiB x 5).
// The active file is path, the rotated ones are path.1 (newest) to path.5. Close the
// returned io.Closer after the last record.
func OpenLog(path string) (*slog.Logger, io.Closer, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, nil, err
	}
	r := &rotator{path: path}
	if err := r.open(); err != nil {
		return nil, nil, err
	}
	return slog.New(slog.NewJSONHandler(r, nil)), r, nil
}

// rotator is the file behind the log handler. slog writes one whole record per Write call,
// so rotating between calls never splits a record.
type rotator struct {
	mu     sync.Mutex
	path   string
	f      *os.File
	size   int64
	closed bool
}

func (r *rotator) open() error {
	f, err := os.OpenFile(r.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	r.f, r.size = f, info.Size()
	return nil
}

func (r *rotator) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, os.ErrClosed
	}
	if r.f == nil { // an earlier rotation failed half way: try again
		if err := r.open(); err != nil {
			return 0, err
		}
	}
	if r.size > 0 && r.size+int64(len(p)) > LogMaxBytes {
		if err := r.rotate(); err != nil {
			return 0, err
		}
	}
	n, err := r.f.Write(p)
	r.size += int64(n)
	return n, err
}

// rotate shifts path.4 to path.5 ... path to path.1, dropping the oldest, and starts a new
// active file. The file is closed first because Windows cannot rename an open file.
func (r *rotator) rotate() error {
	_ = r.f.Close() // only appended to, nothing buffered: a close error loses no record
	r.f = nil
	name := func(i int) string { return r.path + "." + strconv.Itoa(i) }
	if err := os.Remove(name(LogBackups)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for i := LogBackups - 1; i >= 0; i-- {
		from := name(i)
		if i == 0 {
			from = r.path
		}
		if err := os.Rename(from, name(i+1)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return r.open()
}

// Close closes the active file; later writes fail.
func (r *rotator) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}
