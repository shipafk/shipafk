package direct

import "errors"

// ErrNotImplemented is never returned by the package; the tests assert that no error is it.
var ErrNotImplemented = errors.New("direct: not implemented")
