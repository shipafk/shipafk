// Package update finds, verifies and installs a newer release of the CLI and the daemon (F-05).
// The daemon hands an update off to a detached supervisor (Handoff, Supervise), which logs
// its steps to the logger it is given; the rest reports errors to its callers.
package update

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/release"
)

// checkEvery is the cadence of the automatic update check.
const checkEvery = 24 * time.Hour

// Response size caps: the latest-release document, SHA256SUMS, its signature, the archive.
const (
	maxDoc     = 1 << 20
	maxSums    = 1 << 20
	maxSig     = 1 << 10
	maxArchive = 512 << 20
)

// Release is one published release found by discovery; Tag matches ^v?X.Y.Z(-pre)?$.
type Release struct {
	Tag string
}

// Updater updates the installed binaries in place. Every field but RunDir, Ctl and
// HealthWindow is required. All network access goes through HTTP, to brand.ReleaseAPIURL
// and brand.ReleaseDownloadURL only.
type Updater struct {
	HTTP        *http.Client
	PublicKey   string // Base64 Ed25519 release key (brand.ReleasePublicKey); empty refuses
	Current     string // version of the running binaries
	CLIPath     string
	DaemonPath  string
	Service     platform.ServiceManager
	ServiceName string
	Parker      SessionParker
	// Health asks the daemon on its control socket for the version it runs.
	Health func(ctx context.Context) (version string, err error)
	Clock  clock.Clock
	// RunDir holds the hand-off files (Layout.Run); empty refuses Handoff.
	RunDir string
	// Ctl is the control endpoint the supervisor health-checks (Layout.Ctl).
	Ctl string
	// HealthWindow is how long a restarted daemon has to answer; 0 means 30 s.
	HealthWindow time.Duration
}

// Latest returns the latest published release.
func (u *Updater) Latest(ctx context.Context) (Release, error) {
	b, err := u.fetch(ctx, brand.ReleaseAPIURL, maxDoc)
	if err != nil {
		return Release{}, err
	}
	var doc struct {
		Tag string `json:"tag_name"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return Release{}, fmt.Errorf("update: latest release: %w", err)
	}
	// Compare validates the tag format; the comparison itself is unused.
	if _, err := release.Compare(doc.Tag, doc.Tag); err != nil {
		return Release{}, err
	}
	return Release{Tag: doc.Tag}, nil
}

// Due reports whether the daily update check runs at now, given the last check. The
// config key update_check set to false disables it; a last check in the future (the clock
// moved back) counts as due.
func Due(cfg config.Config, last, now time.Time) bool {
	return cfg.UpdateCheck && (last.IsZero() || last.After(now) || now.Sub(last) >= checkEvery)
}

// assetURL is a file of the release tag on the release host.
func assetURL(tag, file string) string {
	return brand.ReleaseDownloadURL + "/" + tag + "/" + file
}

// fetch GETs url and returns its body, refusing any status but 200 and bodies over limit.
func (u *Updater) fetch(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("update: %w", err)
	}
	resp, err := u.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("update: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("update: %s: %s", url, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("update: %s: %w", url, err)
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("update: %s: larger than %d bytes", url, limit)
	}
	return b, nil
}
