package database

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func TestRunMigrationsEmptyListDoesNothing(t *testing.T) {
	if err := RunMigrations(context.Background(), nil, Migrations); err != nil {
		t.Fatalf("RunMigrations() with the shipped empty list = %v, want nil", err)
	}
}

func TestRunMigrationsAppliesFixtureAndRecordsVersion(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "server.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = Close(db) }()
	if err := SetSpecVersion(context.Background(), db, "202612300800"); err != nil {
		t.Fatal(err)
	}
	stepRan := false
	steps := []MigrationStep{{
		Version: "202612300801",
		Apply: func(ctx context.Context, db *sql.DB) error {
			stepRan = true
			_, err := db.ExecContext(ctx, `CREATE TABLE migration_fixture (value TEXT NOT NULL)`)
			return err
		},
	}}
	if err := RunMigrations(context.Background(), db, steps); err != nil {
		t.Fatalf("RunMigrations() fixture = %v", err)
	}
	if !stepRan {
		t.Fatal("fixture migration was not applied")
	}
	version, present, err := ReadSpecVersion(context.Background(), db)
	if err != nil || !present || version != "202612300801" {
		t.Fatalf("recorded version = (%q, %t, %v), want fixture version", version, present, err)
	}
	if err := RunMigrations(context.Background(), db, steps); err != nil {
		t.Fatalf("RunMigrations() repeat = %v", err)
	}
	var rows int
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM migration_fixture`).Scan(&rows); err != nil {
		t.Fatalf("fixture migration did not leave its schema: %v", err)
	}
}

func TestRunMigrationsLeavesVersionWhenStepFails(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "server.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = Close(db) }()
	if err := SetSpecVersion(context.Background(), db, "202612300800"); err != nil {
		t.Fatal(err)
	}
	wantErr := errors.New("fixture failure")
	steps := []MigrationStep{{Version: "202612300801", Apply: func(context.Context, *sql.DB) error { return wantErr }}}
	if err := RunMigrations(context.Background(), db, steps); !errors.Is(err, wantErr) {
		t.Fatalf("RunMigrations() error = %v, want fixture failure", err)
	}
	version, present, err := ReadSpecVersion(context.Background(), db)
	if err != nil || !present || version != "202612300800" {
		t.Fatalf("recorded version = (%q, %t, %v), want unchanged version", version, present, err)
	}
}
