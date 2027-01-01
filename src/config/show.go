package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/apimgr/countries/src/paths"
	"gopkg.in/yaml.v3"
)

// ConfigWithSources returns the effective configuration and the winning layer
// for each key. Secret values are redacted before rendering.
func ConfigWithSources(path string, command CommandOptions) (string, error) {
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		return "", err
	}
	if command.Port != "" {
		cfg.Server.Port = command.Port
	} else if value := os.Getenv("PORT"); value != "" {
		cfg.Server.Port = value
	}
	if command.Address != "" {
		cfg.Server.Address = command.Address
	} else if value := os.Getenv("LISTEN"); value != "" {
		cfg.Server.Address = value
	}
	if command.BaseURL != "" {
		cfg.Server.BaseURL = command.BaseURL
	}
	if command.Lang != "" {
		cfg.Lang = command.Lang
	}
	if command.Mode != "" {
		cfg.Server.Mode = command.Mode
	} else if value := os.Getenv("MODE"); value != "" {
		cfg.Server.Mode = value
	}
	if value := os.Getenv("DOMAIN"); value != "" {
		cfg.Server.FQDN = value
	}
	sources := make(map[string]string)
	if os.Getenv("NO_COLOR") != "" {
		cfg.Output.Color, cfg.Output.Emoji = false, false
		cfg.Output.ColorSet, cfg.Output.EmojiSet = true, true
		cfg.Output.ColorSource, cfg.Output.EmojiSource = "NO_COLOR", "NO_COLOR"
	} else {
		if command.ColorSet && !strings.EqualFold(strings.TrimSpace(command.Color), "auto") {
			if enabled, parseErr := ParseBool(command.Color, false); parseErr == nil {
				cfg.Output.Color = enabled
				cfg.Output.ColorSet = true
				cfg.Output.ColorSource = "--color"
			}
		} else if command.ColorSet && strings.EqualFold(strings.TrimSpace(command.Color), "auto") {
			cfg.Output.ColorSet = false
			cfg.Output.ColorSource = "--color"
		}
		if os.Getenv("TERM") == "dumb" {
			if !command.ColorSet || strings.EqualFold(strings.TrimSpace(command.Color), "auto") {
				cfg.Output.Color, cfg.Output.ColorSet, cfg.Output.ColorSource = false, true, "TERM"
			}
			cfg.Output.Emoji, cfg.Output.EmojiSet, cfg.Output.EmojiSource = false, true, "TERM"
		}
	}
	sanitized := cfg.Sanitized()
	configNode, err := configYAMLNode(sanitized)
	if err != nil {
		return "", fmt.Errorf("encode sanitized configuration: %w", err)
	}
	setConfigShowValue(configNode, sanitized.Server.Backup.Password, "!!str", "backup", "encryption", "password")
	setConfigShowValue(configNode, sanitized.Server.Database.URL, "!!str", "db", "url")
	data, err := yaml.Marshal(configNode)
	if err != nil {
		return "", fmt.Errorf("marshal sanitized configuration: %w", err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil || len(document.Content) == 0 {
		if err == nil {
			err = fmt.Errorf("configuration marshal produced no document")
		}
		return "", fmt.Errorf("decode sanitized configuration: %w", err)
	}
	maskConfigShowRedactions(document.Content[0])
	colorValue, colorTag := fmt.Sprintf("%t", cfg.Output.Color), "!!bool"
	if !cfg.Output.ColorSet {
		colorValue, colorTag = "auto", "!!str"
	}
	emojiValue, emojiTag := fmt.Sprintf("%t", cfg.Output.Emoji), "!!bool"
	if !cfg.Output.EmojiSet {
		emojiValue, emojiTag = "auto", "!!str"
	}
	setConfigShowValue(document.Content[0], colorValue, colorTag, "terminal", "color")
	setConfigShowValue(document.Content[0], emojiValue, emojiTag, "terminal", "emoji")
	collectYAMLLeafSources(document.Content[0], "default", "", sources)
	collectConfigSources(path, sources)
	if command.Port != "" {
		sources["server.port"] = "--port"
	} else if os.Getenv("PORT") != "" {
		sources["server.port"] = "PORT"
	}
	if command.Address != "" {
		sources["server.address"] = "--address"
	} else if os.Getenv("LISTEN") != "" {
		sources["server.address"] = "LISTEN"
	}
	if command.Mode != "" {
		sources["server.mode"] = "--mode"
	} else if os.Getenv("MODE") != "" {
		sources["server.mode"] = "MODE"
	}
	if os.Getenv("DOMAIN") != "" {
		sources["server.fqdn"] = "DOMAIN"
	}
	if command.BaseURL != "" {
		sources["server.base_path"] = "--baseurl"
	}
	if command.Lang != "" {
		sources["lang"] = "--lang"
	}
	if cfg.Output.ColorSource != "" && cfg.Output.ColorSource != "file" {
		sources["terminal.color"] = cfg.Output.ColorSource
	}
	if cfg.Output.EmojiSource != "" && cfg.Output.EmojiSource != "file" {
		sources["terminal.emoji"] = cfg.Output.EmojiSource
	}
	if command.ColorSet && strings.EqualFold(strings.TrimSpace(command.Color), "auto") {
		sources["terminal.color"] = "--color"
	}
	var output bytes.Buffer
	if err := yaml.NewEncoder(&output).Encode(document.Content[0]); err != nil {
		return "", fmt.Errorf("render sanitized configuration: %w", err)
	}
	output.WriteString("sources:\n")
	keys := make([]string, 0, len(sources))
	for key := range sources {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		fmt.Fprintf(&output, "  %q: %q\n", key, sources[key])
	}
	environment := configShowEnvironment(path, command)
	if cfg.Output.ColorSource == "COUNTRIES_OUTPUT_COLOR" {
		environment["COUNTRIES_OUTPUT_COLOR"] = configShowEnvValue{Value: fmt.Sprintf("%t", cfg.Output.Color), Source: "environment"}
	}
	if cfg.Output.EmojiSource == "COUNTRIES_OUTPUT_EMOJI" {
		environment["COUNTRIES_OUTPUT_EMOJI"] = configShowEnvValue{Value: fmt.Sprintf("%t", cfg.Output.Emoji), Source: "environment"}
	}
	if os.Getenv("NO_COLOR") != "" {
		environment["NO_COLOR"] = configShowEnvValue{Value: os.Getenv("NO_COLOR"), Source: "environment"}
	}
	if os.Getenv("TERM") != "" {
		environment["TERM"] = configShowEnvValue{Value: os.Getenv("TERM"), Source: "environment"}
	}
	if os.Getenv("TZ") != "" {
		environment["TZ"] = configShowEnvValue{Value: os.Getenv("TZ"), Source: "environment"}
	}
	if os.Getenv("LANG") != "" {
		environment["LANG"] = configShowEnvValue{Value: os.Getenv("LANG"), Source: "environment"}
	}
	if os.Getenv("LC_ALL") != "" {
		environment["LC_ALL"] = configShowEnvValue{Value: os.Getenv("LC_ALL"), Source: "environment"}
	}
	if os.Getenv("HOSTNAME") != "" {
		environment["HOSTNAME"] = configShowEnvValue{Value: os.Getenv("HOSTNAME"), Source: "environment"}
	}
	if len(environment) != 0 {
		output.WriteString("environment:\n")
		keys := make([]string, 0, len(environment))
		for key := range environment {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			fmt.Fprintf(&output, "  %s:\n    value: %q\n    source: %q\n", key, environment[key].Value, environment[key].Source)
		}
	}
	return strings.TrimRight(output.String(), "\n") + "\n", nil
}

func maskConfigShowRedactions(node *yaml.Node) {
	if node == nil {
		return
	}
	if node.Kind == yaml.ScalarNode && node.Tag == "!!str" {
		node.Value = strings.ReplaceAll(node.Value, "[redacted]", "********")
		node.Value = strings.ReplaceAll(node.Value, "%5Bredacted%5D", "********")
		return
	}
	for _, child := range node.Content {
		maskConfigShowRedactions(child)
	}
}

type configShowEnvValue struct {
	Value  string
	Source string
}

func configShowEnvironment(configPath string, command CommandOptions) map[string]configShowEnvValue {
	environment := make(map[string]configShowEnvValue)
	configDir := filepath.Dir(configPath)
	if command.ConfigDir != "" {
		environment["CONFIG_DIR"] = configShowEnvValue{Value: command.ConfigDir, Source: "--config"}
	} else if value := os.Getenv("CONFIG_DIR"); value != "" {
		environment["CONFIG_DIR"] = configShowEnvValue{Value: value, Source: "CONFIG_DIR"}
	} else {
		environment["CONFIG_DIR"] = configShowEnvValue{Value: configDir, Source: "default"}
	}
	pathValue := func(flagValue, envName, flagName, defaultValue string) configShowEnvValue {
		if flagValue != "" {
			return configShowEnvValue{Value: flagValue, Source: "--" + flagName}
		}
		if value := os.Getenv(envName); value != "" {
			return configShowEnvValue{Value: value, Source: envName}
		}
		return configShowEnvValue{Value: defaultValue, Source: "default"}
	}
	dataDir := paths.GetDataDir("countries")
	if command.DataDir != "" {
		dataDir = command.DataDir
	} else if value := os.Getenv("DATA_DIR"); value != "" {
		dataDir = value
	}
	environment["DATA_DIR"] = pathValue(command.DataDir, "DATA_DIR", "data", dataDir)
	environment["LOG_DIR"] = pathValue(command.LogsDir, "LOG_DIR", "log", paths.GetLogsDir("countries"))
	environment["CACHE_DIR"] = pathValue(command.CacheDir, "CACHE_DIR", "cache", paths.GetCacheDir("countries"))
	environment["BACKUP_DIR"] = pathValue(command.BackupDir, "BACKUP_DIR", "backup", paths.GetBackupDir("countries"))
	databaseSource := "default"
	if os.Getenv("DATABASE_DIR") != "" {
		databaseSource = "environment"
	}
	environment["DATABASE_DIR"] = configShowEnvValue{Value: paths.GetDatabaseDir(dataDir), Source: databaseSource}
	return environment
}

func setConfigShowValue(root *yaml.Node, value, tag string, path ...string) {
	if len(path) == 0 {
		return
	}
	node := root
	for _, key := range path[:len(path)-1] {
		mapping := yamlConfigMappingValues(node)
		child := mapping[key]
		if child == nil {
			child = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			setYAMLConfigKey(node, key, child)
		}
		node = child
	}
	setYAMLConfigKey(node, path[len(path)-1], &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value})
}

func collectConfigSources(path string, sources map[string]string) {
	inputs, _ := readYAMLConfigSources(path)
	for _, input := range inputs {
		if input.Node == nil || input.Err != nil {
			continue
		}
		collectYAMLLeafSources(input.Node, input.Path, "", sources)
	}
}

func collectYAMLLeafSources(node *yaml.Node, source, prefix string, sources map[string]string) {
	if node == nil {
		return
	}
	if node.Kind == yaml.DocumentNode && len(node.Content) > 0 {
		collectYAMLLeafSources(node.Content[0], source, prefix, sources)
		return
	}
	if node.Kind != yaml.MappingNode {
		if prefix != "" {
			sources[prefix] = source
		}
		return
	}
	for index := 0; index+1 < len(node.Content); index += 2 {
		key := node.Content[index].Value
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}
		collectYAMLLeafSources(node.Content[index+1], source, path, sources)
	}
}
