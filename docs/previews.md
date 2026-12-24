# Previews of your dev server

A preview shows a web server that runs on your {{name}} server in the app, without opening that server to the internet.

## 1. Turn the feature on

Add `"preview"` to the `features` list in the server's `config.json`, then restart the server.

## 2. Start the dev server

Start it as a [service or task](actions.md), or from a terminal or session of the project. Use a port from 1024 up.

## 3. Open the preview

In the app, open **Previews** and choose the port. Anyone with the viewer role or higher can do this. The page is shown at `http://127.0.0.1:<port>`. The port on your device can differ from the one on the server if that one is taken. On macOS, **Open in browser** opens it in your browser, and the link works until you quit the app.

The connection goes through your encrypted link to the server, and carries the bytes of each connection as they are.

## 4. Set the host setting of your framework

Your dev server sees requests for `127.0.0.1`. Some frameworks need to be told to accept that.

### Vite

No setting is needed. Vite's [server.allowedHosts](https://vite.dev/config/server-options#server-allowedhosts) documentation says that `localhost` and all IP addresses are allowed by default.

### Next.js

Next.js allows `localhost` and the host name it was started with. Add `127.0.0.1` with [allowedDevOrigins](https://nextjs.org/docs/app/api-reference/config/next-config-js/allowedDevOrigins) in `next.config.js`:

```js
module.exports = {
  allowedDevOrigins: ['127.0.0.1'],
}
```

### webpack

With [devServer.allowedHosts](https://webpack.js.org/configuration/dev-server/) set to `'auto'`, the dev server allows `localhost` and the value of `devServer.host`. Set the host to `127.0.0.1`:

```js
module.exports = {
  devServer: {
    host: '127.0.0.1',
    allowedHosts: 'auto',
  },
}
```

### Django

With `DEBUG = True` and an empty [ALLOWED_HOSTS](https://docs.djangoproject.com/en/stable/ref/settings/#allowed-hosts), Django accepts `127.0.0.1`, so no setting is needed. If your list is not empty, add it:

```python
ALLOWED_HOSTS = ["127.0.0.1"]
```

## 5. If a port is not listed

A port is listed only when a process of the project holds it on `127.0.0.1`, `::1` or all addresses, and no process from outside the project is seen listening on the same port there. This also applies to ports declared in the project file. These are not listed:

- Servers published by a container that an action started.
- Processes that can no longer be linked to a terminal of the project.
- Ports below 1024.
- The ports of the server program itself and of the project's local databases.

## Messages

| Message | What to do |
| --- | --- |
| `Nothing is listening on 3000.` | Start the dev server. The app offers **Start service**. |
| `Too many previews are open. Close one and try again.` | A device can have 64 connections open, and the server 256. |

A connection with no traffic for 10 minutes is closed.
