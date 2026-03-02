package dbconn

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
)

const (
	DialectSQLite   = "sqlite"
	DialectPostgres = "postgres"
)

func OpenFromEnv(defaultSQLitePath string) (*sql.DB, string, string, error) {
	driver := strings.TrimSpace(os.Getenv("APP_DB_DRIVER"))
	if driver == "" {
		driver = DialectSQLite
	}

	switch driver {
	case DialectSQLite:
		path := strings.TrimSpace(os.Getenv("APP_DB_PATH"))
		if path == "" {
			path = defaultSQLitePath
		}
		db, err := sql.Open("sqlite", path)
		if err != nil {
			return nil, "", "", err
		}
		return db, DialectSQLite, path, nil
	case DialectPostgres:
		dsn := strings.TrimSpace(os.Getenv("APP_DB_DSN"))
		if dsn == "" {
			dsn = strings.TrimSpace(os.Getenv("APP_DATABASE_URL"))
		}
		if dsn == "" {
			return nil, "", "", fmt.Errorf("APP_DB_DSN (or APP_DATABASE_URL) is required for postgres")
		}
		// Requires a postgres SQL driver linked into the binary (for example pgx stdlib).
		db, err := sql.Open("pgx", dsn)
		if err != nil {
			return nil, "", "", err
		}
		return db, DialectPostgres, dsn, nil
	default:
		return nil, "", "", fmt.Errorf("unsupported APP_DB_DRIVER=%s", driver)
	}
}
