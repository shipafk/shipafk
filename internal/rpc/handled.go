package rpc

import (
	"maps"
	"slices"
)

// HandledMethods lists the methods that have a handler, sorted. It is read-only: the
// handler map changes only through Register.
func (r *Router) HandledMethods() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Sorted(maps.Keys(r.handlers))
}
