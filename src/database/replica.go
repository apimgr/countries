package database

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ReplicaOptions struct {
	Enabled       bool
	Path          string
	SyncInterval  string
	OfflineMode   bool
	MaxAge        string
	EncryptionKey []byte
	OnDegraded    func(error)
	OnRecovered   func(ReplicaRecovery)
}

type ReplicaRecovery struct {
	Since     time.Time
	Duration  time.Duration
	Replayed  int64
	Conflicts int64
}

type ReadReplica struct {
	store         *SQLiteStore
	remote        *sql.DB
	ownsRemote    bool
	interval      time.Duration
	maxAge        time.Duration
	offline       bool
	secretKey     []byte
	mu            sync.RWMutex
	writeMu       sync.Mutex
	degraded      bool
	degradedSince time.Time
	syncing       bool
	dirty         map[string]bool
	updated       map[string]time.Time
	watermark     map[string]string
	stop          chan struct{}
	done          chan struct{}
	started       bool
	ready         bool
	openedOffline bool
	warnOnce      sync.Once
	onDegraded    func(error)
	onRecovered   func(ReplicaRecovery)
}

var ErrDatabaseSyncing = errors.New("database is synchronizing; retry after five seconds")

type replicaJournalEntry struct {
	seq           int64
	table         string
	rowKey        string
	op            string
	rowData       sql.NullString
	baseUpdatedAt sql.NullString
	baseRow       sql.NullString
	writtenAt     string
}

type ReplicaWriteTransaction struct {
	replica *ReadReplica
	tx      *sql.Tx
	ctx     context.Context
	cancel  context.CancelFunc
	before  map[string]replicaSnapshot
	closed  bool
}

type replicaSnapshot struct {
	columns []string
	records [][]any
}

var replicaRegistry sync.Map

var replicaTables = []string{
	"owners", "api_tokens", "backups", "captcha_challenges",
	"health_request_hours", "health_request_stats", "ip_blocks", "token_view_nonces", "audit_log", "app_secrets", "pgp_keys", "scheduler_history", "scheduler_tasks",
	"security_reports", "security_thanks", "server_state", "update_check_state",
}

var replicaExcludedTables = []string{"rate_limits"}

var replicaPrimaryKeys = map[string][]string{
	"owners": {"id"}, "api_tokens": {"id"},
	"backups": {"id"}, "captcha_challenges": {"id"},
	"health_request_hours": {"hour"}, "health_request_stats": {"id"}, "pgp_keys": {"fingerprint"},
	"ip_blocks": {"ip"}, "token_view_nonces": {"nonce"}, "audit_log": {"id"},
	"app_secrets":       {"name"},
	"scheduler_history": {"id"}, "scheduler_tasks": {"id"},
	"security_reports": {"tracking_id"}, "security_thanks": {"tracking_id"}, "server_state": {"key"}, "update_check_state": {"id"},
}

func OpenReadReplica(path string, options ReplicaOptions) (*ReadReplica, error) {
	interval, err := time.ParseDuration(options.SyncInterval)
	if err != nil || interval <= 0 {
		interval = 30 * time.Second
	}
	maxAge, err := time.ParseDuration(options.MaxAge)
	if err != nil || maxAge <= 0 {
		maxAge = time.Hour
	}
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("replica cache path is required")
	}
	if len(options.EncryptionKey) != 32 {
		return nil, errors.New("remote database mirror requires a 32-byte encryption key")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create replica directory: %w", err)
	}
	if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("secure replica directory: %w", err)
	}
	store, err := OpenSQLiteStore(path, 4)
	if err != nil {
		return nil, err
	}
	var schemaErr error
	if err := EnsureSchema(context.Background(), store.writeDB); err != nil {
		schemaErr = fmt.Errorf("initialize SQLite database mirror schema: %w", err)
		log.Printf("ERROR: database mirror schema migration failed; starting in maintenance mode: %v", schemaErr)
	}
	replica := &ReadReplica{store: store, interval: interval, maxAge: maxAge, offline: options.OfflineMode, secretKey: append([]byte(nil), options.EncryptionKey...), dirty: make(map[string]bool), updated: make(map[string]time.Time), watermark: make(map[string]string), stop: make(chan struct{}), done: make(chan struct{}), onDegraded: options.OnDegraded, onRecovered: options.OnRecovered}
	if schemaErr != nil {
		replica.setDegradedWithError(schemaErr)
	}
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec("CREATE TABLE IF NOT EXISTS cache_meta (table_name TEXT PRIMARY KEY, synced_at TEXT NOT NULL DEFAULT '', watermark TEXT NOT NULL DEFAULT '', dirty INTEGER NOT NULL DEFAULT 0)")
		if err != nil {
			return err
		}
		if _, err := tx.Exec("CREATE TABLE IF NOT EXISTS mirror_journal (seq INTEGER PRIMARY KEY AUTOINCREMENT, table_name TEXT NOT NULL, row_key TEXT NOT NULL, op TEXT NOT NULL CHECK(op IN ('insert','update','delete')), row_data TEXT, base_updated_at TEXT, base_row TEXT, written_at TEXT NOT NULL)"); err != nil {
			return err
		}
		var legacyState int
		if err := tx.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='replica_state'").Scan(&legacyState); err != nil {
			return err
		}
		if legacyState != 0 {
			if _, err := tx.Exec("INSERT OR IGNORE INTO cache_meta(table_name,synced_at,watermark,dirty) SELECT table_name,strftime('%Y-%m-%dT%H:%M:%fZ',updated_at,'unixepoch'),'',dirty FROM replica_state"); err != nil {
				return err
			}
			for _, table := range replicaTables {
				var exists int
				if err := tx.QueryRow("SELECT COUNT(*) FROM cache_meta WHERE table_name = ?", table).Scan(&exists); err != nil {
					return err
				}
				if exists == 0 {
					continue
				}
				watermark, err := replicaTableWatermark(tx, table)
				if err != nil {
					return err
				}
				if _, err := tx.Exec("UPDATE cache_meta SET watermark = ? WHERE table_name = ?", watermark, table); err != nil {
					return err
				}
			}
			if _, err := tx.Exec("DROP TABLE replica_state"); err != nil {
				return err
			}
		}
		for _, table := range replicaExcludedTables {
			if _, err := tx.Exec("DELETE FROM cache_meta WHERE table_name = ?", table); err != nil {
				return err
			}
			if _, err := tx.Exec("DELETE FROM \"" + table + "\""); err != nil {
				return err
			}
		}
		allowedTables := make(map[string]struct{}, len(replicaTables)+len(replicaExcludedTables))
		for _, table := range replicaTables {
			allowedTables[table] = struct{}{}
		}
		for _, table := range replicaExcludedTables {
			allowedTables[table] = struct{}{}
		}
		metadataRows, err := tx.Query("SELECT table_name FROM cache_meta")
		if err != nil {
			return err
		}
		var staleTables []string
		for metadataRows.Next() {
			var table string
			if err := metadataRows.Scan(&table); err != nil {
				_ = metadataRows.Close()
				return err
			}
			if _, ok := allowedTables[table]; !ok {
				staleTables = append(staleTables, table)
			}
		}
		if err := metadataRows.Err(); err != nil {
			_ = metadataRows.Close()
			return err
		}
		if err := metadataRows.Close(); err != nil {
			return err
		}
		for _, table := range staleTables {
			if _, err := tx.Exec("DELETE FROM cache_meta WHERE table_name = ?", table); err != nil {
				return err
			}
		}
		result, err := tx.Exec("DELETE FROM app_secrets WHERE value NOT LIKE 'mirror:v1:%'")
		if err != nil {
			return err
		}
		removedSecrets, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if removedSecrets > 0 {
			if _, err := tx.Exec("DELETE FROM cache_meta WHERE table_name = 'app_secrets'"); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("initialize replica metadata: %w", err)
	}
	rows, err := store.readDB.Query("SELECT table_name, synced_at, watermark, dirty FROM cache_meta")
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	for rows.Next() {
		var table string
		var syncedAt string
		var watermark string
		var dirty bool
		if err := rows.Scan(&table, &syncedAt, &watermark, &dirty); err != nil {
			_ = rows.Close()
			_ = store.Close()
			return nil, err
		}
		if updated, parseErr := time.Parse(time.RFC3339Nano, syncedAt); parseErr == nil {
			replica.updated[table] = updated
		}
		replica.watermark[table] = watermark
		if dirty {
			replica.dirty[table] = true
		}
	}
	err = rows.Err()
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	return replica, nil
}

func (replica *ReadReplica) SetRemote(remote *sql.DB) {
	replica.mu.Lock()
	replica.remote = remote
	replica.ownsRemote = false
	replica.mu.Unlock()
}

func (replica *ReadReplica) SetOwnedRemote(remote *sql.DB) {
	replica.mu.Lock()
	replica.remote = remote
	replica.ownsRemote = true
	replica.mu.Unlock()
}
func (replica *ReadReplica) SetReady() { replica.mu.Lock(); replica.ready = true; replica.mu.Unlock() }

func (replica *ReadReplica) HasFreshCache() bool {
	replica.mu.RLock()
	defer replica.mu.RUnlock()
	for _, table := range replicaTables {
		updated := replica.updated[table]
		if replica.dirty[table] || updated.IsZero() || time.Since(updated) > replica.maxAge {
			return false
		}
	}
	return true
}

func (replica *ReadReplica) Start() {
	replica.mu.Lock()
	if replica.started {
		replica.mu.Unlock()
		return
	}
	replica.started = true
	replica.mu.Unlock()
	go func() {
		defer close(replica.done)
		ticker := time.NewTicker(replica.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), replica.interval)
				if err := replica.syncOrRecover(ctx); err != nil {
					replica.warn(err)
				}
				cancel()
			case <-replica.stop:
				return
			}
		}
	}()
}

func (replica *ReadReplica) Close() error {
	if replica == nil {
		return nil
	}
	select {
	case <-replica.stop:
	default:
		close(replica.stop)
	}
	replica.mu.RLock()
	started := replica.started
	remote := replica.remote
	ownsRemote := replica.ownsRemote
	replica.mu.RUnlock()
	if started {
		<-replica.done
	}
	schemaMigrationFailures.Delete(replica.store.writeDB)
	var result error
	if ownsRemote && remote != nil {
		databaseDialects.Delete(remote)
		result = errors.Join(result, remote.Close())
	}
	return errors.Join(result, replica.store.Close())
}

func (replica *ReadReplica) warn(err error) {
	replica.warnOnce.Do(func() { slog.Warn("remote database read cache is stale", "error", err) })
}

func (replica *ReadReplica) MarkAllDirty() error {
	err := replica.store.Write(context.Background(), func(tx *sql.Tx) error {
		for _, table := range replicaTables {
			if _, err := tx.Exec("INSERT INTO cache_meta(table_name,synced_at,dirty) VALUES(?,'',1) ON CONFLICT(table_name) DO UPDATE SET dirty=1", table); err != nil {
				return err
			}
		}
		return nil
	})
	replica.mu.Lock()
	for _, table := range replicaTables {
		replica.dirty[table] = true
	}
	replica.mu.Unlock()
	return err
}

func (replica *ReadReplica) MarkTableDirty(ctx context.Context, table string) error {
	if _, ok := replicaPrimaryKeys[table]; !ok {
		return nil
	}
	if err := replica.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO cache_meta(table_name,synced_at,dirty) VALUES(?,'',1) ON CONFLICT(table_name) DO UPDATE SET dirty=1", table)
		return err
	}); err != nil {
		return err
	}
	replica.mu.Lock()
	replica.dirty[table] = true
	replica.mu.Unlock()
	return nil
}

// Write applies a transaction to the local mirror and journals every changed
// row in that same transaction. It is used only while the remote is degraded.
func (replica *ReadReplica) Write(ctx context.Context, callback func(*sql.Tx) error) error {
	if replica == nil || callback == nil {
		return errors.New("replica write is unavailable")
	}
	transaction, err := replica.BeginWrite(ctx)
	if err != nil {
		return err
	}
	if err := callback(transaction.tx); err != nil {
		_ = transaction.Rollback()
		return err
	}
	return transaction.Commit()
}

func (replica *ReadReplica) BeginWrite(ctx context.Context) (*ReplicaWriteTransaction, error) {
	if replica == nil {
		return nil, errors.New("replica write is unavailable")
	}
	replica.writeMu.Lock()
	replica.mu.RLock()
	syncing := replica.syncing
	replica.mu.RUnlock()
	if syncing {
		replica.writeMu.Unlock()
		return nil, ErrDatabaseSyncing
	}
	txCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	tx, err := replica.store.writeDB.BeginTx(txCtx, nil)
	if err != nil {
		cancel()
		replica.writeMu.Unlock()
		return nil, err
	}
	before, err := replica.captureMirror(txCtx, tx)
	if err != nil {
		_ = tx.Rollback()
		cancel()
		replica.writeMu.Unlock()
		return nil, err
	}
	return &ReplicaWriteTransaction{replica: replica, tx: tx, ctx: txCtx, cancel: cancel, before: before}, nil
}

func (transaction *ReplicaWriteTransaction) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if transaction == nil || transaction.closed {
		return nil, errors.New("replica transaction is closed")
	}
	return transaction.tx.ExecContext(ctx, query, args...)
}

func (transaction *ReplicaWriteTransaction) QueryContext(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	if transaction == nil || transaction.closed {
		return nil, errors.New("replica transaction is closed")
	}
	rows, err := transaction.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	materialized, err := materializeGatewayRows(rows)
	if err == nil && replicaTableForQuery(query) == "app_secrets" {
		err = transaction.replica.decryptSecretRows(&materialized)
	}
	if err != nil {
		return nil, err
	}
	return &materialized, nil
}

func (transaction *ReplicaWriteTransaction) Commit() error {
	if transaction == nil || transaction.closed {
		return errors.New("replica transaction is closed")
	}
	replica := transaction.replica
	before := transaction.before
	var err error
	var changedTables []string
	if err == nil {
		after, captureErr := replica.captureMirror(transaction.ctx, transaction.tx)
		err = captureErr
		if err == nil {
			err = replica.encryptChangedSecrets(transaction.ctx, transaction.tx, before, after)
		}
		if err == nil {
			after, err = replica.captureMirror(transaction.ctx, transaction.tx)
		}
		if err == nil {
			changedTables, err = replica.appendMirrorChanges(transaction.ctx, transaction.tx, before, after)
		}
		if err == nil {
			for _, table := range changedTables {
				if _, err = transaction.tx.ExecContext(transaction.ctx, "UPDATE cache_meta SET dirty=0 WHERE table_name=?", table); err != nil {
					break
				}
			}
		}
	}
	if err != nil {
		_ = transaction.tx.Rollback()
		transaction.finish()
		return err
	}
	err = transaction.tx.Commit()
	transaction.finish()
	if err == nil {
		replica.mu.Lock()
		for _, table := range changedTables {
			delete(replica.dirty, table)
		}
		replica.mu.Unlock()
	}
	return err
}

func (transaction *ReplicaWriteTransaction) Rollback() error {
	if transaction == nil || transaction.closed {
		return errors.New("replica transaction is closed")
	}
	err := transaction.tx.Rollback()
	transaction.finish()
	return err
}

func (transaction *ReplicaWriteTransaction) finish() {
	if transaction.closed {
		return
	}
	transaction.closed = true
	transaction.cancel()
	transaction.replica.writeMu.Unlock()
}

func (replica *ReadReplica) ApplyOfflineWrite(ctx context.Context, query string, args []any) (driver.Result, error) {
	table := replicaTableForWriteQuery(query)
	if table == "" {
		return nil, errors.New("offline database write does not target a mirrored table")
	}
	var result sql.Result
	err := replica.Write(ctx, func(tx *sql.Tx) error {
		var err error
		result, err = tx.ExecContext(ctx, query, args...)
		return err
	})
	if err != nil {
		return nil, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	lastID, _ := result.LastInsertId()
	return replicaWriteResult{rows: rows, lastID: lastID}, nil
}

func (replica *ReadReplica) ApplyOfflineReturningWrite(ctx context.Context, query string, args []any) (driver.Rows, error) {
	if replicaTableForWriteQuery(query) == "" {
		return nil, errors.New("offline database write does not target a mirrored table")
	}
	var materialized sqliteGatewayRows
	err := replica.Write(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		materialized, err = materializeGatewayRows(rows)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &materialized, nil
}

type replicaWriteResult struct {
	rows   int64
	lastID int64
}

func (result replicaWriteResult) LastInsertId() (int64, error) { return result.lastID, nil }
func (result replicaWriteResult) RowsAffected() (int64, error) { return result.rows, nil }

func (replica *ReadReplica) captureMirror(ctx context.Context, tx *sql.Tx) (map[string]replicaSnapshot, error) {
	snapshots := make(map[string]replicaSnapshot, len(replicaTables))
	for _, table := range replicaTables {
		rows, err := tx.QueryContext(ctx, "SELECT * FROM "+quoteReplicaIdentifier(table))
		if err != nil {
			return nil, fmt.Errorf("read local mirror table %s: %w", table, err)
		}
		columns, err := rows.Columns()
		if err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		snapshot := replicaSnapshot{columns: columns}
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for index := range values {
				pointers[index] = &values[index]
			}
			if err := rows.Scan(pointers...); err != nil {
				return nil, errors.Join(err, rows.Close())
			}
			for index, value := range values {
				if data, ok := value.([]byte); ok {
					values[index] = append([]byte(nil), data...)
				}
			}
			snapshot.records = append(snapshot.records, values)
		}
		if err := rows.Err(); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		snapshots[table] = snapshot
	}
	return snapshots, nil
}

func (replica *ReadReplica) encryptChangedSecrets(ctx context.Context, tx *sql.Tx, before, after map[string]replicaSnapshot) error {
	old := replicaRowsByKey("app_secrets", before["app_secrets"])
	current := after["app_secrets"]
	keyIndexes, err := replicaKeyIndexes("app_secrets", current.columns)
	if err != nil {
		return err
	}
	for _, values := range current.records {
		key := replicaRowKey(values, keyIndexes)
		previous, exists := old[key]
		if exists && replicaRowsEqual(previous, values) {
			continue
		}
		sealed := append([]any(nil), values...)
		if err := replica.encryptSecretRow(current.columns, sealed); err != nil {
			return err
		}
		if err := updateMirrorRecord(ctx, tx, "app_secrets", current.columns, sealed); err != nil {
			return err
		}
		for index := range values {
			values[index] = sealed[index]
		}
	}
	return nil
}

func (replica *ReadReplica) appendMirrorChanges(ctx context.Context, tx *sql.Tx, before, after map[string]replicaSnapshot) ([]string, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	changedTables := make([]string, 0)
	for _, table := range replicaTables {
		oldRows := replicaRowsByKey(table, before[table])
		newRows := replicaRowsByKey(table, after[table])
		keys := make([]string, 0, len(oldRows)+len(newRows))
		seen := make(map[string]struct{}, cap(keys))
		for key := range oldRows {
			keys = append(keys, key)
			seen[key] = struct{}{}
		}
		for key := range newRows {
			if _, exists := seen[key]; !exists {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		for _, key := range keys {
			base, hadBase := oldRows[key]
			current, hasCurrent := newRows[key]
			if hadBase && hasCurrent && replicaRowsEqual(base, current) {
				continue
			}
			op := "update"
			if !hadBase {
				op = "insert"
			} else if !hasCurrent {
				op = "delete"
			}
			var rowData, baseRow any
			if hasCurrent {
				encoded, err := encodeReplicaRow(after[table].columns, current)
				if err != nil {
					return nil, fmt.Errorf("encode local mirror row for %s: %w", table, err)
				}
				rowData = string(encoded)
			}
			if hadBase {
				encoded, err := encodeReplicaRow(before[table].columns, base)
				if err != nil {
					return nil, fmt.Errorf("encode base mirror row for %s: %w", table, err)
				}
				baseRow = string(encoded)
			}
			rowKey, err := encodeReplicaKey(table, after[table], oldRows[key], newRows[key])
			if err != nil {
				return nil, err
			}
			baseUpdatedAt := replicaRowUpdatedAt(before[table].columns, base)
			if _, err := tx.ExecContext(ctx, "INSERT INTO mirror_journal(table_name,row_key,op,row_data,base_updated_at,base_row,written_at) VALUES(?,?,?,?,?,?,?)", table, string(rowKey), op, rowData, baseUpdatedAt, baseRow, now); err != nil {
				return nil, fmt.Errorf("append mirror journal entry for %s: %w", table, err)
			}
			if len(changedTables) == 0 || changedTables[len(changedTables)-1] != table {
				changedTables = append(changedTables, table)
			}
		}
	}
	return changedTables, nil
}

func replicaRowsByKey(table string, snapshot replicaSnapshot) map[string][]any {
	indexes, err := replicaKeyIndexes(table, snapshot.columns)
	if err != nil {
		return map[string][]any{}
	}
	rows := make(map[string][]any, len(snapshot.records))
	for _, values := range snapshot.records {
		rows[replicaRowKey(values, indexes)] = values
	}
	return rows
}

func replicaKeyIndexes(table string, columns []string) ([]int, error) {
	primaryKeys, ok := replicaPrimaryKeys[table]
	if !ok {
		return nil, fmt.Errorf("replica table %s has no primary-key mapping", table)
	}
	indexes := make([]int, len(primaryKeys))
	for keyIndex, key := range primaryKeys {
		found := false
		for columnIndex, column := range columns {
			if strings.EqualFold(column, key) {
				indexes[keyIndex] = columnIndex
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("replica table %s is missing primary key column %s", table, key)
		}
	}
	return indexes, nil
}

func encodeReplicaRow(columns []string, values []any) ([]byte, error) {
	row := make(map[string]any, len(columns))
	for index, column := range columns {
		value := values[index]
		if data, ok := value.([]byte); ok {
			value = map[string]string{"__replica_bytes": base64.RawStdEncoding.EncodeToString(data)}
		} else if timestamp, ok := value.(time.Time); ok {
			value = map[string]string{"__replica_time": timestamp.UTC().Format(time.RFC3339Nano)}
		}
		row[column] = value
	}
	return json.Marshal(row)
}

func encodeReplicaKey(table string, snapshot replicaSnapshot, before, after []any) ([]byte, error) {
	indexes, err := replicaKeyIndexes(table, snapshot.columns)
	if err != nil {
		return nil, err
	}
	values := after
	if values == nil {
		values = before
	}
	row := make(map[string]any, len(indexes))
	for _, index := range indexes {
		row[snapshot.columns[index]] = values[index]
	}
	return json.Marshal(row)
}

func replicaRowUpdatedAt(columns []string, values []any) any {
	if values == nil {
		return nil
	}
	for index, column := range columns {
		if strings.EqualFold(column, "updated_at") && index < len(values) {
			return values[index]
		}
	}
	return nil
}

func updateMirrorRecord(ctx context.Context, tx *sql.Tx, table string, columns []string, values []any) error {
	indexes, err := replicaKeyIndexes(table, columns)
	if err != nil {
		return err
	}
	set := make([]string, 0, len(columns)-len(indexes))
	args := make([]any, 0, len(columns))
	keySet := make(map[int]struct{}, len(indexes))
	for _, index := range indexes {
		keySet[index] = struct{}{}
	}
	for index, column := range columns {
		if _, isKey := keySet[index]; isKey {
			continue
		}
		set = append(set, quoteReplicaIdentifier(column)+" = ?")
		args = append(args, values[index])
	}
	where := make([]string, len(indexes))
	for keyIndex, index := range indexes {
		where[keyIndex] = quoteReplicaIdentifier(columns[index]) + " = ?"
		args = append(args, values[index])
	}
	if len(set) == 0 {
		return nil
	}
	_, err = tx.ExecContext(ctx, "UPDATE "+quoteReplicaIdentifier(table)+" SET "+strings.Join(set, ",")+" WHERE "+strings.Join(where, " AND "), args...)
	return err
}

func (replica *ReadReplica) cached(ctx context.Context, query string, args []any, table string) (*sqliteGatewayRows, error) {
	if table == "" {
		recordCacheMetric(false)
		return nil, errors.New("query is not eligible for replica reads")
	}
	replica.mu.RLock()
	dirty := replica.dirty[table]
	updated := replica.updated[table]
	degraded := replica.degraded
	replica.mu.RUnlock()
	if dirty || (!degraded && (updated.IsZero() || time.Since(updated) > replica.maxAge)) {
		recordCacheMetric(false)
		return nil, errors.New("replica table is stale")
	}
	rows, err := replica.store.readDB.QueryContext(ctx, query, args...)
	if err != nil {
		recordCacheMetric(false)
		return nil, err
	}
	materialized, err := materializeGatewayRows(rows)
	if err != nil {
		recordCacheMetric(false)
		return nil, err
	}
	if table == "app_secrets" {
		if err := replica.decryptSecretRows(&materialized); err != nil {
			recordCacheMetric(false)
			return nil, err
		}
	}
	recordCacheMetric(true)
	return &materialized, nil
}

func (replica *ReadReplica) query(ctx context.Context, query string, args []any, table string, remote func() (driverRows, error)) (driverRows, error) {
	replica.mu.RLock()
	ready := replica.ready
	degraded := replica.degraded
	replica.mu.RUnlock()
	if !ready {
		return remote()
	}
	if degraded {
		if cached, err := replica.cached(ctx, query, args, table); err == nil {
			return cached, nil
		}
		return nil, errors.New("remote database is degraded and the local mirror cannot serve this query")
	}
	if rows, err := replica.cached(ctx, query, args, table); err == nil {
		return rows, nil
	}
	rows, err := remote()
	if err == nil {
		return rows, nil
	}
	if !replica.offline || !isRemoteUnavailable(err) {
		return nil, err
	}
	replica.setDegradedWithError(err)
	if cached, cacheErr := replica.cached(ctx, query, args, table); cacheErr == nil {
		return cached, nil
	}
	return nil, err
}

func isRemoteUnavailable(err error) bool {
	if errors.Is(err, driver.ErrBadConn) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var networkErr net.Error
	if errors.As(err, &networkErr) {
		return true
	}
	message := strings.ToLower(err.Error())
	for _, marker := range []string{"connection refused", "connection reset", "connection closed", "connection terminated", "server closed the connection", "network is unreachable", "no route to host", "broken pipe", "dial tcp"} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

func (replica *ReadReplica) encryptSecretRow(columns []string, values []any) error {
	for index, column := range columns {
		if !strings.EqualFold(column, "value") || values[index] == nil {
			continue
		}
		plain, err := replicaSecretValueString(values[index])
		if err != nil {
			return err
		}
		sealed, err := sealMirrorSecret(replica.secretKey, plain)
		if err != nil {
			return err
		}
		values[index] = sealed
	}
	return nil
}

func (replica *ReadReplica) decryptSecretRows(rows *sqliteGatewayRows) error {
	valueColumn := -1
	for index, column := range rows.columns {
		if strings.EqualFold(column, "value") {
			valueColumn = index
			break
		}
	}
	if valueColumn < 0 {
		return nil
	}
	for rowIndex := range rows.values {
		value, err := replicaSecretValueString(rows.values[rowIndex][valueColumn])
		if err != nil || !strings.HasPrefix(value, "mirror:v1:") {
			return errors.New("encrypted app_secrets mirror row is malformed")
		}
		plain, err := openMirrorSecret(replica.secretKey, value)
		if err != nil {
			return err
		}
		rows.values[rowIndex][valueColumn] = plain
	}
	return nil
}

func replicaSecretValueString(value any) (string, error) {
	switch typed := value.(type) {
	case string:
		return typed, nil
	case []byte:
		return string(typed), nil
	default:
		return "", errors.New("app_secrets mirror value has an unsupported type")
	}
}

func sealMirrorSecret(key []byte, value string) (string, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(value), []byte("countries-app-secrets-v1"))
	return "mirror:v1:" + base64.RawURLEncoding.EncodeToString(sealed), nil
}

func openMirrorSecret(key []byte, value string) (string, error) {
	if !strings.HasPrefix(value, "mirror:v1:") {
		return "", errors.New("unrecognized encrypted app_secrets mirror value")
	}
	sealed, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(value, "mirror:v1:"))
	if err != nil {
		return "", errors.New("invalid encrypted app_secrets mirror value")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil || len(sealed) < gcm.NonceSize() {
		return "", errors.New("invalid encrypted app_secrets mirror value")
	}
	nonce, ciphertext := sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ciphertext, []byte("countries-app-secrets-v1"))
	if err != nil {
		return "", errors.New("could not decrypt app_secrets mirror value")
	}
	return string(plain), nil
}

func (replica *ReadReplica) setDegraded(degraded bool) {
	if degraded {
		replica.setDegradedWithError(errors.New("remote database became unavailable"))
		return
	}
	replica.mu.Lock()
	replica.degraded = false
	replica.mu.Unlock()
}

func (replica *ReadReplica) setDegradedWithError(err error) {
	if err == nil {
		err = errors.New("remote database became unavailable")
	}
	replica.mu.Lock()
	changed := !replica.degraded
	replica.degraded = true
	if changed {
		replica.degradedSince = time.Now().UTC()
	}
	onDegraded := replica.onDegraded
	replica.mu.Unlock()
	if changed && onDegraded != nil {
		go onDegraded(err)
	}
}

func (replica *ReadReplica) IsDegraded() bool {
	replica.mu.RLock()
	degraded := replica.degraded
	replica.mu.RUnlock()
	return degraded
}

func (replica *ReadReplica) Syncing() bool {
	replica.mu.RLock()
	syncing := replica.syncing
	replica.mu.RUnlock()
	return syncing
}

func IsSyncing(db *sql.DB) bool {
	value, ok := replicaRegistry.Load(db)
	return ok && value.(*ReadReplica).Syncing()
}

func IsDegraded(db *sql.DB) bool {
	if db != nil {
		if _, ok := schemaMigrationFailures.Load(db); ok {
			return true
		}
		if store, ok := sqliteStores.Load(db); ok {
			if _, degraded := schemaMigrationFailures.Load(store.(*SQLiteStore).writeDB); degraded {
				return true
			}
		}
	}
	value, ok := replicaRegistry.Load(db)
	return ok && value.(*ReadReplica).IsDegraded()
}

func (replica *ReadReplica) journalCount(ctx context.Context) (int64, error) {
	var count int64
	if err := replica.store.readDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM mirror_journal").Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

func (replica *ReadReplica) syncOrRecover(ctx context.Context) error {
	if !replica.IsDegraded() {
		count, countErr := replica.journalCount(ctx)
		if countErr != nil {
			return countErr
		}
		if count != 0 {
			replica.setDegradedWithError(errors.New("remote database has unreplayed mirror writes"))
		} else {
			if err := replica.Synchronize(ctx); err != nil {
				if isRemoteUnavailable(err) {
					replica.setDegradedWithError(err)
				}
				return err
			}
			return nil
		}
	}
	replayed, conflicts, err := replica.replayJournal(ctx)
	if err != nil {
		return err
	}
	replica.writeMu.Lock()
	replica.mu.Lock()
	replica.syncing = true
	replica.mu.Unlock()
	count, err := replica.journalCount(ctx)
	replica.writeMu.Unlock()
	if err != nil {
		replica.mu.Lock()
		replica.syncing = false
		replica.mu.Unlock()
		return err
	}
	if count != 0 {
		replica.mu.Lock()
		replica.syncing = false
		replica.mu.Unlock()
		return nil
	}
	if err := replica.synchronizeFull(ctx); err != nil {
		replica.mu.Lock()
		replica.syncing = false
		replica.mu.Unlock()
		return err
	}
	replica.mu.Lock()
	wasDegraded := replica.degraded
	since := replica.degradedSince
	replica.degraded = false
	replica.degradedSince = time.Time{}
	replica.syncing = false
	onRecovered := replica.onRecovered
	replica.mu.Unlock()
	if wasDegraded && onRecovered != nil {
		now := time.Now().UTC()
		onRecovered(ReplicaRecovery{Since: since, Duration: now.Sub(since), Replayed: replayed, Conflicts: conflicts})
	}
	if conflicts > 0 {
		slog.Warn("remote database mirror recovery kept remote values after conflicts", "conflicts", conflicts)
	}
	return nil
}

func (replica *ReadReplica) replayJournal(ctx context.Context) (int64, int64, error) {
	var replayed, conflicts int64
	for {
		entry, err := replica.nextJournalEntry(ctx)
		if err != nil || entry == nil {
			return replayed, conflicts, err
		}
		conflict, applied, err := replica.replayJournalEntry(ctx, *entry)
		if err != nil {
			return replayed, conflicts, err
		}
		if conflict {
			conflicts++
		}
		if applied {
			replayed++
		}
		if err := replica.store.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "DELETE FROM mirror_journal WHERE seq = ?", entry.seq)
			return err
		}); err != nil {
			return replayed, conflicts, fmt.Errorf("remove applied mirror journal entry: %w", err)
		}
	}
}

func (replica *ReadReplica) nextJournalEntry(ctx context.Context) (*replicaJournalEntry, error) {
	entry := new(replicaJournalEntry)
	err := replica.store.readDB.QueryRowContext(ctx, "SELECT seq,table_name,row_key,op,row_data,base_updated_at,base_row,written_at FROM mirror_journal ORDER BY seq LIMIT 1").Scan(&entry.seq, &entry.table, &entry.rowKey, &entry.op, &entry.rowData, &entry.baseUpdatedAt, &entry.baseRow, &entry.writtenAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if _, ok := replicaPrimaryKeys[entry.table]; !ok {
		return nil, fmt.Errorf("mirror journal contains unsupported table %q", entry.table)
	}
	return entry, nil
}

func (replica *ReadReplica) replayJournalEntry(ctx context.Context, entry replicaJournalEntry) (bool, bool, error) {
	remoteTx, err := replica.remote.BeginTx(ctx, nil)
	if err != nil {
		if isRemoteUnavailable(err) {
			replica.setDegradedWithError(err)
		}
		return false, false, err
	}
	defer func() { _ = remoteTx.Rollback() }()
	snapshot, err := replica.remoteSnapshotTable(ctx, remoteTx, entry.table)
	if err != nil {
		if isRemoteUnavailable(err) {
			replica.setDegradedWithError(err)
		}
		return false, false, err
	}
	keyValues, err := decodeReplicaKey(entry.rowKey)
	if err != nil {
		return false, false, fmt.Errorf("decode mirror journal key: %w", err)
	}
	indexes, err := replicaKeyIndexes(entry.table, snapshot.columns)
	if err != nil {
		return false, false, err
	}
	var remoteRow []any
	for _, values := range snapshot.records {
		match := true
		for _, index := range indexes {
			value, exists := keyValues[strings.ToLower(snapshot.columns[index])]
			if !exists || replicaValueString(values[index]) != replicaValueString(value) {
				match = false
				break
			}
		}
		if match {
			remoteRow = values
			break
		}
	}
	newRow, err := replica.decodeJournalRow(entry.table, snapshot.columns, entry.rowData)
	if err != nil {
		return false, false, err
	}
	baseRow, err := replica.decodeJournalRow(entry.table, snapshot.columns, entry.baseRow)
	if err != nil {
		return false, false, err
	}
	alreadyApplied := entry.op == "delete" && remoteRow == nil
	if entry.op != "delete" && remoteRow != nil && replicaRowsEqual(remoteRow, newRow) {
		alreadyApplied = true
	}
	if alreadyApplied {
		return false, false, remoteTx.Commit()
	}
	precondition := false
	if !entry.baseRow.Valid {
		precondition = remoteRow == nil
	} else if entry.baseUpdatedAt.Valid {
		precondition = remoteRow != nil && replicaValueString(replicaRowUpdatedAt(snapshot.columns, remoteRow)) == replicaValueString(entry.baseUpdatedAt.String)
	} else {
		precondition = remoteRow != nil && replicaRowsEqual(remoteRow, baseRow)
	}
	if !precondition {
		if err := replica.recordRemoteConflict(ctx, remoteTx, entry, snapshot.columns, remoteRow); err != nil {
			return false, false, err
		}
		return true, false, remoteTx.Commit()
	}
	if err := applyRemoteJournalMutation(ctx, remoteTx, databaseDialect(replica.remote), entry.table, entry.op, snapshot.columns, indexes, keyValues, newRow); err != nil {
		return false, false, err
	}
	if err := remoteTx.Commit(); err != nil {
		if isRemoteUnavailable(err) {
			replica.setDegradedWithError(err)
		}
		return false, false, err
	}
	return false, true, nil
}

func (replica *ReadReplica) remoteSnapshotTable(ctx context.Context, tx *sql.Tx, table string) (replicaSnapshot, error) {
	dialect := databaseDialect(replica.remote)
	qualifiedName := remoteTableIdentifier(dialect, table)
	rows, err := tx.QueryContext(ctx, "SELECT * FROM "+qualifiedName)
	if err != nil {
		return replicaSnapshot{}, fmt.Errorf("read remote journal table %s: %w", table, err)
	}
	columns, err := rows.Columns()
	if err != nil {
		return replicaSnapshot{}, errors.Join(err, rows.Close())
	}
	columnTypes, err := rows.ColumnTypes()
	if err != nil {
		return replicaSnapshot{}, errors.Join(err, rows.Close())
	}
	snapshot := replicaSnapshot{columns: columns}
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for index := range values {
			pointers[index] = &values[index]
		}
		if err := rows.Scan(pointers...); err != nil {
			return replicaSnapshot{}, errors.Join(err, rows.Close())
		}
		for index, value := range values {
			if index < len(columnTypes) {
				values[index] = normalizeReplicaDriverValue(value, columnTypes[index].DatabaseTypeName())
			}
		}
		snapshot.records = append(snapshot.records, values)
	}
	if err := rows.Err(); err != nil {
		return replicaSnapshot{}, errors.Join(err, rows.Close())
	}
	if err := rows.Close(); err != nil {
		return replicaSnapshot{}, err
	}
	return snapshot, nil
}

func remoteTableIdentifier(dialect, table string) string {
	remoteName := DatabaseIdentifier(dialect, table)
	switch dialect {
	case "mysql":
		return "`" + strings.ReplaceAll(remoteName, "`", "``") + "`"
	case "sqlserver":
		return "dbo." + quoteReplicaIdentifier(remoteName)
	default:
		return quoteReplicaIdentifier(remoteName)
	}
}

func decodeReplicaKey(encoded string) (map[string]any, error) {
	var values map[string]json.RawMessage
	if err := json.Unmarshal([]byte(encoded), &values); err != nil {
		return nil, err
	}
	decoded := make(map[string]any, len(values))
	for name, raw := range values {
		value, err := decodeReplicaJSONValue(raw)
		if err != nil {
			return nil, err
		}
		decoded[strings.ToLower(name)] = value
	}
	return decoded, nil
}

func (replica *ReadReplica) decodeJournalRow(table string, columns []string, encoded sql.NullString) ([]any, error) {
	if !encoded.Valid {
		return nil, nil
	}
	values, err := decodeReplicaKey(encoded.String)
	if err != nil {
		return nil, err
	}
	row := make([]any, len(columns))
	for index, column := range columns {
		row[index] = values[strings.ToLower(column)]
	}
	if table == "app_secrets" {
		for index, column := range columns {
			if !strings.EqualFold(column, "value") || row[index] == nil {
				continue
			}
			value, err := replicaSecretValueString(row[index])
			if err != nil {
				return nil, err
			}
			if strings.HasPrefix(value, "mirror:v1:") {
				plain, err := openMirrorSecret(replica.secretKey, value)
				if err != nil {
					return nil, err
				}
				row[index] = plain
			}
		}
	}
	return row, nil
}

func decodeReplicaJSONValue(raw json.RawMessage) (any, error) {
	var encoded map[string]string
	if err := json.Unmarshal(raw, &encoded); err == nil {
		if value, ok := encoded["__replica_bytes"]; ok {
			return base64.RawStdEncoding.DecodeString(value)
		}
		if value, ok := encoded["__replica_time"]; ok {
			return time.Parse(time.RFC3339Nano, value)
		}
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if number, ok := value.(json.Number); ok {
		if integer, err := number.Int64(); err == nil {
			return integer, nil
		}
		return number.Float64()
	}
	return value, nil
}

func applyRemoteJournalMutation(ctx context.Context, tx *sql.Tx, dialect, table, operation string, columns []string, keyIndexes []int, keyValues map[string]any, row []any) error {
	quotedTable := remoteTableIdentifier(dialect, table)
	quote := func(name string) string {
		if dialect == "mysql" {
			return "`" + strings.ReplaceAll(name, "`", "``") + "`"
		}
		if dialect == "sqlserver" {
			return "[" + strings.ReplaceAll(name, "]", "]]") + "]"
		}
		return quoteReplicaIdentifier(name)
	}
	where := make([]string, len(keyIndexes))
	whereArgs := make([]any, 0, len(keyIndexes))
	for index, keyIndex := range keyIndexes {
		where[index] = quote(columns[keyIndex]) + " = ?"
		whereArgs = append(whereArgs, keyValues[strings.ToLower(columns[keyIndex])])
	}
	if operation == "delete" {
		_, err := tx.ExecContext(ctx, "DELETE FROM "+quotedTable+" WHERE "+strings.Join(where, " AND "), whereArgs...)
		return err
	}
	if len(row) != len(columns) {
		return errors.New("mirror journal row does not match remote schema")
	}
	keySet := make(map[int]struct{}, len(keyIndexes))
	for _, index := range keyIndexes {
		keySet[index] = struct{}{}
	}
	set := make([]string, 0, len(columns)-len(keyIndexes))
	setArgs := make([]any, 0, len(columns)-len(keyIndexes))
	insertColumns := make([]string, len(columns))
	placeholders := make([]string, len(columns))
	insertArgs := make([]any, len(columns))
	for index, column := range columns {
		insertColumns[index] = quote(column)
		placeholders[index] = "?"
		insertArgs[index] = row[index]
		if _, isKey := keySet[index]; !isKey {
			set = append(set, quote(column)+" = ?")
			setArgs = append(setArgs, row[index])
		}
	}
	if operation == "insert" {
		_, err := tx.ExecContext(ctx, "INSERT INTO "+quotedTable+" ("+strings.Join(insertColumns, ",")+") VALUES ("+strings.Join(placeholders, ",")+")", insertArgs...)
		return err
	}
	if len(set) == 0 {
		return nil
	}
	setArgs = append(setArgs, whereArgs...)
	_, err := tx.ExecContext(ctx, "UPDATE "+quotedTable+" SET "+strings.Join(set, ",")+" WHERE "+strings.Join(where, " AND "), setArgs...)
	return err
}

func (replica *ReadReplica) recordRemoteConflict(ctx context.Context, tx *sql.Tx, entry replicaJournalEntry, columns []string, remoteRow []any) error {
	var remoteUpdated any
	if remoteRow != nil {
		remoteUpdated = replicaRowUpdatedAt(columns, remoteRow)
	}
	var localUpdated any
	if entry.rowData.Valid {
		local, err := replica.decodeJournalRow(entry.table, columns, entry.rowData)
		if err != nil {
			return err
		}
		localUpdated = replicaRowUpdatedAt(columns, local)
	} else if entry.baseUpdatedAt.Valid {
		localUpdated = entry.baseUpdatedAt.String
	}
	details, err := json.Marshal(map[string]any{"journal_seq": entry.seq, "table": entry.table, "row_key": json.RawMessage(entry.rowKey), "local_updated_at": localUpdated, "remote_updated_at": remoteUpdated})
	if err != nil {
		return err
	}
	auditTable := remoteTableIdentifier(databaseDialect(replica.remote), "audit_log")
	var exists int
	journalID := strconv.FormatInt(entry.seq, 10)
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+auditTable+" WHERE action=? AND target_type=? AND target_id=?", "db.sync_conflict", entry.table, journalID).Scan(&exists); err != nil {
		return err
	}
	if exists != 0 {
		return nil
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO "+auditTable+" (category,action,target_type,target_id,details,success) VALUES(?,?,?,?,?,?)", "database", "db.sync_conflict", entry.table, journalID, string(details), true)
	return err
}

// Synchronize performs a full mirror refresh only after all outage writes are replayed.
func (replica *ReadReplica) Synchronize(ctx context.Context) error {
	if replica == nil || replica.remote == nil {
		return errors.New("replica has no remote database")
	}
	count, err := replica.journalCount(ctx)
	if err != nil {
		return err
	}
	if count != 0 {
		return errors.New("cannot synchronize remote mirror while its write journal is not empty")
	}
	return replica.synchronizeFull(ctx)
}

func (replica *ReadReplica) synchronizeFull(ctx context.Context) error {
	if replica == nil || replica.remote == nil {
		return errors.New("replica has no remote database")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	remoteTx, err := replica.remote.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = remoteTx.Rollback() }()
	snapshots := make(map[string]replicaSnapshot, len(replicaTables))
	for _, table := range replicaTables {
		remoteName := DatabaseIdentifier("libsql", table)
		qualifiedName := "\"" + remoteName + "\""
		switch databaseDialect(replica.remote) {
		case "mysql":
			qualifiedName = "`" + remoteName + "`"
		case "sqlserver":
			qualifiedName = "dbo." + remoteName
		}
		rows, queryErr := remoteTx.QueryContext(ctx, "SELECT * FROM "+qualifiedName)
		if queryErr != nil {
			return fmt.Errorf("read remote replica table %s: %w", table, queryErr)
		}
		columns, colErr := rows.Columns()
		if colErr != nil {
			_ = rows.Close()
			return colErr
		}
		columnTypes, typeErr := rows.ColumnTypes()
		if typeErr != nil {
			_ = rows.Close()
			return typeErr
		}
		data := replicaSnapshot{columns: columns}
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if scanErr := rows.Scan(pointers...); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			for i, value := range values {
				if i < len(columnTypes) {
					values[i] = normalizeReplicaDriverValue(value, columnTypes[i].DatabaseTypeName())
				}
			}
			if table == "app_secrets" {
				if err := replica.encryptSecretRow(columns, values); err != nil {
					_ = rows.Close()
					return fmt.Errorf("encrypt app_secrets mirror row: %w", err)
				}
			}
			data.records = append(data.records, values)
		}
		rowsErr := rows.Err()
		if closeErr := rows.Close(); rowsErr == nil {
			rowsErr = closeErr
		}
		if rowsErr != nil {
			return rowsErr
		}
		snapshots[table] = data
	}
	err = replica.store.Write(ctx, func(localTx *sql.Tx) error {
		// Remove remote-deleted child rows before parents to respect the replica's
		// foreign keys. A table is only changed when its primary-keyed contents differ.
		for _, table := range []string{"api_tokens", "security_reports", "security_thanks", "server_state", "scheduler_history", "scheduler_tasks", "owners", "backups", "captcha_challenges", "health_request_hours", "health_request_stats", "ip_blocks", "token_view_nonces", "audit_log", "app_secrets", "pgp_keys"} {
			if err := reconcileReplicaTable(ctx, localTx, table, snapshots[table]); err != nil {
				return err
			}
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		for _, table := range replicaTables {
			watermark := replicaSnapshotWatermark(snapshots[table])
			if _, err := localTx.ExecContext(ctx, "INSERT INTO cache_meta(table_name,synced_at,watermark,dirty) VALUES(?,?,?,0) ON CONFLICT(table_name) DO UPDATE SET synced_at=excluded.synced_at,watermark=excluded.watermark,dirty=0", table, now, watermark); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		replica.mu.Lock()
		for _, table := range replicaTables {
			replica.watermark[table] = replicaSnapshotWatermark(snapshots[table])
		}
		replica.mu.Unlock()
		replica.synchronized()
	}
	return err
}

func replicaSnapshotWatermark(snapshot replicaSnapshot) string {
	updatedAtColumn := -1
	for index, column := range snapshot.columns {
		if strings.EqualFold(column, "updated_at") {
			updatedAtColumn = index
			break
		}
	}
	if updatedAtColumn < 0 {
		return ""
	}
	watermark := ""
	var numeric float64
	numericSet := false
	for _, record := range snapshot.records {
		if updatedAtColumn >= len(record) || record[updatedAtColumn] == nil {
			continue
		}
		value := fmt.Sprint(record[updatedAtColumn])
		if bytes, ok := record[updatedAtColumn].([]byte); ok {
			value = string(bytes)
		}
		if number, err := strconv.ParseFloat(value, 64); err == nil {
			if !numericSet || number > numeric {
				watermark, numeric, numericSet = value, number, true
			}
			continue
		}
		if !numericSet && value > watermark {
			watermark = value
		}
	}
	return watermark
}

func replicaTableWatermark(tx *sql.Tx, table string) (string, error) {
	rows, err := tx.Query("PRAGMA table_info(" + quoteReplicaIdentifier(table) + ")")
	if err != nil {
		return "", err
	}
	hasUpdatedAt := false
	for rows.Next() {
		var cid int
		var name, columnType string
		var notNull, primaryKey int
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			_ = rows.Close()
			return "", err
		}
		if strings.EqualFold(name, "updated_at") {
			hasUpdatedAt = true
		}
	}
	if err := rows.Err(); err != nil {
		return "", errors.Join(err, rows.Close())
	}
	if err := rows.Close(); err != nil {
		return "", err
	}
	if !hasUpdatedAt {
		return "", nil
	}
	var value any
	if err := tx.QueryRow("SELECT MAX(updated_at) FROM " + quoteReplicaIdentifier(table)).Scan(&value); err != nil {
		return "", err
	}
	if value == nil {
		return "", nil
	}
	if bytes, ok := value.([]byte); ok {
		return string(bytes), nil
	}
	return fmt.Sprint(value), nil
}

func reconcileReplicaTable(ctx context.Context, tx *sql.Tx, table string, remote replicaSnapshot) error {
	primaryKeys, ok := replicaPrimaryKeys[table]
	if !ok {
		return fmt.Errorf("replica table %s has no primary-key mapping", table)
	}
	if len(remote.columns) == 0 {
		return fmt.Errorf("replica table %s has no remote columns", table)
	}
	columnIndexes := make(map[string]int, len(remote.columns))
	quotedColumns := make([]string, len(remote.columns))
	for i, column := range remote.columns {
		columnIndexes[strings.ToLower(column)] = i
		quotedColumns[i] = quoteReplicaIdentifier(column)
	}
	keyIndexes := make([]int, len(primaryKeys))
	for i, key := range primaryKeys {
		index, exists := columnIndexes[key]
		if !exists {
			return fmt.Errorf("replica table %s is missing primary key column %s", table, key)
		}
		keyIndexes[i] = index
	}
	rows, err := tx.QueryContext(ctx, "SELECT * FROM "+quoteReplicaIdentifier(table))
	if err != nil {
		return fmt.Errorf("read local replica table %s: %w", table, err)
	}
	local := make(map[string][]any)
	for rows.Next() {
		values := make([]any, len(remote.columns))
		pointers := make([]any, len(values))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return errors.Join(err, rows.Close())
		}
		for i, value := range values {
			if data, ok := value.([]byte); ok {
				values[i] = append([]byte(nil), data...)
			}
		}
		local[replicaRowKey(values, keyIndexes)] = values
	}
	if err := rows.Err(); err != nil {
		return errors.Join(err, rows.Close())
	}
	if err := rows.Close(); err != nil {
		return err
	}
	remoteKeys := make(map[string]struct{}, len(remote.records))
	for _, values := range remote.records {
		remoteKeys[replicaRowKey(values, keyIndexes)] = struct{}{}
	}
	quotedTable := quoteReplicaIdentifier(table)
	whereParts := make([]string, len(keyIndexes))
	for i, index := range keyIndexes {
		whereParts[i] = quotedColumns[index] + " = ?"
	}
	for key, values := range local {
		if _, exists := remoteKeys[key]; exists {
			continue
		}
		args := make([]any, len(keyIndexes))
		for i, index := range keyIndexes {
			args[i] = values[index]
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+quotedTable+" WHERE "+strings.Join(whereParts, " AND "), args...); err != nil {
			return fmt.Errorf("delete stale replica row from %s: %w", table, err)
		}
	}
	placeholders := make([]string, len(remote.columns))
	for i := range placeholders {
		placeholders[i] = "?"
	}
	insertSQL := "INSERT INTO " + quotedTable + " (" + strings.Join(quotedColumns, ",") + ") VALUES (" + strings.Join(placeholders, ",") + ")"
	setParts := make([]string, 0, len(remote.columns)-len(keyIndexes))
	keySet := make(map[int]struct{}, len(keyIndexes))
	for _, index := range keyIndexes {
		keySet[index] = struct{}{}
	}
	for i, column := range quotedColumns {
		if _, isKey := keySet[i]; !isKey {
			setParts = append(setParts, column+" = ?")
		}
	}
	updateSQL := "UPDATE " + quotedTable + " SET " + strings.Join(setParts, ",") + " WHERE " + strings.Join(whereParts, " AND ")
	for _, remoteValues := range remote.records {
		key := replicaRowKey(remoteValues, keyIndexes)
		localValues, exists := local[key]
		if !exists {
			if _, err := tx.ExecContext(ctx, insertSQL, remoteValues...); err != nil {
				return fmt.Errorf("insert replica row into %s: %w", table, err)
			}
			continue
		}
		if replicaRowsEqual(localValues, remoteValues) {
			continue
		}
		args := make([]any, 0, len(remoteValues)+len(keyIndexes))
		for i, value := range remoteValues {
			if _, isKey := keySet[i]; !isKey {
				args = append(args, value)
			}
		}
		for _, index := range keyIndexes {
			args = append(args, remoteValues[index])
		}
		if len(setParts) > 0 {
			if _, err := tx.ExecContext(ctx, updateSQL, args...); err != nil {
				return fmt.Errorf("update replica row in %s: %w", table, err)
			}
		}
	}
	return nil
}

func quoteReplicaIdentifier(value string) string {
	return "\"" + strings.ReplaceAll(value, "\"", "\"\"") + "\""
}

func replicaRowKey(values []any, indexes []int) string {
	var key strings.Builder
	for _, index := range indexes {
		value := replicaValueString(values[index])
		key.WriteString(strconv.Itoa(len(value)))
		key.WriteByte(':')
		key.WriteString(value)
		key.WriteByte('|')
	}
	return key.String()
}

func replicaRowsEqual(left, right []any) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if replicaValueString(left[i]) != replicaValueString(right[i]) {
			return false
		}
	}
	return true
}

func replicaValueString(value any) string {
	switch typed := value.(type) {
	case nil:
		return "null"
	case []byte:
		if parsed, ok := parseReplicaTimestamp(string(typed)); ok {
			return "time:" + parsed.UTC().Format(time.RFC3339Nano)
		}
		return "bytes:" + string(typed)
	case string:
		if parsed, ok := parseReplicaTimestamp(typed); ok {
			return "time:" + parsed.UTC().Format(time.RFC3339Nano)
		}
		return "string:" + typed
	case int64:
		return "int:" + strconv.FormatInt(typed, 10)
	case int:
		return "int:" + strconv.Itoa(typed)
	case float64:
		return "float:" + strconv.FormatFloat(typed, 'g', -1, 64)
	case bool:
		if typed {
			return "bool:true"
		}
		return "bool:false"
	case time.Time:
		return "time:" + typed.UTC().Format(time.RFC3339Nano)
	default:
		return fmt.Sprintf("%T:%v", value, value)
	}
}

func normalizeReplicaDriverValue(value any, databaseType string) any {
	data, ok := value.([]byte)
	if !ok {
		return value
	}
	typeName := strings.ToUpper(strings.TrimSpace(databaseType))
	if typeName == "BYTEA" || typeName == "IMAGE" || strings.Contains(typeName, "BLOB") || strings.Contains(typeName, "BINARY") {
		return append([]byte(nil), data...)
	}
	return string(data)
}

func parseReplicaTimestamp(value string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05 -0700 MST"} {
		parsed, err := time.Parse(layout, value)
		if err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

func (replica *ReadReplica) synchronized() {
	now := time.Now()
	replica.mu.Lock()
	for _, table := range replicaTables {
		delete(replica.dirty, table)
		replica.updated[table] = now
	}
	replica.mu.Unlock()
}

func (replica *ReadReplica) refreshAfterWrite(ctx context.Context) {
	if err := replica.Synchronize(ctx); err != nil {
		if isRemoteUnavailable(err) {
			replica.setDegradedWithError(err)
		}
		evictErr := replica.evictAll()
		replica.warn(errors.Join(err, evictErr))
		return
	}
}

func (replica *ReadReplica) evictAll() error {
	if count, err := replica.journalCount(context.Background()); err == nil && count != 0 {
		return errors.New("refusing to evict mirror while the write journal is not empty")
	}
	err := replica.store.Write(context.Background(), func(tx *sql.Tx) error {
		for _, table := range replicaTables {
			if _, err := tx.Exec("DELETE FROM \"" + table + "\""); err != nil {
				return err
			}
			if _, err := tx.Exec("UPDATE cache_meta SET dirty=1 WHERE table_name=?", table); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return errors.Join(err, replica.MarkAllDirty())
	} else {
		recordCacheEvictionMetric()
	}
	if err == nil {
		replica.mu.Lock()
		for _, table := range replicaTables {
			replica.updated[table] = time.Time{}
			replica.dirty[table] = true
		}
		replica.mu.Unlock()
	}
	return err
}

func recordCacheMetric(hit bool) {
	observerState.RLock()
	observer := observerState.observer
	observerState.RUnlock()
	if metrics, ok := observer.(interface{ RecordCache(string, bool) }); ok {
		metrics.RecordCache("database", hit)
	}
}

func recordCacheEvictionMetric() {
	observerState.RLock()
	observer := observerState.observer
	observerState.RUnlock()
	if metrics, ok := observer.(interface{ RecordCacheEviction(string) }); ok {
		metrics.RecordCacheEviction("database")
	}
}

func replicaTableForQuery(query string) string {
	tokens := tokenizeSQL(query)
	if len(tokens) == 0 || !strings.EqualFold(query[tokens[0].start:tokens[0].end], "select") {
		return ""
	}
	for i, token := range tokens {
		if token.kind != 'w' || !strings.EqualFold(query[token.start:token.end], "from") || i+1 >= len(tokens) {
			continue
		}
		tableIndex := i + 1
		next := tokens[tableIndex]
		if strings.EqualFold(query[next.start:next.end], "dbo") && tableIndex+2 < len(tokens) && tokens[tableIndex+1].kind == '.' {
			tableIndex += 2
			next = tokens[tableIndex]
		}
		if next.kind != 'w' && next.kind != 'q' {
			return ""
		}
		name := strings.ToLower(unquoteSQLIdentifier(query[next.start:next.end]))
		name = strings.TrimPrefix(name, "srv_")
		for _, known := range replicaTables {
			if name == known {
				return name
			}
		}
		return ""
	}
	return ""
}

func replicaTableForWriteQuery(query string) string {
	tokens := tokenizeSQL(query)
	if len(tokens) < 2 {
		return ""
	}
	first := strings.ToLower(query[tokens[0].start:tokens[0].end])
	target := -1
	switch first {
	case "insert":
		for index, token := range tokens {
			if token.kind == 'w' && strings.EqualFold(query[token.start:token.end], "into") && index+1 < len(tokens) {
				target = index + 1
				break
			}
		}
	case "update", "merge":
		target = 1
	case "delete":
		for index, token := range tokens {
			if token.kind == 'w' && strings.EqualFold(query[token.start:token.end], "from") && index+1 < len(tokens) {
				target = index + 1
				break
			}
		}
	default:
		return ""
	}
	if target < 0 || target >= len(tokens) {
		return ""
	}
	if strings.EqualFold(query[tokens[target].start:tokens[target].end], "dbo") && target+2 < len(tokens) && tokens[target+1].kind == '.' {
		target += 2
	}
	name := strings.ToLower(unquoteSQLIdentifier(query[tokens[target].start:tokens[target].end]))
	name = strings.TrimPrefix(name, "dbo.")
	name = strings.TrimPrefix(name, "srv_")
	if _, ok := replicaPrimaryKeys[name]; ok {
		return name
	}
	return ""
}

type driverRows interface {
	Columns() []string
	Close() error
	Next([]driver.Value) error
}
