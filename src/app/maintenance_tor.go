package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/apimgr/countries/src/common/i18n"
	"github.com/apimgr/countries/src/config"
	"github.com/apimgr/countries/src/overlay"
	"golang.org/x/term"
)

type maintenanceExitError struct {
	code    int
	message string
}

func (e *maintenanceExitError) Error() string { return e.message }

func maintenanceTorCommand(args []string, cfg *config.Config, configDir, dataDir string, options config.CommandOptions) error {
	if len(args) == 0 {
		return errors.New("usage: countries --maintenance tor <status|validate|restart|regenerate|vanity|import-keys>")
	}
	command, rest := args[0], args[1:]
	method, endpoint := http.MethodPost, ""
	var body map[string]any
	switch command {
	case "status":
		if len(rest) != 0 {
			return errors.New("usage: countries --maintenance tor status")
		}
		method, endpoint = http.MethodGet, "/server/tor/status"
	case "validate":
		if len(rest) != 0 {
			return errors.New("usage: countries --maintenance tor validate")
		}
		endpoint = "/server/tor/validate"
	case "restart":
		if len(rest) != 0 {
			return errors.New("usage: countries --maintenance tor restart")
		}
		endpoint = "/server/tor/restart"
	case "regenerate":
		confirmed, remaining, parseErr := parseTorYes(rest)
		if parseErr != nil || len(remaining) != 0 {
			return errors.New("usage: countries --maintenance tor regenerate [--yes]")
		}
		if err := confirmTorAction(confirmed); err != nil {
			return err
		}
		endpoint, body = "/server/tor/regenerate", map[string]any{"confirm": true}
	case "vanity":
		return maintenanceTorVanity(rest, cfg, options, configDir, dataDir)
	case "import-keys":
		confirmed, remaining, parseErr := parseTorYes(rest)
		if parseErr != nil || len(remaining) != 1 || !filepath.IsAbs(remaining[0]) {
			return errors.New("usage: countries --maintenance tor import-keys <absolute-path> [--yes]")
		}
		if err := confirmTorAction(confirmed); err != nil {
			return err
		}
		endpoint, body = "/server/tor/import-keys", map[string]any{"path": remaining[0], "confirm": true}
	default:
		return fmt.Errorf("unknown Tor maintenance command %q", command)
	}
	return maintenanceTorRequest(cfg, options, configDir, dataDir, method, endpoint, body)
}

func maintenanceTorVanity(args []string, cfg *config.Config, options config.CommandOptions, configDir, dataDir string) error {
	if len(args) == 0 {
		return errors.New("usage: countries --maintenance tor vanity <start|stop|apply>")
	}
	command, rest := args[0], args[1:]
	method, endpoint := http.MethodPost, ""
	var body map[string]any
	switch command {
	case "start":
		prefix, workers, remaining, err := parseTorVanityStart(rest)
		if err != nil || len(remaining) != 0 || prefix == "" {
			return errors.New("usage: countries --maintenance tor vanity start --prefix <prefix> [--workers <count>]")
		}
		body = map[string]any{"prefix": prefix}
		if workers != 0 {
			body["workers"] = workers
		}
		endpoint = "/server/tor/vanity/start"
	case "stop":
		if len(rest) != 0 {
			return errors.New("usage: countries --maintenance tor vanity stop")
		}
		endpoint = "/server/tor/vanity/stop"
	case "apply":
		confirmed, remaining, parseErr := parseTorYes(rest)
		if parseErr != nil || len(remaining) > 1 {
			return errors.New("usage: countries --maintenance tor vanity apply [address-prefix] [--yes]")
		}
		if err := confirmTorAction(confirmed); err != nil {
			return err
		}
		body = map[string]any{"confirm": true}
		if len(remaining) == 1 {
			body["address"] = remaining[0]
		}
		endpoint = "/server/tor/vanity/apply"
	default:
		return fmt.Errorf("unknown Tor vanity command %q", command)
	}
	return maintenanceTorRequest(cfg, options, configDir, dataDir, method, endpoint, body)
}

func parseTorYes(args []string) (bool, []string, error) {
	yes := false
	remaining := make([]string, 0, len(args))
	for _, arg := range args {
		if arg == "--yes" {
			yes = true
			continue
		}
		if strings.HasPrefix(arg, "-") {
			return false, nil, fmt.Errorf("unknown option %q", arg)
		}
		remaining = append(remaining, arg)
	}
	return yes, remaining, nil
}

func confirmTorAction(yes bool) error {
	if yes {
		return nil
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return errors.New("destructive Tor operation requires an interactive confirmation or --yes")
	}
	if _, err := fmt.Fprint(os.Stderr, "This operation replaces the current onion address. Type yes to continue: "); err != nil {
		return err
	}
	answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if strings.TrimSpace(strings.ToLower(answer)) != "yes" {
		return errors.New("tor operation cancelled")
	}
	return nil
}

func parseTorVanityStart(args []string) (string, int, []string, error) {
	var prefix string
	workers := 0
	remaining := make([]string, 0, len(args))
	for index := 0; index < len(args); index++ {
		switch args[index] {
		case "--prefix":
			if index+1 >= len(args) {
				return "", 0, nil, errors.New("--prefix requires a value")
			}
			index++
			prefix = args[index]
		case "--workers":
			if index+1 >= len(args) {
				return "", 0, nil, errors.New("--workers requires a value")
			}
			index++
			value, err := strconv.Atoi(args[index])
			if err != nil {
				return "", 0, nil, err
			}
			workers = value
		default:
			if strings.HasPrefix(args[index], "--prefix=") {
				prefix = strings.TrimPrefix(args[index], "--prefix=")
				continue
			}
			if strings.HasPrefix(args[index], "--workers=") {
				value, err := strconv.Atoi(strings.TrimPrefix(args[index], "--workers="))
				if err != nil {
					return "", 0, nil, err
				}
				workers = value
				continue
			}
			remaining = append(remaining, args[index])
		}
	}
	return prefix, workers, remaining, nil
}

func maintenanceTorRequest(cfg *config.Config, options config.CommandOptions, configDir, dataDir, method, endpoint string, body map[string]any) error {
	language := options.Lang
	if strings.TrimSpace(language) == "" {
		language = cfg.Lang
	}
	portSpec := strings.TrimSpace(options.Port)
	if portSpec == "" {
		portSpec = strings.TrimSpace(os.Getenv("PORT"))
	}
	if portSpec == "" {
		portSpec = strings.TrimSpace(cfg.Server.Port)
	}
	httpPort, httpsPort, err := resolveServerListeners(portSpec, cfg.Server.SSL.Enabled || cfg.Server.SSL.LetsEncrypt.Enabled)
	if err != nil {
		return fmt.Errorf("server.port is invalid: %w", err)
	}
	scheme, port := "http", httpPort
	if port == "" {
		scheme, port = "https", httpsPort
	}
	host, ok := probeTorServer(scheme, port)
	if !ok {
		if endpoint == "/server/tor/status" {
			return printLocalTorStatus(cfg, configDir, dataDir)
		}
		if endpoint == "/server/tor/validate" {
			return printLocalTorValidation(cfg, configDir, dataDir)
		}
		return &maintenanceExitError{code: 69, message: i18n.Translate(language, "cli.tor.no_server")}
	}
	requestCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(encoded)
	}
	target := (&url.URL{Scheme: scheme, Host: net.JoinHostPort(host, port), Path: endpoint}).String()
	request, err := http.NewRequestWithContext(requestCtx, method, target, payload)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+cfg.Server.Token)
	request.Header.Set("Content-Type", "application/json")
	transport := &http.Transport{Proxy: nil}
	if scheme == "https" {
		// The request targets this process's loopback TLS listener, matching healthcheck_self.
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	client := &http.Client{Timeout: 10 * time.Minute, Transport: transport, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return err
	}
	if response.StatusCode == http.StatusNotFound {
		return &maintenanceExitError{code: 77, message: i18n.Translate(language, "cli.tor.token_rejected")}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		_, _ = fmt.Fprintln(os.Stdout, string(data))
		return fmt.Errorf("tor control request returned HTTP %d", response.StatusCode)
	}
	var formatted bytes.Buffer
	if err := json.Indent(&formatted, data, "", "  "); err != nil {
		return fmt.Errorf("decode Tor control response: %w", err)
	}
	_, err = fmt.Fprintln(os.Stdout, formatted.String())
	return err
}

func probeTorServer(scheme, port string) (string, bool) {
	transport := &http.Transport{Proxy: nil}
	if scheme == "https" {
		// Probing the loopback listener does not require public certificate verification.
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	client := &http.Client{Timeout: 3 * time.Second, Transport: transport, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	for _, host := range []string{"127.0.0.1", "::1"} {
		request, err := http.NewRequest(http.MethodGet, (&url.URL{Scheme: scheme, Host: net.JoinHostPort(host, port), Path: "/server/healthz"}).String(), nil)
		if err != nil {
			continue
		}
		response, err := client.Do(request)
		if err != nil {
			continue
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusNotFound {
			return host, true
		}
	}
	return "", false
}

func printLocalTorStatus(cfg *config.Config, configDir, dataDir string) error {
	manager := overlay.NewManager(overlay.Options{Config: *cfg, ConfigDir: configDir, DataDir: dataDir})
	status := manager.ControlStatus()
	status["version"] = Version
	if hostname, err := os.ReadFile(filepath.Join(dataDir, "tor", "site", "hostname")); err == nil && strings.TrimSpace(string(hostname)) != "" {
		status["onion_address"] = strings.TrimSpace(string(hostname))
	}
	return printTorJSON(map[string]any{"ok": true, "data": status})
}

func printLocalTorValidation(cfg *config.Config, configDir, dataDir string) error {
	manager := overlay.NewManager(overlay.Options{Config: *cfg, ConfigDir: configDir, DataDir: dataDir})
	valid, validationErrors, err := manager.ValidateTor(context.Background())
	if err != nil {
		return err
	}
	return printTorJSON(map[string]any{"ok": true, "data": map[string]any{"valid": valid, "errors": validationErrors}})
}

func printTorJSON(value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(data))
	return err
}
