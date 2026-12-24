# Pair a device

Pairing gives one phone or Mac the keys it needs to reach your server, using a code that works once.

## Before you start

[Install the server](install-linux.md) and the {{name}} app. Do this where nobody else can see your screen: whoever scans the code first gets in, and on a new server that person becomes the owner.

## Pair

1. On the server, ask for a code.

```sh
{{cli}} pair
```

It prints:

```text
Scan this code in the {{name}} app, or paste the pairing string below.
Pairing makes this device the owner of the server.

<the QR code>

{{cli}}://pair?token=…&noise=…&sign=…&name=studio&relay=wss%3A%2F%2Frelay.example.com

Server fingerprint: srv_k3f9
Valid once, until 14:32:10. Run {{cli}} pair again for a new code.
```

2. In the app, scan the QR code. If the camera is off or you are reading this on the same device, paste the pairing string instead. The command takes no flags.

3. Compare the fingerprint in the app with `Server fingerprint` in the terminal. If they differ, stop.

4. Give the device a name and confirm.

## Rules for the code

- It works for 5 minutes and only once.
- After 5 wrong attempts it stops working.
- On a server without an owner, a new `{{cli}} pair` cancels the earlier unused code.
- The pairing string holds the secret. Do not paste it into chats or tickets.

## Add another device

Run `{{cli}} pair` again. Once the server has an owner, the second line reads:

```text
Pairing adds this device to the owner.
```

The new device belongs to the same person and has the same rights. You can also add a device from a paired one in the app. One person can have at most 10 devices.

A code from `{{cli}} pair` is never for another person. To give someone else access, invite them as a member in the app.

## Remove a device

Revoke it from the list of devices in the app, on another paired device. Its connections close at once and it shows "Access removed".

There is no command that revokes a device. If you lost your only phone, run `{{cli}} pair`, pair a new one, and revoke the lost one from it.

## After you change the address of the server

A device keeps the relay and direct addresses from the moment it was paired. After you change them with `{{cli}} install`, remove the server in the app and pair again.

## If pairing fails

See [pairing errors](troubleshooting.md#pairing-errors).
