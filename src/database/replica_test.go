package database

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMirrorSecretEncryption(t *testing.T) {
	key := bytes.Repeat([]byte{0x51}, 32)
	sealed, err := sealMirrorSecret(key, "private-secret-value")
	if err != nil {
		t.Fatalf("sealMirrorSecret(): %v", err)
	}
	if strings.Contains(sealed, "private-secret-value") {
		t.Fatal("mirror ciphertext contains the plaintext secret")
	}
	opened, err := openMirrorSecret(key, sealed)
	if err != nil || opened != "private-secret-value" {
		t.Fatalf("openMirrorSecret() = (%q, %v)", opened, err)
	}
	if _, err := openMirrorSecret(bytes.Repeat([]byte{0x52}, 32), sealed); err == nil {
		t.Fatal("openMirrorSecret() accepted the wrong key")
	}
}

func TestNormalizeReplicaDriverValue(t *testing.T) {
	for _, test := range []struct {
		name         string
		databaseType string
		input        any
		want         any
	}{
		{name: "text bytes become text", databaseType: "VARCHAR", input: []byte("country"), want: "country"},
		{name: "blob bytes stay binary", databaseType: "BLOB", input: []byte{0, 1, 2}, want: []byte{0, 1, 2}},
		{name: "bytea stays binary", databaseType: "BYTEA", input: []byte{3, 4}, want: []byte{3, 4}},
		{name: "varbinary stays binary", databaseType: "VARBINARY", input: []byte{5, 6}, want: []byte{5, 6}},
		{name: "non bytes stay unchanged", databaseType: "TEXT", input: "already text", want: "already text"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := normalizeReplicaDriverValue(test.input, test.databaseType)
			switch want := test.want.(type) {
			case []byte:
				gotBytes, ok := got.([]byte)
				if !ok || !bytes.Equal(gotBytes, want) {
					t.Fatalf("normalizeReplicaDriverValue() = %#v, want %#v", got, want)
				}
			case string:
				gotString, ok := got.(string)
				if !ok || gotString != want {
					t.Fatalf("normalizeReplicaDriverValue() = %#v, want %#v", got, want)
				}
			}
		})
	}
}

func TestReconcileReplicaTableAppliesOnlyChangedRows(t *testing.T) {
	store, err := OpenSQLiteStore(filepath.Join(t.TempDir(), "replica.db"), 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.writeDB.Exec(`INSERT INTO server_state(key,value,updated_at) VALUES ('changed','old',1),('removed','gone',1)`); err != nil {
		t.Fatal(err)
	}
	var priorRowID int64
	if err := store.readDB.QueryRow(`SELECT rowid FROM server_state WHERE key='changed'`).Scan(&priorRowID); err != nil {
		t.Fatal(err)
	}
	remote := replicaSnapshot{
		columns: []string{"key", "value", "updated_at"},
		records: [][]any{{"changed", "new", int64(2)}, {"added", "present", int64(2)}},
	}
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		return reconcileReplicaTable(context.Background(), tx, "server_state", remote)
	}); err != nil {
		t.Fatal(err)
	}
	var value string
	var rowID int64
	if err := store.readDB.QueryRow(`SELECT value, rowid FROM server_state WHERE key='changed'`).Scan(&value, &rowID); err != nil {
		t.Fatal(err)
	}
	if value != "new" || rowID != priorRowID {
		t.Fatalf("changed row = (%q, %d), want updated value and preserved row identity %d", value, rowID, priorRowID)
	}
	var count int
	if err := store.readDB.QueryRow(`SELECT COUNT(*) FROM server_state WHERE key='removed'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("remote-deleted row count = %d, err = %v; want 0", count, err)
	}
	if err := store.readDB.QueryRow(`SELECT COUNT(*) FROM server_state WHERE key='added'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("remote-inserted row count = %d, err = %v; want 1", count, err)
	}
}

func TestReplicaIncludesSecretsAndAuditButExcludesRateLimits(t *testing.T) {
	for _, included := range []string{"app_secrets", "audit_log"} {
		found := false
		for _, table := range replicaTables {
			found = found || table == included
		}
		if !found {
			t.Fatalf("required mirror table %q is missing", included)
		}
	}
	for _, excluded := range replicaExcludedTables {
		for _, table := range replicaTables {
			if table == excluded {
				t.Fatalf("excluded table %q is present in the local replica scope", excluded)
			}
		}
		if _, exists := replicaPrimaryKeys[excluded]; exists {
			t.Fatalf("excluded table %q has a replica primary-key mapping", excluded)
		}
	}
}

func TestReplicaRequiresFreshSyncForOfflineStartup(t *testing.T) {
	replica := &ReadReplica{maxAge: time.Hour, updated: make(map[string]time.Time), dirty: make(map[string]bool)}
	if replica.HasFreshCache() {
		t.Fatal("unsynchronized cache was considered usable")
	}
	for _, table := range replicaTables {
		replica.updated[table] = time.Now()
	}
	if !replica.HasFreshCache() {
		t.Fatal("fresh synchronized cache was rejected")
	}
	replica.dirty[replicaTables[0]] = true
	if replica.HasFreshCache() {
		t.Fatal("dirty cache was considered usable")
	}
}

func TestReplicaSnapshotWatermarkUsesHighestUpdatedAtValue(t *testing.T) {
	snapshot := replicaSnapshot{columns: []string{"id", "updated_at"}, records: [][]any{{int64(1), int64(9)}, {int64(2), int64(12)}, {int64(3), int64(4)}}}
	if got := replicaSnapshotWatermark(snapshot); got != "12" {
		t.Fatalf("numeric watermark = %q, want 12", got)
	}
	snapshot = replicaSnapshot{columns: []string{"updated_at"}, records: [][]any{{"2026-01-01T00:00:00Z"}, {"2026-01-02T00:00:00Z"}}}
	if got := replicaSnapshotWatermark(snapshot); got != "2026-01-02T00:00:00Z" {
		t.Fatalf("timestamp watermark = %q", got)
	}
	if got := replicaSnapshotWatermark(replicaSnapshot{columns: []string{"name"}}); got != "" {
		t.Fatalf("watermark without updated_at = %q, want empty", got)
	}
}

func TestReplicaWriteTableDetection(t *testing.T) {
	for _, test := range []struct{ query, want string }{
		{"INSERT INTO app_secrets(name,value) VALUES(?,?)", "app_secrets"},
		{"UPDATE srv_server_state SET value=? WHERE key=?", "server_state"},
		{"DELETE FROM dbo.srv_api_tokens WHERE id=?", "api_tokens"},
		{"UPDATE rate_limits SET count=? WHERE key=?", ""},
	} {
		if got := replicaTableForWriteQuery(test.query); got != test.want {
			t.Errorf("replicaTableForWriteQuery(%q) = %q, want %q", test.query, got, test.want)
		}
	}
}

func TestOpenReadReplicaPurgesLegacyPlaintextSecretAndRateLimitRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "replica.db")
	store, err := OpenSQLiteStore(path, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.writeDB.Exec(`INSERT INTO app_secrets(name,value,updated_at) VALUES('cookie_signing_key','old-cache-secret','2026-01-01T00:00:00Z')`); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if _, err := store.writeDB.Exec(`INSERT INTO audit_log(category,action) VALUES('test','old-cache-event')`); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if _, err := store.writeDB.Exec(`INSERT INTO rate_limits(key,count,window_start) VALUES('old-cache-counter',1,1)`); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if _, err := store.writeDB.Exec(`CREATE TABLE replica_state(table_name TEXT PRIMARY KEY, updated_at INTEGER NOT NULL, dirty INTEGER NOT NULL DEFAULT 0)`); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if _, err := store.writeDB.Exec(`INSERT INTO replica_state(table_name,updated_at,dirty) VALUES('owners',?,0)`, time.Now().Unix()); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if _, err := store.writeDB.Exec(`CREATE TABLE config (key TEXT PRIMARY KEY, value TEXT NOT NULL, type TEXT NOT NULL DEFAULT 'string', updated_at INTEGER NOT NULL DEFAULT 0)`); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if _, err := store.writeDB.Exec(`INSERT INTO config(key,value,type,updated_at) VALUES('cached-setting','cached','string',42)`); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if _, err := store.writeDB.Exec(`INSERT INTO replica_state(table_name,updated_at,dirty) VALUES('config',?,0)`, time.Now().Unix()); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	replica, err := OpenReadReplica(path, ReplicaOptions{EncryptionKey: bytes.Repeat([]byte{0x41}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = replica.Close() })
	for _, table := range replicaExcludedTables {
		var count int
		if err := replica.store.readDB.QueryRow(`SELECT COUNT(*) FROM "` + table + `"`).Scan(&count); err != nil {
			t.Fatalf("count rows in %s: %v", table, err)
		}
		if count != 0 {
			t.Errorf("excluded table %s retains %d old replica rows", table, count)
		}
	}
	var secretCount, auditCount int
	if err := replica.store.readDB.QueryRow(`SELECT COUNT(*) FROM app_secrets`).Scan(&secretCount); err != nil || secretCount != 0 {
		t.Fatalf("legacy plaintext secret rows = %d, %v; want 0", secretCount, err)
	}
	if err := replica.store.readDB.QueryRow(`SELECT COUNT(*) FROM audit_log`).Scan(&auditCount); err != nil || auditCount != 1 {
		t.Fatalf("audit rows = %d, %v; want 1 mirrored row", auditCount, err)
	}
	var syncedAt string
	if err := replica.store.readDB.QueryRow(`SELECT synced_at FROM cache_meta WHERE table_name='owners'`).Scan(&syncedAt); err != nil || syncedAt == "" {
		t.Fatalf("migrated cache metadata synced_at = %q, %v", syncedAt, err)
	}
	var configMetadataCount int
	if err := replica.store.readDB.QueryRow(`SELECT COUNT(*) FROM cache_meta WHERE table_name='config'`).Scan(&configMetadataCount); err != nil || configMetadataCount != 0 {
		t.Fatalf("legacy config mirror metadata = %d, %v; want 0", configMetadataCount, err)
	}
	var legacyTableCount int
	if err := replica.store.readDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='replica_state'`).Scan(&legacyTableCount); err != nil || legacyTableCount != 0 {
		t.Fatalf("legacy replica_state table count = %d, %v", legacyTableCount, err)
	}
}

func TestOfflineMirrorWriteIsJournaledAndReplayed(t *testing.T) {
	replica, remote := newJournalTestDatabases(t)
	const baseTime = "2026-01-01T00:00:00Z"
	if _, err := replica.store.writeDB.Exec(`INSERT INTO server_state(key,value,updated_at) VALUES('mode','base',?)`, baseTime); err != nil {
		t.Fatal(err)
	}
	if _, err := remote.Exec(`INSERT INTO srv_server_state(key,value,updated_at) VALUES('mode','base',?)`, baseTime); err != nil {
		t.Fatal(err)
	}
	replica.setDegraded(true)
	if _, err := replica.ApplyOfflineWrite(context.Background(), `UPDATE server_state SET value=?,updated_at=? WHERE key=?`, []any{"local", "2026-01-01T00:01:00Z", "mode"}); err != nil {
		t.Fatalf("ApplyOfflineWrite(): %v", err)
	}
	var journalCount int
	if err := replica.store.readDB.QueryRow(`SELECT COUNT(*) FROM mirror_journal`).Scan(&journalCount); err != nil || journalCount != 1 {
		t.Fatalf("journal rows = %d, %v; want 1", journalCount, err)
	}
	var journalBaseUpdatedAt sql.NullString
	if err := replica.store.readDB.QueryRow(`SELECT base_updated_at FROM mirror_journal`).Scan(&journalBaseUpdatedAt); err != nil {
		t.Fatalf("read journal base updated_at: %v", err)
	}
	var remoteUpdatedAt string
	if err := remote.QueryRow(`SELECT updated_at FROM srv_server_state WHERE key='mode'`).Scan(&remoteUpdatedAt); err != nil {
		t.Fatalf("read remote base updated_at: %v", err)
	}
	if !journalBaseUpdatedAt.Valid || replicaValueString(journalBaseUpdatedAt.String) != replicaValueString(remoteUpdatedAt) {
		t.Fatalf("journal base updated_at = (%q, %t), remote base updated_at = %q", journalBaseUpdatedAt.String, journalBaseUpdatedAt.Valid, remoteUpdatedAt)
	}
	replayed, conflicts, err := replica.replayJournal(context.Background())
	if err != nil || replayed != 1 || conflicts != 0 {
		t.Fatalf("replayJournal() replayed = %d, conflicts = %d, error = %v; want one replay and no conflict", replayed, conflicts, err)
	}
	var value string
	if err := remote.QueryRow(`SELECT value FROM srv_server_state WHERE key='mode'`).Scan(&value); err != nil || value != "local" {
		t.Fatalf("remote value = %q, %v; want local", value, err)
	}
	if err := replica.store.readDB.QueryRow(`SELECT COUNT(*) FROM mirror_journal`).Scan(&journalCount); err != nil || journalCount != 0 {
		t.Fatalf("journal rows after replay = %d, %v; want 0", journalCount, err)
	}
}

func TestMirrorReplayKeepsRemoteConflictAndSkipsAlreadyAppliedWrite(t *testing.T) {
	t.Run("remote conflict", func(t *testing.T) {
		replica, remote := newJournalTestDatabases(t)
		if _, err := replica.store.writeDB.Exec(`INSERT INTO server_state(key,value,updated_at) VALUES('mode','base','2026-01-01T00:00:00Z')`); err != nil {
			t.Fatal(err)
		}
		if _, err := remote.Exec(`INSERT INTO srv_server_state(key,value,updated_at) VALUES('mode','base','2026-01-01T00:00:00Z')`); err != nil {
			t.Fatal(err)
		}
		replica.setDegraded(true)
		if _, err := replica.ApplyOfflineWrite(context.Background(), `UPDATE server_state SET value=?,updated_at=? WHERE key=?`, []any{"local", "2026-01-01T00:01:00Z", "mode"}); err != nil {
			t.Fatal(err)
		}
		if _, err := remote.Exec(`UPDATE srv_server_state SET value='remote',updated_at='2026-01-01T00:02:00Z' WHERE key='mode'`); err != nil {
			t.Fatal(err)
		}
		replayed, conflicts, err := replica.replayJournal(context.Background())
		if err != nil || replayed != 0 || conflicts != 1 {
			t.Fatalf("replayJournal() replayed = %d, conflicts = %d, error = %v; want one conflict", replayed, conflicts, err)
		}
		var value, action, details string
		if err := remote.QueryRow(`SELECT value FROM srv_server_state WHERE key='mode'`).Scan(&value); err != nil || value != "remote" {
			t.Fatalf("remote conflict value = %q, %v; want remote", value, err)
		}
		if err := remote.QueryRow(`SELECT action,details FROM srv_audit_log WHERE action='db.sync_conflict'`).Scan(&action, &details); err != nil || action != "db.sync_conflict" || !strings.Contains(details, `"table":"server_state"`) {
			t.Fatalf("conflict audit = (%q, %q), %v", action, details, err)
		}
	})

	t.Run("already applied", func(t *testing.T) {
		replica, remote := newJournalTestDatabases(t)
		if _, err := replica.store.writeDB.Exec(`INSERT INTO server_state(key,value,updated_at) VALUES('mode','base','2026-01-01T00:00:00Z')`); err != nil {
			t.Fatal(err)
		}
		if _, err := remote.Exec(`INSERT INTO srv_server_state(key,value,updated_at) VALUES('mode','base','2026-01-01T00:00:00Z')`); err != nil {
			t.Fatal(err)
		}
		replica.setDegraded(true)
		if _, err := replica.ApplyOfflineWrite(context.Background(), `UPDATE server_state SET value=?,updated_at=? WHERE key=?`, []any{"local", "2026-01-01T00:01:00Z", "mode"}); err != nil {
			t.Fatal(err)
		}
		if _, err := remote.Exec(`UPDATE srv_server_state SET value='local',updated_at='2026-01-01T00:01:00Z' WHERE key='mode'`); err != nil {
			t.Fatal(err)
		}
		replayed, conflicts, err := replica.replayJournal(context.Background())
		if err != nil || replayed != 0 || conflicts != 0 {
			t.Fatalf("replayJournal() replayed = %d, conflicts = %d, error = %v; want no conflict", replayed, conflicts, err)
		}
		var auditCount int
		if err := remote.QueryRow(`SELECT COUNT(*) FROM srv_audit_log WHERE action='db.sync_conflict'`).Scan(&auditCount); err != nil || auditCount != 0 {
			t.Fatalf("conflict audit rows = %d, %v; want 0", auditCount, err)
		}
	})
}

func TestOfflineMirrorWriteJournalIsAtomicAndEncryptsSecrets(t *testing.T) {
	t.Run("rollback leaves mirror and journal unchanged", func(t *testing.T) {
		replica, _ := newJournalTestDatabases(t)
		if _, err := replica.store.writeDB.Exec(`INSERT INTO server_state(key,value,updated_at) VALUES('mode','base','2026-01-01T00:00:00Z')`); err != nil {
			t.Fatal(err)
		}
		err := replica.Write(context.Background(), func(tx *sql.Tx) error {
			if _, err := tx.Exec(`UPDATE server_state SET value='local' WHERE key='mode'`); err != nil {
				return err
			}
			return errors.New("force rollback")
		})
		if err == nil {
			t.Fatal("replica.Write() unexpectedly committed")
		}
		var value string
		if err := replica.store.readDB.QueryRow(`SELECT value FROM server_state WHERE key='mode'`).Scan(&value); err != nil || value != "base" {
			t.Fatalf("mirror value = %q, %v; want base", value, err)
		}
		var journalCount int
		if err := replica.store.readDB.QueryRow(`SELECT COUNT(*) FROM mirror_journal`).Scan(&journalCount); err != nil || journalCount != 0 {
			t.Fatalf("journal rows after rollback = %d, %v; want 0", journalCount, err)
		}
	})

	t.Run("secret values are encrypted in the mirror and journal", func(t *testing.T) {
		replica, _ := newJournalTestDatabases(t)
		const secret = "private-mirror-secret"
		if err := replica.Write(context.Background(), func(tx *sql.Tx) error {
			_, err := tx.Exec(`INSERT INTO app_secrets(name,value,updated_at) VALUES('installation_secret',?,'2026-01-01T00:00:00Z')`, secret)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		var stored, journal string
		if err := replica.store.readDB.QueryRow(`SELECT value FROM app_secrets WHERE name='installation_secret'`).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(stored, "mirror:v1:") || strings.Contains(stored, secret) {
			t.Fatal("app_secrets mirror value is not encrypted")
		}
		if err := replica.store.readDB.QueryRow(`SELECT row_data FROM mirror_journal WHERE table_name='app_secrets'`).Scan(&journal); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(journal, secret) || !strings.Contains(journal, "mirror:v1:") {
			t.Fatal("app_secrets journal row is not encrypted")
		}
	})
}

func TestRawTransactionFallsBackToJournaledMirrorAfterConnectionLoss(t *testing.T) {
	replica, _ := newJournalTestDatabases(t)
	remoteTx := &journalDriverTx{}
	state := &instrumentedTransactionState{}
	if err := state.Begin(context.Background(), replica, func() (driver.Tx, error) { return remoteTx, nil }); err != nil {
		t.Fatalf("Begin(): %v", err)
	}
	if _, err := state.Exec(context.Background(), `INSERT INTO server_state(key,value,updated_at) VALUES(?,?,?)`, []any{"mode", "first", "2026-01-01T00:00:00Z"}, func() (driver.Result, error) {
		return sqliteGatewayResult(1), nil
	}); err != nil {
		t.Fatalf("first remote transaction write: %v", err)
	}
	if _, err := state.Exec(context.Background(), `UPDATE server_state SET value=?,updated_at=? WHERE key=?`, []any{"final", "2026-01-01T00:01:00Z", "mode"}, func() (driver.Result, error) {
		return nil, errors.New("connection refused")
	}); err != nil {
		t.Fatalf("write after remote connection loss: %v", err)
	}
	if !replica.IsDegraded() || !remoteTx.rolledBack {
		t.Fatal("remote failure did not switch the transaction to the local mirror")
	}
	if err := state.Commit(); err != nil {
		t.Fatalf("Commit(): %v", err)
	}
	var value string
	if err := replica.store.readDB.QueryRow(`SELECT value FROM server_state WHERE key='mode'`).Scan(&value); err != nil || value != "final" {
		t.Fatalf("mirror value = %q, %v; want final", value, err)
	}
	var journalCount int
	if err := replica.store.readDB.QueryRow(`SELECT COUNT(*) FROM mirror_journal`).Scan(&journalCount); err != nil || journalCount != 1 {
		t.Fatalf("journal rows = %d, %v; want one atomic row mutation", journalCount, err)
	}
}

func TestReadReplicaClosesOwnedRemoteAndKeepsBorrowedRemoteOpen(t *testing.T) {
	openTestReplica := func(t *testing.T) *ReadReplica {
		t.Helper()
		replica, err := OpenReadReplica(filepath.Join(t.TempDir(), "mirror.db"), ReplicaOptions{EncryptionKey: bytes.Repeat([]byte{0x41}, 32)})
		if err != nil {
			t.Fatal(err)
		}
		return replica
	}
	openRemote := func(t *testing.T) *sql.DB {
		t.Helper()
		remote, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "remote.db"))
		if err != nil {
			t.Fatal(err)
		}
		if err := remote.Ping(); err != nil {
			_ = remote.Close()
			t.Fatal(err)
		}
		databaseDialects.Store(remote, "libsql")
		return remote
	}

	t.Run("owned remote is closed and unregistered", func(t *testing.T) {
		replica := openTestReplica(t)
		remote := openRemote(t)
		replica.SetOwnedRemote(remote)
		if err := replica.Close(); err != nil {
			t.Fatalf("close replica: %v", err)
		}
		if _, ok := databaseDialects.Load(remote); ok {
			t.Fatal("owned remote dialect metadata remains after replica close")
		}
		if err := remote.Ping(); err == nil {
			t.Fatal("owned remote remains open after replica close")
		}
	})

	t.Run("borrowed remote remains caller-owned", func(t *testing.T) {
		replica := openTestReplica(t)
		remote := openRemote(t)
		t.Cleanup(func() {
			databaseDialects.Delete(remote)
			_ = remote.Close()
		})
		replica.SetRemote(remote)
		if err := replica.Close(); err != nil {
			t.Fatalf("close replica: %v", err)
		}
		if _, ok := databaseDialects.Load(remote); !ok {
			t.Fatal("borrowed remote dialect metadata was removed by replica close")
		}
		if err := remote.Ping(); err != nil {
			t.Fatalf("borrowed remote was closed by replica: %v", err)
		}
	})
}

type journalDriverTx struct {
	rolledBack bool
}

func (tx *journalDriverTx) Commit() error { return nil }

func (tx *journalDriverTx) Rollback() error {
	tx.rolledBack = true
	return nil
}

func newJournalTestDatabases(t *testing.T) (*ReadReplica, *sql.DB) {
	t.Helper()
	replica, err := OpenReadReplica(filepath.Join(t.TempDir(), "mirror.db"), ReplicaOptions{EncryptionKey: bytes.Repeat([]byte{0x31}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = replica.Close() })
	remote, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "remote.db"))
	if err != nil {
		t.Fatal(err)
	}
	remote.SetMaxOpenConns(1)
	if _, err := remote.Exec(`CREATE TABLE srv_server_state (key TEXT PRIMARY KEY,value TEXT NOT NULL,updated_at TEXT NOT NULL)`); err != nil {
		_ = remote.Close()
		t.Fatal(err)
	}
	if _, err := remote.Exec(`CREATE TABLE srv_audit_log (id INTEGER PRIMARY KEY AUTOINCREMENT,timestamp INTEGER NOT NULL DEFAULT 0,level TEXT NOT NULL DEFAULT '',category TEXT NOT NULL,action TEXT NOT NULL,actor_ip TEXT,target_type TEXT,target_id TEXT,details TEXT,success INTEGER NOT NULL DEFAULT 1)`); err != nil {
		_ = remote.Close()
		t.Fatal(err)
	}
	databaseDialects.Store(remote, "libsql")
	t.Cleanup(func() {
		databaseDialects.Delete(remote)
		_ = remote.Close()
	})
	replica.SetRemote(remote)
	return replica, remote
}
