package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/apimgr/countries/src/testutil"

	"github.com/apimgr/countries/src/scheduler"
)

type recordingDatabaseMetrics struct {
	operations []string
}

func (m *recordingDatabaseMetrics) ObserveDB(operation, table string, _ time.Duration, _ string) {
	m.operations = append(m.operations, operation+":"+table)
}

func TestSchedulerStorePersistsTaskAndBoundsHistory(t *testing.T) {
	db, err := Open(filepath.Join(testutil.TempDir(t), "server.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	store := NewSchedulerStore(db)
	task := scheduler.Task{ID: "geoip_update", Name: "GeoIP database update", Schedule: "0 3 * * 0", Enabled: true, LastRun: time.Unix(100, 0), NextRun: time.Unix(200, 0), LastStatus: scheduler.StatusSuccess, RunCount: 1}
	if err := store.SaveTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.LoadTasks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 || loaded[0].ID != task.ID || loaded[0].Schedule != task.Schedule || !loaded[0].LastRun.Equal(task.LastRun) || loaded[0].LastStatus != scheduler.StatusSuccess {
		t.Fatalf("loaded tasks = %+v, want persisted task %+v", loaded, task)
	}
	for run := 0; run < 105; run++ {
		started := time.Unix(int64(run+1), 0)
		if err := store.RecordRun(context.Background(), scheduler.RunRecord{TaskID: task.ID, StartedAt: started, FinishedAt: started.Add(time.Second), Status: scheduler.StatusSuccess, Duration: time.Second}); err != nil {
			t.Fatal(err)
		}
	}
	var historyCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM scheduler_history WHERE task_id = ?`, task.ID).Scan(&historyCount); err != nil {
		t.Fatal(err)
	}
	if historyCount != 100 {
		t.Fatalf("history count = %d, want 100", historyCount)
	}
	history, err := store.LoadHistory(context.Background(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 100 || history[0].StartedAt.Unix() != 105 || history[len(history)-1].StartedAt.Unix() != 6 {
		t.Fatalf("loaded scheduler history = %d records (%v to %v), want newest 100 in descending order", len(history), history[0].StartedAt, history[len(history)-1].StartedAt)
	}
}

func TestSchedulerStoreSerializesTaskRunsWithExpiringLocks(t *testing.T) {
	db, err := Open(filepath.Join(testutil.TempDir(t), "scheduler-locks.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	store := NewSchedulerStore(db)
	ctx := context.Background()
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	task := scheduler.Task{ID: "backup_daily", Name: "Daily backup", Schedule: "0 2 * * *", Enabled: true, LastStatus: scheduler.StatusRunning, LastRun: now.Add(-20 * time.Minute)}
	if err := store.SaveTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	acquired, err := store.AcquireTask(ctx, task.ID, "node-a", now, 10*time.Minute)
	if err != nil || !acquired {
		t.Fatalf("AcquireTask(first) = %t, %v; want acquired", acquired, err)
	}
	acquired, err = store.AcquireTask(ctx, task.ID, "node-b", now.Add(time.Minute), 10*time.Minute)
	if err != nil || acquired {
		t.Fatalf("AcquireTask(live lease) = %t, %v; want not acquired", acquired, err)
	}
	acquired, err = store.AcquireTask(ctx, task.ID, "node-b", now.Add(11*time.Minute), 10*time.Minute)
	if err != nil || !acquired {
		t.Fatalf("AcquireTask(expired lease) = %t, %v; want acquired", acquired, err)
	}
	var holder, status string
	var lockedAt int64
	if err := db.QueryRowContext(ctx, `SELECT locked_by, locked_at, last_status FROM scheduler_tasks WHERE id = ?`, task.ID).Scan(&holder, &lockedAt, &status); err != nil {
		t.Fatal(err)
	}
	if holder != "node-b" || lockedAt != now.Add(11*time.Minute).Unix() || status != scheduler.StatusInterrupted {
		t.Fatalf("expired lock takeover = holder %q at %d status %q", holder, lockedAt, status)
	}
	released, err := store.ReleaseTask(ctx, scheduler.Task{ID: task.ID, Name: task.Name, Schedule: task.Schedule, Enabled: true, LastStatus: scheduler.StatusSuccess}, "node-a", now)
	if err != nil {
		t.Fatal(err)
	}
	if released {
		t.Fatal("ReleaseTask(node-a) = true after another node took the lock")
	}
	if err := db.QueryRowContext(ctx, `SELECT locked_by FROM scheduler_tasks WHERE id = ?`, task.ID).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	if holder != "node-b" {
		t.Fatalf("old holder release changed current lock to %q", holder)
	}
	released, err = store.ReleaseTask(ctx, scheduler.Task{ID: task.ID, Name: task.Name, Schedule: task.Schedule, Enabled: true, LastStatus: scheduler.StatusSuccess}, "node-b", now.Add(11*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if !released {
		t.Fatal("ReleaseTask(node-b) = false, want released")
	}
	var releasedHolder sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT locked_by FROM scheduler_tasks WHERE id = ?`, task.ID).Scan(&releasedHolder); err != nil {
		t.Fatal(err)
	}
	if releasedHolder.Valid {
		t.Fatalf("lock holder after release = %q, want NULL", releasedHolder.String)
	}
}

func TestSchedulerStoreFencesExpiredLeaseForSameHolder(t *testing.T) {
	db, err := Open(filepath.Join(testutil.TempDir(t), "scheduler-same-holder.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	store := NewSchedulerStore(db)
	ctx := context.Background()
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	task := scheduler.Task{ID: "backup_daily", Name: "Daily backup", Schedule: "0 2 * * *", Enabled: true}
	if err := store.SaveTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	acquired, err := store.AcquireTask(ctx, task.ID, "same-node", now, 10*time.Minute)
	if err != nil || !acquired {
		t.Fatalf("AcquireTask(first) = %t, %v; want acquired", acquired, err)
	}
	newLockAt := now.Add(11 * time.Minute)
	acquired, err = store.AcquireTask(ctx, task.ID, "same-node", newLockAt, 10*time.Minute)
	if err != nil || !acquired {
		t.Fatalf("AcquireTask(after expired lease) = %t, %v; want acquired", acquired, err)
	}
	released, err := store.ReleaseTask(ctx, scheduler.Task{ID: task.ID, Name: task.Name, Schedule: task.Schedule, Enabled: true, LastStatus: scheduler.StatusSuccess}, "same-node", now)
	if err != nil {
		t.Fatal(err)
	}
	if released {
		t.Fatal("old same-holder run released the newer lease")
	}
	var holder string
	var lockedAt int64
	if err := db.QueryRowContext(ctx, "SELECT locked_by, locked_at FROM scheduler_tasks WHERE id = ?", task.ID).Scan(&holder, &lockedAt); err != nil {
		t.Fatal(err)
	}
	if holder != "same-node" || lockedAt != newLockAt.Unix() {
		t.Fatalf("stale release changed current lease to %q at %d", holder, lockedAt)
	}
	released, err = store.ReleaseTask(ctx, scheduler.Task{ID: task.ID, Name: task.Name, Schedule: task.Schedule, Enabled: true, LastStatus: scheduler.StatusSuccess}, "same-node", newLockAt)
	if err != nil || !released {
		t.Fatalf("ReleaseTask(current lease) = %t, %v; want released", released, err)
	}
}

func TestInstrumentedSQLiteReportsQueriesToMetrics(t *testing.T) {
	db, err := Open(filepath.Join(testutil.TempDir(t), "metrics.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	observer := &recordingDatabaseMetrics{}
	SetMetricsObserver(observer)
	defer SetMetricsObserver(nil)
	if _, err := db.Exec(`CREATE TABLE metric_test (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO metric_test (id) VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM metric_test`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}
	seenInsert, seenSelect := false, false
	for _, operation := range observer.operations {
		seenInsert = seenInsert || operation == "insert:metric_test"
		seenSelect = seenSelect || operation == "select:metric_test"
	}
	if !seenInsert || !seenSelect {
		t.Fatalf("observed operations = %v, want insert/select for metric_test", observer.operations)
	}
}
