package config

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

const serverConfigHeader = "Base configuration. Files in server.d/ override it, credentials are in secrets.yml; see docs/configuration.md."

var legacyAppSecrets = struct {
	sync.Mutex
	values map[string]string
}{values: make(map[string]string)}

var migrationGeneratedSecrets = struct {
	sync.Mutex
	values map[string]map[string]struct{}
}{values: make(map[string]map[string]struct{})}

var configMigrationReasons = struct {
	sync.RWMutex
	values map[string]struct{}
}{values: make(map[string]struct{})}

// ConfigMigrationDegradedReasons returns public-safe migration health reasons.
func ConfigMigrationDegradedReasons() []string {
	configMigrationReasons.RLock()
	defer configMigrationReasons.RUnlock()
	values := make([]string, 0, len(configMigrationReasons.values))
	for reason := range configMigrationReasons.values {
		values = append(values, reason)
	}
	sort.Strings(values)
	return values
}

func markConfigMigrationDegraded(reason string) {
	configMigrationReasons.Lock()
	configMigrationReasons.values[reason] = struct{}{}
	configMigrationReasons.Unlock()
}

// ConsumeLegacyApplicationSecrets transfers values that migration must store in app_secrets.
func ConsumeLegacyApplicationSecrets() map[string]string {
	legacyAppSecrets.Lock()
	defer legacyAppSecrets.Unlock()
	values := legacyAppSecrets.values
	legacyAppSecrets.values = make(map[string]string)
	return values
}

func recordMigrationGeneratedSecret(configPath, name string) {
	migrationGeneratedSecrets.Lock()
	defer migrationGeneratedSecrets.Unlock()
	path := filepath.Clean(configPath)
	if migrationGeneratedSecrets.values[path] == nil {
		migrationGeneratedSecrets.values[path] = make(map[string]struct{})
	}
	migrationGeneratedSecrets.values[path][name] = struct{}{}
}

func consumeMigrationGeneratedSecrets(configPath string) []string {
	migrationGeneratedSecrets.Lock()
	defer migrationGeneratedSecrets.Unlock()
	path := filepath.Clean(configPath)
	values := migrationGeneratedSecrets.values[path]
	delete(migrationGeneratedSecrets.values, path)
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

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
	legacySources, _ := normalizeLegacyConfigSources(sources)
	target := serverConfigPath
	targetReadOnly := false
	for index, root := range legacySources {
		if root == nil || filepath.Base(sources[index].Path) == "secrets.yml" {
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
		if sources[index].Err != nil {
			return fmt.Errorf("cannot update %s because its supplying file %s is unreadable: %w", dottedPath, sources[index].Path, sources[index].Err)
		}
		target = sources[index].Path
		targetReadOnly = sources[index].ReadOnly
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

func migrateConfigLayout(path string) error {
	return migrateConfigLayoutWithWriter(path, writeAtomicPrivateFile)
}

func migrateConfigLayoutWithWriter(path string, writePrivate func(string, []byte) error) error {
	configMigrationReasons.Lock()
	configMigrationReasons.values = make(map[string]struct{})
	configMigrationReasons.Unlock()
	logicalPath := path
	migrateYamlToYml(path)
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		path, err = filepath.EvalSymlinks(path)
		if err != nil {
			return fmt.Errorf("resolve server configuration %s: %w", logicalPath, err)
		}
		info, err = os.Lstat(path)
		if err != nil {
			return err
		}
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("server configuration must be a regular file")
	}
	original, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(original, &document); err != nil {
		return nil
	}
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return nil
	}
	root := document.Content[0]
	before, err := yaml.Marshal(root)
	if err != nil {
		return err
	}
	secretsPath := filepath.Join(filepath.Dir(logicalPath), "secrets.yml")
	secrets, err := readExistingYAMLMapping(secretsPath)
	if err != nil {
		return fmt.Errorf("read secrets.yml before migration: %w", err)
	}
	configDir := filepath.Dir(logicalPath)
	var directoryIssues []yamlConfigIssue
	dropInDir, hasDropIns := resolveConfigDropInDirectory(configDir, &directoryIssues)
	dropInSources := readConfigDropInMigrationSources(dropInDir, hasDropIns)
	providerRoots := []*yaml.Node{root}
	for _, source := range dropInSources {
		providerRoots = append(providerRoots, source.Node)
	}
	providerPolicy := dnsProviderMigrationPolicyForRoots(providerRoots)
	if providerPolicy.conflict {
		markConfigMigrationDegraded("config_conflict")
		log.Printf("ERROR: configuration migration conflict between %s and %s across configuration sources", "server.ssl.dns01.provider", "server.ssl.letsencrypt.provider")
	}
	dnsLegacy := captureLegacyDNSCredentialPaths(root)
	applyLegacyConfigMigrationsWithDNSProviderPolicy(root, providerPolicy)
	applyEncryptedDNSCredentialMigrations(root, secrets)
	restoreUnmigratedDNSCredentialPaths(root, dnsLegacy)
	secretCandidates := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	secretChanged := false
	mainDNSMigrationFailed := false
	if _, generatedKey, encryptErr := encryptPlaintextDNSCredentials(root, secrets, providerRoots); encryptErr != nil {
		mainDNSMigrationFailed = true
		markConfigMigrationDegraded("config_migration_failed")
		log.Printf("ERROR: cannot migrate ssl.letsencrypt.dns_credentials in %s: encryption failed", logicalPath)
	} else if generatedKey {
		secretChanged = true
		recordMigrationGeneratedSecret(logicalPath, "security.encryption_key")
	}
	if !mainDNSMigrationFailed {
		secretChanged = extractConfigSecrets(root, secretCandidates, logicalPath) || secretChanged
	}
	changedDropIns := make(map[string]*yaml.Node)
	failedDNSDropIns := make(map[string]bool)
	if hasDropIns {
		var extractedFromDropIns bool
		var generatedKey bool
		changedDropIns, extractedFromDropIns, failedDNSDropIns, generatedKey = migrateSecretsFromDropIns(dropInDir, secretCandidates, secrets, providerPolicy, providerRoots)
		secretChanged = secretChanged || extractedFromDropIns
		if generatedKey {
			recordMigrationGeneratedSecret(logicalPath, "security.encryption_key")
		}
	}
	after, err := yaml.Marshal(root)
	if err != nil {
		return err
	}
	configChanged := !bytes.Equal(before, after)
	unmigratedDNS := hasUnmigratedDNSCredential(root) || mainDNSMigrationFailed
	mainProviderConflict := providerPolicy.conflict && hasLegacyDNSProviderAlias(root)
	conflictedDropIns := make([]string, 0)
	if providerPolicy.conflict {
		for _, source := range dropInSources {
			if !source.ReadOnly && hasLegacyDNSProviderAlias(source.Node) {
				conflictedDropIns = append(conflictedDropIns, source.Path)
			}
		}
	}
	if !configChanged && !secretChanged && len(changedDropIns) == 0 && !unmigratedDNS && !mainProviderConflict && len(conflictedDropIns) == 0 {
		return nil
	}

	if configChanged || unmigratedDNS || mainProviderConflict {
		backup := logicalPath + ".bak"
		if err := writePrivate(backup, original); err != nil {
			return fmt.Errorf("write configuration migration backup: %w", err)
		}
	}
	if secretChanged {
		mergeMissingYAMLConfig(secrets, secretCandidates)
		data, err := yaml.Marshal(secrets)
		if err != nil {
			return err
		}
		if err := writePrivate(secretsPath, data); err != nil {
			return fmt.Errorf("write secrets.yml: %w", err)
		}
	}
	if configChanged {
		encoded, err := yaml.Marshal(&document)
		if err != nil {
			return err
		}
		if err := writePrivate(path, encoded); err != nil {
			return err
		}
	}
	for changedPath, node := range changedDropIns {
		originalDropIn, err := os.ReadFile(changedPath)
		if err != nil {
			return fmt.Errorf("read configuration source %s before migration: %w", changedPath, err)
		}
		if err := writePrivate(changedPath+".bak", originalDropIn); err != nil {
			return fmt.Errorf("write configuration migration backup for %s: %w", changedPath, err)
		}
		if failedDNSDropIns[changedPath] {
			continue
		}
		data, err := yaml.Marshal(node)
		if err != nil {
			return err
		}
		if failedDNSDropIns[changedPath] && bytes.Equal(originalDropIn, data) {
			continue
		}
		if err := writePrivate(changedPath, data); err != nil {
			return fmt.Errorf("update configuration source %s: %w", changedPath, err)
		}
	}
	for _, conflictedPath := range conflictedDropIns {
		if _, changed := changedDropIns[conflictedPath]; changed {
			continue
		}
		originalDropIn, err := os.ReadFile(conflictedPath)
		if err != nil {
			return fmt.Errorf("read conflicting configuration source %s: %w", conflictedPath, err)
		}
		if err := writePrivate(conflictedPath+".bak", originalDropIn); err != nil {
			return fmt.Errorf("write configuration conflict backup for %s: %w", conflictedPath, err)
		}
	}
	return nil
}

type legacyDNSProviderMigrationPolicy struct {
	canonicalPresent bool
	conflict         bool
}

func dnsProviderMigrationPolicyForRoots(roots []*yaml.Node) legacyDNSProviderMigrationPolicy {
	policy := legacyDNSProviderMigrationPolicy{}
	aliases := []*yaml.Node{}
	for _, root := range roots {
		if mappingNodeValueAtPath(root, "ssl.letsencrypt.dns_provider") != nil ||
			mappingNodeValueAtPath(root, "server.ssl.letsencrypt.dns_provider") != nil {
			policy.canonicalPresent = true
		}
		for _, path := range []string{"server.ssl.dns01.provider", "server.ssl.letsencrypt.provider"} {
			if value := mappingNodeValueAtPath(root, path); value != nil {
				aliases = append(aliases, value)
			}
		}
	}
	if policy.canonicalPresent || len(aliases) < 2 {
		return policy
	}
	for _, value := range aliases[1:] {
		if !yamlNodesEqual(aliases[0], value) {
			policy.conflict = true
			break
		}
	}
	return policy
}

func hasLegacyDNSProviderAlias(root *yaml.Node) bool {
	return mappingNodeValueAtPath(root, "server.ssl.dns01.provider") != nil ||
		mappingNodeValueAtPath(root, "server.ssl.letsencrypt.provider") != nil
}

func readConfigDropInMigrationSources(directory string, enabled bool) []yamlConfigSource {
	if !enabled {
		return nil
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	sources := make([]yamlConfigSource, 0, len(entries))
	for _, entry := range entries {
		if !isYAMLConfigDropInName(entry.Name()) {
			continue
		}
		path := filepath.Join(directory, entry.Name())
		resolved, eligible, readOnly, err := resolveYAMLConfigDropIn(path)
		if err != nil || !eligible {
			continue
		}
		if node := readExistingYAMLMappingAt(resolved); node != nil {
			sources = append(sources, yamlConfigSource{Path: path, Node: node, ReadOnly: readOnly})
		}
	}
	return sources
}

func hasUnmigratedDNSCredential(root *yaml.Node) bool {
	for _, path := range []string{"server.ssl.dns01.credentials_encrypted", "server.ssl.letsencrypt.credentials_encrypted", "ssl.letsencrypt.credentials_encrypted"} {
		if mappingNodeValueAtPath(root, path) != nil {
			return true
		}
	}
	return false
}

func captureLegacyDNSCredentialPaths(root *yaml.Node) map[string]*yaml.Node {
	paths := []string{"server.ssl.dns01.credentials_encrypted", "server.ssl.letsencrypt.credentials_encrypted", "ssl.letsencrypt.credentials_encrypted"}
	values := make(map[string]*yaml.Node)
	for _, path := range paths {
		if value := mappingNodeValueAtPath(root, path); value != nil {
			values[path] = cloneYAMLConfigNode(value)
		}
	}
	return values
}

func restoreUnmigratedDNSCredentialPaths(root *yaml.Node, legacy map[string]*yaml.Node) {
	for originalPath, originalValue := range legacy {
		if mappingNodeValueAtPath(root, originalPath) != nil {
			continue
		}
		canonicalPath := strings.TrimPrefix(originalPath, "server.")
		remaining := mappingNodeValueAtPath(root, canonicalPath)
		if remaining == nil {
			if originalPath == "server.ssl.dns01.credentials_encrypted" {
				remaining = mappingNodeValueAtPath(root, "ssl.dns01.credentials_encrypted")
			} else {
				continue
			}
		}
		_ = takeYAMLConfigPath(root, canonicalPath)
		if originalPath == "server.ssl.dns01.credentials_encrypted" {
			_ = takeYAMLConfigPath(root, "ssl.dns01.credentials_encrypted")
		}
		setYAMLConfigPath(root, originalPath, originalValue)
		_ = remaining
	}
}

// MigrateConfigLayout renames legacy keys in place and extracts credentials.
func MigrateConfigLayout(path string) error {
	return migrateConfigLayout(path)
}

func applyLegacyConfigMigrations(root *yaml.Node) {
	if root == nil || root.Kind != yaml.MappingNode {
		return
	}
	providerPolicy := dnsProviderMigrationPolicyForRoots([]*yaml.Node{root})
	if providerPolicy.conflict {
		markConfigMigrationDegraded("config_conflict")
		log.Printf("ERROR: configuration migration conflict between %s and %s", "server.ssl.dns01.provider", "server.ssl.letsencrypt.provider")
	}
	applyLegacyConfigMigrationsWithDNSProviderPolicy(root, providerPolicy)
}

func normalizeLegacyConfigSources(sources []yamlConfigSource) ([]*yaml.Node, legacyDNSProviderMigrationPolicy) {
	roots := make([]*yaml.Node, len(sources))
	providerRoots := make([]*yaml.Node, 0, len(sources))
	for index, source := range sources {
		root := source.Node
		if source.Err != nil {
			root = cachedYAMLConfigSource(source.Path)
		}
		if root == nil {
			continue
		}
		roots[index] = cloneYAMLConfigNode(root)
		providerRoots = append(providerRoots, roots[index])
	}
	providerPolicy := dnsProviderMigrationPolicyForRoots(providerRoots)
	if providerPolicy.conflict {
		markConfigMigrationDegraded("config_conflict")
	}
	for _, root := range roots {
		applyLegacyConfigMigrationsWithDNSProviderPolicy(root, providerPolicy)
	}
	return roots, providerPolicy
}

func applyLegacyConfigMigrationsWithDNSProviderPolicy(root *yaml.Node, providerPolicy legacyDNSProviderMigrationPolicy) {
	if root == nil || root.Kind != yaml.MappingNode {
		return
	}
	flattenTopLevelContactWebhooks(root)
	if takeYAMLConfigPath(root, "server.security.webhook_secret") != nil {
		log.Printf("AUDIT: config.secret_migrated key=server.security.webhook_secret")
	}
	providerConflict := migrateLegacyDNSProviderAliases(root, providerPolicy)
	var conflictedProviders [2]*yaml.Node
	if providerConflict {
		conflictedProviders[0] = cloneYAMLConfigNode(mappingNodeValueAtPath(root, "server.ssl.dns01.provider"))
		conflictedProviders[1] = cloneYAMLConfigNode(mappingNodeValueAtPath(root, "server.ssl.letsencrypt.provider"))
	}
	move := func(from, to string) {
		if value := takeYAMLConfigPath(root, from); value != nil && mappingNodeValueAtPath(root, to) == nil {
			setYAMLConfigPath(root, to, value)
		}
	}
	remove := func(path string) { _ = takeYAMLConfigPath(root, path) }
	for _, pair := range [][2]string{
		{"server.email.smtp.host", "notify.email.smtp_host"},
		{"server.email.smtp.port", "notify.email.smtp_port"},
		{"server.email.smtp.username", "notify.email.smtp_username"},
		{"server.email.smtp.password", "notify.email.smtp_password"},
		{"server.email.smtp.tls", "notify.email.smtp_tls"},
		{"server.email.from_name", "notify.email.from_name"},
		{"server.email.from_email", "notify.email.from_email"},
		{"server.notifications.email.smtp.host", "notify.email.smtp_host"},
		{"server.notifications.email.smtp.port", "notify.email.smtp_port"},
		{"server.notifications.email.smtp.username", "notify.email.smtp_username"},
		{"server.notifications.email.smtp.password", "notify.email.smtp_password"},
		{"server.notifications.email.smtp.tls", "notify.email.smtp_tls"},
		{"server.notifications.email.from_name", "notify.email.from_name"},
		{"server.notifications.email.from_email", "notify.email.from_email"},
		{"server.logging", "server.logs"},
		{"server.schedule", "server.scheduler"},
		{"server.web.cookie_consent.message", "server.privacy.consent.message"},
		{"server.web.cookie_consent.policy_url", "server.privacy.consent.policy_url"},
		{"server.security_headers.hsts", "web.hsts.enabled"},
		{"server.security_headers.hsts_max_age", "web.hsts.max_age_seconds"},
		{"server.security.hsts", "web.hsts"},
		{"server.security.nel", "web.headers.nel"},
		{"server.security.headers.clear_site_data", "web.headers.clear_site_data"},
		{"database", "server.database"},
		{"server.title", "server.branding.title"},
		{"server.description", "server.branding.description"},
		{"server.seo.opengraph.image", "server.seo.og_image"},
		{"server.seo.twitter.site", "server.seo.twitter_handle"},
		{"server.branding.logo_url", "server.branding.logo"},
		{"server.branding.favicon_url", "server.branding.favicon"},
		{"server.branding.primary_color", "web.ui.accent"},
		{"web.favicon_url", "server.branding.favicon"},
		{"web.ui.favicon", "server.branding.favicon"},
		{"web.ui.logo", "server.branding.logo"},
		{"server.admin.email", "server.contact.admin.email"},
	} {
		move(pair[0], pair[1])
	}
	migrateFlatDNSCredentials(root)
	if value := takeYAMLConfigPath(root, "server.cors"); value != nil && mappingNodeValueAtPath(root, "web.cors") == nil {
		setYAMLConfigPath(root, "web.cors", value)
	}
	_ = takeYAMLConfigPath(root, "server.csrf")
	_ = takeYAMLConfigPath(root, "web.csrf")
	flattenClearSiteDataHeaders(root)
	move("server.logs.access_format", "server.logs.access.format")
	database := mappingNodeValueAtPath(root, "server.database")
	migrateDatabaseSection(database)
	migrateDatabaseSection(mappingNodeValueAtPath(root, "db"))
	if value := takeYAMLConfigPath(root, "server.web"); value != nil {
		web := mappingNodeValue(root, "web")
		if web == nil || web.Kind != yaml.MappingNode {
			web = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			setYAMLConfigKey(root, "web", web)
		}
		mergeMissingYAMLConfig(web, value)
	}
	migrateLegacyNEL(root)
	flattenClearSiteDataHeaders(root)
	if value := takeYAMLConfigPath(root, "server.https_port"); value != nil {
		port := mappingNodeValueAtPath(root, "server.port")
		if port != nil && port.Kind == yaml.ScalarNode && !strings.Contains(port.Value, ",") {
			primary, primaryErr := strconv.Atoi(strings.TrimSpace(port.Value))
			if extra, err := strconv.Atoi(strings.TrimSpace(value.Value)); err == nil && extra > 0 {
				if primaryErr == nil && primary >= 0 {
					port.Value += "," + strconv.Itoa(extra)
					port.Tag = "!!str"
				}
			}
		}
	}
	if legacy := takeYAMLConfigPath(root, "server.seo.default_title"); legacy != nil && (mappingNodeValueAtPath(root, "server.branding.title") == nil || mappingNodeValueAtPath(root, "server.branding.title").Value == "") {
		setYAMLConfigPath(root, "server.branding.title", legacy)
	}
	if legacy := takeYAMLConfigPath(root, "server.seo.default_description"); legacy != nil && (mappingNodeValueAtPath(root, "server.branding.description") == nil || mappingNodeValueAtPath(root, "server.branding.description").Value == "") {
		setYAMLConfigPath(root, "server.branding.description", legacy)
	}
	if legacy := takeYAMLConfigPath(root, "server.branding.footer_text"); legacy != nil {
		if mappingNodeValueAtPath(root, "server.branding.content.footer") == nil {
			content := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			setYAMLConfigKey(content, "format", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "html"})
			setYAMLConfigKey(content, "body", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "<p>" + html.EscapeString(legacy.Value) + "</p>"})
			setYAMLConfigPath(root, "server.branding.content.footer", content)
		}
	}
	if legacy := takeYAMLConfigPath(root, "web.footer.custom_html"); legacy != nil && mappingNodeValueAtPath(root, "server.branding.content.footer") == nil {
		setYAMLConfigPath(root, "server.branding.content.footer.format", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "html"})
		setYAMLConfigPath(root, "server.branding.content.footer.body", legacy)
	}
	for _, page := range []string{"about", "privacy", "terms"} {
		if legacy := takeYAMLConfigPath(root, "server.pages."+page+".content"); legacy != nil {
			if mappingNodeValueAtPath(root, "server.branding.content."+page) == nil {
				setYAMLConfigPath(root, "server.branding.content."+page+".format", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "md"})
				setYAMLConfigPath(root, "server.branding.content."+page+".body", legacy)
			}
		}
	}
	if tasks := mappingNodeValueAtPath(root, "server.scheduler.tasks"); tasks != nil && tasks.Kind == yaml.MappingNode {
		defaultData, _ := yaml.Marshal(defaultSchedulerConfig().Tasks)
		var defaultDocument yaml.Node
		_ = yaml.Unmarshal(defaultData, &defaultDocument)
		var defaultTasks *yaml.Node
		if len(defaultDocument.Content) > 0 {
			defaultTasks = defaultDocument.Content[0]
		}
		for index := 0; index+1 < len(tasks.Content); index += 2 {
			taskName := tasks.Content[index].Value
			task := tasks.Content[index+1]
			if task.Kind != yaml.MappingNode {
				continue
			}
			allowed := map[string]bool{"enabled": true, "schedule": true, "retry_on_fail": true, "retry_delay": true, "timeout": true}
			for fieldIndex := 0; fieldIndex+1 < len(task.Content); {
				if !allowed[task.Content[fieldIndex].Value] {
					task.Content = append(task.Content[:fieldIndex], task.Content[fieldIndex+2:]...)
					continue
				}
				fieldIndex += 2
			}
			if defaultTask := mappingNodeValue(defaultTasks, taskName); defaultTask != nil && yamlNodesEqual(task, defaultTask) {
				tasks.Content = append(tasks.Content[:index], tasks.Content[index+2:]...)
				index -= 2
			}
		}
	}
	for _, key := range []string{"installation_secret", "installation_secret_previous", "installation_secret_previous_expires", "encryption_key_previous", "encryption_key_previous_expires"} {
		path := "server.security." + key
		if value := takeYAMLConfigPath(root, path); value != nil && value.Kind == yaml.ScalarNode && value.Tag != "!!null" {
			legacyAppSecrets.Lock()
			legacyAppSecrets.values[key] = value.Value
			legacyAppSecrets.Unlock()
		}
	}
	for _, path := range []string{
		"server.web.cookie_consent.enabled", "server.security_headers", "server.security.headers", "server.security.installation_secret",
		"server.security.installation_secret_previous", "server.security.installation_secret_previous_expires",
		"server.security.encryption_key_previous", "server.security.encryption_key_previous_expires", "server.seo.enabled",
		"server.seo.opengraph.description", "server.seo.sitemap.enabled", "server.seo.feed.enabled",
		"server.branding.theme_color", "server.branding.source_code_url", "server.admin.path", "server.admin.password", "server.admin.token",
		"server.admin.username", "server.admin.two_factor", "web.llms.enabled", "server.privacy.content", "server.mcp",
		"server.rate_limit.enabled", "server.rate_limit.requests", "server.rate_limit.window", "server.scheduler.enabled", "server.maintenance_mode",
		"server.i18n.auto_detect", "server.i18n.rtl_languages", "server.i18n.show_selector", "server.i18n.translations_dir",
		"server.geoip.dir", "server.geoip.databases", "server.geoip.country_mode", "server.metrics.endpoint",
		"server.notifications.email_enabled", "server.notifications.webhook_enabled", "server.secret_key", "web.permissions_policy", "web.honor_dnt", "web.robots.ai_bots",
	} {
		remove(path)
	}
	migrateGeneralServerSections(root)
	if metrics := mappingNodeValue(root, "metrics"); metrics != nil {
		migrateMetricsSection(metrics)
	}
	if legacy := takeYAMLConfigPath(root, "web.footer.custom_html"); legacy != nil && mappingNodeValueAtPath(root, "branding.content.footer") == nil {
		setYAMLConfigPath(root, "branding.content.footer.format", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "html"})
		setYAMLConfigPath(root, "branding.content.footer.body", legacy)
	}
	if scheduler := mappingNodeValue(root, "scheduler"); scheduler != nil && scheduler.Kind == yaml.MappingNode {
		if compression := takeYAMLConfigPath(scheduler, "log_rotation.compress"); compression != nil {
			if mappingNodeValueAtPath(root, "log.compress") == nil && mappingNodeValueAtPath(root, "log.audit.compress") == nil {
				setYAMLConfigPath(root, "log.compress", compression)
			}
			if rotation := mappingNodeValue(scheduler, "log_rotation"); rotation != nil && len(rotation.Content) == 0 {
				removeYAMLConfigKey(scheduler, "log_rotation")
			}
		}
	}
	for _, path := range []string{
		"log.include_debug", "metrics.endpoint", "mcp", "limit.enabled", "limit.requests", "limit.window", "limit.auth",
		"rate_limit.auth", "limits.auth", "db.sqlite", "db.cache.enabled", "db.cache.offline_mode", "geoip.enabled",
		"scheduler.enabled", "web.llms.enabled", "web.permissions_policy", "web.honor_dnt", "web.robots.ai_bots",
	} {
		remove(path)
	}
	if providerConflict {
		_ = takeYAMLConfigPath(root, "ssl.dns01.provider")
		_ = takeYAMLConfigPath(root, "ssl.letsencrypt.provider")
		if conflictedProviders[0] != nil {
			setYAMLConfigPath(root, "server.ssl.dns01.provider", conflictedProviders[0])
		}
		if conflictedProviders[1] != nil {
			setYAMLConfigPath(root, "server.ssl.letsencrypt.provider", conflictedProviders[1])
		}
	}
}

func flattenTopLevelContactWebhooks(root *yaml.Node) {
	contact := mappingNodeValue(root, "contact")
	if contact == nil || contact.Kind != yaml.MappingNode {
		return
	}
	for index := 0; index+1 < len(contact.Content); index += 2 {
		role := contact.Content[index+1]
		if role.Kind != yaml.MappingNode {
			continue
		}
		webhooks := mappingNodeValue(role, "webhooks")
		if webhooks == nil || webhooks.Kind != yaml.MappingNode {
			continue
		}
		for hookIndex := 0; hookIndex+1 < len(webhooks.Content); hookIndex += 2 {
			name := "webhooks_" + webhooks.Content[hookIndex].Value
			if mappingNodeValue(role, name) == nil {
				setYAMLConfigKey(role, name, cloneYAMLConfigNode(webhooks.Content[hookIndex+1]))
			}
		}
		removeYAMLConfigKey(role, "webhooks")
	}
}

func flattenClearSiteDataHeaders(root *yaml.Node) {
	headers := mappingNodeValueAtPath(root, "web.headers")
	clearSiteData := mappingNodeValue(headers, "clear_site_data")
	if clearSiteData == nil || clearSiteData.Kind != yaml.MappingNode {
		return
	}
	for index := 0; index+1 < len(clearSiteData.Content); index += 2 {
		name := "clear_site_data_" + clearSiteData.Content[index].Value
		if mappingNodeValue(headers, name) == nil {
			setYAMLConfigKey(headers, name, cloneYAMLConfigNode(clearSiteData.Content[index+1]))
		}
	}
	removeYAMLConfigKey(headers, "clear_site_data")
}

func migrateFlatDNSCredentials(root *yaml.Node) {
	letsencrypt := mappingNodeValueAtPath(root, "ssl.letsencrypt")
	if letsencrypt == nil || letsencrypt.Kind != yaml.MappingNode {
		return
	}
	credentials := mappingNodeValue(letsencrypt, "dns_credentials")
	for index := 0; index+1 < len(letsencrypt.Content); {
		key := letsencrypt.Content[index].Value
		const prefix = "dns_credentials_"
		if !strings.HasPrefix(key, prefix) {
			index += 2
			continue
		}
		name := strings.TrimPrefix(key, prefix)
		if name == "" {
			index += 2
			continue
		}
		value := letsencrypt.Content[index+1]
		if credentials == nil {
			credentials = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			setYAMLConfigKey(letsencrypt, "dns_credentials", credentials)
		}
		if mappingNodeValue(credentials, name) == nil {
			setYAMLConfigKey(credentials, name, value)
		} else {
			log.Printf("WARN: canonical ssl.letsencrypt.dns_credentials.%s wins over flat legacy key ssl.letsencrypt.%s", name, key)
		}
		letsencrypt.Content = append(letsencrypt.Content[:index], letsencrypt.Content[index+2:]...)
	}
}

func migrateLegacyNEL(root *yaml.Node) {
	legacy := mappingNodeValueAtPath(root, "web.headers.nel")
	if legacy == nil || legacy.Kind != yaml.MappingNode {
		return
	}
	for index := 0; index+1 < len(legacy.Content); index += 2 {
		key := legacy.Content[index].Value
		canonical := "web.headers.nel_" + key
		if mappingNodeValueAtPath(root, canonical) == nil {
			setYAMLConfigPath(root, canonical, cloneYAMLConfigNode(legacy.Content[index+1]))
		}
	}
	_ = takeYAMLConfigPath(root, "web.headers.nel")
}

func migrateLegacyDNSProviderAliases(root *yaml.Node, policy legacyDNSProviderMigrationPolicy) bool {
	paths := []string{"server.ssl.dns01.provider", "server.ssl.letsencrypt.provider"}
	values := []*yaml.Node{mappingNodeValueAtPath(root, paths[0]), mappingNodeValueAtPath(root, paths[1])}
	canonical := mappingNodeValueAtPath(root, "ssl.letsencrypt.dns_provider")
	if policy.conflict {
		return true
	}
	if !policy.canonicalPresent && canonical == nil {
		chosen := values[0]
		if chosen == nil {
			chosen = values[1]
		}
		if chosen != nil {
			setYAMLConfigPath(root, "ssl.letsencrypt.dns_provider", cloneYAMLConfigNode(chosen))
		}
	}
	for _, path := range paths {
		_ = takeYAMLConfigPath(root, path)
	}
	return false
}

func applyEncryptedDNSCredentialMigrations(root, secrets *yaml.Node) {
	paths := []string{"server.ssl.dns01.credentials_encrypted", "server.ssl.letsencrypt.credentials_encrypted", "ssl.dns01.credentials_encrypted", "ssl.letsencrypt.credentials_encrypted"}
	for _, legacyPath := range paths {
		legacy := mappingNodeValueAtPath(root, legacyPath)
		if legacy == nil {
			continue
		}
		provider := mappingNodeValueAtPath(root, "ssl.letsencrypt.dns_provider")
		if provider == nil {
			provider = mappingNodeValueAtPath(root, "server.ssl.dns01.provider")
		}
		keyNode := mappingNodeValueAtPath(secrets, "security.encryption_key")
		if keyNode == nil {
			keyNode = mappingNodeValueAtPath(secrets, "server.security.encryption_key")
		}
		if keyNode == nil {
			keyNode = mappingNodeValueAtPath(root, "security.encryption_key")
		}
		if keyNode == nil {
			keyNode = mappingNodeValueAtPath(root, "server.security.encryption_key")
		}
		plain, key, err := decryptEncryptedDNSJSON(legacy.Value, scalarNodeValue(keyNode))
		if provider == nil || !validDNSProviderID(provider.Value) || err != nil {
			markConfigMigrationDegraded("config_migration_failed")
			log.Printf("ERROR: cannot migrate %s: provider, decryption, or credential JSON is invalid", legacyPath)
			continue
		}
		existing := mappingNodeValueAtPath(root, "ssl.letsencrypt.dns_credentials")
		if existing == nil {
			existing = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		}
		valid := true
		for name := range plain {
			if mappingNodeValue(existing, name) != nil {
				valid = false
				break
			}
		}
		if !valid {
			markConfigMigrationDegraded("config_migration_failed")
			log.Printf("ERROR: cannot migrate %s: credential names collide with ssl.letsencrypt.dns_credentials", legacyPath)
			continue
		}
		sealedValues := make(map[string]string, len(plain))
		for name, value := range plain {
			sealed, sealErr := encryptDNSCredential(key, value)
			if sealErr != nil {
				valid = false
				break
			}
			sealedValues[name] = sealed
		}
		if !valid {
			markConfigMigrationDegraded("config_migration_failed")
			log.Printf("ERROR: cannot migrate %s: credential encryption failed", legacyPath)
			continue
		}
		for name, sealed := range sealedValues {
			setYAMLConfigKey(existing, name, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: sealed})
		}
		setYAMLConfigPath(root, "ssl.letsencrypt.dns_credentials", existing)
		_ = takeYAMLConfigPath(root, legacyPath)
	}
}

func scalarNodeValue(node *yaml.Node) string {
	if node == nil || node.Kind != yaml.ScalarNode {
		return ""
	}
	return node.Value
}

func decryptEncryptedDNSJSON(value, encodedKey string) (map[string]string, []byte, error) {
	if !strings.HasPrefix(value, "enc:v1:") || encodedKey == "" {
		return nil, nil, fmt.Errorf("encrypted DNS credentials or key is missing")
	}
	key, err := base64.StdEncoding.DecodeString(encodedKey)
	if err != nil || len(key) != 32 {
		return nil, nil, fmt.Errorf("invalid DNS credential encryption key")
	}
	sealed, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(value, "enc:v1:"))
	if err != nil {
		return nil, nil, fmt.Errorf("invalid encrypted DNS credentials")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, err
	}
	if len(sealed) < gcm.NonceSize()+gcm.Overhead() {
		return nil, nil, fmt.Errorf("invalid encrypted DNS credentials")
	}
	plain, err := gcm.Open(nil, sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():], nil)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot decrypt DNS credentials")
	}
	var values map[string]string
	if err := json.Unmarshal(plain, &values); err != nil || values == nil {
		return nil, nil, fmt.Errorf("DNS credentials must be a JSON string map")
	}
	for name := range values {
		if !validDNSCredentialName(name) {
			return nil, nil, fmt.Errorf("invalid DNS credential name")
		}
	}
	return values, key, nil
}

func encryptPlaintextDNSCredentials(source, secrets *yaml.Node, roots []*yaml.Node) (bool, bool, error) {
	credentials := mappingNodeValueAtPath(source, "ssl.letsencrypt.dns_credentials")
	if credentials == nil || credentials.Kind != yaml.MappingNode {
		return false, false, nil
	}
	needsEncryption := false
	for index := 0; index+1 < len(credentials.Content); index += 2 {
		name, value := credentials.Content[index].Value, credentials.Content[index+1]
		if name != "DNSUPDATE_TSIG_FILE" && value.Kind == yaml.ScalarNode && value.Tag == "!!str" && !strings.HasPrefix(value.Value, "enc:v1:") {
			needsEncryption = true
		}
	}
	if !needsEncryption {
		return false, false, nil
	}
	var encodedKey string
	for _, root := range append([]*yaml.Node{secrets}, roots...) {
		for _, path := range []string{"security.encryption_key", "server.security.encryption_key"} {
			if key := mappingNodeValueAtPath(root, path); key != nil {
				encodedKey = scalarNodeValue(key)
				if encodedKey != "" {
					break
				}
			}
		}
		if encodedKey != "" {
			break
		}
	}
	generatedKey := false
	var key []byte
	if encodedKey == "" {
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return false, false, fmt.Errorf("generate configuration encryption key: %w", err)
		}
		encodedKey = base64.StdEncoding.EncodeToString(key)
		generatedKey = true
	} else {
		var err error
		key, err = base64.StdEncoding.DecodeString(encodedKey)
		if err != nil || len(key) != 32 {
			return false, false, fmt.Errorf("existing configuration encryption key is invalid")
		}
	}
	sealed := make(map[string]string)
	for index := 0; index+1 < len(credentials.Content); index += 2 {
		name, value := credentials.Content[index].Value, credentials.Content[index+1]
		if name == "DNSUPDATE_TSIG_FILE" || value.Kind != yaml.ScalarNode || value.Tag != "!!str" || strings.HasPrefix(value.Value, "enc:v1:") {
			continue
		}
		ciphertext, err := encryptDNSCredential(key, value.Value)
		if err != nil {
			return false, false, fmt.Errorf("encrypt ssl.letsencrypt.dns_credentials")
		}
		sealed[name] = ciphertext
	}
	for name, ciphertext := range sealed {
		setYAMLConfigKey(credentials, name, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: ciphertext})
	}
	if generatedKey {
		setYAMLConfigPath(secrets, "security.encryption_key", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: encodedKey})
		setYAMLConfigPath(secrets, "security.encryption_key_version", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: "1"})
	}
	return len(sealed) > 0, generatedKey, nil
}

func validDNSProviderID(value string) bool {
	if value == "" || value != strings.ToLower(value) {
		return false
	}
	for _, char := range value {
		if char >= 'a' && char <= 'z' || char >= '0' && char <= '9' || char == '-' || char == '_' {
			continue
		}
		return false
	}
	return true
}

func validDNSCredentialName(value string) bool {
	if value == "" || value[0] < 'A' || value[0] > 'Z' {
		return false
	}
	for _, char := range value {
		if char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '_' {
			continue
		}
		return false
	}
	return true
}

func migrateDatabaseSection(database *yaml.Node) {
	if database == nil || database.Kind != yaml.MappingNode {
		return
	}
	if legacyType := mappingNodeValue(database, "type"); legacyType != nil && mappingNodeValue(database, "driver") == nil {
		setYAMLConfigKey(database, "driver", cloneYAMLConfigNode(legacyType))
		removeYAMLConfigKey(database, "type")
	}
	if primary := mappingNodeValue(database, "primary"); primary != nil && primary.Kind == yaml.MappingNode {
		mergeMissingYAMLConfig(database, primary)
		removeYAMLConfigKey(database, "primary")
	}
}

func migrateGeneralServerSections(root *yaml.Node) {
	server := yamlConfigMappingValues(root)["server"]
	if server == nil || server.Kind != yaml.MappingNode {
		return
	}
	identity := map[string]bool{"fqdn": true, "port": true, "address": true, "mode": true, "baseurl": true, "api_version": true, "daemonize": true, "pid": true, "token": true}
	renamed := map[string]string{"logs": "log", "database": "db", "rate_limit": "limit", "limits": "limit", "notifications": "notify", "users": "user", "orgs": "org", "pages": "page", "tokens": "token", "trusted_proxies": "proxy"}
	for index := 0; index+1 < len(server.Content); {
		oldKey, value := server.Content[index].Value, server.Content[index+1]
		if identity[oldKey] {
			index += 2
			continue
		}
		section := oldKey
		if renamed[section] != "" {
			section = renamed[section]
		}
		if section == "logs" {
			section = "log"
		}
		if section == "proxy" && value.Kind == yaml.MappingNode {
			if trusted := mappingNodeValue(value, "trusted"); trusted == nil {
				if additional := mappingNodeValue(value, "additional"); additional != nil {
					setYAMLConfigKey(value, "trusted", cloneYAMLConfigNode(additional))
				}
			}
			if header := mappingNodeValue(value, "ip_header"); header == nil {
				if legacyHeader := mappingNodeValue(value, "client_ip_header"); legacyHeader != nil {
					setYAMLConfigKey(value, "ip_header", cloneYAMLConfigNode(legacyHeader))
				}
			}
			removeYAMLConfigKey(value, "additional")
			removeYAMLConfigKey(value, "client_ip_header")
		}
		if section == "log" {
			migrateLogSection(value)
			migrateLegacyLoki(root, value)
		}
		if section == "metrics" {
			migrateMetricsSection(value)
		}
		if section == "notify" {
			flattenRuntimeNotificationConfig(value)
		}
		if section == "scheduler" {
			migrateScheduleSection(value)
		}
		if section == "backup" && value.Kind == yaml.MappingNode {
			if password := takeYAMLConfigPath(value, "encryption_password"); password != nil && mappingNodeValueAtPath(value, "encryption.password") == nil {
				setYAMLConfigPath(value, "encryption.password", password)
			}
		}
		if section == "contact" && value.Kind == yaml.MappingNode {
			for roleIndex := 0; roleIndex+1 < len(value.Content); roleIndex += 2 {
				role := value.Content[roleIndex+1]
				if role.Kind != yaml.MappingNode {
					continue
				}
				webhooks := mappingNodeValue(role, "webhooks")
				if webhooks == nil || webhooks.Kind != yaml.MappingNode {
					continue
				}
				for hookIndex := 0; hookIndex+1 < len(webhooks.Content); hookIndex += 2 {
					setYAMLConfigKey(role, "webhooks_"+webhooks.Content[hookIndex].Value, webhooks.Content[hookIndex+1])
				}
				removeYAMLConfigKey(role, "webhooks")
			}
		}
		canonicalPath := section
		if oldKey == "pidfile" {
			canonicalPath = "server.pid"
		}
		if existing := mappingNodeValueAtPath(root, canonicalPath); existing == nil {
			setYAMLConfigPath(root, canonicalPath, value)
		} else if existing.Kind == yaml.MappingNode && value.Kind == yaml.MappingNode {
			mergeMissingYAMLConfig(existing, value)
		}
		removeYAMLConfigKey(server, oldKey)
		index = 0
	}
	normalizeCanonicalDepth(root)
}

func migrateLegacyLoki(root, logs *yaml.Node) {
	legacy := takeYAMLConfigPath(logs, "loki")
	if legacy == nil {
		return
	}
	if legacy.Kind == yaml.MappingNode {
		moveYAMLConfigKey(legacy, "push_url", "url")
		moveYAMLConfigKey(legacy, "tenant_id", "tenant")
		moveYAMLConfigKey(legacy, "auth_bearer_token", "token.push")
	}
	current := mappingNodeValueAtPath(root, "metrics.loki")
	if current == nil {
		setYAMLConfigPath(root, "metrics.loki", legacy)
	} else if current.Kind == yaml.MappingNode && legacy.Kind == yaml.MappingNode {
		mergeMissingYAMLConfig(current, legacy)
	}
}

func canonicalizeRuntimeConfigNode(root *yaml.Node) {
	if root == nil || root.Kind != yaml.MappingNode {
		return
	}
	server := yamlConfigMappingValues(root)["server"]
	if server == nil || server.Kind != yaml.MappingNode {
		return
	}
	if notifications := mappingNodeValue(server, "notifications"); notifications != nil && notifications.Kind == yaml.MappingNode {
		flattenRuntimeNotificationConfig(notifications)
	}
	if backup := mappingNodeValue(server, "backup"); backup != nil && backup.Kind == yaml.MappingNode {
		if password := takeYAMLConfigPath(backup, "encryption_password"); password != nil {
			setYAMLConfigPath(backup, "encryption.password", password)
		}
	}
	if contact := mappingNodeValue(server, "contact"); contact != nil && contact.Kind == yaml.MappingNode {
		for index := 0; index+1 < len(contact.Content); index += 2 {
			role := contact.Content[index+1]
			webhooks := mappingNodeValue(role, "webhooks")
			if webhooks == nil || webhooks.Kind != yaml.MappingNode {
				continue
			}
			for hookIndex := 0; hookIndex+1 < len(webhooks.Content); hookIndex += 2 {
				setYAMLConfigKey(role, "webhooks_"+webhooks.Content[hookIndex].Value, webhooks.Content[hookIndex+1])
			}
			removeYAMLConfigKey(role, "webhooks")
		}
	}
	migrateGeneralServerSections(root)
}

func flattenRuntimeNotificationConfig(notifications *yaml.Node) {
	if notifications == nil || notifications.Kind != yaml.MappingNode {
		return
	}
	if email := mappingNodeValue(notifications, "email"); email != nil && email.Kind == yaml.MappingNode {
		if smtp := mappingNodeValue(email, "smtp"); smtp != nil && smtp.Kind == yaml.MappingNode {
			for _, key := range []string{"host", "port", "username", "password", "tls"} {
				if value := mappingNodeValue(smtp, key); value != nil {
					setYAMLConfigPath(notifications, "email.smtp_"+key, value)
				}
			}
			removeYAMLConfigKey(email, "smtp")
		}
		if from := mappingNodeValue(email, "from"); from != nil && from.Kind == yaml.MappingNode {
			for _, key := range []string{"name", "email"} {
				if value := mappingNodeValue(from, key); value != nil {
					setYAMLConfigPath(notifications, "email.from_"+key, value)
				}
			}
			removeYAMLConfigKey(email, "from")
		}
	}
}

func migrateLogSection(value *yaml.Node) {
	if value == nil || value.Kind != yaml.MappingNode {
		return
	}
	for index := 0; index+1 < len(value.Content); index += 2 {
		kind := value.Content[index+1]
		if kind.Kind == yaml.MappingNode {
			moveYAMLConfigKey(kind, "filename", "file")
			moveYAMLConfigKey(kind, "format", "type")
		}
	}
	moveYAMLConfigKey(value, "level", "level")
	moveYAMLConfigKey(value, "access_format", "access.type")
}

func migrateMetricsSection(value *yaml.Node) {
	if value == nil || value.Kind != yaml.MappingNode {
		return
	}
	if auth := mappingNodeValue(value, "auth"); auth != nil && auth.Kind == yaml.MappingNode {
		tokens := mappingNodeValue(auth, "tokens")
		if tokens != nil && tokens.Kind == yaml.MappingNode {
			for index := 0; index+1 < len(tokens.Content); {
				service := tokens.Content[index].Value
				target := service + ".token"
				if service == "loki" {
					target = "loki.token.pull"
				}
				if mappingNodeValueAtPath(value, target) == nil {
					setYAMLConfigPath(value, target, tokens.Content[index+1])
				}
				index += 2
			}
			removeYAMLConfigKey(auth, "tokens")
		}
		removeYAMLConfigKey(value, "auth")
	}
	if loki := mappingNodeValue(value, "loki"); loki != nil && loki.Kind == yaml.MappingNode {
		moveYAMLConfigKey(loki, "push_url", "url")
		moveYAMLConfigKey(loki, "tenant_id", "tenant")
		moveYAMLConfigKey(loki, "auth_bearer_token", "token.push")
		if token := mappingNodeValue(loki, "token"); token != nil && token.Kind == yaml.ScalarNode {
			moveYAMLConfigKey(loki, "token", "token.push")
		}
	}
}

func migrateScheduleSection(value *yaml.Node) {
	if value == nil || value.Kind != yaml.MappingNode {
		return
	}
	knownTasks := defaultSchedulerConfig().Tasks
	for index := 0; index+1 < len(value.Content); index += 2 {
		name, task := value.Content[index].Value, value.Content[index+1]
		if name == "tasks" || name == "timezone" || name == "catch_up_window" || task.Kind == yaml.MappingNode {
			continue
		}
		if _, ok := knownTasks[name]; !ok {
			log.Printf("WARN: unknown legacy scheduler task %q preserved in configuration migration backup", name)
			removeYAMLConfigKey(value, name)
			index -= 2
			continue
		}
		if task.Kind != yaml.ScalarNode || task.Tag != "!!str" || !isSchedulerScheduleValid(task.Value, time.UTC) {
			log.Printf("WARN: invalid legacy scheduler schedule for %q preserved in configuration migration backup", name)
			removeYAMLConfigKey(value, name)
			index -= 2
			continue
		}
		converted := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		setYAMLConfigKey(converted, "schedule", cloneYAMLConfigNode(task))
		setYAMLConfigKey(value, name, converted)
	}
	if tasks := mappingNodeValue(value, "tasks"); tasks != nil {
		if tasks.Kind != yaml.MappingNode {
			log.Printf("WARN: invalid legacy scheduler tasks mapping preserved in configuration migration backup")
			removeYAMLConfigKey(value, "tasks")
			return
		}
		for index := 0; index+1 < len(tasks.Content); index += 2 {
			name, task := tasks.Content[index].Value, tasks.Content[index+1]
			if _, ok := knownTasks[name]; !ok {
				log.Printf("WARN: unknown legacy scheduler task %q preserved in configuration migration backup", name)
				tasks.Content = append(tasks.Content[:index], tasks.Content[index+2:]...)
				index -= 2
				continue
			}
			if task.Kind != yaml.MappingNode {
				log.Printf("WARN: invalid legacy scheduler task %q preserved in configuration migration backup", name)
				tasks.Content = append(tasks.Content[:index], tasks.Content[index+2:]...)
				index -= 2
				continue
			}
			if schedule := mappingNodeValue(task, "schedule"); schedule != nil && (schedule.Kind != yaml.ScalarNode || schedule.Tag != "!!str" || !isSchedulerScheduleValid(schedule.Value, time.UTC)) {
				log.Printf("WARN: invalid legacy scheduler schedule for %q preserved in configuration migration backup", name)
				removeYAMLConfigKey(task, "schedule")
			}
			if mappingNodeValue(task, "timeout") == nil {
				setYAMLConfigKey(task, "timeout", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "1h"})
			}
			if mappingNodeValue(value, name) == nil {
				setYAMLConfigKey(value, name, cloneYAMLConfigNode(task))
			}
		}
		removeYAMLConfigKey(value, "tasks")
	}
}

func moveYAMLConfigKey(node *yaml.Node, from, to string) {
	if value := takeYAMLConfigPath(node, from); value != nil && mappingNodeValueAtPath(node, to) == nil {
		setYAMLConfigPath(node, to, value)
	}
}

func normalizeCanonicalDepth(root *yaml.Node) {
	sections := yamlConfigMappingValues(root)
	for section, value := range sections {
		if section == "branding" || section == "seo" {
			continue
		}
		flattenYAMLConfigDepth(value, []string{section})
	}
}

func flattenYAMLConfigDepth(node *yaml.Node, prefix []string) {
	if node == nil || node.Kind != yaml.MappingNode {
		return
	}
	if len(prefix) >= 3 {
		flattenYAMLConfigTail(node, nil)
		return
	}
	for index := 0; index+1 < len(node.Content); {
		key, value := node.Content[index].Value, node.Content[index+1]
		path := append(append([]string(nil), prefix...), key)
		flattenYAMLConfigDepth(value, path)
		index += 2
	}
}

func flattenYAMLConfigTail(node *yaml.Node, suffix []string) {
	if node == nil || node.Kind != yaml.MappingNode {
		return
	}
	for index := 0; index+1 < len(node.Content); {
		key, value := node.Content[index].Value, node.Content[index+1]
		next := append(append([]string(nil), suffix...), key)
		if value.Kind == yaml.MappingNode && !isBrandingLanguageMap(append([]string{"branding", "content", "page"}, next...)) {
			flattenYAMLConfigTail(value, next)
			for childIndex := 0; childIndex+1 < len(value.Content); childIndex += 2 {
				setYAMLConfigKey(node, strings.Join(append(next, value.Content[childIndex].Value), "_"), value.Content[childIndex+1])
			}
			node.Content = append(node.Content[:index], node.Content[index+2:]...)
			continue
		}
		if len(next) > 1 {
			node.Content[index].Value = strings.Join(next, "_")
		}
		index += 2
	}
}

func isBrandingLanguageMap(path []string) bool {
	return len(path) >= 5 && (path[0] == "branding" && path[1] == "content" && path[3] == "body" || path[0] == "branding" && (path[1] == "tagline" || path[1] == "description"))
}

func yamlNodesEqual(left, right *yaml.Node) bool {
	if left == nil || right == nil {
		return left == right
	}
	if left.Kind != right.Kind || left.Tag != right.Tag || left.Value != right.Value || len(left.Content) != len(right.Content) {
		return false
	}
	if left.Kind == yaml.MappingNode {
		for index := 0; index+1 < len(left.Content); index += 2 {
			match := false
			for other := 0; other+1 < len(right.Content); other += 2 {
				if yamlNodesEqual(left.Content[index], right.Content[other]) {
					if !yamlNodesEqual(left.Content[index+1], right.Content[other+1]) {
						return false
					}
					match = true
					break
				}
			}
			if !match {
				return false
			}
		}
		return true
	}
	for index := range left.Content {
		if !yamlNodesEqual(left.Content[index], right.Content[index]) {
			return false
		}
	}
	return true
}

func migrateSecretsFromDropIns(directory string, candidates, secrets *yaml.Node, providerPolicy legacyDNSProviderMigrationPolicy, roots []*yaml.Node) (map[string]*yaml.Node, bool, map[string]bool, bool) {
	changed := map[string]*yaml.Node{}
	failedDNS := map[string]bool{}
	generatedKey := false
	entries, err := os.ReadDir(directory)
	if err != nil {
		return changed, false, failedDNS, generatedKey
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	any := false
	for _, entry := range entries {
		if !isYAMLConfigDropInName(entry.Name()) {
			continue
		}
		path := filepath.Join(directory, entry.Name())
		resolved, eligible, readOnly, err := resolveYAMLConfigDropIn(path)
		if err != nil || !eligible {
			continue
		}
		if readOnly {
			log.Printf("WARN: %s is a read-only symlinked drop-in; startup will use its configuration without rewriting it", path)
			continue
		}
		document := readExistingYAMLMappingAt(resolved)
		if document == nil {
			continue
		}
		before, _ := os.ReadFile(resolved)
		legacyDNS := captureLegacyDNSCredentialPaths(document)
		applyLegacyConfigMigrationsWithDNSProviderPolicy(document, providerPolicy)
		applyEncryptedDNSCredentialMigrations(document, secrets)
		restoreUnmigratedDNSCredentialPaths(document, legacyDNS)
		dnsFailed := false
		var generatedForSource bool
		if _, generatedForSource, err = encryptPlaintextDNSCredentials(document, secrets, roots); err != nil {
			dnsFailed = true
			markConfigMigrationDegraded("config_migration_failed")
			log.Printf("ERROR: cannot migrate ssl.letsencrypt.dns_credentials in %s: encryption failed", path)
		}
		generatedKey = generatedKey || generatedForSource
		secretChanged := generatedForSource
		if !dnsFailed {
			secretChanged = extractConfigSecrets(document, candidates, path) || secretChanged
		}
		after, marshalErr := yaml.Marshal(document)
		if dnsFailed {
			failedDNS[resolved] = true
		}
		if dnsFailed || secretChanged || hasUnmigratedDNSCredential(document) || marshalErr == nil && !bytes.Equal(before, after) {
			changed[resolved] = document
			any = true
		}
	}
	return changed, any, failedDNS, generatedKey
}

func readExistingYAMLMappingAt(path string) *yaml.Node {
	var document yaml.Node
	data, err := os.ReadFile(path)
	if err != nil || yaml.Unmarshal(data, &document) != nil || len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return nil
	}
	return document.Content[0]
}

func extractConfigSecrets(source, candidates *yaml.Node, sourcePath string) bool {
	return extractConfigSecretsWithDNS(source, candidates, sourcePath, true)
}

func extractConfigSecretsWithDNS(source, candidates *yaml.Node, sourcePath string, includeDNS bool) bool {
	changed := false
	if mappingNodeValueAtPath(source, "data.cve.api_key") != nil {
		line := yamlConfigLineAtPath(source, []string{"data", "cve", "api_key"})
		log.Printf("WARN: %s:%d: unlisted configuration key data.cve.api_key is ignored and retained", sourcePath, line)
	}
	for _, dotted := range []string{
		"server.token", "security.encryption_key", "security.encryption_key_version",
		"notify.email.smtp_password", "cache.password", "db.password", "db.token", "page.contact.captcha_secret_key",
		"backup.encryption.password", "db.url", "cache.url",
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
		if credentials := mappingNodeValueAtPath(source, "ssl.letsencrypt.dns_credentials"); credentials != nil && credentials.Kind == yaml.MappingNode {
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
				setYAMLConfigPath(candidates, "ssl.letsencrypt.dns_credentials", secretCredentials)
				changed = true
			}
			if len(credentials.Content) == 0 {
				_ = takeYAMLConfigPath(source, "ssl.letsencrypt.dns_credentials")
			}
		}
	}
	for _, dotted := range []string{"metrics.prometheus.token", "metrics.grafana.token", "metrics.loki.token.pull", "metrics.loki.token.push", "metrics.loki.username", "metrics.loki.password"} {
		if value := takeYAMLConfigPath(source, dotted); value != nil {
			setYAMLConfigPath(candidates, dotted, value)
			changed = true
		}
	}
	contact := mappingNodeValueAtPath(source, "contact")
	if contact != nil && contact.Kind == yaml.MappingNode {
		for index := 0; index+1 < len(contact.Content); index += 2 {
			role := contact.Content[index].Value
			roleNode := contact.Content[index+1]
			if roleNode.Kind != yaml.MappingNode {
				continue
			}
			for fieldIndex := 0; fieldIndex+1 < len(roleNode.Content); {
				name := roleNode.Content[fieldIndex].Value
				value := roleNode.Content[fieldIndex+1]
				if strings.HasPrefix(name, "webhooks_") && value.Kind == yaml.ScalarNode && value.Tag != "!!null" {
					dotted := "contact." + role + "." + name
					setYAMLConfigPath(candidates, dotted, cloneYAMLConfigNode(value))
					roleNode.Content = append(roleNode.Content[:fieldIndex], roleNode.Content[fieldIndex+2:]...)
					changed = true
					continue
				}
				fieldIndex += 2
			}
		}
	}
	return changed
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

func readExistingYAMLMapping(path string) (*yaml.Node, error) {
	var document yaml.Node
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}, nil
		}
		return nil, err
	}
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, err
	}
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("secrets.yml must be a YAML mapping")
	}
	return document.Content[0], nil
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
