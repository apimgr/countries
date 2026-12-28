package config

import (
	"fmt"
	"regexp"

	"gopkg.in/yaml.v3"
)

var schedulerTaskIDPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// SaveSchedulerTaskEnabled persists a task switch in its current source file.
func SaveSchedulerTaskEnabled(serverConfigPath, taskID string, enabled bool) error {
	if !schedulerTaskIDPattern.MatchString(taskID) {
		return fmt.Errorf("invalid scheduler task id %q", taskID)
	}
	if !enabled && !schedulerTaskMayBeDisabled(taskID) {
		return fmt.Errorf("scheduler task %q cannot be disabled", taskID)
	}
	value := "false"
	if enabled {
		value = "true"
	}
	return saveEffectiveConfigSetting(serverConfigPath, "scheduler."+taskID+".enabled", "server.scheduler.tasks."+taskID+".enabled", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: value}, func(node *yaml.Node) bool {
		_, err := parseYAMLBool(node, false)
		return err == nil
	})
}
