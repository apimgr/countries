package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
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

func TestOpenSQLiteDatabaseKeepsHandleWhenSchemaInitializationFails(t *testing.T) {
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
		t.Fatal("schema initialization failure did not mark the database degraded")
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
