#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

DB_PATH="${1:-stats.db}"
STATS_CSV="${2:-stats.csv}"
LINEUPS_CSV="${3:-team_lineups.csv}"
ALIASES_CSV="${4:-team_aliases.csv}"

if [[ ! -f "$STATS_CSV" ]]; then
  echo "Erro: arquivo não encontrado: $STATS_CSV" >&2
  exit 1
fi

if [[ ! -f "$LINEUPS_CSV" ]]; then
  echo "Erro: arquivo não encontrado: $LINEUPS_CSV" >&2
  exit 1
fi

if [[ ! -f "$ALIASES_CSV" ]]; then
  echo "Erro: arquivo não encontrado: $ALIASES_CSV" >&2
  exit 1
fi

rm -f "$DB_PATH"

sqlite3 "$DB_PATH" <<'SQL'
PRAGMA foreign_keys = ON;

CREATE TABLE raw_stats (
  demo_file TEXT, demo_date TEXT, map_name TEXT, server_name TEXT,
  match_team_1 TEXT, match_team_2 TEXT, match_team_1_norm TEXT, match_team_2_norm TEXT,
  starting_ct_team TEXT, starting_tr_team TEXT, starting_ct_team_norm TEXT, starting_tr_team_norm TEXT,
  score_ct TEXT, score_tr TEXT, team_1_score_ct TEXT, team_1_score_tr TEXT, team_2_score_ct TEXT, team_2_score_tr TEXT,
  name TEXT, steam_id64 TEXT,
  kills TEXT, deaths TEXT, kpr TEXT, dpr TEXT, kdr TEXT, assists TEXT, headshots TEXT, adr TEXT, kast TEXT, impact TEXT, started_side TEXT, team_norm TEXT,
  first_kills TEXT, first_deaths TEXT, opening_duel_win_pct TEXT,
  rounds_ct TEXT, kills_ct TEXT, deaths_ct TEXT, kpr_ct TEXT, dpr_ct TEXT, kdr_ct TEXT, assists_ct TEXT, headshots_ct TEXT, adr_ct TEXT, kast_ct TEXT, first_kills_ct TEXT, first_deaths_ct TEXT, opening_duel_win_pct_ct TEXT,
  rounds_tr TEXT, kills_tr TEXT, deaths_tr TEXT, kpr_tr TEXT, dpr_tr TEXT, kdr_tr TEXT, assists_tr TEXT, headshots_tr TEXT, adr_tr TEXT, kast_tr TEXT, first_kills_tr TEXT, first_deaths_tr TEXT, opening_duel_win_pct_tr TEXT
);

CREATE TABLE raw_lineups (
  team_norm TEXT, lineup_rank TEXT, matches TEXT, players TEXT, steam_ids TEXT, raw_team_names TEXT, demo_files TEXT
);

CREATE TABLE raw_aliases (
  alias TEXT, canonical TEXT
);

CREATE TABLE teams (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL UNIQUE
);

CREATE TABLE team_aliases (
  alias TEXT PRIMARY KEY,
  team_id INTEGER NOT NULL,
  FOREIGN KEY(team_id) REFERENCES teams(id)
);

CREATE TABLE players (
  steam_id64 TEXT PRIMARY KEY,
  name TEXT NOT NULL
);

CREATE TABLE matches (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  demo_file TEXT NOT NULL UNIQUE,
  demo_date TEXT,
  map_name TEXT,
  server_name TEXT,
  match_team_1 TEXT,
  match_team_2 TEXT,
  match_team_1_norm TEXT,
  match_team_2_norm TEXT,
  starting_ct_team TEXT,
  starting_tr_team TEXT,
  starting_ct_team_norm TEXT,
  starting_tr_team_norm TEXT,
  score_ct INTEGER,
  score_tr INTEGER,
  team_1_score_ct INTEGER,
  team_1_score_tr INTEGER,
  team_2_score_ct INTEGER,
  team_2_score_tr INTEGER
);

CREATE TABLE player_match_stats (
  match_id INTEGER NOT NULL,
  steam_id64 TEXT NOT NULL,
  team_id INTEGER,
  team_norm TEXT,
  started_side TEXT,
  kills INTEGER,
  deaths INTEGER,
  kpr REAL,
  dpr REAL,
  kdr REAL,
  assists INTEGER,
  headshots INTEGER,
  adr REAL,
  kast REAL,
  impact REAL,
  first_kills INTEGER,
  first_deaths INTEGER,
  opening_duel_win_pct REAL,
  PRIMARY KEY (match_id, steam_id64),
  FOREIGN KEY(match_id) REFERENCES matches(id),
  FOREIGN KEY(steam_id64) REFERENCES players(steam_id64),
  FOREIGN KEY(team_id) REFERENCES teams(id)
);

CREATE TABLE player_match_side_stats (
  match_id INTEGER NOT NULL,
  steam_id64 TEXT NOT NULL,
  side TEXT NOT NULL,
  rounds INTEGER,
  kills INTEGER,
  deaths INTEGER,
  kpr REAL,
  dpr REAL,
  kdr REAL,
  assists INTEGER,
  headshots INTEGER,
  adr REAL,
  kast REAL,
  first_kills INTEGER,
  first_deaths INTEGER,
  opening_duel_win_pct REAL,
  PRIMARY KEY (match_id, steam_id64, side),
  FOREIGN KEY(match_id) REFERENCES matches(id),
  FOREIGN KEY(steam_id64) REFERENCES players(steam_id64)
);

CREATE TABLE team_lineups (
  team_norm TEXT NOT NULL,
  lineup_rank INTEGER NOT NULL,
  matches INTEGER NOT NULL,
  players TEXT NOT NULL,
  steam_ids TEXT NOT NULL,
  raw_team_names TEXT,
  demo_files TEXT
);

CREATE INDEX idx_matches_map_date ON matches(map_name, demo_date);
CREATE INDEX idx_stats_steam_match ON player_match_stats(steam_id64, match_id);
CREATE INDEX idx_stats_team ON player_match_stats(team_id);
SQL

sqlite3 "$DB_PATH" <<SQL
.mode csv
.import --skip 1 "$STATS_CSV" raw_stats
.import --skip 1 "$LINEUPS_CSV" raw_lineups
.import "$ALIASES_CSV" raw_aliases
SQL

sqlite3 "$DB_PATH" <<'SQL'
INSERT INTO matches (
  demo_file, demo_date, map_name, server_name,
  match_team_1, match_team_2, match_team_1_norm, match_team_2_norm,
  starting_ct_team, starting_tr_team, starting_ct_team_norm, starting_tr_team_norm,
  score_ct, score_tr, team_1_score_ct, team_1_score_tr, team_2_score_ct, team_2_score_tr
)
SELECT DISTINCT
  demo_file, demo_date, map_name, server_name,
  match_team_1, match_team_2, match_team_1_norm, match_team_2_norm,
  starting_ct_team, starting_tr_team, starting_ct_team_norm, starting_tr_team_norm,
  CAST(score_ct AS INTEGER), CAST(score_tr AS INTEGER),
  CAST(team_1_score_ct AS INTEGER), CAST(team_1_score_tr AS INTEGER),
  CAST(team_2_score_ct AS INTEGER), CAST(team_2_score_tr AS INTEGER)
FROM raw_stats;

INSERT INTO players(steam_id64, name)
SELECT steam_id64, MAX(name) AS name
FROM raw_stats
WHERE steam_id64 IS NOT NULL AND steam_id64 <> '' AND steam_id64 <> '0'
GROUP BY steam_id64;

INSERT INTO teams(name)
SELECT DISTINCT team_norm
FROM (
  SELECT TRIM(team_norm) AS team_norm FROM raw_stats
  UNION
  SELECT TRIM(match_team_1_norm) FROM raw_stats
  UNION
  SELECT TRIM(match_team_2_norm) FROM raw_stats
  UNION
  SELECT TRIM(starting_ct_team_norm) FROM raw_stats
  UNION
  SELECT TRIM(starting_tr_team_norm) FROM raw_stats
  UNION
  SELECT TRIM(team_norm) FROM raw_lineups
  UNION
  SELECT TRIM(canonical) FROM raw_aliases
)
WHERE team_norm IS NOT NULL AND team_norm <> ''
ORDER BY team_norm;

INSERT INTO team_aliases(alias, team_id)
SELECT alias, t.id
FROM (
  SELECT DISTINCT TRIM(match_team_1) AS alias, TRIM(match_team_1_norm) AS canonical FROM raw_stats
  UNION
  SELECT DISTINCT TRIM(match_team_2), TRIM(match_team_2_norm) FROM raw_stats
  UNION
  SELECT DISTINCT TRIM(starting_ct_team), TRIM(starting_ct_team_norm) FROM raw_stats
  UNION
  SELECT DISTINCT TRIM(starting_tr_team), TRIM(starting_tr_team_norm) FROM raw_stats
  UNION
  SELECT DISTINCT TRIM(alias), TRIM(canonical) FROM raw_aliases
) a
JOIN teams t ON t.name = a.canonical
WHERE a.alias IS NOT NULL AND a.alias <> '' AND a.canonical IS NOT NULL AND a.canonical <> ''
ON CONFLICT(alias) DO UPDATE SET team_id = excluded.team_id;

INSERT INTO player_match_stats (
  match_id, steam_id64, team_id, team_norm, started_side,
  kills, deaths, kpr, dpr, kdr, assists, headshots, adr, kast, impact,
  first_kills, first_deaths, opening_duel_win_pct
)
SELECT
  m.id,
  r.steam_id64,
  t.id,
  r.team_norm,
  r.started_side,
  CAST(r.kills AS INTEGER),
  CAST(r.deaths AS INTEGER),
  CAST(r.kpr AS REAL),
  CAST(r.dpr AS REAL),
  CAST(r.kdr AS REAL),
  CAST(r.assists AS INTEGER),
  CAST(r.headshots AS INTEGER),
  CAST(r.adr AS REAL),
  CAST(r.kast AS REAL),
  CAST(r.impact AS REAL),
  CAST(r.first_kills AS INTEGER),
  CAST(r.first_deaths AS INTEGER),
  CAST(r.opening_duel_win_pct AS REAL)
FROM raw_stats r
JOIN matches m ON m.demo_file = r.demo_file
LEFT JOIN teams t ON t.name = r.team_norm;

INSERT INTO player_match_side_stats (
  match_id, steam_id64, side, rounds, kills, deaths, kpr, dpr, kdr, assists, headshots, adr, kast, first_kills, first_deaths, opening_duel_win_pct
)
SELECT
  m.id, r.steam_id64, 'CT',
  CAST(r.rounds_ct AS INTEGER), CAST(r.kills_ct AS INTEGER), CAST(r.deaths_ct AS INTEGER),
  CAST(r.kpr_ct AS REAL), CAST(r.dpr_ct AS REAL), CAST(r.kdr_ct AS REAL),
  CAST(r.assists_ct AS INTEGER), CAST(r.headshots_ct AS INTEGER), CAST(r.adr_ct AS REAL), CAST(r.kast_ct AS REAL),
  CAST(r.first_kills_ct AS INTEGER), CAST(r.first_deaths_ct AS INTEGER), CAST(r.opening_duel_win_pct_ct AS REAL)
FROM raw_stats r
JOIN matches m ON m.demo_file = r.demo_file
UNION ALL
SELECT
  m.id, r.steam_id64, 'TR',
  CAST(r.rounds_tr AS INTEGER), CAST(r.kills_tr AS INTEGER), CAST(r.deaths_tr AS INTEGER),
  CAST(r.kpr_tr AS REAL), CAST(r.dpr_tr AS REAL), CAST(r.kdr_tr AS REAL),
  CAST(r.assists_tr AS INTEGER), CAST(r.headshots_tr AS INTEGER), CAST(r.adr_tr AS REAL), CAST(r.kast_tr AS REAL),
  CAST(r.first_kills_tr AS INTEGER), CAST(r.first_deaths_tr AS INTEGER), CAST(r.opening_duel_win_pct_tr AS REAL)
FROM raw_stats r
JOIN matches m ON m.demo_file = r.demo_file;

INSERT INTO team_lineups(team_norm, lineup_rank, matches, players, steam_ids, raw_team_names, demo_files)
SELECT
  team_norm,
  CAST(lineup_rank AS INTEGER),
  CAST(matches AS INTEGER),
  players,
  steam_ids,
  raw_team_names,
  demo_files
FROM raw_lineups;
SQL

echo "Banco criado em: $DB_PATH"
echo "Tabelas principais: matches, players, teams, team_aliases, player_match_stats, player_match_side_stats, team_lineups"
