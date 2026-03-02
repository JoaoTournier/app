package migrations

import (
	"database/sql"
	"embed"
	"fmt"
	"sort"
	"strings"
)

//go:embed sql/*.sql postgres/*.sql
var migrationsFS embed.FS

func Apply(db *sql.DB, dialect string) error {
	defaultNow := "datetime('now')"
	if dialect == "postgres" {
		defaultNow = "CURRENT_TIMESTAMP"
	}
	if _, err := db.Exec(fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at TEXT NOT NULL DEFAULT (%s)
		)
	`, defaultNow)); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	migrationDir := "sql"
	if dialect == "postgres" {
		migrationDir = "postgres"
	}

	entries, err := migrationsFS.ReadDir(migrationDir)
	if err != nil {
		return fmt.Errorf("read migrations dir: %w", err)
	}

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)

	for _, name := range names {
		var applied int
		checkQuery := `SELECT COUNT(1) FROM schema_migrations WHERE version = ?`
		if dialect == "postgres" {
			checkQuery = `SELECT COUNT(1) FROM schema_migrations WHERE version = $1`
		}
		if err := db.QueryRow(checkQuery, name).Scan(&applied); err != nil {
			return fmt.Errorf("check migration %s: %w", name, err)
		}
		if applied > 0 {
			continue
		}

		body, err := migrationsFS.ReadFile(migrationDir + "/" + name)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}

		tx, err := db.Begin()
		if err != nil {
			return fmt.Errorf("begin migration %s: %w", name, err)
		}

		if _, err := tx.Exec(string(body)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("exec migration %s: %w", name, err)
		}
		insertQuery := `INSERT INTO schema_migrations(version) VALUES (?)`
		insertArgs := []any{name}
		if dialect == "postgres" {
			insertQuery = `INSERT INTO schema_migrations(version) VALUES ($1)`
		}
		if _, err := tx.Exec(insertQuery, insertArgs...); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration %s: %w", name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %s: %w", name, err)
		}
	}

	return nil
}
