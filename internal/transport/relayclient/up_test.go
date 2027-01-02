package relayclient_test

import (
	"context"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/transport/relayclient"
)

func TestF03_upTellsWhetherTheControlSocketIsUp(t *testing.T) {
	r, _ := startRig(t)
	var rec pipeRec
	c, err := relayclient.New(relayclient.Config{URL: r.url, Identity: newIdentity(t), Serve: rec.serve, Logger: discard()})
	if err != nil {
		t.Fatal(err)
	}
	up := func() bool { _, ok := c.Up(); return ok }
	if up() {
		t.Fatal("up before the client runs")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	waitFor(t, "the control socket to be up", up)
	if since, _ := c.Up(); since.IsZero() {
		t.Error("up without a time")
	}
	cancel()
	<-done
	if up() {
		t.Error("still up after the client ended")
	}
}

// A machine that was frozen has dead sockets that nobody has closed: Redial opens another at
// once, while the relay still holds the old one.
func TestF32_redialReplacesAControlSocketThatLooksAlive(t *testing.T) {
	r, logs := startRig(t)
	var rec pipeRec
	c, err := relayclient.New(relayclient.Config{URL: r.url, Identity: newIdentity(t), Serve: rec.serve, Logger: discard()})
	if err != nil {
		t.Fatal(err)
	}
	c.Redial() // before it runs: it costs one more try and blocks nothing
	c.Redial()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	up := func() bool { _, ok := c.Up(); return ok }
	waitFor(t, "the control socket to be up", up)
	before, first := logs.get(logControlUp), func() time.Time { at, _ := c.Up(); return at }()

	c.Redial()
	waitFor(t, "another control socket", func() bool {
		at, ok := c.Up()
		return ok && at.After(first) && logs.get(logControlUp) > before
	})
	cancel()
	<-done
	if up() {
		t.Error("still up after the client ended")
	}
}
