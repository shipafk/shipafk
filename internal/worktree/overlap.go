package worktree

import (
	"context"
	"encoding/binary"
	"errors"
	"hash/fnv"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
)

const (
	lookEvery  = 30 * time.Second // between two looks
	touchDelay = 2 * time.Second  // after the last Touch of a session
	maxAtOnce  = 4                // sessions examined at the same time
)

// Overlap is another session that changes some of the same files.
type Overlap struct {
	SessionID string   `json:"session_id"`
	Files     []string `json:"files"`
}

// Watched is an active session that has its own worktree.
type Watched struct {
	ID, ProjectID string
	Tree          Tree
}

// WatcherConfig configures a Watcher. Sessions is required, and so is Service unless both
// Changed and Head are set.
type WatcherConfig struct {
	Service *Service // its Overlaps answers from this watcher while the watcher runs
	// Sessions returns the sessions of every project that are active and isolated.
	Sessions func(ctx context.Context) ([]Watched, error)
	// OnChange is told the new result of a session, empty when nothing overlaps any more.
	// It is called from the watcher's goroutine and must not call Close.
	OnChange func(sessionID string, overlaps []Overlap)
	Features *feature.Set // nil: every switch is off
	Clock    clock.Clock  // nil: the real clock
	Logger   *slog.Logger // nil: logs nowhere
	// Changed lists the changed files of a worktree; nil: Service.Changed.
	Changed func(ctx context.Context, t Tree) ([]string, error)
	// Head returns the git folder and the HEAD commit of a worktree; nil: asks git.
	Head func(ctx context.Context, dir string) (gitDir, head string, err error)
}

// Watcher notices when two active sessions of a project change the same file. It looks
// every 30 seconds and shortly after a Touch, and keeps the last result in memory.
type Watcher struct {
	cfg  WatcherConfig
	log  *slog.Logger
	wake chan struct{}
	wg   sync.WaitGroup

	mu      sync.Mutex
	started bool
	closed  bool
	cancel  context.CancelFunc
	timers  map[string]clock.Timer // one per touched session
	dirty   map[string]bool        // touched sessions that the next look examines again
	results map[string][]Overlap   // only sessions that overlap with another

	// Only the watcher's goroutine uses these.
	seen          map[string]*examined
	sessionsError bool // the last failure of Sessions is already logged

	afterLook func() // tests only, set before Start
}

// examined is what the last look learned of one session.
type examined struct {
	state  uint64 // the fingerprint of the worktree when files was read
	valid  bool   // state and files belong together
	files  []string
	logged bool // the current failure is already logged
}

// watchers holds the running watcher of each Service.
var watchers sync.Map // *Service -> *Watcher

// NewWatcher returns a watcher. It starts nothing.
func NewWatcher(cfg WatcherConfig) (*Watcher, error) {
	if cfg.Sessions == nil || cfg.Service == nil && (cfg.Changed == nil || cfg.Head == nil) {
		return nil, errors.New("worktree: Sessions and Service are required")
	}
	if cfg.Changed == nil {
		cfg.Changed = cfg.Service.Changed
	}
	if cfg.Head == nil {
		cfg.Head = cfg.Service.head
	}
	if cfg.Features == nil {
		cfg.Features = feature.New(nil, cfg.Logger)
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real{}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &Watcher{
		cfg:     cfg,
		log:     cfg.Logger,
		wake:    make(chan struct{}, 1),
		timers:  map[string]clock.Timer{},
		dirty:   map[string]bool{},
		results: map[string][]Overlap{},
		seen:    map[string]*examined{},
	}, nil
}

// Start begins looking, until ctx ends or Close is called. With the sessions switch off it
// does nothing. A watcher starts once.
func (w *Watcher) Start(ctx context.Context) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.started || w.closed || !w.cfg.Features.On(feature.Sessions) {
		return
	}
	w.started = true
	ctx, w.cancel = context.WithCancel(ctx)
	if w.cfg.Service != nil {
		watchers.Store(w.cfg.Service, w)
	}
	ticker := w.cfg.Clock.NewTicker(lookEvery)
	w.wg.Add(1)
	go w.run(ctx, ticker)
}

// Close stops the watcher and waits for it.
func (w *Watcher) Close() error {
	w.mu.Lock()
	w.closed = true
	cancel := w.cancel
	w.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	w.wg.Wait()
	return nil
}

// Touch says that a session has just changed something: it is examined again 2 seconds
// after the last call.
func (w *Watcher) Touch(sessionID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.started || w.closed {
		return
	}
	if t, ok := w.timers[sessionID]; ok {
		t.Reset(touchDelay)
		return
	}
	w.timers[sessionID] = w.cfg.Clock.AfterFunc(touchDelay, func() {
		w.mu.Lock()
		w.dirty[sessionID] = true
		w.mu.Unlock()
		select {
		case w.wake <- struct{}{}:
		default: // a look is already due
		}
	})
}

// Overlaps returns the sessions that change files this session changes too, as of the last
// look. It is never nil.
func (w *Watcher) Overlaps(sessionID string) []Overlap {
	w.mu.Lock()
	defer w.mu.Unlock()
	return cloneOverlaps(w.results[sessionID])
}

// Overlaps returns the sessions that change files this session changes too, as the running
// watcher of this service last saw them. It is never nil.
func (s *Service) Overlaps(sessionID string) []Overlap {
	if w, ok := watchers.Load(s); ok {
		return w.(*Watcher).Overlaps(sessionID)
	}
	return []Overlap{}
}

// head asks git, without writing anything, for the git folder and the HEAD of a worktree.
func (s *Service) head(ctx context.Context, dir string) (string, string, error) {
	out, err := s.cfg.Git.RevParse(ctx, dir, "--absolute-git-dir", "HEAD")
	if err != nil {
		return "", "", err
	}
	gitDir, head, ok := strings.Cut(out, "\n")
	if !ok {
		return "", "", errors.New("worktree: unexpected answer of rev-parse")
	}
	return strings.TrimSpace(gitDir), strings.TrimSpace(head), nil
}

func (w *Watcher) run(ctx context.Context, ticker clock.Ticker) {
	defer w.wg.Done()
	defer w.stop(ticker)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C():
		case <-w.wake:
		}
		w.look(ctx)
		if w.afterLook != nil {
			w.afterLook()
		}
	}
}

// stop releases the timers when the goroutine ends.
func (w *Watcher) stop(ticker clock.Ticker) {
	ticker.Stop()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	w.cancel()
	for _, t := range w.timers {
		t.Stop()
	}
	clear(w.timers)
	if w.cfg.Service != nil {
		watchers.CompareAndDelete(w.cfg.Service, w)
	}
}

// look compares the sessions once and tells what changed.
func (w *Watcher) look(ctx context.Context) {
	w.mu.Lock()
	dirty := w.dirty
	w.dirty = map[string]bool{}
	w.mu.Unlock()

	sessions, err := w.cfg.Sessions(ctx)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		if !w.sessionsError {
			w.log.Warn("overlap watcher cannot list the sessions", "error", err)
			w.sessionsError = true
		}
		// The touched sessions are still due at the next look.
		w.mu.Lock()
		maps.Copy(w.dirty, dirty)
		w.mu.Unlock()
		return
	}
	w.sessionsError = false

	active := map[string]bool{}
	projects := map[string][]Watched{}
	for _, s := range sessions {
		active[s.ID] = true
		projects[s.ProjectID] = append(projects[s.ProjectID], s)
	}

	// A session alone in its project has nothing to be compared with, so git is not run.
	compared := map[string]*examined{}
	var wg sync.WaitGroup
	slots := make(chan struct{}, maxAtOnce)
	for _, group := range projects {
		if len(group) < 2 {
			continue
		}
		for _, s := range group {
			e := w.seen[s.ID]
			if e == nil {
				e = &examined{}
			}
			compared[s.ID] = e
			slots <- struct{}{}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-slots }()
				w.examine(ctx, s, e, dirty[s.ID])
			}()
		}
	}
	wg.Wait()
	if ctx.Err() != nil {
		return
	}
	w.seen = compared

	results := map[string][]Overlap{}
	for _, group := range projects {
		if len(group) < 2 {
			continue
		}
		slices.SortFunc(group, func(a, b Watched) int { return strings.Compare(a.ID, b.ID) })
		for _, a := range group {
			for _, b := range group {
				if a.ID == b.ID {
					continue
				}
				if files := common(compared[a.ID].files, compared[b.ID].files); len(files) > 0 {
					results[a.ID] = append(results[a.ID], Overlap{SessionID: b.ID, Files: files})
				}
			}
		}
	}
	w.publish(results, active)
}

// publish keeps the results and calls OnChange for each session whose result differs.
func (w *Watcher) publish(results map[string][]Overlap, active map[string]bool) {
	w.mu.Lock()
	var changed []string
	for id, now := range results {
		if !slices.EqualFunc(now, w.results[id], sameOverlap) {
			changed = append(changed, id)
		}
	}
	for id := range w.results {
		if _, ok := results[id]; !ok {
			changed = append(changed, id)
		}
	}
	w.results = results
	for id, t := range w.timers {
		if !active[id] {
			t.Stop()
			delete(w.timers, id)
		}
	}
	w.mu.Unlock()

	if w.cfg.OnChange == nil {
		return
	}
	slices.Sort(changed)
	for _, id := range changed {
		w.cfg.OnChange(id, w.Overlaps(id))
	}
}

// examine reads the changed files of a session into e, unless its worktree is as it was at
// the last look and nobody touched it. A failure keeps the old files.
func (w *Watcher) examine(ctx context.Context, s Watched, e *examined, touched bool) {
	gitDir, head, err := w.cfg.Head(ctx, s.Tree.Dir)
	var state uint64
	if err == nil {
		state, err = fingerprint(ctx, s.Tree.Dir, gitDir, head)
	}
	if err == nil && e.valid && !touched && state == e.state {
		e.logged = false
		return
	}
	var files []string
	if err == nil {
		files, err = w.cfg.Changed(ctx, s.Tree)
	}
	if err != nil {
		e.valid = false // try again at the next look
		if ctx.Err() == nil && !e.logged {
			w.log.Warn("overlap watcher cannot read a worktree", "session_id", s.ID, "error", err)
			e.logged = true
		}
		return
	}
	files = slices.Clone(files)
	slices.Sort(files)
	*e = examined{state: state, valid: true, files: slices.Compact(files)}
}

// fingerprint sums up HEAD, the time of the index and the times and sizes of the folders
// and files of a worktree. A file rewritten in place changes neither the index nor its
// folder, so files count too. node_modules is not entered.
func fingerprint(ctx context.Context, dir, gitDir, head string) (uint64, error) {
	h := fnv.New64a()
	add := func(name string, fi fs.FileInfo) {
		h.Write([]byte(name))
		h.Write([]byte{0})
		var b [16]byte
		binary.LittleEndian.PutUint64(b[:8], uint64(fi.ModTime().UnixNano()))
		binary.LittleEndian.PutUint64(b[8:], uint64(fi.Size()))
		h.Write(b[:])
	}
	h.Write([]byte(head))
	h.Write([]byte{0})
	// A new repository may have no index yet.
	switch fi, err := os.Stat(filepath.Join(gitDir, "index")); {
	case err == nil:
		add("index", fi)
	case !errors.Is(err, fs.ErrNotExist):
		return 0, err
	}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if path == dir {
				return err
			}
			return nil // gone or closed to us: its folder's time still counts
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if fi, err := d.Info(); err == nil {
			add(path, fi)
		}
		if d.IsDir() && d.Name() == "node_modules" {
			return fs.SkipDir
		}
		return nil
	})
	return h.Sum64(), err
}

// common returns the entries that both sorted lists hold.
func common(a, b []string) []string {
	var out []string
	for _, f := range a {
		if _, ok := slices.BinarySearch(b, f); ok {
			out = append(out, f)
		}
	}
	return out
}

func sameOverlap(a, b Overlap) bool {
	return a.SessionID == b.SessionID && slices.Equal(a.Files, b.Files)
}

// cloneOverlaps copies a result, so that no caller can change the kept one.
func cloneOverlaps(in []Overlap) []Overlap {
	out := make([]Overlap, len(in))
	for i, o := range in {
		out[i] = Overlap{SessionID: o.SessionID, Files: slices.Clone(o.Files)}
	}
	return out
}
