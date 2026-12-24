package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/shipafk/shipafk/internal/ctl"
)

// CtlExport is the control command that exports the log. It is served only on the local
// control channel, never over RPC.
const CtlExport = "audit.export"

// actionExport is the action of the entry every export writes about itself.
const actionExport = "audit.export"

// ExportParams is what CtlExport takes. Since is the date as typed on the command line
// (YYYY-MM-DD, from the start of that day in UTC), empty for the whole log.
type ExportParams struct {
	Since string `json:"since,omitempty"`
}

// ExportResult is what CtlExport answers: the entries as JSON lines.
type ExportResult struct {
	Lines string `json:"lines"`
}

// exportLine is one line of an export.
type exportLine struct {
	Listed
	Detail json.RawMessage `json:"detail"`
}

// Export writes the entries from since on to w as JSON lines, oldest first; a zero since
// means all. It first records that the log was exported, and writes nothing if it cannot.
func (l *Log) Export(ctx context.Context, w io.Writer, since time.Time) error {
	entry := Entry{Action: actionExport}
	query, args := selectEntries, []any{}
	if !since.IsZero() {
		entry.Target = since.UTC().Format(time.DateOnly)
		query, args = query+` WHERE a.ts >= ?`, append(args, since.UnixMilli())
	}
	if err := l.Record(ctx, entry); err != nil {
		return err
	}
	rows, err := l.db.QueryContext(ctx, query+` ORDER BY a.id`, args...)
	if err != nil {
		return fmt.Errorf("audit: export: %w", err)
	}
	defer rows.Close()
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for rows.Next() {
		e, detail, err := scanEntry(rows)
		if err != nil {
			return err
		}
		if err := enc.Encode(exportLine{Listed: e, Detail: json.RawMessage(detail)}); err != nil {
			return fmt.Errorf("audit: export: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("audit: export: %w", err)
	}
	return nil
}

// CtlExportLog answers CtlExport.
func (l *Log) CtlExportLog(ctx context.Context, params json.RawMessage) (any, error) {
	var p ExportParams
	if len(params) > 0 {
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &ctl.Error{Code: ctl.CodeInvalidRequest, Message: "The export parameters are not valid."}
		}
	}
	var since time.Time
	if p.Since != "" {
		var err error
		if since, err = time.Parse(time.DateOnly, p.Since); err != nil {
			return nil, &ctl.Error{Code: "invalid_argument", Message: "The date must have the form YYYY-MM-DD."}
		}
	}
	var lines strings.Builder
	if err := l.Export(ctx, &lines, since); err != nil {
		return nil, err
	}
	return ExportResult{Lines: lines.String()}, nil
}
