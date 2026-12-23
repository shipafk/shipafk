package worktree

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/git"
)

const baseContent = "base\n"

var trackedFiles = []string{"src/limits.ts", "src/other.ts"}

// overlapRig is a watcher over real folders, with a fake clock and stand-ins for git: a
// file counts as changed when its content differs from the base content.
type overlapRig struct {
	t      *testing.T
	clock  *clock.Fake
	w      *Watcher
	looked chan struct{}
	logs   bytes.Buffer // written by the watcher, read only after a look

	heads, changes atomic.Int32

	mu       sync.Mutex
	sessions []Watched
	broken   map[string]bool // folders where git fails
	told     map[string][][]Overlap
	mtime    time.Time
}

func newOverlapRig(t *testing.T, service *Service, switches ...string) *overlapRig {
	t.Helper()
	r := &overlapRig{
		t:      t,
		clock:  clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
		looked: make(chan struct{}, 16),
		broken: map[string]bool{},
		told:   map[string][][]Overlap{},
		mtime:  time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	gitDir := t.TempDir()
	w, err := NewWatcher(WatcherConfig{
		Service:  service,
		Clock:    r.clock,
		Logger:   slog.New(slog.NewTextHandler(&r.logs, nil)),
		Features: feature.New(switches, nil),
		Sessions: func(context.Context) ([]Watched, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			return append([]Watched(nil), r.sessions...), nil
		},
		OnChange: func(id string, o []Overlap) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.told[id] = append(r.told[id], o)
		},
		Head: func(_ context.Context, dir string) (string, string, error) {
			r.heads.Add(1)
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.broken[dir] {
				return "", "", errors.New("git failed")
			}
			return gitDir, "0123abc", nil
		},
		Changed: func(_ context.Context, tree Tree) ([]string, error) {
			r.changes.Add(1)
			var out []string
			for _, name := range trackedFiles {
				b, err := os.ReadFile(filepath.Join(tree.Dir, filepath.FromSlash(name)))
				if err != nil {
					return nil, err
				}
				if string(b) != baseContent {
					out = append(out, name)
				}
			}
			return out, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	w.afterLook = func() { r.looked <- struct{}{} }
	r.w = w
	t.Cleanup(func() { _ = w.Close() })
	return r
}

func startedRig(t *testing.T) *overlapRig {
	t.Helper()
	r := newOverlapRig(t, nil, string(feature.Sessions))
	r.w.Start(context.Background())
	return r
}

// add makes a session with its own folder.
func (r *overlapRig) add(id, project string) {
	r.t.Helper()
	dir := r.t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "src"), 0o700); err != nil {
		r.t.Fatal(err)
	}
	r.mu.Lock()
	r.sessions = append(r.sessions, Watched{ID: id, ProjectID: project, Tree: Tree{Dir: dir}})
	r.mu.Unlock()
	for _, name := range trackedFiles {
		r.write(id, name, baseContent)
	}
}

func (r *overlapRig) end(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var kept []Watched
	for _, s := range r.sessions {
		if s.ID != id {
			kept = append(kept, s)
		}
	}
	r.sessions = kept
}

func (r *overlapRig) dir(id string) string {
	r.t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.sessions {
		if s.ID == id {
			return s.Tree.Dir
		}
	}
	r.t.Fatalf("no session %s", id)
	return ""
}

// write rewrites a file in place and gives it a time of its own, so that no two writes
// look alike on a file system with coarse times.
func (r *overlapRig) write(id, name, content string) {
	r.t.Helper()
	path := filepath.Join(r.dir(id), filepath.FromSlash(name))
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		r.t.Fatal(err)
	}
	r.mtime = r.mtime.Add(time.Second)
	if err := os.Chtimes(path, r.mtime, r.mtime); err != nil {
		r.t.Fatal(err)
	}
}

// advance moves the clock and waits for the look that this starts.
func (r *overlapRig) advance(d time.Duration) {
	r.t.Helper()
	r.clock.Advance(d)
	select {
	case <-r.looked:
	case <-time.After(10 * time.Second):
		r.t.Fatal("the watcher did not look")
	}
}

func (r *overlapRig) calls(id string) [][]Overlap {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.told[id]
}

func (r *overlapRig) wantOverlap(id, other string, files ...string) {
	r.t.Helper()
	want := []Overlap{}
	if other != "" {
		want = []Overlap{{SessionID: other, Files: files}}
	}
	if got := r.w.Overlaps(id); !reflect.DeepEqual(got, want) {
		r.t.Errorf("Overlaps(%s) = %v, want %v", id, got, want)
	}
}

func TestF17_3_SameFileWarnsBothSessions(t *testing.T) {
	r := startedRig(t)
	r.add("a", "p")
	r.add("b", "p")
	r.advance(lookEvery)
	r.wantOverlap("a", "")

	r.write("a", "src/limits.ts", "from a\n")
	r.write("b", "src/limits.ts", "from b\n")
	r.advance(30 * time.Second)

	r.wantOverlap("a", "b", "src/limits.ts")
	r.wantOverlap("b", "a", "src/limits.ts")
	for id, other := range map[string]string{"a": "b", "b": "a"} {
		want := [][]Overlap{{{SessionID: other, Files: []string{"src/limits.ts"}}}}
		if got := r.calls(id); !reflect.DeepEqual(got, want) {
			t.Errorf("OnChange(%s) got %v, want %v", id, got, want)
		}
	}

	r.advance(lookEvery)
	if n := len(r.calls("a")) + len(r.calls("b")); n != 2 {
		t.Errorf("OnChange calls = %d after a look that found nothing new, want 2", n)
	}
}

func TestOverlapDifferentFilesReportNothing(t *testing.T) {
	r := startedRig(t)
	r.add("a", "p")
	r.add("b", "p")
	r.write("a", "src/limits.ts", "from a\n")
	r.write("b", "src/other.ts", "from b\n")
	r.advance(lookEvery)

	r.wantOverlap("a", "")
	r.wantOverlap("b", "")
	if len(r.calls("a"))+len(r.calls("b")) != 0 {
		t.Error("OnChange was called for different files")
	}
}

func TestOverlapGoesAwayWhenAChangeIsUndone(t *testing.T) {
	r := startedRig(t)
	r.add("a", "p")
	r.add("b", "p")
	r.write("a", "src/limits.ts", "from a\n")
	r.write("b", "src/limits.ts", "from b\n")
	r.advance(lookEvery)
	r.wantOverlap("a", "b", "src/limits.ts")

	r.write("b", "src/limits.ts", baseContent)
	r.advance(lookEvery)

	r.wantOverlap("a", "")
	r.wantOverlap("b", "")
	for _, id := range []string{"a", "b"} {
		got := r.calls(id)
		if len(got) != 2 || len(got[1]) != 0 {
			t.Errorf("OnChange(%s) got %v, want a warning and then none", id, got)
		}
	}
}

func TestOverlapOneSessionRunsNoGit(t *testing.T) {
	r := startedRig(t)
	r.add("a", "p")
	r.add("b", "q") // alone in another project
	r.write("a", "src/limits.ts", "from a\n")
	r.advance(lookEvery)
	r.w.Touch("a")
	r.advance(touchDelay)

	if h, c := r.heads.Load(), r.changes.Load(); h != 0 || c != 0 {
		t.Errorf("Head ran %d times and Changed %d times, want none", h, c)
	}
}

func TestOverlapLooksTwoSecondsAfterTheLastTouch(t *testing.T) {
	r := startedRig(t)
	r.add("a", "p")
	r.add("b", "p")
	r.write("a", "src/limits.ts", "from a\n")
	r.write("b", "src/limits.ts", "from b\n")

	r.w.Touch("a")
	r.clock.Advance(time.Second)
	r.w.Touch("a")
	r.clock.Advance(time.Second)
	if len(r.looked) != 0 || r.changes.Load() != 0 {
		t.Fatal("looked less than 2 seconds after the last Touch")
	}
	r.advance(time.Second)
	r.wantOverlap("a", "b", "src/limits.ts")
}

func TestOverlapSkipsAnUnchangedWorktree(t *testing.T) {
	r := startedRig(t)
	r.add("a", "p")
	r.add("b", "p")
	r.advance(lookEvery)
	r.advance(lookEvery)
	if got := r.changes.Load(); got != 2 {
		t.Fatalf("Changed ran %d times over two looks at unchanged worktrees, want 2", got)
	}

	r.write("a", "src/other.ts", "from a\n")
	r.advance(lookEvery)
	if got := r.changes.Load(); got != 3 {
		t.Errorf("Changed ran %d times after one worktree changed, want 3", got)
	}

	r.w.Touch("b")
	r.advance(touchDelay)
	if got := r.changes.Load(); got != 4 {
		t.Errorf("Changed ran %d times after a Touch, want 4", got)
	}
}

func TestOverlapFailingGitKeepsTheOldResultAndLogsOnce(t *testing.T) {
	r := startedRig(t)
	r.add("a", "p")
	r.add("b", "p")
	r.write("a", "src/limits.ts", "from a\n")
	r.write("b", "src/limits.ts", "from b\n")
	r.advance(lookEvery)

	dir := r.dir("b")
	r.mu.Lock()
	r.broken[dir] = true
	r.mu.Unlock()
	r.write("b", "src/limits.ts", baseContent)
	r.advance(lookEvery)
	r.advance(lookEvery)

	r.wantOverlap("a", "b", "src/limits.ts")
	r.wantOverlap("b", "a", "src/limits.ts")
	if n := len(r.calls("a")); n != 1 {
		t.Errorf("OnChange(a) calls = %d, want 1", n)
	}
	if n := strings.Count(r.logs.String(), "cannot read a worktree"); n != 1 {
		t.Errorf("the failure was logged %d times, want once", n)
	}

	r.mu.Lock()
	delete(r.broken, dir)
	r.mu.Unlock()
	r.advance(lookEvery)
	r.wantOverlap("a", "")
}

func TestOverlapForgetsAnEndedSession(t *testing.T) {
	r := startedRig(t)
	for _, id := range []string{"a", "b"} {
		r.add(id, "p")
		r.write(id, "src/limits.ts", "from "+id+"\n")
	}
	r.advance(lookEvery)
	r.wantOverlap("a", "b", "src/limits.ts")

	r.end("b")
	r.advance(lookEvery)

	r.wantOverlap("a", "")
	r.wantOverlap("b", "")
	if got := r.calls("a"); len(got) != 2 || len(got[1]) != 0 {
		t.Errorf("OnChange(a) got %v, want a warning and then none", got)
	}
}

func TestOverlapExaminesAtMostFourAtOnce(t *testing.T) {
	r := startedRig(t)
	var now, most atomic.Int32
	changed := r.w.cfg.Changed
	r.w.cfg.Changed = func(ctx context.Context, tree Tree) ([]string, error) {
		n := now.Add(1)
		defer now.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		return changed(ctx, tree)
	}
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"} {
		r.add(id, "p")
	}
	r.advance(lookEvery)

	if got := most.Load(); got > maxAtOnce {
		t.Errorf("%d sessions were examined at once, want at most %d", got, maxAtOnce)
	}
	if got := r.changes.Load(); got != 9 {
		t.Errorf("Changed ran %d times, want 9", got)
	}
}

func TestOverlapServiceAnswersFromTheRunningWatcher(t *testing.T) {
	runner, err := git.New(git.Options{})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := New(Config{Git: runner, DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	r := newOverlapRig(t, svc, string(feature.Sessions))
	r.w.Start(context.Background())
	for _, id := range []string{"a", "b"} {
		r.add(id, "p")
		r.write(id, "src/limits.ts", "from "+id+"\n")
	}
	r.advance(lookEvery)

	want := []Overlap{{SessionID: "b", Files: []string{"src/limits.ts"}}}
	if got := svc.Overlaps("a"); !reflect.DeepEqual(got, want) {
		t.Errorf("Service.Overlaps = %v, want %v", got, want)
	}
	if err := r.w.Close(); err != nil {
		t.Fatal(err)
	}
	if got := svc.Overlaps("a"); len(got) != 0 {
		t.Errorf("Service.Overlaps = %v after Close, want none", got)
	}
}

func TestOverlapStopsCleanly(t *testing.T) {
	for name, stop := range map[string]func(*Watcher, context.CancelFunc){
		"Close":   func(w *Watcher, _ context.CancelFunc) { _ = w.Close() },
		"context": func(w *Watcher, cancel context.CancelFunc) { cancel(); w.wg.Wait() },
	} {
		t.Run(name, func(t *testing.T) {
			r := newOverlapRig(t, nil, string(feature.Sessions))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r.w.Start(ctx)
			r.w.Touch("a")

			stop(r.w, cancel) // returns only when the goroutine has ended

			r.w.Touch("b")
			if n := r.clock.Pending(); n != 0 {
				t.Errorf("%d timers are still armed", n)
			}
		})
	}
}

func TestOverlapSwitchOffDoesNothing(t *testing.T) {
	r := newOverlapRig(t, nil)
	r.w.Start(context.Background())
	r.add("a", "p")
	r.add("b", "p")
	r.w.Touch("a")
	r.clock.Advance(time.Minute)

	if n := r.clock.Pending(); n != 0 {
		t.Errorf("%d timers are armed with the switch off", n)
	}
	if r.heads.Load() != 0 || r.changes.Load() != 0 {
		t.Error("git ran with the switch off")
	}
}
