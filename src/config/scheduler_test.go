package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/apimgr/countries/src/testutil"
	"gopkg.in/yaml.v3"
)

func TestSaveSchedulerTaskEnabledWritesMaintenanceDropIn(t *testing.T) {
	configDir := testutil.TempDir(t)
	configPath := filepath.Join(configDir, "server.yml")
	if err := os.WriteFile(configPath, []byte("server:\n  port: 8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	maintenancePath := filepath.Join(configDir, "server.d", "maintenance.yml")
	if err := os.MkdirAll(filepath.Dir(maintenancePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(maintenancePath, []byte("server:\n  update:\n    branch: beta\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveSchedulerTaskEnabled(configPath, "backup_hourly", true); err != nil {
		t.Fatalf("SaveSchedulerTaskEnabled() error = %v", err)
	}
	data, err := os.ReadFile(maintenancePath)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatalf("decode maintenance drop-in: %v", err)
	}
	server := document["server"].(map[string]any)
	update := server["update"].(map[string]any)
	if update["branch"] != "beta" {
		t.Fatalf("maintenance update branch = %v, want beta", update["branch"])
	}
	scheduler := server["scheduler"].(map[string]any)
	tasks := scheduler["tasks"].(map[string]any)
	hourly := tasks["backup_hourly"].(map[string]any)
	if hourly["enabled"] != true {
		t.Fatalf("backup_hourly.enabled = %v, want true", hourly["enabled"])
	}
	if err := SaveSchedulerTaskEnabled(configPath, "../invalid", false); err == nil {
		t.Fatal("SaveSchedulerTaskEnabled() accepted an invalid task id")
	}
}

func TestSaveSchedulerTaskEnabledRejectsRequiredTaskDisable(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "server.yml")
	if err := SaveSchedulerTaskEnabled(configPath, "ssl_renewal", false); err == nil {
		t.Fatal("SaveSchedulerTaskEnabled() accepted disabling a required task")
	}
}
