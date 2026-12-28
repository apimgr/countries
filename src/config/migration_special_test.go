package config

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestLegacyDNSProviderConflictPreservesAliases(t *testing.T) {
	var document yaml.Node
	if err := yaml.Unmarshal([]byte("server:\n  ssl:\n    dns01:\n      provider: cloudflare\n    letsencrypt:\n      provider: route53\n"), &document); err != nil {
		t.Fatal(err)
	}
	root := document.Content[0]
	configMigrationReasons.values = make(map[string]struct{})
	applyLegacyConfigMigrations(root)
	if mappingNodeValueAtPath(root, "server.ssl.dns01.provider") == nil || mappingNodeValueAtPath(root, "server.ssl.letsencrypt.provider") == nil {
		t.Fatal("conflicting legacy provider aliases were not preserved")
	}
	if _, ok := configMigrationReasons.values["config_conflict"]; !ok {
		t.Fatal("provider conflict was not marked degraded")
	}
}

func TestConfigWebhookURLsAndSecretsMoveToSecretCandidates(t *testing.T) {
	var document yaml.Node
	input := "contact:\n  admin:\n    webhooks_discord: https://hooks.example.test/secret-path\n    webhooks_discord_secret: signing-secret\n"
	if err := yaml.Unmarshal([]byte(input), &document); err != nil {
		t.Fatal(err)
	}
	source := document.Content[0]
	candidates := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if !extractConfigSecrets(source, candidates, "server.yml") {
		t.Fatal("webhook credentials were not extracted")
	}
	for _, key := range []string{"contact.admin.webhooks_discord", "contact.admin.webhooks_discord_secret"} {
		if got := scalarNodeValue(mappingNodeValueAtPath(candidates, key)); got == "" {
			t.Errorf("secret candidate %s is empty", key)
		}
		if mappingNodeValueAtPath(source, key) != nil {
			t.Errorf("source retained secret key %s", key)
		}
	}
}

func TestNestedTopLevelWebhookMapMigratesToSecretsInPlace(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "server.yml")
	original := []byte("contact:\n  admin:\n    webhooks:\n      generic: https://hooks.example.test/endpoint\n      generic_secret: signing-secret\n")
	if err := os.WriteFile(configPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := MigrateConfigLayout(configPath); err != nil {
		t.Fatalf("MigrateConfigLayout() error = %v", err)
	}
	active, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(active), "webhooks:") || strings.Contains(string(active), "signing-secret") {
		t.Fatalf("legacy nested webhook map or secret remains in source: %s", active)
	}
	secrets, err := os.ReadFile(filepath.Join(configDir, "secrets.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"https://hooks.example.test/endpoint", "signing-secret"} {
		if !strings.Contains(string(secrets), value) {
			t.Errorf("secrets.yml does not contain migrated webhook value %q", value)
		}
	}
	backup, err := os.ReadFile(configPath + ".bak")
	if err != nil || string(backup) != string(original) {
		t.Fatalf("migration backup = %q (%v), want original source bytes", backup, err)
	}
}

func TestLegacyHTTPSPortPreservesHTTPSOnlyZeroHTTPPort(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "server.yml")
	original := []byte("server:\n  port: 0\n  https_port: 8443\n")
	if err := os.WriteFile(configPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := MigrateConfigLayout(configPath); err != nil {
		t.Fatalf("MigrateConfigLayout() error = %v", err)
	}
	contents, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(contents, &document); err != nil {
		t.Fatal(err)
	}
	port := mappingNodeValueAtPath(document.Content[0], "server.port")
	if port == nil || port.Value != "0,8443" || port.Tag != "!!str" {
		t.Fatalf("migrated server.port = %#v, want quoted HTTPS-only value 0,8443", port)
	}
	if mappingNodeValueAtPath(document.Content[0], "server.https_port") != nil {
		t.Fatal("legacy https_port remains after migration")
	}
}

func TestLegacyClearSiteDataAliasMigratesToCanonicalFlatKeys(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "server.yml")
	original := []byte("server:\n  security:\n    headers:\n      clear_site_data:\n        on_token_revocation: false\n        on_consent_withdrawal: true\n        execution_contexts: true\n")
	if err := os.WriteFile(configPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := MigrateConfigLayout(configPath); err != nil {
		t.Fatalf("MigrateConfigLayout() error = %v", err)
	}
	contents, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(contents, &document); err != nil {
		t.Fatal(err)
	}
	root := document.Content[0]
	for name, want := range map[string]string{
		"web.headers.clear_site_data_on_token_revocation":   "false",
		"web.headers.clear_site_data_on_consent_withdrawal": "true",
		"web.headers.clear_site_data_execution_contexts":    "true",
	} {
		if got := mappingNodeValueAtPath(root, name); got == nil || got.Value != want {
			t.Errorf("migrated %s = %#v, want %q", name, got, want)
		}
	}
	if mappingNodeValueAtPath(root, "web.headers.clear_site_data") != nil {
		t.Fatal("legacy nested Clear-Site-Data map remains after migration")
	}
}

func TestPlaintextDNSCredentialsAreEncryptedBeforeMigrationWrite(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "server.yml")
	original := []byte("ssl:\n  letsencrypt:\n    dns_credentials:\n      CF_DNS_API_TOKEN: migration-plaintext-secret\n")
	if err := os.WriteFile(configPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := MigrateConfigLayout(configPath); err != nil {
		t.Fatalf("MigrateConfigLayout() error = %v", err)
	}
	active, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(active), "migration-plaintext-secret") {
		t.Fatal("plaintext DNS credential remained in the source file")
	}
	secretBytes, err := os.ReadFile(filepath.Join(configDir, "secrets.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(secretBytes), "migration-plaintext-secret") {
		t.Fatal("plaintext DNS credential was written to secrets.yml")
	}
	var secrets yaml.Node
	if err := yaml.Unmarshal(secretBytes, &secrets); err != nil {
		t.Fatal(err)
	}
	if key := mappingNodeValueAtPath(secrets.Content[0], "security.encryption_key"); key == nil || key.Value == "" {
		t.Fatal("migration did not persist the generated DNS credential encryption key")
	}
	credential := mappingNodeValueAtPath(secrets.Content[0], "ssl.letsencrypt.dns_credentials.CF_DNS_API_TOKEN")
	if credential == nil || !strings.HasPrefix(credential.Value, "enc:v1:") {
		t.Fatalf("stored DNS credential = %#v, want enc:v1 ciphertext", credential)
	}
}

func TestPlaintextDNSEncryptionFailurePreservesSourceAndBackup(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "server.yml")
	original := []byte("security:\n  encryption_key: invalid-key\nssl:\n  letsencrypt:\n    dns_credentials:\n      CF_DNS_API_TOKEN: migration-plaintext-secret\n")
	if err := os.WriteFile(configPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := MigrateConfigLayout(configPath); err != nil {
		t.Fatalf("MigrateConfigLayout() error = %v", err)
	}
	active, err := os.ReadFile(configPath)
	if err != nil || string(active) != string(original) {
		t.Fatalf("source after encryption failure = %q (%v), want original bytes", active, err)
	}
	backup, err := os.ReadFile(configPath + ".bak")
	if err != nil || string(backup) != string(original) {
		t.Fatalf("backup after encryption failure = %q (%v), want original bytes", backup, err)
	}
	if reasons := ConfigMigrationDegradedReasons(); len(reasons) != 1 || reasons[0] != "config_migration_failed" {
		t.Fatalf("migration degraded reasons = %v, want [config_migration_failed]", reasons)
	}
}

func TestLegacyDNSProviderConflictAcrossSourcesPreservesBackups(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "server.yml")
	dropInDir := filepath.Join(configDir, "server.d")
	if err := os.Mkdir(dropInDir, 0o700); err != nil {
		t.Fatal(err)
	}
	mainContents := []byte("server:\n  ssl:\n    dns01:\n      provider: cloudflare\n")
	dropInContents := []byte("server:\n  ssl:\n    letsencrypt:\n      provider: route53\n")
	if err := os.WriteFile(configPath, mainContents, 0o600); err != nil {
		t.Fatal(err)
	}
	dropInPath := filepath.Join(dropInDir, "10-legacy.yml")
	if err := os.WriteFile(dropInPath, dropInContents, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := MigrateConfigLayout(configPath); err != nil {
		t.Fatalf("MigrateConfigLayout() error = %v", err)
	}
	for _, test := range []struct {
		path, legacyPath, want string
	}{
		{configPath, "server.ssl.dns01.provider", "cloudflare"},
		{dropInPath, "server.ssl.letsencrypt.provider", "route53"},
	} {
		contents, err := os.ReadFile(test.path)
		if err != nil {
			t.Fatal(err)
		}
		var document yaml.Node
		if err := yaml.Unmarshal(contents, &document); err != nil {
			t.Fatal(err)
		}
		root := document.Content[0]
		if got := scalarNodeValue(mappingNodeValueAtPath(root, test.legacyPath)); got != test.want {
			t.Errorf("%s = %q, want %q", test.legacyPath, got, test.want)
		}
		if mappingNodeValueAtPath(root, "ssl.letsencrypt.dns_provider") != nil {
			t.Errorf("%s gained a canonical provider during conflict handling", test.path)
		}
		backup, err := os.ReadFile(test.path + ".bak")
		if err != nil {
			t.Errorf("read conflict backup: %v", err)
		} else if string(backup) != string(map[string][]byte{configPath: mainContents, dropInPath: dropInContents}[test.path]) {
			t.Errorf("%s backup does not preserve original bytes", test.path)
		}
	}
	if reasons := ConfigMigrationDegradedReasons(); len(reasons) != 1 || reasons[0] != "config_conflict" {
		t.Fatalf("migration degraded reasons = %v, want [config_conflict]", reasons)
	}
}

func TestLegacyDNSProviderEqualAliasesAcrossSourcesMigrateInPlace(t *testing.T) {
	configPath, dropInPath := writeLegacyDNSProviderSources(t,
		"server:\n  ssl:\n    dns01:\n      provider: cloudflare\n",
		"server:\n  ssl:\n    letsencrypt:\n      provider: cloudflare\n",
	)
	if err := MigrateConfigLayout(configPath); err != nil {
		t.Fatalf("MigrateConfigLayout() error = %v", err)
	}
	for _, path := range []string{configPath, dropInPath} {
		var document yaml.Node
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(contents, &document); err != nil {
			t.Fatal(err)
		}
		root := document.Content[0]
		if got := scalarNodeValue(mappingNodeValueAtPath(root, "ssl.letsencrypt.dns_provider")); got != "cloudflare" {
			t.Errorf("%s canonical provider = %q, want cloudflare", path, got)
		}
		if hasLegacyDNSProviderAlias(root) {
			t.Errorf("legacy provider aliases remain in %s", path)
		}
		if _, err := os.Stat(path + ".bak"); err != nil {
			t.Errorf("backup for changed source %s: %v", path, err)
		}
	}
	if reasons := ConfigMigrationDegradedReasons(); len(reasons) != 0 {
		t.Fatalf("migration degraded reasons = %v, want none", reasons)
	}
}

func TestLegacyDNSProviderCanonicalWinsAcrossSources(t *testing.T) {
	configPath, dropInPath := writeLegacyDNSProviderSources(t,
		"server:\n  ssl:\n    letsencrypt:\n      dns_provider: cloudflare\n    dns01:\n      provider: route53\n",
		"server:\n  ssl:\n    letsencrypt:\n      provider: digitalocean\n",
	)
	if err := MigrateConfigLayout(configPath); err != nil {
		t.Fatalf("MigrateConfigLayout() error = %v", err)
	}
	for _, test := range []struct {
		path  string
		value string
	}{
		{configPath, "cloudflare"},
		{dropInPath, ""},
	} {
		var document yaml.Node
		contents, err := os.ReadFile(test.path)
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(contents, &document); err != nil {
			t.Fatal(err)
		}
		root := document.Content[0]
		if got := scalarNodeValue(mappingNodeValueAtPath(root, "ssl.letsencrypt.dns_provider")); got != test.value {
			t.Errorf("%s canonical provider = %q, want %q", test.path, got, test.value)
		}
		if hasLegacyDNSProviderAlias(root) {
			t.Errorf("legacy provider aliases remain in %s", test.path)
		}
	}
	if reasons := ConfigMigrationDegradedReasons(); len(reasons) != 0 {
		t.Fatalf("migration degraded reasons = %v, want none", reasons)
	}
}

func TestLegacyDNSProviderFallbackWhenMigrationCannotWrite(t *testing.T) {
	t.Run("single alias remains effective", func(t *testing.T) {
		configPath, _ := writeLegacyDNSProviderSources(t,
			"server:\n  ssl:\n    dns01:\n      provider: cloudflare\n",
			"server: {}\n",
		)
		migrationWriteFailed := false
		err := migrateConfigLayoutWithWriter(configPath, func(string, []byte) error {
			migrationWriteFailed = true
			return os.ErrPermission
		})
		if err == nil || !migrationWriteFailed {
			t.Fatalf("migration error = %v, write attempted = %t; want a failed write", err, migrationWriteFailed)
		}
		sources, _ := readYAMLConfigSources(configPath)
		roots, _ := normalizeLegacyConfigSources(sources)
		if got := scalarNodeValue(mappingNodeValueAtPath(normalizeYAMLConfigSource(roots[0]), "server.ssl.letsencrypt.dns_provider")); got != "cloudflare" {
			t.Fatalf("effective DNS provider = %q, want cloudflare", got)
		}
	})

	t.Run("cross-source conflict stays unresolved", func(t *testing.T) {
		configPath, _ := writeLegacyDNSProviderSources(t,
			"server:\n  ssl:\n    dns01:\n      provider: cloudflare\n",
			"server:\n  ssl:\n    letsencrypt:\n      provider: route53\n",
		)
		err := migrateConfigLayoutWithWriter(configPath, func(string, []byte) error {
			return os.ErrPermission
		})
		if err == nil {
			t.Fatal("migration succeeded despite unwritable source files")
		}
		sources, _ := readYAMLConfigSources(configPath)
		roots, policy := normalizeLegacyConfigSources(sources)
		if !policy.conflict {
			t.Fatal("cross-source provider conflict was not detected")
		}
		for index, alias := range []string{"server.ssl.dns01.provider", "server.ssl.letsencrypt.provider"} {
			root := normalizeYAMLConfigSource(roots[index])
			if mappingNodeValueAtPath(root, alias) == nil {
				t.Errorf("conflicting alias %s was not preserved in source %d", alias, index)
			}
			if mappingNodeValueAtPath(root, "server.ssl.letsencrypt.dns_provider") != nil {
				t.Errorf("conflicting source %d gained a canonical provider", index)
			}
		}
	})
}

func writeLegacyDNSProviderSources(t *testing.T, mainContents, dropInContents string) (string, string) {
	t.Helper()
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "server.yml")
	dropInDir := filepath.Join(configDir, "server.d")
	if err := os.Mkdir(dropInDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dropInPath := filepath.Join(dropInDir, "10-legacy.yml")
	if err := os.WriteFile(configPath, []byte(mainContents), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dropInPath, []byte(dropInContents), 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath, dropInPath
}

func TestEncryptedDNSCredentialMigrationKeepsValuesEncrypted(t *testing.T) {
	key := make([]byte, 32)
	keyText := base64.StdEncoding.EncodeToString(key)
	jsonValue, err := json.Marshal(map[string]string{"CF_DNS_API_TOKEN": "secret-value"})
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := encryptDNSCredential(key, string(jsonValue))
	if err != nil {
		t.Fatal(err)
	}
	input := "ssl:\n  letsencrypt:\n    dns_provider: cloudflare\n    credentials_encrypted: " + ciphertext + "\n"
	var document yaml.Node
	if err := yaml.Unmarshal([]byte(input), &document); err != nil {
		t.Fatal(err)
	}
	var secrets yaml.Node
	if err := yaml.Unmarshal([]byte("security:\n  encryption_key: "+keyText+"\n"), &secrets); err != nil {
		t.Fatal(err)
	}
	root := document.Content[0]
	configMigrationReasons.values = make(map[string]struct{})
	applyEncryptedDNSCredentialMigrations(root, secrets.Content[0])
	if mappingNodeValueAtPath(root, "ssl.letsencrypt.credentials_encrypted") != nil {
		t.Fatal("successfully migrated encrypted credentials remain at the legacy path")
	}
	stored := scalarNodeValue(mappingNodeValueAtPath(root, "ssl.letsencrypt.dns_credentials.CF_DNS_API_TOKEN"))
	if !strings.HasPrefix(stored, "enc:v1:") || strings.Contains(stored, "secret-value") {
		t.Fatal("migrated DNS credential was not retained in encrypted form")
	}
}

func TestEncryptedDNSCredentialCollisionPreservesLegacyValue(t *testing.T) {
	key := make([]byte, 32)
	encoded := base64.StdEncoding.EncodeToString(key)
	payload, err := json.Marshal(map[string]string{"TOKEN": "secret"})
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := encryptDNSCredential(key, string(payload))
	if err != nil {
		t.Fatal(err)
	}
	input := "ssl:\n  letsencrypt:\n    dns_provider: cloudflare\n    credentials_encrypted: " + ciphertext + "\n    dns_credentials:\n      TOKEN: enc:v1:already-set\n"
	var document yaml.Node
	if err := yaml.Unmarshal([]byte(input), &document); err != nil {
		t.Fatal(err)
	}
	var secrets yaml.Node
	if err := yaml.Unmarshal([]byte("security:\n  encryption_key: "+encoded+"\n"), &secrets); err != nil {
		t.Fatal(err)
	}
	root := document.Content[0]
	configMigrationReasons.values = make(map[string]struct{})
	applyEncryptedDNSCredentialMigrations(root, secrets.Content[0])
	if mappingNodeValueAtPath(root, "ssl.letsencrypt.credentials_encrypted") == nil {
		t.Fatal("colliding legacy encrypted credentials were discarded")
	}
	if got := scalarNodeValue(mappingNodeValueAtPath(root, "ssl.letsencrypt.dns_credentials.TOKEN")); got != "enc:v1:already-set" {
		t.Fatalf("existing credential changed to %q", got)
	}
	if _, ok := configMigrationReasons.values["config_migration_failed"]; !ok {
		t.Fatal("credential collision was not marked degraded")
	}
}
