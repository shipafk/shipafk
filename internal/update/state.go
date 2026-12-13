package update

import (
	"database/sql"
	"errors"
)

// Meta keys of the daily check state (SPEC 5.1, D-56).
const (
	keyCheckedAt = "update_checked_at" // time of the last check, RFC3339 UTC
	keyAvailable = "update_available"  // newer version the last check found, "" when none
	keyNotified  = "update_notified"   // version the last update_available notice named
)

// State keeps the daily check state across restarts. Get of a missing key returns
// ("", false, nil).
type State interface {
	Get(key string) (value string, ok bool, err error)
	Set(key, value string) error
}

// NewMetaState is a State over the meta table of db (internal/store).
func NewMetaState(db *sql.DB) State { return metaState{db} }

type metaState struct{ db *sql.DB }

func (m metaState) Get(key string) (string, bool, error) {
	var v string
	err := m.db.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

func (m metaState) Set(key, value string) error {
	_, err := m.db.Exec(`INSERT INTO meta (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}
