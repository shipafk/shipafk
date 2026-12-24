package hosted

// The subscription words of a report's answer.
const (
	SubscriptionActive  = "active"
	SubscriptionPastDue = "past_due"
)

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
}
