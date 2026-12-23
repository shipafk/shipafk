package daemon_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/invite"
	"github.com/shipafk/shipafk/internal/testkit"
)

// S22 (F-07 AC2, daemon wiring): exactly one module is registered at daemon.OrderProof
// (wire_proof.go); started after the member module it registers auth.challenge on the
// router and sets the router's proof checker, reading device proof keys through the
// member service. No real x-proof always method has a handler in M3, so the test adds a
// counting stub for integration.connect.submit from a probe module.

func proofModule(t *testing.T) daemon.Module {
	t.Helper()
	var found []daemon.Module
	for _, m := range daemon.Registered() {
		if m.Order == daemon.OrderProof {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d modules registered at OrderProof, want exactly 1 (the proof module of wire_proof.go)", len(found))
	}
	return found[0]
}

func TestF07_A2_daemonWiresChallengeAndProofChecker(t *testing.T) {
	const submit = "integration.connect.submit"
	useMasterKey(t, newMasterKey(t))
	l := coreLayout(t.TempDir())
	cr := &coreRun{t: t, l: l, served: make(chan error, 64)}
	stop := startDaemon(t, coreOpts(l), []daemon.Module{coreModule(t), auditModule(t), memberModule(t), proofModule(t), cr.listener()})
	var once sync.Once
	var stopErr error
	cr.stop = func() error {
		once.Do(func() { stopErr = stop() })
		return stopErr
	}
	t.Cleanup(func() { _ = cr.stop() })
	r := &pairRig{coreRun: cr, invites: invite.New(invite.Config{DB: cr.db, Clock: clock.Real{}}), ids: id.NewGenerator(time.Now), secrets: testkit.NewSecrets()}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	a := r.dialPairing(t, r.newInvite(t, invite.Request{Kind: invite.KindOwner}), coreDeviceKey(t), "1.0.0")
	a.proof = r.secrets.Add(t, "proof spki", base64.StdEncoding.EncodeToString(spki))
	a.mustComplete(t, nil)

	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	raw, err := a.c.Call(ctx, "auth.challenge", json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("auth.challenge through the daemon: %v (code %q)", err, callCode(err))
	}
	var res struct {
		Nonce     string `json:"nonce"`
		ExpiresIn int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	nonce, err := base64.StdEncoding.Strict().DecodeString(res.Nonce)
	if err != nil || len(nonce) != 32 || res.ExpiresIn != 60 {
		t.Fatalf("auth.challenge: nonce of %d bytes (err %v), expires_in %d; want 32 bytes and 60", len(nonce), err, res.ExpiresIn)
	}
	r.secrets.Add(t, "nonce", res.Nonce)

	params := `{"id":"github","method":"token","values":{"token":"abc"},"scope":"server"}`
	if _, err := a.c.Call(ctx, submit, json.RawMessage(params), nil); callCode(err) != "proof_required" || cr.submitCalls.Load() != 0 {
		t.Fatalf("x-proof always method without a proof: code %q, handler ran %d times; want proof_required and 0", callCode(err), cr.submitCalls.Load())
	}

	h := sha256.Sum256([]byte(params))
	signed := append(append(append([]byte("proof/1\x00"), nonce...), h[:]...), submit...)
	digest := sha256.Sum256(signed)
	sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	sigB64 := r.secrets.Add(t, "signature", base64.StdEncoding.EncodeToString(sig))
	proof := json.RawMessage(fmt.Sprintf(`{"nonce":%q,"sig":%q}`, res.Nonce, sigB64))
	if _, err := a.c.Call(ctx, submit, json.RawMessage(params), proof); err != nil || cr.submitCalls.Load() != 1 {
		t.Fatalf("valid proof through the daemon: %v (code %q), handler ran %d times; want it to run once", err, callCode(err), cr.submitCalls.Load())
	}
	if _, err := a.c.Call(ctx, submit, json.RawMessage(params), proof); callCode(err) != "proof_required" || cr.submitCalls.Load() != 1 {
		t.Fatalf("replayed proof through the daemon: code %q, handler ran %d times; want proof_required and still 1", callCode(err), cr.submitCalls.Load())
	}

	if err := cr.stop(); err != nil {
		t.Fatalf("daemon stop: %v", err)
	}
	logData, err := os.ReadFile(l.Log)
	if err != nil {
		t.Fatalf("daemon log: %v", err)
	}
	r.secrets.AssertAbsent(t, "daemon log", logData)
}
