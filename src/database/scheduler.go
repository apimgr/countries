package database

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/apimgr/countries/src/scheduler"
)

// SchedulerStore persists scheduled task state and bounded execution history.
type SchedulerStore struct {
	db *sql.DB
}

// NewSchedulerStore binds scheduler persistence to the server database.
func NewSchedulerStore(db *sql.DB) *SchedulerStore {
	return &SchedulerStore{db: db}
}

func (s *SchedulerStore) LoadTasks(ctx context.Context) (tasks []scheduler.Task, resultErr error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, enabled, schedule, last_run, next_run, last_status, last_error, run_count, fail_count, locked_by, locked_at FROM scheduler_tasks`)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			resultErr = errors.Join(resultErr, closeErr)
		}
	}()
	tasks = make([]scheduler.Task, 0)
	for rows.Next() {
		var task scheduler.Task
		var enabled int
		var lastRun, nextRun sql.NullInt64
		var lastStatus, lastError sql.NullString
		var lockedBy sql.NullString
		var lockedAt sql.NullInt64
		if err := rows.Scan(&task.ID, &task.Name, &enabled, &task.Schedule, &lastRun, &nextRun, &lastStatus, &lastError, &task.RunCount, &task.FailCount, &lockedBy, &lockedAt); err != nil {
			return nil, err
		}
		task.Enabled = enabled != 0
		if lastRun.Valid {
			task.LastRun = time.Unix(lastRun.Int64, 0)
		}
		if nextRun.Valid {
			task.NextRun = time.Unix(nextRun.Int64, 0)
		}
		if lastStatus.Valid {
			task.LastStatus = lastStatus.String
		}
		if lastError.Valid {
			task.LastError = lastError.String
		}
		if lockedBy.Valid {
			task.LockedBy = lockedBy.String
		}
		if lockedAt.Valid {
			task.LockedAt = time.Unix(lockedAt.Int64, 0)
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

func (s *SchedulerStore) SaveTask(ctx context.Context, task scheduler.Task) error {
	var lastRun, nextRun interface{}
	if !task.LastRun.IsZero() {
		lastRun = task.LastRun.Unix()
	}
	if !task.NextRun.IsZero() {
		nextRun = task.NextRun.Unix()
	}
	return Write(ctx, s.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO scheduler_tasks (id, name, enabled, schedule, last_run, next_run, last_status, last_error, run_count, fail_count, locked_by, locked_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL) ON CONFLICT(id) DO UPDATE SET name=excluded.name, enabled=excluded.enabled, schedule=excluded.schedule, last_run=excluded.last_run, next_run=excluded.next_run, last_status=excluded.last_status, last_error=excluded.last_error, run_count=excluded.run_count, fail_count=excluded.fail_count`, task.ID, task.Name, boolToInt(task.Enabled), task.Schedule, lastRun, nextRun, nullString(task.LastStatus), nullString(task.LastError), task.RunCount, task.FailCount)
		return err
	})
}

// AcquireTask atomically takes a free or expired task lease. Stale running
// rows become interrupted as part of the same update that takes over the lock.
func (s *SchedulerStore) AcquireTask(ctx context.Context, taskID, holder string, now time.Time, lease time.Duration) (bool, error) {
	if taskID == "" || holder == "" || lease <= 0 {
		return false, errors.New("scheduler task, lock holder, and positive lease are required")
	}
	seconds := int64(lease / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	result, err := s.db.ExecContext(ctx, `UPDATE scheduler_tasks SET locked_by = ?, locked_at = ?, last_status = CASE WHEN last_status = 'running' AND locked_by IS NOT NULL AND locked_at < ? - ? THEN 'interrupted' ELSE last_status END WHERE id = ? AND (locked_by IS NULL OR locked_at < ? - ?)`, holder, now.Unix(), now.Unix(), seconds, taskID, now.Unix(), seconds)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

// ReleaseTask persists task state and clears its lease in the same transaction.
// A task that has lost its lease cannot overwrite the newer holder's state.
func (s *SchedulerStore) ReleaseTask(ctx context.Context, task scheduler.Task, holder string, lockedAt time.Time) (bool, error) {
	var lastRun, nextRun any
	if !task.LastRun.IsZero() {
		lastRun = task.LastRun.Unix()
	}
	if !task.NextRun.IsZero() {
		nextRun = task.NextRun.Unix()
	}
	changed := false
	err := Write(ctx, s.db, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE scheduler_tasks SET name = ?, enabled = ?, schedule = ?, last_run = ?, next_run = ?, last_status = ?, last_error = ?, run_count = ?, fail_count = ?, locked_by = NULL, locked_at = NULL WHERE id = ? AND ((locked_by = ? AND locked_at = ?) OR (locked_by IS NULL AND locked_at IS NULL AND ? = '' AND ? = 1))`, task.Name, boolToInt(task.Enabled), task.Schedule, lastRun, nextRun, nullString(task.LastStatus), nullString(task.LastError), task.RunCount, task.FailCount, task.ID, holder, lockedAt.Unix(), holder, boolToInt(lockedAt.IsZero()))
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		changed = count == 1
		return err
	})
	return changed, err
}

func (s *SchedulerStore) RecordRun(ctx context.Context, record scheduler.RunRecord) error {
	var finishedAt interface{}
	if !record.FinishedAt.IsZero() {
		finishedAt = record.FinishedAt.Unix()
	}
	var message interface{}
	if record.Error != "" {
		message = record.Error
	}
	return Write(ctx, s.db, func(transaction *sql.Tx) error {
		if _, err := transaction.ExecContext(ctx, `INSERT INTO scheduler_history (task_id, started_at, finished_at, status, error, duration_ms) VALUES (?, ?, ?, ?, ?, ?)`, record.TaskID, record.StartedAt.Unix(), finishedAt, record.Status, message, record.Duration.Milliseconds()); err != nil {
			return err
		}
		_, err := transaction.ExecContext(ctx, `DELETE FROM scheduler_history WHERE task_id = ? AND id NOT IN (SELECT id FROM scheduler_history WHERE task_id = ? ORDER BY started_at DESC, id DESC LIMIT 100)`, record.TaskID, record.TaskID)
		return err
	})
}

// LoadHistory returns the most recent persisted executions for one task.
func (s *SchedulerStore) LoadHistory(ctx context.Context, taskID string) (records []scheduler.RunRecord, resultErr error) {
	if taskID == "" {
		return nil, errors.New("scheduler task id is required")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT task_id, started_at, finished_at, status, error, duration_ms FROM scheduler_history WHERE task_id = ? ORDER BY started_at DESC, id DESC LIMIT 100`, taskID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			resultErr = errors.Join(resultErr, closeErr)
		}
	}()
	records = make([]scheduler.RunRecord, 0)
	for rows.Next() {
		var record scheduler.RunRecord
		var startedAt int64
		var finishedAt sql.NullInt64
		var message sql.NullString
		var durationMS sql.NullInt64
		if err := rows.Scan(&record.TaskID, &startedAt, &finishedAt, &record.Status, &message, &durationMS); err != nil {
			return nil, err
		}
		record.StartedAt = time.Unix(startedAt, 0)
		if finishedAt.Valid {
			record.FinishedAt = time.Unix(finishedAt.Int64, 0)
		}
		if message.Valid {
			record.Error = message.String
		}
		if durationMS.Valid {
			record.Duration = time.Duration(durationMS.Int64) * time.Millisecond
		}
		records = append(records, record)
	}
	return records, rows.Err()
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func nullString(value string) interface{} {
	if value == "" {
		return nil
	}
	return value
}
