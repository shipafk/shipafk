package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	// maxPage is the most entries List returns at once.
	maxPage = 200
	// maxResult is one control frame minus the JSON-RPC envelope around the result.
	maxResult = 65514 - 256
)

var errParams = &rpc.Error{Code: -32000, DataCode: "invalid_argument", Message: "The parameters are not valid for this method."}

// selectEntries reads entries with the names the member and the device have now. Removed
// members and revoked devices keep their rows, so they keep their names.
const selectEntries = `SELECT a.id, a.ts, m.display_name, d.name, a.action, a.target, a.detail
	FROM audit_log a
	LEFT JOIN members m ON m.id = a.member_id
	LEFT JOIN devices d ON d.id = a.device_id`

// Filter selects and pages the entries of List. A nil BeforeID starts at the newest entry;
// an empty MemberID or Action and a zero BeforeTS (Unix milliseconds) do not narrow the list.
// An Action that ends with a dot is a prefix, any other Action is matched exactly. A Limit
// outside 1 to 200 means 200.
type Filter struct {
	BeforeID *int64
	Limit    int
	MemberID string
	Action   string
	BeforeTS int64
}

// Listed is one entry as audit.list shows it (protocol/schema/audit.json). A nil pointer
// encodes as null.
type Listed struct {
	ID     int64   `json:"id"`
	TS     int64   `json:"ts"`
	Member *string `json:"member"`
	Device *string `json:"device"`
	Action string  `json:"action"`
	Target *string `json:"target"`
}

// List returns the entries f selects, newest first.
func (l *Log) List(ctx context.Context, f Filter) ([]Listed, error) {
	if f.Limit < 1 || f.Limit > maxPage {
		f.Limit = maxPage
	}
	var where []string
	var args []any
	if f.BeforeID != nil {
		where, args = append(where, `a.id < ?`), append(args, *f.BeforeID)
	}
	if f.MemberID != "" {
		where, args = append(where, `a.member_id = ?`), append(args, f.MemberID)
	}
	switch {
	case strings.HasSuffix(f.Action, "."):
		// Not LIKE: "_" is part of action names and a wildcard there.
		where, args = append(where, `substr(a.action, 1, length(?)) = ?`), append(args, f.Action, f.Action)
	case f.Action != "":
		where, args = append(where, `a.action = ?`), append(args, f.Action)
	}
	if f.BeforeTS != 0 {
		where, args = append(where, `a.ts < ?`), append(args, f.BeforeTS)
	}
	query := selectEntries
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, ` AND `)
	}
	rows, err := l.db.QueryContext(ctx, query+` ORDER BY a.id DESC LIMIT ?`, append(args, f.Limit)...)
	if err != nil {
		return nil, fmt.Errorf("audit: list: %w", err)
	}
	defer rows.Close()
	list := []Listed{}
	for rows.Next() {
		e, _, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("audit: list: %w", err)
	}
	return list, nil
}

// scanEntry reads one row of selectEntries: the entry and its stored detail.
func scanEntry(rows *sql.Rows) (Listed, string, error) {
	var e Listed
	var detail string
	if err := rows.Scan(&e.ID, &e.TS, &e.Member, &e.Device, &e.Action, &e.Target, &detail); err != nil {
		return Listed{}, "", fmt.Errorf("audit: read entry: %w", err)
	}
	return e, detail, nil
}

type listResult struct {
	Entries []Listed `json:"entries"`
}

// ListRPC is audit.list (admin and above). A page that would not fit one control frame ends
// early; the next page starts at the last entry that was sent.
func (l *Log) ListRPC(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		BeforeID *int64 `json:"before_id"`
		Limit    int    `json:"limit"`
		MemberID string `json:"member_id"`
		Action   string `json:"action"`
		BeforeTS int64  `json:"before_ts"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, errParams
	}
	entries, err := l.List(ctx, Filter{BeforeID: p.BeforeID, Limit: p.Limit, MemberID: p.MemberID, Action: p.Action, BeforeTS: p.BeforeTS})
	if err != nil {
		return nil, err
	}
	size := len(`{"entries":[]}`)
	for i, e := range entries {
		b, err := json.Marshal(e)
		if err != nil {
			return nil, fmt.Errorf("audit: encode entry: %w", err)
		}
		if size += len(b) + 1; size > maxResult {
			entries = entries[:i]
			break
		}
	}
	return listResult{Entries: entries}, nil
}
