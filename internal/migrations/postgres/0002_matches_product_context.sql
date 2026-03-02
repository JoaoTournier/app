ALTER TABLE matches ADD COLUMN IF NOT EXISTS team_id BIGINT;
ALTER TABLE matches ADD COLUMN IF NOT EXISTS session_id BIGINT;
ALTER TABLE matches ADD COLUMN IF NOT EXISTS match_type TEXT;
ALTER TABLE matches ADD COLUMN IF NOT EXISTS ingested_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_matches_team_date ON matches(team_id, demo_date);
CREATE INDEX IF NOT EXISTS idx_matches_session ON matches(session_id);
