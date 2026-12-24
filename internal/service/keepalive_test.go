package service

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// keepRig is a rig whose dev service has the mark.
func keepRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.mark(true)
	return r
}

// mark changes what the project file says about the dev service from now on.
func (r *rig) mark(on bool) {
	a := devAction()
	a.KeepAlive = on
	r.actions["dev"] = a
}

func (r *rig) keptUp(when string, want bool) {
	r.t.Helper()
	wantReason := ""
	if want {
		wantReason = reasonKeptUp
	}
	if reason, busy := r.svc.KeepsUp(); busy != want || reason != wantReason {
		r.t.Errorf("%s: KeepsUp = %q, %v; want %q, %v", when, reason, busy, wantReason, want)
	}
}

// stopDev stops the dev service of the main checkout and ends its process. check runs while
// the stop waits for that end.
func (r *rig) stopDev(n int, check func()) {
	r.t.Helper()
	proc := r.spawner.Proc(n)
	done := make(chan error, 1)
	go func() {
		_, err := r.svc.Stop(context.Background(), testCaller{}, testProject, "dev", "main")
		done <- err
	}()
	r.waitFor("the interrupt", func() bool { return bytes.Contains(proc.Input(), []byte{3}) })
	check()
	proc.Exit(130)
	select {
	case err := <-done:
		if err != nil {
			r.t.Fatalf("Stop: %v", err)
		}
	case <-time.After(10 * time.Second):
		r.t.Fatal("Stop did not return")
	}
}

func TestF32_2_aMarkedServiceInTheMainCheckoutKeepsUp(t *testing.T) {
	r := keepRig(t)
	r.keptUp("before the start", false)
	r.start("main")
	r.keptUp("running", true)
	r.waitFor("the launch to be watched", func() bool { return r.view(r.main).watching })
	r.stopDev(0, func() { r.keptUp("stopping", false) })
	r.keptUp("stopped", false)
}

func TestF32_2_anUnmarkedServiceDoesNotKeepUp(t *testing.T) {
	r := newRig(t)
	r.start("main")
	r.keptUp("running without the mark", false)
}

func TestF32_2_aMarkedServiceInAWorktreeDoesNotKeepUp(t *testing.T) {
	r := keepRig(t)
	r.start(testSession)
	r.keptUp("running in a worktree", false)
}

func TestF32_2_aSessionWithoutAWorktreeIsTheMainCheckout(t *testing.T) {
	r := keepRig(t)
	r.exec(`UPDATE sessions SET workdir = ?, isolated = 0 WHERE id = ?`, r.main, testSession)
	r.start(testSession)
	r.keptUp("started from a session in the main checkout", true)
}

func TestF32_2_aMarkedServiceThatWaitsForItsRestartKeepsUp(t *testing.T) {
	r := keepRig(t)
	r.start("main")
	r.waitFor("the launch to be watched", func() bool { return r.view(r.main).watching })
	r.spawner.Proc(0).Exit(1)
	r.waitFor("the wait", func() bool { return r.view(r.main).waiting == time.Second })
	r.keptUp("waiting for the restart", true)
	// The restart is the same start: the mark of then still counts.
	r.mark(false)
	r.clk.Advance(time.Second)
	r.waitFor("the restart", func() bool { return r.spawner.Count() == 2 && r.view(r.main).watching })
	r.keptUp("restarted after a crash", true)
}

func TestF32_2_aMarkedServiceThatCrashedForGoodDoesNotKeepUp(t *testing.T) {
	r := keepRig(t)
	r.start("main")
	for i, wait := range backoffs {
		r.waitFor("the launch to be watched", func() bool { return r.view(r.main).watching })
		r.spawner.Proc(i).Exit(1)
		r.waitFor("the wait", func() bool { return r.view(r.main).waiting == wait })
		r.keptUp("in the crash loop", true)
		r.clk.Advance(wait)
		r.waitFor("the restart", func() bool { return r.spawner.Count() == i+2 && r.view(r.main).watching })
	}
	r.spawner.Proc(len(backoffs)).Exit(1)
	r.waitFor("the service to be crashed", func() bool { return r.view(r.main).state == "crashed" })
	r.keptUp("crashed for good", false)
}

func TestF32_2_aChangeOfTheMarkCountsFromTheNextStart(t *testing.T) {
	r := newRig(t)
	r.start("main")
	r.mark(true)
	r.start("main") // it runs already
	r.keptUp("marked while it runs", false)

	r.waitFor("the launch to be watched", func() bool { return r.view(r.main).watching })
	first := r.spawner.Proc(0)
	done := make(chan error, 1)
	go func() {
		_, err := r.svc.Restart(context.Background(), testCaller{}, r.actions["dev"], testProject, "main")
		done <- err
	}()
	r.waitFor("the interrupt", func() bool { return bytes.Contains(first.Input(), []byte{3}) })
	first.Exit(130)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Restart: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Restart did not return")
	}
	r.keptUp("started again with the mark", true)
}

func TestF32_2_aResumedServiceReadsTheMarkAgain(t *testing.T) {
	for _, marked := range []bool{false, true} {
		r := newRig(t)
		r.mark(!marked)
		r.start("main")
		_ = r.svc.Close()
		_ = r.terms.Shutdown(context.Background())
		r.mark(marked)
		r.boot(true)
		if err := r.svc.Resume(context.Background()); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		r.keptUp("resumed", marked)
	}
}

func TestF32_2_aTaskWithTheMarkDoesNotKeepUp(t *testing.T) {
	r := keepRig(t)
	a := r.actions["dev"]
	a.Kind = "task"
	_, err := r.svc.Start(context.Background(), testCaller{}, a, testProject, "main")
	if !errors.Is(err, errNotService) {
		t.Errorf("Start of a task = %v", err)
	}
	r.keptUp("after a task", false)
}

func TestF32_2_anUnknownMainCheckoutKeepsUp(t *testing.T) {
	r := keepRig(t)
	r.start("main")
	if err := r.db.Close(); err != nil {
		t.Fatal(err)
	}
	reason, busy := r.svc.KeepsUp()
	if !busy || reason != reasonNoMainKnown {
		t.Errorf("KeepsUp = %q, %v; want %q, true", reason, busy, reasonNoMainKnown)
	}
	if strings.Contains(reason, r.main) {
		t.Error("the reason names the folder")
	}
}
