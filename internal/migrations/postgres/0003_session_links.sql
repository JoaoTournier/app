CREATE TABLE IF NOT EXISTS session_links (
	id BIGSERIAL PRIMARY KEY,
	session_id BIGINT NOT NULL REFERENCES sessions(id),
	source TEXT NOT NULL,
	external_id TEXT,
	external_url TEXT,
	created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_session_links_session_source ON session_links(session_id, source);
CREATE UNIQUE INDEX IF NOT EXISTS idx_session_links_unique_source ON session_links(session_id, source, external_id);
