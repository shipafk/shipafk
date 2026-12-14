package pace_test

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/transport/pace"
	"github.com/shipafk/shipafk/test/harness"
)

const (
	fastSize  = 64 << 20 // at least 64 MiB per download (D-62 fast-link guard)
	fastShare = 0.80     // paced goodput keeps at least 80% of the unpaced one
	fastRuns  = 2        // interleaved runs per mode; the best of each is compared
)

// Fast-link guard (D-62): pacing limits only unsent bytes, so a real download over plain
// loopback through the real daemon must keep at least 80% of the goodput it has with pacing
// disabled in the same run.
func TestD62_fastLinkDownloadKeepsThroughputWithPacing(t *testing.T) {
	var mods []daemon.Module
	for _, m := range daemon.Registered() {
		if m.Order == daemon.OrderProject || m.Order == daemon.OrderFS {
			mods = append(mods, m)
		}
	}
	slices.SortFunc(mods, func(a, b daemon.Module) int { return cmp.Compare(a.Order, b.Order) })
	if len(mods) != 2 {
		t.Fatalf("%d project and fs modules registered, want 2", len(mods))
	}
	rig := harness.Start(t, harness.Options{Modules: mods})
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(root, "big.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(f, rand.NewChaCha8([32]byte{0x62}), fastSize); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	project := "01J" + strings.Repeat("F", 23)
	if _, err := rig.DB.Exec(`INSERT INTO projects(id, slug, name, path, adopted, default_branch, created_at) VALUES (?,?,?,?,1,'main',?)`,
		project, "fast", "fast", root, time.Now().UnixMilli()); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	owner := rig.PairOwner(t)

	// download dials a new connection, so pacing (or its absence) applies at its accept.
	download := func() float64 {
		c := rig.Dial(t, owner)
		defer c.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		raw, err := c.Call(ctx, "fs.download.begin", map[string]any{"project_id": project, "root": "main", "path": "big.bin", "offset": 0}, nil)
		if err != nil {
			t.Fatalf("fs.download.begin: %v", err)
		}
		var begun struct {
			Download string `json:"download"`
		}
		if err := json.Unmarshal(raw, &begun); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		ch, err := c.OpenChannel(ctx, "download", begun.Download)
		if err != nil {
			t.Fatalf("OpenChannel(download): %v", err)
		}
		var n int64
		for {
			p, err := ch.Read(ctx)
			n += int64(len(p))
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("download read after %d bytes: %v", n, err)
			}
		}
		if n != fastSize {
			t.Fatalf("downloaded %d bytes, want %d", n, fastSize)
		}
		return float64(n*8) / time.Since(start).Seconds()
	}
	var paced, unpaced float64
	for range fastRuns {
		func() {
			defer pace.Disable()()
			unpaced = max(unpaced, download())
		}()
		paced = max(paced, download())
	}
	t.Logf("fast link: %d MiB download, goodput paced %.1f Mbit/s, unpaced %.1f Mbit/s (best of %d each)",
		fastSize>>20, paced/1e6, unpaced/1e6, fastRuns)
	if paced < fastShare*unpaced {
		t.Errorf("paced goodput %.1f Mbit/s is below %.0f%% of the unpaced %.1f Mbit/s: pacing caps throughput",
			paced/1e6, fastShare*100, unpaced/1e6)
	}
}
