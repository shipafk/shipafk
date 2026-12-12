// Package linkemu emulates one direction of a network link in process: messages are
// serialised one after another at a fixed bit rate, then delivered after a propagation
// delay. Built on the time package, so it runs on fake time inside testing/synctest.
package linkemu

import (
	"errors"
	"sync"
	"time"
)

// Config describes one direction of a link.
type Config struct {
	BitsPerSecond int64         // serialisation rate
	Delay         time.Duration // one-way propagation delay
}

type item struct {
	msg []byte
	at  time.Time // delivery time: serialised, then the propagation delay
}

// Link is one direction of an emulated link.
type Link struct {
	cfg    Config
	mu     sync.Mutex
	busy   time.Time // when the last queued message finishes serialising
	q      []item
	added  chan struct{} // wakes a Read waiting on an empty queue
	closed chan struct{}
	once   sync.Once
}

// New returns an idle link.
func New(cfg Config) *Link {
	return &Link{cfg: cfg, added: make(chan struct{}, 1), closed: make(chan struct{})}
}

// Write queues a copy of msg behind every earlier message and never blocks. The returned
// channel is closed when the last bit of msg has been serialised (it left the socket).
func (l *Link) Write(msg []byte) <-chan struct{} {
	now := time.Now()
	l.mu.Lock()
	start := l.busy
	if start.Before(now) { // an idle link starts now: no burst from idle time
		start = now
	}
	l.busy = start.Add(time.Duration(int64(len(msg)) * 8 * int64(time.Second) / l.cfg.BitsPerSecond))
	l.q = append(l.q, item{msg: append([]byte(nil), msg...), at: l.busy.Add(l.cfg.Delay)})
	end := l.busy
	l.mu.Unlock()
	select {
	case l.added <- struct{}{}:
	default:
	}
	done := make(chan struct{})
	time.AfterFunc(end.Sub(now), func() { close(done) })
	return done
}

var errClosed = errors.New("linkemu: link closed")

// Read blocks until the next message is delivered, in write order. It returns an error
// once the link is closed.
func (l *Link) Read() ([]byte, error) {
	for {
		select {
		case <-l.closed:
			return nil, errClosed
		default:
		}
		l.mu.Lock()
		var wait <-chan struct{} = l.added
		var timer *time.Timer
		if len(l.q) > 0 {
			d := time.Until(l.q[0].at)
			if d <= 0 {
				msg := l.q[0].msg
				l.q[0] = item{}
				l.q = l.q[1:]
				l.mu.Unlock()
				return msg, nil
			}
			timer = time.NewTimer(d)
			wait = nil
		}
		l.mu.Unlock()
		var fire <-chan time.Time
		if timer != nil {
			fire = timer.C
		}
		select {
		case <-wait:
		case <-fire:
		case <-l.closed:
			if timer != nil {
				timer.Stop()
			}
			return nil, errClosed
		}
	}
}

// Close stops the link; blocked and later Reads return an error.
func (l *Link) Close() { l.once.Do(func() { close(l.closed) }) }
