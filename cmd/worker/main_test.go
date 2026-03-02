package main

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"cs2-analytics/internal/migrations"
	_ "modernc.org/sqlite"
)

func TestRunGoogleSyncJob(t *testing.T) {
	db := setupTestDB(t)
	if _, err := db.Exec(`INSERT INTO oauth_connections(team_id, provider, access_token_enc) VALUES(1, 'google_calendar', 'token')`); err != nil {
		t.Fatalf("insert oauth: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO sessions(team_id, kind, title, starts_at, ends_at, youtube_url)
		VALUES(1, 'practice', 'Session 1', '2026-02-26T18:00:00-03:00', '2026-02-26T20:00:00-03:00', 'https://youtube.com/watch?v=test')
	`); err != nil {
		t.Fatalf("insert session: %v", err)
	}

	if err := runGoogleSyncJob(db, 1); err != nil {
		t.Fatalf("run sync job: %v", err)
	}

	var count int
	if err := db.QueryRow(`SELECT COUNT(1) FROM session_links WHERE source = 'google_calendar'`).Scan(&count); err != nil {
		t.Fatalf("count links: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 session link, got %d", count)
	}
}

func TestHandleJobFailureRetryable(t *testing.T) {
	db := setupTestDB(t)
	if _, err := db.Exec(`
		INSERT INTO jobs(team_id, type, payload_json, status, attempts, run_after)
		VALUES(1, 'sync_google_calendar', '{}', 'running', 1, datetime('now'))
	`); err != nil {
		t.Fatalf("insert job: %v", err)
	}

	j := jobRecord{ID: 1, TeamID: 1, Type: "sync_google_calendar", Attempts: 1}
	if err := handleJobFailure(db, j, fmt.Errorf("database is locked (5) (SQLITE_BUSY)")); err != nil {
		t.Fatalf("handle failure: %v", err)
	}

	var status, errMsg string
	var runAfter sql.NullString
	if err := db.QueryRow(`SELECT status, run_after, error_msg FROM jobs WHERE id = 1`).Scan(&status, &runAfter, &errMsg); err != nil {
		t.Fatalf("query job: %v", err)
	}
	if status != "pending" {
		t.Fatalf("expected pending status, got %s", status)
	}
	if !runAfter.Valid || runAfter.String == "" {
		t.Fatalf("expected run_after to be set")
	}
	if errMsg == "" {
		t.Fatalf("expected error message with retry note")
	}
}

func TestHandleJobFailureFinal(t *testing.T) {
	db := setupTestDB(t)
	if _, err := db.Exec(`
		INSERT INTO jobs(team_id, type, payload_json, status, attempts, run_after)
		VALUES(1, 'sync_google_calendar', '{}', 'running', 5, datetime('now'))
	`); err != nil {
		t.Fatalf("insert job: %v", err)
	}

	j := jobRecord{ID: 1, TeamID: 1, Type: "sync_google_calendar", Attempts: 5}
	if err := handleJobFailure(db, j, fmt.Errorf("database is locked (5) (SQLITE_BUSY)")); err != nil {
		t.Fatalf("handle failure: %v", err)
	}

	var status string
	if err := db.QueryRow(`SELECT status FROM jobs WHERE id = 1`).Scan(&status); err != nil {
		t.Fatalf("query job: %v", err)
	}
	if status != "failed" {
		t.Fatalf("expected failed status, got %s", status)
	}
}

func TestHandleJobFailureCanceled(t *testing.T) {
	db := setupTestDB(t)
	if _, err := db.Exec(`
		INSERT INTO jobs(team_id, type, payload_json, status, attempts, run_after, cancel_requested)
		VALUES(1, 'sync_google_calendar', '{}', 'running', 2, datetime('now'), 1)
	`); err != nil {
		t.Fatalf("insert job: %v", err)
	}

	j := jobRecord{ID: 1, TeamID: 1, Type: "sync_google_calendar", Attempts: 2}
	if err := handleJobFailure(db, j, fmt.Errorf("database is locked (5) (SQLITE_BUSY)")); err != nil {
		t.Fatalf("handle failure: %v", err)
	}

	var status, errMsg string
	if err := db.QueryRow(`SELECT status, error_msg FROM jobs WHERE id = 1`).Scan(&status, &errMsg); err != nil {
		t.Fatalf("query job: %v", err)
	}
	if status != "failed" {
		t.Fatalf("expected failed status, got %s", status)
	}
	if errMsg != "canceled by user" {
		t.Fatalf("expected canceled by user message, got %q", errMsg)
	}
}

func TestRunJobsSummarySnapshotJob(t *testing.T) {
	db := setupTestDB(t)
	if _, err := db.Exec(`
		INSERT INTO jobs(team_id, type, payload_json, status, attempts, cancel_requested)
		VALUES(1, 'ingest_demo', '{}', 'failed', 2, 0)
	`); err != nil {
		t.Fatalf("insert failed job: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO jobs(team_id, type, payload_json, status, attempts, cancel_requested)
		VALUES(1, 'ingest_demo', '{}', 'done', 1, 0)
	`); err != nil {
		t.Fatalf("insert done job: %v", err)
	}

	if err := runJobsSummarySnapshotJob(db, 1); err != nil {
		t.Fatalf("run snapshot job: %v", err)
	}

	var count int
	if err := db.QueryRow(`SELECT COUNT(1) FROM job_summary_snapshots WHERE team_id = 1 AND snapshot_date = date('now')`).Scan(&count); err != nil {
		t.Fatalf("count snapshots: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 snapshot, got %d", count)
	}
}

func TestEnsureDailySummarySnapshotJobs(t *testing.T) {
	db := setupTestDB(t)

	if err := ensureDailySummarySnapshotJobs(db); err != nil {
		t.Fatalf("ensure jobs: %v", err)
	}

	var count int
	if err := db.QueryRow(`
		SELECT COUNT(1)
		FROM jobs
		WHERE team_id = 1
		  AND type = 'snapshot_jobs_summary'
		  AND status = 'pending'
	`).Scan(&count); err != nil {
		t.Fatalf("count scheduled jobs: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 scheduled snapshot job, got %d", count)
	}

	// should not duplicate on same day
	if err := ensureDailySummarySnapshotJobs(db); err != nil {
		t.Fatalf("ensure jobs second pass: %v", err)
	}
	if err := db.QueryRow(`
		SELECT COUNT(1)
		FROM jobs
		WHERE team_id = 1
		  AND type = 'snapshot_jobs_summary'
	`).Scan(&count); err != nil {
		t.Fatalf("count scheduled jobs second pass: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected still 1 snapshot job after second pass, got %d", count)
	}
}

func setupTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})

	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA foreign_keys = ON`); err != nil {
		t.Fatalf("enable fk: %v", err)
	}
	if err := migrations.Apply(db, "sqlite"); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO organizations(name) VALUES('Org')`); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO app_teams(organization_id, name, slug) VALUES(1, 'Team', 'team')`); err != nil {
		t.Fatalf("insert team: %v", err)
	}

	return db
}
