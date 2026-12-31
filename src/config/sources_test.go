package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/apimgr/countries/src/testutil"
	"gopkg.in/yaml.v3"
)

func TestReadYAMLConfigSourcesOrderFilterAndPermissions(t *testing.T) {
	directory := testutil.TempDir(t)
	configPath := filepath.Join(directory, "server.yml")
	dropInDirectory := filepath.Join(directory, "server.d")
	if err := os.Mkdir(dropInDirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"server.yml":      "server:\n  port: 64001\n",
		"10-web.yaml":     "web:\n  title: first\n",
		"20-pages.yml":    "server:\n  pages:\n    enabled: true\n",
		".hidden.yml":     "web:\n  title: hidden\n",
		"30-backup.yml~":  "web:\n  title: backup\n",
		"40-copy.yml.bak": "web:\n  title: backup\n",
		"50-old.yml.orig": "web:\n  title: old\n",
		"secrets.yml":     "server:\n  token: private\n",
		"ignored.txt":     "web:\n  title: ignored\n",
	}
	for name, content := range files {
		path := filepath.Join(directory, name)
		if name != "server.yml" && name != "secrets.yml" {
			path = filepath.Join(dropInDirectory, name)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dropInDirectory, "60-directory.yml"), 0o755); err != nil {
		t.Fatal(err)
	}

	sources, issues := readYAMLConfigSources(configPath)
	if len(issues) != 0 {
		t.Fatalf("readYAMLConfigSources() issues = %v", issues)
	}
	want := []string{
		configPath,
		filepath.Join(dropInDirectory, "10-web.yaml"),
		filepath.Join(dropInDirectory, "20-pages.yml"),
		filepath.Join(directory, "secrets.yml"),
	}
	got := make([]string, len(sources))
	for index, source := range sources {
		got[index] = source.Path
		if source.Err != nil {
			t.Errorf("source %s error = %v", source.Path, source.Err)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("source paths = %v, want %v", got, want)
	}
	directoryInfo, err := os.Stat(dropInDirectory)
	if err != nil {
		t.Fatal(err)
	}
	if directoryInfo.Mode().Perm() != 0o700 {
		t.Errorf("server.d mode = %04o, want 0700", directoryInfo.Mode().Perm())
	}
	for _, path := range want {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %04o, want 0600", path, info.Mode().Perm())
		}
	}
}

func TestReadYAMLConfigSourcesReadsSymlinksWithoutChangingTargets(t *testing.T) {
	directory := testutil.TempDir(t)
	configPath := filepath.Join(directory, "server.yml")
	dropInDirectory := filepath.Join(directory, "server.d")
	if err := os.Mkdir(dropInDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	insideTarget := filepath.Join(dropInDirectory, "actual.conf")
	if err := os.WriteFile(insideTarget, []byte("web:\n  title: inside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideTarget := filepath.Join(directory, "outside.yml")
	if err := os.WriteFile(outsideTarget, []byte("web:\n  title: outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unsafeTarget := filepath.Join(directory, "unsafe.yml")
	if err := os.WriteFile(unsafeTarget, []byte("web:\n  title: unsafe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(insideTarget, filepath.Join(dropInDirectory, "10-inside.yml")); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	if err := os.Symlink(outsideTarget, filepath.Join(dropInDirectory, "20-outside.yaml")); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	if err := os.Symlink(unsafeTarget, filepath.Join(dropInDirectory, "30-unsafe.yml")); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}

	sources, issues := readYAMLConfigSources(configPath)
	insideLink := filepath.Join(dropInDirectory, "10-inside.yml")
	outsideLink := filepath.Join(dropInDirectory, "20-outside.yaml")
	unsafeLink := filepath.Join(dropInDirectory, "30-unsafe.yml")
	if len(sources) != 3 || sources[0].Path != insideLink || sources[1].Path != outsideLink || sources[2].Path != unsafeLink || sources[2].Err == nil {
		t.Fatalf("drop-in sources = %+v, want readable symlinks %s and %s plus a rejected unsafe target %s", sources, insideLink, outsideLink, unsafeLink)
	}
	if len(issues) != 0 {
		t.Fatalf("symlink issues = %v, want no rejected targets", issues)
	}
	for _, target := range []string{insideTarget, outsideTarget} {
		info, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("symlink target %s mode = %04o, want 0600", target, info.Mode().Perm())
		}
	}
	unsafeInfo, err := os.Stat(unsafeTarget)
	if err != nil {
		t.Fatal(err)
	}
	if unsafeInfo.Mode().Perm() != 0o644 {
		t.Errorf("unsafe symlink target mode = %04o, want unchanged 0644", unsafeInfo.Mode().Perm())
	}
}

func TestMergeYAMLConfigNodes(t *testing.T) {
	defaults := parseYAMLConfigTestNode(t, "server:\n  nested:\n    enabled: false\n    remove: keep\n  list:\n    - default\n  scalar: default\n")
	destination := cloneYAMLConfigNode(defaults)
	override := parseYAMLConfigTestNode(t, "server:\n  nested:\n    enabled: true\n    added: value\n  list:\n    - replacement\n  scalar: changed\n")
	issues := mergeYAMLConfigNodes(destination, defaults, override, "20-area.yml")
	if len(issues) != 0 {
		t.Fatalf("merge issues = %v", issues)
	}
	want := parseYAMLConfigTestNode(t, "server:\n  nested:\n    enabled: true\n    remove: keep\n    added: value\n  list:\n    - replacement\n  scalar: changed\n")
	if !yamlConfigTestNodesEqual(destination, want) {
		gotYAML, _ := yaml.Marshal(destination)
		wantYAML, _ := yaml.Marshal(want)
		t.Fatalf("merged YAML =\n%s\nwant\n%s", gotYAML, wantYAML)
	}
}

func TestNormalizeCanonicalConfigSections(t *testing.T) {
	canonical := parseYAMLConfigTestNode(t, "server:\n  port: 64510\ndb:\n  driver: postgres\nnotify:\n  email:\n    smtp_host: mail.example.test\n    smtp_port: 587\n    from_email: sender@example.test\nlog:\n  access:\n    type: json\n")
	normalized := normalizeYAMLConfigSource(canonical)
	if mappingNodeValueAtPath(normalized, "server.port").Value != "64510" || mappingNodeValueAtPath(normalized, "server.database.driver").Value != "postgres" || mappingNodeValueAtPath(normalized, "server.notifications.email.smtp.host").Value != "mail.example.test" || mappingNodeValueAtPath(normalized, "server.notifications.email.smtp.port").Value != "587" || mappingNodeValueAtPath(normalized, "server.notifications.email.from.email").Value != "sender@example.test" || mappingNodeValueAtPath(normalized, "server.logs.access.type").Value != "json" {
		t.Fatalf("canonical config did not normalize to runtime shape: %#v", normalized)
	}
}

func TestMigrateGeneralServerSectionsToCanonicalLayout(t *testing.T) {
	legacy := parseYAMLConfigTestNode(t, "server:\n  port: 64511\n  database:\n    driver: postgres\n  notifications:\n    email:\n      smtp:\n        host: mail.example.test\n        port: 587\n      from:\n        email: sender@example.test\n  logs:\n    access:\n      filename: access.log\n      format: json\n")
	applyLegacyConfigMigrations(legacy)
	if mappingNodeValueAtPath(legacy, "server.port").Value != "64511" || mappingNodeValueAtPath(legacy, "db.driver").Value != "postgres" || mappingNodeValueAtPath(legacy, "notify.email.smtp_host").Value != "mail.example.test" || mappingNodeValueAtPath(legacy, "notify.email.smtp_port").Value != "587" || mappingNodeValueAtPath(legacy, "notify.email.from_email").Value != "sender@example.test" || mappingNodeValueAtPath(legacy, "log.access.file").Value != "access.log" || mappingNodeValueAtPath(legacy, "log.access.type").Value != "json" {
		t.Fatalf("legacy sections did not migrate to canonical layout: %#v", legacy)
	}
	if mappingNodeValueAtPath(legacy, "server.database") != nil || mappingNodeValueAtPath(legacy, "server.notifications") != nil || mappingNodeValueAtPath(legacy, "server.logs") != nil {
		t.Fatalf("legacy server sections remain after migration: %#v", legacy)
	}
}

func TestMigrateTrustedProxyAliasesToCanonicalKeys(t *testing.T) {
	legacy := parseYAMLConfigTestNode(t, "server:\n  trusted_proxies:\n    additional: [192.0.2.10]\n    client_ip_header: X-Real-IP\n")
	applyLegacyConfigMigrations(legacy)
	if got := mappingNodeValueAtPath(legacy, "proxy.trusted"); got == nil || got.Kind != yaml.SequenceNode || len(got.Content) != 1 || got.Content[0].Value != "192.0.2.10" {
		t.Fatalf("migrated trusted proxies = %#v, want [192.0.2.10]", got)
	}
	if got := mappingNodeValueAtPath(legacy, "proxy.ip_header"); got == nil || got.Value != "X-Real-IP" {
		t.Fatalf("migrated client IP header = %#v, want X-Real-IP", got)
	}
}

func TestMergeYAMLConfigNodesRejectsDuplicateAndNull(t *testing.T) {
	defaults := parseYAMLConfigTestNode(t, "server:\n  enabled: false\n  removed: default\n")
	destination := cloneYAMLConfigNode(defaults)
	override := parseYAMLConfigTestNode(t, "server:\n  enabled: true\n  enabled: false\n  removed: null\n")
	issues := mergeYAMLConfigNodes(destination, defaults, override, "30-area.yml")
	if len(issues) != 2 {
		t.Fatalf("merge issues = %v, want duplicate and null issues", issues)
	}
	if !strings.Contains(issues[0].Error(), "30-area.yml:") || !strings.Contains(issues[0].Error(), "server.enabled") || !strings.Contains(issues[1].Error(), "server.removed") {
		t.Fatalf("issues lack source and dotted key context: %v", issues)
	}
	if !yamlConfigTestNodesEqual(destination, defaults) {
		gotYAML, _ := yaml.Marshal(destination)
		wantYAML, _ := yaml.Marshal(defaults)
		t.Fatalf("invalid values did not reset to defaults: got\n%s\nwant\n%s", gotYAML, wantYAML)
	}
}

func TestReadYAMLConfigSourcesKeepsParseErrorSourceIdentity(t *testing.T) {
	directory := testutil.TempDir(t)
	configPath := filepath.Join(directory, "server.yml")
	if err := os.WriteFile(configPath, []byte("server: [unterminated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sources, _ := readYAMLConfigSources(configPath)
	if len(sources) != 1 || sources[0].Path != configPath || sources[0].Err == nil {
		t.Fatalf("sources = %+v, want parse failure retaining %s", sources, configPath)
	}
}

func TestLoadDropInInvalidScalarFallsBackToLowerSource(t *testing.T) {
	directory := testutil.TempDir(t)
	configPath := filepath.Join(directory, "server.yml")
	base := "server:\n  rate_limit:\n    read:\n      requests: 123\n    write:\n      requests: 12\n"
	if err := os.WriteFile(configPath, []byte(base), 0o600); err != nil {
		t.Fatal(err)
	}
	dropInDirectory := filepath.Join(directory, "server.d")
	if err := os.Mkdir(dropInDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	dropIn := filepath.Join(dropInDirectory, "20-read.yml")
	if err := os.WriteFile(dropIn, []byte("server:\n  rate_limit:\n    read:\n      requests: invalid\n    write:\n      requests: 7\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfigFromFile(configPath)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	if got := cfg.Limit.Read.Requests; got != 123 {
		t.Fatalf("read requests = %d, want lower-layer value 123", got)
	}
	if got := cfg.Limit.Write.Requests; got != 7 {
		t.Fatalf("write requests = %d, want valid higher-layer value 7", got)
	}
}

func parseYAMLConfigTestNode(t *testing.T, data string) *yaml.Node {
	t.Helper()
	var document yaml.Node
	if err := yaml.Unmarshal([]byte(data), &document); err != nil {
		t.Fatal(err)
	}
	return document.Content[0]
}

func yamlConfigTestNodesEqual(left, right *yaml.Node) bool {
	leftData, leftErr := yaml.Marshal(left)
	rightData, rightErr := yaml.Marshal(right)
	return leftErr == nil && rightErr == nil && string(leftData) == string(rightData)
}
