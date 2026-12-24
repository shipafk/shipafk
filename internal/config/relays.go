package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/shipafk/shipafk/internal/brand"
)

// MaxRelays bounds the relay list (RELAY-MULTI): the daemon keeps one control socket per
// relay and the pairing string carries every one within its 1,024 bytes (PROTOCOL 2.5).
const MaxRelays = 8

var errRelayType = errors.New("relay_url must be a string or a list of strings")

// DefaultRelays returns the relays used when none is configured, in the order the app tries
// them; the caller owns the slice.
func DefaultRelays() []string { return []string{brand.DefaultRelayURL, brand.SecondRelayURL} }

// SetRelays replaces the whole relay list with urls, the first occurrence of each kept and
// at most MaxRelays of them. None means no relay.
func (c *Config) SetRelays(urls ...string) {
	var uniq []string
	for _, u := range urls {
		if !slices.Contains(uniq, u) {
			uniq = append(uniq, u)
		}
	}
	c.RelayURL, c.MoreRelays = "", [MaxRelays - 1]string{}
	if len(uniq) > 0 {
		c.RelayURL = uniq[0]
		copy(c.MoreRelays[:], uniq[1:])
	}
}

// Relays returns the relay URLs in the order the app tries them: relay_url as one string or
// as a list, the first occurrence of each URL kept. Empty means no relay.
func (c Config) Relays() []string {
	var out []string
	for _, u := range append([]string{c.RelayURL}, c.MoreRelays[:]...) {
		if u != "" && !slices.Contains(out, u) {
			out = append(out, u)
		}
	}
	return out
}

// fields is Config without its JSON methods.
type fields Config

// UnmarshalJSON reads the closed key set strictly. relay_url may be one string or a list of
// at most MaxRelays distinct URLs (duplicates collapse, order kept); a missing or null
// relay_url keeps the value already in c.
func (c *Config) UnmarshalJSON(b []byte) error {
	aux := struct {
		*fields
		RelayURL json.RawMessage `json:"relay_url"`
	}{fields: (*fields)(c)}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&aux); err != nil {
		return err
	}
	if aux.RelayURL == nil || string(aux.RelayURL) == "null" {
		return nil
	}
	var one string
	if json.Unmarshal(aux.RelayURL, &one) == nil {
		c.SetRelays(one)
		return nil
	}
	var list []string
	if json.Unmarshal(aux.RelayURL, &list) != nil {
		return errRelayType
	}
	var uniq []string
	for _, u := range list {
		if !slices.Contains(uniq, u) {
			uniq = append(uniq, u)
		}
	}
	if len(uniq) > MaxRelays {
		return fmt.Errorf("relay_url lists %d relays, at most %d", len(uniq), MaxRelays)
	}
	c.SetRelays(uniq...)
	return nil
}

// MarshalJSON writes relay_url as a list when more than one relay is set, else as a string.
func (c Config) MarshalJSON() ([]byte, error) {
	var relay any = c.RelayURL
	if c.MoreRelays != ([MaxRelays - 1]string{}) {
		relay = c.Relays()
	}
	return json.Marshal(struct {
		fields
		RelayURL any `json:"relay_url"`
	}{fields(c), relay})
}
