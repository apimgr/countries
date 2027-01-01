package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestConfigWatcherAppliesDropInAndReportsRestartSettings(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "server.yml")
	initial := DefaultConfig()
	initial.Server.Port = "64001"
	if err := Save(configPath, initial); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	dropInDir := filepath.Join(configDir, "server.d")
	if err := os.MkdirAll(dropInDir, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	var applied *Config
	var restartSettings []string
	watcher := NewConfigWatcher(configPath, initial, func(_, next *Config, restart []string) {
		applied = next
		restartSettings = restart
	})
	dropInPath := filepath.Join(dropInDir, "branding.yml")
	if err := os.WriteFile(dropInPath, []byte("branding:\n  title: Reloaded title\nserver:\n  port: \"64002\"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	loaded, err := LoadConfigFromFile(configPath)
	if err != nil {
		t.Fatalf("direct configuration load: %v", err)
	}
	if loaded.Server.Branding.Title != "Reloaded title" {
		t.Fatalf("direct configuration load title = %q, want Reloaded title", loaded.Server.Branding.Title)
	}
	watcher.Check()
	if applied == nil {
		t.Fatal("watcher did not apply changed configuration")
	}
	if got, want := applied.Server.Branding.Title, "Reloaded title"; got != want {
		t.Errorf("live branding title = %q, want %q", got, want)
	}
	if got, want := applied.Server.Port, initial.Server.Port; got != want {
		t.Errorf("live port = %q, want running port %q", got, want)
	}
	if want := []string{"server.port"}; !reflect.DeepEqual(restartSettings, want) {
		t.Errorf("restart settings = %v, want %v", restartSettings, want)
	}
}

func TestConfigWatcherReloadNowUsesSameReloadPath(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "server.yml")
	initial := DefaultConfig()
	if err := Save(configPath, initial); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	var calls int
	watcher := NewConfigWatcher(configPath, initial, func(_, _ *Config, _ []string) { calls++ })
	if err := watcher.ReloadNow(); err != nil {
		t.Fatalf("ReloadNow() error = %v", err)
	}
	if calls != 1 {
		t.Fatalf("reload callback calls = %d, want 1", calls)
	}
}

func TestChangedConfigKeysReturnsPathsWithoutValues(t *testing.T) {
	before := DefaultConfig()
	after := *before
	after.Server.Port = "64099"
	after.Server.Branding.Title = "changed title"
	want := []string{"server.branding.title", "server.port"}
	if got := ChangedConfigKeys(before, &after); !reflect.DeepEqual(got, want) {
		t.Fatalf("ChangedConfigKeys() = %v, want %v", got, want)
	}
}

func TestConfigWatcherRejectCallbackRunsOncePerInvalidSnapshot(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "server.yml")
	initial := DefaultConfig()
	if err := Save(configPath, initial); err != nil {
		t.Fatal(err)
	}
	var rejected int
	watcher := NewConfigWatcher(configPath, initial, nil, func(error) { rejected++ })
	if err := os.WriteFile(configPath, []byte("server: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	watcher.Check()
	watcher.Check()
	if rejected != 1 {
		t.Fatalf("rejection callback count = %d, want one event per invalid file snapshot", rejected)
	}
}

func TestConfigWatcherFallsBackForInvalidScalarLayer(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "server.yml")
	initial := DefaultConfig()
	initial.Limit.Read.Requests = 123
	if err := Save(configPath, initial); err != nil {
		t.Fatal(err)
	}
	dropInDirectory := filepath.Join(configDir, "server.d")
	if err := os.Mkdir(dropInDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	var applied *Config
	var rejected int
	watcher := NewConfigWatcher(configPath, initial, func(_, next *Config, _ []string) { applied = next }, func(error) { rejected++ })
	dropInPath := filepath.Join(dropInDirectory, "20-read.yml")
	if err := os.WriteFile(dropInPath, []byte("server:\n  rate_limit:\n    read:\n      requests: 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	watcher.Check()
	if rejected != 0 {
		t.Fatalf("rejection callback count = %d, want 0 for an invalid scalar value", rejected)
	}
	if applied == nil {
		t.Fatal("watcher did not apply valid values from the changed source")
	}
	if got := applied.Limit.Read.Requests; got != 123 {
		t.Fatalf("read requests = %d, want lower-layer value 123", got)
	}
}

func TestConfigWatcherRejectsWrongContainerType(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "server.yml")
	initial := DefaultConfig()
	if err := Save(configPath, initial); err != nil {
		t.Fatal(err)
	}
	var applied int
	var rejected int
	watcher := NewConfigWatcher(configPath, initial, func(_, _ *Config, _ []string) { applied++ }, func(error) { rejected++ })
	if err := os.WriteFile(configPath, []byte("web: [invalid]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	watcher.Check()
	if applied != 0 || rejected != 1 {
		t.Fatalf("reload callbacks: applied=%d rejected=%d, want applied=0 rejected=1", applied, rejected)
	}
}
