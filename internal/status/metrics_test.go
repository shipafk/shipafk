package status

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/balloon"
)

// ---- helpers ----

var errUnreadable = errors.New("unreadable")

// failures records the values a source could not read.
type failures map[string]error

func (f failures) add(value string, err error) { f[value] = err }

func noWait(context.Context, time.Duration) error { return nil }

func show[T any](p *T) any {
	if p == nil {
		return "null"
	}
	return *p
}

func wantInt(t *testing.T, name string, got *int64, want int64) {
	t.Helper()
	if got == nil || *got != want {
		t.Errorf("%s = %v, want %d", name, show(got), want)
	}
}

func wantPct(t *testing.T, got *float64, want float64) {
	t.Helper()
	if got == nil || math.Abs(*got-want) > 0.01 {
		t.Errorf("cpu = %v, want %v", show(got), want)
	}
}

func wantFailed(t *testing.T, got failures, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("failed values = %v, want %v", got, want)
		return
	}
	for _, value := range want {
		if got[value] == nil {
			t.Errorf("failed values = %v, want %v", got, want)
		}
	}
}

// ---- Linux ----

const (
	statBefore = `cpu  1000 0 500 8000 500 0 0 0 0 0
cpu0 500 0 250 4000 250 0 0 0 0 0
cpu1 500 0 250 4000 250 0 0 0 0 0
cpu2 0 0 0 0 0 0 0 0 0 0
cpu3 0 0 0 0 0 0 0 0 0 0
intr 12345
ctxt 67890
`
	// 1000 ticks later: 400 of them idle or waiting, so 60 percent busy. The guest time is
	// already part of the user time and must not count twice.
	statAfter = `cpu  1400 0 700 8300 600 0 0 0 100 0
cpu0 700 0 350 4150 300 0 0 0 0 0
cpu1 700 0 350 4150 300 0 0 0 0 0
cpu2 0 0 0 0 0 0 0 0 0 0
cpu3 0 0 0 0 0 0 0 0 0 0
intr 12999
`
	meminfo = `MemTotal:       16000000 kB
MemFree:         1000000 kB
MemAvailable:   12000000 kB
Buffers:          200000 kB
HugePages_Total:       0
`
)

// fakeLinux serves the files of a Linux system. A file listed twice changes after the first
// read; the clock moves by the length of each wait.
func fakeLinux(files map[string][]string) linuxSource {
	now := time.Unix(1000, 0)
	reads := map[string]int{}
	return linuxSource{
		readFile: func(path string) ([]byte, error) {
			v, ok := files[path]
			if !ok {
				return nil, fs.ErrNotExist
			}
			i := min(reads[path], len(v)-1)
			reads[path]++
			return []byte(v[i]), nil
		},
		wait: func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil },
		now:  func() time.Time { return now },
	}
}

func hostFiles() map[string][]string {
	return map[string][]string{
		"/proc/stat":    {statBefore, statAfter},
		"/proc/meminfo": {meminfo},
		"/proc/uptime":  {"3600.75 7000.10\n"},
	}
}

func readLinux(files map[string][]string) (Metrics, failures) {
	failed := failures{}
	return linuxMetrics(context.Background(), fakeLinux(files), failed.add), failed
}

func TestF29_linuxHostSamples(t *testing.T) {
	m, failed := readLinux(hostFiles())
	wantPct(t, m.CPUPct, 60)
	wantInt(t, "mem_total", m.MemTotal, 16000000*1024)
	wantInt(t, "mem_used", m.MemUsed, 4000000*1024) // total minus available, not minus free
	wantInt(t, "uptime_s", m.UptimeS, 3600)
	wantFailed(t, failed)
}

func TestF33_memoryThatAHostedMachineLentIsNotUsed(t *testing.T) {
	t.Setenv(balloon.EnvAwakeFile, "/run/awake")
	files := hostFiles()
	page := int64(os.Getpagesize())
	files["/proc/vmstat"] = []string{"balloon_inflate 30000\nballoon_deflate 10000\n"}
	m, failed := readLinux(files)
	wantInt(t, "mem_total", m.MemTotal, 16000000*1024)
	wantInt(t, "mem_used", m.MemUsed, 4000000*1024-20000*page)
	wantFailed(t, failed)

	files["/proc/vmstat"] = []string{"balloon_inflate 99999999\n"} // more than there is
	m, _ = readLinux(files)
	wantInt(t, "mem_used", m.MemUsed, 0)
}

func TestF29_linuxContainerWithLowerLimits(t *testing.T) {
	const gib = int64(1) << 30
	for name, group := range map[string]map[string][]string{
		"cgroup v2": {
			"/sys/fs/cgroup/memory.max":     {strconv.FormatInt(4*gib, 10) + "\n"},
			"/sys/fs/cgroup/memory.current": {strconv.FormatInt(3*gib, 10) + "\n"},
			"/sys/fs/cgroup/memory.stat":    {"anon 1\nfile 2\ninactive_file " + strconv.FormatInt(gib, 10) + "\n"},
			"/sys/fs/cgroup/cpu.max":        {"200000 100000\n"},
			// 750 ms of processor time in 500 ms on 2 processors: 75 percent.
			"/sys/fs/cgroup/cpu.stat": {"usage_usec 1000000\nuser_usec 1\n", "usage_usec 1750000\nuser_usec 2\n"},
		},
		"cgroup v1": {
			"/sys/fs/cgroup/memory/memory.limit_in_bytes": {strconv.FormatInt(4*gib, 10) + "\n"},
			"/sys/fs/cgroup/memory/memory.usage_in_bytes": {strconv.FormatInt(3*gib, 10) + "\n"},
			"/sys/fs/cgroup/memory/memory.stat": {
				"inactive_file 7\ntotal_inactive_file " + strconv.FormatInt(gib, 10) + "\n",
			},
			"/sys/fs/cgroup/cpu/cpu.cfs_quota_us":  {"200000\n"},
			"/sys/fs/cgroup/cpu/cpu.cfs_period_us": {"100000\n"},
			"/sys/fs/cgroup/cpuacct/cpuacct.usage": {"1000000000\n", "1750000000\n"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			files := hostFiles()
			for path, content := range group {
				files[path] = content
			}
			m, failed := readLinux(files)
			wantPct(t, m.CPUPct, 75)
			wantInt(t, "mem_total", m.MemTotal, 4*gib)
			wantInt(t, "mem_used", m.MemUsed, 2*gib)
			wantInt(t, "uptime_s", m.UptimeS, 3600)
			wantFailed(t, failed)
		})
	}
}

func TestF29_linuxLimitsThatAreNotLowerAreIgnored(t *testing.T) {
	for name, group := range map[string]map[string]string{
		"cgroup v2 without limits": {"memory.max": "max\n", "cpu.max": "max 100000\n"},
		"cgroup v2 above the host": {"memory.max": "99000000000\n", "cpu.max": "800000 100000\n"},
		"cgroup v1 without limits": {
			"memory/memory.limit_in_bytes": "9223372036854771712\n", "cpu/cpu.cfs_quota_us": "-1\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			files := hostFiles()
			for path, content := range group {
				files["/sys/fs/cgroup/"+path] = []string{content}
			}
			m, failed := readLinux(files)
			wantPct(t, m.CPUPct, 60)
			wantInt(t, "mem_total", m.MemTotal, 16000000*1024)
			wantInt(t, "mem_used", m.MemUsed, 4000000*1024)
			wantFailed(t, failed)
		})
	}
}

func TestF29_3_linuxUnreadableValueIsNullAndTheOthersAreThere(t *testing.T) {
	cases := []struct {
		name   string
		change func(map[string][]string)
		failed []string
		nulls  [4]bool // cpu, mem_used, mem_total, uptime_s
	}{
		{"no /proc/stat", func(f map[string][]string) { delete(f, "/proc/stat") },
			[]string{"cpu"}, [4]bool{true, false, false, false}},
		{"counters that stand still", func(f map[string][]string) { f["/proc/stat"] = []string{statBefore} },
			[]string{"cpu"}, [4]bool{true, false, false, false}},
		{"no /proc/meminfo", func(f map[string][]string) { delete(f, "/proc/meminfo") },
			[]string{"memory_total", "memory_used"}, [4]bool{false, true, true, false}},
		{"no MemAvailable", func(f map[string][]string) { f["/proc/meminfo"] = []string{"MemTotal: 100 kB\n"} },
			[]string{"memory_used"}, [4]bool{false, true, false, false}},
		{"no /proc/uptime", func(f map[string][]string) { delete(f, "/proc/uptime") },
			[]string{"uptime"}, [4]bool{false, false, false, true}},
		{"a limit without its use", func(f map[string][]string) { f["/sys/fs/cgroup/memory.max"] = []string{"1048576\n"} },
			[]string{"memory_used"}, [4]bool{false, true, false, false}},
		{"a limit that is no number", func(f map[string][]string) { f["/sys/fs/cgroup/memory.max"] = []string{"lots\n"} },
			[]string{"memory_total", "memory_used"}, [4]bool{false, true, true, false}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			files := hostFiles()
			c.change(files)
			m, failed := readLinux(files)
			got := [4]bool{m.CPUPct == nil, m.MemUsed == nil, m.MemTotal == nil, m.UptimeS == nil}
			if got != c.nulls {
				t.Errorf("null (cpu, mem_used, mem_total, uptime_s) = %v, want %v", got, c.nulls)
			}
			wantFailed(t, failed, c.failed...)
		})
	}
}

// ---- macOS ----

const (
	topOutput = `Processes: 612 total, 3 running, 609 sleeping, 3120 threads
2026/12/24 10:00:00
Load Avg: 2.10, 1.90, 1.80
CPU usage: 3.10% user, 6.90% sys, 90.0% idle
PhysMem: 15G used (2400M wired, 1100M compressor), 900M unused.

Processes: 612 total, 4 running, 608 sleeping, 3121 threads
2026/12/24 10:00:01
Load Avg: 2.10, 1.90, 1.80
CPU usage: 30.25% user, 12.25% sys, 57.50% idle
PhysMem: 15G used (2400M wired, 1100M compressor), 900M unused.
`
	vmStatOutput = `Mach Virtual Memory Statistics: (page size of 16384 bytes)
Pages free:                               10000.
Pages active:                            400000.
Pages inactive:                          200000.
Pages speculative:                         5000.
Pages throttled:                              0.
Pages wired down:                        150000.
Pages purgeable:                           9000.
`
)

func fakeDarwin() darwinSource {
	return darwinSource{
		top:      func(context.Context) ([]byte, error) { return []byte(topOutput), nil },
		vmStat:   func(context.Context) ([]byte, error) { return []byte(vmStatOutput), nil },
		memSize:  func() (uint64, error) { return 17179869184, nil },
		bootTime: func() (time.Time, error) { return time.Unix(1000, 500), nil },
		now:      func() time.Time { return time.Unix(91000, 0) },
	}
}

func TestF29_darwinSamples(t *testing.T) {
	failed := failures{}
	m := darwinMetrics(context.Background(), fakeDarwin(), failed.add)
	wantPct(t, m.CPUPct, 42.5) // the second sample, not the first
	wantInt(t, "mem_total", m.MemTotal, 17179869184)
	wantInt(t, "mem_used", m.MemUsed, 17179869184-(10000+200000+5000)*16384)
	wantInt(t, "uptime_s", m.UptimeS, 89999)
	wantFailed(t, failed)
}

func TestF29_3_darwinUnreadableValueIsNullAndTheOthersAreThere(t *testing.T) {
	broken := func(context.Context) ([]byte, error) { return nil, errUnreadable }
	cases := []struct {
		name   string
		change func(*darwinSource)
		failed []string
		nulls  [4]bool // cpu, mem_used, mem_total, uptime_s
	}{
		{"top fails", func(s *darwinSource) { s.top = broken }, []string{"cpu"}, [4]bool{true, false, false, false}},
		{"top gives one sample", func(s *darwinSource) {
			s.top = func(context.Context) ([]byte, error) { return []byte("CPU usage: 1% user, 1% sys, 98% idle\n"), nil }
		}, []string{"cpu"}, [4]bool{true, false, false, false}},
		{"vm_stat fails", func(s *darwinSource) { s.vmStat = broken },
			[]string{"memory_used"}, [4]bool{false, true, false, false}},
		{"vm_stat lacks a count", func(s *darwinSource) {
			s.vmStat = func(context.Context) ([]byte, error) {
				return []byte("(page size of 16384 bytes)\nPages free: 1.\n"), nil
			}
		}, []string{"memory_used"}, [4]bool{false, true, false, false}},
		{"no memory size", func(s *darwinSource) { s.memSize = func() (uint64, error) { return 0, errUnreadable } },
			[]string{"memory_total", "memory_used"}, [4]bool{false, true, true, false}},
		{"no boot time", func(s *darwinSource) {
			s.bootTime = func() (time.Time, error) { return time.Time{}, errUnreadable }
		}, []string{"uptime"}, [4]bool{false, false, false, true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src, failed := fakeDarwin(), failures{}
			c.change(&src)
			m := darwinMetrics(context.Background(), src, failed.add)
			got := [4]bool{m.CPUPct == nil, m.MemUsed == nil, m.MemTotal == nil, m.UptimeS == nil}
			if got != c.nulls {
				t.Errorf("null (cpu, mem_used, mem_total, uptime_s) = %v, want %v", got, c.nulls)
			}
			wantFailed(t, failed, c.failed...)
		})
	}
}

// ---- Windows ----

func fakeWindows() windowsSource {
	calls := 0
	return windowsSource{
		// The kernel time includes the idle time: of 1000 ticks 250 are idle.
		systemTimes: func() (uint64, uint64, uint64, error) {
			calls++
			if calls == 1 {
				return 5000, 7000, 2000, nil
			}
			return 5250, 7600, 2400, nil
		},
		memory: func() (uint64, uint64, error) { return 16 << 30, 10 << 30, nil },
		uptime: func() (time.Duration, error) { return 90061*time.Second + 999*time.Millisecond, nil },
		wait:   noWait,
	}
}

func TestF29_windowsSamples(t *testing.T) {
	failed := failures{}
	m := windowsMetrics(context.Background(), fakeWindows(), failed.add)
	wantPct(t, m.CPUPct, 75)
	wantInt(t, "mem_total", m.MemTotal, 16<<30)
	wantInt(t, "mem_used", m.MemUsed, 6<<30)
	wantInt(t, "uptime_s", m.UptimeS, 90061)
	wantFailed(t, failed)
}

func TestF29_3_windowsUnreadableValueIsNullAndTheOthersAreThere(t *testing.T) {
	cases := []struct {
		name   string
		change func(*windowsSource)
		failed []string
		nulls  [4]bool // cpu, mem_used, mem_total, uptime_s
	}{
		{"no system times", func(s *windowsSource) {
			s.systemTimes = func() (uint64, uint64, uint64, error) { return 0, 0, 0, errUnreadable }
		}, []string{"cpu"}, [4]bool{true, false, false, false}},
		{"no memory status", func(s *windowsSource) {
			s.memory = func() (uint64, uint64, error) { return 0, 0, errUnreadable }
		}, []string{"memory_total", "memory_used"}, [4]bool{false, true, true, false}},
		{"no tick count", func(s *windowsSource) {
			s.uptime = func() (time.Duration, error) { return 0, errUnreadable }
		}, []string{"uptime"}, [4]bool{false, false, false, true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src, failed := fakeWindows(), failures{}
			c.change(&src)
			m := windowsMetrics(context.Background(), src, failed.add)
			got := [4]bool{m.CPUPct == nil, m.MemUsed == nil, m.MemTotal == nil, m.UptimeS == nil}
			if got != c.nulls {
				t.Errorf("null (cpu, mem_used, mem_total, uptime_s) = %v, want %v", got, c.nulls)
			}
			wantFailed(t, failed, c.failed...)
		})
	}
}

// ---- disk ----

func TestF29_diskUsedIsTotalMinusAvailable(t *testing.T) {
	var m Metrics
	failed := failures{}
	var asked string
	setDisk(&m, "data", func(path string) (uint64, uint64, error) {
		asked = path
		return 30, 100, nil
	}, failed.add)
	if asked != "data" {
		t.Errorf("measured %q, want the folder given", asked)
	}
	wantInt(t, "disk_total", m.DiskTotal, 100)
	wantInt(t, "disk_used", m.DiskUsed, 70)
	wantFailed(t, failed)
}

// This one reads the real system: only the folder's volume decides whether there are disk
// values.
func TestF29_3_readerMeasuresTheFolderItWasGiven(t *testing.T) {
	there := NewReader(t.TempDir(), nil).Read(context.Background())
	if there.DiskTotal == nil || there.DiskUsed == nil || *there.DiskUsed > *there.DiskTotal {
		t.Errorf("disk of an existing folder = %v of %v, want both, used within total",
			show(there.DiskUsed), show(there.DiskTotal))
	}
	missing := NewReader(filepath.Join(t.TempDir(), "missing"), nil).Read(context.Background())
	if missing.DiskTotal != nil || missing.DiskUsed != nil {
		t.Errorf("disk of a missing folder = %v of %v, want null", show(missing.DiskUsed), show(missing.DiskTotal))
	}
	if missing.MemTotal == nil {
		t.Error("mem_total is null when only the disk cannot be read")
	}
}

// ---- the shared reader ----

type metricsClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *metricsClock) read() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *metricsClock) add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// metricsReader is a reader whose readings come from sample and whose time only moves by hand.
func metricsReader(sample sampler) (*Reader, *metricsClock) {
	c := &metricsClock{now: time.Unix(1000, 0)}
	r := NewReader("data", nil)
	r.sample, r.now = sample, c.read
	return r, c
}

func TestF29_readerReadsOnlyWhenAskedAndAtMostEveryTwoSeconds(t *testing.T) {
	reads := 0
	r, c := metricsReader(func(_ context.Context, dir string, _ failFunc) Metrics {
		if dir != "data" {
			t.Errorf("sampled %q, want the folder of the reader", dir)
		}
		reads++
		up, used := int64(100), int64(reads)
		return Metrics{UptimeS: &up, MemUsed: &used}
	})
	if reads != 0 {
		t.Fatalf("%d readings before anybody asked", reads)
	}
	first := r.Read(context.Background())
	wantInt(t, "uptime_s", first.UptimeS, 100)
	*first.MemUsed = 99 // a caller's change must not reach the others

	c.add(1900 * time.Millisecond)
	cached := r.Read(context.Background())
	wantInt(t, "cached mem_used", cached.MemUsed, 1)
	wantInt(t, "cached uptime_s", cached.UptimeS, 101) // the cache does not freeze uptime

	c.add(100 * time.Millisecond)
	next := r.Read(context.Background())
	wantInt(t, "mem_used after 2 s", next.MemUsed, 2)
	if reads != 2 {
		t.Errorf("%d readings, want 2", reads)
	}
}

func TestF29_readerSharesAReadingThatACancelledCallerStarted(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var reads int
	r, _ := metricsReader(func(ctx context.Context, _ string, _ failFunc) Metrics {
		reads++
		close(started) // a second reading would panic here
		<-release
		if ctx.Err() != nil {
			return Metrics{}
		}
		total := int64(7)
		return Metrics{MemTotal: &total}
	})

	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan Metrics, 1)
	go func() { first <- r.Read(ctx) }()
	<-started
	cancel()

	gone, stop := context.WithCancel(context.Background())
	stop()
	if m := r.Read(gone); m.MemTotal != nil {
		t.Errorf("a caller whose context ended while waiting got %v, want nothing", show(m.MemTotal))
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			m := r.Read(context.Background())
			wantInt(t, "shared mem_total", m.MemTotal, 7)
		})
	}
	close(release)
	wg.Wait()
	wantInt(t, "mem_total of the cancelled starter", (<-first).MemTotal, 7)
	if reads != 1 {
		t.Errorf("%d readings, want 1", reads)
	}
}

func TestF29_3_readerLogsAMissingValueOnce(t *testing.T) {
	var log bytes.Buffer
	c := &metricsClock{now: time.Unix(1000, 0)}
	r := NewReader("data", slog.New(slog.NewTextHandler(&log, nil)))
	r.now = c.read
	r.sample = func(_ context.Context, _ string, fail failFunc) Metrics {
		fail("cpu", errUnreadable)
		fail("disk", errUnreadable)
		total := int64(5)
		return Metrics{MemTotal: &total}
	}
	for range 3 {
		m := r.Read(context.Background())
		wantInt(t, "mem_total", m.MemTotal, 5)
		if m.CPUPct != nil || m.DiskTotal != nil {
			t.Errorf("cpu = %v, disk_total = %v, want null", show(m.CPUPct), show(m.DiskTotal))
		}
		c.add(3 * time.Second)
	}
	for _, value := range []string{"value=cpu", "value=disk"} {
		if n := strings.Count(log.String(), value); n != 1 {
			t.Errorf("%s logged %d times, want once:\n%s", value, n, log.String())
		}
	}
}
