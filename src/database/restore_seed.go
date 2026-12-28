package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

var remoteRestoreSeedTables = []string{
	"owners", "ip_blocks", "app_secrets", "server_state", "captcha_challenges",
	"token_view_nonces", "security_reports", "security_thanks", "pgp_keys", "rate_limits",
	"health_request_stats", "health_request_hours", "audit_log", "scheduler_tasks",
	"scheduler_history", "backups", "api_tokens", "update_check_state",
}

// SeedRemoteIfEmpty copies restored SQLite data into an initialized but
// otherwise empty remote database. Existing remote data is never overwritten.
func SeedRemoteIfEmpty(ctx context.Context, remote *sql.DB, sqlitePath string) (seeded bool, resultErr error) {
	if remote == nil {
		return false, errors.New("remote database handle is required")
	}
	if _, err := os.Stat(sqlitePath); err != nil {
		return false, fmt.Errorf("restored SQLite database is unavailable: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	dialect := databaseDialect(remote)
	tableNames, err := remoteRestoreTableNames(ctx, remote, dialect)
	if err != nil {
		return false, fmt.Errorf("inspect remote database tables: %w", err)
	}
	if len(tableNames) == 0 {
		return false, errors.New("remote database schema is not initialized")
	}
	available := make(map[string]string, len(tableNames))
	for _, name := range tableNames {
		canonical := strings.TrimPrefix(name, "srv_")
		if DatabaseIdentifier(dialect, canonical) == name {
			available[canonical] = name
		}
	}
	orderedTables := make([]string, 0, len(remoteRestoreSeedTables))
	for _, canonical := range remoteRestoreSeedTables {
		name, exists := available[canonical]
		if !exists {
			return false, fmt.Errorf("remote database schema is missing table %s", canonical)
		}
		orderedTables = append(orderedTables, name)
	}
	for _, table := range orderedTables {
		canonical := strings.TrimPrefix(table, "srv_")
		switch canonical {
		case "health_request_stats":
			var count, requests int
			if err := remote.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(requests_total), 0) FROM `+remoteTableIdentifier(dialect, canonical)).Scan(&count, &requests); err != nil {
				return false, err
			}
			if count > 1 || count == 1 && requests != 0 {
				return false, nil
			}
		default:
			var count int64
			if err := remote.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+remoteTableIdentifier(dialect, canonical)).Scan(&count); err != nil {
				return false, err
			}
			if count != 0 {
				return false, nil
			}
		}
	}
	local, err := Open(sqlitePath)
	if err != nil {
		return false, fmt.Errorf("migrate restored SQLite database before remote seeding: %w", err)
	}
	defer func() {
		if err := Close(local); resultErr == nil && err != nil {
			resultErr = err
		}
	}()
	err = Write(ctx, remote, func(tx *sql.Tx) error {
		for index := len(orderedTables) - 1; index >= 0; index-- {
			remoteTable := orderedTables[index]
			canonical := strings.TrimPrefix(remoteTable, "srv_")
			remoteName := remoteTableIdentifier(dialect, canonical)
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+remoteName); err != nil {
				return fmt.Errorf("clear empty remote table %s: %w", canonical, err)
			}
		}
		for _, remoteTable := range orderedTables {
			canonical := strings.TrimPrefix(remoteTable, "srv_")
			localTable := quoteSQLIdentifier(canonical, canonical)
			if err := copyRestoredTable(ctx, tx, local, remoteTableIdentifier(dialect, canonical), localTable, canonical, dialect); err != nil {
				return fmt.Errorf("seed restored table %s: %w", canonical, err)
			}
		}
		if dialect == "pgx" {
			for _, table := range []string{"audit_log", "scheduler_history", "backups"} {
				remoteName := DatabaseIdentifier(dialect, table)
				statement := `SELECT setval(pg_get_serial_sequence('` + remoteName + `', 'id'), COALESCE(MAX(id), 1), COUNT(*) > 0) FROM ` + remoteTableIdentifier(dialect, table)
				if _, err := tx.ExecContext(ctx, statement); err != nil {
					return fmt.Errorf("reset restored %s identity sequence: %w", table, err)
				}
			}
		}
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("seed remote restore database: %w", err)
	}
	if value, ok := replicaRegistry.Load(remote); ok {
		if err := value.(*ReadReplica).Synchronize(ctx); err != nil {
			return false, fmt.Errorf("refresh remote mirror after restore seeding: %w", err)
		}
	}
	return true, nil
}

func remoteRestoreTableNames(ctx context.Context, remote *sql.DB, dialect string) ([]string, error) {
	var query string
	switch dialect {
	case "libsql", "sqlite":
		query = `SELECT name FROM sqlite_master WHERE type = 'table' AND name LIKE 'srv_%' ORDER BY name`
	case "pgx":
		query = `SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema() AND table_name LIKE 'srv_%' ORDER BY table_name`
	case "mysql":
		query = `SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name LIKE 'srv_%' ORDER BY table_name`
	case "sqlserver":
		query = `SELECT name FROM sys.tables WHERE schema_id = SCHEMA_ID('dbo') AND name LIKE 'srv[_]%' ORDER BY name`
	default:
		return nil, fmt.Errorf("unsupported remote database dialect %q", dialect)
	}
	rows, err := remote.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tables, rows.Close()
}

func copyRestoredTable(ctx context.Context, tx *sql.Tx, local *sql.DB, remoteName, localName, canonical, dialect string) (resultErr error) {
	localRows, err := local.QueryContext(ctx, `SELECT * FROM `+localName)
	if err != nil {
		return fmt.Errorf("read restored table: %w", err)
	}
	columns, err := localRows.Columns()
	if err != nil {
		return errors.Join(err, localRows.Close())
	}
	quotedColumns := make([]string, len(columns))
	placeholders := make([]string, len(columns))
	for index, column := range columns {
		quotedColumns[index] = quoteSQLIdentifier(column, column)
		placeholders[index] = "?"
	}
	insertSQL := `INSERT INTO ` + remoteName + ` (` + strings.Join(quotedColumns, ",") + `) VALUES (` + strings.Join(placeholders, ",") + `)`
	identityInsert := dialect == "sqlserver" && (canonical == "audit_log" || canonical == "scheduler_history" || canonical == "backups")
	if identityInsert {
		if _, err := tx.ExecContext(ctx, `SET IDENTITY_INSERT `+remoteName+` ON`); err != nil {
			return errors.Join(fmt.Errorf("enable SQL Server identity insert: %w", err), localRows.Close())
		}
		defer func() {
			_, offErr := tx.ExecContext(ctx, `SET IDENTITY_INSERT `+remoteName+` OFF`)
			resultErr = errors.Join(resultErr, offErr)
		}()
	}
	values := make([]any, len(columns))
	pointers := make([]any, len(values))
	for index := range values {
		pointers[index] = &values[index]
	}
	for localRows.Next() {
		if err := localRows.Scan(pointers...); err != nil {
			return errors.Join(err, localRows.Close())
		}
		if _, err := tx.ExecContext(ctx, insertSQL, values...); err != nil {
			return errors.Join(fmt.Errorf("write restored table: %w", err), localRows.Close())
		}
	}
	if err := localRows.Err(); err != nil {
		return errors.Join(err, localRows.Close())
	}
	if err := localRows.Close(); err != nil {
		return err
	}
	return nil
}
