package protocol

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// Tests for the F-02 M0 deliverable: protocol/PROTOCOL.md (slice C2).

func doc(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("PROTOCOL.md")
	if err != nil {
		t.Fatalf("PROTOCOL.md: %v", err)
	}
	return string(b)
}

func TestF02_M0_doc_exists_and_non_empty(t *testing.T) {
	if strings.TrimSpace(doc(t)) == "" {
		t.Fatal("PROTOCOL.md is empty")
	}
}

// Each C2 content item must have a heading (any level) containing the keyword.
func TestF02_M0_headings_cover_c2_content(t *testing.T) {
	var headings []string
	for _, l := range strings.Split(doc(t), "\n") {
		if strings.HasPrefix(l, "#") {
			headings = append(headings, strings.ToLower(l))
		}
	}
	for _, c := range []struct{ item, keyword string }{
		{"identities (3.5)", "identities"},
		{"server_id derivation (3.5)", "server_id"},
		{"device certificate (3.5)", "device certificate"},
		{"Noise parameters", "noise"},
		{"Noise prologue", "prologue"},
		{"handshake", "handshake"},
		{"handshake payloads", "payloads"},
		{"reject codes", "reject"},
		{"version negotiation", "negotiation"},
		{"frame byte layout", "frame"},
		{"channel parity", "channel"},
		{"limits (8.2)", "limits"},
		{"flow control", "flow control"},
		{"keepalive", "keepalive"},
		{"JSON-RPC envelope", "json-rpc"},
		{"JSON-RPC errors", "errors"},
		{"proof construction", "proof"},
		{"encodings", "encodings"},
		{"schema conventions", "schema conventions"},
		{"vector file format", "vector"},
	} {
		found := false
		for _, h := range headings {
			if strings.Contains(h, c.keyword) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("no heading containing %q for %s", c.keyword, c.item)
		}
	}
}

// D-23: the document records the answers to A-18, A-21 and A-22, each
// sub-answer as "A-nn (x)".
func TestF02_M0_d23_decisions_recorded(t *testing.T) {
	d := doc(t)
	for _, a := range []struct{ id, letters string }{
		{"A-18", "abcde"}, {"A-21", "abcde"}, {"A-22", "abcd"},
	} {
		if !strings.Contains(d, a.id) {
			t.Errorf("%s not recorded", a.id)
		}
		for _, l := range a.letters {
			if sub := a.id + " (" + string(l) + ")"; !strings.Contains(d, sub) {
				t.Errorf("%s not recorded", sub)
			}
		}
	}
}

// SPEC 3.5, 6.1 and 8.2 values appear verbatim. Error and reject codes must
// be written as `code` or "code" so that words like "internal" are not matched
// by accident.
func TestF02_M0_spec_values_verbatim(t *testing.T) {
	d := doc(t)
	if !strings.Contains(d, "Noise_IK_25519_ChaChaPoly_SHA256") {
		t.Error("Noise protocol name missing")
	}
	for _, n := range [][2]string{{"65514", "65,514"}, {"262144", "262,144"}} {
		if !strings.Contains(d, n[0]) && !strings.Contains(d, n[1]) {
			t.Errorf("number %s missing", n[1])
		}
	}
	lines := strings.Split(d, "\n")
	for _, f := range [][2]string{
		{"0x01", "OPEN"}, {"0x02", "DATA"}, {"0x03", "WINDOW"}, {"0x04", "CLOSE"},
		{"0x05", "RESET"}, {"0x06", "PING"}, {"0x07", "PONG"},
	} {
		found := false
		for _, l := range lines {
			if strings.Contains(l, f[0]) && strings.Contains(l, f[1]) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("no line pairing frame type byte %s with %s", f[0], f[1])
		}
	}
	for _, c := range []string{
		"unauthenticated", "permission_denied", "not_found", "conflict",
		"invalid_argument", "failed_precondition", "resource_exhausted",
		"unavailable", "agent_not_signed_in", "agent_missing",
		"integration_missing", "main_checkout_dirty", "proof_required",
		"internal", "device_revoked", "device_unknown", "pair_token_invalid",
		"pair_token_expired", "protocol_unsupported",
	} {
		if !strings.Contains(d, "`"+c+"`") && !strings.Contains(d, `"`+c+`"`) {
			t.Errorf("code %s missing (as `code` or \"code\")", c)
		}
	}
}

// D-19: no brand literal. The name and slug are read from product.json; the
// SPEC placeholder brand word must not survive either.
func TestF02_M0_no_brand_literal(t *testing.T) {
	d := strings.ToLower(doc(t))
	raw, err := os.ReadFile("../product/product.json")
	if err != nil {
		t.Fatal(err)
	}
	var p struct{ Name, Slug string }
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	if p.Name == "" || p.Slug == "" {
		t.Fatalf("product.json name %q or slug %q is empty", p.Name, p.Slug)
	}
	for _, lit := range []string{p.Name, p.Slug, "out" + "post"} {
		if strings.Contains(d, strings.ToLower(lit)) {
			t.Errorf("PROTOCOL.md contains the brand literal %q; write <slug> instead", lit)
		}
	}
}

// SPEC 6.1 and 8.2 numbers. Each entry needs one line that contains the context
// word (if any) and one of the accepted spellings, compared in lower case.
func TestF02_M0_spec_numbers(t *testing.T) {
	lines := strings.Split(strings.ToLower(doc(t)), "\n")
	for _, c := range []struct {
		what, ctx string
		spellings []string
	}{
		{"PING after 20 s of silence", "ping", []string{"20 s", "20s"}},
		{"dead after 45 s", "", []string{"45 s", "45s"}},
		{"proof valid 60 s", "", []string{"60 s", "60s"}},
		{"pairing token 5 minutes", "pairing", []string{"5 min", "5-min"}},
		{"invite 24 hours", "", []string{"24 hours", "24-hour", "24 h"}},
		{"5 failed attempts", "", []string{"5 failed", "five failed"}},
		{"inline event payload 16 KiB", "", []string{"16 kib", "16kib", "16,384", "16384"}},
		{"clock skew 5 minutes", "skew", []string{"300,000", "300000", "5 minutes", "5 min"}},
	} {
		found := false
		for _, l := range lines {
			if !strings.Contains(l, c.ctx) {
				continue
			}
			for _, sp := range c.spellings {
				if strings.Contains(l, sp) {
					found = true
				}
			}
		}
		if !found {
			t.Errorf("%s: no line with %q and one of %q", c.what, c.ctx, c.spellings)
		}
	}
}

// 3.5 and D-19: the server_id prefix and the prologue written with <slug>.
func TestF02_M0_server_id_prefix_and_prologue(t *testing.T) {
	d := doc(t)
	for _, v := range []string{"srv_", "<slug>/1"} {
		if !strings.Contains(d, v) {
			t.Errorf("%q missing", v)
		}
	}
}

// Section 8 (the vector file format) names every vector file.
func TestF02_M0_vector_files_named(t *testing.T) {
	d := doc(t)
	start := -1
	for i, l := range strings.Split(d, "\n") {
		if strings.HasPrefix(l, "## ") && strings.Contains(strings.ToLower(l), "vector") {
			start = i
			break
		}
	}
	if start < 0 {
		t.Fatal("no level-2 heading containing \"vector\"")
	}
	sec := strings.SplitN(strings.Join(strings.Split(d, "\n")[start+1:], "\n"), "\n## ", 2)[0]
	for _, f := range []string{"handshake.json", "transport.json", "frames.json", "proof.json", "certificate.json"} {
		if !strings.Contains(sec, f) {
			t.Errorf("vector section does not name %s", f)
		}
	}
}
