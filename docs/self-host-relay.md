# Run your own relay

A relay passes encrypted traffic between your app and a server behind a router, and you can run one yourself.

## Before you start

- A machine that your server and your phone can both reach, with a domain name.
- A reverse proxy that holds a TLS certificate for that name. The relay itself speaks plain HTTP and WebSocket, and the apps need `wss://`.
- Go, in the version that `go.mod` names, to build the program.

The relay keeps no database and cannot read what passes through it.

**Anyone who knows its address can use it.** It has no list of allowed servers. A server only has to prove that it owns its own key.

## Set it up

1. Build the program from the source.

```sh
git clone https://github.com/{{cli}}/{{cli}}.git && cd {{cli}} && go build -o {{relay}} ./cmd/relay
```

Git prints its clone progress. The build prints nothing when it works, apart from any module downloads.

2. Start it on localhost.

```sh
./{{relay}} -listen 127.0.0.1:8080 -free-gb 0 -client-ip-header X-Forwarded-For
```

It prints:

```text
time=2026-01-01T12:00:00.000Z level=INFO msg="relay: listening" addr=127.0.0.1:8080
```

Keep it running with your service manager.

3. Point your reverse proxy at it. The proxy must pass WebSocket connections through. With Caddy, the whole configuration is:

```text
relay.example.com {
    reverse_proxy 127.0.0.1:8080
}
```

4. Check it from another machine.

```sh
curl https://relay.example.com/healthz
```

It prints:

```text
ok
```

5. On your server, switch to the new relay.

```sh
{{cli}} install --relay wss://relay.example.com
```

It prints the same lines as [an install](install-linux.md#install).

6. Check it.

```sh
{{cli}} doctor
```

The `relay` line should read:

```text
ok    relay        relay.example.com answers /healthz
```

7. [Pair your devices again](pairing.md#after-you-change-the-address-of-the-server). A paired device still uses the old relay.

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `-listen address` | none, required | Address to serve on, for example `:8080`. |
| `-free-gb GB` | 5 | Traffic per server and month, both directions, before it is slowed down. 0 never slows down. 1 GB is 10^9 bytes. |
| `-throttle-kbps kbit/s` | 256 | Speed shared by all connections of a server that is over its amount. 0 never slows down. |
| `-client-ip-header header` | empty | Header in which your proxy passes the client's address. |
| `-control-url URL` | empty | Where to report usage. It is for the hosted service and needs the `RELAY_TOKEN` variable. Leave it unset. |

Set `-client-ip-header` only when a proxy you control sets that header. Without it, behind a proxy, all clients count as one address. With it, but no proxy, a client can claim any address.

The relay allows 20 connection attempts per minute from one IP address to one server. Traffic counts are kept in memory and start again at zero after a restart.

## More than one relay

`relay_url` in `config.json` can also be a list of up to 8 addresses. The app tries them in order, and the relays need no connection to each other.

```json
"relay_url": ["wss://relay.example.com", "wss://relay2.example.com"]
```

Run `{{cli}} install` to restart the server, then pair again. `{{cli}} status` and `{{cli}} doctor` show only the first address, and `{{cli}} install --relay` replaces only the first.
