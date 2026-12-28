package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// StartupSettings contains the only configuration values needed before the
// server's full configuration load.
type StartupSettings struct {
	Port      string
	Address   string
	BackupDir string
	Daemonize bool
	PIDFile   bool
}

// PeekStartupSettings reads only the startup settings from server.yml and the
// ordered server.d drop-ins. Invalid files are skipped; the full load reports
// their errors later.
func PeekStartupSettings(serverConfigPath string) StartupSettings {
	settings := StartupSettings{PIDFile: true}
	sources := make([]yamlConfigSource, 0)
	startupConfigPath := serverConfigPath
	if _, err := os.Stat(startupConfigPath); os.IsNotExist(err) && filepath.Ext(startupConfigPath) == ".yml" {
		legacyPath := strings.TrimSuffix(startupConfigPath, ".yml") + ".yaml"
		if _, legacyErr := os.Stat(legacyPath); legacyErr == nil {
			startupConfigPath = legacyPath
		}
	}
	appendStartupYAMLConfigSource(&sources, startupConfigPath, startupConfigPath)

	dropInDirectory := filepath.Join(filepath.Dir(serverConfigPath), "server.d")
	if info, err := os.Stat(dropInDirectory); err == nil && info.IsDir() {
		entries, err := os.ReadDir(dropInDirectory)
		if err == nil {
			sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
			for _, entry := range entries {
				if !isYAMLConfigDropInName(entry.Name()) {
					continue
				}
				path := filepath.Join(dropInDirectory, entry.Name())
				resolved, eligible, _, resolveErr := resolveYAMLConfigDropIn(path)
				if resolveErr != nil || !eligible {
					continue
				}
				appendStartupYAMLConfigSource(&sources, path, resolved)
			}
		}
	}

	for _, source := range sources {
		if source.Err != nil || source.Node == nil {
			continue
		}
		server := yamlConfigMappingValues(source.Node)["server"]
		if server == nil || server.Kind != yaml.MappingNode {
			continue
		}
		values := yamlConfigMappingValues(server)
		backupDir := ""
		backup := yamlConfigMappingValues(source.Node)["backup"]
		if dir := yamlConfigMappingValues(backup)["dir"]; dir != nil && dir.Kind == yaml.ScalarNode && dir.Tag != "!!null" {
			backupDir = strings.TrimSpace(dir.Value)
		}
		if backupDir == "" {
			legacyBackup := values["backup"]
			if dir := yamlConfigMappingValues(legacyBackup)["dir"]; dir != nil && dir.Kind == yaml.ScalarNode && dir.Tag != "!!null" {
				backupDir = strings.TrimSpace(dir.Value)
			}
		}
		if backupDir != "" {
			settings.BackupDir = backupDir
		}
		if value := values["port"]; value != nil && value.Kind == yaml.ScalarNode && value.Tag != "!!null" {
			settings.Port = value.Value
		}
		if value := values["address"]; value != nil && value.Kind == yaml.ScalarNode && value.Tag != "!!null" {
			settings.Address = value.Value
		}
		if value := values["daemonize"]; value != nil && value.Kind == yaml.ScalarNode && value.Tag != "!!null" {
			if enabled, err := ParseBool(value.Value, false); err == nil {
				settings.Daemonize = enabled
			}
		}
		if value := values["pidfile"]; value != nil && value.Kind == yaml.ScalarNode && value.Tag != "!!null" {
			if enabled, err := ParseBool(value.Value, true); err == nil {
				settings.PIDFile = enabled
			}
		}
	}
	return settings
}

// PrepareStartupConfig secures the files read during the startup settings peek.
func PrepareStartupConfig(serverConfigPath string) error {
	var issues []yamlConfigIssue
	dropInDirectory, hasDropIns := resolveConfigDropInDirectory(filepath.Dir(serverConfigPath), &issues)
	if hasDropIns {
		if err := ensurePrivateYAMLDirectory(dropInDirectory); err != nil {
			return err
		}
	}
	startupConfigPath := serverConfigPath
	if _, err := os.Stat(startupConfigPath); os.IsNotExist(err) && filepath.Ext(startupConfigPath) == ".yml" {
		legacyPath := strings.TrimSuffix(startupConfigPath, ".yml") + ".yaml"
		if _, legacyErr := os.Stat(legacyPath); legacyErr == nil {
			startupConfigPath = legacyPath
		}
	}
	type startupConfigFile struct {
		path     string
		source   string
		readOnly bool
	}
	paths := []startupConfigFile{{path: startupConfigPath, source: startupConfigPath}}
	if hasDropIns {
		entries, err := os.ReadDir(dropInDirectory)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if isYAMLConfigDropInName(entry.Name()) {
				path := filepath.Join(dropInDirectory, entry.Name())
				resolved, eligible, readOnly, err := resolveYAMLConfigDropIn(path)
				if err != nil {
					continue
				}
				if eligible {
					paths = append(paths, startupConfigFile{path: resolved, source: path, readOnly: readOnly})
				}
			}
		}
	}
	for _, source := range paths {
		info, err := os.Stat(source.path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if info.Mode().Perm() != 0o600 {
			if source.readOnly {
				return fmt.Errorf("symlinked drop-in %s target must already have mode 0600", source.source)
			}
			if err := os.Chmod(source.path, 0o600); err != nil {
				return err
			}
		}
	}
	return nil
}

func appendStartupYAMLConfigSource(sources *[]yamlConfigSource, sourcePath, filePath string) {
	info, err := os.Stat(filePath)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		return
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil || len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return
	}
	*sources = append(*sources, yamlConfigSource{Path: sourcePath, Node: document.Content[0]})
}
