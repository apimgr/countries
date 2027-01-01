package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// SpecVersionKey is the recorded spec version used to detect reset-cutoff changes.
const SpecVersionKey = "server.spec_version"

const templateVersionLayout = "200601021504"

var ErrInvalidSpecVersion = errors.New("recorded server spec version is invalid")

// ReadSQLiteSpecVersion reads the recorded version without creating or changing the database.
func ReadSQLiteSpecVersion(path string) (string, bool, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", false, errors.New("database path is required")
	}
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("inspect database %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("database path %s is not a regular file", path)
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", false, fmt.Errorf("resolve database path: %w", err)
	}
	dsn := (&url.URL{Scheme: "file", Path: absPath}).String() + "?mode=ro"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return "", false, fmt.Errorf("open database read-only: %w", err)
	}
	defer db.Close()
	return readSpecVersion(context.Background(), db, "sqlite")
}

// ReadSpecVersion reads server.spec_version without initializing the schema.
func ReadSpecVersion(ctx context.Context, db *sql.DB) (string, bool, error) {
	if db == nil {
		return "", false, errors.New("database handle is required")
	}
	return readSpecVersion(ctx, db, databaseDialect(db))
}

func readSpecVersion(ctx context.Context, db *sql.DB, dialect string) (string, bool, error) {
	var tableExists bool
	var tableQuery string
	tableName := DatabaseIdentifier(dialect, "server_state")
	var tableArgs []any
	switch dialect {
	case "pgx":
		tableQuery = `SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = ?)`
		tableArgs = []any{tableName}
	case "mysql":
		tableQuery = `SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?)`
		tableArgs = []any{tableName}
	case "sqlserver":
		tableQuery = `SELECT CAST(CASE WHEN OBJECT_ID(?, N'U') IS NULL THEN 0 ELSE 1 END AS BIT)`
		tableArgs = []any{"dbo." + tableName}
	default:
		tableQuery = `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?)`
		tableArgs = []any{tableName}
	}
	if err := db.QueryRowContext(ctx, tableQuery, tableArgs...).Scan(&tableExists); err != nil {
		return "", false, fmt.Errorf("inspect server state table: %w", err)
	}
	if !tableExists {
		return "", false, nil
	}
	var version string
	queryTableName := tableName
	if dialect == "sqlserver" {
		queryTableName = "dbo." + tableName
	}
	err := db.QueryRowContext(ctx, `SELECT value FROM `+queryTableName+` WHERE key = ?`, SpecVersionKey).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read server spec version: %w", err)
	}
	if !validSpecVersion(version) {
		return "", true, fmt.Errorf("%w: expected YYYYMMDDHHMM", ErrInvalidSpecVersion)
	}
	return version, true, nil
}

// SetSpecVersion records the project spec version after the final schema is initialized.
func SetSpecVersion(ctx context.Context, db *sql.DB, version string) error {
	if db == nil {
		return errors.New("database handle is required")
	}
	version = strings.TrimSpace(version)
	if !validSpecVersion(version) {
		return errors.New("spec version must use YYYYMMDDHHMM format")
	}
	statement := `INSERT INTO server_state (key, value, updated_at) VALUES (?, ?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`
	if databaseDialect(db) == "mysql" {
		statement = `INSERT INTO server_state (key, value, updated_at) VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE value = VALUES(value), updated_at = VALUES(updated_at)`
	}
	return Write(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, statement, SpecVersionKey, version, time.Now().UTC()); err != nil {
			return fmt.Errorf("write server spec version: %w", err)
		}
		return nil
	})
}

func validSpecVersion(version string) bool {
	parsed, err := time.Parse(templateVersionLayout, version)
	return err == nil && parsed.Format(templateVersionLayout) == version
}
