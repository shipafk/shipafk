package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/release"
	"github.com/shipafk/shipafk/internal/rpc"
)

// CtlCommand is the name of the control command behind the CLI update command.
const CtlCommand = "update"

// runEvery is how often Run looks whether the daily check is due.
const runEvery = time.Hour

// codeServerError is the JSON-RPC code under which every schema error code travels
// (PROTOCOL.md section 6.2).
const codeServerError = -32000

// refuse is an RPC refusal with a schema error code and a fixed message that names no URL.
func refuse(code, msg string) *rpc.Error {
	return &rpc.Error{Code: codeServerError, DataCode: code, Message: msg}
}

// Control is the daemon side of the update feature: the server.update.start handler, the
// daily check with the update_available notice, and the control command of the CLI.
type Control struct {
	Updater  *Updater
	Config   func() (config.Config, error) // read on every check, so update_check applies at once
	Notifier rpc.Notifier
	Sessions func() int   // live sessions that an update parks (a parker reporting 0 until F-13)
	Log      *slog.Logger // optional: failures of the background update and of the daily check
	State    State        // the check state across restarts; nil keeps it in memory only
	// Perform runs a started update; the daemon sets Updater.Handoff. Nil runs Updater.Apply
	// in this process, which a real service restart kills (tests only).
	Perform func(ctx context.Context, rel Release) error
	// Audit records server.update before an update starts; an update whose entry cannot be
	// written does not start. Nil records nothing: the audit switch is off.
	Audit audit.Recorder

	mu        sync.Mutex
	loaded    bool      // State has been read into last, available and notified
	last      time.Time // when the daily check last asked the release host
	available string    // newer version found by the daily check, "" when none
	notified  string    // version the last update_available notice named
	job       *job      // the update started last
}

// job is one background update; err is final once done is closed.
type job struct {
	done chan struct{}
	err  error
}

// started is the server.update.start result (protocol/schema/server.json).
type started struct {
	From           string `json:"from"`
	To             string `json:"to"`
	SessionsToPark int    `json:"sessions_to_park"`
}

// Report is the answer of the control command CtlCommand. Available is the newer version
// found, "" when none; Started is true when an update has been started for it.
type Report struct {
	Current        string `json:"current"`
	Available      string `json:"available,omitempty"`
	Started        bool   `json:"started,omitempty"`
	SessionsToPark int    `json:"sessions_to_park,omitempty"`
}

// ServerUpdateStart answers server.update.start (register it through router.Register only).
func (c *Control) ServerUpdateStart(ctx context.Context, req *rpc.Request) (any, error) {
	var by audit.Entry
	if caller, ok := req.Principal.(rpc.Caller); ok {
		by.MemberID, by.DeviceID = caller.MemberID(), caller.DeviceID()
	}
	s, err := c.start(ctx, by)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// start finds the newest release and, when it is newer than the running version, runs the
// update in the background, on a context that outlives ctx. Only one update runs at a time.
// by names who asked for it, for the audit entry; it is empty for the CLI, which knows no
// member.
func (c *Control) start(ctx context.Context, by audit.Entry) (*started, error) {
	if c.Updater.PublicKey == "" {
		return nil, refuse("failed_precondition", "This build cannot verify releases, so it does not install updates.")
	}
	c.mu.Lock()
	c.load()
	if (c.job != nil && !c.job.finished()) || c.Updater.Busy() {
		c.mu.Unlock()
		return nil, refuse("failed_precondition", "An update is already running.")
	}
	j := &job{done: make(chan struct{})}
	c.job = j // claims the slot until this call ends or the update does
	c.mu.Unlock()

	rel, to, err := c.newer(ctx)
	if err == nil && to == "" {
		err = refuse("failed_precondition", "No newer version is available.")
	}
	// The entry comes first: no update starts that the audit log does not know about.
	if err == nil && c.Audit != nil {
		by.Action, by.Target = "server.update", to
		if rerr := c.Audit.Record(context.WithoutCancel(ctx), by); rerr != nil {
			err = fmt.Errorf("update: audit server.update: %w", rerr)
		}
	}
	if err != nil {
		c.mu.Lock()
		c.job = nil
		c.mu.Unlock()
		close(j.done) // a Wait that already holds j must not block
		return nil, err
	}
	perform := c.Perform
	if perform == nil {
		perform = func(ctx context.Context, rel Release) error {
			_, err := c.Updater.Apply(ctx, rel)
			return err
		}
	}
	go func() {
		defer close(j.done)
		if j.err = perform(context.WithoutCancel(ctx), rel); j.err != nil && c.Log != nil {
			c.Log.Warn("update failed", "to", to, "err", j.err)
		}
	}()
	n := 0
	if c.Sessions != nil {
		n = c.Sessions()
	}
	return &started{From: c.Updater.Current, To: to, SessionsToPark: n}, nil
}

func (j *job) finished() bool {
	select {
	case <-j.done:
		return true
	default:
		return false
	}
}

// newer asks the release host for the latest release and returns it with its version
// without a leading "v" when that is newer than the running one, "" when it is not (the
// same, older or a downgrade). Failures are RPC refusals.
func (c *Control) newer(ctx context.Context) (Release, string, error) {
	rel, err := c.Updater.Latest(ctx)
	if err != nil {
		if c.Log != nil {
			c.Log.Warn("update lookup failed", "err", err)
		}
		return Release{}, "", refuse("unavailable", "The release host cannot be reached right now.")
	}
	v, err := c.newerVersion(rel)
	if err != nil {
		return Release{}, "", refuse("failed_precondition", "The running version cannot be compared with the latest release.")
	}
	return rel, v, nil
}

func (c *Control) newerVersion(rel Release) (string, error) {
	cmp, err := release.Compare(c.Updater.Current, rel.Tag)
	if err != nil || cmp >= 0 {
		return "", err
	}
	return strings.TrimPrefix(rel.Tag, "v"), nil
}

// Check runs the daily update check when it is due on Updater.Clock and returns the newer
// version it found, "" when none, when not due or when the check is disabled. A newer
// version is announced once per version with a server.notice to the admins; the notice
// carries the version only. A build without a release key never checks. The check time,
// the version found and the version announced are kept in State, the announced one before
// the notice goes out, so a restart neither checks again early nor announces a tag twice.
func (c *Control) Check(ctx context.Context) (string, error) {
	if c.Updater.PublicKey == "" {
		return "", nil
	}
	cfg, err := c.Config()
	if err != nil {
		return "", err
	}
	now := c.Updater.Clock.Now()
	c.mu.Lock()
	c.load()
	due := Due(cfg, c.last, now)
	if due {
		c.last = now
	}
	c.mu.Unlock()
	if !due {
		return "", nil
	}
	c.save(keyCheckedAt, now.UTC().Format(time.RFC3339))
	rel, err := c.Updater.Latest(ctx)
	if err != nil {
		return "", err
	}
	v, err := c.newerVersion(rel)
	if err != nil {
		return "", err
	}
	c.save(keyAvailable, v)
	c.mu.Lock()
	c.available = v
	announce := v != "" && v != c.notified
	if announce {
		c.notified = v
	}
	c.mu.Unlock()
	if announce {
		c.save(keyNotified, v)
		c.Notifier.Notify(ctx, "server.notice", map[string]string{"notice": "update_available", "version": v},
			rpc.Audience{Kind: rpc.AudienceAdmins})
	}
	return v, nil
}

// Available is the newer version the last check found, "" when none (server.status).
func (c *Control) Available() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.load()
	return c.available
}

// load reads the check state from State once; the caller holds mu. A stored version that
// is not newer than the running one is dropped (it is the running one after an update). A
// failing read is logged and counts as nothing stored.
func (c *Control) load() {
	if c.loaded {
		return
	}
	c.loaded = true
	if c.State == nil {
		return
	}
	if t, err := time.Parse(time.RFC3339, c.read(keyCheckedAt)); err == nil {
		c.last = t
	}
	if v := c.read(keyAvailable); v != "" {
		if cmp, err := release.Compare(c.Updater.Current, v); err == nil && cmp < 0 {
			c.available = v
		}
	}
	c.notified = c.read(keyNotified)
}

func (c *Control) read(key string) string {
	v, _, err := c.State.Get(key)
	if err != nil {
		c.stateFailed("read", key, err)
		return ""
	}
	return v
}

// save stores one key of the check state; a failure is logged and changes nothing else.
func (c *Control) save(key, value string) {
	if c.State == nil {
		return
	}
	if err := c.State.Set(key, value); err != nil {
		c.stateFailed("write", key, err)
	}
}

// stateFailed logs the error type only: the message of a store error may name files.
func (c *Control) stateFailed(op, key string, err error) {
	if c.Log != nil {
		c.Log.Warn("update check state "+op+" failed", "key", key, "err_type", fmt.Sprintf("%T", err))
	}
}

// Wait blocks until the update started last has ended and returns its outcome; nil when
// none was started.
func (c *Control) Wait() error {
	c.mu.Lock()
	j := c.job
	c.mu.Unlock()
	if j == nil {
		return nil
	}
	<-j.done
	return j.err
}

// Ctl answers the control command CtlCommand of the CLI. The parameter check true only
// looks: it asks the release host and changes nothing, sends nothing.
func (c *Control) Ctl(ctx context.Context, params json.RawMessage) (any, error) {
	var p struct {
		Check bool `json:"check"`
	}
	if len(params) > 0 {
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &ctl.Error{Code: ctl.CodeInvalidRequest, Message: "the update command takes only check"}
		}
	}
	rep := Report{Current: c.Updater.Current}
	if p.Check {
		rel, err := c.Updater.Latest(ctx)
		if err != nil {
			return nil, fmt.Errorf("cannot reach the release host: %w", err)
		}
		if rep.Available, err = c.newerVersion(rel); err != nil {
			return nil, err
		}
		return rep, nil
	}
	s, err := c.start(ctx, audit.Entry{})
	var re *rpc.Error
	if errors.As(err, &re) {
		return nil, &ctl.Error{Code: re.DataCode, Message: re.Message}
	}
	if err != nil {
		return nil, err
	}
	rep.Available, rep.Started, rep.SessionsToPark = s.To, true, s.SessionsToPark
	return rep, nil
}

// Run repeats Check until ctx ends and sweeps update leftovers every hour.
func (c *Control) Run(ctx context.Context) {
	for {
		if _, err := c.Check(ctx); err != nil && ctx.Err() == nil && c.Log != nil {
			c.Log.Warn("update check failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-c.Updater.Clock.After(runEvery):
			if u := c.Updater; u.RunDir != "" {
				Sweep(filepath.Dir(u.DaemonPath), u.RunDir, u.Clock.Now(), c.Log)
			}
		}
	}
}
