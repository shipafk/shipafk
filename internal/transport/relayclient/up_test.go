package relayclient_test

import (
	"context"
	"testing"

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
