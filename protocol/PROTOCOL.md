# Protocol, version 1

Normative. Sources: SPEC 3.5, 6.1, 8.2 and F-02; choices the SPEC leaves open are listed under "Decisions" (section 9). `<slug>` is `slug` from `product.json` (D-19). The JSON Schemas in `schema/` are the normative definition of every RPC, event and payload; this document defines everything around them. Relay and direct endpoints are specified in SPEC 6.1 (F-03, F-04) with the additions of section 10; once an endpoint is connected, both carry the binary WebSocket messages defined here. Push gateway requests (SPEC 6.5) follow section 11.

## 1. Encodings

| Item | Encoding |
|---|---|
| JSON | RFC 8259, UTF-8, I-JSON (RFC 7493): senders never emit duplicate member names or lone surrogates. |
| Integers in JSON | Written without fraction or exponent, within ±9,007,199,254,740,991. |
| Bytes in JSON | Base64, RFC 4648 §4 (standard alphabet `A-Z a-z 0-9 + /`), with `=` padding. Decoders reject other characters, whitespace and wrong padding. |
| Base32 | RFC 4648 §6 alphabet written in lowercase (`a-z 2-7`), no padding. Used only for `server_id` and the pairing secret. |
| Hex | Lowercase, no separators. Used only in vector files. |
| Times | Integer milliseconds since the Unix epoch, UTC (`server_time`, `*_at`, `ts`). |
| Durations | Integers whose unit the name gives: suffix `_ms` milliseconds, suffix `_s` seconds, `minutes` minutes. The SPEC names `expires_in` and `ttl` are seconds. New fields carry the unit in the name. |
| Binary integers | Unsigned, big-endian. |

**Ids.**

| Id | Form | Pattern |
|---|---|---|
| Row ids the daemon creates (members, devices, invites, projects, terminals, approvals, landings, jobs, runs, …) | ULID, Crockford base32, uppercase, 26 characters | `^[0-9A-HJKMNP-TV-Z]{26}$` |
| Prefixed ids | prefix + `_` + ULID; prefixes `pr` (push registration), `att` (attachment), `u` (upload), `d` (download), `b` (blob), `t` (tunnel), `c` (relay connection) | `^<prefix>_[0-9A-HJKMNP-TV-Z]{26}$` |
| Session id | UUID v4, lowercase, hyphenated (SPEC 5.1) | `^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$` |
| `server_id` | section 2.2 | `^srv_[a-z2-7]{26}$` |
| Other ids (audit entry, event `seq`, action, integration, agent ids) | as their schema defines | — |

**Keys and signatures.**

| Item | Algorithm | Wire form |
|---|---|---|
| Server signing key | Ed25519 (RFC 8032) | public key: 32 raw bytes |
| Server Noise key, device Noise key | X25519 (RFC 7748) | public key: 32 raw bytes |
| Device signing key, device proof key | ECDSA P-256 | public key: SubjectPublicKeyInfo DER (RFC 5480), uncompressed point, exactly 91 bytes, beginning `3059301306072a8648ce3d020106082a8648ce3d03010703420004` |
| Ed25519 signature | Ed25519 | 64 raw bytes |
| ECDSA signature | ECDSA P-256 with SHA-256 over the message | DER `Ecdsa-Sig-Value` (X9.62), at most 72 bytes; high-S accepted |

In JSON every key, signature and nonce is Base64 of the wire form.

## 2. Identities

### 2.1 Server identities

At install the server generates an Ed25519 signing key and an X25519 Noise key (SPEC 3.5). The app obtains the server's Noise public key, its Ed25519 public key and `server_id` from the pairing string (section 2.5, F-06) and stores them per server.

### 2.2 server_id derivation

`server_id` = `srv_` + base32 (section 1) of the first 16 bytes of SHA-256(Ed25519 public key): 30 ASCII characters.

Example: the RFC 8032 test 1 public key `d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a` gives `srv_eh7ddx5bksrgcytl7bkai36se4`.

### 2.3 Device identities

Each app install holds three keys (SPEC 3.5): an X25519 Noise key, a P-256 signing key (push registrations, wake requests) and a P-256 proof key (proofs, section 6.3). The server stores them in `devices.noise_pubkey`, `sign_pubkey` and `proof_pubkey` in their wire form (section 1). The Noise key is the remote static key of the pairing handshake; the other two arrive in `pair.complete` (section 3.7).

### 2.4 Device certificate

Issued by `pair.complete` (`device_cert`, Base64). Fixed length, 305 bytes:

| Offset | Length | Field |
|---|---|---|
| 0 | 1 | format version, `0x01` |
| 1 | 26 | `device_id`, ASCII ULID |
| 27 | 32 | device Noise public key |
| 59 | 91 | device signing public key (SPKI DER) |
| 150 | 91 | device proof public key (SPKI DER) |
| 241 | 64 | Ed25519 signature by the server signing key |

Signed bytes: ASCII `device-cert/1` (`6465766963652d636572742f31`), one `0x00` byte, then certificate bytes 0 to 240. A verifier rejects any other length, a version other than `0x01`, a malformed key, or a bad signature. The certificate has no expiry; push registration and wake requests (SPEC 6.5) verify it against the server's signing public key.

### 2.5 Pairing string

`<cli> pair` prints the pairing string as text and as a QR code (F-06). It gives the app everything it needs before the pairing handshake (PAIR-URI):

```
<scheme>://pair?token=…&noise=…&sign=…&name=…&relay=…&relay=…&direct=…
```

`<scheme>` is the brand URL scheme generated from `product.json` (F-01); vectors and fixtures use the placeholder `example`. The host is `pair`; there is no path, user, port or fragment. Parameters, written in this order:

| Parameter | Count | Value |
|---|---|---|
| `token` | exactly 1 | `pair_token` (section 3.7) |
| `noise` | exactly 1 | server Noise public key, 32 bytes, base64url |
| `sign` | exactly 1 | server Ed25519 signing public key, 32 bytes, base64url |
| `name` | exactly 1 | server name, UTF-8 |
| `relay` | 0 or more | relay URL, one parameter per URL, in the order the app tries them (section 10) |
| `direct` | 0 or 1 | direct endpoint URL (F-04) |

At least one `relay` or `direct` is present. `noise` and `sign` are base64url, RFC 4648 §5, without padding (43 characters); the pairing string is not JSON, and section 1's Base64 rule applies only inside JSON. Every other value is percent-encoded: each UTF-8 byte outside `A-Z a-z 0-9 - . _ ~` becomes `%` and two uppercase hex digits (RFC 3986), so a space is `%20`, never `+`. Relay and direct values are `wss` URLs without a trailing slash to which the app appends the SPEC 6.1 path (`/v1/client/<server_id>` for a relay, `/v1/client` for direct); a `ws` URL is accepted only for a loopback host (tests).

The app derives `server_id` from `sign` (section 2.2: SHA-256 of the 32 key bytes, first 16 bytes, base32) and uses it in the prologue (section 3.2) and in the relay path, so a `sign` key that is not the server's fails the pairing handshake; it then stores `noise`, `sign` and `server_id`.

The fingerprint is the first 8 characters of `server_id` (`srv_` and 4 base32 characters); `<cli> pair` prints it beside the QR code and the app shows it on the pairing screen (F-06).

QR size limit: a pairing string is at most 1,024 bytes, well inside the 2,953-byte capacity of the largest QR code; the CLI refuses to build a longer one and the app rejects it.

The app rejects a pairing string whose scheme or host differ, that lacks or repeats `token`, `noise`, `sign` or `name`, repeats `direct`, has neither `relay` nor `direct`, whose `token` does not match the section 3.7 pattern, whose `noise` or `sign` is not exactly 32 bytes of unpadded base64url, or that exceeds the size limit. Unknown parameters are ignored, so later parameters are additive. The string carries the one-time pairing secret: it is shown to the user and never logged. Vectors: `pairing.json` (section 8).

## 3. Noise

### 3.1 Noise parameters

`Noise_IK_25519_ChaChaPoly_SHA256`, no PSK. The app is the initiator: its static key is the device Noise key, and it knows the responder's static key (the server Noise key) from pairing. The server accepts only the keys of paired, unrevoked devices, or a valid pairing token (section 3.7).

### 3.2 Prologue

Prologue = ASCII `<slug>/1` immediately followed by the 30-character `server_id`, with no separator and no terminator: `len(<slug>) + 32` bytes. `/1` is the prologue format version; it is fixed and does not follow the negotiated protocol version, so peers with different protocol versions still complete the handshake and can negotiate. Changing `slug` changes the prologue, so the vectors are regenerated with it (D-19).

Example, for slug `example` and the server id of section 2.2: `example/1srv_eh7ddx5bksrgcytl7bkai36se4` = `6578616d706c652f317372765f65683764647835626b7372676379746c37626b61693336736534`.

### 3.3 Handshake

Every WebSocket message is binary and carries exactly one Noise message. A text message, a message over 65,535 bytes, or a message that fails to decrypt closes the connection.

```
→ Noise message 1 (e, es, s, ss), payload: handshake.init
← Noise message 2 (e, ee, se),    payload: handshake.accept, or handshake.reject followed by close
```

Server order, first failure wins:

1. Message 1 does not decrypt, or its payload is not a JSON object: close without message 2.
2. `v` is not 1: reject `protocol_unsupported` (section 3.6).
3. The payload fails the `handshake.init` schema: close without message 2.
4. |`app.protocol` − S| > 1, where S is the server's current version: reject `protocol_unsupported` (section 3.6).
5. `pair_token` is not null: section 3.7.
6. No device row has this Noise static key, or its id differs from `device_id`: reject `device_unknown`.
7. The device is revoked: reject `device_revoked`.
8. Accept.

After a reject the server closes the connection and processes no RPC (F-02 AC4). A side that waits 45 s for the next handshake message closes the connection.

### 3.4 Handshake payloads

UTF-8 JSON objects; schemas `handshake.init`, `handshake.accept`, `handshake.reject` in `schema/handshake.json`.

| Payload | Members |
|---|---|
| `handshake.init` | `v`: 1. `device_id` and `pair_token`: exactly one is non-null, enforced by the schema (`oneOf`): a device connection sends `device_id` (ULID) with `pair_token` null; a pairing connection sends `pair_token` (section 3.7) with `device_id` null. Both null or both set fails the schema, so the server closes without message 2 (section 3.3 step 3). `app`: object with `platform` (`ios`, `android` or `macos`), `version` (app version string) and `protocol` (integer ≥ 1). |
| `handshake.accept` | `v`: 1. `ok`: true. `device_id`: the device's id, or null on a pairing connection. `server_time`: server clock (ms). `protocol`: the negotiated version. |
| `handshake.reject` | `v`: 1. `ok`: false. `code`: closed `enum` of the five codes in section 3.5. `min`, `max`: integers, required with `protocol_unsupported` and absent otherwise (`oneOf`). |

```
{"v":1,"device_id":"01J…","pair_token":null,"app":{"platform":"ios","version":"1.0.0","protocol":1}}
{"v":1,"ok":true,"device_id":"01J…","server_time":1765000000000,"protocol":1}
{"v":1,"ok":false,"code":"protocol_unsupported","min":2,"max":3}
```

`v` is the version of the handshake payload format; `app.protocol` is the app's current protocol version; `protocol` in `handshake.accept` is the version used for the rest of the connection.

### 3.5 Reject codes

| `code` | Meaning | App shows |
|---|---|---|
| `device_unknown` | Noise static key not paired, or `device_id` does not match it | "handshake rejected" (SPEC 4.1) |
| `device_revoked` | device revoked | "Access removed" (SPEC 4.4) |
| `pair_token_invalid` | unknown invite or wrong secret | "handshake rejected" (SPEC 4.1) |
| `pair_token_expired` | invite expired, used, or 5 failed attempts | SPEC 4.1 / 4.4 expired-or-used message |
| `protocol_unsupported` | \|A − S\| > 1, or `v` ≠ 1 (section 3.3 step 2) | "Update the app" or "Update the server" (section 3.6) |

The schema's `code` enum is closed; a later version that adds a code changes the schema. Apps decode an unknown code as a generic rejection (a decoding rule, not a schema rule).

### 3.6 Version negotiation

The current protocol version is 1. Each side supports its current version N and N−1 (never below 1). With app version A and server version S, the server rejects `protocol_unsupported` if and only if |A − S| > 1, or `v` ≠ 1 (section 3.3 step 2); the reject carries `min` = max(1, S − 1) and `max` = S. Otherwise the connection uses min(A, S). The app shows "Update the app" when A < `min` and "Update the server" otherwise; that covers A > `max` and `v` ≠ 1, since only an app newer than the server sends a `v` the server does not know.

### 3.7 Pairing connections

`pair_token` = `<invite_id>.<secret>`: the invite's ULID, `.`, and the 128-bit one-time secret in base32 (26 characters); pattern `^[0-9A-HJKMNP-TV-Z]{26}\.[a-z2-7]{26}$`. `invites.token_hash` = SHA-256 of the 16 secret bytes. `device_id` is then null (section 3.4).

Server order: no invite with that id → `pair_token_invalid`; wrong secret (constant-time compare) → `pair_token_invalid` and `invites.failed` + 1; expired, used, or `failed` ≥ 5 → `pair_token_expired`; otherwise accept and set `invites.used_at`, so a token opens at most one pairing connection.

The remote static key of the pairing handshake is the new device's Noise key: `pair.complete` stores it as `devices.noise_pubkey` and writes it into the certificate (section 2.4). `pair.complete` params therefore carry no `noise_pubkey`; they carry `sign_pubkey` and `proof_pubkey` (SPKI DER, Base64).

On a pairing connection the only callable method is `pair.complete` (`x-min-role` `pairing`, a connection state, section 7); any other method returns `unauthenticated`. Once `pair.complete` succeeds the connection continues as the new device's connection. A device connection calling `pair.complete` gets `permission_denied`.

### 3.8 Transport messages

After message 2 both sides split into two cipher states (Noise `Split()`). Each WebSocket message is then one Noise transport message (ChaChaPoly; 8-byte little-endian counter nonce from 0, per direction, implicit from message order) whose plaintext is one frame. No rekey. A connection closes before a nonce reaches 2^64 − 1.

## 4. Frames

### 4.1 Frame layout

```
byte 0      type
bytes 1-4   channel id, uint32 big-endian
bytes 5-    payload, 0 to 65,514 bytes
```

65,514 = 65,535 (Noise maximum) − 16 (tag) − 5 (header).

### 4.2 Frame payloads

| Byte | Type | Payload | Channel |
|---|---|---|---|
| 0x01 | OPEN | JSON `{"kind":…,"ref":…}` (`open` in `schema/channels.json`) | data, by its opener |
| 0x02 | DATA | bytes; on channel 0 one JSON-RPC message | any |
| 0x03 | WINDOW | uint32 big-endian credit increment, exactly 4 bytes | data |
| 0x04 | CLOSE | empty | data |
| 0x05 | RESET | empty | data |
| 0x06 | PING | empty | 0 |
| 0x07 | PONG | empty | 0 |

OPEN payload: an object with required `kind` and `ref` and no other members; the `open` schema has one `oneOf` branch per kind (`kind` `const`, `ref` `pattern`). Each ref is announced by an earlier RPC result:

| `kind` | `ref` pattern | Announced by |
|---|---|---|
| `terminal` | `^[0-9A-HJKMNP-TV-Z]{26}$` (terminal id) | `terminal.attach` |
| `upload` | `^u_[0-9A-HJKMNP-TV-Z]{26}$` | `fs.upload.begin`, `fs.write.begin`, `session.attach.begin` |
| `download` | `^d_[0-9A-HJKMNP-TV-Z]{26}$` | `fs.download.begin` |
| `tunnel` | `^t_[0-9A-HJKMNP-TV-Z]{26}$` | `preview.dial` |
| `blob` | `^b_[0-9A-HJKMNP-TV-Z]{26}$` | `fs.read`, `session.event.blob` |
| `log` | `^[0-9A-HJKMNP-TV-Z]{26}$` | `action.run`, `action.runs` |

Examples: PING `0600000000`; WINDOW on channel 3 granting 65,536 bytes `030000000300010000`; CLOSE on channel 0xFFFFFFFF `04ffffffff`.

### 4.3 Channel ids, parity and lifecycle

- Channel 0 is the control channel: open for the whole connection, carrying DATA, PING and PONG only.
- Odd ids are opened by the app, even ids by the server. Each side's OPEN ids strictly increase within a connection and are never reused; the highest id a side has opened is its high-water mark.
- The opener may send DATA right after OPEN. The receiver refuses an OPEN (bad JSON, unknown kind or ref, not permitted) with RESET.
- CLOSE ends the sender's direction: it sends no more DATA but may still send WINDOW. A channel ends when both sides have sent CLOSE, or when either sends RESET.
- RESET ends both directions at once and is never answered.

### 4.4 Frame errors

The receiver applies the first matching row. "Reset" means send RESET on that channel and drop it; when the channel is 0 the connection is closed instead. Every row is logged, without payload bytes (F-02 AC5).

| Condition | Action |
|---|---|
| WebSocket text message, message over 65,535 bytes, or decryption failure | close |
| plaintext shorter than 5 bytes | close |
| type outside 0x01–0x07 | reset |
| payload over 65,514 bytes | reset |
| WINDOW payload not exactly 4 bytes; CLOSE, RESET, PING or PONG payload not empty | reset |
| OPEN, WINDOW, CLOSE or RESET on channel 0 | close |
| PING or PONG on a channel other than 0 | reset |
| OPEN with the wrong parity, or an id not above the opener's high-water mark | reset |
| RESET on a channel never opened | ignore |
| any frame other than OPEN on a channel never opened (id above the high-water mark for its parity) | reset |
| any frame on an ended channel | ignore |
| DATA beyond the granted credit, or after the peer's CLOSE | reset |

### 4.5 Flow control

- Each data channel has a credit per direction, starting at 262,144 bytes. Channel 0 is not flow-controlled.
- Only DATA payload bytes consume credit. A sender never sends more DATA bytes than its credit.
- WINDOW adds its value to the peer's credit for that channel; 0 is a no-op. A receiver returns credit as it consumes data.
- A WINDOW that raises the credit above 4,294,967,295 makes the DATA sender reset the channel. A WINDOW for a direction already closed is ignored.
- Senders send queued channel-0 frames first, then data channels round-robin, one frame at a time.

### 4.6 Keepalive

A side that has received no frame for 20 s sends PING and repeats after each further 20 s of silence. A side that receives PING answers PONG at once. A side that has received no frame for 45 s closes the connection. WebSocket control frames do not count as frames.

## 5. Limits

| Item | Limit | SPEC |
|---|---|---|
| WebSocket message | 65,535 bytes | Noise |
| Frame payload; control message | 65,514 bytes (one frame) | 6.1, 8.2 |
| Initial credit per data channel and direction | 262,144 bytes | 6.1 |
| Event payload inline | 16 KiB; larger through a `blob` channel | 8.2 |
| Pairing token; invite | 5 minutes, or up to 1 hour for the owner code that a hosted server sends to its dashboard; 24 hours; invalid after 5 failed attempts | 3.5, 8.2 |
| Proof validity | 60 s on the server clock, single use | 6.1, 8.2 |
| Keepalive | PING after 20 s of silence; dead after 45 s | 6.1 |
| Protocol versions | current and previous | F-02 |

## 6. Channel 0: JSON-RPC

### 6.1 JSON-RPC envelope

JSON-RPC 2.0, one message per DATA frame on channel 0; a message never spans frames. Schemas `rpc.request`, `rpc.response`, `rpc.notification` in `schema/common.json`.

```
{"jsonrpc":"2.0","id":7,"method":"fs.read","params":{"project_id":"01J…","root":"main","path":"src/index.ts"}}
{"jsonrpc":"2.0","id":9,"method":"env.reveal","params":{…},"proof":{"nonce":"…","sig":"…"}}
{"jsonrpc":"2.0","id":7,"result":{…}}
{"jsonrpc":"2.0","method":"session.updated","params":{…}}
```

- The app sends requests only; the server sends responses and notifications (the events of SPEC 6.3) only.
- The server classifies each message from the app, first match wins: not valid JSON → -32700; valid JSON but not an object (a batch array or a scalar) → -32600; an object without `id` that would be a valid request if it had one → a notification, discarded unanswered; any other object that is not a valid request → -32600; otherwise a request.
- Request members: `jsonrpc` `"2.0"`; `id` an integer 0 to 9,007,199,254,740,991, unique among the app's requests in flight; `method`; `params` always present and always an object (`{}` when empty); `proof` (section 6.3) only on requests that carry one. No other members.
- `result` is always an object. Responses may arrive in any order and interleave with notifications.
- Batches (a JSON array) are not supported.
- Large results are paged or moved to a `blob` channel (SPEC 6.1). A paged method (`fs.list`, `fs.search`) takes an optional `cursor` and returns `next_cursor` while more results follow; the cursor is an opaque string the app passes back unchanged and the last page carries none.

### 6.2 Errors

```json
{"jsonrpc":"2.0","id":7,"error":{"code":-32000,"message":"Your role (viewer) cannot do this.",
 "data":{"code":"permission_denied","required_role":"member"}}}
```

`data.code` is always present and is the only value clients act on. `message` is English text that may be shown to the user and never contains secret values. `permission_denied` from the role check carries `required_role`; other members of `data` are optional.

| Condition | `error.code` | `data.code` | `id` |
|---|---|---|---|
| Not valid JSON | -32700 | `invalid_argument` | null |
| Not an object (including a batch), or an object that is neither a valid request nor a notification (section 6.1) | -32600 | `invalid_argument` | the message's `id` if it is a valid id, else null |
| Method not in the schema | -32601 | `permission_denied` | request's |
| Params fail the method's schema | -32602 | `invalid_argument` | request's |
| Every other error | -32000 | one of the codes below | request's |

| `data.code` | Meaning |
|---|---|
| `unauthenticated` | no paired device on this connection (a pairing connection calling anything but `pair.complete`) |
| `permission_denied` | role, project access or connection state does not allow the call (SPEC 4.6); unknown method |
| `not_found` | the target does not exist |
| `conflict` | the target changed concurrently (stale `if_match`, approval already decided) |
| `invalid_argument` | malformed request or params |
| `failed_precondition` | the current state does not allow the call (uncommitted changes, locked connection) |
| `resource_exhausted` | a limit of the server or of its plan is reached |
| `unavailable` | temporarily unavailable; the call may be retried |
| `agent_not_signed_in` | the agent is not signed in |
| `agent_missing` | the agent is not installed or too old |
| `integration_missing` | a required integration is not installed or connected |
| `main_checkout_dirty` | the project's main checkout has uncommitted changes |
| `proof_required` | proof missing or invalid (section 6.3) |
| `internal` | unexpected server error |

Server order for each request, first failure wins:

1. Envelope (section 6.1).
2. Method known, else -32601.
3. Connection state and `x-min-role`: `unauthenticated` or `permission_denied`.
4. Params schema, else -32602.
5. `x-scope` access, read only from the validated params: `project_id` for `project`, `session_id` for `session`; `server` checks nothing here. A method that names its target by another id has the handler resolve the project or session from it and apply the same check before any other work. Failure: `permission_denied`.
6. Proof, when `x-proof` is `always` (section 6.3).
7. Handler: the proof when `x-proof` is `when_protected` and the target is protected, then the object-level rules of SPEC 4.6, then the work.

### 6.3 Proof construction

1. The app calls `auth.challenge`; the result `nonce` is 32 random bytes (Base64). The server records it with the calling device and the issue time.
2. The app builds the exact `params` text P (UTF-8 bytes from its opening `{` to its closing `}`), embeds P unchanged as the request's `params`, and adds `"proof":{"nonce":<nonce as received>,"sig":<Base64 DER signature>}` as a request member, beside `params`.
3. Signed bytes, signed with the proof key (ECDSA P-256, SHA-256):

| Offset | Length | Field |
|---|---|---|
| 0 | 7 | ASCII `proof/1` (`70726f6f662f31`) |
| 7 | 1 | `0x00` |
| 8 | 32 | nonce bytes |
| 40 | 32 | SHA-256(P) |
| 72 | rest | method name, ASCII (no terminator) |

4. The server hashes the raw `params` bytes exactly as received, never a re-serialization. It accepts the proof only if the nonce was issued to this device by `auth.challenge`, at most 60 s ago, and is unused, and the signature verifies against `devices.proof_pubkey`. A nonce is consumed when the proof step runs (section 6.2 step 6 for `always`; for `when_protected`, when the handler finds the target protected), whether or not the proof verifies. A request that fails an earlier step (envelope, method, role, schema, access) leaves its nonce unused, as does a `never` method or a `when_protected` method whose target is unprotected; the nonce stays valid until its 60 s expire.
5. Any failure of the proof step returns `proof_required` and changes nothing (F-07 AC2). A `proof` on a `never` method or on an unprotected `when_protected` target is ignored.

### 6.4 Clock skew

`handshake.accept` and the `hello` result carry `server_time`. The app computes skew = `server_time` − its own clock when the `hello` result arrives and shows a warning when |skew| > 300,000 ms. Skew never blocks a connection or a call; proof expiry uses the server clock only.

## 7. Schema conventions

**Keyword subset (A-14),** with JSON Schema 2020-12 meaning: `$ref`, `$defs`, `type`, `properties`, `required`, `additionalProperties`, `items`, `enum`, `const`, `pattern`, `minLength`, `maxLength`, `minimum`, `maximum`, `minItems`, `maxItems`, `oneOf`, `description`, and the three `x-` keys below. Any other keyword is an error.

- `type` is one name or an array of names from `object`, `array`, `string`, `integer`, `number`, `boolean`, `null`.
- `additionalProperties` is a boolean or a schema, and every object schema in every file states it: params, result, event, kind and message schemas alike (`rpc.*`, handshake, OPEN). Exactly three cases: (1) `false` for an object whose members are all listed in `properties`; (2) a schema for an object with free keys: a map (for example `{"type":"boolean"}` for per-category toggles), an arbitrary object (`{}`, for example a tool `input`), and the `params` and `result` members of the `rpc.*` messages (`{"type":"object","additionalProperties":{}}`, because the method's own schemas validate them); (3) one named exception, the error `data` object, which lists `code` (required) and `required_role` in `properties` and still has `additionalProperties` `{}`, because features add members. Apps ignore unknown members when decoding results and events (a decoding rule, not a schema rule).
- `items` is one schema; `{}` accepts any value.
- `pattern` uses syntax that RE2 and ECMA-262 read the same way, and is unanchored unless written with `^…$`.
- `minLength` and `maxLength` count Unicode code points.
- `$ref` is `#/<pointer>` within a file or `<file>.json#/<pointer>` across files in `schema/` (RFC 6901 pointer). A schema with `$ref` has no other keywords except `description`.

**Method metadata (D-22).** Every method carries all three:

| Key | Values | Meaning |
|---|---|---|
| `x-min-role` | `pairing`, `viewer`, `member`, `admin`, `owner` | lowest role allowed on a device connection, in the order viewer < member < admin < owner (SPEC 4.6). `pairing` is not a role but the connection state of section 3.7: a `pairing` method is callable only on a pairing connection, every other method only on a device connection. |
| `x-proof` | `always`, `never`, `when_protected` | proof requirement; `when_protected`: the handler requires one when the target is protected |
| `x-scope` | `server`, `project`, `session` | the object whose access is checked: none beyond the role, the target project, or the target session and its project |

An `x-` key anywhere else, or any other `x-` key, is an error.

**Files (A-15).** One file per namespace in `schema/`; the namespace is the method name up to its first `.` (`hello` lives in `server.json`). Each file is one object with any of these members:

```
{
  "$defs":    { <name>: <schema> },
  "methods":  { <method>: {"description":…, "x-min-role":…, "x-proof":…, "x-scope":…, "params":<schema>, "result":<schema>} },
  "events":   { <event>: <params schema> },
  "kinds":    { <kind>: <payload schema> },
  "messages": { <message>: <schema> }
}
```

| File | Holds |
|---|---|
| `common.json` | `$defs` for ids, times, Base64, the error object; `messages` `rpc.request`, `rpc.response`, `rpc.notification` |
| `handshake.json` | `messages` `handshake.init`, `handshake.accept`, `handshake.reject`, and the relay text messages `relay.challenge`, `relay.auth`, `relay.client`, `relay.status` (section 10) |
| `channels.json` | `messages` `open` |
| `<namespace>.json` | `methods` of SPEC 6.2 |
| `events.json` | `events` of SPEC 6.3 |
| `event-kinds.json` | `kinds` of SPEC 6.4 |

`params` and `result` are object schemas. Method, event, kind and message names are unique across all files.

**Fixtures.** In `fixtures/`, concrete JSON with no `…`:

- Valid: `<name>.<part>.json` or `<name>.<part>.<case>.json`.
- Invalid: `invalid/<name>.<part>.<case>.json`.
- `<part>` is `params` or `result` for a method, `params` for an event, `payload` for a kind or a message. `<case>` matches `^[a-z0-9_-]+$` and is not a part word. The part is the last dot-separated segment that is a part word.
- Each valid fixture validates against its target and each invalid one fails. Coverage: every method has at least one `params` and one `result` fixture, every event a `params` fixture, every kind and message a `payload` fixture.

## 8. Vector file format

Files in `vectors/`, generated by `cmd/vectors`, are the normative byte reference for every implementation. Hex is lowercase. The generator uses only the secrets and constants below; the hex values in the files are authoritative.

**Secrets.** Each is SHA-256 of the ASCII label `<case name>/<key name>`:

| Key name | Value |
|---|---|
| `init_static`, `init_ephemeral`, `resp_static`, `resp_ephemeral`, `noise` | X25519 private key (all 32 bytes) |
| `server_sign` | Ed25519 seed (all 32 bytes) |
| `sign`, `proof` | P-256 private scalar, big-endian (all 32 bytes); generation fails if it is 0 or not below the group order |
| `nonce` | proof or relay nonce (all 32 bytes) |
| `pair_secret` | pairing secret: the first 16 bytes |

**Constants.** JSON texts in this section are exact bytes: UTF-8, no whitespace, members in the order written. The prologue uses `slug` from `product.json` at generation time (section 3.2).

| Constant | Value |
|---|---|
| device id | `01J0000000000000000000000A` |
| invite id | `01J0000000000000000000000B` |
| terminal id | `01J0000000000000000000000C` |
| blob id | `b_01J0000000000000000000000D` |
| project id | `01J0000000000000000000000E` |
| approval id | `01J0000000000000000000000F` |
| session id | `550e8400-e29b-41d4-a716-446655440000` |
| push registration id | `pr_01J0000000000000000000000G` |
| `fcm_token` | `example-fcm-token` |
| `server_time`, push `ts` | `1765000000000` |
| `app` | `{"platform":"ios","version":"1.0.0","protocol":1}` |

`handshake.json`, modelled on the community Noise vectors:

```
{"vectors":[{
  "name": "accept",
  "protocol_name": "Noise_IK_25519_ChaChaPoly_SHA256",
  "server_sign_public": hex, "server_id": "srv_…",
  "init_prologue": hex, "init_static": hex, "init_ephemeral": hex, "init_remote_static": hex,
  "resp_prologue": hex, "resp_static": hex, "resp_ephemeral": hex,
  "messages": [{"payload": hex, "ciphertext": hex}, {"payload": hex, "ciphertext": hex}],
  "handshake_hash": hex
}]}
```

`init_static`, `resp_static`, `init_ephemeral` and `resp_ephemeral` are private keys; `init_remote_static` is the responder's public key; `messages` holds message 1 then message 2; `server_id` derives from `server_sign_public` (section 2.2) and both prologues equal section 3.2. Each case takes its keys from its own labels. Cases, in file order:

| Case | Message 1 payload | Message 2 payload |
|---|---|---|
| `accept` | `{"v":1,"device_id":"01J0000000000000000000000A","pair_token":null,"app":{"platform":"ios","version":"1.0.0","protocol":1}}` | `{"v":1,"ok":true,"device_id":"01J0000000000000000000000A","server_time":1765000000000,"protocol":1}` |
| `reject_revoked` | as `accept` | `{"v":1,"ok":false,"code":"device_revoked"}` |
| `reject_unknown` | as `accept` | `{"v":1,"ok":false,"code":"device_unknown"}` |
| `pairing` | `{"v":1,"device_id":null,"pair_token":"01J0000000000000000000000B.<secret>","app":{"platform":"ios","version":"1.0.0","protocol":1}}`, where `<secret>` is the base32 (section 1) of `pairing/pair_secret` | `{"v":1,"ok":true,"device_id":null,"server_time":1765000000000,"protocol":1}` |

`transport.json`:

```
{"vectors":[{"name": …, "handshake": <case name in handshake.json>,
  "messages": [{"sender": "init"|"resp", "nonce": integer, "plaintext": hex, "ciphertext": hex}]}]}
```

Plaintexts are frames. `nonce` counts per sender from 0. One case, `accept`, continuing handshake case `accept`; messages in order:

| # | `sender` | `nonce` | Frame: type, channel, payload |
|---|---|---|---|
| 1 | `init` | 0 | OPEN, 1, `{"kind":"terminal","ref":"01J0000000000000000000000C"}` |
| 2 | `init` | 1 | DATA, 0, `{"jsonrpc":"2.0","id":1,"method":"terminal.resize","params":{"terminal_id":"01J0000000000000000000000C","cols":80,"rows":24}}` |
| 3 | `resp` | 0 | DATA, 1, hex `2420` |
| 4 | `resp` | 1 | DATA, 0, `{"jsonrpc":"2.0","id":1,"result":{}}` |
| 5 | `init` | 2 | DATA, 1, hex `6c730d` |
| 6 | `resp` | 2 | WINDOW, 1, hex `00000003` |
| 7 | `init` | 3 | PING, 0, empty |
| 8 | `resp` | 3 | PONG, 0, empty |

`frames.json`:

```
{"vectors":[{"name": …, "type": integer|null, "channel": integer|null, "payload_hex": hex|null,
  "bytes_hex": hex, "valid": boolean, "action": null|"reset"|"close"}]}
```

Valid cases: encoding (`type`, `channel`, `payload_hex`) gives `bytes_hex`, decoding gives the reverse, and `action` is null. Invalid cases: `type`, `channel` and `payload_hex` are null, decoding `bytes_hex` fails, and `action` is the section 4.4 outcome. Only conditions that need no connection state appear. "Counting bytes" below means byte i has value i mod 256. Cases, in file order:

| `name` | Valid frame: type, channel, payload |
|---|---|
| `open` | 0x01, 1, `{"kind":"blob","ref":"b_01J0000000000000000000000D"}` |
| `data_control` | 0x02, 0, `{"jsonrpc":"2.0","id":1,"result":{}}` |
| `data_empty` | 0x02, 3, empty |
| `data_max` | 0x02, 2, 65,514 counting bytes |
| `data_max_channel` | 0x02, 4294967295, hex `00` |
| `window` | 0x03, 1, hex `00040000` |
| `close` | 0x04, 4294967295, empty |
| `reset` | 0x05, 2, empty |
| `ping` | 0x06, 0, empty |
| `pong` | 0x07, 0, empty |

| `name` | Invalid `bytes_hex` | `action` |
|---|---|---|
| `short` | `06000000` | `close` |
| `type_unknown` | `0800000001` | `reset` |
| `type_unknown_control` | `0800000000` | `close` |
| `payload_over` | `0200000001` followed by 65,515 counting bytes | `reset` |
| `window_short` | `0300000001000000` | `reset` |
| `window_control` | `030000000000040000` | `close` |
| `close_payload` | `040000000100` | `reset` |
| `ping_data_channel` | `0600000001` | `reset` |
| `open_control` | `01000000007b7d` | `close` |

`proof.json`:

```
{"vectors":[{"name": …, "method": "env.reveal", "params_hex": hex, "nonce": hex,
  "proof_public": hex, "signed": hex, "sig": hex}]}
```

One case, `env_reveal`: method `env.reveal`; P = `{"project_id":"01J0000000000000000000000E","path":".env","key":"DATABASE_URL"}`; `nonce` from label `env_reveal/nonce`; `proof_public` is the SPKI DER of the key from label `env_reveal/proof`; `signed` is the section 6.3 signed bytes; `sig` is one DER signature over `signed` that verifies against `proof_public`. ECDSA is randomised, so implementations rebuild `signed` byte-exact and verify `sig`; they never compare their own signature with it. The generator signs deterministically (RFC 6979) so that regeneration is byte-stable: in Go 1.27, `priv.Sign(nil, digest, crypto.SHA256)` with digest = SHA-256(`signed`); `ecdsa.SignASN1` always randomises since Go 1.26.

`certificate.json`:

```
{"vectors":[{"name": …, "server_sign_public": hex, "device_id": "01J…",
  "noise_public": hex, "sign_public": hex, "proof_public": hex,
  "signed": hex, "certificate": hex, "tampered": hex}]}
```

One case, `device`: `device_id` is the device id constant; keys from labels `device/server_sign`, `device/noise`, `device/sign` and `device/proof`. `signed` is the section 2.4 signed bytes and `certificate` the 305-byte certificate. Implementations verify `certificate` against `server_sign_public` and rebuild `signed` and the body (certificate bytes 0 to 240) byte-exact; reproducing the 64-byte Ed25519 signature (bytes 241 to 304) is required only of an implementation whose Ed25519 signing is deterministic (Go), because some platform libraries randomise it, and an implementation that signs itself never compares its signature with the vector. `tampered` is `certificate` with the byte at offset 27 XORed with `0x01`, and must fail verification.

`relay.json`:

```
{"vectors":[{"name": …, "server_sign_public": hex, "server_id": "srv_…",
  "nonce": hex, "signed": hex, "sig": hex}]}
```

One case, `relay_auth`: the key from label `relay_auth/server_sign`, `nonce` from label `relay_auth/nonce`; `signed` is the section 10.1 signed bytes and `sig` the Ed25519 signature over `signed` by that key. Ed25519 is deterministic, so implementations reproduce both byte-exact and verify `sig` against `server_sign_public`. In `relay.auth`, `pubkey` and `sig` are these bytes in Base64.

`pairing.json`:

```
{"vectors":[{"name": …, "scheme": "example", "pair_token": "01J….…", "noise_public": hex,
  "server_sign_public": hex, "server_id": "srv_…", "fingerprint": "srv_…", "server_name": string,
  "relays": [string], "direct": string|null, "uri": string}]}
```

Each case takes its keys from its own labels: `noise_public` is the public key of `<case>/noise`, `server_sign_public` that of `<case>/server_sign`; `pair_token` is the invite id constant, `.`, and the base32 (section 1) of `<case>/pair_secret`; `server_id` and `fingerprint` follow sections 2.2 and 2.5; `uri` is the section 2.5 string built from the other members with the placeholder scheme `example`. Implementations build `uri` byte-exact from the members and parse it back to them. Cases, in file order:

| `name` | `server_name` | `relays` | `direct` |
|---|---|---|---|
| `full` | `Büro Mac & co+1` (a space, `&`, `+` and a two-byte UTF-8 character) | `wss://relay-1.example.invalid`, `wss://relay-2.example.invalid` | `wss://direct.example.invalid:8443` |
| `relay_only` | `mac` | `wss://relay.example.invalid` | null |

`push.json`:

```
{"vectors":[{"name": …, "endpoint": "POST /v1/push", "server_sign_public": hex, "server_id": "srv_…",
  "noise_public": hex, "sign_public": hex, "device_cert": hex, "fcm_token": string, "platform": string,
  "push_reg_id": "pr_…", "by": string, "kind": string, "category": string, "collapse": string, "ttl": integer,
  "plaintext": hex, "info": hex, "aad": hex, "sealed": hex,
  "ts": integer, "signed": hex, "sig": hex, "request": string}]}
```

Every case has `name`, `endpoint` (the section 11.1 request line), `server_sign_public` and `server_id` from label `<case>/server_sign`, `ts`, `signed` (section 11.1), `sig` and `request`; it has only the other members its endpoint uses. `request` is the JSON body the generator sends (`ts` and `sig` included); JSON member order is free on the wire, so implementations parse it rather than reproduce it. Ed25519 is deterministic: implementations reproduce `signed` and `sig` byte-exact. ECDSA is randomised: for the P-256 cases they rebuild `signed` byte-exact and verify `sig` against `sign_public`, as for `proof.json`. `sealed` is decrypt-only (section 11.2): opening it with the private key of `push_alert/noise`, `info` and `aad` gives `plaintext`; implementations never compare their own `sealed` with it. The generator keeps the `sealed` of the `push.json` it overwrites while that still opens, so regeneration is byte-stable; `--verify` opens `sealed` instead of reproducing it, and says so. Cases, in file order:

| `name` | `endpoint` | `sig` by | Other members |
|---|---|---|---|
| `register` | `POST /v1/registrations` | `register/sign` (P-256) | `sign_public`; `device_cert`, the section 2.4 certificate of the device id constant with the keys of labels `register/server_sign`, `register/noise`, `register/sign`, `register/proof`; `fcm_token` constant; `platform` `ios` |
| `push_alert` | `POST /v1/push` | `push_alert/server_sign` (Ed25519) | `noise_public` of `push_alert/noise`; `push_reg_id` constant; `kind` `alert`; `category` `approval`; `collapse` the approval id; `ttl` 3600; `plaintext`, `info`, `aad`, `sealed` (section 11.2) |
| `push_withdraw` | `POST /v1/push` | `push_withdraw/server_sign` (Ed25519) | as `push_alert` with `kind` `withdraw` and without `noise_public`, `plaintext`, `info`, `aad`, `sealed` |
| `delete_by_server` | `DELETE /v1/registrations/pr_01J0000000000000000000000G` | `delete_by_server/server_sign` (Ed25519) | `push_reg_id` constant; `by` `server` |
| `delete_by_device` | as `delete_by_server` | `delete_by_device/sign` (P-256) | `sign_public`; `push_reg_id` constant; `by` `device` |

`plaintext` is `{"title":"Approval needed","body":"A session in demo asks to run a command","ids":{"session_id":"550e8400-e29b-41d4-a716-446655440000","approval_id":"01J0000000000000000000000F"}}`.

The generator writes vector files with HTML escaping off, so `&`, `<` and `>` appear literally in JSON strings.

## 9. Decisions

D-23 delegated A-18, A-21 and A-22 to this document. "Owner approved 2026-12-05" marks entries the owner confirmed; "changes SPEC" marks a departure from SPEC wording; the rest fill gaps.

- **A-18 (a) prologue bytes:** ASCII `<slug>/1` immediately followed by the 30-character `server_id`, no separator or terminator; `/1` is fixed and independent of the negotiated version (section 3.2).
- **A-18 (b) `v` versus `protocol`:** `v` versions the handshake payload format and is 1; `app.protocol` is the app's current version; `protocol` in message 2 is the negotiated version (section 3.4).
- **A-18 (c) reject codes:** `device_unknown`, `device_revoked`, `pair_token_invalid`, `pair_token_expired`, `protocol_unsupported` with `min` and `max`. Message 1 that does not decrypt or parse is closed without message 2. The schema's `code` enum is closed; apps decode unknown codes as generic rejections (section 3.5).
- **A-18 (d) negotiation:** rejected with `protocol_unsupported` and the server's range if and only if |A − S| > 1, or `v` ≠ 1 (section 3.3 step 2); otherwise min(A, S). The app shows "Update the app" when A < `min`, otherwise "Update the server" (section 3.6).
- **A-18 (e) pairing token:** `<invite_id>.<secret>`, so failed attempts count against one invite (F-06 AC4); exactly one of `device_id` and `pair_token` is non-null, a schema rule; the token is used up when the pairing handshake is accepted; the handshake's remote static key becomes `devices.noise_pubkey`, so `pair.complete` carries no Noise key; a pairing connection may call only `pair.complete`, then continues as the device connection (sections 3.4, 3.7).
- **A-21 (a) proof placement (changes SPEC):** `proof` is a request member beside `params`, not inside it as the SPEC 6.2 examples show, so P can be hashed as raw bytes without canonicalisation (section 6.3).
- **A-21 (b) proof signed bytes:** `proof/1`, `0x00`, nonce, SHA-256(P), method; ECDSA P-256 SHA-256, DER; nonce 32 bytes, bound to the device, consumed only when the proof step runs, verified or not (section 6.3).
- **A-21 (c) device certificate:** fixed 305-byte binary format signed with Ed25519 over `device-cert/1`, `0x00`, body; no expiry (section 2.4).
- **A-21 (d) encodings:** Base64 RFC 4648 §4 with padding for bytes in JSON; P-256 keys as 91-byte SPKI DER; ECDSA signatures DER; Ed25519 and X25519 raw; lowercase base32 only for `server_id` and the pairing secret (section 1).
- **A-21 (e) ids:** daemon row ids are ULIDs; prefixed ids are prefix + `_` + ULID; session ids are UUID v4 (section 1).
- **A-22 (a) batches:** not supported; -32600 with `invalid_argument`.
- **A-22 (b) unknown method:** -32601 with `data.code` `permission_denied`.
- **A-22 (c) numeric codes:** -32700, -32600, -32601 and -32602 for the JSON-RPC conditions, -32000 for every other error including `internal`; clients act on `data.code` only (section 6.2).
- **A-22 (d) envelope:** integer ids; `params` always an object; the app sends requests only and the server responses and notifications only; a notification-shaped message from the app is discarded, any other invalid message gets -32600 (section 6.1).
- **A-22 (e) check order:** envelope, method, role, schema, access from validated params, proof, handler (section 6.2).
- **Durations:** the unit comes from the field name; the SPEC names `expires_in` and `ttl` are seconds (section 1).
- **Frames:** channel ids strictly increase per side; CLOSE is a half-close; PING and PONG travel on channel 0 only; frame errors follow section 4.4, where a frame on an ended channel is ignored and one on a never-opened channel is reset. The keepalive timers count received frames. Scheduling sends channel 0 first, then data channels round-robin.
- **`log` channel:** listed in SPEC 6.1 and announced by `action.run` and `action.runs`; its ref is the run id in ULID form, and an OPEN without a grant is answered with RESET (section 4.2).
- **O3, `hello` `server_time` (owner approved 2026-12-05, adds to SPEC 6.2):** the `hello` result carries `server_time` (Unix ms); skew over 5 minutes only warns (section 6.4).
- **O1, `x-min-role` value `pairing` (owner approved 2026-12-05, amends D-22):** a connection state (section 3.7), not a SPEC 4.6 role (section 7).
- **O2, A-15 amendments (owner approved 2026-12-05; PLAN C3a amended to match):** `kinds` and `messages` in the wrapper; invalid fixtures named `invalid/<name>.<part>.<case>.json`; events need only a `params` fixture (section 7).
- **Schema conventions:** only the three D-22 `x-` keys exist; `additionalProperties` is stated on every object schema as section 7 says.
- **O4, proof and certificate vectors (owner approved 2026-12-05):** C4 also writes `proof.json` (signed bytes byte-exact, one verifying signature) and `certificate.json` (byte-exact, plus a tampered copy) (section 8).
- **PAIR-URI (owner approved 2026-12-12, D-52; adds to SPEC 6.1 and F-06):** the section 2.5 pairing string carries the token, both server public keys, the name, the relay list and the direct URL; keys in base64url without padding, the only bytes outside JSON; the app derives `server_id` from `sign`; at most 1,024 bytes.
- **PAIR-HOSTED (owner approved 2026-12-25; changes SPEC 3.5 and 8.2):** the owner pairing code that a hosted server sends to its dashboard is valid for up to 1 hour instead of 5 minutes, still single use and invalid after 5 failed attempts; a pairing reset on the dashboard revokes every device of the owner and cancels the unused invites that the owner made before the new code is made, and other members keep theirs (section 5).
- **RELAY-AUTH (owner approved 2026-12-12, D-52; adds to SPEC 6.1):** the daemon signs `relay/1`, `0x00`, then a 32-byte relay nonce; the accept round repeats the control round; a failed round closes with 1008; the relay messages are WebSocket text messages whose schemas sit in `handshake.json`, so the schema file set and the method count are unchanged (sections 7, 10.1).
- **RELAY-MULTI (owner approved 2026-12-12, D-52):** a daemon keeps a control socket to every configured relay URL, the pairing string lists them, and the app tries them in order; relay instances share no state (sections 2.5, 10).
- **RELAY-FAIRUSE (owner approved 2026-12-12, D-52; changes SPEC 6.1):** over the fair-use allowance the relay throttles instead of closing; 4403 is reserved and never sent in version 1; `connected` carries the additive `throttled` member (section 10.2).
- **PUSH-WIRE (owner approved 2026-12-12, D-52; adds to the push gateway endpoints and F-08):** push gateway requests are signed over `push/1`, `0x00` and length-prefixed fields led by the request line, with `ts` within 5 minutes and no replay; `DELETE /v1/registrations/{id}` carries a JSON body naming its signer in `by`; other rule breaks answer `400`; `sealed` is HPKE base mode, DHKEM(X25519, HKDF-SHA256), HKDF-SHA256, ChaCha20-Poly1305, to the device Noise key with an AAD of `server_id` and that key, plaintext `{title, body, ids}`; additive `kind` `alert`|`withdraw` with `collapse` = the approval id (section 11).
- **TERMINAL-LIST (owner approved 2026-12-12, D-52; changes SPEC 6.2):** `terminal.list` takes `project_id` as a ULID or `null`; `null` lists every terminal the caller may see, login terminals of the caller included; the method is `x-scope` `server` and the handler filters by what the caller may see (sections 6.3, 7).
- **FS-LIST-FRAME (owner approved 2026-12-12, D-52; adds to SPEC 6.2):** `fs.list` and `fs.search` take an optional `cursor` and return an optional `next_cursor`, so a result that does not fit one control frame is paged (section 6.1).
- **FS-RESUME (owner approved 2026-12-12, D-52; adds to SPEC 6.2):** the `fs.upload.begin` result carries an optional `offset`, the bytes already durable for that upload, from which the app sends the rest (absent counts as 0); the `fs.download.begin` result carries an optional `etag` in the `fs.read` form, which the app compares with the etag it stored before it resumes.
- **UPLOAD-RESUME (owner approved 2026-12-28; changes FS-RESUME):** `fs.upload.begin` takes an optional `resume`, the `upload` id that the first call for this upload answered. With it the daemon goes on with the bytes it holds for that upload of the same member, project, root, path and size; without it the upload is a new one and starts empty, so two files of the same name and size are never mixed. Every later call names the id of the first one.
- **GITHUB-PICKER (owner approved 2026-12-12, D-52; adds to SPEC 6.2):** one new method `github.repos.list` (`x-min-role` `member`, `x-proof` `never`, `x-scope` `server`) lists the repositories the calling member can clone through their own GitHub sign-in; the schemas then define 117 methods.
- **APPS-SEC8 (owner approved 2026-12-12, D-52):** implementations verify `certificate.json` `certificate` and rebuild `signed` and the body byte-exact; only an implementation with deterministic Ed25519 signing must reproduce the signature (section 8). No vector byte changes.
- **Vectors:** secrets are SHA-256 of `<case>/<key>` labels (the pairing secret takes the first 16 bytes); every other per-case value is a fixed constant in section 8; `server_sign_public` and `server_id` are added to the A-24 fields; `action` is added to `frames.json` (section 8).

## 10. Relay

Additions to SPEC 6.1. Every relay message below is one WebSocket text message holding one JSON object (section 1); the schemas are the `relay.*` messages in `schema/handshake.json`. A daemon keeps a control socket to every relay URL in its configuration, and the pairing string lists the same URLs (section 2.5); the app tries them in order, so relay instances share no state (RELAY-MULTI). On a client pipe, after `connected`, only binary messages cross the relay, copied untouched in both directions; a text message closes the pipe.

### 10.1 Relay authentication

`GET /v1/server` (the control socket) and `GET /v1/server/accept/{conn}` (the server side of one client pipe) run the same round (RELAY-AUTH):

1. Relay to daemon, `relay.challenge`: `{"nonce":"…"}`, 32 bytes from a cryptographic random source, fresh for every round, Base64 with padding (44 characters).
2. Daemon to relay, `relay.auth`: `{"server_id":"srv_…","pubkey":"…","sig":"…"}`; `pubkey` is the server's Ed25519 signing public key (32 bytes), `sig` the Ed25519 signature (64 bytes) over the signed bytes below, both Base64.
3. The relay accepts the round when `pubkey` is 32 bytes, `server_id` equals the section 2.2 derivation from `pubkey`, and `sig` verifies over the signed bytes of the nonce it sent; otherwise it closes the socket with code 1008 (policy violation, RFC 6455). Success has no message of its own.

Signed bytes: ASCII `relay/1` (`72656c61792f31`), one `0x00` byte, then the 32 nonce bytes: 40 bytes in all. The daemon signs only after checking that `nonce` decodes to exactly 32 bytes. The server signing key also signs device certificates (`device-cert/1`, section 2.4) and push requests (`push/1`, section 11); each prefix is distinct and ends at its `0x00` byte, which no prefix contains, so a relay that chooses the nonce cannot obtain a certificate or push signature. Proofs (`proof/1`, section 6.3) use the device's P-256 key. Vector: `relay.json` (section 8).

After the control round the relay sends `relay.client` `{"event":"client","conn":"c_…"}` (a relay connection id, section 1) on the control socket for each client waiting for that `server_id`. The daemon opens `GET /v1/server/accept/{conn}` for it; after that round succeeds the relay joins the socket to the client pipe, and the next messages are the binary Noise messages of section 3. An accept socket whose `conn` is not a client waiting for the authenticated `server_id` is closed with 4404.

### 10.2 Relay status messages

On `GET /v1/client/{server_id}` the relay sends `relay.status` `{"status":"waiting"}` once it has announced the client on the server's control socket, then `{"status":"connected"}` once the daemon's accept round succeeds; binary messages follow. When the server is over its fair-use allowance the relay limits the pipe's throughput and `connected` carries `"throttled":true` (RELAY-FAIRUSE). The member is additive: absent means not throttled, and apps ignore unknown members (section 7).

| Close code | Meaning |
|---|---|
| 4404 | Server offline: no control socket for `server_id` (sent within 2 s, F-03), or the daemon did not accept before the relay's waiting timeout. |
| 4429 | Rate limited: more than 20 connection attempts in one minute to one `server_id` from one IP address. |
| 4403 | Fair-use limit: reserved, never sent in version 1; over the allowance the relay throttles instead. |

On the control socket the relay may send `relay.usage` `{"event":"usage","used":…,"allowance":…}`: `used` is the server's relay traffic of the current month and `allowance` its limit, both in bytes; a message without `allowance` means there is no limit. The relay sends it once when the control socket is up, then at most every 5 minutes when the number changed, and at once when the allowance is crossed. A daemon that does not know the event ignores it (section 7).

## 11. Push gateway

Additions to SPEC 6.5 (PUSH-WIRE). Every request carries one JSON object (section 1) as its body, `DELETE /v1/registrations/{id}` included, with `ts` (Unix milliseconds) and `sig` (Base64). Vector: `push.json` (section 8).

### 11.1 Signed requests

Signed bytes: ASCII `push/1` (`707573682f31`), one `0x00` byte, then the fields below in order, each as a 4-byte big-endian length followed by its bytes. The first field is the request line: the method, one space and the path, so a signature never serves two endpoints. Strings are their UTF-8 bytes, `ttl` and `ts` 8-byte big-endian unsigned integers, keys, `device_cert` and `sealed` their raw bytes (the Base64 decoded).

| Endpoint | Signed by | Fields after the request line | Body |
|---|---|---|---|
| `POST /v1/registrations` | the device signing key (ECDSA P-256, SHA-256, DER) | `server_sign_key` (32 bytes), `device_cert` (305 bytes), `fcm_token`, `platform`, `ts` | as SPEC 6.5 |
| `POST /v1/push` | the server signing key (Ed25519) | `push_reg_id`, `kind`, `category`, `collapse`, `ttl`, `sealed` (empty for `withdraw`), `ts` | SPEC 6.5 plus `kind` (section 11.3) |
| `DELETE /v1/registrations/{id}` | `by`: `server`, the server signing key (Ed25519), or `device`, the device signing key (ECDSA P-256) | `by`, `ts` | `{"by":"server","ts":…,"sig":"…"}` |

The request line of a delete holds the id, for example `DELETE /v1/registrations/pr_01J0000000000000000000000G`. The server signing key also signs `device-cert/1` (section 2.4) and `relay/1` (section 10.1) bytes, and proofs (`proof/1`, section 6.3) use the device proof key, not the signing key; every prefix is distinct and ends at its `0x00` byte, so no signed bytes of one kind are signed bytes of another.

The gateway checks, in order:

1. `ts` is within 5 minutes (300,000 ms) of the gateway clock.
2. Replay: the gateway keeps SHA-256 of the signed bytes of every request it accepted for 10 minutes and rejects a request whose signed bytes it already accepted (a second ECDSA signature over the same bytes is a replay too). Senders sign every attempt afresh with a new `ts`, so a retry is never a replay; a retried push may arrive twice, and `collapse` makes the second replace the first.
3. `POST /v1/registrations`: `device_cert` verifies under `server_sign_key` (section 2.4) and `sig` under the certificate's signing key; otherwise `403`. The registration keeps both keys (`push_registrations`, SPEC 5.2).
4. `POST /v1/push`: `sig` verifies under the server key of registration `push_reg_id`; an unknown id or a bad signature gets `403` and nothing is sent (F-08 AC5).
5. `DELETE /v1/registrations/{id}`: `sig` verifies under the key of that registration that `by` names; otherwise `403`.

A request that breaks any other rule of this section (malformed body, `ts` outside the window, a replay, `sealed` over its cap, an unknown `kind` or `by`) gets `400` and changes nothing; it is not a reason to drop a registration.

### 11.2 Sealed payload

`sealed` is HPKE (RFC 9180) in base mode with DHKEM(X25519, HKDF-SHA256), HKDF-SHA256 and ChaCha20-Poly1305 (KEM `0x0020`, KDF `0x0001`, AEAD `0x0003`), sealed to the device's Noise public key (`devices.noise_pubkey`, section 2.3), one message per context (sequence number 0).

| Item | Value |
|---|---|
| info | ASCII `push/1` (`707573682f31`) |
| AAD | the 30-byte `server_id` (section 2.2) followed by the 32-byte device Noise public key: 62 bytes, binding the payload to one server and one device |
| plaintext | one JSON object (section 1) with exactly `title` (string), `body` (string) and `ids` (an object of id names to ids, for example `session_id` and `approval_id`; the app opens the screen they name and ignores unknown members); at most 2,048 bytes, the sender shortens `body` at a UTF-8 boundary until it fits |
| `sealed` | the 32-byte encapsulated key `enc`, then the ciphertext with its 16-byte tag: at most 2,096 bytes, Base64 in JSON |

Notification text travels only inside `sealed`; `category`, `collapse` and every other member in clear hold no prompt text, command text, file path or code (F-08 AC3). The gateway passes `push_reg_id`, `kind`, `category`, `collapse` and `sealed` to the device through FCM; the app finds the server from `push_reg_id`, rebuilds the AAD with its own Noise public key, and shows "A session needs your attention" when opening fails (SPEC 6.5).

The Go implementation is the standard library's `crypto/hpke` (Go 1.27); CryptoKit `HPKE` and Tink HPKE implement the same suite. `crypto/hpke` takes no caller-chosen ephemeral key, so the `sealed` of `push.json` is decrypt-only (section 8).

### 11.3 Withdraw

`kind` is an additive member of `POST /v1/push`: `alert` or `withdraw`; a request without it is an `alert`, and the signed bytes always carry the value in effect. `collapse` is the notification's collapse key, at most 64 ASCII characters; for category `approval` it is the approval id. The gateway uses `collapse` as the FCM collapse key, so a newer message replaces an undelivered one. A `withdraw` has no `sealed`; the app removes the shown notification whose collapse key equals `collapse`. When an approval is resolved, the daemon sends a `withdraw` with `collapse` = the approval id to every push registration of the member's devices (F-08 AC2). `ttl` (seconds) bounds delivery for both kinds, and every `POST /v1/push`, withdraws included, counts against the 120 per hour per device limit (`429`).

## 12. Control plane requests

Two requests to the hosted control plane (SPEC 6.5) are signed, in the form of section 11.1. Each carries one JSON object (section 1) as its body, with `ts` (Unix milliseconds) and `sig` (Base64). Vector: `control.json`.

Signed bytes: ASCII `control/1` (`636f6e74726f6c2f31`), one `0x00` byte, then the fields below in order, each as a 4-byte big-endian length followed by its bytes. The first field is the request line: the method, one space and the path, so a signature never serves two endpoints. Strings are their UTF-8 bytes, `ts` an 8-byte big-endian unsigned integer, `device_cert` its raw 305 bytes (the Base64 decoded).

| Endpoint | Signed by | Fields after the request line | Body |
|---|---|---|---|
| `POST /v1/wake` | the device signing key (ECDSA P-256, SHA-256, DER) | `server_id`, `device_cert` (305 bytes), `ts` | `{"server_id":"srv_…","device_cert":"…","ts":…,"sig":"…"}` |
| `POST /v1/server/report` | the server signing key (Ed25519) | `server_id`, `revoked`, `ts` | `{"server_id":"srv_…","revoked":[…],"ts":…,"sig":"…"}` |

The signed field `revoked` is the device ids of the body's `revoked` array, joined with `,` in the order of the body; for an empty array it is empty (length 0). A report answers `200 {"plan":"…","subscription":"…"}`, where `subscription` is `active` or `past_due`. The answer may also have `projects_max`, a whole number of at least 1: how many active projects the plan allows. Without it there is no limit.

The prefix `control/1` differs from `device-cert/1`, `relay/1`, `push/1` and `proof/1`, and each ends at its `0x00` byte, so `control/1` bytes are never bytes of another kind.

The rules for `ts` and replay are those of section 11.1: `ts` is within 5 minutes (300,000 ms) of the control plane's clock; the control plane keeps SHA-256 of the signed bytes of every request it accepted for 10 minutes and refuses a request whose signed bytes it already accepted; senders sign every attempt afresh with a new `ts`. Unlike section 11.1, every failed check gets the same `403` with the same body and changes nothing: `ts` outside the window, a replay, an unknown `server_id`, a certificate that does not verify under that server's key, a signature that does not verify. The answer does not say which check failed. A malformed body (not one JSON object of the form above, a missing or unknown member, a wrong type, bad Base64) gets `400`.

`control.json` has the form below. The server signing key comes from label `<case>/server_sign` and `server_id` derives from it (section 2.2); `ts` is the `server_time` constant of section 8. `signed` is the bytes above, `sig` the signature over them and `request` the JSON body.

```
{"vectors":[{"name": …, "endpoint": string, "server_sign_public": hex, "server_id": "srv_…",
  "sign_public": hex, "device_cert": hex, "revoked": [string],
  "ts": integer, "signed": hex, "sig": hex, "request": string}]}
```

A case has only the members its endpoint uses; `revoked` is present in every report, also when empty. Cases, in file order:

| `name` | `endpoint` | `sig` by | Other members |
|---|---|---|---|
| `wake` | `POST /v1/wake` | `wake/sign` (P-256) | `sign_public`; `device_cert`, the section 2.4 certificate of the device id constant with the keys of labels `wake/server_sign`, `wake/noise`, `wake/sign`, `wake/proof` |
| `report` | `POST /v1/server/report` | `report/server_sign` (Ed25519) | `revoked` empty |
| `report_revoked` | `POST /v1/server/report` | `report_revoked/server_sign` (Ed25519) | `revoked`: `01J0000000000000000000000A`, `01J0000000000000000000000B` |

As for `push.json`, Ed25519 cases are reproduced byte-exact; for the P-256 case implementations rebuild `signed` byte-exact and verify `sig` against `sign_public`.
