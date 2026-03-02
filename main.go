package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"cs2-analytics/internal/dbconn"
	demoinfocs "github.com/markus-wa/demoinfocs-golang/v4/pkg/demoinfocs"
	"github.com/markus-wa/demoinfocs-golang/v4/pkg/demoinfocs/common"
	events "github.com/markus-wa/demoinfocs-golang/v4/pkg/demoinfocs/events"
	_ "modernc.org/sqlite"
)

type PlayerStats struct {
	Name         string
	SteamID64    uint64
	Kills        int
	Deaths       int
	Assists      int
	Headshots    int
	FirstKills   int
	FirstDeaths  int
	DamageDealt  int
	RoundsPlayed int
	KASTRounds   int
	SwingPoints  float64
	CT           SideStats
	TR           SideStats
	StartedSide  string
}

type SideStats struct {
	Kills        int
	Deaths       int
	Assists      int
	Headshots    int
	FirstKills   int
	FirstDeaths  int
	DamageDealt  int
	RoundsPlayed int
	KASTRounds   int
	SwingPoints  float64
}

type roundPlayerState struct {
	HadKill   bool
	HadAssist bool
	Died      bool
	HadTrade  bool
}

type pendingTradeDeath struct {
	VictimKey              string
	KillerKey              string
	VictimTeam             common.Team
	DeathTick              int
	VictimTeamKillsAtDeath int
	DeathOrder             int
	Traded                 bool
}

var tWinProbTable = [6][6]float64{
	{}, // 0 unused
	{0, 55.1, 18.9, 4.5, 0.9, 0.2},
	{0, 87.0, 54.7, 25.8, 9.9, 3.2},
	{0, 97.4, 81.9, 54.6, 30.0, 14.3},
	{0, 99.6, 94.2, 76.9, 52.5, 31.5},
	{0, 99.9, 98.1, 89.0, 70.2, 48.8},
}

var sqlDialect = dbconn.DialectSQLite

func openProjectDB(defaultPath string) (*sql.DB, error) {
	db, dialect, _, err := dbconn.OpenFromEnv(defaultPath)
	if err != nil {
		return nil, err
	}
	sqlDialect = dialect
	db.SetMaxOpenConns(1)
	if sqlDialect == dbconn.DialectSQLite {
		if _, err := db.Exec(`PRAGMA foreign_keys = ON`); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	return db, nil
}

func execDB(db *sql.DB, query string, args ...any) (sql.Result, error) {
	return db.Exec(dbconn.Rebind(sqlDialect, query), args...)
}

func queryDB(db *sql.DB, query string, args ...any) (*sql.Rows, error) {
	return db.Query(dbconn.Rebind(sqlDialect, query), args...)
}

func queryRowDB(db *sql.DB, query string, args ...any) *sql.Row {
	return db.QueryRow(dbconn.Rebind(sqlDialect, query), args...)
}

func execTx(tx *sql.Tx, query string, args ...any) (sql.Result, error) {
	return tx.Exec(dbconn.Rebind(sqlDialect, query), args...)
}

func queryTx(tx *sql.Tx, query string, args ...any) (*sql.Rows, error) {
	return tx.Query(dbconn.Rebind(sqlDialect, query), args...)
}

func queryRowTx(tx *sql.Tx, query string, args ...any) *sql.Row {
	return tx.QueryRow(dbconn.Rebind(sqlDialect, query), args...)
}

func insertIDTx(tx *sql.Tx, insertSQL string, args ...any) (int64, error) {
	if sqlDialect == dbconn.DialectPostgres {
		var id int64
		err := queryRowTx(tx, insertSQL+" RETURNING id", args...).Scan(&id)
		return id, err
	}
	res, err := execTx(tx, insertSQL, args...)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func isCompetitivePlayer(p *common.Player) bool {
	if p == nil {
		return false
	}
	return p.Team == common.TeamTerrorists || p.Team == common.TeamCounterTerrorists
}

func playerKey(p *common.Player) string {
	if p == nil {
		return ""
	}
	if p.SteamID64 != 0 {
		return strconv.FormatUint(p.SteamID64, 10)
	}
	return "BOT_" + p.Name
}

func ensurePlayer(stats map[string]*PlayerStats, p *common.Player) *PlayerStats {
	key := playerKey(p)
	if key == "" {
		return nil
	}
	if _, ok := stats[key]; !ok {
		stats[key] = &PlayerStats{
			Name:      p.Name,
			SteamID64: p.SteamID64,
		}
	}
	return stats[key]
}

func sideStatsForTeam(playerStats *PlayerStats, team common.Team) *SideStats {
	if playerStats == nil {
		return nil
	}
	if team == common.TeamCounterTerrorists {
		return &playerStats.CT
	}
	if team == common.TeamTerrorists {
		return &playerStats.TR
	}
	return nil
}

func openingDuelWinPct(firstKills int, firstDeaths int) string {
	total := firstKills + firstDeaths
	if total == 0 {
		return "0.00"
	}
	pct := (float64(firstKills) / float64(total)) * 100
	// Formata com 2 casas e garante ponto como separador decimal para CSV.
	return strings.ReplaceAll(fmt.Sprintf("%.2f", pct), ",", ".")
}

func kdr(kills int, deaths int) string {
	if deaths == 0 {
		return strings.ReplaceAll(fmt.Sprintf("%.2f", float64(kills)), ",", ".")
	}
	ratio := float64(kills) / float64(deaths)
	return strings.ReplaceAll(fmt.Sprintf("%.2f", ratio), ",", ".")
}

func adr(damage int, roundsPlayed int) string {
	if roundsPlayed == 0 {
		return "0.0"
	}
	value := float64(damage) / float64(roundsPlayed)
	return strings.ReplaceAll(fmt.Sprintf("%.1f", value), ",", ".")
}

func kastPct(kastRounds int, roundsPlayed int) string {
	if roundsPlayed == 0 {
		return "0.0"
	}
	value := (float64(kastRounds) / float64(roundsPlayed)) * 100
	return strings.ReplaceAll(fmt.Sprintf("%.1f", value), ",", ".")
}

func kpr(kills int, roundsPlayed int) float64 {
	if roundsPlayed == 0 {
		return 0
	}
	return float64(kills) / float64(roundsPlayed)
}

func dpr(deaths int, roundsPlayed int) float64 {
	if roundsPlayed == 0 {
		return 0
	}
	return float64(deaths) / float64(roundsPlayed)
}

func apr(assists int, roundsPlayed int) float64 {
	if roundsPlayed == 0 {
		return 0
	}
	return float64(assists) / float64(roundsPlayed)
}

func adrValue(damage int, roundsPlayed int) float64 {
	if roundsPlayed == 0 {
		return 0
	}
	return float64(damage) / float64(roundsPlayed)
}

func kastValue(kastRounds int, roundsPlayed int) float64 {
	if roundsPlayed == 0 {
		return 0
	}
	return (float64(kastRounds) / float64(roundsPlayed)) * 100
}

func impactRating(kills int, assists int, roundsPlayed int) float64 {
	// Fórmula aproximada usada para Rating 2.0
	return 2.13*kpr(kills, roundsPlayed) + 0.42*apr(assists, roundsPlayed) - 0.41
}

func rating2Base(kills int, deaths int, assists int, damage int, kastRounds int, roundsPlayed int) float64 {
	impact := impactRating(kills, assists, roundsPlayed)
	kast := kastValue(kastRounds, roundsPlayed)
	adr := adrValue(damage, roundsPlayed)
	return 0.0073*kast + 0.3591*kpr(kills, roundsPlayed) - 0.5329*dpr(deaths, roundsPlayed) + 0.2372*impact + 0.0032*adr + 0.1587
}

func swingValue(swingPoints float64, roundsPlayed int) float64 {
	if roundsPlayed == 0 {
		return 0
	}
	return swingPoints / float64(roundsPlayed)
}

func hltv3Proxy(kills int, deaths int, assists int, damage int, kastRounds int, roundsPlayed int, swing float64) float64 {
	// Proxy do HLTV 3.0:
	// parte do rating-base e injeta um ajuste contextual de swing.
	return rating2Base(kills, deaths, assists, damage, kastRounds, roundsPlayed) + (swing * 0.035)
}

func format2(value float64) string {
	return strings.ReplaceAll(fmt.Sprintf("%.2f", value), ",", ".")
}

func format1(value float64) string {
	return strings.ReplaceAll(fmt.Sprintf("%.1f", value), ",", ".")
}

func countAliveByTeam(p demoinfocs.Parser, team common.Team) int {
	alive := 0
	for _, player := range p.GameState().Participants().Playing() {
		if !isCompetitivePlayer(player) || player.Team != team {
			continue
		}
		if player.IsAlive() {
			alive++
		}
	}
	return alive
}

func clampAliveCount(v int) int {
	if v < 0 {
		return 0
	}
	if v > 5 {
		return 5
	}
	return v
}

func tWinProbability(tAlive int, ctAlive int, bombPlanted bool) float64 {
	tAlive = clampAliveCount(tAlive)
	ctAlive = clampAliveCount(ctAlive)

	if tAlive == 0 && ctAlive == 0 {
		return 50
	}
	if tAlive == 0 {
		return 0
	}
	if ctAlive == 0 {
		return 100
	}

	p := tWinProbTable[tAlive][ctAlive]
	if bombPlanted {
		// Pós-plant tende a favorecer Ts, sobretudo em situações parelhas.
		plantBoost := 3.0 - 0.4*math.Abs(float64(tAlive-ctAlive))
		if plantBoost < 1.0 {
			plantBoost = 1.0
		}
		p += plantBoost
		if p > 100 {
			p = 100
		}
	}
	return p
}

func ecoMultiplier(killerTeam common.Team, tEquip int, ctEquip int) float64 {
	if tEquip <= 0 || ctEquip <= 0 {
		return 1.0
	}

	var killerEquip, victimEquip float64
	if killerTeam == common.TeamTerrorists {
		killerEquip = float64(tEquip)
		victimEquip = float64(ctEquip)
	} else {
		killerEquip = float64(ctEquip)
		victimEquip = float64(tEquip)
	}

	ratio := killerEquip / victimEquip
	switch {
	case ratio < 1.0:
		// Underdog kill ganha mais valor.
		return 1.0 + (1.0-ratio)*0.45
	case ratio > 1.0:
		// Favorite kill vale menos.
		return 1.0 / (1.0 + (ratio-1.0)*0.45)
	default:
		return 1.0
	}
}

func parseMatchTeamsFromServerName(server string) (string, string) {
	if server == "" {
		return "", ""
	}

	// Ex.: "eBot :: BESTIA vs 100 Thieves Roobet"
	parts := strings.Split(server, "::")
	segment := strings.TrimSpace(parts[len(parts)-1])
	segment = strings.TrimSpace(strings.TrimPrefix(segment, "eBot"))
	segment = strings.TrimSpace(strings.TrimPrefix(segment, "-"))

	vsSplit := strings.Split(segment, " vs ")
	if len(vsSplit) != 2 {
		return "", ""
	}

	left := strings.TrimSpace(vsSplit[0])
	right := strings.TrimSpace(vsSplit[1])
	return left, right
}

func canonicalTeamName(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, "_", "")
	s = strings.ReplaceAll(s, "'", "")
	s = strings.ReplaceAll(s, "\"", "")
	return s
}

func loadTeamAliases(path string) map[string]string {
	aliases := make(map[string]string)

	f, err := os.Open(path)
	if err != nil {
		return aliases
	}
	defer f.Close()

	r := csv.NewReader(f)
	records, err := r.ReadAll()
	if err != nil {
		return aliases
	}

	for _, rec := range records {
		if len(rec) < 2 {
			continue
		}
		alias := strings.TrimSpace(rec[0])
		canonical := strings.TrimSpace(rec[1])
		if alias == "" || canonical == "" {
			continue
		}
		aliases[canonicalTeamName(alias)] = canonical
	}

	return aliases
}

func normalizeTeamName(name string, aliases map[string]string) string {
	raw := strings.TrimSpace(name)
	if raw == "" {
		return ""
	}
	key := canonicalTeamName(raw)
	if canonical, ok := aliases[key]; ok && canonical != "" {
		return canonical
	}
	return raw
}

func findTeamIDByName(targetName string, teamNameByID map[int]string) int {
	target := canonicalTeamName(targetName)
	if target == "" {
		return 0
	}

	// match exato
	for id, name := range teamNameByID {
		if canonicalTeamName(name) == target {
			return id
		}
	}

	// match aproximado por contenção
	for id, name := range teamNameByID {
		candidate := canonicalTeamName(name)
		if strings.Contains(candidate, target) || strings.Contains(target, candidate) {
			return id
		}
	}

	return 0
}

func findCanonicalTeamKey(targetName string, scoreByCanonical map[string]int) string {
	target := canonicalTeamName(targetName)
	if target == "" {
		return ""
	}
	if _, ok := scoreByCanonical[target]; ok {
		return target
	}
	for key := range scoreByCanonical {
		if strings.Contains(key, target) || strings.Contains(target, key) {
			return key
		}
	}
	return ""
}

func processDemoRows(demoPath string, teamAliases map[string]string) ([][]string, error) {
	f, err := os.Open(demoPath)
	if err != nil {
		return nil, fmt.Errorf("erro ao abrir demo: %w", err)
	}
	defer f.Close()

	p := demoinfocs.NewParser(f)
	defer p.Close()

	stats := make(map[string]*PlayerStats)
	firstKillDoneInRound := false
	roundLiveForStats := false
	firstKillWindowOpen := false
	roundKASTStates := make(map[string]*roundPlayerState)
	roundPlayerSide := make(map[string]common.Team)
	roundPendingTrades := make([]*pendingTradeDeath, 0)
	hasLiveRoundForKAST := false
	teamKillsThisRound := map[common.Team]int{
		common.TeamTerrorists:        0,
		common.TeamCounterTerrorists: 0,
	}
	roundPvPDeathCount := 0
	roundDamageToVictim := make(map[string]map[string]int)
	roundTEquipAtFreeze := 0
	roundCTEquipAtFreeze := 0
	teamNameByID := make(map[int]string)
	teamScoreCTByID := make(map[int]int)
	teamScoreTRByID := make(map[int]int)
	teamScoreCTByCanonical := make(map[string]int)
	teamScoreTRByCanonical := make(map[string]int)
	startingCTTeamID := 0
	startingTRTeamID := 0
	startingSidesLocked := false
	startingCTTeamName := ""
	startingTRTeamName := ""
	tradeWindowTicks := int(math.Round(p.TickRate() * 5))
	if tradeWindowTicks <= 0 {
		tradeWindowTicks = 320
	}

	p.RegisterEventHandler(func(e events.RoundStart) {
		firstKillDoneInRound = false
		roundLiveForStats = false
		firstKillWindowOpen = false
		roundKASTStates = make(map[string]*roundPlayerState)
		roundPlayerSide = make(map[string]common.Team)
		roundPendingTrades = roundPendingTrades[:0]
		hasLiveRoundForKAST = false
		roundDamageToVictim = make(map[string]map[string]int)
		roundTEquipAtFreeze = 0
		roundCTEquipAtFreeze = 0
	})

	p.RegisterEventHandler(func(e events.RoundFreezetimeEnd) {
		if p.GameState().IsMatchStarted() && !p.GameState().IsWarmupPeriod() {
			roundLiveForStats = true
			firstKillWindowOpen = true
			hasLiveRoundForKAST = true
			teamKillsThisRound[common.TeamTerrorists] = 0
			teamKillsThisRound[common.TeamCounterTerrorists] = 0
			roundPvPDeathCount = 0
			roundDamageToVictim = make(map[string]map[string]int)
			if tState := p.GameState().TeamTerrorists(); tState != nil {
				roundTEquipAtFreeze = tState.FreezeTimeEndEquipmentValue()
			}
			if ctState := p.GameState().TeamCounterTerrorists(); ctState != nil {
				roundCTEquipAtFreeze = ctState.FreezeTimeEndEquipmentValue()
				if ctState.ClanName() != "" {
					teamNameByID[ctState.ID()] = ctState.ClanName()
				}
				if !startingSidesLocked {
					startingCTTeamID = ctState.ID()
					startingCTTeamName = ctState.ClanName()
				}
			}
			if trState := p.GameState().TeamTerrorists(); trState != nil {
				if trState.ClanName() != "" {
					teamNameByID[trState.ID()] = trState.ClanName()
				}
				if !startingSidesLocked {
					startingTRTeamID = trState.ID()
					startingTRTeamName = trState.ClanName()
				}
			}
			if !startingSidesLocked && startingCTTeamID != 0 && startingTRTeamID != 0 {
				startingSidesLocked = true
			}
			roundKASTStates = make(map[string]*roundPlayerState)
			roundPlayerSide = make(map[string]common.Team)
			roundPendingTrades = roundPendingTrades[:0]
			for _, player := range p.GameState().Participants().Playing() {
				if !isCompetitivePlayer(player) {
					continue
				}
				playerStats := ensurePlayer(stats, player)
				if playerStats != nil {
					playerStats.RoundsPlayed++
					if sideStats := sideStatsForTeam(playerStats, player.Team); sideStats != nil {
						sideStats.RoundsPlayed++
					}
				}
				playerKey := playerKey(player)
				if playerKey != "" {
					roundKASTStates[playerKey] = &roundPlayerState{}
					roundPlayerSide[playerKey] = player.Team
					if playerStats != nil && playerStats.StartedSide == "" {
						if player.Team == common.TeamCounterTerrorists {
							playerStats.StartedSide = "CT"
						} else if player.Team == common.TeamTerrorists {
							playerStats.StartedSide = "TR"
						}
					}
				}
			}
		}
	})

	p.RegisterEventHandler(func(e events.RoundEnd) {
		if e.WinnerState != nil {
			winnerID := e.WinnerState.ID()
			if e.WinnerState.ClanName() != "" {
				teamNameByID[winnerID] = e.WinnerState.ClanName()
			}
			if e.Winner == common.TeamCounterTerrorists {
				teamScoreCTByID[winnerID]++
			} else if e.Winner == common.TeamTerrorists {
				teamScoreTRByID[winnerID]++
			}

			canonicalWinner := canonicalTeamName(e.WinnerState.ClanName())
			if canonicalWinner != "" {
				if e.Winner == common.TeamCounterTerrorists {
					teamScoreCTByCanonical[canonicalWinner]++
				} else if e.Winner == common.TeamTerrorists {
					teamScoreTRByCanonical[canonicalWinner]++
				}
			}
		}
		if e.LoserState != nil && e.LoserState.ClanName() != "" {
			teamNameByID[e.LoserState.ID()] = e.LoserState.ClanName()
		}

		// HLTV normalmente considera kills após o round ser decidido
		// (até o fim oficial), mas opening duels não.
		if hasLiveRoundForKAST {
			for key, state := range roundKASTStates {
				playerStats, ok := stats[key]
				if !ok || playerStats == nil {
					continue
				}
				if state.HadKill || state.HadAssist || !state.Died || state.HadTrade {
					playerStats.KASTRounds++
					if side, ok := roundPlayerSide[key]; ok {
						if sideStats := sideStatsForTeam(playerStats, side); sideStats != nil {
							sideStats.KASTRounds++
						}
					}
				}
			}
		}
		firstKillWindowOpen = false
		hasLiveRoundForKAST = false
		roundKASTStates = make(map[string]*roundPlayerState)
		roundPlayerSide = make(map[string]common.Team)
		roundPendingTrades = roundPendingTrades[:0]
		roundDamageToVictim = make(map[string]map[string]int)
	})

	p.RegisterEventHandler(func(e events.RoundEndOfficial) {
		roundLiveForStats = false
		firstKillWindowOpen = false
	})

	p.RegisterEventHandler(func(e events.Kill) {
		if !roundLiveForStats || !p.GameState().IsMatchStarted() || p.GameState().IsWarmupPeriod() {
			return
		}

		validPvPKill :=
			e.Killer != nil &&
				e.Victim != nil &&
				isCompetitivePlayer(e.Killer) &&
				isCompetitivePlayer(e.Victim) &&
				e.Killer != e.Victim &&
				e.Killer.Team != e.Victim.Team

		victimStats := ensurePlayer(stats, e.Victim)
		killerStats := ensurePlayer(stats, e.Killer)
		assisterStats := ensurePlayer(stats, e.Assister)

		// Durante o round "normal" conta death de jogador (inclui world/suicide).
		// Pós-RoundEnd, conta apenas death de kill PvP válida.
		if victimStats != nil && isCompetitivePlayer(e.Victim) {
			if firstKillWindowOpen || validPvPKill {
				victimStats.Deaths++
				if sideStats := sideStatsForTeam(victimStats, e.Victim.Team); sideStats != nil {
					sideStats.Deaths++
				}
				if roundLiveForStats {
					victimKey := playerKey(e.Victim)
					if victimKey != "" {
						if _, ok := roundKASTStates[victimKey]; !ok {
							roundKASTStates[victimKey] = &roundPlayerState{}
						}
						roundKASTStates[victimKey].Died = true
					}
				}
			}
		}

		// Kills/HS/FK apenas para eliminação válida contra adversário.
		if killerStats != nil && validPvPKill {
			killerStats.Kills++
			if sideStats := sideStatsForTeam(killerStats, e.Killer.Team); sideStats != nil {
				sideStats.Kills++
			}
			if e.IsHeadshot {
				killerStats.Headshots++
				if sideStats := sideStatsForTeam(killerStats, e.Killer.Team); sideStats != nil {
					sideStats.Headshots++
				}
			}

			if firstKillWindowOpen {
				killerKey := playerKey(e.Killer)
				if killerKey != "" {
					if _, ok := roundKASTStates[killerKey]; !ok {
						roundKASTStates[killerKey] = &roundPlayerState{}
					}
					roundKASTStates[killerKey].HadKill = true
				}
			}

			if firstKillWindowOpen && !firstKillDoneInRound {
				killerStats.FirstKills++
				if sideStats := sideStatsForTeam(killerStats, e.Killer.Team); sideStats != nil {
					sideStats.FirstKills++
				}
				if victimStats != nil {
					victimStats.FirstDeaths++
					if sideStats := sideStatsForTeam(victimStats, e.Victim.Team); sideStats != nil {
						sideStats.FirstDeaths++
					}
				}
				firstKillDoneInRound = true
			}
		}

		// Assist só para kill válida contra adversário.
		if assisterStats != nil &&
			validPvPKill &&
			e.Assister != nil &&
			isCompetitivePlayer(e.Assister) &&
			e.Assister != e.Killer &&
			e.Assister != e.Victim &&
			e.Assister.Team == e.Killer.Team {
			assisterStats.Assists++
			if sideStats := sideStatsForTeam(assisterStats, e.Assister.Team); sideStats != nil {
				sideStats.Assists++
			}
			if firstKillWindowOpen {
				assisterKey := playerKey(e.Assister)
				if assisterKey != "" && !e.AssistedFlash {
					if _, ok := roundKASTStates[assisterKey]; !ok {
						roundKASTStates[assisterKey] = &roundPlayerState{}
					}
					roundKASTStates[assisterKey].HadAssist = true
				}
			}
		}

		if firstKillWindowOpen && validPvPKill {
			teamKillsThisRound[e.Killer.Team]++

			victimKey := playerKey(e.Victim)
			killerKey := playerKey(e.Killer)
			if victimKey != "" && killerKey != "" {
				aliveTAfter := countAliveByTeam(p, common.TeamTerrorists)
				aliveCTAfter := countAliveByTeam(p, common.TeamCounterTerrorists)
				aliveTBefore := aliveTAfter
				aliveCTBefore := aliveCTAfter
				if e.Victim.Team == common.TeamTerrorists {
					aliveTBefore++
				} else if e.Victim.Team == common.TeamCounterTerrorists {
					aliveCTBefore++
				}

				bombPlanted := false
				if b := p.GameState().Bomb(); b != nil && b.Carrier == nil {
					bombPlanted = true
				}

				wpBeforeT := tWinProbability(aliveTBefore, aliveCTBefore, bombPlanted)
				wpAfterT := tWinProbability(aliveTAfter, aliveCTAfter, bombPlanted)
				deltaT := wpAfterT - wpBeforeT

				deltaForKillerTeam := deltaT
				if e.Killer.Team == common.TeamCounterTerrorists {
					deltaForKillerTeam = -deltaT
				}

				deltaForKillerTeam *= ecoMultiplier(e.Killer.Team, roundTEquipAtFreeze, roundCTEquipAtFreeze)

				currentTick := p.GameState().IngameTick()
				roundPvPDeathCount++
				roundPendingTrades = append(roundPendingTrades, &pendingTradeDeath{
					VictimKey:              victimKey,
					KillerKey:              killerKey,
					VictimTeam:             e.Victim.Team,
					DeathTick:              currentTick,
					VictimTeamKillsAtDeath: teamKillsThisRound[e.Victim.Team],
					DeathOrder:             roundPvPDeathCount,
				})

				var selectedPending *pendingTradeDeath
				for _, pending := range roundPendingTrades {
					if pending.Traded {
						continue
					}
					if pending.KillerKey != victimKey {
						continue
					}
					if currentTick-pending.DeathTick > tradeWindowTicks {
						continue
					}
					if e.Killer.Team != pending.VictimTeam {
						continue
					}
					// Para death de abertura, exige refrag direto do time da vítima.
					if pending.DeathOrder == 1 && teamKillsThisRound[pending.VictimTeam] != pending.VictimTeamKillsAtDeath+1 {
						continue
					}
					if selectedPending == nil || pending.DeathTick < selectedPending.DeathTick {
						selectedPending = pending
					}
				}
				if selectedPending != nil {
					if tradedState, ok := roundKASTStates[selectedPending.VictimKey]; ok && tradedState != nil {
						tradedState.HadTrade = true
					}
					selectedPending.Traded = true
				}

				// Divide crédito positivo por killer, dano, flash assist e trade.
				creditWeights := make(map[string]float64)
				creditWeights[killerKey] += 1.0

				totalDamage := 0
				if dmgByAttacker, ok := roundDamageToVictim[victimKey]; ok {
					for attackerKey, dmg := range dmgByAttacker {
						if dmg <= 0 {
							continue
						}
						attacker := stats[attackerKey]
						if attacker == nil {
							continue
						}
						totalDamage += dmg
					}
					if totalDamage > 0 {
						for attackerKey, dmg := range dmgByAttacker {
							if dmg <= 0 {
								continue
							}
							share := float64(dmg) / float64(totalDamage)
							creditWeights[attackerKey] += 0.55 * share
						}
					}
				}

				if e.AssistedFlash && e.Assister != nil {
					assisterKey := playerKey(e.Assister)
					if assisterKey != "" {
						creditWeights[assisterKey] += 0.25
					}
				}

				if selectedPending != nil {
					creditWeights[killerKey] += 0.20
				}

				totalCreditWeight := 0.0
				for key, w := range creditWeights {
					if w <= 0 {
						continue
					}
					if _, ok := stats[key]; !ok {
						continue
					}
					totalCreditWeight += w
				}
				if totalCreditWeight > 0 {
					for key, w := range creditWeights {
						if w <= 0 {
							continue
						}
						playerStats := stats[key]
						if playerStats == nil {
							continue
						}
						playerStats.SwingPoints += deltaForKillerTeam * (w / totalCreditWeight)
						if side, ok := roundPlayerSide[key]; ok {
							if sideStats := sideStatsForTeam(playerStats, side); sideStats != nil {
								sideStats.SwingPoints += deltaForKillerTeam * (w / totalCreditWeight)
							}
						}
					}
				}

				// Débito híbrido: maior parte no morto, restante distribuída no lado.
				victimDebit := deltaForKillerTeam * 0.60
				teamDebit := deltaForKillerTeam - victimDebit

				if victimStats != nil {
					victimStats.SwingPoints -= victimDebit
					if sideStats := sideStatsForTeam(victimStats, e.Victim.Team); sideStats != nil {
						sideStats.SwingPoints -= victimDebit
					}
				}

				teammatesAlive := make([]string, 0, 5)
				for _, pl := range p.GameState().Participants().Playing() {
					if !isCompetitivePlayer(pl) || pl.Team != e.Victim.Team {
						continue
					}
					key := playerKey(pl)
					if key == "" || key == victimKey {
						continue
					}
					if pl.IsAlive() {
						teammatesAlive = append(teammatesAlive, key)
					}
				}
				if len(teammatesAlive) > 0 {
					debitPerMate := teamDebit / float64(len(teammatesAlive))
					for _, key := range teammatesAlive {
						playerStats := stats[key]
						if playerStats != nil {
							playerStats.SwingPoints -= debitPerMate
							if sideStats := sideStatsForTeam(playerStats, e.Victim.Team); sideStats != nil {
								sideStats.SwingPoints -= debitPerMate
							}
						}
					}
				} else if victimStats != nil {
					// Sem colegas vivos, toda a queda fica no morto.
					victimStats.SwingPoints -= teamDebit
					if sideStats := sideStatsForTeam(victimStats, e.Victim.Team); sideStats != nil {
						sideStats.SwingPoints -= teamDebit
					}
				}
			}
		}
	})

	p.RegisterEventHandler(func(e events.PlayerHurt) {
		if !roundLiveForStats || !p.GameState().IsMatchStarted() || p.GameState().IsWarmupPeriod() {
			return
		}
		if e.Attacker == nil || e.Player == nil {
			return
		}
		if !isCompetitivePlayer(e.Attacker) || !isCompetitivePlayer(e.Player) {
			return
		}
		if e.Attacker == e.Player || e.Attacker.Team == e.Player.Team {
			return
		}
		if e.HealthDamageTaken <= 0 {
			return
		}

		attackerStats := ensurePlayer(stats, e.Attacker)
		if attackerStats != nil {
			attackerStats.DamageDealt += e.HealthDamageTaken
			if sideStats := sideStatsForTeam(attackerStats, e.Attacker.Team); sideStats != nil {
				sideStats.DamageDealt += e.HealthDamageTaken
			}
		}

		if firstKillWindowOpen {
			victimKey := playerKey(e.Player)
			attackerKey := playerKey(e.Attacker)
			if victimKey != "" && attackerKey != "" {
				if _, ok := roundDamageToVictim[victimKey]; !ok {
					roundDamageToVictim[victimKey] = make(map[string]int)
				}
				roundDamageToVictim[victimKey][attackerKey] += e.HealthDamageTaken
			}
		}
	})

	if err := p.ParseToEnd(); err != nil {
		return nil, fmt.Errorf("erro parseando demo: %w", err)
	}

	header := p.Header()
	demoFileName := demoPath
	if fi, err := os.Stat(demoPath); err == nil {
		demoFileName = fi.Name()
	}

	demoDate := ""
	if fi, err := os.Stat(demoPath); err == nil {
		demoDate = fi.ModTime().Format("2006-01-02 15:04:05")
	}

	teamCT := ""
	teamTR := ""
	matchTeam1 := ""
	matchTeam2 := ""
	scoreCT := 0
	scoreTR := 0
	if ctState := p.GameState().TeamCounterTerrorists(); ctState != nil {
		teamCT = ctState.ClanName()
		scoreCT = ctState.Score()
	}
	if trState := p.GameState().TeamTerrorists(); trState != nil {
		teamTR = trState.ClanName()
		scoreTR = trState.Score()
	}
	matchTeam1, matchTeam2 = parseMatchTeamsFromServerName(header.ServerName)
	matchTeam1Norm := normalizeTeamName(matchTeam1, teamAliases)
	matchTeam2Norm := normalizeTeamName(matchTeam2, teamAliases)

	startingCTTeam := startingCTTeamName
	startingTRTeam := startingTRTeamName
	if startingCTTeam == "" {
		startingCTTeam = teamNameByID[startingCTTeamID]
	}
	if startingTRTeam == "" {
		startingTRTeam = teamNameByID[startingTRTeamID]
	}
	if startingCTTeam == "" {
		startingCTTeam = teamCT
	}
	if startingTRTeam == "" {
		startingTRTeam = teamTR
	}
	startingCTTeamNorm := normalizeTeamName(startingCTTeam, teamAliases)
	startingTRTeamNorm := normalizeTeamName(startingTRTeam, teamAliases)

	team1ID := findTeamIDByName(matchTeam1, teamNameByID)
	team2ID := findTeamIDByName(matchTeam2, teamNameByID)

	if team1ID == 0 && canonicalTeamName(matchTeam1) == canonicalTeamName(startingCTTeam) {
		team1ID = startingCTTeamID
	}
	if team1ID == 0 && canonicalTeamName(matchTeam1) == canonicalTeamName(startingTRTeam) {
		team1ID = startingTRTeamID
	}
	if team2ID == 0 && canonicalTeamName(matchTeam2) == canonicalTeamName(startingCTTeam) {
		team2ID = startingCTTeamID
	}
	if team2ID == 0 && canonicalTeamName(matchTeam2) == canonicalTeamName(startingTRTeam) {
		team2ID = startingTRTeamID
	}

	team1ScoreCT := 0
	team1ScoreTR := 0
	team2ScoreCT := 0
	team2ScoreTR := 0
	team1Canonical := findCanonicalTeamKey(matchTeam1, teamScoreCTByCanonical)
	team2Canonical := findCanonicalTeamKey(matchTeam2, teamScoreCTByCanonical)
	if team1Canonical == "" && team1ID != 0 {
		team1Canonical = canonicalTeamName(teamNameByID[team1ID])
	}
	if team2Canonical == "" && team2ID != 0 {
		team2Canonical = canonicalTeamName(teamNameByID[team2ID])
	}
	if team1Canonical != "" {
		team1ScoreCT = teamScoreCTByCanonical[team1Canonical]
		team1ScoreTR = teamScoreTRByCanonical[team1Canonical]
	}
	if team2Canonical != "" {
		team2ScoreCT = teamScoreCTByCanonical[team2Canonical]
		team2ScoreTR = teamScoreTRByCanonical[team2Canonical]
	}

	// Ordena por kills (desc), depois deaths (asc), depois nome
	list := make([]*PlayerStats, 0, len(stats))
	for _, s := range stats {
		list = append(list, s)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Kills != list[j].Kills {
			return list[i].Kills > list[j].Kills
		}
		if list[i].Deaths != list[j].Deaths {
			return list[i].Deaths < list[j].Deaths
		}
		return list[i].Name < list[j].Name
	})

	rows := make([][]string, 0, len(list))
	for _, s := range list {
		impact := impactRating(s.Kills, s.Assists, s.RoundsPlayed)

		row := []string{
			demoFileName,
			demoDate,
			header.MapName,
			header.ServerName,
			matchTeam1,
			matchTeam2,
			matchTeam1Norm,
			matchTeam2Norm,
			startingCTTeam,
			startingTRTeam,
			startingCTTeamNorm,
			startingTRTeamNorm,
			strconv.Itoa(scoreCT),
			strconv.Itoa(scoreTR),
			strconv.Itoa(team1ScoreCT),
			strconv.Itoa(team1ScoreTR),
			strconv.Itoa(team2ScoreCT),
			strconv.Itoa(team2ScoreTR),
			s.Name,
			strconv.FormatUint(s.SteamID64, 10),
			strconv.Itoa(s.Kills),
			strconv.Itoa(s.Deaths),
			format2(kpr(s.Kills, s.RoundsPlayed)),
			format2(dpr(s.Deaths, s.RoundsPlayed)),
			kdr(s.Kills, s.Deaths),
			strconv.Itoa(s.Assists),
			strconv.Itoa(s.Headshots),
			adr(s.DamageDealt, s.RoundsPlayed),
			kastPct(s.KASTRounds, s.RoundsPlayed),
			format2(impact),
			s.StartedSide,
			func() string {
				if s.StartedSide == "CT" {
					return startingCTTeamNorm
				}
				if s.StartedSide == "TR" {
					return startingTRTeamNorm
				}
				return ""
			}(),
			strconv.Itoa(s.FirstKills),
			strconv.Itoa(s.FirstDeaths),
			openingDuelWinPct(s.FirstKills, s.FirstDeaths),

			strconv.Itoa(s.CT.RoundsPlayed),
			strconv.Itoa(s.CT.Kills),
			strconv.Itoa(s.CT.Deaths),
			format2(kpr(s.CT.Kills, s.CT.RoundsPlayed)),
			format2(dpr(s.CT.Deaths, s.CT.RoundsPlayed)),
			kdr(s.CT.Kills, s.CT.Deaths),
			strconv.Itoa(s.CT.Assists),
			strconv.Itoa(s.CT.Headshots),
			adr(s.CT.DamageDealt, s.CT.RoundsPlayed),
			kastPct(s.CT.KASTRounds, s.CT.RoundsPlayed),
			strconv.Itoa(s.CT.FirstKills),
			strconv.Itoa(s.CT.FirstDeaths),
			openingDuelWinPct(s.CT.FirstKills, s.CT.FirstDeaths),

			strconv.Itoa(s.TR.RoundsPlayed),
			strconv.Itoa(s.TR.Kills),
			strconv.Itoa(s.TR.Deaths),
			format2(kpr(s.TR.Kills, s.TR.RoundsPlayed)),
			format2(dpr(s.TR.Deaths, s.TR.RoundsPlayed)),
			kdr(s.TR.Kills, s.TR.Deaths),
			strconv.Itoa(s.TR.Assists),
			strconv.Itoa(s.TR.Headshots),
			adr(s.TR.DamageDealt, s.TR.RoundsPlayed),
			kastPct(s.TR.KASTRounds, s.TR.RoundsPlayed),
			strconv.Itoa(s.TR.FirstKills),
			strconv.Itoa(s.TR.FirstDeaths),
			openingDuelWinPct(s.TR.FirstKills, s.TR.FirstDeaths),
		}
		rows = append(rows, row)
	}

	return rows, nil
}

func csvHeader() []string {
	return []string{
		"demo_file", "demo_date", "map_name", "server_name", "match_team_1", "match_team_2", "match_team_1_norm", "match_team_2_norm", "starting_ct_team", "starting_tr_team", "starting_ct_team_norm", "starting_tr_team_norm", "score_ct", "score_tr", "team_1_score_ct", "team_1_score_tr", "team_2_score_ct", "team_2_score_tr",
		"name", "steam_id64",
		"kills", "deaths", "kpr", "dpr", "kdr", "assists", "headshots", "adr", "kast", "impact", "started_side", "team_norm", "first_kills", "first_deaths", "opening_duel_win_pct",
		"rounds_ct", "kills_ct", "deaths_ct", "kpr_ct", "dpr_ct", "kdr_ct", "assists_ct", "headshots_ct", "adr_ct", "kast_ct", "first_kills_ct", "first_deaths_ct", "opening_duel_win_pct_ct",
		"rounds_tr", "kills_tr", "deaths_tr", "kpr_tr", "dpr_tr", "kdr_tr", "assists_tr", "headshots_tr", "adr_tr", "kast_tr", "first_kills_tr", "first_deaths_tr", "opening_duel_win_pct_tr",
	}
}

func buildHeaderIndex(header []string) map[string]int {
	idx := make(map[string]int, len(header))
	for i, col := range header {
		idx[col] = i
	}
	return idx
}

func sortSet(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for v := range m {
		if strings.TrimSpace(v) == "" {
			continue
		}
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

func teamRawFromRow(row []string, idx map[string]int) string {
	startedSide := row[idx["started_side"]]
	if startedSide == "CT" {
		return row[idx["starting_ct_team"]]
	}
	if startedSide == "TR" {
		return row[idx["starting_tr_team"]]
	}
	return ""
}

func writeTeamLineupsCSV(allRows [][]string, outPath string) error {
	header := csvHeader()
	idx := buildHeaderIndex(header)

	needed := []string{"demo_file", "name", "steam_id64", "team_norm", "started_side", "starting_ct_team", "starting_tr_team"}
	for _, col := range needed {
		if _, ok := idx[col]; !ok {
			return fmt.Errorf("coluna obrigatória ausente para lineups: %s", col)
		}
	}

	type player struct {
		name string
		id   string
	}
	type matchTeam struct {
		teamNorm string
		players  map[string]string
		rawNames map[string]struct{}
		demoFile string
	}

	perDemoTeam := make(map[string]*matchTeam)
	for _, row := range allRows {
		if len(row) <= idx["team_norm"] {
			continue
		}

		teamNorm := strings.TrimSpace(row[idx["team_norm"]])
		if teamNorm == "" {
			continue
		}

		demoFile := strings.TrimSpace(row[idx["demo_file"]])
		if demoFile == "" {
			continue
		}

		playerName := strings.TrimSpace(row[idx["name"]])
		steamID := strings.TrimSpace(row[idx["steam_id64"]])
		if playerName == "" || steamID == "" || steamID == "0" {
			continue
		}

		key := demoFile + "||" + teamNorm
		if _, ok := perDemoTeam[key]; !ok {
			perDemoTeam[key] = &matchTeam{
				teamNorm: teamNorm,
				players:  make(map[string]string),
				rawNames: make(map[string]struct{}),
				demoFile: demoFile,
			}
		}

		perDemoTeam[key].players[steamID] = playerName
		raw := strings.TrimSpace(teamRawFromRow(row, idx))
		if raw != "" {
			perDemoTeam[key].rawNames[raw] = struct{}{}
		}
	}

	type lineupAgg struct {
		teamNorm  string
		signature string
		players   map[string]string
		rawNames  map[string]struct{}
		demoFiles map[string]struct{}
		matches   int
	}

	aggByTeamLine := make(map[string]*lineupAgg)
	for _, mt := range perDemoTeam {
		ids := make([]string, 0, len(mt.players))
		for id := range mt.players {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		signature := strings.Join(ids, "|")
		if signature == "" {
			continue
		}

		aggKey := mt.teamNorm + "||" + signature
		if _, ok := aggByTeamLine[aggKey]; !ok {
			aggByTeamLine[aggKey] = &lineupAgg{
				teamNorm:  mt.teamNorm,
				signature: signature,
				players:   make(map[string]string),
				rawNames:  make(map[string]struct{}),
				demoFiles: make(map[string]struct{}),
			}
		}

		agg := aggByTeamLine[aggKey]
		for id, name := range mt.players {
			agg.players[id] = name
		}
		for raw := range mt.rawNames {
			agg.rawNames[raw] = struct{}{}
		}
		agg.demoFiles[mt.demoFile] = struct{}{}
		agg.matches++
	}

	aggs := make([]*lineupAgg, 0, len(aggByTeamLine))
	for _, a := range aggByTeamLine {
		aggs = append(aggs, a)
	}
	sort.Slice(aggs, func(i, j int) bool {
		if aggs[i].teamNorm != aggs[j].teamNorm {
			return aggs[i].teamNorm < aggs[j].teamNorm
		}
		if aggs[i].matches != aggs[j].matches {
			return aggs[i].matches > aggs[j].matches
		}
		return aggs[i].signature < aggs[j].signature
	})

	type teamRank struct {
		lastTeam string
		lastRank int
	}
	rankState := teamRank{}

	out, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer out.Close()

	w := csv.NewWriter(out)
	defer w.Flush()

	if err := w.Write([]string{"team_norm", "lineup_rank", "matches", "players", "steam_ids", "raw_team_names", "demo_files"}); err != nil {
		return err
	}

	for _, agg := range aggs {
		if agg.teamNorm != rankState.lastTeam {
			rankState.lastTeam = agg.teamNorm
			rankState.lastRank = 1
		} else {
			rankState.lastRank++
		}

		playerList := make([]player, 0, len(agg.players))
		for id, name := range agg.players {
			playerList = append(playerList, player{name: name, id: id})
		}
		sort.Slice(playerList, func(i, j int) bool {
			if playerList[i].name != playerList[j].name {
				return playerList[i].name < playerList[j].name
			}
			return playerList[i].id < playerList[j].id
		})

		names := make([]string, 0, len(playerList))
		ids := make([]string, 0, len(playerList))
		for _, p := range playerList {
			names = append(names, p.name)
			ids = append(ids, p.id)
		}

		row := []string{
			agg.teamNorm,
			strconv.Itoa(rankState.lastRank),
			strconv.Itoa(agg.matches),
			strings.Join(names, " | "),
			strings.Join(ids, " | "),
			strings.Join(sortSet(agg.rawNames), " | "),
			strings.Join(sortSet(agg.demoFiles), " | "),
		}
		if err := w.Write(row); err != nil {
			return err
		}
	}

	return nil
}

func atoiSafe(v string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(v))
	return n
}

func f64Safe(v string) float64 {
	n, _ := strconv.ParseFloat(strings.TrimSpace(v), 64)
	return n
}

func loadTeamAliasPairs(path string) [][2]string {
	pairs := make([][2]string, 0)

	f, err := os.Open(path)
	if err != nil {
		return pairs
	}
	defer f.Close()

	r := csv.NewReader(f)
	records, err := r.ReadAll()
	if err != nil {
		return pairs
	}

	for _, rec := range records {
		if len(rec) < 2 {
			continue
		}
		alias := strings.TrimSpace(rec[0])
		canonical := strings.TrimSpace(rec[1])
		if alias == "" || canonical == "" {
			continue
		}
		pairs = append(pairs, [2]string{alias, canonical})
	}
	return pairs
}

func schemaSQL() []string {
	return []string{
		`PRAGMA foreign_keys = ON;`,
		`CREATE TABLE IF NOT EXISTS teams (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE
		);`,
		`CREATE TABLE IF NOT EXISTS team_aliases (
			alias TEXT PRIMARY KEY,
			team_id INTEGER NOT NULL,
			FOREIGN KEY(team_id) REFERENCES teams(id)
		);`,
		`CREATE TABLE IF NOT EXISTS players (
			steam_id64 TEXT PRIMARY KEY,
			name TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS matches (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			demo_file TEXT NOT NULL UNIQUE,
			demo_hash TEXT,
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
		);`,
		`CREATE TABLE IF NOT EXISTS player_match_stats (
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
			PRIMARY KEY(match_id, steam_id64),
			FOREIGN KEY(match_id) REFERENCES matches(id),
			FOREIGN KEY(steam_id64) REFERENCES players(steam_id64),
			FOREIGN KEY(team_id) REFERENCES teams(id)
		);`,
		`CREATE TABLE IF NOT EXISTS player_match_side_stats (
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
			PRIMARY KEY(match_id, steam_id64, side),
			FOREIGN KEY(match_id) REFERENCES matches(id),
			FOREIGN KEY(steam_id64) REFERENCES players(steam_id64)
		);`,
		`CREATE TABLE IF NOT EXISTS team_lineups (
			team_norm TEXT NOT NULL,
			lineup_rank INTEGER NOT NULL,
			matches INTEGER NOT NULL,
			players TEXT NOT NULL,
			steam_ids TEXT NOT NULL,
			raw_team_names TEXT,
			demo_files TEXT,
			PRIMARY KEY(team_norm, lineup_rank)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_matches_map_date ON matches(map_name, demo_date);`,
		`CREATE INDEX IF NOT EXISTS idx_stats_steam_match ON player_match_stats(steam_id64, match_id);`,
		`CREATE INDEX IF NOT EXISTS idx_stats_team ON player_match_stats(team_id);`,
	}
}

func schemaSQLPostgres() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS teams (
			id BIGSERIAL PRIMARY KEY,
			name TEXT NOT NULL UNIQUE
		);`,
		`CREATE TABLE IF NOT EXISTS team_aliases (
			alias TEXT PRIMARY KEY,
			team_id BIGINT NOT NULL REFERENCES teams(id)
		);`,
		`CREATE TABLE IF NOT EXISTS players (
			steam_id64 TEXT PRIMARY KEY,
			name TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS matches (
			id BIGSERIAL PRIMARY KEY,
			demo_file TEXT NOT NULL UNIQUE,
			demo_hash TEXT,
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
		);`,
		`CREATE TABLE IF NOT EXISTS player_match_stats (
			match_id BIGINT NOT NULL REFERENCES matches(id),
			steam_id64 TEXT NOT NULL REFERENCES players(steam_id64),
			team_id BIGINT REFERENCES teams(id),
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
			PRIMARY KEY(match_id, steam_id64)
		);`,
		`CREATE TABLE IF NOT EXISTS player_match_side_stats (
			match_id BIGINT NOT NULL REFERENCES matches(id),
			steam_id64 TEXT NOT NULL REFERENCES players(steam_id64),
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
			PRIMARY KEY(match_id, steam_id64, side)
		);`,
		`CREATE TABLE IF NOT EXISTS team_lineups (
			team_norm TEXT NOT NULL,
			lineup_rank INTEGER NOT NULL,
			matches INTEGER NOT NULL,
			players TEXT NOT NULL,
			steam_ids TEXT NOT NULL,
			raw_team_names TEXT,
			demo_files TEXT,
			PRIMARY KEY(team_norm, lineup_rank)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_matches_map_date ON matches(map_name, demo_date);`,
		`CREATE INDEX IF NOT EXISTS idx_stats_steam_match ON player_match_stats(steam_id64, match_id);`,
		`CREATE INDEX IF NOT EXISTS idx_stats_team ON player_match_stats(team_id);`,
	}
}

func ensureSchema(db *sql.DB) error {
	stmts := schemaSQL()
	if sqlDialect == dbconn.DialectPostgres {
		stmts = schemaSQLPostgres()
	}
	for _, stmt := range stmts {
		if _, err := execDB(db, stmt); err != nil {
			return err
		}
	}
	ok, err := hasColumn(db, "matches", "demo_hash")
	if err != nil {
		return err
	}
	if !ok {
		if _, err := execDB(db, `ALTER TABLE matches ADD COLUMN demo_hash TEXT`); err != nil {
			return err
		}
	}
	if _, err := execDB(db, `CREATE UNIQUE INDEX IF NOT EXISTS idx_matches_demo_hash ON matches(demo_hash) WHERE demo_hash IS NOT NULL AND demo_hash <> ''`); err != nil {
		return err
	}
	return nil
}

func hasColumn(db *sql.DB, tableName, columnName string) (bool, error) {
	if sqlDialect == dbconn.DialectPostgres {
		var count int
		err := queryRowDB(db, `
			SELECT COUNT(1)
			FROM information_schema.columns
			WHERE table_schema = 'public'
			  AND table_name = ?
			  AND column_name = ?
		`, tableName, columnName).Scan(&count)
		if err != nil {
			return false, err
		}
		return count > 0, nil
	}

	rows, err := queryDB(db, fmt.Sprintf("PRAGMA table_info(%s)", tableName))
	if err != nil {
		return false, err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			cid       int
			name      string
			colType   string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return false, err
		}
		if name == columnName {
			return true, nil
		}
	}
	return false, rows.Err()
}

func ensureTeam(tx *sql.Tx, cache map[string]int64, teamNorm string) (int64, error) {
	teamNorm = strings.TrimSpace(teamNorm)
	if teamNorm == "" {
		return 0, nil
	}
	if id, ok := cache[teamNorm]; ok {
		return id, nil
	}

	var id int64
	err := queryRowTx(tx, `SELECT id FROM teams WHERE name = ?`, teamNorm).Scan(&id)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		id, err = insertIDTx(tx, `INSERT INTO teams(name) VALUES (?)`, teamNorm)
		if err != nil {
			return 0, err
		}
	}

	cache[teamNorm] = id
	return id, nil
}

func addAlias(tx *sql.Tx, alias string, teamID int64) error {
	alias = strings.TrimSpace(alias)
	if alias == "" || teamID == 0 {
		return nil
	}
	_, err := execTx(tx, `INSERT INTO team_aliases(alias, team_id) VALUES (?, ?) ON CONFLICT(alias) DO UPDATE SET team_id = excluded.team_id`, alias, teamID)
	return err
}

func writeSQLite(allRows [][]string, demoHashes map[string]string, aliasesPath, dbPath string) error {
	db, err := openProjectDB(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	if err := ensureSchema(db); err != nil {
		return err
	}

	header := csvHeader()
	idx := buildHeaderIndex(header)

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	teamCache := make(map[string]int64)

	teamFields := []string{
		"match_team_1_norm", "match_team_2_norm", "starting_ct_team_norm", "starting_tr_team_norm", "team_norm",
	}
	for _, row := range allRows {
		if len(row) < len(header) {
			continue
		}
		for _, col := range teamFields {
			if _, err := ensureTeam(tx, teamCache, row[idx[col]]); err != nil {
				return err
			}
		}
	}

	for _, pair := range loadTeamAliasPairs(aliasesPath) {
		canonical := pair[1]
		id, err := ensureTeam(tx, teamCache, canonical)
		if err != nil {
			return err
		}
		if err := addAlias(tx, pair[0], id); err != nil {
			return err
		}
	}

	for _, row := range allRows {
		if len(row) < len(header) {
			continue
		}

		matchTeam1Norm := row[idx["match_team_1_norm"]]
		matchTeam2Norm := row[idx["match_team_2_norm"]]
		startingCTNorm := row[idx["starting_ct_team_norm"]]
		startingTRNorm := row[idx["starting_tr_team_norm"]]

		team1ID, _ := ensureTeam(tx, teamCache, matchTeam1Norm)
		team2ID, _ := ensureTeam(tx, teamCache, matchTeam2Norm)
		startCTID, _ := ensureTeam(tx, teamCache, startingCTNorm)
		startTRID, _ := ensureTeam(tx, teamCache, startingTRNorm)

		if err := addAlias(tx, row[idx["match_team_1"]], team1ID); err != nil {
			return err
		}
		if err := addAlias(tx, row[idx["match_team_2"]], team2ID); err != nil {
			return err
		}
		if err := addAlias(tx, row[idx["starting_ct_team"]], startCTID); err != nil {
			return err
		}
		if err := addAlias(tx, row[idx["starting_tr_team"]], startTRID); err != nil {
			return err
		}

		_, err = execTx(tx, `
			INSERT INTO matches(
				demo_file, demo_hash, demo_date, map_name, server_name, match_team_1, match_team_2,
				match_team_1_norm, match_team_2_norm, starting_ct_team, starting_tr_team,
				starting_ct_team_norm, starting_tr_team_norm, score_ct, score_tr, team_1_score_ct, team_1_score_tr, team_2_score_ct, team_2_score_tr
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(demo_file) DO UPDATE SET
				demo_hash=excluded.demo_hash,
				demo_date=excluded.demo_date,
				map_name=excluded.map_name,
				server_name=excluded.server_name,
				match_team_1=excluded.match_team_1,
				match_team_2=excluded.match_team_2,
				match_team_1_norm=excluded.match_team_1_norm,
				match_team_2_norm=excluded.match_team_2_norm,
				starting_ct_team=excluded.starting_ct_team,
				starting_tr_team=excluded.starting_tr_team,
				starting_ct_team_norm=excluded.starting_ct_team_norm,
				starting_tr_team_norm=excluded.starting_tr_team_norm,
				score_ct=excluded.score_ct,
				score_tr=excluded.score_tr,
				team_1_score_ct=excluded.team_1_score_ct,
				team_1_score_tr=excluded.team_1_score_tr,
				team_2_score_ct=excluded.team_2_score_ct,
				team_2_score_tr=excluded.team_2_score_tr
		`,
			row[idx["demo_file"]],
			demoHashes[row[idx["demo_file"]]],
			row[idx["demo_date"]],
			row[idx["map_name"]],
			row[idx["server_name"]],
			row[idx["match_team_1"]],
			row[idx["match_team_2"]],
			matchTeam1Norm,
			matchTeam2Norm,
			row[idx["starting_ct_team"]],
			row[idx["starting_tr_team"]],
			startingCTNorm,
			startingTRNorm,
			atoiSafe(row[idx["score_ct"]]),
			atoiSafe(row[idx["score_tr"]]),
			atoiSafe(row[idx["team_1_score_ct"]]),
			atoiSafe(row[idx["team_1_score_tr"]]),
			atoiSafe(row[idx["team_2_score_ct"]]),
			atoiSafe(row[idx["team_2_score_tr"]]),
		)
		if err != nil {
			return err
		}

		var matchID int64
		if err := queryRowTx(tx, `SELECT id FROM matches WHERE demo_file = ?`, row[idx["demo_file"]]).Scan(&matchID); err != nil {
			return err
		}

		steamID := row[idx["steam_id64"]]
		_, err = execTx(tx, `INSERT INTO players(steam_id64, name) VALUES (?, ?) ON CONFLICT(steam_id64) DO UPDATE SET name = excluded.name`,
			steamID, row[idx["name"]])
		if err != nil {
			return err
		}

		teamNorm := row[idx["team_norm"]]
		teamID, err := ensureTeam(tx, teamCache, teamNorm)
		if err != nil {
			return err
		}
		var teamIDArg any = nil
		if teamID > 0 {
			teamIDArg = teamID
		}

		_, err = execTx(tx, `
			INSERT INTO player_match_stats(
				match_id, steam_id64, team_id, team_norm, started_side,
				kills, deaths, kpr, dpr, kdr, assists, headshots, adr, kast, impact,
				first_kills, first_deaths, opening_duel_win_pct
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(match_id, steam_id64) DO UPDATE SET
				team_id=excluded.team_id,
				team_norm=excluded.team_norm,
				started_side=excluded.started_side,
				kills=excluded.kills,
				deaths=excluded.deaths,
				kpr=excluded.kpr,
				dpr=excluded.dpr,
				kdr=excluded.kdr,
				assists=excluded.assists,
				headshots=excluded.headshots,
				adr=excluded.adr,
				kast=excluded.kast,
				impact=excluded.impact,
				first_kills=excluded.first_kills,
				first_deaths=excluded.first_deaths,
				opening_duel_win_pct=excluded.opening_duel_win_pct
		`,
			matchID, steamID, teamIDArg, teamNorm, row[idx["started_side"]],
			atoiSafe(row[idx["kills"]]), atoiSafe(row[idx["deaths"]]), f64Safe(row[idx["kpr"]]), f64Safe(row[idx["dpr"]]), f64Safe(row[idx["kdr"]]),
			atoiSafe(row[idx["assists"]]), atoiSafe(row[idx["headshots"]]), f64Safe(row[idx["adr"]]), f64Safe(row[idx["kast"]]), f64Safe(row[idx["impact"]]),
			atoiSafe(row[idx["first_kills"]]), atoiSafe(row[idx["first_deaths"]]), f64Safe(row[idx["opening_duel_win_pct"]]),
		)
		if err != nil {
			return err
		}

		_, err = execTx(tx, `
			INSERT INTO player_match_side_stats(
				match_id, steam_id64, side, rounds, kills, deaths, kpr, dpr, kdr, assists, headshots, adr, kast, first_kills, first_deaths, opening_duel_win_pct
			) VALUES (?, ?, 'CT', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(match_id, steam_id64, side) DO UPDATE SET
				rounds=excluded.rounds,
				kills=excluded.kills,
				deaths=excluded.deaths,
				kpr=excluded.kpr,
				dpr=excluded.dpr,
				kdr=excluded.kdr,
				assists=excluded.assists,
				headshots=excluded.headshots,
				adr=excluded.adr,
				kast=excluded.kast,
				first_kills=excluded.first_kills,
				first_deaths=excluded.first_deaths,
				opening_duel_win_pct=excluded.opening_duel_win_pct
		`,
			matchID, steamID,
			atoiSafe(row[idx["rounds_ct"]]), atoiSafe(row[idx["kills_ct"]]), atoiSafe(row[idx["deaths_ct"]]),
			f64Safe(row[idx["kpr_ct"]]), f64Safe(row[idx["dpr_ct"]]), f64Safe(row[idx["kdr_ct"]]),
			atoiSafe(row[idx["assists_ct"]]), atoiSafe(row[idx["headshots_ct"]]), f64Safe(row[idx["adr_ct"]]), f64Safe(row[idx["kast_ct"]]),
			atoiSafe(row[idx["first_kills_ct"]]), atoiSafe(row[idx["first_deaths_ct"]]), f64Safe(row[idx["opening_duel_win_pct_ct"]]),
		)
		if err != nil {
			return err
		}

		_, err = execTx(tx, `
			INSERT INTO player_match_side_stats(
				match_id, steam_id64, side, rounds, kills, deaths, kpr, dpr, kdr, assists, headshots, adr, kast, first_kills, first_deaths, opening_duel_win_pct
			) VALUES (?, ?, 'TR', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(match_id, steam_id64, side) DO UPDATE SET
				rounds=excluded.rounds,
				kills=excluded.kills,
				deaths=excluded.deaths,
				kpr=excluded.kpr,
				dpr=excluded.dpr,
				kdr=excluded.kdr,
				assists=excluded.assists,
				headshots=excluded.headshots,
				adr=excluded.adr,
				kast=excluded.kast,
				first_kills=excluded.first_kills,
				first_deaths=excluded.first_deaths,
				opening_duel_win_pct=excluded.opening_duel_win_pct
		`,
			matchID, steamID,
			atoiSafe(row[idx["rounds_tr"]]), atoiSafe(row[idx["kills_tr"]]), atoiSafe(row[idx["deaths_tr"]]),
			f64Safe(row[idx["kpr_tr"]]), f64Safe(row[idx["dpr_tr"]]), f64Safe(row[idx["kdr_tr"]]),
			atoiSafe(row[idx["assists_tr"]]), atoiSafe(row[idx["headshots_tr"]]), f64Safe(row[idx["adr_tr"]]), f64Safe(row[idx["kast_tr"]]),
			atoiSafe(row[idx["first_kills_tr"]]), atoiSafe(row[idx["first_deaths_tr"]]), f64Safe(row[idx["opening_duel_win_pct_tr"]]),
		)
		if err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	tx = nil
	return nil
}

func writeQueryExamples(path string) error {
	content := strings.Join([]string{
		"-- 1) Times no banco",
		"SELECT id, name FROM teams ORDER BY name;",
		"",
		"-- 2) Lines por time (sem mapa)",
		"SELECT team_norm, lineup_rank, matches, players",
		"FROM team_lineups",
		"ORDER BY team_norm, lineup_rank;",
		"",
		"-- 3) Media de kills no Dust2 quando começou CT",
		"SELECT p.name, AVG(s.kills) AS avg_kills, COUNT(*) AS mapas",
		"FROM player_match_stats s",
		"JOIN players p ON p.steam_id64 = s.steam_id64",
		"JOIN matches m ON m.id = s.match_id",
		"WHERE LOWER(m.map_name) IN ('de_dust2','dust2')",
		"  AND s.started_side = 'CT'",
		"GROUP BY p.steam_id64, p.name",
		"ORDER BY avg_kills DESC;",
		"",
		"-- 4) Top KPR (minimo 3 mapas)",
		"SELECT p.name, s.team_norm, AVG(s.kpr) AS avg_kpr, COUNT(*) AS mapas",
		"FROM player_match_stats s",
		"JOIN players p ON p.steam_id64 = s.steam_id64",
		"GROUP BY p.steam_id64, p.name, s.team_norm",
		"HAVING COUNT(*) >= 3",
		"ORDER BY avg_kpr DESC",
		"LIMIT 20;",
		"",
	}, "\n")
	return os.WriteFile(path, []byte(content), 0644)
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func backfillDemoHashes(dbPath string, demoPaths []string) error {
	if _, err := os.Stat(dbPath); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	db, err := openProjectDB(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	if err := ensureSchema(db); err != nil {
		return err
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	for _, p := range demoPaths {
		hash, err := fileSHA256(p)
		if err != nil {
			return err
		}
		_, err = execTx(tx, `UPDATE matches SET demo_hash = ? WHERE demo_file = ? AND (demo_hash IS NULL OR demo_hash = '')`, hash, filepath.Base(p))
		if err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	tx = nil
	return nil
}

func knownDemoHashes(dbPath string) (map[string]bool, error) {
	known := make(map[string]bool)
	if _, err := os.Stat(dbPath); err != nil {
		if os.IsNotExist(err) {
			return known, nil
		}
		return nil, err
	}

	db, err := openProjectDB(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	if err := ensureSchema(db); err != nil {
		return nil, err
	}

	rows, err := queryDB(db, `SELECT demo_hash FROM matches WHERE demo_hash IS NOT NULL AND demo_hash <> ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			return nil, err
		}
		known[hash] = true
	}
	return known, rows.Err()
}

func onlyNewDemoPathsByHash(allDemoPaths []string, knownHashes map[string]bool) ([]string, map[string]string, error) {
	out := make([]string, 0, len(allDemoPaths))
	hashByDemoFile := make(map[string]string, len(allDemoPaths))
	seenInBatch := make(map[string]bool)

	for _, p := range allDemoPaths {
		hash, err := fileSHA256(p)
		if err != nil {
			return nil, nil, err
		}

		if knownHashes[hash] || seenInBatch[hash] {
			continue
		}
		seenInBatch[hash] = true
		out = append(out, p)
		hashByDemoFile[filepath.Base(p)] = hash
	}
	return out, hashByDemoFile, nil
}

func writeStatsCSVFromRows(outPath string, rows [][]string) error {
	out, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer out.Close()

	w := csv.NewWriter(out)
	defer w.Flush()

	if err := w.Write(csvHeader()); err != nil {
		return err
	}
	for _, row := range rows {
		if err := w.Write(row); err != nil {
			return err
		}
	}
	return nil
}

func fetchAllRowsFromSQLite(dbPath string) ([][]string, error) {
	db, err := openProjectDB(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	query := `
SELECT
	m.demo_file, m.demo_date, m.map_name, m.server_name, m.match_team_1, m.match_team_2, m.match_team_1_norm, m.match_team_2_norm,
	m.starting_ct_team, m.starting_tr_team, m.starting_ct_team_norm, m.starting_tr_team_norm,
	m.score_ct, m.score_tr, m.team_1_score_ct, m.team_1_score_tr, m.team_2_score_ct, m.team_2_score_tr,
	p.name, s.steam_id64,
	s.kills, s.deaths, s.kpr, s.dpr, s.kdr, s.assists, s.headshots, s.adr, s.kast, s.impact, s.started_side, s.team_norm, s.first_kills, s.first_deaths, s.opening_duel_win_pct,
	COALESCE(ct.rounds, 0), COALESCE(ct.kills, 0), COALESCE(ct.deaths, 0), COALESCE(ct.kpr, 0), COALESCE(ct.dpr, 0), COALESCE(ct.kdr, 0), COALESCE(ct.assists, 0), COALESCE(ct.headshots, 0), COALESCE(ct.adr, 0), COALESCE(ct.kast, 0), COALESCE(ct.first_kills, 0), COALESCE(ct.first_deaths, 0), COALESCE(ct.opening_duel_win_pct, 0),
	COALESCE(tr.rounds, 0), COALESCE(tr.kills, 0), COALESCE(tr.deaths, 0), COALESCE(tr.kpr, 0), COALESCE(tr.dpr, 0), COALESCE(tr.kdr, 0), COALESCE(tr.assists, 0), COALESCE(tr.headshots, 0), COALESCE(tr.adr, 0), COALESCE(tr.kast, 0), COALESCE(tr.first_kills, 0), COALESCE(tr.first_deaths, 0), COALESCE(tr.opening_duel_win_pct, 0)
FROM player_match_stats s
JOIN matches m ON m.id = s.match_id
JOIN players p ON p.steam_id64 = s.steam_id64
LEFT JOIN player_match_side_stats ct ON ct.match_id = s.match_id AND ct.steam_id64 = s.steam_id64 AND ct.side = 'CT'
LEFT JOIN player_match_side_stats tr ON tr.match_id = s.match_id AND tr.steam_id64 = s.steam_id64 AND tr.side = 'TR'
ORDER BY m.demo_date, m.demo_file, s.kills DESC, s.deaths ASC, p.name;
`

	rows, err := queryDB(db, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	allRows := make([][]string, 0)
	for rows.Next() {
		var (
			demoFile, demoDate, mapName, serverName, matchTeam1, matchTeam2, matchTeam1Norm, matchTeam2Norm string
			startingCTTeam, startingTRTeam, startingCTTeamNorm, startingTRTeamNorm                          string
			scoreCT, scoreTR, team1ScoreCT, team1ScoreTR, team2ScoreCT, team2ScoreTR                        int
			name, steamID                                                                                   string
			kills, deaths, assists, headshots                                                               int
			kprValue, dprValue, kdrValue, adrValue, kastValueNum, impactValue, openingValue                 float64
			startedSide, teamNorm                                                                           string
			firstKills, firstDeaths                                                                         int

			roundsCT, killsCT, deathsCT, assistsCT, headshotsCT, firstKillsCT, firstDeathsCT int
			kprCT, dprCT, kdrCT, adrCT, kastCT, openingCT                                    float64

			roundsTR, killsTR, deathsTR, assistsTR, headshotsTR, firstKillsTR, firstDeathsTR int
			kprTR, dprTR, kdrTR, adrTR, kastTR, openingTR                                    float64
		)

		if err := rows.Scan(
			&demoFile, &demoDate, &mapName, &serverName, &matchTeam1, &matchTeam2, &matchTeam1Norm, &matchTeam2Norm,
			&startingCTTeam, &startingTRTeam, &startingCTTeamNorm, &startingTRTeamNorm,
			&scoreCT, &scoreTR, &team1ScoreCT, &team1ScoreTR, &team2ScoreCT, &team2ScoreTR,
			&name, &steamID,
			&kills, &deaths, &kprValue, &dprValue, &kdrValue, &assists, &headshots, &adrValue, &kastValueNum, &impactValue, &startedSide, &teamNorm, &firstKills, &firstDeaths, &openingValue,
			&roundsCT, &killsCT, &deathsCT, &kprCT, &dprCT, &kdrCT, &assistsCT, &headshotsCT, &adrCT, &kastCT, &firstKillsCT, &firstDeathsCT, &openingCT,
			&roundsTR, &killsTR, &deathsTR, &kprTR, &dprTR, &kdrTR, &assistsTR, &headshotsTR, &adrTR, &kastTR, &firstKillsTR, &firstDeathsTR, &openingTR,
		); err != nil {
			return nil, err
		}

		row := []string{
			demoFile, demoDate, mapName, serverName, matchTeam1, matchTeam2, matchTeam1Norm, matchTeam2Norm,
			startingCTTeam, startingTRTeam, startingCTTeamNorm, startingTRTeamNorm,
			strconv.Itoa(scoreCT), strconv.Itoa(scoreTR), strconv.Itoa(team1ScoreCT), strconv.Itoa(team1ScoreTR), strconv.Itoa(team2ScoreCT), strconv.Itoa(team2ScoreTR),
			name, steamID,
			strconv.Itoa(kills), strconv.Itoa(deaths), format2(kprValue), format2(dprValue), format2(kdrValue), strconv.Itoa(assists), strconv.Itoa(headshots), format1(adrValue), format1(kastValueNum), format2(impactValue), startedSide, teamNorm, strconv.Itoa(firstKills), strconv.Itoa(firstDeaths), format2(openingValue),
			strconv.Itoa(roundsCT), strconv.Itoa(killsCT), strconv.Itoa(deathsCT), format2(kprCT), format2(dprCT), format2(kdrCT), strconv.Itoa(assistsCT), strconv.Itoa(headshotsCT), format1(adrCT), format1(kastCT), strconv.Itoa(firstKillsCT), strconv.Itoa(firstDeathsCT), format2(openingCT),
			strconv.Itoa(roundsTR), strconv.Itoa(killsTR), strconv.Itoa(deathsTR), format2(kprTR), format2(dprTR), format2(kdrTR), strconv.Itoa(assistsTR), strconv.Itoa(headshotsTR), format1(adrTR), format1(kastTR), strconv.Itoa(firstKillsTR), strconv.Itoa(firstDeathsTR), format2(openingTR),
		}
		allRows = append(allRows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return allRows, nil
}

func syncTeamLineupsTable(dbPath, lineupsPath string) error {
	db, err := openProjectDB(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	if _, err := execTx(tx, `DELETE FROM team_lineups`); err != nil {
		return err
	}

	lineupFile, err := os.Open(lineupsPath)
	if err != nil {
		return err
	}
	defer lineupFile.Close()

	lineupReader := csv.NewReader(lineupFile)
	lineupRows, err := lineupReader.ReadAll()
	if err != nil {
		return err
	}

	for i, row := range lineupRows {
		if i == 0 || len(row) < 7 {
			continue
		}
		_, err := execTx(tx, `INSERT INTO team_lineups(team_norm, lineup_rank, matches, players, steam_ids, raw_team_names, demo_files) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			row[0], atoiSafe(row[1]), atoiSafe(row[2]), row[3], row[4], row[5], row[6],
		)
		if err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	tx = nil
	return nil
}

func collectDemoPaths(inputs []string) ([]string, error) {
	seen := make(map[string]bool)
	paths := make([]string, 0)

	for _, input := range inputs {
		info, err := os.Stat(input)
		if err != nil {
			return nil, fmt.Errorf("caminho inválido %s: %w", input, err)
		}

		if info.IsDir() {
			entries, err := os.ReadDir(input)
			if err != nil {
				return nil, fmt.Errorf("erro lendo pasta %s: %w", input, err)
			}
			for _, entry := range entries {
				if entry.IsDir() {
					continue
				}
				if strings.ToLower(filepath.Ext(entry.Name())) != ".dem" {
					continue
				}
				full := filepath.Join(input, entry.Name())
				if !seen[full] {
					seen[full] = true
					paths = append(paths, full)
				}
			}
			continue
		}

		if strings.ToLower(filepath.Ext(input)) != ".dem" {
			return nil, fmt.Errorf("arquivo não é .dem: %s", input)
		}
		if !seen[input] {
			seen[input] = true
			paths = append(paths, input)
		}
	}

	sort.Strings(paths)
	if len(paths) == 0 {
		return nil, fmt.Errorf("nenhum arquivo .dem encontrado")
	}

	return paths, nil
}

func main() {
	if len(os.Args) < 2 {
		log.Fatal("Uso: go run main.go /caminho/arquivo.dem | /caminho/pasta_com_demos [mais_arquivos_ou_pastas...]")
	}

	demoPaths, err := collectDemoPaths(os.Args[1:])
	if err != nil {
		log.Fatalf("Erro coletando demos: %v", err)
	}
	teamAliases := loadTeamAliases("team_aliases.csv")
	dbFile := "stats.db"

	if err := backfillDemoHashes(dbFile, demoPaths); err != nil {
		log.Fatalf("Erro fazendo backfill de hashes no banco: %v", err)
	}

	knownHashes, err := knownDemoHashes(dbFile)
	if err != nil {
		log.Fatalf("Erro lendo hashes já processados no banco: %v", err)
	}

	newDemoPaths, demoHashes, err := onlyNewDemoPathsByHash(demoPaths, knownHashes)
	if err != nil {
		log.Fatalf("Erro calculando hashes das demos: %v", err)
	}

	newRows := make([][]string, 0, len(newDemoPaths)*10)
	for _, demoPath := range newDemoPaths {
		rows, err := processDemoRows(demoPath, teamAliases)
		if err != nil {
			log.Fatalf("Erro processando %s: %v", demoPath, err)
		}
		for _, row := range rows {
			newRows = append(newRows, row)
		}
	}

	if len(newRows) > 0 {
		if err := writeSQLite(newRows, demoHashes, "team_aliases.csv", dbFile); err != nil {
			log.Fatalf("Erro atualizando %s: %v", dbFile, err)
		}
	}

	allRows, err := fetchAllRowsFromSQLite(dbFile)
	if err != nil {
		log.Fatalf("Erro lendo dados consolidados do banco: %v", err)
	}

	outFile := "stats.csv"
	if err := writeStatsCSVFromRows(outFile, allRows); err != nil {
		log.Fatalf("Erro gerando %s: %v", outFile, err)
	}

	lineupsFile := "team_lineups.csv"
	if err := writeTeamLineupsCSV(allRows, lineupsFile); err != nil {
		log.Fatalf("Erro gerando %s: %v", lineupsFile, err)
	}
	if err := syncTeamLineupsTable(dbFile, lineupsFile); err != nil {
		log.Fatalf("Erro sincronizando team_lineups no banco: %v", err)
	}
	if err := writeQueryExamples("queries_examples.sql"); err != nil {
		log.Fatalf("Erro gerando queries_examples.sql: %v", err)
	}

	fmt.Printf("Concluído. Novas demos processadas: %d de %d encontradas.\n", len(newDemoPaths), len(demoPaths))
	fmt.Printf("CSV consolidado gerado em: %s | linhas: %d\n", outFile, len(allRows))
	fmt.Printf("Lineups por time (sem mapa) em: %s\n", lineupsFile)
	fmt.Printf("Banco atualizado com sucesso (driver=%s).\n", sqlDialect)
	fmt.Printf("Consultas exemplo em: queries_examples.sql\n")
}
