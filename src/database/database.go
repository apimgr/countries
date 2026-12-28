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
	`CREATE TABLE IF NOT EXISTS security_reports (tracking_id VARCHAR(32) PRIMARY KEY, security_id VARCHAR(64) NOT NULL DEFAULT '', id_window BIGINT NOT NULL, severity VARCHAR(16) NOT NULL, component VARCHAR(255) NOT NULL, status VARCHAR(16) NOT NULL DEFAULT 'received', body_enc BLOB NOT NULL, body_alg VARCHAR(16) NOT NULL, contact_enc BLOB, credit_pref VARCHAR(8) NOT NULL DEFAULT 'no', credit_name VARCHAR(100), researcher_comment TEXT NOT NULL DEFAULT '', disclosure_date DATE, cve_requested BOOLEAN NOT NULL DEFAULT FALSE, token_hash VARCHAR(64) NOT NULL, token_last_used DATE, created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP, updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP, closed_at TIMESTAMP)`,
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
var schemaMigrationFailures sync.Map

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
			schemaMigrationFailures.Delete(db)
		} else {
			schemaMigrationFailures.Store(db, result)
		}
	}()
	dialect := databaseDialect(db)
	for _, statement := range createTables {
		if err := Write(ctx, db, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, statement)
			return err
		}); err != nil {
			return fmt.Errorf("initialize server database schema with statement %q: %w", statement, err)
		}
	}
	if err := ensureIPBlockColumns(ctx, db); err != nil {
		return fmt.Errorf("migrate IP block table: %w", err)
	}
	if err := ensureRateLimitPreviousCount(ctx, db); err != nil {
		return fmt.Errorf("migrate rate-limit counter schema: %w", err)
	}
	if err := ensureRateLimitAbuseColumns(ctx, db); err != nil {
		return fmt.Errorf("migrate API-abuse throttle schema: %w", err)
	}
	if err := addTokenOwnerColumn(ctx, db); err != nil {
		return fmt.Errorf("add API token owner column: %w", err)
	}
	if err := ensureTokenPublicIDColumn(ctx, db); err != nil {
		return fmt.Errorf("add API token public identifier column: %w", err)
	}
	if err := ensureTokenLast4(ctx, db); err != nil {
		return fmt.Errorf("add API token metadata column: %w", err)
	}
	if err := ensureTokenScopeColumn(ctx, db); err != nil {
		return fmt.Errorf("add API token scope column: %w", err)
	}
	if err := ensureSchedulerLockColumns(ctx, db); err != nil {
		return fmt.Errorf("add scheduler lock columns: %w", err)
	}
	if err := ensureSchedulerCanonicalColumns(ctx, db); err != nil {
		return fmt.Errorf("migrate scheduler canonical columns: %w", err)
	}
	if err := ensureSecurityReportWindowColumn(ctx, db); err != nil {
		return fmt.Errorf("add security report window column: %w", err)
	}
	if err := seedSchemaRows(ctx, db); err != nil {
		return fmt.Errorf("seed database rows: %w", err)
	}
	if err := seedTokenOwners(ctx, db); err != nil {
		return fmt.Errorf("migrate API token ownership schema: %w", err)
	}
	if err := backfillTokenPublicIDs(ctx, db); err != nil {
		return fmt.Errorf("migrate API token public identifiers: %w", err)
	}
	if err := migrateSecurityReportWindows(ctx, db); err != nil {
		return fmt.Errorf("migrate security report window metadata: %w", err)
	}
	if err := migratePrimaryTokenScopes(ctx, db); err != nil {
		return fmt.Errorf("migrate API token scopes: %w", err)
	}
	if dialect == "mysql" {
		if exists, err := hasColumn(ctx, db, "api_tokens", "primary_owner_key"); err != nil {
			return fmt.Errorf("inspect primary token uniqueness column: %w", err)
		} else if !exists {
			if _, err := db.ExecContext(ctx, `ALTER TABLE api_tokens ADD COLUMN primary_owner_key VARCHAR(255) GENERATED ALWAYS AS (CASE WHEN kind = 'primary' AND revoked_at IS NULL THEN owner_id ELSE NULL END) STORED`); err != nil {
				return fmt.Errorf("add primary token uniqueness column: %w", err)
			}
		}
	}
	for _, statement := range createIndexes {
		if dialect != "sqlite" && dialect != "libsql" && strings.HasPrefix(strings.ToUpper(strings.TrimSpace(statement)), "CREATE TRIGGER") {
			continue
		}
		if err := Write(ctx, db, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, statement); return err }); err != nil {
			if isDuplicateIndexError(err, dialect) {
				continue
			}
			return fmt.Errorf("create database index: %w", err)
		}
	}
	if err := createTokenPublicIDIndex(ctx, db); err != nil {
		return fmt.Errorf("create API token public identifier index: %w", err)
	}
	if err := validateSchema(ctx, db); err != nil {
		return fmt.Errorf("validate database schema: %w", err)
	}
	return nil
}

// IsSchemaDegraded reports whether the last schema pass failed for this handle.
func IsSchemaDegraded(db *sql.DB) bool {
	if db == nil {
		return false
	}
	if _, ok := schemaMigrationFailures.Load(db); ok {
		return true
	}
	if value, ok := sqliteStores.Load(db); ok {
		_, failed := schemaMigrationFailures.Load(value.(*SQLiteStore).writeDB)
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

func isColumnExistsError(err error, dialect string) bool {
	switch dialect {
	case "pgx":
		var postgresErr *pgconn.PgError
		return errors.As(err, &postgresErr) && postgresErr.Code == "42701"
	case "mysql":
		var mysqlErr *mysqldriver.MySQLError
		return errors.As(err, &mysqlErr) && mysqlErr.Number == 1060
	case "sqlserver":
		var sqlServerErr mssql.Error
		return errors.As(err, &sqlServerErr) && sqlServerErr.Number == 2705
	default:
		return strings.Contains(strings.ToLower(err.Error()), "duplicate column") || strings.Contains(strings.ToLower(err.Error()), "already exists")
	}
}

func addColumn(ctx context.Context, db *sql.DB, statement string) error {
	err := Write(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, statement)
		return err
	})
	if err != nil && isColumnExistsError(err, databaseDialect(db)) {
		return nil
	}
	return err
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

func ensureSecurityReportWindowColumn(ctx context.Context, db *sql.DB) error {
	exists, err := hasColumn(ctx, db, "security_reports", "id_window")
	if err != nil || exists {
		return err
	}
	return addColumn(ctx, db, `ALTER TABLE security_reports ADD COLUMN id_window BIGINT`)
}

func ensureRateLimitPreviousCount(ctx context.Context, db *sql.DB) error {
	exists, err := hasColumn(ctx, db, "rate_limits", "prev_count")
	if err != nil || exists {
		return err
	}
	return addColumn(ctx, db, `ALTER TABLE rate_limits ADD COLUMN prev_count INTEGER NOT NULL DEFAULT 0`)
}

func ensureRateLimitAbuseColumns(ctx context.Context, db *sql.DB) error {
	for _, column := range []struct {
		name      string
		statement string
	}{
		{name: "blocked_until", statement: `ALTER TABLE rate_limits ADD COLUMN blocked_until BIGINT NOT NULL DEFAULT 0`},
		{name: "alerted_at", statement: `ALTER TABLE rate_limits ADD COLUMN alerted_at BIGINT NOT NULL DEFAULT 0`},
	} {
		exists, err := hasColumn(ctx, db, "rate_limits", column.name)
		if err != nil {
			return err
		}
		if !exists {
			if err := addColumn(ctx, db, column.statement); err != nil {
				return fmt.Errorf("add %s column: %w", column.name, err)
			}
		}
	}
	return nil
}

func migrateSecurityReportWindows(ctx context.Context, db *sql.DB) error {
	return Write(ctx, db, func(tx *sql.Tx) error {
		legacy, err := hasColumnTx(ctx, tx, "security_reports", "security_id")
		if err != nil {
			return err
		}
		var invalid int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM security_reports WHERE id_window IS NULL AND strftime('%s', created_at) IS NULL`).Scan(&invalid); err != nil {
			return err
		}
		if invalid > 0 {
			return fmt.Errorf("%d legacy report timestamps cannot be parsed as UTC", invalid)
		}
		statement := `UPDATE security_reports SET id_window = CAST(strftime('%s', created_at) / 172800 AS INTEGER) WHERE id_window IS NULL`
		if legacy {
			statement = `UPDATE security_reports SET id_window = CAST(strftime('%s', created_at) / 172800 AS INTEGER), security_id = '' WHERE id_window IS NULL`
		}
		_, err = tx.ExecContext(ctx, statement)
		return err
	})
}

func hasColumnTx(ctx context.Context, tx *sql.Tx, table, column string) (found bool, err error) {
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return false, err
	}
	defer func() {
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
	}()
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, typeName string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &typeName, &notNull, &defaultValue, &primaryKey); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func ensureSchedulerLocks(ctx context.Context, db *sql.DB) error {
	for _, column := range []struct {
		name     string
		typeName string
	}{
		{name: "locked_by", typeName: "TEXT"},
		{name: "locked_at", typeName: "INTEGER"},
	} {
		exists, err := hasColumn(ctx, db, "scheduler_tasks", column.name)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		statement := `ALTER TABLE scheduler_tasks ADD COLUMN ` + column.name + ` ` + column.typeName
		if err := addColumn(ctx, db, statement); err != nil {
			return err
		}
	}
	return nil
}

func ensureSchedulerLockColumns(ctx context.Context, db *sql.DB) error {
	return ensureSchedulerLocks(ctx, db)
}

func ensureSchedulerCanonicalColumns(ctx context.Context, db *sql.DB) error {
	for _, rename := range []struct{ table, oldName, newName string }{
		{table: "scheduler_tasks", oldName: "task_id", newName: "id"},
		{table: "scheduler_tasks", oldName: "task_name", newName: "name"},
		{table: "scheduler_history", oldName: "ran_at", newName: "started_at"},
	} {
		oldExists, err := hasColumn(ctx, db, rename.table, rename.oldName)
		if err != nil {
			return fmt.Errorf("inspect %s.%s before rename to %s: %w", rename.table, rename.oldName, rename.newName, err)
		}
		if !oldExists {
			continue
		}
		newExists, err := hasColumn(ctx, db, rename.table, rename.newName)
		if err != nil {
			return fmt.Errorf("inspect %s.%s before rename from %s: %w", rename.table, rename.newName, rename.oldName, err)
		}
		if newExists {
			continue
		}
		dialect := databaseDialect(db)
		statement := `ALTER TABLE ` + rename.table + ` RENAME COLUMN ` + rename.oldName + ` TO ` + rename.newName
		if dialect == "sqlserver" {
			table := DatabaseIdentifier(dialect, rename.table)
			statement = `EXEC sp_rename ?, ?, 'COLUMN'`
			if err := Write(ctx, db, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, statement, "dbo."+table+"."+rename.oldName, rename.newName)
				return err
			}); err != nil {
				return fmt.Errorf("rename %s.%s to %s using %q: %w", rename.table, rename.oldName, rename.newName, statement, err)
			}
			continue
		}
		if err := Write(ctx, db, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, statement)
			return err
		}); err != nil {
			return fmt.Errorf("rename %s.%s to %s using %q: %w", rename.table, rename.oldName, rename.newName, statement, err)
		}
	}
	finishedExists, err := hasColumn(ctx, db, "scheduler_history", "finished_at")
	if err != nil {
		return fmt.Errorf("inspect scheduler_history.finished_at: %w", err)
	}
	if !finishedExists {
		statement := `ALTER TABLE scheduler_history ADD COLUMN finished_at INTEGER`
		if err := addColumn(ctx, db, statement); err != nil {
			return fmt.Errorf("add scheduler_history.finished_at using %q: %w", statement, err)
		}
	}
	return nil
}

func ensureTokenPublicID(ctx context.Context, db *sql.DB) error {
	if err := ensureTokenPublicIDColumn(ctx, db); err != nil {
		return err
	}
	if err := backfillTokenPublicIDs(ctx, db); err != nil {
		return err
	}
	return createTokenPublicIDIndex(ctx, db)
}

func ensureTokenPublicIDColumn(ctx context.Context, db *sql.DB) error {
	idType, err := columnType(ctx, db, "api_tokens", "id")
	if err != nil {
		return err
	}
	if !strings.Contains(strings.ToUpper(idType), "INT") {
		return nil
	}
	hasPublicID, err := hasColumn(ctx, db, "api_tokens", "public_id")
	if err != nil {
		return err
	}
	if !hasPublicID {
		if err := addColumn(ctx, db, `ALTER TABLE api_tokens ADD COLUMN public_id TEXT`); err != nil {
			return err
		}
	}
	return nil
}

func backfillTokenPublicIDs(ctx context.Context, db *sql.DB) error {
	idType, err := columnType(ctx, db, "api_tokens", "id")
	if err != nil || !strings.Contains(strings.ToUpper(idType), "INT") {
		return err
	}
	rows, err := db.QueryContext(ctx, `SELECT id FROM api_tokens WHERE public_id IS NULL OR public_id = '' ORDER BY id`)
	if err != nil {
		return err
	}
	var internalIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		internalIDs = append(internalIDs, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, internalID := range internalIDs {
		publicID, err := newUUIDv7(time.Now())
		if err != nil {
			return err
		}
		if err := Write(ctx, db, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE api_tokens SET public_id = ? WHERE id = ? AND (public_id IS NULL OR public_id = '')`, publicID, internalID)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func createTokenPublicIDIndex(ctx context.Context, db *sql.DB) error {
	idType, err := columnType(ctx, db, "api_tokens", "id")
	if err != nil || !strings.Contains(strings.ToUpper(idType), "INT") {
		return err
	}
	err = Write(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS idx_api_tokens_public_id ON api_tokens(public_id)`)
		return err
	})
	if isDuplicateIndexError(err, databaseDialect(db)) {
		return nil
	}
	return err
}

func columnType(ctx context.Context, db *sql.DB, table, column string) (string, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var index, notNull, primaryKey int
		var name, dataType string
		var defaultValue any
		if err := rows.Scan(&index, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
			return "", err
		}
		if name == column {
			return dataType, rows.Err()
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("column %s.%s does not exist", table, column)
}

func ensureTokenOwner(ctx context.Context, db *sql.DB) error {
	if err := addTokenOwnerColumn(ctx, db); err != nil {
		return err
	}
	return seedTokenOwners(ctx, db)
}

func addTokenOwnerColumn(ctx context.Context, db *sql.DB) error {
	hasOwner, err := hasColumn(ctx, db, "api_tokens", "owner_id")
	if err != nil {
		return err
	}
	if !hasOwner {
		if err := addColumn(ctx, db, `ALTER TABLE api_tokens ADD COLUMN owner_id TEXT REFERENCES owners(id)`); err != nil {
			return err
		}
	}
	return nil
}

func seedTokenOwners(ctx context.Context, db *sql.DB) error {
	var rowsToBackfill int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_tokens WHERE owner_id IS NULL OR owner_id = ''`).Scan(&rowsToBackfill); err != nil {
		return err
	}
	if rowsToBackfill > 0 {
		if err := Write(ctx, db, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO owners(id) VALUES('system')`)
			return err
		}); err != nil {
			return err
		}
	}
	if err := Write(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE api_tokens SET owner_id = 'system' WHERE owner_id IS NULL OR owner_id = ''`)
		return err
	}); err != nil {
		return err
	}
	return nil
}

func hasColumn(ctx context.Context, db *sql.DB, table, column string) (bool, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return false, err
	}
	found := false
	for rows.Next() {
		var index, notNull, primaryKey int
		var name, dataType string
		var defaultValue any
		if err := rows.Scan(&index, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
			return false, errors.Join(err, rows.Close())
		}
		if name == column {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		return false, errors.Join(err, rows.Close())
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	return found, nil
}
