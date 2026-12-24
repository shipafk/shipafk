package integration

import (
	"context"

	"github.com/shipafk/shipafk/internal/rpc"
)

var errSubmitUnavailable = &rpc.Error{Code: serverError, DataCode: "unavailable", Message: "Signing in with a secret is not available yet."}

// connectSubmit is integration.connect.submit. It refuses every call. The router has
// already checked the role and the proof.
func (s *Service) connectSubmit(context.Context, *rpc.Request) (any, error) {
	return nil, errSubmitUnavailable
}
