// Package config loads, validates, and persists application configuration.
package config

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/mail"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/countries/src/common/i18n"
	"github.com/apimgr/countries/src/database"
	"github.com/apimgr/countries/src/paths"
	backgroundscheduler "github.com/apimgr/countries/src/scheduler"
	"gopkg.in/yaml.v3"
)

// CurrentSpecVersion is the timestamp in the active AI.md title.
const CurrentSpecVersion = "202701010244"

const CurrentResetCutoff = "202701010051"

// EffectiveSpecVersion includes a reached reset cutoff when it is newer than the specification title.
func EffectiveSpecVersion() string {
	if CurrentResetCutoff > CurrentSpecVersion {
		return CurrentResetCutoff
	}
	return CurrentSpecVersion
}

const serverConfigHeader = "Base configuration. Files in server.d/ override it, credentials are in secrets.yml; see docs/configuration.md."

// ErrInvalidSpecVersion identifies malformed server.spec_version state.
var ErrInvalidSpecVersion = errors.New("invalid server.spec_version")

type ServerConfig struct {
	ConfigDir        string               `yaml:"-"`
	Listener         net.Listener         `yaml:"-"`
	Version          string               `yaml:"-"`
	CommitID         string               `yaml:"-"`
	BuildEpoch       string               `yaml:"-"`
	OfficialSite     string               `yaml:"-"`
	Lang             string               `yaml:"lang"`
	GeneratedSecrets []string             `yaml:"-"`
	Data             DataConfig           `yaml:"data"`
	Server           ServerSettingsConfig `yaml:"server"`
	CLI              CLIConfig            `yaml:"cli"`
	Output           OutputConfig         `yaml:"output"`
	Web              WebConfig            `yaml:"web"`
	WebUI            WebUIConfig          `yaml:"web-ui"`
	WebRobots        WebRobotsConfig      `yaml:"web-robots"`
	Limit            RateLimitConfig      `yaml:"limit"`
	Command          CommandOptions       `yaml:"-"`
}

// Config is the compatibility name for the complete runtime configuration.
type Config = ServerConfig

type OutputConfig struct {
	Color         bool   `yaml:"-"`
	Emoji         bool   `yaml:"-"`
	ColorSet      bool   `yaml:"-"`
	EmojiSet      bool   `yaml:"-"`
	FileColor     bool   `yaml:"-"`
	FileEmoji     bool   `yaml:"-"`
	FileColorSet  bool   `yaml:"-"`
	FileEmojiSet  bool   `yaml:"-"`
	FileColorAuto bool   `yaml:"-"`
	ColorSource   string `yaml:"-"`
	EmojiSource   string `yaml:"-"`
}

func (output OutputConfig) MarshalYAML() (any, error) {
	values := make(map[string]any, 2)
	if output.FileColorSet {
		if output.FileColorAuto {
			values["color"] = "auto"
		} else {
			values["color"] = output.FileColor
		}
	} else if output.ColorSet && output.ColorSource != "COUNTRIES_OUTPUT_COLOR" {
		values["color"] = output.Color
	}
	if output.FileEmojiSet {
		values["emoji"] = output.FileEmoji
	} else if output.EmojiSet && output.EmojiSource != "COUNTRIES_OUTPUT_EMOJI" {
		values["emoji"] = output.Emoji
	}
	return values, nil
}

func (output *OutputConfig) UnmarshalYAML(node *yaml.Node) error {
	if node.Tag == "!!null" {
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return errors.New("output must be a mapping")
	}
	if value := mappingValue(node, "color"); value != nil && value.Tag != "!!null" && strings.TrimSpace(value.Value) != "" {
		if strings.EqualFold(strings.TrimSpace(value.Value), "auto") {
			output.Color = false
			output.ColorSet = false
			output.FileColor = false
			output.FileColorSet = true
			output.FileColorAuto = true
			output.ColorSource = "file"
		} else {
			parsed, err := ParseBool(value.Value, false)
			if err != nil {
				return fmt.Errorf("output.color: %w", err)
			}
			output.Color = parsed
			output.ColorSet = true
			output.FileColor = parsed
			output.FileColorSet = true
			output.ColorSource = "file"
		}
	}
	if value := mappingValue(node, "emoji"); value != nil && value.Tag != "!!null" && strings.TrimSpace(value.Value) != "" {
		parsed, err := ParseBool(value.Value, false)
		if err != nil {
			return fmt.Errorf("output.emoji: %w", err)
		}
		output.Emoji = parsed
		output.EmojiSet = true
		output.FileEmoji = parsed
		output.FileEmojiSet = true
		output.EmojiSource = "file"
	}
	return nil
}

// CommandOptions carries parsed process arguments into the application runtime.
type CommandOptions struct {
	Port, Address, BaseURL, Lang                              string
	ConfigDir, DataDir, CacheDir, LogsDir, BackupDir, PIDFile string
	Color, Shell, Service, Maintenance, Mode, Update          string
	Status, Version, Debug, Daemon, Help                      bool
	DebugSet, UpdateSet, ColorSet                             bool
	Parsed                                                    bool
	Args                                                      []string
}

type CLIFlagParseError struct {
	Err error
}

func (parseError *CLIFlagParseError) Error() string { return parseError.Err.Error() }
func (parseError *CLIFlagParseError) Unwrap() error { return parseError.Err }

type optionalCommandValue struct {
	value string
	set   bool
}

func (value *optionalCommandValue) String() string { return value.value }
func (value *optionalCommandValue) Set(text string) error {
	value.value, value.set = text, true
	return nil
}
func (value *optionalCommandValue) IsBoolFlag() bool { return true }

// ParseCLIFlags parses process options and makes the resulting FlagSet available
// to the runtime for positional command arguments.
func ParseCLIFlags(args []string) (CommandOptions, error) {
	set := flag.NewFlagSet(os.Args[0], flag.ContinueOnError)
	set.SetOutput(os.Stderr)
	var options CommandOptions
	set.StringVar(&options.Port, "port", "", "Server port (overrides config)")
	set.StringVar(&options.Address, "address", "", "Server address (overrides config)")
	set.StringVar(&options.BaseURL, "baseurl", "", "URL path prefix (overrides config)")
	set.StringVar(&options.Lang, "lang", "", "Language for command output")
	set.StringVar(&options.ConfigDir, "config", "", "Configuration directory")
	set.StringVar(&options.DataDir, "data", "", "Data directory")
	set.StringVar(&options.CacheDir, "cache", "", "Cache directory")
	set.StringVar(&options.LogsDir, "log", "", "Logs directory")
	set.StringVar(&options.BackupDir, "backup", "", "Backup directory")
	set.StringVar(&options.PIDFile, "pid", "", "Server PID file path")
	set.BoolVar(&options.Version, "version", false, "Print version information")
	set.BoolVar(&options.Debug, "debug", false, "Enable debug logging")
	set.StringVar(&options.Color, "color", "auto", "Color output: auto, on, off")
	set.BoolVar(&options.Status, "status", false, "Check service status (for healthcheck)")
	set.StringVar(&options.Shell, "shell", "", "Shell integration: completions, init, or help")
	set.BoolVar(&options.Daemon, "daemon", false, "Run as background daemon")
	set.BoolVar(&options.Help, "help", false, "Show help")
	set.BoolVar(&options.Help, "h", false, "Show help")
	set.BoolVar(&options.Version, "v", false, "Print version information")
	set.StringVar(&options.Service, "service", "", "Service commands")
	set.StringVar(&options.Maintenance, "maintenance", "", "Maintenance commands")
	set.StringVar(&options.Mode, "mode", "", "Application mode: production, development, debug")
	var update optionalCommandValue
	set.Var(&update, "update", "Update commands: check, yes, branch {stable|beta|devel}")
	if err := set.Parse(args); err != nil {
		return options, &CLIFlagParseError{Err: err}
	}
	set.Visit(func(parsed *flag.Flag) {
		switch parsed.Name {
		case "debug":
			options.DebugSet = true
		case "color":
			options.ColorSet = true
		}
	})
	options.Update, options.UpdateSet = update.value, update.set
	options.Parsed = true
	options.Args = append([]string(nil), set.Args()...)
	flag.CommandLine = set
	return options, nil
}

// Load parses CLI arguments and builds the complete runtime configuration.
func Load(args []string) (ServerConfig, error) {
	options, err := ParseCLIFlags(args)
	if err != nil {
		return ServerConfig{}, err
	}
	configDir := options.ConfigDir
	if configDir == "" {
		configDir = paths.GetConfigDir("countries")
	}
	if options.Help || options.Version || options.Shell != "" || options.Service != "" || options.Maintenance != "" || options.Status {
		cfg := DefaultConfig()
		cfg.ConfigDir = configDir
		cfg.Command = options
		return *cfg, nil
	}
	cfg, err := LoadConfigFromFile(filepath.Join(configDir, "server.yml"))
	if err != nil {
		return ServerConfig{}, err
	}
	cfg.Command = options
	if options.Port != "" {
		cfg.Server.Port = options.Port
	}
	if options.Address != "" {
		cfg.Server.Address = options.Address
	}
	if options.BaseURL != "" {
		cfg.Server.BaseURL = options.BaseURL
	}
	if options.Lang != "" {
		cfg.Lang = options.Lang
	}
	return *cfg, nil
}

type DataConfig struct {
	CVE   CVEDataConfig   `yaml:"cve"`
	Trivy TrivyDataConfig `yaml:"trivy"`
}

type CVEDataConfig struct {
	Source string `yaml:"source"`
}

type TrivyDataConfig struct {
	Enabled bool   `yaml:"enabled"`
	Source  string `yaml:"source"`
}

type CLIConfig struct {
	BinaryDownload CLIBinaryDownloadConfig `yaml:"binary_download"`
}

type CLIBinaryDownloadConfig struct {
	Dir         string `yaml:"dir"`
	RequireAuth bool   `yaml:"require_auth"`
}

type WebConfig struct {
	CORS          CORSConfig             `yaml:"cors"`
	Headers       WebHeadersConfig       `yaml:"headers"`
	HSTS          HSTSConfig             `yaml:"hsts"`
	Reports       ReportsConfig          `yaml:"reports"`
	CSP           CSPConfig              `yaml:"csp"`
	Announcements WebAnnouncementsConfig `yaml:"announcements"`
	LLMS          WebLLMSConfig          `yaml:"llms"`
	APIContact    string                 `yaml:"api_contact"`
	Security      WebDisclosureConfig    `yaml:"security"`
}

type WebLLMSConfig struct {
	IncludeEndpoints bool     `yaml:"include_endpoints"`
	IncludeSchemas   bool     `yaml:"include_schemas"`
	CustomSections   []string `yaml:"custom_sections"`
}

type WebDisclosureConfig struct {
	Policy        string   `yaml:"policy"`
	Contact       string   `yaml:"contact"`
	Keyservers    []string `yaml:"keyservers"`
	PublishPGPKey bool     `yaml:"publish_pgp_key"`
}

type WebAnnouncementsConfig struct {
	Enabled  bool                 `yaml:"enabled"`
	Messages []AnnouncementConfig `yaml:"messages"`
}

type AnnouncementConfig struct {
	ID          string `yaml:"id"`
	Type        string `yaml:"type"`
	Title       string `yaml:"title"`
	Message     string `yaml:"message"`
	Start       string `yaml:"start"`
	End         string `yaml:"end"`
	Dismissible bool   `yaml:"dismissible"`
}

type WebHeadersConfig struct {
	COOP                    string              `yaml:"coop"`
	COEP                    string              `yaml:"coep"`
	CORP                    string              `yaml:"corp"`
	OriginAgentCluster      bool                `yaml:"origin_agent_cluster"`
	CrossDomainPolicies     string              `yaml:"cross_domain_policies"`
	DNSPrefetchControl      string              `yaml:"dns_prefetch_control"`
	HonorSecGPC             bool                `yaml:"honor_sec_gpc"`
	HonorDNT                bool                `yaml:"honor_dnt"`
	SecFetchValidation      bool                `yaml:"sec_fetch_validation"`
	ServerTimingInDebugOnly bool                `yaml:"server_timing_in_debug_only"`
	NEL                     NELConfig           `yaml:"nel"`
	ClearSiteData           ClearSiteDataConfig `yaml:"clear_site_data"`
}

type HSTSConfig struct {
	Enabled           bool `yaml:"enabled"`
	MaxAgeSeconds     int  `yaml:"max_age_seconds"`
	IncludeSubdomains bool `yaml:"include_subdomains"`
	Preload           bool `yaml:"preload"`
}
type ReportsConfig struct {
	RateLimitPerMinute  int `yaml:"rate_limit_per_minute"`
	RateLimitPerIPBurst int `yaml:"rate_limit_per_ip_burst"`
}
type NELConfig struct {
	Enabled           bool    `yaml:"enabled"`
	MaxAgeSeconds     int     `yaml:"max_age_seconds"`
	IncludeSubdomains bool    `yaml:"include_subdomains"`
	SampleRate        float64 `yaml:"sample_rate"`
}
type CSPConfig struct {
	Enabled            bool    `yaml:"enabled"`
	Mode               string  `yaml:"mode"`
	ModeExplicit       bool    `yaml:"-"`
	ScriptSrcExtra     string  `yaml:"script_src_extra"`
	StyleSrcExtra      string  `yaml:"style_src_extra"`
	ImgSrcExtra        string  `yaml:"img_src_extra"`
	FontSrcExtra       string  `yaml:"font_src_extra"`
	ConnectSrcExtra    string  `yaml:"connect_src_extra"`
	FrameSrcExtra      string  `yaml:"frame_src_extra"`
	FormActionExtra    string  `yaml:"form_action_extra"`
	ScriptSrcOverride  string  `yaml:"script_src_override"`
	StyleSrcOverride   string  `yaml:"style_src_override"`
	ImgSrcOverride     string  `yaml:"img_src_override"`
	FontSrcOverride    string  `yaml:"font_src_override"`
	ConnectSrcOverride string  `yaml:"connect_src_override"`
	FrameSrcOverride   string  `yaml:"frame_src_override"`
	FormActionOverride string  `yaml:"form_action_override"`
	ReportsEnabled     bool    `yaml:"reports_enabled"`
	ReportsSampleRate  float64 `yaml:"reports_sample_rate"`
}

type ClearSiteDataConfig struct {
	OnTokenRevocation   bool `yaml:"on_token_revocation"`
	OnConsentWithdrawal bool `yaml:"on_consent_withdrawal"`
	ExecutionContexts   bool `yaml:"execution_contexts"`
}

func (c *ClearSiteDataConfig) UnmarshalYAML(node *yaml.Node) error {
	fields := []struct {
		name    string
		current bool
		target  *bool
	}{
		{name: "on_token_revocation", current: c.OnTokenRevocation, target: &c.OnTokenRevocation},
		{name: "on_consent_withdrawal", current: c.OnConsentWithdrawal, target: &c.OnConsentWithdrawal},
		{name: "execution_contexts", current: c.ExecutionContexts, target: &c.ExecutionContexts},
	}
	for _, field := range fields {
		value, err := parseYAMLBool(mappingValue(node, field.name), field.current)
		if err != nil {
			return fmt.Errorf("web.headers.clear_site_data.%s: %w", field.name, err)
		}
		*field.target = value
	}
	return nil
}

type ServerSettingsConfig struct {
	SpecVersion string                    `yaml:"spec_version"`
	Port            string                    `yaml:"port"`
	BaseURL         string                    `yaml:"baseurl"`
	PIDFile         bool                      `yaml:"pidfile"`
	Database        DatabaseConfig            `yaml:"database"`
	FQDN            string                    `yaml:"fqdn"`
	Address         string                    `yaml:"address"`
	Mode            string                    `yaml:"mode"`
	Daemonize       bool                      `yaml:"daemonize"`
	Debug           DebugConfig               `yaml:"debug"`
	I18N            I18NConfig                `yaml:"i18n"`
	Token           string                    `yaml:"-"`
	Cache           CacheConfig               `yaml:"cache"`
	Update          UpdateConfig              `yaml:"update"`
	Tokens          TokensConfig              `yaml:"tokens"`
	Metrics         MetricsConfig             `yaml:"metrics"`
	Healthz         HealthzConfig             `yaml:"healthz"`
	SSL             SSLConfig                 `yaml:"ssl"`
	Tor             TorConfig                 `yaml:"tor"`
	I2P             I2PConfig                 `yaml:"i2p"`
	Tracking        TrackingConfig            `yaml:"tracking"`
	GeoIP           GeoIPConfig               `yaml:"geoip"`
	Scheduler       SchedulerConfig           `yaml:"scheduler"`
	Logging         LoggingConfig             `yaml:"logs"`
	TrustedProxies  TrustedProxiesConfig      `yaml:"trusted_proxies"`
	Contact         ContactConfig             `yaml:"contact"`
	Pages           PagesConfig               `yaml:"pages"`
	Branding        BrandingConfig            `yaml:"-"`
	SEO             SEOConfig                 `yaml:"-"`
	Notifications   ServerNotificationsConfig `yaml:"notifications"`
	Security        ServerSecurityConfig      `yaml:"security"`
	Backup          BackupConfig              `yaml:"backup"`
	Compliance      ComplianceConfig          `yaml:"compliance"`
	Restore         RestoreConfig             `yaml:"restore"`
	Privacy         PrivacyConfig             `yaml:"privacy"`
	Maintenance     MaintenanceConfig         `yaml:"maintenance"`
}

type CORSConfig struct {
	AllowedOrigins []string `yaml:"-"`
}

func (c *CORSConfig) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		if strings.TrimSpace(node.Value) == "" {
			c.AllowedOrigins = []string{""}
		} else {
			c.AllowedOrigins = strings.Split(node.Value, ",")
		}
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return errors.New("web.cors must be a scalar origin policy")
	}
	origins := mappingNodeValue(node, "allowed_origins")
	if origins == nil || origins.Tag == "!!null" {
		c.AllowedOrigins = nil
		return nil
	}
	if origins.Kind == yaml.ScalarNode {
		if strings.TrimSpace(origins.Value) == "" {
			c.AllowedOrigins = []string{""}
		} else {
			c.AllowedOrigins = strings.Split(origins.Value, ",")
		}
		return nil
	}
	if err := origins.Decode(&c.AllowedOrigins); err != nil {
		return fmt.Errorf("web.cors.allowed_origins: %w", err)
	}
	return nil
}

func (c CORSConfig) MarshalYAML() (any, error) {
	if len(c.AllowedOrigins) == 0 {
		return "*", nil
	}
	return strings.Join(c.AllowedOrigins, ","), nil
}

type MaintenanceConfig struct {
	SelfHealing SelfHealingConfig       `yaml:"self_healing"`
	Notify      MaintenanceNotifyConfig `yaml:"notify"`
}

type MaintenanceNotifyConfig struct {
	OnEnter bool `yaml:"on_enter"`
	OnExit  bool `yaml:"on_exit"`
}

type SelfHealingConfig struct {
	RetryInterval string `yaml:"retry_interval"`
	MaxAttempts   int    `yaml:"max_attempts"`
}

type DebugConfig struct {
	Pprof                bool   `yaml:"pprof"`
	LogQueries           bool   `yaml:"log_queries"`
	LogCache             bool   `yaml:"log_cache"`
	LogBodies            bool   `yaml:"log_bodies"`
	MaxBodyLogSize       string `yaml:"max_body_log_size"`
	BlockProfileRate     int    `yaml:"block_profile_rate"`
	MutexProfileFraction int    `yaml:"mutex_profile_fraction"`
	RuntimeEndpoints     bool   `yaml:"runtime_endpoints"`
}

func (c *DebugConfig) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("server.debug must be a mapping")
	}
	for _, field := range []struct {
		name    string
		current bool
		target  *bool
	}{
		{name: "pprof", current: c.Pprof, target: &c.Pprof},
		{name: "log_queries", current: c.LogQueries, target: &c.LogQueries},
		{name: "log_cache", current: c.LogCache, target: &c.LogCache},
		{name: "log_bodies", current: c.LogBodies, target: &c.LogBodies},
		{name: "runtime_endpoints", current: c.RuntimeEndpoints, target: &c.RuntimeEndpoints},
	} {
		value, err := parseYAMLBool(mappingValue(node, field.name), field.current)
		if err != nil {
			return fmt.Errorf("server.debug.%s: %w", field.name, err)
		}
		*field.target = value
	}
	if value := mappingValue(node, "max_body_log_size"); value != nil {
		c.MaxBodyLogSize = value.Value
		if _, ok := parseDebugBodyLogSize(value.Value); !ok {
			return fmt.Errorf("server.debug.max_body_log_size: invalid size")
		}
	}
	for _, field := range []struct {
		name   string
		target *int
	}{
		{name: "block_profile_rate", target: &c.BlockProfileRate},
		{name: "mutex_profile_fraction", target: &c.MutexProfileFraction},
	} {
		value := mappingValue(node, field.name)
		if value == nil {
			continue
		}
		parsed, err := strconv.Atoi(value.Value)
		if err != nil || parsed < 0 {
			return fmt.Errorf("server.debug.%s: invalid non-negative integer", field.name)
		}
		*field.target = parsed
	}
	return nil
}

// BodyLogLimit returns the configured body logging limit in bytes.
func (c DebugConfig) BodyLogLimit() int64 {
	if limit, ok := parseDebugBodyLogSize(c.MaxBodyLogSize); ok {
		return limit
	}
	return 10 * 1024
}

func parseDebugBodyLogSize(value string) (int64, bool) {
	value = strings.ToUpper(strings.TrimSpace(value))
	unit := int64(1)
	for _, suffix := range []struct {
		name string
		base int64
	}{{"KIB", 1024}, {"MIB", 1024 * 1024}, {"KB", 1024}, {"MB", 1024 * 1024}, {"B", 1}} {
		if strings.HasSuffix(value, suffix.name) {
			unit = suffix.base
			value = strings.TrimSpace(strings.TrimSuffix(value, suffix.name))
			break
		}
	}
	amount, err := strconv.ParseInt(value, 10, 64)
	if err != nil || amount < 1 || amount > int64(^uint64(0)>>1)/unit {
		return 0, false
	}
	return amount * unit, true
}

type BackupConfig struct {
	Dir        string                 `yaml:"dir,omitempty"`
	Encryption BackupEncryptionConfig `yaml:"encryption"`
	Retention  BackupRetentionConfig  `yaml:"retention"`
	Password   string                 `yaml:"-"`
}

type BackupEncryptionConfig struct {
	Enabled bool `yaml:"enabled"`
}

type BackupRetentionConfig struct {
	MaxBackups   int    `yaml:"max_backups"`
	KeepWeekly   int    `yaml:"keep_weekly"`
	KeepMonthly  int    `yaml:"keep_monthly"`
	KeepYearly   int    `yaml:"keep_yearly"`
	MaxTotalSize string `yaml:"max_total_size"`
}

type ComplianceConfig struct {
	Enabled bool `yaml:"enabled"`
}

type RestoreConfig struct {
	MaxArchiveSize  string `yaml:"max_archive_size"`
	MaxExpandedSize string `yaml:"max_expanded_size"`
	MaxFiles        int    `yaml:"max_files"`
	MaxPathLength   int    `yaml:"max_path_length"`
}

func runningInContainer() bool {
	return paths.IsContainer()
}

type TorConfig struct {
	Enabled                   bool   `yaml:"enabled"`
	Binary                    string `yaml:"binary"`
	Expose                    bool   `yaml:"expose"`
	ContactEmail              string `yaml:"contact_email"`
	UseNetwork                bool   `yaml:"use_network"`
	MaxCircuits               int    `yaml:"max_circuits"`
	StartupTimeout            int    `yaml:"startup_timeout"`
	CircuitTimeout            int    `yaml:"circuit_timeout"`
	BootstrapTimeout          int    `yaml:"bootstrap_timeout"`
	SafeLogging               bool   `yaml:"safe_logging"`
	MaxStreamsPerCircuit      int    `yaml:"max_streams_per_circuit"`
	CloseCircuitOnStreamLimit bool   `yaml:"close_circuit_on_stream_limit"`
	BandwidthRate             string `yaml:"bandwidth_rate"`
	BandwidthBurst            string `yaml:"bandwidth_burst"`
	MaxMonthlyBandwidth       string `yaml:"max_monthly_bandwidth"`
	NumIntroPoints            int    `yaml:"num_intro_points"`
	VirtualPort               int    `yaml:"virtual_port"`
}

type I2PConfig struct {
	Enabled          bool   `yaml:"enabled"`
	Expose           bool   `yaml:"expose"`
	Binary           string `yaml:"binary"`
	SAMAddress       string `yaml:"sam_address"`
	VirtualPort      int    `yaml:"virtual_port"`
	InboundLength    int    `yaml:"inbound_length"`
	OutboundLength   int    `yaml:"outbound_length"`
	InboundQuantity  int    `yaml:"inbound_quantity"`
	OutboundQuantity int    `yaml:"outbound_quantity"`
	SignatureType    int    `yaml:"signature_type"`
}

type SSLConfig struct {
	Enabled     bool                `yaml:"enabled"`
	Cert        string              `yaml:"cert"`
	Key         string              `yaml:"key"`
	MinVersion  string              `yaml:"min_version"`
	LetsEncrypt LetsEncryptSettings `yaml:"letsencrypt"`
}

type LetsEncryptSettings struct {
	Enabled        bool              `yaml:"enabled"`
	Email          string            `yaml:"email"`
	Challenge      string            `yaml:"challenge"`
	Staging        bool              `yaml:"staging"`
	DNSProvider    string            `yaml:"dns_provider"`
	DNSCredentials map[string]string `yaml:"dns_credentials"`
}

type I18NConfig struct {
	DefaultLanguage    string   `yaml:"default_language"`
	AvailableLanguages []string `yaml:"available_languages"`
}

type PrivacyConfig struct {
	Data       PrivacyDataConfig       `yaml:"data"`
	Consent    PrivacyConsentConfig    `yaml:"consent"`
	Cookies    PrivacyCookiesConfig    `yaml:"cookies"`
	Retention  PrivacyRetentionConfig  `yaml:"retention"`
	ThirdParty PrivacyThirdPartyConfig `yaml:"third_party"`
}

type PrivacyDataConfig struct {
	Sold           bool                   `yaml:"sold"`
	StoredOnServer bool                   `yaml:"stored_on_server"`
	Sharing        []PrivacySharingConfig `yaml:"sharing"`
}

type PrivacySharingConfig struct {
	Condition string `yaml:"condition"`
	When      string `yaml:"when"`
	Data      string `yaml:"data"`
}

type PrivacyConsentConfig struct {
	ShowUntilAcknowledged bool                        `yaml:"show_until_acknowledged"`
	Message               string                      `yaml:"message"`
	MessageIfSold         string                      `yaml:"message_if_sold"`
	PolicyVersion         string                      `yaml:"policy_version"`
	Policy                PrivacyConsentPolicyConfig  `yaml:"policy"`
	Buttons               PrivacyConsentButtonsConfig `yaml:"buttons"`
	Position              string                      `yaml:"position"`
	ShowPreferences       bool                        `yaml:"show_preferences"`
	PreferencesText       string                      `yaml:"preferences_text"`
}

type PrivacyConsentPolicyConfig struct {
	URL  string `yaml:"url"`
	Text string `yaml:"text"`
}

type PrivacyConsentButtonsConfig struct {
	Decline string `yaml:"decline"`
	Accept  string `yaml:"accept"`
}

type PrivacyCookiesConfig struct {
	Essential   PrivacyCookieConfig `yaml:"essential"`
	Preferences PrivacyCookieConfig `yaml:"preferences"`
	Analytics   PrivacyCookieConfig `yaml:"analytics"`
}

type PrivacyCookieConfig struct {
	Enabled                  bool   `yaml:"enabled"`
	Description              string `yaml:"description"`
	DescriptionSuffixSold    string `yaml:"description_suffix_sold"`
	DescriptionSuffixNotSold string `yaml:"description_suffix_not_sold"`
}

type PrivacyContent struct {
	DataCollection  string
	DataUsage       string
	DataUsageIfSold string
	DataSecurity    string
}

type PrivacyRetentionConfig struct {
	Period            string `yaml:"period"`
	ExportAvailable   bool   `yaml:"export_available"`
	DeletionAvailable bool   `yaml:"deletion_available"`
}

type PrivacyThirdPartyConfig struct {
	Services []PrivacyThirdPartyService `yaml:"services"`
}

type PrivacyThirdPartyService struct {
	Name      string `yaml:"name"`
	Purpose   string `yaml:"purpose"`
	DataSent  string `yaml:"data_sent"`
	PolicyURL string `yaml:"policy_url"`
}

func (p PrivacyConfig) IsCCPAApplicable() bool {
	return p.Data.Sold
}

func (p PrivacyConfig) BuiltInContent(languages ...string) PrivacyContent {
	lang := "en"
	if len(languages) > 0 {
		lang = languages[0]
	}
	return PrivacyContent{
		DataCollection:  i18n.Translate(lang, "privacy.data_collection_content"),
		DataUsage:       i18n.Translate(lang, "privacy.data_usage_content"),
		DataUsageIfSold: i18n.Translate(lang, "privacy.data_usage_if_sold_content"),
		DataSecurity:    i18n.Translate(lang, "privacy.data_security_content"),
	}
}

func (p PrivacyConfig) GetDataUsageContent(languages ...string) string {
	lang := "en"
	if len(languages) > 0 {
		lang = languages[0]
	}
	content := p.BuiltInContent(lang)
	if p.Data.Sold {
		return content.DataUsageIfSold
	}
	return content.DataUsage
}

func (p PrivacyConfig) GetAnalyticsDescription() string {
	analytics := p.Cookies.Analytics
	if p.Data.Sold {
		return strings.TrimSpace(analytics.Description + " " + analytics.DescriptionSuffixSold)
	}
	return strings.TrimSpace(analytics.Description + " " + analytics.DescriptionSuffixNotSold)
}

func (p PrivacyConfig) GetConsentMessage() string {
	if p.Data.Sold {
		return p.Consent.MessageIfSold
	}
	return p.Consent.Message
}

type ContactConfig struct {
	General    PublicContactConfig `yaml:"general"`
	Abuse      PublicContactConfig `yaml:"abuse"`
	Security   PublicContactConfig `yaml:"security"`
	Admin      PublicContactConfig `yaml:"admin"`
	Postmaster ContactEmailConfig  `yaml:"postmaster"`
	DPO        PublicContactConfig `yaml:"dpo"`
}

type ContactEmailConfig struct {
	Email string `yaml:"email"`
}

func (c ContactConfig) PostmasterRecipient() string {
	if email := strings.TrimSpace(c.Postmaster.Email); email != "" {
		return email
	}
	return strings.TrimSpace(c.Admin.Email)
}

type PagesConfig struct {
	Contact ContactPageConfig `yaml:"contact"`
	Help    HelpPagesConfig   `yaml:"help"`
}

type HelpPagesConfig struct {
	Content any    `yaml:"content"`
	MCP     string `yaml:"mcp"`
}

type BrandingConfig struct {
	Title       string                       `yaml:"title"`
	Tagline     string                       `yaml:"tagline"`
	Description string                       `yaml:"description"`
	Favicon     string                       `yaml:"favicon"`
	Logo        string                       `yaml:"logo"`
	Content     map[string]PageContentConfig `yaml:"content"`
}

type SEOConfig struct {
	Keywords       []string           `yaml:"keywords"`
	Author         string             `yaml:"author"`
	OpenGraphImage string             `yaml:"og_image"`
	TwitterHandle  string             `yaml:"twitter_handle"`
	TitleSeparator string             `yaml:"title_separator"`
	MetaTags       map[string]string  `yaml:"meta_tags"`
	Canonical      string             `yaml:"canonical"`
	NoIndex        bool               `yaml:"noindex"`
	OpenGraph      SEOOpenGraphConfig `yaml:"opengraph"`
	Twitter        SEOTwitterConfig   `yaml:"twitter"`
}

type SEOOpenGraphConfig struct {
	Enabled  bool   `yaml:"enabled"`
	Type     string `yaml:"type"`
	SiteName string `yaml:"site_name"`
}

type SEOTwitterConfig struct {
	Enabled bool   `yaml:"enabled"`
	Card    string `yaml:"card"`
	Creator string `yaml:"creator"`
}

type PageContentConfig struct {
	Format string `yaml:"format"`
	Body   any    `yaml:"body"`
}

type ContactPageConfig struct {
	Enabled          bool                  `yaml:"enabled"`
	Captcha          string                `yaml:"captcha"`
	CaptchaSiteKey   string                `yaml:"captcha_site_key"`
	CaptchaSecretKey string                `yaml:"-"`
	Antispam         ContactAntispamConfig `yaml:"antispam"`
	SuccessMessage   string                `yaml:"success_message"`
}

type ContactAntispamConfig struct {
	Honeypot             bool     `yaml:"honeypot"`
	MinFillSeconds       int      `yaml:"min_fill_seconds"`
	MaxAgeSeconds        int      `yaml:"max_age_seconds"`
	PerIP                int      `yaml:"per_ip"`
	PerEmail             int      `yaml:"per_email"`
	Global               int      `yaml:"global"`
	Window               string   `yaml:"window"`
	MaxLinks             int      `yaml:"max_links"`
	RejectMarkup         bool     `yaml:"reject_markup"`
	BlockedWords         []string `yaml:"blocked_words"`
	BlockedEmailDomains  []string `yaml:"blocked_email_domains"`
	Strikes              int      `yaml:"strikes"`
	BanHours             int      `yaml:"ban_hours"`
	ReviewMinSeconds     int      `yaml:"review_min_seconds"`
	ReviewMaxSeconds     int      `yaml:"review_max_seconds"`
	DuplicateWindowHours int      `yaml:"duplicate_window_hours"`
}

type ServerNotificationsConfig struct {
	WebUI         NotificationWebUIConfig         `yaml:"webui"`
	Email         ServerNotificationEmailConfig   `yaml:"email"`
	DatabaseError DatabaseErrorNotificationConfig `yaml:"database_error"`
	DiskLow       DiskLowNotificationConfig       `yaml:"disk_low"`
}
type ServerNotificationEmailConfig struct {
	SMTP    SMTPConfig                    `yaml:"smtp"`
	From    NotificationEmailFromConfig   `yaml:"from"`
	ReplyTo string                        `yaml:"reply_to"`
	Events  NotificationEmailEventsConfig `yaml:"events"`
	Enabled bool                          `yaml:"-"`
}
type SMTPConfig struct {
	Host      string        `yaml:"host"`
	Port      int           `yaml:"port"`
	Username  string        `yaml:"user"`
	Password  string        `yaml:"-"`
	TLS       string        `yaml:"-"`
	TLSConfig SMTPTLSConfig `yaml:"tls"`
}

func (c SMTPConfig) MarshalYAML() (any, error) {
	type plain SMTPConfig
	value := plain(c)
	if value.TLSConfig.Mode == "" {
		value.TLSConfig.Mode = c.TLS
	}
	return value, nil
}

type SMTPTLSConfig struct {
	Mode string `yaml:"mode"`
}

func (c *SMTPConfig) UnmarshalYAML(node *yaml.Node) error {
	type plain SMTPConfig
	decoded := plain(*c)
	if err := node.Decode(&decoded); err != nil {
		return err
	}
	*c = SMTPConfig(decoded)
	c.TLS = c.TLSConfig.Mode
	return nil
}

type NotificationEmailFromConfig struct {
	Name  string `yaml:"name"`
	Email string `yaml:"address"`
}

type NotificationEmailEventsConfig struct {
	Startup          bool `yaml:"startup"`
	Shutdown         bool `yaml:"shutdown"`
	BackupComplete   bool `yaml:"backup_complete"`
	BackupFailed     bool `yaml:"backup_failed"`
	SSLExpiring      bool `yaml:"ssl_expiring"`
	SSLRenewed       bool `yaml:"ssl_renewed"`
	SSLRenewalFailed bool `yaml:"ssl_renewal_failed"`
	SecurityAlert    bool `yaml:"security_alert"`
	SchedulerError   bool `yaml:"scheduler_error"`
	UpdateAvailable  bool `yaml:"update_available"`
	UpdateInstalled  bool `yaml:"update_installed"`
	UpdateFailed     bool `yaml:"update_failed"`
	UpdateStaged     bool `yaml:"update_staged"`
}

func (events NotificationEmailEventsConfig) MarshalYAML() (any, error) {
	values := make([]string, 0, 13)
	for _, event := range []struct {
		name    string
		enabled bool
	}{
		{"startup", events.Startup},
		{"shutdown", events.Shutdown},
		{"backup_complete", events.BackupComplete},
		{"backup_failed", events.BackupFailed},
		{"ssl_expiring", events.SSLExpiring},
		{"ssl_renewed", events.SSLRenewed},
		{"ssl_renewal_failed", events.SSLRenewalFailed},
		{"security_alert", events.SecurityAlert},
		{"scheduler_error", events.SchedulerError},
		{"update_available", events.UpdateAvailable},
		{"update_installed", events.UpdateInstalled},
		{"update_failed", events.UpdateFailed},
		{"update_staged", events.UpdateStaged},
	} {
		if event.enabled {
			values = append(values, event.name)
		}
	}
	return values, nil
}

func (events *NotificationEmailEventsConfig) UnmarshalYAML(node *yaml.Node) error {
	if node == nil || node.Tag == "!!null" {
		return nil
	}
	if node.Kind != yaml.SequenceNode {
		return errors.New("notify.email.events must be a list")
	}
	*events = NotificationEmailEventsConfig{}
	for _, item := range node.Content {
		if item.Kind != yaml.ScalarNode || item.Tag != "!!str" {
			return errors.New("notify.email.events entries must be strings")
		}
		switch item.Value {
		case "startup":
			events.Startup = true
		case "shutdown":
			events.Shutdown = true
		case "backup_complete":
			events.BackupComplete = true
		case "backup_failed":
			events.BackupFailed = true
		case "ssl_expiring":
			events.SSLExpiring = true
		case "ssl_renewed":
			events.SSLRenewed = true
		case "ssl_renewal_failed":
			events.SSLRenewalFailed = true
		case "security_alert":
			events.SecurityAlert = true
		case "scheduler_error":
			events.SchedulerError = true
		case "update_available":
			events.UpdateAvailable = true
		case "update_installed":
			events.UpdateInstalled = true
		case "update_failed":
			events.UpdateFailed = true
		case "update_staged":
			events.UpdateStaged = true
		case "maintenance_entered", "maintenance_recovered", "ip_blocked":
			continue
		default:
			return fmt.Errorf("notify.email.events contains unknown event %q", item.Value)
		}
	}
	return nil
}

type NotificationWebUIConfig struct {
	Position        string `yaml:"position"`
	Duration        int    `yaml:"duration"`
	WarningDuration int    `yaml:"warning_duration"`
}

type DiskLowNotificationConfig struct {
	Enabled          bool   `yaml:"enabled"`
	ThresholdPercent int    `yaml:"threshold_percent"`
	CheckInterval    string `yaml:"check_interval"`
	Repeat           string `yaml:"repeat"`
}

type DatabaseErrorNotificationConfig struct {
	Enabled       bool   `yaml:"enabled"`
	Failures      int    `yaml:"failures"`
	CheckInterval string `yaml:"check_interval"`
	Repeat        string `yaml:"repeat"`
}

type PublicContactConfig struct {
	Name           string            `yaml:"name"`
	Email          string            `yaml:"email"`
	Webhooks       map[string]string `yaml:"webhooks,omitempty"`
	WebhookSecrets map[string]string `yaml:"-"`
}

type DatabaseConfig struct {
	Driver   string              `yaml:"driver"`
	URL      string              `yaml:"url"`
	Host     string              `yaml:"host"`
	Port     string              `yaml:"port"`
	Name     string              `yaml:"name"`
	Username string              `yaml:"user"`
	Password string              `yaml:"-"`
	Token    string              `yaml:"-"`
	SSLMode  string              `yaml:"-"`
	SSLCa    string              `yaml:"-"`
	SSLCert  string              `yaml:"-"`
	SSLKey   string              `yaml:"-"`
	TLS      DatabaseTLSConfig   `yaml:"tls"`
	Pool     DatabasePoolConfig  `yaml:"pool"`
	Cache    DatabaseCacheConfig `yaml:"-"`
}

type DatabaseTLSConfig struct {
	Mode string `yaml:"mode"`
	CA   string `yaml:"ca"`
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
}

func (c *DatabaseConfig) UnmarshalYAML(node *yaml.Node) error {
	type plain DatabaseConfig
	decoded := plain(*c)
	if err := node.Decode(&decoded); err != nil {
		return err
	}
	*c = DatabaseConfig(decoded)
	c.SSLMode, c.SSLCa, c.SSLCert, c.SSLKey = c.TLS.Mode, c.TLS.CA, c.TLS.Cert, c.TLS.Key
	return nil
}

type DatabaseCacheConfig struct {
	Enabled      bool   `yaml:"enabled"`
	Path         string `yaml:"path"`
	SyncInterval string `yaml:"sync_interval"`
	OfflineMode  bool   `yaml:"offline_mode"`
	MaxAge       string `yaml:"max_age"`
}

type DatabasePoolConfig struct {
	MaxOpen     int    `yaml:"max_open"`
	MaxIdle     int    `yaml:"max_idle"`
	MaxLifetime string `yaml:"max_lifetime"`
	MaxIdleTime string `yaml:"max_idle_time"`
}

type CacheConfig struct {
	Dir           string         `yaml:"dir"`
	Type          string         `yaml:"type"`
	URL           string         `yaml:"url"`
	Host          string         `yaml:"host"`
	Port          int            `yaml:"port"`
	Username      string         `yaml:"user"`
	Password      string         `yaml:"-"`
	Database      int            `yaml:"db"`
	TLS           bool           `yaml:"-"`
	TLSSettings   CacheTLSConfig `yaml:"tls"`
	TLSSkipVerify bool           `yaml:"-"`
	TLSCA         string         `yaml:"-"`
	TLSCert       string         `yaml:"-"`
	TLSKey        string         `yaml:"-"`
	PoolSize      int            `yaml:"pool_size"`
	MinIdle       int            `yaml:"min_idle"`
	Timeout       string         `yaml:"timeout"`
	Prefix        string         `yaml:"key_prefix"`
	TTL           string         `yaml:"ttl"`
}

type CacheTLSConfig struct {
	Mode string `yaml:"mode"`
	CA   string `yaml:"ca"`
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
}

func (c *CacheConfig) UnmarshalYAML(node *yaml.Node) error {
	type plain CacheConfig
	decoded := plain(*c)
	if err := node.Decode(&decoded); err != nil {
		return err
	}
	*c = CacheConfig(decoded)
	c.TLSCA, c.TLSCert, c.TLSKey = c.TLSSettings.CA, c.TLSSettings.Cert, c.TLSSettings.Key
	switch strings.ToLower(strings.TrimSpace(c.TLSSettings.Mode)) {
	case "off":
		c.TLS = false
		c.TLSSkipVerify = false
	case "require":
		c.TLS = true
		c.TLSSkipVerify = true
	case "verify-ca", "verify-full":
		c.TLS = true
		c.TLSSkipVerify = false
		c.TLSCA = c.TLSSettings.CA
	default:
		c.TLS = c.TLSSettings.CA != "" || c.TLSSettings.Cert != "" || c.TLSSettings.Key != ""
		if c.TLSSettings.CA != "" {
			c.TLSSkipVerify = false
		}
	}
	return nil
}

type UpdateConfig struct {
	Branch        string `yaml:"branch"`
	AutoInstall   bool   `yaml:"auto_install"`
	DeferDays     int    `yaml:"defer_days"`
	CLIMinVersion string `yaml:"cli_min_version"`
}

type TrackingConfig struct {
	Type string `yaml:"type"`
	ID   string `yaml:"id"`
	URL  string `yaml:"url"`
}

type TokensConfig struct {
	MaxLinked     int    `yaml:"max_linked"`
	CookieMaxAge  string `yaml:"cookie_max_age"`
	IdlePurgeDays int    `yaml:"idle_purge_days"`
}

func (c TokensConfig) CookieMaxAgeSeconds() int {
	seconds, err := parseTokenCookieMaxAge(c.CookieMaxAge)
	if err != nil {
		return 365 * 24 * 60 * 60
	}
	return seconds
}

type RateLimitConfig struct {
	Read              RateLimitRuleConfig `yaml:"read"`
	Write             RateLimitRuleConfig `yaml:"write"`
	Health            RateLimitRuleConfig `yaml:"health"`
	Strict            RateLimitRuleConfig `yaml:"strict"`
	AuthFailures      RateLimitRuleConfig `yaml:"auth_failures"`
	GlobalBurst       int                 `yaml:"global_burst"`
	MaxBodySize       string              `yaml:"max_body_size"`
	MaxActiveRequests int                 `yaml:"max_active_requests"`
	ReadTimeout       string              `yaml:"read_timeout"`
	WriteTimeout      string              `yaml:"write_timeout"`
	IdleTimeout       string              `yaml:"idle_timeout"`
}

type GeoIPConfig struct {
	Enabled        bool                `yaml:"-"`
	DenyCountries  []string            `yaml:"deny_countries"`
	AllowCountries []string            `yaml:"allow_countries"`
	Presets        map[string][]string `yaml:"presets"`
}

type SchedulerConfig struct {
	Timezone      string                         `yaml:"timezone"`
	CatchUpWindow string                         `yaml:"-"`
	Tasks         map[string]SchedulerTaskConfig `yaml:",inline"`
}

type SchedulerTaskConfig struct {
	Enabled     bool   `yaml:"enabled"`
	Schedule    string `yaml:"schedule"`
	RetryOnFail bool   `yaml:"-"`
	RetryDelay  string `yaml:"-"`
	Timeout     string `yaml:"-"`
}

func (c SchedulerConfig) MarshalYAML() (any, error) {
	node := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	appendSchedulerScalar(node, "timezone", c.Timezone, "!!str")
	for _, task := range []struct {
		id       string
		schedule bool
	}{
		{id: "geoip_update", schedule: true},
		{id: "blocklist_update", schedule: true},
		{id: "cve_update", schedule: true},
		{id: "update_check", schedule: true},
		{id: "public_ip_refresh"},
		{id: "backup_daily", schedule: true},
		{id: "backup_hourly", schedule: true},
	} {
		value, exists := c.Tasks[task.id]
		if !exists {
			continue
		}
		entry := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		appendSchedulerScalar(entry, "enabled", strconv.FormatBool(value.Enabled), "!!bool")
		if task.schedule {
			appendSchedulerScalar(entry, "schedule", value.Schedule, "!!str")
		}
		node.Content = append(node.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: task.id},
			entry,
		)
	}
	return node, nil
}

func appendSchedulerScalar(mapping *yaml.Node, key, value, tag string) {
	mapping.Content = append(mapping.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value},
	)
}

func (c *MetricsConfig) UnmarshalYAML(node *yaml.Node) error {
	fields := metricsConfigFields{
		Root: c.Root, Auth: MetricsAuthConfig{AllowUnauthenticated: c.Auth.AllowUnauthenticated},
		IncludeSystem: c.IncludeSystem, IncludeRuntime: c.IncludeRuntime, Loki: c.Loki,
		DurationBuckets: c.DurationBuckets, SizeBuckets: c.SizeBuckets,
	}
	if err := node.Decode(&fields); err != nil {
		return err
	}
	enabled, err := parseYAMLBool(mappingValue(node, "enabled"), c.Enabled)
	if err != nil {
		return fmt.Errorf("server.metrics.enabled: %w", err)
	}
	c.Enabled = enabled
	rootNode := mappingValue(node, "root")
	rootEnabled, err := parseYAMLBool(mappingValue(rootNode, "enabled"), c.Root.Enabled)
	if err != nil {
		return fmt.Errorf("server.metrics.root.enabled: %w", err)
	}
	allowUnauthenticated, err := parseYAMLBool(mappingValue(node, "allow_unauthenticated"), c.Auth.AllowUnauthenticated)
	if mappingValue(node, "allow_unauthenticated") == nil {
		auth := mappingValue(node, "auth")
		allowUnauthenticated, err = parseYAMLBool(mappingValue(auth, "allow_unauthenticated"), c.Auth.AllowUnauthenticated)
	}
	if err != nil {
		return fmt.Errorf("server.metrics.allow_unauthenticated: %w", err)
	}
	c.Root = fields.Root
	c.Root.Enabled = rootEnabled
	c.Auth.AllowUnauthenticated = allowUnauthenticated
	c.IncludeSystem = fields.IncludeSystem
	c.IncludeRuntime = fields.IncludeRuntime
	c.Loki = fields.Loki
	c.DurationBuckets = fields.DurationBuckets
	c.SizeBuckets = fields.SizeBuckets
	return nil
}

type metricsConfigFields struct {
	Root            MetricsRootConfig `yaml:"root"`
	Auth            MetricsAuthConfig `yaml:"auth"`
	IncludeSystem   bool              `yaml:"include_system"`
	IncludeRuntime  bool              `yaml:"include_runtime"`
	Loki            MetricsLokiConfig `yaml:"loki"`
	DurationBuckets []float64         `yaml:"duration_buckets"`
	SizeBuckets     []float64         `yaml:"size_buckets"`
}

func (c *NotificationsConfig) UnmarshalYAML(node *yaml.Node) error {
	fields := notificationsConfigFields{Announcements: c.Announcements}
	if err := node.Decode(&fields); err != nil {
		return err
	}
	enabled, err := parseYAMLBool(mappingValue(node, "enabled"), c.Enabled)
	if err != nil {
		return fmt.Errorf("web-ui.notifications.enabled: %w", err)
	}
	c.Enabled = enabled
	c.Announcements = fields.Announcements
	return nil
}

type notificationsConfigFields struct {
	Announcements []string `yaml:"announcements"`
}

type RateLimitRuleConfig struct {
	Requests       int `yaml:"requests"`
	Window         int `yaml:"window"`
	PrefixRequests int `yaml:"prefix_requests,omitempty"`
	GlobalRequests int `yaml:"global_requests,omitempty"`
}

type TrustedProxiesConfig struct {
	Trusted  []string `yaml:"trusted"`
	IPHeader string   `yaml:"ip_header"`
}

type MetricsConfig struct {
	Enabled         bool              `yaml:"enabled"`
	Root            MetricsRootConfig `yaml:"root"`
	Auth            MetricsAuthConfig `yaml:"auth"`
	IncludeSystem   bool              `yaml:"include_system"`
	IncludeRuntime  bool              `yaml:"include_runtime"`
	Loki            MetricsLokiConfig `yaml:"loki"`
	DurationBuckets []float64         `yaml:"duration_buckets"`
	SizeBuckets     []float64         `yaml:"size_buckets"`
}

type MetricsRootConfig struct {
	Enabled bool `yaml:"enabled"`
}

type HealthzConfig struct {
	Root HealthzRootConfig `yaml:"root"`
}

type HealthzRootConfig struct {
	Enabled bool `yaml:"enabled"`
}

type MetricsAuthConfig struct {
	AllowUnauthenticated bool              `yaml:"allow_unauthenticated"`
	Tokens               MetricsAuthTokens `yaml:"-"`
}

type MetricsAuthTokens struct {
	Prometheus string `yaml:"prometheus"`
	Grafana    string `yaml:"grafana"`
	Loki       string `yaml:"loki"`
}

type MetricsLokiConfig struct {
	MaxEntries int           `yaml:"max_entries"`
	MaxAge     time.Duration `yaml:"max_age"`
}

type LoggingConfig struct {
	Defaults LoggingDefaultsConfig `yaml:"defaults"`
	Access   AccessLogConfig       `yaml:"access"`
	Server   LogKindConfig         `yaml:"server"`
	Error    LogKindConfig         `yaml:"error"`
	Audit    AuditLogConfig        `yaml:"audit"`
	Security LogKindConfig         `yaml:"security"`
	Debug    DebugLogConfig        `yaml:"debug"`
	Level    string                `yaml:"level"`
}

type LoggingDefaultsConfig struct {
	Custom string `yaml:"custom"`
	Rotate string `yaml:"rotate"`
	Keep   string `yaml:"keep"`
}

type AccessLogConfig struct {
	Filename string `yaml:"filename"`
	Format   string `yaml:"format"`
	Rotate   string `yaml:"rotate"`
	Keep     string `yaml:"keep"`
}

type LogKindConfig struct {
	Filename string `yaml:"filename"`
	Format   string `yaml:"format"`
	Rotate   string `yaml:"rotate"`
	Keep     string `yaml:"keep"`
}

type DebugLogConfig struct {
	LogKindConfig `yaml:",inline"`
	Enabled       bool `yaml:"enabled"`
}

type AuditLogConfig struct {
	Enabled          bool             `yaml:"enabled"`
	Filename         string           `yaml:"filename"`
	Format           string           `yaml:"format"`
	Rotate           string           `yaml:"rotate"`
	Keep             string           `yaml:"keep"`
	Compress         bool             `yaml:"compress"`
	Group            string           `yaml:"group"`
	TokenUsage       bool             `yaml:"token_usage"`
	Events           AuditEventConfig `yaml:"events"`
	IncludeUserAgent bool             `yaml:"include_user_agent"`
}

type AuditEventConfig struct {
	Configuration bool `yaml:"configuration"`
	Security      bool `yaml:"security"`
	Backup        bool `yaml:"backup"`
	Server        bool `yaml:"server"`
}

type WebUIConfig struct {
	Theme         string              `yaml:"theme"`
	Accent        string              `yaml:"-"`
	Notifications NotificationsConfig `yaml:"notifications"`
}

type NotificationsConfig struct {
	Enabled       bool     `yaml:"enabled"`
	Announcements []string `yaml:"announcements"`
}

type WebRobotsConfig struct {
	Allow []string `yaml:"allow"`
	Deny  []string `yaml:"deny"`
}

func randomizedSchedulerSchedule(weekly bool) string {
	schedule, err := generateRandomizedSchedulerSchedule(weekly)
	if err != nil {
		return ""
	}
	return schedule
}

func generateRandomizedSchedulerSchedule(weekly bool) (string, error) {
	minuteOfWindow, err := rand.Int(rand.Reader, big.NewInt(180))
	if err != nil {
		return "", err
	}
	minute := minuteOfWindow.Int64() % 60
	hour := int64(3) + minuteOfWindow.Int64()/60
	weekday := "*"
	if weekly {
		weekday = "0"
	}
	return fmt.Sprintf("%d %d * * %s", minute, hour, weekday), nil
}

func defaultSchedulerConfig() SchedulerConfig {
	config := SchedulerConfig{
		Timezone: "America/New_York", CatchUpWindow: "1h",
		Tasks: map[string]SchedulerTaskConfig{
			"ssl_renewal":         {Enabled: true, Schedule: "0 3 * * *"},
			"geoip_update":        {Enabled: true, Schedule: randomizedSchedulerSchedule(true)},
			"blocklist_update":    {Enabled: true, Schedule: randomizedSchedulerSchedule(false), RetryOnFail: true, RetryDelay: "1h"},
			"security_cleanup":    {Enabled: true, Schedule: "30 3 * * *"},
			"cve_update":          {Enabled: true, Schedule: randomizedSchedulerSchedule(false), RetryOnFail: true, RetryDelay: "5m"},
			"cookie_key_rotation": {Enabled: true, Schedule: "20 3 * * *"},
			"update_check":        {Enabled: true, Schedule: randomizedSchedulerSchedule(false)},
			"public_ip_refresh":   {Enabled: true, Schedule: "@every 12h"},
			"ip_block_cleanup":    {Enabled: true, Schedule: "@every 1m"},
			"token_cleanup":       {Enabled: true, Schedule: "@every 15m"},
			"log_rotation":        {Enabled: true, Schedule: "0 0 * * *"},
			"backup_daily":        {Enabled: true, Schedule: "0 2 * * *"},
			"backup_hourly":       {Enabled: false, Schedule: "@hourly"},
			"disk_check":          {Enabled: true, Schedule: "@every 5m"},
			"database_check":      {Enabled: true, Schedule: "@every 1m"},
			"keyserver_retry":     {Enabled: true, Schedule: "@every 15m"},
			"healthcheck_self":    {Enabled: true, Schedule: "@every 5m"},
			"health_probe":        {Enabled: true, Schedule: "@every 30s"},
			"tor_health":          {Enabled: true, Schedule: "@every 10m"},
			"i2p_health":          {Enabled: true, Schedule: "@every 10m"},
		},
	}
	location, err := time.LoadLocation(config.Timezone)
	if err != nil {
		location = time.Local
	}
	for id, task := range config.Tasks {
		task.Timeout = schedulerTaskDefaultTimeout(task.Schedule, location)
		config.Tasks[id] = task
	}
	return config
}

func defaultPrivacyConfig() PrivacyConfig {
	return PrivacyConfig{
		Data: PrivacyDataConfig{
			Sold: false, StoredOnServer: true,
			Sharing: []PrivacySharingConfig{
				{Condition: "analytics", When: "Tracking configured (server.tracking.type set) AND user consents", Data: "Anonymized: page views, browser type, country"},
				{Condition: "email", When: "SMTP configured for sending emails", Data: "Email address, message content"},
				{Condition: "user_initiated", When: "User explicitly shares content (social buttons, exports)", Data: "Whatever user chooses to share"},
			},
		},
		Consent: PrivacyConsentConfig{
			ShowUntilAcknowledged: true,
			PolicyVersion:         "1",
			Message:               "In accordance with the EU GDPR law this message is being displayed. We use cookies for essential site functionality and, with your consent, for preferences and analytics. Your data is stored on our servers and is never sold.",
			MessageIfSold:         "In accordance with the EU GDPR law this message is being displayed. We use cookies for essential site functionality and, with your consent, for preferences and analytics. Your data may be shared with or sold to third parties as described in our Privacy Policy.",
			Policy:                PrivacyConsentPolicyConfig{URL: "/server/privacy", Text: "Privacy Policy"},
			Buttons:               PrivacyConsentButtonsConfig{Decline: "Decline", Accept: "I Agree"},
			Position:              "bottom", ShowPreferences: true, PreferencesText: "Manage Preferences",
		},
		Cookies: PrivacyCookiesConfig{
			Essential:   PrivacyCookieConfig{Enabled: true, Description: "Required for the site to function. Includes security tokens (CSRF) and site preferences. These cookies are strictly necessary and cannot be disabled."},
			Preferences: PrivacyCookieConfig{Enabled: true, Description: "Remember your settings such as theme (dark/light), language, and UI preferences. Disabling will reset to defaults on each visit."},
			Analytics:   PrivacyCookieConfig{Enabled: true, Description: "Help us understand how visitors use our site to improve the experience.", DescriptionSuffixNotSold: "Analytics data is anonymized and never sold.", DescriptionSuffixSold: "Analytics data may be shared with third parties."},
		},
		Retention: PrivacyRetentionConfig{
			Period:          "Resources you create are kept until they expire or you delete them with your owner token. Preferences are stored only in cookies in your browser. Operational logs are kept for up to 30 days. Anonymized analytics data may be retained for up to 12 months.",
			ExportAvailable: true, DeletionAvailable: true,
		},
		ThirdParty: PrivacyThirdPartyConfig{Services: []PrivacyThirdPartyService{}},
	}
}

func DefaultMCPHelpProjectContent() string {
	return "## Country data tools\nUse `getCountries` to list and filter country records, `getCountriesCode` to look up an ISO alpha-2, alpha-3, or numeric code, and `getCountriesSearch` to search supported fields. Use `getCoordinates` or `postCoordinates` to find the nearest country, `getNearby` to find country centroids within a radius, and `getStats` or `getCount` for dataset summaries. Follow each tool's OpenAPI input schema and pagination or radius limits.\n\n## Example prompts\n- Find countries in South America that use the peso.\n- Which country is nearest latitude 40.7 and longitude -74.0? Include its distance.\n- List the countries that border Japan and show their ISO codes.\n\nThis server exposes tools only; it has no MCP resources or prompts."
}

func DefaultConfig() *Config {
	return &Config{
		Lang: "auto",
		Data: DataConfig{
			CVE:   CVEDataConfig{Source: "https://nvd.nist.gov/feeds/json/cve/2.0"},
			Trivy: TrivyDataConfig{Source: "ghcr.io/aquasecurity/trivy-db:2"},
		},
		CLI: CLIConfig{BinaryDownload: CLIBinaryDownloadConfig{Dir: "{data_dir}/cli", RequireAuth: false}},
		Limit: RateLimitConfig{
			Read:         RateLimitRuleConfig{Requests: 120, Window: 60},
			Write:        RateLimitRuleConfig{Requests: 10, Window: 60},
			Health:       RateLimitRuleConfig{Requests: 120, Window: 60},
			Strict:       RateLimitRuleConfig{Requests: 10, Window: 900},
			AuthFailures: RateLimitRuleConfig{Requests: 5, Window: 900, PrefixRequests: 20, GlobalRequests: 1000},
			GlobalBurst:  240, MaxBodySize: "10MB", MaxActiveRequests: defaultMaxActiveRequests(),
			ReadTimeout: "30s", WriteTimeout: "30s", IdleTimeout: "120s",
		},
		Web: WebConfig{
			CORS:    CORSConfig{AllowedOrigins: []string{"*"}},
			HSTS:    HSTSConfig{Enabled: true, MaxAgeSeconds: 63072000, IncludeSubdomains: true, Preload: true},
			Reports: ReportsConfig{RateLimitPerMinute: 60, RateLimitPerIPBurst: 10},
			CSP:     CSPConfig{Enabled: true, Mode: "enforce", ReportsEnabled: true, ReportsSampleRate: 1},
			Headers: WebHeadersConfig{COOP: "unsafe-none", COEP: "unsafe-none", CORP: "cross-origin", OriginAgentCluster: true, CrossDomainPolicies: "none", HonorSecGPC: true, SecFetchValidation: true, ServerTimingInDebugOnly: true, NEL: NELConfig{Enabled: true, MaxAgeSeconds: 2592000, IncludeSubdomains: true, SampleRate: 1}, ClearSiteData: ClearSiteDataConfig{
				OnTokenRevocation: true, OnConsentWithdrawal: true,
			}},
			Announcements: WebAnnouncementsConfig{Enabled: true, Messages: []AnnouncementConfig{}},
			LLMS:          WebLLMSConfig{IncludeEndpoints: true, CustomSections: []string{}},
			Security:      WebDisclosureConfig{Keyservers: []string{}},
		},
		Server: ServerSettingsConfig{
			SpecVersion: EffectiveSpecVersion(),
			Contact: ContactConfig{
				Admin:      PublicContactConfig{Email: "webmaster@localhost"},
				Security:   PublicContactConfig{Email: "security@localhost"},
				Abuse:      PublicContactConfig{Email: "abuse@localhost"},
				Postmaster: ContactEmailConfig{Email: "postmaster@localhost"},
			},
			Port:    "8080",
			BaseURL: "/",
			Cache:   CacheConfig{Dir: "{cache_dir}", Type: "memory", Host: "localhost", Port: 6379, TLSSkipVerify: true, PoolSize: 10, MinIdle: 2, Timeout: "5s", Prefix: "countries:", TTL: "1h"},
			Maintenance: MaintenanceConfig{
				SelfHealing: SelfHealingConfig{RetryInterval: "30s", MaxAttempts: 0},
				Notify:      MaintenanceNotifyConfig{OnEnter: true, OnExit: true},
			},
			Debug:    DebugConfig{Pprof: true, LogQueries: true, LogCache: true, MaxBodyLogSize: "10KB", BlockProfileRate: 1, MutexProfileFraction: 1, RuntimeEndpoints: true},
			PIDFile:  true,
			Database: DatabaseConfig{Driver: "sqlite", Pool: DatabasePoolConfig{MaxOpen: 25, MaxIdle: 5, MaxLifetime: "5m", MaxIdleTime: "1m"}, Cache: DatabaseCacheConfig{Enabled: false, Path: "{data_dir}/db/cache.db", SyncInterval: "30s", OfflineMode: true, MaxAge: "1h"}},
			FQDN:     "localhost",
			SSL: SSLConfig{MinVersion: "TLS1.2", LetsEncrypt: LetsEncryptSettings{
				Challenge: "http-01", DNSCredentials: map[string]string{},
			}},
			Tor: TorConfig{Enabled: true, MaxCircuits: 32, StartupTimeout: 60, CircuitTimeout: 60, BootstrapTimeout: 180, SafeLogging: true, MaxStreamsPerCircuit: 100, CloseCircuitOnStreamLimit: true, BandwidthRate: "1 MB", BandwidthBurst: "2 MB", MaxMonthlyBandwidth: "100 GB", NumIntroPoints: 3, VirtualPort: 80},
			I2P: I2PConfig{Enabled: runningInContainer(), VirtualPort: 80, InboundLength: 3, OutboundLength: 3, InboundQuantity: 5, OutboundQuantity: 5, SignatureType: 7},
			Security: ServerSecurityConfig{
				Blocklists: BlocklistsConfig{Enabled: true, ExtraSources: []BlocklistSourceConfig{}},
				Reports:    SecurityReportsConfig{RetentionDays: 365},
			},
			Backup:  BackupConfig{Retention: BackupRetentionConfig{MaxBackups: 1, MaxTotalSize: "10%"}},
			Restore: RestoreConfig{MaxArchiveSize: "20GB", MaxExpandedSize: "50GB", MaxFiles: 1000000, MaxPathLength: 4096},
			Pages: PagesConfig{
				Contact: ContactPageConfig{Enabled: true, Captcha: "simple", Antispam: ContactAntispamConfig{Honeypot: true, MinFillSeconds: 3, MaxAgeSeconds: 43200, PerIP: 5, PerEmail: 3, Global: 60, Window: "1h", MaxLinks: 10, RejectMarkup: true, BlockedWords: []string{}, BlockedEmailDomains: []string{}, Strikes: 3, BanHours: 24, ReviewMinSeconds: 2, ReviewMaxSeconds: 900, DuplicateWindowHours: 24}, SuccessMessage: "Thank you for your report."},
				Help:    HelpPagesConfig{Content: "", MCP: DefaultMCPHelpProjectContent()},
			},
			Address:        "::",
			TrustedProxies: TrustedProxiesConfig{Trusted: []string{}, IPHeader: "auto"},
			Mode:           "production",
			I18N:           I18NConfig{DefaultLanguage: "en", AvailableLanguages: i18n.Languages()},
			Notifications: ServerNotificationsConfig{
				WebUI:         NotificationWebUIConfig{Position: "top-right", Duration: 3, WarningDuration: 5},
				Email:         ServerNotificationEmailConfig{SMTP: SMTPConfig{Port: 587, TLS: "auto"}, Events: NotificationEmailEventsConfig{BackupFailed: true, SSLExpiring: true, SSLRenewalFailed: true, SecurityAlert: true, SchedulerError: true, UpdateInstalled: true, UpdateFailed: true, UpdateStaged: true}},
				DatabaseError: DatabaseErrorNotificationConfig{Enabled: true, Failures: 3, CheckInterval: "1m", Repeat: "24h"},
				DiskLow:       DiskLowNotificationConfig{Enabled: true, ThresholdPercent: 85, CheckInterval: "5m", Repeat: "24h"},
			},
			Tokens:   TokensConfig{MaxLinked: 25, CookieMaxAge: "1y", IdlePurgeDays: 0},
			Privacy:  defaultPrivacyConfig(),
			Branding: BrandingConfig{Title: "Countries API", Tagline: "Country reference data for applications and developers", Description: "A full-stack country reference service with 249 country records, REST, GraphQL and a web interface.", Content: map[string]PageContentConfig{}},
			SEO:      SEOConfig{TitleSeparator: " - ", MetaTags: map[string]string{}, OpenGraph: SEOOpenGraphConfig{Enabled: true, Type: "website"}, Twitter: SEOTwitterConfig{Enabled: true, Card: "summary_large_image"}},
			Update:   UpdateConfig{Branch: "stable"},
			Metrics: MetricsConfig{
				Enabled:         true,
				Root:            MetricsRootConfig{Enabled: true},
				IncludeSystem:   true,
				IncludeRuntime:  true,
				Loki:            MetricsLokiConfig{MaxEntries: 1000, MaxAge: time.Hour},
				DurationBuckets: []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
				SizeBuckets:     []float64{100, 1000, 10000, 100000, 1000000, 10000000},
			},
			Healthz:   HealthzConfig{Root: HealthzRootConfig{Enabled: false}},
			GeoIP:     GeoIPConfig{Enabled: true, DenyCountries: []string{}, AllowCountries: []string{}, Presets: map[string][]string{}},
			Scheduler: defaultSchedulerConfig(),
			Logging: LoggingConfig{
				Defaults: LoggingDefaultsConfig{Rotate: "weekly,50MB", Keep: "none"},
				Access:   AccessLogConfig{Filename: "access.log", Format: "apache", Rotate: "monthly"},
				Server:   LogKindConfig{Filename: "server.log", Format: "text"},
				Error:    LogKindConfig{Filename: "error.log", Format: "text"},
				Audit: AuditLogConfig{
					Enabled: true, Filename: "audit.log", Format: "json", Rotate: "daily",
					Group:            "",
					Events:           AuditEventConfig{Configuration: true, Security: true, Backup: true, Server: true},
					IncludeUserAgent: true,
				},
				Security: LogKindConfig{Filename: "security.log", Format: "fail2ban"},
				Debug:    DebugLogConfig{LogKindConfig: LogKindConfig{Filename: "debug.log", Format: "text"}},
				Level:    "",
			},
		},
		WebUI: WebUIConfig{
			Theme: "dark",
			Notifications: NotificationsConfig{
				Enabled:       true,
				Announcements: []string{},
			},
		},
		WebRobots: WebRobotsConfig{
			Allow: []string{"/", "/api"},
			Deny:  []string{"/debug"},
		},
	}
}

// Sanitized returns a copy of the active configuration with secret values and
// credentials embedded in database or cache URLs redacted for diagnostics.
func (cfg *Config) Sanitized() *Config {
	if cfg == nil {
		return nil
	}
	copy := *cfg
	copy.Data = cfg.Data
	copy.Server = cfg.Server
	copy.Server.Token = "[redacted]"
	copy.Server.Database = cfg.Server.Database
	copy.Server.Database.URL = RedactConnectionURL(cfg.Server.Database.URL)
	copy.Server.Database.Password = "[redacted]"
	copy.Server.Database.Token = "[redacted]"
	copy.Server.Cache = cfg.Server.Cache
	copy.Server.Cache.URL = RedactConnectionURL(cfg.Server.Cache.URL)
	copy.Server.Cache.Password = "[redacted]"
	copy.Server.Cache.TLSKey = "[redacted]"
	copy.Server.Backup = cfg.Server.Backup
	copy.Server.Backup.Password = "[redacted]"
	copy.Server.Security = cfg.Server.Security
	copy.Server.Security.EncryptionKey = "[redacted]"
	copy.Server.SSL = cfg.Server.SSL
	copy.Server.SSL.Key = "[redacted]"
	copy.Server.SSL.LetsEncrypt = cfg.Server.SSL.LetsEncrypt
	copy.Server.SSL.LetsEncrypt.DNSCredentials = redactStringMap(cfg.Server.SSL.LetsEncrypt.DNSCredentials)
	copy.Server.Pages = cfg.Server.Pages
	copy.Server.Pages.Contact.CaptchaSecretKey = "[redacted]"
	copy.Server.Notifications = cfg.Server.Notifications
	copy.Server.Notifications.Email.SMTP.Password = "[redacted]"
	copy.Server.Metrics = cfg.Server.Metrics
	copy.Server.Metrics.Auth.Tokens = MetricsAuthTokens{Prometheus: "[redacted]", Grafana: "[redacted]", Loki: "[redacted]"}
	copy.Server.Contact = cfg.Server.Contact
	copy.Server.Contact.General = sanitizePublicContact(cfg.Server.Contact.General)
	copy.Server.Contact.Abuse = sanitizePublicContact(cfg.Server.Contact.Abuse)
	copy.Server.Contact.Security = sanitizePublicContact(cfg.Server.Contact.Security)
	copy.Server.Contact.Admin = sanitizePublicContact(cfg.Server.Contact.Admin)
	copy.Server.Contact.DPO = sanitizePublicContact(cfg.Server.Contact.DPO)
	return &copy
}

func sanitizePublicContact(contact PublicContactConfig) PublicContactConfig {
	secrets := make(map[string]string, len(contact.WebhookSecrets))
	for key := range contact.WebhookSecrets {
		secrets[key] = "[redacted]"
	}
	contact.WebhookSecrets = secrets
	webhooks := make(map[string]string, len(contact.Webhooks))
	for transport, value := range contact.Webhooks {
		if strings.HasSuffix(transport, "_secret") {
			delete(webhooks, transport)
			continue
		}
		webhooks[transport] = RedactConnectionURL(value)
	}
	contact.Webhooks = webhooks
	return contact
}

func applyContactMailboxDefaults(cfg *Config) {
	if cfg == nil {
		return
	}
	fqdn := strings.TrimSpace(cfg.Server.FQDN)
	defaultEmail := func(localPart, current string, emptyUsesDefault bool) string {
		if !emptyUsesDefault && current == "" {
			return current
		}
		if current != "" && current != localPart+"@localhost" {
			return current
		}
		if fqdn == "" {
			return ""
		}
		candidate := localPart + "@" + fqdn
		parsed, err := mail.ParseAddress(candidate)
		if err != nil || parsed.Address != candidate {
			return ""
		}
		return candidate
	}
	cfg.Server.Contact.Admin.Email = defaultEmail("webmaster", cfg.Server.Contact.Admin.Email, true)
	cfg.Server.Contact.Security.Email = defaultEmail("security", cfg.Server.Contact.Security.Email, false)
	cfg.Server.Contact.Abuse.Email = defaultEmail("abuse", cfg.Server.Contact.Abuse.Email, false)
	cfg.Server.Contact.Postmaster.Email = defaultEmail("postmaster", cfg.Server.Contact.Postmaster.Email, false)
}

func redactStringMap(values map[string]string) map[string]string {
	if values == nil {
		return nil
	}
	redacted := make(map[string]string, len(values))
	for key := range values {
		redacted[key] = "[redacted]"
	}
	return redacted
}

// RedactConnectionURL keeps URL structure visible while hiding credentials in
// userinfo and common credential query parameters. Invalid input is omitted.
func RedactConnectionURL(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return raw
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "[redacted]"
	}
	if parsed.User != nil {
		username := parsed.User.Username()
		password, hasPassword := parsed.User.Password()
		if hasPassword && username != "" {
			parsed.User = url.UserPassword(username, "[redacted]")
		} else if hasPassword || username != "" || password != "" {
			parsed.User = url.UserPassword("", "[redacted]")
		}
	}
	query := parsed.Query()
	for name := range query {
		if isConnectionSecretKey(name) {
			query.Set(name, "[redacted]")
		}
	}
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func isConnectionSecretKey(name string) bool {
	switch strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(name, "-", "_"), " ", "_")) {
	case "auth_token", "authtoken", "token", "password", "pwd", "secret", "api_key", "apikey", "access_token", "refresh_token", "jwt":
		return true
	default:
		return false
	}
}

func LoadConfigFromFile(path string) (*Config, error) {
	loadPath := path

	cfg := DefaultConfig()
	cfg.ConfigDir = filepath.Dir(path)
	firstRun := false
	if _, err := os.Stat(loadPath); os.IsNotExist(err) {
		firstRun = true
		// Select a stable first-run listener before persisting the config.
		cfg.Server.Port, err = firstRunServerPort()
		if err != nil {
			return cfg, fmt.Errorf("select default server port: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return cfg, fmt.Errorf("create configuration directory: %w", err)
		}
		if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
			return cfg, fmt.Errorf("secure configuration directory: %w", err)
		}
		if err := Save(path, cfg); err != nil {
			return cfg, fmt.Errorf("create default configuration: %w", err)
		}
	} else if err != nil {
		log.Printf("WARN: cannot inspect server configuration %s: %v", path, err)
	}
	defaultNode, err := configYAMLNode(cfg)
	if err != nil {
		return cfg, fmt.Errorf("encode default configuration: %w", err)
	}
	configSchema := normalizeYAMLConfigSource(defaultNode)
	for _, key := range []string{
		"output.color", "output.emoji", "server.token",
		"server.security.encryption_key", "server.security.encryption_key_version",
		"server.notifications.email.smtp.password",
		"server.database.password", "server.database.token", "server.cache.password",
		"server.backup.encryption_password", "server.pages.contact.captcha_secret_key",
		"server.metrics.auth.tokens.prometheus", "server.metrics.auth.tokens.grafana", "server.metrics.auth.tokens.loki",
	} {
		setYAMLConfigPath(configSchema, key, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: ""})
	}
	mergedNode := normalizeYAMLConfigSource(defaultNode)
	sources, discoveryIssues := readYAMLConfigSources(loadPath)
	readOnlySecretFallback := collectReadOnlySecretFallback(sources)
	portConfigured := false
	cspModeExplicit := false
	for _, issue := range discoveryIssues {
		log.Printf("WARN: %s", issue.Error())
	}
	for _, source := range sources {
		sourceNode := source.Node
		if source.Err != nil {
			if sourceNode != nil {
				log.Printf("WARN: ignoring invalid configuration source %s and using its last good copy: %v", source.Path, source.Err)
			} else {
				log.Printf("WARN: ignoring invalid configuration source %s: %v", source.Path, source.Err)
				continue
			}
		}
		if sourceNode == nil {
			continue
		}
		if source.Err == nil {
			sourceNode = pruneConfigSource(source.Path, sourceNode, configSchema, source.ReadOnly)
		} else {
			sourceNode = normalizeYAMLConfigSource(sourceNode)
		}
		if filepath.Base(source.Path) == "secrets.yml" {
			for _, key := range filterSecretConfigSource(sourceNode) {
				log.Printf("WARN: %s: non-secret configuration key %s is ignored in secrets.yml", source.Path, key)
			}
		} else if !source.ReadOnly {
			for _, key := range removeSecretConfigSource(sourceNode) {
				log.Printf("WARN: %s: credential %s is ignored outside secrets.yml", source.Path, key)
			}
		}
		if hasYAMLConfigPath(sourceNode, "web", "csp", "mode") {
			cspModeExplicit = true
		}
		serverSource := yamlConfigMappingValues(sourceNode)["server"]
		portSource := yamlConfigMappingValues(serverSource)["port"]
		if portSource != nil && portSource.Tag != "!!null" && strings.TrimSpace(portSource.Value) != "" {
			portConfigured = true
		}
		candidate := cloneYAMLConfigNode(mergedNode)
		for _, issue := range mergeYAMLConfigNodes(candidate, mergedNode, sourceNode, source.Path) {
			log.Printf("WARN: %s", issue.Error())
		}
		sanitizeInvalidRateLimitValues(candidate, mergedNode, sourceNode, source.Path)
		candidateData, marshalErr := yaml.Marshal(candidate)
		if marshalErr != nil {
			log.Printf("WARN: ignoring configuration source %s: %v", source.Path, marshalErr)
			continue
		}
		validated := DefaultConfig()
		unmarshalErr := unmarshalConfigYAML(candidateData, validated)
		for unmarshalErr != nil {
			keyPath := configErrorPath(unmarshalErr)
			if keyPath == "" {
				log.Printf("WARN: ignoring invalid configuration source %s: %v", source.Path, unmarshalErr)
				candidate = cloneYAMLConfigNode(mergedNode)
				break
			}
			pathParts := strings.Split(keyPath, ".")
			line := yamlConfigLineAtPath(sourceNode, pathParts)
			resetYAMLConfigPath(candidate, mergedNode, pathParts)
			log.Printf("WARN: %s:%d: %s has an invalid value; using the lower configuration layer", source.Path, line, keyPath)
			candidateData, marshalErr = yaml.Marshal(candidate)
			if marshalErr != nil {
				log.Printf("WARN: ignoring configuration source %s: %v", source.Path, marshalErr)
				candidate = cloneYAMLConfigNode(mergedNode)
				break
			}
			validated = DefaultConfig()
			unmarshalErr = unmarshalConfigYAML(candidateData, validated)
		}
		if source.Err == nil && unmarshalErr == nil {
			rememberYAMLConfigSource(source.Path, source.Node)
		}
		mergedNode = candidate
		log.Printf("INFO: loaded configuration source %s", source.Path)
	}

	data, err := yaml.Marshal(mergedNode)
	if err != nil {
		return cfg, fmt.Errorf("encode merged configuration: %w", err)
	}
	if err := unmarshalConfigYAML(data, cfg); err != nil {
		log.Printf("WARN: merged configuration is invalid; using built-in defaults: %v", err)
		cfg = DefaultConfig()
		cfg.ConfigDir = filepath.Dir(path)
	}
	applyContactMailboxDefaults(cfg)
	cfg.Web.CSP.ModeExplicit = cspModeExplicit
	if !portConfigured {
		cfg.Server.Port, err = firstRunServerPort()
		if err != nil {
			return cfg, fmt.Errorf("select default server port: %w", err)
		}
		if err := persistServerPort(loadPath, cfg.Server.Port); err != nil {
			log.Printf("WARN: cannot persist generated server port in %s: %v", loadPath, err)
		}
	}
	if strings.TrimSpace(cfg.Server.Port) == "" {
		cfg.Server.Port, err = firstRunServerPort()
		if err != nil {
			return cfg, fmt.Errorf("select default server port: %w", err)
		}
		if err := persistServerPort(loadPath, cfg.Server.Port); err != nil {
			log.Printf("WARN: cannot persist generated server port in %s: %v", loadPath, err)
		}
	}
	if firstRun {
		if err := seedFirstRunEnvironment(path, cfg); err != nil {
			log.Printf("WARN: unable to save first-run application environment values: %v", err)
		}
		if err := seedConnectionEnvironment(path, cfg, true); err != nil {
			log.Printf("WARN: unable to save first-run database/cache environment values")
		}
	}
	if err := loadSecretSettingsWithFallback(loadPath, cfg, readOnlySecretFallback); err != nil {
		log.Printf("WARN: cannot load secrets from %s: %v", filepath.Join(filepath.Dir(path), "secrets.yml"), err)
	}
	if firstRun {
		seedSMTPEnvironment(loadPath, cfg)
	}
	if !firstRun {
		if err := seedConnectionEnvironment(path, cfg, false); err != nil {
			log.Printf("WARN: unable to apply database/cache environment policy")
		}
	}
	normalizeDatabaseTLSPaths(cfg)
	for name, entry := range cfg.Server.Branding.Content {
		if contentErr := validateBrandingContent(name, entry); contentErr != nil {
			log.Printf("WARN: ignoring invalid server.branding.content.%s: %v", name, contentErr)
			delete(cfg.Server.Branding.Content, name)
		}
	}
	validateRuntimeDataConfig(cfg)
	validateRateLimitConfig(cfg)
	validateTrustedProxiesConfig(cfg)
	validateOverlayConfig(cfg)
	validateTokensConfig(cfg)
	validateUpdateConfig(cfg)
	validateGeoIPConfig(cfg)
	validateMaintenanceConfig(cfg)
	if err := ValidateTracking(&cfg.Server.Tracking); err != nil {
		log.Printf("WARN: invalid server.tracking configuration; using defaults: %v", err)
		cfg.Server.Tracking = DefaultConfig().Server.Tracking
	}
	if err := validateSecurityConfig(cfg); err != nil {
		log.Printf("WARN: invalid server.security configuration; using default allowlist: %v", err)
		cfg.Server.Security.Allowlist = DefaultConfig().Server.Security.Allowlist
	}
	validateSchedulerConfig(cfg)
	validateI18NConfig(cfg)
	if err := validateNotificationConfig(cfg); err != nil {
		log.Printf("WARN: invalid server.notifications configuration; resetting invalid values: %v", err)
		resetInvalidNotificationConfig(cfg, err)
		if retryErr := validateNotificationConfig(cfg); retryErr != nil {
			log.Printf("WARN: invalid server.notifications configuration after reset; using defaults: %v", retryErr)
			defaults := DefaultConfig().Server.Notifications
			defaults.Email.SMTP.Password = cfg.Server.Notifications.Email.SMTP.Password
			cfg.Server.Notifications = defaults
		}
	}
	if err := validateAnnouncementsConfig(cfg); err != nil {
		log.Printf("WARN: invalid web.announcements configuration; using defaults: %v", err)
		cfg.Web.Announcements = DefaultConfig().Web.Announcements
	}
	if err := validateContactConfig(cfg); err != nil {
		log.Printf("WARN: invalid server.pages.contact CAPTCHA configuration; using defaults: %v", err)
		defaults := DefaultConfig().Server.Pages.Contact
		cfg.Server.Pages.Contact.Captcha = defaults.Captcha
		cfg.Server.Pages.Contact.CaptchaSiteKey = defaults.CaptchaSiteKey
		cfg.Server.Pages.Contact.CaptchaSecretKey = defaults.CaptchaSecretKey
	}
	applyOutputEnvironment(cfg)
	return cfg, nil
}

func applyOutputEnvironment(cfg *Config) {
	if cfg.Output.ColorSource == "" {
		if cfg.Output.FileColorSet {
			cfg.Output.ColorSource = "file"
		} else {
			cfg.Output.ColorSource = "default"
		}
	}
	if cfg.Output.EmojiSource == "" {
		if cfg.Output.FileEmojiSet {
			cfg.Output.EmojiSource = "file"
		} else {
			cfg.Output.EmojiSource = "default"
		}
	}
	if raw, present := os.LookupEnv("COUNTRIES_OUTPUT_COLOR"); present && strings.TrimSpace(raw) != "" {
		if strings.EqualFold(strings.TrimSpace(raw), "auto") {
			cfg.Output.Color = false
			cfg.Output.ColorSet = false
			cfg.Output.ColorSource = "COUNTRIES_OUTPUT_COLOR"
		} else if parsed, err := ParseBool(raw, cfg.Output.Color); err != nil {
			log.Print("WARN: invalid COUNTRIES_OUTPUT_COLOR; using the configured output setting")
		} else {
			cfg.Output.Color = parsed
			cfg.Output.ColorSet = true
			cfg.Output.ColorSource = "COUNTRIES_OUTPUT_COLOR"
		}
	}
	if raw, present := os.LookupEnv("COUNTRIES_OUTPUT_EMOJI"); present && strings.TrimSpace(raw) != "" {
		if parsed, err := ParseBool(raw, cfg.Output.Emoji); err != nil {
			log.Print("WARN: invalid COUNTRIES_OUTPUT_EMOJI; using the configured output setting")
		} else {
			cfg.Output.Emoji = parsed
			cfg.Output.EmojiSet = true
			cfg.Output.EmojiSource = "COUNTRIES_OUTPUT_EMOJI"
		}
	}
}

func hasYAMLConfigPath(node *yaml.Node, keys ...string) bool {
	for _, key := range keys {
		node = mappingValue(node, key)
		if node == nil {
			return false
		}
	}
	return node.Tag != "!!null"
}

func validateMaintenanceConfig(cfg *Config) {
	maintenance := &cfg.Server.Maintenance.SelfHealing
	if maintenance.MaxAttempts < 0 {
		log.Printf("WARN: invalid server.maintenance.self_healing.max_attempts; using 0")
		maintenance.MaxAttempts = 0
	}
	if duration, err := time.ParseDuration(maintenance.RetryInterval); err != nil || duration <= 0 {
		log.Printf("WARN: invalid server.maintenance.self_healing.retry_interval; using 30s")
		maintenance.RetryInterval = "30s"
	}
}

var yamlConfigSourceCache = struct {
	sync.RWMutex
	sources map[string]*yaml.Node
}{sources: make(map[string]*yaml.Node)}

func rememberYAMLConfigSource(path string, node *yaml.Node) {
	yamlConfigSourceCache.Lock()
	defer yamlConfigSourceCache.Unlock()
	yamlConfigSourceCache.sources[path] = cloneYAMLConfigNode(node)
}

func configYAMLNode(cfg *Config) (*yaml.Node, error) {
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, err
	}
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("configuration must encode as a YAML mapping")
	}
	root := document.Content[0]
	server := yamlConfigMappingValues(root)["server"]
	if server == nil || server.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("server configuration must encode as a YAML mapping")
	}
	if basePath := takeYAMLConfigPath(server, "baseurl"); basePath != nil {
		setYAMLConfigKey(server, "base_path", basePath)
	}
	if pidFile := takeYAMLConfigPath(server, "pidfile"); pidFile != nil {
		setYAMLConfigKey(server, "pid_file", pidFile)
	}
	branding, err := yamlConfigNodeForValue(cfg.Server.Branding)
	if err != nil {
		return nil, err
	}
	seo, err := yamlConfigNodeForValue(cfg.Server.SEO)
	if err != nil {
		return nil, err
	}
	setYAMLConfigKey(root, "branding", branding)
	setYAMLConfigKey(root, "seo", seo)
	backup, err := yamlConfigNodeForValue(cfg.Server.Backup)
	if err != nil {
		return nil, err
	}
	setYAMLConfigKey(root, "backup", backup)
	removeYAMLConfigKey(server, "backup")
	webUI, err := yamlConfigNodeForValue(struct {
		Theme         string              `yaml:"theme"`
		Accent        string              `yaml:"accent"`
		Notifications NotificationsConfig `yaml:"notifications"`
	}{Theme: cfg.WebUI.Theme, Accent: cfg.WebUI.Accent, Notifications: cfg.WebUI.Notifications})
	if err != nil {
		return nil, err
	}
	web := yamlConfigMappingValues(root)["web"]
	if web == nil || web.Kind != yaml.MappingNode {
		web = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		setYAMLConfigKey(root, "web", web)
	}
	setYAMLConfigKey(web, "ui", webUI)
	removeYAMLConfigKey(root, "web-ui")
	if output := takeYAMLConfigPath(root, "output"); output != nil {
		setYAMLConfigKey(root, "terminal", output)
	}
	database := takeYAMLConfigPath(server, "database")
	cache := takeYAMLConfigPath(server, "cache")
	if database == nil || database.Kind != yaml.MappingNode {
		database = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	}
	if cache != nil && cache.Kind == yaml.MappingNode {
		directory := takeYAMLConfigPath(cache, "dir")
		if directory != nil {
			cacheDirectory := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			setYAMLConfigKey(cacheDirectory, "dir", directory)
			setYAMLConfigKey(root, "cache", cacheDirectory)
		}
		setYAMLConfigKey(database, "cache", cache)
	}
	setYAMLConfigKey(root, "db", database)
	if tokens := takeYAMLConfigPath(server, "tokens"); tokens != nil {
		if cookie := takeYAMLConfigPath(tokens, "cookie_max_age"); cookie != nil {
			setYAMLConfigKey(tokens, "cookie_expiry", cookie)
		}
		if idle := takeYAMLConfigPath(tokens, "idle_purge_days"); idle != nil {
			setYAMLConfigKey(tokens, "idle_retention", idle)
		}
		setYAMLConfigKey(root, "token", tokens)
	}
	if notifications := takeYAMLConfigPath(server, "notifications"); notifications != nil {
		setYAMLConfigKey(root, "notify", notifications)
	}
	if scheduler := takeYAMLConfigPath(server, "scheduler"); scheduler != nil && scheduler.Kind == yaml.MappingNode {
		setYAMLConfigKey(root, "scheduler", scheduler)
	}
	for _, name := range []string{"compliance", "contact", "debug", "geoip", "healthz", "i18n", "i2p", "logs", "maintenance", "metrics", "pages", "privacy", "restore", "security", "ssl", "tor", "tracking", "trusted_proxies", "update"} {
		value := takeYAMLConfigPath(server, name)
		if value == nil {
			continue
		}
		canonical := name
		if canonical == "logs" {
			canonical = "logging"
		}
		if canonical == "trusted_proxies" {
			canonical = "proxy"
		}
		if canonical == "metrics" {
			canonical = "metric"
			value = denormalizeCanonicalMetricsConfig(value)
		}
		if canonical == "pages" {
			canonical = "page"
			value = denormalizeCanonicalPagesConfig(value)
		}
		if canonical == "logging" {
			value = denormalizeCanonicalLoggingConfig(value)
		}
		if canonical == "ssl" {
			if provider := takeYAMLConfigPath(value, "letsencrypt.dns_provider"); provider != nil {
				setYAMLConfigPath(value, "letsencrypt.dns.provider", provider)
			}
			if credentials := takeYAMLConfigPath(value, "letsencrypt.dns_credentials"); credentials != nil {
				setYAMLConfigPath(value, "letsencrypt.dns.credentials", credentials)
			}
		}
		setYAMLConfigKey(root, canonical, value)
	}
	return root, nil
}

func denormalizeCanonicalPagesConfig(node *yaml.Node) *yaml.Node {
	result := cloneYAMLConfigNode(node)
	if contact := mappingNodeValue(result, "contact"); contact != nil && contact.Kind == yaml.MappingNode {
		if captcha := takeYAMLConfigPath(contact, "captcha"); captcha != nil {
			setYAMLConfigPath(contact, "captcha.provider", captcha)
		}
		if siteKey := takeYAMLConfigPath(contact, "captcha_site_key"); siteKey != nil {
			setYAMLConfigPath(contact, "captcha.site_key", siteKey)
		}
		if secretKey := takeYAMLConfigPath(contact, "captcha_secret_key"); secretKey != nil {
			setYAMLConfigPath(contact, "captcha.secret_key", secretKey)
		}
	}
	return result
}

func denormalizeCanonicalMetricsConfig(node *yaml.Node) *yaml.Node {
	result := cloneYAMLConfigNode(node)
	if allow := takeYAMLConfigPath(result, "auth.allow_unauthenticated"); allow != nil {
		setYAMLConfigKey(result, "allow_unauthenticated", allow)
	}
	if alias := takeYAMLConfigPath(result, "root.enabled"); alias != nil {
		setYAMLConfigKey(result, "root_alias", alias)
	}
	for _, service := range []string{"prometheus", "grafana"} {
		if token := takeYAMLConfigPath(result, "auth.tokens."+service); token != nil {
			setYAMLConfigPath(result, service+".token", token)
		}
	}
	if token := takeYAMLConfigPath(result, "auth.tokens.loki"); token != nil {
		setYAMLConfigPath(result, "loki.status_token", token)
	}
	return result
}

func denormalizeCanonicalLoggingConfig(node *yaml.Node) *yaml.Node {
	result := cloneYAMLConfigNode(node)
	for _, name := range []string{"access", "server", "error", "debug", "security", "audit"} {
		value := takeYAMLConfigPath(result, name)
		if value == nil || value.Kind != yaml.MappingNode {
			continue
		}
		canonical := name + "_log"
		for index := 0; index+1 < len(value.Content); index += 2 {
			if value.Content[index].Value == "filename" {
				value.Content[index].Value = "file"
			}
		}
		setYAMLConfigKey(result, canonical, value)
	}
	return result
}

func yamlConfigNodeForValue(value any) (*yaml.Node, error) {
	data, err := yaml.Marshal(value)
	if err != nil {
		return nil, err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, err
	}
	if len(document.Content) != 1 {
		return nil, fmt.Errorf("value must encode as one YAML document")
	}
	return document.Content[0], nil
}

func filterSecretConfigSource(root *yaml.Node) []string {
	if root == nil || root.Kind != yaml.MappingNode {
		return nil
	}
	ignored := make([]string, 0)
	for index := 0; index+1 < len(root.Content); {
		key, value := root.Content[index], root.Content[index+1]
		path := key.Value
		if key.Kind != yaml.ScalarNode {
			path = "<invalid>"
		}
		if value.Kind == yaml.MappingNode {
			ignored = append(ignored, filterSecretConfigMapping(value, path)...)
			index += 2
			continue
		}
		if !isSecretConfigPath(path, value) {
			ignored = append(ignored, path)
			root.Content = append(root.Content[:index], root.Content[index+2:]...)
			continue
		}
		index += 2
	}
	return ignored
}

func filterSecretConfigMapping(node *yaml.Node, parent string) []string {
	ignored := make([]string, 0)
	for index := 0; index+1 < len(node.Content); {
		key, value := node.Content[index], node.Content[index+1]
		name := key.Value
		if key.Kind != yaml.ScalarNode {
			name = "<invalid>"
		}
		path := parent + "." + name
		if value.Kind == yaml.MappingNode {
			ignored = append(ignored, filterSecretConfigMapping(value, path)...)
			index += 2
			continue
		}
		if !isSecretConfigPath(path, value) {
			ignored = append(ignored, path)
			node.Content = append(node.Content[:index], node.Content[index+2:]...)
			continue
		}
		index += 2
	}
	return ignored
}

func removeSecretConfigSource(root *yaml.Node) []string {
	if root == nil || root.Kind != yaml.MappingNode {
		return nil
	}
	removed := make([]string, 0)
	for index := 0; index+1 < len(root.Content); {
		key, value := root.Content[index], root.Content[index+1]
		path := key.Value
		if value.Kind == yaml.MappingNode {
			removed = append(removed, removeSecretConfigMapping(value, path)...)
			index += 2
			continue
		}
		if isSecretConfigPath(path, value) {
			removed = append(removed, path)
			root.Content = append(root.Content[:index], root.Content[index+2:]...)
			continue
		}
		index += 2
	}
	return removed
}

func removeSecretConfigMapping(node *yaml.Node, parent string) []string {
	removed := make([]string, 0)
	for index := 0; index+1 < len(node.Content); {
		key, value := node.Content[index], node.Content[index+1]
		path := parent + "." + key.Value
		if value.Kind == yaml.MappingNode {
			removed = append(removed, removeSecretConfigMapping(value, path)...)
			index += 2
			continue
		}
		if isSecretConfigPath(path, value) {
			removed = append(removed, path)
			node.Content = append(node.Content[:index], node.Content[index+2:]...)
			continue
		}
		index += 2
	}
	return removed
}

func isSecretConfigPath(path string, value *yaml.Node) bool {
	switch path {
	case "server.token", "server.security.encryption_key", "server.security.encryption_key_version",
		"server.notifications.email.smtp.password", "server.cache.password", "server.database.password", "server.database.token",
		"server.pages.contact.captcha_secret_key", "server.backup.encryption_password",
		"backup.encryption.password", "backup.encryption_password",
		"server.metrics.prometheus.token", "server.metrics.grafana.token", "server.metrics.loki.token.pull",
		"server.metrics.loki.token.push", "server.metrics.loki.username", "server.metrics.loki.password",
		"server.metrics.auth.tokens.prometheus", "server.metrics.auth.tokens.grafana", "server.metrics.auth.tokens.loki",
		"server.metrics.auth.tokens.loki_pull":
		return true
	case "server.database.url", "server.cache.url":
		return value.Kind == yaml.ScalarNode && value.Tag == "!!str" && urlHasCredential(value.Value)
	}
	const dnsPrefix = "server.ssl.letsencrypt.dns_credentials."
	if strings.HasPrefix(path, dnsPrefix) {
		return strings.TrimPrefix(path, dnsPrefix) != "DNSUPDATE_TSIG_FILE"
	}
	parts := strings.Split(path, ".")
	if len(parts) == 5 && parts[0] == "server" && parts[1] == "contact" && parts[3] == "webhooks" {
		return true
	}
	return len(parts) == 3 && parts[0] == "webhooks" && parts[2] == "secret"
}

func normalizeYAMLConfigSource(node *yaml.Node) *yaml.Node {
	result := cloneYAMLConfigNode(node)
	if result == nil || result.Kind != yaml.MappingNode {
		return result
	}
	canonicalConfigSections := map[string]string{
		"backup": "backup", "branding": "branding", "cache": "cache", "compliance": "compliance",
		"contact": "contact", "debug": "debug", "db": "database", "geoip": "geoip", "healthz": "healthz",
		"i18n": "i18n", "i2p": "i2p", "logging": "logs", "maintenance": "maintenance",
		"metric": "metrics", "notify": "notifications", "page": "pages", "privacy": "privacy",
		"proxy": "trusted_proxies", "restore": "restore", "scheduler": "scheduler", "security": "security",
		"seo": "seo", "ssl": "ssl", "token": "tokens", "tor": "tor", "tracking": "tracking", "update": "update",
		"user": "users", "org": "orgs",
	}
	if terminal := yamlConfigMappingValues(result)["terminal"]; terminal != nil && terminal.Kind == yaml.MappingNode {
		setYAMLConfigKey(result, "output", terminal)
		removeYAMLConfigKey(result, "terminal")
	}
	server := yamlConfigMappingValues(result)["server"]
	if server == nil || server.Kind != yaml.MappingNode {
		server = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		setYAMLConfigKey(result, "server", server)
	}
	if operatorToken := takeYAMLConfigPath(server, "operator_token"); operatorToken != nil {
		setYAMLConfigKey(server, "token", operatorToken)
	}
	if basePath := takeYAMLConfigPath(server, "base_path"); basePath != nil {
		setYAMLConfigKey(server, "baseurl", basePath)
	}
	if pidFile := takeYAMLConfigPath(server, "pid_file"); pidFile != nil {
		setYAMLConfigKey(server, "pidfile", pidFile)
	}
	for canonical, internal := range canonicalConfigSections {
		value := yamlConfigMappingValues(result)[canonical]
		if value == nil {
			continue
		}
		if canonical == "db" && value.Kind == yaml.MappingNode {
			if cache := takeYAMLConfigPath(value, "cache"); cache != nil {
				setYAMLConfigKey(server, "cache", cache)
			}
		}
		if canonical == "cache" && value.Kind == yaml.MappingNode {
			for index := 0; index+1 < len(value.Content); {
				if value.Content[index].Value == "dir" {
					index += 2
					continue
				}
				value.Content = append(value.Content[:index], value.Content[index+2:]...)
			}
		}
		if canonical == "backup" && value.Kind == yaml.MappingNode {
			if password := takeYAMLConfigPath(value, "encryption.password"); password != nil && mappingNodeValue(value, "encryption_password") == nil {
				setYAMLConfigKey(value, "encryption_password", password)
			}
		}
		if canonical == "metric" && value.Kind == yaml.MappingNode {
			value = normalizeCanonicalMetricsConfig(value)
		}
		if canonical == "logging" && value.Kind == yaml.MappingNode {
			value = normalizeCanonicalLoggingConfig(value)
		}
		if canonical == "page" && value.Kind == yaml.MappingNode {
			value = normalizeCanonicalPagesConfig(value)
		}
		if canonical == "ssl" && value.Kind == yaml.MappingNode {
			if provider := takeYAMLConfigPath(value, "letsencrypt.dns.provider"); provider != nil {
				setYAMLConfigPath(value, "letsencrypt.dns_provider", provider)
			}
			if credentials := takeYAMLConfigPath(value, "letsencrypt.dns.credentials"); credentials != nil {
				setYAMLConfigPath(value, "letsencrypt.dns_credentials", credentials)
			}
		}
		if canonical == "token" && value.Kind == yaml.MappingNode {
			if cookie := takeYAMLConfigPath(value, "cookie_expiry"); cookie != nil {
				setYAMLConfigKey(value, "cookie_max_age", cookie)
			}
			if idle := takeYAMLConfigPath(value, "idle_retention"); idle != nil {
				setYAMLConfigKey(value, "idle_purge_days", idle)
			}
		}
		if existing := mappingNodeValue(server, internal); existing != nil && existing.Kind == yaml.MappingNode && value.Kind == yaml.MappingNode {
			mergeMissingYAMLConfig(value, existing)
		}
		setYAMLConfigKey(server, internal, value)
		removeYAMLConfigKey(result, canonical)
	}
	web := yamlConfigMappingValues(result)["web"]
	if web != nil && web.Kind == yaml.MappingNode {
		if cors := mappingNodeValue(web, "cors"); cors != nil && cors.Kind == yaml.MappingNode {
			origins := mappingNodeValue(cors, "allowed_origins")
			if origins != nil && origins.Tag != "!!null" {
				var values []string
				if origins.Kind == yaml.ScalarNode {
					if strings.TrimSpace(origins.Value) != "" {
						values = strings.Split(origins.Value, ",")
					}
				} else if err := origins.Decode(&values); err != nil {
					values = nil
				}
				setYAMLConfigKey(web, "cors", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: strings.Join(values, ",")})
			}
		}
	}
	return result
}

func normalizeCanonicalMetricsConfig(node *yaml.Node) *yaml.Node {
	result := cloneYAMLConfigNode(node)
	if allow := takeYAMLConfigPath(result, "allow_unauthenticated"); allow != nil {
		setYAMLConfigPath(result, "auth.allow_unauthenticated", allow)
	}
	if alias := takeYAMLConfigPath(result, "root_alias"); alias != nil {
		setYAMLConfigPath(result, "root.enabled", alias)
	}
	for _, service := range []string{"prometheus", "grafana"} {
		if value := takeYAMLConfigPath(result, service+".token"); value != nil {
			setYAMLConfigPath(result, "auth.tokens."+service, value)
		}
	}
	if token := takeYAMLConfigPath(result, "loki.status_token"); token != nil {
		setYAMLConfigPath(result, "auth.tokens.loki", token)
	}
	return result
}

func normalizeCanonicalPagesConfig(node *yaml.Node) *yaml.Node {
	result := cloneYAMLConfigNode(node)
	contact := mappingNodeValue(result, "contact")
	if contact == nil || contact.Kind != yaml.MappingNode {
		return result
	}
	if provider := takeYAMLConfigPath(contact, "captcha.provider"); provider != nil {
		setYAMLConfigKey(contact, "captcha", provider)
	}
	if siteKey := takeYAMLConfigPath(contact, "captcha.site_key"); siteKey != nil {
		setYAMLConfigKey(contact, "captcha_site_key", siteKey)
	}
	if secretKey := takeYAMLConfigPath(contact, "captcha.secret_key"); secretKey != nil {
		setYAMLConfigKey(contact, "captcha_secret_key", secretKey)
	}
	return result
}

func normalizeCanonicalLoggingConfig(node *yaml.Node) *yaml.Node {
	result := cloneYAMLConfigNode(node)
	for _, name := range []string{"access_log", "server_log", "error_log", "debug_log", "security_log", "audit_log"} {
		value := takeYAMLConfigPath(result, name)
		if value == nil || value.Kind != yaml.MappingNode {
			continue
		}
		internal := strings.TrimSuffix(name, "_log")
		for index := 0; index+1 < len(value.Content); index += 2 {
			if value.Content[index].Value == "file" {
				value.Content[index].Value = "filename"
			}
		}
		setYAMLConfigKey(result, internal, value)
	}
	return result
}

func unmarshalConfigYAML(data []byte, cfg *Config) error {
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return err
	}
	var extra struct {
		Server struct {
			Branding BrandingConfig `yaml:"branding"`
			SEO      SEOConfig      `yaml:"seo"`
		} `yaml:"server"`
		Web struct {
			UI struct {
				Theme         string              `yaml:"theme"`
				Accent        string              `yaml:"accent"`
				Notifications NotificationsConfig `yaml:"notifications"`
			} `yaml:"ui"`
		} `yaml:"web"`
	}
	if err := yaml.Unmarshal(data, &extra); err != nil {
		return err
	}
	cfg.Server.Branding = extra.Server.Branding
	cfg.Server.SEO = extra.Server.SEO
	cfg.WebUI = WebUIConfig{Theme: extra.Web.UI.Theme, Accent: extra.Web.UI.Accent, Notifications: extra.Web.UI.Notifications}
	return nil
}

func randomUnusedServerPort() (string, error) {
	for attempt := 0; attempt < 1000; attempt++ {
		value, err := rand.Int(rand.Reader, big.NewInt(1000))
		if err != nil {
			return "", err
		}
		port := int(value.Int64()) + 64000
		listener, err := net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(port)))
		if err == nil {
			_ = listener.Close()
			return strconv.Itoa(port), nil
		}
	}
	return "", fmt.Errorf("no unused port found in 64000-64999")
}

func firstRunServerPort() (string, error) {
	return SelectInitialServerPort(os.Getenv("PORT"))
}

// ReadSpecVersion reads recorded state from canonical server.yml without rewriting it.
func ReadSpecVersion(path string) (string, bool, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read server configuration %s: %w", path, err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return "", false, fmt.Errorf("%w in %s: %v", ErrInvalidSpecVersion, path, err)
	}
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return "", false, fmt.Errorf("%w in %s: expected one YAML mapping", ErrInvalidSpecVersion, path)
	}
	server := mappingNodeValue(document.Content[0], "server")
	if server == nil {
		return "", false, nil
	}
	if server.Kind != yaml.MappingNode {
		return "", false, fmt.Errorf("%w in %s: server must be a mapping", ErrInvalidSpecVersion, path)
	}
	version := mappingNodeValue(server, "spec_version")
	if version == nil || version.Tag == "!!null" || strings.TrimSpace(version.Value) == "" {
		return "", false, nil
	}
	if version.Kind != yaml.ScalarNode {
		return "", false, fmt.Errorf("%w in %s: server.spec_version must be a scalar", ErrInvalidSpecVersion, path)
	}
	value := strings.TrimSpace(version.Value)
	parsed, err := time.Parse("200601021504", value)
	if err != nil || parsed.Format("200601021504") != value {
		return "", false, fmt.Errorf("%w in %s: server.spec_version must use YYYYMMDDHHMM", ErrInvalidSpecVersion, path)
	}
	return value, true, nil
}

// RecordSpecVersion writes the current specification version to server.yml.
func RecordSpecVersion(path string) error {
	return persistNodeConfigScalarValue(path, "server.spec_version", EffectiveSpecVersion(), "!!str")
}

// SelectInitialServerPort chooses the configured first-run port before the full config is loaded.
func SelectInitialServerPort(portEnv string) (string, error) {
	return selectInitialServerPort(portEnv, runningInContainer())
}

func selectInitialServerPort(portEnv string, inContainer bool) (string, error) {
	if port := strings.TrimSpace(portEnv); port != "" {
		return port, nil
	}
	if inContainer {
		return "80", nil
	}
	return randomUnusedServerPort()
}

func persistServerPort(path, port string) error {
	return saveSelectedServerPort(path, port)
}

func validateOverlayConfig(cfg *Config) {
	torDefaults := DefaultConfig().Server.Tor
	setInt := func(key string, value *int, fallback, minimum, maximum int) {
		if *value < minimum || *value > maximum {
			log.Printf("Warning: invalid server.%s; using %d", key, fallback)
			*value = fallback
		}
	}
	setInt("tor.max_circuits", &cfg.Server.Tor.MaxCircuits, torDefaults.MaxCircuits, 1, 1000)
	setInt("tor.startup_timeout", &cfg.Server.Tor.StartupTimeout, torDefaults.StartupTimeout, 10, 300)
	setInt("tor.circuit_timeout", &cfg.Server.Tor.CircuitTimeout, torDefaults.CircuitTimeout, 10, 600)
	setInt("tor.bootstrap_timeout", &cfg.Server.Tor.BootstrapTimeout, torDefaults.BootstrapTimeout, 30, 600)
	setInt("tor.max_streams_per_circuit", &cfg.Server.Tor.MaxStreamsPerCircuit, torDefaults.MaxStreamsPerCircuit, 1, 65535)
	setInt("tor.num_intro_points", &cfg.Server.Tor.NumIntroPoints, torDefaults.NumIntroPoints, 3, 10)
	setInt("tor.virtual_port", &cfg.Server.Tor.VirtualPort, torDefaults.VirtualPort, 1, 65535)
	if address := strings.TrimSpace(cfg.Server.Tor.ContactEmail); address != "" {
		parsed, err := mail.ParseAddress(address)
		if err != nil || parsed.Address != address {
			log.Printf("Warning: invalid server.tor.contact_email; omitting the Tor contact address")
			cfg.Server.Tor.ContactEmail = ""
		}
	}
	for key, value := range map[string]*string{"tor.bandwidth_rate": &cfg.Server.Tor.BandwidthRate, "tor.bandwidth_burst": &cfg.Server.Tor.BandwidthBurst} {
		if !validOverlayBandwidth(*value, false) {
			fallback := torDefaults.BandwidthRate
			if key == "tor.bandwidth_burst" {
				fallback = torDefaults.BandwidthBurst
			}
			log.Printf("Warning: invalid server.%s; using %s", key, fallback)
			*value = fallback
		}
	}
	if !validOverlayBandwidth(cfg.Server.Tor.MaxMonthlyBandwidth, true) {
		log.Printf("Warning: invalid server.tor.max_monthly_bandwidth; using %s", torDefaults.MaxMonthlyBandwidth)
		cfg.Server.Tor.MaxMonthlyBandwidth = torDefaults.MaxMonthlyBandwidth
	}
	i2pDefaults := DefaultConfig().Server.I2P
	setInt("i2p.virtual_port", &cfg.Server.I2P.VirtualPort, i2pDefaults.VirtualPort, 1, 65535)
	setInt("i2p.inbound_length", &cfg.Server.I2P.InboundLength, i2pDefaults.InboundLength, 0, 7)
	setInt("i2p.outbound_length", &cfg.Server.I2P.OutboundLength, i2pDefaults.OutboundLength, 0, 7)
	setInt("i2p.inbound_quantity", &cfg.Server.I2P.InboundQuantity, i2pDefaults.InboundQuantity, 1, 16)
	setInt("i2p.outbound_quantity", &cfg.Server.I2P.OutboundQuantity, i2pDefaults.OutboundQuantity, 1, 16)
	setInt("i2p.signature_type", &cfg.Server.I2P.SignatureType, i2pDefaults.SignatureType, 0, 255)
	if cfg.Server.I2P.SAMAddress != "" {
		if _, _, err := net.SplitHostPort(cfg.Server.I2P.SAMAddress); err != nil {
			log.Printf("Warning: invalid i2p.sam_address; using %s", i2pDefaults.SAMAddress)
			cfg.Server.I2P.SAMAddress = i2pDefaults.SAMAddress
		}
	}
	for role, contact := range map[string]*PublicContactConfig{
		"admin": &cfg.Server.Contact.Admin, "security": &cfg.Server.Contact.Security,
		"abuse": &cfg.Server.Contact.Abuse, "general": &cfg.Server.Contact.General,
	} {
		for transport, endpoint := range contact.Webhooks {
			if strings.TrimSpace(endpoint) == "" {
				continue
			}
			parsed, err := url.Parse(endpoint)
			if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
				log.Printf("Warning: invalid server.contact.%s.webhooks.%s; disabling this webhook", role, transport)
				contact.Webhooks[transport] = ""
			}
		}
	}
}

func validateRuntimeDataConfig(cfg *Config) {
	defaults := DefaultConfig()
	if !validHTTPSURL(cfg.Data.CVE.Source) {
		log.Printf("Warning: invalid data.cve.source; using the NVD default")
		cfg.Data.CVE.Source = defaults.Data.CVE.Source
	}
	if strings.TrimSpace(cfg.Data.Trivy.Source) == "" {
		log.Printf("Warning: invalid data.trivy.source; using the default OCI reference")
		cfg.Data.Trivy.Source = defaults.Data.Trivy.Source
	}
	if cfg.Server.Security.Reports.RetentionDays <= 0 {
		log.Printf("Warning: invalid server.security.reports.retention_days; using %d", defaults.Server.Security.Reports.RetentionDays)
		cfg.Server.Security.Reports.RetentionDays = defaults.Server.Security.Reports.RetentionDays
	}
	seen := map[string]bool{"firehol_level1": true}
	validSources := make([]BlocklistSourceConfig, 0, len(cfg.Server.Security.Blocklists.ExtraSources))
	for _, source := range cfg.Server.Security.Blocklists.ExtraSources {
		idValid := regexp.MustCompile(`^[a-z0-9_]+$`).MatchString(source.ID) && !seen[source.ID]
		if !idValid || (source.Type != "ip" && source.Type != "domain") || !validHTTPSURL(source.URL) {
			log.Printf("Warning: invalid server.security.blocklists source %q; skipping", source.ID)
			continue
		}
		seen[source.ID] = true
		validSources = append(validSources, source)
	}
	cfg.Server.Security.Blocklists.ExtraSources = validSources
	retention := &cfg.Server.Backup.Retention
	if retention.MaxBackups < 1 {
		log.Printf("Warning: invalid backup.retention.max_backups; using %d", defaults.Server.Backup.Retention.MaxBackups)
		retention.MaxBackups = defaults.Server.Backup.Retention.MaxBackups
	}
	if retention.KeepWeekly < 0 {
		retention.KeepWeekly = 0
	}
	if retention.KeepMonthly < 0 {
		retention.KeepMonthly = 0
	}
	if retention.KeepYearly < 0 {
		retention.KeepYearly = 0
	}
	if strings.TrimSpace(retention.MaxTotalSize) == "" {
		retention.MaxTotalSize = defaults.Server.Backup.Retention.MaxTotalSize
	}
	if !validBackupSizeCap(retention.MaxTotalSize) {
		log.Printf("Warning: invalid backup.retention.max_total_size; using %s", defaults.Server.Backup.Retention.MaxTotalSize)
		retention.MaxTotalSize = defaults.Server.Backup.Retention.MaxTotalSize
	}
	restore := &cfg.Server.Restore
	if !validConfigSize(restore.MaxArchiveSize) {
		restore.MaxArchiveSize = defaults.Server.Restore.MaxArchiveSize
	}
	if !validConfigSize(restore.MaxExpandedSize) {
		restore.MaxExpandedSize = defaults.Server.Restore.MaxExpandedSize
	}
	if restore.MaxFiles < 1 {
		restore.MaxFiles = defaults.Server.Restore.MaxFiles
	}
	if restore.MaxPathLength < 1 {
		restore.MaxPathLength = defaults.Server.Restore.MaxPathLength
	}
	cfg.Server.Backup.Encryption.Enabled = cfg.Server.Backup.Password != ""
}

func validHTTPSURL(value string) bool {
	parsed, err := url.Parse(strings.TrimSpace(value))
	return err == nil && parsed.Scheme == "https" && parsed.Hostname() != "" && parsed.User == nil && parsed.Fragment == ""
}

func validBackupSizeCap(value string) bool {
	value = strings.TrimSpace(strings.ToLower(value))
	switch value {
	case "0", "false", "no", "none", "disable", "disabled", "off":
		return true
	}
	if strings.HasSuffix(value, "%") {
		percent, err := strconv.Atoi(strings.TrimSuffix(value, "%"))
		return err == nil && percent > 0 && percent <= 100
	}
	return validConfigSize(value)
}

func validConfigSize(value string) bool {
	value = strings.TrimSpace(strings.ToUpper(value))
	if value == "" {
		return false
	}
	unit := 1
	for _, suffix := range []struct {
		name string
		base int
	}{
		{"KIB", 1024},
		{"MIB", 1024 * 1024},
		{"GIB", 1024 * 1024 * 1024},
		{"KB", 1000},
		{"MB", 1000 * 1000},
		{"GB", 1000 * 1000 * 1000},
		{"K", 1024},
		{"M", 1024 * 1024},
		{"G", 1024 * 1024 * 1024},
		{"B", 1},
	} {
		if strings.HasSuffix(value, suffix.name) {
			unit = suffix.base
			value = strings.TrimSpace(strings.TrimSuffix(value, suffix.name))
			break
		}
	}
	amount, err := strconv.ParseInt(value, 10, 64)
	return err == nil && amount > 0 && amount <= int64(^uint64(0)>>1)/int64(unit)
}

func validOverlayBandwidth(value string, allowUnlimited bool) bool {
	if allowUnlimited && strings.EqualFold(strings.TrimSpace(value), "unlimited") {
		return true
	}
	fields := strings.Fields(strings.ToUpper(strings.TrimSpace(value)))
	if len(fields) != 2 {
		return false
	}
	amount, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || amount <= 0 {
		return false
	}
	switch fields[1] {
	case "KB", "KIB", "MB", "MIB", "GB", "GIB", "TB", "TIB":
		return true
	}
	return false
}

var (
	googleTrackingID = regexp.MustCompile(`^(UA-\d+-\d+|G-[A-Z0-9]+)$`)
	umamiTrackingID  = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

func validTrackingDomain(value string) bool {
	if len(value) > 253 {
		return false
	}
	if _, err := netip.ParseAddr(value); err == nil {
		return false
	}
	labels := strings.Split(strings.TrimSuffix(value, "."), ".")
	if len(labels) < 2 || len(labels[len(labels)-1]) < 2 || len(labels[len(labels)-1]) > 63 {
		return false
	}
	for _, char := range labels[len(labels)-1] {
		if (char < 'a' || char > 'z') && (char < 'A' || char > 'Z') {
			return false
		}
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, char := range label {
			if (char < 'a' || char > 'z') && (char < 'A' || char > 'Z') && (char < '0' || char > '9') && char != '-' {
				return false
			}
		}
	}
	return true
}

func ValidateTracking(cfg *TrackingConfig) error {
	cfg.Type = strings.ToLower(strings.TrimSpace(cfg.Type))
	cfg.ID = strings.TrimSpace(cfg.ID)
	cfg.URL = strings.TrimSpace(cfg.URL)
	if cfg.Type == "" || cfg.Type == "none" {
		return nil
	}
	switch cfg.Type {
	case "google":
		if !googleTrackingID.MatchString(cfg.ID) {
			return fmt.Errorf("invalid Google Analytics ID format")
		}
	case "matomo", "piwik":
		if _, err := strconv.Atoi(cfg.ID); err != nil || cfg.ID == "" {
			return fmt.Errorf("matomo/piwik ID must be an integer")
		}
		if cfg.URL == "" {
			return fmt.Errorf("%s requires URL", cfg.Type)
		}
	case "owa":
		if cfg.ID == "" || cfg.URL == "" {
			return fmt.Errorf("OWA requires site ID and URL")
		}
	case "fathom":
		if cfg.ID == "" {
			return fmt.Errorf("fathom requires site ID")
		}
	case "plausible":
		if !validTrackingDomain(cfg.ID) {
			return fmt.Errorf("plausible requires a valid domain")
		}
	case "umami":
		if !umamiTrackingID.MatchString(cfg.ID) {
			return fmt.Errorf("umami ID must be a valid UUID")
		}
		if cfg.URL == "" {
			return fmt.Errorf("umami requires URL")
		}
	case "simple":
		cfg.ID, cfg.URL = "", ""
	case "cloudflare":
		if cfg.ID == "" {
			return fmt.Errorf("cloudflare requires beacon token")
		}
	default:
		return fmt.Errorf("unknown tracking type: %s", cfg.Type)
	}
	if cfg.URL != "" {
		parsed, err := url.ParseRequestURI(cfg.URL)
		if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return fmt.Errorf("invalid tracking URL")
		}
	}
	return nil
}

type ServerSecurityConfig struct {
	Allowlist     []AllowlistEntry      `yaml:"allowlist"`
	BlockedIPs    []AllowlistEntry      `yaml:"blocked_ips"`
	Blocklists    BlocklistsConfig      `yaml:"blocklists"`
	Reports       SecurityReportsConfig `yaml:"reports"`
	EncryptionKey string                `yaml:"-"`
}

type BlocklistsConfig struct {
	Enabled      bool                    `yaml:"enabled"`
	ExtraSources []BlocklistSourceConfig `yaml:"extra_sources"`
}

type BlocklistSourceConfig struct {
	ID      string `yaml:"id"`
	Type    string `yaml:"type"`
	URL     string `yaml:"url"`
	Enabled *bool  `yaml:"enabled,omitempty"`
}

type SecurityReportsConfig struct {
	RetentionDays int `yaml:"retention_days"`
}

type AllowlistEntry struct {
	CIDR        string `yaml:"cidr" json:"cidr"`
	Description string `yaml:"description" json:"description"`
}

func seedConnectionEnvironment(configPath string, cfg *Config, firstRun bool) error {
	databaseEnv := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	cacheEnv := strings.TrimSpace(os.Getenv("CACHE_URL"))
	driverEnv := strings.TrimSpace(os.Getenv("DB_TYPE"))
	dbFields := []struct {
		env, key, value string
		secret          bool
	}{
		{"DB_HOST", "db.host", strings.TrimSpace(os.Getenv("DB_HOST")), false},
		{"DB_PORT", "db.port", strings.TrimSpace(os.Getenv("DB_PORT")), false},
		{"DB_NAME", "db.name", strings.TrimSpace(os.Getenv("DB_NAME")), false},
		{"DB_USER", "db.user", strings.TrimSpace(os.Getenv("DB_USER")), false},
		{"DB_PASSWORD", "db.password", os.Getenv("DB_PASSWORD"), true},
		{"DB_TOKEN", "db.token", os.Getenv("DB_TOKEN"), true},
	}
	if firstRun {
		if databaseEnv != "" {
			cfg.Server.Database.URL = databaseEnv
			urlDriver := databaseDriverFromConnectionURL(databaseEnv, driverEnv)
			cfg.Server.Database.Driver = urlDriver
			if urlDriver == "unsupported" {
				log.Print("ERROR: DATABASE_URL is not a supported connection string; use the URL form or the driver's native form")
			} else if driverEnv != "" && connectionURLScheme(databaseEnv) != "" && normalizeConfiguredDatabaseDriver(driverEnv) != normalizeConfiguredDatabaseDriver(urlDriver) {
				log.Print("WARN: DB_TYPE disagrees with DATABASE_URL scheme; the URL scheme wins")
			}
			if err := persistConnectionSeed(configPath, "db.url", databaseEnv, connectionURLHasCredentials(databaseEnv)); err != nil {
				return err
			}
			if err := persistConnectionSeed(configPath, "db.driver", cfg.Server.Database.Driver, false); err != nil {
				return err
			}
			for _, field := range dbFields {
				if field.value != "" {
					log.Printf("WARN: DATABASE_URL is set; ignoring %s", field.env)
				}
			}
		} else if driverEnv != "" {
			cfg.Server.Database.Driver = normalizeConfiguredDatabaseDriver(driverEnv)
			if err := persistConnectionSeed(configPath, "db.driver", cfg.Server.Database.Driver, false); err != nil {
				return err
			}
		}
		if databaseEnv == "" {
			hostEnv := strings.TrimSpace(os.Getenv("DB_HOST"))
			if hostEnv != "" && driverEnv == "" {
				if strings.HasPrefix(strings.ToLower(hostEnv), "file:") || filepath.IsAbs(hostEnv) {
					cfg.Server.Database.Driver = "sqlite"
					cfg.Server.Database.URL = hostEnv
					if err := persistConnectionSeed(configPath, "db.url", hostEnv, false); err != nil {
						return err
					}
				} else {
					cfg.Server.Database.Driver = "unsupported"
					log.Print("ERROR: DB_TYPE is required when DB_HOST names a remote database")
					if err := persistConnectionSeed(configPath, "db.driver", cfg.Server.Database.Driver, false); err != nil {
						return err
					}
				}
			}
			for _, field := range dbFields {
				if field.value == "" {
					continue
				}
				setDatabaseField(&cfg.Server.Database, field.key, field.value)
				if err := persistConnectionSeed(configPath, field.key, field.value, field.secret); err != nil {
					return err
				}
			}
		}
		if err := seedCacheConnectionEnvironment(configPath, cfg, cacheEnv); err != nil {
			return err
		}
		return nil
	}
	if databaseEnv != "" && databaseEnv != cfg.Server.Database.URL {
		log.Print("WARN: DATABASE_URL is init-only and differs from the saved connection; ignoring it")
	}
	if driverEnv != "" && normalizeConfiguredDatabaseDriver(driverEnv) != normalizeConfiguredDatabaseDriver(cfg.Server.Database.Driver) {
		log.Print("WARN: DB_TYPE is init-only and differs from the saved driver; ignoring it")
	}
	for _, field := range dbFields {
		if field.value == "" {
			continue
		}
		if databaseEnv != "" || field.value != databaseFieldValue(cfg.Server.Database, field.key) {
			log.Printf("WARN: %s is init-only and differs from the saved database connection; ignoring it", field.env)
		}
	}
	warnIgnoredCacheEnvironment(cfg)
	return nil
}

func seedFirstRunEnvironment(configPath string, cfg *Config) error {
	var failures []error
	for _, item := range []struct {
		env, key, value string
		target          *string
	}{
		{"APPLICATION_NAME", "branding.title", strings.TrimSpace(os.Getenv("APPLICATION_NAME")), &cfg.Server.Branding.Title},
		{"APPLICATION_TAGLINE", "branding.tagline", strings.TrimSpace(os.Getenv("APPLICATION_TAGLINE")), &cfg.Server.Branding.Tagline},
	} {
		if item.value == "" {
			continue
		}
		if err := persistConnectionSeed(configPath, item.key, item.value, false); err != nil {
			failures = append(failures, fmt.Errorf("persist %s: %w", item.env, err))
			continue
		}
		*item.target = item.value
	}
	if raw, present := os.LookupEnv("I2P_ENABLED"); present && strings.TrimSpace(raw) != "" {
		value, err := ParseBool(raw, cfg.Server.I2P.Enabled)
		if err != nil {
			log.Printf("WARN: invalid I2P_ENABLED; ignoring the first-run value")
		} else if err := persistNodeConfigBoolValue(configPath, "i2p.enabled", value); err != nil {
			failures = append(failures, fmt.Errorf("persist I2P_ENABLED: %w", err))
		} else {
			cfg.Server.I2P.Enabled = value
		}
	}
	return errors.Join(failures...)
}

func seedCacheConnectionEnvironment(configPath string, cfg *Config, cacheURL string) error {
	cacheType := strings.ToLower(strings.TrimSpace(os.Getenv("CACHE_TYPE")))
	cacheHost := strings.TrimSpace(os.Getenv("CACHE_HOST"))
	cachePort := strings.TrimSpace(os.Getenv("CACHE_PORT"))
	cacheDB := strings.TrimSpace(os.Getenv("CACHE_DB"))
	cacheUser := strings.TrimSpace(os.Getenv("CACHE_USER"))
	cachePassword := os.Getenv("CACHE_PASSWORD")
	if cacheURL != "" {
		urlType := ""
		switch connectionURLScheme(cacheURL) {
		case "valkey", "valkeys":
			urlType = "valkey"
		case "redis", "rediss":
			urlType = "redis"
		}
		if urlType != "" {
			cfg.Server.Cache.Type = urlType
		}
		ignored := cacheEnvironmentNames(cacheType, cacheHost, cachePort, cacheDB, cacheUser, cachePassword)
		if len(ignored) > 0 {
			log.Printf("WARN: CACHE_URL is set; ignoring %s", strings.Join(ignored, ", "))
		}
		cfg.Server.Cache.URL = cacheURL
		if err := persistConnectionSeed(configPath, "db.cache.url", cacheURL, connectionURLHasCredentials(cacheURL)); err != nil {
			return err
		}
		if urlType != "" {
			return persistConnectionSeed(configPath, "db.cache.type", urlType, false)
		}
		return nil
	}
	if cacheType == "" && cacheHost != "" {
		cacheType = "valkey"
	}
	if cacheType != "" {
		switch cacheType {
		case "memory", "none", "valkey", "redis":
			if err := persistConnectionSeed(configPath, "db.cache.type", cacheType, false); err != nil {
				return err
			}
			cfg.Server.Cache.Type = cacheType
		default:
			log.Printf("WARN: invalid CACHE_TYPE; ignoring the first-run value")
		}
	}
	for _, item := range []struct {
		env, key, value string
		secret          bool
		apply           func(string)
	}{
		{"CACHE_HOST", "db.cache.host", cacheHost, false, func(value string) { cfg.Server.Cache.Host = value }},
		{"CACHE_USER", "db.cache.user", cacheUser, false, func(value string) { cfg.Server.Cache.Username = value }},
		{"CACHE_PASSWORD", "db.cache.password", cachePassword, true, func(value string) { cfg.Server.Cache.Password = value }},
	} {
		if item.value == "" {
			continue
		}
		if err := persistConnectionSeed(configPath, item.key, item.value, item.secret); err != nil {
			return fmt.Errorf("persist %s: %w", item.env, err)
		}
		item.apply(item.value)
	}
	if cachePort != "" {
		if strings.HasPrefix(cacheHost, "unix://") {
			log.Print("WARN: CACHE_HOST is a Unix socket; ignoring CACHE_PORT")
		} else if port, err := strconv.Atoi(cachePort); err != nil || port < 1 || port > 65535 {
			log.Print("WARN: invalid CACHE_PORT; ignoring the first-run value")
		} else if err := persistConnectionSeed(configPath, "db.cache.port", strconv.Itoa(port), false); err != nil {
			return fmt.Errorf("persist CACHE_PORT: %w", err)
		} else {
			cfg.Server.Cache.Port = port
		}
	}
	if cacheDB != "" {
		if database, err := strconv.Atoi(cacheDB); err != nil || database < 0 {
			log.Print("WARN: invalid CACHE_DB; ignoring the first-run value")
		} else if err := persistConnectionSeed(configPath, "db.cache.db", strconv.Itoa(database), false); err != nil {
			return fmt.Errorf("persist CACHE_DB: %w", err)
		} else {
			cfg.Server.Cache.Database = database
		}
	}
	return nil
}

func cacheEnvironmentNames(cacheType, host, port, database, username, password string) []string {
	values := []struct{ name, value string }{
		{"CACHE_TYPE", cacheType}, {"CACHE_HOST", host}, {"CACHE_PORT", port},
		{"CACHE_DB", database}, {"CACHE_USER", username}, {"CACHE_PASSWORD", password},
	}
	names := make([]string, 0, len(values))
	for _, value := range values {
		if value.value != "" {
			names = append(names, value.name)
		}
	}
	return names
}

func warnIgnoredCacheEnvironment(cfg *Config) {
	cacheURL := strings.TrimSpace(os.Getenv("CACHE_URL"))
	cacheType := strings.ToLower(strings.TrimSpace(os.Getenv("CACHE_TYPE")))
	cacheHost := strings.TrimSpace(os.Getenv("CACHE_HOST"))
	cachePort := strings.TrimSpace(os.Getenv("CACHE_PORT"))
	cacheDB := strings.TrimSpace(os.Getenv("CACHE_DB"))
	cacheUser := strings.TrimSpace(os.Getenv("CACHE_USER"))
	cachePassword := os.Getenv("CACHE_PASSWORD")
	if cacheType == "" && cacheHost != "" {
		cacheType = "valkey"
	}
	ignored := make([]string, 0, 7)
	if cacheURL != "" && cacheURL != cfg.Server.Cache.URL {
		ignored = append(ignored, "CACHE_URL")
	}
	if cfg.Server.Cache.URL != "" {
		ignored = append(ignored, cacheEnvironmentNames(cacheType, cacheHost, cachePort, cacheDB, cacheUser, cachePassword)...)
	} else {
		if cacheType != "" && cacheType != strings.ToLower(cfg.Server.Cache.Type) {
			ignored = append(ignored, "CACHE_TYPE")
		}
		if cacheHost != "" && cacheHost != cfg.Server.Cache.Host {
			ignored = append(ignored, "CACHE_HOST")
		}
		if cachePort != "" {
			if port, err := strconv.Atoi(cachePort); err == nil && port != cfg.Server.Cache.Port {
				ignored = append(ignored, "CACHE_PORT")
			}
		}
		if cacheDB != "" {
			if database, err := strconv.Atoi(cacheDB); err == nil && database != cfg.Server.Cache.Database {
				ignored = append(ignored, "CACHE_DB")
			}
		}
		if cacheUser != "" && cacheUser != cfg.Server.Cache.Username {
			ignored = append(ignored, "CACHE_USER")
		}
		if cachePassword != "" && cachePassword != cfg.Server.Cache.Password {
			ignored = append(ignored, "CACHE_PASSWORD")
		}
	}
	if len(ignored) > 0 {
		log.Printf("WARN: cache connection environment is init-only and differs from the saved settings; ignoring %s", strings.Join(ignored, ", "))
	}
}

func setDatabaseField(database *DatabaseConfig, key, value string) {
	switch key {
	case "db.host":
		database.Host = value
	case "db.port":
		database.Port = value
	case "db.name":
		database.Name = value
	case "db.user":
		database.Username = value
	case "db.password":
		database.Password = value
	case "db.token":
		database.Token = value
	}
}

func databaseFieldValue(database DatabaseConfig, key string) string {
	switch key {
	case "db.host":
		return database.Host
	case "db.port":
		return database.Port
	case "db.name":
		return database.Name
	case "db.user":
		return database.Username
	case "db.password":
		return database.Password
	case "db.token":
		return database.Token
	default:
		return ""
	}
}

func normalizeConfiguredDatabaseDriver(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "sqlite", "sqlite2", "sqlite3":
		return "sqlite"
	case "libsql", "turso":
		return "libsql"
	default:
		return strings.ToLower(strings.TrimSpace(value))
	}
}

func databaseDriverFromConnectionURL(value, configuredDriver string) string {
	switch connectionURLScheme(value) {
	case "libsql", "https", "http":
		return "libsql"
	case "file":
		return "sqlite"
	case "postgres", "postgresql", "pgsql":
		return "postgres"
	case "mysql", "mariadb":
		return "mysql"
	case "sqlserver", "mssql":
		return "mssql"
	case "":
		if filepath.IsAbs(value) {
			return "sqlite"
		}
		if configuredDriver != "" {
			return normalizeConfiguredDatabaseDriver(configuredDriver)
		}
		lower := strings.ToLower(strings.TrimSpace(value))
		if strings.Contains(lower, "server=") && strings.Contains(lower, ";") {
			return "mssql"
		}
		if strings.Contains(lower, "host=") && strings.Contains(lower, "dbname=") {
			return "postgres"
		}
		if strings.Contains(lower, "@tcp(") {
			return "mysql"
		}
	}
	return "unsupported"
}

func connectionURLScheme(value string) string {
	separator := strings.Index(value, "://")
	if separator >= 0 {
		return strings.ToLower(value[:separator])
	}
	if strings.HasPrefix(strings.ToLower(value), "file:") {
		return "file"
	}
	return ""
}

func connectionURLHasCredentials(value string) bool {
	if urlHasCredential(value) {
		return true
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return strings.Contains(value, "@") || strings.Contains(strings.ToLower(value), "token=") || strings.Contains(strings.ToLower(value), "password=")
	}
	if parsed.User != nil {
		return true
	}
	for name, values := range parsed.Query() {
		if isConnectionSecretKey(name) && len(values) > 0 && values[0] != "" {
			return true
		}
	}
	return false
}

func persistConnectionSeed(configPath, key, value string, secret bool) error {
	if secret {
		secretPath := filepath.Join(filepath.Dir(configPath), "secrets.yml")
		document := yaml.Node{Kind: yaml.DocumentNode}
		if data, err := os.ReadFile(secretPath); err == nil {
			if parseErr := yaml.Unmarshal(data, &document); parseErr != nil {
				return parseErr
			}
			if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
				return errors.New("secrets.yml must contain a YAML mapping")
			}
		} else if !os.IsNotExist(err) {
			return err
		} else {
			document.Content = []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}
		}
		setYAMLConfigPath(document.Content[0], key, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value})
		encoded, err := yaml.Marshal(&document)
		if err != nil {
			return err
		}
		return writeAtomicPrivateFile(secretPath, encoded)
	}
	return persistNodeConfigValue(configPath, key, value)
}

func persistNodeConfigValue(configPath, key, value string) error {
	return persistNodeConfigScalarValue(configPath, key, value, "!!str")
}

func persistNodeConfigBoolValue(configPath, key string, value bool) error {
	return persistNodeConfigScalarValue(configPath, key, strconv.FormatBool(value), "!!bool")
}

func persistNodeConfigScalarValue(configPath, key, value, tag string) error {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil || len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return errors.New("server.yml must contain a YAML mapping")
	}
	setYAMLConfigPath(document.Content[0], key, &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value})
	encoded, err := yaml.Marshal(&document)
	if err != nil {
		return err
	}
	return writeAtomicPrivateFile(configPath, encoded)
}

func collectReadOnlySecretValues(source *yaml.Node, destination map[string]string) {
	for name, path := range map[string]string{
		"token":                           "server.token",
		"encryption_key":                  "server.security.encryption_key",
		"encryption_key_version":          "server.security.encryption_key_version",
		"smtp_password":                   "server.notifications.email.smtp.password",
		"db.cache.password":               "server.cache.password",
		"db.password":                     "server.database.password",
		"db.token":                        "server.database.token",
		"page.contact.captcha_secret_key": "server.pages.contact.captcha_secret_key",
		"backup.encryption.password":      "server.backup.encryption_password",
		"db.url":                          "server.database.url",
		"db.cache.url":                    "server.cache.url",
		"prometheus":                      "server.metrics.prometheus.token",
		"grafana":                         "server.metrics.grafana.token",
		"loki":                            "server.metrics.auth.tokens.loki",
		"loki.token.push":                 "server.metrics.loki.push_token",
		"metrics.loki.username":           "server.metrics.loki.user",
		"metrics.loki.password":           "server.metrics.loki.password",
	} {
		if value := mappingNodeValueAtPath(source, path); value != nil && value.Kind == yaml.ScalarNode && value.Tag != "!!null" {
			destination[name] = value.Value
		}
	}
	if credentials := mappingNodeValueAtPath(source, "server.ssl.letsencrypt.dns_credentials"); credentials != nil && credentials.Kind == yaml.MappingNode {
		for index := 0; index+1 < len(credentials.Content); index += 2 {
			name, value := credentials.Content[index].Value, credentials.Content[index+1]
			if name != "DNSUPDATE_TSIG_FILE" && value.Kind == yaml.ScalarNode && value.Tag != "!!null" {
				destination["dns_credentials."+name] = value.Value
			}
		}
	}
	if contact := mappingNodeValueAtPath(source, "server.contact"); contact != nil && contact.Kind == yaml.MappingNode {
		for index := 0; index+1 < len(contact.Content); index += 2 {
			role, roleNode := contact.Content[index].Value, contact.Content[index+1]
			if roleNode.Kind != yaml.MappingNode {
				continue
			}
			for fieldIndex := 0; fieldIndex+1 < len(roleNode.Content); fieldIndex += 2 {
				name := roleNode.Content[fieldIndex].Value
				if webhooks := mappingNodeValue(roleNode, "webhooks"); name == "webhooks" && webhooks != nil && webhooks.Kind == yaml.MappingNode {
					for webhookIndex := 0; webhookIndex+1 < len(webhooks.Content); webhookIndex += 2 {
						transport, secret := webhooks.Content[webhookIndex].Value, webhooks.Content[webhookIndex+1]
						if secret.Kind == yaml.ScalarNode && secret.Tag != "!!null" {
							destination["contact."+role+".webhooks."+transport] = secret.Value
						}
					}
				}
			}
		}
	}
}

func collectReadOnlySecretFallback(sources []yamlConfigSource) map[string]string {
	fallback := make(map[string]string)
	for _, source := range sources {
		if !source.ReadOnly || source.Err != nil || source.Node == nil {
			continue
		}
		candidates := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		if extractConfigSecrets(normalizeYAMLConfigSource(source.Node), candidates, source.Path) {
			sourceFallback := make(map[string]string)
			collectReadOnlySecretValues(normalizeYAMLConfigSource(candidates), sourceFallback)
			for name, value := range sourceFallback {
				fallback[name] = value
			}
			keys := make([]string, 0, len(sourceFallback))
			for name := range sourceFallback {
				keys = append(keys, name)
			}
			sort.Strings(keys)
			log.Printf("WARN: %s: credentials %s could not be written to secrets.yml and remain effective for this run", source.Path, strings.Join(keys, ", "))
		}
	}
	return fallback
}

func configSecretStoragePath(name string) string {
	switch name {
	case "token":
		return "server.token"
	case "encryption_key":
		return "server.security.encryption_key"
	case "encryption_key_version":
		return "server.security.encryption_key_version"
	case "smtp_password":
		return "server.notifications.email.smtp.password"
	case "db.password":
		return "server.database.password"
	case "db.token":
		return "server.database.token"
	case "db.url":
		return "server.database.url"
	case "db.cache.password":
		return "server.cache.password"
	case "db.cache.url":
		return "server.cache.url"
	case "backup.encryption.password":
		return "server.backup.encryption_password"
	case "page.contact.captcha_secret_key":
		return "server.pages.contact.captcha_secret_key"
	case "prometheus":
		return "server.metrics.auth.tokens.prometheus"
	case "grafana":
		return "server.metrics.auth.tokens.grafana"
	case "loki":
		return "server.metrics.auth.tokens.loki"
	case "loki.token.push":
		return "server.metrics.loki.push_token"
	case "metrics.loki.username":
		return "server.metrics.loki.username"
	case "metrics.loki.password":
		return "server.metrics.loki.password"
	}
	if strings.HasPrefix(name, "dns_credentials.") {
		return "server.ssl.letsencrypt.dns_credentials." + strings.TrimPrefix(name, "dns_credentials.")
	}
	if strings.HasPrefix(name, "contact.") {
		if parts := strings.SplitN(name, ".webhooks.", 2); len(parts) == 2 {
			return "server." + parts[0] + ".webhooks." + parts[1]
		}
		return "server." + name
	}
	return ""
}

func loadSecretSettings(configPath string, cfg *Config) error {
	return loadSecretSettingsWithFallback(configPath, cfg, nil)
}

func loadSecretSettingsWithFallback(configPath string, cfg *Config, fallback map[string]string) error {
	path := filepath.Join(filepath.Dir(configPath), "secrets.yml")
	values := map[string]interface{}{}
	canonicalSMTPPassword := ""
	var storedSecrets *yaml.Node
	data, err := os.ReadFile(path)
	if err == nil {
		var document yaml.Node
		if err := yaml.Unmarshal(data, &document); err != nil || len(document.Content) != 1 {
			return fmt.Errorf("read secrets file: invalid YAML document")
		}
		storedSecrets = normalizeYAMLConfigSource(document.Content[0])
		for _, key := range []string{"notify.email.smtp.password", "server.notifications.email.smtp.password"} {
			if value := mappingNodeValueAtPath(document.Content[0], key); value != nil && value.Kind == yaml.ScalarNode && value.Tag == "!!str" {
				canonicalSMTPPassword = value.Value
				break
			}
		}
		normalizedData, err := yaml.Marshal(storedSecrets)
		if err != nil {
			return fmt.Errorf("normalize secrets file: %w", err)
		}
		if err := yaml.Unmarshal(normalizedData, &values); err != nil {
			return fmt.Errorf("read secrets file: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	configNode, configData, err := extractMetricsTokens(configPath)
	if err != nil {
		return err
	}
	if endpoints, endpointErr := readConfiguredWebhookEndpoints(configPath); endpointErr == nil {
		for key, value := range endpoints {
			if _, exists := configNode[key]; !exists {
				configNode[key] = value
			}
		}
		for role, destination := range map[string]*PublicContactConfig{
			"admin": &cfg.Server.Contact.Admin, "security": &cfg.Server.Contact.Security,
			"abuse": &cfg.Server.Contact.Abuse, "general": &cfg.Server.Contact.General,
		} {
			prefix := "contact." + role + ".webhooks."
			for key, endpoint := range endpoints {
				if !strings.HasPrefix(key, prefix) {
					continue
				}
				if destination.Webhooks == nil {
					destination.Webhooks = make(map[string]string)
				}
				transport := strings.TrimPrefix(key, prefix)
				destination.Webhooks[transport] = endpoint
			}
		}
	}
	fallbackPaths := make([]string, 0, len(fallback))
	for name, value := range fallback {
		path := configSecretStoragePath(name)
		if path == "" || storedSecrets != nil && usableSecretConfigValue(mappingNodeValueAtPath(storedSecrets, path)) {
			continue
		}
		configNode[name] = value
		fallbackPaths = append(fallbackPaths, path)
	}
	server, _ := values["server"].(map[string]interface{})
	if server == nil {
		server = map[string]interface{}{}
		values["server"] = server
	}
	security, _ := server["security"].(map[string]interface{})
	if security == nil {
		security = map[string]interface{}{}
		server["security"] = security
	}
	operatorToken, _ := server["token"].(string)
	if operatorToken == "" {
		operatorToken = configNode["token"]
	}
	if operatorToken == "" {
		operatorToken = cfg.Server.Token
	}
	generatedOperatorToken := false
	if operatorToken == "" {
		var tokenErr error
		operatorToken, tokenErr = generateBearerToken("adm_")
		if tokenErr != nil {
			return fmt.Errorf("generate operator token: %w", tokenErr)
		}
		generatedOperatorToken = true
		cfg.GeneratedSecrets = append(cfg.GeneratedSecrets, "server.token")
	}
	if !validBearerToken(operatorToken, "adm_") {
		return fmt.Errorf("server.token in secrets.yml must use adm_ followed by 32 base62 characters")
	}
	server["token"] = operatorToken
	cfg.Server.Token = operatorToken
	databaseSettings, _ := server["database"].(map[string]interface{})
	if databaseSettings == nil {
		databaseSettings = map[string]interface{}{}
		server["database"] = databaseSettings
	}
	if token, ok := databaseSettings["token"].(string); ok {
		cfg.Server.Database.Token = token
	} else if token := configNode["db.token"]; token != "" {
		cfg.Server.Database.Token = token
	} else if cfg.Server.Database.Token != "" {
		databaseSettings["token"] = cfg.Server.Database.Token
	}
	if password, ok := databaseSettings["password"].(string); ok {
		cfg.Server.Database.Password = password
	} else if password := configNode["db.password"]; password != "" {
		cfg.Server.Database.Password = password
	} else if cfg.Server.Database.Password != "" {
		databaseSettings["password"] = cfg.Server.Database.Password
	}
	if databaseURL, ok := databaseSettings["url"].(string); ok && urlHasCredential(databaseURL) {
		cfg.Server.Database.URL = databaseURL
	} else if databaseURL := configNode["db.url"]; urlHasCredential(databaseURL) {
		cfg.Server.Database.URL = databaseURL
		databaseSettings["url"] = databaseURL
	} else if urlHasCredential(cfg.Server.Database.URL) {
		databaseSettings["url"] = cfg.Server.Database.URL
	}
	cacheSettings, _ := server["cache"].(map[string]interface{})
	if cacheSettings == nil {
		cacheSettings = map[string]interface{}{}
		server["cache"] = cacheSettings
	}
	if cacheSettings != nil {
		if password, ok := cacheSettings["password"].(string); ok {
			cfg.Server.Cache.Password = password
		} else if password := configNode["db.cache.password"]; password != "" {
			cfg.Server.Cache.Password = password
		} else if cfg.Server.Cache.Password != "" {
			cacheSettings["password"] = cfg.Server.Cache.Password
		}
		if cacheURL, ok := cacheSettings["url"].(string); ok && urlHasCredential(cacheURL) {
			cfg.Server.Cache.URL = cacheURL
		} else if cacheURL := configNode["db.cache.url"]; urlHasCredential(cacheURL) {
			cfg.Server.Cache.URL = cacheURL
			cacheSettings["url"] = cacheURL
		} else if urlHasCredential(cfg.Server.Cache.URL) {
			cacheSettings["url"] = cfg.Server.Cache.URL
		}
	}
	backupSettings, _ := server["backup"].(map[string]interface{})
	if backupSettings == nil {
		backupSettings = map[string]interface{}{}
		server["backup"] = backupSettings
	}
	if secret, ok := backupSettings["encryption_password"].(string); ok {
		cfg.Server.Backup.Password = secret
	} else if secret := configNode["backup.encryption.password"]; secret != "" {
		cfg.Server.Backup.Password = secret
	} else if cfg.Server.Backup.Password != "" {
		backupSettings["encryption_password"] = cfg.Server.Backup.Password
	}
	key, _ := security["encryption_key"].(string)
	if key == "" {
		key = configNode["encryption_key"]
	}
	if key == "" {
		key = cfg.Server.Security.EncryptionKey
	}
	if key == "" {
		bytes := make([]byte, 32)
		if _, err := rand.Read(bytes); err != nil {
			return fmt.Errorf("generate encryption key: %w", err)
		}
		key = base64.StdEncoding.EncodeToString(bytes)
		security["encryption_key"] = key
		if _, ok := security["encryption_key_version"]; !ok {
			security["encryption_key_version"] = 1
		}
	}
	decodedKey, decodeErr := base64.StdEncoding.DecodeString(key)
	if decodeErr != nil || len(decodedKey) != 32 {
		return fmt.Errorf("server.security.encryption_key in secrets.yml must be base64 encoding of 32 bytes")
	}
	if strings.HasPrefix(cfg.Server.Backup.Password, "enc:v1:") {
		storedPassword := cfg.Server.Backup.Password
		plaintext, err := decryptDNSCredential(decodedKey, storedPassword)
		if err != nil {
			previousKey, found, previousErr := loadPreviousEncryptionKey(configPath, cfg, decodedKey)
			if previousErr != nil {
				return fmt.Errorf("load previous key for backup.encryption.password: %w", previousErr)
			}
			if !found {
				return errors.New("backup.encryption.password could not be decrypted")
			}
			plaintext, err = decryptDNSCredential(previousKey, storedPassword)
			if err != nil {
				return errors.New("backup.encryption.password could not be decrypted with either active key")
			}
			storedPassword, err = encryptDNSCredential(decodedKey, plaintext)
			if err != nil {
				return fmt.Errorf("reencrypt backup.encryption.password: %w", err)
			}
			backupSettings["encryption_password"] = storedPassword
		}
		cfg.Server.Backup.Password = plaintext
	}
	security["encryption_key"] = key
	if _, exists := security["encryption_key_version"]; !exists {
		security["encryption_key_version"] = 1
	}
	cfg.Server.Security.EncryptionKey = key
	sslSettings, _ := server["ssl"].(map[string]interface{})
	if sslSettings == nil {
		sslSettings = map[string]interface{}{}
	}
	letsencryptSettings, _ := sslSettings["letsencrypt"].(map[string]interface{})
	if letsencryptSettings == nil {
		letsencryptSettings = map[string]interface{}{}
	}
	storedDNSCredentials := stringMap(letsencryptSettings["dns_credentials"])
	dnsFilePath := cfg.Server.SSL.LetsEncrypt.DNSCredentials["DNSUPDATE_TSIG_FILE"]
	delete(storedDNSCredentials, "DNSUPDATE_TSIG_FILE")
	dnsFallbackCredentials := make(map[string]string)
	for name, value := range cfg.Server.SSL.LetsEncrypt.DNSCredentials {
		if name != "DNSUPDATE_TSIG_FILE" && value != "" && !strings.HasPrefix(value, "enc:v1:") {
			dnsFallbackCredentials[name] = value
		}
	}
	for configKey, value := range configNode {
		const prefix = "dns_credentials."
		if strings.HasPrefix(configKey, prefix) {
			name := strings.TrimPrefix(configKey, prefix)
			if name == "DNSUPDATE_TSIG_FILE" {
				continue
			}
			storedDNSCredentials[name] = value
		}
	}
	dnsCredentials := make(map[string]string, len(storedDNSCredentials))
	var previousKey []byte
	previousKeyLoaded := false
	previousKeyFound := false
	for name, value := range dnsFallbackCredentials {
		if _, exists := storedDNSCredentials[name]; exists {
			continue
		}
		sealed, err := encryptDNSCredential(decodedKey, value)
		if err != nil {
			return fmt.Errorf("encrypt server.ssl.letsencrypt.dns_credentials.%s: %w", name, err)
		}
		storedDNSCredentials[name] = sealed
	}
	for name, value := range storedDNSCredentials {
		plaintext, err := decryptDNSCredential(decodedKey, value)
		if err != nil {
			if !previousKeyLoaded {
				previousKey, previousKeyFound, err = loadPreviousEncryptionKey(configPath, cfg, decodedKey)
				previousKeyLoaded = true
				if err != nil {
					return fmt.Errorf("load previous encryption key: %w", err)
				}
			}
			if !previousKeyFound {
				return fmt.Errorf("server.ssl.letsencrypt.dns_credentials.%s could not be decrypted", name)
			}
			plaintext, err = decryptDNSCredential(previousKey, value)
			if err != nil {
				return fmt.Errorf("server.ssl.letsencrypt.dns_credentials.%s could not be decrypted with either active key", name)
			}
			value, err = encryptDNSCredential(decodedKey, plaintext)
			if err != nil {
				return fmt.Errorf("reencrypt server.ssl.letsencrypt.dns_credentials.%s: %w", name, err)
			}
		}
		if !strings.HasPrefix(value, "enc:v1:") {
			value, err = encryptDNSCredential(decodedKey, plaintext)
			if err != nil {
				return fmt.Errorf("encrypt server.ssl.letsencrypt.dns_credentials.%s: %w", name, err)
			}
		}
		dnsCredentials[name] = plaintext
		storedDNSCredentials[name] = value
	}
	if len(storedDNSCredentials) > 0 {
		letsencryptSettings["dns_credentials"] = storedDNSCredentials
		sslSettings["letsencrypt"] = letsencryptSettings
		server["ssl"] = sslSettings
	}
	if dnsFilePath != "" {
		dnsCredentials["DNSUPDATE_TSIG_FILE"] = dnsFilePath
	}
	cfg.Server.SSL.LetsEncrypt.DNSCredentials = dnsCredentials
	notifications, _ := server["notifications"].(map[string]interface{})
	if notifications == nil {
		notifications = map[string]interface{}{}
		server["notifications"] = notifications
	}
	email, _ := notifications["email"].(map[string]interface{})
	if email == nil {
		email = map[string]interface{}{}
		notifications["email"] = email
	}
	smtp, _ := email["smtp"].(map[string]interface{})
	if smtp == nil {
		smtp = map[string]interface{}{}
		email["smtp"] = smtp
	}
	if canonicalSMTPPassword != "" {
		cfg.Server.Notifications.Email.SMTP.Password = canonicalSMTPPassword
	} else if password, ok := smtp["password"].(string); ok {
		cfg.Server.Notifications.Email.SMTP.Password = password
	} else if password := configNode["smtp_password"]; password != "" {
		cfg.Server.Notifications.Email.SMTP.Password = password
	} else if cfg.Server.Notifications.Email.SMTP.Password != "" {
		smtp["password"] = cfg.Server.Notifications.Email.SMTP.Password
	}
	pages, _ := server["pages"].(map[string]interface{})
	if pages == nil {
		pages = map[string]interface{}{}
		server["pages"] = pages
	}
	contact, _ := pages["contact"].(map[string]interface{})
	if contact == nil {
		contact = map[string]interface{}{}
		pages["contact"] = contact
	}
	if secret, ok := contact["captcha_secret_key"].(string); ok {
		cfg.Server.Pages.Contact.CaptchaSecretKey = secret
	} else if secret := configNode["page.contact.captcha_secret_key"]; secret != "" {
		cfg.Server.Pages.Contact.CaptchaSecretKey = secret
	} else if cfg.Server.Pages.Contact.CaptchaSecretKey != "" {
		contact["captcha_secret_key"] = cfg.Server.Pages.Contact.CaptchaSecretKey
	}
	metrics, _ := server["metrics"].(map[string]interface{})
	if metrics == nil {
		metrics = map[string]interface{}{}
		server["metrics"] = metrics
	}
	metricsAuth, _ := metrics["auth"].(map[string]interface{})
	if metricsAuth == nil {
		metricsAuth = map[string]interface{}{}
		metrics["auth"] = metricsAuth
	}
	tokens, _ := metricsAuth["tokens"].(map[string]interface{})
	if tokens == nil {
		tokens = map[string]interface{}{}
		metricsAuth["tokens"] = tokens
	}
	metricToken := func(service string) (string, error) {
		secret, _ := tokens[service].(string)
		if secret == "" {
			secret = configNode[service]
		}
		if secret == "" {
			switch service {
			case "prometheus":
				secret = cfg.Server.Metrics.Auth.Tokens.Prometheus
			case "grafana":
				secret = cfg.Server.Metrics.Auth.Tokens.Grafana
			case "loki":
				secret = cfg.Server.Metrics.Auth.Tokens.Loki
			}
		}
		if secret == "" {
			var err error
			secret, err = generateMetricToken()
			if err != nil {
				return "", err
			}
		}
		tokens[service] = secret
		return secret, nil
	}
	prometheusToken, err := metricToken("prometheus")
	if err != nil {
		return fmt.Errorf("generate Prometheus metrics token: %w", err)
	}
	grafanaToken, err := metricToken("grafana")
	if err != nil {
		return fmt.Errorf("generate Grafana metrics token: %w", err)
	}
	lokiToken, err := metricToken("loki")
	if err != nil {
		return fmt.Errorf("generate Loki metrics token: %w", err)
	}
	cfg.Server.Metrics.Auth.Tokens = MetricsAuthTokens{Prometheus: prometheusToken, Grafana: grafanaToken, Loki: lokiToken}
	contact, _ = server["contact"].(map[string]interface{})
	if contact == nil {
		contact = map[string]interface{}{}
		server["contact"] = contact
	}
	for role, destination := range map[string]*PublicContactConfig{
		"admin": &cfg.Server.Contact.Admin, "security": &cfg.Server.Contact.Security,
		"abuse": &cfg.Server.Contact.Abuse, "general": &cfg.Server.Contact.General,
	} {
		roleValues, _ := contact[role].(map[string]interface{})
		if roleValues == nil {
			roleValues = map[string]interface{}{}
			contact[role] = roleValues
		}
		webhooks, _ := roleValues["webhooks"].(map[string]interface{})
		if webhooks == nil {
			webhooks = map[string]interface{}{}
			roleValues["webhooks"] = webhooks
		}
		destination.WebhookSecrets = map[string]string{}
		for name, value := range webhooks {
			if strings.HasSuffix(name, "_secret") {
				continue
			}
			endpoint, ok := value.(string)
			if !ok || strings.TrimSpace(endpoint) == "" {
				continue
			}
			if destination.Webhooks == nil {
				destination.Webhooks = map[string]string{}
			}
			if destination.Webhooks[name] == "" {
				destination.Webhooks[name] = endpoint
			}
		}
		prefix := "contact." + role + ".webhooks."
		for key, value := range configNode {
			if strings.HasPrefix(key, prefix) {
				name := strings.TrimPrefix(key, prefix)
				if strings.HasSuffix(name, "_secret") {
					if _, exists := webhooks[name]; !exists {
						webhooks[name] = value
					}
				} else {
					if destination.Webhooks == nil {
						destination.Webhooks = map[string]string{}
					}
					if destination.Webhooks[name] == "" {
						destination.Webhooks[name] = value
						webhooks[name] = value
					}
				}
			}
		}
		for transport, endpoint := range destination.Webhooks {
			if strings.TrimSpace(endpoint) == "" || strings.HasSuffix(transport, "_secret") {
				continue
			}
			secretKey := transport + "_secret"
			if webhooks[transport] == nil {
				webhooks[transport] = endpoint
			}
			secret, _ := webhooks[secretKey].(string)
			if secret == "" {
				secretBytes := make([]byte, 32)
				if _, err := rand.Read(secretBytes); err != nil {
					return fmt.Errorf("generate %s webhook secret: %w", role, err)
				}
				secret = base64.StdEncoding.EncodeToString(secretBytes)
				webhooks[secretKey] = secret
				cfg.GeneratedSecrets = append(cfg.GeneratedSecrets, "server.contact."+role+".webhooks."+secretKey)
			}
			destination.WebhookSecrets[transport] = secret
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	valuesNode, err := yamlConfigNodeForValue(values)
	if err != nil {
		return err
	}
	for _, fallbackPath := range fallbackPaths {
		_ = takeYAMLConfigPath(valuesNode, fallbackPath)
	}
	valuesNode = canonicalizeSecretsYAMLNode(valuesNode)
	encoded, err := yaml.Marshal(valuesNode)
	if err != nil {
		return err
	}
	if err := writeAtomicPrivateFile(path, encoded); err != nil {
		return err
	}
	if configData != nil {
		if err := writeAtomicPrivateFile(configPath, configData); err != nil {
			return fmt.Errorf("remove generated metrics tokens from server.yml: %w", err)
		}
	}
	if generatedOperatorToken {
		log.Print("INFO: operator token generated and stored in secrets.yml")
	}
	return nil
}

func usableSecretConfigValue(value *yaml.Node) bool {
	return value != nil && value.Kind == yaml.ScalarNode && value.Tag != "!!null" && strings.TrimSpace(value.Value) != ""
}

func loadPreviousEncryptionKey(configPath string, cfg *Config, currentKey []byte) ([]byte, bool, error) {
	databaseURL := strings.TrimSpace(cfg.Server.Database.URL)
	dataDir := paths.GetDataDir("countries")
	if override := strings.TrimSpace(os.Getenv("DATA_DIR")); override != "" {
		dataDir = override
	}
	databaseDriver := strings.ToLower(strings.TrimSpace(cfg.Server.Database.Driver))
	databaseScheme := strings.ToLower(strings.SplitN(databaseURL, "://", 2)[0])
	remoteDatabase := databaseDriver == "libsql" || databaseDriver == "turso" || databaseDriver == "postgres" || databaseDriver == "postgresql" || databaseDriver == "mysql" || databaseDriver == "mariadb" || databaseDriver == "mssql" || databaseDriver == "sqlserver" || databaseScheme == "libsql" || databaseScheme == "https" || databaseScheme == "http" || databaseScheme == "postgres" || databaseScheme == "postgresql" || databaseScheme == "mysql" || databaseScheme == "mariadb" || databaseScheme == "sqlserver" || databaseScheme == "mssql"
	if remoteDatabase {
		maxLifetime, _ := time.ParseDuration(cfg.Server.Database.Pool.MaxLifetime)
		maxIdleTime, _ := time.ParseDuration(cfg.Server.Database.Pool.MaxIdleTime)
		db, err := database.OpenConfigured(database.DatabaseOptions{
			Driver: cfg.Server.Database.Driver, URL: databaseURL,
			Host: cfg.Server.Database.Host, Port: databasePort(cfg.Server.Database.Port),
			Name: cfg.Server.Database.Name, Username: cfg.Server.Database.Username,
			Password: cfg.Server.Database.Password, Token: cfg.Server.Database.Token,
			SSLMode: cfg.Server.Database.SSLMode, SSLCa: cfg.Server.Database.SSLCa,
			SSLCert: cfg.Server.Database.SSLCert, SSLKey: cfg.Server.Database.SSLKey,
			DataDir: dataDir,
			Cache:   database.ReplicaOptions{EncryptionKey: currentKey},
			Pool:    database.PoolOptions{MaxOpen: cfg.Server.Database.Pool.MaxOpen, MaxIdle: cfg.Server.Database.Pool.MaxIdle, MaxLifetime: maxLifetime, MaxIdleTime: maxIdleTime},
		})
		if err != nil {
			return nil, false, fmt.Errorf("open remote database for previous encryption key: %w", err)
		}
		defer func() { _ = database.Close(db) }()
		encoded, found, err := database.GetAppSecret(context.Background(), db, "encryption_key_previous")
		if err != nil || !found {
			return nil, found, err
		}
		expires, expiresFound, err := database.GetAppSecret(context.Background(), db, "encryption_key_previous_until")
		if err != nil {
			return nil, false, err
		}
		if !expiresFound {
			return nil, false, errors.New("previous encryption key has no expiry")
		}
		until, err := time.Parse(time.RFC3339Nano, expires)
		if err != nil {
			return nil, false, errors.New("previous encryption key has an invalid expiry")
		}
		if time.Now().UTC().After(until) {
			return nil, false, nil
		}
		wrapped, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, false, err
		}
		previous, err := unwrapPreviousEncryptionKey(currentKey, wrapped)
		if err != nil {
			return nil, false, fmt.Errorf("unwrap previous encryption key: %w", err)
		}
		return previous, true, nil
	}
	databasePath := strings.ReplaceAll(databaseURL, "{data_dir}", dataDir)
	if databaseURL == "" || databaseURL == "{data_dir}/db/server.db" {
		databasePath = filepath.Join(paths.GetDatabaseDir(dataDir), "server.db")
	}
	if !filepath.IsAbs(databasePath) {
		databasePath = filepath.Join(filepath.Dir(configPath), databasePath)
	}
	if _, err := os.Stat(databasePath); os.IsNotExist(err) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, fmt.Errorf("inspect database for previous encryption key: %w", err)
	}
	db, err := database.Open(databasePath)
	if err != nil {
		return nil, false, fmt.Errorf("open database for previous encryption key: %w", err)
	}
	defer func() { _ = database.Close(db) }()
	encoded, found, err := database.GetAppSecret(context.Background(), db, "encryption_key_previous")
	if err != nil || !found {
		return nil, found, err
	}
	expires, expiresFound, err := database.GetAppSecret(context.Background(), db, "encryption_key_previous_until")
	if err != nil {
		return nil, false, err
	}
	if !expiresFound {
		return nil, false, errors.New("previous encryption key has no expiry")
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, expires)
	if err != nil {
		return nil, false, errors.New("previous encryption key has an invalid expiry")
	}
	if time.Now().UTC().After(expiresAt) {
		return nil, false, nil
	}
	wrapped, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, false, fmt.Errorf("decode previous encryption key: %w", err)
	}
	previous, err := unwrapPreviousEncryptionKey(currentKey, wrapped)
	if err != nil {
		return nil, false, fmt.Errorf("unwrap previous encryption key: %w", err)
	}
	return previous, true, nil
}

func databasePort(value string) int {
	port, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || port < 1 || port > 65535 {
		return 0
	}
	return port
}

func normalizeDatabaseTLSPaths(cfg *Config) {
	sslDir, err := filepath.Abs(filepath.Join(cfg.ConfigDir, "ssl"))
	if err != nil {
		return
	}
	for _, field := range []*struct {
		name  string
		value *string
	}{{"db.ssl_ca", &cfg.Server.Database.SSLCa}, {"db.ssl_cert", &cfg.Server.Database.SSLCert}, {"db.ssl_key", &cfg.Server.Database.SSLKey}} {
		*field.value = normalizeDatabaseTLSPath(sslDir, field.name, *field.value)
	}
	driver := databaseDriverFromConnectionURL(cfg.Server.Database.URL, cfg.Server.Database.Driver)
	queryPathFields := map[string]string{}
	switch driver {
	case "postgres":
		queryPathFields = map[string]string{"sslrootcert": "db.url.sslrootcert", "sslcert": "db.url.sslcert", "sslkey": "db.url.sslkey"}
	case "mysql":
		queryPathFields = map[string]string{"ssl_ca": "db.url.ssl_ca", "sslrootcert": "db.url.sslrootcert", "ssl_cert": "db.url.ssl_cert", "sslcert": "db.url.sslcert", "ssl_key": "db.url.ssl_key", "sslkey": "db.url.sslkey"}
	case "mssql":
		queryPathFields = map[string]string{"certificate": "db.url.certificate", "ssl_ca": "db.url.ssl_ca", "sslrootcert": "db.url.sslrootcert", "ssl_cert": "db.url.ssl_cert", "sslcert": "db.url.sslcert", "ssl_key": "db.url.ssl_key", "sslkey": "db.url.sslkey"}
	}
	if len(queryPathFields) == 0 || cfg.Server.Database.URL == "" {
		return
	}
	parsed, err := url.Parse(cfg.Server.Database.URL)
	if err != nil || parsed.RawQuery == "" {
		return
	}
	query := parsed.Query()
	for option, name := range queryPathFields {
		value := query.Get(option)
		if value == "" {
			continue
		}
		fieldName := name
		if strings.HasSuffix(option, "key") {
			fieldName = "db.ssl_key"
		}
		query.Set(option, normalizeDatabaseTLSPath(sslDir, fieldName, value))
	}
	parsed.RawQuery = query.Encode()
	cfg.Server.Database.URL = parsed.String()
}

func normalizeDatabaseTLSPath(sslDir, fieldName, value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return value
	}
	resolved := value
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(sslDir, resolved)
	}
	resolved, err := filepath.Abs(resolved)
	if err == nil {
		relative, relErr := filepath.Rel(sslDir, resolved)
		if relErr != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			err = errors.New("path escapes config_dir/ssl")
		}
	}
	if err == nil {
		resolved, err = filepath.EvalSymlinks(resolved)
	}
	if err == nil {
		relative, relErr := filepath.Rel(sslDir, resolved)
		if relErr != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			err = errors.New("symlink escapes config_dir/ssl")
		}
	}
	if err == nil {
		var info os.FileInfo
		info, err = os.Stat(resolved)
		if err == nil && !info.Mode().IsRegular() {
			err = errors.New("path is not a regular file")
		}
		if err == nil && runtime.GOOS != "windows" && fieldName == "db.ssl_key" && info.Mode().Perm()&0o077 != 0 {
			err = errors.New("private key permissions expose group or other access")
		}
	}
	if err != nil {
		log.Printf("WARN: invalid %s path under config_dir/ssl", fieldName)
		return filepath.Join(sslDir, ".invalid-database-tls-path")
	}
	return resolved
}

func unwrapPreviousEncryptionKey(currentKey, wrapped []byte) ([]byte, error) {
	if len(currentKey) != 32 {
		return nil, errors.New("current encryption key must be 32 bytes")
	}
	block, err := aes.NewCipher(currentKey)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(wrapped) < gcm.NonceSize()+gcm.Overhead() {
		return nil, errors.New("wrapped previous encryption key is truncated")
	}
	nonce, ciphertext := wrapped[:gcm.NonceSize()], wrapped[gcm.NonceSize():]
	previous, err := gcm.Open(nil, nonce, ciphertext, []byte("countries-encryption-key-previous-v1"))
	if err != nil {
		return nil, errors.New("wrapped previous encryption key could not be authenticated")
	}
	if len(previous) != 32 {
		return nil, errors.New("previous encryption key must be 32 bytes")
	}
	return previous, nil
}

func generateMetricToken() (string, error) {
	return generateBearerToken("mtr_")
}

func generateBearerToken(prefix string) (string, error) {
	const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	const maxByte = 248
	token := make([]byte, 0, len(prefix)+32)
	token = append(token, prefix...)
	buffer := make([]byte, 64)
	for len(token) < len(prefix)+32 {
		if _, err := rand.Read(buffer); err != nil {
			return "", err
		}
		for _, value := range buffer {
			if int(value) >= maxByte {
				continue
			}
			token = append(token, alphabet[int(value)%len(alphabet)])
			if len(token) == len(prefix)+32 {
				break
			}
		}
	}
	return string(token), nil
}

func validBearerToken(token, prefix string) bool {
	if !strings.HasPrefix(token, prefix) || len(token) != len(prefix)+32 {
		return false
	}
	for _, value := range token[len(prefix):] {
		if (value < '0' || value > '9') && (value < 'A' || value > 'Z') && (value < 'a' || value > 'z') {
			return false
		}
	}
	return true
}

func writeAtomicPrivateFile(path string, data []byte) error {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		resolved, resolveErr := filepath.EvalSymlinks(path)
		if resolveErr != nil {
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				return fmt.Errorf("resolve file symlink %s: %w", path, resolveErr)
			}
			linkTarget, linkErr := os.Readlink(path)
			if linkErr != nil {
				return fmt.Errorf("resolve file symlink %s: %w", path, resolveErr)
			}
			if !filepath.IsAbs(linkTarget) {
				linkTarget = filepath.Join(filepath.Dir(path), linkTarget)
			}
			resolved = filepath.Clean(linkTarget)
		}
		path = resolved
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(directory, ".config-*.tmp")
	if err != nil {
		return err
	}
	temporary := file.Name()
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		_ = os.Remove(temporary)
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		_ = os.Remove(temporary)
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		_ = os.Remove(temporary)
		return err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	dir, err := os.Open(directory)
	if err != nil {
		return err
	}
	syncErr := dir.Sync()
	closeErr := dir.Close()
	if syncErr != nil {
		return fmt.Errorf("sync config directory: %w", syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close config directory: %w", closeErr)
	}
	return nil
}

func stringMap(value interface{}) map[string]string {
	result := make(map[string]string)
	switch values := value.(type) {
	case map[string]interface{}:
		for key, raw := range values {
			if text, ok := raw.(string); ok {
				result[key] = text
			}
		}
	case map[string]string:
		for key, text := range values {
			result[key] = text
		}
	}
	return result
}

func encryptDNSCredential(key []byte, plaintext string) (string, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return "enc:v1:" + base64.StdEncoding.EncodeToString(sealed), nil
}

func decryptDNSCredential(key []byte, stored string) (string, error) {
	if !strings.HasPrefix(stored, "enc:v1:") {
		return stored, nil
	}
	sealed, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, "enc:v1:"))
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(sealed) < gcm.NonceSize()+gcm.Overhead() {
		return "", fmt.Errorf("encrypted value is truncated")
	}
	nonce, ciphertext := sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", err
	}
	return string(plaintext), nil
}

func readConfiguredWebhookEndpoints(configPath string) (map[string]string, error) {
	sources, issues := readYAMLConfigSources(configPath)
	if len(issues) > 0 {
		return nil, issues[0]
	}
	endpoints := make(map[string]string)
	for _, source := range sources {
		if source.Err != nil || source.Node == nil {
			continue
		}
		contact := mappingNodeValueAtPath(normalizeYAMLConfigSource(source.Node), "server.contact")
		for role, roleNode := range yamlConfigMappingValues(contact) {
			webhooks := mappingNodeValue(roleNode, "webhooks")
			for name, value := range yamlConfigMappingValues(webhooks) {
				if value.Kind == yaml.ScalarNode && value.Tag == "!!str" && !strings.HasSuffix(name, "_secret") && strings.TrimSpace(value.Value) != "" {
					endpoints["contact."+role+".webhooks."+name] = value.Value
				}
			}
		}
	}
	return endpoints, nil
}

func extractMetricsTokens(configPath string) (map[string]string, []byte, error) {
	values := map[string]string{}
	changed := false
	data, err := os.ReadFile(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			return values, nil, nil
		}
		return nil, nil, err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, nil, err
	}
	if len(document.Content) == 0 {
		return values, nil, nil
	}
	root := normalizeYAMLConfigSource(document.Content[0])
	document.Content[0] = root
	server := mappingNodeValue(root, "server")
	if token := mappingNodeValue(server, "token"); token != nil {
		if token.Kind != yaml.ScalarNode || token.Tag != "!!str" && token.Tag != "!!null" {
			return nil, nil, fmt.Errorf("server.token must be a string")
		}
		if token.Tag != "!!null" {
			values["token"] = token.Value
		}
		removeMappingNodeValue(server, "token")
		changed = true
	}
	if password := takeYAMLConfigPath(root, "server.notifications.email.smtp.password"); password != nil {
		if password.Kind != yaml.ScalarNode || password.Tag != "!!str" && password.Tag != "!!null" {
			return nil, nil, fmt.Errorf("notify.email.smtp_password must be a string")
		}
		if password.Tag != "!!null" {
			values["smtp_password"] = password.Value
		}
		changed = true
	}
	for _, secret := range []struct{ path, name string }{
		{"server.security.encryption_key", "encryption_key"},
		{"server.security.encryption_key_version", "encryption_key_version"},
		{"server.database.password", "db.password"},
		{"server.database.token", "db.token"},
		{"server.cache.password", "db.cache.password"},
		{"server.backup.encryption_password", "backup.encryption.password"},
		{"server.pages.contact.captcha_secret_key", "page.contact.captcha_secret_key"},
	} {
		value := takeYAMLConfigPath(root, secret.path)
		if value == nil || value.Tag == "!!null" {
			continue
		}
		if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
			return nil, nil, fmt.Errorf("%s must be a string", secret.name)
		}
		values[secret.name] = value.Value
		changed = true
	}
	ssl := mappingNodeValue(server, "ssl")
	letsencrypt := mappingNodeValue(ssl, "letsencrypt")
	dnsCredentials := mappingNodeValue(letsencrypt, "dns_credentials")
	if dnsCredentials != nil {
		if dnsCredentials.Kind != yaml.MappingNode {
			return nil, nil, fmt.Errorf("server.ssl.letsencrypt.dns_credentials must be a flat mapping")
		}
		for index := 0; index+1 < len(dnsCredentials.Content); {
			key, value := dnsCredentials.Content[index], dnsCredentials.Content[index+1]
			if key.Value == "DNSUPDATE_TSIG_FILE" {
				index += 2
				continue
			}
			if key.Kind != yaml.ScalarNode || value.Kind != yaml.ScalarNode || value.Tag != "!!str" && value.Tag != "!!null" {
				return nil, nil, fmt.Errorf("server.ssl.letsencrypt.dns_credentials values must be strings")
			}
			if value.Tag != "!!null" {
				values["dns_credentials."+key.Value] = value.Value
			}
			dnsCredentials.Content = append(dnsCredentials.Content[:index], dnsCredentials.Content[index+2:]...)
			changed = true
		}
		if len(dnsCredentials.Content) == 0 {
			removeMappingNodeValue(letsencrypt, "dns_credentials")
		}
	}
	contact := mappingNodeValue(server, "contact")
	if contact != nil && contact.Kind == yaml.MappingNode {
		for index := 0; index+1 < len(contact.Content); index += 2 {
			roleNode := contact.Content[index]
			webhooks := mappingNodeValue(contact.Content[index+1], "webhooks")
			if webhooks == nil {
				continue
			}
			if webhooks.Tag == "!!null" {
				removeMappingNodeValue(contact.Content[index+1], "webhooks")
				changed = true
				continue
			}
			if webhooks.Kind != yaml.MappingNode {
				return nil, nil, fmt.Errorf("server.contact.%s.webhooks must be a mapping", roleNode.Value)
			}
			for hookIndex := 0; hookIndex+1 < len(webhooks.Content); hookIndex += 2 {
				key, value := webhooks.Content[hookIndex], webhooks.Content[hookIndex+1]
				if key.Kind != yaml.ScalarNode || value.Kind != yaml.ScalarNode || value.Tag != "!!str" && value.Tag != "!!null" {
					return nil, nil, fmt.Errorf("server.contact.%s.webhooks values must be strings", roleNode.Value)
				}
				if value.Tag != "!!null" {
					values["contact."+roleNode.Value+".webhooks."+key.Value] = value.Value
				}
			}
			removeMappingNodeValue(contact.Content[index+1], "webhooks")
			changed = true
		}
	}
	metrics := mappingNodeValue(server, "metrics")
	canonicalMetrics := false
	if metrics == nil {
		metrics = mappingNodeValue(root, "metrics")
		canonicalMetrics = metrics != nil
	}
	if canonicalMetrics {
		for _, dotted := range []string{"prometheus.token", "grafana.token", "loki.token.pull"} {
			if token := mappingNodeValueAtPath(metrics, dotted); token != nil {
				name := strings.TrimSuffix(strings.TrimSuffix(dotted, ".token.pull"), ".token")
				if token.Kind != yaml.ScalarNode || token.Tag != "!!str" && token.Tag != "!!null" {
					return nil, nil, fmt.Errorf("metrics.%s must be a string", dotted)
				}
				if token.Tag != "!!null" {
					values[name] = token.Value
				}
				_ = takeYAMLConfigPath(metrics, dotted)
				changed = true
			}
		}
	}
	auth := mappingNodeValue(metrics, "auth")
	tokens := mappingNodeValue(auth, "tokens")
	if tokens == nil {
		if !changed {
			return values, nil, nil
		}
		updated, err := yaml.Marshal(&document)
		return values, updated, err
	}
	if tokens.Kind != yaml.MappingNode {
		return nil, nil, fmt.Errorf("server.metrics.auth.tokens must be a mapping")
	}
	for index := 0; index+1 < len(tokens.Content); index += 2 {
		key, value := tokens.Content[index], tokens.Content[index+1]
		if key.Value == "prometheus" || key.Value == "grafana" || key.Value == "loki" {
			if value.Kind != yaml.ScalarNode || value.Tag != "!!str" && value.Tag != "!!null" {
				return nil, nil, fmt.Errorf("server.metrics.auth.tokens.%s must be a string", key.Value)
			}
			if value.Tag != "!!null" {
				values[key.Value] = value.Value
			}
		}
	}
	removeMappingNodeValue(auth, "tokens")
	updated, err := yaml.Marshal(&document)
	if err != nil {
		return nil, nil, err
	}
	return values, updated, nil
}

func mappingNodeValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for index := 0; index+1 < len(node.Content); index += 2 {
		if node.Content[index].Value == key {
			return node.Content[index+1]
		}
	}
	return nil
}

func removeMappingNodeValue(node *yaml.Node, key string) {
	if node == nil || node.Kind != yaml.MappingNode {
		return
	}
	for index := 0; index+1 < len(node.Content); index += 2 {
		if node.Content[index].Value == key {
			node.Content = append(node.Content[:index], node.Content[index+2:]...)
			return
		}
	}
}

func (c *MetricsLokiConfig) UnmarshalYAML(node *yaml.Node) error {
	var fields struct {
		MaxEntries int    `yaml:"max_entries"`
		MaxAge     string `yaml:"max_age"`
	}
	if err := node.Decode(&fields); err != nil {
		return err
	}
	maxAge := c.MaxAge
	if raw := mappingValue(node, "max_age"); raw != nil {
		if raw.Tag == "!!str" {
			parsed, err := time.ParseDuration(raw.Value)
			if err != nil {
				return fmt.Errorf("server.metrics.loki.max_age: %w", err)
			}
			maxAge = parsed
		} else {
			parsed, err := strconv.ParseInt(raw.Value, 10, 64)
			if err != nil {
				return fmt.Errorf("server.metrics.loki.max_age must be a duration such as 1h")
			}
			maxAge = time.Duration(parsed)
		}
	}
	c.MaxEntries = fields.MaxEntries
	if fields.MaxEntries == 0 {
		c.MaxEntries = 1000
	}
	c.MaxAge = maxAge
	if c.MaxAge <= 0 {
		c.MaxAge = time.Hour
	}
	return nil
}

func (c MetricsLokiConfig) MarshalYAML() (interface{}, error) {
	return struct {
		MaxEntries int    `yaml:"max_entries"`
		MaxAge     string `yaml:"max_age"`
	}{MaxEntries: c.MaxEntries, MaxAge: c.MaxAge.String()}, nil
}

func validateContactConfig(cfg *Config) error {
	contact := &cfg.Server.Pages.Contact
	contact.Captcha = strings.ToLower(strings.TrimSpace(contact.Captcha))
	if contact.Captcha == "" {
		contact.Captcha = "simple"
	}
	switch contact.Captcha {
	case "simple":
	case "recaptcha", "hcaptcha":
		if strings.TrimSpace(contact.CaptchaSiteKey) == "" || strings.TrimSpace(contact.CaptchaSecretKey) == "" {
			return fmt.Errorf("server.pages.contact.captcha_site_key and captcha_secret_key are required for %s", contact.Captcha)
		}
	default:
		return fmt.Errorf("server.pages.contact.captcha must be simple, recaptcha, or hcaptcha")
	}
	return nil
}

func resetInvalidNotificationConfig(cfg *Config, validationErr error) {
	defaults := DefaultConfig().Server.Notifications
	message := validationErr.Error()
	switch {
	case strings.Contains(message, "notifications.webui.position"):
		cfg.Server.Notifications.WebUI.Position = defaults.WebUI.Position
	case strings.Contains(message, "notifications.webui toast durations"):
		cfg.Server.Notifications.WebUI.Duration = defaults.WebUI.Duration
		cfg.Server.Notifications.WebUI.WarningDuration = defaults.WebUI.WarningDuration
	case strings.Contains(message, "disk_low.threshold_percent"):
		cfg.Server.Notifications.DiskLow.ThresholdPercent = defaults.DiskLow.ThresholdPercent
	case strings.Contains(message, "disk_low.check_interval"):
		cfg.Server.Notifications.DiskLow.CheckInterval = defaults.DiskLow.CheckInterval
	case strings.Contains(message, "disk_low.repeat"):
		cfg.Server.Notifications.DiskLow.Repeat = defaults.DiskLow.Repeat
	case strings.Contains(message, "email.from.email"):
		cfg.Server.Notifications.Email.From.Email = defaults.Email.From.Email
	case strings.Contains(message, "email.reply_to"):
		cfg.Server.Notifications.Email.ReplyTo = defaults.Email.ReplyTo
	default:
		cfg.Server.Notifications = defaults
	}
}

func validateNotificationConfig(cfg *Config) error {
	notifications := &cfg.Server.Notifications
	webui := &notifications.WebUI
	if webui.Position == "" {
		webui.Position = "top-right"
	}
	switch webui.Position {
	case "top-right", "top-left", "bottom-right", "bottom-left":
	default:
		return fmt.Errorf("server.notifications.webui.position must be top-right, top-left, bottom-right, or bottom-left")
	}
	if webui.Duration < 0 || webui.WarningDuration < 0 {
		return fmt.Errorf("server.notifications.webui toast durations cannot be negative")
	}
	disk := &notifications.DiskLow
	databaseError := &notifications.DatabaseError
	if databaseError.Failures < 1 {
		log.Printf("Warning: invalid server.notifications.database_error.failures; using 3")
		databaseError.Failures = 3
	}
	if duration, err := time.ParseDuration(databaseError.CheckInterval); err != nil || duration < time.Second {
		log.Printf("Warning: invalid server.notifications.database_error.check_interval; using 1m")
		databaseError.CheckInterval = "1m"
	}
	if duration, err := time.ParseDuration(databaseError.CheckInterval); err == nil && duration >= time.Second {
		if task, exists := cfg.Server.Scheduler.Tasks["database_check"]; exists {
			task.Schedule = "@every " + strings.TrimSpace(databaseError.CheckInterval)
			cfg.Server.Scheduler.Tasks["database_check"] = task
		}
	}
	if duration, err := time.ParseDuration(databaseError.Repeat); err != nil || duration <= 0 {
		log.Printf("Warning: invalid server.notifications.database_error.repeat; using 24h")
		databaseError.Repeat = "24h"
	}
	if disk.ThresholdPercent < 1 || disk.ThresholdPercent > 100 {
		return fmt.Errorf("server.notifications.disk_low.threshold_percent must be between 1 and 100")
	}
	if _, err := time.ParseDuration(disk.CheckInterval); err != nil || disk.CheckInterval == "" {
		return fmt.Errorf("server.notifications.disk_low.check_interval must be a valid duration")
	}
	if _, err := time.ParseDuration(disk.Repeat); err != nil || disk.Repeat == "" {
		return fmt.Errorf("server.notifications.disk_low.repeat must be a valid duration")
	}
	smtp := &notifications.Email.SMTP
	smtp.Host = strings.TrimSpace(smtp.Host)
	if smtp.Port == 0 {
		smtp.Port = 587
	}
	smtp.TLS = strings.ToLower(strings.TrimSpace(smtp.TLS))
	if smtp.TLS == "" {
		smtp.TLS = "auto"
	}
	switch smtp.TLS {
	case "auto", "tls", "starttls", "none":
	default:
		log.Printf("WARN: invalid server.notifications.email.smtp.tls; using auto")
		smtp.TLS = "auto"
	}
	if notifications.Email.From.Email != "" {
		parsed, err := mail.ParseAddress(notifications.Email.From.Email)
		if err != nil || parsed.Address != notifications.Email.From.Email {
			return fmt.Errorf("server.notifications.email.from.email must be a valid email address")
		}
	}
	if notifications.Email.ReplyTo != "" {
		parsed, err := mail.ParseAddress(notifications.Email.ReplyTo)
		if err != nil || parsed.Address != notifications.Email.ReplyTo {
			notifications.Email.ReplyTo = ""
			return fmt.Errorf("server.notifications.email.reply_to must be a valid email address")
		}
	}
	notifications.Email.Enabled = false
	return nil
}

func seedSMTPEnvironment(configPath string, cfg *Config) {
	values := []struct {
		env, key, value string
		secret          bool
	}{
		{"SMTP_HOST", "notify.email.smtp.host", strings.TrimSpace(os.Getenv("SMTP_HOST")), false},
		{"SMTP_USERNAME", "notify.email.smtp.user", strings.TrimSpace(os.Getenv("SMTP_USERNAME")), false},
		{"SMTP_PASSWORD", "notify.email.smtp.password", os.Getenv("SMTP_PASSWORD"), true},
		{"SMTP_FROM_NAME", "notify.email.from.name", strings.TrimSpace(os.Getenv("SMTP_FROM_NAME")), false},
		{"SMTP_FROM_EMAIL", "notify.email.from.address", strings.TrimSpace(os.Getenv("SMTP_FROM_EMAIL")), false},
	}
	for _, item := range values {
		if _, present := os.LookupEnv(item.env); !present || item.value == "" {
			continue
		}
		if err := persistConnectionSeed(configPath, item.key, item.value, item.secret); err != nil {
			log.Printf("WARN: cannot persist first-run %s setting", item.env)
		}
	}
	if value := strings.TrimSpace(os.Getenv("SMTP_HOST")); value != "" {
		cfg.Server.Notifications.Email.SMTP.Host = value
	}
	if value := strings.TrimSpace(os.Getenv("SMTP_USERNAME")); value != "" {
		cfg.Server.Notifications.Email.SMTP.Username = value
	}
	if value, present := os.LookupEnv("SMTP_PASSWORD"); present && value != "" {
		cfg.Server.Notifications.Email.SMTP.Password = value
	}
	if value := strings.TrimSpace(os.Getenv("SMTP_FROM_NAME")); value != "" {
		cfg.Server.Notifications.Email.From.Name = value
	}
	if value := strings.TrimSpace(os.Getenv("SMTP_FROM_EMAIL")); value != "" {
		cfg.Server.Notifications.Email.From.Email = value
	}
	if raw := strings.TrimSpace(os.Getenv("SMTP_PORT")); raw != "" {
		port, err := strconv.Atoi(raw)
		if err != nil || port < 1 || port > 65535 {
			log.Printf("WARN: invalid SMTP_PORT; ignoring the first-run value")
		} else if err := persistConnectionSeed(configPath, "notify.email.smtp.port", strconv.Itoa(port), false); err != nil {
			log.Printf("WARN: cannot persist first-run SMTP_PORT setting")
		} else {
			cfg.Server.Notifications.Email.SMTP.Port = port
		}
	}
	if value := strings.ToLower(strings.TrimSpace(os.Getenv("SMTP_TLS"))); value != "" {
		switch value {
		case "auto", "tls", "starttls", "none":
			if err := persistConnectionSeed(configPath, "notify.email.smtp.tls.mode", value, false); err != nil {
				log.Printf("WARN: cannot persist first-run SMTP_TLS setting")
			} else {
				cfg.Server.Notifications.Email.SMTP.TLS = value
			}
		default:
			log.Printf("WARN: invalid SMTP_TLS; ignoring the first-run value")
		}
	}
}

func validateI18NConfig(cfg *Config) {
	i18nConfig := &cfg.Server.I18N
	defaultLanguage := strings.ToLower(strings.TrimSpace(i18nConfig.DefaultLanguage))
	if !i18n.IsSupported(defaultLanguage) {
		log.Printf("Warning: invalid server.i18n.default_language; using en")
		defaultLanguage = "en"
	}
	i18nConfig.DefaultLanguage = defaultLanguage

	available := make([]string, 0, len(i18nConfig.AvailableLanguages))
	seen := make(map[string]bool, len(i18nConfig.AvailableLanguages))
	valid := len(i18nConfig.AvailableLanguages) > 0
	for _, language := range i18nConfig.AvailableLanguages {
		language = strings.ToLower(strings.TrimSpace(language))
		if !i18n.IsSupported(language) || seen[language] {
			valid = false
			break
		}
		seen[language] = true
		available = append(available, language)
	}
	for _, required := range []string{"en", "es", "fr", "de", "it", "ar"} {
		if !seen[required] {
			valid = false
			break
		}
	}
	if !valid {
		log.Printf("Warning: invalid server.i18n.available_languages; using all registered languages")
		available = i18n.Languages()
		seen = make(map[string]bool, len(available))
		for _, language := range available {
			seen[language] = true
		}
	}
	if !seen[defaultLanguage] {
		log.Printf("Warning: server.i18n.default_language is not in available_languages; using en")
		defaultLanguage = "en"
		i18nConfig.DefaultLanguage = defaultLanguage
	}
	i18nConfig.AvailableLanguages = available
}

func validateAnnouncementsConfig(cfg *Config) error {
	seen := make(map[string]struct{}, len(cfg.Web.Announcements.Messages))
	for index := range cfg.Web.Announcements.Messages {
		announcement := &cfg.Web.Announcements.Messages[index]
		announcement.ID = strings.TrimSpace(announcement.ID)
		if announcement.ID == "" || strings.ContainsAny(announcement.ID, ",\r\n") {
			return fmt.Errorf("web.announcements.messages[%d].id is required and cannot contain commas or newlines", index)
		}
		if _, exists := seen[announcement.ID]; exists {
			return fmt.Errorf("web.announcements.messages[%d].id is duplicated", index)
		}
		seen[announcement.ID] = struct{}{}
		announcement.Type = strings.ToLower(strings.TrimSpace(announcement.Type))
		if announcement.Type == "" {
			announcement.Type = "info"
		}
		switch announcement.Type {
		case "info", "warning", "error", "success":
		default:
			return fmt.Errorf("web.announcements.messages[%d].type must be info, warning, error, or success", index)
		}
		if strings.TrimSpace(announcement.Title) == "" || strings.TrimSpace(announcement.Message) == "" {
			return fmt.Errorf("web.announcements.messages[%d] requires title and message", index)
		}
		var start, end time.Time
		if announcement.Start != "" {
			parsed, err := time.Parse(time.RFC3339, announcement.Start)
			if err != nil {
				return fmt.Errorf("web.announcements.messages[%d].start must be ISO 8601 UTC", index)
			}
			start = parsed
		}
		if announcement.End != "" {
			parsed, err := time.Parse(time.RFC3339, announcement.End)
			if err != nil {
				return fmt.Errorf("web.announcements.messages[%d].end must be ISO 8601 UTC", index)
			}
			end = parsed
		}
		if !start.IsZero() && !end.IsZero() && !start.Before(end) {
			return fmt.Errorf("web.announcements.messages[%d].end must be after start", index)
		}
	}
	return nil
}

func validateGeoIPConfig(cfg *Config) {
	normalizeCodes := func(key string, values []string) []string {
		valid := make([]string, 0, len(values))
		seen := make(map[string]struct{}, len(values))
		for _, value := range values {
			code := strings.ToUpper(strings.TrimSpace(value))
			if len(code) != 2 || code[0] < 'A' || code[0] > 'Z' || code[1] < 'A' || code[1] > 'Z' {
				log.Printf("Warning: invalid %s country code; ignoring value", key)
				continue
			}
			if _, exists := seen[code]; exists {
				continue
			}
			seen[code] = struct{}{}
			valid = append(valid, code)
		}
		return valid
	}
	geoip := &cfg.Server.GeoIP
	geoip.DenyCountries = normalizeCodes("server.geoip.deny_countries", geoip.DenyCountries)
	geoip.AllowCountries = normalizeCodes("server.geoip.allow_countries", geoip.AllowCountries)
	if geoip.Presets == nil {
		geoip.Presets = map[string][]string{}
	}
	for name, codes := range geoip.Presets {
		geoip.Presets[name] = normalizeCodes("server.geoip.presets."+name, codes)
	}
}

func validateSecurityConfig(cfg *Config) error {
	for index := range cfg.Server.Security.Allowlist {
		entry := &cfg.Server.Security.Allowlist[index]
		value := strings.TrimSpace(entry.CIDR)
		valid := false
		if prefix, err := netip.ParsePrefix(value); err == nil {
			entry.CIDR = prefix.Masked().String()
			valid = true
		} else if address, addressErr := netip.ParseAddr(value); addressErr == nil {
			address = address.Unmap()
			entry.CIDR = netip.PrefixFrom(address, address.BitLen()).String()
			valid = true
		}
		if !valid {
			log.Printf("WARN: invalid server.security.allowlist[%d].cidr; entry skipped", index)
			entry.CIDR = ""
			continue
		}
		prefix, _ := netip.ParsePrefix(entry.CIDR)
		minimumBits := 8
		if prefix.Addr().Is6() {
			minimumBits = 16
		}
		if prefix.Bits() < minimumBits {
			log.Printf("WARN: invalid server.security.allowlist[%d].cidr; entry skipped", index)
			entry.CIDR = ""
		}
	}
	for index := range cfg.Server.Security.BlockedIPs {
		entry := &cfg.Server.Security.BlockedIPs[index]
		value := strings.TrimSpace(entry.CIDR)
		if prefix, err := netip.ParsePrefix(value); err == nil {
			entry.CIDR = prefix.Masked().String()
		} else if address, addressErr := netip.ParseAddr(value); addressErr == nil {
			address = address.Unmap()
			entry.CIDR = netip.PrefixFrom(address, address.BitLen()).String()
		} else {
			log.Printf("WARN: invalid server.security.blocked_ips[%d].cidr; entry skipped", index)
			entry.CIDR = ""
		}
	}
	return nil
}

func validateSchedulerConfig(cfg *Config) {
	defaults := defaultSchedulerConfig()
	if _, err := time.LoadLocation(cfg.Server.Scheduler.Timezone); err != nil {
		log.Printf("Warning: invalid server.scheduler.timezone; using %s", defaults.Timezone)
		cfg.Server.Scheduler.Timezone = defaults.Timezone
	}
	cfg.Server.Scheduler.CatchUpWindow = defaults.CatchUpWindow
	if cfg.Server.Scheduler.Tasks == nil {
		cfg.Server.Scheduler.Tasks = defaults.Tasks
		return
	}
	location, locationErr := time.LoadLocation(cfg.Server.Scheduler.Timezone)
	if locationErr != nil {
		location = time.Local
	}
	for name, fallback := range defaults.Tasks {
		task, exists := cfg.Server.Scheduler.Tasks[name]
		if !exists {
			cfg.Server.Scheduler.Tasks[name] = fallback
			continue
		}
		if !schedulerTaskHasConfigurableSchedule(name) {
			task.Schedule = fallback.Schedule
		} else if strings.TrimSpace(task.Schedule) == "" || !isSchedulerScheduleValid(task.Schedule, location) {
			log.Printf("Warning: invalid server.scheduler.%s.schedule; using default", name)
			task.Schedule = fallback.Schedule
		}
		if !schedulerTaskMayBeDisabled(name) && !task.Enabled {
			log.Printf("Warning: server.scheduler.%s.enabled cannot be disabled; using true", name)
			task.Enabled = true
		}
		task.RetryOnFail = fallback.RetryOnFail
		task.RetryDelay = fallback.RetryDelay
		task.Timeout = schedulerTaskDefaultTimeout(task.Schedule, location)
		cfg.Server.Scheduler.Tasks[name] = task
	}
}

func schedulerTaskHasConfigurableSchedule(name string) bool {
	switch name {
	case "geoip_update", "blocklist_update", "cve_update", "update_check", "backup_daily", "backup_hourly":
		return true
	default:
		return false
	}
}

func schedulerTaskDefaultTimeout(schedule string, location *time.Location) string {
	if location == nil {
		location = time.Local
	}
	now := time.Now()
	first, err := backgroundscheduler.NextTime(schedule, now, location)
	if err != nil {
		return time.Hour.String()
	}
	second, err := backgroundscheduler.NextTime(schedule, first.Add(time.Nanosecond), location)
	if err != nil {
		return time.Hour.String()
	}
	gap := second.Sub(first)
	if gap <= 0 {
		return time.Hour.String()
	}
	timeout := gap / 2
	if timeout < 10*time.Second {
		timeout = 10 * time.Second
	}
	if timeout > time.Hour {
		timeout = time.Hour
	}
	return timeout.String()
}

func isSchedulerScheduleValid(schedule string, location *time.Location) bool {
	_, err := backgroundscheduler.NextTime(schedule, time.Now(), location)
	return err == nil
}

func schedulerTaskMayBeDisabled(name string) bool {
	switch name {
	case "geoip_update", "blocklist_update", "cve_update", "update_check", "public_ip_refresh", "backup_daily", "backup_hourly":
		return true
	default:
		return false
	}
}

func validateUpdateConfig(cfg *Config) {
	branch := strings.ToLower(strings.TrimSpace(cfg.Server.Update.Branch))
	switch branch {
	case "daily", "rolling", "dev", "development":
		branch = "devel"
	case "", "stable", "beta", "devel":
	default:
		log.Printf("Warning: invalid server.update.branch value; using stable")
		branch = "stable"
	}
	cfg.Server.Update.Branch = branch
	if cfg.Server.Update.DeferDays < 0 || cfg.Server.Update.DeferDays > 365 {
		log.Printf("Warning: invalid server.update.defer_days value; using default")
		cfg.Server.Update.DeferDays = 0
	}
	cfg.Server.Update.CLIMinVersion = strings.TrimSpace(cfg.Server.Update.CLIMinVersion)
}

func sanitizeInvalidRateLimitValues(candidate, fallback, source *yaml.Node, sourcePath string) {
	paths := []struct {
		path  string
		valid func(int) bool
	}{
		{path: "limit.read.requests", valid: func(value int) bool { return value >= 1 && value <= 1_000_000 }},
		{path: "limit.read.window", valid: func(value int) bool { return value >= 1 && value <= 86400 }},
		{path: "limit.write.requests", valid: func(value int) bool { return value >= 1 && value <= 1_000_000 }},
		{path: "limit.write.window", valid: func(value int) bool { return value >= 1 && value <= 86400 }},
		{path: "limit.health.requests", valid: func(value int) bool { return value >= 1 && value <= 1_000_000 }},
		{path: "limit.health.window", valid: func(value int) bool { return value >= 1 && value <= 86400 }},
		{path: "limit.strict.requests", valid: func(value int) bool { return value >= 1 && value <= 1_000_000 }},
		{path: "limit.strict.window", valid: func(value int) bool { return value >= 1 && value <= 86400 }},
		{path: "limit.auth_failures.requests", valid: func(value int) bool { return value >= 1 && value <= 1_000_000 }},
		{path: "limit.auth_failures.window", valid: func(value int) bool { return value >= 1 && value <= 86400 }},
		{path: "limit.auth_failures.prefix_requests", valid: func(value int) bool { return value >= 1 && value <= 1_000_000 }},
		{path: "limit.auth_failures.global_requests", valid: func(value int) bool { return value >= 1 && value <= 1_000_000 }},
		{path: "limit.global_burst", valid: func(value int) bool { return value >= 1 && value <= 1_000_000 }},
	}
	for _, item := range paths {
		valueNode := mappingNodeValueAtPath(candidate, item.path)
		if valueNode == nil {
			continue
		}
		var value int
		if err := valueNode.Decode(&value); err == nil && item.valid(value) {
			continue
		}
		pathParts := strings.Split(item.path, ".")
		resetYAMLConfigPath(candidate, fallback, pathParts)
		line := yamlConfigLineAtPath(source, pathParts)
		log.Printf("WARN: %s:%d: %s has an invalid value; using the lower configuration layer", sourcePath, line, item.path)
	}
}

func validateRateLimitConfig(cfg *Config) {
	defaults := DefaultConfig().Limit
	validateRule := func(name string, rule *RateLimitRuleConfig, fallback RateLimitRuleConfig) {
		if rule.Requests < 1 || rule.Requests > 1_000_000 || rule.Window < 1 || rule.Window > 86400 {
			log.Printf("Warning: invalid limit.%s values; using defaults", name)
			*rule = fallback
		}
	}
	validateRule("read", &cfg.Limit.Read, defaults.Read)
	validateRule("write", &cfg.Limit.Write, defaults.Write)
	validateRule("health", &cfg.Limit.Health, defaults.Health)
	validateRule("strict", &cfg.Limit.Strict, defaults.Strict)
	validateRule("auth_failures", &cfg.Limit.AuthFailures, defaults.AuthFailures)
	if cfg.Limit.AuthFailures.PrefixRequests < 1 || cfg.Limit.AuthFailures.PrefixRequests > 1_000_000 {
		log.Printf("Warning: invalid limit.auth_failures.prefix_requests value; using default")
		cfg.Limit.AuthFailures.PrefixRequests = defaults.AuthFailures.PrefixRequests
	}
	if cfg.Limit.AuthFailures.GlobalRequests < 1 || cfg.Limit.AuthFailures.GlobalRequests > 1_000_000 {
		log.Printf("Warning: invalid limit.auth_failures.global_requests value; using default")
		cfg.Limit.AuthFailures.GlobalRequests = defaults.AuthFailures.GlobalRequests
	}
	if cfg.Limit.GlobalBurst < 1 || cfg.Limit.GlobalBurst > 1_000_000 {
		log.Printf("Warning: invalid limit.global_burst value; using default")
		cfg.Limit.GlobalBurst = defaults.GlobalBurst
	}
	if _, ok := parseDebugBodyLogSize(cfg.Limit.MaxBodySize); !ok {
		log.Printf("Warning: invalid limit.max_body_size value; using default")
		cfg.Limit.MaxBodySize = defaults.MaxBodySize
	}
	if cfg.Limit.MaxActiveRequests < 1 || cfg.Limit.MaxActiveRequests > 65536 {
		log.Printf("Warning: invalid limit.max_active_requests value; using default")
		cfg.Limit.MaxActiveRequests = defaults.MaxActiveRequests
	}
	for name, value := range map[string]*string{
		"read_timeout":  &cfg.Limit.ReadTimeout,
		"write_timeout": &cfg.Limit.WriteTimeout,
		"idle_timeout":  &cfg.Limit.IdleTimeout,
	} {
		duration, err := time.ParseDuration(strings.TrimSpace(*value))
		if err != nil || duration <= 0 {
			log.Printf("Warning: invalid limit.%s value; using default", name)
			switch name {
			case "read_timeout":
				*value = defaults.ReadTimeout
			case "write_timeout":
				*value = defaults.WriteTimeout
			case "idle_timeout":
				*value = defaults.IdleTimeout
			}
		}
	}
}

var proxyHeaderNamePattern = regexp.MustCompile(`^[!#$%&'*+\-.^_` + "`" + `|~0-9A-Za-z]{1,64}$`)

func validateTrustedProxiesConfig(cfg *Config) {
	defaults := DefaultConfig().Server.TrustedProxies
	if cfg.Server.TrustedProxies.IPHeader == "" {
		cfg.Server.TrustedProxies.IPHeader = defaults.IPHeader
	}
	header := strings.TrimSpace(cfg.Server.TrustedProxies.IPHeader)
	if !strings.EqualFold(header, "auto") && !proxyHeaderNamePattern.MatchString(header) {
		log.Printf("Warning: invalid server.proxy.ip_header value; using default")
		cfg.Server.TrustedProxies.IPHeader = defaults.IPHeader
	} else if strings.EqualFold(header, "auto") {
		cfg.Server.TrustedProxies.IPHeader = "auto"
	} else {
		cfg.Server.TrustedProxies.IPHeader = header
	}
	trusted := make([]string, 0, len(cfg.Server.TrustedProxies.Trusted))
	invalid := 0
	for _, entry := range cfg.Server.TrustedProxies.Trusted {
		entry = strings.TrimSpace(entry)
		if _, err := netip.ParseAddr(entry); err == nil {
			trusted = append(trusted, entry)
			continue
		}
		if prefix, err := netip.ParsePrefix(entry); err == nil && prefix == prefix.Masked() {
			trusted = append(trusted, entry)
			continue
		}
		invalid++
	}
	if invalid > 0 {
		log.Printf("Warning: ignored %d invalid server.proxy.trusted address(es); entries must be IP addresses or CIDRs", invalid)
	}
	cfg.Server.TrustedProxies.Trusted = trusted
}

func defaultMaxActiveRequests() int {
	value := runtime.NumCPU() * 64
	if value < 32 {
		return 32
	}
	if value > 4096 {
		return 4096
	}
	return value
}

func validateTokensConfig(cfg *Config) {
	defaults := DefaultConfig().Server.Tokens
	if cfg.Server.Tokens.MaxLinked < 1 {
		log.Printf("Warning: invalid server.tokens.max_linked value; using default")
		cfg.Server.Tokens.MaxLinked = defaults.MaxLinked
	}
	if _, err := parseTokenCookieMaxAge(cfg.Server.Tokens.CookieMaxAge); err != nil {
		log.Printf("Warning: invalid server.tokens.cookie_max_age value; using default")
		cfg.Server.Tokens.CookieMaxAge = defaults.CookieMaxAge
	}
	if cfg.Server.Tokens.IdlePurgeDays < 0 {
		log.Printf("Warning: invalid server.tokens.idle_purge_days value; using default")
		cfg.Server.Tokens.IdlePurgeDays = defaults.IdlePurgeDays
	}
}

func parseTokenCookieMaxAge(value string) (int, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if duration, err := time.ParseDuration(value); err == nil && duration > 0 {
		seconds := duration.Seconds()
		if seconds < 1 || seconds > float64(^uint(0)>>1) {
			return 0, fmt.Errorf("duration is outside the supported range")
		}
		return int(seconds), nil
	}
	if len(value) < 2 {
		return 0, fmt.Errorf("duration must include a positive value and unit")
	}
	unit := value[len(value)-1]
	amount, err := strconv.Atoi(value[:len(value)-1])
	if err != nil || amount < 1 {
		return 0, fmt.Errorf("duration must be positive")
	}
	var unitSeconds int64
	switch unit {
	case 'd':
		unitSeconds = int64((24 * time.Hour).Seconds())
	case 'y':
		unitSeconds = int64((365 * 24 * time.Hour).Seconds())
	default:
		return 0, fmt.Errorf("unsupported duration unit")
	}
	if int64(amount) > int64(^uint64(0)>>1)/unitSeconds {
		return 0, fmt.Errorf("duration is too large")
	}
	seconds := int64(amount) * unitSeconds
	if seconds > int64(^uint(0)>>1) {
		return 0, fmt.Errorf("duration is too large")
	}
	return int(seconds), nil
}

// Save atomically writes the configuration through an app-owned symlink target.
func Save(path string, cfg *Config) error {
	if _, err := os.Stat(filepath.Dir(path)); err != nil {
		return err
	}
	root, err := configYAMLNode(cfg)
	if err != nil {
		return err
	}
	root.HeadComment = serverConfigHeader
	data, err := yaml.Marshal(root)
	if err != nil {
		return err
	}
	temporaryFile, err := os.CreateTemp(filepath.Dir(path), ".config-save-*.tmp")
	if err != nil {
		return err
	}
	temporaryPath := temporaryFile.Name()
	defer func() {
		_ = os.Remove(temporaryPath)
		_ = os.Remove(temporaryPath + ".bak")
	}()
	if err := temporaryFile.Chmod(0o600); err != nil {
		_ = temporaryFile.Close()
		return err
	}
	if _, err := temporaryFile.Write(data); err != nil {
		_ = temporaryFile.Close()
		return err
	}
	if err := temporaryFile.Sync(); err != nil {
		_ = temporaryFile.Close()
		return err
	}
	if err := temporaryFile.Close(); err != nil {
		return err
	}
	return writeAtomicPrivateFile(path, data)
}
