package rpc

import (
	"context"
	"fmt"
	"slices"
)

// ProofChecker verifies the proof of one request over its raw params bytes
// (PROTOCOL 6.3); nil accepts.
type ProofChecker interface {
	CheckProof(ctx context.Context, req *Request) error
}

// errProofRequired is any failure of the proof step (PROTOCOL 6.3 item 5).
var errProofRequired = &Error{Code: codeServerError, DataCode: "proof_required", Message: "This needs a fresh confirmation from your device."}

// SetProofChecker sets the checker of the proof step; none means every
// x-proof always method fails with proof_required.
func (r *Router) SetProofChecker(pc ProofChecker) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.proof = pc
}

// ProofChecker returns the checker SetProofChecker set, nil when none is. A handler of a
// when_protected method checks the proof with it.
func (r *Router) ProofChecker() ProofChecker {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.proof
}

// Register serves name with h behind PROTOCOL 6.2 steps 5 and 6 and then the
// guards in order. It panics for a name outside the generated table, a nil
// handler or a nil guard.
func (r *Router) Register(name string, h Handler, guards ...Guard) {
	info, ok := Lookup(name)
	if !ok || h == nil || slices.ContainsFunc(guards, func(g Guard) bool { return g == nil }) {
		panic(fmt.Sprintf("rpc: cannot register %q: not a schema method, no handler or a nil guard", name))
	}
	r.handle(name, func(ctx context.Context, req *Request) (any, error) {
		if err := r.access(ctx, info, req); err != nil {
			return nil, err
		}
		if info.Proof == ProofAlways {
			if err := r.checkProof(ctx, req); err != nil {
				return nil, err
			}
		}
		for _, g := range guards {
			if g(ctx, req) != nil {
				return nil, errDenied
			}
		}
		return h(ctx, req)
	})
}

// checkProof is step 6: a missing proof, no checker or a rejection is
// proof_required. A when_protected proof is the handler's (step 7).
func (r *Router) checkProof(ctx context.Context, req *Request) error {
	r.mu.RLock()
	pc := r.proof
	r.mu.RUnlock()
	if pc == nil || req.Proof == nil || pc.CheckProof(ctx, req) != nil {
		return errProofRequired
	}
	return nil
}
