package proof_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/shipafk/shipafk/internal/proof"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/testkit"
)

type proofVector struct {
	Name        string `json:"name"`
	Method      string `json:"method"`
	ParamsHex   string `json:"params_hex"`
	Nonce       string `json:"nonce"`
	ProofPublic string `json:"proof_public"`
	Signed      string `json:"signed"`
	Sig         string `json:"sig"`
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The production code reproduces the committed signed bytes and its verifier accepts the
// committed signature end to end: auth.challenge issues the vector nonce (Config.Rand),
// the device's proof key is the vector key, and env.reveal carries the vector params and
// signature.
func TestF07_A2_proofVectorSignedBytesAndSignatureVerify(t *testing.T) {
	var file struct {
		Vectors []proofVector `json:"vectors"`
	}
	if err := json.Unmarshal(testkit.Vector(t, "proof.json"), &file); err != nil || len(file.Vectors) != 1 {
		t.Fatalf("proof.json: %d vectors (%v), want 1", len(file.Vectors), err)
	}
	v := file.Vectors[0]
	nonce, params, signed := unhex(t, v.Nonce), unhex(t, v.ParamsHex), unhex(t, v.Signed)
	spki, sig := unhex(t, v.ProofPublic), unhex(t, v.Sig)

	if !bytes.Equal(signedBytes(nonce, string(params), v.Method), signed) {
		t.Fatal("test setup: the test's own signed bytes differ from the vector")
	}
	if got := proof.SignedBytes(nonce, params, v.Method); !bytes.Equal(got, signed) {
		t.Fatalf("%s: SignedBytes differs from the vector (%d bytes, want %d)", v.Name, len(got), len(signed))
	}

	r := newRig(t, bytes.NewReader(nonce))
	d := r.newDevice(rpc.RoleMember)
	r.keys.set(d.c.device, spki)
	if got := r.challenge(d); !bytes.Equal(got, nonce) {
		t.Fatal("auth.challenge did not issue the nonce read from Config.Rand")
	}
	p := r.proofSig(nonce, sig)
	r.mustRun(d, v.Method, string(params), p, v.Name+": vector params and signature")
	r.mustRefuse(d.c, v.Method, string(params), p, v.Name+": vector proof replayed")
}
