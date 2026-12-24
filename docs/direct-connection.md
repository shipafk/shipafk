# Direct connection

If your server has a public address, the app can connect to it directly and use a relay only as a fallback.

## Before you start

- A domain name that points to your server.
- A way in from the internet to port 443, or a reverse proxy that has one.

The app tries the direct address first and then the relay. The session is encrypted the same way on both paths, so a wrongly issued certificate cannot be used to pose as your server. A direct connection does show your server's address to the network, and anyone can reach the port. Unpaired devices are refused.

Choose one of three setups. The address is written into the pairing code only when you give `--direct-domain`, so give it in all three.

## Automatic certificate

The server gets a certificate from Let's Encrypt and listens on port 443. By using this you accept the terms of Let's Encrypt.

1. Linux only: allow your user to use port 443. macOS and Windows users skip this.

```sh
echo 'net.ipv4.ip_unprivileged_port_start=443' | sudo tee /etc/sysctl.d/50-{{cli}}.conf && sudo sysctl --system
```

It prints the line and then the settings files it applies.

2. Turn on direct connections.

```sh
{{cli}} install --direct-domain server.example.com
```

It prints the same lines as [an install](install-linux.md#install).

3. Check the port from another machine. The first request can take a moment, while the certificate is issued.

```sh
curl -s -o /dev/null -w '%{http_code}\n' https://server.example.com/
```

It prints:

```text
404
```

4. [Pair your devices again](pairing.md#after-you-change-the-address-of-the-server).

## Your own certificate

1. On Linux, allow port 443 as above.
2. Give the certificate and key files.

```sh
{{cli}} install --direct-domain server.example.com --tls-cert /etc/ssl/server.crt --tls-key /etc/ssl/server.key
```

It prints the same lines as an install. Your user must be able to read both files. The server notices a renewed certificate within about a minute.

3. Check the port and pair again, as above.

## Behind a reverse proxy

The proxy holds the certificate, and the server listens with plain HTTP on `127.0.0.1` only.

1. Turn it on.

```sh
{{cli}} install --behind-proxy --direct-domain server.example.com
```

It prints the same lines as an install. The port is 8443. Change it with `--behind-proxy-port`.

2. Point the proxy at it. The proxy must pass WebSocket connections through. With Caddy:

```text
server.example.com {
    reverse_proxy 127.0.0.1:8443
}
```

3. Check the address and pair again, as above.

## Change or turn off

The direct flags replace each other as a whole: what you do not name is cleared. The command keeps the direct setup when you give none of them. To turn direct connections off, remove `direct_domain`, `tls_cert_file`, `tls_key_file` and `behind_proxy` from `config.json` and run `{{cli}} install`.

## If it does not work

If the server cannot open the port, it does not start. `{{cli}} logs` says why. On Linux, `{{cli}} doctor` also [checks the port](troubleshooting.md#direct-port-443). If the certificate is bad or the address cannot be reached, the app uses the relay.
