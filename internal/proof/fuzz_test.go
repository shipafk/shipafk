package proof_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/testkit"
)

// FuzzProof gives CheckProof any params, proof member and method after the device was
// issued the vector nonce. Only the vector's own proof over its own params and method is
// accepted, and only once.
func FuzzProof(f *testing.F) {
	var file struct {
		Vectors []proofVector `json:"vectors"`
	}
	if err := json.Unmarshal(testkit.Vector(f, "proof.json"), &file); err != nil || len(file.Vectors) != 1 {
		f.Fatalf("proof.json: %d vectors (%v), want 1", len(file.Vectors), err)
	}
	v := file.Vectors[0]
	dec := func(s string) []byte {
		b, err := hex.DecodeString(s)
		if err != nil {
			f.Fatalf("hex: %v", err)
		}
		return b
	}
	nonce, params := dec(v.Nonce), dec(v.ParamsHex)
	spki, sig := dec(v.ProofPublic), dec(v.Sig)
	good := proofJSON(b64(nonce), b64(sig))

	flip := func(b []byte, i int) []byte {
		c := slices.Clone(b)
		c[i] ^= 1
		return c
	}
	f.Add(params, good, v.Method)
	f.Add(flip(params, len(params)/2), good, v.Method)
	f.Add(append(slices.Clone(params), ' '), good, v.Method)
	f.Add(params, good, v.Method+"x")
	f.Add(params, proofJSON(b64(flip(nonce, 0)), b64(sig)), v.Method)
	f.Add(params, proofJSON(b64(nonce), b64(flip(sig, len(sig)-1))), v.Method)
	f.Add(params, proofJSON(b64(nonce), b64(sig[:len(sig)-1])), v.Method)
	f.Add(params, proofJSON(b64(nonce), b64(append(slices.Clone(sig), 0))), v.Method)
	f.Add(params, proofJSON(b64(nonce), ""), v.Method)
	f.Add(params, []byte(`{}`), v.Method)
	f.Add(params, []byte(`null`), v.Method)
	f.Add([]byte{}, []byte{}, "")

	f.Fuzz(func(t *testing.T, gotParams, member []byte, method string) {
		defer time.AfterFunc(30*time.Second, func() { panic("fuzz: CheckProof did not return") }).Stop()

		r := newRig(t, bytes.NewReader(nonce))
		d := r.newDevice(rpc.RoleMember)
		r.keys.set(d.c.device, spki)
		r.challenge(d)

		// The same reading of the member as the checker: one JSON object, no unknown names.
		var p struct {
			Nonce string `json:"nonce"`
			Sig   string `json:"sig"`
		}
		jd := json.NewDecoder(bytes.NewReader(member))
		jd.DisallowUnknownFields()
		unchanged := jd.Decode(&p) == nil && p.Nonce == b64(nonce) && p.Sig == b64(sig) &&
			bytes.Equal(gotParams, params) && method == v.Method

		req := &rpc.Request{Method: method, Params: gotParams, Proof: member, Principal: d.c}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		err := r.svc.CheckProof(context.Background(), req)
		runtime.ReadMemStats(&after)
		n := len(gotParams) + len(member) + len(method)
		if got, limit := after.TotalAlloc-before.TotalAlloc, uint64(16<<20)+256*uint64(n); got > limit {
			t.Errorf("an input of %d bytes allocated %d bytes, limit %d", n, got, limit)
		}

		if (err == nil) != unchanged {
			t.Fatalf("accepted=%v, but the proof, params and method are unchanged=%v", err == nil, unchanged)
		}
		if r.svc.CheckProof(context.Background(), req) == nil {
			t.Fatal("the same proof was accepted twice")
		}
	})
}
