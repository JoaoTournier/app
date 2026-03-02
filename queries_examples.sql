-- 1) Times no banco
SELECT id, name FROM teams ORDER BY name;

-- 2) Lines por time (sem mapa)
SELECT team_norm, lineup_rank, matches, players
FROM team_lineups
ORDER BY team_norm, lineup_rank;

-- 3) Media de kills no Dust2 quando começou CT
SELECT p.name, AVG(s.kills) AS avg_kills, COUNT(*) AS mapas
FROM player_match_stats s
JOIN players p ON p.steam_id64 = s.steam_id64
JOIN matches m ON m.id = s.match_id
WHERE LOWER(m.map_name) IN ('de_dust2','dust2')
  AND s.started_side = 'CT'
GROUP BY p.steam_id64, p.name
ORDER BY avg_kills DESC;

-- 4) Top KPR (minimo 3 mapas)
SELECT p.name, s.team_norm, AVG(s.kpr) AS avg_kpr, COUNT(*) AS mapas
FROM player_match_stats s
JOIN players p ON p.steam_id64 = s.steam_id64
GROUP BY p.steam_id64, p.name, s.team_norm
HAVING COUNT(*) >= 3
ORDER BY avg_kpr DESC
LIMIT 20;
