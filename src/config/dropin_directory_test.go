package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveConfigDropInDirectoryIgnoresLegacyDirectory(t *testing.T) {
	configDirectory := t.TempDir()
	legacyDirectory := filepath.Join(configDirectory, "yaml.d")
	if err := os.Mkdir(legacyDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	legacyFile := filepath.Join(legacyDirectory, "custom.yml")
	if err := os.WriteFile(legacyFile, []byte("server:\n  port: 8123\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var issues []yamlConfigIssue
	directory, exists := resolveConfigDropInDirectory(configDirectory, &issues)
	if exists || directory != filepath.Join(configDirectory, "server.d") {
		t.Fatalf("resolveConfigDropInDirectory() = (%q, %t), want absent server.d", directory, exists)
	}
	if len(issues) != 0 {
		t.Fatalf("resolveConfigDropInDirectory() issues = %v, want none", issues)
	}
	if _, err := os.Stat(filepath.Join(legacyDirectory, "custom.yml")); err != nil {
		t.Fatalf("legacy drop-in unexpectedly changed: %v", err)
	}
	if _, err := os.Lstat(directory); !os.IsNotExist(err) {
		t.Fatalf("server.d was unexpectedly created: %v", err)
	}
}

func TestResolveConfigDropInDirectoryDoesNotCreateEmptyDirectory(t *testing.T) {
	configDirectory := t.TempDir()
	var issues []yamlConfigIssue
	directory, exists := resolveConfigDropInDirectory(configDirectory, &issues)
	if exists {
		t.Fatal("resolveConfigDropInDirectory() found a directory that was not present")
	}
	if directory != filepath.Join(configDirectory, "server.d") {
		t.Fatalf("resolveConfigDropInDirectory() = %q, want server.d path", directory)
	}
	if _, err := os.Lstat(directory); !os.IsNotExist(err) {
		t.Fatalf("empty server.d was created: %v", err)
	}
}
