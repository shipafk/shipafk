// Package status holds the minimal server.status RPC (admin, link per connection) and the
// report behind the status control command and its CLI rendering (SPEC 6.6, F-05, F-04).
// The metrics of server.status come from the system (F-29) and are null when they cannot be
// read; update.available is the newer version the update module found, null when none.
package status

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/version"
)

// serverStatus is the server.status result as protocol/schema/server.json defines it. A nil
// pointer encodes as the null the schema allows.
type serverStatus struct {
	CPUPct    *float64 `json:"cpu_pct"`
	MemUsed   *int64   `json:"mem_used"`
	MemTotal  *int64   `json:"mem_total"`
	DiskUsed  *int64   `json:"disk_used"`
	DiskTotal *int64   `json:"disk_total"`
	UptimeS   int64    `json:"uptime_s"`
	Version   string   `json:"version"`
	Update    struct {
		Available *string `json:"available"`
	} `json:"update"`
	Link string `json:"link"`
}

var errNoLink = errors.New("status: the request did not arrive on a served connection")

// UpdateSource is the newer version the update module found, "" when none.
type UpdateSource interface{ Available() string }

// ServerStatus answers server.status for a daemon that started at start. Register it with
// the router, which enforces the admin role of the schema before the handler runs. The link
// is the one of the connection that asked. available is asked on every request for
// update.available; a nil func or an empty answer gives null. read gives the metrics; a nil
// func gives none. uptime_s is the system's, or the daemon's when the system's is missing,
// because the schema does not allow null there.
func ServerStatus(start time.Time, available func() string, read func(context.Context) Metrics) rpc.Handler {
	return func(ctx context.Context, _ *rpc.Request) (any, error) {
		link, ok := conn.LinkOf(ctx)
		if !ok {
			return nil, errNoLink
		}
		res := serverStatus{Version: version.Version}
		switch link {
		case conn.LinkRelay:
			res.Link = "relay"
		case conn.LinkDirect:
			res.Link = "direct"
		default:
			return nil, errNoLink
		}
		var m Metrics
		if read != nil {
			m = read(ctx)
		}
		res.CPUPct, res.MemUsed, res.MemTotal = m.CPUPct, m.MemUsed, m.MemTotal
		res.DiskUsed, res.DiskTotal = m.DiskUsed, m.DiskTotal
		if m.UptimeS != nil {
			res.UptimeS = *m.UptimeS
		} else {
			res.UptimeS = int64(time.Since(start) / time.Second)
		}
		if available != nil {
			if v := available(); v != "" {
				res.Update.Available = &v
			}
		}
		return res, nil
	}
}

// Report is the answer of the status control command. Server is the short server id; an
// empty Agent, Sessions or Relay prints as "none".
type Report struct {
	Version  string `json:"version"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Server   string `json:"server"`
	Name     string `json:"name"`
	Relay    string `json:"relay,omitempty"`
	Agent    string `json:"agent,omitempty"`
	Sessions string `json:"sessions,omitempty"`
	Paired   int    `json:"paired"`
	Online   int    `json:"online"`
}

// Render prints r as the SPEC 6.6 block.
func Render(w io.Writer, r Report) {
	fmt.Fprintf(w, "%s %s (%s/%s)   server %s…   name %s\n", brand.Name, r.Version, r.OS, r.Arch, r.Server, r.Name)
	fmt.Fprintf(w, "%-8s %s\n", "link", orNone(r.Relay, "relay "))
	fmt.Fprintf(w, "%-8s %s\n", "agent", orNone(r.Agent, ""))
	fmt.Fprintf(w, "%-8s %-28s devices %d paired, %d online\n", "sessions", orNone(r.Sessions, ""), r.Paired, r.Online)
}

func orNone(s, prefix string) string {
	if s == "" {
		return "none"
	}
	return prefix + s
}
