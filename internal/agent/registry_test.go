package agent_test

import (
	"strconv"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
)

// F-24 (slice S52b): the registry the adapters of M4 register in. Only the id of an adapter
// is used, so the fake leaves every other method unset. Ids are unique per run because the
// registry is process wide and -count repeats the test in one process.

type fakeAdapter struct {
	agent.AgentAdapter
	id string
}

func (f fakeAdapter) ID() string { return f.id }

func uniqueID(prefix string) string {
	return prefix + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

func TestF24_B_registryRegisterThenLookupById(t *testing.T) {
	id := uniqueID("example-adapter")
	if err := agent.Register(fakeAdapter{id: id}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	got, ok := agent.Lookup(id)
	if !ok || got == nil || got.ID() != id {
		t.Fatalf("Lookup(%q) = %v, %v; want the registered adapter", id, got, ok)
	}
	for _, other := range []string{"", "example-adapter", uniqueID("other-adapter")} {
		if a, ok := agent.Lookup(other); ok || a != nil {
			t.Errorf("Lookup(%q) = %v, %v; want nil, false", other, a, ok)
		}
	}
}

func TestF24_B_registryRefusesDuplicateEmptyAndNilAdapters(t *testing.T) {
	id := uniqueID("dup-adapter")
	if err := agent.Register(fakeAdapter{id: id}); err != nil {
		t.Fatalf("first Register: %v", err)
	}
	if err := agent.Register(fakeAdapter{id: id}); err == nil {
		t.Errorf("a second adapter with id %q was accepted", id)
	}
	if err := agent.Register(fakeAdapter{id: ""}); err == nil {
		t.Errorf("an adapter with an empty id was accepted")
	}
	if err := agent.Register(nil); err == nil {
		t.Errorf("a nil adapter was accepted")
	}
}
