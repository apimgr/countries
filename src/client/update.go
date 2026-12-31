package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/apimgr/countries/src/common/i18n"
	"github.com/apimgr/countries/src/logging"
	"github.com/apimgr/countries/src/paths"
	"github.com/apimgr/countries/src/updater"
)

const (
	maxClientUpdateBytes     = 256 << 20
	clientUpdateStallTimeout = 60 * time.Second
	pendingClientUpdateEvent = "COUNTRIES_CLI_UPDATE_EVENT"
)

var (
	clientSemverPattern   = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
	clientDevelPattern    = regexp.MustCompile(`^[0-9a-f]{7,12}$`)
	clientBetaTimePattern = regexp.MustCompile(`^[0-9]{14}-beta$`)
)

func clientUpdateError(lang, key string, args map[string]string) error {
	code := clientUpdateExitCode(key)
	if key == "discovery_http" || key == "download_http" {
		status, _ := strconv.Atoi(args["status"])
		switch status {
		case http.StatusUnauthorized, http.StatusForbidden:
			code = 77
		case http.StatusNotFound:
			code = 66
		}
	}
	return withClientExitCode(code, errors.New(i18n.TranslateFormat(lang, "client.update.error."+key, args)))
}

func clientUpdateWrap(lang, key string, err error) error {
	return withClientExitCode(clientUpdateExitCode(key), fmt.Errorf("%s: %w", i18n.Translate(lang, "client.update.error."+key), err))
}

func clientUpdateExitCode(key string) int {
	switch key {
	case "invalid_checksum", "size", "checksum":
		return 65
	case "discovery_http", "discover", "read_discovery", "close_discovery", "download", "download_http":
		return 69
	case "permission":
		return 77
	case "workspace", "create_file", "save", "close_file", "binary_path", "install_path", "audit_directory", "audit_open", "audit_write", "audit_close", "audit_output":
		return 74
	default:
		return 1
	}
}

type clientVersion struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
}

type clientDiscovery struct {
	Versions   map[string]clientVersion `json:"cli_versions"`
	MinVersion string                   `json:"cli_min_version"`
	Version    string                   `json:"version"`
	Data       json.RawMessage          `json:"data"`
}

func checkAndApplyClientUpdate(serverURL, token, action string, auto, interactive bool, input io.Reader, output, stderr io.Writer, selectedLanguage ...string) error {
	return checkAndApplyClientUpdateWithPrompt(serverURL, token, action, auto, interactive, input, output, stderr, selectedLanguage, nil)
}

func checkAndApplyClientUpdateWithPrompt(serverURL, token, action string, auto, interactive bool, input io.Reader, output, stderr io.Writer, selectedLanguage []string, guiPrompt func(string, string) (bool, error)) error {
	return checkAndApplyClientUpdateWithPromptTimeout(serverURL, token, action, auto, interactive, input, output, stderr, selectedLanguage, guiPrompt, 15*time.Second)
}

func checkAndApplyClientUpdateWithPromptTimeout(serverURL, token, action string, auto, interactive bool, input io.Reader, output, stderr io.Writer, selectedLanguage []string, guiPrompt func(string, string) (bool, error), timeout time.Duration, requestOptions ...clientRequestOptions) error {
	options := clientRequestOptions{APIVersion: "v1", Retries: 3, RetryDelay: time.Second}
	if len(requestOptions) > 0 {
		options = requestOptions[0]
	}
	if serverURL == "" {
		return nil
	}
	lang := "en"
	if len(selectedLanguage) > 0 && i18n.IsSupported(selectedLanguage[0]) {
		lang = selectedLanguage[0]
	}
	client := &http.Client{Timeout: timeout}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, serverURL+"/api/autodiscover", nil)
	if err != nil {
		return clientUpdateWrap(lang, "create_discovery", err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Accept-Language", lang)
	request.Header.Set("User-Agent", projectName+"-cli/"+Version)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := clientDoWithRetry(ctx, client, request, options.Retries, options.RetryDelay)
	if err != nil {
		return clientUpdateWrap(lang, "discover", err)
	}
	body, readErr := io.ReadAll(io.LimitReader(response.Body, 2<<20))
	closeErr := response.Body.Close()
	if readErr != nil {
		return clientUpdateWrap(lang, "read_discovery", readErr)
	}
	if closeErr != nil {
		return clientUpdateWrap(lang, "close_discovery", closeErr)
	}
	if response.StatusCode == http.StatusNotFound {
		if action == "check" {
			_, err := fmt.Fprintln(output, i18n.Translate(lang, "client.update.none_metadata"))
			return withClientExitCode(74, err)
		}
		return nil
	}
	if response.StatusCode != http.StatusOK {
		return clientUpdateError(lang, "discovery_http", map[string]string{"status": strconv.Itoa(response.StatusCode)})
	}
	var discovery clientDiscovery
	if err := json.Unmarshal(body, &discovery); err != nil {
		return clientUpdateWrap(lang, "decode_discovery", err)
	}
	if len(discovery.Versions) == 0 && len(discovery.Data) > 0 {
		if err := json.Unmarshal(discovery.Data, &discovery); err != nil {
			return clientUpdateWrap(lang, "decode_data", err)
		}
	}
	if cliMajor, cliOK := clientVersionMajor(Version); cliOK {
		if serverMajor, serverOK := clientVersionMajor(discovery.Version); serverOK && cliMajor != serverMajor {
			warning := i18n.TranslateFormat(lang, "client.update.server_major_mismatch", map[string]string{"cli": Version, "server": discovery.Version})
			if _, err := fmt.Fprintln(stderr, warning); err != nil {
				return withClientExitCode(74, err)
			}
		}
	}
	key := runtime.GOOS + "-" + runtime.GOARCH
	available, hasVersion := discovery.Versions[key]
	minimum := strings.TrimSpace(discovery.MinVersion)
	forced := minimum != "" && clientVersionNeedsUpdate(Version, minimum)
	if forced {
		if err := recordClientAudit(stderr, options.LogManager, "cli.update_forced", map[string]string{"current_version": Version, "minimum": minimum, "os_arch": key}, lang); err != nil {
			return err
		}
	}
	if !hasVersion || !clientVersionNeedsUpdate(Version, available.Version) {
		if action == "check" {
			_, err := fmt.Fprintln(output, i18n.Translate(lang, "client.update.none_available"))
			return withClientExitCode(74, err)
		}
		if forced {
			return errors.New(i18n.TranslateFormat(lang, "client.update.too_old", map[string]string{"minimum": minimum, "binary": filepath.Base(os.Args[0])}))
		}
		return nil
	}
	if action == "check" {
		_, err := fmt.Fprintln(output, i18n.TranslateFormat(lang, "client.update.available", map[string]string{"version": available.Version, "current": Version}))
		return withClientExitCode(74, err)
	}
	install := action == "yes"
	if action != "yes" && !interactive && auto {
		install = true
	}
	if action != "yes" && interactive {
		answer, err := false, error(nil)
		if guiPrompt != nil {
			answer, err = guiPrompt(available.Version, lang)
		} else {
			answer, err = askClientUpdate(input, output, available.Version, lang)
		}
		if err != nil {
			return err
		}
		install = answer
	}
	if !install {
		if forced {
			return errors.New(i18n.TranslateFormat(lang, "client.update.too_old", map[string]string{"minimum": minimum, "binary": filepath.Base(os.Args[0])}))
		}
		return nil
	}
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return clientUpdateWrap(lang, "download", errors.New("HTTP transport is unavailable"))
	}
	downloadTransport := transport.Clone()
	downloadTransport.ResponseHeaderTimeout = timeout
	downloadCtx, downloadCancel := context.WithCancel(context.Background())
	defer downloadCancel()
	if err := installClientUpdate(downloadCtx, &http.Client{Transport: downloadTransport}, serverURL, token, key, available, stderr, options, clientUpdateStallTimeout, lang); err != nil {
		return err
	}
	event, err := json.Marshal(map[string]string{"old_version": Version, "new_version": available.Version, "os_arch": key})
	if err != nil {
		return clientUpdateWrap(lang, "encode_event", err)
	}
	if err := os.Setenv(pendingClientUpdateEvent, string(event)); err != nil {
		return clientUpdateWrap(lang, "prepare_event", err)
	}
	if err := updater.RestartSelf(); err != nil {
		_ = os.Unsetenv(pendingClientUpdateEvent)
		return clientUpdateWrap(lang, "restart", err)
	}
	return nil
}

func clientVersionMajor(version string) (string, bool) {
	version = strings.TrimSpace(strings.TrimPrefix(version, "v"))
	if version == "" || version == "dev" {
		return "", false
	}
	major, _, ok := strings.Cut(version, ".")
	if !ok || major == "" {
		return "", false
	}
	for _, digit := range major {
		if digit < '0' || digit > '9' {
			return "", false
		}
	}
	return major, true
}

func writePendingClientUpdateEvent(stderr io.Writer, manager *logging.Manager) error {
	data := os.Getenv(pendingClientUpdateEvent)
	if data == "" {
		return nil
	}
	if err := os.Unsetenv(pendingClientUpdateEvent); err != nil {
		return clientUpdateWrap(clientProcessLanguage, "clear_event", err)
	}
	fields := make(map[string]string)
	if err := json.Unmarshal([]byte(data), &fields); err != nil {
		return clientUpdateWrap(clientProcessLanguage, "decode_event", err)
	}
	return recordClientAudit(stderr, manager, "cli.update_completed", fields, clientProcessLanguage)
}

func installClientUpdate(ctx context.Context, client *http.Client, serverURL, token, osArch string, release clientVersion, stderr io.Writer, requestOptions clientRequestOptions, stallTimeout time.Duration, selectedLanguage ...string) error {
	lang := "en"
	if len(selectedLanguage) > 0 && i18n.IsSupported(selectedLanguage[0]) {
		lang = selectedLanguage[0]
	}
	if len(release.SHA256) != sha256.Size*2 {
		return clientUpdateError(lang, "invalid_checksum", nil)
	}
	if _, err := hex.DecodeString(release.SHA256); err != nil {
		return clientUpdateError(lang, "invalid_checksum", nil)
	}
	parsed, err := normalizeBaseURL(serverURL, lang)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(parsed, "https://") {
		return clientUpdateError(lang, "https", nil)
	}
	url := parsed + clientAPIPath(requestOptions.APIVersion, "cli/binaries/"+projectName+"-cli-"+osArch)
	downloadCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	request, err := http.NewRequestWithContext(downloadCtx, http.MethodGet, url, nil)
	if err != nil {
		return clientUpdateWrap(lang, "create_binary_request", err)
	}
	request.Header.Set("Accept", "application/octet-stream")
	request.Header.Set("Accept-Language", lang)
	request.Header.Set("User-Agent", projectName+"-cli/"+Version)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := clientDoWithRetry(downloadCtx, client, request, requestOptions.Retries, requestOptions.RetryDelay)
	if err != nil {
		return clientUpdateWrap(lang, "download", err)
	}
	defer func() { _ = response.Body.Close() }()
	if stallTimeout <= 0 {
		stallTimeout = clientUpdateStallTimeout
	}
	response.Body = &clientStallTimeoutReader{ReadCloser: response.Body, cancel: cancel, timeout: stallTimeout}
	if response.StatusCode != http.StatusOK {
		return clientUpdateError(lang, "download_http", map[string]string{"status": strconv.Itoa(response.StatusCode)})
	}
	tempDir, err := paths.CreateTempDir(internalName)
	if err != nil {
		return clientUpdateWrap(lang, "workspace", err)
	}
	defer func() { _ = os.RemoveAll(tempDir) }()
	tempPath := filepath.Join(tempDir, "cli.update.tmp")
	file, err := os.OpenFile(tempPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
	if err != nil {
		return clientUpdateWrap(lang, "create_file", err)
	}
	hash := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(file, hash), io.LimitReader(response.Body, maxClientUpdateBytes+1))
	fileErr := file.Close()
	if copyErr != nil {
		return clientUpdateWrap(lang, "save", copyErr)
	}
	if fileErr != nil {
		return clientUpdateWrap(lang, "close_file", fileErr)
	}
	if written == 0 || written > maxClientUpdateBytes {
		return clientUpdateError(lang, "size", map[string]string{"size": strconv.FormatInt(written, 10)})
	}
	actual := hex.EncodeToString(hash.Sum(nil))
	if !strings.EqualFold(actual, release.SHA256) {
		if err := recordClientAudit(stderr, requestOptions.LogManager, "cli.update_checksum_invalid", map[string]string{"expected_version": release.Version, "os_arch": osArch}, lang); err != nil {
			return err
		}
		return clientUpdateError(lang, "checksum", nil)
	}
	currentPath, err := os.Executable()
	if err != nil {
		return clientUpdateWrap(lang, "binary_path", err)
	}
	currentPath, err = filepath.EvalSymlinks(currentPath)
	if err != nil {
		return clientUpdateWrap(lang, "install_path", err)
	}
	if err := replaceClientBinary(currentPath, tempPath, lang); err != nil {
		return clientUpdateError(lang, "permission", map[string]string{"path": currentPath, "message": err.Error()})
	}
	return nil
}

type clientStallTimeoutReader struct {
	io.ReadCloser
	cancel  context.CancelFunc
	timeout time.Duration
}

func (r *clientStallTimeoutReader) Read(buffer []byte) (int, error) {
	if r.timeout <= 0 {
		return r.ReadCloser.Read(buffer)
	}
	timer := time.AfterFunc(r.timeout, r.cancel)
	read, err := r.ReadCloser.Read(buffer)
	timer.Stop()
	return read, err
}

func askClientUpdate(input io.Reader, output io.Writer, version string, selectedLanguage ...string) (bool, error) {
	lang := "en"
	if len(selectedLanguage) > 0 && i18n.IsSupported(selectedLanguage[0]) {
		lang = selectedLanguage[0]
	}
	if _, err := fmt.Fprint(output, i18n.TranslateFormat(lang, "client.update.prompt", map[string]string{"version": version})); err != nil {
		return false, withClientExitCode(74, err)
	}
	line, err := bufio.NewReader(input).ReadString('\n')
	if err != nil && len(line) == 0 {
		return false, nil
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, nil
	default:
		return false, nil
	}
}

func recordClientAudit(stderr io.Writer, manager *logging.Manager, event string, fields map[string]string, selectedLanguage ...string) error {
	lang := "en"
	if len(selectedLanguage) > 0 && i18n.IsSupported(selectedLanguage[0]) {
		lang = selectedLanguage[0]
	}
	if manager == nil {
		return withClientExitCode(74, clientUpdateWrap(lang, "audit_open", errors.New("client audit log is unavailable")))
	}
	anyFields := make(map[string]any, len(fields))
	for key, value := range fields {
		anyFields[key] = value
	}
	if err := manager.Audit(event, anyFields); err != nil {
		return withClientExitCode(74, clientUpdateWrap(lang, "audit_write", err))
	}
	line, err := json.Marshal(map[string]any{"timestamp": time.Now().UTC().Format(time.RFC3339Nano), "event": event, "fields": fields})
	if err != nil {
		return clientUpdateWrap(lang, "audit_encode", err)
	}
	if stderr == nil || stderr == io.Discard {
		return nil
	}
	if _, err := fmt.Fprintln(stderr, string(line)); err != nil {
		return withClientExitCode(74, clientUpdateWrap(lang, "audit_output", err))
	}
	return nil
}

func compareClientVersions(left, right string) int {
	a, aOK := parseClientVersion(left)
	b, bOK := parseClientVersion(right)
	if !aOK || !bOK || a.kind != b.kind {
		return 0
	}
	if a.kind == "devel" {
		if a.raw == b.raw {
			return 0
		}
		return -1
	}
	if a.kind == "beta-time" {
		return strings.Compare(a.value, b.value)
	}
	return compareSemVer(a.value, b.value)
}

type parsedClientVersion struct {
	kind  string
	value string
	raw   string
}

func parseClientVersion(value string) (parsedClientVersion, bool) {
	value = strings.TrimSpace(value)
	if clientDevelPattern.MatchString(value) {
		return parsedClientVersion{kind: "devel", raw: value}, true
	}
	if clientBetaTimePattern.MatchString(value) {
		stamp := strings.TrimSuffix(value, "-beta")
		if _, err := time.Parse("20060102150405", stamp); err != nil {
			return parsedClientVersion{}, false
		}
		return parsedClientVersion{kind: "beta-time", value: stamp, raw: value}, true
	}
	if strings.HasSuffix(value, "-beta") {
		base := strings.TrimSuffix(value, "-beta")
		if clientSemverPattern.MatchString(base) && !strings.ContainsAny(strings.TrimPrefix(base, "v"), "+-") {
			return parsedClientVersion{kind: "beta-semver", value: strings.TrimPrefix(base, "v"), raw: value}, true
		}
		return parsedClientVersion{}, false
	}
	if !clientSemverPattern.MatchString(value) {
		return parsedClientVersion{}, false
	}
	return parsedClientVersion{kind: "stable", value: strings.TrimPrefix(value, "v"), raw: value}, true
}

func clientVersionNeedsUpdate(current, published string) bool {
	a, aOK := parseClientVersion(current)
	b, bOK := parseClientVersion(published)
	if !aOK || !bOK || a.kind != b.kind {
		return true
	}
	if a.kind == "devel" {
		return a.raw != b.raw
	}
	return compareClientVersions(current, published) < 0
}

func compareSemVer(left, right string) int {
	leftCore, leftPre, _ := strings.Cut(left, "-")
	rightCore, rightPre, _ := strings.Cut(right, "-")
	leftCore, _, _ = strings.Cut(leftCore, "+")
	rightCore, _, _ = strings.Cut(rightCore, "+")
	leftParts := strings.Split(leftCore, ".")
	rightParts := strings.Split(rightCore, ".")
	for index := 0; index < 3; index++ {
		if order := compareDecimal(leftParts[index], rightParts[index]); order != 0 {
			return order
		}
	}
	if leftPre == "" && rightPre != "" {
		return 1
	}
	if leftPre != "" && rightPre == "" {
		return -1
	}
	if leftPre == "" {
		return 0
	}
	leftIDs := strings.Split(leftPre, ".")
	rightIDs := strings.Split(rightPre, ".")
	for index := 0; index < len(leftIDs) && index < len(rightIDs); index++ {
		leftNumeric, rightNumeric := decimalIdentifier(leftIDs[index]), decimalIdentifier(rightIDs[index])
		switch {
		case leftNumeric && rightNumeric:
			if order := compareDecimal(leftIDs[index], rightIDs[index]); order != 0 {
				return order
			}
		case leftNumeric:
			return -1
		case rightNumeric:
			return 1
		default:
			if order := strings.Compare(leftIDs[index], rightIDs[index]); order != 0 {
				return order
			}
		}
	}
	return compareInt(len(leftIDs), len(rightIDs))
}

func decimalIdentifier(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range value {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}

func compareDecimal(left, right string) int {
	if len(left) > len(right) {
		return 1
	}
	if len(left) < len(right) {
		return -1
	}
	return strings.Compare(left, right)
}

func compareInt(left, right int) int {
	if left > right {
		return 1
	}
	if left < right {
		return -1
	}
	return 0
}
