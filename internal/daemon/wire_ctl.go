package daemon

import "github.com/shipafk/shipafk/internal/ctl"

func init() { Register(Module{Name: "ctl", Order: OrderCtl, Init: initCtl}) }

// HandleCtl registers a control command for this daemon run. Any module may call it from
// Init, whatever its order relative to the ctl module (OrderCtl).
func HandleCtl(d *Deps, name string, fn ctl.Handler) error {
	return ctlServer(d).Handle(name, fn)
}

// ctlServer returns the run's control server, providing it on first use.
func ctlServer(d *Deps) *ctl.Server {
	if s, ok := Lookup[*ctl.Server](d); ok {
		return s
	}
	s := ctl.NewServer(d.Log)
	if Provide(d, s) != nil {
		s, _ = Lookup[*ctl.Server](d)
	}
	return s
}

// initCtl binds the control endpoint of the layout and serves it until shutdown.
func initCtl(d *Deps) error {
	ln, err := ctl.Listen(d.Layout)
	if err != nil {
		return err
	}
	s := ctlServer(d)
	s.Start(ln)
	d.OnStop(s.Close)
	return nil
}
