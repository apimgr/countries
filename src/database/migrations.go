package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// MigrationStep describes a future, explicitly enabled schema-data change.
type MigrationStep struct {
	Version string
	Apply   func(context.Context, *sql.DB) error
}

// Migrations is intentionally empty while the application reset is enabled.
var Migrations = []MigrationStep{}

// RunMigrations applies steps newer than the install record and records each success.
func RunMigrations(ctx context.Context, db *sql.DB, steps []MigrationStep) error {
	if len(steps) == 0 {
		return nil
	}
	if db == nil {
		return errors.New("migration database handle is required")
	}
	current, present, err := ReadSpecVersion(ctx, db)
	if err != nil {
		return fmt.Errorf("read migration version: %w", err)
	}
	if !present {
		current = "000000000000"
	}
	previous := ""
	for index, step := range steps {
		step.Version = strings.TrimSpace(step.Version)
		if !validSpecVersion(step.Version) || step.Apply == nil {
			return fmt.Errorf("migration step %d must have a valid version and apply function", index)
		}
		if previous != "" && step.Version <= previous {
			return fmt.Errorf("migration steps must be ordered by increasing version: %s follows %s", step.Version, previous)
		}
		previous = step.Version
		if step.Version <= current {
			continue
		}
		if err := step.Apply(ctx, db); err != nil {
			return fmt.Errorf("apply migration %s: %w", step.Version, err)
		}
		if err := SetSpecVersion(ctx, db, step.Version); err != nil {
			return fmt.Errorf("record migration %s: %w", step.Version, err)
		}
		current = step.Version
	}
	return nil
}
