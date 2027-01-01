package config

import (
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

func removeUnknownConfigKeys(node, schema *yaml.Node, path []string) bool {
	if node == nil || schema == nil || node.Kind != yaml.MappingNode || schema.Kind != yaml.MappingNode {
		return false
	}
	known := yamlConfigMappingValues(schema)
	changed := false
	for index := 0; index+1 < len(node.Content); {
		key, value := node.Content[index], node.Content[index+1]
		if key.Kind != yaml.ScalarNode {
			node.Content = append(node.Content[:index], node.Content[index+2:]...)
			changed = true
			continue
		}
		keyPath := append(append([]string(nil), path...), key.Value)
		fieldSchema, exists := known[key.Value]
		if !exists {
			if isDynamicWebhookContainer(path, key.Value, value) {
				if removeUnknownConfigKeys(value, &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}, keyPath) {
					changed = true
				}
				index += 2
				continue
			}
			if isDynamicConfigMap(path) && validDynamicConfigValue(path, value) {
				if len(path) == 3 && path[2] == "content" {
					if removeUnknownConfigKeys(value, pageContentSchema(), keyPath) {
						changed = true
					}
				}
				index += 2
				continue
			}
			node.Content = append(node.Content[:index], node.Content[index+2:]...)
			changed = true
			continue
		}
		if fieldSchema != nil && fieldSchema.Kind == yaml.MappingNode && value.Kind == yaml.MappingNode {
			if removeUnknownConfigKeys(value, fieldSchema, keyPath) {
				changed = true
			}
		}
		index += 2
	}
	return changed
}

func isDynamicWebhookContainer(path []string, key string, value *yaml.Node) bool {
	return len(path) == 3 && path[0] == "server" && path[1] == "contact" && key == "webhooks" && value.Kind == yaml.MappingNode && (path[2] == "admin" || path[2] == "security" || path[2] == "abuse" || path[2] == "general")
}

func pageContentSchema() *yaml.Node {
	return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "format"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: ""},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "body"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: ""},
	}}
}

func isDynamicConfigMap(path []string) bool {
	if len(path) == 3 && strings.Join(path, ".") == "server.branding.content" {
		return true
	}
	if len(path) == 3 && strings.Join(path, ".") == "server.seo.meta_tags" {
		return true
	}
	if len(path) == 3 && strings.Join(path, ".") == "server.geoip.presets" {
		return true
	}
	if len(path) == 4 && strings.Join(path, ".") == "server.ssl.letsencrypt.dns_credentials" {
		return true
	}
	return len(path) == 4 && path[0] == "server" && path[1] == "contact" && path[3] == "webhooks"
}

func validDynamicConfigValue(path []string, value *yaml.Node) bool {
	if len(path) == 3 && path[2] == "content" {
		return value.Kind == yaml.MappingNode
	}
	if len(path) == 3 && path[2] == "meta_tags" {
		return value.Kind == yaml.ScalarNode && value.Tag == "!!str"
	}
	if len(path) == 3 && path[2] == "presets" {
		if value.Kind != yaml.SequenceNode {
			return false
		}
		for _, item := range value.Content {
			if item.Kind != yaml.ScalarNode || item.Tag != "!!str" {
				return false
			}
		}
		return true
	}
	return value.Kind == yaml.ScalarNode && value.Tag == "!!str"
}

func persistUnknownKeyCleanup(path string, original []byte, node *yaml.Node) {
	if path == "" || len(original) == 0 || node == nil {
		return
	}
	encoded, err := yaml.Marshal(node)
	if err != nil {
		return
	}
	if err := writeAtomicPrivateFile(filepath.Clean(path)+".bak", original); err != nil {
		return
	}
	if err := writeAtomicPrivateFile(path, encoded); err != nil {
		return
	}
	rememberYAMLConfigSource(path, node)
}

func pruneConfigSource(path string, source *yaml.Node, schema *yaml.Node, readOnly bool) *yaml.Node {
	normalized := normalizeYAMLConfigSource(source)
	if !removeUnknownConfigKeys(normalized, schema, nil) || readOnly {
		return normalized
	}
	original, err := os.ReadFile(path)
	if err != nil {
		return normalized
	}
	persistUnknownKeyCleanup(path, original, normalized)
	return normalized
}
