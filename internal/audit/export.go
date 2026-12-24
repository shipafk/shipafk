package audit

import (
	"context"
	"encoding/json"
	"io"
	"time"

	"github.com/shipafk/shipafk/internal/ctl"
)

// CtlExport is the control command that exports the log. It is served only on the local
// control channel, never over RPC.
const CtlExport = "audit.export"

// ExportParams is what CtlExport takes. Since is the date as typed on the command line,
// empty for the whole log.
type ExportParams struct {
	Since string `json:"since,omitempty"`
}

// ExportResult is what CtlExport answers: the entries as JSON lines.
type ExportResult struct {
	Lines string `json:"lines"`
}

// Export writes the entries from since on to w as JSON lines; a zero since means all.
func (l *Log) Export(context.Context, io.Writer, time.Time) error {
	return errNotBuilt
}

// CtlExportLog answers CtlExport.
func (l *Log) CtlExportLog(context.Context, json.RawMessage) (any, error) {
	return nil, &ctl.Error{Code: errNotBuilt.DataCode, Message: errNotBuilt.Message}
}
