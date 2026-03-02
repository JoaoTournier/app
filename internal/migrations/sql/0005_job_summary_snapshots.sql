CREATE TABLE IF NOT EXISTS job_summary_snapshots (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	team_id INTEGER NOT NULL,
	snapshot_date TEXT NOT NULL,
	total INTEGER NOT NULL,
	pending INTEGER NOT NULL,
	running INTEGER NOT NULL,
	done INTEGER NOT NULL,
	failed INTEGER NOT NULL,
	canceled INTEGER NOT NULL,
	retrying INTEGER NOT NULL,
	failure_rate REAL NOT NULL,
	created_at TEXT NOT NULL DEFAULT (datetime('now')),
	UNIQUE(team_id, snapshot_date),
	FOREIGN KEY(team_id) REFERENCES app_teams(id)
);

CREATE INDEX IF NOT EXISTS idx_job_summary_snapshots_team_date ON job_summary_snapshots(team_id, snapshot_date);
