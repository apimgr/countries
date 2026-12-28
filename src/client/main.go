// Package main implements the countries-cli client.
package main

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/apimgr/countries/src/common/display"
	"github.com/apimgr/countries/src/common/i18n"
	"github.com/apimgr/countries/src/config"
	"github.com/apimgr/countries/src/logging"
	"github.com/apimgr/countries/src/paths"
	"gopkg.in/yaml.v3"
)

var (
	Version      = "dev"
	CommitID     = "unknown"
	BuildDate    = "N/A"
	BuildEpoch   = "0"
	OfficialSite = ""
)

const (
	projectName  = "countries"
	internalOrg  = "apimgr"
	internalName = "countries"
)

const (
	maxResponseBytes    = 16 << 20
	maxRequestBodyBytes = 1 << 20
)

var (
	clientUICommand       bool
	clientProcessLanguage = "en"
)

type clientExitError struct {
	code int
	err  error
}

// HTTPStatusError carries response status and Retry-After metadata for retry decisions.
type HTTPStatusError struct {
	Status     int
	RetryAfter time.Duration
}

func (err *HTTPStatusError) Error() string {
	return fmt.Sprintf("http status %d", err.Status)
}

func (e clientExitError) Error() string { return e.err.Error() }
func (e clientExitError) Unwrap() error { return e.err }

func withClientExitCode(code int, err error) error {
	if err == nil {
		return nil
	}
	return clientExitError{code: code, err: err}
}

func clientExitCode(err error) int {
	var coded clientExitError
	if errors.As(err, &coded) {
		return coded.code
	}
	return 1
}

func clientHTTPExitCode(status int, apiError string) int {
	switch apiError {
	case "VALIDATION_FAILED":
		return 65
	case "NOT_FOUND":
		return 66
	case "UNAUTHORIZED", "FORBIDDEN":
		return 77
	}
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return 77
	case http.StatusNotFound:
		return 66
	case http.StatusBadRequest:
		return 65
	default:
		return 1
	}
}

type cliConfig struct {
	Server struct {
		Primary    string `yaml:"primary"`
		APIVersion string `yaml:"api_version"`
		Timeout    string `yaml:"timeout"`
		Retry      int    `yaml:"retry"`
		RetryDelay string `yaml:"retry_delay"`
		Token      string `yaml:"-"`
	} `yaml:"server"`
	Auth struct {
		Token     string `yaml:"token"`
		TokenFile string `yaml:"token_file"`
	} `yaml:"auth"`
	Debug    bool           `yaml:"debug"`
	Defaults map[string]any `yaml:"defaults"`
	Lang     string         `yaml:"-"`
	Display  struct {
		Mode string `yaml:"mode"`
	} `yaml:"display"`
	TUI struct {
		Enabled clientConfigBool `yaml:"enabled"`
		Mouse   clientConfigBool `yaml:"mouse"`
		Unicode clientConfigBool `yaml:"unicode"`
		Theme   string           `yaml:"theme"`
	} `yaml:"tui"`
	Update struct {
		Auto clientConfigBool `yaml:"auto"`
	} `yaml:"update"`
	Output struct {
		Format  string              `yaml:"format"`
		Color   clientOutputSetting `yaml:"color"`
		Emoji   clientOutputSetting `yaml:"emoji"`
		Pager   string              `yaml:"pager"`
		Quiet   clientConfigBool    `yaml:"quiet"`
		Verbose clientConfigBool    `yaml:"verbose"`
	} `yaml:"output"`
	Log struct {
		Level  string `yaml:"level"`
		File   string `yaml:"file"`
		Rotate string `yaml:"rotate"`
		Keep   string `yaml:"keep"`
	} `yaml:"log"`
	Cache struct {
		Enabled clientConfigBool `yaml:"enabled"`
		TTL     string           `yaml:"ttl"`
		MaxSize string           `yaml:"max_size"`
	} `yaml:"cache"`
}

type clientConfigBool struct {
	Value bool
	Set   bool
}

func (value clientConfigBool) MarshalYAML() (any, error) {
	return value.Value, nil
}

func (value *clientConfigBool) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		return errors.New("configuration boolean must be a scalar")
	}
	parsed, err := config.ParseBool(node.Value, false)
	if err != nil {
		return err
	}
	*value = clientConfigBool{Value: parsed, Set: true}
	return nil
}

type clientOutputSetting struct {
	Value bool
	Set   bool
}

func (setting clientOutputSetting) MarshalYAML() (any, error) {
	if !setting.Set {
		return "auto", nil
	}
	return setting.Value, nil
}

func (setting *clientOutputSetting) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		return errors.New("output setting must be a scalar")
	}
	if strings.EqualFold(strings.TrimSpace(node.Value), "auto") {
		*setting = clientOutputSetting{}
		return nil
	}
	value, err := config.ParseBool(node.Value, false)
	if err != nil {
		return err
	}
	*setting = clientOutputSetting{Value: value, Set: true}
	return nil
}

type country struct {
	Name struct {
		Common   string `json:"common"`
		Official string `json:"official"`
	} `json:"name"`
	CCA2      string    `json:"cca2"`
	CCA3      string    `json:"cca3"`
	Capital   []string  `json:"capital"`
	Region    string    `json:"region"`
	Timezones []string  `json:"timezones"`
	LatLng    []float64 `json:"latlng"`
}

type apiEnvelope struct {
	Success    bool            `json:"success"`
	OK         bool            `json:"ok"`
	Data       json.RawMessage `json:"data"`
	Error      string          `json:"error"`
	Message    string          `json:"message"`
	Count      int             `json:"count"`
	Total      int             `json:"total"`
	Pagination struct {
		Total int `json:"total"`
	} `json:"pagination"`
}

type options struct {
	server    string
	token     string
	tokenFile string
	config    string
	lang      string
	shell     string
	output    string
	color     string
	update    string
	debug     bool
	version   bool
	help      bool
}

type clientRequestOptions struct {
	APIVersion string
	Retries    int
	RetryDelay time.Duration
	LogManager *logging.Manager
	Cache      *cliResponseCache
}

func clientText(lang, key string) string {
	return i18n.Translate(lang, "client."+key)
}

func clientTextFormat(lang, key string, args map[string]string) string {
	return i18n.TranslateFormat(lang, "client."+key, args)
}

func clientWrap(key string, err error) error {
	return fmt.Errorf("%s: %w", clientText(clientProcessLanguage, key), err)
}

func localizedFlagError(lang string, err error) error {
	message := err.Error()
	if strings.HasPrefix(message, "flag provided but not defined: ") {
		flag := strings.TrimPrefix(message, "flag provided but not defined: ")
		return errors.New(clientTextFormat(lang, "flag.unknown", map[string]string{"flag": flag}))
	}
	if strings.HasPrefix(message, "flag needs an argument: ") {
		flag := strings.TrimPrefix(message, "flag needs an argument: ")
		return errors.New(clientTextFormat(lang, "flag.needs_argument", map[string]string{"flag": flag}))
	}
	if strings.HasPrefix(message, "invalid value ") {
		separator := strings.Index(message, " for flag ")
		if separator > 0 {
			value := strings.Trim(strings.TrimPrefix(message[:separator], "invalid value "), "\"'")
			rest := strings.TrimPrefix(message[separator+len(" for flag "):], "-")
			flag := rest
			if end := strings.Index(flag, ":"); end >= 0 {
				flag = flag[:end]
			}
			return errors.New(clientTextFormat(lang, "flag.invalid_value", map[string]string{"flag": "--" + flag, "value": value}))
		}
	}
	return errors.New(clientText(lang, "flag.parse_error"))
}

func main() {
	clientProcessLanguage = selectLanguage("", "")
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, clientTextFormat(clientProcessLanguage, "error.prefix", map[string]string{"message": err.Error()}))
		os.Exit(clientExitCode(err))
	}
}

func run(args []string, stdout, stderr io.Writer) (retErr error) {
	fs := flag.NewFlagSet(projectName+"-cli", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts options
	fs.StringVar(&opts.server, "server", "", "Server base URL")
	fs.StringVar(&opts.token, "token", "", "API token for authenticated operations")
	fs.StringVar(&opts.tokenFile, "token-file", "", "Read API token from file")
	fs.StringVar(&opts.config, "config", "", "Config profile or YAML file")
	fs.StringVar(&opts.lang, "lang", "", "Language for output")
	fs.StringVar(&opts.shell, "shell", "", "Shell integration: completions, init, or help")
	fs.StringVar(&opts.output, "format", "", "Output format: table, plain, json")
	fs.StringVar(&opts.color, "color", "auto", "Color output: auto, on, off")
	fs.StringVar(&opts.update, "update", "", "Check updates or update the CLI: check, yes")
	fs.BoolVar(&opts.debug, "debug", false, "Print request diagnostics to stderr")
	fs.BoolVar(&opts.version, "version", false, "Print version information")
	fs.BoolVar(&opts.help, "help", false, "Show help")
	fs.BoolVar(&opts.help, "h", false, "Show help")
	var shortVersion bool
	fs.BoolVar(&shortVersion, "v", false, "Print version information")
	if err := fs.Parse(args); err != nil {
		lang := selectLanguage(opts.lang, "")
		clientProcessLanguage = lang
		return withClientExitCode(2, localizedFlagError(lang, err))
	}
	clientProcessLanguage = selectLanguage(opts.lang, "")
	if opts.help {
		return withClientExitCode(74, printHelpLanguage(stdout, clientProcessLanguage))
	}
	if opts.version || shortVersion {
		return withClientExitCode(74, printVersionLanguage(stdout, clientProcessLanguage))
	}
	configPath, err := resolveConfigPath(opts.config)
	if err != nil {
		return withClientExitCode(78, err)
	}
	cfg, err := loadConfigAt(configPath)
	if err != nil {
		return withClientExitCode(78, err)
	}
	lang := selectLanguage(opts.lang, clientLanguageDefault(cfg))
	clientProcessLanguage = lang
	if cfg.Defaults == nil {
		cfg.Defaults = make(map[string]any)
	}
	cfg.Defaults["lang"] = lang
	clientLogger, err := openClientLogger(cfg.Log, stderr)
	if err != nil {
		return withClientExitCode(74, err)
	}
	defer func() {
		if err := clientLogger.Close(); err != nil && retErr == nil {
			retErr = withClientExitCode(74, err)
		}
	}()
	diagnostics := stderr
	if cfg.Output.Quiet.Value {
		diagnostics = io.Discard
	}
	requestTimeout := 30 * time.Second
	timeoutValue := strings.TrimSpace(cfg.Server.Timeout)
	if value := strings.TrimSpace(os.Getenv("COUNTRIES_SERVER_TIMEOUT")); value != "" {
		timeoutValue = value
	}
	if timeoutValue != "" {
		parsedTimeout, parseErr := time.ParseDuration(timeoutValue)
		if parseErr != nil || parsedTimeout <= 0 {
			return withClientExitCode(78, fmt.Errorf("invalid server.timeout value %q", timeoutValue))
		}
		requestTimeout = parsedTimeout
	}
	if err := writePendingClientUpdateEvent(stderr, clientLogger); err != nil {
		return withClientExitCode(74, err)
	}
	if opts.shell != "" {
		shellArgs := append([]string{"--shell", opts.shell}, fs.Args()...)
		_, err := shellCommand(shellArgs, stdout, lang)
		return err
	}
	if _, statErr := os.Stat(configPath); errors.Is(statErr, os.ErrNotExist) {
		cfg.Output.Format = "table"
		if err := saveConfigAt(cfg, configPath); err != nil {
			return withClientExitCode(78, err)
		}
	} else if statErr != nil {
		return withClientExitCode(78, clientWrap("error.config_read", statErr))
	}
	if err := validateColor(opts.color, lang); err != nil {
		return withClientExitCode(2, err)
	}
	debugEnabled := cfg.Debug
	if value, exists := os.LookupEnv("COUNTRIES_DEBUG"); exists {
		parsed, parseErr := config.ParseBool(value, true)
		if parseErr != nil {
			return withClientExitCode(2, errors.New(clientTextFormat(lang, "flag.invalid_value", map[string]string{"flag": "COUNTRIES_DEBUG", "value": value})))
		}
		debugEnabled = parsed
	}
	if opts.debug {
		debugEnabled = true
	}
	emojiSetting, emojiErr := resolveClientEmojiSetting(cfg.Output.Emoji)
	if emojiErr != nil {
		return withClientExitCode(2, errors.New(clientTextFormat(lang, "flag.invalid_value", map[string]string{"flag": "COUNTRIES_OUTPUT_EMOJI", "value": strings.TrimSpace(os.Getenv("COUNTRIES_OUTPUT_EMOJI"))})))
	}
	cfg.Output.Emoji = emojiSetting
	validServer := func(value string) (string, bool) {
		normalized, normalizeErr := normalizeBaseURL(strings.TrimSpace(value), lang)
		return normalized, normalizeErr == nil
	}
	baseURL, selectedSource, triedServers, serverErr := resolveClientServer(opts.server, cfg.Server.Primary, OfficialSite, os.Getenv("COUNTRIES_SERVER_PRIMARY"), os.Getenv("DOMAIN"), os.Getenv("PORT"), lang)
	if serverErr != nil {
		return serverErr
	}
	if selectedSource == "--server" {
		configuredServer, configuredServerValid := validServer(cfg.Server.Primary)
		if !configuredServerValid || checkClientAutodiscover(configuredServer, lang) != nil {
			if err := persistClientSettings(configPath, &baseURL, nil); err != nil {
				return withClientExitCode(78, err)
			}
			cfg.Server.Primary = baseURL
		}
	}
	pos := fs.Args()
	mode, modeErr := clientDisplayMode(cfg.Display.Mode, len(pos) == 0 && opts.update == "", stdout, lang)
	if len(pos) == 0 && opts.update == "" && !cfg.TUI.Enabled.Value {
		mode = "cli"
		modeErr = nil
	}
	if modeErr != nil {
		if baseURL == "" && len(pos) == 0 && opts.update == "" {
			return withClientExitCode(2, errors.New(clientSetupConfigGuidance(lang)))
		}
		return withClientExitCode(2, modeErr)
	}
	interactive := mode == "gui" || mode == "tui"
	interactiveUpdate := interactiveTerminal(stdout) || interactive
	if baseURL == "" && interactive {
		return runInteractive(baseURL, &cfg, configPath, os.Stdin, stdout, stderr)
	}
	if baseURL == "" {
		return withClientExitCode(2, errors.New(clientServerResolutionError(lang, triedServers)))
	}
	if cfg.Output.Verbose.Value {
		if _, err := fmt.Fprintln(diagnostics, i18n.TranslateFormat(lang, "client.verbose.server", map[string]string{"server": baseURL})); err != nil {
			return withClientExitCode(74, err)
		}
	}

	format := opts.output
	if format == "" {
		format = strings.TrimSpace(os.Getenv("COUNTRIES_OUTPUT_FORMAT"))
	}
	if format == "" {
		format = cfg.Output.Format
	}
	if format == "" {
		format = "table"
	}
	if format != "table" && format != "plain" && format != "json" {
		return withClientExitCode(2, errors.New(clientTextFormat(lang, "error.output_invalid", map[string]string{"format": format})))
	}
	var configuredColor *bool
	if cfg.Output.Color.Set {
		configuredColor = &cfg.Output.Color.Value
	}
	if value, exists := os.LookupEnv("COUNTRIES_OUTPUT_COLOR"); exists {
		if strings.EqualFold(strings.TrimSpace(value), "auto") {
			configuredColor = nil
		} else if enabled, parseErr := config.ParseBool(value, true); parseErr == nil {
			configuredColor = &enabled
		}
	}
	validToken := func(value string) bool {
		value = strings.TrimSpace(value)
		if len(value) != 36 || (!strings.HasPrefix(value, "own_") && !strings.HasPrefix(value, "adm_")) {
			return false
		}
		for _, r := range value[4:] {
			if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') {
				return false
			}
		}
		return true
	}
	flagToken := strings.TrimSpace(opts.token)
	flagTokenValid := flagToken != "" && validToken(flagToken)
	if flagToken != "" && !flagTokenValid {
		if _, err := fmt.Fprintln(diagnostics, "Warning: invalid --token value; keeping the configured token."); err != nil {
			return withClientExitCode(74, err)
		}
	}
	configuredToken := cfg.Auth.Token
	if configuredToken == "" {
		configuredToken = cfg.Server.Token
	}
	if flagTokenValid && !validToken(configuredToken) {
		valid, checkErr := checkClientTokenWithTimeout(baseURL, flagToken, lang, requestTimeout, clientRequestOptions{APIVersion: cfg.Server.APIVersion, Retries: cfg.Server.Retry, RetryDelay: mustClientDuration(cfg.Server.RetryDelay)})
		if checkErr == nil && valid {
			if err := persistClientSettings(configPath, nil, &flagToken); err != nil {
				return withClientExitCode(78, err)
			}
			cfg.Server.Token = flagToken
			cfg.Auth.Token = flagToken
		}
	} else if flagTokenValid && validToken(configuredToken) {
		configuredValid, checkErr := checkClientTokenWithTimeout(baseURL, configuredToken, lang, requestTimeout, clientRequestOptions{APIVersion: cfg.Server.APIVersion, Retries: cfg.Server.Retry, RetryDelay: mustClientDuration(cfg.Server.RetryDelay)})
		if checkErr == nil && !configuredValid {
			flagValid, flagErr := checkClientTokenWithTimeout(baseURL, flagToken, lang, requestTimeout, clientRequestOptions{APIVersion: cfg.Server.APIVersion, Retries: cfg.Server.Retry, RetryDelay: mustClientDuration(cfg.Server.RetryDelay)})
			if flagErr == nil && flagValid {
				if err := persistClientSettings(configPath, nil, &flagToken); err != nil {
					return withClientExitCode(78, err)
				}
				cfg.Server.Token = flagToken
				cfg.Auth.Token = flagToken
			}
		}
	}
	token := ""
	if flagTokenValid {
		token = flagToken
	}
	tokenFile := resolveClientTokenFile(opts.tokenFile, cfg.Auth.TokenFile, paths.GetConfigDir(internalName))
	if token == "" && tokenFile != "" {
		data, readErr := os.ReadFile(tokenFile)
		if readErr != nil {
			return withClientExitCode(74, clientWrap("error.read_token_file", readErr))
		}
		candidate := strings.TrimSpace(string(data))
		if validToken(candidate) {
			token = candidate
		} else {
			if _, err := fmt.Fprintln(diagnostics, "Warning: token file does not contain a valid token."); err != nil {
				return withClientExitCode(74, err)
			}
		}
	}
	if token == "" {
		candidate := strings.TrimSpace(os.Getenv("COUNTRIES_TOKEN"))
		if candidate == "" {
			candidate = strings.TrimSpace(os.Getenv("TOKEN"))
		}
		if validToken(candidate) {
			token = candidate
		}
	}
	if token == "" && validToken(configuredToken) {
		token = configuredToken
	}
	if opts.update != "" && opts.update != "check" && opts.update != "yes" {
		return withClientExitCode(2, errors.New(clientText(lang, "error.update_invalid")))
	}
	if !clientUICommand {
		var guiUpdatePrompt func(string, string) (bool, error)
		if mode == "gui" {
			guiUpdatePrompt = promptClientUpdateGUI
		}
		if err := checkAndApplyClientUpdateWithPromptTimeout(baseURL, token, opts.update, cfg.Update.Auto.Value, interactiveUpdate, os.Stdin, stdout, stderr, []string{lang}, guiUpdatePrompt, requestTimeout, clientRequestOptions{APIVersion: cfg.Server.APIVersion, Retries: cfg.Server.Retry, RetryDelay: mustClientDuration(cfg.Server.RetryDelay), LogManager: clientLogger}); err != nil {
			if opts.update != "" || strings.Contains(err.Error(), "this CLI is too old") {
				return err
			}
			if _, writeErr := fmt.Fprintln(diagnostics, clientTextFormat(lang, "error.update_warning", map[string]string{"message": err.Error()})); writeErr != nil {
				return withClientExitCode(74, writeErr)
			}
		}
	}
	if opts.update == "check" || opts.update == "yes" && len(pos) == 0 {
		return nil
	}
	if interactive {
		return runInteractive(baseURL, &cfg, configPath, os.Stdin, stdout, stderr)
	}
	pagerDestination := stdout
	pagerFormat := format
	var commandOutput bytes.Buffer
	stdout = &commandOutput
	defer func() {
		if commandOutput.Len() == 0 {
			return
		}
		if err := writeClientOutputWithPager(pagerDestination, cfg.Output.Pager, pagerFormat, commandOutput.Bytes()); err != nil && retErr == nil {
			retErr = withClientExitCode(74, err)
		}
	}()

	if len(pos) == 0 {
		return withClientExitCode(2, errors.New(clientTextFormat(lang, "error.command_required", map[string]string{"binary": filepath.Base(os.Args[0])})))
	}
	command := strings.ToLower(pos[0])
	args = pos[1:]
	if command == "request" {
		pagerFormat = "json"
	}
	forceSearch := command == "--"
	if forceSearch {
		if len(args) == 0 {
			return withClientExitCode(2, errors.New(clientText(lang, "usage.search")))
		}
		command = "search"
	} else if !contains(clientCommands, command) {
		command = "search"
		args = pos
	}
	client := &http.Client{Timeout: requestTimeout}
	var responseCache *cliResponseCache
	if cfg.Cache.Enabled.Value {
		maxSize, _ := parseClientCacheSize(cfg.Cache.MaxSize)
		responseCache = newCLIResponseCache(paths.GetCacheDir(internalName), mustClientDuration(cfg.Cache.TTL), maxSize)
	}
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	fetch := func(path string, target interface{}) (result apiEnvelope, retErr error) {
		endpoint := baseURL + path
		started := time.Now()
		if debugEnabled {
			if _, err := fmt.Fprintf(diagnostics, "GET %s\n", endpoint); err != nil {
				return apiEnvelope{}, withClientExitCode(74, clientWrap("error.write_request_diagnostics", err))
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return apiEnvelope{}, clientWrap("error.create_request", err)
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Accept-Language", lang)
		req.Header.Set("User-Agent", projectName+"-cli/"+Version)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		var resp *http.Response
		if responseCache != nil {
			resp, err = responseCache.Do(ctx, client, req, cfg.Server.Retry, mustClientDuration(cfg.Server.RetryDelay), token)
		} else {
			resp, err = clientDoWithRetry(ctx, client, req, cfg.Server.Retry, mustClientDuration(cfg.Server.RetryDelay))
		}
		if err != nil {
			return apiEnvelope{}, withClientExitCode(69, clientWrap("error.request_failed", err))
		}
		if cfg.Output.Verbose.Value {
			fields := map[string]string{"method": http.MethodGet, "path": path, "request_id": resp.Header.Get("X-Request-ID"), "elapsed": time.Since(started).Round(time.Millisecond).String()}
			if _, err := fmt.Fprintln(diagnostics, i18n.TranslateFormat(lang, "client.verbose.request", fields)); err != nil {
				_ = resp.Body.Close()
				return apiEnvelope{}, withClientExitCode(74, err)
			}
		}
		defer func() {
			if err := resp.Body.Close(); err != nil && retErr == nil {
				retErr = withClientExitCode(74, clientWrap("error.close_server_response", err))
			}
		}()
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
		if err != nil {
			return apiEnvelope{}, withClientExitCode(69, clientWrap("error.read_response", err))
		}
		if len(body) > maxResponseBytes {
			return apiEnvelope{}, withClientExitCode(65, errors.New(clientText(lang, "error.response_too_large")))
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			var envelope apiEnvelope
			code := clientHTTPExitCode(resp.StatusCode, "")
			if json.Unmarshal(body, &envelope) == nil {
				code = clientHTTPExitCode(resp.StatusCode, envelope.Error)
			}
			if envelope.Message != "" {
				return apiEnvelope{}, withClientExitCode(code, errors.New(clientTextFormat(lang, "error.server_http_message", map[string]string{"status": strconv.Itoa(resp.StatusCode), "message": envelope.Message})))
			}
			return apiEnvelope{}, withClientExitCode(code, errors.New(clientTextFormat(lang, "error.server_http", map[string]string{"status": strconv.Itoa(resp.StatusCode)})))
		}
		var envelope apiEnvelope
		if err := json.Unmarshal(body, &envelope); err != nil {
			return apiEnvelope{}, withClientExitCode(65, clientWrap("error.decode_server_response", err))
		}
		if !envelope.OK && !envelope.Success && envelope.Error != "" {
			return apiEnvelope{}, withClientExitCode(clientHTTPExitCode(resp.StatusCode, envelope.Error), fmt.Errorf("%s: %s", envelope.Error, envelope.Message))
		}
		if target != nil && len(envelope.Data) > 0 {
			if err := json.Unmarshal(envelope.Data, target); err != nil {
				return apiEnvelope{}, withClientExitCode(65, clientWrap("error.decode_response_data", err))
			}
		}
		return envelope, nil
	}
	if command == "request" {
		if len(args) < 2 {
			return withClientExitCode(2, errors.New(clientText(lang, "usage.request")))
		}
		body := ""
		if len(args) > 2 {
			body = strings.Join(args[2:], " ")
		}
		responseBody, err := executeClientAPIRequestWithTimeout(baseURL, token, args[0], args[1], body, lang, requestTimeout, clientRequestOptions{APIVersion: cfg.Server.APIVersion, Retries: cfg.Server.Retry, RetryDelay: mustClientDuration(cfg.Server.RetryDelay), Cache: responseCache})
		if err != nil {
			return err
		}
		if len(responseBody) > 0 {
			if _, err := stdout.Write(responseBody); err != nil {
				return withClientExitCode(74, err)
			}
			if responseBody[len(responseBody)-1] != '\n' {
				_, err := io.WriteString(stdout, "\n")
				return withClientExitCode(74, err)
			}
		}
		return nil
	}

	switch command {
	case "list":
		items := make([]country, 0)
		for page := 1; ; page++ {
			var current []country
			envelope, err := fetch(fmt.Sprintf("%s?page=%d&limit=250", clientAPIPath(cfg.Server.APIVersion, "countries"), page), &current)
			if err != nil {
				return err
			}
			items = append(items, current...)
			if len(current) == 0 || envelope.Pagination.Total == 0 || len(items) >= envelope.Pagination.Total {
				break
			}
		}
		return withClientExitCode(74, printCountriesLanguage(stdout, items, format, colorEnabled(opts.color, configuredColor, pagerDestination), lang))
	case "get":
		if len(args) != 1 {
			return withClientExitCode(2, errors.New(clientText(lang, "usage.get")))
		}
		var item country
		_, err := fetch(clientAPIPath(cfg.Server.APIVersion, "countries/")+url.PathEscape(strings.ToUpper(args[0])), &item)
		if err != nil {
			return err
		}
		return withClientExitCode(74, printCountriesLanguage(stdout, []country{item}, format, colorEnabled(opts.color, configuredColor, pagerDestination), lang))
	case "search":
		if len(args) == 0 {
			return withClientExitCode(2, errors.New(clientText(lang, "usage.search")))
		}
		query := url.QueryEscape(strings.Join(args, " "))
		var items []country
		_, err := fetch(clientAPIPath(cfg.Server.APIVersion, "countries/search?q="+query), &items)
		if err != nil {
			return err
		}
		return withClientExitCode(74, printCountriesLanguage(stdout, items, format, colorEnabled(opts.color, configuredColor, pagerDestination), lang))
	case "nearest":
		if len(args) != 2 {
			return withClientExitCode(2, errors.New(clientText(lang, "usage.nearest")))
		}
		lat, err := parseCoordinate(args[0], -90, 90, lang)
		if err != nil {
			return withClientExitCode(2, errors.New(clientTextFormat(lang, "error.field", map[string]string{"field": clientText(lang, "field.latitude"), "message": err.Error()})))
		}
		lon, err := parseCoordinate(args[1], -180, 180, lang)
		if err != nil {
			return withClientExitCode(2, errors.New(clientTextFormat(lang, "error.field", map[string]string{"field": clientText(lang, "field.longitude"), "message": err.Error()})))
		}
		var result map[string]interface{}
		_, err = fetch(fmt.Sprintf("%s?lat=%s&lon=%s", clientAPIPath(cfg.Server.APIVersion, "coordinates"), url.QueryEscape(lat), url.QueryEscape(lon)), &result)
		if err != nil {
			return err
		}
		return withClientExitCode(74, printJSON(stdout, result, format))
	case "nearby":
		if len(args) != 3 {
			return withClientExitCode(2, errors.New(clientText(lang, "usage.nearby")))
		}
		lat, err := parseCoordinate(args[0], -90, 90, lang)
		if err != nil {
			return withClientExitCode(2, errors.New(clientTextFormat(lang, "error.field", map[string]string{"field": clientText(lang, "field.latitude"), "message": err.Error()})))
		}
		lon, err := parseCoordinate(args[1], -180, 180, lang)
		if err != nil {
			return withClientExitCode(2, errors.New(clientTextFormat(lang, "error.field", map[string]string{"field": clientText(lang, "field.longitude"), "message": err.Error()})))
		}
		radius, err := parseCoordinate(args[2], 0, 20038, lang)
		if err != nil {
			return withClientExitCode(2, errors.New(clientTextFormat(lang, "error.field", map[string]string{"field": clientText(lang, "field.radius"), "message": err.Error()})))
		}
		var result interface{}
		_, err = fetch(fmt.Sprintf("%s?lat=%s&lon=%s&radius=%s", clientAPIPath(cfg.Server.APIVersion, "nearby"), url.QueryEscape(lat), url.QueryEscape(lon), url.QueryEscape(radius)), &result)
		if err != nil {
			return err
		}
		return withClientExitCode(74, printJSON(stdout, result, format))
	case "stats":
		var result interface{}
		_, err := fetch(clientAPIPath(cfg.Server.APIVersion, "stats"), &result)
		if err != nil {
			return err
		}
		return withClientExitCode(74, printJSON(stdout, result, format))
	default:
		return withClientExitCode(2, errors.New(clientTextFormat(lang, "error.command_unknown", map[string]string{"command": command, "binary": filepath.Base(os.Args[0])})))
	}
}

func resolveClientTokenFile(flagValue, configuredValue, configDir string) string {
	if flagValue != "" {
		return flagValue
	}
	if configuredValue == "" || filepath.IsAbs(configuredValue) {
		return configuredValue
	}
	return filepath.Join(configDir, configuredValue)
}

func checkClientToken(serverURL, token, lang string) (valid bool, resultErr error) {
	return checkClientTokenWithTimeout(serverURL, token, lang, 5*time.Second)
}

func checkClientTokenWithTimeout(serverURL, token, lang string, timeout time.Duration, requestOptions ...clientRequestOptions) (valid bool, resultErr error) {
	options := clientRequestOptions{APIVersion: "v1", Retries: 3, RetryDelay: time.Second}
	if len(requestOptions) > 0 {
		options = requestOptions[0]
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, serverURL+clientAPIPath(clientAPIVersion([]string{options.APIVersion}), "server/auth/check"), nil)
	if err != nil {
		return false, clientWrap("error.create_request", err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Accept-Language", lang)
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := clientDoWithRetry(ctx, &http.Client{Timeout: timeout}, request, options.Retries, options.RetryDelay)
	if err != nil {
		return false, clientWrap("error.request_failed", err)
	}
	defer func() {
		if err := response.Body.Close(); err != nil && resultErr == nil {
			resultErr = clientWrap("error.close_server_response", err)
		}
	}()
	switch response.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return false, nil
	default:
		return false, fmt.Errorf("%s: HTTP %d", clientText(lang, "error.request_failed"), response.StatusCode)
	}
}

type clientServerCandidate struct {
	value    string
	source   string
	explicit bool
	domain   bool
}

func resolveClientServer(flagServer, configuredServer, officialSite, primaryEnv, domainEnv, portEnv, lang string) (string, string, []string, error) {
	candidates := make([]clientServerCandidate, 0, 5)
	if strings.TrimSpace(flagServer) != "" {
		candidates = append(candidates, clientServerCandidate{value: flagServer, source: "--server", explicit: true})
	}
	if strings.TrimSpace(primaryEnv) != "" {
		candidates = append(candidates, clientServerCandidate{value: primaryEnv, source: "COUNTRIES_SERVER_PRIMARY", explicit: true})
	}
	if strings.TrimSpace(domainEnv) != "" {
		candidates = append(candidates, clientServerCandidate{value: domainEnv, source: "DOMAIN", explicit: true, domain: true})
	}
	if strings.TrimSpace(configuredServer) != "" {
		candidates = append(candidates, clientServerCandidate{value: configuredServer, source: "server.primary"})
	}
	if strings.TrimSpace(officialSite) != "" {
		candidates = append(candidates, clientServerCandidate{value: officialSite, source: "OfficialSite"})
	}

	tried := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		raw := strings.TrimSpace(candidate.value)
		if candidate.domain {
			var err error
			raw, err = domainServerURL(raw, portEnv, lang)
			if err != nil {
				failure := fmt.Sprintf("%s (%s): %v", candidate.source, candidate.value, err)
				if candidate.explicit {
					return "", "", tried, withClientExitCode(2, errors.New(failure))
				}
				tried = append(tried, failure)
				continue
			}
		}
		serverURL, err := normalizeBaseURL(raw, lang)
		errorCode := 2
		if err == nil {
			err = checkClientAutodiscover(serverURL, lang)
			errorCode = 69
		}
		if err != nil {
			failure := fmt.Sprintf("%s (%s): %v", candidate.source, raw, err)
			if candidate.explicit {
				return "", "", tried, withClientExitCode(errorCode, errors.New(failure))
			}
			tried = append(tried, failure)
			continue
		}
		return serverURL, candidate.source, tried, nil
	}
	return "", "", tried, nil
}

func domainServerURL(domain, portValue, lang string) (string, error) {
	if strings.HasPrefix(strings.ToLower(domain), "http://") || strings.HasPrefix(strings.ToLower(domain), "https://") {
		return normalizeBaseURL(domain, lang)
	}
	if strings.ContainsAny(domain, "/?#@") {
		return "", errors.New(clientText(lang, "error.url_invalid"))
	}
	port := strings.TrimSpace(portValue)
	scheme := "https"
	if port != "" {
		parsedPort, err := strconv.Atoi(port)
		if err != nil || parsedPort < 1 || parsedPort > 65535 {
			return "", errors.New(clientText(lang, "error.url_invalid"))
		}
		if parsedPort == 80 {
			scheme = "http"
		}
		host := strings.Trim(domain, "[]")
		if parsedHost, _, splitErr := net.SplitHostPort(domain); splitErr == nil {
			host = parsedHost
		}
		domain = net.JoinHostPort(host, port)
	} else if net.ParseIP(strings.Trim(domain, "[]")) != nil {
		domain = "[" + strings.Trim(domain, "[]") + "]"
	}
	return normalizeBaseURL(scheme+"://"+domain, lang)
}

func checkClientAutodiscover(serverURL, lang string) (resultErr error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, serverURL+"/api/autodiscover", nil)
	if err != nil {
		return clientWrap("error.create_request", err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Accept-Language", lang)
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return clientWrap("error.request_failed", err)
	}
	defer func() {
		if err := response.Body.Close(); err != nil && resultErr == nil {
			resultErr = clientWrap("error.close_server_response", err)
		}
	}()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20+1))
	if err != nil {
		return clientWrap("error.read_response", err)
	}
	if len(body) > 1<<20 {
		return errors.New(clientText(lang, "error.response_too_large"))
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP %d", clientText(lang, "error.request_failed"), response.StatusCode)
	}
	var discovery struct {
		OK   bool `json:"ok"`
		Data struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &discovery); err != nil {
		return clientWrap("error.decode_server_response", err)
	}
	if !discovery.OK || strings.TrimSpace(discovery.Data.Name) != projectName {
		return fmt.Errorf("server identity did not match %s", projectName)
	}
	return nil
}

func clientServerResolutionError(lang string, tried []string) string {
	message := clientText(lang, "error.server_required")
	if len(tried) == 0 {
		return message
	}
	return message + "\n" + strings.Join(tried, "\n")
}

func executeClientAPIRequest(serverURL, token, method, target, body, lang string) ([]byte, error) {
	return executeClientAPIRequestWithTimeout(serverURL, token, method, target, body, lang, 30*time.Second)
}

func executeClientAPIRequestWithTimeout(serverURL, token, method, target, body, lang string, timeout time.Duration, requestOptions ...clientRequestOptions) ([]byte, error) {
	options := clientRequestOptions{APIVersion: "v1", Retries: 3, RetryDelay: time.Second}
	if len(requestOptions) > 0 {
		options = requestOptions[0]
	}
	apiVersion := clientAPIVersion([]string{options.APIVersion})
	method = strings.ToUpper(strings.TrimSpace(method))
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return nil, withClientExitCode(2, errors.New(clientTextFormat(lang, "request.method_invalid", map[string]string{"method": method})))
	}
	parsed, err := url.ParseRequestURI(target)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || parsed.Fragment != "" || !strings.HasPrefix(parsed.Path, clientAPIBasePath(apiVersion)+"/") || path.Clean(parsed.Path) != parsed.Path {
		return nil, withClientExitCode(2, errors.New(clientText(lang, "request.path_invalid")))
	}
	for _, excluded := range []string{"/server/mcp", "/server/token/check", "/server/tokens/check", "/server/preferences/tokens/check", "/autodiscover", "/cli/binaries"} {
		if parsed.Path == clientAPIPath(apiVersion, excluded) || strings.HasPrefix(parsed.Path, clientAPIPath(apiVersion, excluded)+"/") {
			return nil, withClientExitCode(2, errors.New(clientText(lang, "request.path_excluded")))
		}
	}
	if len(body) > maxRequestBodyBytes {
		return nil, withClientExitCode(2, errors.New(clientText(lang, "request.body_too_large")))
	}
	var payload io.Reader
	if body != "" {
		if !json.Valid([]byte(body)) {
			return nil, withClientExitCode(2, errors.New(clientText(lang, "request.body_invalid")))
		}
		payload = bytes.NewBufferString(body)
	}
	req, err := http.NewRequest(method, serverURL+parsed.RequestURI(), payload)
	if err != nil {
		return nil, withClientExitCode(2, fmt.Errorf("%s: %w", clientText(lang, "request.create_failed"), err))
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Language", lang)
	req.Header.Set("User-Agent", projectName+"-cli/"+Version)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: timeout, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var resp *http.Response
	if options.Cache != nil {
		resp, err = options.Cache.Do(ctx, client, req, options.Retries, options.RetryDelay, token)
	} else {
		resp, err = clientDoWithRetry(ctx, client, req, options.Retries, options.RetryDelay)
	}
	if err != nil {
		return nil, withClientExitCode(69, fmt.Errorf("%s: %w", clientText(lang, "request.failed"), err))
	}
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	closeErr := resp.Body.Close()
	if err != nil {
		return nil, withClientExitCode(69, fmt.Errorf("%s: %w", clientText(lang, "request.response_read_failed"), errors.Join(err, closeErr)))
	}
	if closeErr != nil {
		return nil, withClientExitCode(74, fmt.Errorf("%s: %w", clientText(lang, "request.response_read_failed"), closeErr))
	}
	if len(responseBody) > maxResponseBytes {
		return nil, withClientExitCode(65, errors.New(clientText(lang, "error.response_too_large")))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		message := ""
		code := clientHTTPExitCode(resp.StatusCode, "")
		var envelope apiEnvelope
		if json.Unmarshal(responseBody, &envelope) == nil {
			message = envelope.Message
			code = clientHTTPExitCode(resp.StatusCode, envelope.Error)
		}
		if message != "" {
			return nil, withClientExitCode(code, errors.New(clientTextFormat(lang, "error.server_http_message", map[string]string{"status": strconv.Itoa(resp.StatusCode), "message": message})))
		}
		return nil, withClientExitCode(code, errors.New(clientTextFormat(lang, "error.server_http", map[string]string{"status": strconv.Itoa(resp.StatusCode)})))
	}
	return responseBody, nil
}

func normalizeBaseURL(raw string, selectedLanguage ...string) (string, error) {
	lang := "en"
	if len(selectedLanguage) > 0 && i18n.IsSupported(selectedLanguage[0]) {
		lang = selectedLanguage[0]
	}
	if strings.Contains(raw, "#") {
		return "", errors.New(clientText(lang, "error.url_invalid"))
	}
	parsed, err := url.ParseRequestURI(raw)
	if err != nil {
		return "", fmt.Errorf("%s: %w", clientText(lang, "error.url_invalid"), err)
	}
	if (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New(clientText(lang, "error.url_invalid"))
	}
	return strings.TrimRight(parsed.String(), "/"), nil
}

func loadConfig() (cliConfig, error) {
	path, err := resolveConfigPath("")
	if err != nil {
		return cliConfig{}, err
	}
	return loadConfigAt(path)
}

func loadConfigAt(path string) (cliConfig, error) {
	cfg := defaultCLIConfig()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, clientWrap("error.config_read", err)
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return cfg, clientWrap("error.config_parse", err)
	}
	if err := validateCLIConfig(cfg); err != nil {
		return cfg, clientWrap("error.config_parse", err)
	}
	if cfg.TUI.Theme != "dark" && cfg.TUI.Theme != "light" && cfg.TUI.Theme != "system" {
		cfg.TUI.Theme = "dark"
	}
	cfg.Lang = clientLanguageDefault(cfg)
	if cfg.Auth.Token == "" {
		cfg.Auth.Token = cfg.Server.Token
	}
	cfg.Server.Token = cfg.Auth.Token
	if err := os.Chmod(path, 0o600); err != nil {
		return cfg, clientWrap("error.config_secure", err)
	}
	return cfg, nil
}

func defaultCLIConfig() cliConfig {
	var cfg cliConfig
	cfg.Server.APIVersion = "v1"
	cfg.Server.Timeout = "30s"
	cfg.Server.Retry = 3
	cfg.Server.RetryDelay = "1s"
	cfg.Output.Format = "table"
	cfg.Output.Pager = "auto"
	cfg.TUI.Enabled = clientConfigBool{Value: true, Set: true}
	cfg.TUI.Mouse = clientConfigBool{Value: true, Set: true}
	cfg.TUI.Unicode = clientConfigBool{Value: true, Set: true}
	cfg.TUI.Theme = "dark"
	cfg.Display.Mode = "auto"
	cfg.Update.Auto = clientConfigBool{Value: false, Set: true}
	cfg.Log.Level = "warn"
	cfg.Log.Rotate = "weekly,50MB"
	cfg.Log.Keep = "none"
	cfg.Cache.Enabled = clientConfigBool{Value: true, Set: true}
	cfg.Cache.TTL = "5m"
	cfg.Cache.MaxSize = "100MB"
	cfg.Defaults = map[string]any{"lang": "auto"}
	return cfg
}

func openClientLogger(cfg struct {
	Level  string `yaml:"level"`
	File   string `yaml:"file"`
	Rotate string `yaml:"rotate"`
	Keep   string `yaml:"keep"`
}, stderr io.Writer) (*logging.Manager, error) {
	rotate, keep := cfg.Rotate, cfg.Keep
	if rotate == "" {
		rotate = "weekly,50MB"
	}
	if keep == "" {
		keep = "none"
	}
	defaultPath := filepath.Join(paths.GetLogsDir(internalName), "cli.log")
	path := strings.TrimSpace(cfg.File)
	if path != "" {
		info, statErr := os.Stat(filepath.Dir(path))
		if !filepath.IsAbs(path) || statErr != nil || !info.IsDir() {
			if _, err := fmt.Fprintln(stderr, "Warning: log.file must be an absolute path with an existing writable parent; using the default CLI log."); err != nil {
				return nil, err
			}
			path = ""
		} else if manager, err := logging.OpenSingleFile(path, cfg.Level, rotate, keep); err == nil {
			return manager, nil
		} else {
			if _, writeErr := fmt.Fprintln(stderr, "Warning: log.file could not be opened; using the default CLI log."); writeErr != nil {
				return nil, writeErr
			}
			path = ""
		}
	}
	if path == "" {
		if err := os.MkdirAll(filepath.Dir(defaultPath), 0o700); err != nil {
			return nil, err
		}
		if err := os.Chmod(filepath.Dir(defaultPath), 0o700); err != nil {
			return nil, err
		}
		manager, err := logging.OpenSingleFile(defaultPath, cfg.Level, rotate, keep)
		if err != nil {
			return nil, err
		}
		if err := os.Chmod(defaultPath, 0o600); err != nil {
			_ = manager.Close()
			return nil, err
		}
		return manager, nil
	}
	return nil, errors.New("client log path could not be resolved")
}

func validateCLIConfig(cfg cliConfig) error {
	version := strings.TrimSpace(cfg.Server.APIVersion)
	if len(version) < 2 || version[0] != 'v' {
		return errors.New("server.api_version must be v followed by a positive integer")
	}
	for _, digit := range version[1:] {
		if digit < '0' || digit > '9' {
			return errors.New("server.api_version must be v followed by a positive integer")
		}
	}
	if version == "v0" {
		return errors.New("server.api_version must be v followed by a positive integer")
	}
	if cfg.Server.Retry < 0 {
		return errors.New("server.retry cannot be negative")
	}
	for name, value := range map[string]string{"server.timeout": cfg.Server.Timeout, "server.retry_delay": cfg.Server.RetryDelay, "cache.ttl": cfg.Cache.TTL} {
		parsed, err := time.ParseDuration(strings.TrimSpace(value))
		if err != nil || parsed <= 0 {
			return fmt.Errorf("%s must be a positive duration", name)
		}
	}
	if _, err := parseClientCacheSize(cfg.Cache.MaxSize); err != nil {
		return err
	}
	if cfg.Output.Format != "table" && cfg.Output.Format != "json" && cfg.Output.Format != "plain" {
		return errors.New("output.format must be table, json or plain")
	}
	if cfg.Output.Pager != "auto" && cfg.Output.Pager != "always" && cfg.Output.Pager != "never" {
		return errors.New("output.pager must be auto, always or never")
	}
	if cfg.Display.Mode != "auto" && cfg.Display.Mode != "gui" && cfg.Display.Mode != "tui" {
		return errors.New("display.mode must be auto, gui or tui")
	}
	switch cfg.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		return errors.New("log.level must be debug, info, warn or error")
	}
	return nil
}

func clientAPIVersion(versions []string) string {
	if len(versions) > 0 && strings.TrimSpace(versions[0]) != "" {
		return strings.TrimSpace(versions[0])
	}
	return "v1"
}

func clientAPIPath(version, resource string) string {
	return clientAPIBasePath(version) + "/" + strings.TrimLeft(resource, "/")
}

func clientAPIBasePath(version string) string {
	return "/api/" + clientAPIVersion([]string{version})
}

func mustClientDuration(value string) time.Duration {
	duration, err := time.ParseDuration(strings.TrimSpace(value))
	if err != nil || duration <= 0 {
		return time.Second
	}
	return duration
}

func clientDoWithRetry(ctx context.Context, client *http.Client, request *http.Request, retries int, delay time.Duration) (*http.Response, error) {
	if retries < 0 {
		retries = 0
	}
	if delay <= 0 {
		delay = time.Second
	}
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		written := false
		trace := &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
			written = info.Err == nil
		}}
		attemptContext := httptrace.WithClientTrace(ctx, trace)
		current := request.Clone(attemptContext)
		if request.Body != nil && request.GetBody != nil {
			body, err := request.GetBody()
			if err != nil {
				return nil, err
			}
			current.Body = body
		}
		response, err := client.Do(current)
		var retryAfter time.Duration
		if err == nil {
			if !retryableClientStatus(response.StatusCode) || attempt == retries {
				return response, nil
			}
			retryAfter = parseClientRetryAfter(response.Header.Get("Retry-After"), time.Now())
			if closeErr := response.Body.Close(); closeErr != nil {
				return nil, closeErr
			}
			lastErr = &HTTPStatusError{Status: response.StatusCode, RetryAfter: retryAfter}
		} else {
			lastErr = err
			if !retryableClientError(err) || (request.Method == http.MethodPost && written) || attempt == retries {
				return nil, err
			}
		}
		wait := clientRetryDelay(delay, attempt, retryAfter)
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < wait {
			return nil, lastErr
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, lastErr
		case <-timer.C:
		}
	}
	return nil, lastErr
}

func retryableClientStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func retryableClientError(err error) bool {
	var networkError net.Error
	return errors.As(err, &networkError) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET)
}

func parseClientRetryAfter(value string, now time.Time) time.Duration {
	if seconds, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	when, err := http.ParseTime(value)
	if err != nil || !when.After(now) {
		return 0
	}
	return when.Sub(now)
}

func clientRetryDelay(base time.Duration, attempt int, retryAfter time.Duration) time.Duration {
	const maxBackoff = 30 * time.Second
	wait := base
	for i := 0; i < attempt && wait < maxBackoff; i++ {
		if wait > maxBackoff/2 {
			wait = maxBackoff
		} else {
			wait *= 2
		}
	}
	if wait > maxBackoff {
		wait = maxBackoff
	}
	if retryAfter > 0 {
		return retryAfter
	}
	half := wait / 2
	span := wait - half
	if span <= 0 {
		return wait
	}
	jitter, err := cryptorand.Int(cryptorand.Reader, big.NewInt(int64(span)+1))
	if err != nil {
		return wait
	}
	return half + time.Duration(jitter.Int64())
}

func clientLanguageDefault(cfg cliConfig) string {
	if value, ok := cfg.Defaults["lang"].(string); ok {
		return value
	}
	return "auto"
}

func saveConfig(cfg cliConfig) error {
	path, err := resolveConfigPath("")
	if err != nil {
		return err
	}
	return saveConfigAt(cfg, path)
}

func saveConfigAt(cfg cliConfig, path string) error {
	if cfg.Auth.Token == "" {
		cfg.Auth.Token = cfg.Server.Token
	}
	cfg.Server.Token = cfg.Auth.Token
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return clientWrap("error.config_directory_create", err)
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return clientWrap("error.config_encode", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return clientWrap("error.config_write", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return clientWrap("error.config_secure", err)
	}
	return nil
}

// persistClientSettings updates only the connection settings while retaining
// every other configured CLI option and any future extension keys.
func persistClientSettings(path string, server, token *string) error {
	values := map[string]any{}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return clientWrap("error.config_read", err)
	}
	if len(data) != 0 {
		if err := yaml.Unmarshal(data, &values); err != nil {
			return clientWrap("error.config_parse", err)
		}
	}
	if values == nil {
		values = map[string]any{}
	}
	if server != nil {
		section, _ := values["server"].(map[string]any)
		if section == nil {
			section = map[string]any{}
		}
		section["primary"] = *server
		values["server"] = section
	}
	if token != nil {
		section, _ := values["auth"].(map[string]any)
		if section == nil {
			section = map[string]any{}
		}
		section["token"] = *token
		values["auth"] = section
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return clientWrap("error.config_directory_create", err)
	}
	encoded, err := yaml.Marshal(values)
	if err != nil {
		return clientWrap("error.config_encode", err)
	}
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		return clientWrap("error.config_write", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return clientWrap("error.config_secure", err)
	}
	return nil
}

func resolveConfigPath(configFlag string) (string, error) {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", clientWrap("error.config_directory_resolve", err)
	}
	if configFlag == "" {
		return filepath.Join(configDir, internalOrg, internalName, "cli.yml"), nil
	}
	if strings.HasPrefix(configFlag, "~/") {
		home, homeErr := os.UserHomeDir()
		if homeErr != nil {
			return "", clientWrap("error.home_directory_resolve", homeErr)
		}
		configFlag = filepath.Join(home, configFlag[2:])
	}
	path := configFlag
	if !filepath.IsAbs(path) {
		path = filepath.Join(configDir, internalOrg, internalName, path)
	}
	if filepath.Ext(path) == "" {
		if _, statErr := os.Stat(path + ".yml"); statErr == nil {
			path += ".yml"
		} else if _, statErr := os.Stat(path + ".yaml"); statErr == nil {
			path += ".yaml"
		} else {
			path += ".yml"
		}
	}
	path = filepath.Clean(path)
	if configFlag != "" {
		configRoot := filepath.Join(configDir, internalOrg, internalName)
		relative, relErr := filepath.Rel(configRoot, path)
		insideConfigRoot := relErr == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative)
		if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) && !insideConfigRoot {
			return "", fmt.Errorf("selected config file does not exist: %s", path)
		} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return "", clientWrap("error.config_read", statErr)
		}
	}
	return path, nil
}

func interactiveTerminal(output io.Writer) bool {
	inputInfo, inputErr := os.Stdin.Stat()
	outputFile, outputIsFile := output.(*os.File)
	if inputErr != nil || !outputIsFile || outputFile != os.Stdout {
		return false
	}
	outputInfo, outputErr := outputFile.Stat()
	return outputErr == nil && inputInfo.Mode()&os.ModeCharDevice != 0 && outputInfo.Mode()&os.ModeCharDevice != 0
}

func runInteractive(serverURL string, cfg *cliConfig, configPath string, input io.Reader, output, stderr io.Writer) error {
	mode, err := clientDisplayMode(cfg.Display.Mode, true, output)
	if err != nil {
		return err
	}
	if mode == "gui" {
		return launchClientGUI(serverURL, cfg, configPath)
	}
	if !clientInteractiveIO(input, output) {
		return errors.New(clientSetupConfigGuidance(cfg.Lang))
	}
	env := display.DetectDisplayEnv()
	if env.IsDumbTerminal() || (env.Cols > 0 && env.Cols < 40) {
		return runInlineSetup(serverURL, cfg, configPath, input, output)
	}
	return runClientTUI(serverURL, cfg, configPath, output, stderr)
}

func clientDisplayMode(configured string, noCommand bool, output io.Writer, selectedLanguage ...string) (string, error) {
	lang := "en"
	if len(selectedLanguage) > 0 && i18n.IsSupported(selectedLanguage[0]) {
		lang = selectedLanguage[0]
	}
	return clientDisplayModeForEnv(configured, noCommand, output, display.DetectDisplayEnv(), lang)
}

func clientDisplayModeForEnv(configured string, noCommand bool, output io.Writer, env display.DisplayEnv, lang string) (string, error) {
	if !noCommand {
		return "cli", nil
	}
	mode := strings.ToLower(strings.TrimSpace(configured))
	if mode == "" {
		mode = "auto"
	}
	switch mode {
	case "auto":
		if env.IsAutoDetectDisplayModeHeadless() && !env.IsTerminal {
			return "cli", nil
		}
		if env.IsAutoDetectDisplayModeGUI() && clientGUIAvailable() {
			return "gui", nil
		}
		if env.IsTerminal {
			return "tui", nil
		}
		if env.IsAutoDetectDisplayModeGUI() && !clientGUIAvailable() && (runtime.GOOS == "freebsd" || runtime.GOOS == "netbsd" || runtime.GOOS == "openbsd") {
			return "cli", nil
		}
		if env.IsAutoDetectDisplayModeCLI() {
			return "cli", nil
		}
		return "cli", nil
	case "gui":
		if !env.HasDisplay || env.IsRemoteSession() || !clientGUIAvailable() {
			return "", errors.New(clientText(lang, "display.gui_unavailable"))
		}
		return "gui", nil
	case "tui":
		if !env.IsTerminal {
			return "", errors.New(clientText(lang, "display.tui_unavailable"))
		}
		return "tui", nil
	default:
		return "", errors.New(clientTextFormat(lang, "display.invalid", map[string]string{"mode": configured}))
	}
}

func checkClientEndpoint(ctx context.Context, endpoint, token, lang string) (retErr error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", clientText(lang, "error.health_request_create"), err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Language", lang)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", clientText(lang, "error.health_request_failed"), err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("%s: %w", clientText(lang, "error.health_response_close"), err)
		}
	}()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return errors.New(clientText(lang, "tokens.error_invalid"))
	}
	if resp.StatusCode != http.StatusOK {
		return errors.New(clientTextFormat(lang, "error.health_http", map[string]string{"status": strconv.Itoa(resp.StatusCode)}))
	}
	return nil
}

func validateColor(value string, selectedLanguage ...string) error {
	if strings.EqualFold(strings.TrimSpace(value), "auto") {
		return nil
	}
	if _, err := config.ParseBool(value, false); err == nil {
		return nil
	}
	lang := "en"
	if len(selectedLanguage) > 0 && i18n.IsSupported(selectedLanguage[0]) {
		lang = selectedLanguage[0]
	}
	return errors.New(clientTextFormat(lang, "error.color_invalid", map[string]string{"value": value}))
}

func parseCoordinate(value string, min, max float64, selectedLanguage ...string) (string, error) {
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed < min || parsed > max {
		lang := "en"
		if len(selectedLanguage) > 0 && i18n.IsSupported(selectedLanguage[0]) {
			lang = selectedLanguage[0]
		}
		return "", errors.New(clientTextFormat(lang, "error.coordinate", map[string]string{"min": strconv.FormatFloat(min, 'f', -1, 64), "max": strconv.FormatFloat(max, 'f', -1, 64)}))
	}
	return strconv.FormatFloat(parsed, 'f', -1, 64), nil
}

func colorEnabled(mode string, configured *bool, output io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	file, ok := output.(*os.File)
	if !ok {
		return false
	}
	info, err := file.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(mode), "auto") {
		enabled, err := config.ParseBool(mode, false)
		return err == nil && enabled
	}
	if os.Getenv("TERM") == "dumb" {
		return false
	}
	if configured != nil {
		return *configured
	}
	return true
}

func resolveClientEmojiSetting(configured clientOutputSetting) (clientOutputSetting, error) {
	value, exists := os.LookupEnv("COUNTRIES_OUTPUT_EMOJI")
	if !exists || strings.TrimSpace(value) == "" {
		return configured, nil
	}
	enabled, err := config.ParseBool(value, true)
	if err != nil {
		return clientOutputSetting{}, err
	}
	return clientOutputSetting{Value: enabled, Set: true}, nil
}

func emojiEnabledForTerminal(configured *bool, stdoutTTY bool, noColor, term string) bool {
	if !stdoutTTY || noColor != "" || term == "dumb" {
		return false
	}
	if configured != nil {
		return *configured
	}
	return true
}

func printCountries(w io.Writer, items []country, format string, color bool) error {
	return printCountriesLanguage(w, items, format, color, "en")
}

func printCountriesLanguage(w io.Writer, items []country, format string, color bool, lang string) error {
	if format == "json" {
		return printJSON(w, items, format)
	}
	if format == "plain" {
		for _, item := range items {
			if _, err := fmt.Fprintf(w, "%s (%s) — %s\n", item.Name.Common, item.CCA2, strings.Join(item.Capital, ", ")); err != nil {
				return err
			}
		}
		return nil
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	header := strings.Join([]string{clientText(lang, "table.code"), clientText(lang, "table.country"), clientText(lang, "table.official_name"), clientText(lang, "table.capital"), clientText(lang, "table.region"), clientText(lang, "table.timezones")}, "\t")
	if color {
		header = "\x1b[1;36m" + header + "\x1b[0m"
	}
	if _, err := fmt.Fprintln(tw, header); err != nil {
		return err
	}
	for _, item := range items {
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", item.CCA2, item.Name.Common, item.Name.Official, strings.Join(item.Capital, ", "), item.Region, strings.Join(item.Timezones, ", ")); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func printJSON(w io.Writer, value interface{}, _ string) error {
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func printHelp(w io.Writer) error {
	return printHelpLanguage(w, "en")
}

func printHelpLanguage(w io.Writer, lang string) error {
	name := filepath.Base(os.Args[0])
	serverDefault := ""
	if strings.TrimSpace(OfficialSite) != "" {
		serverDefault = " (default: " + strings.TrimSpace(OfficialSite) + ")"
	}
	lines := []string{
		clientText(lang, "help.title"),
		"",
		clientText(lang, "help.usage"),
		"  " + name + " [flags] COMMAND [arguments]",
		"  " + name + " [flags] QUERY",
		"",
		clientText(lang, "help.commands"),
		"  list                         " + clientText(lang, "command.list"),
		"  get CODE                     " + clientText(lang, "command.get"),
		"  search QUERY                 " + clientText(lang, "command.search"),
		"  nearest LAT LON              " + clientText(lang, "command.nearest"),
		"  nearby LAT LON RADIUS_KM     " + clientText(lang, "command.nearby"),
		"  stats                        " + clientText(lang, "command.stats"),
		"  request METHOD /api/v1/PATH [JSON]  " + clientText(lang, "command.request"),
		"",
		clientText(lang, "help.flags"),
		"  --server URL                 " + clientText(lang, "flag.server") + serverDefault,
		"  --config PATH                " + clientText(lang, "flag.config"),
		"  --token TOKEN                " + clientText(lang, "flag.token"),
		"  --token-file FILE            " + clientText(lang, "flag.token_file"),
		"  --lang CODE                  " + clientText(lang, "flag.lang"),
		"  --format FORMAT              " + clientText(lang, "flag.output"),
		"  --color MODE                 " + clientText(lang, "flag.color"),
		"  --update ACTION              " + clientText(lang, "flag.update"),
		"  --debug                      " + clientText(lang, "flag.debug"),
		"  --shell completions [SHELL]  " + clientText(lang, "flag.shell_completions"),
		"  --shell init [SHELL]         " + clientText(lang, "flag.shell_init"),
		"  -h, --help                   " + clientText(lang, "flag.help"),
		"  -v, --version                " + clientText(lang, "flag.version"),
		"  " + clientText(lang, "help.language_count"),
		clientText(lang, "help.screen_reader_path"),
		"",
		clientText(lang, "help.config_hint"),
		"",
		clientText(lang, "help.exit_codes"),
	}
	_, err := io.WriteString(w, strings.Join(lines, "\n")+"\n")
	return err
}

func printVersion(w io.Writer) error {
	return printVersionLanguage(w, "en")
}

func printVersionLanguage(w io.Writer, lang string) error {
	built := BuildDate
	if epoch, err := strconv.ParseInt(BuildEpoch, 10, 64); err == nil && epoch > 0 {
		built = time.Unix(epoch, 0).UTC().Format(time.RFC3339)
	}
	lines := []string{
		fmt.Sprintf("%s %s (%s)", filepath.Base(os.Args[0]), Version, CommitID),
		clientTextFormat(lang, "version.built", map[string]string{"date": built}),
		clientTextFormat(lang, "version.go", map[string]string{"version": runtime.Version()}),
		clientTextFormat(lang, "version.os_arch", map[string]string{"os": runtime.GOOS, "arch": runtime.GOARCH}),
	}
	_, err := io.WriteString(w, strings.Join(lines, "\n")+"\n")
	return err
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

func clientCommandFormScreen(command string) string {
	if command == "request" {
		return "request"
	}
	return "arguments"
}

// selectLanguage picks the first supported language from the flag, config, then the LANG environment, falling back to English.
func selectLanguage(flagValue, configValue string) string {
	envValue := os.Getenv("LC_ALL")
	if envValue == "" {
		envValue = os.Getenv("LANG")
	}
	envValue = strings.SplitN(envValue, ".", 2)[0]
	envValue = strings.SplitN(envValue, "_", 2)[0]
	for _, candidate := range []string{flagValue, configValue, envValue} {
		candidate = strings.ToLower(strings.TrimSpace(candidate))
		if candidate == "auto" {
			continue
		}
		if candidate != "" {
			if i18n.IsSupported(candidate) {
				return candidate
			}
			return "en"
		}
	}
	return "en"
}
