package integration

import (
	"context"

	"github.com/shipafk/shipafk/internal/rpc"
)

var errRecheckUnavailable = &rpc.Error{Code: serverError, DataCode: "unavailable", Message: "Checking connections again is not available yet."}

// check is integration.check. It refuses every call. The router has already checked the
// role.
func (s *Service) check(context.Context, *rpc.Request) (any, error) {
	return nil, errRecheckUnavailable
}

// StartRechecks starts the background status checks and returns at once. It refuses: no
// check is started. A goroutine it starts must end with ctx and be counted in s.login.bg,
// so that Close waits for it.
func (s *Service) StartRechecks(context.Context) error {
	return errRecheckUnavailable
}
