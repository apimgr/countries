package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	appmode "github.com/apimgr/countries/src/mode"
	"modernc.org/sqlite"
)

// MetricsObserver records database operations without coupling the storage
// package to the server's Prometheus implementation.
type MetricsObserver interface {
	ObserveDB(operation, table string, duration time.Duration, errorType string)
}

type (
	databaseBusyMetrics      interface{ RecordDatabaseBusyRetry() }
	databaseWriteWaitMetrics interface{ ObserveDatabaseWriteWait(time.Duration) }
)

func recordBusyRetry() {
	observerState.RLock()
	observer := observerState.observer
	observerState.RUnlock()
	if metrics, ok := observer.(databaseBusyMetrics); ok {
		metrics.RecordDatabaseBusyRetry()
	}
}

func recordWriteWait(duration time.Duration) {
	observerState.RLock()
	observer := observerState.observer
	observerState.RUnlock()
	if metrics, ok := observer.(databaseWriteWaitMetrics); ok {
		metrics.ObserveDatabaseWriteWait(duration)
	}
}

var observerState struct {
	sync.RWMutex
	observer MetricsObserver
}

var debugQueryLogging atomic.Bool

func init() {
	debugQueryLogging.Store(true)
}

// SetDebugQueryLogging enables or disables SQL query logs while debug mode is active.
func SetDebugQueryLogging(enabled bool) {
	debugQueryLogging.Store(enabled)
}

// SetMetricsObserver installs the process-wide observer used by new and
// existing database connections.
func SetMetricsObserver(observer MetricsObserver) {
	observerState.Lock()
	observerState.observer = observer
	observerState.Unlock()
}

type instrumentedDriver struct {
	base    driver.Driver
	rewrite bool
	replica *ReadReplica
	dialect string
}

func (d *instrumentedDriver) Open(name string) (driver.Conn, error) {
	connection, err := d.base.Open(name)
	if err != nil {
		return nil, err
	}
	return instrumentedConn{Conn: connection, rewrite: d.rewrite, replica: d.replica, transaction: &instrumentedTransactionState{}, dialect: d.dialect}, nil
}

type instrumentedConnector struct {
	base    driver.Connector
	rewrite bool
	replica *ReadReplica
	dialect string
}

func (c instrumentedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	connection, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return instrumentedConn{Conn: connection, rewrite: c.rewrite, replica: c.replica, transaction: &instrumentedTransactionState{}, dialect: c.dialect}, nil
}

func (c instrumentedConnector) Driver() driver.Driver {
	return &instrumentedDriver{base: c.base.Driver(), rewrite: c.rewrite, replica: c.replica, dialect: c.dialect}
}

type instrumentedConn struct {
	driver.Conn
	rewrite     bool
	replica     *ReadReplica
	transaction *instrumentedTransactionState
	dialect     string
}

func (c instrumentedConn) Prepare(query string) (driver.Stmt, error) {
	statement, err := c.Conn.Prepare(c.rewriteQuery(query))
	if err != nil {
		return nil, err
	}
	return instrumentedStmt{Stmt: statement, query: query, replica: c.replica, transaction: c.transaction}, nil
}

func (c instrumentedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if connection, ok := c.Conn.(driver.ConnPrepareContext); ok {
		statement, err := connection.PrepareContext(ctx, c.rewriteQuery(query))
		if err != nil {
			return nil, err
		}
		return instrumentedStmt{Stmt: statement, query: query, replica: c.replica, transaction: c.transaction}, nil
	}
	return c.Prepare(query)
}

func (c instrumentedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.transaction != nil && c.transaction.IsActive() {
		started := time.Now()
		result, err := c.transaction.Exec(ctx, query, namedValues(args), func() (driver.Result, error) {
			connection, ok := c.Conn.(driver.ExecerContext)
			if !ok {
				return nil, driver.ErrSkip
			}
			return connection.ExecContext(ctx, c.rewriteQuery(query), args)
		})
		recordDatabaseOperation(query, started, err)
		return result, err
	}
	transactional := false
	if c.replica != nil && !transactional {
		if c.replica.Syncing() {
			return nil, ErrDatabaseSyncing
		}
		if c.replica.IsDegraded() {
			return c.replica.ApplyOfflineWrite(ctx, query, namedValues(args))
		}
	}
	connection, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	started := time.Now()
	result, err := connection.ExecContext(ctx, c.rewriteQuery(query), args)
	recordDatabaseOperation(query, started, err)
	if err != nil && c.replica != nil && !transactional && isRemoteUnavailable(err) {
		c.replica.setDegradedWithError(err)
		return c.replica.ApplyOfflineWrite(ctx, query, namedValues(args))
	}
	if err == nil && c.replica != nil {
		if table := replicaTableForWriteQuery(query); table != "" {
			if markErr := c.replica.MarkTableDirty(ctx, table); markErr != nil {
				c.replica.warn(markErr)
			}
		}
	}
	return result, err
}

func (c instrumentedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.transaction != nil && c.transaction.IsActive() {
		started := time.Now()
		rows, err := c.transaction.Query(ctx, query, namedValues(args), func() (driver.Rows, error) {
			connection, ok := c.Conn.(driver.QueryerContext)
			if !ok {
				return nil, driver.ErrSkip
			}
			return connection.QueryContext(ctx, c.rewriteQuery(query), args)
		})
		recordDatabaseOperation(query, started, err)
		return rows, err
	}
	transactional := false
	if c.replica != nil && !transactional && isWriteStatement(query) {
		if c.replica.Syncing() {
			return nil, ErrDatabaseSyncing
		}
		if c.replica.IsDegraded() {
			return c.replica.ApplyOfflineReturningWrite(ctx, query, namedValues(args))
		}
	}
	if c.replica != nil && !transactional {
		table := replicaTableForQuery(query)
		if table != "" {
			started := time.Now()
			values := namedValues(args)
			rows, err := c.replica.query(ctx, query, values, table, func() (driverRows, error) {
				connection, ok := c.Conn.(driver.QueryerContext)
				if !ok {
					return nil, driver.ErrSkip
				}
				return connection.QueryContext(ctx, c.rewriteQuery(query), args)
			})
			if err == nil {
				// Cache hits and remote reads are both observable database reads;
				// the cache observer records its own hit/miss separately.
				recordDatabaseOperation(query, started, nil)
				return rows, nil
			}
			if !errors.Is(err, driver.ErrSkip) {
				recordDatabaseOperation(query, started, err)
				return nil, err
			}
		}
	}
	connection, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	started := time.Now()
	rows, err := connection.QueryContext(ctx, c.rewriteQuery(query), args)
	recordDatabaseOperation(query, started, err)
	if err != nil && c.replica != nil && !transactional && isWriteStatement(query) && isRemoteUnavailable(err) {
		c.replica.setDegradedWithError(err)
		return c.replica.ApplyOfflineReturningWrite(ctx, query, namedValues(args))
	}
	if err == nil && c.replica != nil && !transactional && isWriteStatement(query) {
		if table := replicaTableForWriteQuery(query); table != "" {
			if markErr := c.replica.MarkTableDirty(ctx, table); markErr != nil {
				c.replica.warn(markErr)
			}
		}
	}
	return rows, err
}

func (c instrumentedConn) rewriteQuery(query string) string {
	if !c.rewrite {
		return query
	}
	return rewriteSQLForDialect(query, c.dialect)
}

func (c instrumentedConn) BeginTx(ctx context.Context, options driver.TxOptions) (driver.Tx, error) {
	if c.transaction == nil {
		return nil, errors.New("database transaction state is unavailable")
	}
	if err := c.transaction.Begin(ctx, c.replica, func() (driver.Tx, error) {
		if connection, ok := c.Conn.(driver.ConnBeginTx); ok {
			return connection.BeginTx(ctx, options)
		}
		//lint:ignore SA1019 Legacy-driver fallback; the driver lacks ConnBeginTx.
		return c.Conn.Begin() //nolint:staticcheck
	}); err != nil {
		return nil, err
	}
	return instrumentedTx{state: c.transaction}, nil
}

type instrumentedTx struct {
	state *instrumentedTransactionState
}

func (tx instrumentedTx) Commit() error {
	return tx.state.Commit()
}

func (tx instrumentedTx) Rollback() error {
	return tx.state.Rollback()
}

type instrumentedTxStatement struct {
	query     string
	args      []any
	returning bool
}

type instrumentedTransactionState struct {
	mu         sync.Mutex
	active     bool
	replica    *ReadReplica
	ctx        context.Context
	remote     driver.Tx
	local      *ReplicaWriteTransaction
	statements []instrumentedTxStatement
}

func (state *instrumentedTransactionState) IsActive() bool {
	state.mu.Lock()
	active := state.active
	state.mu.Unlock()
	return active
}

func (state *instrumentedTransactionState) Begin(ctx context.Context, replica *ReadReplica, begin func() (driver.Tx, error)) error {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.active {
		return errors.New("database transaction is already active")
	}
	state.active = true
	state.replica = replica
	state.ctx = ctx
	state.remote = nil
	state.local = nil
	state.statements = nil
	if replica != nil {
		if replica.Syncing() {
			state.active = false
			return ErrDatabaseSyncing
		}
		if replica.IsDegraded() {
			return state.beginLocalLocked()
		}
	}
	remote, err := begin()
	if err == nil {
		state.remote = remote
		return nil
	}
	if replica == nil || !isRemoteUnavailable(err) {
		state.active = false
		return err
	}
	replica.setDegradedWithError(err)
	return state.beginLocalLocked()
}

func (state *instrumentedTransactionState) beginLocalLocked() error {
	for _, statement := range state.statements {
		if isWriteStatement(statement.query) && replicaTableForWriteQuery(statement.query) == "" {
			state.active = false
			return errors.New("offline database transaction contains a write to an unmirrored table")
		}
	}
	local, err := state.replica.BeginWrite(state.ctx)
	if err != nil {
		state.active = false
		return err
	}
	for _, statement := range state.statements {
		if statement.returning {
			rows, queryErr := local.QueryContext(state.ctx, statement.query, statement.args...)
			if queryErr == nil && rows != nil {
				queryErr = rows.Close()
			}
			if queryErr != nil {
				_ = local.Rollback()
				state.active = false
				return queryErr
			}
			continue
		}
		if _, err := local.ExecContext(state.ctx, statement.query, statement.args...); err != nil {
			_ = local.Rollback()
			state.active = false
			return err
		}
	}
	state.local = local
	state.remote = nil
	return nil
}

func (state *instrumentedTransactionState) fallbackLocked(cause error) error {
	if state.replica == nil {
		return errors.New("remote transaction cannot fall back without a local mirror")
	}
	if state.remote != nil {
		_ = state.remote.Rollback()
		state.remote = nil
	}
	state.replica.setDegradedWithError(cause)
	return state.beginLocalLocked()
}

func (state *instrumentedTransactionState) Exec(ctx context.Context, query string, args []any, remote func() (driver.Result, error)) (driver.Result, error) {
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.active {
		return nil, errors.New("database transaction is not active")
	}
	write := isWriteStatement(query)
	if state.local != nil {
		if write && replicaTableForWriteQuery(query) == "" {
			return nil, errors.New("offline database transaction write does not target a mirrored table")
		}
		result, err := state.local.ExecContext(ctx, query, args...)
		return result, err
	}
	result, err := remote()
	if err == nil {
		if write {
			state.statements = append(state.statements, instrumentedTxStatement{query: query, args: cloneQueryArgs(args)})
		}
		return result, nil
	}
	if !isRemoteUnavailable(err) || !write {
		return nil, err
	}
	if replicaTableForWriteQuery(query) == "" {
		return nil, err
	}
	if fallbackErr := state.fallbackLocked(err); fallbackErr != nil {
		return nil, errors.Join(err, fallbackErr)
	}
	return state.local.ExecContext(ctx, query, args...)
}

func (state *instrumentedTransactionState) Query(ctx context.Context, query string, args []any, remote func() (driver.Rows, error)) (driver.Rows, error) {
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.active {
		return nil, errors.New("database transaction is not active")
	}
	write := isWriteStatement(query)
	if state.local != nil {
		if write && replicaTableForWriteQuery(query) == "" {
			return nil, errors.New("offline database transaction write does not target a mirrored table")
		}
		return state.local.QueryContext(ctx, query, args...)
	}
	rows, err := remote()
	if err == nil {
		if write {
			state.statements = append(state.statements, instrumentedTxStatement{query: query, args: cloneQueryArgs(args), returning: true})
		}
		return rows, nil
	}
	if !isRemoteUnavailable(err) {
		return nil, err
	}
	if write && replicaTableForWriteQuery(query) == "" {
		return nil, err
	}
	if fallbackErr := state.fallbackLocked(err); fallbackErr != nil {
		return nil, fallbackErr
	}
	if write {
		return state.local.QueryContext(ctx, query, args...)
	}
	return state.local.QueryContext(ctx, query, args...)
}

func (state *instrumentedTransactionState) Commit() error {
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.active {
		return errors.New("database transaction is not active")
	}
	if state.local != nil {
		err := state.local.Commit()
		state.active = false
		state.local = nil
		return err
	}
	err := state.remote.Commit()
	if err != nil && state.replica != nil && isRemoteUnavailable(err) {
		if fallbackErr := state.fallbackLocked(err); fallbackErr != nil {
			state.active = false
			return errors.Join(err, fallbackErr)
		}
		localErr := state.local.Commit()
		state.active = false
		state.local = nil
		return localErr
	}
	state.active = false
	if err == nil && state.replica != nil {
		seen := make(map[string]struct{})
		for _, statement := range state.statements {
			table := replicaTableForWriteQuery(statement.query)
			if table == "" {
				continue
			}
			if _, ok := seen[table]; ok {
				continue
			}
			seen[table] = struct{}{}
			if markErr := state.replica.MarkTableDirty(state.ctx, table); markErr != nil {
				state.replica.warn(markErr)
			}
		}
	}
	return err
}

func (state *instrumentedTransactionState) Rollback() error {
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.active {
		return errors.New("database transaction is not active")
	}
	var err error
	if state.local != nil {
		err = state.local.Rollback()
		state.local = nil
	} else if state.remote != nil {
		err = state.remote.Rollback()
		state.remote = nil
	}
	state.active = false
	return err
}

func cloneQueryArgs(args []any) []any {
	cloned := make([]any, len(args))
	for index, value := range args {
		if bytes, ok := value.([]byte); ok {
			cloned[index] = append([]byte(nil), bytes...)
		} else {
			cloned[index] = value
		}
	}
	return cloned
}

type instrumentedStmt struct {
	driver.Stmt
	query       string
	replica     *ReadReplica
	transaction *instrumentedTransactionState
}

func (s instrumentedStmt) Exec(args []driver.Value) (driver.Result, error) {
	transactional := s.transaction != nil && s.transaction.IsActive()
	if transactional {
		values := make([]any, len(args))
		for index, value := range args {
			values[index] = value
		}
		return s.transaction.Exec(context.Background(), s.query, values, func() (driver.Result, error) {
			//lint:ignore SA1019 Driver compatibility fallback for statements without StmtExecContext.
			return s.Stmt.Exec(args) //nolint:staticcheck
		})
	}
	if s.replica != nil && !transactional && s.replica.Syncing() {
		return nil, ErrDatabaseSyncing
	}
	if s.replica != nil && !transactional && s.replica.IsDegraded() {
		values := make([]any, len(args))
		for index, value := range args {
			values[index] = value
		}
		return s.replica.ApplyOfflineWrite(context.Background(), s.query, values)
	}
	started := time.Now()
	//lint:ignore SA1019 Legacy-driver fallback; the driver lacks StmtExecContext.
	result, err := s.Stmt.Exec(args) //nolint:staticcheck
	recordDatabaseOperation(s.query, started, err)
	if err != nil && s.replica != nil && !transactional && isRemoteUnavailable(err) {
		s.replica.setDegradedWithError(err)
		values := make([]any, len(args))
		for index, value := range args {
			values[index] = value
		}
		return s.replica.ApplyOfflineWrite(context.Background(), s.query, values)
	}
	if err == nil && s.replica != nil {
		if table := replicaTableForWriteQuery(s.query); table != "" {
			if markErr := s.replica.MarkTableDirty(context.Background(), table); markErr != nil {
				s.replica.warn(markErr)
			}
		}
	}
	return result, err
}

func (s instrumentedStmt) Query(args []driver.Value) (driver.Rows, error) {
	transactional := s.transaction != nil && s.transaction.IsActive()
	if transactional {
		values := make([]any, len(args))
		for index, value := range args {
			values[index] = value
		}
		return s.transaction.Query(context.Background(), s.query, values, func() (driver.Rows, error) {
			//lint:ignore SA1019 Driver compatibility fallback for statements without StmtQueryContext.
			return s.Stmt.Query(args) //nolint:staticcheck
		})
	}
	if s.replica != nil && !transactional && isWriteStatement(s.query) {
		if s.replica.Syncing() {
			return nil, ErrDatabaseSyncing
		}
		if s.replica.IsDegraded() {
			values := make([]any, len(args))
			for index, value := range args {
				values[index] = value
			}
			return s.replica.ApplyOfflineReturningWrite(context.Background(), s.query, values)
		}
	}
	started := time.Now()
	//lint:ignore SA1019 Legacy-driver fallback; the driver lacks StmtQueryContext.
	rows, err := s.Stmt.Query(args) //nolint:staticcheck
	recordDatabaseOperation(s.query, started, err)
	if err != nil && s.replica != nil && !transactional && isWriteStatement(s.query) && isRemoteUnavailable(err) {
		s.replica.setDegradedWithError(err)
		values := make([]any, len(args))
		for index, value := range args {
			values[index] = value
		}
		return s.replica.ApplyOfflineReturningWrite(context.Background(), s.query, values)
	}
	if err == nil && s.replica != nil && !transactional && isWriteStatement(s.query) {
		if table := replicaTableForWriteQuery(s.query); table != "" {
			if markErr := s.replica.MarkTableDirty(context.Background(), table); markErr != nil {
				s.replica.warn(markErr)
			}
		}
	}
	return rows, err
}

func (s instrumentedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	transactional := s.transaction != nil && s.transaction.IsActive()
	if transactional {
		return s.transaction.Exec(ctx, s.query, namedValues(args), func() (driver.Result, error) {
			statement, ok := s.Stmt.(driver.StmtExecContext)
			if !ok {
				return nil, driver.ErrSkip
			}
			return statement.ExecContext(ctx, args)
		})
	}
	if s.replica != nil && !transactional {
		if s.replica.Syncing() {
			return nil, ErrDatabaseSyncing
		}
		if s.replica.IsDegraded() {
			return s.replica.ApplyOfflineWrite(ctx, s.query, namedValues(args))
		}
	}
	if statement, ok := s.Stmt.(driver.StmtExecContext); ok {
		started := time.Now()
		result, err := statement.ExecContext(ctx, args)
		recordDatabaseOperation(s.query, started, err)
		if err != nil && s.replica != nil && !transactional && isRemoteUnavailable(err) {
			s.replica.setDegradedWithError(err)
			return s.replica.ApplyOfflineWrite(ctx, s.query, namedValues(args))
		}
		if err == nil && s.replica != nil {
			if table := replicaTableForWriteQuery(s.query); table != "" {
				if markErr := s.replica.MarkTableDirty(ctx, table); markErr != nil {
					s.replica.warn(markErr)
				}
			}
		}
		return result, err
	}
	return nil, driver.ErrSkip
}

func (s instrumentedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	transactional := s.transaction != nil && s.transaction.IsActive()
	if transactional {
		return s.transaction.Query(ctx, s.query, namedValues(args), func() (driver.Rows, error) {
			statement, ok := s.Stmt.(driver.StmtQueryContext)
			if !ok {
				return nil, driver.ErrSkip
			}
			return statement.QueryContext(ctx, args)
		})
	}
	if s.replica != nil && !transactional && isWriteStatement(s.query) {
		if s.replica.Syncing() {
			return nil, ErrDatabaseSyncing
		}
		if s.replica.IsDegraded() {
			return s.replica.ApplyOfflineReturningWrite(ctx, s.query, namedValues(args))
		}
	}
	if statement, ok := s.Stmt.(driver.StmtQueryContext); ok {
		started := time.Now()
		rows, err := statement.QueryContext(ctx, args)
		recordDatabaseOperation(s.query, started, err)
		if err != nil && s.replica != nil && !transactional && isWriteStatement(s.query) && isRemoteUnavailable(err) {
			s.replica.setDegradedWithError(err)
			return s.replica.ApplyOfflineReturningWrite(ctx, s.query, namedValues(args))
		}
		if err == nil && s.replica != nil && !transactional && isWriteStatement(s.query) {
			if table := replicaTableForWriteQuery(s.query); table != "" {
				if markErr := s.replica.MarkTableDirty(ctx, table); markErr != nil {
					s.replica.warn(markErr)
				}
			}
		}
		return rows, err
	}
	return nil, driver.ErrSkip
}

func recordDatabaseOperation(query string, started time.Time, err error) {
	operation, table := describeDatabaseQuery(query)
	duration := time.Since(started)
	errorType := ""
	if err != nil {
		errorType = classifyDatabaseError(err)
	}
	if appmode.DebugEnabled() && debugQueryLogging.Load() {
		slog.Debug("db query", "query", query, "operation", operation, "table", table, "duration_ms", duration.Milliseconds(), "error_type", errorType)
	}
	observerState.RLock()
	observer := observerState.observer
	observerState.RUnlock()
	if observer == nil {
		return
	}
	observer.ObserveDB(operation, table, duration, errorType)
}

func describeDatabaseQuery(query string) (string, string) {
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
	if len(fields) == 0 {
		return "other", "other"
	}
	operation := fields[0]
	if operation == "with" {
		for _, field := range fields[1:] {
			if field == "select" || field == "insert" || field == "update" || field == "delete" {
				operation = field
				break
			}
		}
	}
	if operation != "select" && operation != "insert" && operation != "update" && operation != "delete" {
		return "other", "other"
	}
	for index, field := range fields {
		if field != "from" && field != "into" && field != "update" && field != "table" {
			continue
		}
		if index+1 >= len(fields) {
			continue
		}
		table := strings.Trim(fields[index+1], "`\"[]();,")
		if separator := strings.LastIndex(table, "."); separator >= 0 {
			table = table[separator+1:]
		}
		if table != "" {
			return operation, table
		}
	}
	return operation, "other"
}

func classifyDatabaseError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || strings.Contains(strings.ToLower(err.Error()), "timeout") {
		return "timeout"
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "constraint") {
		return "constraint"
	}
	if strings.Contains(message, "unique") || strings.Contains(message, "duplicate") {
		return "duplicate"
	}
	if strings.Contains(message, "connection") || strings.Contains(message, "closed") {
		return "connection"
	}
	return "other"
}

func init() {
	sql.Register("countries-sqlite-instrumented", &instrumentedDriver{base: &sqlite.Driver{}})
}
