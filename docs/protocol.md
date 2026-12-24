# Protocol overview

The app and the server speak an encrypted, multiplexed protocol over WebSocket, summarised here.

The full and binding text is [PROTOCOL.md](https://github.com/{{cli}}/{{cli}}/blob/main/protocol/PROTOCOL.md) in the source. The message schemas are next to it in `protocol/schema`, and shared test vectors in `protocol/vectors`.

## Keys and ids

| Item | Algorithm |
|---|---|
| Server signing key | Ed25519 |
| Server and device session keys | X25519 |
| Device signing and proof keys | ECDSA P-256 with SHA-256 |

The server id is `srv_` followed by the lowercase base32 of the first 16 bytes of SHA-256 of the server's signing key. Its first 8 characters are the fingerprint you see when pairing. At pairing the server issues a device certificate, a fixed 305-byte record of the device's public keys signed by the server.

## Pairing string

```text
{{cli}}://pair?token=…&noise=…&sign=…&name=…&relay=…&direct=…
```

It carries the one-time token, the two public keys of the server, its name, and at least one relay or direct address. It is at most 1,024 bytes.

## Connecting

1. The app opens a WebSocket to the server, directly or through a relay.
2. The two run a `Noise_IK_25519_ChaChaPoly_SHA256` handshake. The prologue is `{{cli}}/1` followed by the server id.
3. The app sends its device id, or a pairing token on the first connection.
4. The server accepts, or rejects with one code and closes.

| Reject code | Meaning |
|---|---|
| `device_unknown` | the device is not paired |
| `device_revoked` | the device was revoked |
| `pair_token_invalid` | unknown invite or wrong secret |
| `pair_token_expired` | the invite expired, was used, or had 5 failed attempts |
| `protocol_unsupported` | the app and server versions are more than one apart |

Each side supports the current protocol version and the one before it.

## Frames

Every WebSocket message is one binary Noise message holding one frame: 1 byte of type, 4 bytes of channel id, then up to 65,514 bytes.

| Type | Frame |
|---|---|
| `0x01` | OPEN |
| `0x02` | DATA |
| `0x03` | WINDOW |
| `0x04` | CLOSE |
| `0x05` | RESET |
| `0x06` | PING |
| `0x07` | PONG |

Channel 0 carries JSON-RPC 2.0. Other channels carry terminals, uploads, downloads, logs, larger content and tunnels, each announced by an earlier call. The app opens odd channel ids and the server even ones. Each data channel starts with 262,144 bytes of credit in each direction, returned with WINDOW as data is consumed, so one large download does not stall a terminal. After 20 seconds of silence a side sends PING, and after 45 seconds it closes the connection.

## Relay

The server keeps a control connection open to each of its relays and proves its identity by signing a random number from the relay. When an app asks for that server id, the relay tells the server, the server opens a matching connection, and the relay copies the encrypted messages between the two.
