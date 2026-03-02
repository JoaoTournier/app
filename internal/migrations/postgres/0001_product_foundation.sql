CREATE TABLE IF NOT EXISTS organizations (
	id BIGSERIAL PRIMARY KEY,
	name TEXT NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS users (
	id BIGSERIAL PRIMARY KEY,
	email TEXT NOT NULL UNIQUE,
	password_hash TEXT NOT NULL,
	full_name TEXT NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS app_teams (
	id BIGSERIAL PRIMARY KEY,
	organization_id BIGINT NOT NULL REFERENCES organizations(id),
	name TEXT NOT NULL,
	slug TEXT NOT NULL UNIQUE,
	created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS team_members (
	team_id BIGINT NOT NULL REFERENCES app_teams(id),
	user_id BIGINT NOT NULL REFERENCES users(id),
	role TEXT NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
	PRIMARY KEY(team_id, user_id)
);

CREATE TABLE IF NOT EXISTS team_settings (
	team_id BIGINT PRIMARY KEY REFERENCES app_teams(id),
	demos_path TEXT,
	timezone TEXT NOT NULL DEFAULT 'America/Sao_Paulo',
	updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS sessions (
	id BIGSERIAL PRIMARY KEY,
	team_id BIGINT NOT NULL REFERENCES app_teams(id),
	kind TEXT NOT NULL CHECK(kind IN ('practice', 'official')),
	title TEXT NOT NULL,
	starts_at TEXT NOT NULL,
	ends_at TEXT NOT NULL,
	opponent TEXT,
	event_name TEXT,
	map_pool TEXT,
	notes TEXT,
	youtube_url TEXT,
	created_by BIGINT REFERENCES users(id),
	created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS oauth_connections (
	id BIGSERIAL PRIMARY KEY,
	team_id BIGINT NOT NULL REFERENCES app_teams(id),
	provider TEXT NOT NULL,
	access_token_enc TEXT NOT NULL,
	refresh_token_enc TEXT,
	expires_at TEXT,
	created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
	UNIQUE(team_id, provider)
);

CREATE TABLE IF NOT EXISTS demo_sources (
	id BIGSERIAL PRIMARY KEY,
	team_id BIGINT NOT NULL REFERENCES app_teams(id),
	file_path TEXT NOT NULL,
	file_hash TEXT,
	detected_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
	status TEXT NOT NULL CHECK(status IN ('detected', 'queued', 'processed', 'failed', 'ignored_duplicate')),
	error_msg TEXT,
	UNIQUE(team_id, file_path)
);

CREATE TABLE IF NOT EXISTS jobs (
	id BIGSERIAL PRIMARY KEY,
	team_id BIGINT NOT NULL REFERENCES app_teams(id),
	type TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	status TEXT NOT NULL CHECK(status IN ('pending', 'running', 'done', 'failed')),
	attempts INTEGER NOT NULL DEFAULT 0,
	run_after TIMESTAMPTZ,
	started_at TIMESTAMPTZ,
	finished_at TIMESTAMPTZ,
	error_msg TEXT,
	created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_jobs_status_run_after ON jobs(status, run_after);
CREATE INDEX IF NOT EXISTS idx_sessions_team_start ON sessions(team_id, starts_at);
CREATE INDEX IF NOT EXISTS idx_demo_sources_team_status ON demo_sources(team_id, status);
