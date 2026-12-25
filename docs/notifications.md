# Notifications

Your server notifies your phone or Mac when something needs you, with text that only your device can read.

## Why we cannot read the text

1. When you pair, your device creates its own keys. The private keys stay on it.
2. Your server encrypts the title, the text and the ids of each notification to your device's key.
3. Our push gateway passes the encrypted block to Google's messaging service, and for Apple devices on to Apple's.
4. Your device decrypts it and shows it.

The gateway has no key that opens the block. It can see the device's messaging token, the kind of notification, an id that lets a newer notification replace an older one, how long it is valid and when it was sent. See the [privacy policy](/privacy).

If your device cannot open a notification, it shows only `A session needs your attention`.

## Turn them on

1. Allow notifications when the app asks. If you said no, turn on Allow Notifications for the app in your device's settings.
2. In the app, open the notification settings and pick the kinds you want. The choices apply to that device only and are stored on your server.

## What you are told

For a session or a landing the title is the session's name, and for an action it is the action's name. These go to the devices of the member who started the session or action. The low disk space warning goes to the Owner and Admins.

| Setting | Text |
|---|---|
| Approvals | `Bash needs your approval in api.`, `The agent has a question in api.` or `A conflict resolution needs your approval in api.` |
| Needs your input | `The agent is waiting for you in api.` |
| Finished | `The turn finished in api.`, `The session ended in api.`, `The work landed in api.`, `The checks failed while landing in api.` or `A landing needs your attention in api.` |
| Failed | `A turn failed in api.`, `The session failed in api.` or `The server is low on disk space.` |
| Actions | `The action succeeded in api.`, `The action failed in api.` or `The action was cancelled in api.` |
| Agent sign-in | `Sign-in expires soon`, with the date |

`Bash` and `api` stand for the tool and the project.

**The `Landing` and `Members` switches have no effect today.** News about landings arrives under `Finished` and `Approvals`, and the server sends nothing about members.

You get no notification while a device of yours is viewing that session or action. A turn that ends within 10 seconds of your prompt sends nothing.

When an approval is answered, its notification is removed from all your devices. If the gateway cannot be reached, the server tries again for up to 10 minutes. The approval is still there when you open the app.

## Quiet hours

1. In the notification settings, turn on quiet hours.
2. Set the start and end time.

- Quiet hours silence everything **except approvals**. To silence approvals too, turn the `Approvals` setting off.
- The times use the time zone in your device's notification settings, or the server's if none is set.
- A window can run over midnight, for example from 22:00 to 07:00. A start equal to the end means no quiet hours.
- A notification held back by quiet hours is not sent later.

## Buttons on notifications

The settings have a switch for `Allow once` and `Deny` buttons on approval notifications. The apps do not add these buttons yet. Tap the notification to answer in the app.
