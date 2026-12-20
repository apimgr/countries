package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"gopkg.in/yaml.v3"
)

var schedulerTaskIDPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// SaveSchedulerTaskEnabled persists a task switch in server.d/maintenance.yml.
func SaveSchedulerTaskEnabled(serverConfigPath, taskID string, enabled bool) error {
	if !schedulerTaskIDPattern.MatchString(taskID) {
		return fmt.Errorf("invalid scheduler task id %q", taskID)
	}
	if !enabled && !schedulerTaskMayBeDisabled(taskID) {
		return fmt.Errorf("scheduler task %q cannot be disabled", taskID)
	}
	directory := filepath.Join(filepath.Dir(serverConfigPath), "server.d")
	if err := ensurePrivateYAMLDirectory(directory); err != nil {
		return err
	}
	path := filepath.Join(directory, "maintenance.yml")
	root := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("maintenance.yml must be a regular file")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var document yaml.Node
		if err := yaml.Unmarshal(data, &document); err != nil || len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
			return fmt.Errorf("maintenance.yml must contain a valid YAML mapping")
		}
		root = document.Content[0]
	} else if !os.IsNotExist(err) {
		return err
	}
	value := "false"
	if enabled {
		value = "true"
	}
	setYAMLConfigPath(root, "server.scheduler.tasks."+taskID+".enabled", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: value})
	data, err := yaml.Marshal(root)
	if err != nil {
		return err
	}
	return writeAtomicPrivateFile(path, data)
}
