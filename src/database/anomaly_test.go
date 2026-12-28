package database

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	mssql "github.com/microsoft/go-mssqldb"
)

type sqliteResultCodeError struct{ code int }

func (err sqliteResultCodeError) Error() string { return "database failure" }
func (err sqliteResultCodeError) Code() int     { return err.code }

func TestIsAnomalyErrorUsesTypedDriverCodes(t *testing.T) {
	tests := []struct {
		name   string
		driver string
		err    error
		want   bool
	}{
		{name: "sqlite corrupt primary code", driver: "sqlite", err: sqliteResultCodeError{code: 11}, want: true},
		{name: "sqlite extended io code", driver: "sqlite", err: sqliteResultCodeError{code: 10 | 0x100}, want: true},
		{name: "sqlite request constraint", driver: "sqlite", err: sqliteResultCodeError{code: 19}, want: false},
		{name: "sqlite message is ignored", driver: "sqlite", err: errors.New("SQLITE_CORRUPT: ' OR 1=1 --"), want: false},
		{name: "libsql has no numeric signal", driver: "libsql", err: sqliteResultCodeError{code: 11}, want: false},
		{name: "postgres internal error class", driver: "pgx", err: fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: "XX001"}), want: true},
		{name: "postgres system error class", driver: "pgx", err: &pgconn.PgError{Code: "58030"}, want: true},
		{name: "postgres unique violation", driver: "pgx", err: &pgconn.PgError{Code: "23505"}, want: false},
		{name: "mysql storage engine error", driver: "mysql", err: &mysqldriver.MySQLError{Number: 1030}, want: true},
		{name: "mysql crashed table", driver: "mysql", err: &mysqldriver.MySQLError{Number: 1194}, want: true},
		{name: "mysql busy error", driver: "mysql", err: &mysqldriver.MySQLError{Number: 1205}, want: false},
		{name: "mssql io error", driver: "sqlserver", err: mssql.Error{Number: 823}, want: true},
		{name: "mssql chained consistency error", driver: "sqlserver", err: mssql.Error{Number: 50000, All: []mssql.Error{{Number: 824}}}, want: true},
		{name: "mssql constraint error", driver: "sqlserver", err: mssql.Error{Number: 2627}, want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := IsAnomalyError(test.driver, test.err); got != test.want {
				t.Fatalf("IsAnomalyError(%q, %T) = %v, want %v", test.driver, test.err, got, test.want)
			}
		})
	}
}

func TestCheckIntegritySQLiteAndSchema(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "server.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer Close(db)
	if err := EnsureSchema(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	if err := CheckIntegrity(context.Background(), db); err != nil {
		t.Fatalf("CheckIntegrity() error = %v", err)
	}
	if _, active := Anomaly(db); active {
		t.Fatal("healthy database retained an anomaly")
	}
}

func TestCheckIntegrityLatchesMissingPostMigrationColumn(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "server.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer Close(db)
	if _, err := db.ExecContext(context.Background(), `ALTER TABLE update_check_state DROP COLUMN latest_version`); err != nil {
		t.Fatal(err)
	}
	if err := CheckIntegrity(context.Background(), db); err == nil {
		t.Fatal("CheckIntegrity() succeeded with a required schema column missing")
	}
	if anomaly, active := Anomaly(db); !active || anomaly.Signal != "schema_invariant" {
		t.Fatalf("anomaly = %#v, active=%v, want schema_invariant", anomaly, active)
	}
	if err := CheckIntegrity(context.Background(), db); err == nil {
		t.Fatal("CheckIntegrity() cleared an anomaly while the schema remained invalid")
	}
	if anomaly, active := Anomaly(db); !active || anomaly.Signal != "schema_invariant" {
		t.Fatalf("repeated check changed anomaly = %#v, active=%v", anomaly, active)
	}
}

func TestSchemaStatementColumnsTracksNestedConstraints(t *testing.T) {
	table, columns, ok := schemaStatementColumns(`CREATE TABLE IF NOT EXISTS sample (id TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL CHECK (kind IN ('a', 'b')), CONSTRAINT sample_fk FOREIGN KEY (id) REFERENCES parent(id))`)
	if !ok || table != "sample" {
		t.Fatalf("schema statement table = %q, ok=%v", table, ok)
	}
	want := []string{"id", "value", "kind"}
	if len(columns) != len(want) {
		t.Fatalf("schema columns = %#v, want %#v", columns, want)
	}
	for index := range want {
		if columns[index] != want[index] {
			t.Fatalf("schema columns = %#v, want %#v", columns, want)
		}
	}
}

func TestAnomalyCallbackRunsOnceAndCanClear(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "server.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer Close(db)
	called := 0
	SetAnomalyHandler(db, func(anomaly DatabaseAnomaly) {
		called++
		if anomaly.Signal != "engine_error" {
			t.Errorf("anomaly signal = %q", anomaly.Signal)
		}
	})
	recordDriverAnomaly(db, sqliteResultCodeError{code: 26})
	recordDriverAnomaly(db, sqliteResultCodeError{code: 11})
	if called != 1 {
		t.Fatalf("anomaly handler called %d times, want 1", called)
	}
	if _, active := Anomaly(db); !active {
		t.Fatal("typed SQLite engine error did not latch anomaly state")
	}
	ClearAnomaly(db)
	if _, active := Anomaly(db); active {
		t.Fatal("ClearAnomaly did not clear state")
	}
}

func TestDatabaseAnomalyStateIsolatedAndHealthyCheckRecovers(t *testing.T) {
	first, err := Open(filepath.Join(t.TempDir(), "first.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer Close(first)
	second, err := Open(filepath.Join(t.TempDir(), "second.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer Close(second)
	recordAnomaly(first, "integrity_check")
	if _, active := Anomaly(second); active {
		t.Fatal("anomaly state leaked to a separate database handle")
	}
	if err := CheckIntegrity(context.Background(), first); err != nil {
		t.Fatalf("healthy scheduled check failed to recover: %v", err)
	}
	if _, active := Anomaly(first); active {
		t.Fatal("healthy scheduled check did not clear the anomaly")
	}
}
