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
)

// DatabaseAnomaly identifies a structured database-integrity signal without
// retaining driver diagnostics that may contain query or connection details.
type DatabaseAnomaly struct {
	Signal     string    `json:"signal"`
	DetectedAt time.Time `json:"detected_at"`
}

var databaseAnomalies sync.Map
var databaseAnomalyHandlers sync.Map

// Anomaly returns the latched anomaly for a database handle, if one exists.
func Anomaly(db *sql.DB) (DatabaseAnomaly, bool) {
	if db == nil {
		return DatabaseAnomaly{}, false
	}
	value, ok := databaseAnomalies.Load(db)
	if !ok {
		return DatabaseAnomaly{}, false
	}
	return value.(DatabaseAnomaly), true
}

// ClearAnomaly clears a database anomaly after its scheduled checks pass.
func ClearAnomaly(db *sql.DB) {
	if db != nil {
		databaseAnomalies.Delete(db)
	}
}

// SetAnomalyHandler registers the callback used when a database first enters
// anomaly state. Passing nil removes the callback.
func SetAnomalyHandler(db *sql.DB, handler func(DatabaseAnomaly)) {
	if db == nil {
		return
	}
	if handler == nil {
		databaseAnomalyHandlers.Delete(db)
		return
	}
	databaseAnomalyHandlers.Store(db, handler)
}

// IsAnomalyError matches only typed engine error fields named by PART 11.
func IsAnomalyError(driverName string, err error) bool {
	if err == nil {
		return false
	}
	switch normalizeDatabaseDriver(driverName) {
	case "sqlite":
		var sqliteErr interface{ Code() int }
		if !errors.As(err, &sqliteErr) {
			return false
		}
		switch sqliteErr.Code() & 0xff {
		case 10, 11, 26:
			return true
		}
	case "pgx":
		var postgresErr *pgconn.PgError
		if errors.As(err, &postgresErr) {
			return strings.HasPrefix(postgresErr.Code, "XX") || strings.HasPrefix(postgresErr.Code, "58")
		}
	case "mysql":
		var mysqlErr *mysqldriver.MySQLError
		if errors.As(err, &mysqlErr) {
			return mysqlErr.Number == 1030 || mysqlErr.Number == 1194 || mysqlErr.Number == 1195
		}
	case "sqlserver":
		var sqlServerErr mssql.Error
		if errors.As(err, &sqlServerErr) {
			if isSQLServerAnomalyNumber(sqlServerErr.Number) {
				return true
			}
			for _, nested := range sqlServerErr.All {
				if isSQLServerAnomalyNumber(nested.Number) {
					return true
				}
			}
		}
	}
	return false
}

func isSQLServerAnomalyNumber(number int32) bool {
	return number == 823 || number == 824 || number == 825
}

func recordAnomaly(db *sql.DB, signal string) {
	if db == nil {
		return
	}
	state := DatabaseAnomaly{Signal: signal, DetectedAt: time.Now().UTC()}
	if _, loaded := databaseAnomalies.LoadOrStore(db, state); loaded {
		return
	}
	if callback, ok := databaseAnomalyHandlers.Load(db); ok {
		callback.(func(DatabaseAnomaly))(state)
	}
}

func recordDriverAnomaly(db *sql.DB, err error) {
	if IsAnomalyError(databaseDialect(db), err) {
		recordAnomaly(db, "engine_error")
	}
}

func recordReplicaWriteAnomaly(db *sql.DB, err error) {
	if IsAnomalyError("sqlite", err) {
		recordAnomaly(db, "engine_error")
		return
	}
	recordDriverAnomaly(db, err)
}

// CheckIntegrity runs the driver's scheduled integrity checks. PostgreSQL
// intentionally has no scheduled integrity check; its typed engine codes and
// post-migration schema validation remain active.
func CheckIntegrity(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return errors.New("database handle is unavailable")
	}
	switch databaseDialect(db) {
	case "sqlite", "libsql":
		if err := checkSQLiteIntegrity(ctx, db); err != nil {
			recordDriverAnomaly(db, err)
			return err
		}
	case "mysql":
		if err := checkMySQLIntegrity(ctx, db); err != nil {
			recordDriverAnomaly(db, err)
			return err
		}
	case "sqlserver":
		if err := checkSQLServerIntegrity(ctx, db); err != nil {
			recordDriverAnomaly(db, err)
			return err
		}
	}
	if err := validateSchema(ctx, db); err != nil {
		return err
	}
	if databaseDialect(db) != "pgx" {
		ClearAnomaly(db)
	}
	return nil
}

func checkSQLServerIntegrity(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, "DBCC CHECKDB WITH NO_INFOMSGS, ALL_ERRORMSGS")
	if err != nil {
		return err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return err
	}
	errorIndex := -1
	for index, name := range columns {
		if strings.EqualFold(name, "Error") {
			errorIndex = index
			break
		}
	}
	if errorIndex < 0 {
		return nil
	}
	values := make([]any, len(columns))
	destinations := make([]any, len(columns))
	for index := range values {
		destinations[index] = &values[index]
	}
	for rows.Next() {
		if err := rows.Scan(destinations...); err != nil {
			return err
		}
		if number, ok := values[errorIndex].(int64); ok && number != 0 {
			recordAnomaly(db, "checkdb")
			return errors.New("database integrity check failed")
		}
	}
	return rows.Err()
}

func checkSQLiteIntegrity(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return err
	}
	for rows.Next() {
		var result string
		if err := rows.Scan(&result); err != nil {
			_ = rows.Close()
			return err
		}
		if !strings.EqualFold(strings.TrimSpace(result), "ok") {
			_ = rows.Close()
			recordAnomaly(db, "integrity_check")
			return errors.New("database integrity check failed")
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	rows, err = db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	defer rows.Close()
	if rows.Next() {
		recordAnomaly(db, "foreign_key_check")
		return errors.New("database foreign-key check failed")
	}
	return rows.Err()
}

func checkMySQLIntegrity(ctx context.Context, db *sql.DB) error {
	for _, table := range schemaTableNames() {
		mapped := DatabaseIdentifier("mysql", table)
		query := "CHECK TABLE `" + strings.ReplaceAll(mapped, "`", "``") + "`"
		rows, err := db.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		for rows.Next() {
			var reportedTable, messageType, message string
			if err := rows.Scan(&reportedTable, &messageType, &message); err != nil {
				_ = rows.Close()
				return err
			}
			if !strings.EqualFold(messageType, "status") || !strings.EqualFold(strings.TrimSpace(message), "OK") {
				_ = rows.Close()
				recordAnomaly(db, "check_table")
				return errors.New("database table integrity check failed")
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	return nil
}

func schemaTableNames() []string {
	tables := make([]string, 0, len(createTables))
	for _, statement := range createTables {
		upper := strings.ToUpper(statement)
		marker := "CREATE TABLE IF NOT EXISTS "
		start := strings.Index(upper, marker)
		if start < 0 {
			continue
		}
		start += len(marker)
		end := strings.IndexAny(statement[start:], " (")
		if end > 0 {
			tables = append(tables, strings.Trim(statement[start:start+end], "`\"[]"))
		}
	}
	return tables
}

func validateSchema(ctx context.Context, db *sql.DB) error {
	for _, statement := range createTables {
		table, columns, ok := schemaStatementColumns(statement)
		if !ok {
			continue
		}
		for _, column := range columns {
			exists, err := hasColumn(ctx, db, table, column)
			if err != nil {
				return fmt.Errorf("inspect schema table %s: %w", table, err)
			}
			if !exists {
				recordAnomaly(db, "schema_invariant")
				return fmt.Errorf("database schema invariant is missing %s.%s", table, column)
			}
		}
	}
	return nil
}

func schemaStatementColumns(statement string) (string, []string, bool) {
	upper := strings.ToUpper(statement)
	marker := "CREATE TABLE IF NOT EXISTS "
	start := strings.Index(upper, marker)
	if start < 0 {
		return "", nil, false
	}
	start += len(marker)
	relativeOpen := strings.Index(statement[start:], "(")
	if relativeOpen < 0 {
		return "", nil, false
	}
	table := strings.Trim(statement[start:start+relativeOpen], " `\"[]")
	definition := statement[start+relativeOpen+1 : strings.LastIndex(statement, ")")]
	var columns []string
	depth, partStart := 0, 0
	for index, char := range definition {
		switch char {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				columns = appendSchemaColumn(columns, definition[partStart:index])
				partStart = index + 1
			}
		}
	}
	columns = appendSchemaColumn(columns, definition[partStart:])
	return table, columns, true
}

func appendSchemaColumn(columns []string, definition string) []string {
	fields := strings.Fields(strings.TrimSpace(definition))
	if len(fields) == 0 {
		return columns
	}
	name := strings.Trim(fields[0], " `\"[]")
	switch strings.ToUpper(name) {
	case "PRIMARY", "UNIQUE", "CHECK", "FOREIGN", "CONSTRAINT":
		return columns
	default:
		return append(columns, name)
	}
}
