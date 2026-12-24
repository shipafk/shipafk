package preview

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/feature"
)

const (
	// cacheFor is how long the list of a project is answered again without a new look.
	cacheFor = 3 * time.Second
	// lookTimeout bounds one look at the sockets and processes of the host.
	lookTimeout = 4 * time.Second
	// lowestPort is the first port that can be listed.
	lowestPort = 1024
)

// Port is one port a project can show, as preview.ports returns it.
type Port struct {
	Port   int    `json:"port"`
	Source string `json:"source"`         // "service:<action id>", "action:<action id>" or "detected"
	Root   string `json:"root,omitempty"` // of a service
}

// socket is one listening TCP socket of the host.
type socket struct {
	addr netip.Addr
	port int
	pid  int // 0 when the owner cannot be read
}

// system is what the list needs to know about the host.
type system interface {
	sockets(ctx context.Context) ([]socket, error)
	// linked returns the processes that belong to the roots, the roots included.
	linked(ctx context.Context, roots []int) (map[int]bool, error)
}

// host is the system the daemon runs on. listSockets and linkedProcesses are per OS.
type host struct{}

func (host) sockets(ctx context.Context) ([]socket, error) { return listSockets(ctx) }

func (host) linked(ctx context.Context, roots []int) (map[int]bool, error) {
	return linkedProcesses(ctx, roots)
}

// portCache keeps the list of each project for a short time.
type portCache struct {
	system system // nil: the host

	mu    sync.Mutex
	lists map[string]cachedList
}

type cachedList struct {
	at    time.Time
	ports []Port
}

func (c *portCache) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lists = nil
}

func (c *portCache) get(projectID string, now time.Time) ([]Port, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	l, ok := c.lists[projectID]
	if !ok || now.Sub(l.at) >= cacheFor {
		return nil, false
	}
	return slices.Clone(l.ports), true
}

func (c *portCache) put(projectID string, now time.Time, ports []Port) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lists == nil {
		c.lists = map[string]cachedList{}
	}
	maps.DeleteFunc(c.lists, func(_ string, l cachedList) bool { return now.Sub(l.at) >= cacheFor })
	c.lists[projectID] = cachedList{at: now, ports: slices.Clone(ports)}
}

// Ports lists the local ports of the project, sorted by port. Every one of them is held by a
// process of the project.
func (s *Service) Ports(ctx context.Context, projectID string) ([]Port, error) {
	if !s.cfg.Features.On(feature.Preview) {
		return nil, errUnavailable
	}
	now := s.cfg.Clock.Now()
	if list, ok := s.ports.get(projectID, now); ok {
		return list, nil
	}
	held, err := s.held(ctx, projectID)
	if err != nil {
		return nil, err
	}

	rows := map[int]Port{}
	// The first source that names a port keeps it.
	add := func(p Port) {
		if _, taken := rows[p.Port]; held[p.Port] && !taken {
			rows[p.Port] = p
		}
	}

	services, err := s.cfg.Services.Running(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if len(services) > 0 {
		roots, err := s.roots(ctx, projectID)
		if err != nil {
			return nil, err
		}
		for _, v := range services {
			add(Port{Port: v.Port, Source: "service:" + v.ActionID, Root: roots[v.Workdir]})
		}
	}
	actions, err := s.cfg.Actions.Catalogue(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for _, a := range actions {
		add(Port{Port: a.Port, Source: "action:" + a.ID})
	}
	for port := range held {
		add(Port{Port: port, Source: "detected"})
	}

	out := make([]Port, 0, len(rows))
	for _, port := range slices.Sorted(maps.Keys(rows)) {
		out = append(out, rows[port])
	}
	s.ports.put(projectID, now, out)
	return out, nil
}

// held returns the ports that can be listed: a process of the project listens on them
// locally, and no other process is seen to. A port the daemon or a database container of
// this product has, and one under lowestPort, is never among them.
func (s *Service) held(ctx context.Context, projectID string) (map[int]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, lookTimeout)
	defer cancel()
	sys := s.ports.system
	if sys == nil {
		sys = host{}
	}
	// The sockets come first: a process that starts in between is then only missed, never
	// taken for one of the project's.
	sockets, err := sys.sockets(ctx)
	if err != nil {
		return nil, fmt.Errorf("preview: listening sockets: %w", err)
	}
	roots, err := s.cfg.Terminals.Processes(projectID)
	if err != nil {
		return nil, fmt.Errorf("preview: processes of the project: %w", err)
	}
	mine := map[int]bool{}
	if len(roots) > 0 {
		if mine, err = sys.linked(ctx, roots); err != nil {
			return nil, fmt.Errorf("preview: processes of the project: %w", err)
		}
	}

	held, refused, self := map[int]bool{}, map[int]bool{}, os.Getpid()
	for _, k := range sockets {
		switch {
		case k.pid == self:
			refused[k.port] = true
		case !local(k.addr):
		case k.pid > 0 && mine[k.pid]:
			held[k.port] = true
		default:
			// The tunnel dials the loopback, so it could reach this process instead.
			refused[k.port] = true
		}
	}
	if err := s.databasePorts(ctx, refused); err != nil {
		return nil, err
	}
	maps.DeleteFunc(held, func(port int, _ bool) bool { return port < lowestPort || refused[port] })
	return held, nil
}

// local reports whether a socket on a is reached on 127.0.0.1 or ::1: it is one of them or
// all addresses.
func local(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsUnspecified() || a == netip.AddrFrom4([4]byte{127, 0, 0, 1}) || a == netip.IPv6Loopback()
}

// databasePorts adds the ports of the local database containers of every project to into.
func (s *Service) databasePorts(ctx context.Context, into map[int]bool) error {
	rows, err := s.cfg.DB.QueryContext(ctx, `SELECT port FROM db_connections WHERE kind = 'local' AND port IS NOT NULL`)
	if err != nil {
		return fmt.Errorf("preview: database ports: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var port int
		if err := rows.Scan(&port); err != nil {
			return fmt.Errorf("preview: database ports: %w", err)
		}
		into[port] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("preview: database ports: %w", err)
	}
	return nil
}

// roots maps the folders of the project to the root that names each.
func (s *Service) roots(ctx context.Context, projectID string) (map[string]string, error) {
	main, err := s.cfg.Project(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("preview: the folder of the project: %w", err)
	}
	rows, err := s.cfg.DB.QueryContext(ctx,
		`SELECT workdir, id FROM sessions WHERE project_id = ? ORDER BY created_at, id`, projectID)
	if err != nil {
		return nil, fmt.Errorf("preview: list the sessions: %w", err)
	}
	defer rows.Close()
	roots := map[string]string{}
	for rows.Next() {
		var dir, id string
		if err := rows.Scan(&dir, &id); err != nil {
			return nil, fmt.Errorf("preview: list the sessions: %w", err)
		}
		roots[dir] = id
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("preview: list the sessions: %w", err)
	}
	roots[main] = "main"
	return roots, nil
}

// walk returns the seeds and all their descendants.
func walk(seeds []int, children map[int][]int) map[int]bool {
	out := map[int]bool{}
	for queue := slices.Clone(seeds); len(queue) > 0; queue = queue[1:] {
		if p := queue[0]; p > 0 && !out[p] {
			out[p] = true
			queue = append(queue, children[p]...)
		}
	}
	return out
}
