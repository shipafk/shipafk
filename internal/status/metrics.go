package status

import "context"

// Metrics is what the system says about itself. A nil value could not be read.
type Metrics struct {
	CPUPct    *float64
	MemUsed   *int64
	MemTotal  *int64
	DiskUsed  *int64
	DiskTotal *int64
	UptimeS   *int64
}

// Read returns the current metrics. No value is read yet, so every one is nil.
func Read(context.Context) Metrics {
	return Metrics{}
}
