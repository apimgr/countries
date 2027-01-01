package app

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apimgr/countries/src/config"
	"github.com/apimgr/countries/src/database"
)

func TestAppResetMatchesSpecOptIn(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "SPEC.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !AppReset {
		t.Fatal("AppReset does not match the specification-owned SPEC.md opt-in")
	}
	lines := strings.Split(string(data), "\n")
	section := false
	resetEnabled := false
	resetOwned := false
	for _, line := range lines {
		if strings.HasPrefix(line, "## ") {
			section = line == "## App reset"
		}
		if section && line == "app_reset: true" {
			resetEnabled = true
		}
		if section && line == "set_by: specification" {
			resetOwned = true
		}
	}
	if !resetEnabled || !resetOwned {
		t.Fatal("AppReset does not match the specification-owned SPEC.md opt-in")
	}
	const cutoffPrefix = "reset_cutoff: "
	for _, line := range lines {
		if strings.HasPrefix(line, cutoffPrefix) {
			cutoff := strings.TrimSpace(strings.TrimPrefix(line, cutoffPrefix))
			if AppResetCutoff != cutoff {
				t.Fatalf("AppResetCutoff = %q, want SPEC.md cutoff %q", AppResetCutoff, cutoff)
			}
			return
		}
	}
	t.Fatal("SPEC.md reset cutoff was not found")
}

func TestResetDropsApplicationTablesAndPreservesOnlyConnectionSettings(t *testing.T) {
	root := t.TempDir()
	appRoot := filepath.Join(root, "apimgr", "countries")
	configDir := filepath.Join(appRoot, "config")
	dataDir := filepath.Join(appRoot, "data")
	cacheDir := filepath.Join(appRoot, "cache")
	logDir := filepath.Join(appRoot, "logs")
	backupDir := filepath.Join(appRoot, "backups")
	databaseDir := filepath.Join(appRoot, "database")
	t.Setenv("DATABASE_DIR", databaseDir)
	for _, directory := range []string{configDir, filepath.Join(configDir, "server.d"), filepath.Join(configDir, "ssl"), filepath.Join(configDir, "tor"), filepath.Join(dataDir, "i2p"), cacheDir, logDir, filepath.Join(logDir, "audit"), backupDir} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatalf("create %s: %v", directory, err)
		}
	}
	t.Setenv("CACHE_DIR", cacheDir)
	t.Setenv("LOG_DIR", logDir)
	t.Setenv("BACKUP_DIR", backupDir)
	configText := "server:\n  spec_version: 202612300800\ndb:\n  driver: sqlite\n  user: operator\n  tls:\n    ca: ca.pem\n  cache:\n    type: redis\n    host: cache.example.test\n"
	if err := os.WriteFile(filepath.Join(configDir, "server.yml"), []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	secretsText := "db:\n  password: db-secret\n  cache:\n    password: cache-secret\nserver:\n  operator_token: removed-secret\n"
	if err := os.WriteFile(filepath.Join(configDir, "secrets.yml"), []byte(secretsText), 0o600); err != nil {
		t.Fatal(err)
	}
	for path, contents := range map[string]string{
		filepath.Join(configDir, "server.d", "10-old.yml"): "mode: debug\n",
		filepath.Join(configDir, "ssl", "private.pem"):     "preserved",
		filepath.Join(configDir, "tor", "identity"):        "preserved",
		filepath.Join(dataDir, "i2p", "identity"):          "preserved",
		filepath.Join(cacheDir, "discard.bin"):             "removed",
		filepath.Join(logDir, "server.log"):                "removed",
		filepath.Join(logDir, "audit.log"):                 "preserved",
		filepath.Join(logDir, "audit.log.anchor"):          "preserved",
		filepath.Join(logDir, "audit", "chain.log"):        "preserved",
		filepath.Join(backupDir, "latest.tar.zst"):         "removed",
	} {
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	databasePath := filepath.Join(databaseDir, "server.db")
	db, err := database.Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `CREATE TABLE operator_data (value TEXT NOT NULL)`); err != nil {
		_ = database.Close(db)
		t.Fatal(err)
	}
	if err := database.SetSpecVersion(context.Background(), db, "202612300800"); err != nil {
		_ = database.Close(db)
		t.Fatal(err)
	}
	if err := database.Close(db); err != nil {
		t.Fatal(err)
	}

	if err := ResetOutdatedInstallation(configDir, dataDir, cacheDir, logDir, backupDir); err != nil {
		t.Fatalf("ResetOutdatedInstallation() error = %v", err)
	}
	serverConfig, err := os.ReadFile(filepath.Join(configDir, "server.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"driver: sqlite", "user: operator", "ca: ca.pem"} {
		if !strings.Contains(string(serverConfig), expected) {
			t.Errorf("server.yml did not preserve %q: %s", expected, serverConfig)
		}
	}
	if version, present, err := config.ReadSpecVersion(filepath.Join(configDir, "server.yml")); err != nil || !present || version != config.EffectiveSpecVersion() {
		t.Errorf("server.yml spec version = (%q, %t, %v), want effective version %q", version, present, err, config.EffectiveSpecVersion())
	}
	secretConfig, err := os.ReadFile(filepath.Join(configDir, "secrets.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"db-secret", "cache-secret"} {
		if !strings.Contains(string(secretConfig), expected) {
			t.Errorf("secrets.yml did not preserve %q: %s", expected, secretConfig)
		}
	}
	if strings.Contains(string(secretConfig), "removed-secret") {
		t.Errorf("secrets.yml retained a non-connection credential: %s", secretConfig)
	}
	if _, err := os.Stat(filepath.Join(configDir, "server.d")); !os.IsNotExist(err) {
		t.Errorf("server.d remains after reset: %v", err)
	}
	for _, path := range []string{
		filepath.Join(configDir, "ssl", "private.pem"), filepath.Join(configDir, "tor", "identity"),
		filepath.Join(dataDir, "i2p", "identity"), filepath.Join(logDir, "audit.log"),
		filepath.Join(logDir, "audit.log.anchor"), filepath.Join(logDir, "audit", "chain.log"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("protected path %s was removed: %v", path, err)
		}
	}
	for _, path := range []string{filepath.Join(cacheDir, "discard.bin"), filepath.Join(logDir, "server.log"), filepath.Join(backupDir, "latest.tar.zst")} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("reset path %s remains: %v", path, err)
		}
	}
	checkDB, err := sql.Open("sqlite", databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer checkDB.Close()
	for _, table := range []string{"server_state", "api_tokens"} {
		var count int
		if err := checkDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Errorf("application table %s remains after reset", table)
		}
	}
	var operatorCount int
	if err := checkDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='operator_data'`).Scan(&operatorCount); err != nil || operatorCount != 1 {
		t.Errorf("non-application table was not preserved: count=%d err=%v", operatorCount, err)
	}
}

func TestResetLeavesConfiguredPathsOutsideAppTreeUntouched(t *testing.T) {
	root := t.TempDir()
	appRoot := filepath.Join(root, "apimgr", "countries")
	configDir := filepath.Join(appRoot, "config")
	dataDir := filepath.Join(root, "external-data")
	cacheDir := filepath.Join(root, "external-cache")
	logDir := filepath.Join(root, "external-logs")
	backupDir := filepath.Join(root, "external-backups")
	t.Setenv("DATABASE_DIR", filepath.Join(root, "external-database"))
	for _, directory := range []string{configDir, dataDir, cacheDir, logDir, backupDir, filepath.Join(root, "external-database")} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(configDir, "server.yml"), []byte("server:\n  spec_version: 202612300800\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		filepath.Join(dataDir, "keep-data"), filepath.Join(cacheDir, "keep-cache"),
		filepath.Join(logDir, "keep-log"), filepath.Join(backupDir, "keep-backup"),
	} {
		if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := ResetOutdatedInstallation(configDir, dataDir, cacheDir, logDir, backupDir); err != nil {
		t.Fatalf("ResetOutdatedInstallation() error = %v", err)
	}
	for _, path := range []string{
		filepath.Join(dataDir, "keep-data"), filepath.Join(cacheDir, "keep-cache"),
		filepath.Join(logDir, "keep-log"), filepath.Join(backupDir, "keep-backup"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("external configured path %s was changed: %v", path, err)
		}
	}
}

func TestResetLeavesHandWrittenFirstRunConfigurationUntouched(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(configDir, "server.yml")
	contents := []byte("db:\n  driver: sqlite\n  user: first-run\n")
	if err := os.WriteFile(configPath, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ResetOutdatedInstallation(configDir, dataDir, "", "", ""); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(configPath)
	if err != nil || string(got) != string(contents) {
		t.Fatalf("hand-written first-run config changed: got=%q err=%v", got, err)
	}
}

func TestResetKeepsCurrentInstallation(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	dataDir := filepath.Join(root, "data")
	databaseDir := filepath.Join(dataDir, "db")
	if err := os.MkdirAll(databaseDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(configDir, "server.yml")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte("server:\n  spec_version: "+config.EffectiveSpecVersion()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	databasePath := filepath.Join(databaseDir, "server.db")
	db, err := database.Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.SetSpecVersion(context.Background(), db, config.EffectiveSpecVersion()); err != nil {
		_ = database.Close(db)
		t.Fatal(err)
	}
	if err := database.Close(db); err != nil {
		t.Fatal(err)
	}
	if err := ResetOutdatedInstallation(configDir, dataDir, "", "", ""); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{configPath, databasePath} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("current install path %s was removed: %v", path, err)
		}
	}
}
