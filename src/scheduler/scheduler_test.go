package scheduler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type memoryStore struct {
	mu      sync.Mutex
	tasks   map[string]Task
	entries []RunRecord
}

func (m *memoryStore) LoadTasks(context.Context) ([]Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tasks := make([]Task, 0, len(m.tasks))
	for _, task := range m.tasks {
		tasks = append(tasks, task)
	}
	return tasks, nil
}

func (m *memoryStore) SaveTask(_ context.Context, task Task) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tasks == nil {
		m.tasks = make(map[string]Task)
	}
	task.Func = nil
	m.tasks[task.ID] = task
	return nil
}

func (m *memoryStore) AcquireTask(_ context.Context, id, holder string, now time.Time, lease time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	task, exists := m.tasks[id]
	if !exists || task.LockedBy != "" && task.LockedAt.Add(lease).After(now) {
		return false, nil
	}
	if task.LockedBy != "" && task.LastStatus == StatusRunning {
		task.LastStatus = StatusInterrupted
	}
	task.LockedBy = holder
	task.LockedAt = now
	m.tasks[id] = task
	return true, nil
}

func (m *memoryStore) ReleaseTask(_ context.Context, task Task, holder string, lockedAt time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	current, exists := m.tasks[task.ID]
	if !exists || current.LockedBy != holder || !current.LockedAt.Equal(lockedAt) {
		return false, nil
	}
	task.Func = nil
	task.LockedBy = ""
	task.LockedAt = time.Time{}
	m.tasks[task.ID] = task
	return true, nil
}

func (m *memoryStore) RecordRun(_ context.Context, record RunRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries = append(m.entries, record)
	return nil
}

func TestRegisterValidatesTaskAndSchedule(t *testing.T) {
	s := New()
	if err := s.Register(Task{Name: "missing-id", Schedule: "@daily", Func: func(context.Context) error { return nil }}); err != nil {
		t.Fatalf("Register() should derive id from name: %v", err)
	}
	if err := s.Register(Task{ID: "invalid", Name: "invalid", Schedule: "not a schedule", Func: func(context.Context) error { return nil }}); err == nil {
		t.Fatal("Register() accepted an invalid schedule")
	}
	if err := s.Register(Task{ID: "empty-fn", Name: "empty-fn", Schedule: "@daily"}); err == nil {
		t.Fatal("Register() accepted a nil task function")
	}
}

func TestNodeLockHoldersAreUniquePerSchedulerInstance(t *testing.T) {
	first := NewWithOptions(Options{NodeID: "node-a"})
	second := NewWithOptions(Options{NodeID: "node-a"})
	if first.options.NodeID != second.options.NodeID {
		t.Fatalf("node IDs differ: %q and %q", first.options.NodeID, second.options.NodeID)
	}
	if first.lockHolder == second.lockHolder {
		t.Fatalf("server lock holders are not unique: %q", first.lockHolder)
	}
	pid, ok := nodeLockPID(first.lockHolder, "node-a")
	if !ok || pid != os.Getpid() {
		t.Fatalf("nodeLockPID(%q) = (%d, %t), want current process", first.lockHolder, pid, ok)
	}
}

func TestUpdateConfigurationAppliesTimezoneAndTaskSettings(t *testing.T) {
	scheduler := NewWithOptions(Options{Timezone: "UTC", CatchUpWindow: time.Hour, RetryDelay: time.Minute})
	called := false
	if err := scheduler.Register(Task{
		ID: "sample", Name: "sample", Schedule: "@daily", Enabled: true,
		Func: func(context.Context) error { called = true; return nil },
	}); err != nil {
		t.Fatal(err)
	}
	if err := scheduler.UpdateConfiguration("Europe/Paris", 2*time.Hour, map[string]TaskConfiguration{
		"sample": {Enabled: false, Schedule: "@hourly", RetryOnFail: true, RetryDelay: 2 * time.Minute, Timeout: 3 * time.Minute},
	}); err != nil {
		t.Fatalf("UpdateConfiguration() error = %v", err)
	}
	tasks := scheduler.GetTasks()
	if len(tasks) != 1 || tasks[0].Enabled || tasks[0].Schedule != "@hourly" || !tasks[0].RetryOnFail || tasks[0].RetryDelay != 2*time.Minute || tasks[0].Timeout != 3*time.Minute {
		t.Fatalf("updated task = %+v", tasks)
	}
	scheduler.mu.RLock()
	location, catchUpWindow, taskFunc := scheduler.location, scheduler.options.CatchUpWindow, scheduler.findTask("sample").Func
	scheduler.mu.RUnlock()
	if location.String() != "Europe/Paris" || catchUpWindow != 2*time.Hour || taskFunc == nil {
		t.Fatalf("updated scheduler timezone=%v catch-up=%s task function present=%t", location, catchUpWindow, taskFunc != nil)
	}
	if err := taskFunc(context.Background()); err != nil || !called {
		t.Fatalf("existing task function was not preserved: called=%t error=%v", called, err)
	}
	if err := scheduler.UpdateConfiguration("UTC", time.Hour, map[string]TaskConfiguration{"sample": {Schedule: "invalid"}}); err == nil {
		t.Fatal("UpdateConfiguration() accepted an invalid schedule")
	}
	scheduler.mu.RLock()
	defer scheduler.mu.RUnlock()
	if scheduler.location.String() != "Europe/Paris" {
		t.Fatalf("invalid update changed timezone to %q", scheduler.location)
	}
}

func TestRunNowAppliesConfiguredTaskTimeout(t *testing.T) {
	s := New()
	if err := s.Register(Task{
		ID: "timeout", Name: "timeout", Schedule: "@daily", Enabled: true, Timeout: 10 * time.Millisecond,
		Func: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		},
	}); err != nil {
		t.Fatal(err)
	}
	err := s.RunNow("timeout")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunNow() error = %v, want context deadline exceeded", err)
	}
	if got := s.GetTasks()[0].LastStatus; got != StatusFailed {
		t.Fatalf("timed-out task status = %q, want failed", got)
	}
}

func TestDefaultTaskTimeoutTracksScheduleGap(t *testing.T) {
	now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		schedule string
		want     time.Duration
	}{
		{schedule: "@every 30s", want: 15 * time.Second},
		{schedule: "@every 1s", want: 10 * time.Second},
		{schedule: "@every 3h", want: time.Hour},
		{schedule: "@daily", want: time.Hour},
	} {
		if got := defaultTaskTimeout(tc.schedule, now, time.UTC); got != tc.want {
			t.Errorf("defaultTaskTimeout(%q) = %s, want %s", tc.schedule, got, tc.want)
		}
	}
}

func TestTaskCallbacksRecordEveryAttemptAndNotifyOnlyAfterRetries(t *testing.T) {
	attempts := 0
	results := 0
	s := NewWithOptions(Options{
		OnTaskAttempt: func(Task, error) { attempts++ },
		OnTaskResult:  func(Task, error) { results++ },
	})
	if err := s.Register(Task{
		ID: "retry", Name: "retry", Schedule: "@hourly", Enabled: true,
		RetryOnFail: true, MaxRetries: 1, Func: func(context.Context) error { return errors.New("temporary") },
	}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s.mu.Lock()
		current := s.tasks["retry"]
		current.running = true
		current.startedAt = time.Now()
		task := *current
		s.mu.Unlock()
		s.execute(task)
	}
	if attempts != 2 || results != 1 {
		t.Fatalf("attempt callbacks = %d, terminal result callbacks = %d; want 2 and 1", attempts, results)
	}
}

func TestRunNowWithHolderSerializesCLIAndServerRuns(t *testing.T) {
	store := &memoryStore{}
	started := make(chan struct{}, 1)
	finish := make(chan struct{})
	taskFn := func(context.Context) error {
		started <- struct{}{}
		<-finish
		return nil
	}
	server := NewWithOptions(Options{Store: store, NodeID: "node-a"})
	cli := NewWithOptions(Options{Store: store, NodeID: "node-b"})
	for _, instance := range []*Scheduler{server, cli} {
		if err := instance.Register(Task{ID: "backup_daily", Name: "Daily backup", Schedule: "@daily", Enabled: true, Func: taskFn}); err != nil {
			t.Fatal(err)
		}
		if err := instance.Restore(context.Background()); err != nil {
			t.Fatalf("Restore() error = %v", err)
		}
	}
	finished := make(chan error, 1)
	go func() { finished <- server.RunNowWithHolder("backup_daily", "cli:1234") }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("CLI task did not start")
	}
	if err := cli.RunNow("backup_daily"); err == nil {
		t.Fatal("second node ran a task while the CLI lock was held")
	}
	close(finish)
	if err := <-finished; err != nil {
		t.Fatalf("first task run error = %v", err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.tasks["backup_daily"].LockedBy != "" {
		t.Fatalf("task lock after completion = %q, want released", store.tasks["backup_daily"].LockedBy)
	}
}

func TestNextTimeCronAndAliases(t *testing.T) {
	location := time.UTC
	base := time.Date(2026, time.January, 1, 1, 30, 0, 0, location)
	cases := []struct {
		schedule string
		want     time.Time
	}{
		{"0 2 * * *", time.Date(2026, time.January, 1, 2, 0, 0, 0, location)},
		{"@hourly", time.Date(2026, time.January, 1, 2, 0, 0, 0, location)},
		{"0 0 * * 0", time.Date(2026, time.January, 4, 0, 0, 0, 0, location)},
		{"0 0 * jan sun", time.Date(2026, time.January, 4, 0, 0, 0, 0, location)},
		{"0 0 1 * *", time.Date(2026, time.February, 1, 0, 0, 0, 0, location)},
	}
	for _, test := range cases {
		got, err := NextTime(test.schedule, base, location)
		if err != nil {
			t.Errorf("NextTime(%q) error: %v", test.schedule, err)
			continue
		}
		if !got.Equal(test.want) {
			t.Errorf("NextTime(%q) = %s, want %s", test.schedule, got, test.want)
		}
	}
}

func TestNextTimeEveryAndInvalid(t *testing.T) {
	base := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	got, err := NextTime("@every 5m", base, time.UTC)
	if err != nil || !got.Equal(base.Add(5*time.Minute)) {
		t.Fatalf("NextTime(@every 5m) = %v, %v", got, err)
	}
	for _, schedule := range []string{"@every 0s", "* * *", "60 * * * *", "x * * * *"} {
		if _, err := NextTime(schedule, base, time.UTC); err == nil {
			t.Errorf("NextTime(%q) unexpectedly succeeded", schedule)
		}
	}
}

func TestRunNowRecordsResultAndState(t *testing.T) {
	store := &memoryStore{}
	s := NewWithOptions(Options{Store: store})
	wantErr := errors.New("task failed")
	if err := s.Register(Task{ID: "sample", Name: "sample", Schedule: "@hourly", Enabled: true, Func: func(context.Context) error { return wantErr }}); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(context.Background()); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	before := time.Now()
	if err := s.RunNow("sample"); !errors.Is(err, wantErr) {
		t.Fatalf("RunNow() error = %v, want %v", err, wantErr)
	}
	tasks := s.GetTasks()
	if len(tasks) != 1 || tasks[0].LastStatus != StatusFailed || tasks[0].LastError != wantErr.Error() || tasks[0].FailCount != 1 || tasks[0].LastRun.Before(before) {
		t.Fatalf("task state after failed run = %+v", tasks)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.entries) != 1 || store.entries[0].Status != StatusFailed || store.entries[0].TaskID != "sample" {
		t.Fatalf("run history = %+v", store.entries)
	}
}

func TestRunNowCatchesPanicAndUnknownTask(t *testing.T) {
	s := New()
	if err := s.Register(Task{ID: "panic", Name: "panic", Schedule: "@hourly", Enabled: true, Func: func(context.Context) error { panic("boom") }}); err != nil {
		t.Fatal(err)
	}
	if err := s.RunNow("panic"); err == nil || err.Error() != "task panicked: boom" {
		t.Fatalf("RunNow() panic error = %v", err)
	}
	if err := s.RunNow("unknown"); err == nil {
		t.Fatal("RunNow() for an unknown task should return an error")
	}
	if got := s.GetTasks()[0].LastStatus; got != StatusFailed {
		t.Fatalf("panic status = %q, want %q", got, StatusFailed)
	}
}

func TestPanickingTaskDoesNotStopSchedulerLoop(t *testing.T) {
	s := NewWithOptions(Options{CheckInterval: time.Millisecond})
	var attempts atomic.Int32
	if err := s.Register(Task{
		ID: "panic-once", Name: "panic-once", Schedule: "@every 1s", Enabled: true,
		NextRun: time.Now().Add(-time.Second),
		Func: func(context.Context) error {
			if attempts.Add(1) == 1 {
				panic("first attempt")
			}
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	s.Start()
	deadline := time.Now().Add(2500 * time.Millisecond)
	for time.Now().Before(deadline) {
		tasks := s.GetTasks()
		if len(tasks) == 1 && tasks[0].RunCount > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	tasks := s.GetTasks()
	if len(tasks) != 1 || tasks[0].FailCount != 1 || tasks[0].RunCount == 0 || attempts.Load() < 2 {
		t.Fatalf("task state after panic and recovery = %+v, attempts=%d", tasks, attempts.Load())
	}
}

func TestRestoreUsesStoredStateForRegisteredTasks(t *testing.T) {
	store := &memoryStore{tasks: map[string]Task{
		"known":   {ID: "known", Enabled: false, LastStatus: StatusSuccess, LastRun: time.Unix(10, 0), NextRun: time.Unix(20, 0), RunCount: 7},
		"unknown": {ID: "unknown", Enabled: true},
	}}
	s := NewWithOptions(Options{Store: store})
	if err := s.Register(Task{ID: "known", Name: "known", Schedule: "@daily", Enabled: true, Func: func(context.Context) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	tasks := s.GetTasks()
	if len(tasks) != 1 || tasks[0].Enabled || tasks[0].RunCount != 7 || tasks[0].LastStatus != StatusSuccess {
		t.Fatalf("restored tasks = %+v", tasks)
	}
}

func TestRestoreNormalizesUnknownStatusToInterrupted(t *testing.T) {
	store := &memoryStore{tasks: map[string]Task{
		"legacy": {ID: "legacy", Enabled: true, Schedule: "@every 1h", LastStatus: "complete", LastError: "preserved", FailCount: 3},
	}}
	s := NewWithOptions(Options{Store: store})
	if err := s.Register(Task{ID: "legacy", Name: "legacy", Schedule: "@every 1h", Enabled: true, Func: func(context.Context) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(context.Background()); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	state := s.GetTasks()[0]
	if state.LastStatus != StatusInterrupted || state.LastError != "preserved" || state.FailCount != 3 || state.NextRun.After(time.Now()) {
		t.Fatalf("normalized legacy state = %+v", state)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if stored := store.tasks["legacy"]; stored.LastStatus != StatusInterrupted || stored.LastError != "preserved" || stored.FailCount != 3 {
		t.Fatalf("persisted normalized state = %+v", stored)
	}
}

func TestRestoreLeavesUnknownStatusHeldByLiveRemoteNodeUntouched(t *testing.T) {
	lockedAt := time.Now()
	store := &memoryStore{tasks: map[string]Task{
		"legacy": {ID: "legacy", Enabled: true, Schedule: "@every 1h", LastStatus: "complete", LastError: "preserved", LockedBy: "node-b", LockedAt: lockedAt},
	}}
	s := NewWithOptions(Options{Store: store, NodeID: "node-a", ProcessAlive: func(int) bool { return true }})
	if err := s.Register(Task{ID: "legacy", Name: "legacy", Schedule: "@every 1h", Enabled: true, Func: func(context.Context) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(context.Background()); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	state := s.GetTasks()[0]
	if state.LastStatus != "complete" || state.LastError != "preserved" || state.LockedBy != "node-b" {
		t.Fatalf("live remote legacy state = %+v", state)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if stored := store.tasks["legacy"]; stored.LastStatus != "complete" || stored.LockedBy != "node-b" || len(store.entries) != 0 {
		t.Fatalf("restore changed live remote legacy state: task=%+v history=%+v", stored, store.entries)
	}
}

func TestRestoreMarksRunningTaskInterruptedAndRetriesImmediately(t *testing.T) {
	store := &memoryStore{tasks: map[string]Task{
		"running": {ID: "running", Enabled: true, Schedule: "@every 1h", LastStatus: StatusRunning, LastError: "previous failure", LastRun: time.Now().Add(-time.Minute), FailCount: 4},
	}}
	s := NewWithOptions(Options{Store: store})
	if err := s.Register(Task{ID: "running", Name: "running", Schedule: "@every 1h", Enabled: true, Func: func(context.Context) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(context.Background()); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	state := s.GetTasks()[0]
	if state.LastStatus != StatusInterrupted || state.LastError != "previous failure" || state.FailCount != 4 || state.NextRun.After(time.Now()) {
		t.Fatalf("recovered interrupted state = %+v", state)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.entries) != 1 || store.entries[0].Status != StatusInterrupted || store.entries[0].Error != "" {
		t.Fatalf("recovered interrupted history = %+v", store.entries)
	}
}

func TestRestoreLeavesAnotherLiveNodesTaskLocked(t *testing.T) {
	lockedAt := time.Now()
	store := &memoryStore{tasks: map[string]Task{
		"running": {ID: "running", Name: "running", Enabled: true, Schedule: "@every 1h", LastStatus: StatusRunning, LastError: "preserved", LastRun: lockedAt, LockedBy: "node-b", LockedAt: lockedAt},
	}}
	s := NewWithOptions(Options{Store: store, NodeID: "node-a", ProcessAlive: func(int) bool { return true }})
	if err := s.Register(Task{ID: "running", Name: "running", Schedule: "@every 1h", Enabled: true, Func: func(context.Context) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(context.Background()); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	state := s.GetTasks()[0]
	if state.LastStatus != StatusRunning || state.LastError != "preserved" || state.LockedBy != "node-b" {
		t.Fatalf("live remote task state = %+v", state)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.entries) != 0 || store.tasks["running"].LockedBy != "node-b" {
		t.Fatalf("restore changed other node's lock or history: task=%+v history=%+v", store.tasks["running"], store.entries)
	}
}

func TestRestoreLeavesSameNodeLiveProcessTaskLocked(t *testing.T) {
	lockedAt := time.Now()
	store := &memoryStore{tasks: map[string]Task{
		"running": {ID: "running", Name: "running", Enabled: true, Schedule: "@every 1h", LastStatus: StatusRunning, LastError: "preserved", LastRun: lockedAt, LockedBy: "node-a:4321:instance-token", LockedAt: lockedAt},
	}}
	s := NewWithOptions(Options{Store: store, NodeID: "node-a", ProcessAlive: func(pid int) bool { return pid == 4321 }})
	if err := s.Register(Task{ID: "running", Name: "running", Schedule: "@every 1h", Enabled: true, Func: func(context.Context) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(context.Background()); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	state := s.GetTasks()[0]
	if state.LastStatus != StatusRunning || state.LastError != "preserved" || state.LockedBy != "node-a:4321:instance-token" {
		t.Fatalf("same-node live task state = %+v", state)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.entries) != 0 || store.tasks["running"].LockedBy != "node-a:4321:instance-token" {
		t.Fatalf("restore changed same-node live lock or history: task=%+v history=%+v", store.tasks["running"], store.entries)
	}
}

func TestRestoreRecoversDeadNodeProcess(t *testing.T) {
	lockedAt := time.Now()
	store := &memoryStore{tasks: map[string]Task{
		"running": {ID: "running", Name: "running", Enabled: true, Schedule: "@every 1h", LastStatus: StatusRunning, LastError: "preserved", LastRun: lockedAt, LockedBy: "node-a:4321:instance-token", LockedAt: lockedAt},
	}}
	s := NewWithOptions(Options{Store: store, NodeID: "node-a", ProcessAlive: func(int) bool { return false }})
	if err := s.Register(Task{ID: "running", Name: "running", Schedule: "@every 1h", Enabled: true, Func: func(context.Context) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(context.Background()); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	state := s.GetTasks()[0]
	if state.LastStatus != StatusInterrupted || state.LastError != "preserved" || state.FailCount != 0 {
		t.Fatalf("dead node process recovery = %+v", state)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.tasks["running"].LockedBy != "" || len(store.entries) != 1 || store.entries[0].Status != StatusInterrupted {
		t.Fatalf("dead node lock recovery = task %+v history %+v", store.tasks["running"], store.entries)
	}
}

func TestRestoreRecoversDeadCLIHolder(t *testing.T) {
	started := time.Now().Add(-time.Minute)
	store := &memoryStore{tasks: map[string]Task{
		"running": {ID: "running", Name: "running", Enabled: true, Schedule: "@every 1h", LastStatus: StatusRunning, LastError: "preserved", LastRun: started, LockedBy: "cli:4321", LockedAt: time.Now()},
	}}
	s := NewWithOptions(Options{Store: store, NodeID: "node-a", ProcessAlive: func(int) bool { return false }})
	if err := s.Register(Task{ID: "running", Name: "running", Schedule: "@every 1h", Enabled: true, Func: func(context.Context) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(context.Background()); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	state := s.GetTasks()[0]
	if state.LastStatus != StatusInterrupted || state.LastError != "preserved" || state.FailCount != 0 || state.NextRun.After(time.Now()) {
		t.Fatalf("dead CLI task recovery = %+v", state)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.tasks["running"].LockedBy != "" || len(store.entries) != 1 || store.entries[0].Status != StatusInterrupted {
		t.Fatalf("dead CLI lock recovery = task %+v history %+v", store.tasks["running"], store.entries)
	}
}

func TestMarkInterruptedDoesNotCountFailureOrReplaceLastError(t *testing.T) {
	store := &memoryStore{}
	s := NewWithOptions(Options{Store: store})
	if err := s.Register(Task{ID: "running", Name: "running", Schedule: "@hourly", Enabled: true, LastError: "kept", FailCount: 2, Func: func(context.Context) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	task := s.tasks["running"]
	task.running = true
	task.startedAt = time.Now().Add(-time.Minute)
	task.LastStatus = StatusRunning
	s.markInterrupted()
	state := s.GetTasks()[0]
	if state.LastStatus != StatusInterrupted || state.LastError != "kept" || state.FailCount != 2 || state.NextRun.After(time.Now()) {
		t.Fatalf("interrupted state = %+v", state)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.entries) != 1 || store.entries[0].Status != StatusInterrupted || store.entries[0].Error != "" {
		t.Fatalf("interrupted history = %+v", store.entries)
	}
}

func TestDatabaseMonitorThresholdDedupAndRecovery(t *testing.T) {
	probeErr := fmt.Errorf("database unavailable")
	var notifications int
	var logs []string
	monitor := &DatabaseMonitor{
		Failures: 2, Repeat: time.Hour,
		Probe: func(context.Context) error { return probeErr },
		Notify: func(since time.Time, message string) {
			notifications++
			if since.IsZero() || message != probeErr.Error() {
				t.Errorf("notification since=%v message=%q", since, message)
			}
		},
		Logf: func(level, format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
	}
	if monitor.Check(context.Background()) == nil || notifications != 0 {
		t.Fatal("monitor notified before reaching the failure threshold")
	}
	if monitor.Check(context.Background()) == nil || notifications != 1 {
		t.Fatal("monitor did not notify on the failure threshold")
	}
	if monitor.Check(context.Background()) == nil || notifications != 1 {
		t.Fatal("monitor did not deduplicate repeated failures")
	}
	monitor.Probe = func(context.Context) error { return nil }
	if err := monitor.Check(context.Background()); err != nil {
		t.Fatalf("recovery probe error = %v", err)
	}
	if len(logs) != 2 || logs[1] != "Database connection recovered" {
		t.Fatalf("recovery logs = %v", logs)
	}
	monitor.Probe = func(context.Context) error { return probeErr }
	_ = monitor.Check(context.Background())
	_ = monitor.Check(context.Background())
	if notifications != 2 {
		t.Fatalf("notification count after recovery = %d, want 2", notifications)
	}
}

func TestDatabaseErrorSanitizationRemovesConnectionCredentials(t *testing.T) {
	input := "dial tcp postgres://operator:" + "secret@db.example/places?token=abc failed"
	got := sanitizeDatabaseError(input)
	if strings.Contains(got, "operator") || strings.Contains(got, "secret") || strings.Contains(got, "abc") {
		t.Fatalf("sanitized error contains credentials: %q", got)
	}
}

func TestRetriesUseExponentialDelay(t *testing.T) {
	s := NewWithOptions(Options{RetryDelay: time.Minute})
	if err := s.Register(Task{
		ID: "retry", Name: "retry", Schedule: "@hourly", Enabled: true,
		RetryOnFail: true, MaxRetries: 2,
		Func: func(context.Context) error { return errors.New("temporary") },
	}); err != nil {
		t.Fatal(err)
	}
	task := s.tasks["retry"]
	task.NextRun = time.Now().Add(-time.Second)
	if err := s.RunNow("retry"); err == nil {
		t.Fatal("RunNow() should return task failure")
	}
	state := s.GetTasks()[0]
	if state.NextRun.Before(state.LastRun.Add(time.Minute)) || state.NextRun.After(state.LastRun.Add(2*time.Minute)) {
		t.Fatalf("retry next run = %v, expected about one minute after last run %v", state.NextRun, state.LastRun)
	}
}

func TestBoundedConcurrency(t *testing.T) {
	s := NewWithOptions(Options{MaxConcurrent: 2, CheckInterval: time.Millisecond})
	var active, peak atomic.Int32
	release := make(chan struct{})
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("task-%d", i)
		if err := s.Register(Task{ID: id, Name: id, Schedule: "@every 1s", Enabled: true, NextRun: time.Now().Add(-time.Second), Func: func(context.Context) error {
			current := active.Add(1)
			for {
				previous := peak.Load()
				if current <= previous || peak.CompareAndSwap(previous, current) {
					break
				}
			}
			<-release
			active.Add(-1)
			return nil
		}}); err != nil {
			t.Fatal(err)
		}
	}
	s.runDueTasks()
	deadline := time.Now().Add(time.Second)
	for peak.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := peak.Load(); got != 2 {
		close(release)
		t.Fatalf("peak concurrent tasks = %d, want 2", got)
	}
	close(release)
	s.runs.Wait()
}

func TestShutdownWaitsForRunningTask(t *testing.T) {
	s := NewWithOptions(Options{ShutdownTimeout: time.Second})
	started := make(chan struct{})
	finished := make(chan struct{})
	if err := s.Register(Task{ID: "wait", Name: "wait", Schedule: "@hourly", Enabled: true, Func: func(context.Context) error {
		close(started)
		<-finished
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	s.Start()
	runResult := make(chan error, 1)
	go func() { runResult <- s.RunNow("wait") }()
	<-started
	shutdown := make(chan error, 1)
	go func() { shutdown <- s.Shutdown(context.Background()) }()
	close(finished)
	if err := <-shutdown; err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	if err := <-runResult; err != nil {
		t.Fatalf("RunNow() error = %v", err)
	}
}

func TestTimezoneFallbackWarnsOnce(t *testing.T) {
	var logs atomic.Int32
	s := NewWithOptions(Options{Timezone: "Not/AZone", DefaultTimezone: "UTC", Logf: func(level, format string, args ...any) {
		if level == "WARN" {
			logs.Add(1)
		}
	}})
	if s.location != time.UTC || logs.Load() != 1 {
		t.Fatalf("timezone=%v warnings=%d", s.location, logs.Load())
	}
}

func TestParseInterval(t *testing.T) {
	cases := map[string]time.Duration{
		"minutely": time.Minute,
		"hourly":   time.Hour,
		"daily":    24 * time.Hour,
		"weekly":   7 * 24 * time.Hour,
		"monthly":  30 * 24 * time.Hour,
		"2h30m":    2*time.Hour + 30*time.Minute,
		"invalid":  24 * time.Hour,
	}
	for input, want := range cases {
		if got := ParseInterval(input); got != want {
			t.Errorf("ParseInterval(%q) = %v, want %v", input, got, want)
		}
	}
}
