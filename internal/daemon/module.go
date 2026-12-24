package daemon

import (
	"cmp"
	"fmt"
	"slices"
	"sync"
)

// Reserved start orders. A module starts in ascending order, ties by name, and stops in
// the reverse of its start. Later slices use these constants from their wire_<name>.go
// file instead of picking numbers, so the order is decided in one place: the core
// services first, the features on top of them, the listeners last (they stop first).
const (
	OrderCore        = 100 // store, identity, secret, router, hello, connection server
	OrderVault       = 120 // secrets encrypted at rest
	OrderAudit       = 130 // audit writer
	OrderMember      = 200 // members, devices, audit
	OrderProof       = 210 // auth.challenge and proof checking
	OrderProject     = 300
	OrderFS          = 310
	OrderTerminal    = 320
	OrderIntegration = 330
	OrderAgent       = 340 // agent adapters
	OrderHook        = 345 // local hook endpoint
	OrderGitOps      = 350
	OrderEnv         = 355
	OrderSession     = 360
	OrderApproval    = 365
	OrderLanding     = 370
	OrderGitHub      = 375
	OrderAction      = 380
	OrderAgentConfig = 385
	OrderPreview     = 390
	OrderDB          = 395
	OrderPush        = 400
	OrderStatus      = 500
	OrderCtl         = 510 // local control socket
	OrderPair        = 520
	OrderUpdate      = 530
	OrderHosted      = 535 // what a hosted server does on its own
	OrderHostedAdmin = 536 // packages and restart of a hosted server
	OrderIdle        = 540
	OrderRelay       = 900 // relay client listener
	OrderDirect      = 910 // direct HTTPS listener
)

// Module is one daemon part: Init runs in ascending Order (ties by Name); the stop
// functions it registers through Deps.OnStop run in reverse.
type Module struct {
	Name  string
	Order int
	Init  func(d *Deps) error
}

// Sorted returns a copy of mods by (Order, Name). An empty name, a nil Init or a
// duplicate name is an error.
func Sorted(mods []Module) ([]Module, error) {
	seen := map[string]bool{}
	for _, m := range mods {
		switch {
		case m.Name == "":
			return nil, fmt.Errorf("daemon: module without a name")
		case m.Init == nil:
			return nil, fmt.Errorf("daemon: module %s has no Init", m.Name)
		case seen[m.Name]:
			return nil, fmt.Errorf("daemon: module %s registered twice", m.Name)
		}
		seen[m.Name] = true
	}
	out := slices.Clone(mods)
	slices.SortFunc(out, func(a, b Module) int {
		return cmp.Or(cmp.Compare(a.Order, b.Order), cmp.Compare(a.Name, b.Name))
	})
	return out, nil
}

var registry struct {
	mu   sync.Mutex
	mods []Module
}

// Register adds a module to the process-wide list; wire_<name>.go files call it from init.
// An invalid or duplicate module panics, because it is a programming error found at start.
func Register(m Module) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if _, err := Sorted(append(slices.Clone(registry.mods), m)); err != nil {
		panic(err)
	}
	registry.mods = append(registry.mods, m)
}

// Registered returns the registered modules in start order.
func Registered() []Module {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	out, _ := Sorted(registry.mods) // Register validated every entry
	return out
}
