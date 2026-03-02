CREATE TABLE IF NOT EXISTS audit_logs (
	id BIGSERIAL PRIMARY KEY,
	team_id BIGINT REFERENCES app_teams(id),
	actor_user_id BIGINT REFERENCES users(id),
	action TEXT NOT NULL,
	target_type TEXT,
	target_id TEXT,
	metadata_json TEXT,
	created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_audit_logs_team_date ON audit_logs(team_id, created_at);
CREATE INDEX IF NOT EXISTS idx_audit_logs_actor_date ON audit_logs(actor_user_id, created_at);
