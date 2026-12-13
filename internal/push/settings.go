// Package push holds the push notification side of the daemon: per-device settings and
// quiet hours (F-08, this file and quiet.go), device.push.register (register.go) and the
// sender (S41).
package push

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/shipafk/shipafk/internal/rpc"
)

const serverError = -32000 // JSON-RPC code of the application errors (PROTOCOL 6.2)

var (
	errDenied = &rpc.Error{Code: serverError, DataCode: "permission_denied", Message: "This is not allowed for this device."}
	errBadTZ  = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "The time zone is not an IANA zone name."}
	errBadSet = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "The notification settings are not valid."}
)

// Settings is notify_settings: the JSON stored in devices.notify and sent by
// notify.settings.get and set.
type Settings struct {
	Categories        Categories `json:"categories"`
	Quiet             *Quiet     `json:"quiet"`
	LockScreenActions bool       `json:"lock_screen_actions"`
	TZ                string     `json:"tz"`
}

// Defaults are the settings of a device that never set any: every category on, no quiet
// window, lock-screen actions off (F-08), and the server's time zone (tz "").
func Defaults() Settings {
	return Settings{Categories: Categories{
		Approval: true, NeedsInput: true, Finished: true, Failed: true,
		Landing: true, Action: true, AgentAuth: true, Member: true,
	}}
}

// Parse reads the devices.notify JSON of a device; members it lacks (the column starts as
// "{}") keep their Defaults.
func Parse(raw string) (Settings, error) {
	s := Defaults()
	return s, json.Unmarshal([]byte(raw), &s)
}

// validate checks what the schema cannot: tz is "" (the server default) or an IANA zone
// name the zone database knows, and a quiet window reads as two HH:MM times.
func (s Settings) validate() error {
	if s.TZ != "" {
		if _, err := time.LoadLocation(s.TZ); err != nil || s.TZ == "Local" {
			return errBadTZ
		}
	}
	if s.Quiet != nil {
		if _, _, ok := s.Quiet.minutes(); !ok {
			return errBadSet
		}
	}
	return nil
}

// Config is what New needs.
type Config struct {
	DB     *sql.DB
	Logger *slog.Logger
}

// Service serves notify.settings.get, notify.settings.set and device.push.register for
// the calling device only: no method takes a device id, so none can name another device.
type Service struct {
	db  *sql.DB
	log *slog.Logger
}

// New returns a Service.
func New(cfg Config) *Service {
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{db: cfg.DB, log: log}
}

// device is the id of the paired, unrevoked device calling req; the router already
// checked its role.
func device(req *rpc.Request) (string, error) {
	c, ok := req.Principal.(rpc.Caller)
	if !ok || c.Pairing() || c.Revoked() || c.DeviceID() == "" {
		return "", errDenied
	}
	return c.DeviceID(), nil
}

// NotifySettingsGet is notify.settings.get.
func (s *Service) NotifySettingsGet(ctx context.Context, req *rpc.Request) (any, error) {
	id, err := device(req)
	if err != nil {
		return nil, err
	}
	var raw string
	switch err := s.db.QueryRowContext(ctx, `SELECT notify FROM devices WHERE id = ? AND revoked_at IS NULL`, id).Scan(&raw); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, errDenied
	case err != nil:
		return nil, err
	}
	return Parse(raw)
}

// NotifySettingsSet is notify.settings.set.
func (s *Service) NotifySettingsSet(ctx context.Context, req *rpc.Request) (any, error) {
	id, err := device(req)
	if err != nil {
		return nil, err
	}
	var set Settings
	if json.Unmarshal(req.Params, &set) != nil {
		return nil, errBadSet
	}
	if err := set.validate(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(set)
	if err != nil {
		return nil, err
	}
	return s.update(ctx, `UPDATE devices SET notify = ? WHERE id = ? AND revoked_at IS NULL`, string(raw), id)
}

// update runs a one-row UPDATE of the calling device; no such live device is denied.
func (s *Service) update(ctx context.Context, query string, value, id string) (any, error) {
	res, err := s.db.ExecContext(ctx, query, value, id)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return nil, errDenied
	}
	return struct{}{}, nil
}
