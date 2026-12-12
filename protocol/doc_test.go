package protocol

import (
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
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

// --- Slice S09, protocol addendum A ---

// section returns the text under the first heading for which match (given the
// lower-case heading) is true, up to the next heading of the same or a higher
// level.
func section(t *testing.T, what string, match func(h string) bool) string {
	t.Helper()
	lines := strings.Split(doc(t), "\n")
	for i, l := range lines {
		if !strings.HasPrefix(l, "#") || !match(strings.ToLower(l)) {
			continue
		}
		level := len(l) - len(strings.TrimLeft(l, "#"))
		end := len(lines)
		for j := i + 1; j < len(lines); j++ {
			if h := lines[j]; strings.HasPrefix(h, "#") && len(h)-len(strings.TrimLeft(h, "#")) <= level {
				end = j
				break
			}
		}
		return strings.Join(lines[i+1:end], "\n")
	}
	t.Fatalf("no heading for %s", what)
	return ""
}

func mustContain(t *testing.T, where, text string, subs ...string) {
	t.Helper()
	for _, s := range subs {
		if !strings.Contains(text, s) {
			t.Errorf("%s does not contain %q", where, s)
		}
	}
}

func TestF02_A1_docVectorSectionNamesNewFiles(t *testing.T) {
	sec := section(t, "vector file format", func(h string) bool { return strings.HasPrefix(h, "## ") && strings.Contains(h, "vector") })
	mustContain(t, "vector section", sec, "relay.json", "pairing.json", "relay_auth", "relay_only")
}

// PAIR-URI: the pairing string, its parameters, encodings, the server_id
// check, the fingerprint and a QR size limit every vector respects.
func TestF06_A1_docPairingStringSection(t *testing.T) {
	sec := section(t, "pairing string", func(h string) bool { return strings.Contains(h, "pairing string") })
	mustContain(t, "pairing string section", sec,
		"`token`", "`noise`", "`sign`", "`name`", "`relay`", "`direct`",
		"base64url", "SHA-256", "server_id", "QR")
	if !strings.Contains(sec, "first 8 characters") {
		t.Error("pairing string section does not define the fingerprint as the first 8 characters of server_id")
	}
	m := regexp.MustCompile(`([0-9][0-9,]*) bytes`).FindAllStringSubmatch(sec, -1)
	limit := -1
	for _, l := range strings.Split(sec, "\n") {
		if strings.Contains(l, "QR") {
			if s := regexp.MustCompile(`([0-9][0-9,]*) bytes`).FindStringSubmatch(l); s != nil {
				limit, _ = strconv.Atoi(strings.ReplaceAll(s[1], ",", ""))
				break
			}
		}
	}
	if limit <= 0 {
		t.Fatalf("no line naming QR with a size limit in bytes (found %d byte counts)", len(m))
	}
	raw, err := os.ReadFile("vectors/pairing.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Vectors []struct {
			Name string `json:"name"`
			URI  string `json:"uri"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &f); err != nil || len(f.Vectors) == 0 {
		t.Fatalf("vectors/pairing.json: %v", err)
	}
	for _, v := range f.Vectors {
		if len(v.URI) > limit {
			t.Errorf("pairing vector %s is %d bytes, over the %d-byte QR limit", v.Name, len(v.URI), limit)
		}
	}
}

// RELAY-AUTH: control and accept rounds sign "relay/1", 0x00, a 32-byte nonce.
func TestF03_A1_docRelayAuthSection(t *testing.T) {
	sec := section(t, "relay authentication", func(h string) bool { return strings.Contains(h, "relay") && strings.Contains(h, "auth") })
	mustContain(t, "relay authentication section", sec,
		"`relay/1`", "72656c61792f31", "0x00", "32", "/v1/server", "accept", "Ed25519", "server_id", "pubkey", "sig")
}

// RELAY-FAIRUSE, F-03 AC4 and edge cases: status messages, close codes and
// the additive throttled member.
func TestF03_A5_docRelayStatusSection(t *testing.T) {
	sec := section(t, "relay status", func(h string) bool { return strings.Contains(h, "relay") && strings.Contains(h, "status") })
	mustContain(t, "relay status section", sec, "waiting", "connected", "throttled", "4404", "4429", "4403")
}

var relayMessages = []string{"relay.challenge", "relay.auth", "relay.client", "relay.status"}

// readFixtures returns the parsed fixtures in dir whose file names start with
// message + ".payload".
func readFixtures(t *testing.T, dir, message string) map[string]map[string]any {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, message+".payload*.json"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]any{}
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var v map[string]any
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		out[filepath.Base(p)] = v
	}
	return out
}

// Each relay control and status message has a schema message (validated by
// schema --check-fixtures) and valid and invalid fixtures; the connected
// status carries the additive throttled member.
func TestF03_A5_relayMessagesHaveSchemaAndFixtures(t *testing.T) {
	paths, err := filepath.Glob("schema/*.json")
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var f struct {
			Messages map[string]json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		for m := range f.Messages {
			have[m] = true
		}
	}
	for _, m := range relayMessages {
		if !have[m] {
			t.Errorf("no schema message %s", m)
		}
		if len(readFixtures(t, "fixtures", m)) == 0 {
			t.Errorf("no valid fixture fixtures/%s.payload*.json", m)
		}
		if len(readFixtures(t, "fixtures/invalid", m)) == 0 {
			t.Errorf("no invalid fixture fixtures/invalid/%s.payload.*.json", m)
		}
	}
	var waiting, connected, throttled bool
	for _, v := range readFixtures(t, "fixtures", "relay.status") {
		switch v["status"] {
		case "waiting":
			waiting = true
		case "connected":
			connected = connected || v["throttled"] == nil
			throttled = throttled || v["throttled"] == true
		}
	}
	if !waiting || !connected || !throttled {
		t.Errorf("relay.status fixtures: waiting %v, connected without throttled %v, connected with throttled true %v; want all",
			waiting, connected, throttled)
	}
}

func b64Len(t *testing.T, where string, v any, n int) []byte {
	t.Helper()
	s, _ := v.(string)
	b, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil || len(b) != n || base64.StdEncoding.EncodeToString(b) != s {
		t.Errorf("%s: %q is not padded Base64 of %d bytes", where, s, n)
	}
	return b
}

// Valid relay fixtures are internally coherent: the nonce is 32 bytes, the
// auth reply's server_id derives from its pubkey, the signature is 64 bytes,
// and conn ids are c_ plus a ULID.
func TestF03_A1_relayFixturesCoherent(t *testing.T) {
	for name, v := range readFixtures(t, "fixtures", "relay.challenge") {
		b64Len(t, name+" nonce", v["nonce"], 32)
	}
	for name, v := range readFixtures(t, "fixtures", "relay.auth") {
		pub := b64Len(t, name+" pubkey", v["pubkey"], 32)
		b64Len(t, name+" sig", v["sig"], 64)
		sum := sha256.Sum256(pub)
		want := "srv_" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:16]))
		if v["server_id"] != want {
			t.Errorf("%s: server_id %v does not derive from pubkey (want %s)", name, v["server_id"], want)
		}
	}
	conn := regexp.MustCompile(`^c_[0-9A-HJKMNP-TV-Z]{26}$`)
	for name, v := range readFixtures(t, "fixtures", "relay.client") {
		s, _ := v["conn"].(string)
		if v["event"] != "client" || !conn.MatchString(s) {
			t.Errorf("%s: want event client and a c_ ULID conn, got %v", name, v)
		}
	}
}

// D-19: the new fixtures and vectors carry no brand literal (placeholder
// scheme "example").
func TestF02_A1_newFixturesAndVectorsNoBrandLiteral(t *testing.T) {
	raw, err := os.ReadFile("../product/product.json")
	if err != nil {
		t.Fatal(err)
	}
	var p struct{ Name, Slug string }
	if err := json.Unmarshal(raw, &p); err != nil || p.Name == "" || p.Slug == "" {
		t.Fatalf("product.json name or slug missing: %v", err)
	}
	var files []string
	for _, g := range []string{"fixtures/relay.*.json", "fixtures/invalid/relay.*.json", "vectors/relay.json", "vectors/pairing.json"} {
		m, err := filepath.Glob(g)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	if len(files) < 4 {
		t.Fatalf("only %d S09 fixture and vector files found", len(files))
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		low := strings.ToLower(string(b))
		for _, lit := range []string{p.Name, p.Slug, "out" + "post"} {
			if strings.Contains(low, strings.ToLower(lit)) {
				t.Errorf("%s contains the brand literal %q", f, lit)
			}
		}
	}
}

// Slice S11, protocol addendum B (PUSH-WIRE, D-52): the push wire section.
func pushSection(t *testing.T) string {
	t.Helper()
	return section(t, "push wire", func(h string) bool { return strings.Contains(h, "push") })
}

func mustContainOne(t *testing.T, where, text string, alts ...string) {
	t.Helper()
	for _, s := range alts {
		if strings.Contains(text, s) {
			return
		}
	}
	t.Errorf("%s contains none of %q", where, alts)
}

// F-08 AC5: signed bytes of the three endpoints, the push domain prefix, the
// ts window (5 minutes) and the replay rule.
func TestF08_A5_docPushSigningSection(t *testing.T) {
	sec := pushSection(t)
	mustContain(t, "push section", sec, "`push/1`", "707573682f31", "0x00", "Ed25519",
		"POST /v1/registrations", "DELETE /v1/registrations/{id}", "POST /v1/push", "ts", "replay", "push.json")
	mustContainOne(t, "push section (ts window)", sec, "5 minutes", "300 s", "300,000 ms", "300000 ms")
}

// F-08 AC3: sealed is HPKE base mode to the device Noise key, plaintext
// {title, body, ids}, AAD binding server_id and the device key, a size cap,
// and the HPKE implementation named.
func TestF08_A3_docPushSealedSection(t *testing.T) {
	sec := pushSection(t)
	mustContain(t, "push section", sec, "sealed", "RFC 9180", "X25519", "HKDF-SHA256", "ChaCha20-Poly1305",
		"title", "body", "ids", "AAD", "server_id", "Noise")
	mustContainOne(t, "push section (HPKE implementation)", sec, "crypto/hpke", "golang.org/x/crypto")
}

// F-08 AC2: the additive withdraw field.
func TestF08_A2_docPushWithdrawField(t *testing.T) {
	mustContain(t, "push section", pushSection(t), "kind", "alert", "withdraw", "collapse")
}

// S09 nit: PROTOCOL.md cited SPEC 6.5 for the push/1 prefix, which SPEC never
// contains; the citation must name the PROTOCOL.md push section instead.
func TestF08_A5_docPushPrefixNotCitedToSpec(t *testing.T) {
	for i, l := range strings.Split(doc(t), "\n") {
		if strings.Contains(l, "push/1") && strings.Contains(l, "SPEC 6.5") {
			t.Errorf("PROTOCOL.md line %d cites SPEC 6.5 for push/1", i+1)
		}
	}
}

func TestF08_A5_docPushVectorAndDecisionRecorded(t *testing.T) {
	sec := section(t, "vector file format", func(h string) bool { return strings.HasPrefix(h, "## ") && strings.Contains(h, "vector") })
	mustContain(t, "vector section", sec, "push.json")
	dec := section(t, "decisions", func(h string) bool { return strings.HasPrefix(h, "## ") && strings.Contains(h, "decisions") })
	mustContain(t, "decisions section", dec, "PUSH-WIRE")
}

func TestF08_A3_pushVectorNoBrandLiteral(t *testing.T) {
	raw, err := os.ReadFile("../product/product.json")
	if err != nil {
		t.Fatal(err)
	}
	var p struct{ Name, Slug string }
	if err := json.Unmarshal(raw, &p); err != nil || p.Name == "" || p.Slug == "" {
		t.Fatalf("product.json name or slug missing: %v", err)
	}
	b, err := os.ReadFile("vectors/push.json")
	if err != nil {
		t.Fatal(err)
	}
	low := strings.ToLower(string(b))
	for _, lit := range []string{p.Name, p.Slug, "out" + "post"} {
		if strings.Contains(low, strings.ToLower(lit)) {
			t.Errorf("vectors/push.json contains the brand literal %q", lit)
		}
	}
}
