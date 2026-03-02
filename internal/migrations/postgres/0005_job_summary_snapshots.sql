CREATE TABLE IF NOT EXISTS job_summary_snapshots (
	id BIGSERIAL PRIMARY KEY,
	team_id BIGINT NOT NULL REFERENCES app_teams(id),
	snapshot_date DATE NOT NULL,
	total INTEGER NOT NULL,
	pending INTEGER NOT NULL,
	running INTEGER NOT NULL,
	done INTEGER NOT NULL,
	failed INTEGER NOT NULL,
	canceled INTEGER NOT NULL,
	retrying INTEGER NOT NULL,
	failure_rate DOUBLE PRECISION NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
	UNIQUE(team_id, snapshot_date)
);

CREATE INDEX IF NOT EXISTS idx_job_summary_snapshots_team_date ON job_summary_snapshots(team_id, snapshot_date);
