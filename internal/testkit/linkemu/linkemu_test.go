package linkemu_test

// The emulator must model serialisation honestly (S16 reviewer focus): one message at a
// time at the configured rate, no burst after idle, then the propagation delay; FIFO;
// Write copies and never blocks. 12,500 bytes take exactly 10 ms at 10 Mbit/s.

import (
	"bytes"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shipafk/shipafk/internal/testkit/linkemu"
)

const (
	rate10M = 10_000_000
	msg10ms = 12500 // bytes serialised in 10 ms at 10 Mbit/s
	ms      = time.Millisecond
)

func pattern(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = seed + byte(i*13)
	}
	return b
}

func wantAt(t *testing.T, start time.Time, want time.Duration, what string) {
	t.Helper()
	if got := time.Since(start); got != want {
		t.Fatalf("%s at %v, want %v", what, got, want)
	}
}

func read(t *testing.T, l *linkemu.Link, want []byte, what string) {
	t.Helper()
	got, err := l.Read()
	if err != nil {
		t.Fatalf("%s: Read: %v", what, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s: delivered %d bytes, want the %d written", what, len(got), len(want))
	}
}

func TestF02_B_linkemuSerialisesAtRateThenDelays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := linkemu.New(linkemu.Config{BitsPerSecond: rate10M, Delay: 10 * ms})
		defer l.Close()
		start := time.Now()
		a, b := pattern(msg10ms, 1), pattern(msg10ms, 2)
		da := l.Write(a)
		db := l.Write(b)
		wantAt(t, start, 0, "Write returned")
		<-da
		wantAt(t, start, 10*ms, "first message serialised")
		<-db
		wantAt(t, start, 20*ms, "second message serialised (one after the other)")
		read(t, l, a, "first message")
		wantAt(t, start, 20*ms, "first message delivered")
		read(t, l, b, "second message")
		wantAt(t, start, 30*ms, "second message delivered")
	})
}

func TestF02_B_linkemuIdleLinkGivesNoBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := linkemu.New(linkemu.Config{BitsPerSecond: rate10M, Delay: 5 * ms})
		defer l.Close()
		<-l.Write(pattern(msg10ms, 1))
		read(t, l, pattern(msg10ms, 1), "warm-up message")
		time.Sleep(time.Second)
		start := time.Now()
		var done []<-chan struct{}
		for i := range 3 {
			done = append(done, l.Write(pattern(msg10ms, byte(10+i))))
		}
		for i, d := range done {
			<-d
			wantAt(t, start, time.Duration(i+1)*10*ms, "message serialised after an idle second")
		}
		for i := range 3 {
			read(t, l, pattern(msg10ms, byte(10+i)), "message after idle")
		}
		wantAt(t, start, 35*ms, "last message delivered")
	})
}

func TestF02_B_linkemuCopiesKeepsOrderNeverBlocksAndCloses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := linkemu.New(linkemu.Config{BitsPerSecond: rate10M, Delay: ms})
		start := time.Now()
		var want [][]byte
		for i := range 100 {
			msg := pattern(10000+i, byte(i))
			want = append(want, bytes.Clone(msg))
			l.Write(msg)
			msg[0] ^= 0xff // the link holds its own copy
		}
		wantAt(t, start, 0, "100 Writes of about 1 MB returned")
		for i, w := range want {
			read(t, l, w, fmt.Sprintf("message %d", i))
		}
		errc := make(chan error, 1)
		go func() {
			_, err := l.Read()
			errc <- err
		}()
		time.Sleep(time.Second)
		l.Close()
		if err := <-errc; err == nil {
			t.Fatalf("Read blocked across Close returned no error")
		}
		if _, err := l.Read(); err == nil {
			t.Fatalf("Read after Close returned no error")
		}
	})
}
