-- Local sessions (vecnet-hub --local). These tables stay empty on a main hub.
CREATE TABLE local_sessions (
	peer_id        TEXT PRIMARY KEY REFERENCES peers(peer_id),
	client         TEXT NOT NULL CHECK (client IN ('claude', 'agy', 'codex', 'pi', 'terminal')),
	session_id     TEXT NOT NULL,
	role           TEXT NOT NULL DEFAULT 'session' CHECK (role IN ('session', 'teammate')),
	found_by       TEXT NOT NULL DEFAULT 'hook' CHECK (found_by IN ('hook', 'scan')),
	boot_id        TEXT NOT NULL DEFAULT '',
	pid            INT  NOT NULL DEFAULT 0,
	proc_start     TEXT NOT NULL DEFAULT '',
	headless       INT  NOT NULL DEFAULT 0 CHECK (headless IN (0, 1)),
	client_dir     TEXT NOT NULL DEFAULT '',
	cwd            TEXT NOT NULL DEFAULT '',
	version        TEXT NOT NULL DEFAULT '',
	tmux_pane      TEXT NOT NULL DEFAULT '',
	title          TEXT NOT NULL DEFAULT '',
	model          TEXT NOT NULL DEFAULT '',
	parent_peer_id TEXT REFERENCES local_sessions(peer_id) ON DELETE SET NULL,
	parent_via     TEXT CHECK (parent_via IN ('ancestry', 'token', 'teammate')),
	woken_seq      INT  NOT NULL DEFAULT 0,
	woken_at       TEXT,
	created_at     TEXT NOT NULL,
	last_active_at TEXT NOT NULL,
	ended_at       TEXT
) STRICT;
-- One current record per process.
CREATE UNIQUE INDEX local_sessions_process ON local_sessions(boot_id, pid, proc_start)
	WHERE ended_at IS NULL AND client <> 'terminal';
CREATE UNIQUE INDEX local_sessions_terminal ON local_sessions(client) WHERE client = 'terminal';
CREATE INDEX local_sessions_parent ON local_sessions(parent_peer_id) WHERE parent_peer_id IS NOT NULL;

-- Every id a session has had, including the current one: a row for each stay of a process in
-- it. since and until are in the unit of proc_start. since is 0 when the process can have had
-- the id from its start on, until is NULL while it has it.
CREATE TABLE local_session_ids (
	stay       INTEGER PRIMARY KEY,
	client     TEXT NOT NULL,
	session_id TEXT NOT NULL,
	peer_id    TEXT NOT NULL REFERENCES local_sessions(peer_id) ON DELETE CASCADE,
	boot_id    TEXT NOT NULL DEFAULT '',
	pid        INT  NOT NULL DEFAULT 0,
	proc_start TEXT NOT NULL DEFAULT '',
	since      INT  NOT NULL DEFAULT 0,
	until      INT,
	lead_id    TEXT NOT NULL DEFAULT '', -- the session that a teammate's arguments name
	first_seen TEXT NOT NULL
) STRICT;
CREATE INDEX local_session_ids_session ON local_session_ids(client, session_id, peer_id);
CREATE INDEX local_session_ids_process ON local_session_ids(boot_id, pid, proc_start);
CREATE INDEX local_session_ids_lead ON local_session_ids(lead_id) WHERE lead_id <> '';
CREATE INDEX local_session_ids_peer ON local_session_ids(peer_id);

-- A delivery that was shown. full = 0 means it was cut.
CREATE TABLE local_shown (
	dly_id   TEXT PRIMARY KEY REFERENCES deliveries(dly_id) ON DELETE CASCADE,
	shown_at TEXT NOT NULL,
	full     INT  NOT NULL CHECK (full IN (0, 1))
) STRICT;
CREATE INDEX local_shown_cut ON local_shown(dly_id) WHERE full = 0;

-- One line to tell a session at its next hook run. ref is a msg_ or peer_ id.
CREATE TABLE local_notices (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	peer_id    TEXT NOT NULL REFERENCES local_sessions(peer_id) ON DELETE CASCADE,
	kind       TEXT NOT NULL CHECK (kind IN ('wake_failed', 'linked_parent', 'linked_child')),
	ref        TEXT NOT NULL,
	created_at TEXT NOT NULL
) STRICT;
CREATE INDEX local_notices_peer ON local_notices(peer_id, id);

-- Processes started with VECNET_LOCAL=0.
CREATE TABLE local_excluded (
	boot_id    TEXT NOT NULL,
	pid        INT  NOT NULL,
	proc_start TEXT NOT NULL,
	client     TEXT NOT NULL,
	session_id TEXT NOT NULL,
	seen_at    TEXT NOT NULL,
	PRIMARY KEY (boot_id, pid, proc_start)
) STRICT;

CREATE TABLE local_launch_tokens (
	token_hash     TEXT PRIMARY KEY,
	parent_peer_id TEXT NOT NULL REFERENCES local_sessions(peer_id) ON DELETE CASCADE,
	created_at     TEXT NOT NULL,
	expires_at     TEXT NOT NULL,
	used_at        TEXT
) STRICT;
