package member

import "context"

// PushRegistrar deletes a device's registration at the push gateway. Revoking a device
// that has a push_reg_id calls Delete once with it. The member module looks it up in the
// daemon service registry at call time; the push module (S41) provides the real one.
type PushRegistrar interface {
	Delete(ctx context.Context, pushRegID string) error
}
