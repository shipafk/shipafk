package identity_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/shipafk/shipafk/internal/identity"
)

// tagWrapper is a stand-in KeyWrapper: it prefixes the purpose and inverts the bytes, so
// a blob unwrapped under another purpose fails as it would under real AAD.
type tagWrapper struct{ fail error }

func (w tagWrapper) Wrap(purpose string, key []byte) ([]byte, error) {
	if w.fail != nil {
		return nil, w.fail
	}
	out := []byte(purpose + ":")
	for _, b := range key {
		out = append(out, ^b)
	}
	return out, nil
}

func (w tagWrapper) Unwrap(purpose string, blob []byte) ([]byte, error) {
	rest, ok := bytes.CutPrefix(blob, []byte(purpose+":"))
	if !ok {
		return nil, errors.New("wrong purpose")
	}
	out := make([]byte, len(rest))
	for i, b := range rest {
		out[i] = ^b
	}
	return out, nil
}

// Keys reach storage only through a KeyWrapper and come back as the same identity (S08
// notes: persistence of keys/ goes through KeyWrapper).
func TestF06_B_wrapUnwrapRoundTrip(t *testing.T) {
	srv, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	sign, noise, err := srv.Wrap(tagWrapper{})
	if err != nil {
		t.Fatalf("Wrap: %v", err)
	}
	back, err := identity.Unwrap(tagWrapper{}, sign, noise)
	if err != nil {
		t.Fatalf("Unwrap: %v", err)
	}
	if back.ID() != srv.ID() || !bytes.Equal(back.NoisePublic(), srv.NoisePublic()) {
		t.Error("unwrapped identity differs from the original")
	}
	if _, err := identity.Unwrap(tagWrapper{}, noise, sign); err == nil {
		t.Error("Unwrap accepts the two blobs swapped")
	}
	boom := errors.New("wrapper failed")
	if _, _, err := srv.Wrap(tagWrapper{fail: boom}); !errors.Is(err, boom) {
		t.Errorf("Wrap error = %v, want the wrapper's error", err)
	}
}
