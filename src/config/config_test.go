package config

import (
	"bytes"
	"encoding/base64"
	"errors"
	"flag"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/countries/src/common/i18n"
	"github.com/apimgr/countries/src/testutil"
	"gopkg.in/yaml.v3"
)

func TestParseCLIFlagsBuildsRuntimeOptions(t *testing.T) {
	previous := flag.CommandLine
	t.Cleanup(func() { flag.CommandLine = previous })
	options, err := ParseCLIFlags([]string{"--port", "8090", "--address", "127.0.0.1", "--debug", "--color=off", "--update", "yes", "email", "send"})
	if err != nil {
		t.Fatalf("ParseCLIFlags(): %v", err)
	}
	if !options.Parsed || options.Port != "8090" || options.Address != "127.0.0.1" || !options.Debug || !options.DebugSet || !options.ColorSet || !options.UpdateSet {
		t.Fatalf("parsed command options = %+v", options)
	}
	if !reflect.DeepEqual(options.Args, []string{"yes", "email", "send"}) {
		t.Fatalf("positional arguments = %#v, want [yes email send]", options.Args)
	}
}

func TestLoadBuildsAggregateRuntimeConfigAndClassifiesFlagErrors(t *testing.T) {
	previous := flag.CommandLine
	t.Cleanup(func() { flag.CommandLine = previous })
	cfg, err := Load([]string{"--config", testutil.TempDir(t), "--port", "8090"})
	if err != nil {
		t.Fatalf("Load(): %v", err)
	}
	if cfg.Server.Port != "8090" || !cfg.Command.Parsed || cfg.ConfigDir == "" {
		t.Fatalf("loaded aggregate config = port %q, config dir %q, command %+v", cfg.Server.Port, cfg.ConfigDir, cfg.Command)
	}
	if _, err := ParseCLIFlags([]string{"--unknown-option"}); err == nil {
		t.Fatal("ParseCLIFlags() accepted an unknown option")
	} else {
		var parseError *CLIFlagParseError
		if !errors.As(err, &parseError) {
			t.Fatalf("flag parse error = %T %v, want CLIFlagParseError", err, err)
		}
	}
}

// DefaultConfig must return the documented, safe-by-default values so a
// fresh install works with zero configuration.
func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()
	for _, task := range []struct {
		id, weekday string
	}{
		{"geoip_update", "0"},
		{"blocklist_update", "*"},
		{"cve_update", "*"},
		{"update_check", "*"},
	} {
		fields := strings.Fields(cfg.Server.Scheduler.Tasks[task.id].Schedule)
		if len(fields) != 5 || fields[4] != task.weekday {
			t.Errorf("%s default schedule = %q, want a randomized daily or Sunday cron", task.id, cfg.Server.Scheduler.Tasks[task.id].Schedule)
			continue
		}
		minute, minuteErr := strconv.Atoi(fields[0])
		hour, hourErr := strconv.Atoi(fields[1])
		if minuteErr != nil || hourErr != nil || minute < 0 || minute > 59 || hour < 3 || hour > 5 {
			t.Errorf("%s default schedule = %q, want a minute between 03:00 and 05:59", task.id, cfg.Server.Scheduler.Tasks[task.id].Schedule)
		}
	}
	if !cfg.Server.PIDFile {
		t.Error("server.pidfile = false, want enabled by default")
	}
	if cfg.Web.Security.PublishPGPKey || len(cfg.Web.Security.Keyservers) != 0 {
		t.Errorf("web.security defaults = %+v, want key publication disabled and no keyservers", cfg.Web.Security)
	}
	if cfg.Server.Healthz.Root.Enabled {
		t.Error("server.healthz.root.enabled = true, want false by default")
	}

	if cfg.Server.Port != "8080" {
		t.Errorf("Server.Port = %q, want 8080", cfg.Server.Port)
	}
	if cfg.Server.Database.Driver != "sqlite" || cfg.Server.Database.URL != "" {
		t.Errorf("Server.Database = %+v, want SQLite at the data directory", cfg.Server.Database)
	}
	if task := cfg.Server.Scheduler.Tasks["database_check"]; !task.Enabled || task.Schedule != "@every 1m" {
		t.Errorf("database_check scheduler defaults = %+v", task)
	}
	if cfg.Server.FQDN != "localhost" {
		t.Errorf("Server.FQDN = %q, want localhost", cfg.Server.FQDN)
	}
	if cfg.Data.CVE.Source != "https://nvd.nist.gov/feeds/json/cve/2.0" {
		t.Errorf("data.cve.source = %q, want the NVD JSON 2.0 feeds", cfg.Data.CVE.Source)
	}
	if cfg.Server.SSL.Enabled || cfg.Server.SSL.MinVersion != "TLS1.2" || cfg.Server.SSL.LetsEncrypt.Enabled || cfg.Server.SSL.LetsEncrypt.Challenge != "http-01" {
		t.Errorf("server.ssl defaults = %+v", cfg.Server.SSL)
	}
	if cfg.Server.Address != "::" {
		t.Errorf("Server.Address = %q, want ::", cfg.Server.Address)
	}
	if !cfg.Server.Tor.Enabled || cfg.Server.Tor.Expose || cfg.Server.Tor.ContactEmail != "" || cfg.Server.I2P.Expose || cfg.Server.I2P.SAMAddress != "" {
		t.Errorf("overlay advertisement defaults = Tor %+v, I2P %+v; want private addresses by default", cfg.Server.Tor, cfg.Server.I2P)
	}
	if cfg.Server.Maintenance.SelfHealing.RetryInterval != "30s" || cfg.Server.Maintenance.SelfHealing.MaxAttempts != 0 {
		t.Errorf("self-healing defaults = %+v, want unlimited retries every 30s", cfg.Server.Maintenance.SelfHealing)
	}
	if cfg.Server.Mode != "production" {
		t.Errorf("Server.Mode = %q, want production", cfg.Server.Mode)
	}
	if cfg.Server.I18N.DefaultLanguage != "en" || strings.Join(cfg.Server.I18N.AvailableLanguages, ",") != strings.Join(i18n.Languages(), ",") {
		t.Errorf("server.i18n defaults = %+v, want en and all registered languages %v", cfg.Server.I18N, i18n.Languages())
	}
	notifications := cfg.Server.Notifications
	if notifications.WebUI.Position != "top-right" || notifications.WebUI.Duration != 3 || notifications.WebUI.WarningDuration != 5 {
		t.Errorf("notification WebUI defaults = %+v", notifications.WebUI)
	}
	if notifications.Email.SMTP.Port != 587 || notifications.Email.SMTP.TLS != "auto" || notifications.Email.Enabled {
		t.Errorf("notification email defaults = %+v", notifications.Email)
	}
	if !notifications.Email.Events.BackupFailed || !notifications.Email.Events.SSLExpiring || !notifications.Email.Events.SSLRenewalFailed || !notifications.Email.Events.SecurityAlert || !notifications.Email.Events.SchedulerError || !notifications.Email.Events.UpdateInstalled || notifications.Email.Events.Startup || notifications.Email.Events.Shutdown {
		t.Errorf("notification event defaults = %+v", notifications.Email.Events)
	}
	if !notifications.DiskLow.Enabled || notifications.DiskLow.ThresholdPercent != 85 || notifications.DiskLow.CheckInterval != "5m" || notifications.DiskLow.Repeat != "24h" {
		t.Errorf("disk-low defaults = %+v", notifications.DiskLow)
	}
	if !notifications.DatabaseError.Enabled || notifications.DatabaseError.Failures != 3 || notifications.DatabaseError.CheckInterval != "1m" || notifications.DatabaseError.Repeat != "24h" {
		t.Errorf("database-error defaults = %+v", notifications.DatabaseError)
	}
	if cfg.Server.Tokens.MaxLinked != 25 || cfg.Server.Tokens.CookieMaxAge != "1y" || cfg.Server.Tokens.IdlePurgeDays != 0 {
		t.Errorf("token defaults = %+v, want 25 linked tokens, 1y cookie, and no idle purge", cfg.Server.Tokens)
	}
	if cfg.Server.Tokens.CookieMaxAgeSeconds() != 365*24*60*60 {
		t.Errorf("token cookie lifetime = %d seconds, want one year", cfg.Server.Tokens.CookieMaxAgeSeconds())
	}
	if cfg.Limit.Strict != (RateLimitRuleConfig{Requests: 10, Window: 900}) || cfg.Limit.AuthFailures != (RateLimitRuleConfig{Requests: 5, Window: 900, PrefixRequests: 20, GlobalRequests: 1000}) {
		t.Errorf("strict/auth-failure limits = %+v, want documented defaults", cfg.Limit)
	}
	if !cfg.Server.Metrics.Enabled || !cfg.Server.Metrics.Root.Enabled {
		t.Error("metrics and root aliases should be enabled by default")
	}
	if !cfg.Server.GeoIP.Enabled || len(cfg.Server.GeoIP.DenyCountries) != 0 || len(cfg.Server.GeoIP.AllowCountries) != 0 || len(cfg.Server.GeoIP.Presets) != 0 {
		t.Errorf("GeoIP defaults = %+v, want enabled with empty country lists and presets", cfg.Server.GeoIP)
	}
	if !cfg.Server.Metrics.IncludeSystem || !cfg.Server.Metrics.IncludeRuntime || cfg.Server.Metrics.Loki.MaxEntries != 1000 || cfg.Server.Metrics.Loki.MaxAge != time.Hour {
		t.Errorf("metrics defaults = %+v, want system/runtime collection and bounded Loki defaults", cfg.Server.Metrics)
	}
	if cfg.WebUI.Theme != "dark" {
		t.Errorf("WebUI.Theme = %q, want dark", cfg.WebUI.Theme)
	}
	if !cfg.WebUI.Notifications.Enabled {
		t.Error("WebUI.Notifications.Enabled should default to true")
	}
	if len(cfg.WebRobots.Allow) != 2 || cfg.WebRobots.Allow[0] != "/" || cfg.WebRobots.Allow[1] != "/api" {
		t.Errorf("WebRobots.Allow = %v, want [/ /api]", cfg.WebRobots.Allow)
	}
	if len(cfg.WebRobots.Deny) != 1 || cfg.WebRobots.Deny[0] != "/debug" {
		t.Errorf("WebRobots.Deny = %v, want [/debug]", cfg.WebRobots.Deny)
	}
	if len(cfg.Web.CORS.AllowedOrigins) != 1 || cfg.Web.CORS.AllowedOrigins[0] != "*" {
		t.Errorf("web.cors defaults = %+v, want wildcard", cfg.Web.CORS)
	}
	if !cfg.Server.Notifications.Email.Events.UpdateFailed || !cfg.Server.Notifications.Email.Events.UpdateStaged {
		t.Error("update_failed and update_staged email events should default to enabled")
	}
	if !strings.Contains(cfg.Server.Pages.Help.MCP, "getCountries") || !strings.Contains(cfg.Server.Pages.Help.MCP, "Example prompts") {
		t.Errorf("server.pages.help.mcp default is missing project tools or prompts: %q", cfg.Server.Pages.Help.MCP)
	}
	if !cfg.Web.Headers.ClearSiteData.OnTokenRevocation || !cfg.Web.Headers.ClearSiteData.OnConsentWithdrawal || cfg.Web.Headers.ClearSiteData.ExecutionContexts {
		t.Errorf("Clear-Site-Data defaults = %+v", cfg.Web.Headers.ClearSiteData)
	}
}

func TestContactMailboxDefaultsFollowFQDNAndHonorOptOut(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Server.FQDN = "countries.example"
	applyContactMailboxDefaults(cfg)
	if cfg.Server.Contact.Admin.Email != "webmaster@countries.example" || cfg.Server.Contact.Security.Email != "security@countries.example" || cfg.Server.Contact.Abuse.Email != "abuse@countries.example" || cfg.Server.Contact.Postmaster.Email != "postmaster@countries.example" {
		t.Fatalf("contact mailbox defaults = %+v, want role mailboxes at countries.example", cfg.Server.Contact)
	}
	if got := cfg.Server.Contact.PostmasterRecipient(); got != "postmaster@countries.example" {
		t.Fatalf("postmaster recipient = %q, want postmaster@countries.example", got)
	}
	cfg.Server.Contact.Admin.Email = ""
	cfg.Server.Contact.Security.Email = ""
	cfg.Server.Contact.Abuse.Email = ""
	cfg.Server.Contact.Postmaster.Email = ""
	applyContactMailboxDefaults(cfg)
	if cfg.Server.Contact.Admin.Email != "webmaster@countries.example" || cfg.Server.Contact.Security.Email != "" || cfg.Server.Contact.Abuse.Email != "" || cfg.Server.Contact.Postmaster.Email != "" {
		t.Fatalf("explicit empty mailbox handling = %+v, want admin default and opt-outs preserved", cfg.Server.Contact)
	}
	if got := cfg.Server.Contact.PostmasterRecipient(); got != "webmaster@countries.example" {
		t.Fatalf("empty postmaster recipient = %q, want admin fallback", got)
	}
}

func TestValidateOverlayConfigAllowsUnsetSAMAddress(t *testing.T) {
	cfg := DefaultConfig()
	var warnings bytes.Buffer
	previousWriter := log.Writer()
	log.SetOutput(&warnings)
	t.Cleanup(func() { log.SetOutput(previousWriter) })

	validateOverlayConfig(cfg)

	if cfg.Server.I2P.SAMAddress != "" {
		t.Fatalf("i2p.sam_address = %q, want empty when no external SAM bridge is configured", cfg.Server.I2P.SAMAddress)
	}
	if strings.Contains(warnings.String(), "invalid i2p.sam_address") {
		t.Fatalf("unset optional SAM bridge produced a validation warning: %s", warnings.String())
	}
}

func TestLoggingConfigUsesDocumentedServerLogsPaths(t *testing.T) {
	cfg := DefaultConfig()
	if err := yaml.Unmarshal([]byte("server:\n  logs:\n    level: debug\n    defaults:\n      custom: '{remote_ip} {method} {status}'\n      rotate: weekly,50MB\n      keep: none\n    access:\n      format: custom\n      rotate: monthly\n      keep: 3\n"), cfg); err != nil {
		t.Fatalf("decode server.logs config: %v", err)
	}
	if cfg.Server.Logging.Level != "debug" || cfg.Server.Logging.Access.Format != "custom" || cfg.Server.Logging.Defaults.Custom != "{remote_ip} {method} {status}" || cfg.Server.Logging.Defaults.Rotate != "weekly,50MB" || cfg.Server.Logging.Defaults.Keep != "none" || cfg.Server.Logging.Access.Rotate != "monthly" || cfg.Server.Logging.Access.Keep != "3" {
		t.Fatalf("server.logs config = %+v, want documented level/access/defaults values", cfg.Server.Logging)
	}
}

func TestConfiguredConnectionHelpers(t *testing.T) {
	for input, want := range map[string]string{"": "sqlite", " sqlite3 ": "sqlite", "TURSO": "libsql", "custom": "custom"} {
		if got := normalizeConfiguredDatabaseDriver(input); got != want {
			t.Errorf("normalizeConfiguredDatabaseDriver(%q) = %q, want %q", input, got, want)
		}
	}
	for input, want := range map[string]string{"libsql://db.example": "libsql", "https://db.example": "https", "file:./server.db": "file", "server.db": ""} {
		if got := connectionURLScheme(input); got != want {
			t.Errorf("connectionURLScheme(%q) = %q, want %q", input, got, want)
		}
	}
	for input, want := range map[string]bool{
		"redis://user:password@cache.example":                               true,
		"libsql://db.example?authToken=secret":                              true,
		"libsql://db.example?jwt=secret":                                    true,
		"host=db.example user=app password='secret value' sslmode=require":  true,
		"Server=db.example;Database=countries;Pass" + "word={secret;value}": true,
		"libsql://db.example":                                               false,
		"broken?password=secret":                                            true,
	} {
		if got := connectionURLHasCredentials(input); got != want {
			t.Errorf("connectionURLHasCredentials(%q) = %t, want %t", input, got, want)
		}
	}
}

func TestPersistConnectionSeeds(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "server.yml")
	if err := os.WriteFile(configPath, []byte("cache: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := persistConnectionSeed(configPath, "cache.url", "redis://cache.example", false); err != nil {
		t.Fatalf("persist regular connection seed: %v", err)
	}
	configData, err := os.ReadFile(configPath)
	if err != nil || !bytes.Contains(configData, []byte("redis://cache.example")) {
		t.Fatalf("server.yml does not contain the saved cache URL: %s (%v)", configData, err)
	}
	secretPath := filepath.Join(dir, "secrets.yml")
	if err := os.WriteFile(secretPath, []byte("# preserve operator notes\nsecurity:\n  encryption_key: retained-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := persistConnectionSeed(configPath, "db.token", "remote-token", true); err != nil {
		t.Fatalf("persist secret connection seed: %v", err)
	}
	secretData, err := os.ReadFile(secretPath)
	if err != nil || !bytes.Contains(secretData, []byte("remote-token")) {
		t.Fatalf("secrets.yml does not contain the saved token: %s (%v)", secretData, err)
	}
	if !bytes.Contains(secretData, []byte("# preserve operator notes")) || !bytes.Contains(secretData, []byte("retained-key")) {
		t.Fatalf("secrets.yml lost existing content while saving the token: %s", secretData)
	}
	info, err := os.Stat(secretPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("secrets.yml permissions = %v, %v; want 0600", info, err)
	}
	if err := persistConnectionSeed(filepath.Join(dir, "missing.yml"), "cache.url", "redis://cache.example", false); err == nil {
		t.Fatal("persistConnectionSeed() accepted a missing config file")
	}
	if err := os.WriteFile(configPath, []byte("server: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := persistConnectionSeed(configPath, "cache.url", "redis://cache.example", false); err == nil {
		t.Fatal("persistConnectionSeed() accepted malformed YAML")
	}
}

func TestSeedDatabaseFieldsFromInitEnvironment(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "server.yml")
	if err := os.WriteFile(configPath, []byte("db: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"DATABASE_URL", "CACHE_URL", "DATABASE_DRIVER", "DB_TYPE", "DB_HOST", "DB_PORT", "DB_NAME", "DB_USER", "DB_PASSWORD", "DB_TOKEN", "CACHE_TYPE", "CACHE_HOST", "CACHE_PORT", "CACHE_DB", "CACHE_USER", "CACHE_PASSWORD"} {
		t.Setenv(name, "")
	}
	t.Setenv("DB_TYPE", "postgres")
	t.Setenv("DB_HOST", "db.example.test")
	t.Setenv("DB_PORT", "5432")
	t.Setenv("DB_NAME", "countries")
	t.Setenv("DB_USER", "service")
	t.Setenv("DB_PASSWORD", "secret-value")
	cfg := DefaultConfig()
	if err := seedConnectionEnvironment(configPath, cfg, true); err != nil {
		t.Fatalf("seedConnectionEnvironment() error = %v", err)
	}
	if cfg.Server.Database.Driver != "postgres" || cfg.Server.Database.Host != "db.example.test" || cfg.Server.Database.Port != "5432" || cfg.Server.Database.Name != "countries" || cfg.Server.Database.Username != "service" || cfg.Server.Database.Password != "secret-value" {
		t.Fatalf("seeded database config = %+v", cfg.Server.Database)
	}
	secrets, err := os.ReadFile(filepath.Join(dir, "secrets.yml"))
	if err != nil || !bytes.Contains(secrets, []byte("secret-value")) {
		t.Fatalf("database password was not stored in secrets.yml: %s (%v)", secrets, err)
	}
}

func TestSeedCacheFieldsFromInitEnvironment(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "server.yml")
	if err := os.WriteFile(configPath, []byte("cache: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"DATABASE_URL", "CACHE_URL", "CACHE_TYPE", "CACHE_HOST", "CACHE_PORT", "CACHE_DB", "CACHE_USER", "CACHE_PASSWORD", "DB_TYPE", "DB_HOST", "DB_PORT", "DB_NAME", "DB_USER", "DB_PASSWORD", "DB_TOKEN"} {
		t.Setenv(name, "")
	}
	t.Setenv("CACHE_TYPE", "redis")
	t.Setenv("CACHE_HOST", "cache.example.test")
	t.Setenv("CACHE_PORT", "6380")
	t.Setenv("CACHE_DB", "4")
	t.Setenv("CACHE_USER", "service")
	t.Setenv("CACHE_PASSWORD", "cache-secret")
	cfg := DefaultConfig()
	if err := seedConnectionEnvironment(configPath, cfg, true); err != nil {
		t.Fatalf("seedConnectionEnvironment() error = %v", err)
	}
	cache := cfg.Server.Cache
	if cache.Type != "redis" || cache.Host != "cache.example.test" || cache.Port != 6380 || cache.Database != 4 || cache.Username != "service" || cache.Password != "cache-secret" {
		t.Fatalf("seeded cache config = %+v", cache)
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"cache.type", "cache.host", "cache.port", "cache.db", "cache.username"} {
		if mappingNodeValueAtPath(document.Content[0], key) == nil {
			t.Errorf("server.yml is missing seeded %s", key)
		}
	}
	if bytes.Contains(data, []byte("cache-secret")) {
		t.Fatal("cache password was written to server.yml")
	}
	secrets, err := os.ReadFile(filepath.Join(dir, "secrets.yml"))
	if err != nil || !bytes.Contains(secrets, []byte("cache-secret")) {
		t.Fatalf("cache password was not stored in secrets.yml: %s (%v)", secrets, err)
	}
	t.Setenv("CACHE_HOST", "changed.example.test")
	t.Setenv("CACHE_PORT", "6381")
	t.Setenv("CACHE_PASSWORD", "changed-secret")
	if err := seedConnectionEnvironment(configPath, cfg, false); err != nil {
		t.Fatalf("later seedConnectionEnvironment() error = %v", err)
	}
	if cfg.Server.Cache.Host != "cache.example.test" || cfg.Server.Cache.Port != 6380 || cfg.Server.Cache.Password != "cache-secret" {
		t.Fatalf("later cache environment changed saved settings: %+v", cfg.Server.Cache)
	}
}

func TestCacheURLWinsOverSeparateInitEnvironment(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "server.yml")
	if err := os.WriteFile(configPath, []byte("cache: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"DATABASE_URL", "CACHE_URL", "CACHE_TYPE", "CACHE_HOST", "CACHE_PORT", "CACHE_DB", "CACHE_USER", "CACHE_PASSWORD", "DB_TYPE", "DB_HOST", "DB_PORT", "DB_NAME", "DB_USER", "DB_PASSWORD", "DB_TOKEN"} {
		t.Setenv(name, "")
	}
	cacheURL := "rediss://service:cache-secret@cache.example.test:6380/4"
	t.Setenv("CACHE_URL", cacheURL)
	t.Setenv("CACHE_TYPE", "valkey")
	t.Setenv("CACHE_HOST", "ignored.example.test")
	t.Setenv("CACHE_PASSWORD", "ignored-secret")
	cfg := DefaultConfig()
	if err := seedConnectionEnvironment(configPath, cfg, true); err != nil {
		t.Fatalf("seedConnectionEnvironment() error = %v", err)
	}
	if cfg.Server.Cache.URL != cacheURL || cfg.Server.Cache.Type != "redis" || cfg.Server.Cache.Host != "localhost" {
		t.Fatalf("CACHE_URL did not take precedence: %+v", cfg.Server.Cache)
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("cache-secret")) || bytes.Contains(data, []byte("ignored-secret")) {
		t.Fatal("cache URL or ignored password was written to server.yml")
	}
	secrets, err := os.ReadFile(filepath.Join(dir, "secrets.yml"))
	if err != nil || !bytes.Contains(secrets, []byte(cacheURL)) || bytes.Contains(secrets, []byte("ignored-secret")) {
		t.Fatalf("CACHE_URL secrets = %s (%v)", secrets, err)
	}
}

func TestFirstRunSeedsBrandingAndI2PEnvironmentOnlyOnce(t *testing.T) {
	for _, name := range []string{"APPLICATION_NAME", "APPLICATION_TAGLINE", "I2P_ENABLED", "DATABASE_URL", "CACHE_URL", "DB_TYPE", "DB_HOST", "DB_PORT", "DB_NAME", "DB_USER", "DB_PASSWORD", "DB_TOKEN", "CACHE_TYPE", "CACHE_HOST", "CACHE_PORT", "CACHE_DB", "CACHE_USER", "CACHE_PASSWORD", "SMTP_HOST", "SMTP_PORT", "SMTP_USERNAME", "SMTP_PASSWORD", "SMTP_TLS", "SMTP_FROM_NAME", "SMTP_FROM_EMAIL"} {
		t.Setenv(name, "")
	}
	t.Setenv("APPLICATION_NAME", "Example Country Service")
	t.Setenv("APPLICATION_TAGLINE", "Reference data for everyone")
	t.Setenv("I2P_ENABLED", "no")
	path := filepath.Join(testutil.TempDir(t), "server.yml")
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("first LoadConfigFromFile() error = %v", err)
	}
	if cfg.Server.Branding.Title != "Example Country Service" || cfg.Server.Branding.Tagline != "Reference data for everyone" || cfg.Server.I2P.Enabled {
		t.Fatalf("first-run environment values = title %q, tagline %q, I2P %t", cfg.Server.Branding.Title, cfg.Server.Branding.Tagline, cfg.Server.I2P.Enabled)
	}
	t.Setenv("APPLICATION_NAME", "Changed Name")
	t.Setenv("APPLICATION_TAGLINE", "Changed tagline")
	t.Setenv("I2P_ENABLED", "yes")
	cfg, err = LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("second LoadConfigFromFile() error = %v", err)
	}
	if cfg.Server.Branding.Title != "Example Country Service" || cfg.Server.Branding.Tagline != "Reference data for everyone" || cfg.Server.I2P.Enabled {
		t.Fatalf("init-only values changed on later start: title %q, tagline %q, I2P %t", cfg.Server.Branding.Title, cfg.Server.Branding.Tagline, cfg.Server.I2P.Enabled)
	}
}

func TestDatabaseURLSeedsDriverFromURLOrNativeForm(t *testing.T) {
	for _, test := range []struct {
		name, value, driver, want string
	}{
		{"postgres URL", "postgres://db.example.test/countries", "", "postgres"},
		{"MySQL URL", "mysql://db.example.test/countries", "", "mysql"},
		{"SQL Server URL", "sqlserver://db.example.test?database=countries", "", "mssql"},
		{"PostgreSQL native", "host=db.example.test dbname=countries", "", "postgres"},
		{"SQL Server native", "Server=db.example.test;Database=countries", "", "mssql"},
		{"native with driver", "service@tcp(db.example.test:3306)/countries", "mysql", "mysql"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			configPath := filepath.Join(dir, "server.yml")
			if err := os.WriteFile(configPath, []byte("db: {}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"DATABASE_URL", "CACHE_URL", "DATABASE_DRIVER", "DB_TYPE", "DB_HOST", "DB_PORT", "DB_NAME", "DB_USER", "DB_PASSWORD", "DB_TOKEN", "CACHE_TYPE", "CACHE_HOST", "CACHE_PORT", "CACHE_DB", "CACHE_USER", "CACHE_PASSWORD"} {
				t.Setenv(name, "")
			}
			t.Setenv("DATABASE_URL", test.value)
			t.Setenv("DB_TYPE", test.driver)
			cfg := DefaultConfig()
			if err := seedConnectionEnvironment(configPath, cfg, true); err != nil {
				t.Fatalf("seedConnectionEnvironment() error = %v", err)
			}
			if cfg.Server.Database.Driver != test.want {
				t.Fatalf("seeded driver = %q, want %q", cfg.Server.Database.Driver, test.want)
			}
		})
	}
}

func TestOutputEnvironmentOverridesWithoutPersisting(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "server.yml")
	if err := os.WriteFile(path, []byte("output:\n  color: false\n  emoji: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COUNTRIES_OUTPUT_COLOR", "yes")
	t.Setenv("COUNTRIES_OUTPUT_EMOJI", "no")
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	if !cfg.Output.Color || cfg.Output.Emoji || !cfg.Output.ColorSet || !cfg.Output.EmojiSet || cfg.Output.ColorSource != "COUNTRIES_OUTPUT_COLOR" || cfg.Output.EmojiSource != "COUNTRIES_OUTPUT_EMOJI" {
		t.Fatalf("effective output config = %+v", cfg.Output)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	color := mappingNodeValueAtPath(document.Content[0], "output.color")
	emoji := mappingNodeValueAtPath(document.Content[0], "output.emoji")
	if color == nil || color.Value != "false" || emoji == nil || emoji.Value != "true" {
		t.Fatalf("environment output values were persisted: color=%v emoji=%v", color, emoji)
	}
}

func TestOutputColorAutoPreservesAutomaticModeAndSavedValue(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "server.yml")
	if err := os.WriteFile(path, []byte("output:\n  color: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COUNTRIES_OUTPUT_COLOR", "auto")
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	if cfg.Output.ColorSet || cfg.Output.ColorSource != "COUNTRIES_OUTPUT_COLOR" {
		t.Fatalf("automatic output config = %+v", cfg.Output)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "color: true") {
		t.Fatalf("automatic environment override changed saved file value: %s", data)
	}
	var document yaml.Node
	if err := yaml.Unmarshal([]byte("output:\n  color: auto\n"), &document); err != nil {
		t.Fatal(err)
	}
	var output OutputConfig
	if err := document.Content[0].Content[1].Decode(&output); err != nil {
		t.Fatalf("decode output auto value: %v", err)
	}
	if output.ColorSet || !output.FileColorSet || !output.FileColorAuto {
		t.Fatalf("file auto output config = %+v", output)
	}
}

func TestNormalizeDatabaseTLSPathsUsesPrivateSSLDirectory(t *testing.T) {
	configDir := testutil.TempDir(t)
	sslDir := filepath.Join(configDir, "ssl")
	if err := os.MkdirAll(sslDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, mode := range map[string]os.FileMode{"ca.pem": 0o644, "client.pem": 0o644, "client.key": 0o600} {
		if err := os.WriteFile(filepath.Join(sslDir, name), []byte("test"), mode); err != nil {
			t.Fatal(err)
		}
	}
	cfg := DefaultConfig()
	cfg.ConfigDir = configDir
	cfg.Server.Database.SSLCa = "ca.pem"
	cfg.Server.Database.SSLCert = filepath.Join(sslDir, "client.pem")
	cfg.Server.Database.SSLKey = "client.key"
	normalizeDatabaseTLSPaths(cfg)
	if cfg.Server.Database.SSLCa != filepath.Join(sslDir, "ca.pem") || cfg.Server.Database.SSLCert != filepath.Join(sslDir, "client.pem") || cfg.Server.Database.SSLKey != filepath.Join(sslDir, "client.key") {
		t.Fatalf("normalized TLS paths = (%q, %q, %q)", cfg.Server.Database.SSLCa, cfg.Server.Database.SSLCert, cfg.Server.Database.SSLKey)
	}
	cfg.Server.Database.SSLCa = "../outside.pem"
	normalizeDatabaseTLSPaths(cfg)
	if !strings.HasSuffix(cfg.Server.Database.SSLCa, ".invalid-database-tls-path") {
		t.Fatalf("escaping TLS path = %q, want invalid path sentinel", cfg.Server.Database.SSLCa)
	}
}

func TestNormalizeDatabaseTLSPathsInConnectionURLs(t *testing.T) {
	configDir := testutil.TempDir(t)
	sslDir := filepath.Join(configDir, "ssl")
	if err := os.MkdirAll(sslDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, mode := range map[string]os.FileMode{"ca.pem": 0o644, "client.pem": 0o644, "client.key": 0o600} {
		if err := os.WriteFile(filepath.Join(sslDir, name), []byte("test"), mode); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name   string
		driver string
		url    string
		paths  map[string]string
	}{
		{
			name:   "postgres URL",
			driver: "postgres",
			url:    "postgres://db.example/countries?sslrootcert=ca.pem&sslcert=client.pem&sslkey=client.key",
			paths:  map[string]string{"sslrootcert": "ca.pem", "sslcert": "client.pem", "sslkey": "client.key"},
		},
		{
			name:   "mysql URL aliases",
			driver: "mysql",
			url:    "mysql://db.example/countries?ssl_ca=ca.pem&ssl_cert=client.pem&ssl_key=client.key",
			paths:  map[string]string{"ssl_ca": "ca.pem", "ssl_cert": "client.pem", "ssl_key": "client.key"},
		},
		{
			name:   "SQL Server URL aliases",
			driver: "mssql",
			url:    "sqlserver://db.example?database=countries&certificate=ca.pem&ssl_cert=client.pem&ssl_key=client.key",
			paths:  map[string]string{"certificate": "ca.pem", "ssl_cert": "client.pem", "ssl_key": "client.key"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.ConfigDir = configDir
			cfg.Server.Database.Driver = test.driver
			cfg.Server.Database.URL = test.url
			normalizeDatabaseTLSPaths(cfg)
			parsed, err := url.Parse(cfg.Server.Database.URL)
			if err != nil {
				t.Fatalf("parse normalized connection URL: %v", err)
			}
			for option, name := range test.paths {
				if got, want := parsed.Query().Get(option), filepath.Join(sslDir, name); got != want {
					t.Errorf("normalized %s = %q, want %q", option, got, want)
				}
			}
		})
	}
}

func TestNormalizeDatabaseTLSPathsRejectsURLTraversal(t *testing.T) {
	configDir := testutil.TempDir(t)
	cfg := DefaultConfig()
	cfg.ConfigDir = configDir
	cfg.Server.Database.URL = "postgres://db.example/countries?sslrootcert=../secret.pem"
	normalizeDatabaseTLSPaths(cfg)
	parsed, err := url.Parse(cfg.Server.Database.URL)
	if err != nil {
		t.Fatalf("parse normalized connection URL: %v", err)
	}
	if !strings.HasSuffix(parsed.Query().Get("sslrootcert"), ".invalid-database-tls-path") {
		t.Fatalf("escaping URL CA path = %q, want invalid path sentinel", parsed.Query().Get("sslrootcert"))
	}
}

func TestCORSUsesCanonicalScalarPolicyAndMigratesLegacyMapping(t *testing.T) {
	var canonical Config
	if err := yaml.Unmarshal([]byte("web:\n  cors: 'fqdn,remote,https://app.example'\n"), &canonical); err != nil {
		t.Fatalf("decode canonical CORS policy: %v", err)
	}
	if got, want := canonical.Web.CORS.AllowedOrigins, []string{"fqdn", "remote", "https://app.example"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("canonical CORS origins = %#v, want %#v", got, want)
	}
	encoded, err := yaml.Marshal(canonical)
	if err != nil {
		t.Fatalf("encode canonical CORS policy: %v", err)
	}
	if !strings.Contains(string(encoded), "cors: fqdn,remote,https://app.example") || strings.Contains(string(encoded), "allowed_origins:") || strings.Contains(string(encoded), "allow_credentials:") {
		t.Fatalf("serialized CORS is not the scalar policy: %s", encoded)
	}

	var document yaml.Node
	if err := yaml.Unmarshal([]byte("server:\n  cors:\n    allowed_origins: [https://legacy.example]\n    allow_credentials: false\n    max_age: 120\n"), &document); err != nil {
		t.Fatalf("decode legacy CORS mapping: %v", err)
	}
	migrated := normalizeYAMLConfigSource(document.Content[0])
	migratedBytes, err := yaml.Marshal(migrated)
	if err != nil {
		t.Fatalf("encode migrated CORS mapping: %v", err)
	}
	var legacy Config
	if err := yaml.Unmarshal(migratedBytes, &legacy); err != nil {
		t.Fatalf("decode migrated CORS mapping: %v", err)
	}
	if got := legacy.Web.CORS.AllowedOrigins; !reflect.DeepEqual(got, []string{"https://legacy.example"}) {
		t.Fatalf("migrated CORS origins = %#v, want legacy origin", got)
	}
	if strings.Contains(string(migratedBytes), "server:\n  cors:") || strings.Contains(string(migratedBytes), "allow_credentials:") || strings.Contains(string(migratedBytes), "max_age: 120") {
		t.Fatalf("legacy CORS settings were not canonicalized: %s", migratedBytes)
	}
}

func TestCSRFSettingsAreRemovedBecauseTheyAreNotConfigurable(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{name: "canonical web path", input: "web:\n  csrf:\n    enabled: false\n"},
		{name: "legacy security path", input: "server:\n  security:\n    csrf:\n      enabled: false\n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var document yaml.Node
			if err := yaml.Unmarshal([]byte(test.input), &document); err != nil {
				t.Fatalf("parse CSRF config: %v", err)
			}
			root := document.Content[0]
			applyLegacyConfigMigrations(root)
			for _, path := range []string{"web.csrf", "server.csrf", "server.security.csrf"} {
				if value := mappingNodeValueAtPath(root, path); value != nil {
					t.Fatalf("removed CSRF setting %s remains: %#v", path, value)
				}
			}
		})
	}
}

func TestResetInvalidNotificationConfig(t *testing.T) {
	tests := []struct {
		message string
		mutate  func(*Config)
		check   func(*testing.T, *Config)
	}{
		{message: "notifications.webui.position", mutate: func(cfg *Config) { cfg.Server.Notifications.WebUI.Position = "invalid" }, check: func(t *testing.T, cfg *Config) {
			if cfg.Server.Notifications.WebUI.Position != DefaultConfig().Server.Notifications.WebUI.Position {
				t.Fatal("toast position was not reset")
			}
		}},
		{message: "disk_low.threshold_percent", mutate: func(cfg *Config) { cfg.Server.Notifications.DiskLow.ThresholdPercent = 999 }, check: func(t *testing.T, cfg *Config) {
			if cfg.Server.Notifications.DiskLow.ThresholdPercent != DefaultConfig().Server.Notifications.DiskLow.ThresholdPercent {
				t.Fatal("disk threshold was not reset")
			}
		}},
		{message: "unclassified notification error", mutate: func(cfg *Config) { cfg.Server.Notifications.WebUI.Duration = -1 }, check: func(t *testing.T, cfg *Config) {
			if !reflect.DeepEqual(cfg.Server.Notifications, DefaultConfig().Server.Notifications) {
				t.Fatal("notification settings were not fully reset")
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.message, func(t *testing.T) {
			cfg := DefaultConfig()
			test.mutate(cfg)
			resetInvalidNotificationConfig(cfg, errors.New(test.message))
			test.check(t, cfg)
		})
	}
}

func TestDebugSettingsDefaultsAndBooleanParsing(t *testing.T) {
	cfg := DefaultConfig()
	debug := cfg.Server.Debug
	if !debug.Pprof || !debug.LogQueries || !debug.LogCache || debug.LogBodies || !debug.RuntimeEndpoints || debug.MaxBodyLogSize != "10KB" || debug.BlockProfileRate != 1 || debug.MutexProfileFraction != 1 {
		t.Fatalf("debug defaults = %+v", debug)
	}
	if err := yaml.Unmarshal([]byte("pprof: no\nlog_bodies: yes\nblock_profile_rate: 0\n"), &cfg.Server.Debug); err != nil {
		t.Fatalf("decode debug settings: %v", err)
	}
	if cfg.Server.Debug.Pprof || !cfg.Server.Debug.LogBodies || cfg.Server.Debug.BlockProfileRate != 0 || cfg.Server.Debug.LogQueries != debug.LogQueries {
		t.Fatalf("parsed debug settings = %+v", cfg.Server.Debug)
	}
	if got := cfg.Server.Debug.BodyLogLimit(); got != 10*1024 {
		t.Errorf("BodyLogLimit() = %d, want %d", got, 10*1024)
	}
}

func TestLoadGeneratesWebhookSecretInPrivateSecretsFile(t *testing.T) {
	directory := testutil.TempDir(t)
	path := filepath.Join(directory, "server.yml")
	contents := "server:\n  contact:\n    admin:\n      webhooks:\n        generic: https://hooks.example.test/notify\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	secret := cfg.Server.Contact.Admin.WebhookSecrets["generic"]
	if len(secret) < 40 {
		stored, readErr := os.ReadFile(filepath.Join(directory, "secrets.yml"))
		mainConfig, mainReadErr := os.ReadFile(path)
		t.Fatalf("generated webhook secret length = %d, endpoint=%q, stored webhook key=%t, config has nested URL=%t, config has flattened URL=%t, read errors=%v/%v", len(secret), cfg.Server.Contact.Admin.Webhooks["generic"], strings.Contains(string(stored), "generic_secret:"), strings.Contains(string(mainConfig), "generic: https://"), strings.Contains(string(mainConfig), "webhooks_generic:"), readErr, mainReadErr)
	}
	info, err := os.Stat(filepath.Join(directory, "secrets.yml"))
	if err != nil {
		t.Fatalf("stat secrets.yml: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("secrets.yml mode = %04o, want 0600", info.Mode().Perm())
	}
	encoded, err := os.ReadFile(filepath.Join(directory, "secrets.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), "generic_secret:") || !strings.Contains(string(encoded), secret) {
		t.Error("secrets.yml does not contain the generated webhook signing secret")
	}
}

func TestWebSecurityKeyserverConfiguration(t *testing.T) {
	cfg := DefaultConfig()
	if err := yaml.Unmarshal([]byte("web:\n  security:\n    keyservers:\n      - keys.openpgp.org\n    publish_pgp_key: true\n"), cfg); err != nil {
		t.Fatalf("unmarshal web security configuration: %v", err)
	}
	if len(cfg.Web.Security.Keyservers) != 1 || cfg.Web.Security.Keyservers[0] != "keys.openpgp.org" || !cfg.Web.Security.PublishPGPKey {
		t.Fatalf("web security config = %+v", cfg.Web.Security)
	}
}

func TestLoadDNSCredentialsEncryptsAndMigratesToSecretsFile(t *testing.T) {
	dir := testutil.TempDir(t)
	configPath := filepath.Join(dir, "server.yml")
	secretsPath := filepath.Join(dir, "secrets.yml")
	config := "server:\n  ssl:\n    enabled: true\n    letsencrypt:\n      enabled: true\n      challenge: dns-01\n      dns_provider: cloudflare\n      dns_credentials:\n        CF_DNS_API_TOKEN: operator-secret-value\n"
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(configPath)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	if !cfg.Server.SSL.Enabled || !cfg.Server.SSL.LetsEncrypt.Enabled || cfg.Server.SSL.LetsEncrypt.Challenge != "dns-01" || cfg.Server.SSL.LetsEncrypt.DNSProvider != "cloudflare" {
		t.Fatalf("server.ssl settings = %+v", cfg.Server.SSL)
	}
	if cfg.Server.SSL.LetsEncrypt.DNSCredentials["CF_DNS_API_TOKEN"] != "operator-secret-value" {
		t.Fatal("DNS credential was not available in the loaded config")
	}
	mainConfig, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(mainConfig), "operator-secret-value") || strings.Contains(string(mainConfig), "dns_credentials") {
		t.Fatal("DNS credential remained in server.yml after migration")
	}
	var secrets struct {
		SSL struct {
			LetsEncrypt struct {
				DNSCredentials map[string]string `yaml:"dns_credentials"`
			} `yaml:"letsencrypt"`
		} `yaml:"ssl"`
	}
	secretData, err := os.ReadFile(secretsPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(secretData, &secrets); err != nil {
		t.Fatal(err)
	}
	stored := secrets.SSL.LetsEncrypt.DNSCredentials["CF_DNS_API_TOKEN"]
	if !strings.HasPrefix(stored, "enc:v1:") || strings.Contains(string(secretData), "operator-secret-value") {
		t.Fatal("DNS credential was not encrypted at rest")
	}
	secretInfo, err := os.Stat(secretsPath)
	if err != nil {
		t.Fatalf("stat secrets.yml: %v", err)
	}
	if secretInfo.Mode().Perm() != 0o600 {
		t.Fatalf("secrets.yml mode = %o, want 0600", secretInfo.Mode().Perm())
	}
	cfg, err = LoadConfigFromFile(configPath)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() after migration error = %v", err)
	}
	if cfg.Server.SSL.LetsEncrypt.DNSCredentials["CF_DNS_API_TOKEN"] != "operator-secret-value" {
		t.Fatal("encrypted DNS credential did not decrypt on reload")
	}
	updatedSecrets := "ssl:\n  letsencrypt:\n    dns_credentials:\n      CF_DNS_API_TOKEN: replacement-secret-value\n"
	if err := os.WriteFile(secretsPath, []byte(updatedSecrets), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadConfigFromFile(configPath)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() after credential update error = %v", err)
	}
	if cfg.Server.SSL.LetsEncrypt.DNSCredentials["CF_DNS_API_TOKEN"] != "replacement-secret-value" {
		t.Fatal("updated plaintext DNS credential did not replace the stored value")
	}
}

func TestDNSCredentialFilePathStaysInSupplyingConfigSource(t *testing.T) {
	directory := testutil.TempDir(t)
	configPath := filepath.Join(directory, "server.yml")
	config := "server:\n  ssl:\n    letsencrypt:\n      dns_credentials:\n        DNSUPDATE_TSIG_FILE: /etc/certbot/dns.conf\n        DNSUPDATE_TSIG_SECRET: operator-secret-value\n"
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := MigrateConfigLayout(configPath); err != nil {
		t.Fatalf("MigrateConfigLayout() error = %v", err)
	}
	mainConfig, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mainConfig), "DNSUPDATE_TSIG_FILE: /etc/certbot/dns.conf") || strings.Contains(string(mainConfig), "operator-secret-value") {
		t.Fatalf("server.yml did not retain only the file path: %s", mainConfig)
	}
	secrets, err := os.ReadFile(filepath.Join(directory, "secrets.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(secrets), "DNSUPDATE_TSIG_FILE") || !strings.Contains(string(secrets), "DNSUPDATE_TSIG_SECRET: enc:v1:") {
		t.Fatalf("secrets.yml contains the wrong DNS entries: %s", secrets)
	}
	cfg, err := LoadConfigFromFile(configPath)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	if got := cfg.Server.SSL.LetsEncrypt.DNSCredentials["DNSUPDATE_TSIG_FILE"]; got != "/etc/certbot/dns.conf" {
		t.Fatalf("loaded DNS key file path = %q", got)
	}
	secrets, err = os.ReadFile(filepath.Join(directory, "secrets.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(secrets), "DNSUPDATE_TSIG_FILE") {
		t.Fatalf("full configuration load moved the DNS key file path into secrets.yml: %s", secrets)
	}
}

func TestSecretsDNSFilePathDoesNotOverrideConfigSource(t *testing.T) {
	directory := testutil.TempDir(t)
	configPath := filepath.Join(directory, "server.yml")
	secretsPath := filepath.Join(directory, "secrets.yml")
	config := "server:\n  port: '8111'\ndb:\n  url: postgres://base.example/countries\nssl:\n  letsencrypt:\n    dns_credentials:\n      DNSUPDATE_TSIG_FILE: /etc/certbot/current.conf\n"
	secrets := "server:\n  port: '8999'\ndb:\n  url: postgres://ignored.example/countries\nssl:\n  letsencrypt:\n    dns_credentials:\n      DNSUPDATE_TSIG_FILE: /etc/certbot/ignored.conf\n"
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretsPath, []byte(secrets), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(configPath)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	if got := cfg.Server.SSL.LetsEncrypt.DNSCredentials["DNSUPDATE_TSIG_FILE"]; got != "/etc/certbot/current.conf" {
		t.Fatalf("loaded DNS key file path = %q, want the configuration source value", got)
	}
	if cfg.Server.Port != "8111" {
		t.Fatalf("secrets.yml overrode server.port with %q", cfg.Server.Port)
	}
	if cfg.Server.Database.URL != "postgres://base.example/countries" {
		t.Fatalf("non-credential db.url in secrets.yml overrode the configuration source with %q", cfg.Server.Database.URL)
	}
	stored, err := os.ReadFile(secretsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stored), "DNSUPDATE_TSIG_FILE: /etc/certbot/ignored.conf") {
		t.Fatalf("non-secret DNS path was not preserved in secrets.yml: %s", stored)
	}
}

func TestURLHasCredentialRecognizesNativeDatabaseStrings(t *testing.T) {
	for _, test := range []struct {
		value string
		want  bool
	}{
		{value: "post" + "gres://user:secret@db.example/countries", want: true},
		{value: "post" + "gres://db.example/countries?authToken=secret", want: true},
		{value: "host=db.example user=app password='secret value' sslmode=require", want: true},
		{value: "Server=db.example;Database=countries;User Id=app;Pass" + "word={secret;value}", want: true},
		{value: "post" + "gres://db.example/countries", want: false},
		{value: "Server=db.example;Database=countries;Encrypt=True", want: false},
	} {
		if got := urlHasCredential(test.value); got != test.want {
			t.Errorf("urlHasCredential(%q) = %t, want %t", test.value, got, test.want)
		}
	}
}

func TestFirstRunKeepsCLIConfigInServerConfig(t *testing.T) {
	directory := testutil.TempDir(t)
	path := filepath.Join(directory, "server.yml")
	if _, err := LoadConfigFromFile(path); err != nil {
		t.Fatalf("LoadConfigFromFile() first run: %v", err)
	}
	serverBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(serverBytes), "cli:") || !strings.Contains(string(serverBytes), "{data_dir}/cli") {
		t.Fatalf("server.yml does not contain default CLI download settings: %s", serverBytes)
	}
	if _, err := os.Stat(filepath.Join(directory, "server.d", "maintenance.yml")); !os.IsNotExist(err) {
		t.Fatalf("first run created a maintenance drop-in: %v", err)
	}
}

func TestFirstRunCreatesConfigurationDirectory(t *testing.T) {
	configDir := filepath.Join(testutil.TempDir(t), "config", "countries")
	configPath := filepath.Join(configDir, "server.yml")
	if _, err := LoadConfigFromFile(configPath); err != nil {
		t.Fatalf("LoadConfigFromFile() first run with missing directory: %v", err)
	}
	if _, err := os.Stat(configPath); err != nil {
		t.Fatalf("stat first-run configuration: %v", err)
	}
	info, err := os.Stat(configDir)
	if err != nil {
		t.Fatalf("stat configuration directory: %v", err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("configuration directory mode = %o, want 0700", info.Mode().Perm())
	}
}

func TestLoadHealthzRootAliasConfiguration(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "server.yml")
	if err := os.WriteFile(path, []byte("server:\n  healthz:\n    root:\n      enabled: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	if !cfg.Server.Healthz.Root.Enabled {
		t.Error("server.healthz.root.enabled = false, want true")
	}
}

func TestLoadNotificationConfiguration(t *testing.T) {
	t.Setenv("SMTP_HOST", "environment-relay.example.test")
	t.Setenv("SMTP_PORT", "2526")
	t.Setenv("SMTP_USERNAME", "")
	t.Setenv("SMTP_PASSWORD", "")
	t.Setenv("SMTP_TLS", "")
	t.Setenv("SMTP_FROM_NAME", "Environment Sender")
	t.Setenv("SMTP_FROM_EMAIL", "environment@example.test")
	path := filepath.Join(testutil.TempDir(t), "server.yml")
	contents := "server:\n  notifications:\n    webui:\n      position: bottom-left\n      duration: 4\n      warning_duration: 8\n    email:\n      smtp:\n        host: relay.example.test\n        port: 2525\n        tls: starttls\n      from:\n        name: Countries\n        email: mail@example.test\n      reply_to: support@example.test\n      events:\n        startup: true\n    database_error:\n      enabled: false\n      failures: 5\n      check_interval: 2m\n      repeat: 12h\n    disk_low:\n      enabled: false\n      threshold_percent: 90\n      check_interval: 10m\n      repeat: 12h\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	got := cfg.Server.Notifications
	if got.WebUI != (NotificationWebUIConfig{Position: "bottom-left", Duration: 4, WarningDuration: 8}) {
		t.Errorf("WebUI settings = %+v", got.WebUI)
	}
	if got.Email.Enabled || got.Email.SMTP.Host != "relay.example.test" || got.Email.SMTP.Port != 2525 || got.Email.SMTP.TLS != "starttls" || got.Email.From.Name != "Countries" || got.Email.From.Email != "mail@example.test" || got.Email.ReplyTo != "support@example.test" || !got.Email.Events.Startup {
		t.Errorf("email settings = %+v", got.Email)
	}
	if got.DiskLow.Enabled || got.DiskLow.ThresholdPercent != 90 || got.DiskLow.CheckInterval != "10m" || got.DiskLow.Repeat != "12h" {
		t.Errorf("disk-low settings = %+v", got.DiskLow)
	}
	if got.DatabaseError.Enabled || got.DatabaseError.Failures != 5 || got.DatabaseError.CheckInterval != "2m" || got.DatabaseError.Repeat != "12h" {
		t.Errorf("database-error settings = %+v", got.DatabaseError)
	}
	if task := cfg.Server.Scheduler.Tasks["database_check"]; task.Schedule != "@every 2m" {
		t.Errorf("database_check schedule = %q, want @every 2m", task.Schedule)
	}
}

func TestFirstRunSeedsSMTPEnvironment(t *testing.T) {
	t.Setenv("SMTP_HOST", "relay.example.test")
	t.Setenv("SMTP_PORT", "2526")
	t.Setenv("SMTP_USERNAME", "mailer")
	t.Setenv("SMTP_PASSWORD", "mail-secret")
	t.Setenv("SMTP_TLS", "starttls")
	t.Setenv("SMTP_FROM_NAME", "Countries")
	t.Setenv("SMTP_FROM_EMAIL", "mail@example.test")
	path := filepath.Join(testutil.TempDir(t), "server.yml")
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	if cfg.Server.Notifications.Email.SMTP.Host != "relay.example.test" || cfg.Server.Notifications.Email.SMTP.Port != 2526 || cfg.Server.Notifications.Email.SMTP.Username != "mailer" || cfg.Server.Notifications.Email.SMTP.Password != "mail-secret" || cfg.Server.Notifications.Email.SMTP.TLS != "starttls" || cfg.Server.Notifications.Email.From.Name != "Countries" || cfg.Server.Notifications.Email.From.Email != "mail@example.test" {
		t.Fatalf("first-run SMTP settings = %+v", cfg.Server.Notifications.Email)
	}
	var document yaml.Node
	data, err := os.ReadFile(path)
	if err != nil || yaml.Unmarshal(data, &document) != nil {
		t.Fatalf("read first-run config: %v", err)
	}
	if mappingNodeValueAtPath(document.Content[0], "notify.email.smtp_host") == nil || mappingNodeValueAtPath(document.Content[0], "notify.email.smtp_port") == nil {
		t.Fatalf("SMTP environment was not seeded into canonical config: %s", data)
	}
	var secrets yaml.Node
	secretData, err := os.ReadFile(filepath.Join(filepath.Dir(path), "secrets.yml"))
	if err != nil || yaml.Unmarshal(secretData, &secrets) != nil || mappingNodeValueAtPath(secrets.Content[0], "notify.email.smtp_password") == nil {
		t.Fatalf("SMTP password was not seeded into canonical secrets: %v", err)
	}
}

func TestSaveUsesCanonicalSectionLayout(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "server.yml")
	cfg := DefaultConfig()
	task := cfg.Server.Scheduler.Tasks["token_cleanup"]
	task.Schedule = "@every 20m"
	cfg.Server.Scheduler.Tasks["token_cleanup"] = task
	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	root := document.Content[0]
	if mappingNodeValueAtPath(root, "server.database") != nil || mappingNodeValueAtPath(root, "server.cache") != nil || mappingNodeValueAtPath(root, "server.notifications") != nil || mappingNodeValueAtPath(root, "server.scheduler") != nil {
		t.Fatalf("saved configuration retained nested legacy sections: %s", data)
	}
	if mappingNodeValueAtPath(root, "db.driver") == nil || mappingNodeValueAtPath(root, "cache.type") == nil || mappingNodeValueAtPath(root, "notify.email.smtp_tls") == nil || mappingNodeValueAtPath(root, "scheduler.token_cleanup.schedule").Value != "@every 20m" {
		t.Fatalf("saved configuration is missing canonical sections: %s", data)
	}
}

func TestLoadI18NConfigurationAndInvalidFallback(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "server.yml")
	contents := "server:\n  i18n:\n    default_language: de\n    available_languages: [en, es, fr, de, it, ar]\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	if cfg.Server.I18N.DefaultLanguage != "de" || strings.Join(cfg.Server.I18N.AvailableLanguages, ",") != "en,es,fr,de,it,ar" {
		t.Fatalf("server.i18n = %+v", cfg.Server.I18N)
	}

	contents = "server:\n  i18n:\n    default_language: xx\n    available_languages: [en, es, fr, de, it, xx]\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() with invalid i18n settings error = %v", err)
	}
	if cfg.Server.I18N.DefaultLanguage != "en" || strings.Join(cfg.Server.I18N.AvailableLanguages, ",") != strings.Join(i18n.Languages(), ",") {
		t.Fatalf("invalid server.i18n settings were not replaced by defaults: %+v", cfg.Server.I18N)
	}
}

func TestLoadClearSiteDataBooleanConfiguration(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "server.yml")
	contents := "web:\n  headers:\n    clear_site_data:\n      on_token_revocation: yes\n      on_consent_withdrawal: no\n      execution_contexts: enabled\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	got := cfg.Web.Headers.ClearSiteData
	if !got.OnTokenRevocation || got.OnConsentWithdrawal || !got.ExecutionContexts {
		t.Fatalf("Clear-Site-Data settings = %+v", got)
	}

	if err := os.WriteFile(path, []byte("web:\n  headers:\n    clear_site_data:\n      on_token_revocation: no\n      on_consent_withdrawal: sometimes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() with invalid Clear-Site-Data boolean error = %v, want last good config", err)
	}
	if !cfg.Web.Headers.ClearSiteData.OnConsentWithdrawal {
		t.Fatal("invalid boolean did not reset to its built-in default")
	}
	if cfg.Web.Headers.ClearSiteData.OnTokenRevocation {
		t.Fatal("valid sibling setting was discarded with invalid boolean")
	}
}

func TestLoadTokenConfigurationAndValidation(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "server.yml")
	contents := "server:\n  tokens:\n    max_linked: 7\n    cookie_max_age: 30d\n    idle_purge_days: 90\n  rate_limit:\n    strict:\n      requests: 12\n      window: 1200\n    auth_failures:\n      requests: 8\n      window: 600\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	if cfg.Server.Tokens.MaxLinked != 7 || cfg.Server.Tokens.CookieMaxAgeSeconds() != 30*24*60*60 || cfg.Server.Tokens.IdlePurgeDays != 90 {
		t.Errorf("token settings = %+v", cfg.Server.Tokens)
	}
	if cfg.Limit.Strict != (RateLimitRuleConfig{Requests: 12, Window: 1200}) || cfg.Limit.AuthFailures != (RateLimitRuleConfig{Requests: 8, Window: 600, PrefixRequests: 20, GlobalRequests: 1000}) {
		t.Errorf("strict/auth-failure settings = %+v", cfg.Limit)
	}

	if err := os.WriteFile(path, []byte("server:\n  tokens:\n    max_linked: 0\n    cookie_max_age: never\n    idle_purge_days: -1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() invalid settings error = %v", err)
	}
	defaults := DefaultConfig().Server.Tokens
	if cfg.Server.Tokens != defaults {
		t.Errorf("invalid token settings = %+v, want defaults %+v", cfg.Server.Tokens, defaults)
	}
}

func TestLoadCanonicalRootLimitConfiguration(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "server.yml")
	contents := "limit:\n  auth_failures:\n    requests: 12\n    window: 300\n    prefix_requests: 7\n    global_requests: 250\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	want := RateLimitRuleConfig{Requests: 12, Window: 300, PrefixRequests: 7, GlobalRequests: 250}
	if cfg.Limit.AuthFailures != want {
		t.Fatalf("limit.auth_failures = %+v, want %+v", cfg.Limit.AuthFailures, want)
	}
	node, err := configYAMLNode(cfg)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := yaml.Marshal(node)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), "limit:\n") || strings.Contains(string(encoded), "rate_limit:") {
		t.Fatalf("serialized config is not canonical: %s", encoded)
	}
}

func TestBackupDirectoryUsesCanonicalRootAndMigratesLegacyPath(t *testing.T) {
	for _, test := range []struct {
		name    string
		content string
	}{
		{name: "canonical", content: "backup:\n  dir: /configured/backups\n"},
		{name: "legacy", content: "server:\n  backup:\n    dir: /legacy/backups\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(testutil.TempDir(t), "server.yml")
			if err := os.WriteFile(path, []byte(test.content), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfigFromFile(path)
			if err != nil {
				t.Fatalf("LoadConfigFromFile() error = %v", err)
			}
			if cfg.Server.Backup.Dir == "" {
				t.Fatal("backup directory did not load")
			}
			if test.name == "canonical" && cfg.Server.Backup.Dir != "/configured/backups" {
				t.Errorf("backup.dir = %q, want /configured/backups", cfg.Server.Backup.Dir)
			}
			if test.name == "legacy" && cfg.Server.Backup.Dir != "/legacy/backups" {
				t.Errorf("legacy server.backup.dir = %q, want /legacy/backups", cfg.Server.Backup.Dir)
			}
			node, err := configYAMLNode(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if got := mappingNodeValueAtPath(node, "backup.dir"); got == nil || got.Value != cfg.Server.Backup.Dir {
				t.Fatalf("serialized backup.dir = %v, want %q", got, cfg.Server.Backup.Dir)
			}
			if got := mappingNodeValueAtPath(node, "server.backup"); got != nil {
				t.Fatalf("legacy server.backup was serialized: %+v", got)
			}
		})
	}
}

func TestLoadGeoIPConfigurationNormalizesCountryCodes(t *testing.T) {
	dir := testutil.TempDir(t)
	path := filepath.Join(dir, "server.yml")
	contents := "server:\n  geoip:\n    enabled: false\n    deny_countries: [ cn, RU, invalid ]\n    allow_countries: [us, CA]\n    presets:\n      europe: [de, fr]\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error: %v", err)
	}
	if !cfg.Server.GeoIP.Enabled {
		t.Error("GeoIP.Enabled = false, want true because GeoIP is always active")
	}
	if strings.Join(cfg.Server.GeoIP.DenyCountries, ",") != "CN,RU" {
		t.Errorf("DenyCountries = %v, want [CN RU]", cfg.Server.GeoIP.DenyCountries)
	}
	if strings.Join(cfg.Server.GeoIP.AllowCountries, ",") != "US,CA" {
		t.Errorf("AllowCountries = %v, want [US CA]", cfg.Server.GeoIP.AllowCountries)
	}
	if strings.Join(cfg.Server.GeoIP.Presets["europe"], ",") != "DE,FR" {
		t.Errorf("presets.europe = %v, want [DE FR]", cfg.Server.GeoIP.Presets["europe"])
	}
}

func TestLoadSecurityAllowlistNormalizesAddressesAndRejectsInvalidEntries(t *testing.T) {
	dir := testutil.TempDir(t)
	path := filepath.Join(dir, "server.yml")
	if err := os.WriteFile(path, []byte("server:\n  security:\n    allowlist:\n      - cidr: 192.0.2.10\n        description: monitoring\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error: %v", err)
	}
	if got := cfg.Server.Security.Allowlist[0].CIDR; got != "192.0.2.10/32" {
		t.Errorf("normalized CIDR = %q, want 192.0.2.10/32", got)
	}
	if err := os.WriteFile(path, []byte("server:\n  security:\n    allowlist:\n      - cidr: invalid\n        description: invalid entry\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() invalid allowlist error = %v, want safe defaults", err)
	}
	if len(cfg.Server.Security.Allowlist) != 1 || cfg.Server.Security.Allowlist[0].CIDR != "" {
		t.Fatalf("invalid allowlist = %+v, want invalid entry skipped", cfg.Server.Security.Allowlist)
	}
}

func TestValidateSecurityConfigNormalizesAndSkipsInvalidPermanentBlocks(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Server.Security.BlockedIPs = []AllowlistEntry{{CIDR: "192.0.2.4", Description: "single"}, {CIDR: "invalid", Description: "ignored"}}
	if err := validateSecurityConfig(cfg); err != nil {
		t.Fatalf("validateSecurityConfig() error = %v", err)
	}
	if got := cfg.Server.Security.BlockedIPs[0].CIDR; got != "192.0.2.4/32" {
		t.Errorf("normalized blocked IP = %q, want 192.0.2.4/32", got)
	}
	if cfg.Server.Security.BlockedIPs[1].CIDR != "" {
		t.Errorf("invalid blocked IP = %q, want skipped", cfg.Server.Security.BlockedIPs[1].CIDR)
	}
}

func TestSchedulerConfigValidatesSchedulesAndCriticalTaskSwitches(t *testing.T) {
	dir := testutil.TempDir(t)
	path := filepath.Join(dir, "server.yml")
	contents := "server:\n  scheduler:\n    timezone: America/New_York\n    catch_up_window: 30m\n    tasks:\n      geoip_update:\n        enabled: false\n        schedule: invalid\n        timeout: -1m\n      healthcheck_self:\n        enabled: false\n        timeout: 3m\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error: %v", err)
	}
	fields := strings.Fields(cfg.Server.Scheduler.Tasks["geoip_update"].Schedule)
	if cfg.Server.Scheduler.Tasks["geoip_update"].Enabled || len(fields) != 5 || fields[4] != "0" {
		t.Errorf("GeoIP scheduler task = %+v, want disabled with default valid schedule", cfg.Server.Scheduler.Tasks["geoip_update"])
	}
	if !cfg.Server.Scheduler.Tasks["healthcheck_self"].Enabled {
		t.Error("critical healthcheck_self task must stay enabled")
	}
	if cfg.Server.Scheduler.Tasks["geoip_update"].Timeout != time.Hour.String() || cfg.Server.Scheduler.Tasks["healthcheck_self"].Timeout != "3m" {
		t.Errorf("scheduler task timeouts = geoip %q, healthcheck %q; want 1h default and 3m configured", cfg.Server.Scheduler.Tasks["geoip_update"].Timeout, cfg.Server.Scheduler.Tasks["healthcheck_self"].Timeout)
	}
}

func TestRandomizedSchedulerSchedulesReplaceDefaultsAndPersist(t *testing.T) {
	dir := testutil.TempDir(t)
	path := filepath.Join(dir, "server.yml")
	original := []byte("server:\n  port: \"64503\"\nscheduler:\n  geoip_update:\n    schedule: \"0 3 * * 0\"\n  blocklist_update:\n    schedule: \"0 4 * * *\"\n  cve_update:\n    schedule: \"0 5 * * *\"\n  update_check:\n    schedule: \"0 6 * * *\"\n")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error: %v", err)
	}
	backup, err := os.ReadFile(path + ".bak")
	if err != nil || !bytes.Equal(backup, original) {
		t.Fatalf("scheduler migration backup does not preserve original: err=%v", err)
	}
	persisted, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() after persistence error: %v", err)
	}
	for _, task := range []struct {
		id, weekday, legacy string
	}{
		{"geoip_update", "0", "0 3 * * 0"},
		{"blocklist_update", "*", "0 4 * * *"},
		{"cve_update", "*", "0 5 * * *"},
		{"update_check", "*", "0 6 * * *"},
	} {
		got := cfg.Server.Scheduler.Tasks[task.id].Schedule
		fields := strings.Fields(got)
		if len(fields) != 5 || got == task.legacy {
			t.Errorf("%s schedule = %q, want randomized cron in the documented window", task.id, got)
			continue
		}
		minute, minuteErr := strconv.Atoi(fields[0])
		hour, hourErr := strconv.Atoi(fields[1])
		if fields[4] != task.weekday || minuteErr != nil || hourErr != nil || minute < 0 || minute > 59 || hour < 3 || hour > 5 {
			t.Errorf("%s schedule = %q, want randomized cron in the documented window", task.id, got)
			continue
		}
		if persisted.Server.Scheduler.Tasks[task.id].Schedule != got {
			source, _ := os.ReadFile(path)
			t.Errorf("%s persisted schedule = %q, runtime schedule = %q, source = %s", task.id, persisted.Server.Scheduler.Tasks[task.id].Schedule, got, source)
		}
	}
}

func TestSchedulerTaskDefaultTimeoutUsesHalfRunInterval(t *testing.T) {
	location := time.UTC
	for _, test := range []struct {
		schedule string
		want     string
	}{
		{"@every 10m", "5m0s"},
		{"@every 30s", "15s"},
		{"@every 5s", "10s"},
		{"0 3 * * *", "1h0m0s"},
	} {
		if got := schedulerTaskDefaultTimeout(test.schedule, location); got != test.want {
			t.Errorf("schedulerTaskDefaultTimeout(%q) = %q, want %q", test.schedule, got, test.want)
		}
	}
}

func TestLoadDecryptsEncryptedScheduledBackupPassword(t *testing.T) {
	dir := testutil.TempDir(t)
	configPath := filepath.Join(dir, "server.yml")
	key := bytes.Repeat([]byte{9}, 32)
	encodedKey := base64.StdEncoding.EncodeToString(key)
	stored, err := encryptDNSCredential(key, "future-backup-password")
	if err != nil {
		t.Fatalf("encrypt scheduled-backup password: %v", err)
	}
	secrets := "server:\n  token: adm_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n  security:\n    encryption_key: " + encodedKey + "\n  backup:\n    encryption_password: " + stored + "\n"
	if err := os.WriteFile(filepath.Join(dir, "secrets.yml"), []byte(secrets), 0o600); err != nil {
		t.Fatalf("write secrets file: %v", err)
	}
	cfg := DefaultConfig()
	if err := loadSecretSettings(configPath, cfg); err != nil {
		t.Fatalf("loadSecretSettings() error = %v", err)
	}
	if cfg.Server.Backup.Password != "future-backup-password" {
		t.Fatalf("runtime scheduled-backup password = %q, want decrypted value", cfg.Server.Backup.Password)
	}
	data, err := os.ReadFile(filepath.Join(dir, "secrets.yml"))
	if err != nil {
		t.Fatalf("read secrets file: %v", err)
	}
	if bytes.Contains(data, []byte("future-backup-password")) || !bytes.Contains(data, []byte(stored)) {
		t.Fatal("secrets file did not retain only the encrypted scheduled-backup password")
	}
}

func TestLoadMetricsConfigurationAndSecretTokens(t *testing.T) {
	dir := testutil.TempDir(t)
	path := filepath.Join(dir, "server.yml")
	contents := "server:\n  metrics:\n    enabled: true\n    root:\n      enabled: false\n    allow_unauthenticated: true\n    auth:\n      tokens:\n        prometheus: operator-prometheus-token\n    include_system: false\n    include_runtime: true\n    loki:\n      max_entries: 25\n      max_age: 30m\n    duration_buckets: [0.1, 1]\n    size_buckets: [512, 1024]\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error: %v", err)
	}
	if !cfg.Server.Metrics.Enabled || cfg.Server.Metrics.Root.Enabled || !cfg.Server.Metrics.Auth.AllowUnauthenticated {
		t.Fatalf("metrics switches = %+v, want root disabled and unauthenticated access enabled", cfg.Server.Metrics)
	}
	if cfg.Server.Metrics.IncludeSystem || !cfg.Server.Metrics.IncludeRuntime || cfg.Server.Metrics.Loki.MaxEntries != 25 || cfg.Server.Metrics.Loki.MaxAge != 30*time.Minute {
		t.Fatalf("metrics settings = %+v, want configured collectors and Loki limits", cfg.Server.Metrics)
	}
	if cfg.Server.Metrics.Auth.Tokens.Prometheus != "operator-prometheus-token" {
		t.Errorf("prometheus token = %q, want value migrated from server.yml", cfg.Server.Metrics.Auth.Tokens.Prometheus)
	}
	for name, value := range map[string]string{
		"prometheus": cfg.Server.Metrics.Auth.Tokens.Prometheus,
		"grafana":    cfg.Server.Metrics.Auth.Tokens.Grafana,
		"loki":       cfg.Server.Metrics.Auth.Tokens.Loki,
	} {
		if !strings.HasPrefix(value, "mtr_") && name != "prometheus" {
			t.Errorf("%s token = %q, want mtr_ prefix", name, value)
		}
		if name != "prometheus" && len(value) != 36 {
			t.Errorf("%s token length = %d, want 36", name, len(value))
		}
	}
	serverConfig, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(serverConfig), "operator-prometheus-token") || strings.Contains(string(serverConfig), "tokens:") {
		t.Fatalf("server.yml still contains metrics token configuration: %s", serverConfig)
	}
	secrets, err := os.ReadFile(filepath.Join(dir, "secrets.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(secrets), "operator-prometheus-token") || !strings.Contains(string(secrets), cfg.Server.Metrics.Auth.Tokens.Grafana) || !strings.Contains(string(secrets), cfg.Server.Metrics.Auth.Tokens.Loki) {
		t.Fatalf("secrets.yml does not contain the metrics service tokens")
	}
	secretInfo, err := os.Stat(filepath.Join(dir, "secrets.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if secretInfo.Mode().Perm() != 0o600 {
		t.Errorf("secrets.yml permissions = %04o, want 0600", secretInfo.Mode().Perm())
	}
}

func TestLoadMetricsSecretsWinAndAreNotRewrittenToServerYML(t *testing.T) {
	dir := testutil.TempDir(t)
	path := filepath.Join(dir, "server.yml")
	if err := os.WriteFile(path, []byte("server:\n  metrics:\n    auth:\n      tokens:\n        prometheus: stale-config-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	secrets := filepath.Join(dir, "secrets.yml")
	if err := os.WriteFile(secrets, []byte("security:\n  encryption_key: "+base64.StdEncoding.EncodeToString(make([]byte, 32))+"\nmetrics:\n  prometheus:\n    token: persisted-prometheus-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error: %v", err)
	}
	if cfg.Server.Metrics.Auth.Tokens.Prometheus != "persisted-prometheus-token" {
		t.Errorf("prometheus token = %q, want secret-file value", cfg.Server.Metrics.Auth.Tokens.Prometheus)
	}
	serverConfig, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(serverConfig), "stale-config-token") {
		t.Errorf("server.yml retained a metrics token: %s", serverConfig)
	}
}

func TestLoadReplacesInvalidRateLimitValues(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "server.yml")
	contents := "server:\n  rate_limit:\n    read:\n      requests: 0\n      window: -1\n    strict:\n      requests: 10\n      window: 86401\n    global_burst: 0\nlimit:\n  auth_failures:\n    prefix_requests: 0\n    global_requests: 1000001\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	defaults := DefaultConfig().Limit
	if cfg.Limit.Read != defaults.Read || cfg.Limit.Strict != defaults.Strict || cfg.Limit.GlobalBurst != defaults.GlobalBurst || cfg.Limit.AuthFailures.PrefixRequests != defaults.AuthFailures.PrefixRequests || cfg.Limit.AuthFailures.GlobalRequests != defaults.AuthFailures.GlobalRequests {
		t.Fatalf("invalid limits were not replaced by defaults: %+v", cfg.Limit)
	}
}

func TestLoadNormalizesUpdateChannelAndDeferral(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "server.yml")
	if err := os.WriteFile(path, []byte("server:\n  update:\n    branch: daily\n    defer_days: 400\n    cli_min_version: ' 1.2.3 '\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	if cfg.Server.Update.Branch != "devel" || cfg.Server.Update.DeferDays != 0 || cfg.Server.Update.CLIMinVersion != "1.2.3" {
		t.Fatalf("update config = %+v, want normalized channel, deferral, and minimum version", cfg.Server.Update)
	}
}

func TestParseBoolSupportsConfiguredTruthValues(t *testing.T) {
	if !IsTruthy(" YES ") || IsTruthy("no") {
		t.Fatal("IsTruthy returned unexpected values")
	}
	for _, test := range []struct {
		value string
		want  bool
	}{
		{value: " YES ", want: true},
		{value: "enable", want: true},
		{value: "oui", want: true},
		{value: "off", want: false},
		{value: "disabled", want: false},
		{value: "nein", want: false},
	} {
		got, err := ParseBool(test.value, !test.want)
		if err != nil || got != test.want {
			t.Errorf("ParseBool(%q) = (%v, %v), want (%v, nil)", test.value, got, err, test.want)
		}
	}
	if _, err := ParseBool("maybe", false); err == nil {
		t.Error("ParseBool accepted an invalid value")
	}
	if got, err := ParseBool("", true); err != nil || !got {
		t.Errorf("ParseBool(empty) = (%v, %v), want (true, nil)", got, err)
	}
}

func TestParseBoolOrDefaultUsesFallbackForInvalidConfiguration(t *testing.T) {
	if got := ParseBoolOrDefault("test.boolean.invalid", "maybe", true); !got {
		t.Fatal("ParseBoolOrDefault() did not use the configured default")
	}
	if got := ParseBoolOrDefault("test.boolean.valid", "off", true); got {
		t.Fatal("ParseBoolOrDefault() ignored a valid false value")
	}
}

func TestLoadParsesFlexibleBooleanValues(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "server.yml")
	contents := "server:\n  metrics:\n    enabled: enable\nweb-ui:\n  notifications:\n    enabled: off\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	if !cfg.Server.Metrics.Enabled || cfg.WebUI.Notifications.Enabled {
		t.Fatalf("flexible booleans were not parsed: metrics=%t notifications=%t", cfg.Server.Metrics.Enabled, cfg.WebUI.Notifications.Enabled)
	}
}

func TestRateLimitsCannotBeDisabledByConfiguration(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "server.yml")
	if err := os.WriteFile(path, []byte("server:\n  rate_limit:\n    enabled: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	if cfg.Limit.Read.Requests < 1 || cfg.Limit.Strict.Requests < 1 || cfg.Limit.GlobalBurst < 1 {
		t.Fatalf("obsolete enabled setting disabled mandatory request limits: %+v", cfg.Limit)
	}
}

// Load on a non-existent path must create the file with default contents
// and return that default config without error.
func TestLoad_CreatesDefaultWhenMissing(t *testing.T) {
	dir := testutil.TempDir(t)
	path := filepath.Join(dir, "config.yml")
	t.Setenv("PORT", "")

	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() unexpected error: %v", err)
	}
	if runningInContainer() {
		if cfg.Server.Port != "80" {
			t.Errorf("LoadConfigFromFile() returned Port = %q, want container default 80", cfg.Server.Port)
		}
	} else if port, parseErr := strconv.Atoi(cfg.Server.Port); parseErr != nil || port < 64000 || port > 64999 {
		t.Errorf("LoadConfigFromFile() returned Port = %q, want an available port from 64000-64999", cfg.Server.Port)
	}

	if _, err := os.Stat(path); err != nil {
		t.Errorf("expected LoadConfigFromFile() to create %q: %v", path, err)
	}
}

func TestLoad_FirstRunUsesPortEnvironment(t *testing.T) {
	t.Setenv("PORT", "64567")
	path := filepath.Join(testutil.TempDir(t), "server.yml")
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	if cfg.Server.Port != "64567" {
		t.Fatalf("LoadConfigFromFile() port = %q, want PORT value 64567", cfg.Server.Port)
	}
}

func TestLoad_ConfigWithoutPortSelectsAndPersistsDefault(t *testing.T) {
	t.Setenv("PORT", "")
	path := filepath.Join(testutil.TempDir(t), "server.yml")
	if err := os.WriteFile(path, []byte("server:\n  address: 127.0.0.1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	if runningInContainer() {
		if cfg.Server.Port != "80" {
			t.Fatalf("LoadConfigFromFile() port = %q, want container default 80", cfg.Server.Port)
		}
	} else if port, parseErr := strconv.Atoi(cfg.Server.Port); parseErr != nil || port < 64000 || port > 64999 {
		t.Fatalf("LoadConfigFromFile() port = %q, want an available port from 64000-64999", cfg.Server.Port)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "port:") {
		t.Fatalf("server.yml does not persist the selected port:\n%s", data)
	}
}

func TestSelectInitialServerPort(t *testing.T) {
	t.Run("environment wins", func(t *testing.T) {
		port, err := selectInitialServerPort("64567", true)
		if err != nil || port != "64567" {
			t.Fatalf("selectInitialServerPort() = (%q, %v), want 64567", port, err)
		}
	})
	t.Run("container default", func(t *testing.T) {
		port, err := selectInitialServerPort("", true)
		if err != nil || port != "80" {
			t.Fatalf("selectInitialServerPort() = (%q, %v), want 80", port, err)
		}
	})
	t.Run("native random port", func(t *testing.T) {
		port, err := selectInitialServerPort("", false)
		if err != nil {
			t.Fatal(err)
		}
		value, err := strconv.Atoi(port)
		if err != nil || value < 64000 || value > 64999 {
			t.Fatalf("selectInitialServerPort() = %q, want port from 64000-64999", port)
		}
		listener, err := net.Listen("tcp", net.JoinHostPort("", port))
		if err != nil {
			t.Fatalf("selected port %s is not available: %v", port, err)
		}
		_ = listener.Close()
	})
}

// Load must round-trip a previously saved config, overriding the defaults
// with whatever was persisted.
func TestLoad_RoundTrip(t *testing.T) {
	dir := testutil.TempDir(t)
	path := filepath.Join(dir, "config.yml")

	original := DefaultConfig()
	original.Server.Port = "9999"
	original.Server.FQDN = "example.test"
	original.Server.Contact.DPO = PublicContactConfig{Name: "Privacy Team", Email: "dpo@example.test"}
	original.Server.Contact.General.Email = "contact@example.test"
	original.Server.Contact.Abuse.Email = "abuse@example.test"
	original.Server.Pages.Contact.Enabled = false
	original.Server.Pages.Contact.Antispam.MinFillSeconds = 7
	original.Server.Notifications.Email.SMTP = SMTPConfig{Host: "mail.example.test", Port: 587, TLS: "starttls"}
	original.Server.Notifications.Email.From.Email = "reports@example.test"
	original.Server.Privacy.Data.Sold = true

	if err := Save(path, original); err != nil {
		t.Fatalf("Save() error: %v", err)
	}

	loaded, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error: %v", err)
	}
	if loaded.Server.Port != "9999" {
		t.Errorf("loaded Server.Port = %q, want 9999", loaded.Server.Port)
	}
	if loaded.Server.FQDN != "example.test" {
		t.Errorf("loaded Server.FQDN = %q, want example.test", loaded.Server.FQDN)
	}
	if loaded.Server.Contact.DPO.Name != original.Server.Contact.DPO.Name || loaded.Server.Contact.DPO.Email != original.Server.Contact.DPO.Email || loaded.Server.Contact.General.Email != original.Server.Contact.General.Email {
		t.Errorf("loaded contact config = %+v, want %+v", loaded.Server.Contact, original.Server.Contact)
	}
	if loaded.Server.Contact.Abuse.Name != original.Server.Contact.Abuse.Name || loaded.Server.Contact.Abuse.Email != original.Server.Contact.Abuse.Email || !reflect.DeepEqual(loaded.Server.Contact.Abuse.Webhooks, original.Server.Contact.Abuse.Webhooks) || loaded.Server.Pages.Contact.Enabled || loaded.Server.Pages.Contact.Antispam.MinFillSeconds != 7 || loaded.Server.Notifications.Email.SMTP != original.Server.Notifications.Email.SMTP || loaded.Server.Notifications.Email.From != original.Server.Notifications.Email.From {
		t.Errorf("contact settings did not round-trip: pages=%+v smtp=%+v want=%+v from=%+v want=%+v abuse=%+v", loaded.Server.Pages.Contact, loaded.Server.Notifications.Email.SMTP, original.Server.Notifications.Email.SMTP, loaded.Server.Notifications.Email.From, original.Server.Notifications.Email.From, loaded.Server.Contact.Abuse)
	}
	if !loaded.Server.Privacy.Data.Sold {
		t.Error("loaded Privacy.Data.Sold = false, want true")
	}
}

func TestPrivacyConfigDefaultsAndDynamicContent(t *testing.T) {
	privacy := DefaultConfig().Server.Privacy
	if !privacy.Data.StoredOnServer || privacy.Data.Sold {
		t.Fatalf("privacy data defaults = %+v", privacy.Data)
	}
	if !privacy.Consent.ShowUntilAcknowledged || privacy.Consent.Policy.URL != "/server/privacy" || !privacy.Consent.ShowPreferences {
		t.Fatalf("privacy consent defaults = %+v", privacy.Consent)
	}
	if !privacy.Cookies.Essential.Enabled || !privacy.Cookies.Preferences.Enabled || !privacy.Cookies.Analytics.Enabled {
		t.Fatalf("privacy cookie defaults = %+v", privacy.Cookies)
	}
	if privacy.GetConsentMessage() != privacy.Consent.Message || !strings.Contains(privacy.GetAnalyticsDescription(), privacy.Cookies.Analytics.DescriptionSuffixNotSold) {
		t.Fatal("not-sold privacy messages do not use configured defaults")
	}
	if privacy.IsCCPAApplicable() || !strings.Contains(privacy.GetDataUsageContent(), "Sold to third parties") {
		t.Fatal("not-sold privacy policy incorrectly advertises CCPA opt-out")
	}

	privacy.Data.Sold = true
	if !privacy.IsCCPAApplicable() || privacy.GetConsentMessage() != privacy.Consent.MessageIfSold {
		t.Fatal("sold privacy configuration did not select sold consent")
	}
	if !strings.Contains(privacy.GetAnalyticsDescription(), privacy.Cookies.Analytics.DescriptionSuffixSold) || !strings.Contains(privacy.GetDataUsageContent(), "opt out") {
		t.Fatal("sold privacy configuration did not select sold analytics and data usage text")
	}
}

func TestLoadPrivacyConfiguration(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "server.yml")
	contents := `server:
  privacy:
    data:
      sold: true
      sharing:
        - condition: analytics
          when: visitor consents
          data: anonymous page views
    retention:
      period: 30 days
      export_available: true
    third_party:
      services:
        - name: Example
          purpose: Analytics
          data_sent: Country only
          policy_url: https://example.test/privacy
    consent:
      message: Custom consent text
    cookies:
      analytics:
        description: Custom analytics description
`
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	privacy := cfg.Server.Privacy
	if !privacy.Data.Sold || !privacy.Data.StoredOnServer || len(privacy.Data.Sharing) != 1 {
		t.Fatalf("privacy data did not load over defaults: %+v", privacy.Data)
	}
	if privacy.GetConsentMessage() != privacy.Consent.MessageIfSold || !strings.Contains(privacy.GetAnalyticsDescription(), privacy.Cookies.Analytics.DescriptionSuffixSold) {
		t.Fatalf("privacy dynamic values did not combine configured values and defaults: %+v", privacy)
	}
	notSold := privacy
	notSold.Data.Sold = false
	if notSold.GetConsentMessage() != "Custom consent text" {
		t.Fatalf("privacy consent message did not use the configured not-sold value: %q", notSold.GetConsentMessage())
	}
	if privacy.Retention.Period != "30 days" || !privacy.Retention.ExportAvailable || !privacy.Retention.DeletionAvailable {
		t.Fatalf("privacy retention did not load over defaults: %+v", privacy.Retention)
	}
	if len(privacy.ThirdParty.Services) != 1 || privacy.ThirdParty.Services[0].Name != "Example" {
		t.Fatalf("privacy third-party services = %+v", privacy.ThirdParty.Services)
	}
}

func TestLoadBrandingDropIn(t *testing.T) {
	directory := testutil.TempDir(t)
	dropIn := filepath.Join(directory, "server.d")
	if err := os.Mkdir(dropIn, 0o755); err != nil {
		t.Fatal(err)
	}
	brandingPath := filepath.Join(dropIn, "branding.yml")
	contents := `server:
  branding:
    title: Countries Service
    content:
      about:
        format: md
        body:
          default: About the service
          fr: À propos du service
      terms:
        format: txt
        body: Terms text
      invalid:
        format: unknown
        body: ignored
  seo:
    author: Countries maintainers
web:
  ui:
    theme: light
    accent: '#336699'
`
	if err := os.WriteFile(brandingPath, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(filepath.Join(directory, "server.yml"))
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	if cfg.Server.Branding.Title != "Countries Service" || cfg.Server.Branding.Content["about"].Format != "md" {
		t.Fatalf("branding config = %+v", cfg.Server.Branding)
	}
	localizedBody, ok := cfg.Server.Branding.Content["about"].Body.(map[string]any)
	if !ok || localizedBody["fr"] != "À propos du service" {
		t.Fatalf("localized branding body = %#v", cfg.Server.Branding.Content["about"].Body)
	}
	if cfg.Server.SEO.Author != "Countries maintainers" || cfg.WebUI.Theme != "light" || cfg.WebUI.Accent != "#336699" {
		t.Fatalf("branding SEO/theme config = %+v, %+v", cfg.Server.SEO, cfg.WebUI)
	}
	if _, exists := cfg.Server.Branding.Content["invalid"]; exists {
		t.Fatal("invalid branding content was not ignored")
	}
	fileInfo, err := os.Stat(brandingPath)
	if err != nil {
		t.Fatal(err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Errorf("branding file mode = %04o, want 0600", fileInfo.Mode().Perm())
	}
	directoryInfo, err := os.Stat(dropIn)
	if err != nil {
		t.Fatal(err)
	}
	if directoryInfo.Mode().Perm() != 0o700 {
		t.Errorf("server.d mode = %04o, want 0700", directoryInfo.Mode().Perm())
	}
	serverYML, err := os.ReadFile(filepath.Join(directory, "server.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(serverYML), "branding:") || strings.Contains(string(serverYML), "Countries Service") {
		t.Errorf("server.yml does not retain its default branding alongside the drop-in override: %s", serverYML)
	}
}

// Malformed YAML is ignored with a warning so configuration errors do not
// prevent the server from starting with built-in defaults.
func TestLoad_MalformedYAMLUsesDefaults(t *testing.T) {
	dir := testutil.TempDir(t)
	path := filepath.Join(dir, "config.yml")

	if err := os.WriteFile(path, []byte("server: [this is not: valid: yaml"), 0o644); err != nil {
		t.Fatalf("failed to write fixture: %v", err)
	}

	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() with malformed YAML error = %v, want safe defaults", err)
	}
	if cfg.Server.Mode != "production" || cfg.Server.Port == "" {
		t.Errorf("LoadConfigFromFile() malformed YAML config = %+v, want usable defaults", cfg.Server)
	}
}

func TestLoadSecretsKeepsCredentialsOutOfServerConfig(t *testing.T) {
	dir := testutil.TempDir(t)
	configPath := filepath.Join(dir, "server.yml")
	if err := os.WriteFile(filepath.Join(dir, "secrets.yml"), []byte("notify:\n  email:\n    smtp_password: private-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	previousOutput := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousOutput) })
	cfg, err := LoadConfigFromFile(configPath)
	if err != nil {
		t.Fatalf("LoadConfigFromFile(): %v", err)
	}
	if cfg.Server.Notifications.Email.SMTP.Password != "private-value" {
		t.Fatalf("SMTP password was not loaded from secrets.yml")
	}
	if len(cfg.Server.Security.EncryptionKey) == 0 {
		t.Fatal("generated encryption key is empty")
	}
	if !validBearerToken(cfg.Server.Token, "adm_") {
		t.Fatalf("generated operator token has invalid format")
	}
	mainConfig, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(mainConfig), "encryption_key") || strings.Contains(string(mainConfig), "private-value") {
		t.Fatal("secret value appeared in server.yml")
	}
	secretInfo, err := os.Stat(filepath.Join(dir, "secrets.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if secretInfo.Mode().Perm() != 0o600 {
		t.Fatalf("secrets.yml mode=%04o, want 0600", secretInfo.Mode().Perm())
	}
	secretContents, err := os.ReadFile(filepath.Join(dir, "secrets.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(secretContents), cfg.Server.Token) {
		t.Fatal("generated operator token was not persisted in secrets.yml")
	}
	if strings.Contains(logs.String(), cfg.Server.Token) || !strings.Contains(logs.String(), "operator token generated and stored") {
		t.Fatal("operator token generation log omitted its status or exposed the token")
	}
}

func TestLoadMovesOperatorTokenFromServerConfigToSecrets(t *testing.T) {
	directory := testutil.TempDir(t)
	configPath := filepath.Join(directory, "server.yml")
	operatorToken := "adm_" + strings.Repeat("A", 32)
	if err := os.WriteFile(configPath, []byte("server:\n  token: "+operatorToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(configPath)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	if cfg.Server.Token != operatorToken {
		t.Fatal("operator token was not retained from server.yml")
	}
	mainConfig, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(mainConfig), operatorToken) {
		t.Fatal("operator token remained in server.yml")
	}
	secretConfig, err := os.ReadFile(filepath.Join(directory, "secrets.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(secretConfig), operatorToken) {
		t.Fatal("operator token was not moved into secrets.yml")
	}
}

func TestLoadUsesSecretsFromReadOnlySymlinkedDropInWithoutMovingThem(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "server.yml")
	if err := os.WriteFile(configPath, []byte("server: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dropInDir := filepath.Join(configDir, "server.d")
	if err := os.Mkdir(dropInDir, 0o700); err != nil {
		t.Fatal(err)
	}
	token, err := generateBearerToken("adm_")
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "readonly.yml")
	contents := "server:\n  token: " + token + "\n  database:\n    token: readonly-db-token\n  contact:\n    admin:\n      webhooks:\n        generic: https://example.test/hook\n        generic_secret: readonly-webhook-secret-with-enough-entropy-1234567890\n  ssl:\n    letsencrypt:\n      dns_credentials:\n        CF_DNS_API_TOKEN: readonly-dns-token\n"
	if err := os.WriteFile(target, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dropInDir, "10-secrets.yml")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfigFromFile(configPath)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() error = %v", err)
	}
	if cfg.Server.Token != token {
		t.Error("operator token from read-only source was not preserved")
	}
	if cfg.Server.Database.Token != "readonly-db-token" {
		t.Error("database token from read-only source was not preserved")
	}
	if got := cfg.Server.SSL.LetsEncrypt.DNSCredentials["CF_DNS_API_TOKEN"]; got != "readonly-dns-token" {
		t.Error("DNS credential from read-only source was not preserved")
	}
	if got := cfg.Server.Contact.Admin.WebhookSecrets["generic"]; got != "readonly-webhook-secret-with-enough-entropy-1234567890" {
		t.Error("webhook secret from read-only source was not preserved")
	}
	if cfg.Server.Contact.Admin.Webhooks["generic"] != "https://example.test/hook" {
		t.Error("non-secret webhook URL from read-only drop-in was not loaded")
	}
	sanitized, err := yaml.Marshal(cfg.Sanitized())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sanitized), "readonly-webhook-secret") {
		t.Fatal("sanitized configuration exposed the read-only webhook secret")
	}
	secretFile, err := os.ReadFile(filepath.Join(configDir, "secrets.yml"))
	if err != nil {
		t.Fatalf("read generated secrets file: %v", err)
	}
	for _, secret := range []struct{ name, value string }{
		{name: "operator token", value: token},
		{name: "database token", value: "readonly-db-token"},
		{name: "webhook secret", value: "readonly-webhook-secret-with-enough-entropy-1234567890"},
		{name: "DNS token", value: "readonly-dns-token"},
	} {
		if strings.Contains(string(secretFile), secret.value) {
			t.Errorf("read-only source %s was copied to secrets.yml", secret.name)
		}
	}
	if _, err := os.Stat(link); err != nil {
		t.Errorf("read-only source symlink was replaced or removed: %v", err)
	}
}

func TestUnpersistedSecretFallbackCoversRegularSourcesAfterMigrationFailure(t *testing.T) {
	var document yaml.Node
	if err := yaml.Unmarshal([]byte("server:\n  token: adm_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n  database:\n    token: db-token\n"), &document); err != nil {
		t.Fatal(err)
	}
	sources := []yamlConfigSource{{Path: "/config/server.yml", Node: document.Content[0]}}
	roots, _ := normalizeLegacyConfigSources(sources)
	withoutFailure := collectUnpersistedSecretFallback(sources, roots, false)
	if len(withoutFailure) != 0 {
		t.Fatalf("fallback without migration failure = %#v, want empty", withoutFailure)
	}
	fallback := collectUnpersistedSecretFallback(sources, roots, true)
	if fallback["token"] != "adm_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || fallback["db.token"] != "db-token" {
		t.Fatalf("fallback after migration failure = %#v, want operator secrets preserved for this run", fallback)
	}
}

// Save must write a file that Load can read back byte-for-byte-equivalent
// in the fields that matter.
func TestSave(t *testing.T) {
	dir := testutil.TempDir(t)
	path := filepath.Join(dir, "sub", "config.yml")

	// Save into a directory that does not exist yet must fail cleanly
	// (Save does not create parent directories).
	if err := Save(path, DefaultConfig()); err == nil {
		t.Error("Save() into missing directory expected error, got nil")
	}
}

func TestSaveNodeConfigurationUpdatesOnlyPortInItsSupplyingSource(t *testing.T) {
	dir := testutil.TempDir(t)
	path := filepath.Join(dir, "server.yml")
	original := []byte("# operator base\nserver:\n  port: 64502\n  database:\n    driver: sqlite\n")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	dropInPath := filepath.Join(dir, "server.d", "20-branding.yml")
	if err := os.MkdirAll(filepath.Dir(dropInPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dropInPath, []byte("branding:\n  title: Operator title\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Server.Port = "64501"
	if err := SaveNodeConfiguration(path, cfg); err != nil {
		t.Fatalf("SaveNodeConfiguration() error = %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read server.yml: %v", err)
	}
	if !bytes.HasPrefix(data, []byte("# operator base\n")) {
		t.Fatalf("server.yml comment was not preserved: %q", data[:min(len(data), 160)])
	}
	var document map[string]any
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatalf("parse server.yml: %v", err)
	}
	server, ok := document["server"].(map[string]any)
	if !ok || server["port"] != "64501" || server["database"].(map[string]any)["driver"] != "sqlite" {
		t.Fatalf("server.yml updated settings = %#v", document["server"])
	}
	if _, exists := document["branding"]; exists {
		t.Fatal("SaveNodeConfiguration() moved drop-in settings into server.yml")
	}
	dropIn, err := os.ReadFile(dropInPath)
	if err != nil || string(dropIn) != "branding:\n  title: Operator title\n" {
		t.Fatalf("operator drop-in changed: %s (%v)", dropIn, err)
	}
}

func TestMigrateConfigLayoutKeepsSettingsInPlaceAndSeparatesSecrets(t *testing.T) {
	_ = ConsumeLegacyApplicationSecrets()
	dir := testutil.TempDir(t)
	path := filepath.Join(dir, "server.yml")
	dropInDir := filepath.Join(dir, "server.d")
	if err := os.Mkdir(dropInDir, 0o700); err != nil {
		t.Fatalf("create server.d: %v", err)
	}
	if err := os.WriteFile(path, []byte("server:\n  port: \"64502\"\n  database:\n    driver: sqlite\n  token: from-server\n  security:\n    encryption_key: from-server-key\n    installation_secret: legacy-app-secret\n  branding:\n    title: Migrated title\n    description: Migrated description\n  notifications:\n    email:\n      smtp:\n        password: smtp-secret\n  pages:\n    help:\n      enabled: true\ncli:\n  binary_download:\n    dir: \"{data_dir}/release-cli\"\n    require_auth: true\nweb-ui:\n  theme: light\nweb:\n  api_contact: api@example.test\ndata:\n  cve:\n    api_key: cve-secret\ncustom:\n  enabled: true\n"), 0o600); err != nil {
		t.Fatalf("write server.yml: %v", err)
	}
	brandingPath := filepath.Join(dropInDir, "branding.yml")
	if err := os.WriteFile(brandingPath, []byte("server:\n  branding:\n    title: Existing title\n"), 0o600); err != nil {
		t.Fatalf("write existing branding drop-in: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "secrets.yml"), []byte("server:\n  token: existing-token\n"), 0o600); err != nil {
		t.Fatalf("write existing secrets: %v", err)
	}
	if err := migrateConfigLayout(path); err != nil {
		t.Fatalf("migrateConfigLayout() error = %v", err)
	}
	read := func(name string) map[string]any {
		t.Helper()
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		var document map[string]any
		if err := yaml.Unmarshal(data, &document); err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		return document
	}
	serverDocument := read(path)
	if data, ok := serverDocument["data"].(map[string]any); ok {
		if cve, ok := data["cve"].(map[string]any); ok {
			if cve["api_key"] != "cve-secret" {
				t.Errorf("unlisted NVD API key was not preserved: %#v", cve)
			}
		}
	}
	server := serverDocument["server"].(map[string]any)
	if server["port"] != "64502" || serverDocument["db"] == nil || serverDocument["branding"].(map[string]any)["title"] != "Migrated title" || serverDocument["page"] == nil {
		t.Errorf("server.yml settings were moved or lost: %#v", serverDocument)
	}
	if serverDocument["cli"] == nil || serverDocument["web-ui"] == nil || serverDocument["web"] == nil || serverDocument["custom"] == nil {
		t.Errorf("top-level settings were moved or lost: %#v", serverDocument)
	}
	branding := read(brandingPath)["branding"].(map[string]any)
	if len(branding) != 1 || branding["title"] != "Existing title" {
		t.Errorf("existing drop-in was changed: %#v", branding)
	}
	if _, err := os.Stat(filepath.Join(dropInDir, "maintenance.yml")); !os.IsNotExist(err) {
		t.Errorf("migration created maintenance.yml: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dropInDir, "app.yml")); !os.IsNotExist(err) {
		t.Errorf("migration created app.yml: %v", err)
	}
	secretDocument := read(filepath.Join(dir, "secrets.yml"))
	secrets := secretDocument["server"].(map[string]any)
	if secrets["token"] != "existing-token" || secretDocument["security"].(map[string]any)["encryption_key"] != "from-server-key" || secretDocument["notify"].(map[string]any)["email"].(map[string]any)["smtp_password"] != "smtp-secret" {
		t.Errorf("migrated secrets = %#v", secrets)
	}
	if got := ConsumeLegacyApplicationSecrets()["installation_secret"]; got != "legacy-app-secret" {
		t.Errorf("legacy app secret handoff = %q, want source value", got)
	}
	if _, err := os.Stat(path + ".bak"); err != nil {
		t.Errorf("server.yml.bak missing: %v", err)
	}
}

func TestMigrateConfigLayoutPersistsSecretsBeforeRemovingDropInValues(t *testing.T) {
	dir := testutil.TempDir(t)
	configPath := filepath.Join(dir, "server.yml")
	dropInDir := filepath.Join(dir, "server.d")
	if err := os.Mkdir(dropInDir, 0o700); err != nil {
		t.Fatalf("create server.d: %v", err)
	}
	if err := os.WriteFile(configPath, []byte("server:\n  port: \"64502\"\n"), 0o600); err != nil {
		t.Fatalf("write server.yml: %v", err)
	}
	dropInPath := filepath.Join(dropInDir, "database.yml")
	dropInContents := []byte("db:\n  password: migration-test-secret\n")
	if err := os.WriteFile(dropInPath, dropInContents, 0o600); err != nil {
		t.Fatalf("write database drop-in: %v", err)
	}
	writePrivate := func(path string, data []byte) error {
		if filepath.Base(path) == "secrets.yml" {
			return errors.New("injected secrets write failure")
		}
		return writeAtomicPrivateFile(path, data)
	}
	if err := migrateConfigLayoutWithWriter(configPath, writePrivate); err == nil {
		t.Fatal("migrateConfigLayoutWithWriter() succeeded after the secrets write failed")
	}
	got, err := os.ReadFile(dropInPath)
	if err != nil {
		t.Fatalf("read database drop-in: %v", err)
	}
	if !bytes.Equal(got, dropInContents) {
		t.Fatalf("drop-in changed before secret persistence succeeded")
	}
	if _, err := os.Stat(filepath.Join(dir, "secrets.yml")); !os.IsNotExist(err) {
		t.Fatalf("secrets.yml exists after injected failure: %v", err)
	}
}

func TestLegacyConfigMigrationCoversCanonicalDestinations(t *testing.T) {
	var document yaml.Node
	contents := []byte("metrics:\n  prometheus:\n    token: canonical-prometheus\n  auth:\n    tokens:\n      prometheus: legacy-prometheus\n      loki: legacy-pull\n  loki:\n    token:\n      pull: canonical-pull\nscheduler:\n  log_rotation:\n    compress: true\nlog:\n  audit:\n    compress: false\nweb:\n  headers:\n    nel_enabled: false\nfooter:\n    custom_html: legacy-footer\nbranding:\n  content:\n    footer:\n      format: html\n      body: canonical-footer\n    about:\n      format: md\n      body: canonical-about\nserver:\n  pages:\n    about:\n      content: legacy-about\n  rate_limit:\n    auth:\n      attempts: 7\n  database:\n    sqlite:\n      path: old.db\n  geoip:\n    enabled: false\n  logging:\n    custom:\n      filename: custom.log\n      format: json\n  security:\n    nel:\n      enabled: true\n      max_age: 3600\n  ssl:\n    letsencrypt:\n      domain: example.test\n      validated_at: yesterday\n")
	if err := yaml.Unmarshal(contents, &document); err != nil {
		t.Fatalf("parse migration fixture: %v", err)
	}
	applyLegacyConfigMigrations(document.Content[0])
	root := document.Content[0]
	for path, want := range map[string]string{
		"metrics.prometheus.token":     "canonical-prometheus",
		"metrics.loki.token.pull":      "canonical-pull",
		"branding.content.footer.body": "canonical-footer",
		"branding.content.about.body":  "canonical-about",
		"log.audit.compress":           "false",
		"log.custom.file":              "custom.log",
		"log.custom.type":              "json",
		"web.headers.nel_enabled":      "false",
		"web.headers.nel_max_age":      "3600",
		"ssl.letsencrypt.domain":       "example.test",
		"ssl.letsencrypt.validated_at": "yesterday",
	} {
		got := mappingNodeValueAtPath(root, path)
		if got == nil || got.Value != want {
			t.Errorf("migrated %s = %#v, want %q", path, got, want)
		}
	}
	for _, path := range []string{
		"scheduler.log_rotation.compress", "web.footer.custom_html",
		"server.pages.about.content", "limit.auth", "db.sqlite", "geoip.enabled",
	} {
		if got := mappingNodeValueAtPath(root, path); got != nil {
			t.Errorf("legacy key %s remains after migration: %#v", path, got)
		}
	}
	if got := mappingNodeValueAtPath(root, "metrics.loki.token"); got != nil && got.Kind == yaml.ScalarNode {
		t.Errorf("legacy metrics.loki.token scalar remains after migration")
	}
}

func TestLegacyCookieConsentPolicyURLMigrationUsesCanonicalPath(t *testing.T) {
	var document yaml.Node
	if err := yaml.Unmarshal([]byte("server:\n  web:\n    cookie_consent:\n      policy_url: /legacy-privacy\n"), &document); err != nil {
		t.Fatalf("parse migration fixture: %v", err)
	}
	root := document.Content[0]
	applyLegacyConfigMigrations(root)
	if got := mappingNodeValueAtPath(root, "privacy.consent.policy_url"); got == nil || got.Value != "/legacy-privacy" {
		t.Fatalf("canonical consent policy URL = %#v, want /legacy-privacy", got)
	}
	if got := mappingNodeValueAtPath(root, "privacy.consent.policy.url"); got != nil {
		t.Fatalf("legacy consent policy URL path remains: %#v", got)
	}
}

func TestLegacyBrandingAndDNSFlatCredentialMigration(t *testing.T) {
	var document yaml.Node
	input := "server:\n  branding:\n    primary_color: '#123456'\nssl:\n  letsencrypt:\n    dns_credentials_TOKEN: migrated\n    dns_credentials_EXISTING: ignored\n    dns_credentials:\n      EXISTING: canonical\n"
	if err := yaml.Unmarshal([]byte(input), &document); err != nil {
		t.Fatal(err)
	}
	root := document.Content[0]
	applyLegacyConfigMigrations(root)
	for path, want := range map[string]string{
		"web.ui.accent":                            "#123456",
		"ssl.letsencrypt.dns_credentials.TOKEN":    "migrated",
		"ssl.letsencrypt.dns_credentials.EXISTING": "canonical",
	} {
		if got := mappingNodeValueAtPath(root, path); got == nil || got.Value != want {
			t.Errorf("migrated %s = %#v, want %q", path, got, want)
		}
	}
	if got := mappingNodeValueAtPath(root, "ssl.letsencrypt.dns_credentials_EXISTING"); got != nil {
		t.Errorf("canonical DNS credential conflict left flat key: %#v", got)
	}
}

func TestSchedulerLegacyCompressionMovesToGlobalLogSetting(t *testing.T) {
	var document yaml.Node
	if err := yaml.Unmarshal([]byte("scheduler:\n  log_rotation:\n    compress: true\n"), &document); err != nil {
		t.Fatalf("parse migration fixture: %v", err)
	}
	applyLegacyConfigMigrations(document.Content[0])
	if got := mappingNodeValueAtPath(document.Content[0], "log.compress"); got == nil || got.Value != "true" {
		t.Errorf("log.compress = %#v, want true", got)
	}
}

func TestLegacySchedulerMigrationPreservesUnknownAndInvalidValuesInBackup(t *testing.T) {
	dir := testutil.TempDir(t)
	path := filepath.Join(dir, "server.yml")
	original := []byte("server:\n  schedule:\n    database_check: \"@every 2m\"\n    geoip_update: invalid-schedule\n    unknown_task: \"@every 1m\"\n")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatalf("write legacy scheduler config: %v", err)
	}
	if err := migrateConfigLayout(path); err != nil {
		t.Fatalf("migrate legacy scheduler config: %v", err)
	}
	backup, err := os.ReadFile(path + ".bak")
	if err != nil {
		t.Fatalf("read legacy scheduler backup: %v", err)
	}
	if !bytes.Equal(backup, original) {
		t.Fatalf("migration backup = %q, want original %q", backup, original)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read migrated scheduler config: %v", err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatalf("parse migrated scheduler config: %v", err)
	}
	root := document.Content[0]
	if got := mappingNodeValueAtPath(root, "scheduler.database_check.schedule"); got == nil || got.Value != "@every 2m" {
		t.Errorf("valid legacy schedule = %#v, want @every 2m", got)
	}
	for _, path := range []string{"scheduler.geoip_update", "scheduler.unknown_task"} {
		if got := mappingNodeValueAtPath(root, path); got != nil {
			t.Errorf("unmigrated legacy schedule %s remains in active config: %#v", path, got)
		}
	}
}

func TestConfigMigrationWritesThroughAppSymlinkAndPreservesLink(t *testing.T) {
	dir := testutil.TempDir(t)
	configPath := filepath.Join(dir, "server.yml")
	targetPath := filepath.Join(dir, "external", "config.yml")
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
		t.Fatal(err)
	}
	original := []byte("server:\n  logging:\n    level: debug\n")
	if err := os.WriteFile(targetPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetPath, configPath); err != nil {
		t.Skipf("create app config symlink: %v", err)
	}
	if err := migrateConfigLayout(configPath); err != nil {
		t.Fatalf("migrateConfigLayout() through symlink: %v", err)
	}
	info, err := os.Lstat(configPath)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("server.yml link was replaced: info=%v err=%v", info, err)
	}
	migrated, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(migrated, &document); err != nil {
		t.Fatal(err)
	}
	if got := mappingNodeValueAtPath(document.Content[0], "log.level"); got == nil || got.Value != "debug" {
		t.Fatalf("migrated target log.level = %#v, want debug", got)
	}
	backup, err := os.ReadFile(configPath + ".bak")
	if err != nil || !bytes.Equal(backup, original) {
		t.Fatalf("migration backup = %q (%v), want original %q", backup, err, original)
	}
}

func TestSaveWritesThroughAppConfigSymlink(t *testing.T) {
	dir := testutil.TempDir(t)
	configPath := filepath.Join(dir, "server.yml")
	targetPath := filepath.Join(dir, "external", "config.yml")
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetPath, []byte("server:\n  port: \"8080\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetPath, configPath); err != nil {
		t.Skipf("create app config symlink: %v", err)
	}
	cfg := DefaultConfig()
	cfg.Server.Port = "8125"
	if err := Save(configPath, cfg); err != nil {
		t.Fatalf("Save() through app config symlink: %v", err)
	}
	info, err := os.Lstat(configPath)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("Save() replaced app config symlink: info=%v err=%v", info, err)
	}
	data, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	if got := mappingNodeValueAtPath(document.Content[0], "server.port"); got == nil || got.Value != "8125" {
		t.Fatalf("saved target server.port = %#v, want 8125", got)
	}
}

func TestConfigMigrationLeavesNestedSymlinkDropInReadOnly(t *testing.T) {
	dir := testutil.TempDir(t)
	configPath := filepath.Join(dir, "server.yml")
	if err := os.WriteFile(configPath, []byte("server:\n  port: 8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	targetPath := filepath.Join(dir, "external", "legacy.yml")
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
		t.Fatal(err)
	}
	original := []byte("server:\n  logging:\n    level: debug\n")
	if err := os.WriteFile(targetPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, "server.d", "20-legacy.yml")
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetPath, linkPath); err != nil {
		t.Skipf("create nested drop-in symlink: %v", err)
	}
	if err := migrateConfigLayout(configPath); err != nil {
		t.Fatalf("migrateConfigLayout() with read-only drop-in link: %v", err)
	}
	linkInfo, err := os.Lstat(linkPath)
	if err != nil || linkInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("drop-in link was replaced: info=%v err=%v", linkInfo, err)
	}
	data, err := os.ReadFile(targetPath)
	if err != nil || !bytes.Equal(data, original) {
		t.Fatalf("read-only drop-in target changed: %q (%v)", data, err)
	}
	if _, err := os.Stat(linkPath + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("migration created backup beside read-only drop-in link: %v", err)
	}
}

func TestRandomizedLegacyScheduleUpdatesOnlySupplyingSource(t *testing.T) {
	dir := testutil.TempDir(t)
	configPath := filepath.Join(dir, "server.yml")
	if err := os.WriteFile(configPath, []byte("server:\n  scheduler:\n    tasks:\n      geoip_update:\n        schedule: '0 3 * * 0'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dropInPath := filepath.Join(dir, "server.d", "20-scheduler.yml")
	if err := os.MkdirAll(filepath.Dir(dropInPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dropInPath, []byte("# Empty schedule does not override the base.\nscheduler:\n  geoip_update:\n    schedule: ''\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	task := cfg.Server.Scheduler.Tasks["geoip_update"]
	task.Schedule = "0 3 * * 0"
	cfg.Server.Scheduler.Tasks["geoip_update"] = task
	if err := persistRandomizedSchedulerSchedules(configPath, cfg); err != nil {
		t.Fatalf("persistRandomizedSchedulerSchedules() error: %v", err)
	}
	base, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var baseDocument yaml.Node
	if err := yaml.Unmarshal(base, &baseDocument); err != nil || len(baseDocument.Content) != 1 {
		t.Fatalf("parse updated server.yml: %v", err)
	}
	if schedule := mappingNodeValueAtPath(baseDocument.Content[0], "server.scheduler.tasks.geoip_update.schedule"); schedule == nil || schedule.Value == "0 3 * * 0" {
		t.Fatalf("legacy schedule was not replaced in supplying server.yml: %s", base)
	}
	dropIn, err := os.ReadFile(dropInPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(dropIn, []byte("# Empty schedule does not override the base.")) || !bytes.Contains(dropIn, []byte("schedule: ''")) {
		t.Fatalf("empty higher-layer schedule was rewritten: %s", dropIn)
	}
}

func TestRandomizedSchedulerDefaultsPersistOnFirstRun(t *testing.T) {
	configPath := filepath.Join(testutil.TempDir(t), "server.yml")
	if err := os.WriteFile(configPath, []byte("server:\n  port: 8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	want := make(map[string]string, 4)
	for _, taskID := range []string{"geoip_update", "blocklist_update", "cve_update", "update_check"} {
		want[taskID] = cfg.Server.Scheduler.Tasks[taskID].Schedule
	}
	if err := persistRandomizedSchedulerSchedules(configPath, cfg); err != nil {
		t.Fatalf("persistRandomizedSchedulerSchedules() error: %v", err)
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatalf("parse server.yml: %v", err)
	}
	for taskID, schedule := range want {
		got := mappingNodeValueAtPath(document.Content[0], "scheduler."+taskID+".schedule")
		if got == nil || got.Value != schedule {
			t.Errorf("persisted %s schedule = %#v, want %q", taskID, got, schedule)
		}
	}
}

func TestRandomizedLegacyScheduleUpdatesDropInSupplier(t *testing.T) {
	dir := testutil.TempDir(t)
	configPath := filepath.Join(dir, "server.yml")
	if err := os.WriteFile(configPath, []byte("server:\n  port: 8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dropInPath := filepath.Join(dir, "server.d", "20-scheduler.yml")
	if err := os.MkdirAll(filepath.Dir(dropInPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dropInPath, []byte("# Operator schedule\nscheduler:\n  geoip_update:\n    schedule: '0 3 * * 0'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	task := cfg.Server.Scheduler.Tasks["geoip_update"]
	task.Schedule = "0 3 * * 0"
	cfg.Server.Scheduler.Tasks["geoip_update"] = task
	if err := persistRandomizedSchedulerSchedules(configPath, cfg); err != nil {
		t.Fatalf("persistRandomizedSchedulerSchedules() error: %v", err)
	}
	base, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(base, []byte("geoip_update")) {
		t.Fatalf("server.yml received a shadowing schedule: %s", base)
	}
	dropIn, err := os.ReadFile(dropInPath)
	if err != nil {
		t.Fatal(err)
	}
	var dropInDocument yaml.Node
	if err := yaml.Unmarshal(dropIn, &dropInDocument); err != nil || len(dropInDocument.Content) != 1 {
		t.Fatalf("parse updated scheduler drop-in: %v", err)
	}
	schedule := mappingNodeValueAtPath(dropInDocument.Content[0], "scheduler.geoip_update.schedule")
	if !bytes.Contains(dropIn, []byte("# Operator schedule")) || schedule == nil || schedule.Value == "0 3 * * 0" {
		t.Fatalf("supplying scheduler drop-in was not updated in place: %s", dropIn)
	}
}

func TestRandomizedLegacyScheduleRefusesSymlinkedSupplyingSource(t *testing.T) {
	dir := testutil.TempDir(t)
	configPath := filepath.Join(dir, "server.yml")
	if err := os.WriteFile(configPath, []byte("server:\n  port: 8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "target.yml")
	if err := os.WriteFile(target, []byte("scheduler:\n  geoip_update:\n    schedule: '0 3 * * 0'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dropInPath := filepath.Join(dir, "server.d", "20-scheduler.yml")
	if err := os.MkdirAll(filepath.Dir(dropInPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, dropInPath); err != nil {
		t.Skipf("create scheduler drop-in symlink: %v", err)
	}
	cfg := DefaultConfig()
	task := cfg.Server.Scheduler.Tasks["geoip_update"]
	task.Schedule = "0 3 * * 0"
	cfg.Server.Scheduler.Tasks["geoip_update"] = task
	if err := persistRandomizedSchedulerSchedules(configPath, cfg); err == nil || !strings.Contains(err.Error(), dropInPath) {
		t.Fatalf("persistRandomizedSchedulerSchedules() error = %v, want refusal naming %s", err, dropInPath)
	}
}

func TestSaveUsesRestrictivePermissions(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "server.yml")
	if err := os.WriteFile(path, []byte("existing"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Save(path, DefaultConfig()); err != nil {
		t.Fatalf("Save() error: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("config permissions = %04o, want 0600", info.Mode().Perm())
	}
}

// migrateYamlToYml must rename a sibling .yaml file to .yml when the .yml
// path itself does not already exist, preserving user data across the
// extension change.
func TestMigrateYamlToYml_RenamesWhenYmlMissing(t *testing.T) {
	dir := testutil.TempDir(t)
	ymlPath := filepath.Join(dir, "config.yml")
	yamlPath := filepath.Join(dir, "config.yaml")

	if err := os.WriteFile(yamlPath, []byte("server:\n  port: \"1234\"\n"), 0o644); err != nil {
		t.Fatalf("failed to write fixture: %v", err)
	}

	migrateYamlToYml(ymlPath)

	if _, err := os.Stat(ymlPath); err != nil {
		t.Errorf("expected %q to exist after migration: %v", ymlPath, err)
	}
	if _, err := os.Stat(yamlPath); !os.IsNotExist(err) {
		t.Errorf("expected %q to be gone after migration, stat err = %v", yamlPath, err)
	}
}

// migrateYamlToYml must not overwrite an existing .yml file with the
// contents of an older .yaml file.
func TestMigrateYamlToYml_DoesNotOverwriteExistingYml(t *testing.T) {
	dir := testutil.TempDir(t)
	ymlPath := filepath.Join(dir, "config.yml")
	yamlPath := filepath.Join(dir, "config.yaml")

	if err := os.WriteFile(ymlPath, []byte("new"), 0o644); err != nil {
		t.Fatalf("failed to write fixture: %v", err)
	}
	if err := os.WriteFile(yamlPath, []byte("old"), 0o644); err != nil {
		t.Fatalf("failed to write fixture: %v", err)
	}

	migrateYamlToYml(ymlPath)

	got, err := os.ReadFile(ymlPath)
	if err != nil {
		t.Fatalf("failed to read %q: %v", ymlPath, err)
	}
	if string(got) != "new" {
		t.Errorf("config.yml contents = %q, want unchanged %q", got, "new")
	}
}

// A path that does not end in .yml must be left alone entirely.
func TestMigrateYamlToYml_IgnoresNonYmlPath(t *testing.T) {
	dir := testutil.TempDir(t)
	jsonPath := filepath.Join(dir, "config.json")

	// Must not panic or error for an unrelated extension.
	migrateYamlToYml(jsonPath)
}

func TestLoadConfigFromFileMigratesServerYamlBeforeLoading(t *testing.T) {
	t.Setenv("PORT", "")
	dir := testutil.TempDir(t)
	ymlPath := filepath.Join(dir, "server.yml")
	yamlPath := filepath.Join(dir, "server.yaml")
	if err := os.WriteFile(yamlPath, []byte("server:\n  port: \"8123\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfigFromFile(ymlPath)
	if err != nil {
		t.Fatalf("LoadConfigFromFile() with legacy extension: %v", err)
	}
	if cfg.Server.Port != "8123" {
		t.Fatalf("loaded server.port = %q, want 8123", cfg.Server.Port)
	}
	if _, err := os.Stat(ymlPath); err != nil {
		t.Fatalf("canonical server.yml missing after startup migration: %v", err)
	}
	if _, err := os.Lstat(yamlPath); !os.IsNotExist(err) {
		t.Fatalf("legacy server.yaml remains after startup migration: %v", err)
	}
}

func TestMigrateYamlToYmlRenamesSourceSymlink(t *testing.T) {
	dir := testutil.TempDir(t)
	targetPath := filepath.Join(dir, "external.yml")
	yamlPath := filepath.Join(dir, "server.yaml")
	ymlPath := filepath.Join(dir, "server.yml")
	if err := os.WriteFile(targetPath, []byte("server:\n  port: \"8124\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetPath, yamlPath); err != nil {
		t.Skipf("create legacy config symlink: %v", err)
	}

	migrateYamlToYml(ymlPath)
	info, err := os.Lstat(ymlPath)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("legacy config symlink was not renamed intact: info=%v err=%v", info, err)
	}
	if _, err := os.Lstat(yamlPath); !os.IsNotExist(err) {
		t.Fatalf("legacy symlink still exists after migration: %v", err)
	}
	data, err := os.ReadFile(targetPath)
	if err != nil || !bytes.Contains(data, []byte("8124")) {
		t.Fatalf("symlink target changed or unreadable: %q (%v)", data, err)
	}
}

func TestValidateTrackingConfigurations(t *testing.T) {
	tests := []struct {
		name    string
		config  TrackingConfig
		wantErr bool
	}{
		{name: "disabled"},
		{name: "google ga4", config: TrackingConfig{Type: "google", ID: "G-ABC123"}},
		{name: "google legacy", config: TrackingConfig{Type: "google", ID: "UA-123-4"}},
		{name: "matomo", config: TrackingConfig{Type: "matomo", ID: "1", URL: "https://analytics.example.com"}},
		{name: "piwik", config: TrackingConfig{Type: "piwik", ID: "1", URL: "https://analytics.example.com"}},
		{name: "owa", config: TrackingConfig{Type: "owa", ID: "site", URL: "https://analytics.example.com"}},
		{name: "fathom", config: TrackingConfig{Type: "fathom", ID: "ABCDEFGH"}},
		{name: "plausible", config: TrackingConfig{Type: "plausible", ID: "example.com"}},
		{name: "umami", config: TrackingConfig{Type: "umami", ID: "123e4567-e89b-12d3-a456-426614174000", URL: "https://analytics.example.com"}},
		{name: "simple", config: TrackingConfig{Type: "simple"}},
		{name: "cloudflare", config: TrackingConfig{Type: "cloudflare", ID: "beacon-token"}},
		{name: "unknown type", config: TrackingConfig{Type: "unknown", ID: "id"}, wantErr: true},
		{name: "invalid google id", config: TrackingConfig{Type: "google", ID: "not-a-google-id"}, wantErr: true},
		{name: "matomo requires url", config: TrackingConfig{Type: "matomo", ID: "1"}, wantErr: true},
		{name: "invalid plausible domain", config: TrackingConfig{Type: "plausible", ID: "https://example.com"}, wantErr: true},
		{name: "invalid umami uuid", config: TrackingConfig{Type: "umami", ID: "not-a-uuid", URL: "https://analytics.example.com"}, wantErr: true},
		{name: "invalid provider url", config: TrackingConfig{Type: "fathom", ID: "ABCDEFGH", URL: "javascript:alert(1)"}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := test.config
			err := ValidateTracking(&cfg)
			if (err != nil) != test.wantErr {
				t.Fatalf("ValidateTracking(%+v) error = %v, wantErr %t", test.config, err, test.wantErr)
			}
		})
	}
}

func TestRedactConnectionURL(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want string
	}{
		{name: "database token query", url: "libsql://db.example.test?authToken=secret&tls=true", want: "libsql://db.example.test?authToken=%5Bredacted%5D&tls=true"},
		{name: "password userinfo", url: "rediss://alice:p%40ss@cache.example.test:6379/2", want: "rediss://alice:%5Bredacted%5D@cache.example.test:6379/2"},
		{name: "password-only userinfo", url: "valkey://p%40ss@cache.example.test:6379/0", want: "valkey://:%5Bredacted%5D@cache.example.test:6379/0"},
		{name: "local file path", url: "/var/lib/countries/server.db", want: "/var/lib/countries/server.db"},
		{name: "malformed url", url: "http://[broken", want: "[redacted]"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := RedactConnectionURL(test.url); got != test.want {
				t.Fatalf("RedactConnectionURL(%q) = %q, want %q", test.url, got, test.want)
			}
		})
	}
}

func TestConfigSanitizedRedactsSecretsWithoutMutatingConfig(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Server.Token = "operator-secret"
	cfg.Server.Database.URL = "libsql://db.example.test?authToken=database-secret"
	cfg.Server.Database.Token = "database-secret"
	cfg.Server.Cache.URL = "rediss://user:cache-secret@cache.example.test:6379/0"
	cfg.Server.Cache.Password = "cache-secret"
	cfg.Server.Cache.TLSKey = "/config/ssl/cache.key"
	cfg.Server.Backup.Password = "backup-secret"
	cfg.Server.Security.EncryptionKey = "encryption-secret"
	cfg.Server.SSL.Key = "/config/ssl/server.key"
	cfg.Server.SSL.LetsEncrypt.DNSCredentials = map[string]string{"provider": "dns-secret"}
	cfg.Server.Pages.Contact.CaptchaSecretKey = "captcha-secret"
	cfg.Server.Notifications.Email.SMTP.Password = "smtp-secret"
	cfg.Server.Metrics.Auth.Tokens = MetricsAuthTokens{Prometheus: "prom-secret", Grafana: "grafana-secret", Loki: "loki-secret"}
	cfg.Server.Contact.Admin.WebhookSecrets = map[string]string{"discord": "webhook-secret"}
	cfg.Server.Contact.Admin.Webhooks = map[string]string{"discord": "https://user:" + "webhook-secret@example.test/hook"}

	sanitized := cfg.Sanitized()
	encoded, err := yaml.Marshal(sanitized)
	if err != nil {
		t.Fatalf("marshal sanitized config: %v", err)
	}
	for _, secret := range []string{"operator-secret", "database-secret", "cache-secret", "backup-secret", "encryption-secret", "server.key", "dns-secret", "captcha-secret", "smtp-secret", "prom-secret", "grafana-secret", "loki-secret", "webhook-secret"} {
		if strings.Contains(string(encoded), secret) {
			t.Errorf("sanitized config contains sensitive value %q", secret)
		}
	}
	if got := sanitized.Server.Database.URL; got != "libsql://db.example.test?authToken=%5Bredacted%5D" {
		t.Errorf("sanitized database URL = %q", got)
	}
	if got := sanitized.Server.Cache.URL; got != "rediss://user:%5Bredacted%5D@cache.example.test:6379/0" {
		t.Errorf("sanitized cache URL = %q", got)
	}
	if cfg.Server.Database.URL != "libsql://db.example.test?authToken=database-secret" || cfg.Server.Contact.Admin.Webhooks["discord"] != "https://user:webhook-secret@example.test/hook" {
		t.Fatal("Sanitized mutated the active configuration")
	}
}

func TestTrustedProxyConfigRejectsDNSAndInvalidHeaderNames(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Server.TrustedProxies.Trusted = []string{"192.0.2.10", "198.51.100.0/24", "proxy.example.test", "198.51.100.9/24"}
	cfg.Server.TrustedProxies.IPHeader = "Bad Header"
	validateTrustedProxiesConfig(cfg)
	if got := cfg.Server.TrustedProxies.Trusted; !reflect.DeepEqual(got, []string{"192.0.2.10", "198.51.100.0/24"}) {
		t.Fatalf("trusted proxy entries = %#v, want only valid IP and CIDR entries", got)
	}
	if cfg.Server.TrustedProxies.IPHeader != "auto" {
		t.Fatalf("invalid client IP header = %q, want auto", cfg.Server.TrustedProxies.IPHeader)
	}
}
