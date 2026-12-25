-- Machines that may report their sessions. Only the redeem and report
-- endpoints check credentials against these tables, so a host credential is
-- refused elsewhere.
CREATE TABLE hosts (
	host_id     TEXT PRIMARY KEY,
	label       TEXT NOT NULL,
	secret_hash TEXT NOT NULL UNIQUE,
	created_at  TEXT NOT NULL,
	last_seen   TEXT,
	revoked_at  TEXT
) STRICT;

CREATE TABLE host_invites (
	token_hash TEXT PRIMARY KEY,
	created_at TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	used_at    TEXT,
	host_id    TEXT REFERENCES hosts(host_id)
) STRICT;
