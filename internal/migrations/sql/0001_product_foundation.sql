CREATE TABLE IF NOT EXISTS organizations (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL,
	created_at TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE TABLE IF NOT EXISTS users (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	email TEXT NOT NULL UNIQUE,
	password_hash TEXT NOT NULL,
	full_name TEXT NOT NULL,
	created_at TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE TABLE IF NOT EXISTS app_teams (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	organization_id INTEGER NOT NULL,
	name TEXT NOT NULL,
	slug TEXT NOT NULL UNIQUE,
	created_at TEXT NOT NULL DEFAULT (datetime('now')),
	FOREIGN KEY(organization_id) REFERENCES organizations(id)
);

CREATE TABLE IF NOT EXISTS team_members (
	team_id INTEGER NOT NULL,
	user_id INTEGER NOT NULL,
	role TEXT NOT NULL,
	created_at TEXT NOT NULL DEFAULT (datetime('now')),
	PRIMARY KEY(team_id, user_id),
	FOREIGN KEY(team_id) REFERENCES app_teams(id),
	FOREIGN KEY(user_id) REFERENCES users(id)
);

CREATE TABLE IF NOT EXISTS team_settings (
	team_id INTEGER PRIMARY KEY,
	demos_path TEXT,
	timezone TEXT NOT NULL DEFAULT 'America/Sao_Paulo',
	updated_at TEXT NOT NULL DEFAULT (datetime('now')),
	FOREIGN KEY(team_id) REFERENCES app_teams(id)
);

CREATE TABLE IF NOT EXISTS sessions (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	team_id INTEGER NOT NULL,
	kind TEXT NOT NULL CHECK(kind IN ('practice', 'official')),
	title TEXT NOT NULL,
	starts_at TEXT NOT NULL,
	ends_at TEXT NOT NULL,
	opponent TEXT,
	event_name TEXT,
	map_pool TEXT,
	notes TEXT,
	youtube_url TEXT,
	created_by INTEGER,
	created_at TEXT NOT NULL DEFAULT (datetime('now')),
	updated_at TEXT NOT NULL DEFAULT (datetime('now')),
	FOREIGN KEY(team_id) REFERENCES app_teams(id),
	FOREIGN KEY(created_by) REFERENCES users(id)
);

CREATE TABLE IF NOT EXISTS oauth_connections (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	team_id INTEGER NOT NULL,
	provider TEXT NOT NULL,
	access_token_enc TEXT NOT NULL,
	refresh_token_enc TEXT,
	expires_at TEXT,
	created_at TEXT NOT NULL DEFAULT (datetime('now')),
	updated_at TEXT NOT NULL DEFAULT (datetime('now')),
	UNIQUE(team_id, provider),
	FOREIGN KEY(team_id) REFERENCES app_teams(id)
);

CREATE TABLE IF NOT EXISTS demo_sources (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	team_id INTEGER NOT NULL,
	file_path TEXT NOT NULL,
	file_hash TEXT,
	detected_at TEXT NOT NULL DEFAULT (datetime('now')),
	status TEXT NOT NULL CHECK(status IN ('detected', 'queued', 'processed', 'failed', 'ignored_duplicate')),
	error_msg TEXT,
	UNIQUE(team_id, file_path),
	FOREIGN KEY(team_id) REFERENCES app_teams(id)
);

CREATE TABLE IF NOT EXISTS jobs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	team_id INTEGER NOT NULL,
	type TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	status TEXT NOT NULL CHECK(status IN ('pending', 'running', 'done', 'failed')),
	attempts INTEGER NOT NULL DEFAULT 0,
	run_after TEXT,
	started_at TEXT,
	finished_at TEXT,
	error_msg TEXT,
	created_at TEXT NOT NULL DEFAULT (datetime('now')),
	FOREIGN KEY(team_id) REFERENCES app_teams(id)
);

CREATE INDEX IF NOT EXISTS idx_jobs_status_run_after ON jobs(status, run_after);
CREATE INDEX IF NOT EXISTS idx_sessions_team_start ON sessions(team_id, starts_at);
CREATE INDEX IF NOT EXISTS idx_demo_sources_team_status ON demo_sources(team_id, status);
