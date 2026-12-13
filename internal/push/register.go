package push

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/shipafk/shipafk/internal/rpc"
)

var errBadRegID = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "The push registration id is not valid."}

// crockford is the ULID alphabet: Crockford base32 without I, L, O and U.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// validRegID reports whether id is "pr_" and a ULID. The schema pattern also admits a first
// character above 7, which no ULID has.
func validRegID(id string) bool {
	ulid, ok := strings.CutPrefix(id, "pr_")
	if !ok || len(ulid) != 26 || ulid[0] > '7' {
		return false
	}
	for i := range len(ulid) {
		if strings.IndexByte(crockford, ulid[i]) < 0 {
			return false
		}
	}
	return true
}

// DevicePushRegister is device.push.register: it stores the id on the calling device,
// replacing an earlier one. Only the format is checked. The id is the gateway's handle for
// this device and never proof of anything: nothing is looked up or compared with another
// device's, and the full id is never logged.
func (s *Service) DevicePushRegister(ctx context.Context, req *rpc.Request) (any, error) {
	id, err := device(req)
	if err != nil {
		return nil, err
	}
	var p struct {
		PushRegID string `json:"push_reg_id"`
	}
	if json.Unmarshal(req.Params, &p) != nil || !validRegID(p.PushRegID) {
		return nil, errBadRegID
	}
	if _, err := s.update(ctx, `UPDATE devices SET push_reg_id = ? WHERE id = ? AND revoked_at IS NULL`, p.PushRegID, id); err != nil {
		return nil, err
	}
	s.log.Info("push registration stored", "device", id)
	return struct{}{}, nil
}
