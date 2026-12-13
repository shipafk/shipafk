package proof_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/shipafk/shipafk/internal/rpc"
)

// Go's Strict Base64 decoder still skips CR and LF; PROTOCOL 1 rejects whitespace.
func TestF07_A2_nonceWithNewlineRefused(t *testing.T) {
	r := newRig(t, nil)
	d := r.newDevice(rpc.RoleMember)
	info, _ := rpc.Lookup(submit)
	n := r.challenge(d)
	sig := r.secrets.Add(t, "signature", b64(signWith(t, d.key, n, submitParams, submit)))
	enc := b64(n)
	bad := proofJSON(enc[:20]+"\n"+enc[20:], sig)
	req := &rpc.Request{ID: 1, Method: submit, Info: info, Params: json.RawMessage(submitParams), Proof: bad, Principal: d.c}
	if err := r.svc.CheckProof(context.Background(), req); err == nil {
		t.Fatal("CheckProof accepted a nonce with a newline inside its Base64")
	}
	req.Proof = proofJSON(enc, sig)
	if err := r.svc.CheckProof(context.Background(), req); err != nil {
		t.Fatalf("control: the canonical nonce was refused: %v", err)
	}
}
