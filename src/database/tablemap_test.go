package database

import (
	"strings"
	"testing"
)

func TestDatabaseIdentifier(t *testing.T) {
	for _, test := range []struct {
		driver, name, want string
	}{
		{"sqlite", "api_tokens", "api_tokens"},
		{"libsql", "api_tokens", "srv_api_tokens"},
		{"pgx", "api_tokens", "srv_api_tokens"},
		{"mysql", "api_tokens", "srv_api_tokens"},
		{"sqlserver", "api_tokens", "srv_api_tokens"},
		{"libsql", "server_state", "srv_server_state"},
		{"pgx", "update_check_state", "srv_update_check_state"},
		{"turso", "idx_api_tokens_hash", "srv_idx_api_tokens_hash"},
		{"libsql", "srv_api_tokens", "srv_api_tokens"},
		{"libsql", "token_hash", "token_hash"},
	} {
		if got := DatabaseIdentifier(test.driver, test.name); got != test.want {
			t.Errorf("DatabaseIdentifier(%q, %q) = %q, want %q", test.driver, test.name, got, test.want)
		}
	}
}

func TestRewriteSQLForRemotePlaceholderDialects(t *testing.T) {
	query := "SELECT value FROM server_state WHERE key = ? AND value <> '?'"
	for _, test := range []struct {
		dialect string
		want    string
	}{
		{"pgx", "SELECT value FROM srv_server_state WHERE key = $1 AND value <> '?'"},
		{"sqlserver", "SELECT value FROM dbo.srv_server_state WHERE [key] = @p1 AND value <> '?'"},
		{"mysql", "SELECT value FROM srv_server_state WHERE `key` = ? AND value <> '?'"},
	} {
		if got := rewriteSQLForDialect(query, test.dialect); got != test.want {
			t.Errorf("rewriteSQLForDialect(%q) = %q, want %q", test.dialect, got, test.want)
		}
	}
}

func TestRewriteRemoteSchemaAndUpsertDialects(t *testing.T) {
	mysqlSchema := rewriteSQLForDialect("CREATE TABLE ip_blocks (ip TEXT PRIMARY KEY, filename TEXT NOT NULL UNIQUE, cidr TEXT NOT NULL DEFAULT '', keyservers_published TEXT NOT NULL DEFAULT '[]', category TEXT, actor_ip TEXT, target_type TEXT, target_id TEXT, task_id TEXT, token_prefix TEXT, owner_id TEXT)", "mysql")
	for _, fragment := range []string{"ip VARCHAR(191) PRIMARY KEY", "filename VARCHAR(191) NOT NULL UNIQUE", "cidr TEXT NOT NULL DEFAULT ('')", "keyservers_published TEXT NOT NULL DEFAULT ('[]')", "category VARCHAR(191)", "actor_ip VARCHAR(191)", "target_type VARCHAR(191)", "target_id VARCHAR(191)", "task_id VARCHAR(191)", "token_prefix VARCHAR(191)", "owner_id VARCHAR(191)"} {
		if !strings.Contains(mysqlSchema, fragment) {
			t.Errorf("MySQL schema rewrite %q is missing %q", mysqlSchema, fragment)
		}
	}
	mysqlTimestampSchema := rewriteSQLForDialect("CREATE TABLE server_state (updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP, created_at TIMESTAMP)", "mysql")
	if strings.Contains(strings.ToUpper(mysqlTimestampSchema), " TIMESTAMP") || !strings.Contains(mysqlTimestampSchema, "updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP") || !strings.Contains(mysqlTimestampSchema, "created_at DATETIME") {
		t.Errorf("MySQL datetime schema rewrite = %q", mysqlTimestampSchema)
	}
	if got := rewriteSQLForDialect("CREATE TABLE server_state (key TEXT PRIMARY KEY, value TEXT NOT NULL)", "mysql"); !strings.Contains(got, "`key` VARCHAR(191) PRIMARY KEY") {
		t.Errorf("MySQL reserved key column rewrite = %q", got)
	}
	sqlServerSchema := rewriteSQLForDialect("CREATE TABLE ip_blocks (ip TEXT PRIMARY KEY, filename TEXT NOT NULL UNIQUE, category TEXT, actor_ip TEXT, target_type TEXT, target_id TEXT, task_id TEXT, token_prefix TEXT, owner_id TEXT)", "sqlserver")
	for _, fragment := range []string{"ip NVARCHAR(450) PRIMARY KEY", "filename NVARCHAR(450) NOT NULL UNIQUE", "category NVARCHAR(450)", "actor_ip NVARCHAR(450)", "target_type NVARCHAR(450)", "target_id NVARCHAR(450)", "task_id NVARCHAR(450)", "token_prefix NVARCHAR(450)", "owner_id NVARCHAR(450)"} {
		if !strings.Contains(sqlServerSchema, fragment) {
			t.Errorf("SQL Server schema rewrite %q is missing %q", sqlServerSchema, fragment)
		}
	}
	if got := rewriteSQLForDialect("UPDATE security_reports SET id_window = CAST(strftime('%s', created_at) / 172800 AS INTEGER)", "mysql"); !strings.Contains(got, "CAST(UNIX_TIMESTAMP(created_at) / 172800 AS SIGNED)") {
		t.Errorf("MySQL integer cast rewrite = %q", got)
	}
	if got := rewriteSQLForDialect("PRAGMA table_info('api_tokens')", "pgx"); !strings.Contains(got, "information_schema.columns") || !strings.Contains(got, "srv_api_tokens") {
		t.Fatalf("PostgreSQL table info rewrite = %q", got)
	}
	if got := rewriteSQLForDialect("CREATE TABLE IF NOT EXISTS api_tokens (id INTEGER PRIMARY KEY AUTOINCREMENT, enabled BOOLEAN NOT NULL DEFAULT TRUE)", "sqlserver"); !strings.Contains(got, "OBJECT_ID(N'dbo.srv_api_tokens'") || !strings.Contains(got, "INT IDENTITY(1,1) PRIMARY KEY") || !strings.Contains(got, "BIT NOT NULL DEFAULT 1") {
		t.Fatalf("SQL Server table rewrite = %q", got)
	}
	if got := rewriteSQLForDialect("CREATE INDEX IF NOT EXISTS idx_ip_blocks_expiry ON ip_blocks(expires_at)", "sqlserver"); !strings.Contains(got, "CREATE INDEX srv_idx_ip_blocks_expiry ON dbo.srv_ip_blocks(expires_at)") {
		t.Errorf("SQL Server index rewrite = %q", got)
	}
	query := "INSERT INTO server_state (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP) ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at"
	got := rewriteSQLForDialect(query, "sqlserver")
	for _, fragment := range []string{"MERGE dbo.srv_server_state AS target", "@p1", "WHEN MATCHED THEN UPDATE SET value=source.value", "WHEN NOT MATCHED THEN INSERT"} {
		if !strings.Contains(got, fragment) {
			t.Errorf("SQL Server upsert rewrite %q missing %q", got, fragment)
		}
	}
}

func TestRewriteRemoteSQL(t *testing.T) {
	for _, test := range []struct{ query, want string }{
		{"SELECT * FROM api_tokens JOIN owners ON api_tokens.owner_id = owners.id", "SELECT * FROM srv_api_tokens JOIN srv_owners ON api_tokens.owner_id = owners.id"},
		{"CREATE INDEX IF NOT EXISTS idx_api_tokens_hash ON api_tokens(token_hash)", "CREATE INDEX IF NOT EXISTS srv_idx_api_tokens_hash ON srv_api_tokens(token_hash)"},
		{"PRAGMA table_info('api_tokens')", "PRAGMA table_info('srv_api_tokens')"},
		{"SELECT name FROM pragma_table_info('api_tokens')", "SELECT name FROM pragma_table_info('srv_api_tokens')"},
		{"SELECT 'api_tokens' AS value -- FROM owners\nFROM api_tokens", "SELECT 'api_tokens' AS value -- FROM owners\nFROM srv_api_tokens"},
		{"UPDATE api_tokens SET token_hash = ? WHERE id = ?", "UPDATE srv_api_tokens SET token_hash = ? WHERE id = ?"},
		{"SELECT token_hash FROM api_tokens ON CONFLICT DO NOTHING", "SELECT token_hash FROM srv_api_tokens ON CONFLICT DO NOTHING"},
	} {
		if got := rewriteRemoteSQL(test.query); got != test.want {
			t.Errorf("rewriteRemoteSQL(%q) = %q, want %q", test.query, got, test.want)
		}
	}
}
