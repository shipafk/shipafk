// Package proof issues auth.challenge nonces and checks the proof of x-proof always
// requests (PROTOCOL 6.3).
package proof

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/rpc"
)

// Keys reads the P-256 SPKI proof key of an active device; *member.Service implements it.
type Keys interface {
	ProofPublicKey(ctx context.Context, deviceID string) ([]byte, error)
}

// TTL is how long an issued nonce stays usable; PerDeviceCap bounds the unused nonces
// kept per device (expired ones are dropped first).
const (
	TTL          = 60 * time.Second
	PerDeviceCap = 16
)

const (
	nonceSize = 32
	maxSig    = 72 // DER ECDSA P-256 (PROTOCOL 1, common.json ecdsa_signature)
)

// Config configures a Service. Rand is the nonce source; nil means crypto/rand.
type Config struct {
	Keys   Keys
	Clock  clock.Clock
	Rand   io.Reader
	Logger *slog.Logger
}

type issued struct {
	nonce [nonceSize]byte
	at    time.Time
}

// Service serves auth.challenge and is the router's rpc.ProofChecker. Nonces live in
// memory only (SPEC 5.1 has no table for them): a daemon restart drops them, and the app
// asks for a new one.
type Service struct {
	keys Keys
	clk  clock.Clock
	rnd  io.Reader
	log  *slog.Logger

	mu     sync.Mutex
	issued map[string][]issued // device id -> unused nonces, oldest first
}

// errRefused is every proof failure; the router answers each one with the same
// proof_required, so neither the error nor the answer says which part failed.
var errRefused = errors.New("proof: refused")

// New returns a Service.
func New(cfg Config) *Service {
	s := &Service{keys: cfg.Keys, clk: cfg.Clock, rnd: cfg.Rand, log: cfg.Logger, issued: map[string][]issued{}}
	if s.clk == nil {
		s.clk = clock.Real{}
	}
	if s.rnd == nil {
		s.rnd = rand.Reader
	}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	return s
}

type challengeResult struct {
	Nonce     string `json:"nonce"`
	ExpiresIn int64  `json:"expires_in"`
}

// Challenge is the auth.challenge handler: a fresh nonce bound to the calling device.
func (s *Service) Challenge(_ context.Context, req *rpc.Request) (any, error) {
	device := deviceOf(req.Principal)
	if device == "" {
		return nil, errors.New("proof: auth.challenge from a connection without a device")
	}
	var e issued
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := io.ReadFull(s.rnd, e.nonce[:]); err != nil {
		s.log.Error("auth.challenge: the random source failed", "error_type", fmt.Sprintf("%T", err))
		return nil, errors.New("proof: no random nonce")
	}
	e.at = s.clk.Now()
	s.purgeLocked(e.at)
	list := append(s.issued[device], e)
	if len(list) > PerDeviceCap {
		list = list[len(list)-PerDeviceCap:] // drop the oldest unexpired ones
	}
	s.issued[device] = list
	return challengeResult{Nonce: base64.StdEncoding.EncodeToString(e.nonce[:]), ExpiresIn: int64(TTL / time.Second)}, nil
}

// purgeLocked drops every expired nonce of every device. ponytail: a full sweep per
// challenge, O(devices x PerDeviceCap); index by expiry if device counts ever grow large.
func (s *Service) purgeLocked(now time.Time) {
	for dev, list := range s.issued {
		kept := list[:0]
		for _, e := range list {
			if !expired(e, now) {
				kept = append(kept, e)
			}
		}
		if len(kept) == 0 {
			delete(s.issued, dev)
		} else {
			s.issued[dev] = kept
		}
	}
}

// expired reports a nonce issued more than TTL ago; exactly TTL is still usable.
func expired(e issued, now time.Time) bool { return now.Sub(e.at) > TTL }

// take removes nonce from device's unused nonces and reports whether it was there and
// unexpired. It is the single-use point: of concurrent callers, at most one gets true.
func (s *Service) take(device string, nonce []byte) bool {
	now := s.clk.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.issued[device]
	found := -1
	for i := range list {
		if subtle.ConstantTimeCompare(list[i].nonce[:], nonce) == 1 {
			found = i
		}
	}
	if found < 0 {
		return false
	}
	e := list[found]
	list = append(list[:found], list[found+1:]...)
	if len(list) == 0 {
		delete(s.issued, device)
	} else {
		s.issued[device] = list
	}
	return !expired(e, now)
}

// CheckProof implements rpc.ProofChecker (PROTOCOL 6.2 step 6, 6.3 item 4). The nonce is
// consumed as soon as it is identified, whatever the outcome.
func (s *Service) CheckProof(ctx context.Context, req *rpc.Request) error {
	device := deviceOf(req.Principal)
	if device == "" {
		return s.refuse(req, "", "no device on the connection")
	}
	var p struct {
		Nonce string `json:"nonce"`
		Sig   string `json:"sig"`
	}
	dec := json.NewDecoder(bytes.NewReader(req.Proof))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return s.refuse(req, device, "malformed proof member")
	}
	nonce, err := decodeStrict(p.Nonce)
	if err != nil || len(nonce) != nonceSize {
		return s.refuse(req, device, "malformed nonce")
	}
	if !s.take(device, nonce) {
		return s.refuse(req, device, "nonce not issued to this device, used or expired")
	}
	sig, err := decodeStrict(p.Sig)
	if err != nil || len(sig) == 0 || len(sig) > maxSig {
		return s.refuse(req, device, "malformed signature")
	}
	pub, err := s.publicKey(ctx, device)
	if err != nil {
		return s.refuse(req, device, "no usable proof key for the device")
	}
	digest := sha256.Sum256(SignedBytes(nonce, req.Params, req.Method))
	if !ecdsa.VerifyASN1(pub, digest[:], sig) {
		return s.refuse(req, device, "signature does not verify")
	}
	return nil
}

// publicKey is the active device's proof key as a P-256 public key; a revoked or
// removed device has none.
func (s *Service) publicKey(ctx context.Context, device string) (*ecdsa.PublicKey, error) {
	spki, err := s.keys.ProofPublicKey(ctx, device)
	if err != nil {
		return nil, err
	}
	key, err := x509.ParsePKIXPublicKey(spki)
	if err != nil {
		return nil, err
	}
	pub, ok := key.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, errors.New("proof: not a P-256 key")
	}
	return pub, nil
}

// refuse logs why a proof failed, never its nonce, signature or key bytes.
func (s *Service) refuse(req *rpc.Request, device, reason string) error {
	s.log.Info("proof refused", "method", req.Method, "device_id", device, "reason", reason)
	return errRefused
}

// SignedBytes returns the PROTOCOL 6.3 signed bytes for nonce, the raw params bytes and
// method.
func SignedBytes(nonce, params []byte, method string) []byte {
	h := sha256.Sum256(params)
	b := make([]byte, 0, 8+len(nonce)+len(h)+len(method))
	b = append(b, "proof/1\x00"...)
	b = append(b, nonce...)
	b = append(b, h[:]...)
	return append(b, method...)
}

// decodeStrict is PROTOCOL 1 Base64: canonical padding and no whitespace. Strict alone
// still skips CR and LF.
func decodeStrict(s string) ([]byte, error) {
	if strings.ContainsAny(s, "\r\n") {
		return nil, errors.New("proof: whitespace in Base64")
	}
	return base64.StdEncoding.Strict().DecodeString(s)
}

func deviceOf(p rpc.Principal) string {
	if c, ok := p.(rpc.Caller); ok {
		return c.DeviceID()
	}
	return ""
}
