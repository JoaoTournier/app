ALTER TABLE matches ADD COLUMN team_id INTEGER;
ALTER TABLE matches ADD COLUMN session_id INTEGER;
ALTER TABLE matches ADD COLUMN match_type TEXT;
ALTER TABLE matches ADD COLUMN ingested_at TEXT;

CREATE INDEX IF NOT EXISTS idx_matches_team_date ON matches(team_id, demo_date);
CREATE INDEX IF NOT EXISTS idx_matches_session ON matches(session_id);
