CREATE TABLE IF NOT EXISTS audit_logs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	team_id INTEGER,
	actor_user_id INTEGER,
	action TEXT NOT NULL,
	target_type TEXT,
	target_id TEXT,
	metadata_json TEXT,
	created_at TEXT NOT NULL DEFAULT (datetime('now')),
	FOREIGN KEY(team_id) REFERENCES app_teams(id),
	FOREIGN KEY(actor_user_id) REFERENCES users(id)
);

CREATE INDEX IF NOT EXISTS idx_audit_logs_team_date ON audit_logs(team_id, created_at);
CREATE INDEX IF NOT EXISTS idx_audit_logs_actor_date ON audit_logs(actor_user_id, created_at);
