package hosted_test

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/hosted"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/project"
	"github.com/shipafk/shipafk/internal/status"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/testkit"
)

const (
	m32s13DeviceA = "01J0000000000000000000000A"
	m32s13DeviceB = "01J0000000000000000000000B"
)

// m32s13Control is a fake control plane over TLS.
type m32s13Control struct {
	url   string
	roots *x509.CertPool

	mu     sync.Mutex
	code   int
	answer string
	bodies []string
}

func m32s13NewControl(t *testing.T) *m32s13Control {
	t.Helper()
	c := &m32s13Control{code: http.StatusOK, answer: `{"plan":"Solo","subscription":"active"}`, roots: x509.NewCertPool()}
	hs := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPost || r.URL.Path != "/v1/server/report" ||
			r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected request %s %s: %v", r.Method, r.URL.Path, err)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.bodies = append(c.bodies, string(body))
		w.WriteHeader(c.code)
		_, _ = io.WriteString(w, c.answer)
	}))
	t.Cleanup(hs.Close)
	c.url = hs.URL
	c.roots.AddCert(hs.Certificate())
	return c
}

func (c *m32s13Control) reply(code int, answer string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.code, c.answer = code, answer
}

func (c *m32s13Control) requests() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.bodies)
}

// last is the newest request.
func (c *m32s13Control) last(t *testing.T) hosted.Report {
	t.Helper()
	all := c.requests()
	if len(all) == 0 {
		t.Fatal("no request")
	}
	var r hosted.Report
	if err := json.Unmarshal([]byte(all[len(all)-1]), &r); err != nil {
		t.Fatal(err)
	}
	return r
}

type m32s13Rig struct {
	t        *testing.T
	db       *sql.DB
	clk      *clock.Fake
	log      bytes.Buffer // written by the loop only; read between looks
	reporter *hosted.Reporter
}

// m32s13NewRig is a database with one active member and no control_url. Its server key is
// the one of the vector case.
func m32s13NewRig(t *testing.T, control *m32s13Control, vectorCase string) *m32s13Rig {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	seed := sha256.Sum256([]byte(vectorCase + "/server_sign"))
	noiseKey := sha256.Sum256([]byte(vectorCase + "/server_noise"))
	srv, err := identity.FromKeys(seed[:], noiseKey[:])
	if err != nil {
		t.Fatal(err)
	}
	r := &m32s13Rig{t: t, db: db, clk: clock.NewFake(start)}
	r.reporter = &hosted.Reporter{
		DB: db, Server: srv, Clock: r.clk, RootCAs: control.roots,
		Log: slog.New(slog.NewTextHandler(&r.log, nil)),
	}
	r.exec(`INSERT INTO members (id, display_name, role, created_at) VALUES ('m', 'Ada', 'owner', 1)`)
	return r
}

func (r *m32s13Rig) exec(query string, args ...any) {
	r.t.Helper()
	if _, err := r.db.Exec(query, args...); err != nil {
		r.t.Fatal(err)
	}
}

func (r *m32s13Rig) address(url string) {
	r.t.Helper()
	r.exec(`INSERT INTO meta (key, value) VALUES ('control_url', ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, url)
}

// device inserts a device of member; revokedAt 0 is not revoked.
func (r *m32s13Rig) device(id, member string, revokedAt int64) {
	r.t.Helper()
	key := sha256.Sum256([]byte(id))
	var revoked any
	if revokedAt != 0 {
		revoked = revokedAt
	}
	r.exec(`INSERT INTO devices (id, member_id, name, platform, noise_pubkey, sign_pubkey, proof_pubkey, created_at, revoked_at)
		VALUES (?, ?, 'Pixel', 'ios', ?, x'00', x'00', 1, ?)`, id, member, key[:], revoked)
}

// start starts the reporter and returns once its first look is over.
func (r *m32s13Rig) start() {
	r.t.Helper()
	r.t.Cleanup(r.reporter.Start())
	m32s13Armed(r.t, r.clk, 1)
}

func (r *m32s13Rig) look() {
	r.t.Helper()
	looked(r.t, r.clk, func() bool { return false })
}

func m32s13Request(t *testing.T, name string) string {
	t.Helper()
	var f struct {
		Vectors []struct {
			Name    string `json:"name"`
			Request string `json:"request"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(testkit.Vector(t, "control.json"), &f); err != nil {
		t.Fatal(err)
	}
	for _, v := range f.Vectors {
		if v.Name == name {
			return v.Request
		}
	}
	t.Fatalf("control.json has no case %q", name)
	return ""
}

// The fake clock starts at the ts of the vectors.
func TestF32_theReportEqualsTheVector(t *testing.T) {
	control := m32s13NewControl(t)
	r := m32s13NewRig(t, control, "report")
	r.device("01J0000000000000000000000C", "m", 0)
	r.address(control.url)
	r.start()
	if got, want := control.requests(), []string{m32s13Request(t, "report")}; !slices.Equal(got, want) {
		t.Errorf("requests %v, want %v", got, want)
	}
}

// Revoked devices and those of removed members are listed, newest first.
func TestF32_theReportWithRevokedDevicesEqualsTheVector(t *testing.T) {
	control := m32s13NewControl(t)
	r := m32s13NewRig(t, control, "report_revoked")
	r.exec(`INSERT INTO members (id, display_name, role, created_at, removed_at) VALUES ('gone', 'Bo', 'member', 1, 1)`)
	r.device(m32s13DeviceB, "gone", 0)
	r.device(m32s13DeviceA, "m", 2)
	r.device("01J0000000000000000000000C", "m", 0)
	r.address(control.url)
	r.start()
	if got, want := control.requests(), []string{m32s13Request(t, "report_revoked")}; !slices.Equal(got, want) {
		t.Errorf("requests %v, want %v", got, want)
	}
}

func TestF32_theReportHoldsAtMostTheNewestThousand(t *testing.T) {
	control := m32s13NewControl(t)
	r := m32s13NewRig(t, control, "report")
	id := func(i int) string { return fmt.Sprintf("01J%023d", i) }
	for i := 1; i <= hosted.MaxRevoked+1; i++ {
		r.device(id(i), "m", int64(i))
	}
	r.address(control.url)
	r.start()
	got := control.last(t).Revoked
	if len(got) != hosted.MaxRevoked || got[0] != id(hosted.MaxRevoked+1) || got[len(got)-1] != id(2) {
		t.Errorf("%d ids from %s to %s", len(got), got[0], got[len(got)-1])
	}
}

func TestF32_aRevokedDeviceIsReportedWithin30SecondsAndOtherwiseEvery15Minutes(t *testing.T) {
	control := m32s13NewControl(t)
	r := m32s13NewRig(t, control, "report")
	r.device(m32s13DeviceA, "m", 0)
	r.address(control.url)
	r.start()
	r.look()
	if n := len(control.requests()); n != 1 {
		t.Fatalf("%d requests without a change, want 1", n)
	}
	r.exec(`UPDATE devices SET revoked_at = 5 WHERE id = ?`, m32s13DeviceA)
	r.look() // 30 seconds
	if got := control.last(t).Revoked; len(control.requests()) != 2 || !slices.Equal(got, []string{m32s13DeviceA}) {
		t.Fatalf("%d requests, last revoked %v", len(control.requests()), got)
	}
	every := int(hosted.ReportEvery / hosted.ReportLook)
	for range every - 1 {
		r.look()
	}
	if n := len(control.requests()); n != 2 {
		t.Fatalf("%d requests before 15 minutes, want 2", n)
	}
	r.look()
	if n := len(control.requests()); n != 3 {
		t.Errorf("%d requests after 15 minutes, want 3", n)
	}
}

func TestF32_aFailingControlPlaneIsAskedAfter1And2And4And15Minutes(t *testing.T) {
	control := m32s13NewControl(t)
	control.reply(http.StatusInternalServerError, "")
	r := m32s13NewRig(t, control, "report")
	r.address(control.url)
	r.start()
	at, seen, looks := []int{0}, 1, 0
	until := func(last int) {
		for looks < last {
			looks++
			r.look()
			if n := len(control.requests()); n != seen {
				seen, at = n, append(at, looks)
			}
		}
	}
	until(74)
	if want := []int{0, 2, 6, 14, 44, 74}; !slices.Equal(at, want) {
		t.Fatalf("requests at looks %v, want %v", at, want)
	}
	control.reply(http.StatusOK, `{"plan":"Solo","subscription":"active"}`)
	until(104)
	// A success starts the waits over.
	control.reply(http.StatusForbidden, "")
	until(136)
	if want := []int{0, 2, 6, 14, 44, 74, 104, 134, 136}; !slices.Equal(at, want) {
		t.Errorf("requests at looks %v, want %v", at, want)
	}
}

func TestF32_thePlanIsTheOneOfTheLastAnswer(t *testing.T) {
	control := m32s13NewControl(t)
	control.reply(http.StatusForbidden, `{"code":"forbidden"}`)
	r := m32s13NewRig(t, control, "report")
	r.device(m32s13DeviceA, "m", 0)
	r.address(control.url)
	r.start()
	check := func(want status.Hosted, known bool) {
		t.Helper()
		if got, ok := r.reporter.Hosted(); ok != known || got != want {
			t.Errorf("Hosted = %+v %v, want %+v %v", got, ok, want, known)
		}
	}
	check(status.Hosted{}, false)

	control.reply(http.StatusOK, `{"plan":"Solo","subscription":"past_due"}`)
	r.look()
	r.look() // 1 minute
	check(status.Hosted{Plan: "Solo", Subscription: "past_due"}, true)

	control.reply(http.StatusOK, `{"plan":"Team","subscription":"frozen"}`)
	r.exec(`UPDATE devices SET revoked_at = 5`)
	r.look()
	check(status.Hosted{Plan: "Team", Subscription: "active"}, true)

	control.reply(http.StatusOK, `not JSON`)
	r.exec(`UPDATE devices SET revoked_at = NULL`)
	r.look()
	check(status.Hosted{Plan: "Team", Subscription: "active"}, true)
}

func TestF10_theProjectLimitIsTheOneOfTheLastAnswer(t *testing.T) {
	control := m32s13NewControl(t)
	control.reply(http.StatusForbidden, `{"code":"forbidden"}`)
	r := m32s13NewRig(t, control, "report")
	r.device(m32s13DeviceA, "m", 0)
	r.address(control.url)
	r.start()
	check := func(what string, want int, known bool) {
		t.Helper()
		if got, ok := r.reporter.ProjectLimit(); ok != known || got != want {
			t.Errorf("%s: ProjectLimit = %d %v, want %d %v", what, got, ok, want, known)
		}
	}
	check("no answer yet", 0, false)

	// A change of the revoked devices makes the next look send a report.
	revoked := false
	report := func(answer string) {
		t.Helper()
		control.reply(http.StatusOK, answer)
		if revoked = !revoked; revoked {
			r.exec(`UPDATE devices SET revoked_at = 5`)
		} else {
			r.exec(`UPDATE devices SET revoked_at = NULL`)
		}
		r.look()
	}
	control.reply(http.StatusOK, `{"plan":"Solo","subscription":"active","projects_max":3}`)
	r.look()
	r.look() // 1 minute
	check("the first answer", 3, true)
	report(`{"plan":"Pro","subscription":"active","projects_max":10}`)
	check("a larger plan", 10, true)
	// An answer that makes no sense changes nothing, as one that is not JSON.
	control.reply(http.StatusOK, `{"plan":"Solo","subscription":"active","projects_max":0}`)
	r.exec(`UPDATE devices SET revoked_at = NULL`)
	r.look()
	check("zero", 10, true)
	if got, _ := r.reporter.Hosted(); got.Plan != "Pro" {
		t.Errorf("the plan of an answer that cannot be used counts: %q", got.Plan)
	}
}

func TestF10_anAnswerWithoutAProjectLimitIsNoLimit(t *testing.T) {
	control := m32s13NewControl(t)
	control.reply(http.StatusOK, `{"plan":"Solo","subscription":"active","projects_max":3}`)
	r := m32s13NewRig(t, control, "report")
	r.device(m32s13DeviceA, "m", 0)
	r.address(control.url)
	r.start()
	r.look()
	if got, known := r.reporter.ProjectLimit(); !known || got != 3 {
		t.Fatalf("ProjectLimit = %d %v, want 3", got, known)
	}
	control.reply(http.StatusOK, `{"plan":"Solo","subscription":"active"}`)
	r.exec(`UPDATE devices SET revoked_at = 5`)
	r.look()
	if got, known := r.reporter.ProjectLimit(); known {
		t.Errorf("ProjectLimit = %d after an answer without one", got)
	}
}

func TestF32_noRequestWithoutAnHTTPSControlAddress(t *testing.T) {
	control := m32s13NewControl(t)
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a request over http")
	}))
	t.Cleanup(plain.Close)
	r := m32s13NewRig(t, control, "report")
	r.start()
	r.look()
	r.address(plain.URL)
	r.look()
	if n := len(control.requests()); n != 0 {
		t.Fatalf("%d requests without an https address", n)
	}
	r.address(control.url)
	r.look() // 30 seconds after it appears
	if n := len(control.requests()); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}

func TestF32_theReportNeverReachesTheLog(t *testing.T) {
	control := m32s13NewControl(t)
	control.reply(http.StatusInternalServerError, "")
	r := m32s13NewRig(t, control, "report")
	r.device(m32s13DeviceA, "m", 2)
	r.address(control.url)
	r.start()
	sig := base64.StdEncoding.EncodeToString(control.last(t).Sig)

	control.reply(http.StatusOK, `not JSON`)
	r.look()
	r.look()
	r.address("https://127.0.0.1:1") // nothing listens
	for range 4 {
		r.look()
	}
	out := r.log.String()
	if !strings.Contains(out, "server report") {
		t.Fatal("the failures were not logged")
	}
	for _, secret := range []string{m32s13DeviceA, sig, `"revoked"`, `"sig"`} {
		if strings.Contains(out, secret) {
			t.Error("the log holds a part of the request")
		}
	}
}

// The daemon reads the address from meta and provides the plan to server.status.
func TestF32_aHostedDaemonReportsAndProvidesItsPlan(t *testing.T) {
	control := m32s13NewControl(t)
	s, clk := m32s13Daemon(t, hostedConfig, daemon.HostedAdmin{Files: m32s13Files(t), RootCAs: control.roots})
	src, ok := daemon.Lookup[status.HostedSource](s.deps)
	if !ok {
		t.Fatal("no HostedSource")
	}
	m32s13Armed(t, clk, 1)
	if _, known := src.Hosted(); known || len(control.requests()) != 0 {
		t.Fatal("a plan or a request without control_url")
	}
	s.exec(`INSERT INTO meta (key, value) VALUES ('control_url', ?)`, control.url)
	looked(t, clk, s.ended)
	if got, known := src.Hosted(); !known || got != (status.Hosted{Plan: "Solo", Subscription: "active"}) {
		t.Errorf("Hosted = %+v %v", got, known)
	}
	if limit, ok := daemon.Lookup[project.LimitSource](s.deps); !ok {
		t.Error("no LimitSource for the project module")
	} else if n, known := limit.ProjectLimit(); known {
		t.Errorf("ProjectLimit = %d, want none: the answer has no projects_max", n)
	}
}
