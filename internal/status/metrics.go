package status

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Metrics is what the system says about itself. A nil value could not be read.
type Metrics struct {
	CPUPct    *float64
	MemUsed   *int64
	MemTotal  *int64
	DiskUsed  *int64
	DiskTotal *int64
	UptimeS   *int64
}

const (
	// cacheFor is how long one reading answers every caller.
	cacheFor = 2 * time.Second
	// readTimeout bounds one reading, the programs it runs included.
	readTimeout = 5 * time.Second
	// cpuWindow is the time between the two samples of the processor counters.
	cpuWindow = 500 * time.Millisecond
)

// failFunc takes a value that could not be read, and why.
type failFunc func(value string, err error)

// sampler reads the system once. dataDir is the folder whose volume is measured.
type sampler func(ctx context.Context, dataDir string, fail failFunc) Metrics

// Reader reads the metrics of this system when somebody asks, at most once every two
// seconds, and shares the reading among all callers. It is safe for concurrent use.
type Reader struct {
	dataDir string
	log     *slog.Logger
	sample  sampler
	now     func() time.Time

	mu     sync.Mutex
	last   Metrics
	at     time.Time     // when last was read, zero before the first reading
	flight chan struct{} // closed when the reading in progress ends, nil when there is none
	logged map[string]bool
}

// NewReader returns a reader that measures the volume holding dataDir. A value that cannot
// be read is logged to logger the first time; a nil logger logs nothing.
func NewReader(dataDir string, logger *slog.Logger) *Reader {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Reader{dataDir: dataDir, log: logger, sample: readSystem, now: time.Now, logged: map[string]bool{}}
}

// Read returns the current metrics. A caller that finds a reading in progress waits for it,
// and gets no value if ctx ends first. Cancelling ctx does not stop a reading, because
// other callers share its result.
func (r *Reader) Read(ctx context.Context) Metrics {
	r.mu.Lock()
	if !r.at.IsZero() && r.now().Sub(r.at) < cacheFor {
		defer r.mu.Unlock()
		return r.current()
	}
	if done := r.flight; done != nil {
		r.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return Metrics{}
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.current()
	}
	done := make(chan struct{})
	r.flight = done
	r.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readTimeout)
	defer cancel()
	m := r.sample(ctx, r.dataDir, r.fail)

	r.mu.Lock()
	defer r.mu.Unlock()
	r.last, r.at, r.flight = m, r.now(), nil
	close(done)
	return r.current()
}

// current is a copy of the last reading, with the uptime moved on by the whole seconds that
// passed since. r.mu is held.
func (r *Reader) current() Metrics {
	m := Metrics{
		CPUPct:    clone(r.last.CPUPct),
		MemUsed:   clone(r.last.MemUsed),
		MemTotal:  clone(r.last.MemTotal),
		DiskUsed:  clone(r.last.DiskUsed),
		DiskTotal: clone(r.last.DiskTotal),
		UptimeS:   clone(r.last.UptimeS),
	}
	if m.UptimeS != nil {
		*m.UptimeS += int64(r.now().Sub(r.at) / time.Second)
	}
	return m
}

// fail logs the first failure of each value.
func (r *Reader) fail(value string, err error) {
	r.mu.Lock()
	seen := r.logged[value]
	r.logged[value] = true
	r.mu.Unlock()
	if !seen {
		r.log.Warn("status: a server number cannot be read", "value", value, "err", err)
	}
}

func clone[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// pause waits for d or until ctx ends.
func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// percent is part as a percentage of whole, kept between 0 and 100.
func percent(part, whole float64) *float64 {
	p := math.Max(0, math.Min(100, 100*part/whole))
	return &p
}

// setMemory fills the memory values: used is total minus available.
func setMemory(m *Metrics, total, available int64) {
	used := max(0, total-available)
	m.MemTotal, m.MemUsed = &total, &used
}

// setDisk fills the disk values of the volume holding dir. usage gives the bytes this user
// can still write and the size of the volume.
func setDisk(m *Metrics, dir string, usage func(string) (available, total uint64, err error), fail failFunc) {
	available, total, err := usage(dir)
	if err == nil && (total == 0 || total > math.MaxInt64) {
		err = errors.New("status: the volume reports no usable size")
	}
	if err != nil {
		fail("disk", err)
		return
	}
	size := int64(total)
	used := size - int64(min(available, total))
	m.DiskTotal, m.DiskUsed = &size, &used
}

// The sources below are parsed and combined here, not in the files of each system, so that
// their tests run everywhere.

// linuxSource is what the Linux reader asks the system.
type linuxSource struct {
	readFile func(string) ([]byte, error)
	wait     func(context.Context, time.Duration) error
	now      func() time.Time
}

// cpuTimes are the counters of the first line of /proc/stat.
type cpuTimes struct{ idle, total uint64 }

// cpuSample is one look at the processor counters.
type cpuSample struct {
	host  cpuTimes
	cpus  int
	group time.Duration // processor time used by the control group
	at    time.Time
}

func linuxMetrics(ctx context.Context, src linuxSource, fail failFunc) Metrics {
	var m Metrics
	cpu, err := linuxCPU(ctx, src)
	if err != nil {
		fail("cpu", err)
	}
	m.CPUPct = cpu
	linuxMemory(&m, src, fail)
	// Uptime is read last, so that it is as fresh as the reading.
	data, err := src.readFile("/proc/uptime")
	if err == nil {
		var up int64
		if up, err = parseProcUptime(string(data)); err == nil {
			m.UptimeS = &up
		}
	}
	if err != nil {
		fail("uptime", err)
	}
	return m
}

// linuxCPU is the busy share of the host's processors, or of the control group's quota when
// that allows fewer processors than the host has.
func linuxCPU(ctx context.Context, src linuxSource) (*float64, error) {
	quota, v2, err := cgroupCPUs(src)
	if err != nil {
		return nil, err
	}
	limited := false
	sample := func() (s cpuSample, err error) {
		data, err := src.readFile("/proc/stat")
		if err != nil {
			return s, err
		}
		if s.host, s.cpus, err = parseProcStat(string(data)); err != nil {
			return s, err
		}
		limited = quota > 0 && quota < float64(s.cpus)
		if limited {
			if s.group, err = cgroupCPUTime(src, v2); err != nil {
				return s, err
			}
		}
		s.at = src.now()
		return s, nil
	}
	first, err := sample()
	if err != nil {
		return nil, err
	}
	if err := src.wait(ctx, cpuWindow); err != nil {
		return nil, err
	}
	second, err := sample()
	if err != nil {
		return nil, err
	}
	if limited {
		elapsed := second.at.Sub(first.at)
		if elapsed <= 0 || second.group < first.group {
			return nil, errors.New("status: the control group's processor time did not advance")
		}
		return percent(float64(second.group-first.group), float64(elapsed)*quota), nil
	}
	if second.host.total <= first.host.total {
		return nil, errors.New("status: the processor counters did not advance")
	}
	total := float64(second.host.total - first.host.total)
	// The kernel's iowait counter, part of idle here, can go backwards.
	idle := float64(int64(second.host.idle - first.host.idle))
	return percent(total-idle, total), nil
}

// readCgroup reads a file of the unified hierarchy, or its counterpart of the first version
// when there is none. Both missing gives fs.ErrNotExist.
func readCgroup(src linuxSource, unified, legacy string) (value string, v2 bool, err error) {
	data, err := src.readFile("/sys/fs/cgroup/" + unified)
	if err == nil {
		return strings.TrimSpace(string(data)), true, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", false, err
	}
	data, err = src.readFile("/sys/fs/cgroup/" + legacy)
	return strings.TrimSpace(string(data)), false, err
}

// cgroupCPUs is the number of processors the control group's quota allows, 0 without one.
func cgroupCPUs(src linuxSource) (cpus float64, v2 bool, err error) {
	value, v2, err := readCgroup(src, "cpu.max", "cpu/cpu.cfs_quota_us")
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	var quota, period string
	if v2 {
		quota, period, _ = strings.Cut(value, " ")
		if quota == "max" {
			return 0, true, nil
		}
	} else {
		if quota = value; quota == "-1" {
			return 0, false, nil
		}
		data, err := src.readFile("/sys/fs/cgroup/cpu/cpu.cfs_period_us")
		if err != nil {
			return 0, false, err
		}
		period = strings.TrimSpace(string(data))
	}
	q, err := strconv.ParseUint(quota, 10, 64)
	if err != nil {
		return 0, v2, fmt.Errorf("status: processor quota: %w", err)
	}
	p, err := strconv.ParseUint(period, 10, 64)
	if err != nil || p == 0 {
		return 0, v2, errors.New("status: the processor quota has no period")
	}
	return float64(q) / float64(p), v2, nil
}

// cgroupCPUTime is the processor time the control group has used so far.
func cgroupCPUTime(src linuxSource, v2 bool) (time.Duration, error) {
	if !v2 {
		data, err := src.readFile("/sys/fs/cgroup/cpuacct/cpuacct.usage")
		if err != nil {
			return 0, err
		}
		ns, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
		return time.Duration(ns), err
	}
	data, err := src.readFile("/sys/fs/cgroup/cpu.stat")
	if err != nil {
		return 0, err
	}
	us, err := statValue(string(data), "usage_usec")
	return time.Duration(us) * time.Microsecond, err
}

// linuxMemory takes the host's memory, or the control group's when its limit is lower.
func linuxMemory(m *Metrics, src linuxSource, fail failFunc) {
	data, err := src.readFile("/proc/meminfo")
	if err != nil {
		fail("memory_total", err)
		fail("memory_used", err)
		return
	}
	total, available, err := parseMeminfo(string(data))
	if total == nil {
		fail("memory_total", err)
		fail("memory_used", err)
		return
	}
	value, v2, lerr := readCgroup(src, "memory.max", "memory/memory.limit_in_bytes")
	var limit int64
	switch {
	case errors.Is(lerr, fs.ErrNotExist), lerr == nil && value == "max":
		lerr = nil
	case lerr == nil:
		limit, lerr = strconv.ParseInt(value, 10, 64)
	}
	if lerr != nil {
		// The host's numbers could be far from what this process may use.
		fail("memory_total", lerr)
		fail("memory_used", lerr)
		return
	}
	// The first version writes a huge number for "no limit", which is never lower.
	if limit <= 0 || limit >= *total {
		if available == nil {
			m.MemTotal = total
			fail("memory_used", err)
			return
		}
		setMemory(m, *total, *available)
		return
	}
	used, err := cgroupMemoryUsed(src, v2)
	if err != nil {
		m.MemTotal = &limit
		fail("memory_used", err)
		return
	}
	setMemory(m, limit, limit-min(used, limit))
}

// cgroupMemoryUsed is the control group's memory without the file cache that the kernel can
// drop at once, which is not counted as available on a host either.
func cgroupMemoryUsed(src linuxSource, v2 bool) (int64, error) {
	current, stat, key := "memory.current", "memory.stat", "inactive_file"
	if !v2 {
		current, stat, key = "memory/memory.usage_in_bytes", "memory/memory.stat", "total_inactive_file"
	}
	data, err := src.readFile("/sys/fs/cgroup/" + current)
	if err != nil {
		return 0, err
	}
	used, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, err
	}
	if data, err = src.readFile("/sys/fs/cgroup/" + stat); err != nil {
		return 0, err
	}
	cache, err := statValue(string(data), key)
	if err != nil {
		return 0, err
	}
	return max(0, used-cache), nil
}

// statValue is the number of the "key value" line of a control group's statistics.
func statValue(data, key string) (int64, error) {
	for line := range strings.Lines(data) {
		if fields := strings.Fields(line); len(fields) == 2 && fields[0] == key {
			return strconv.ParseInt(fields[1], 10, 64)
		}
	}
	return 0, fmt.Errorf("status: the statistics have no %s", key)
}

// parseProcStat reads the summed counters and the number of processors of /proc/stat.
func parseProcStat(data string) (times cpuTimes, cpus int, err error) {
	found := false
	for line := range strings.Lines(data) {
		fields := strings.Fields(line)
		if len(fields) == 0 || !strings.HasPrefix(fields[0], "cpu") {
			continue
		}
		if fields[0] != "cpu" {
			cpus++
			continue
		}
		if len(fields) < 6 {
			return cpuTimes{}, 0, errors.New("status: /proc/stat has too few counters")
		}
		// user nice system idle iowait irq softirq steal; guest time is part of user.
		for i, field := range fields[1:min(len(fields), 9)] {
			n, err := strconv.ParseUint(field, 10, 64)
			if err != nil {
				return cpuTimes{}, 0, fmt.Errorf("status: /proc/stat: %w", err)
			}
			times.total += n
			if i == 3 || i == 4 {
				times.idle += n
			}
		}
		found = true
	}
	if !found || cpus == 0 {
		return cpuTimes{}, 0, errors.New("status: /proc/stat has no processor lines")
	}
	return times, cpus, nil
}

// parseMeminfo reads MemTotal and MemAvailable of /proc/meminfo in bytes. A value that is
// not there is nil, and err then says so.
func parseMeminfo(data string) (total, available *int64, err error) {
	for line := range strings.Lines(data) {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[2] != "kB" {
			continue
		}
		kib, perr := strconv.ParseInt(fields[1], 10, 64)
		if perr != nil || kib < 0 || kib > math.MaxInt64/1024 {
			continue
		}
		bytes := kib * 1024
		switch fields[0] {
		case "MemTotal:":
			total = &bytes
		case "MemAvailable:":
			available = &bytes
		}
	}
	if total == nil || available == nil {
		err = errors.New("status: /proc/meminfo lacks MemTotal or MemAvailable")
	}
	return total, available, err
}

// parseProcUptime reads the whole seconds since boot from /proc/uptime.
func parseProcUptime(data string) (int64, error) {
	first, _, _ := strings.Cut(strings.TrimSpace(data), " ")
	s, err := strconv.ParseFloat(first, 64)
	if err != nil || !(s >= 0 && s < math.MaxInt64) {
		return 0, errors.New("status: /proc/uptime has no number of seconds")
	}
	return int64(s), nil
}

// darwinSource is what the macOS reader asks the system.
type darwinSource struct {
	top      func(context.Context) ([]byte, error)
	vmStat   func(context.Context) ([]byte, error)
	memSize  func() (uint64, error)
	bootTime func() (time.Time, error)
	now      func() time.Time
}

func darwinMetrics(ctx context.Context, src darwinSource, fail failFunc) Metrics {
	var m Metrics
	out, err := src.top(ctx)
	if err == nil {
		m.CPUPct, err = parseTopCPU(string(out))
	}
	if err != nil {
		fail("cpu", err)
	}

	size, err := src.memSize()
	if err == nil && (size == 0 || size > math.MaxInt64) {
		err = errors.New("status: the memory size is not usable")
	}
	if err != nil {
		fail("memory_total", err)
		fail("memory_used", err)
	} else {
		total := int64(size)
		m.MemTotal = &total
		out, err := src.vmStat(ctx)
		var available int64
		if err == nil {
			available, err = parseVMStat(string(out))
		}
		if err != nil {
			fail("memory_used", err)
		} else {
			setMemory(&m, total, available)
		}
	}

	boot, err := src.bootTime()
	if err == nil {
		if up := src.now().Sub(boot); up >= 0 {
			s := int64(up / time.Second)
			m.UptimeS = &s
		} else {
			err = errors.New("status: the boot time is in the future")
		}
	}
	if err != nil {
		fail("uptime", err)
	}
	return m
}

// parseTopCPU reads the busy share from the second "CPU usage" line of top -l 2. The first
// one does not cover the sampling interval.
func parseTopCPU(out string) (*float64, error) {
	var last string
	lines := 0
	for line := range strings.Lines(out) {
		if rest, ok := strings.CutPrefix(line, "CPU usage:"); ok {
			last = rest
			lines++
		}
	}
	if lines < 2 {
		return nil, errors.New("status: top gave no second processor sample")
	}
	fields := strings.Fields(last)
	for i := 1; i < len(fields); i++ {
		if strings.TrimSuffix(fields[i], ",") != "idle" {
			continue
		}
		idle, err := strconv.ParseFloat(strings.TrimSuffix(fields[i-1], "%"), 64)
		if err != nil || math.IsNaN(idle) {
			return nil, errors.New("status: top gave no idle share")
		}
		return percent(100-idle, 100), nil
	}
	return nil, errors.New("status: top gave no idle share")
}

// parseVMStat reads the available memory in bytes from the output of vm_stat: the free,
// inactive and speculative pages.
func parseVMStat(out string) (int64, error) {
	_, rest, _ := strings.Cut(out, "page size of ")
	size, _, _ := strings.Cut(rest, " ")
	pageSize, err := strconv.ParseInt(size, 10, 64)
	if err != nil || pageSize <= 0 {
		return 0, errors.New("status: vm_stat names no page size")
	}
	wanted := map[string]bool{"Pages free": true, "Pages inactive": true, "Pages speculative": true}
	var pages int64
	for line := range strings.Lines(out) {
		name, value, ok := strings.Cut(line, ":")
		if !ok || !wanted[name] {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(value), "."), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("status: vm_stat %q: %w", name, err)
		}
		pages += n
		delete(wanted, name)
	}
	if len(wanted) != 0 {
		return 0, errors.New("status: vm_stat lacks a page count")
	}
	return pages * pageSize, nil
}

// windowsSource is what the Windows reader asks the system. The kernel time of
// systemTimes includes the idle time.
type windowsSource struct {
	systemTimes func() (idle, kernel, user uint64, err error)
	memory      func() (total, available uint64, err error)
	uptime      func() (time.Duration, error)
	wait        func(context.Context, time.Duration) error
}

func windowsMetrics(ctx context.Context, src windowsSource, fail failFunc) Metrics {
	var m Metrics
	cpu, err := windowsCPU(ctx, src)
	if err != nil {
		fail("cpu", err)
	}
	m.CPUPct = cpu

	total, available, err := src.memory()
	if err == nil && (total == 0 || total > math.MaxInt64) {
		err = errors.New("status: the memory size is not usable")
	}
	if err != nil {
		fail("memory_total", err)
		fail("memory_used", err)
	} else {
		setMemory(&m, int64(total), int64(min(available, total)))
	}

	up, err := src.uptime()
	if err != nil {
		fail("uptime", err)
	} else {
		s := int64(up / time.Second)
		m.UptimeS = &s
	}
	return m
}

func windowsCPU(ctx context.Context, src windowsSource) (*float64, error) {
	idle1, kernel1, user1, err := src.systemTimes()
	if err != nil {
		return nil, err
	}
	if err := src.wait(ctx, cpuWindow); err != nil {
		return nil, err
	}
	idle2, kernel2, user2, err := src.systemTimes()
	if err != nil {
		return nil, err
	}
	before, after := kernel1+user1, kernel2+user2
	if after <= before || idle2 < idle1 {
		return nil, errors.New("status: the processor counters did not advance")
	}
	total := float64(after - before)
	return percent(total-float64(idle2-idle1), total), nil
}
