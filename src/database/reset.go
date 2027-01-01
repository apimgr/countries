package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
)

type applicationTable struct {
	schema string
	name   string
}

// HasApplicationTables reports whether a database contains this application's schema.
func HasApplicationTables(ctx context.Context, db *sql.DB) (bool, error) {
	if db == nil {
		return false, errors.New("database handle is required")
	}
	dialect := databaseDialect(db)
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, fmt.Errorf("open application schema check connection: %w", err)
	}
	defer conn.Close()
	tables, err := listApplicationTables(ctx, conn, dialect)
	if err != nil {
		return false, err
	}
	return len(tables) > 0, nil
}

// DropApplicationTables removes only this application's remote tables.
func DropApplicationTables(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return errors.New("database handle is required")
	}
	dialect := databaseDialect(db)
	if dialect != "sqlite" && dialect != "libsql" && dialect != "pgx" && dialect != "mysql" && dialect != "sqlserver" {
		return errors.New("application table reset requires a supported database")
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("open remote reset connection: %w", err)
	}
	defer conn.Close()
	tables, err := listApplicationTables(ctx, conn, dialect)
	if err != nil {
		return err
	}
	if dialect == "mysql" {
		if _, err := conn.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS = 0"); err != nil {
			return fmt.Errorf("disable foreign key checks for application reset: %w", err)
		}
		defer conn.ExecContext(context.Background(), "SET FOREIGN_KEY_CHECKS = 1")
	}
	if dialect == "sqlite" {
		if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
			return fmt.Errorf("disable foreign keys for application reset: %w", err)
		}
		defer conn.ExecContext(context.Background(), "PRAGMA foreign_keys = ON")
	}
	if dialect == "sqlserver" {
		if err := dropApplicationForeignKeys(ctx, conn); err != nil {
			return err
		}
	}
	sort.Slice(tables, func(i, j int) bool {
		leftState := strings.EqualFold(tables[i].name, "srv_server_state") || dialect == "sqlite" && strings.EqualFold(tables[i].name, "server_state")
		rightState := strings.EqualFold(tables[j].name, "srv_server_state") || dialect == "sqlite" && strings.EqualFold(tables[j].name, "server_state")
		if leftState != rightState {
			return !leftState
		}
		return tables[i].name > tables[j].name
	})
	for _, table := range tables {
		name := quoteResetIdentifier(dialect, table.name)
		if table.schema != "" {
			name = quoteResetIdentifier(dialect, table.schema) + "." + name
		}
		statement := "DROP TABLE IF EXISTS " + name
		if dialect == "pgx" {
			statement += " CASCADE"
		}
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("drop application table %s: %w", table.name, err)
		}
	}
	return nil
}

func listApplicationTables(ctx context.Context, conn *sql.Conn, dialect string) ([]applicationTable, error) {
	query := ""
	switch dialect {
	case "libsql":
		query = "SELECT name FROM sqlite_master WHERE type = 'table' AND substr(name, 1, 4) = 'srv_'"
	case "sqlite":
		return localApplicationTables(), nil
	case "pgx":
		query = "SELECT table_schema, table_name FROM information_schema.tables WHERE table_schema = current_schema() AND left(table_name, 4) = 'srv_'"
	case "mysql":
		query = "SELECT table_schema, table_name FROM information_schema.tables WHERE table_schema = DATABASE() AND left(table_name, 4) = 'srv_'"
	case "sqlserver":
		query = "SELECT s.name, t.name FROM sys.tables t JOIN sys.schemas s ON s.schema_id = t.schema_id WHERE left(t.name, 4) = 'srv_'"
	default:
		return nil, errors.New("unsupported remote database driver")
	}
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list application tables for reset: %w", err)
	}
	defer rows.Close()
	var tables []applicationTable
	for rows.Next() {
		var table applicationTable
		if dialect == "libsql" {
			err = rows.Scan(&table.name)
		} else {
			err = rows.Scan(&table.schema, &table.name)
		}
		if err != nil {
			return nil, fmt.Errorf("read application table name: %w", err)
		}
		if strings.HasPrefix(strings.ToLower(table.name), "srv_") {
			tables = append(tables, table)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list application tables for reset: %w", err)
	}
	return tables, nil
}

func localApplicationTables() []applicationTable {
	const prefix = "CREATE TABLE IF NOT EXISTS "
	tables := make([]applicationTable, 0, len(createTables))
	for _, statement := range createTables {
		if !strings.HasPrefix(statement, prefix) {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(statement, prefix))
		if len(fields) == 0 {
			continue
		}
		tables = append(tables, applicationTable{name: strings.Trim(fields[0], "`\"[]")})
	}
	return tables
}

func dropApplicationForeignKeys(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, "SELECT ps.name, pt.name, fk.name FROM sys.foreign_keys fk JOIN sys.tables pt ON pt.object_id = fk.parent_object_id JOIN sys.schemas ps ON ps.schema_id = pt.schema_id WHERE left(pt.name, 4) = 'srv_'")
	if err != nil {
		return fmt.Errorf("list application foreign keys for reset: %w", err)
	}
	type foreignKey struct{ schema, table, name string }
	var keys []foreignKey
	for rows.Next() {
		var key foreignKey
		if err := rows.Scan(&key.schema, &key.table, &key.name); err != nil {
			_ = rows.Close()
			return fmt.Errorf("read application foreign key: %w", err)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("list application foreign keys for reset: %w", err)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, key := range keys {
		statement := "ALTER TABLE " + quoteResetIdentifier("sqlserver", key.schema) + "." + quoteResetIdentifier("sqlserver", key.table) + " DROP CONSTRAINT " + quoteResetIdentifier("sqlserver", key.name)
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("drop application foreign key %s: %w", key.name, err)
		}
	}
	return nil
}

func quoteResetIdentifier(dialect, value string) string {
	switch dialect {
	case "mysql":
		return "`" + strings.ReplaceAll(value, "`", "``") + "`"
	case "sqlserver":
		return "[" + strings.ReplaceAll(value, "]", "]]") + "]"
	default:
		return "\"" + strings.ReplaceAll(value, "\"", "\"\"") + "\""
	}
}

// ClearCacheKeyPrefix removes only the application's keys from an external cache.
func ClearCacheKeyPrefix(ctx context.Context, options CacheOptions, prefix string) error {
	client, err := OpenCache(options)
	if err != nil {
		if client != nil {
			_ = client.Close()
		}
		return err
	}
	if client == nil {
		return nil
	}
	defer client.Close()
	if prefix == "" {
		return errors.New("cache key prefix is required for reset")
	}
	var cursor uint64
	for {
		keys, next, err := client.Scan(ctx, cursor, prefix+"*", 500).Result()
		if err != nil {
			return fmt.Errorf("scan application cache keys: %w", err)
		}
		if len(keys) > 0 {
			if err := client.Del(ctx, keys...).Err(); err != nil {
				return fmt.Errorf("delete application cache keys: %w", err)
			}
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	return nil
}
