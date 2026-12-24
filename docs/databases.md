# Databases and the write lock

{{name}} runs local PostgreSQL and MySQL databases in containers, and connects to remote ones that you save.

## 1. Turn the feature on

Add `"db"` to the `features` list in the server's `config.json`, then restart the server. Local databases also need Docker or Podman on the server.

## 2. Add a local database

Add it under `databases` in [the project file](project-file.md):

```json
{
  "databases": [
    {
      "id": "main",
      "engine": "postgres",
      "env": {
        "DATABASE_URL": "postgres://{user}:{password}@127.0.0.1:{port}/{database}"
      }
    }
  ]
}
```

The server uses Docker, or Podman when Docker is not installed. The container is named `{{cli}}-<project id>-<database id>`, is reachable only on `127.0.0.1` and may use 1 GiB of memory. Its data is in a volume of the same name, which the server never deletes. The user and database are both `app`, and the password is random and stored by the server.

If the port is taken, the next free one is used.

## 3. Start it

Open the project, then **Databases**, and choose Start. The database also starts when a session, task or service of the project starts. It stops after 30 minutes without use.

Sessions, tasks and services get the variables in `env`. `{user}`, `{password}`, `{port}` and `{database}` are filled in, escaped for use in a URL. A variable name holds letters, digits and `_`, does not start with a digit, and cannot start with the product's own prefix. A value set by an env file wins over one from the database.

If no container runtime is found, you see:

```text
No container runtime answers on this server. Set up the containers integration (Docker or Podman).
```

## 4. Save a remote connection

Choose **Add connection**, then **Test connection**. Members and higher can add, change and delete connections. Give the host as a name or an address only.

| SSL mode | What it does |
| --- | --- |
| `require` (default) | Encrypts, but does not check the server's certificate. |
| `verify-full` | Encrypts and checks the certificate against the system's trusted ones. |
| `disable` | No encryption. Allowed for a private address only. |

Changing the host or port asks for the password again.

## 5. Run a query

Viewers and higher can browse and query. Enter a statement and choose **Run**. A result holds up to 1,000 rows or 2 MiB, long cells are cut, and a query is cancelled after 60 seconds.

## 6. Know what the write lock does

A remote connection is read-only until it is unlocked. A viewer is read-only on every connection, local ones too. Members and higher can write to local databases.

While locked, the database screen of the app:

- Takes one statement only, starting with `select`, `with`, `show`, `explain`, `describe`, `table` or `values`.
- Refuses words that write or change permissions, such as `insert`, `update`, `delete`, `drop` or `grant`, and a list of risky functions.
- Runs the statement in a read-only database session and rolls it back.

A refused statement shows:

```text
This connection is read-only, and this statement is not clearly a single read.
```

The write lock does **not**:

- Apply to agent sessions, terminals, actions or anything else that holds the database password. It covers only the app's database screen.
- Guarantee that nothing has an effect. The statement check is not a full SQL parser, and a function can do things that a read-only session allows.
- Limit what can be read.

To protect real data, save the connection with a database user that can only read. The database then enforces it.

## 7. Allow writes for a short time

An admin or the owner can choose **Allow writes** and confirm on their device. It lasts 15 minutes, for that member and that connection. It ends early when the server restarts, the connection changes or the device is revoked. Writes stop 15 seconds before the end, and a statement still running is cancelled. The unlock and each statement run under it are recorded in the audit log.

## 8. Export or import a local database

Members and higher can export a running local database to a new `.sql` file inside the project, or import one of at most 2 GiB. A PostgreSQL import runs in one transaction and stops at the first error. MySQL cannot undo an import, so a failed one may leave the database partly changed.
