package agent

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
)

var (
	mu       sync.RWMutex
	adapters = map[string]AgentAdapter{}
)

// Register adds an adapter under its ID. A nil adapter, an empty ID and an ID that is
// already registered are refused.
func Register(a AgentAdapter) error {
	if a == nil {
		return errors.New("agent: nil adapter")
	}
	id := a.ID()
	if id == "" {
		return errors.New("agent: adapter has an empty id")
	}
	mu.Lock()
	defer mu.Unlock()
	if _, dup := adapters[id]; dup {
		return fmt.Errorf("agent: adapter %q is already registered", id)
	}
	adapters[id] = a
	return nil
}

// IDs returns the ids of the registered adapters, sorted.
func IDs() []string {
	mu.RLock()
	defer mu.RUnlock()
	return slices.Sorted(maps.Keys(adapters))
}

// Lookup returns the adapter registered under id. Nothing is registered until an adapter
// package registers itself.
func Lookup(id string) (AgentAdapter, bool) {
	mu.RLock()
	defer mu.RUnlock()
	a, ok := adapters[id]
	return a, ok
}
