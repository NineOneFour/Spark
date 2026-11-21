-- Spark's first schema. Every table is documented in the Phase 6 plan.
-- Times are RFC 3339 text in UTC. Booleans are 0 or 1.

-- imported_at is the marker the first-start import is guarded by. The other
-- keys: session_key, local_key_hash, every_git_repo, accept_all_types,
-- max_projects_per_account.
CREATE TABLE meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
) WITHOUT ROWID;

CREATE TABLE project_types (
	name     TEXT PRIMARY KEY,
	color    TEXT NOT NULL,
	position INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE priority_colors (
	priority TEXT PRIMARY KEY,
	color    TEXT NOT NULL
) WITHOUT ROWID;

CREATE TABLE scan_roots (
	path     TEXT PRIMARY KEY,
	position INTEGER NOT NULL
) WITHOUT ROWID;

-- id is the old filename without .md; owner is '' on local. content is the
-- snapshot byte for byte. last_updated is copied from the front matter, and
-- is '' when the content does not parse.
CREATE TABLE snapshots (
	id           TEXT PRIMARY KEY,
	owner        TEXT NOT NULL DEFAULT '',
	content      BLOB NOT NULL,
	last_updated TEXT NOT NULL DEFAULT '',
	received_at  TEXT NOT NULL
) WITHOUT ROWID;

-- Mirrors state.json. Keyed by snapshot id with no foreign key, so it imports
-- one to one.
CREATE TABLE file_state (
	id           TEXT PRIMARY KEY,
	priority     TEXT NOT NULL,
	priority_set TEXT NOT NULL,
	archived     INTEGER NOT NULL DEFAULT 0,
	archive_at   TEXT
) WITHOUT ROWID;

CREATE TABLE sync_records (
	id         TEXT NOT NULL,
	remote     TEXT NOT NULL,
	hash       TEXT NOT NULL DEFAULT '',
	priority   TEXT NOT NULL DEFAULT '',
	archived   INTEGER NOT NULL DEFAULT 0,
	remote_set TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (id, remote)
) WITHOUT ROWID;

-- Local only, never pushed.
CREATE TABLE paths (
	path      TEXT PRIMARY KEY,
	id        TEXT NOT NULL,
	linked_at TEXT NOT NULL
) WITHOUT ROWID;

CREATE TABLE remotes (
	name     TEXT PRIMARY KEY,
	url      TEXT NOT NULL,
	key      TEXT NOT NULL,
	position INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE remote_types (
	remote TEXT NOT NULL REFERENCES remotes (name) ON DELETE CASCADE,
	type   TEXT NOT NULL,
	PRIMARY KEY (remote, type)
) WITHOUT ROWID;

CREATE TABLE accounts (
	username TEXT PRIMARY KEY,
	password TEXT NOT NULL,
	admin    INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;

CREATE TABLE api_keys (
	username  TEXT NOT NULL REFERENCES accounts (username) ON DELETE CASCADE,
	name      TEXT NOT NULL,
	hash      TEXT NOT NULL UNIQUE,
	created   TEXT NOT NULL,
	last_used TEXT
);

CREATE TABLE invites (
	username TEXT PRIMARY KEY,
	hash     TEXT NOT NULL,
	expires  TEXT NOT NULL
) WITHOUT ROWID;

CREATE TABLE sessions (
	hash      TEXT PRIMARY KEY,
	username  TEXT NOT NULL REFERENCES accounts (username) ON DELETE CASCADE,
	created   TEXT NOT NULL,
	last_seen TEXT NOT NULL
) WITHOUT ROWID;

-- kind is 'account' or 'ip'; key is the username or the ipKey.
CREATE TABLE lockouts (
	kind     TEXT NOT NULL,
	key      TEXT NOT NULL,
	failures INTEGER NOT NULL,
	until    TEXT NOT NULL,
	locked   INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (kind, key)
) WITHOUT ROWID;
