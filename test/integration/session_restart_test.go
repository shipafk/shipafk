//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/platform"
	sessionpkg "github.com/shipafk/shipafk/internal/session"
	"github.com/shipafk/shipafk/internal/status"
	"github.com/shipafk/shipafk/internal/update"
	"github.com/shipafk/shipafk/test/harness"
)

// F-13 and F-05 end to end: the real daemon with the sessions switch on, stopped and
// started again on the same data folder, against a stub of the agent's program on PATH.
// The stub sends no hook, so a session leaves starting only after the daemon's wait for
// the agent's first signal.

const (
	restartMember = "01J0000000000000000000000M"
	restartWait   = 45 * time.Second
)

type restartKey []byte

func (k restartKey) MasterKey() ([]byte, error) { return bytes.Clone(k), nil }

// restartServer is one data folder and the daemon that currently runs on it.
type restartServer struct {
	t      *testing.T
	layout platform.Layout
	key    restartKey
	deps   *daemon.Deps
	stop   func()
}

func restartStub(t *testing.T, dir, name string) {
	t.Helper()
	file, body := name, "#!/bin/sh\n"+
		"if [ \"$1\" = \"--version\" ]; then echo 99.0.0; exit 0; fi\n"+
		"if [ \"$1\" = \"auth\" ]; then echo '{\"email\":\"owner@example.com\"}'; exit 0; fi\n"+
		"exec cat >/dev/null\n"
	if runtime.GOOS == "windows" {
		file, body = name+".cmd", "@echo off\r\n"+
			"if \"%1\"==\"--version\" (echo 99.0.0& exit /b 0)\r\n"+
			"if \"%1\"==\"auth\" (echo {\"email\":\"owner@example.com\"}& exit /b 0)\r\n"+
			":wait\r\n"+
			"set /p line=\r\n"+
			"goto wait\r\n"
	}
	if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func newRestartServer(t *testing.T) *restartServer {
	t.Helper()
	stubs := harness.NewStubs(t)
	restartStub(t, stubs.Dir, agentManifest(t).Detect.Command[0])
	stubs.Install()

	root := "/tmp" // macOS holds only 103 bytes of socket path
	if runtime.GOOS == "windows" {
		root = ""
	}
	home, err := os.MkdirTemp(root, "sr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData"))
	t.Setenv("USERNAME", "sr"+strconv.Itoa(os.Getpid())) // names the pipes on Windows

	s := &restartServer{t: t, layout: platform.Paths(runtime.GOOS, os.Getenv, home), key: make(restartKey, 32)}
	if _, err := rand.Read(s.key); err != nil {
		t.Fatal(err)
	}
	cfg, err := json.Marshal(map[string]any{
		"features":       []string{string(feature.Agent), string(feature.Sessions)},
		"update_check":   false,
		"workspace_root": filepath.Join(home, "workspaces"),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{s.layout.Data, filepath.Dir(s.layout.Config)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(s.layout.Config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	s.start()
	t.Cleanup(func() { s.stop() })
	return s
}

func (s *restartServer) start() {
	t := s.t
	t.Helper()
	platform.RegisterMasterKeyProvider(s.key)
	defer platform.RegisterMasterKeyProvider(nil) // read only while the core module starts

	var mods []daemon.Module
	for _, order := range []int{
		daemon.OrderCore, daemon.OrderAudit, daemon.OrderMember, daemon.OrderProof, daemon.OrderProject,
		daemon.OrderTerminal, daemon.OrderAgent, daemon.OrderHook, daemon.OrderSession, daemon.OrderUpdate,
	} {
		mods = append(mods, agentModule(t, order))
	}
	for _, m := range daemon.Registered() {
		if m.Name == "session-resume" {
			mods = append(mods, m)
		}
	}
	ready := make(chan struct{})
	mods = append(mods, daemon.Module{Name: "zz-restart-ready", Order: 1 << 30, Init: func(d *daemon.Deps) error {
		s.deps = d
		close(ready)
		return nil
	}})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	opts := daemon.Options{Layout: s.layout, Geteuid: func() int { return 1000 }}
	go func() { done <- daemon.Run(ctx, opts, mods) }()
	select {
	case <-ready:
	case err := <-done:
		cancel()
		t.Fatalf("the daemon stopped while starting: %v", err)
	case <-time.After(harness.Wait):
		cancel()
		t.Fatal("the daemon did not start")
	}
	stopped := false
	s.stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("daemon stop: %v", err)
			}
		case <-time.After(restartWait):
			t.Error("the daemon did not stop")
		}
	}
}

func (s *restartServer) restart() {
	s.t.Helper()
	s.stop()
	s.start()
}

func (s *restartServer) sessions() *sessionpkg.Service {
	s.t.Helper()
	svc, ok := daemon.Lookup[*sessionpkg.Service](s.deps)
	if !ok {
		s.t.Fatal("there is no session service")
	}
	return svc
}

func (s *restartServer) until(what string, ok func() bool) {
	s.t.Helper()
	for deadline := time.Now().Add(restartWait); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			s.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (s *restartServer) state(id string) sessionpkg.State {
	s.t.Helper()
	v, err := s.sessions().Get(context.Background(), id)
	if err != nil {
		s.t.Fatal(err)
	}
	return v.State
}

// kinds counts the events of a session by kind and checks that their numbers have no gap.
func (s *restartServer) kinds(id string) map[string]int {
	s.t.Helper()
	list, err := s.sessions().Events(context.Background(), id, 0, 0, 0)
	if err != nil {
		s.t.Fatal(err)
	}
	n := map[string]int{}
	for i, e := range list {
		if e.Seq != int64(i+1) {
			s.t.Fatalf("event %d has number %d", i+1, e.Seq)
		}
		n[e.Kind]++
	}
	return n
}

// twoSessions makes two projects with one in-place session each: the first waits for
// input, the second works.
func (s *restartServer) twoSessions() (waiting, working string) {
	t := s.t
	t.Helper()
	db, ok := daemon.Lookup[*sql.DB](s.deps)
	if !ok {
		t.Fatal("there is no database")
	}
	exec := func(query string, args ...any) {
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO members (id, display_name, role, created_at) VALUES (?, 'Asha', 'owner', 1)`, restartMember)
	var ids []string
	for i, project := range []string{"01J0000000000000000000000P", "01J0000000000000000000000Q"} {
		// These tests are about parking. That a turn goes on by itself is tested with the sessions.
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, brand.ProjectFile), []byte(`{"schema":1,"continue_after_restart":false}`), 0o600); err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO projects (id, slug, name, path, default_branch, created_at) VALUES (?, ?, 'P', ?, 'main', 1)`,
			project, "p"+strconv.Itoa(i), dir)
		v, err := s.sessions().Start(context.Background(), sessionpkg.StartRequest{
			ProjectID: project, MemberID: restartMember, Name: "restart",
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, v.ID)
	}
	for _, id := range ids {
		s.until("a session that waits for input", func() bool { return s.state(id) == sessionpkg.StateAwaitingInput })
	}
	// The stub agent calls no hook, so its report of the prompt is made here.
	sent := make(chan error, 1)
	go func() {
		_, err := s.sessions().Prompt(context.Background(), ids[1], "a task", "")
		sent <- err
	}()
	s.until("the prompt to be typed", func() bool { return s.state(ids[1]) == sessionpkg.StateWorking })
	if _, err := s.sessions().Hook(context.Background(), ids[1], agent.HookEvent{Name: "UserPromptSubmit", Raw: []byte(`{"prompt":"a task"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	if s.state(ids[1]) != sessionpkg.StateWorking {
		t.Fatal("the prompted session is not working")
	}
	return ids[0], ids[1]
}

// back waits until both sessions are resumed and checks what each of them holds.
func (s *restartServer) back(waiting, working string) {
	s.t.Helper()
	for id, interrupted := range map[string]int{waiting: 0, working: 1} {
		s.until("a resumed session", func() bool { return s.kinds(id)["resumed"] == 1 })
		if got := s.state(id); got != sessionpkg.StateAwaitingInput {
			s.t.Errorf("state = %s, want awaiting_input", got)
		}
		n := s.kinds(id)
		if n["parked"] != 1 || n["turn_failed"] != interrupted {
			s.t.Errorf("%d parked and %d turn_failed events, want 1 and %d", n["parked"], n["turn_failed"], interrupted)
		}
	}
}

func TestF13_3_sessionsComeBackAfterADaemonRestart(t *testing.T) {
	s := newRestartServer(t)
	waiting, working := s.twoSessions()
	s.restart()
	s.back(waiting, working)
	if s.kinds(working)["user_prompt"] != 1 {
		t.Error("the history is not intact")
	}
}

func TestF05_2_anUpdateParksTwoSessionsAndResumesTwo(t *testing.T) {
	s := newRestartServer(t)
	waiting, working := s.twoSessions()

	src, ok := daemon.Lookup[status.UpdateSource](s.deps)
	if !ok {
		t.Fatal("there is no update control")
	}
	control, ok := src.(*update.Control)
	if !ok {
		t.Fatalf("the update source is %T", src)
	}
	if n := control.Sessions(); n != 2 {
		t.Errorf("sessions to park = %d, want 2", n)
	}
	parked, err := control.Updater.Parker.Park(context.Background())
	if err != nil || parked != 2 {
		t.Fatalf("Park = %d, %v", parked, err)
	}
	for _, id := range []string{waiting, working} {
		if got := s.state(id); got != sessionpkg.StateParked {
			t.Errorf("state = %s, want parked", got)
		}
	}

	s.restart()
	s.back(waiting, working)
}
