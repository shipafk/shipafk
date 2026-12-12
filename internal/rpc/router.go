package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/shipafk/shipafk/internal/jsonschema"
)

// Principal is the caller of one connection. The router reads it on every
// request, so a role change or a revocation applies to the next request.
type Principal interface {
	Pairing() bool // a pairing connection (no paired device yet)
	Role() Role    // the device's current role; zero when none
	Revoked() bool // the device has been revoked
}

// Request is one request that passed PROTOCOL 6.2 steps 1 to 4. Params and
// Proof are the raw bytes exactly as received (Proof nil when absent).
type Request struct {
	ID        int64
	Method    string
	Info      MethodInfo
	Params    json.RawMessage
	Proof     json.RawMessage
	Principal Principal
}

// Handler serves one method. The result must encode as a JSON object; an
// *Error with code -32000 is sent as it is, any other error as internal.
type Handler func(ctx context.Context, req *Request) (any, error)

// Router answers channel-0 JSON-RPC messages. It is safe for concurrent use.
type Router struct {
	log *slog.Logger
	set *jsonschema.Set

	mu        sync.RWMutex
	handlers  map[string]Handler
	resolvers map[string]Resolver // step 5, by ScopeKey (scope.go)
	proof     ProofChecker        // step 6; nil fails closed (register.go)
}

// NewRouter returns a Router that logs through log. It panics if the embedded
// protocol schemas do not load, which the schema tests rule out.
func NewRouter(log *slog.Logger) *Router {
	set, err := schemas()
	if err != nil {
		panic("rpc: the embedded protocol schemas do not load: " + err.Error())
	}
	return &Router{log: log, set: set, handlers: map[string]Handler{}}
}

// handle registers h for method, with no step 5 or 6. It is unexported on purpose:
// Register is the only way for another package to add a handler, so none can skip the
// scope access or proof steps. It panics for a method that is not in the schema or a nil
// handler: an unlisted name can never be served.
func (r *Router) handle(method string, h Handler) {
	if _, ok := Lookup(method); !ok || h == nil {
		panic(fmt.Sprintf("rpc: cannot handle %q: not a schema method or no handler", method))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.handlers[method] = h
}

// Serve answers one message from the app; nil means no answer. It applies
// PROTOCOL.md section 6.2 steps 1 to 4 in order, first failure wins, then
// runs the handler; a listed method without a handler answers unavailable.
func (r *Router) Serve(ctx context.Context, p Principal, msg []byte) []byte {
	env, out := classify(r.set, msg)
	if env == nil {
		return out
	}
	id := &env.id
	if err := Authorize(env.method, p.Pairing(), p.Role()); err != nil {
		e := errInternal // Authorize only returns *Error; anything else fails closed
		errors.As(err, &e)
		return errorAnswer(id, e)
	}
	if p.Revoked() {
		return errorAnswer(id, errRevoked)
	}
	if r.set.Validate(env.method+".params", env.params) != nil {
		return errorAnswer(id, errBadParams)
	}
	r.mu.RLock()
	h := r.handlers[env.method]
	r.mu.RUnlock()
	if h == nil {
		return errorAnswer(id, errUnhandled)
	}
	info, _ := Lookup(env.method)
	res, err := h(ctx, &Request{ID: env.id, Method: env.method, Info: info, Params: env.params, Proof: env.proof, Principal: p})
	if err != nil {
		return r.handlerError(id, env.method, err)
	}
	result, err := json.Marshal(res)
	if err != nil || len(result) == 0 || result[0] != '{' {
		r.log.Error("rpc result is not a JSON object", "method", env.method, "id", env.id)
		return errorAnswer(id, errInternal)
	}
	if out = resultAnswer(env.id, result); len(out) > maxMessage {
		r.log.Error("rpc result exceeds one frame", "method", env.method, "id", env.id, "bytes", len(out))
		return errorAnswer(id, errInternal)
	}
	return out
}

// handlerError maps a handler error to its answer: an *Error with code
// -32000 whose answer is a valid rpc.response is sent as it is; anything else
// is internal and logged by type only, since its text may hold a secret.
func (r *Router) handlerError(id *int64, method string, err error) []byte {
	var e *Error
	if errors.As(err, &e) && e.Code == codeServerError {
		if out := errorAnswer(id, e); r.set.Validate("rpc.response.payload", out) == nil {
			return out
		}
	}
	r.log.Error("rpc handler failed", "method", method, "id", *id, "error_type", fmt.Sprintf("%T", err))
	return errorAnswer(id, errInternal)
}
