# Server status

This page shows how to check that your server is healthy, from the app or on the server.

## In the app

The status screen is for the Owner and Admins. Open your list of servers and tap the server you are using.

It shows:

- CPU, memory and disk use, and how long the machine has been up;
- the server's version, the coding agent's version, and whether an [update](updates.md) is available;
- whether your device is connected through a relay or directly;
- running sessions, terminals, services and containers. Only containers that {{name}} started are counted;
- relay traffic used this month, when the relay reports it;
- for a [hosted workspace](hosted.md), its plan.

A value the server cannot read is shown as `Unavailable`. The others still load. If the machine's uptime cannot be read, the uptime is that of {{name}}.

Other roles see that `Server status and updates need the Admin role.`

## Warnings

These warnings need the `teams` feature. See [Turn on team management](teams.md#turn-on-team-management). They go to the Owner and Admins.

| Warning | Starts when | Ends when |
|---|---|---|
| Low disk space | less than 10 percent or less than 2 GiB is free | more than 12 percent and more than 3 GiB is free |
| Low memory | less than 1 GiB is available for 5 minutes | at least 1 GiB is available for 5 minutes |

For low disk space the app shows a banner that starts `<server> is low on disk space.` The server also sends a notification, `Low disk space` with `The server is low on disk space.`, at most once a day. It counts as a `Failed` [notification](notifications.md).

For low memory the app shows `<server> is low on memory. New sessions are refused when less than 1 GiB is available.` A session that cannot start says why:

```text
No new session can start: 3 of 8 sessions are running, and 600 MiB of memory is free where a new session needs 1024 MiB.
```

The numbers are those of your server.

## On the server

```sh
{{cli}} status
```

It prints:

```text
{{name}} 1.0.0 (linux/amd64)   server srv_k3f9…   name studio
link     relay wss://relay.example.com
agent    none
sessions none                         devices 2 paired, 1 online
```

The `link` line shows the relay from your settings. It does not say whether the connection to it is up. The `agent` and `sessions` lines read `none`, also when sessions are running. Use the app to see those.

If the server does not run, it prints `{{name}} is not running. Start it with:` and the command.

For a check of the whole setup, with a fix for each failure, run the doctor.

```sh
{{cli}} doctor
```

It prints one line per check. See [Troubleshooting](troubleshooting.md), which also shows how to read the log. The doctor's disk limits differ from the warnings above: it fails under 1 GiB free and warns under 10 percent.
