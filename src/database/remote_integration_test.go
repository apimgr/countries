//go:build database_integration

package database

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestRemoteDatabaseIntegration(t *testing.T) {
	driverName := strings.TrimSpace(os.Getenv("COUNTRIES_REMOTE_DB_DRIVER"))
	dsn := strings.TrimSpace(os.Getenv("COUNTRIES_REMOTE_DB_DSN"))
	token := os.Getenv("COUNTRIES_REMOTE_DB_TOKEN")
	keyHex := strings.TrimSpace(os.Getenv("COUNTRIES_REMOTE_DB_CACHE_KEY"))
	if driverName == "" && dsn == "" && token == "" && keyHex == "" {
		t.Skip("remote database integration environment is not configured")
	}
	if driverName == "" || dsn == "" || keyHex == "" {
		t.Fatal("remote database integration requires driver, DSN, and cache key")
	}
	driverName = normalizeDatabaseDriver(driverName)
	if driverName != "libsql" && driverName != "pgx" && driverName != "mysql" && driverName != "sqlserver" {
		t.Fatalf("unsupported remote database integration driver %q", driverName)
	}
	key, err := hex.DecodeString(keyHex)
	if err != nil || len(key) != 32 {
		t.Fatal("remote database integration cache key must be 32 bytes encoded as hex")
	}
	parsedDSN, err := url.Parse(dsn)
	if err != nil || parsedDSN.Hostname() == "" || driverName != "libsql" && parsedDSN.Port() == "" {
		t.Fatal("remote database integration DSN has no valid network endpoint")
	}
	if driverName != "libsql" {
		probe, err := net.DialTimeout("tcp", net.JoinHostPort(parsedDSN.Hostname(), parsedDSN.Port()), 5*time.Second)
		if err != nil {
			t.Fatalf("remote database integration endpoint is unreachable: %v", err)
		}
		_ = probe.Close()
	}
	connectCtx, connectCancel := context.WithTimeout(context.Background(), 10*time.Second)
	driverDSN, err := remoteDatabaseDSN(driverName, DatabaseOptions{URL: dsn})
	if err != nil {
		connectCancel()
		t.Fatalf("configure remote database URL: %s", safeRemoteConnectError(err, parsedDSN))
	}
	connector, err := remoteDatabaseConnectorWithOptions(driverName, driverDSN, DatabaseOptions{URL: dsn, Token: token})
	if err != nil {
		connectCancel()
		t.Fatalf("configure remote database driver: %s", safeRemoteConnectError(err, parsedDSN))
	}
	connection, err := connector.Connect(connectCtx)
	connectCancel()
	if err != nil {
		t.Fatalf("connect remote database driver: %s", safeRemoteConnectError(err, parsedDSN))
	}
	if err := connection.Close(); err != nil {
		t.Fatalf("close remote database driver connection: %s", safeRemoteConnectError(err, parsedDSN))
	}

	db, err := OpenConfigured(DatabaseOptions{
		Driver:  driverName,
		URL:     dsn,
		Token:   token,
		DataDir: t.TempDir(),
		Cache:   ReplicaOptions{EncryptionKey: key, SyncInterval: time.Hour.String()},
	})
	if err != nil {
		t.Fatalf("open configured remote database: %s", safeDatabaseError(err))
	}
	t.Cleanup(func() {
		if err := Close(db); err != nil {
			t.Errorf("close configured remote database: %s", safeDatabaseError(err))
		}
	})
	if IsSchemaDegraded(db) {
		t.Fatal("remote database schema initialization entered degraded mode")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := EnsureSchema(ctx, db); err != nil {
		t.Fatalf("first explicit schema re-run failed: %s", safeDatabaseError(err))
	}
	if err := EnsureSchema(ctx, db); err != nil {
		t.Fatalf("second explicit schema re-run failed: %s", safeDatabaseError(err))
	}
	if IsSchemaDegraded(db) {
		t.Fatal("repeated remote schema initialization entered degraded mode")
	}

	checkCanonicalTablesAndColumns(t, ctx, db, driverName)
	checkCanonicalIndexes(t, ctx, db, driverName)
	checkRemoteCRUDAndTransaction(t, ctx, db)
	checkRemoteRestoreSeeding(t, ctx, db, driverName)
	checkConfiguredMirrorRecovery(t, ctx, db, driverName)
}

func checkConfiguredMirrorRecovery(t *testing.T, ctx context.Context, db *sql.DB, dialect string) {
	t.Helper()
	value, ok := replicaRegistry.Load(db)
	if !ok {
		t.Fatal("configured remote database has no mirror replica")
	}
	replica := value.(*ReadReplica)
	key := fmt.Sprintf("configured-recovery-%d", time.Now().UnixNano())
	baseTime := time.Now().UTC().Truncate(time.Second)
	localTime := baseTime.Add(time.Second)
	keyColumn := `"key"`
	if dialect == "mysql" {
		keyColumn = "`key`"
	} else if dialect == "sqlserver" {
		keyColumn = "[key]"
	}
	if err := Write(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO server_state(key,value,updated_at) VALUES(?,?,?)`, key, "remote", baseTime)
		return err
	}); err != nil {
		t.Fatalf("create configured recovery fixture: %v", err)
	}
	t.Cleanup(func() {
		if _, err := replica.remote.ExecContext(context.Background(), `DELETE FROM `+remoteTableIdentifier(dialect, "server_state")+` WHERE `+keyColumn+` = ?`, key); err != nil {
			t.Errorf("remove configured recovery remote fixture: %s", safeDatabaseError(err))
		}
		if _, err := replica.store.writeDB.ExecContext(context.Background(), `DELETE FROM server_state WHERE key = ?`, key); err != nil {
			t.Errorf("remove configured recovery mirror fixture: %s", safeDatabaseError(err))
		}
	})
	replica.setDegraded(true)
	if err := Write(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE server_state SET value=?,updated_at=? WHERE `+keyColumn+`=?`, "offline", localTime, key)
		return err
	}); err != nil {
		t.Fatalf("write through configured mirror during simulated outage: %s", safeDatabaseError(err))
	}
	var journalBaseUpdatedAt sql.NullString
	if err := replica.store.readDB.QueryRowContext(ctx, "SELECT base_updated_at FROM mirror_journal WHERE table_name = ? AND row_key LIKE ? ORDER BY seq LIMIT 1", "server_state", "%"+key+"%").Scan(&journalBaseUpdatedAt); err != nil {
		t.Fatalf("read configured recovery journal base timestamp: %s", safeDatabaseError(err))
	}
	remoteName := remoteTableIdentifier(dialect, "server_state")
	var remoteValue string
	if err := replica.remote.QueryRowContext(ctx, `SELECT value FROM `+remoteName+` WHERE `+keyColumn+` = ?`, key).Scan(&remoteValue); err != nil || remoteValue != "remote" {
		t.Fatalf("remote value during simulated outage = %q, err=%s; want remote", remoteValue, safeDatabaseError(err))
	}
	if err := replica.syncOrRecover(ctx); err != nil {
		t.Fatalf("recover configured mirror through owned raw remote: %s", safeDatabaseError(err))
	}
	if replica.IsDegraded() {
		t.Fatal("configured mirror remained degraded after recovery")
	}
	if err := replica.remote.QueryRowContext(ctx, `SELECT value FROM `+remoteName+` WHERE `+keyColumn+` = ?`, key).Scan(&remoteValue); err != nil || remoteValue != "offline" {
		var remoteUpdatedAt, mirrorUpdatedAt any
		_ = replica.remote.QueryRowContext(ctx, `SELECT updated_at FROM `+remoteName+` WHERE `+keyColumn+` = ?`, key).Scan(&remoteUpdatedAt)
		_ = replica.store.readDB.QueryRowContext(ctx, "SELECT updated_at FROM server_state WHERE key = ?", key).Scan(&mirrorUpdatedAt)
		t.Fatalf("remote value after configured recovery = %q, err=%v; want offline (remote updated_at=%#v, mirror updated_at=%#v, journal base updated_at=%q)", remoteValue, err, remoteUpdatedAt, mirrorUpdatedAt, journalBaseUpdatedAt.String)
	}
	var journalCount int
	if err := replica.store.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM mirror_journal`).Scan(&journalCount); err != nil || journalCount != 0 {
		t.Fatalf("configured recovery journal rows = %d, err=%s; want 0", journalCount, safeDatabaseError(err))
	}
}

func checkRemoteRestoreSeeding(t *testing.T, ctx context.Context, remote *sql.DB, driverName string) {
	t.Helper()
	fixturePath := filepath.Join(t.TempDir(), "server.db")
	local, err := Open(fixturePath)
	if err != nil {
		t.Fatalf("create SQLite restore fixture: %v", err)
	}
	key := fmt.Sprintf("restore-seed-%d", time.Now().UnixNano())
	if _, err := local.ExecContext(ctx, `INSERT INTO server_state(key,value,updated_at) VALUES(?,?,CURRENT_TIMESTAMP)`, key, "restored"); err != nil {
		_ = Close(local)
		t.Fatalf("write SQLite restore fixture: %v", err)
	}
	if _, err := local.ExecContext(ctx, `INSERT INTO audit_log(id,timestamp,level,category,action) VALUES(1,?,?,?,?)`, time.Now().Unix(), "info", "integration", "restore_seed"); err != nil {
		_ = Close(local)
		t.Fatalf("write SQLite identity fixture: %v", err)
	}
	if err := Close(local); err != nil {
		t.Fatalf("close SQLite restore fixture: %v", err)
	}
	seeded, err := SeedRemoteIfEmpty(ctx, remote, fixturePath)
	if err != nil || !seeded {
		t.Fatalf("seed %s database from SQLite restore: seeded=%t err=%s", driverName, seeded, safeDatabaseError(err))
	}
	t.Cleanup(func() {
		if _, err := remote.ExecContext(context.Background(), `DELETE FROM server_state WHERE key = ?`, key); err != nil {
			t.Errorf("remove restored integration state: %s", safeDatabaseError(err))
		}
		if _, err := remote.ExecContext(context.Background(), `DELETE FROM audit_log WHERE category = 'integration' AND action IN ('restore_seed','restore_seed_auto_id')`); err != nil {
			t.Errorf("remove restored integration audit rows: %s", safeDatabaseError(err))
		}
	})
	var value string
	if err := remote.QueryRowContext(ctx, `SELECT value FROM server_state WHERE key = ?`, key).Scan(&value); err != nil || value != "restored" {
		var rawRemoteValue string
		var rawRemoteErr error
		var mirrorValue string
		var mirrorErr error
		var replicaState string
		if replicaValue, ok := replicaRegistry.Load(remote); ok {
			replica := replicaValue.(*ReadReplica)
			rawRemoteErr = replica.remote.QueryRowContext(ctx, `SELECT value FROM `+remoteTableIdentifier(databaseDialect(remote), "server_state")+` WHERE key = ?`, key).Scan(&rawRemoteValue)
			mirrorErr = replica.store.readDB.QueryRowContext(ctx, `SELECT value FROM server_state WHERE key = ?`, key).Scan(&mirrorValue)
			replica.mu.RLock()
			replicaState = fmt.Sprintf("degraded=%t dirty=%t", replica.degraded, replica.dirty["server_state"])
			replica.mu.RUnlock()
		}
		t.Fatalf("seeded server_state value = %q, err=%v; raw remote value = %q, err=%v; mirror value = %q, err=%v; replica %s", value, err, rawRemoteValue, rawRemoteErr, mirrorValue, mirrorErr, replicaState)
	}
	if _, err := remote.ExecContext(ctx, `INSERT INTO audit_log(timestamp,level,category,action) VALUES(?,?,?,?)`, time.Now().Unix(), "info", "integration", "restore_seed_auto_id"); err != nil {
		t.Fatalf("insert after restored identity seed on %s: %s", driverName, safeDatabaseError(err))
	}
	seeded, err = SeedRemoteIfEmpty(ctx, remote, fixturePath)
	if err != nil || seeded {
		t.Fatalf("second seed into nonempty %s database: seeded=%t err=%s", driverName, seeded, safeDatabaseError(err))
	}
}

func checkCanonicalTablesAndColumns(t *testing.T, ctx context.Context, db *sql.DB, driverName string) {
	t.Helper()
	for _, statement := range createTables {
		table, columns, err := canonicalTableDefinition(statement)
		if err != nil {
			t.Fatalf("read canonical table definition: %v", err)
		}
		for _, name := range append([]string{table}, columns...) {
			if name == table {
				var count int
				query := "SELECT COUNT(*) FROM information_schema.tables WHERE table_name = ?"
				switch driverName {
				case "pgx":
					query = "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = ?"
				case "sqlserver":
					query = "SELECT COUNT(*) FROM sys.tables WHERE name = ?"
				}
				if err := db.QueryRowContext(ctx, query, DatabaseIdentifier(driverName, table)).Scan(&count); err != nil {
					t.Fatalf("inspect canonical table %s: %s", table, safeDatabaseError(err))
				}
				if count != 1 {
					t.Errorf("canonical table %s is missing", table)
				}
				continue
			}
			found, err := hasColumn(ctx, db, table, name)
			if err != nil {
				t.Fatalf("inspect canonical column %s.%s: %s", table, name, safeDatabaseError(err))
			}
			if !found {
				t.Errorf("canonical column %s.%s is missing", table, name)
			}
		}
	}
}

func checkCanonicalIndexes(t *testing.T, ctx context.Context, db *sql.DB, driverName string) {
	t.Helper()
	for _, statement := range createIndexes {
		name := canonicalIndexName(statement)
		if name == "" {
			continue
		}
		var count int
		query := "SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND index_name = ?"
		switch driverName {
		case "pgx":
			query = "SELECT COUNT(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = ?"
		case "sqlserver":
			query = "SELECT COUNT(*) FROM sys.indexes WHERE name = ?"
		}
		if err := db.QueryRowContext(ctx, query, DatabaseIdentifier(driverName, name)).Scan(&count); err != nil {
			t.Fatalf("inspect canonical index %s: %s", name, safeDatabaseError(err))
		}
		if count == 0 {
			t.Errorf("canonical index %s is missing", name)
		}
	}
}

func checkRemoteCRUDAndTransaction(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	key := fmt.Sprintf("integration-%d", time.Now().UnixNano())
	value := "created"
	if _, err := db.ExecContext(ctx, `INSERT INTO server_state (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)`, key, value); err != nil {
		t.Fatalf("insert integration row: %s", safeDatabaseError(err))
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), `DELETE FROM server_state WHERE key = ?`, key); err != nil {
			t.Errorf("delete integration row: %s", safeDatabaseError(err))
		}
	})

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin integration transaction: %s", safeDatabaseError(err))
	}
	if _, err := tx.ExecContext(ctx, `UPDATE server_state SET value = ? WHERE key = ?`, "rolled-back", key); err != nil {
		_ = tx.Rollback()
		t.Fatalf("update integration row before rollback: %s", safeDatabaseError(err))
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback integration transaction: %s", safeDatabaseError(err))
	}
	var got string
	if err := db.QueryRowContext(ctx, `SELECT value FROM server_state WHERE key = ?`, key).Scan(&got); err != nil {
		t.Fatalf("read rolled-back integration row: %s", safeDatabaseError(err))
	}
	if got != "created" {
		t.Fatalf("rollback left value %q, want created", got)
	}

	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin commit integration transaction: %s", safeDatabaseError(err))
	}
	if _, err := tx.ExecContext(ctx, `UPDATE server_state SET value = ? WHERE key = ?`, "committed", key); err != nil {
		_ = tx.Rollback()
		t.Fatalf("update integration row in transaction: %s", safeDatabaseError(err))
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit integration transaction: %s", safeDatabaseError(err))
	}
	if err := db.QueryRowContext(ctx, `SELECT value FROM server_state WHERE key = ?`, key).Scan(&got); err != nil {
		t.Fatalf("read integration row: %s", safeDatabaseError(err))
	}
	if got != "committed" {
		t.Fatalf("transaction value = %q, want committed", got)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM server_state WHERE key = ?`, key); err != nil {
		t.Fatalf("delete integration row: %s", safeDatabaseError(err))
	}
	var remaining int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM server_state WHERE key = ?`, key).Scan(&remaining); err != nil {
		t.Fatalf("verify deleted integration row: %s", safeDatabaseError(err))
	}
	if remaining != 0 {
		t.Fatalf("delete left %d integration rows, want 0", remaining)
	}
}

func canonicalTableDefinition(statement string) (string, []string, error) {
	pattern := regexp.MustCompile(`(?is)^\s*CREATE\s+TABLE\s+IF\s+NOT\s+EXISTS\s+([a-z_][a-z0-9_]*)\s*\((.*)\)\s*$`)
	matches := pattern.FindStringSubmatch(statement)
	if matches == nil {
		return "", nil, fmt.Errorf("unrecognized CREATE TABLE statement")
	}
	columns := make([]string, 0)
	for _, definition := range splitSchemaDefinitions(matches[2]) {
		fields := strings.Fields(strings.TrimSpace(definition))
		if len(fields) == 0 {
			continue
		}
		first := strings.ToUpper(strings.Trim(fields[0], "`[]\""))
		if first == "PRIMARY" || first == "UNIQUE" || first == "FOREIGN" || first == "CONSTRAINT" || first == "CHECK" {
			continue
		}
		columns = append(columns, strings.Trim(fields[0], "`[]\""))
	}
	return matches[1], columns, nil
}

func splitSchemaDefinitions(definition string) []string {
	var result []string
	start := 0
	depth := 0
	quote := byte(0)
	for index := 0; index < len(definition); index++ {
		current := definition[index]
		if quote != 0 {
			if current == quote {
				if index+1 < len(definition) && definition[index+1] == quote {
					index++
				} else {
					quote = 0
				}
			}
			continue
		}
		if current == '\'' || current == '"' || current == '`' {
			quote = current
			continue
		}
		switch current {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				result = append(result, definition[start:index])
				start = index + 1
			}
		}
	}
	return append(result, definition[start:])
}

func canonicalIndexName(statement string) string {
	pattern := regexp.MustCompile(`(?i)^\s*CREATE\s+(?:UNIQUE\s+)?INDEX\s+IF\s+NOT\s+EXISTS\s+([a-z_][a-z0-9_]*)`)
	matches := pattern.FindStringSubmatch(statement)
	if matches == nil {
		return ""
	}
	return matches[1]
}

func safeDatabaseError(err error) string {
	if err == nil {
		return "unknown database error"
	}
	return "database operation failed"
}

func safeRemoteConnectError(err error, parsedDSN *url.URL) string {
	if err == nil {
		return "unknown database error"
	}
	message := err.Error()
	if parsedDSN.User != nil {
		message = strings.ReplaceAll(message, parsedDSN.User.String(), "[redacted]")
		if password, ok := parsedDSN.User.Password(); ok && password != "" {
			message = strings.ReplaceAll(message, password, "[redacted]")
		}
	}
	return message
}
