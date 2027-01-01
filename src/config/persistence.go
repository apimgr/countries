package config

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// SaveNodeConfiguration persists the selected listener port to its supplying source.
func SaveNodeConfiguration(path string, cfg *Config) error {
	if cfg == nil {
		return errors.New("server configuration is required")
	}
	return saveSelectedServerPort(path, cfg.Server.Port)
}

func saveSelectedServerPort(path, port string) error {
	if !isUsableServerPort(port) {
		return fmt.Errorf("invalid selected server port %q", port)
	}
	return saveEffectiveConfigSetting(path, "server.port", "server.port", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: port}, func(node *yaml.Node) bool {
		return node.Kind == yaml.ScalarNode && node.Tag == "!!str" && isUsableServerPort(node.Value)
	})
}

func isUsableServerPort(value string) bool {
	parts := strings.Split(strings.TrimSpace(value), ",")
	if len(parts) < 1 || len(parts) > 2 {
		return false
	}
	for _, part := range parts {
		port, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || port < 1 || port > 65535 {
			return false
		}
	}
	return true
}

// SaveUpdateBranch stores the update channel in the source that currently supplies it.
func SaveUpdateBranch(serverConfigPath, branch string) error {
	if branch != "stable" && branch != "beta" && branch != "devel" {
		return fmt.Errorf("invalid update branch %q", branch)
	}
	return saveEffectiveConfigSetting(serverConfigPath, "update.branch", "server.update.branch", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: branch}, func(node *yaml.Node) bool {
		return node.Kind == yaml.ScalarNode && node.Tag == "!!str" && (node.Value == "stable" || node.Value == "beta" || node.Value == "devel")
	})
}

func saveEffectiveConfigSetting(serverConfigPath, dottedPath, internalPath string, value *yaml.Node, isUsable func(*yaml.Node) bool) error {
	sources, _ := readYAMLConfigSources(serverConfigPath)
	target := serverConfigPath
	targetReadOnly := false
	for _, source := range sources {
		root := source.Node
		if root == nil || filepath.Base(source.Path) == "secrets.yml" {
			continue
		}
		normalized := normalizeYAMLConfigSource(root)
		current := mappingNodeValueAtPath(normalized, internalPath)
		if current == nil {
			current = mappingNodeValueAtPath(normalized, dottedPath)
		}
		if current == nil || !isUsable(current) {
			continue
		}
		if source.Err != nil {
			return fmt.Errorf("cannot update %s because its supplying file %s is unreadable: %w", dottedPath, source.Path, source.Err)
		}
		target = source.Path
		targetReadOnly = source.ReadOnly
	}
	writableTarget, err := resolveConfigWriteTarget(target, targetReadOnly, dottedPath)
	if err != nil {
		return err
	}
	target = writableTarget
	_, err = os.Lstat(target)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("inspect configuration source %s for %s: %w", target, dottedPath, err)
	}
	root := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if err == nil {
		data, readErr := os.ReadFile(target)
		if readErr != nil {
			return fmt.Errorf("read configuration source %s for %s: %w", target, dottedPath, readErr)
		}
		var document yaml.Node
		if yamlErr := yaml.Unmarshal(data, &document); yamlErr != nil || len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
			return fmt.Errorf("cannot update %s in invalid configuration source %s", dottedPath, target)
		}
		root = document.Content[0]
	} else if target != serverConfigPath {
		return fmt.Errorf("supplying configuration source %s for %s no longer exists", target, dottedPath)
	}
	setYAMLConfigPath(root, dottedPath, value)
	data, err := yaml.Marshal(root)
	if err != nil {
		return fmt.Errorf("encode configuration source %s for %s: %w", target, dottedPath, err)
	}
	if err := writeAtomicPrivateFile(target, data); err != nil {
		return fmt.Errorf("write configuration source %s for %s: %w", target, dottedPath, err)
	}
	return nil
}

func resolveConfigWriteTarget(path string, readOnly bool, key string) (string, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return path, nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect configuration source %s for %s: %w", path, key, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if readOnly {
			return "", fmt.Errorf("cannot update %s in read-only symlinked configuration source %s", key, path)
		}
		resolved, resolveErr := filepath.EvalSymlinks(path)
		if resolveErr != nil {
			return "", fmt.Errorf("resolve configuration source %s for %s: %w", path, key, resolveErr)
		}
		info, err = os.Lstat(resolved)
		if err != nil {
			return "", fmt.Errorf("inspect configuration target %s for %s: %w", resolved, key, err)
		}
		path = resolved
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("cannot update %s in non-regular configuration source %s", key, path)
	}
	return path, nil
}

func extractConfigSecrets(source, candidates *yaml.Node, sourcePath string) bool {
	return extractConfigSecretsWithDNS(source, candidates, sourcePath, true)
}

func extractConfigSecretsWithDNS(source, candidates *yaml.Node, sourcePath string, includeDNS bool) bool {
	changed := false
	for _, dotted := range []string{
		"server.token", "server.security.encryption_key", "server.security.encryption_key_version",
		"server.notifications.email.smtp.password", "server.cache.password", "server.database.password", "server.database.token", "server.pages.contact.captcha_secret_key",
		"server.backup.encryption_password", "server.database.url", "server.cache.url",
	} {
		value := mappingNodeValueAtPath(source, dotted)
		if value == nil {
			continue
		}
		if strings.HasSuffix(dotted, ".url") && !urlHasCredential(value.Value) {
			continue
		}
		value = takeYAMLConfigPath(source, dotted)
		setYAMLConfigPath(candidates, dotted, value)
		changed = true
	}
	if includeDNS {
		if credentials := mappingNodeValueAtPath(source, "server.ssl.letsencrypt.dns_credentials"); credentials != nil && credentials.Kind == yaml.MappingNode {
			secretCredentials := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			for index := 0; index+1 < len(credentials.Content); {
				name, value := credentials.Content[index].Value, credentials.Content[index+1]
				if name == "DNSUPDATE_TSIG_FILE" {
					index += 2
					continue
				}
				setYAMLConfigKey(secretCredentials, name, cloneYAMLConfigNode(value))
				credentials.Content = append(credentials.Content[:index], credentials.Content[index+2:]...)
			}
			if len(secretCredentials.Content) > 0 {
				setYAMLConfigPath(candidates, "server.ssl.letsencrypt.dns_credentials", secretCredentials)
				changed = true
			}
			if len(credentials.Content) == 0 {
				_ = takeYAMLConfigPath(source, "server.ssl.letsencrypt.dns_credentials")
			}
		}
	}
	for _, dotted := range []string{"server.metrics.auth.tokens.prometheus", "server.metrics.auth.tokens.grafana", "server.metrics.loki.status_token", "server.metrics.loki.push_token", "server.metrics.loki.user", "server.metrics.loki.password"} {
		if value := takeYAMLConfigPath(source, dotted); value != nil {
			setYAMLConfigPath(candidates, dotted, value)
			changed = true
		}
	}
	contact := mappingNodeValueAtPath(source, "server.contact")
	if contact != nil && contact.Kind == yaml.MappingNode {
		for index := 0; index+1 < len(contact.Content); index += 2 {
			role := contact.Content[index].Value
			roleNode := contact.Content[index+1]
			if roleNode.Kind != yaml.MappingNode {
				continue
			}
			webhooks := mappingNodeValue(roleNode, "webhooks")
			if webhooks == nil || webhooks.Kind != yaml.MappingNode {
				continue
			}
			for hookIndex := 0; hookIndex+1 < len(webhooks.Content); {
				transport, value := webhooks.Content[hookIndex].Value, webhooks.Content[hookIndex+1]
				if value.Kind == yaml.ScalarNode && value.Tag != "!!null" {
					setYAMLConfigPath(candidates, "server.contact."+role+".webhooks."+transport, cloneYAMLConfigNode(value))
					webhooks.Content = append(webhooks.Content[:hookIndex], webhooks.Content[hookIndex+2:]...)
					changed = true
					continue
				}
				hookIndex += 2
			}
			if len(webhooks.Content) == 0 {
				removeYAMLConfigKey(roleNode, "webhooks")
			}
		}
	}
	return changed
}

func canonicalizeSecretsYAMLNode(node *yaml.Node) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return node
	}
	server := mappingNodeValue(node, "server")
	if server == nil || server.Kind != yaml.MappingNode {
		return node
	}
	if token := takeYAMLConfigPath(server, "token"); token != nil {
		setYAMLConfigKey(server, "operator_token", token)
	}
	if security := takeYAMLConfigPath(server, "security"); security != nil {
		stored := mappingNodeValue(node, "security")
		if stored == nil || stored.Kind != yaml.MappingNode {
			setYAMLConfigKey(node, "security", security)
		} else {
			mergeMissingYAMLConfig(stored, security)
		}
	}
	if notifications := takeYAMLConfigPath(server, "notifications"); notifications != nil {
		if password := takeYAMLConfigPath(notifications, "email.smtp.password"); password != nil {
			setYAMLConfigPath(node, "notify.email.smtp.password", password)
		}
	}
	database := takeYAMLConfigPath(server, "database")
	cache := takeYAMLConfigPath(server, "cache")
	if database != nil || cache != nil {
		if database == nil || database.Kind != yaml.MappingNode {
			database = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		}
		if cache != nil {
			setYAMLConfigKey(database, "cache", cache)
		}
		setYAMLConfigKey(node, "db", database)
	}
	if backup := takeYAMLConfigPath(server, "backup"); backup != nil {
		if password := takeYAMLConfigPath(backup, "encryption_password"); password != nil {
			setYAMLConfigPath(node, "backup.encryption.password", password)
		}
	}
	if pages := takeYAMLConfigPath(server, "pages"); pages != nil {
		if secret := takeYAMLConfigPath(pages, "contact.captcha_secret_key"); secret != nil {
			setYAMLConfigPath(node, "page.contact.captcha.secret_key", secret)
		}
	}
	if ssl := takeYAMLConfigPath(server, "ssl"); ssl != nil {
		if credentials := takeYAMLConfigPath(ssl, "letsencrypt.dns_credentials"); credentials != nil {
			setYAMLConfigPath(ssl, "letsencrypt.dns.credentials", credentials)
		}
		setYAMLConfigKey(node, "ssl", ssl)
	}
	if metrics := takeYAMLConfigPath(server, "metrics"); metrics != nil {
		for _, service := range []string{"prometheus", "grafana", "loki"} {
			if token := takeYAMLConfigPath(metrics, "auth.tokens."+service); token != nil {
				key := service + ".token"
				if service == "loki" {
					key = "loki.status_token"
				}
				setYAMLConfigPath(metrics, key, token)
			}
		}
		setYAMLConfigKey(node, "metric", metrics)
	}
	if contact := takeYAMLConfigPath(server, "contact"); contact != nil {
		setYAMLConfigKey(node, "contact", contact)
	}
	if len(server.Content) == 0 {
		removeYAMLConfigKey(node, "server")
	}
	return node
}

func urlHasCredential(value string) bool {
	parsed, err := url.Parse(value)
	if err == nil && parsed.User != nil {
		_, password := parsed.User.Password()
		if password || parsed.User.Username() != "" {
			return true
		}
	}
	if err == nil {
		for key, values := range parsed.Query() {
			switch strings.ToLower(key) {
			case "password", "pwd", "token", "authtoken", "auth_token", "jwt":
				for _, candidate := range values {
					if candidate != "" {
						return true
					}
				}
			}
		}
	}
	for _, field := range strings.FieldsFunc(value, func(character rune) bool {
		return character == ';' || character == ' ' || character == '\t' || character == '\r' || character == '\n'
	}) {
		key, candidate, found := strings.Cut(field, "=")
		if !found {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "password", "pwd", "token", "authtoken", "auth_token", "jwt":
			candidate = strings.Trim(strings.TrimSpace(candidate), "'\"{}")
			if candidate != "" {
				return true
			}
		}
	}
	return false
}

func mergeMissingYAMLConfig(destination, source *yaml.Node) {
	if destination == nil || source == nil || destination.Kind != yaml.MappingNode || source.Kind != yaml.MappingNode {
		return
	}
	for index := 0; index+1 < len(source.Content); index += 2 {
		key := source.Content[index].Value
		value := source.Content[index+1]
		current := mappingNodeValue(destination, key)
		if current == nil {
			setYAMLConfigKey(destination, key, cloneYAMLConfigNode(value))
		} else if current.Kind == yaml.MappingNode && value.Kind == yaml.MappingNode {
			mergeMissingYAMLConfig(current, value)
		}
	}
}

func setYAMLConfigPath(root *yaml.Node, dottedPath string, value *yaml.Node) {
	parts := bytes.Split([]byte(dottedPath), []byte("."))
	current := root
	for _, part := range parts[:len(parts)-1] {
		key := string(part)
		next := mappingNodeValue(current, key)
		if next == nil || next.Kind != yaml.MappingNode {
			next = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			setYAMLConfigKey(current, key, next)
		}
		current = next
	}
	setYAMLConfigKey(current, string(parts[len(parts)-1]), value)
}

func mappingNodeValueAtPath(root *yaml.Node, dottedPath string) *yaml.Node {
	current := root
	parts := bytes.Split([]byte(dottedPath), []byte("."))
	for _, part := range parts {
		current = mappingNodeValue(current, string(part))
		if current == nil {
			return nil
		}
	}
	return current
}

func takeYAMLConfigPath(root *yaml.Node, dottedPath string) *yaml.Node {
	parts := bytes.Split([]byte(dottedPath), []byte("."))
	current := root
	for _, part := range parts[:len(parts)-1] {
		current = mappingNodeValue(current, string(part))
		if current == nil || current.Kind != yaml.MappingNode {
			return nil
		}
	}
	key := string(parts[len(parts)-1])
	value := mappingNodeValue(current, key)
	if value != nil {
		removeYAMLConfigKey(current, key)
	}
	return value
}
