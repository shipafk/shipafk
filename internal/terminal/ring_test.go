package terminal_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/terminal"
)

// TestF09_B_ringBoundsAndNewlineTrim: the scrollback keeps the last 10,000 lines or
// 4 MiB, whichever is smaller, and always starts at the beginning of a line.
func TestF09_B_ringBoundsAndNewlineTrim(t *testing.T) {
	t.Run("10000 lines", func(t *testing.T) {
		e := newEnv(t)
		info, fp := e.open("alice")
		if err := fp.Output(lines(0, 12000)); err != nil {
			t.Fatal(err)
		}
		want := lines(2000, 12000)
		got := e.waitReplay("alice", info.ID, "the last line", func(b []byte) bool { return bytes.HasSuffix(b, want[len(want)-12:]) })
		if !bytes.Equal(got, want) {
			t.Fatalf("scrollback is %d bytes starting %.24q, want exactly the last 10000 lines (%d bytes, from line 2000)", len(got), got, len(want))
		}
	})
	t.Run("4 MiB trimmed at a newline", func(t *testing.T) {
		e := newEnv(t)
		info, fp := e.open("alice")
		const total, width = 5300, 1000 // 5.3 MB in 1000-byte lines: past 4 MiB, under 10000 lines
		var full bytes.Buffer
		for i := 0; i < total; i += 100 {
			var chunk bytes.Buffer
			for j := i; j < i+100; j++ {
				chunk.WriteString(fmt.Sprintf("%06d", j))
				chunk.Write(bytes.Repeat([]byte{'x'}, width-7))
				chunk.WriteByte('\n')
			}
			full.Write(chunk.Bytes())
			if err := fp.Output(chunk.Bytes()); err != nil {
				t.Fatal(err)
			}
		}
		all := full.Bytes()
		tail := all[len(all)-width:]
		got := e.waitReplay("alice", info.ID, "the last line", func(b []byte) bool { return bytes.HasSuffix(b, tail) })
		const limit = 4 << 20
		if len(got) > limit || len(got) <= limit-width {
			t.Fatalf("scrollback is %d bytes, want at most %d and within one line (%d) of it", len(got), limit, width)
		}
		if !bytes.HasSuffix(all, got) {
			t.Fatal("scrollback is not the tail of the output")
		}
		if start := len(all) - len(got); start > 0 && all[start-1] != '\n' {
			t.Fatalf("scrollback starts in the middle of a line (%.12q)", got)
		}
	})
}

// TestF09_B_ringAllocatedLazily: an idle terminal does not hold its 4 MiB up front (50
// terminals would be 200 MiB).
func TestF09_B_ringAllocatedLazily(t *testing.T) {
	e := newEnv(t)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for i := 0; i < 40; i++ {
		e.open("alice")
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	if grew := int64(after.HeapAlloc) - int64(before.HeapAlloc); grew > 40<<20 {
		t.Errorf("40 idle terminals hold %d MiB, want far less than 40 x 4 MiB", grew>>20)
	}
}

// TestF09_B_replayThenLiveNoGapNoDuplicate: attaching while the child keeps writing, the
// replay plus the live stream is the whole output once, in order.
func TestF09_B_replayThenLiveNoGapNoDuplicate(t *testing.T) {
	e := newEnv(t)
	info, fp := e.open("alice")
	const total = 3000
	if err := fp.Output(lines(0, 500)); err != nil {
		t.Fatal(err)
	}
	reached, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for i := 500; i < total; i++ {
			if err := fp.Output(lines(i, i+1)); err != nil {
				t.Errorf("child write: %v", err)
				return
			}
			if i == 900 {
				close(reached)
			}
		}
	}()
	<-reached
	a := e.attach("alice", info.ID, 80, 24, true)
	<-done
	fp.Exit(0)
	got := append(append([]byte(nil), a.Replay...), drain(t, a)...)
	if want := lines(0, total); !bytes.Equal(got, want) {
		t.Fatalf("replay (%d bytes) + live = %d bytes, want the %d bytes of the whole output once", len(a.Replay), len(got), len(want))
	}
	if len(a.Replay) == 0 {
		t.Error("replay was empty although output existed before the attach")
	}
}

// TestF09_B_attachWithoutReplayGetsOnlyLive: replay false skips the scrollback.
func TestF09_B_attachWithoutReplayGetsOnlyLive(t *testing.T) {
	e := newEnv(t)
	info, fp := e.open("alice")
	fp.Output([]byte("old\n"))
	e.waitReplay("alice", info.ID, "old output", func(b []byte) bool { return string(b) == "old\n" })
	a := e.attach("alice", info.ID, 80, 24, false)
	if len(a.Replay) != 0 {
		t.Errorf("Replay = %q without replay", a.Replay)
	}
	fp.Output([]byte("new\n"))
	fp.Exit(0)
	if got := string(drain(t, a)); got != "new\n" {
		t.Errorf("live output = %q, want only the output after the attach", got)
	}
}

// TestF09_B_detachedTerminalNeverBlocksChild: with nobody attached (or an attachment that
// went away) the manager keeps draining, the child keeps running, and the scrollback
// shows the current screen when a device comes back (F-09 AC1, manager half).
func TestF09_B_detachedTerminalNeverBlocksChild(t *testing.T) {
	e := newEnv(t)
	info, fp := e.open("alice")
	gone := e.attach("alice", info.ID, 80, 24, false)
	gone.Close()
	gone.Close()                                            // idempotent
	chunk := bytes.Repeat([]byte("0123456789abcdef"), 4096) // 64 KiB
	var chunks [][]byte
	for i := 0; i < 128; i++ { // 8 MiB, twice the ring
		chunks = append(chunks, chunk)
	}
	produce(t, fp, chunks, 20*time.Second)
	fp.Output([]byte("current screen\n"))
	e.clk.Advance(10 * time.Minute)
	got := e.waitReplay("alice", info.ID, "the last output", func(b []byte) bool { return bytes.HasSuffix(b, []byte("current screen\n")) })
	if len(got) > 4<<20 {
		t.Errorf("scrollback is %d bytes, want at most 4 MiB", len(got))
	}
	if fp.Exited() || len(fp.Signals()) != 0 {
		t.Errorf("the process was stopped while detached: exited %v, signals %v", fp.Exited(), fp.Signals())
	}
	if i, ok := e.info("alice", info.ID); !ok || i.State != terminal.StateRunning {
		t.Errorf("terminal after 10 minutes detached = %+v (found %v), want running", i, ok)
	}
}

// TestF09_B_slowAttachmentDoesNotStallOthers: a device that never reads must not stall the
// child or another device; what it did get is an in-order prefix of the output.
func TestF09_B_slowAttachmentDoesNotStallOthers(t *testing.T) {
	e := newEnv(t)
	info, fp := e.open("alice")
	slow := e.attach("alice", info.ID, 80, 24, false)
	fast := e.attach("alice", info.ID, 80, 24, false)
	fastGot := make(chan []byte, 1)
	go func() {
		var got []byte
		for b := range fast.Output {
			got = append(got, b...)
		}
		fastGot <- got
	}()
	var want []byte
	var chunks [][]byte
	for i := 0; i < 128; i++ { // 8 MiB, each chunk one letter so a gap or swap shows
		c := bytes.Repeat([]byte{byte('a' + i%26)}, 64<<10)
		chunks = append(chunks, c)
		want = append(want, c...)
	}
	produce(t, fp, chunks, 30*time.Second)
	fp.Exit(0)
	select {
	case got := <-fastGot:
		if !bytes.Equal(got, want) {
			t.Fatalf("the fast device got %d bytes, want the %d bytes of the output in order", len(got), len(want))
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the fast device never saw the end of the terminal")
	}
	if got := drain(t, slow); !bytes.HasPrefix(want, got) {
		t.Errorf("the slow device got %d bytes that are not a gap-free prefix of the output", len(got))
	}
}

// TestF09_B_lastTyperSetsSize1To65535: the PTY size is the size of the device that typed
// last; sizes outside 1..65535 are invalid_argument.
func TestF09_B_lastTyperSetsSize1To65535(t *testing.T) {
	e := newEnv(t)
	info, fp := e.open("alice")
	size := func(cols, rows int) func() bool {
		return func() bool { c, r := fp.Size(); return c == cols && r == rows }
	}
	a := e.attach("alice", info.ID, 100, 30, true)
	b := e.attach("alice", info.ID, 120, 40, true)
	if err := a.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "A's size after A typed", size(100, 30))
	if err := b.Write([]byte("b")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "B's size after B typed", size(120, 40))

	if err := a.Resize(90, 25); err != nil { // A is not the last typer
		t.Fatalf("A.Resize: %v", err)
	}
	if err := b.Resize(121, 41); err != nil {
		t.Fatalf("B.Resize: %v", err)
	}
	eventually(t, "B's resize", size(121, 41))
	for _, s := range fp.Sizes() {
		if s == [2]int{90, 25} {
			t.Fatalf("a device that is not the last typer resized the PTY: %v", fp.Sizes())
		}
	}
	if err := a.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "A's current size after A typed again", size(90, 25))

	if err := b.Write([]byte("b")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][2]int{{0, 24}, {80, 0}, {65536, 24}, {80, 65536}, {-1, 5}, {5, -1}, {0, 0}} {
		if err := b.Resize(bad[0], bad[1]); !errors.Is(err, terminal.ErrInvalidArgument) {
			t.Errorf("Resize(%d, %d) = %v, want invalid_argument", bad[0], bad[1], err)
		}
		if _, err := e.tryAttach("alice", info.ID, bad[0], bad[1], false); !errors.Is(err, terminal.ErrInvalidArgument) {
			t.Errorf("Attach(%d, %d) = %v, want invalid_argument", bad[0], bad[1], err)
		}
	}
	for _, ok := range [][2]int{{1, 1}, {65535, 65535}, {1, 65535}} {
		if err := b.Resize(ok[0], ok[1]); err != nil {
			t.Fatalf("Resize(%d, %d) = %v, want nil", ok[0], ok[1], err)
		}
		eventually(t, fmt.Sprintf("size %dx%d", ok[0], ok[1]), size(ok[0], ok[1]))
	}
}

// TestF09_B_shutdownEndsEveryRunningTerminal: daemon stop ends all processes (plain shells
// do not survive a restart) and marks them exited.
func TestF09_B_shutdownEndsEveryRunningTerminal(t *testing.T) {
	e := newEnv(t)
	var ids []string
	for i := 0; i < 3; i++ {
		info, _ := e.open("alice")
		ids = append(ids, info.ID)
	}
	if err := e.m.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	for i, tid := range ids {
		if !e.sp.Proc(i).Exited() {
			t.Errorf("terminal %d still running after Shutdown", i)
		}
		if r, ok := e.row(tid); !ok || r.State != "exited" {
			t.Errorf("row %d after Shutdown = %+v (found %v), want exited", i, r, ok)
		}
	}
	e.restart()
	for i := 0; i < 3; i++ {
		e.open("alice")
	}
}
