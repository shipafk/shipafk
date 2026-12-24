# Install on Linux

This page installs {{name}} for your own user on a Linux machine and lists the commands that manage it.

## Before you start

- A 64-bit Intel or ARM machine (amd64 or arm64) with systemd.
- A normal user account. The installer refuses to run as root.
- `curl`, `tar` and `mktemp`.
- Git 2.40 or newer. Some distributions ship an older one; [`{{cli}} doctor`](troubleshooting.md#git) prints the command that upgrades it.

## Install

1. Run the installer as the user whose projects you want to work on.

```sh
curl --proto '=https' --tlsv1.2 -fsSL https://github.com/{{cli}}/{{cli}}/releases/latest/download/install.sh | sh
```

It prints:

```text
Installed {{cli}} and {{daemon}} in /home/you/.local/bin
Service {{cli}}.service registered and started; waiting for {{name}} to answer
{{name}} is running.

Next step: pair your first device with
  {{cli}} pair
```

The installer downloads the release, checks its Ed25519 signature and only then unpacks it. If the check fails, it prints `Signature check failed` and installs nothing.

If `/home/you/.local/bin` is not on your `PATH`, one more line appears before the next step:

```text
Add /home/you/.local/bin to your PATH to run {{cli}} from any shell.
```

2. The installer turns on lingering, so the server keeps running after you log out and starts at boot. If it cannot, the install stops with an error that holds this command. Run it, then run the installer again.

```sh
sudo loginctl enable-linger "$USER"
```

It prints nothing when it works.

3. Check that it runs.

```sh
{{cli}} status
```

It prints:

```text
{{name}} 1.0.0 (linux/amd64)   server srv_k3f9…   name studio
link     relay wss://relay.example.com
agent    none
sessions none                         devices 0 paired, 0 online
```

4. [Pair your phone](pairing.md).

## Settings at install time

Arguments after `sh -s --` are passed to `{{cli}} install`.

```sh
curl --proto '=https' --tlsv1.2 -fsSL https://github.com/{{cli}}/{{cli}}/releases/latest/download/install.sh | sh -s -- --workspace-root /srv/work
```

It prints the same lines as a plain install.

You can also run `{{cli}} install` again at any time. It keeps your settings, keys and paired devices, changes only what you name, and restarts the service. Restarting ends open shell terminals.

### All install flags

| Flag | Meaning |
|---|---|
| `--workspace-root DIR` | Folder that new projects live in. The default is `workspaces` in your home folder. |
| `--relay URL` | Relay to use, `ws://` or `wss://`. See [Run your own relay](self-host-relay.md). |
| `--direct-domain HOST` | Accept direct connections on this name. See [Direct connection](direct-connection.md). |
| `--tls-cert FILE` | Certificate file for direct connections. Needs `--tls-key`. |
| `--tls-key FILE` | Private key file for direct connections. Needs `--tls-cert`. |
| `--behind-proxy` | Serve plain HTTP on localhost for a reverse proxy. |
| `--behind-proxy-port PORT` | Localhost port for `--behind-proxy`, 8443 by default. Given alone it changes only the port. |
| `--force-root` | Install although the user is root. |

The four flags `--direct-domain`, `--tls-cert`, `--tls-key` and `--behind-proxy` work as one setting. Giving any of them replaces the whole direct setup with what you gave.

## Where things are

| What | Path |
|---|---|
| Programs | `~/.local/bin/{{cli}}` and `~/.local/bin/{{daemon}}` |
| Data folder | `~/.local/share/{{cli}}`, or `$XDG_DATA_HOME/{{cli}}` |
| Settings | `config.json` in the data folder |
| Log | `logs/{{daemon}}.log` in the data folder |
| Service | the systemd user unit `{{cli}}.service` |

## Update

Look for a newer version without changing anything.

```sh
{{cli}} update --check
```

It prints one of these:

```text
{{name}} 1.0.0 is up to date.
```

```text
{{name}} 1.0.0 is installed, 1.1.0 is available. Install it with: {{cli}} update
```

Install the newer version.

```sh
{{cli}} update
```

It prints:

```text
Updating {{name}} from 1.0.0 to 1.1.0.
The daemon restarts once the new version is verified. Follow it with: {{cli}} status
```

When agent sessions are running, the first line also says how many are parked and resumed. When there is nothing newer, the command prints `{{cli}}: the daemon answered: No newer version is available.`

The server also looks for a new version once a day. To turn that off, set `"update_check": false` in `config.json` and run `{{cli}} install`.

## Integrations

List the integrations the server offers.

```sh
{{cli}} integration list
```

It prints a table. The rows depend on your version.

```text
ID      NAME        CATEGORY  INSTALL
acme    Acme Cloud  cloud     yes
```

After you add or change a manifest folder, read the folders again without a restart.

```sh
{{cli}} integration reload
```

It prints the number loaded, then the same table.

```text
Reloaded: 1 integration(s) loaded.
ID      NAME        CATEGORY  INSTALL
acme    Acme Cloud  cloud     yes
```

Check a manifest folder before you add it. This works without a running server.

```sh
{{cli}} integration validate ./acme
```

It prints nothing when the manifest is valid. Otherwise it prints one line per mistake and exits with status 1. [Adding an integration](integrations.md) describes the file.

## Uninstall

Remove the service and the programs, and keep your keys, database, settings and logs.

```sh
{{cli}} uninstall --keep-data
```

It prints:

```text
Service {{cli}}.service stopped and removed
Binaries removed from /home/you/.local/bin
Data kept in /home/you/.local/share/{{cli}}
```

To remove the data folder as well, leave the flag out. This cannot be undone: the server keys are gone and every device has to be paired again.

```sh
{{cli}} uninstall
```

It prints:

```text
Service {{cli}}.service stopped and removed
Binaries removed from /home/you/.local/bin
Data removed from /home/you/.local/share/{{cli}}
```

Neither form touches your workspace folder or projects you added from elsewhere. Lingering stays on.

## Other commands

| Command | Described in |
|---|---|
| `{{cli}} pair` | [Pair a device](pairing.md) |
| `{{cli}} doctor`, `{{cli}} logs` | [Troubleshooting](troubleshooting.md) |
| `{{cli}} owner transfer`, `{{cli}} audit export` | [Security and trust](security.md) |

`{{cli}} help` lists the commands, `{{cli}} --version` prints the version, and `--help` after a command shows its flags. There is also a `hook` command, which coding agents call by themselves. You do not run it.
