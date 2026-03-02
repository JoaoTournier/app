CREATE TABLE IF NOT EXISTS session_links (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id INTEGER NOT NULL,
	source TEXT NOT NULL,
	external_id TEXT,
	external_url TEXT,
	created_at TEXT NOT NULL DEFAULT (datetime('now')),
	FOREIGN KEY(session_id) REFERENCES sessions(id)
);

CREATE INDEX IF NOT EXISTS idx_session_links_session_source ON session_links(session_id, source);
CREATE UNIQUE INDEX IF NOT EXISTS idx_session_links_unique_source ON session_links(session_id, source, external_id);
