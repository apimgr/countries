package database

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestReadSQLiteSpecVersionDoesNotCreateDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.db")
	version, present, err := ReadSQLiteSpecVersion(path)
	if err != nil || present || version != "" {
		t.Fatalf("ReadSQLiteSpecVersion() = (%q, %t, %v), want missing", version, present, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preflight created database file: stat error = %v", err)
	}
}
func TestSpecVersionReadWriteAndInvalidValue(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "server.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Close(db) })
	ctx := context.Background()
	if version, present, err := ReadSpecVersion(ctx, db); err != nil || present || version != "" {
		t.Fatalf("missing version = (%q, %t, %v)", version, present, err)
	}
	const want = "202612310735"
	if err := SetSpecVersion(ctx, db, want); err != nil {
		t.Fatal(err)
	}
	if version, present, err := ReadSpecVersion(ctx, db); err != nil || !present || version != want {
		t.Fatalf("recorded version = (%q, %t, %v), want %q", version, present, err, want)
	}
	if _, err := db.ExecContext(ctx, `UPDATE server_state SET value = ? WHERE key = ?`, "not-a-version", SpecVersionKey); err != nil {
		t.Fatal(err)
	}
	if _, present, err := ReadSpecVersion(ctx, db); !present || !errors.Is(err, ErrInvalidSpecVersion) {
		t.Fatalf("invalid version present=%t, error=%v; want ErrInvalidSpecVersion", present, err)
	}
}

func TestReadSQLiteSpecVersionRejectsDatabaseIOErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "directory.db")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadSQLiteSpecVersion(path); err == nil {
		t.Fatal("ReadSQLiteSpecVersion() accepted a directory")
	}
}
