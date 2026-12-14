//go:build darwin || linux

package pace_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/shipafk/shipafk/internal/transport/pace"
)

const (
	frame   = 16 << 10  // one mux frame (mux.InFlightCap) per write
	rcvBuf  = 64 << 10  // receiver SO_RCVBUF, set before accept
	sndBuf  = 512 << 10 // writer SO_SNDBUF, set before connect: what an unpaced socket queues
	stalled = 300 * time.Millisecond
)

var quiet = slog.New(slog.DiscardHandler)

// bufPair is a loopback pair with fixed buffers: the dialed writer and the accepted receiver.
func bufPair(t *testing.T) (w, r *net.TCPConn) {
	t.Helper()
	opt := func(name, level int, v int) func(string, string, syscall.RawConn) error {
		return func(_, _ string, rc syscall.RawConn) error {
			var serr error
			if err := rc.Control(func(fd uintptr) { serr = unix.SetsockoptInt(int(fd), level, name, v) }); err != nil {
				return err
			}
			return serr
		}
	}
	lc := net.ListenConfig{Control: opt(unix.SO_RCVBUF, unix.SOL_SOCKET, rcvBuf)}
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	d := net.Dialer{Control: opt(unix.SO_SNDBUF, unix.SOL_SOCKET, sndBuf)}
	dc, err := d.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	ac, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dc.Close(); _ = ac.Close() })
	return dc.(*net.TCPConn), ac.(*net.TCPConn)
}

// fill writes frames to c, whose peer reads nothing, until one write makes no progress for
// `stalled`, and returns the bytes the kernel accepted.
func fill(t *testing.T, c net.Conn) int64 {
	t.Helper()
	buf := make([]byte, frame)
	var total int64
	for total < 64<<20 {
		if err := c.SetWriteDeadline(time.Now().Add(stalled)); err != nil {
			t.Fatal(err)
		}
		n, err := c.Write(buf)
		total += int64(n)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return total
		}
		if err != nil {
			t.Fatalf("write after %d bytes: %v", total, err)
		}
	}
	t.Fatalf("the peer reads nothing, yet %d bytes were accepted", total)
	return 0
}

func sockOpt(t *testing.T, c *net.TCPConn, level, name int) int {
	t.Helper()
	rc, err := c.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var v int
	var gerr error
	if err := rc.Control(func(fd uintptr) { v, gerr = unix.GetsockoptInt(int(fd), level, name) }); err != nil || gerr != nil {
		t.Fatalf("getsockopt: %v %v", err, gerr)
	}
	return v
}

// D-62: a paced writer whose peer reads nothing gets at most the receiver's buffer plus the
// low-water mark plus one frame into the kernel; an unpaced one with the same buffers queues
// its whole send buffer. On darwin this needs the write gate (write() ignores the option).
func TestD62_wrappedWriterQueuesAtMostTheMarkPlusOneFrame(t *testing.T) {
	pw, pr := bufPair(t)
	paced := fill(t, pace.Wrap(pw, quiet))
	uw, _ := bufPair(t)
	unpaced := fill(t, uw)
	rcv := int64(sockOpt(t, pr, unix.SOL_SOCKET, unix.SO_RCVBUF))
	bound := rcv + pace.NotSentLowat + frame + frame // one more frame: window and segment rounding
	t.Logf("accepted with the peer not reading: paced %d bytes (bound %d: receiver buffer %d, mark %d, frame %d), unpaced %d bytes (send buffer %d)",
		paced, bound, rcv, pace.NotSentLowat, frame, unpaced, sockOpt(t, uw, unix.SOL_SOCKET, unix.SO_SNDBUF))
	if paced > bound {
		t.Errorf("paced writer queued %d bytes, more than %d: the unsent queue is not bounded", paced, bound)
	}
	if unpaced < paced+sndBuf/2 {
		t.Errorf("unpaced writer queued only %d bytes against %d paced: the probe proves nothing", unpaced, paced)
	}
}

// Data written through the wrapper arrives intact and in order while the same connection is
// read concurrently, with a small receiver buffer so the gate holds writes back.
func TestD62_wrappedConnCarriesDataBothWaysIntact(t *testing.T) {
	w, r := bufPair(t)
	c := pace.Wrap(w, quiet)
	deadline := time.Now().Add(time.Minute)
	for _, x := range []net.Conn{c, r} {
		if err := x.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
	}
	const size = 8 << 20
	var wg sync.WaitGroup
	send := func(dst net.Conn, seed byte, sum *[32]byte, errp *error) {
		defer wg.Done()
		src := rand.NewChaCha8([32]byte{seed})
		sizes := rand.New(rand.NewPCG(uint64(seed), 1))
		h := sha256.New()
		buf := make([]byte, 40000)
		for left := size; left > 0; {
			p := buf[:min(left, 1+sizes.IntN(len(buf)))]
			_, _ = src.Read(p)
			h.Write(p)
			if _, err := dst.Write(p); err != nil {
				*errp = err
				return
			}
			left -= len(p)
		}
		copy(sum[:], h.Sum(nil))
	}
	recv := func(src net.Conn, sum *[32]byte, errp *error) {
		defer wg.Done()
		h := sha256.New()
		if _, err := io.CopyN(h, src, size); err != nil {
			*errp = err
			return
		}
		copy(sum[:], h.Sum(nil))
	}
	var sent, got, back, echoed [32]byte
	errs := make([]error, 4)
	wg.Add(4)
	go send(c, 1, &sent, &errs[0])
	go recv(r, &got, &errs[1])
	go send(r, 2, &back, &errs[2])
	go recv(c, &echoed, &errs[3])
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sent[:], got[:]) || !bytes.Equal(back[:], echoed[:]) {
		t.Error("data through the wrapper differs from the data sent")
	}
}

// cpu is the process's user plus system time so far.
func cpu(t *testing.T) time.Duration {
	t.Helper()
	var ru unix.Rusage
	if err := unix.Getrusage(unix.RUSAGE_SELF, &ru); err != nil {
		t.Fatal(err)
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// A write held back by the gate ends at the write deadline with a timeout, and the wait is
// left to the poller: it does not spin.
func TestD62_gatedWriteHonoursTheWriteDeadline(t *testing.T) {
	w, _ := bufPair(t)
	c := pace.Wrap(w, quiet)
	fill(t, c)
	const wait = 500 * time.Millisecond
	if err := c.SetWriteDeadline(time.Now().Add(wait)); err != nil {
		t.Fatal(err)
	}
	start, used := time.Now(), cpu(t)
	_, err := c.Write(make([]byte, frame))
	elapsed, used := time.Since(start), cpu(t)-used
	var ne net.Error
	if !errors.Is(err, os.ErrDeadlineExceeded) || !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("gated write: %v, want a timeout", err)
	}
	if elapsed > 10*time.Second {
		t.Errorf("gated write returned after %v, deadline was %v", elapsed, wait)
	}
	if used > elapsed/2 {
		t.Errorf("the process used %v of CPU during a %v gated wait: the gate spins", used, elapsed)
	}
}

// Close ends a write held back by the gate with net.ErrClosed, and its goroutine returns.
func TestD62_closeEndsAGatedWrite(t *testing.T) {
	w, _ := bufPair(t)
	c := pace.Wrap(w, quiet)
	fill(t, c)
	if err := c.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := c.Write(make([]byte, frame))
		done <- err
	}()
	// The writer must be parked in the poller (waiting for writability) before Close.
	parked := false
	for end := time.Now().Add(10 * time.Second); !parked && time.Now().Before(end); {
		buf := make([]byte, 1<<20)
		parked = strings.Contains(string(buf[:runtime.Stack(buf, true)]), "(*pollDesc).waitWrite")
		runtime.Gosched()
	}
	if !parked {
		t.Fatal("the write never waited for writability")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("gated write after Close: %v, want net.ErrClosed", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not end the gated write")
	}
}
