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
	"strings"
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
	Link    string    `json:"link"`
	Running *Running  `json:"running,omitempty"`
	Relay   *RelayUse `json:"relay,omitempty"`
	Hosted  *Hosted   `json:"hosted,omitempty"`
}

var errNoLink = errors.New("status: the request did not arrive on a served connection")

// Running is what runs on the server now. A nil Containers encodes as null: containers
// cannot be counted.
type Running struct {
	Sessions   int  `json:"sessions"`
	Terminals  int  `json:"terminals"`
	Services   int  `json:"services"`
	Containers *int `json:"containers"`
}

// RelayUse is the relay traffic of the current month. A nil AllowanceBytes means no limit.
type RelayUse struct {
	UsedBytes      int64  `json:"used_bytes"`
	AllowanceBytes *int64 `json:"allowance_bytes"`
}

// Hosted is the plan of a hosted server; Subscription is active or past_due.
// Projects is absent when the plan has no limit or it is not known.
type Hosted struct {
	Plan         string    `json:"plan"`
	Subscription string    `json:"subscription"`
	Projects     *Projects `json:"projects,omitempty"`
}

// Projects is the number of active projects of the whole server and how many its plan allows.
type Projects struct {
	Active int `json:"active"`
	Max    int `json:"max"`
}

// RunningSource counts what runs; false when it is not known.
type RunningSource interface {
	Running(ctx context.Context) (Running, bool)
}

// RelayLink says since when the relay can reach this server; false while it cannot.
type RelayLink interface{ RelayUp() (time.Time, bool) }

// RelaySource is the relay traffic the relay last reported; false when it is not known.
type RelaySource interface{ RelayUse() (RelayUse, bool) }

// HostedSource is the plan the control plane last reported; false when it is not known.
type HostedSource interface{ Hosted() (Hosted, bool) }

// Sources are the optional members of server.status, each asked on every request. A nil
// func or a false answer leaves the member out.
type Sources struct {
	Running func(context.Context) (Running, bool)
	Relay   func() (RelayUse, bool)
	Hosted  func(context.Context) (Hosted, bool)
}

// UpdateSource is the newer version the update module found, "" when none.
type UpdateSource interface{ Available() string }

// ServerStatus answers server.status for a daemon that started at start. Register it with
// the router, which enforces the admin role of the schema before the handler runs. The link
// is the one of the connection that asked. available is asked on every request for
// update.available; a nil func or an empty answer gives null. read gives the metrics; a nil
// func gives none. uptime_s is the system's, or the daemon's when the system's is missing,
// because the schema does not allow null there. sources fill running, relay and hosted.
func ServerStatus(start time.Time, available func() string, read func(context.Context) Metrics, sources Sources) rpc.Handler {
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
		if sources.Running != nil {
			if v, ok := sources.Running(ctx); ok {
				res.Running = &v
			}
		}
		if sources.Relay != nil {
			if v, ok := sources.Relay(); ok {
				res.Relay = &v
			}
		}
		if sources.Hosted != nil {
			if v, ok := sources.Hosted(ctx); ok {
				res.Hosted = &v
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
	Link     string `json:"link,omitempty"` // what LinkWords says of the relay; empty when it is not known
	Agent    string `json:"agent,omitempty"`
	Sessions string `json:"sessions,omitempty"`
	Paired   int    `json:"paired"`
	Online   int    `json:"online"`
}

// Render prints r as the SPEC 6.6 block.
func Render(w io.Writer, r Report) {
	fmt.Fprintf(w, "%s %s (%s/%s)   server %s…   name %s\n", brand.Name, r.Version, r.OS, r.Arch, r.Server, r.Name)
	link := orNone(r.Relay, "relay ")
	if r.Relay != "" && r.Link != "" {
		link += "  " + r.Link
	}
	fmt.Fprintf(w, "%-8s %s\n", "link", link)
	fmt.Fprintf(w, "%-8s %s\n", "agent", orNone(r.Agent, ""))
	fmt.Fprintf(w, "%-8s %-28s devices %d paired, %d online\n", "sessions", orNone(r.Sessions, ""), r.Paired, r.Online)
}

// NotConnected is the link while the relay cannot reach this server.
const NotConnected = "not connected"

// LinkWords says how long the relay can reach this server, at the time now.
func LinkWords(l RelayLink, now time.Time) string {
	since, ok := l.RelayUp()
	if !ok {
		return NotConnected
	}
	d := now.Sub(since).Truncate(time.Minute)
	if d < time.Minute {
		return "connected"
	}
	return "connected " + strings.TrimSuffix(d.String(), "0s")
}

// SessionWords counts the sessions that run, by what they wait for. It is empty without one.
func SessionWords(byState map[string]int) string {
	var words []string
	for _, s := range []struct{ state, words string }{
		{"working", "working"}, {"starting", "starting"}, {"awaiting_approval", "awaiting approval"},
		{"awaiting_input", "awaiting input"}, {"parked", "parked"},
	} {
		if n := byState[s.state]; n > 0 {
			words = append(words, fmt.Sprintf("%d %s", n, s.words))
		}
	}
	return strings.Join(words, ", ")
}

func orNone(s, prefix string) string {
	if s == "" {
		return "none"
	}
	return prefix + s
}
