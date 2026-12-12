// Package depspin links every allowed third-party module of SPEC 3.3 that the core uses
// before M5, so go.mod and go.sum keep the pinned versions while the feature slices
// that import them are still to come. It exports nothing. Slice S66a removes it and
// runs go mod tidy once every module is imported for real.
package depspin

import (
	_ "github.com/coder/websocket"
	_ "github.com/creack/pty"
	_ "github.com/flynn/noise"
	_ "golang.org/x/crypto/acme/autocert"
	_ "golang.org/x/crypto/chacha20poly1305"
	_ "modernc.org/sqlite"
	_ "rsc.io/qr"
)
