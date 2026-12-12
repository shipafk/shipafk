// Package noise is the Noise_IK handshake of PROTOCOL.md section 3: the
// initiator (app side, reused by the Go client) and the responder (server
// side) with the handshake.init, handshake.accept and handshake.reject
// payloads and protocol version negotiation, then the transport messages of
// section 3.8 (Session.Seal and Session.Open). It is sans-IO: callers move the
// messages and apply StepTimeout while they wait for a handshake message.
package noise

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	flynn "github.com/flynn/noise"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/jsonschema"
	"github.com/shipafk/shipafk/protocol"
)

// ProtocolVersion is the current protocol version (PROTOCOL 3.6).
const ProtocolVersion = 1

// StepTimeout is how long a side waits for the next handshake message (PROTOCOL 3.3).
const StepTimeout = 45 * time.Second

const maxSafeInt = 1<<53 - 1 // PROTOCOL 1: integers in JSON

var (
	suite      = flynn.NewCipherSuite(flynn.DH25519, flynn.CipherChaChaPoly, flynn.HashSHA256)
	serverIDRe = regexp.MustCompile(`^srv_[a-z2-7]{26}$`)
	schemas    = func() *jsonschema.Set {
		sub, err := fs.Sub(protocol.Schemas, "schema")
		if err != nil {
			panic(err)
		}
		s, err := jsonschema.Load(sub)
		if err != nil {
			panic(err)
		}
		return s
	}()
)

// RejectCode is a handshake.reject code (PROTOCOL 3.5).
type RejectCode string

// The five reject codes.
const (
	CodeDeviceUnknown       RejectCode = "device_unknown"
	CodeDeviceRevoked       RejectCode = "device_revoked"
	CodePairTokenInvalid    RejectCode = "pair_token_invalid"
	CodePairTokenExpired    RejectCode = "pair_token_expired"
	CodeProtocolUnsupported RejectCode = "protocol_unsupported"
)

// Reject is a handshake.reject: Min and Max are set only with CodeProtocolUnsupported.
type Reject struct {
	Code     RejectCode
	Min, Max int
}

func (r *Reject) Error() string {
	if r.Code == CodeProtocolUnsupported {
		return fmt.Sprintf("noise: handshake rejected: %s (server supports %d to %d)", r.Code, r.Min, r.Max)
	}
	return "noise: handshake rejected: " + string(r.Code)
}

// Keypair is an X25519 key pair (32 raw bytes each).
type Keypair struct {
	Private, Public []byte
}

// App is the handshake.init app member.
type App struct {
	Platform string `json:"platform"`
	Version  string `json:"version"`
	Protocol int    `json:"protocol"`
}

// Device is what DeviceLookup knows about a device Noise key.
type Device struct {
	ID      string
	Revoked bool
}

// DeviceLookup finds the device row holding a Noise static public key.
type DeviceLookup interface {
	LookupNoiseKey(ctx context.Context, noisePublic []byte) (dev Device, found bool, err error)
}

// PairTokens checks and burns a pairing token (PROTOCOL 3.7). An empty code
// accepts; otherwise the code is CodePairTokenInvalid or CodePairTokenExpired.
type PairTokens interface {
	Redeem(ctx context.Context, token string) (RejectCode, error)
}

// Session is the result of an accepted handshake.
type Session struct {
	DeviceID      string // empty on a pairing connection
	PairInviteID  string // pairing connection: the invite id of the token just redeemed (not secret)
	App           App    // what the peer announced in handshake.init (responder side)
	Protocol      int    // negotiated version
	ServerTime    int64  // ms; the accept's server_time
	RemoteStatic  []byte
	HandshakeHash []byte
	send, recv    *flynn.CipherState

	sendMu, recvMu sync.Mutex  // one Seal and one Open at a time
	closed         atomic.Bool // set by the first transport failure
}

func checkKeys(k Keypair, serverID string) error {
	if len(k.Private) != 32 || len(k.Public) != 32 {
		return errors.New("noise: static key pair must be 32-byte X25519 keys")
	}
	if !serverIDRe.MatchString(serverID) {
		return errors.New("noise: server id is not a server_id (PROTOCOL 2.2)")
	}
	return nil
}

func newState(initiator bool, static Keypair, peer []byte, serverID string, random io.Reader) (*flynn.HandshakeState, error) {
	if random == nil {
		random = rand.Reader
	}
	return flynn.NewHandshakeState(flynn.Config{
		CipherSuite:   suite,
		Pattern:       flynn.HandshakeIK,
		Initiator:     initiator,
		Prologue:      []byte(brand.ProloguePrefix + serverID),
		StaticKeypair: flynn.DHKey{Private: static.Private, Public: static.Public},
		PeerStatic:    peer,
		// flynn/noise takes the ephemeral key of the "e" token from Random.
		Random: random,
	})
}

// InitiatorConfig configures the app side. Exactly one of DeviceID and PairToken is set.
type InitiatorConfig struct {
	Static       Keypair
	ServerStatic []byte
	ServerID     string
	DeviceID     string
	PairToken    string
	App          App
	random       io.Reader // test-only ephemeral source; nil means crypto/rand
}

// Initiator runs one handshake as the initiator.
type Initiator struct {
	hs       *flynn.HandshakeState
	payload  []byte
	deviceID string
	protocol int
}

type initPayload struct {
	V         int     `json:"v"`
	DeviceID  *string `json:"device_id"`
	PairToken *string `json:"pair_token"`
	App       App     `json:"app"`
}

// NewInitiator returns an initiator for one handshake. The handshake.init it
// will send must pass the schema.
func NewInitiator(cfg InitiatorConfig) (*Initiator, error) {
	if (cfg.DeviceID == "") == (cfg.PairToken == "") {
		return nil, errors.New("noise: set exactly one of DeviceID and PairToken")
	}
	if err := checkKeys(cfg.Static, cfg.ServerID); err != nil {
		return nil, err
	}
	if len(cfg.ServerStatic) != 32 {
		return nil, errors.New("noise: server static key must be a 32-byte X25519 key")
	}
	p := initPayload{V: 1, App: cfg.App}
	if cfg.DeviceID != "" {
		p.DeviceID = &cfg.DeviceID
	} else {
		p.PairToken = &cfg.PairToken
	}
	payload, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	if err := schemas.Validate("handshake.init.payload", payload); err != nil {
		return nil, fmt.Errorf("noise: handshake.init fails the schema: %w", err)
	}
	hs, err := newState(true, cfg.Static, cfg.ServerStatic, cfg.ServerID, cfg.random)
	if err != nil {
		return nil, err
	}
	return &Initiator{hs: hs, payload: payload, deviceID: cfg.DeviceID, protocol: cfg.App.Protocol}, nil
}

// WriteMessage1 returns Noise message 1 carrying handshake.init.
func (i *Initiator) WriteMessage1() ([]byte, error) {
	m, _, _, err := i.hs.WriteMessage(nil, i.payload)
	return m, err
}

// ReadMessage2 reads Noise message 2: a Session on accept, a *Reject on reject.
// Unknown members and unknown reject codes are tolerated (PROTOCOL 3.5); an
// accept that names another device or a version outside [max(1, A-1), A]
// fails the handshake.
func (i *Initiator) ReadMessage2(msg []byte) (*Session, error) {
	if len(msg) > flynn.MaxMsgLen {
		return nil, errors.New("noise: message 2 is over 65,535 bytes")
	}
	payload, cs1, cs2, err := i.hs.ReadMessage(nil, msg)
	if err != nil {
		return nil, fmt.Errorf("noise: message 2 does not decrypt: %w", err)
	}
	var r struct {
		V          int64      `json:"v"`
		OK         *bool      `json:"ok"`
		DeviceID   *string    `json:"device_id"`
		ServerTime int64      `json:"server_time"`
		Protocol   int        `json:"protocol"`
		Code       RejectCode `json:"code"`
		Min        int        `json:"min"`
		Max        int        `json:"max"`
	}
	if err := json.Unmarshal(payload, &r); err != nil || r.OK == nil {
		return nil, errors.New("noise: message 2 payload is not a handshake reply")
	}
	if r.V != 1 {
		return nil, fmt.Errorf("noise: message 2 payload version %d is not 1", r.V)
	}
	if !*r.OK {
		if r.Code == "" {
			return nil, errors.New("noise: handshake.reject without a code")
		}
		return nil, &Reject{Code: r.Code, Min: r.Min, Max: r.Max}
	}
	if (r.DeviceID == nil) != (i.deviceID == "") || (r.DeviceID != nil && *r.DeviceID != i.deviceID) {
		return nil, errors.New("noise: handshake.accept names another device")
	}
	if r.Protocol > i.protocol || r.Protocol < max(1, i.protocol-1) {
		return nil, fmt.Errorf("noise: handshake.accept protocol %d is outside what the app supports", r.Protocol)
	}
	return &Session{
		DeviceID:      i.deviceID,
		Protocol:      r.Protocol,
		ServerTime:    r.ServerTime,
		RemoteStatic:  i.hs.PeerStatic(),
		HandshakeHash: i.hs.ChannelBinding(),
		send:          cs1,
		recv:          cs2,
	}, nil
}

// ResponderConfig configures the server side.
type ResponderConfig struct {
	Static        Keypair
	ServerID      string
	Devices       DeviceLookup
	Tokens        PairTokens
	Clock         clock.Clock
	serverVersion int       // test-only; 0 means ProtocolVersion
	random        io.Reader // test-only ephemeral source; nil means crypto/rand
}

// Responder answers handshakes.
type Responder struct {
	cfg     ResponderConfig
	version int
}

// NewResponder returns a responder.
func NewResponder(cfg ResponderConfig) (*Responder, error) {
	if err := checkKeys(cfg.Static, cfg.ServerID); err != nil {
		return nil, err
	}
	if cfg.Devices == nil || cfg.Tokens == nil || cfg.Clock == nil {
		return nil, errors.New("noise: responder needs Devices, Tokens and Clock")
	}
	v := cfg.serverVersion
	if v == 0 {
		v = ProtocolVersion
	}
	return &Responder{cfg: cfg, version: v}, nil
}

type acceptPayload struct {
	V          int     `json:"v"`
	OK         bool    `json:"ok"`
	DeviceID   *string `json:"device_id"`
	ServerTime int64   `json:"server_time"`
	Protocol   int     `json:"protocol"`
}

type rejectPayload struct {
	V    int        `json:"v"`
	OK   bool       `json:"ok"`
	Code RejectCode `json:"code"`
	Min  int        `json:"min,omitempty"`
	Max  int        `json:"max,omitempty"`
}

// Respond reads Noise message 1 and applies the server order of PROTOCOL 3.3,
// first failure wins. Accept: msg2 and a Session. Reject: msg2 and a *Reject
// error, then the caller closes. Close without message 2: nil msg2 and an error.
func (r *Responder) Respond(ctx context.Context, msg1 []byte) (msg2 []byte, s *Session, err error) {
	if len(msg1) > flynn.MaxMsgLen {
		return nil, nil, errors.New("noise: message 1 is over 65,535 bytes")
	}
	hs, err := newState(false, r.cfg.Static, nil, r.cfg.ServerID, r.cfg.random)
	if err != nil {
		return nil, nil, err
	}
	// Step 1.
	payload, _, _, err := hs.ReadMessage(nil, msg1)
	if err != nil {
		return nil, nil, fmt.Errorf("noise: message 1 does not decrypt: %w", err)
	}
	var members map[string]json.RawMessage
	if json.Unmarshal(payload, &members) != nil || members == nil {
		return nil, nil, errors.New("noise: handshake.init payload is not a JSON object")
	}
	server := r.version
	unsupported := &Reject{Code: CodeProtocolUnsupported, Min: max(1, server-1), Max: server}
	// Step 2: only an integer (PROTOCOL 1) other than 1; any other v fails step 3.
	if v, err := strconv.ParseInt(string(members["v"]), 10, 64); err == nil && v != 1 && v >= -maxSafeInt && v <= maxSafeInt {
		return r.reject(hs, unsupported)
	}
	// Step 3.
	if err := schemas.Validate("handshake.init.payload", payload); err != nil {
		return nil, nil, fmt.Errorf("noise: handshake.init fails the schema: %w", err)
	}
	var in struct {
		DeviceID  *string `json:"device_id"`
		PairToken *string `json:"pair_token"`
		App       struct {
			Platform string `json:"platform"`
			Version  string `json:"version"`
			Protocol int64  `json:"protocol"`
		} `json:"app"`
	}
	if err := json.Unmarshal(payload, &in); err != nil {
		return nil, nil, fmt.Errorf("noise: handshake.init: %w", err)
	}
	// Step 4.
	app := in.App.Protocol
	if app-int64(server) > 1 || int64(server)-app > 1 {
		return r.reject(hs, unsupported)
	}
	agreed := int(min(app, int64(server)))
	peer := App{Platform: in.App.Platform, Version: in.App.Version, Protocol: int(in.App.Protocol)}
	// Step 5 (PROTOCOL 3.7): a pairing connection ends here.
	if in.PairToken != nil {
		code, err := r.cfg.Tokens.Redeem(ctx, *in.PairToken)
		switch {
		case err != nil:
			return nil, nil, fmt.Errorf("noise: pairing token check: %w", err)
		case code == CodePairTokenInvalid || code == CodePairTokenExpired:
			return r.reject(hs, &Reject{Code: code})
		case code != "":
			return nil, nil, fmt.Errorf("noise: PairTokens returned %q, not a pairing code", code)
		}
		invite, _, _ := strings.Cut(*in.PairToken, ".") // Redeem checked the form: <invite_id>.<secret>
		return r.accept(hs, "", agreed, sessionMeta{inviteID: invite, app: peer})
	}
	// Steps 6 and 7.
	dev, found, err := r.cfg.Devices.LookupNoiseKey(ctx, hs.PeerStatic())
	switch {
	case err != nil:
		return nil, nil, fmt.Errorf("noise: device lookup: %w", err)
	case !found || dev.ID != *in.DeviceID:
		return r.reject(hs, &Reject{Code: CodeDeviceUnknown})
	case dev.Revoked:
		return r.reject(hs, &Reject{Code: CodeDeviceRevoked})
	}
	// Step 8.
	return r.accept(hs, dev.ID, agreed, sessionMeta{app: peer})
}

// reject writes message 2 with handshake.reject and drops the cipher states, so
// nothing can be sent or received on the connection.
func (r *Responder) reject(hs *flynn.HandshakeState, rej *Reject) ([]byte, *Session, error) {
	p, err := json.Marshal(rejectPayload{V: 1, Code: rej.Code, Min: rej.Min, Max: rej.Max})
	if err != nil {
		return nil, nil, err
	}
	m, _, _, err := hs.WriteMessage(nil, p)
	if err != nil {
		return nil, nil, err
	}
	return m, nil, rej
}

// sessionMeta is what the responder remembers about an accepted handshake beyond the keys.
type sessionMeta struct {
	inviteID string
	app      App
}

func (r *Responder) accept(hs *flynn.HandshakeState, deviceID string, agreed int, meta sessionMeta) ([]byte, *Session, error) {
	a := acceptPayload{V: 1, OK: true, ServerTime: r.cfg.Clock.Now().UnixMilli(), Protocol: agreed}
	if deviceID != "" {
		a.DeviceID = &deviceID
	}
	p, err := json.Marshal(a)
	if err != nil {
		return nil, nil, err
	}
	m, cs1, cs2, err := hs.WriteMessage(nil, p)
	if err != nil {
		return nil, nil, err
	}
	return m, &Session{
		DeviceID:      deviceID,
		PairInviteID:  meta.inviteID,
		App:           meta.app,
		Protocol:      agreed,
		ServerTime:    a.ServerTime,
		RemoteStatic:  hs.PeerStatic(),
		HandshakeHash: hs.ChannelBinding(),
		send:          cs2,
		recv:          cs1,
	}, nil
}
