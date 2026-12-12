-- Migration 1: every table of the daemon database (SPEC 5.1).

CREATE TABLE meta (
  key   TEXT PRIMARY KEY,           -- schema_version, server_id, server_name, created_at
  value TEXT NOT NULL
);

CREATE TABLE members (
  id           TEXT PRIMARY KEY,
  display_name TEXT NOT NULL CHECK (length(display_name) BETWEEN 1 AND 64),
  role         TEXT NOT NULL CHECK (role IN ('owner','admin','member','viewer')),
  git_name     TEXT,
  git_email    TEXT,
  created_at   INTEGER NOT NULL,
  removed_at   INTEGER
);
CREATE UNIQUE INDEX one_owner ON members(role) WHERE role = 'owner' AND removed_at IS NULL;

CREATE TABLE devices (
  id            TEXT PRIMARY KEY,
  member_id     TEXT NOT NULL REFERENCES members(id),
  name          TEXT NOT NULL,
  platform      TEXT NOT NULL CHECK (platform IN ('ios','android','macos')),
  noise_pubkey  BLOB NOT NULL UNIQUE CHECK (length(noise_pubkey) = 32),
  sign_pubkey   BLOB NOT NULL,        -- P-256, hardware-backed
  proof_pubkey  BLOB NOT NULL,        -- P-256, hardware-backed, released only after biometric/passcode
  push_reg_id   TEXT,                 -- registration id at the push gateway
  notify        TEXT NOT NULL DEFAULT '{}',   -- per-category toggles, quiet hours
  app_version   TEXT,
  created_at    INTEGER NOT NULL,
  last_seen_at  INTEGER,
  revoked_at    INTEGER
);

CREATE TABLE invites (
  id          TEXT PRIMARY KEY,
  token_hash  BLOB NOT NULL UNIQUE,   -- SHA-256 of the one-time token
  kind        TEXT NOT NULL CHECK (kind IN ('owner','member','device')),
  role        TEXT CHECK (role IN ('admin','member','viewer')),
  member_id   TEXT REFERENCES members(id),  -- set for kind='device'
  project_ids TEXT NOT NULL DEFAULT '[]',
  created_by  TEXT REFERENCES members(id),
  failed      INTEGER NOT NULL DEFAULT 0,   -- invalid after 5
  expires_at  INTEGER NOT NULL,
  used_at     INTEGER
);

CREATE TABLE projects (
  id             TEXT PRIMARY KEY,
  slug           TEXT NOT NULL UNIQUE CHECK (slug GLOB '[a-z0-9]*' AND length(slug) <= 40),
  name           TEXT NOT NULL,
  path           TEXT NOT NULL UNIQUE,      -- absolute path of the main checkout
  adopted        INTEGER NOT NULL DEFAULT 0, -- 1 = existing folder, never deleted by the daemon
  default_branch TEXT NOT NULL,
  remote_url     TEXT,
  landing        TEXT NOT NULL DEFAULT 'queue' CHECK (landing IN ('queue','pr')),
  created_at     INTEGER NOT NULL,
  archived_at    INTEGER
);

CREATE TABLE project_access (             -- rows only for role member/viewer
  project_id TEXT NOT NULL REFERENCES projects(id),
  member_id  TEXT NOT NULL REFERENCES members(id),
  PRIMARY KEY (project_id, member_id)
);

CREATE TABLE terminals (
  id         TEXT PRIMARY KEY,
  member_id  TEXT NOT NULL REFERENCES members(id),
  project_id TEXT REFERENCES projects(id),
  kind       TEXT NOT NULL CHECK (kind IN ('shell','agent','login','action','service')),
  title      TEXT NOT NULL,
  shell      TEXT,                       -- bash, zsh, pwsh, cmd, git-bash, wsl:<distro>
  cwd        TEXT NOT NULL,
  cols       INTEGER NOT NULL, rows INTEGER NOT NULL,
  pid        INTEGER,
  state      TEXT NOT NULL CHECK (state IN ('running','exited')),
  exit_code  INTEGER,
  created_at INTEGER NOT NULL, exited_at INTEGER
);

CREATE TABLE sessions (
  id              TEXT PRIMARY KEY,      -- UUID v4; also the agent's own session id
  project_id      TEXT NOT NULL REFERENCES projects(id),
  member_id       TEXT NOT NULL REFERENCES members(id),
  agent           TEXT NOT NULL,         -- 'claude-code'
  name            TEXT NOT NULL,
  state           TEXT NOT NULL CHECK (state IN
                  ('starting','working','awaiting_approval','awaiting_input','parked','ended','failed')),
  workdir         TEXT NOT NULL,
  isolated        INTEGER NOT NULL,      -- 1 = own worktree, 0 = main checkout
  branch          TEXT, base_branch TEXT, base_commit TEXT,
  permission_mode TEXT, model TEXT,
  terminal_id     TEXT REFERENCES terminals(id),
  last_seq        INTEGER NOT NULL DEFAULT 0,
  created_at      INTEGER NOT NULL, updated_at INTEGER NOT NULL,
  ended_at        INTEGER, end_reason TEXT
);
CREATE UNIQUE INDEX one_inplace_session ON sessions(project_id)
  WHERE isolated = 0 AND state NOT IN ('ended','failed');

CREATE TABLE session_events (
  session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  seq        INTEGER NOT NULL,
  ts         INTEGER NOT NULL,
  kind       TEXT NOT NULL,              -- see 6.4
  payload    TEXT NOT NULL,              -- JSON, <= 16 KiB; larger bodies go to blob files
  PRIMARY KEY (session_id, seq)
) WITHOUT ROWID;

CREATE TABLE approvals (
  id            TEXT PRIMARY KEY,
  session_id    TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  seq           INTEGER NOT NULL,        -- the approval_requested event
  tool_name     TEXT NOT NULL,
  tool_input    TEXT NOT NULL,
  suggestions   TEXT NOT NULL DEFAULT '[]',
  state         TEXT NOT NULL CHECK (state IN ('pending','allowed','denied','deferred','expired')),
  decision      TEXT,
  decided_by    TEXT REFERENCES devices(id),
  created_at    INTEGER NOT NULL, decided_at INTEGER
);

CREATE TABLE landings (
  id          TEXT PRIMARY KEY,
  project_id  TEXT NOT NULL REFERENCES projects(id),
  session_id  TEXT NOT NULL REFERENCES sessions(id),
  mode        TEXT NOT NULL CHECK (mode IN ('queue','pr')),
  state       TEXT NOT NULL CHECK (state IN ('queued','rebasing','conflict','resolving',
              'awaiting_review','checking','checks_failed','pushing','pr_open',
              'landed','cancelled','needs_attention')),
  position    INTEGER,
  pr_number   INTEGER,
  attempts    INTEGER NOT NULL DEFAULT 0,
  detail      TEXT NOT NULL DEFAULT '{}',   -- conflict files, check exit code, log ref
  created_at  INTEGER NOT NULL, updated_at INTEGER NOT NULL
);

CREATE TABLE action_runs (
  id          TEXT PRIMARY KEY,
  project_id  TEXT NOT NULL REFERENCES projects(id),
  action_id   TEXT NOT NULL,             -- id from the project file
  member_id   TEXT NOT NULL REFERENCES members(id),
  environment TEXT,
  workdir     TEXT NOT NULL,
  commit_sha  TEXT,
  state       TEXT NOT NULL CHECK (state IN ('running','succeeded','failed','cancelled')),
  exit_code   INTEGER,
  terminal_id TEXT REFERENCES terminals(id),
  started_at  INTEGER NOT NULL, finished_at INTEGER
);

CREATE TABLE services (
  id          TEXT PRIMARY KEY,
  project_id  TEXT NOT NULL REFERENCES projects(id),
  action_id   TEXT NOT NULL,
  workdir     TEXT NOT NULL,
  state       TEXT NOT NULL CHECK (state IN ('running','stopped','crashed')),
  port        INTEGER,
  restarts    INTEGER NOT NULL DEFAULT 0,
  terminal_id TEXT REFERENCES terminals(id),
  started_at  INTEGER, stopped_at INTEGER,
  UNIQUE (project_id, action_id, workdir)
);

CREATE TABLE secrets (
  id         TEXT PRIMARY KEY,
  scope      TEXT NOT NULL CHECK (scope IN ('server','member','project')),
  scope_id   TEXT NOT NULL,
  key        TEXT NOT NULL,
  nonce      BLOB NOT NULL, ciphertext BLOB NOT NULL,
  created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
  UNIQUE (scope, scope_id, key)
);

CREATE TABLE env_history (                -- last 20 versions per file
  id           TEXT PRIMARY KEY,
  project_id   TEXT NOT NULL REFERENCES projects(id),
  file_path    TEXT NOT NULL,             -- relative to the main checkout
  nonce        BLOB NOT NULL, ciphertext BLOB NOT NULL,
  changed_keys TEXT NOT NULL,             -- JSON array of key names, never values
  member_id    TEXT NOT NULL REFERENCES members(id),
  created_at   INTEGER NOT NULL
);

CREATE TABLE integration_state (
  integration_id TEXT NOT NULL,
  scope          TEXT NOT NULL CHECK (scope IN ('server','member')),
  scope_id       TEXT NOT NULL,
  installed_ver  TEXT,
  status         TEXT NOT NULL CHECK (status IN ('missing','installed','connected','error')),
  identity       TEXT,                    -- e.g. account label reported by the tool
  detail         TEXT,
  checked_at     INTEGER NOT NULL,
  PRIMARY KEY (integration_id, scope, scope_id)
);

CREATE TABLE db_connections (
  id         TEXT PRIMARY KEY,
  project_id TEXT NOT NULL REFERENCES projects(id),
  name       TEXT NOT NULL,
  engine     TEXT NOT NULL CHECK (engine IN ('postgres','mysql')),
  kind       TEXT NOT NULL CHECK (kind IN ('local','remote')),
  host       TEXT, port INTEGER, database TEXT, username TEXT,
  secret_id  TEXT REFERENCES secrets(id),
  ssl_mode   TEXT,
  read_only  INTEGER NOT NULL DEFAULT 1,
  container  TEXT, image TEXT,            -- local only
  created_at INTEGER NOT NULL,
  UNIQUE (project_id, name)
);

CREATE TABLE audit_log (
  id        INTEGER PRIMARY KEY AUTOINCREMENT,
  ts        INTEGER NOT NULL,
  member_id TEXT, device_id TEXT,
  action    TEXT NOT NULL,                -- e.g. 'action.run', 'env.reveal', 'member.invite'
  target    TEXT,
  detail    TEXT NOT NULL DEFAULT '{}'    -- never contains secret values
);
