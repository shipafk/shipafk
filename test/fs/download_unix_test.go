//go:build integration && !windows

package fs_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/test/harness"
)

func openFDCount(t *testing.T) int {
	t.Helper()
	es, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(es)
}

// A download whose connection dies while the server waits for credit leaves no goroutine
// and no open file behind.
func TestF11_B_downloadNoGoroutineOrFdLeakAfterConnectionLoss(t *testing.T) {
	u := newUpRig(t)
	reg, ok := daemon.Lookup[*conn.Registry](u.rig.Deps)
	if !ok {
		t.Fatal("no connection registry")
	}
	seeded(t, filepath.Join(u.root, "long.bin"), 11, 64*mib)
	base, fds := harness.NewBaseline(), openFDCount(t)
	d2 := u.rig.PairDevice(t, u.owner)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	b := u.dbegin(d2.Client, "long.bin", 0)
	ch, err := d2.Client.OpenChannel(ctx, "download", b.Download)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ch.Read(ctx); err != nil {
		t.Fatal(err)
	}
	// Stop reading: the server blocks on credit with the file open. Then the link dies.
	time.Sleep(100 * time.Millisecond)
	reg.CloseDevice(d2.DeviceID)
	_ = d2.Client.Close()
	base.Check(t)
	deadline := time.Now().Add(5 * time.Second)
	for openFDCount(t) > fds {
		if time.Now().After(deadline) {
			t.Fatalf("%d open descriptors after the connection loss, %d before the device connected", openFDCount(t), fds)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
