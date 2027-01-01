package hosted

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/status"
)

// The subscription words of a report's answer.
const (
	SubscriptionActive  = "active"
	SubscriptionPastDue = "past_due"
)

// When the control plane is told.
const (
	ReportLook  = 30 * time.Second // how often the address and the revoked devices are read
	ReportEvery = 15 * time.Minute // a report without any change
	MaxRevoked  = 1000             // ids in one report, the newest
)

const (
	controlPrefix   = "control/1\x00"
	reportPath      = "/v1/server/report"
	reportTimeout   = 30 * time.Second // one HTTP attempt
	maxReportAnswer = 4 << 10          // bytes of an answer that are read
)

// reportWaits are the waits after one, two, three and more failures in a row.
var reportWaits = []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 15 * time.Minute}

var errReportAnswer = errors.New("hosted: the answer to the report cannot be used")

// reportStatus is an answer other than 200.
type reportStatus int

func (s reportStatus) Error() string { return fmt.Sprintf("hosted: the report got status %d", int(s)) }

// Report is the body of POST /v1/server/report (PROTOCOL.md section 12).
type Report struct {
	ServerID string   `json:"server_id"`
	Revoked  []string `json:"revoked"`
	TS       int64    `json:"ts"`
	Sig      []byte   `json:"sig"`
}

// ReportAnswer is the answer of the control plane to a report.
type ReportAnswer struct {
	Plan         string `json:"plan"`
	Subscription string `json:"subscription"`
	ProjectsMax  *int   `json:"projects_max"` // active projects that the plan allows; nil: no limit
}

// ReportSignedBytes are the control/1 signed bytes of a report (PROTOCOL.md section 12).
func ReportSignedBytes(serverID string, revoked []string, ts int64) []byte {
	b := []byte(controlPrefix)
	for _, f := range [][]byte{
		[]byte("POST " + reportPath), []byte(serverID), []byte(strings.Join(revoked, ",")),
		binary.BigEndian.AppendUint64(nil, uint64(ts)),
	} {
		b = binary.BigEndian.AppendUint32(b, uint32(len(f)))
		b = append(b, f...)
	}
	return b
}

// ReportBody is the signed JSON body of a report; ts is Unix milliseconds.
func ReportBody(srv *identity.Server, revoked []string, ts int64) ([]byte, error) {
	if revoked == nil {
		revoked = []string{} // the member is an array also when empty
	}
	sig, err := srv.SignControl(ReportSignedBytes(srv.ID(), revoked, ts))
	if err != nil {
		return nil, err
	}
	return json.Marshal(Report{ServerID: srv.ID(), Revoked: revoked, TS: ts, Sig: sig})
}

// Reporter reports a hosted server to the control plane named in meta under control_url,
// and keeps the plan and the subscription of the last answer. It never logs a signature, a
// body or a device id.
type Reporter struct {
	DB      *sql.DB
	Server  *identity.Server
	Clock   clock.Clock    // nil: the real clock
	Log     *slog.Logger   // nil: logs nowhere
	RootCAs *x509.CertPool // nil: the system roots

	mu          sync.Mutex
	answer      status.Hosted
	projectsMax *int
	known       bool

	// The rest belongs to the loop.
	client     *http.Client
	sent       bool // a report has been accepted
	revoked    []string
	sentAt     time.Time
	retryAt    time.Time // after a failure: no request before this
	failures   int
	badAddress bool
}

// Hosted is the plan of the last answer; false before the first one.
func (r *Reporter) Hosted() (status.Hosted, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.answer, r.known
}

// ProjectLimit is how many active projects the plan of the last answer allows; false before
// the first one and for a plan without a limit.
func (r *Reporter) ProjectLimit() (limit int, known bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.projectsMax == nil {
		return 0, false
	}
	return *r.projectsMax, true
}

// Start reports at once and then looks every ReportLook until stop is called. stop cancels a
// request under way and waits for it. Start is called once.
func (r *Reporter) Start() (stop func()) {
	if r.Clock == nil {
		r.Clock = clock.Real{}
	}
	if r.Log == nil {
		r.Log = slog.New(slog.DiscardHandler)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: r.RootCAs}
	r.client = &http.Client{
		Transport: transport,
		Timeout:   reportTimeout,
		// A redirect would carry the signed body elsewhere: take the 3xx as the answer.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.look(ctx)
		timer := r.Clock.NewTimer(ReportLook)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C():
			}
			r.look(ctx)
			timer.Reset(ReportLook)
		}
	}()
	return func() {
		cancel()
		<-done
		transport.CloseIdleConnections()
	}
}

// look sends a report when one is due.
func (r *Reporter) look(ctx context.Context) {
	now := r.Clock.Now()
	if now.Before(r.retryAt) {
		return
	}
	address, ok := r.address(ctx)
	if !ok {
		return
	}
	revoked, err := r.revokedDevices(ctx)
	if err != nil {
		if ctx.Err() == nil {
			r.Log.Warn("server report: the devices were not read", "error_type", fmt.Sprintf("%T", err))
		}
		return
	}
	if r.sent && now.Sub(r.sentAt) < ReportEvery && slices.Equal(revoked, r.revoked) {
		return
	}
	err = r.send(ctx, address, revoked, now)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		r.retryAt = r.Clock.Now().Add(reportWaits[min(r.failures, len(reportWaits)-1)])
		r.failures++
		var code reportStatus
		if errors.As(err, &code) {
			r.Log.Warn("server report not accepted", "status", int(code))
		} else {
			r.Log.Warn("server report failed", "error_type", fmt.Sprintf("%T", err))
		}
		return
	}
	r.sent, r.revoked, r.sentAt = true, revoked, now
	r.retryAt, r.failures = time.Time{}, 0
}

// address is the URL of the report; false without an https address in meta.
func (r *Reporter) address(ctx context.Context) (string, bool) {
	var raw string
	err := r.DB.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'control_url'`).Scan(&raw)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
			r.Log.Warn("server report: the address was not read", "error_type", fmt.Sprintf("%T", err))
		}
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		if !r.badAddress {
			r.badAddress = true
			r.Log.Warn("server report: the control address is not an https URL with a host")
		}
		return "", false
	}
	return strings.TrimSuffix(u.String(), "/") + reportPath, true
}

// revokedDevices are the ids of the devices that are revoked or whose member is removed,
// newest first.
func (r *Reporter) revokedDevices(ctx context.Context) ([]string, error) {
	rows, err := r.DB.QueryContext(ctx, `SELECT d.id FROM devices d JOIN members m ON m.id = d.member_id
		WHERE d.revoked_at IS NOT NULL OR m.removed_at IS NOT NULL
		ORDER BY coalesce(d.revoked_at, m.removed_at) DESC, d.id DESC LIMIT ?`, MaxRevoked)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// send makes one attempt, signed afresh, and keeps the answer.
func (r *Reporter) send(ctx context.Context, address string, revoked []string, now time.Time) error {
	body, err := ReportBody(r.Server, revoked, now.UnixMilli())
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxReportAnswer))
		return reportStatus(resp.StatusCode)
	}
	var a ReportAnswer
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxReportAnswer)).Decode(&a); err != nil || a.Plan == "" ||
		a.ProjectsMax != nil && *a.ProjectsMax < 1 {
		return errReportAnswer
	}
	if a.Subscription != SubscriptionPastDue {
		a.Subscription = SubscriptionActive
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.answer, r.projectsMax, r.known = status.Hosted{Plan: a.Plan, Subscription: a.Subscription}, a.ProjectsMax, true
	return nil
}
