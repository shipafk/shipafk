package daemon

import (
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"sync"

	"github.com/shipafk/shipafk/internal/platform"
)

// Deps is what every module gets: the logger, the file layout, the shutdown list and a
// typed service registry. Later slices add services with Provide and read them with Lookup,
// so this type never grows a field per service.
type Deps struct {
	Log    *slog.Logger
	Layout platform.Layout

	mu       sync.Mutex
	services map[reflect.Type]any
	stops    []func() error

	exitOnce sync.Once
	exiting  chan struct{} // closed by the first Exit, after exitCode is set
	exitCode int
}

// NewDeps returns an empty Deps that logs nowhere.
func NewDeps() *Deps {
	return &Deps{Log: slog.New(slog.DiscardHandler), services: map[reflect.Type]any{}, exiting: make(chan struct{})}
}

// Exit asks the daemon to stop: Run ends in its usual order and Main returns code. The first
// call wins. It does not wait, so a handler or a stop function may call it.
func (d *Deps) Exit(code int) {
	d.exitOnce.Do(func() {
		d.exitCode = code
		close(d.exiting)
	})
}

// Provide stores v under the static type T (usually an interface). Providing T twice, or a
// nil interface value, is an error and keeps what was there.
func Provide[T any](d *Deps, v T) error {
	key := reflect.TypeFor[T]()
	if any(v) == nil {
		return fmt.Errorf("daemon: nil service for %s", key)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, dup := d.services[key]; dup {
		return fmt.Errorf("daemon: service %s already provided", key)
	}
	d.services[key] = v
	return nil
}

// Lookup returns the value provided under exactly the type T. Another type with the same
// method set, or the concrete type behind an interface, is a different key.
func Lookup[T any](d *Deps) (T, bool) {
	d.mu.Lock()
	v, ok := d.services[reflect.TypeFor[T]()]
	d.mu.Unlock()
	t, ok2 := v.(T)
	return t, ok && ok2
}

// OnStop registers a function the daemon calls on shutdown, in reverse registration order.
// A module registers it from Init once the thing it closes exists.
func (d *Deps) OnStop(fn func() error) {
	d.mu.Lock()
	d.stops = append(d.stops, fn)
	d.mu.Unlock()
}

// stopAll runs every registered stop function, last registered first. A failing function
// never keeps the others from running; the errors are joined.
func (d *Deps) stopAll() error {
	d.mu.Lock()
	fns := slices.Clone(d.stops)
	d.stops = nil
	d.mu.Unlock()
	var errs []error
	for _, fn := range slices.Backward(fns) {
		if err := fn(); err != nil {
			d.Log.Error("stop failed", "err", err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
