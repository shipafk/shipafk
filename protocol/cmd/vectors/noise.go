package main

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"errors"
	"fmt"

	"github.com/flynn/noise"
	"github.com/shipafk/shipafk/internal/brand"
)

const protocolName = "Noise_IK_25519_ChaChaPoly_SHA256" // section 3.1

var cipherSuite = noise.NewCipherSuite(noise.DH25519, noise.CipherChaChaPoly, noise.HashSHA256)

type hsMessage struct {
	Payload    string `json:"payload"`
	Ciphertext string `json:"ciphertext"`
}

// hsVector is one handshake.json case (section 8).
type hsVector struct {
	Name             string      `json:"name"`
	ProtocolName     string      `json:"protocol_name"`
	ServerSignPublic string      `json:"server_sign_public"`
	ServerID         string      `json:"server_id"`
	InitPrologue     string      `json:"init_prologue"`
	InitStatic       string      `json:"init_static"`
	InitEphemeral    string      `json:"init_ephemeral"`
	InitRemoteStatic string      `json:"init_remote_static"`
	RespPrologue     string      `json:"resp_prologue"`
	RespStatic       string      `json:"resp_static"`
	RespEphemeral    string      `json:"resp_ephemeral"`
	Messages         []hsMessage `json:"messages"`
	HandshakeHash    string      `json:"handshake_hash"`
}

type txMessage struct {
	Sender     string `json:"sender"`
	Nonce      uint64 `json:"nonce"`
	Plaintext  string `json:"plaintext"`
	Ciphertext string `json:"ciphertext"`
}

// txVector is one transport.json case (section 8).
type txVector struct {
	Name      string      `json:"name"`
	Handshake string      `json:"handshake"`
	Messages  []txMessage `json:"messages"`
}

const (
	deviceInit   = `{"v":1,"device_id":"` + idDevice + `","pair_token":null,"app":` + appObject + `}`
	deviceAccept = `{"v":1,"ok":true,"device_id":"` + idDevice + `","server_time":1765000000000,"protocol":1}`
)

// The section 8 handshake cases, in file order.
var handshakeCases = []struct{ name, p1, p2 string }{
	{"accept", deviceInit, deviceAccept},
	{"reject_revoked", deviceInit, `{"v":1,"ok":false,"code":"device_revoked"}`},
	{"reject_unknown", deviceInit, `{"v":1,"ok":false,"code":"device_unknown"}`},
	{"pairing",
		`{"v":1,"device_id":null,"pair_token":"` + idInvite + "." + base32Lower(label("pairing", "pair_secret")[:16]) +
			`","app":` + appObject + `}`,
		`{"v":1,"ok":true,"device_id":null,"server_time":1765000000000,"protocol":1}`},
}

// The section 8 transport case `accept`, in order.
var transportFrames = []struct {
	sender string
	frame  Frame
}{
	{"init", Frame{typeOpen, 1, []byte(`{"kind":"terminal","ref":"` + idTerminal + `"}`)}},
	{"init", Frame{typeData, 0, []byte(`{"jsonrpc":"2.0","id":1,"method":"terminal.resize","params":{"terminal_id":"` + idTerminal + `","cols":80,"rows":24}}`)}},
	{"resp", Frame{typeData, 1, []byte{0x24, 0x20}}},
	{"resp", Frame{typeData, 0, []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`)}},
	{"init", Frame{typeData, 1, []byte{0x6c, 0x73, 0x0d}}},
	{"resp", Frame{typeWindow, 1, []byte{0, 0, 0, 3}}},
	{"init", Frame{typePing, 0, nil}},
	{"resp", Frame{typePong, 0, nil}},
}

// x25519Key is the X25519 keypair whose private key is the label's secret.
func x25519Key(caseName, key string) (noise.DHKey, error) {
	priv := label(caseName, key)
	k, err := ecdh.X25519().NewPrivateKey(priv)
	if err != nil {
		return noise.DHKey{}, err
	}
	return noise.DHKey{Private: priv, Public: k.PublicKey().Bytes()}, nil
}

// noiseVectors builds handshake.json and transport.json. Every message is
// written by its sender and read back by its receiver, so each one decrypts on
// both sides before it is recorded.
func noiseVectors() ([]hsVector, []txVector, error) {
	var hs []hsVector
	var tx []txVector
	for _, c := range handshakeCases {
		v, ini, resp, err := handshakeVector(c.name, []byte(c.p1), []byte(c.p2))
		if err != nil {
			return nil, nil, fmt.Errorf("handshake %s: %w", c.name, err)
		}
		hs = append(hs, v)
		if c.name == "accept" {
			t, err := transportVector(ini, resp)
			if err != nil {
				return nil, nil, fmt.Errorf("transport accept: %w", err)
			}
			tx = append(tx, t)
		}
	}
	return hs, tx, nil
}

// handshakeVector runs one Noise_IK handshake with the case's keys. It returns
// the vector and the transport cipher states of the initiator and the
// responder; index 0 protects initiator to responder, index 1 the reverse.
func handshakeVector(name string, p1, p2 []byte) (v hsVector, ini, resp [2]*noise.CipherState, err error) {
	var is, ie, rs, re noise.DHKey
	for k, dst := range map[string]*noise.DHKey{"init_static": &is, "init_ephemeral": &ie, "resp_static": &rs, "resp_ephemeral": &re} {
		if *dst, err = x25519Key(name, k); err != nil {
			return
		}
	}
	signPub := ed25519.NewKeyFromSeed(label(name, "server_sign")).Public().(ed25519.PublicKey)
	srv := serverIDOf(signPub)
	prologue := []byte(brand.ProloguePrefix + srv)
	state := func(initiator bool, static, ephemeral noise.DHKey, peer []byte) (*noise.HandshakeState, error) {
		return noise.NewHandshakeState(noise.Config{
			CipherSuite:   cipherSuite,
			Pattern:       noise.HandshakeIK,
			Initiator:     initiator,
			Prologue:      prologue,
			StaticKeypair: static,
			PeerStatic:    peer,
			// flynn/noise v1.1.0 takes the key of the "e" token from Random
			// (EphemeralKeypair feeds only pre-messages, which IK has none of),
			// so Random yields exactly the label's ephemeral key and fails on
			// any further read: the output is deterministic.
			Random: bytes.NewReader(ephemeral.Private),
		})
	}
	i, err := state(true, is, ie, rs.Public)
	if err != nil {
		return
	}
	r, err := state(false, rs, re, nil)
	if err != nil {
		return
	}
	m1, _, _, err := i.WriteMessage(nil, p1)
	if err != nil {
		return
	}
	got1, _, _, err := r.ReadMessage(nil, m1)
	if err != nil {
		return
	}
	var m2, got2 []byte
	if m2, resp[0], resp[1], err = r.WriteMessage(nil, p2); err != nil {
		return
	}
	if got2, ini[0], ini[1], err = i.ReadMessage(nil, m2); err != nil {
		return
	}
	if !bytes.Equal(got1, p1) || !bytes.Equal(got2, p2) || !bytes.Equal(r.PeerStatic(), is.Public) ||
		!bytes.Equal(i.ChannelBinding(), r.ChannelBinding()) || ini[0] == nil || resp[0] == nil {
		err = errors.New("the two sides disagree")
		return
	}
	v = hsVector{
		Name:             name,
		ProtocolName:     protocolName,
		ServerSignPublic: hexOf(signPub),
		ServerID:         srv,
		InitPrologue:     hexOf(prologue),
		InitStatic:       hexOf(is.Private),
		InitEphemeral:    hexOf(ie.Private),
		InitRemoteStatic: hexOf(rs.Public),
		RespPrologue:     hexOf(prologue),
		RespStatic:       hexOf(rs.Private),
		RespEphemeral:    hexOf(re.Private),
		Messages:         []hsMessage{{hexOf(p1), hexOf(m1)}, {hexOf(p2), hexOf(m2)}},
		HandshakeHash:    hexOf(i.ChannelBinding()),
	}
	return
}

// transportVector encrypts the transport frames with the sender's cipher state
// and decrypts each with the receiver's.
func transportVector(ini, resp [2]*noise.CipherState) (txVector, error) {
	v := txVector{Name: "accept", Handshake: "accept"}
	for n, m := range transportFrames {
		send, recv := ini[0], resp[0]
		if m.sender == "resp" {
			send, recv = resp[1], ini[1]
		}
		pt, err := Encode(m.frame)
		if err != nil {
			return v, err
		}
		nonce := send.Nonce()
		ct, err := send.Encrypt(nil, nil, pt)
		if err != nil {
			return v, err
		}
		back, err := recv.Decrypt(nil, nil, ct)
		if err != nil || !bytes.Equal(back, pt) {
			return v, fmt.Errorf("message %d does not decrypt on the receiving side", n+1)
		}
		v.Messages = append(v.Messages, txMessage{m.sender, nonce, hexOf(pt), hexOf(ct)})
	}
	return v, nil
}
