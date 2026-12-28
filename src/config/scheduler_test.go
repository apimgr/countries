package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apimgr/countries/src/testutil"
	"gopkg.in/yaml.v3"
)

func TestSaveSchedulerTaskEnabledWritesBaseSourceWithoutCreatingDropIn(t *testing.T) {
	configDir := testutil.TempDir(t)
	configPath := filepath.Join(configDir, "server.yml")
	if err := os.WriteFile(configPath, []byte("server:\n  port: 8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveSchedulerTaskEnabled(configPath, "backup_hourly", true); err != nil {
		t.Fatalf("SaveSchedulerTaskEnabled() error = %v", err)
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatalf("decode maintenance drop-in: %v", err)
	}
	scheduler := document["scheduler"].(map[string]any)
	hourly := scheduler["backup_hourly"].(map[string]any)
	if hourly["enabled"] != true {
		t.Fatalf("backup_hourly.enabled = %v, want true", hourly["enabled"])
	}
	if err := SaveSchedulerTaskEnabled(configPath, "../invalid", false); err == nil {
		t.Fatal("SaveSchedulerTaskEnabled() accepted an invalid task id")
	}
	if _, err := os.Stat(filepath.Join(configDir, "server.d")); !os.IsNotExist(err) {
		t.Fatalf("SaveSchedulerTaskEnabled() created server.d: %v", err)
	}
}

func TestSaveUpdateBranchUsesSupplyingSourceAndNeverCreatesDropIn(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "server.yml")
	if err := os.WriteFile(configPath, []byte("server:\n  port: 8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveUpdateBranch(configPath, "beta"); err != nil {
		t.Fatalf("SaveUpdateBranch() with default source error = %v", err)
	}
	base, err := os.ReadFile(configPath)
	if err != nil || !strings.Contains(string(base), "branch: beta") {
		t.Fatalf("server.yml update branch = %s (%v)", base, err)
	}
	if _, err := os.Stat(filepath.Join(configDir, "server.d")); !os.IsNotExist(err) {
		t.Fatalf("SaveUpdateBranch() created server.d: %v", err)
	}

	dropInPath := filepath.Join(configDir, "server.d", "30-update.yml")
	if err := os.MkdirAll(filepath.Dir(dropInPath), 0o700); err != nil {
		t.Fatal(err)
	}
	original := "# operator update channel\nupdate:\n  branch: beta\n"
	if err := os.WriteFile(dropInPath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveUpdateBranch(configPath, "devel"); err != nil {
		t.Fatalf("SaveUpdateBranch() with drop-in source error = %v", err)
	}
	dropIn, err := os.ReadFile(dropInPath)
	if err != nil || !strings.Contains(string(dropIn), "# operator update channel") || !strings.Contains(string(dropIn), "branch: devel") {
		t.Fatalf("supplying update drop-in lost comment or update: %s (%v)", dropIn, err)
	}
	base, err = os.ReadFile(configPath)
	if err != nil || !strings.Contains(string(base), "branch: beta") || strings.Contains(string(base), "branch: devel") {
		t.Fatalf("server.yml received a shadowed update branch: %s (%v)", base, err)
	}
}

func TestSaveUpdateBranchWritesThroughAppConfigSymlink(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "server.yml")
	targetPath := filepath.Join(configDir, "external", "server.yml")
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetPath, []byte("server:\n  port: 8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetPath, configPath); err != nil {
		t.Skipf("create app config symlink: %v", err)
	}
	if err := SaveUpdateBranch(configPath, "beta"); err != nil {
		t.Fatalf("SaveUpdateBranch() through app symlink: %v", err)
	}
	info, err := os.Lstat(configPath)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("server.yml link was replaced: info=%v err=%v", info, err)
	}
	data, err := os.ReadFile(targetPath)
	if err != nil || !strings.Contains(string(data), "branch: beta") {
		t.Fatalf("app config symlink target = %s (%v), want updated branch", data, err)
	}
}

func TestSaveUpdateBranchRefusesSymlinkedSupplyingDropIn(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "server.yml")
	if err := os.WriteFile(configPath, []byte("server:\n  port: 8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dropInDir := filepath.Join(configDir, "server.d")
	if err := os.MkdirAll(dropInDir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dropInDir, "targets", "target.yml")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("update:\n  branch: beta\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dropInDir, "30-update.yml")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("create drop-in symlink: %v", err)
	}
	if err := SaveUpdateBranch(configPath, "devel"); err == nil || !strings.Contains(err.Error(), link) {
		t.Fatalf("SaveUpdateBranch() error = %v, want source-specific refusal for %s", err, link)
	}
}

func TestSaveSchedulerTaskEnabledWritesCurrentDropInSource(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "server.yml")
	if err := os.WriteFile(configPath, []byte("server:\n  port: 8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dropInPath := filepath.Join(configDir, "server.d", "20-scheduler.yml")
	if err := os.MkdirAll(filepath.Dir(dropInPath), 0o700); err != nil {
		t.Fatal(err)
	}
	original := "# operator schedule\nscheduler:\n  backup_hourly:\n    enabled: false\n"
	if err := os.WriteFile(dropInPath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveSchedulerTaskEnabled(configPath, "backup_hourly", true); err != nil {
		t.Fatalf("SaveSchedulerTaskEnabled() error = %v", err)
	}
	data, err := os.ReadFile(dropInPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "# operator schedule") || !strings.Contains(string(data), "enabled: true") {
		t.Fatalf("supplying drop-in lost its comment or update: %s", data)
	}
	base, err := os.ReadFile(configPath)
	if err != nil || strings.Contains(string(base), "backup_hourly") {
		t.Fatalf("base config received drop-in setting: %s (%v)", base, err)
	}
}

func TestSaveSchedulerTaskEnabledRejectsRequiredTaskDisable(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "server.yml")
	if err := SaveSchedulerTaskEnabled(configPath, "ssl_renewal", false); err == nil {
		t.Fatal("SaveSchedulerTaskEnabled() accepted disabling a required task")
	}
}
