// Package redact replaces known secret values in session events before they are stored or
// sent. It knows no source of secrets itself: the services that hold them register one.
package redact

import (
	"context"
	"encoding/json"
)

// Masker replaces the values its sources name.
type Masker struct{}

// New returns a Masker.
func New() *Masker { return &Masker{} }

// SetSource sets the function that returns the secret values of the source name for one
// project and member. Nothing is kept yet, because Mask lets no input through.
func (m *Masker) SetSource(name string, fn func(ctx context.Context, projectID, memberID string) []string) {
}

// Mask returns raw with the known values of the project and member replaced. Matching is not
// available yet, so it returns JSON null for every input: what cannot be masked is dropped.
func (m *Masker) Mask(ctx context.Context, projectID, memberID string, raw json.RawMessage) json.RawMessage {
	return json.RawMessage("null")
}
