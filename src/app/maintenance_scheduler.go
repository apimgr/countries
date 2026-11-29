package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/apimgr/countries/src/auditlog"
	"github.com/apimgr/countries/src/config"
	"github.com/apimgr/countries/src/database"
	backgroundscheduler "github.com/apimgr/countries/src/scheduler"
)

func maintenanceSchedulerCommand(ctx context.Context, db *sql.DB, cfg *config.Config, args []string, configPath, logsDir string) error {
	if len(args) == 0 {
		return errors.New("usage: countries --maintenance scheduler <list|show|run|enable|disable|history> [task-id]")
	}
	store := database.NewSchedulerStore(db)
	stored, err := store.LoadTasks(ctx)
	if err != nil {
		return fmt.Errorf("load scheduler state: %w", err)
	}
	byID := make(map[string]backgroundscheduler.Task, len(stored))
	for _, task := range stored {
		byID[task.ID] = task
	}
	tasks := make(map[string]config.SchedulerTaskConfig, len(cfg.Server.Scheduler.Tasks))
	for id, task := range cfg.Server.Scheduler.Tasks {
		tasks[id] = task
	}
	for _, task := range stored {
		if _, exists := tasks[task.ID]; !exists {
			tasks[task.ID] = config.SchedulerTaskConfig{Enabled: task.Enabled, Schedule: task.Schedule}
		}
	}

	command := strings.ToLower(strings.TrimSpace(args[0]))
	if command == "list" {
		if len(args) != 1 {
			return errors.New("usage: countries --maintenance scheduler list")
		}
		fmt.Println("TASK\tENABLED\tSCHEDULE\tLAST RUN\tNEXT RUN\tSTATUS")
		for _, id := range sortedSchedulerTaskIDs(tasks) {
			item := tasks[id]
			state, exists := byID[id]
			enabled := item.Enabled
			lastRun, nextRun, status := "-", "-", "pending"
			if exists {
				lastRun, nextRun, status = schedulerTime(state.LastRun), schedulerTime(state.NextRun), state.LastStatus
			}
			fmt.Printf("%s\t%t\t%s\t%s\t%s\t%s\n", id, enabled, item.Schedule, lastRun, nextRun, status)
		}
		return nil
	}
	if len(args) != 2 || !validMaintenanceSchedulerID(args[1]) {
		return errors.New("usage: countries --maintenance scheduler <show|run|enable|disable|history> <task-id>")
	}
	id := args[1]
	item, configured := tasks[id]
	state, persisted := byID[id]
	if !configured && !persisted {
		return fmt.Errorf("scheduler task %q not found", id)
	}
	if persisted {
		if !configured {
			item.Enabled = state.Enabled
		}
		if item.Schedule == "" {
			item.Schedule = state.Schedule
		}
	}
	switch command {
	case "show":
		fmt.Printf("Task: %s\nEnabled: %t\nSchedule: %s\n", id, item.Enabled, item.Schedule)
		if persisted {
			fmt.Printf("Status: %s\nLast run: %s\nNext run: %s\nRuns: %d successful, %d failed\n", state.LastStatus, schedulerTime(state.LastRun), schedulerTime(state.NextRun), state.RunCount, state.FailCount)
			if state.LastError != "" {
				fmt.Printf("Last error: %s\n", safeTableValue(state.LastError))
			}
		}
		return nil
	case "history":
		records, err := store.LoadHistory(ctx, id)
		if err != nil {
			return fmt.Errorf("load scheduler history: %w", err)
		}
		fmt.Println("STARTED\tFINISHED\tDURATION\tSTATUS\tERROR")
		for _, record := range records {
			fmt.Printf("%s\t%s\t%s\t%s\t%s\n", schedulerTime(record.StartedAt), schedulerTime(record.FinishedAt), record.Duration, record.Status, safeTableValue(record.Error))
		}
		return nil
	case "enable", "disable":
		enabled := command == "enable"
		oldEnabled := item.Enabled
		if err := config.SaveSchedulerTaskEnabled(configPath, id, enabled); err != nil {
			return fmt.Errorf("save scheduler task setting: %w", err)
		}
		if err := writeMaintenanceAudit(logsDir, "scheduler.task_"+map[bool]string{true: "enabled", false: "disabled"}[enabled], "configuration", "medium", map[string]any{"task_id": id, "old_enabled": oldEnabled, "new_enabled": enabled}, ""); err != nil {
			return err
		}
		fmt.Printf("Scheduler task %s %s; the server applies the change on its next configuration reload.\n", id, map[bool]string{true: "enabled", false: "disabled"}[enabled])
		return nil
	case "run":
		return errors.New("scheduler task execution must use the runtime task registry")
	default:
		return errors.New("usage: countries --maintenance scheduler <list|show|run|enable|disable|history> [task-id]")
	}
}

func writeSchedulerRunAudit(logsDir, id string, runErr error) error {
	result := "success"
	severity := "info"
	if runErr != nil {
		result = "failure"
		severity = "error"
	}
	message := ""
	if runErr != nil {
		message = runErr.Error()
	}
	return auditlog.WriteAndMirror(logsDir, auditMirrorDB, auditlog.Event{
		Event: "scheduler.task_run", Category: "server", Severity: severity,
		Actor:   auditlog.Actor{Type: "system", ID: "cli"},
		Details: map[string]any{"task_id": id, "error": message}, Result: result, Source: "cli",
	}, time.Now().UTC())
}

func runSchedulerMaintenanceTask(scheduler *backgroundscheduler.Scheduler, id, logsDir string) error {
	runErr := scheduler.RunNowWithHolder(id, fmt.Sprintf("cli:%d", os.Getpid()))
	if auditErr := writeSchedulerRunAudit(logsDir, id, runErr); auditErr != nil {
		return errors.Join(runErr, auditErr)
	}
	if runErr != nil {
		return runErr
	}
	fmt.Printf("Scheduler task %s completed.\n", id)
	return nil
}

func schedulerTime(value time.Time) string {
	if value.IsZero() {
		return "-"
	}
	return value.Local().Format("2006-01-02 15:04:05")
}

func validMaintenanceSchedulerID(id string) bool {
	if id == "" || len(id) > 64 || id[0] < 'a' || id[0] > 'z' {
		return false
	}
	for _, char := range id[1:] {
		if (char < 'a' || char > 'z') && (char < '0' || char > '9') && char != '_' {
			return false
		}
	}
	return true
}

func sortedSchedulerTaskIDs(tasks map[string]config.SchedulerTaskConfig) []string {
	ids := make([]string, 0, len(tasks))
	for id := range tasks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}
