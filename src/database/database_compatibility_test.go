//go:build database_integration && database_compatibility

package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func TestDatabase2038Compatibility(t *testing.T) {
	driverName := normalizeDatabaseDriver(os.Getenv("COUNTRIES_REMOTE_DB_DRIVER"))
	dsn := strings.TrimSpace(os.Getenv("COUNTRIES_REMOTE_DB_DSN"))
	dsn = strings.ReplaceAll(dsn, "{password}", os.Getenv("COUNTRIES_REMOTE_DB_PASSWORD"))
	if driverName == "" || dsn == "" {
		t.Skip("remote database compatibility environment is not configured")
	}
	if driverName != "sqlite" && driverName != "libsql" && driverName != "pgx" && driverName != "mysql" && driverName != "sqlserver" {
		t.Fatalf("unsupported compatibility driver %q", driverName)
	}
	options := DatabaseOptions{
		Driver:     driverName,
		URL:        dsn,
		Token:      os.Getenv("COUNTRIES_REMOTE_DB_TOKEN"),
		SkipSchema: true,
		Pool:       PoolOptions{MaxOpen: 1, MaxIdle: 1},
	}
	if driverName == "sqlite" {
		options.URL = "file:" + t.TempDir() + "/compatibility.db"
	}
	var db *sql.DB
	var err error
	deadline := time.Now().Add(90 * time.Second)
	for {
		db, err = OpenConfigured(options)
		if err == nil {
			pingCtx, pingCancel := context.WithTimeout(context.Background(), 5*time.Second)
			err = db.PingContext(pingCtx)
			pingCancel()
			if err == nil {
				break
			}
			_ = Close(db)
			db = nil
		}
		if time.Now().After(deadline) {
			parsedDSN, parseErr := url.Parse(dsn)
			if parseErr == nil {
				driverDSN, dsnErr := remoteDatabaseDSN(driverName, options)
				if dsnErr == nil {
					connector, connectorErr := remoteDatabaseConnectorWithOptions(driverName, driverDSN, options)
					if connectorErr == nil {
						connectCtx, connectCancel := context.WithTimeout(context.Background(), 10*time.Second)
						connection, connectErr := connector.Connect(connectCtx)
						connectCancel()
						if connectErr != nil {
							err = fmt.Errorf("%w; direct connection: %s", err, safeRemoteConnectError(connectErr, parsedDSN))
						} else if closeErr := connection.Close(); closeErr != nil {
							err = fmt.Errorf("%w; direct connection close: %s", err, safeRemoteConnectError(closeErr, parsedDSN))
						}
					}
				}
			}
			t.Fatalf("open database after waiting for service readiness: %v", err)
		}
		time.Sleep(2 * time.Second)
	}
	t.Cleanup(func() { _ = Close(db) })

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get database connection: %v", err)
	}
	defer conn.Close()
	table := "compat_epoch_" + fmt.Sprintf("%x", time.Now().UnixNano())
	integerType, dateType := compatibilitySQLTypes(driverName)
	if _, err := conn.ExecContext(ctx, "CREATE TABLE "+table+" (epoch_seconds "+integerType+" NOT NULL, occurred_at "+dateType+" NOT NULL)"); err != nil {
		t.Fatalf("create compatibility table: %v", err)
	}
	t.Cleanup(func() { _, _ = db.ExecContext(context.Background(), "DROP TABLE "+table) })
	assertCompatibilityColumnType(t, ctx, conn, driverName, table, "epoch_seconds", integerType)
	assertCompatibilityColumnType(t, ctx, conn, driverName, table, "occurred_at", dateType)

	epochs := []int64{2147483647, 2147483648, 2208988800, 253402300799}
	for _, epoch := range epochs {
		wantTime := time.Unix(epoch, 0).UTC()
		payload, err := json.Marshal(struct {
			Epoch int64     `json:"epoch"`
			Time  time.Time `json:"time"`
		}{epoch, wantTime})
		if err != nil {
			t.Fatalf("serialize epoch %d: %v", epoch, err)
		}
		var wire struct {
			Epoch int64     `json:"epoch"`
			Time  time.Time `json:"time"`
		}
		if err := json.Unmarshal(payload, &wire); err != nil || wire.Epoch != epoch || !wire.Time.Equal(wantTime) {
			t.Fatalf("JSON round trip for epoch %d = (%d, %s), error %v", epoch, wire.Epoch, wire.Time, err)
		}
		if _, err := conn.ExecContext(ctx, "INSERT INTO "+table+" (epoch_seconds, occurred_at) VALUES (?, ?)", epoch, wantTime); err != nil {
			t.Fatalf("bind epoch %d and UTC time %s: %v", epoch, wantTime.Format(time.RFC3339), err)
		}
		var gotEpoch int64
		var rawTime any
		if err := conn.QueryRowContext(ctx, "SELECT epoch_seconds, occurred_at FROM "+table+" WHERE epoch_seconds = ?", epoch).Scan(&gotEpoch, &rawTime); err != nil {
			t.Fatalf("read epoch %d: %v", epoch, err)
		}
		gotTime, err := compatibilityTime(rawTime)
		if err != nil || gotEpoch != epoch || !gotTime.Equal(wantTime) {
			t.Fatalf("database round trip for epoch %d = (%d, %s), error %v", epoch, gotEpoch, gotTime.Format(time.RFC3339), err)
		}
	}
}

func compatibilitySQLTypes(driverName string) (string, string) {
	switch driverName {
	case "pgx":
		return "BIGINT", "TIMESTAMP WITH TIME ZONE"
	case "mysql":
		return "BIGINT", "DATETIME"
	case "sqlserver":
		return "BIGINT", "DATETIME2"
	default:
		return "INTEGER", "TEXT"
	}
}

func assertCompatibilityColumnType(t *testing.T, ctx context.Context, conn *sql.Conn, driverName, table, column, want string) {
	t.Helper()
	var got string
	switch driverName {
	case "sqlite", "libsql":
		rows, err := conn.QueryContext(ctx, "PRAGMA table_info("+table+")")
		if err != nil {
			t.Fatalf("read table schema: %v", err)
		}
		defer rows.Close()
		for rows.Next() {
			var index, notNull, primaryKey int
			var name, declared string
			var defaultValue any
			if err := rows.Scan(&index, &name, &declared, &notNull, &defaultValue, &primaryKey); err != nil {
				t.Fatalf("scan table schema: %v", err)
			}
			if name == column {
				got = declared
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("read table schema rows: %v", err)
		}
	default:
		query := "SELECT data_type FROM information_schema.columns WHERE table_name = ? AND column_name = ?"
		if driverName == "sqlserver" {
			query = "SELECT data_type FROM information_schema.columns WHERE table_schema = 'dbo' AND table_name = ? AND column_name = ?"
		}
		if err := conn.QueryRowContext(ctx, query, table, column).Scan(&got); err != nil {
			t.Fatalf("read %s schema type: %v", column, err)
		}
	}
	if !strings.EqualFold(got, want) {
		t.Fatalf("schema type %s.%s = %q, want %q", table, column, got, want)
	}
}

func compatibilityTime(value any) (time.Time, error) {
	switch typed := value.(type) {
	case time.Time:
		return typed.UTC(), nil
	case string:
		return parseCompatibilityTime(typed)
	case []byte:
		return parseCompatibilityTime(string(typed))
	default:
		return time.Time{}, fmt.Errorf("unsupported database time value type %T", value)
	}
}

func parseCompatibilityTime(value string) (time.Time, error) {
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05 -0700 MST",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	} {
		if parsed, err := time.ParseInLocation(layout, value, time.UTC); err == nil {
			return parsed.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unsupported database time value %q", value)
}

func TestParseCompatibilityTime(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  time.Time
	}{
		{
			name:  "libsql 2038 offset timestamp",
			value: "2038-01-19 03:14:07+00:00",
			want:  time.Unix(2147483647, 0).UTC(),
		},
		{
			name:  "libsql fractional offset timestamp",
			value: "2038-01-19 03:14:07.123456789+00:00",
			want:  time.Unix(2147483647, 123456789).UTC(),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseCompatibilityTime(test.value)
			if err != nil {
				t.Fatalf("parseCompatibilityTime(%q): %v", test.value, err)
			}
			if !got.Equal(test.want) {
				t.Fatalf("parseCompatibilityTime(%q) = %s, want %s", test.value, got, test.want)
			}
		})
	}
}
