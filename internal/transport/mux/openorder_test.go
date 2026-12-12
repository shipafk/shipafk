package mux_test

import (
	"testing"

	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/mux"
)

// PROTOCOL 4.3: each side's OPEN ids strictly increase on the wire, so OPENs queued
// before one Next must leave in id order (the peer resets a lower id under 4.4 row 8),
// and each ahead of every other frame of its channel.
func TestF02_B_ownOpensQueuedTogetherLeaveInIdOrder(t *testing.T) {
	for _, side := range []mux.Side{mux.Server, mux.App} {
		for round := 0; round < 20; round++ {
			h := newHarness(t, side, allowAll{})
			var ids []uint32
			for i := 0; i < 8; i++ {
				ch, err := h.m.Open("terminal", ulid)
				if err != nil {
					t.Fatal(err)
				}
				h.send(ch, []byte("x"))
				ids = append(ids, ch)
			}
			var opens []uint32
			opened := map[uint32]bool{}
			for _, f := range h.drain() {
				if f.Type == frame.TypeOpen {
					opens = append(opens, f.Channel)
					opened[f.Channel] = true
				} else if !opened[f.Channel] {
					t.Fatalf("side %d: frame type %d on %d before its OPEN", side, f.Type, f.Channel)
				}
			}
			if len(opens) != len(ids) {
				t.Fatalf("side %d: %d OPENs out, want %d", side, len(opens), len(ids))
			}
			for i := range ids {
				if opens[i] != ids[i] {
					t.Fatalf("side %d: OPEN ids out %v, want %v", side, opens, ids)
				}
			}
		}
	}
}
