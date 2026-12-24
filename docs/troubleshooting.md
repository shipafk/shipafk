# Troubleshooting

Start with the doctor command, which checks the machine and prints a fix for each failure.

## Run the checks

```sh
{{cli}} doctor
```

On a healthy Linux server it prints:

```text
ok    git          git 2.51.0
ok    service      {{cli}}.service is installed and running
ok    linger       lingering is on for you
ok    master key   master key readable
ok    key files    both server key files are present and owner-only
ok    database     {{cli}}.db at migration version 1
ok    daemon       answering on its control endpoint, version 1.0.0
ok    disk         41.2 GiB free of 74.8 GiB (55%) on the volume holding /home/you/.local/share/{{cli}}
ok    config       config.json parses
ok    relay        relay.example.com answers /healthz
ok    clock        within 0s of the relay's clock
ok    direct port 443  nothing to check

All 12 checks passed.
```

macOS and Windows have no `linger` check. A line starts with `ok`, `warn` or `fail`, and a `fix:` line under it gives the command to run. The command takes no flags. It changes nothing. It exits with status 1 when a check failed, and with 0 when there are only warnings. It does not check for a coding agent.

## Read the log

```sh
{{cli}} logs --lines 50
```

It prints the last 50 lines of the server's log, one JSON object per line. Without `--lines` it prints 10. `-n` is short for `--lines`.

```sh
{{cli}} logs --follow
```

It prints the last lines and then each new one until you press Ctrl-C. `-f` is short for `--follow`.

If there is no log yet, it prints `{{cli}}: no daemon log yet at` and the path.

## Doctor checks

### git

Git is missing, does not run, or is older than 2.40. The message names the version found and the version needed. Run the command after `fix:`. It depends on your system, for example `brew install git` on macOS.

### service

The service is not installed, not running, or its state cannot be read. If it is not installed, run `{{cli}} install`. If it is not running, run the start command after `fix:`, then read `{{cli}} logs`.

### linger

Linux only. `lingering is off` means the server stops when you log out and does not start at boot. Run:

```sh
sudo loginctl enable-linger "$USER"
```

It prints nothing when it works. A warning means the state could not be read.

### master key

The key that protects the server keys cannot be read or is missing.

- On macOS, unlock your login keychain. The fix line has the command. If the item is gone, restore it from a keychain backup.
- On Linux and Windows, restore the file `master.key` from a backup, or correct who can read it.
- A warning before the first install is normal.

Without the master key the server keys cannot be opened. If you have no backup, the way back is `{{cli}} uninstall` followed by a new install, which [deletes all data](install-linux.md#uninstall), and pairing again.

### key files

A key file is missing, or the files can be read by other users. Run the `chmod` command after `fix:`, or restore the missing file from a backup. The server does not start with only one of the two key files.

### database

The database cannot be read, is damaged, or can be read by other users. Run the fix, or restore it from a backup. Copies made before upgrades sit next to it, with `.bak-` and a version number in the name. A warning that it does not exist yet is normal before the first start.

### daemon

The server does not answer on this machine. Run the start command after `fix:`, then look at `{{cli}} logs`.

### disk

The check fails under 1 GiB free and warns under 10 percent free. Delete files you no longer need on that volume.

### config

`config.json` is not valid JSON, has a key the server does not know, or has a value out of range. Correct the file, then run `{{cli}} install`. A warning that it does not exist means the defaults apply.

### relay

This machine cannot reach the relay, or the relay answers with an error. Check the network, firewall and DNS, and that `relay_url` names a running relay. Only the first relay in a list is checked.

### clock

The machine's clock is more than 5 minutes off the relay's. Turn on network time with the command after `fix:`. A warning means the relay gave no time, so look at the `relay` line first.

### direct port 443

Linux only, and only when direct connections with a certificate are set up. A warning means your user may not use port 443. See [Direct connection](direct-connection.md#automatic-certificate). The fix line also offers `setcap`. An update replaces the program and removes what `setcap` gave it, so the `sysctl` setting lasts longer.

## Command messages

| Message | What to do |
|---|---|
| `{{name}} is not running. Start it with:` | Run the command in the message. |
| `the daemon answered:` | The server refused. The rest of the line says why. |
| `cannot reach the daemon:` | Run `{{cli}} doctor` and `{{cli}} logs`. |
| `platform: refusing to run as root` | Install as a normal user. `--force-root` overrides this. |

`{{cli}} status` shows the relay address from your settings. It does not say whether the connection to the relay is up, and its `agent` and `sessions` lines read `none`.

## Pairing errors

### This pairing code expired

"This pairing code expired. Codes last 5 minutes." The code is older than 5 minutes, was already used, or had 5 wrong attempts. Run `{{cli}} pair` and use the new code.

### This pairing code was already used

"This pairing code was already used. Each code works once." The server does not know this code. A newer `{{cli}} pair` on a new server may have replaced it, or it belongs to another server. Run `{{cli}} pair` again.

### The server is not reachable

"… is not reachable. The relay answered, but the server did not. Check that it is running." On the server, run `{{cli}} doctor`.

### Pairing did not finish

"Pairing did not finish. The connection to … dropped." Check the network on both sides and try again. If it keeps failing, run `{{cli}} doctor` on the server, check the relay address, and check that the app and server are up to date. An app that is newer than the server can end this way, so run `{{cli}} update`.

### A different app version is needed

"… needs a different app version." Update the app, then pair again.

### The camera is off

"Camera access is off." Allow the camera in your settings, or paste the pairing string.

### The pasted text does nothing

The app ignores text that is not a pairing string. Copy the whole line that starts with `{{cli}}://pair?`.

### The command shows no code

| After `the daemon answered:` | Meaning |
|---|---|
| `invite: limit reached` | You already have 10 devices. Revoke one in the app. |
| `member: the pairing string needs a relay or a direct endpoint` | `config.json` names neither. Set `relay_url` or `direct_domain`. |
| `member: the pairing string is longer than 1,024 bytes` | Use fewer or shorter relay addresses. |

`the pairing string cannot be shown as a QR code` means the string is too long for the code. Shorten the list of relays.
