package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/countries/src/testutil"

	"github.com/apimgr/countries/src/common/api"
	"github.com/apimgr/countries/src/common/display"
	"github.com/apimgr/countries/src/logging"
	"github.com/apimgr/countries/src/paths"
	tea "github.com/charmbracelet/bubbletea"
	"gopkg.in/yaml.v3"
)

func writeTestAutodiscover(w http.ResponseWriter) {
	_, _ = io.WriteString(w, `{"ok":true,"data":{"name":"countries","version":"1.0.0"}}`)
}

func TestRunRemoteCommands(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", testutil.TempDir(t))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/json" {
			t.Errorf("Accept = %q", r.Header.Get("Accept"))
		}
		if r.URL.Path == "/api/autodiscover" {
			writeTestAutodiscover(w)
			return
		}
		switch r.URL.Path {
		case "/api/v1/countries":
			_, _ = io.WriteString(w, `{"ok":true,"total":1,"data":[{"name":{"common":"Testland","official":"Republic of Testland"},"cca2":"TL","cca3":"TST","capital":["Testville"],"timezones":["Etc/UTC"],"latlng":[10,20]}]}`)
		case "/api/v1/countries/TL":
			_, _ = io.WriteString(w, `{"ok":true,"data":{"name":{"common":"Testland","official":"Republic of Testland"},"cca2":"TL","cca3":"TST","capital":["Testville"],"timezones":["Etc/UTC"],"latlng":[10,20]}}`)
		case "/api/v1/countries/search":
			if query := r.URL.Query().Get("q"); query != "Test land" && query != "list" {
				t.Errorf("search query = %q", r.URL.Query().Get("q"))
			}
			_, _ = io.WriteString(w, `{"ok":true,"data":[{"name":{"common":"Testland","official":"Republic of Testland"},"cca2":"TL","capital":["Testville"]}]}`)
		case "/api/v1/coordinates":
			_, _ = io.WriteString(w, `{"ok":true,"data":{"name":{"common":"Testland","official":"Republic of Testland"},"cca2":"TL"}}`)
		case "/api/v1/nearby":
			_, _ = io.WriteString(w, `{"ok":true,"data":[{"name":{"common":"Testland","official":"Republic of Testland"},"cca2":"TL"}]}`)
		case "/api/v1/stats":
			_, _ = io.WriteString(w, `{"ok":true,"data":{"count":1}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"list", []string{"--server", server.URL, "--color=no", "list"}, "Testland"},
		{"get", []string{"--server", server.URL, "--format=plain", "get", "tl"}, "Testland (TL)"},
		{"search", []string{"--server", server.URL, "--format=json", "search", "Test", "land"}, "Testland"},
		{"explicit command-name search", []string{"--server", server.URL, "--format=json", "--", "list"}, "Testland"},
		{"nearest", []string{"--server", server.URL, "nearest", "10", "20"}, "Testland"},
		{"nearby", []string{"--server", server.URL, "nearby", "10", "20", "100"}, "Testland"},
		{"stats", []string{"--server", server.URL, "stats"}, "count"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			if err := run(tc.args, &stdout, &stderr); err != nil {
				t.Fatalf("run() error = %v; stderr=%s", err, stderr.String())
			}
			if !strings.Contains(stdout.String(), tc.want) {
				t.Fatalf("output = %q, want %q", stdout.String(), tc.want)
			}
		})
	}
}

func TestClientVersionMajor(t *testing.T) {
	for _, tc := range []struct {
		version string
		major   string
		valid   bool
	}{
		{"1.2.3", "1", true},
		{"v2.0.0-rc.1", "2", true},
		{"dev", "", false},
		{"invalid", "", false},
	} {
		major, valid := clientVersionMajor(tc.version)
		if major != tc.major || valid != tc.valid {
			t.Errorf("clientVersionMajor(%q) = (%q, %t), want (%q, %t)", tc.version, major, valid, tc.major, tc.valid)
		}
	}
}

func TestRunCreatesCLIConfigWithSaneDefaults(t *testing.T) {
	configRoot := testutil.TempDir(t)
	t.Setenv("XDG_CONFIG_HOME", configRoot)
	t.Setenv("COUNTRIES_SERVER_PRIMARY", "")
	t.Setenv("DOMAIN", "")
	t.Setenv("PORT", "")
	var stdout, stderr strings.Builder
	if err := run([]string{"list"}, &stdout, &stderr); err == nil {
		t.Fatal("run without a server unexpectedly succeeded")
	}
	path := filepath.Join(configRoot, internalOrg, internalName, "cli.yml")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("first run did not create cli.yml: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("new cli.yml mode = %04o, want 0600", got)
	}
	loaded, err := loadConfigAt(path)
	if err != nil || loaded.Output.Format != "table" {
		t.Fatalf("new config = (%+v, %v), want output.format table", loaded.Output, err)
	}
}

func TestRunValidationAndResponseErrors(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", testutil.TempDir(t))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/autodiscover" {
			writeTestAutodiscover(w)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"missing server", []string{"list"}, "Server URL is required"},
		{"bad URL", []string{"--server", "file:///tmp", "list"}, "Server URL"},
		{"bad color", []string{"--server", "https://example.test", "--color=purple", "list"}, "Invalid --color"},
		{"missing command", []string{"--server", "https://example.test"}, "Command required"},
		{"bad coordinates", []string{"--server", "https://example.test", "nearest", "NaN", "20"}, "Latitude"},
		{"bad radius", []string{"--server", "https://example.test", "nearby", "10", "20", "-1"}, "Radius"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			args := append([]string(nil), tc.args...)
			for index, arg := range args {
				if arg == "https://example.test" {
					args[index] = server.URL
				}
			}
			err := run(args, &stdout, &stderr)
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.want)) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestRunHTTPErrorAndMalformedEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		status           int
	}{
		{"HTTP error", `{"message":"not found"}`, "not found", http.StatusNotFound},
		{"malformed envelope", `{`, "decode server response", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", testutil.TempDir(t))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/autodiscover" {
					writeTestAutodiscover(w)
					return
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			var stdout, stderr strings.Builder
			err := run([]string{"--server", server.URL, "stats"}, &stdout, &stderr)
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.want)) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestClientRequestCommandSendsVersionedAPIRequest(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", testutil.TempDir(t))
	var requestBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/autodiscover" {
			writeTestAutodiscover(w)
			return
		}
		if r.URL.Path == "/api/v1/server/auth/check" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/countries/search" || r.URL.Query().Get("q") != "Example" {
			t.Errorf("request = %s %s, want POST /api/v1/countries/search?q=Example", r.Method, r.URL.String())
		}
		if got := r.Header.Get("Authorization"); got != "Bearer own_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("Accept-Language"); got != "fr" {
			t.Errorf("Accept-Language = %q, want fr", got)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", got)
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		requestBody = string(data)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"data":{"accepted":true}}`)
	}))
	defer server.Close()
	var stdout, stderr strings.Builder
	err := run([]string{"--server", server.URL, "--token", "own_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "--lang", "fr", "request", "POST", "/api/v1/countries/search?q=Example", `{"query":"two words"}`}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("request command: %v; stderr=%s", err, stderr.String())
	}
	if requestBody != `{"query":"two words"}` {
		t.Fatalf("request body = %q", requestBody)
	}
	if !strings.Contains(stdout.String(), `"accepted":true`) {
		t.Fatalf("response output = %q", stdout.String())
	}
}

func TestClientRequestRejectsUnsafeTargetsAndMethods(t *testing.T) {
	for _, tc := range []struct {
		name, method, target, body, want string
	}{
		{"unsupported method", "TRACE", "/api/v1/countries", "", "Unsupported API method"},
		{"unversioned path", "GET", "/countries", "", "versioned API path"},
		{"absolute URL", "GET", "https://other.example/api/v1/countries", "", "versioned API path"},
		{"traversal", "GET", "/api/v1/../server/healthz", "", "versioned API path"},
		{"machine MCP endpoint", "POST", "/api/v1/server/mcp", `{}`, "machine-only"},
		{"token check endpoint", "GET", "/api/v1/server/preferences/tokens/check", "", "machine-only"},
		{"invalid body", "POST", "/api/v1/countries", `{`, "valid JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := executeClientAPIRequest("https://countries.example.test", "", tc.method, tc.target, tc.body, "en")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("request validation error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestClientRequestDoesNotFollowCrossOriginRedirect(t *testing.T) {
	destinationCalled := false
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		destinationCalled = true
		w.WriteHeader(http.StatusOK)
	}))
	defer destination.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL+"/api/v1/countries", http.StatusFound)
	}))
	defer origin.Close()
	_, err := executeClientAPIRequest(origin.URL, "secret", "GET", "/api/v1/countries", "", "en")
	if err == nil || !strings.Contains(err.Error(), "HTTP 302") {
		t.Fatalf("redirect response error = %v, want HTTP 302", err)
	}
	if destinationCalled {
		t.Fatal("request followed a redirect to another origin")
	}
}

func TestClientPureHelpers(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	if got, err := normalizeBaseURL("https://example.test/"); err != nil || got != "https://example.test" {
		t.Fatalf("normalizeBaseURL = %q, %v", got, err)
	}
	for _, raw := range []string{"relative", "ftp://example.test", "https://user:pass@example.test", "https://example.test/?q=x", "https://example.test/#section"} {
		if _, err := normalizeBaseURL(raw); err == nil {
			t.Errorf("normalizeBaseURL(%q) accepted invalid URL", raw)
		}
	}
	for _, value := range []string{"auto", "yes", "no", "on", "off", "true", "false", "1", "0", "affirmative", "nein"} {
		if err := validateColor(value); err != nil {
			t.Errorf("validateColor(%q): %v", value, err)
		}
	}
	if err := validateColor("invalid"); err == nil {
		t.Fatal("validateColor accepted an invalid value")
	}
	if got, err := parseCoordinate("-90", -90, 90); err != nil || got != "-90" {
		t.Fatalf("parseCoordinate = %q, %v", got, err)
	}
	for _, value := range []string{"NaN", "+Inf", "91", "bad"} {
		if _, err := parseCoordinate(value, -90, 90); err == nil {
			t.Errorf("parseCoordinate(%q) accepted invalid coordinate", value)
		}
	}
	var output strings.Builder
	item := country{CCA2: "TL", Capital: []string{"Testville"}, Timezones: []string{"Etc/UTC"}}
	item.Name.Common = "Testland"
	item.Name.Official = "Republic of Testland"
	if err := printCountries(&output, []country{item}, "plain", false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "Testland (TL)") {
		t.Errorf("plain output = %q", output.String())
	}
	if colorEnabled("auto", nil, &output) || colorEnabled("no", nil, &output) || colorEnabled("yes", nil, &output) {
		t.Error("color mode enabled output that is not a terminal file")
	}
}

func TestColorEnvironmentCannotEnableNonTerminalOutput(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("COUNTRIES_OUTPUT_COLOR", "yes")
	output, err := os.CreateTemp(testutil.TempDir(t), "output")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = output.Close() }()
	if colorEnabled("auto", nil, output) {
		t.Fatal("COUNTRIES_OUTPUT_COLOR enabled ANSI color for a file")
	}
	t.Setenv("NO_COLOR", "1")
	if colorEnabled("yes", nil, os.Stdout) {
		t.Fatal("--color override bypassed NO_COLOR")
	}
}

func TestClientOutputSettingsAcceptAutomaticAndBooleanValues(t *testing.T) {
	var cfg cliConfig
	if err := yaml.Unmarshal([]byte("output:\n  color: auto\n  emoji: disabled\n"), &cfg); err != nil {
		t.Fatalf("unmarshal output settings: %v", err)
	}
	if cfg.Output.Color.Set {
		t.Fatal("automatic color setting should remain unset")
	}
	if !cfg.Output.Emoji.Set || cfg.Output.Emoji.Value {
		t.Fatalf("emoji setting = %+v, want explicitly disabled", cfg.Output.Emoji)
	}
}

func TestClientEmojiEnvironmentResolvesConfigAndTerminalGates(t *testing.T) {
	configured := clientOutputSetting{Value: false, Set: true}
	t.Setenv("COUNTRIES_OUTPUT_EMOJI", "")
	resolved, err := resolveClientEmojiSetting(configured)
	if err != nil || resolved != configured {
		t.Fatalf("unset emoji override = (%+v, %v), want configured setting %+v", resolved, err, configured)
	}
	for _, test := range []struct {
		value string
		want  bool
	}{
		{"yes", true},
		{"enabled", true},
		{"no", false},
		{"disabled", false},
	} {
		t.Setenv("COUNTRIES_OUTPUT_EMOJI", test.value)
		resolved, err := resolveClientEmojiSetting(configured)
		if err != nil || !resolved.Set || resolved.Value != test.want {
			t.Errorf("COUNTRIES_OUTPUT_EMOJI=%q resolved to (%+v, %v), want %t", test.value, resolved, err, test.want)
		}
	}
	t.Setenv("COUNTRIES_OUTPUT_EMOJI", "invalid")
	if _, err := resolveClientEmojiSetting(clientOutputSetting{}); err == nil {
		t.Fatal("invalid COUNTRIES_OUTPUT_EMOJI was accepted")
	}

	on, off := true, false
	for _, test := range []struct {
		name    string
		setting *bool
		tty     bool
		noColor string
		term    string
		want    bool
	}{
		{"automatic terminal", nil, true, "", "xterm", true},
		{"explicit enable", &on, true, "", "xterm", true},
		{"explicit disable", &off, true, "", "xterm", false},
		{"pipe gate", &on, false, "", "xterm", false},
		{"NO_COLOR gate", &on, true, "1", "xterm", false},
		{"dumb terminal gate", &on, true, "", "dumb", false},
	} {
		if got := emojiEnabledForTerminal(test.setting, test.tty, test.noColor, test.term); got != test.want {
			t.Errorf("%s: emojiEnabledForTerminal() = %t, want %t", test.name, got, test.want)
		}
	}
}

func TestClientOutputPathsNeverEmitEmojiGlyphs(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	t.Setenv("TERM", "dumb")
	t.Setenv("COUNTRIES_OUTPUT_EMOJI", "yes")
	var item country
	item.CCA2 = "TL"
	item.Name.Common = "Testland"
	item.Name.Official = "Republic of Testland"
	item.Capital = []string{"Testville"}
	item.Region = "Test"
	item.Timezones = []string{"Etc/UTC"}
	outputs := []func(io.Writer) error{
		func(w io.Writer) error { return printHelpLanguage(w, "en") },
		func(w io.Writer) error { return printVersionLanguage(w, "en") },
		func(w io.Writer) error { return printCountriesLanguage(w, []country{item}, "table", false, "en") },
		func(w io.Writer) error { return printCountriesLanguage(w, []country{item}, "plain", false, "en") },
		func(w io.Writer) error { return printCountriesLanguage(w, []country{item}, "json", false, "en") },
		func(w io.Writer) error { return printJSON(w, map[string]string{"status": "ok"}, "json") },
	}
	for index, render := range outputs {
		var output strings.Builder
		if err := render(&output); err != nil {
			t.Fatalf("render output path %d: %v", index, err)
		}
		if hasClientEmojiGlyph(output.String()) {
			t.Errorf("output path %d emitted an emoji despite NO_COLOR and TERM=dumb: %q", index, output.String())
		}
	}
}

func hasClientEmojiGlyph(value string) bool {
	for _, r := range value {
		if r >= 0x1F000 && r <= 0x1FAFF || r >= 0x2600 && r <= 0x27BF {
			return true
		}
	}
	return false
}

func TestHelpAndVersion(t *testing.T) {
	var output strings.Builder
	if err := printHelp(&output); err != nil {
		t.Fatalf("print help: %v", err)
	}
	if !strings.Contains(output.String(), filepath.Base(os.Args[0])) || !strings.Contains(output.String(), "Commands:") || !strings.Contains(output.String(), "request METHOD /api/v1/PATH") {
		t.Errorf("help output = %q", output.String())
	}
	output.Reset()
	if err := printVersion(&output); err != nil {
		t.Fatalf("print version: %v", err)
	}
	if !strings.Contains(output.String(), "OS/Arch:") {
		t.Errorf("version output = %q", output.String())
	}
}

func TestClientLanguageSelectionAndLocalizedHelp(t *testing.T) {
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	t.Setenv("LANG", "fr_FR.UTF-8")
	if got := selectLanguage("", "auto"); got != "de" {
		t.Fatalf("selectLanguage(auto) = %q, want LC_ALL language de", got)
	}
	if got := selectLanguage("it", "es"); got != "it" {
		t.Fatalf("selectLanguage(flag, config) = %q, want it", got)
	}
	if got := selectLanguage("unsupported", "es"); got != "en" {
		t.Fatalf("selectLanguage(unsupported flag) = %q, want en", got)
	}
	if got := selectLanguage("", "unsupported"); got != "en" {
		t.Fatalf("selectLanguage(unsupported config) = %q, want en", got)
	}

	t.Setenv("XDG_CONFIG_HOME", testutil.TempDir(t))
	var output strings.Builder
	if err := run([]string{"--lang", "es", "--help"}, &output, io.Discard); err != nil {
		t.Fatalf("run localized help: %v", err)
	}
	if !strings.Contains(output.String(), "Uso:") || !strings.Contains(output.String(), "Listar registros de países") {
		t.Fatalf("Spanish help output = %q", output.String())
	}
}

func TestLocalizedFlagParserErrors(t *testing.T) {
	var stdout, stderr strings.Builder
	err := run([]string{"--output", "json", "list"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "Unknown flag") {
		t.Fatalf("--output should be rejected as a non-client flag, got %v", err)
	}
	if got := clientExitCode(err); got != 2 {
		t.Errorf("unknown flag exit code = %d, want usage code 2", got)
	}
	stdout.Reset()
	stderr.Reset()
	err = run([]string{"--lang", "fr", "--unknown-option"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "Option inconnue") {
		t.Fatalf("localized unknown flag error = %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	err = run([]string{"--lang", "es", "--color", "purple"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "no válido") {
		t.Fatalf("localized invalid flag value error = %v", err)
	}
}

func TestClientHelpDoesNotReadConfiguration(t *testing.T) {
	configDirectory := testutil.TempDir(t)
	var stdout, stderr strings.Builder
	if err := run([]string{"--lang", "en", "--help", "--config", configDirectory}, &stdout, &stderr); err != nil {
		t.Fatalf("help failed while config path is a directory: %v", err)
	}
	if !strings.Contains(stdout.String(), "Screen readers:") || !strings.Contains(stdout.String(), "Exit codes:") {
		t.Fatalf("help output omitted the exit-code block: %q", stdout.String())
	}
}

func TestClientVersionDoesNotReadConfiguration(t *testing.T) {
	configDirectory := testutil.TempDir(t)
	var stdout, stderr strings.Builder
	if err := run([]string{"--version", "--config", configDirectory}, &stdout, &stderr); err != nil {
		t.Fatalf("version failed while config path is a directory: %v", err)
	}
	if !strings.Contains(stdout.String(), filepath.Base(os.Args[0])) {
		t.Fatalf("version output omitted the invoked binary name %q: %q", filepath.Base(os.Args[0]), stdout.String())
	}
}

func TestClientExternalMissingConfigPathUsesConfigExitCode(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "missing-cli.yml")
	var stdout, stderr strings.Builder
	err := run([]string{"--config", path, "list"}, &stdout, &stderr)
	if err == nil {
		t.Fatal("run() unexpectedly accepted a missing external config file")
	}
	if got := clientExitCode(err); got != 78 {
		t.Errorf("exit code = %d, want configuration code 78", got)
	}
}

func TestClientHelpOutputFailureUsesIOExitCode(t *testing.T) {
	err := run([]string{"--help"}, failingClientWriter{}, io.Discard)
	if err == nil {
		t.Fatal("run() unexpectedly succeeded")
	}
	if got := clientExitCode(err); got != 74 {
		t.Errorf("exit code = %d, want I/O code 74", got)
	}
}

type failingClientWriter struct{}

func (failingClientWriter) Write([]byte) (int, error) {
	return 0, errors.New("output unavailable")
}

func TestClientHTTPExitCodeMapping(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   int
	}{
		{http.StatusBadRequest, 65},
		{http.StatusUnauthorized, 77},
		{http.StatusForbidden, 77},
		{http.StatusNotFound, 66},
		{http.StatusInternalServerError, 1},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", testutil.TempDir(t))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/autodiscover" {
					writeTestAutodiscover(w)
					return
				}
				http.Error(w, `{"message":"request failed"}`, tc.status)
			}))
			defer server.Close()
			var stdout, stderr strings.Builder
			err := run([]string{"--server", server.URL, "get", "TL"}, &stdout, &stderr)
			if err == nil {
				t.Fatal("run() unexpectedly succeeded")
			}
			if got := clientExitCode(err); got != tc.code {
				t.Errorf("exit code = %d, want %d", got, tc.code)
			}
		})
	}
}

func TestClientUpdateExitCodeMapping(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		code int
	}{
		{name: "invalid release data", err: clientUpdateError("en", "invalid_checksum", nil), code: 65},
		{name: "binary not found", err: clientUpdateError("en", "download_http", map[string]string{"status": "404"}), code: 66},
		{name: "unavailable server", err: clientUpdateError("en", "discovery_http", map[string]string{"status": "503"}), code: 69},
		{name: "permission denied", err: clientUpdateError("en", "permission", map[string]string{"path": "binary", "message": "denied"}), code: 77},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := clientExitCode(test.err); got != test.code {
				t.Errorf("exit code = %d, want %d", got, test.code)
			}
		})
	}
}

func TestClientUnreadableTokenFileExitCode(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", testutil.TempDir(t))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/autodiscover" {
			writeTestAutodiscover(w)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true,"data":{}}`)
	}))
	defer server.Close()

	var stdout, stderr strings.Builder
	err := run([]string{"--server", server.URL, "--token-file", filepath.Join(testutil.TempDir(t), "missing-token"), "get", "TL"}, &stdout, &stderr)
	if err == nil {
		t.Fatal("run() unexpectedly succeeded")
	}
	if got := clientExitCode(err); got != 74 {
		t.Errorf("exit code = %d, want I/O code 74", got)
	}
}

func TestClientSendsLanguageAndLocalizesTable(t *testing.T) {
	t.Setenv("LC_ALL", "")
	t.Setenv("LANG", "")
	t.Setenv("XDG_CONFIG_HOME", testutil.TempDir(t))
	var languageHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/autodiscover" {
			writeTestAutodiscover(w)
			return
		}
		languageHeader = r.Header.Get("Accept-Language")
		_, _ = io.WriteString(w, `{"ok":true,"data":[]}`)
	}))
	defer server.Close()
	var output strings.Builder
	if err := run([]string{"--server", server.URL, "--lang", "es", "list"}, &output, io.Discard); err != nil {
		t.Fatalf("run localized list: %v", err)
	}
	if languageHeader != "es" {
		t.Fatalf("Accept-Language = %q, want es", languageHeader)
	}
	if !strings.Contains(output.String(), "PAÍS") {
		t.Fatalf("Spanish table headers missing: %q", output.String())
	}
}

func TestSaveConfigUsesOwnerOnlyPermissions(t *testing.T) {
	configRoot := testutil.TempDir(t)
	t.Setenv("XDG_CONFIG_HOME", configRoot)
	cfg := defaultCLIConfig()
	cfg.Server.Primary = "https://countries.example.test"
	cfg.Server.Token = "test-token"
	if err := saveConfig(cfg); err != nil {
		t.Fatalf("saveConfig() error = %v", err)
	}
	path := filepath.Join(configRoot, internalOrg, internalName, "cli.yml")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("CLI config permissions = %04o, want 0600", info.Mode().Perm())
	}
	loaded, err := loadConfig()
	if err != nil || loaded.Server.Token != "test-token" {
		t.Fatalf("loadConfig() = (%+v, %v), want saved token", loaded.Server, err)
	}
}

func TestPersistClientSettingsPreservesUnrelatedValues(t *testing.T) {
	configRoot := testutil.TempDir(t)
	path := filepath.Join(configRoot, "cli.yml")
	if err := os.WriteFile(path, []byte("server:\n  primary: invalid\n  timeout: 45s\nauth:\n  token: invalid\n  token_file: /tmp/token\ndisplay:\n  mode: tui\nfuture:\n  retained: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	server := "https://countries.example.test"
	token := "own_abcdefghijklmnopqrstuvwxyz123456"
	if err := persistClientSettings(path, &server, &token); err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &values); err != nil {
		t.Fatal(err)
	}
	serverValues := values["server"].(map[string]any)
	authValues := values["auth"].(map[string]any)
	displayValues := values["display"].(map[string]any)
	futureValues := values["future"].(map[string]any)
	if serverValues["primary"] != server || serverValues["timeout"] != "45s" || authValues["token"] != token || authValues["token_file"] != "/tmp/token" || displayValues["mode"] != "tui" || futureValues["retained"] != true {
		t.Fatalf("persisted settings lost or changed unrelated values: %#v", values)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("config mode = %v; want 0600", info.Mode().Perm())
	}
}

func TestLoadCLIConfigRecognizesDocumentedClientSettings(t *testing.T) {
	path := filepath.Join(testutil.TempDir(t), "cli.yml")
	contents := "server:\n  api_version: v2\n  timeout: 45s\n  retry: 5\n  retry_delay: 2s\nauth:\n  token_file: credentials/token\noutput:\n  format: json\n  pager: never\n  quiet: yes\n  verbose: on\ntui:\n  enabled: no\n  mouse: off\n  unicode: false\n  theme: light\nlog:\n  level: info\n  file: /tmp/countries-cli.log\n  rotate: daily,10MB\n  keep: 7\ncache:\n  enabled: no\n  ttl: 10m\n  max_size: 25MB\nupdate:\n  auto: yes\ndefaults:\n  lang: fr\n  limit: 12\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfigAt(path)
	if err != nil {
		t.Fatalf("loadConfigAt() error = %v", err)
	}
	if cfg.Server.APIVersion != "v2" || cfg.Server.Timeout != "45s" || cfg.Server.Retry != 5 || cfg.Server.RetryDelay != "2s" {
		t.Fatalf("server config = %+v", cfg.Server)
	}
	if cfg.Auth.TokenFile != "credentials/token" || cfg.Output.Format != "json" || cfg.Output.Pager != "never" || !cfg.Output.Quiet.Value || !cfg.Output.Verbose.Value {
		t.Fatalf("auth/output config = %+v %+v", cfg.Auth, cfg.Output)
	}
	if cfg.TUI.Enabled.Value || cfg.TUI.Mouse.Value || cfg.TUI.Unicode.Value || cfg.TUI.Theme != "light" {
		t.Fatalf("TUI config = %+v", cfg.TUI)
	}
	if cfg.Log.Level != "info" || cfg.Log.File != "/tmp/countries-cli.log" || cfg.Log.Rotate != "daily,10MB" || cfg.Log.Keep != "7" {
		t.Fatalf("log config = %+v", cfg.Log)
	}
	if cfg.Cache.Enabled.Value || cfg.Cache.TTL != "10m" || cfg.Cache.MaxSize != "25MB" || !cfg.Update.Auto.Value || cfg.Lang != "fr" || cfg.Defaults["limit"] != 12 {
		t.Fatalf("cache/update/defaults config = %+v %+v %+v", cfg.Cache, cfg.Update, cfg.Defaults)
	}
}

func TestResolveClientTokenFileUsesConfigDirOnlyForConfiguredRelativePath(t *testing.T) {
	configDir := filepath.Join("/home", "alice", ".config", "apimgr", "countries")
	for _, test := range []struct {
		name       string
		flag       string
		configured string
		want       string
	}{
		{name: "configured relative path", configured: "credentials/token", want: filepath.Join(configDir, "credentials/token")},
		{name: "configured absolute path", configured: "/run/user/1000/token", want: "/run/user/1000/token"},
		{name: "flag relative path stays caller relative", flag: "./token", configured: "credentials/token", want: "./token"},
		{name: "flag absolute path", flag: "/tmp/token", configured: "credentials/token", want: "/tmp/token"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := resolveClientTokenFile(test.flag, test.configured, configDir); got != test.want {
				t.Fatalf("resolveClientTokenFile() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestLoadCLIConfigRejectsInvalidDocumentedValues(t *testing.T) {
	for _, contents := range []string{
		"server:\n  api_version: v0\n",
		"server:\n  retry: -1\n",
		"server:\n  timeout: 0s\n",
		"output:\n  pager: sometimes\n",
		"display:\n  mode: headless\n",
		"log:\n  level: trace\n",
	} {
		path := filepath.Join(testutil.TempDir(t), "cli.yml")
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadConfigAt(path); err == nil {
			t.Errorf("loadConfigAt(%q) succeeded; want validation error", contents)
		}
	}
}

func TestClientRetryStatusAndRetryAfter(t *testing.T) {
	if !retryableClientStatus(http.StatusRequestTimeout) || !retryableClientStatus(http.StatusTooManyRequests) || !retryableClientStatus(http.StatusBadGateway) || !retryableClientStatus(http.StatusServiceUnavailable) || !retryableClientStatus(http.StatusGatewayTimeout) {
		t.Fatal("documented transient statuses were not classified for retry")
	}
	if retryableClientStatus(http.StatusInternalServerError) || retryableClientStatus(http.StatusBadRequest) {
		t.Fatal("500 and ordinary 4xx statuses must not be retried")
	}
	if got := parseClientRetryAfter("2", time.Now()); got != 2*time.Second {
		t.Fatalf("numeric Retry-After = %s, want 2s", got)
	}
	if got := parseClientRetryAfter("invalid", time.Now()); got != 0 {
		t.Fatalf("invalid Retry-After = %s, want 0", got)
	}
}

func TestClientDoWithRetryRetriesTransientGETOnly(t *testing.T) {
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		if attempts == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	request, err := http.NewRequest(http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	response, err := clientDoWithRetry(ctx, server.Client(), request, 1, time.Millisecond)
	if err != nil {
		t.Fatalf("clientDoWithRetry() error = %v", err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 {
		t.Fatalf("request attempts = %d, want 2", attempts)
	}
}

func TestClientSendsConfiguredBearerToken(t *testing.T) {
	configRoot := testutil.TempDir(t)
	t.Setenv("XDG_CONFIG_HOME", configRoot)
	cfg := defaultCLIConfig()
	cfg.Server.Token = "own_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if err := saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/autodiscover" {
			writeTestAutodiscover(w)
			return
		}
		if r.URL.Path == "/api/v1/server/auth/check" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer own_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" {
			t.Errorf("Authorization = %q, want configured bearer token", got)
		}
		_, _ = io.WriteString(w, `{"ok":true,"data":{"count":1}}`)
	}))
	defer server.Close()
	var stdout, stderr strings.Builder
	if err := run([]string{"--server", server.URL, "stats"}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v; stderr=%s", err, stderr.String())
	}
}

func TestCheckClientTokenDistinguishesInvalidAndIndeterminateResponses(t *testing.T) {
	for _, test := range []struct {
		name      string
		status    int
		wantValid bool
		wantError bool
	}{
		{name: "confirmed valid", status: http.StatusOK, wantValid: true},
		{name: "confirmed invalid", status: http.StatusUnauthorized},
		{name: "indeterminate", status: http.StatusServiceUnavailable, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/server/auth/check" {
					t.Errorf("path = %q, want /api/v1/server/auth/check", r.URL.Path)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer own_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
					t.Errorf("Authorization = %q", got)
				}
				w.WriteHeader(test.status)
			}))
			defer server.Close()
			valid, err := checkClientToken(server.URL, "own_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "en")
			if valid != test.wantValid || (err != nil) != test.wantError {
				t.Fatalf("checkClientToken() = (%t, %v), want (%t, error=%t)", valid, err, test.wantValid, test.wantError)
			}
		})
	}
}

func TestResolveClientServerValidatesPriorityAndFallback(t *testing.T) {
	validServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeTestAutodiscover(w)
	}))
	defer validServer.Close()
	wrongServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ok":true,"data":{"name":"another-project"}}`)
	}))
	defer wrongServer.Close()

	selected, source, _, err := resolveClientServer("", "https://config.example.test", validServer.URL, validServer.URL, "", "", "en")
	if err != nil || selected != validServer.URL || source != "COUNTRIES_SERVER_PRIMARY" {
		t.Fatalf("resolution = (%q, %q, %v), want primary environment candidate", selected, source, err)
	}
	selected, source, tried, err := resolveClientServer("", wrongServer.URL, validServer.URL, "", "", "", "en")
	if err != nil || selected != validServer.URL || source != "OfficialSite" || len(tried) != 1 {
		t.Fatalf("fallback resolution = (%q, %q, %#v, %v), want OfficialSite after configured failure", selected, source, tried, err)
	}
	if selected, _, _, err := resolveClientServer(wrongServer.URL, validServer.URL, "", "", "", "", "en"); err == nil || !strings.Contains(err.Error(), "--server") || selected != "" {
		t.Fatalf("explicit failure = (%q, %v), want a named --server error without fallback", selected, err)
	} else if got := clientExitCode(err); got != 69 {
		t.Errorf("unreachable explicit server exit code = %d, want 69", got)
	}
	if _, _, _, err := resolveClientServer("not-a-url", "", "", "", "", "", "en"); err == nil || clientExitCode(err) != 2 {
		t.Errorf("invalid explicit server should return usage code 2, got %v", err)
	}
}

func TestDomainServerURLUsesPortAndSchemeRules(t *testing.T) {
	for _, test := range []struct {
		domain string
		port   string
		want   string
	}{
		{"example.test", "", "https://example.test"},
		{"example.test", "80", "http://example.test:80"},
		{"example.test", "8443", "https://example.test:8443"},
		{"http://example.test", "8443", "http://example.test"},
	} {
		got, err := domainServerURL(test.domain, test.port, "en")
		if err != nil || got != test.want {
			t.Errorf("domainServerURL(%q, %q) = (%q, %v), want %q", test.domain, test.port, got, err, test.want)
		}
	}
}

func TestClientFormatAndDebugEnvironmentOverrides(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", testutil.TempDir(t))
	t.Setenv("COUNTRIES_OUTPUT_FORMAT", "json")
	t.Setenv("COUNTRIES_DEBUG", "yes")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/autodiscover" {
			writeTestAutodiscover(w)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true,"data":{"count":1}}`)
	}))
	defer server.Close()
	var stdout, stderr strings.Builder
	if err := run([]string{"--server", server.URL, "stats"}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if !strings.Contains(stdout.String(), `"count": 1`) {
		t.Fatalf("environment-selected format output = %q, want JSON", stdout.String())
	}
	if !strings.Contains(stderr.String(), "GET "+server.URL+"/api/v1/stats") {
		t.Fatalf("debug diagnostics missing from stderr: %q", stderr.String())
	}
}

func TestInteractiveSetupValidatesAndSavesServer(t *testing.T) {
	configRoot, err := paths.CreateTempDir("countries")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(configRoot) })
	t.Setenv("XDG_CONFIG_HOME", configRoot)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/autodiscover" {
			_, _ = io.WriteString(w, `{"ok":true,"data":{"name":"Countries API","version":"1.0.0"}}`)
			return
		}
		if r.URL.Path != api.APIPath("server/healthz") {
			t.Errorf("setup checked %q, want health or autodiscover endpoint", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	var cfg cliConfig
	var output, stderr strings.Builder
	configPath := filepath.Join(configRoot, "cli.yml")
	model := newClientTUI("", &cfg, configPath, &output, &stderr)
	model.input = server.URL
	updated, _ := model.updateInput(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(clientTUI)
	if model.screen != "setup-token" || model.server != server.URL {
		t.Fatalf("setup state = (%q, %q), want token screen and checked server", model.screen, model.server)
	}
	updated, _ = model.updateInput(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(clientTUI)
	if model.screen != "setup-options" {
		t.Fatalf("setup state = %q, want options screen", model.screen)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(clientTUI)
	loaded, err := loadConfigAt(configPath)
	if err != nil || loaded.Server.Primary != server.URL {
		t.Fatalf("saved server = %q, err = %v", loaded.Server.Primary, err)
	}
}

func TestClientScreenInventoryMatchesCommands(t *testing.T) {
	model := newClientTUI("https://countries.example.test", &cliConfig{}, "", io.Discard, io.Discard)
	if got := model.menu.Items(); len(got) != len(clientCommands) {
		t.Fatalf("TUI screen count = %d, command count = %d", len(got), len(clientCommands))
	}
	for i, item := range model.menu.Items() {
		entry, ok := item.(tuiItem)
		if !ok || entry.command != clientCommands[i] {
			t.Fatalf("TUI screen %d = %#v, want command %q", i, item, clientCommands[i])
		}
	}
	if mode, err := clientDisplayMode("auto", false, io.Discard); err != nil || mode != "cli" {
		t.Fatalf("command mode = %q, %v; want cli", mode, err)
	}
}

func TestClientHeadlessModeRequiresACommand(t *testing.T) {
	env := display.DisplayEnv{Mode: display.DisplayModeHeadless}
	if mode, err := clientDisplayModeForEnv("auto", false, io.Discard, env, "en"); err != nil || mode != "cli" {
		t.Fatalf("headless command mode = %q, %v; want cli", mode, err)
	}
	if mode, err := clientDisplayModeForEnv("auto", true, io.Discard, env, "en"); err != nil || mode != "cli" {
		t.Fatalf("headless auto mode = %q, %v; want cli so startup can process updates before setup guidance", mode, err)
	}
}

func TestClientRequestHasOneDedicatedTUIScreenAndGUIForm(t *testing.T) {
	if got := clientCommandFormScreen("request"); got != "request" {
		t.Fatalf("request form screen = %q, want dedicated request screen", got)
	}
	model := newClientTUI("https://countries.example.test", &cliConfig{}, "", io.Discard, io.Discard)
	updated, _ := model.selectCommand("request")
	model = updated.(clientTUI)
	if model.screen != "request" || len(model.fields) != 3 {
		t.Fatalf("request TUI state = screen %q with %d fields", model.screen, len(model.fields))
	}
	if !strings.Contains(model.View(), "HTTP method") || !strings.Contains(model.View(), "Versioned API path") {
		t.Fatalf("request TUI view does not show localized request fields: %q", model.View())
	}
}

func TestClientUpdateDiscoveryCheck(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/autodiscover" {
			t.Errorf("autodiscover path = %q", r.URL.Path)
		}
		if r.Header.Get("Accept") != "application/json" {
			t.Errorf("autodiscover Accept = %q", r.Header.Get("Accept"))
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"ok": true,
			"data": map[string]interface{}{
				"cli_versions": map[string]clientVersion{runtime.GOOS + "-" + runtime.GOARCH: {Version: "9999.0.0"}},
			},
		})
	}))
	defer server.Close()
	var output strings.Builder
	if err := checkAndApplyClientUpdate(server.URL, "", "check", false, false, strings.NewReader(""), &output, io.Discard); err != nil {
		t.Fatalf("checkAndApplyClientUpdate() error = %v", err)
	}
	if !strings.Contains(output.String(), "CLI update available: 9999.0.0") {
		t.Fatalf("update check output = %q", output.String())
	}
}

func TestCompareClientVersions(t *testing.T) {
	for _, tc := range []struct {
		left, right string
		want        int
	}{
		{"1.2.0", "1.1.9", 1},
		{"v2.0.0", "2.0.0", 0},
		{"1.0.0", "1.0.1", -1},
		{"1.0.0", "1.0.0-beta", 0},
		{"1.0.0-beta.2", "1.0.0-beta.10", -1},
		{"20261226000002-beta", "20261226000001-beta", 1},
		{"abcdef0", "abcdef0", 0},
		{"abcdef1", "abcdef0", -1},
	} {
		if got := compareClientVersions(tc.left, tc.right); got != tc.want {
			t.Errorf("compareClientVersions(%q, %q) = %d, want %d", tc.left, tc.right, got, tc.want)
		}
	}
	for _, tc := range []struct {
		current, published string
		want               bool
	}{
		{"1.0.0", "1.0.1", true},
		{"1.0.1", "1.0.0", false},
		{"1.0.0", "20261226000001-beta", true},
		{"20261226000001-beta", "20261226000002-beta", true},
		{"1.0.0-beta", "1.0.1-beta", true},
		{"abcdef0", "abcdef1", true},
		{"abcdef0", "abcdef0", false},
		{"not-a-version", "1.0.0", true},
	} {
		if got := clientVersionNeedsUpdate(tc.current, tc.published); got != tc.want {
			t.Errorf("clientVersionNeedsUpdate(%q, %q) = %t, want %t", tc.current, tc.published, got, tc.want)
		}
	}
}

func TestClientAuditUsesConfiguredRotatingLog(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "selected-cli.log")
	manager, err := logging.OpenSingleFile(logPath, "warn", "never", "none")
	if err != nil {
		t.Fatal(err)
	}
	if err := recordClientAudit(io.Discard, manager, "cli.update_completed", map[string]string{"new_version": "1.2.3"}, "en"); err != nil {
		t.Fatal(err)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"event":"cli.update_completed"`) || !strings.Contains(string(data), `"new_version":"1.2.3"`) {
		t.Fatalf("configured audit log is missing update event: %s", data)
	}
}
