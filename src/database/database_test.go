package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/countries/src/testutil"
)

func TestUnixTimestamp2038RoundTrips(t *testing.T) {
	tests := []struct {
		epoch int64
		utc   string
	}{
		{2147483647, "2038-01-19T03:14:07Z"},
		{2147483648, "2038-01-19T03:14:08Z"},
		{2208988800, "2040-01-01T00:00:00Z"},
		{253402207200, "9999-12-30T22:00:00Z"},
	}
	for _, test := range tests {
		t.Run(test.utc, func(t *testing.T) {
			converted := time.Unix(test.epoch, 0).UTC()
			if converted.Format(time.RFC3339) != test.utc || converted.Unix() != test.epoch {
				t.Fatalf("time conversion = %s (%d), want %s (%d)", converted.Format(time.RFC3339), converted.Unix(), test.utc, test.epoch)
			}
			parsed, ok := parseReplicaTimestamp(test.utc)
			if !ok || !parsed.Equal(converted) || parsed.Unix() != test.epoch {
				t.Fatalf("timestamp parse = %s (%d), want %s (%d); parsed=%t", parsed.Format(time.RFC3339), parsed.Unix(), test.utc, test.epoch, ok)
			}
			payload, err := json.Marshal(struct {
				Epoch int64     `json:"epoch"`
				Time  time.Time `json:"time"`
			}{test.epoch, converted})
			if err != nil {
				t.Fatalf("serialize timestamp: %v", err)
			}
			var decoded struct {
				Epoch int64     `json:"epoch"`
				Time  time.Time `json:"time"`
			}
			if err := json.Unmarshal(payload, &decoded); err != nil {
				t.Fatalf("parse serialized timestamp: %v", err)
			}
			if decoded.Epoch != test.epoch || !decoded.Time.Equal(converted) || decoded.Time.Unix() != test.epoch {
				t.Fatalf("JSON round trip = (%d, %s), want (%d, %s)", decoded.Epoch, decoded.Time.Format(time.RFC3339), test.epoch, test.utc)
			}
		})
	}
}

func TestOpenCreatesSecureSchema(t *testing.T) {
	dbPath := filepath.Join(testutil.TempDir(t), "db", "server.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if _, err := db.Exec(`INSERT INTO rate_limits(key, count) VALUES ('ip:legacy', 1)`); err != nil {
		t.Fatalf("insert existing rate-limit row: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	info, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat database: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("database permissions = %04o, want 0600", info.Mode().Perm())
	}

	db, err = Open(dbPath)
	if err != nil {
		t.Fatalf("reopen database: %v", err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	}()

	ctx := context.Background()
	var rateLimitCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM rate_limits`).Scan(&rateLimitCount); err != nil {
		t.Fatalf("count initial rate limits: %v", err)
	}
	if rateLimitCount != 1 {
		t.Fatalf("existing rate limit rows after reopen = %d, want 1", rateLimitCount)
	}

	var configTables int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('config', 'config_meta')`).Scan(&configTables); err != nil {
		t.Fatalf("count legacy config tables: %v", err)
	}
	if configTables != 0 {
		t.Fatalf("fresh schema contains %d legacy config tables, want none", configTables)
	}
	var tokenIDType string
	if err := db.QueryRowContext(ctx, `SELECT type FROM pragma_table_info('api_tokens') WHERE name = 'id'`).Scan(&tokenIDType); err != nil {
		t.Fatalf("inspect token identifier type: %v", err)
	}
	if tokenIDType != "TEXT" {
		t.Fatalf("fresh api_tokens.id type = %q, want TEXT", tokenIDType)
	}
	var publicIDColumnCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('api_tokens') WHERE name = 'public_id'`).Scan(&publicIDColumnCount); err != nil {
		t.Fatalf("inspect public token identifier column: %v", err)
	}
	if publicIDColumnCount != 0 {
		t.Fatalf("fresh schema has public_id column count %d, want 0", publicIDColumnCount)
	}
}

func TestEnsureSchemaLeavesLegacyConfigurationTablesUntouched(t *testing.T) {
	db, err := OpenSQLiteDatabase(filepath.Join(testutil.TempDir(t), "legacy.db"), 4)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = Close(db) }()
	if _, err := db.Exec(`CREATE TABLE config (key TEXT PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE config_meta (id INTEGER PRIMARY KEY, version INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO config(key, value) VALUES ('operator.setting', 'preserved')`); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSchema(context.Background(), db); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	var value string
	if err := db.QueryRow(`SELECT value FROM config WHERE key = 'operator.setting'`).Scan(&value); err != nil {
		t.Fatal(err)
	}
	if value != "preserved" {
		t.Fatalf("legacy config value = %q, want preserved", value)
	}
}

func TestEnsureSchemaAddsIPBlockColumnsBeforeCreatingItsIndex(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(testutil.TempDir(t), "legacy-ip-blocks.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE ip_blocks (ip TEXT PRIMARY KEY, type TEXT NOT NULL, reason TEXT NOT NULL, blocked_at INTEGER NOT NULL, expires_at INTEGER)`); err != nil {
		t.Fatalf("create previous IP block table shape: %v", err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := EnsureSchema(context.Background(), db); err != nil {
			t.Fatalf("EnsureSchema() attempt %d: %v", attempt+1, err)
		}
	}
	for _, column := range []string{"cidr", "expires_at", "offense_count", "auto_blocked"} {
		if exists, err := hasColumn(context.Background(), db, "ip_blocks", column); err != nil || !exists {
			t.Errorf("ip_blocks.%s exists = %t, error = %v; want true", column, exists, err)
		}
	}
	var indexCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_ip_blocks_expiry'`).Scan(&indexCount); err != nil || indexCount != 1 {
		t.Fatalf("IP block expiry index count = %d, error = %v; want 1", indexCount, err)
	}
}

func TestEnsureSchemaAddsAPIAbuseThrottleColumnsIdempotently(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(testutil.TempDir(t), "legacy-rate-limits.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE rate_limits (key TEXT PRIMARY KEY, count INTEGER NOT NULL DEFAULT 1, prev_count INTEGER NOT NULL DEFAULT 0, window_start INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL DEFAULT 0)`); err != nil {
		t.Fatalf("create previous rate-limit table shape: %v", err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := EnsureSchema(context.Background(), db); err != nil {
			t.Fatalf("EnsureSchema() attempt %d: %v", attempt+1, err)
		}
	}
	for _, column := range []string{"blocked_until", "alerted_at"} {
		if exists, err := hasColumn(context.Background(), db, "rate_limits", column); err != nil || !exists {
			t.Errorf("rate_limits.%s exists = %t, error = %v; want true", column, exists, err)
		}
	}
}

func TestEnsureSchemaMigratesLegacySchedulerColumnsIdempotently(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(testutil.TempDir(t), "legacy-scheduler.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, statement := range []string{
		`CREATE TABLE scheduler_tasks (task_id TEXT PRIMARY KEY, task_name TEXT NOT NULL, enabled INTEGER NOT NULL DEFAULT 1, schedule TEXT NOT NULL, last_run INTEGER, next_run INTEGER, last_status TEXT, last_error TEXT, run_count INTEGER NOT NULL DEFAULT 0, fail_count INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE scheduler_history (id TEXT PRIMARY KEY, task_id TEXT NOT NULL, ran_at INTEGER NOT NULL, status TEXT NOT NULL, error TEXT, duration_ms INTEGER)`,
		`INSERT INTO scheduler_tasks(task_id, task_name, schedule) VALUES ('backup_daily', 'Daily backup', '@daily')`,
		`INSERT INTO scheduler_history(id, task_id, ran_at, status) VALUES ('history-a', 'backup_daily', 123, 'success')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("prepare legacy scheduler schema: %v", err)
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := EnsureSchema(context.Background(), db); err != nil {
			t.Fatalf("EnsureSchema() attempt %d: %v", attempt+1, err)
		}
	}
	for table, columns := range map[string][]string{
		"scheduler_tasks":   {"id", "name", "locked_by", "locked_at"},
		"scheduler_history": {"task_id", "started_at", "finished_at"},
	} {
		for _, column := range columns {
			if exists, err := hasColumn(context.Background(), db, table, column); err != nil || !exists {
				t.Errorf("%s.%s exists = %t, error = %v; want true", table, column, exists, err)
			}
		}
	}
	for table, columns := range map[string][]string{
		"scheduler_tasks":   {"task_id", "task_name"},
		"scheduler_history": {"ran_at"},
	} {
		for _, column := range columns {
			if exists, err := hasColumn(context.Background(), db, table, column); err != nil || exists {
				t.Errorf("legacy %s.%s exists = %t, error = %v; want false", table, column, exists, err)
			}
		}
	}
	var taskName string
	if err := db.QueryRow(`SELECT name FROM scheduler_tasks WHERE id = 'backup_daily'`).Scan(&taskName); err != nil || taskName != "Daily backup" {
		t.Fatalf("renamed scheduler task name = %q, error = %v", taskName, err)
	}
	var startedAt int64
	if err := db.QueryRow(`SELECT started_at FROM scheduler_history WHERE id = 'history-a'`).Scan(&startedAt); err != nil || startedAt != 123 {
		t.Fatalf("renamed scheduler history started_at = %d, error = %v", startedAt, err)
	}
	var historyIDType string
	if err := db.QueryRow(`SELECT type FROM pragma_table_info('scheduler_history') WHERE name = 'id'`).Scan(&historyIDType); err != nil || !strings.EqualFold(historyIDType, "TEXT") {
		t.Fatalf("scheduler_history.id type = %q, error = %v; want TEXT", historyIDType, err)
	}
}

func TestOpenSQLiteDatabaseKeepsHandleWhenSchemaMigrationFails(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "broken-schema.db")
	seed, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Exec(`CREATE VIEW scheduler_tasks AS SELECT 1 AS id`); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := OpenSQLiteDatabase(path, 2)
	if err != nil {
		t.Fatalf("OpenSQLiteDatabase() error = %v; schema failure should leave the server available in maintenance mode", err)
	}
	t.Cleanup(func() { _ = Close(db) })
	if !IsSchemaDegraded(db) || !IsDegraded(db) {
		t.Fatal("schema migration failure did not mark the database degraded")
	}
}

func TestEnsureTokenPublicIDMigratesLegacyIntegerKeys(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(testutil.TempDir(t), "legacy-tokens.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, statement := range []string{
		`CREATE TABLE api_tokens (id INTEGER PRIMARY KEY AUTOINCREMENT, owner_id TEXT NOT NULL, kind TEXT NOT NULL, name TEXT, token_hash TEXT NOT NULL UNIQUE, token_prefix TEXT NOT NULL, token_last4 TEXT NOT NULL DEFAULT '', token_enc TEXT NOT NULL, created_at INTEGER NOT NULL DEFAULT 0, rotated_at INTEGER, expires_at INTEGER, last_used_at INTEGER, revoked_at INTEGER, revoked_reason TEXT)`,
		`INSERT INTO api_tokens(id,owner_id,kind,token_hash,token_prefix,token_enc) VALUES(4,'legacy-owner','primary','hash-a','prefix-a','cipher-a'),(9,'legacy-owner','linked','hash-b','prefix-b','cipher-b')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("prepare legacy token schema: %v", err)
		}
	}
	ctx := context.Background()
	if err := ensureTokenPublicID(ctx, db); err != nil {
		t.Fatalf("ensureTokenPublicID(): %v", err)
	}
	if err := ensureTokenScope(ctx, db); err != nil {
		t.Fatalf("ensureTokenScope(): %v", err)
	}
	ids := make(map[int64]string)
	rows, err := db.QueryContext(ctx, `SELECT id, public_id FROM api_tokens ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var internalID int64
		var publicID string
		if err := rows.Scan(&internalID, &publicID); err != nil {
			_ = rows.Close()
			t.Fatal(err)
		}
		if !ValidTokenID(publicID) {
			t.Errorf("legacy row %d public_id = %q, want UUIDv7", internalID, publicID)
		}
		ids[internalID] = publicID
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || ids[4] == "" || ids[9] == "" || ids[4] == ids[9] {
		t.Fatalf("backfilled public IDs = %#v, want unique IDs for internal rows 4 and 9", ids)
	}
	var internalIDType string
	if err := db.QueryRowContext(ctx, `SELECT type FROM pragma_table_info('api_tokens') WHERE name = 'id'`).Scan(&internalIDType); err != nil {
		t.Fatal(err)
	}
	if internalIDType != "INTEGER" {
		t.Fatalf("legacy api_tokens.id type = %q, want unchanged INTEGER", internalIDType)
	}
	var migratedPrimaryScope string
	if err := db.QueryRowContext(ctx, `SELECT scope FROM api_tokens WHERE id = 4`).Scan(&migratedPrimaryScope); err != nil || migratedPrimaryScope != "global" {
		t.Fatalf("legacy primary scope = %q, err=%v; want global", migratedPrimaryScope, err)
	}
	if err := ensureTokenPublicID(ctx, db); err != nil {
		t.Fatalf("repeat ensureTokenPublicID(): %v", err)
	}
	var afterRepeat string
	if err := db.QueryRowContext(ctx, `SELECT public_id FROM api_tokens WHERE id = 4`).Scan(&afterRepeat); err != nil {
		t.Fatal(err)
	}
	if afterRepeat != ids[4] {
		t.Fatalf("repeat migration changed a public ID from %q to %q", ids[4], afterRepeat)
	}
	if err := Write(ctx, db, func(tx *sql.Tx) error {
		return insertTokenRow(ctx, tx, "019b3e57-4f80-7000-8000-000000000001", "legacy-owner", "linked", "new", "read-write", "hash-c", "prefix-c", "last4", "cipher-c", nil)
	}); err != nil {
		t.Fatalf("insert into legacy schema: %v", err)
	}
	var insertedID string
	if err := db.QueryRowContext(ctx, `SELECT public_id FROM api_tokens WHERE token_hash = 'hash-c'`).Scan(&insertedID); err != nil {
		t.Fatal(err)
	}
	if insertedID != "019b3e57-4f80-7000-8000-000000000001" {
		t.Fatalf("new legacy-schema public_id = %q", insertedID)
	}
	var insertedInternalID int64
	if err := db.QueryRowContext(ctx, `SELECT id FROM api_tokens WHERE token_hash = 'hash-c'`).Scan(&insertedInternalID); err != nil {
		t.Fatal(err)
	}
	if insertedInternalID != 10 {
		t.Fatalf("new legacy internal key = %d, want next internal key 10", insertedInternalID)
	}
	if _, err := db.ExecContext(ctx, `UPDATE api_tokens SET public_id = ? WHERE id = 9`, ids[4]); err == nil {
		t.Fatal("legacy public_id unique index accepted a duplicate")
	}
}

func TestTokenPublicIDColumnDoesNotFallBackToLegacyInteger(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(testutil.TempDir(t), "unmigrated-tokens.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE api_tokens (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if column, err := PublicTokenIDColumn(context.Background(), db); err == nil {
		t.Fatalf("unmigrated legacy public token column = %q, want error", column)
	}
}

func TestEnsureTokenOwnerMigratesExistingRowsWithoutRebuildingTable(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(testutil.TempDir(t), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, statement := range []string{
		`CREATE TABLE owners (id TEXT PRIMARY KEY)`,
		`CREATE TABLE api_tokens (id INTEGER PRIMARY KEY, kind TEXT NOT NULL, token_hash TEXT NOT NULL, token_prefix TEXT NOT NULL, revoked_at INTEGER)`,
		`INSERT INTO api_tokens(id,kind,token_hash,token_prefix) VALUES(1,'primary','hash','prefix')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("execute legacy schema: %v", err)
		}
	}
	if err := ensureTokenOwner(context.Background(), db); err != nil {
		t.Fatalf("ensureTokenOwner() error = %v", err)
	}
	var ownerID string
	if err := db.QueryRow(`SELECT owner_id FROM api_tokens WHERE id=1`).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}
	if ownerID != "system" {
		t.Fatalf("migrated owner_id = %q, want system", ownerID)
	}
	var nullable int
	if err := db.QueryRow(`SELECT "notnull" FROM pragma_table_info('api_tokens') WHERE name='owner_id'`).Scan(&nullable); err != nil {
		t.Fatal(err)
	}
	if nullable != 0 {
		t.Fatalf("migrated owner_id notnull = %d, want nullable compatibility column", nullable)
	}
}

func TestOpenCreatesContactAndSecurityReportTables(t *testing.T) {
	db, err := Open(filepath.Join(testutil.TempDir(t), "server.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	for _, table := range []string{"app_secrets", "server_state", "captcha_challenges", "security_reports", "security_thanks", "pgp_keys"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count); err != nil {
			t.Fatalf("lookup %s table: %v", table, err)
		}
		if count != 1 {
			t.Errorf("table %s exists = %t, want true", table, count == 1)
		}
	}
	var windowColumnCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('security_reports') WHERE name = 'id_window' AND type = 'BIGINT' AND "notnull" = 1`).Scan(&windowColumnCount); err != nil {
		t.Fatalf("inspect security report window column: %v", err)
	}
	if windowColumnCount != 1 {
		t.Fatalf("security_reports.id_window non-null schema count = %d, want 1", windowColumnCount)
	}
}

func TestPGPKeyMetadataRoundTrip(t *testing.T) {
	db, err := Open(filepath.Join(testutil.TempDir(t), "server.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Date(2026, time.November, 22, 12, 0, 0, 0, time.UTC)
	rotated := now.Add(time.Hour)
	want := PGPKeyMetadata{
		Fingerprint:         "0123456789ABCDEF0123456789ABCDEF01234567",
		CreatedAt:           now,
		ExpiresAt:           now.Add(2 * 365 * 24 * time.Hour),
		LastRotatedAt:       &rotated,
		KeyserversPublished: map[string]string{"keys.openpgp.org": now.Format(time.RFC3339Nano)},
	}
	if err := SavePGPKeyMetadata(context.Background(), db, want); err != nil {
		t.Fatalf("SavePGPKeyMetadata() error = %v", err)
	}
	got, exists, err := GetPGPKeyMetadata(context.Background(), db)
	if err != nil || !exists {
		t.Fatalf("GetPGPKeyMetadata() = (%+v, %v, %v)", got, exists, err)
	}
	if got.Fingerprint != want.Fingerprint || !got.CreatedAt.Equal(want.CreatedAt) || !got.ExpiresAt.Equal(want.ExpiresAt) || got.LastRotatedAt == nil || !got.LastRotatedAt.Equal(rotated) || got.KeyserversPublished["keys.openpgp.org"] != want.KeyserversPublished["keys.openpgp.org"] {
		t.Fatalf("GetPGPKeyMetadata() = %+v, want %+v", got, want)
	}
	publishedAt := now.Add(2 * time.Hour)
	if err := RecordPGPKeyserverPublication(context.Background(), db, want.Fingerprint, "keyserver.ubuntu.com", publishedAt); err != nil {
		t.Fatalf("RecordPGPKeyserverPublication() error = %v", err)
	}
	got, exists, err = GetPGPKeyMetadata(context.Background(), db)
	if err != nil || !exists || got.KeyserversPublished["keyserver.ubuntu.com"] != publishedAt.Format(time.RFC3339Nano) {
		t.Fatalf("published key metadata = (%+v, %v, %v)", got, exists, err)
	}
	if err := RevokePGPKeyMetadata(context.Background(), db, want.Fingerprint); err != nil {
		t.Fatalf("RevokePGPKeyMetadata() error = %v", err)
	}
	if _, exists, err := GetPGPKeyMetadata(context.Background(), db); err != nil || exists {
		t.Fatalf("revoked key metadata lookup = (%v, %v), want missing", exists, err)
	}
}

func TestOpenMigratesLegacySecurityReportWindowAndErasesIdentifier(t *testing.T) {
	databasePath := filepath.Join(testutil.TempDir(t), "legacy-security.db")
	db, err := Open(databasePath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	createdAt := time.Date(2026, time.November, 20, 12, 0, 0, 0, time.UTC)
	if _, err := db.Exec(`INSERT INTO security_reports(tracking_id,security_id,id_window,severity,component,body_enc,body_alg,token_hash,created_at) VALUES(?,?,0,?,?,?,?,?,?)`, "sec_0123456789abcdef", "0123456789abcdef", "high", "api", []byte("ciphertext"), "aes-256-gcm", "token-hash", createdAt.Format(time.RFC3339)); err != nil {
		t.Fatalf("insert legacy security report: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE security_reports DROP COLUMN id_window`); err != nil {
		t.Fatalf("prepare legacy schema fixture: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy database: %v", err)
	}

	db, err = Open(databasePath)
	if err != nil {
		t.Fatalf("Open() legacy database error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var gotWindow int64
	var storedIdentifier string
	if err := db.QueryRow(`SELECT id_window, security_id FROM security_reports WHERE tracking_id = ?`, "sec_0123456789abcdef").Scan(&gotWindow, &storedIdentifier); err != nil {
		t.Fatalf("read migrated security report: %v", err)
	}
	if gotWindow != createdAt.Unix()/172800 {
		t.Errorf("migrated id_window = %d, want %d", gotWindow, createdAt.Unix()/172800)
	}
	if storedIdentifier != "" {
		t.Errorf("legacy security identifier remains stored: %q", storedIdentifier)
	}
}

func TestOpenKeepsHandleForUnparseableLegacySecurityReportWindow(t *testing.T) {
	databasePath := filepath.Join(testutil.TempDir(t), "legacy-security-invalid.db")
	db, err := Open(databasePath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if _, err := db.Exec(`INSERT INTO security_reports(tracking_id,security_id,id_window,severity,component,body_enc,body_alg,token_hash,created_at) VALUES(?,?,0,?,?,?,?,?,?)`, "sec_fedcba9876543210", "fedcba9876543210", "medium", "legacy", []byte("ciphertext"), "aes-256-gcm", "token-hash-2", "not a timestamp"); err != nil {
		t.Fatalf("insert malformed legacy security report: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE security_reports DROP COLUMN id_window`); err != nil {
		t.Fatalf("prepare legacy schema fixture: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(databasePath)
	if err != nil {
		t.Fatalf("Open() error after migration failure = %v, want a usable handle in maintenance mode", err)
	}
	defer func() { _ = Close(reopened) }()
	if !IsSchemaDegraded(reopened) {
		t.Fatal("Open() did not retain the failed migration as degraded schema state")
	}
}
