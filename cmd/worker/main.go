package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"cs2-analytics/internal/dbconn"
	"cs2-analytics/internal/migrations"
	_ "modernc.org/sqlite"
)

type jobRecord struct {
	ID       int64
	TeamID   int64
	Type     string
	Payload  string
	Attempts int
}

const maxJobAttempts = 5

var sqlDialect = dbconn.DialectSQLite

func main() {
	pollInterval := 2 * time.Second

	db, dialect, dbTarget, err := dbconn.OpenFromEnv("stats.db")
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	defer db.Close()
	sqlDialect = dialect
	db.SetMaxOpenConns(1)

	if dialect == dbconn.DialectSQLite {
		if _, err := execDB(db, `PRAGMA foreign_keys = ON`); err != nil {
			log.Fatalf("enable foreign keys: %v", err)
		}
		if _, err := execDB(db, `PRAGMA busy_timeout = 5000`); err != nil {
			log.Fatalf("set busy_timeout: %v", err)
		}
		if _, err := execDB(db, `PRAGMA journal_mode = WAL`); err != nil {
			log.Fatalf("set journal_mode: %v", err)
		}
		if _, err := execDB(db, `PRAGMA synchronous = NORMAL`); err != nil {
			log.Fatalf("set synchronous: %v", err)
		}
	}
	if err := migrations.Apply(db, dialect); err != nil {
		log.Fatalf("apply migrations: %v", err)
	}
	if err := bootstrapDefaultTeam(db); err != nil {
		log.Fatalf("bootstrap default team: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Printf("worker running (db=%s driver=%s)", dbTarget, dialect)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Printf("worker stopping")
			return
		case <-ticker.C:
			if err := ensureDailySummarySnapshotJobs(db); err != nil {
				log.Printf("schedule snapshot jobs error: %v", err)
			}
			if err := runOnce(db); err != nil {
				log.Printf("worker tick error: %v", err)
			}
		}
	}
}

func runOnce(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var j jobRecord
	nowRef := time.Now().UTC().Format(time.RFC3339)
	err = queryRowTx(tx, `
		SELECT id, team_id, type, payload_json, attempts
		FROM jobs
		WHERE status = 'pending'
		  AND cancel_requested = 0
		  AND (run_after IS NULL OR run_after <= ?)
		ORDER BY id ASC
		LIMIT 1
	`, nowRef).Scan(&j.ID, &j.TeamID, &j.Type, &j.Payload, &j.Attempts)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}

	res, err := execTx(tx, `
		UPDATE jobs
		SET status = 'running',
		    attempts = attempts + 1,
		    started_at = CURRENT_TIMESTAMP,
		    error_msg = NULL
		WHERE id = ? AND status = 'pending'
	`, j.ID)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return nil
	}
	j.Attempts++
	if err := tx.Commit(); err != nil {
		return err
	}

	log.Printf("running job id=%d type=%s team=%d", j.ID, j.Type, j.TeamID)
	if err := executeJob(db, j); err != nil {
		log.Printf("job failed id=%d: %v", j.ID, err)
		if markErr := handleJobFailure(db, j, err); markErr != nil {
			log.Printf("failed updating job status id=%d: %v", j.ID, markErr)
		}
		return nil
	}

	var cancelRequested int
	if err := queryRowDB(db, `SELECT cancel_requested FROM jobs WHERE id = ?`, j.ID).Scan(&cancelRequested); err == nil && cancelRequested == 1 {
		_, _ = execDB(db, `
			UPDATE jobs
			SET status = 'failed',
			    finished_at = CURRENT_TIMESTAMP,
			    error_msg = 'canceled by user'
			WHERE id = ?
		`, j.ID)
		return nil
	}

	_, _ = execDB(db, `
		UPDATE jobs
		SET status = 'done',
		    finished_at = CURRENT_TIMESTAMP,
		    error_msg = NULL
		WHERE id = ?
	`, j.ID)
	return nil
}

func handleJobFailure(db *sql.DB, j jobRecord, execErr error) error {
	var cancelRequested int
	if err := queryRowDB(db, `SELECT cancel_requested FROM jobs WHERE id = ?`, j.ID).Scan(&cancelRequested); err == nil && cancelRequested == 1 {
		_, err := execDB(db, `
			UPDATE jobs
			SET status = 'failed',
			    finished_at = CURRENT_TIMESTAMP,
			    error_msg = 'canceled by user'
			WHERE id = ?
		`, j.ID)
		return err
	}

	errMsg := execErr.Error()
	if isRetryableError(execErr) && j.Attempts < maxJobAttempts {
		backoffSeconds := retryBackoffSeconds(j.Attempts)
		nextRun := time.Now().UTC().Add(time.Duration(backoffSeconds) * time.Second).Format(time.RFC3339)
		log.Printf("job id=%d retry scheduled in %ds (attempt %d/%d)", j.ID, backoffSeconds, j.Attempts, maxJobAttempts)
		_, err := execDB(db, `
			UPDATE jobs
			SET status = 'pending',
			    run_after = ?,
			    finished_at = NULL,
			    error_msg = ?
			WHERE id = ?
		`, nextRun, "will retry: "+errMsg, j.ID)
		return err
	}
	_, err := execDB(db, `
		UPDATE jobs
		SET status = 'failed',
		    finished_at = CURRENT_TIMESTAMP,
		    error_msg = ?
		WHERE id = ?
	`, errMsg, j.ID)
	return err
}

func isRetryableError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database is busy") ||
		strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "temporary")
}

func retryBackoffSeconds(attempt int) int {
	if attempt <= 1 {
		return 2
	}
	backoff := 2 << (attempt - 2)
	if backoff > 60 {
		return 60
	}
	return backoff
}

func envOrDefault(k string, def string) string {
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	return v
}

func executeJob(db *sql.DB, j jobRecord) error {
	switch j.Type {
	case "ingest_demo":
		return runIngestDemoJob(db, j.TeamID, j.Payload)
	case "sync_google_calendar":
		return runGoogleSyncJob(db, j.TeamID)
	case "snapshot_jobs_summary":
		return runJobsSummarySnapshotJob(db, j.TeamID)
	default:
		return fmt.Errorf("unsupported job type: %s", j.Type)
	}
}

type ingestPayload struct {
	DemoSourceID int64  `json:"demo_source_id"`
	SessionID    int64  `json:"session_id"`
	MatchType    string `json:"match_type"`
}

type googleEventRequest struct {
	Summary     string `json:"summary"`
	Description string `json:"description,omitempty"`
	Start       struct {
		DateTime string `json:"dateTime"`
	} `json:"start"`
	End struct {
		DateTime string `json:"dateTime"`
	} `json:"end"`
}

type googleEventResponse struct {
	ID       string `json:"id"`
	HTMLLink string `json:"htmlLink"`
}

func runIngestDemoJob(db *sql.DB, teamID int64, payload string) error {
	var p ingestPayload
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return fmt.Errorf("decode payload: %w", err)
	}
	if p.DemoSourceID <= 0 {
		return fmt.Errorf("invalid demo_source_id")
	}
	if p.MatchType != "" && p.MatchType != "practice" && p.MatchType != "official" {
		return fmt.Errorf("invalid match_type")
	}

	var filePath string
	var fileHash sql.NullString
	err := queryRowDB(db, `
		SELECT file_path, file_hash
		FROM demo_sources
		WHERE id = ? AND team_id = ?
	`, p.DemoSourceID, teamID).Scan(&filePath, &fileHash)
	if err != nil {
		return fmt.Errorf("load demo_source: %w", err)
	}

	runArgs := []string{"run"}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("APP_DB_DRIVER")), "postgres") {
		runArgs = append(runArgs, "-tags", "postgres")
	}
	runArgs = append(runArgs, "main.go", filePath)
	cmd := exec.Command("go", runArgs...)
	cmd.Env = append(os.Environ(), "GOCACHE=/tmp/gocache")
	out, err := cmd.CombinedOutput()
	if err != nil {
		_, _ = execDB(db, `UPDATE demo_sources SET status = 'failed', error_msg = ? WHERE id = ?`, string(out), p.DemoSourceID)
		return fmt.Errorf("pipeline failed: %w", err)
	}

	_, err = execDB(db, `UPDATE demo_sources SET status = 'processed', error_msg = NULL WHERE id = ?`, p.DemoSourceID)
	if err != nil {
		return fmt.Errorf("update demo_source status: %w", err)
	}

	if fileHash.Valid && strings.TrimSpace(fileHash.String) != "" {
		_, _ = execDB(db, `
			UPDATE matches
			SET team_id = ?,
			    session_id = COALESCE(NULLIF(?, 0), session_id),
			    match_type = COALESCE(NULLIF(?, ''), match_type),
			    ingested_at = COALESCE(ingested_at, CURRENT_TIMESTAMP)
			WHERE demo_hash = ?
		`, teamID, p.SessionID, p.MatchType, fileHash.String)
	}
	return nil
}

func runGoogleSyncJob(db *sql.DB, teamID int64) error {
	var connID int64
	var accessToken, refreshToken, expiresAt sql.NullString
	err := queryRowDB(db, `
		SELECT id, access_token_enc, refresh_token_enc, expires_at
		FROM oauth_connections
		WHERE team_id = ? AND provider = 'google_calendar'
	`, teamID).Scan(&connID, &accessToken, &refreshToken, &expiresAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("google calendar not connected")
		}
		return fmt.Errorf("load oauth connection: %w", err)
	}

	rows, err := queryDB(db, `
		SELECT id, youtube_url
		FROM sessions
		WHERE team_id = ?
	`, teamID)
	if err != nil {
		return fmt.Errorf("query sessions: %w", err)
	}
	defer rows.Close()

	type sessionRow struct {
		ID      int64
		YouTube sql.NullString
	}
	sessions := make([]sessionRow, 0)
	for rows.Next() {
		var sessionID int64
		var youtube sql.NullString
		if err := rows.Scan(&sessionID, &youtube); err != nil {
			return fmt.Errorf("scan session row: %w", err)
		}
		sessions = append(sessions, sessionRow{
			ID:      sessionID,
			YouTube: youtube,
		})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate sessions: %w", err)
	}

	useRealSync := strings.EqualFold(strings.TrimSpace(os.Getenv("APP_GOOGLE_REAL_SYNC")), "true")
	if useRealSync {
		token := strings.TrimSpace(accessToken.String)
		if token == "" {
			return fmt.Errorf("google access token not configured")
		}
		refreshedToken, refreshErr := ensureGoogleAccessToken(db, connID, token, strings.TrimSpace(refreshToken.String), strings.TrimSpace(expiresAt.String))
		if refreshErr != nil {
			return refreshErr
		}
		token = refreshedToken

		for _, s := range sessions {
			if err := upsertGoogleCalendarEvent(db, teamID, s.ID, s.YouTube, token); err != nil {
				return err
			}
		}
		log.Printf("google sync real done team=%d conn=%d sessions=%d", teamID, connID, len(sessions))
		return nil
	}

	for _, s := range sessions {
		extID := fmt.Sprintf("mock-google-event-%d", s.ID)
		extURL := ""
		if s.YouTube.Valid {
			extURL = s.YouTube.String
		}
		if _, err := execDB(db, `
			INSERT INTO session_links(session_id, source, external_id, external_url)
			VALUES(?, 'google_calendar', ?, ?)
			ON CONFLICT(session_id, source, external_id) DO UPDATE SET external_url = excluded.external_url
		`, s.ID, extID, extURL); err != nil {
			return fmt.Errorf("upsert session_link for session_id=%d: %w", s.ID, err)
		}
	}

	log.Printf("google sync mock done team=%d conn=%d", teamID, connID)
	return nil
}

func ensureGoogleAccessToken(db *sql.DB, connID int64, accessToken, refreshToken, expiresAt string) (string, error) {
	// If expiry parsing fails, keep current token.
	if strings.TrimSpace(expiresAt) != "" {
		if exp, err := time.Parse(time.RFC3339, expiresAt); err == nil {
			// refresh only when close to expiration (2min buffer)
			if time.Now().UTC().Before(exp.Add(-2 * time.Minute)) {
				return accessToken, nil
			}
		}
	}
	if strings.TrimSpace(refreshToken) == "" {
		return accessToken, nil
	}

	clientID := strings.TrimSpace(os.Getenv("APP_GOOGLE_CLIENT_ID"))
	clientSecret := strings.TrimSpace(os.Getenv("APP_GOOGLE_CLIENT_SECRET"))
	if clientID == "" || clientSecret == "" {
		// no credentials to refresh; keep existing token
		return accessToken, nil
	}

	form := "client_id=" + url.QueryEscape(clientID) +
		"&client_secret=" + url.QueryEscape(clientSecret) +
		"&refresh_token=" + url.QueryEscape(refreshToken) +
		"&grant_type=refresh_token"

	req, err := http.NewRequest(http.MethodPost, "https://oauth2.googleapis.com/token", strings.NewReader(form))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("google token refresh failed: status=%d body=%s", resp.StatusCode, string(body))
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", err
	}
	if strings.TrimSpace(out.AccessToken) == "" {
		return "", fmt.Errorf("google token refresh returned empty access_token")
	}
	newExpiresAt := time.Now().UTC().Add(time.Duration(out.ExpiresIn) * time.Second).Format(time.RFC3339)
	if _, err := execDB(db, `
		UPDATE oauth_connections
		SET access_token_enc = ?, expires_at = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ?
	`, out.AccessToken, newExpiresAt, connID); err != nil {
		return "", err
	}
	return out.AccessToken, nil
}

func upsertGoogleCalendarEvent(db *sql.DB, teamID, sessionID int64, youtube sql.NullString, accessToken string) error {
	var title, startsAt, endsAt, kind sql.NullString
	if err := queryRowDB(db, `
		SELECT title, starts_at, ends_at, kind
		FROM sessions
		WHERE id = ? AND team_id = ?
	`, sessionID, teamID).Scan(&title, &startsAt, &endsAt, &kind); err != nil {
		return err
	}

	reqBody := googleEventRequest{
		Summary: strings.TrimSpace(title.String),
	}
	if reqBody.Summary == "" {
		reqBody.Summary = fmt.Sprintf("CS2 Session #%d", sessionID)
	}
	reqBody.Start.DateTime = strings.TrimSpace(startsAt.String)
	reqBody.End.DateTime = strings.TrimSpace(endsAt.String)
	description := "Session type: " + strings.TrimSpace(kind.String)
	if youtube.Valid && strings.TrimSpace(youtube.String) != "" {
		description += "\nVOD: " + strings.TrimSpace(youtube.String)
	}
	reqBody.Description = description

	payload, _ := json.Marshal(reqBody)

	var existingEventID sql.NullString
	_ = queryRowDB(db, `
		SELECT external_id
		FROM session_links
		WHERE session_id = ? AND source = 'google_calendar'
		ORDER BY id DESC
		LIMIT 1
	`, sessionID).Scan(&existingEventID)

	method := http.MethodPost
	url := "https://www.googleapis.com/calendar/v3/calendars/primary/events"
	if existingEventID.Valid && strings.TrimSpace(existingEventID.String) != "" {
		method = http.MethodPatch
		url = "https://www.googleapis.com/calendar/v3/calendars/primary/events/" + existingEventID.String
	}

	req, err := http.NewRequest(method, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("google calendar upsert failed session=%d status=%d body=%s", sessionID, resp.StatusCode, string(body))
	}

	var out googleEventResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return err
	}
	if strings.TrimSpace(out.ID) == "" {
		return fmt.Errorf("google calendar response missing event id")
	}

	if _, err := execDB(db, `
		INSERT INTO session_links(session_id, source, external_id, external_url)
		VALUES(?, 'google_calendar', ?, ?)
		ON CONFLICT(session_id, source, external_id) DO UPDATE SET external_url = excluded.external_url
	`, sessionID, out.ID, out.HTMLLink); err != nil {
		return err
	}
	return nil
}

func runJobsSummarySnapshotJob(db *sql.DB, teamID int64) error {
	var total, pending, running, done, failed, canceled, retrying int
	err := queryRowDB(db, `
		SELECT
			COUNT(1) AS total,
			SUM(CASE WHEN status = 'pending' THEN 1 ELSE 0 END) AS pending,
			SUM(CASE WHEN status = 'running' THEN 1 ELSE 0 END) AS running,
			SUM(CASE WHEN status = 'done' THEN 1 ELSE 0 END) AS done,
			SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END) AS failed,
			SUM(CASE WHEN cancel_requested = 1 THEN 1 ELSE 0 END) AS canceled,
			SUM(CASE WHEN status = 'pending' AND attempts > 0 THEN 1 ELSE 0 END) AS retrying
		FROM jobs
		WHERE team_id = ?
	`, teamID).Scan(&total, &pending, &running, &done, &failed, &canceled, &retrying)
	if err != nil {
		return err
	}

	failureRate := 0.0
	if total > 0 {
		failureRate = (float64(failed) / float64(total)) * 100.0
	}

	_, err = execDB(db, `
		INSERT INTO job_summary_snapshots(team_id, snapshot_date, total, pending, running, done, failed, canceled, retrying, failure_rate)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(team_id, snapshot_date) DO UPDATE SET
			total=excluded.total,
			pending=excluded.pending,
			running=excluded.running,
			done=excluded.done,
			failed=excluded.failed,
			canceled=excluded.canceled,
			retrying=excluded.retrying,
			failure_rate=excluded.failure_rate,
			created_at=CURRENT_TIMESTAMP
	`, teamID, time.Now().UTC().Format("2006-01-02"), total, pending, running, done, failed, canceled, retrying, failureRate)
	if err != nil {
		return err
	}
	log.Printf("snapshot summary updated team=%d", teamID)
	return nil
}

func ensureDailySummarySnapshotJobs(db *sql.DB) error {
	rows, err := queryDB(db, `SELECT id FROM app_teams ORDER BY id`)
	if err != nil {
		return err
	}
	defer rows.Close()

	teamIDs := make([]int64, 0)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		teamIDs = append(teamIDs, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	now := time.Now().UTC()
	today := now.Format("2006-01-02")
	payload := fmt.Sprintf(`{"snapshot_date":"%s"}`, today)
	for _, teamID := range teamIDs {
		var hasSnapshot int
		if err := queryRowDB(db, `
			SELECT COUNT(1)
			FROM job_summary_snapshots
			WHERE team_id = ? AND snapshot_date = ?
		`, teamID, today).Scan(&hasSnapshot); err != nil {
			return err
		}
		if hasSnapshot > 0 {
			continue
		}

		var hasJobToday int
		if err := queryRowDB(db, `
			SELECT COUNT(1)
			FROM jobs
			WHERE team_id = ?
			  AND type = 'snapshot_jobs_summary'
			  AND payload_json = ?
			  AND status IN ('pending', 'running', 'done')
		`, teamID, payload).Scan(&hasJobToday); err != nil {
			return err
		}
		if hasJobToday > 0 {
			continue
		}

		if _, err := execDB(db, `
			INSERT INTO jobs(team_id, type, payload_json, status, run_after)
			VALUES(?, 'snapshot_jobs_summary', ?, 'pending', CURRENT_TIMESTAMP)
		`, teamID, payload); err != nil {
			return err
		}
	}

	return nil
}

func bootstrapDefaultTeam(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var orgID int64
	err = queryRowTx(tx, `SELECT id FROM organizations ORDER BY id LIMIT 1`).Scan(&orgID)
	if err == sql.ErrNoRows {
		orgID, err = insertIDTx(tx, `INSERT INTO organizations(name) VALUES('Default Org')`)
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	var teamID int64
	err = queryRowTx(tx, `SELECT id FROM app_teams ORDER BY id LIMIT 1`).Scan(&teamID)
	if err == sql.ErrNoRows {
		teamID, err = insertIDTx(tx, `INSERT INTO app_teams(organization_id, name, slug) VALUES(?, 'Default Team', 'default-team')`, orgID)
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	if _, err := execTx(tx, `
		INSERT INTO team_settings(team_id, timezone)
		VALUES(?, 'America/Sao_Paulo')
		ON CONFLICT(team_id) DO NOTHING
	`, teamID); err != nil {
		return err
	}

	return tx.Commit()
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
