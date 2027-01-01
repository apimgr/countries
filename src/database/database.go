// Package database opens and initializes the server's SQLite state database.
package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	mssql "github.com/microsoft/go-mssqldb"
	_ "modernc.org/sqlite"
)

var createTables = []string{
	`CREATE TABLE IF NOT EXISTS ip_blocks (ip TEXT PRIMARY KEY, cidr TEXT NOT NULL DEFAULT '', type TEXT NOT NULL, reason TEXT NOT NULL, blocked_at INTEGER NOT NULL, expires_at INTEGER, offense_count INTEGER NOT NULL DEFAULT 1, auto_blocked BOOLEAN NOT NULL DEFAULT TRUE)`,
	`CREATE TABLE IF NOT EXISTS app_secrets (name TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS server_state (key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
	`CREATE TABLE IF NOT EXISTS update_check_state (id TEXT PRIMARY KEY, channel TEXT NOT NULL, current_version TEXT NOT NULL, latest_version TEXT NOT NULL, available BOOLEAN NOT NULL, checked_at INTEGER NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS captcha_challenges (id VARCHAR(32) PRIMARY KEY, answer_hash VARCHAR(64) NOT NULL, expires_at TIMESTAMP NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS token_view_nonces (nonce TEXT PRIMARY KEY, expires_at INTEGER NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS security_reports (tracking_id VARCHAR(32) PRIMARY KEY, id_window BIGINT NOT NULL, severity VARCHAR(16) NOT NULL, component VARCHAR(255) NOT NULL, status VARCHAR(16) NOT NULL DEFAULT 'received', body_enc BLOB NOT NULL, body_alg VARCHAR(16) NOT NULL, contact_enc BLOB, credit_pref VARCHAR(8) NOT NULL DEFAULT 'no', credit_name VARCHAR(100), researcher_comment TEXT NOT NULL DEFAULT '', disclosure_date DATE, cve_requested BOOLEAN NOT NULL DEFAULT FALSE, token_hash VARCHAR(64) NOT NULL, token_last_used DATE, created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP, updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP, closed_at TIMESTAMP)`,
	`CREATE TABLE IF NOT EXISTS security_thanks (tracking_id VARCHAR(32) PRIMARY KEY, credit VARCHAR(120) NOT NULL, severity VARCHAR(16) NOT NULL, disclosed_on DATE NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS pgp_keys (fingerprint CHAR(40) PRIMARY KEY, created_at TIMESTAMP NOT NULL, expires_at TIMESTAMP NOT NULL, last_rotated_at TIMESTAMP, keyservers_published TEXT NOT NULL DEFAULT '[]', revoked BOOLEAN NOT NULL DEFAULT FALSE)`,
	`CREATE TABLE IF NOT EXISTS rate_limits (key TEXT PRIMARY KEY, count INTEGER NOT NULL DEFAULT 1, prev_count INTEGER NOT NULL DEFAULT 0, window_start INTEGER NOT NULL DEFAULT (strftime('%s', 'now')), updated_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')), blocked_until INTEGER NOT NULL DEFAULT 0, alerted_at INTEGER NOT NULL DEFAULT 0)`,
	`CREATE TABLE IF NOT EXISTS health_request_stats (id INTEGER PRIMARY KEY CHECK (id = 1), requests_total INTEGER NOT NULL DEFAULT 0)`,
	`CREATE TABLE IF NOT EXISTS health_request_hours (hour INTEGER PRIMARY KEY, requests INTEGER NOT NULL DEFAULT 0)`,
	`CREATE TABLE IF NOT EXISTS audit_log (id INTEGER PRIMARY KEY AUTOINCREMENT, timestamp INTEGER NOT NULL DEFAULT (strftime('%s', 'now')), level TEXT NOT NULL DEFAULT 'info', category TEXT NOT NULL, action TEXT NOT NULL, actor_ip TEXT, target_type TEXT, target_id TEXT, details TEXT, success INTEGER NOT NULL DEFAULT 1)`,
	`CREATE TABLE IF NOT EXISTS scheduler_tasks (id TEXT PRIMARY KEY, name TEXT NOT NULL, enabled INTEGER NOT NULL DEFAULT 1, schedule TEXT NOT NULL, last_run INTEGER, next_run INTEGER, last_status TEXT, last_error TEXT, run_count INTEGER NOT NULL DEFAULT 0, fail_count INTEGER NOT NULL DEFAULT 0, locked_by TEXT, locked_at INTEGER)`,
	`CREATE TABLE IF NOT EXISTS scheduler_history (id INTEGER PRIMARY KEY AUTOINCREMENT, task_id TEXT NOT NULL, started_at INTEGER NOT NULL, finished_at INTEGER, status TEXT NOT NULL, error TEXT, duration_ms INTEGER)`,
	`CREATE TABLE IF NOT EXISTS backups (id INTEGER PRIMARY KEY AUTOINCREMENT, filename TEXT NOT NULL UNIQUE, filepath TEXT NOT NULL, size_bytes INTEGER NOT NULL, type TEXT NOT NULL DEFAULT 'auto', created_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')), checksum TEXT, notes TEXT)`,
	`CREATE TABLE IF NOT EXISTS owners (id TEXT PRIMARY KEY, created_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')), last_seen_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')))`,
	`CREATE TABLE IF NOT EXISTS api_tokens (id TEXT PRIMARY KEY NOT NULL, owner_id TEXT NOT NULL REFERENCES owners(id) ON DELETE CASCADE, kind TEXT NOT NULL CHECK (kind IN ('primary', 'linked')), name TEXT, scope TEXT NOT NULL DEFAULT 'read-write' CHECK (scope IN ('read', 'read-write', 'global')), token_hash TEXT NOT NULL UNIQUE, token_prefix TEXT NOT NULL, token_last4 TEXT NOT NULL DEFAULT '', token_enc TEXT NOT NULL, created_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')), rotated_at INTEGER, expires_at INTEGER, last_used_at INTEGER, revoked_at INTEGER, revoked_reason TEXT)`,
}

var databaseDialects sync.Map
var schemaFailures sync.Map

func databaseDialect(db *sql.DB) string {
	if value, ok := databaseDialects.Load(db); ok {
		return value.(string)
	}
	return "sqlite"
}

var createIndexes = []string{
	`CREATE INDEX IF NOT EXISTS idx_ip_blocks_expiry ON ip_blocks(expires_at)`,
	`CREATE INDEX IF NOT EXISTS idx_captcha_challenges_expires ON captcha_challenges(expires_at)`,
	`CREATE INDEX IF NOT EXISTS idx_security_reports_status ON security_reports(status, created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_rate_limits_window ON rate_limits(window_start)`,
	`CREATE INDEX IF NOT EXISTS idx_audit_timestamp ON audit_log(timestamp)`,
	`CREATE INDEX IF NOT EXISTS idx_audit_category ON audit_log(category)`,
	`CREATE INDEX IF NOT EXISTS idx_audit_actor_ip ON audit_log(actor_ip)`,
	`CREATE INDEX IF NOT EXISTS idx_audit_target ON audit_log(target_type, target_id)`,
	`CREATE INDEX IF NOT EXISTS idx_scheduler_history_task ON scheduler_history(task_id)`,
	`CREATE INDEX IF NOT EXISTS idx_scheduler_history_started ON scheduler_history(started_at)`,
	`CREATE INDEX IF NOT EXISTS idx_backups_created ON backups(created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_api_tokens_hash ON api_tokens(token_hash)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_api_tokens_primary ON api_tokens(owner_id) WHERE kind = 'primary' AND revoked_at IS NULL`,
	`CREATE INDEX IF NOT EXISTS idx_api_tokens_prefix ON api_tokens(token_prefix)`,
	`CREATE INDEX IF NOT EXISTS idx_api_tokens_owner ON api_tokens(owner_id)`,
	`CREATE INDEX IF NOT EXISTS idx_api_tokens_active ON api_tokens(revoked_at) WHERE revoked_at IS NULL`,
}

// Open initializes the configured SQLite file and applies the idempotent schema.
func Open(path string) (*sql.DB, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("database path is required")
	}
	db, err := OpenSQLiteDatabase(path, 25)
	if err != nil {
		return nil, fmt.Errorf("open SQLite database: %w", err)
	}
	return db, nil
}

// EnsureSchema applies all schema statements safely on every startup.
func EnsureSchema(ctx context.Context, db *sql.DB) (result error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	defer func() {
		if result == nil {
			schemaFailures.Delete(db)
		} else {
			schemaFailures.Store(db, result)
		}
	}()
	dialect := databaseDialect(db)
	for _, statement := range createTables {
		if dialect == "mysql" && strings.Contains(statement, "CREATE TABLE IF NOT EXISTS api_tokens ") {
			closeParen := strings.LastIndex(statement, ")")
			if closeParen < 0 {
				return errors.New("api_tokens create statement is invalid")
			}
			statement = statement[:closeParen] + ", primary_owner_key VARCHAR(255) GENERATED ALWAYS AS (CASE WHEN kind = 'primary' AND revoked_at IS NULL THEN owner_id ELSE NULL END) STORED" + statement[closeParen:]
		}
		if err := Write(ctx, db, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, statement)
			return err
		}); err != nil {
			return fmt.Errorf("initialize server database schema with statement %q: %w", statement, err)
		}
	}
	if err := seedSchemaRows(ctx, db); err != nil {
		return fmt.Errorf("seed database rows: %w", err)
	}
	for _, statement := range createIndexes {
		if err := Write(ctx, db, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, statement); return err }); err != nil {
			if isDuplicateIndexError(err, databaseDialect(db)) {
				continue
			}
			return fmt.Errorf("create database index: %w", err)
		}
	}
	if err := validateSchema(ctx, db); err != nil {
		return fmt.Errorf("validate database schema: %w", err)
	}
	if err := RunMigrations(ctx, db, Migrations); err != nil {
		return fmt.Errorf("run database migrations: %w", err)
	}
	return nil
}

// IsSchemaDegraded reports whether the last schema pass failed for this handle.
func IsSchemaDegraded(db *sql.DB) bool {
	if db == nil {
		return false
	}
	if _, ok := schemaFailures.Load(db); ok {
		return true
	}
	if value, ok := sqliteStores.Load(db); ok {
		_, failed := schemaFailures.Load(value.(*SQLiteStore).writeDB)
		return failed
	}
	return false
}

func isDuplicateIndexError(err error, dialect string) bool {
	switch dialect {
	case "pgx":
		var postgresErr *pgconn.PgError
		return errors.As(err, &postgresErr) && postgresErr.Code == "42P07"
	case "mysql":
		var mysqlErr *mysqldriver.MySQLError
		return errors.As(err, &mysqlErr) && mysqlErr.Number == 1061
	case "sqlserver":
		var sqlServerErr mssql.Error
		return errors.As(err, &sqlServerErr) && sqlServerErr.Number == 1913
	default:
		return false
	}
}

func seedSchemaRows(ctx context.Context, db *sql.DB) error {
	return Write(ctx, db, func(tx *sql.Tx) error {
		for _, statement := range []string{
			`INSERT OR IGNORE INTO health_request_stats (id, requests_total) VALUES (1, 0)`,
		} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
		return nil
	})
}

func hasColumn(ctx context.Context, db *sql.DB, table, column string) (bool, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var index, notNull, primaryKey int
		var name, dataType string
		var defaultValue any
		if err := rows.Scan(&index, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
			return false, err
		}
		if name == column {
			return true, rows.Err()
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return false, rows.Close()
}
