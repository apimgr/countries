//go:build e2e

package e2e

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"html"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/log"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
	"github.com/chromedp/chromedp/remote"
)

var (
	baseURL          string
	artifactDir      string
	serverLog        *os.File
	serverCommand    *exec.Cmd
	allocatorCtx     context.Context
	allocatorStop    context.CancelFunc
	browserRoot      context.Context
	browserStop      context.CancelFunc
	e2eOperatorToken string
	e2eMetricsTokens map[string]string
)

func TestMain(m *testing.M) {
	artifactDir = os.Getenv("COUNTRIES_E2E_TMPDIR")
	port := os.Getenv("COUNTRIES_E2E_PORT")
	binary := os.Getenv("COUNTRIES_E2E_BINARY")
	wsURL := os.Getenv("CHROMEDP_REMOTE_WS")
	configuredBaseURL := os.Getenv("COUNTRIES_E2E_BASE_URL")
	if artifactDir == "" || port == "" || binary == "" || wsURL == "" {
		fmt.Fprintln(os.Stderr, "COUNTRIES_E2E_TMPDIR, COUNTRIES_E2E_PORT, COUNTRIES_E2E_BINARY, and CHROMEDP_REMOTE_WS are required")
		os.Exit(2)
	}
	for _, dir := range []string{"config", "data", "logs", "cache", "backup", "failures"} {
		if err := os.MkdirAll(filepath.Join(artifactDir, dir), 0o700); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}
	feedData := []byte(`{"resultsPerPage":0,"startIndex":0,"totalResults":0,"vulnerabilities":[]}`)
	feedDigest := sha256.Sum256(feedData)
	var compressedFeed bytes.Buffer
	feedWriter := gzip.NewWriter(&compressedFeed)
	if _, err := feedWriter.Write(feedData); err != nil {
		fmt.Fprintln(os.Stderr, "compress E2E NVD feed:", err)
		os.Exit(2)
	}
	if err := feedWriter.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "close E2E NVD feed:", err)
		os.Exit(2)
	}
	dependencyHandler := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch {
		case request.URL.Path == "/public-ip":
			remoteHost, _, err := net.SplitHostPort(request.RemoteAddr)
			if err != nil {
				http.Error(w, "invalid client address", http.StatusBadRequest)
				return
			}
			ip := net.ParseIP(remoteHost)
			if ip != nil && ip.To4() != nil {
				_, _ = io.WriteString(w, "8.8.8.8\n")
			} else {
				_, _ = io.WriteString(w, "2606:4700:4700::1111\n")
			}
		case strings.HasSuffix(request.URL.Path, ".meta"):
			w.Header().Set("Content-Type", "text/plain")
			_, _ = fmt.Fprintf(w, "sha256: %s\n", hex.EncodeToString(feedDigest[:]))
		case strings.HasSuffix(request.URL.Path, ".json.gz"):
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(compressedFeed.Bytes())
		case request.URL.Path == "/releases":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "[]")
		default:
			http.NotFound(w, request)
		}
	})
	dependencyStub, caCertificate, stubErr := newDependencyStub(dependencyHandler, port)
	if stubErr != nil {
		fmt.Fprintln(os.Stderr, stubErr)
		os.Exit(2)
	}
	publicIPV4Stub, publicIPV4URL, stubErr := newPlainDependencyStub(dependencyHandler, "tcp4", "127.0.0.1", port)
	if stubErr != nil {
		fmt.Fprintln(os.Stderr, stubErr)
		os.Exit(2)
	}
	publicIPV6Stub, publicIPV6URL, stubErr := newPlainDependencyStub(dependencyHandler, "tcp6", "::1", port)
	if stubErr != nil {
		publicIPV4Stub.Close()
		fmt.Fprintln(os.Stderr, stubErr)
		os.Exit(2)
	}
	dependencyURL := dependencyStub.URL
	if err := os.Setenv("COUNTRIES_E2E_PUBLIC_IP_URLS", publicIPV4URL+"/public-ip,"+publicIPV6URL+"/public-ip"); err != nil {
		fmt.Fprintln(os.Stderr, "configure E2E public IP stub:", err)
		os.Exit(2)
	}
	if err := os.Setenv("COUNTRIES_E2E_UPDATER_URL", dependencyURL+"/releases"); err != nil {
		fmt.Fprintln(os.Stderr, "configure E2E updater stub:", err)
		os.Exit(2)
	}
	certificatePath := filepath.Join(artifactDir, "config", "e2e-ca.pem")
	if err := os.WriteFile(certificatePath, caCertificate, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	databasePath := filepath.Join(artifactDir, "data", "db", "server.db")
	fixtureConfig := fmt.Sprintf("data:\n  cve:\n    source: %q\nserver:\n  port: %q\n  address: 0.0.0.0\n  database:\n    driver: sqlite\n    url: %q\n  geoip:\n    enabled: false\n  tor:\n    enabled: false\n  i2p:\n    enabled: false\n  security:\n    blocklists:\n      enabled: false\n  rate_limit:\n    global_burst: 10000\n    read:\n      requests: 10000\n      window: 60\n    write:\n      requests: 10000\n      window: 60\n    health:\n      requests: 10000\n      window: 60\n    strict:\n      requests: 10000\n      window: 60\n    auth_failures:\n      requests: 10000\n      window: 60\n", dependencyURL, port, databasePath)
	if err := os.WriteFile(filepath.Join(artifactDir, "config", "server.yml"), []byte(fixtureConfig), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	tokenEntropy := make([]byte, 32)
	if _, err := rand.Read(tokenEntropy); err != nil {
		fmt.Fprintln(os.Stderr, "generate E2E operator token:", err)
		os.Exit(2)
	}
	tokenCharacters := make([]byte, len(tokenEntropy))
	for index, value := range tokenEntropy {
		tokenCharacters[index] = alphabet[int(value)%len(alphabet)]
	}
	e2eOperatorToken = "adm_" + string(tokenCharacters)
	e2eMetricsTokens = make(map[string]string, 3)
	for _, service := range []string{"prometheus", "grafana", "loki"} {
		serviceEntropy := make([]byte, 32)
		if _, err := rand.Read(serviceEntropy); err != nil {
			fmt.Fprintf(os.Stderr, "generate E2E %s metrics token: %v\n", service, err)
			os.Exit(2)
		}
		serviceCharacters := make([]byte, len(serviceEntropy))
		for index, value := range serviceEntropy {
			serviceCharacters[index] = alphabet[int(value)%len(alphabet)]
		}
		e2eMetricsTokens[service] = "mtr_" + string(serviceCharacters)
	}
	secretsConfig := fmt.Sprintf("server:\n  token: %s\nmetrics:\n  prometheus:\n    token: %s\n  grafana:\n    token: %s\n  loki:\n    token:\n      pull: %s\n", e2eOperatorToken, e2eMetricsTokens["prometheus"], e2eMetricsTokens["grafana"], e2eMetricsTokens["loki"])
	if err := os.WriteFile(filepath.Join(artifactDir, "config", "secrets.yml"), []byte(secretsConfig), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	baseURL = configuredBaseURL
	if baseURL == "" {
		baseURL = "http://127.0.0.1:" + port
	}
	logPath := filepath.Join(artifactDir, "logs", "server.log")
	var err error
	serverLog, err = os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	serverCommand = exec.Command(binary, "--address=0.0.0.0", "--port="+port,
		"--config="+filepath.Join(artifactDir, "config"), "--data="+filepath.Join(artifactDir, "data"), "--log="+filepath.Join(artifactDir, "logs"), "--color=no", "--debug")
	serverCommand.Env = make([]string, 0, len(os.Environ())+5)
	for _, value := range os.Environ() {
		if strings.HasPrefix(value, "CONFIG_DIR=") || strings.HasPrefix(value, "DATA_DIR=") || strings.HasPrefix(value, "DATABASE_DIR=") || strings.HasPrefix(value, "CACHE_DIR=") || strings.HasPrefix(value, "LOG_DIR=") || strings.HasPrefix(value, "LOGS_DIR=") || strings.HasPrefix(value, "BACKUP_DIR=") || strings.HasPrefix(value, "SSL_CERT_FILE=") {
			continue
		}
		serverCommand.Env = append(serverCommand.Env, value)
	}
	serverCommand.Env = append(serverCommand.Env,
		"CONFIG_DIR="+filepath.Join(artifactDir, "config"),
		"DATA_DIR="+filepath.Join(artifactDir, "data"),
		"DATABASE_DIR="+filepath.Join(artifactDir, "data", "db"),
		"CACHE_DIR="+filepath.Join(artifactDir, "cache"),
		"LOG_DIR="+filepath.Join(artifactDir, "logs"),
		"BACKUP_DIR="+filepath.Join(artifactDir, "backup"),
		"SSL_CERT_FILE="+certificatePath,
	)
	serverCommand.Stdout, serverCommand.Stderr = serverLog, serverLog
	if err := serverCommand.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	allocatorCtx, allocatorStop = remote.NewAllocator(context.Background(), wsURL)
	if err := waitForServer(30 * time.Second); err != nil {
		fmt.Fprintln(os.Stderr, err)
		_ = serverCommand.Process.Kill()
		os.Exit(2)
	}
	browserRoot, browserStop = chromedp.NewContext(allocatorCtx)
	if _, err := chromedp.Run(browserRoot, chromedp.Navigate("about:blank")); err != nil {
		fmt.Fprintln(os.Stderr, "connect to the headless browser:", err)
		_ = serverCommand.Process.Kill()
		os.Exit(2)
	}
	code := m.Run()
	dependencyStub.Close()
	publicIPV4Stub.Close()
	publicIPV6Stub.Close()
	browserStop()
	allocatorStop()
	_ = serverCommand.Process.Kill()
	_, _ = serverCommand.Process.Wait()
	_ = serverLog.Close()
	os.Exit(code)
}

func newDependencyStub(handler http.Handler, excludedPort string) (*httptest.Server, []byte, error) {
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate E2E test CA key: %w", err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Countries E2E Test CA"},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, fmt.Errorf("create E2E test CA certificate: %w", err)
	}
	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate E2E stub key: %w", err)
	}
	serverTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "localhost"},
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour),
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTemplate, caTemplate, &serverKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, fmt.Errorf("create E2E stub certificate: %w", err)
	}
	serverKeyDER, err := x509.MarshalPKCS8PrivateKey(serverKey)
	if err != nil {
		return nil, nil, fmt.Errorf("encode E2E stub private key: %w", err)
	}
	pair, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverDER}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: serverKeyDER}),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("load E2E stub TLS keypair: %w", err)
	}
	server := httptest.NewUnstartedServer(handler)
	listener, err := listenE2ELoopback("tcp4", "127.0.0.1", excludedPort)
	if err != nil {
		return nil, nil, fmt.Errorf("listen for E2E dependencies: %w", err)
	}
	_ = server.Listener.Close()
	server.Listener = listener
	server.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	return server, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), nil
}

func newPlainDependencyStub(handler http.Handler, network, host, excludedPort string) (*httptest.Server, string, error) {
	listener, err := listenE2ELoopback(network, host, excludedPort)
	if err != nil {
		return nil, "", err
	}
	server := httptest.NewUnstartedServer(handler)
	_ = server.Listener.Close()
	server.Listener = listener
	server.Start()
	return server, server.URL, nil
}

func listenE2ELoopback(network, host, excludedPort string) (net.Listener, error) {
	start := time.Now().UnixNano() % 1000
	for offset := int64(0); offset < 1000; offset++ {
		port := 64000 + (start+offset)%1000
		if strconv.Itoa(int(port)) == excludedPort {
			continue
		}
		listener, err := net.Listen(network, net.JoinHostPort(host, strconv.Itoa(int(port))))
		if err == nil {
			return listener, nil
		}
	}
	return nil, fmt.Errorf("no available %s E2E dependency port in 64000-64999", network)
}

func waitForServer(timeout time.Duration) error {
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		response, err := client.Get(baseURL + "/api/v1/server/healthz")
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return nil
			}
		}
		if serverCommand.ProcessState != nil {
			return fmt.Errorf("server exited before becoming healthy; see %s", filepath.Join(artifactDir, "logs", "server.log"))
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("server did not become healthy within %s; see %s", timeout, filepath.Join(artifactDir, "logs", "server.log"))
}

type pageCase struct {
	path    string
	title   string
	content string
}

var pages = []pageCase{
	{path: "/", title: "Countries", content: "Countries"},
	{path: "/search", title: "Search Countries", content: "Search"},
	{path: "/search?q=Japan", title: "Search Countries", content: "Japan"},
	{path: "/coordinates", title: "Find Nearest Country", content: "Latitude"},
	{path: "/coordinates?lat=40.7128&lon=-74.0060", title: "Find Nearest Country", content: "Nearest Country"},
	{path: "/server/docs/swagger", title: "REST API", content: "OpenAPI"},
	{path: "/server/docs/graphql", title: "GraphQL Explorer", content: "GraphQL"},
	{path: "/server/about", title: "About", content: "Countries"},
	{path: "/server/help", title: "Help", content: "Countries"},
	{path: "/server/help/mcp", title: "MCP server help", content: "Endpoint URL"},
	{path: "/server/privacy", title: "Privacy", content: "Privacy"},
	{path: "/server/terms", title: "Terms", content: "Terms"},
	{path: "/server/security", title: "Security", content: "Security"},
	{path: "/server/security/policy", title: "Security disclosure policy", content: "Scope"},
	{path: "/server/security/thanks", title: "Security acknowledgments", content: "Acknowledged researchers"},
	{path: "/server/contact", title: "Contact", content: "Contact"},
	{path: "/server/dpo", title: "Data Protection", content: "Data"},
	{path: "/server/preferences", title: "Preferences", content: "Appearance"},
	{path: "/server/preferences/sync", title: "Preferences", content: "sync"},
	{path: "/server/preferences/tokens", title: "Owner tokens", content: "New token"},
	{path: "/server/healthz", title: "Service health", content: "Status"},
}

func getHTML(client *http.Client, path string) (*http.Response, error) {
	request, err := http.NewRequest(http.MethodGet, baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "text/html")
	return client.Do(request)
}

func TestTier1InternalLinksAndAssets(t *testing.T) {
	client := &http.Client{Timeout: 10 * time.Second}
	serverOrigin, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	attribute := regexp.MustCompile(`(?i)(?:href|src)=["']([^"']+)["']`)
	queue := []string{"/"}
	visited := make(map[string]bool)
	for len(queue) > 0 {
		path := queue[0]
		queue = queue[1:]
		if visited[path] {
			continue
		}
		visited[path] = true
		response, err := getHTML(client, path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if readErr != nil {
			t.Fatalf("read %s: %v", path, readErr)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("GET %s returned %d", path, response.StatusCode)
		}
		for _, match := range attribute.FindAllStringSubmatch(string(body), -1) {
			resource := strings.TrimSpace(match[1])
			parsed, parseErr := url.Parse(resource)
			if parseErr != nil || resource == "" {
				continue
			}
			pageURL, baseErr := url.Parse(path)
			if baseErr != nil {
				t.Fatalf("parse crawl base %q: %v", path, baseErr)
			}
			currentPage := serverOrigin.ResolveReference(pageURL)
			resolved := currentPage.ResolveReference(parsed)
			if !strings.EqualFold(resolved.Scheme, serverOrigin.Scheme) || !strings.EqualFold(resolved.Host, serverOrigin.Host) {
				continue
			}
			resolved.Fragment = ""
			if resolved.Path == "" {
				resolved.Path = "/"
			}
			resource = resolved.RequestURI()
			if visited[resource] {
				continue
			}
			linkedRequest, err := http.NewRequest(http.MethodGet, baseURL+resource, nil)
			if err != nil {
				t.Errorf("build linked resource request %s from %s: %v", resource, path, err)
				continue
			}
			linkedRequest.Header.Set("Accept", "text/html")
			linkedResponse, err := client.Do(linkedRequest)
			if err != nil {
				t.Errorf("GET linked resource %s from %s: %v", resource, path, err)
				continue
			}
			linkedBody, linkedReadErr := io.ReadAll(linkedResponse.Body)
			contentType := linkedResponse.Header.Get("Content-Type")
			_ = linkedResponse.Body.Close()
			if linkedReadErr != nil {
				t.Errorf("read linked resource %s from %s: %v", resource, path, linkedReadErr)
				continue
			}
			if linkedResponse.StatusCode >= http.StatusBadRequest {
				graphQLTransport := resolved.Path == "/api/graphql" || strings.HasSuffix(resolved.Path, "/server/graphql")
				if graphQLTransport && linkedResponse.StatusCode == http.StatusUnprocessableEntity && strings.Contains(contentType, "application/graphql-response+json") {
					continue
				}
				t.Errorf("linked resource %s from %s returned %d", resource, path, linkedResponse.StatusCode)
				continue
			}
			if strings.HasPrefix(contentType, "text/html") {
				queue = append(queue, resource)
			} else if linkedResponse.StatusCode != http.StatusOK {
				t.Errorf("asset %s from %s returned %d, want 200", resource, path, linkedResponse.StatusCode)
			} else if len(linkedBody) == 0 {
				t.Errorf("asset %s from %s is empty", resource, path)
			}
		}
	}
}

func TestTier2AllPagesWithoutJavaScript(t *testing.T) {
	ctx := browserContext(t)
	if _, err := chromedp.Run(ctx, disableScripts()); err != nil {
		t.Fatal(err)
	}
	for _, page := range pages {
		page := page
		t.Run(page.path, func(t *testing.T) {
			if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+page.path), chromedp.WaitVisible("main#main-content")); err != nil {
				t.Fatalf("navigate without JavaScript: %v", err)
			}
			text, err := chromedp.Run(ctx, chromedp.Text("main#main-content"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(text, page.content) {
				t.Errorf("SSR content %q is missing without JavaScript", page.content)
			}
		})
	}
	assertBrowser404Page(t, ctx)
	assertBrowser500Page(t, ctx)
}

func TestTier3AllPagesWithJavaScript(t *testing.T) {
	ctx := browserContext(t)
	var browserErrors []string
	var browserErrorsMu sync.Mutex
	requestURLs := make(map[network.RequestID]string)
	requestTypes := make(map[network.RequestID]network.ResourceType)
	if err := chromedp.Do(ctx,
		protocolAction(log.Enable, cdp.Empty{}),
		protocolAction(network.Enable, network.EnableParams{}),
		protocolAction(runtime.Enable, cdp.Empty{}),
	); err != nil {
		t.Fatal(err)
	}
	listenTargetEvent(ctx, runtime.ExceptionThrown, func(entry runtime.EventExceptionThrown) {
		appendBrowserError(&browserErrorsMu, &browserErrors, entry.ExceptionDetails.Text)
	})
	listenTargetEvent(ctx, log.EntryAdded, func(entry log.EventEntryAdded) {
		if entry.Entry != nil && entry.Entry.Level == log.EntryLevelError {
			appendBrowserError(&browserErrorsMu, &browserErrors, entry.Entry.Text)
		}
	})
	listenTargetEvent(ctx, network.RequestWillBeSent, func(entry network.EventRequestWillBeSent) {
		browserErrorsMu.Lock()
		requestURLs[entry.RequestID] = entry.Request.URL
		requestTypes[entry.RequestID] = entry.Type
		browserErrorsMu.Unlock()
	})
	listenTargetEvent(ctx, network.LoadingFailed, func(entry network.EventLoadingFailed) {
		browserErrorsMu.Lock()
		requestURL := requestURLs[entry.RequestID]
		requestType := requestTypes[entry.RequestID]
		browserErrorsMu.Unlock()
		if isFrontendAssetOrRequest(requestURL, requestType) {
			appendBrowserError(&browserErrorsMu, &browserErrors, entry.ErrorText)
		}
	})
	listenTargetEvent(ctx, network.ResponseReceived, func(entry network.EventResponseReceived) {
		if entry.Response != nil && entry.Response.Status >= 400 && isFrontendAssetOrRequest(entry.Response.URL, entry.Type) {
			appendBrowserError(&browserErrorsMu, &browserErrors, fmt.Sprintf("%s returned HTTP %d", entry.Response.URL, entry.Response.Status))
		}
	})
	for _, page := range pages {
		page := page
		t.Run(page.path, func(t *testing.T) {
			if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+page.path), chromedp.WaitVisible("main#main-content")); err != nil {
				t.Fatalf("navigate with JavaScript: %v", err)
			}
			text, err := chromedp.Run(ctx, chromedp.Text("main#main-content"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(text, page.content) {
				t.Errorf("SSR content %q is missing with JavaScript", page.content)
			}
		})
	}
	browserErrorsMu.Lock()
	if len(browserErrors) > 0 {
		browserErrorsMu.Unlock()
		t.Fatalf("browser console or request errors while visiting pages: %s", strings.Join(browserErrors, "; "))
	}
	browserErrorsMu.Unlock()
	assertBrowser404Page(t, ctx)
	assertBrowser500Page(t, ctx)
}

func assertBrowser500Page(t *testing.T, ctx context.Context) {
	t.Helper()
	if err := chromedp.Do(ctx,
		protocolAction(network.SetExtraHTTPHeaders, network.SetExtraHTTPHeadersParams{Headers: network.Headers{"Authorization": "Bearer " + e2eOperatorToken}}),
		chromedp.Navigate(baseURL+"/debug/error500"),
		chromedp.WaitVisible("main#main-content"),
	); err != nil {
		t.Fatalf("render themed 500 page in browser: %v", err)
	}
	body, err := chromedp.Run(ctx, chromedp.OuterHTML("html"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "The request could not be completed") || !strings.Contains(body, ">500<") {
		t.Errorf("browser 500 page is not themed: %s", body)
	}
	if strings.Contains(strings.ToLower(body), "stack trace") || strings.Contains(body, "goroutine ") {
		t.Errorf("browser 500 page leaked a stack trace: %s", body)
	}
}

func assertBrowser404Page(t *testing.T, ctx context.Context) {
	t.Helper()
	if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+"/not-a-real-page"), chromedp.WaitVisible("main#main-content")); err != nil {
		t.Fatalf("render themed 404 page in browser: %v", err)
	}
	body, err := chromedp.Run(ctx, chromedp.OuterHTML("html"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "Request error") || !strings.Contains(body, "The requested page was not found.") || !strings.Contains(body, ">404<") {
		t.Errorf("browser 404 page is not themed: %s", body)
	}
}

func TestTier1SSRPages(t *testing.T) {
	client := &http.Client{Timeout: 10 * time.Second}
	for _, page := range pages {
		page := page
		t.Run(page.path, func(t *testing.T) {
			response, err := getHTML(client, page.path)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != http.StatusOK {
				t.Fatalf("status=%d for %s", response.StatusCode, page.path)
			}
			if !strings.Contains(response.Header.Get("Content-Type"), "text/html") {
				t.Fatalf("content type=%q", response.Header.Get("Content-Type"))
			}
			for _, want := range []string{"<title>", page.title, "<html", "<main", "name=\"viewport\"", "charset=", `lang="`, page.content} {
				if !strings.Contains(string(body), want) {
					t.Errorf("%s is missing %q", page.path, want)
				}
			}
			for _, want := range []string{`href="#main-content"`, `href="#navigation"`, `id="navigation"`, `class="site-footer"`} {
				if !strings.Contains(string(body), want) {
					t.Errorf("%s shared page shell is missing %q", page.path, want)
				}
			}
			if strings.Contains(string(body), `<div id="app"></div>`) {
				t.Fatal("page is an empty client-rendered shell")
			}
		})
	}
}

func TestTier1SSRAccessibility(t *testing.T) {
	ctx := browserContext(t)
	if _, err := chromedp.Run(ctx, disableScripts()); err != nil {
		t.Fatal(err)
	}
	for _, page := range pages {
		page := page
		t.Run(page.path, func(t *testing.T) {
			if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+page.path), chromedp.WaitVisible("main#main-content")); err != nil {
				t.Fatal(err)
			}
			issues, err := chromedp.Run(ctx, chromedp.Evaluate[[]string](`(() => {
				const issues = [];
				const ids = Array.from(document.querySelectorAll('[id]')).map(element => element.id);
				if (new Set(ids).size !== ids.length) issues.push('duplicate id');
				if (!document.documentElement.lang) issues.push('missing document language');
				if (document.querySelectorAll('h1').length !== 1) issues.push('page must have exactly one h1');
				if (!document.querySelector('a.skip-link[href="#main-content"]')) issues.push('missing skip-to-content link');
				if (!document.querySelector('a.skip-link[href="#navigation"]')) issues.push('missing skip-to-navigation link');
				if (!document.querySelector('header') || !document.querySelector('nav#navigation') || !document.querySelector('main#main-content') || !document.querySelector('footer.site-footer')) issues.push('missing page landmark');
				for (const image of document.querySelectorAll('img')) if (!image.hasAttribute('alt')) issues.push('image missing alt text: ' + (image.src || 'unknown'));
				for (const control of document.querySelectorAll('input:not([type="hidden"]), select, textarea')) {
					if (!control.labels?.length && !control.getAttribute('aria-label') && !control.getAttribute('aria-labelledby')) issues.push('form control has no associated label: ' + (control.id || control.name || control.tagName));
				}
				for (const button of document.querySelectorAll('button, [role="button"]')) {
					if (!button.innerText.trim() && !button.getAttribute('aria-label') && !button.getAttribute('aria-labelledby')) issues.push('button has no accessible name');
				}
				for (const link of document.querySelectorAll('a[href]')) {
					if (!link.innerText.trim() && !link.getAttribute('aria-label') && !link.getAttribute('aria-labelledby') && !link.querySelector('img[alt]')) issues.push('link has no accessible name: ' + link.href);
				}
				return issues;
			})()`))
			if err != nil {
				t.Fatal(err)
			}
			if len(issues) > 0 {
				t.Fatalf("accessibility issues: %s", strings.Join(issues, "; "))
			}
		})
	}
	if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+"/"), chromedp.WaitVisible("main#main-content"), chromedp.KeyEvent(kb.Tab)); err != nil {
		t.Fatalf("keyboard navigation to the skip link failed: %v", err)
	}
	focused, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`document.activeElement.matches('a.skip-link[href="#main-content"]') && getComputedStyle(document.activeElement).transform !== 'none'`))
	if err != nil {
		t.Fatal(err)
	}
	if !focused {
		t.Fatal("the first Tab did not focus the visible skip-to-content link")
	}
}

func TestTier1SSRAssetsNegotiationAndErrors(t *testing.T) {
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	for _, path := range []string{"/static/css/common.css", "/static/css/components.css", "/static/css/public.css", "/static/css/notifications.css", "/static/js/app.js", "/manifest.json", "/sw.js"} {
		response, err := client.Get(baseURL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Errorf("%s status=%d", path, response.StatusCode)
		}
	}
	response, err := client.Get(baseURL + "/server")
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusMovedPermanently && response.StatusCode != http.StatusFound {
		t.Fatalf("/server status=%d", response.StatusCode)
	}
	if response.Header.Get("Location") != "/server/about" {
		t.Errorf("/server redirect=%q", response.Header.Get("Location"))
	}
	response, err = getHTML(client, "/not-a-real-page")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNotFound || !strings.Contains(string(body), "<main") || !strings.Contains(string(body), "Request error") || !strings.Contains(string(body), "The requested page was not found.") {
		t.Errorf("unknown route status=%d body=%q", response.StatusCode, body)
	}

	debugRequest, err := http.NewRequest(http.MethodGet, baseURL+"/debug/error500", nil)
	if err != nil {
		t.Fatal(err)
	}
	debugRequest.Header.Set("Accept", "text/html")
	debugRequest.Header.Set("Authorization", "Bearer "+e2eOperatorToken)
	response, err = client.Do(debugRequest)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusInternalServerError || !strings.Contains(response.Header.Get("Content-Type"), "text/html") {
		t.Errorf("debug error page status=%d content-type=%q", response.StatusCode, response.Header.Get("Content-Type"))
	}
	if !strings.Contains(string(body), "<title>Request error") || !strings.Contains(string(body), "The request could not be completed") || !strings.Contains(string(body), "<main") || !strings.Contains(string(body), ">500<") {
		t.Errorf("debug error page is not themed: %q", body)
	}
	if strings.Contains(strings.ToLower(string(body)), "stack trace") || strings.Contains(string(body), "goroutine ") {
		t.Errorf("debug error page leaked a stack trace: %q", body)
	}
	request, _ := http.NewRequest(http.MethodGet, baseURL+"/api/v1/countries/search?q=Japan", nil)
	request.Header.Set("Accept", "application/json")
	response, err = client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK || !strings.Contains(response.Header.Get("Content-Type"), "json") {
		t.Errorf("JSON negotiation status=%d content-type=%q", response.StatusCode, response.Header.Get("Content-Type"))
	}
}

func TestTier1CountryAPIAndDiscoveryFeatures(t *testing.T) {
	client := &http.Client{Timeout: 10 * time.Second}
	cases := []struct {
		path string
		want string
	}{
		{path: "/api/v1/countries/JP", want: `"common": "Japan"`},
		{path: "/api/v1/countries/search?q=Japan", want: `"common": "Japan"`},
		{path: "/api/v1/countries?region=Asia&limit=1", want: `"region": "Asia"`},
		{path: "/api/v1/coordinates?lat=40.7128&lon=-74.0060", want: `"common": "Bermuda"`},
		{path: "/api/v1/nearby?lat=38&lon=-97&radius=250", want: `"common": "United States"`},
		{path: "/api/v1/stats", want: `"total_countries": 249`},
		{path: "/api/v1/count", want: `"count": 249`},
	}
	for _, test := range cases {
		request, err := http.NewRequest(http.MethodGet, baseURL+test.path, nil)
		if err != nil {
			t.Errorf("GET %s: %v", test.path, err)
			continue
		}
		request.Header.Set("Accept", "application/json")
		response, err := client.Do(request)
		if err != nil {
			t.Errorf("GET %s: %v", test.path, err)
			continue
		}
		body, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if readErr != nil {
			t.Errorf("read %s: %v", test.path, readErr)
			continue
		}
		if response.StatusCode != http.StatusOK || !strings.Contains(response.Header.Get("Content-Type"), "application/json") {
			t.Errorf("GET %s status=%d content-type=%q body=%q", test.path, response.StatusCode, response.Header.Get("Content-Type"), body)
			continue
		}
		if !strings.Contains(string(body), test.want) {
			t.Errorf("GET %s body does not contain %q: %s", test.path, test.want, body)
		}
	}

	for _, path := range []string{"/api/v1/server/swagger", "/.well-known/security.txt", "/llms.txt"} {
		request, err := http.NewRequest(http.MethodGet, baseURL+path, nil)
		if err != nil {
			t.Errorf("GET %s: %v", path, err)
			continue
		}
		if strings.HasPrefix(path, "/api/") {
			request.Header.Set("Accept", "application/json")
		}
		response, err := client.Do(request)
		if err != nil {
			t.Errorf("GET %s: %v", path, err)
			continue
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Errorf("GET %s status=%d", path, response.StatusCode)
		}
	}

	request, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/server/graphql", strings.NewReader(`{"query":"{ countries { name { common } } }"}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || !strings.Contains(string(body), "Japan") {
		t.Errorf("GraphQL country query status=%d body=%q", response.StatusCode, body)
	}
}

func TestAPIContentNegotiationFromOpenAPI(t *testing.T) {
	client := &http.Client{Timeout: 10 * time.Second}
	installE2ECLIBinaryFixture(t)
	requestAPI := func(method, path, accept, requestBody, contentType string, cookies []*http.Cookie) (*http.Response, error) {
		var body io.Reader
		if requestBody != "" {
			body = strings.NewReader(requestBody)
		}
		request, err := http.NewRequest(method, baseURL+path, body)
		if err != nil {
			return nil, err
		}
		request.Header.Set("Accept", accept)
		if contentType != "" {
			request.Header.Set("Content-Type", contentType)
		}
		for _, cookie := range cookies {
			request.AddCookie(cookie)
		}
		return client.Do(request)
	}

	response, err := requestAPI(http.MethodGet, "/api/v1/server/swagger", "application/json", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	decodeErr := json.NewDecoder(response.Body).Decode(&document)
	_ = response.Body.Close()
	if decodeErr != nil {
		t.Fatalf("decode OpenAPI route registry: %v", decodeErr)
	}
	if len(document.Paths) == 0 {
		t.Fatal("OpenAPI route registry contains no paths")
	}
	methods := map[string]string{
		"get": http.MethodGet, "post": http.MethodPost, "put": http.MethodPut,
		"patch": http.MethodPatch, "delete": http.MethodDelete,
	}
	routes := make([]string, 0, len(document.Paths))
	for route := range document.Paths {
		routes = append(routes, route)
	}
	sort.Strings(routes)
	for _, route := range routes {
		operations := document.Paths[route]
		operationMethods := make([]string, 0, len(operations))
		for method := range operations {
			operationMethods = append(operationMethods, method)
		}
		sort.Strings(operationMethods)
		for _, method := range operationMethods {
			operation := operations[method]
			httpMethod, supported := methods[method]
			var operationData struct {
				OperationID string                       `json:"operationId"`
				Security    []map[string]json.RawMessage `json:"security"`
			}
			if !supported {
				continue
			}
			if err := json.Unmarshal(operation, &operationData); err != nil {
				t.Fatalf("decode OpenAPI operation %s %s: %v", httpMethod, route, err)
			}
			if operationData.OperationID == "" {
				t.Errorf("OpenAPI operation %s %s has no operationId", httpMethod, route)
				continue
			}
			if strings.HasPrefix(route, "/debug/") {
				t.Errorf("internal operation %s %s was exposed by the public OpenAPI document", httpMethod, route)
				continue
			}
			if len(operationData.Security) > 0 {
				continue
			}
			path, pathErr := e2eOpenAPIOperationPath(route, operationData.OperationID)
			if pathErr != nil {
				t.Errorf("prepare %s %s: %v", httpMethod, route, pathErr)
				continue
			}
			accepts := []string{"application/json", "text/plain", ""}
			if strings.HasSuffix(route, "/cli/binaries/{filename}") {
				accepts = []string{"application/octet-stream"}
			}
			if strings.EqualFold(operationData.OperationID, "postreportsName") {
				accepts = []string{"application/json"}
			}
			for _, accept := range accepts {
				requestBody, contentType, cookies, bodyErr := e2eOpenAPIOperationBody(t, client, operationData.OperationID)
				if bodyErr != nil {
					t.Errorf("prepare %s %s request: %v", httpMethod, route, bodyErr)
					continue
				}
				response, err := requestAPI(httpMethod, path, accept, requestBody, contentType, cookies)
				if err != nil {
					t.Errorf("%s %s Accept %s: %v", httpMethod, route, accept, err)
					continue
				}
				body, readErr := io.ReadAll(response.Body)
				_ = response.Body.Close()
				if readErr != nil {
					t.Errorf("read %s %s Accept %s: %v", httpMethod, route, accept, readErr)
					continue
				}
				wantType := "application/json"
				pathOnly, _, _ := strings.Cut(path, "?")
				if accept == "text/plain" || accept == "" || strings.HasSuffix(pathOnly, ".txt") {
					wantType = "text/plain"
				}
				if accept == "application/octet-stream" {
					wantType = "application/octet-stream"
				}
				wantStatus := http.StatusOK
				if strings.EqualFold(operationData.OperationID, "postreportsName") {
					wantStatus = http.StatusNoContent
				} else if strings.EqualFold(operationData.OperationID, "postPreferencesTokensPrimary") {
					wantStatus = http.StatusCreated
				}
				if response.StatusCode != wantStatus {
					t.Errorf("%s %s Accept %s returned HTTP %d, want %d for a valid request (body %q)", httpMethod, route, accept, response.StatusCode, wantStatus, redactE2ESensitiveValues(body))
					continue
				}
				if len(body) > 0 && !strings.Contains(response.Header.Get("Content-Type"), wantType) {
					t.Errorf("%s %s Accept %s: content type %q, want %s (status %d, body %q)", httpMethod, route, accept, response.Header.Get("Content-Type"), wantType, response.StatusCode, redactE2ESensitiveValues(body))
				}
				if len(body) > 0 && body[len(body)-1] != '\n' {
					t.Errorf("%s %s Accept %s: response must end with newline", httpMethod, route, accept)
				}
			}
		}
	}
}

func e2eOpenAPIOperationPath(route, operationID string) (string, error) {
	path := strings.ReplaceAll(route, "{code}", "US")
	path = strings.ReplaceAll(path, "{filename}", "countries-cli-linux-amd64")
	path = strings.ReplaceAll(path, "{name}", "csp")
	if strings.Contains(path, "{") || strings.Contains(path, "}") {
		return "", fmt.Errorf("unresolved path parameter in %q", path)
	}
	query := url.Values{}
	if strings.Contains(route, "/graphql") {
		query.Set("query", "{ countries(limit: 1) { cca2 } }")
	}
	switch operationID {
	case "getCoordinates", "getCoordinatesText":
		query.Set("lat", "38.9072")
		query.Set("lon", "-77.0369")
	case "getNearby", "getNearbyText":
		query.Set("lat", "38.9072")
		query.Set("lon", "-77.0369")
		query.Set("radius", "1000")
	case "getCountriesSearch", "getCountriesSearchText":
		query.Set("q", "United States")
	case "getCountries", "getCountriesText":
		query.Set("page", "1")
		query.Set("limit", "10")
	case "getHomepage", "getHomepageText":
		query.Set("lang", "en")
	}
	if encoded := query.Encode(); encoded != "" {
		path += "?" + encoded
	}
	return path, nil
}

func e2eOpenAPIOperationBody(t *testing.T, client *http.Client, operationID string) (string, string, []*http.Cookie, error) {
	t.Helper()
	switch strings.ToLower(operationID) {
	case "postcoordinates":
		return `{"lat":38.9072,"lon":-77.0369}`, "application/json", nil, nil
	case "postgraphql", "postgraphqlatapiv1servergraphql":
		return `{"query":"{ countries(limit: 1) { cca2 } }"}`, "application/json", nil, nil
	case "postpreferences":
		cookie := &http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"timestamp":1}`)}
		return `{"theme":"light","lang":"en"}`, "application/json", []*http.Cookie{cookie}, nil
	case "postpreferencessync":
		cookie := &http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"timestamp":1}`)}
		return `{"theme":"light","lang":"en"}`, "application/json", []*http.Cookie{cookie}, nil
	case "postcontact":
		return e2eContactSubmissionBody(t, client)
	case "postreportsname":
		return `{"csp-report":{"blocked-uri":"https://e2e.invalid/script.js","violated-directive":"script-src"}}`, "application/csp-report", nil, nil
	default:
		return "", "", nil, nil
	}
}

func redactE2ESensitiveValues(body []byte) string {
	return regexp.MustCompile(`(?:own|adm|mtr)_[A-Za-z0-9_-]+`).ReplaceAllString(string(body), "xxxxx")
}

func e2eContactSubmissionBody(t *testing.T, client *http.Client) (string, string, []*http.Cookie, error) {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, baseURL+"/api/v1/server/contact", nil)
	if err != nil {
		return "", "", nil, err
	}
	request.Header.Set("Accept", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return "", "", nil, err
	}
	contents, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if readErr != nil {
		return "", "", nil, readErr
	}
	if response.StatusCode != http.StatusOK {
		return "", "", nil, fmt.Errorf("contact form setup returned HTTP %d: %s", response.StatusCode, contents)
	}
	var descriptor struct {
		Data struct {
			FormToken string `json:"form_token"`
			Captcha   struct {
				Provider  string `json:"provider"`
				CaptchaID string `json:"captcha_id"`
				Question  string `json:"question"`
			} `json:"captcha"`
		} `json:"data"`
	}
	if err := json.Unmarshal(contents, &descriptor); err != nil {
		return "", "", nil, fmt.Errorf("decode contact form setup: %w", err)
	}
	challenge := regexp.MustCompile(`([0-9]+)\s*([+-])\s*([0-9]+)`).FindStringSubmatch(descriptor.Data.Captcha.Question)
	if descriptor.Data.FormToken == "" || descriptor.Data.Captcha.Provider != "simple" || descriptor.Data.Captcha.CaptchaID == "" || len(challenge) != 4 {
		return "", "", nil, fmt.Errorf("contact form setup returned incomplete simple challenge: %s", contents)
	}
	left, err := strconv.Atoi(challenge[1])
	if err != nil {
		return "", "", nil, fmt.Errorf("parse contact challenge left operand: %w", err)
	}
	right, err := strconv.Atoi(challenge[3])
	if err != nil {
		return "", "", nil, fmt.Errorf("parse contact challenge right operand: %w", err)
	}
	answer := left + right
	if challenge[2] == "-" {
		answer = left - right
	}
	time.Sleep(4 * time.Second)
	body, err := json.Marshal(map[string]string{
		"type": "privacy", "form_token": descriptor.Data.FormToken,
		"step": "submit", "captcha_id": descriptor.Data.Captcha.CaptchaID,
		"captcha_answer": strconv.Itoa(answer), "name": "E2E Researcher",
		"email": "researcher@example.test", "request_kind": "access",
		"subject": "E2E privacy request", "message": "Please review this test submission.",
	})
	if err != nil {
		return "", "", nil, err
	}
	return string(body), "application/json", nil, nil
}

func installE2ECLIBinaryFixture(t *testing.T) {
	t.Helper()
	const name = "countries-cli-linux-amd64"
	directory := filepath.Join(artifactDir, "data", "cli")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatalf("create CLI binary fixture directory: %v", err)
	}
	contents := []byte("e2e CLI binary fixture\n")
	if err := os.WriteFile(filepath.Join(directory, name), contents, 0o600); err != nil {
		t.Fatalf("write CLI binary fixture: %v", err)
	}
	digest := sha256.Sum256(contents)
	manifest := fmt.Sprintf("%s  %s\n", hex.EncodeToString(digest[:]), name)
	if err := os.WriteFile(filepath.Join(directory, "sha256.txt"), []byte(manifest), 0o600); err != nil {
		t.Fatalf("write CLI binary fixture checksum: %v", err)
	}
	if err := os.WriteFile(filepath.Join(directory, "version.txt"), []byte("e2e\n"), 0o600); err != nil {
		t.Fatalf("write CLI binary fixture version: %v", err)
	}
}

type metricsRouteCase struct {
	path    string
	service string
}

var metricsRoutes = []metricsRouteCase{
	{path: "/server/metrics", service: "prometheus"},
	{path: "/server/metrics/prometheus", service: "prometheus"},
	{path: "/server/metrics/grafana", service: "grafana"},
	{path: "/server/metrics/loki", service: "loki"},
	{path: "/api/v1/server/metrics", service: "prometheus"},
	{path: "/api/v1/server/metrics/prometheus", service: "prometheus"},
	{path: "/api/v1/server/metrics/grafana", service: "grafana"},
	{path: "/api/v1/server/metrics/loki", service: "loki"},
	{path: "/api/metrics", service: "prometheus"},
	{path: "/api/metrics/prometheus", service: "prometheus"},
	{path: "/api/metrics/grafana", service: "grafana"},
	{path: "/api/metrics/loki", service: "loki"},
	{path: "/metrics", service: "prometheus"},
	{path: "/metrics/prometheus", service: "prometheus"},
	{path: "/metrics/grafana", service: "grafana"},
	{path: "/metrics/loki", service: "loki"},
}

func TestMetricsRoutesRequirePerServiceTokens(t *testing.T) {
	client := &http.Client{Timeout: 10 * time.Second}
	for _, route := range metricsRoutes {
		route := route
		t.Run(route.path, func(t *testing.T) {
			status, contentType, err := requestMetricsRoute(client, baseURL, route.path, "", "")
			if err != nil {
				t.Fatal(err)
			}
			if status != http.StatusUnauthorized {
				t.Fatalf("missing token status=%d, want %d", status, http.StatusUnauthorized)
			}
			wrongService := "grafana"
			if route.service == wrongService {
				wrongService = "prometheus"
			}
			status, _, err = requestMetricsRoute(client, baseURL, route.path, e2eMetricsTokens[wrongService], "")
			if err != nil {
				t.Fatal(err)
			}
			if status != http.StatusUnauthorized {
				t.Errorf("wrong service token status=%d, want %d", status, http.StatusUnauthorized)
			}
			status, _, err = requestMetricsRoute(client, baseURL, route.path, "", e2eMetricsTokens[route.service])
			if err != nil {
				t.Fatal(err)
			}
			if status != http.StatusUnauthorized {
				t.Errorf("query token status=%d, want %d", status, http.StatusUnauthorized)
			}
			status, contentType, err = requestMetricsRoute(client, baseURL, route.path, e2eMetricsTokens[route.service], "")
			if err != nil {
				t.Fatal(err)
			}
			wantType := "application/json"
			if route.service == "prometheus" {
				wantType = "text/plain"
			}
			if status != http.StatusOK || !strings.Contains(contentType, wantType) {
				t.Errorf("valid %s token status=%d content-type=%q, want 200 and %s", route.service, status, contentType, wantType)
			}
		})
	}
}

func TestMetricsRoutesAllowUnauthenticatedOnlyOnLoopback(t *testing.T) {
	metricsBaseURL := startUnauthenticatedMetricsServer(t)
	client := &http.Client{Timeout: 10 * time.Second}
	for _, route := range metricsRoutes {
		route := route
		t.Run(route.path, func(t *testing.T) {
			status, contentType, err := requestMetricsRoute(client, metricsBaseURL, route.path, "", "")
			if err != nil {
				t.Fatal(err)
			}
			wantType := "application/json"
			if route.service == "prometheus" {
				wantType = "text/plain"
			}
			if status != http.StatusOK || !strings.Contains(contentType, wantType) {
				t.Errorf("unauthenticated firewalled %s route status=%d content-type=%q, want 200 and %s", route.service, status, contentType, wantType)
			}
		})
	}
}

func requestMetricsRoute(client *http.Client, serverURL, path, bearer, queryToken string) (int, string, error) {
	requestURL := serverURL + path
	if queryToken != "" {
		requestURL += "?token=" + url.QueryEscape(queryToken)
	}
	request, err := http.NewRequest(http.MethodGet, requestURL, nil)
	if err != nil {
		return 0, "", err
	}
	request.Header.Set("Accept", "application/json")
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, "", err
	}
	_, readErr := io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if readErr != nil {
		return 0, "", readErr
	}
	return response.StatusCode, response.Header.Get("Content-Type"), nil
}

func startUnauthenticatedMetricsServer(t *testing.T) string {
	t.Helper()
	root := filepath.Join(artifactDir, "metrics-allow-unauthenticated")
	configDir := filepath.Join(root, "config")
	dataDir := filepath.Join(root, "data")
	logDir := filepath.Join(root, "logs")
	for _, directory := range []string{configDir, filepath.Join(dataDir, "db"), filepath.Join(root, "cache"), filepath.Join(root, "backup"), logDir} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatalf("create firewalled metrics directory: %v", err)
		}
	}
	originalConfig, err := os.ReadFile(filepath.Join(artifactDir, "config", "server.yml"))
	if err != nil {
		t.Fatalf("read E2E server config for metrics fixture: %v", err)
	}
	mainDatabase := filepath.Join(artifactDir, "data", "db", "server.db")
	metricsDatabase := filepath.Join(dataDir, "db", "server.db")
	if !strings.Contains(string(originalConfig), mainDatabase) {
		t.Fatal("E2E server config did not contain its database path")
	}
	isolatedConfig := strings.Replace(string(originalConfig), mainDatabase, metricsDatabase, 1)
	isolatedConfig = strings.Replace(isolatedConfig, "server:\n", "server:\n  metrics:\n    enabled: true\n    root:\n      enabled: true\n    allow_unauthenticated: true\n", 1)
	if !strings.Contains(isolatedConfig, "server:\n  metrics:\n") {
		t.Fatal("E2E server config did not contain its server section")
	}
	if err := os.WriteFile(filepath.Join(configDir, "server.yml"), []byte(isolatedConfig), 0o600); err != nil {
		t.Fatalf("write firewalled metrics config: %v", err)
	}
	secrets, err := os.ReadFile(filepath.Join(artifactDir, "config", "secrets.yml"))
	if err != nil {
		t.Fatalf("read E2E secrets for metrics fixture: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "secrets.yml"), secrets, 0o600); err != nil {
		t.Fatalf("write firewalled metrics secrets: %v", err)
	}

	listener, err := listenE2ELoopback("tcp4", "127.0.0.1", os.Getenv("COUNTRIES_E2E_PORT"))
	if err != nil {
		t.Fatalf("reserve firewalled metrics port: %v", err)
	}
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	if err := listener.Close(); err != nil {
		t.Fatalf("release firewalled metrics port: %v", err)
	}
	metricsLogPath := filepath.Join(logDir, "server.log")
	metricsLog, err := os.OpenFile(metricsLogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("open firewalled metrics log: %v", err)
	}
	binary := os.Getenv("COUNTRIES_E2E_BINARY")
	command := exec.Command(binary, "--address=127.0.0.1", "--port="+port,
		"--config="+configDir, "--data="+dataDir, "--log="+logDir, "--color=no")
	command.Env = e2eServerEnvironment(configDir, dataDir, logDir, filepath.Join(root, "cache"), filepath.Join(root, "backup"))
	command.Stdout, command.Stderr = metricsLog, metricsLog
	if err := command.Start(); err != nil {
		_ = metricsLog.Close()
		t.Fatalf("start firewalled metrics server: %v", err)
	}
	t.Cleanup(func() {
		if command.Process != nil {
			_ = command.Process.Kill()
			_, _ = command.Process.Wait()
		}
		_ = metricsLog.Close()
	})
	serverURL := "http://127.0.0.1:" + port
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		response, requestErr := client.Get(serverURL + "/api/v1/server/healthz")
		if requestErr == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return serverURL
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	logContents, _ := os.ReadFile(metricsLogPath)
	t.Fatalf("firewalled metrics server did not become healthy: %s", strings.TrimSpace(string(logContents)))
	return ""
}

func e2eServerEnvironment(configDir, dataDir, logDir, cacheDir, backupDir string) []string {
	env := make([]string, 0, len(os.Environ())+5)
	for _, value := range os.Environ() {
		if strings.HasPrefix(value, "CONFIG_DIR=") || strings.HasPrefix(value, "DATA_DIR=") || strings.HasPrefix(value, "DATABASE_DIR=") || strings.HasPrefix(value, "CACHE_DIR=") || strings.HasPrefix(value, "LOG_DIR=") || strings.HasPrefix(value, "LOGS_DIR=") || strings.HasPrefix(value, "BACKUP_DIR=") || strings.HasPrefix(value, "SSL_CERT_FILE=") {
			continue
		}
		env = append(env, value)
	}
	return append(env,
		"CONFIG_DIR="+configDir,
		"DATA_DIR="+dataDir,
		"DATABASE_DIR="+filepath.Join(dataDir, "db"),
		"CACHE_DIR="+cacheDir,
		"LOG_DIR="+logDir,
		"BACKUP_DIR="+backupDir,
		"SSL_CERT_FILE="+filepath.Join(artifactDir, "config", "e2e-ca.pem"),
	)
}

func TestFrontendPageNegotiation(t *testing.T) {
	client := &http.Client{Timeout: 10 * time.Second}
	for _, page := range pages {
		if strings.HasPrefix(page.path, "/server/docs/") || strings.Contains(page.path, "?") {
			continue
		}
		for _, accept := range []struct{ value, contentType string }{
			{value: "text/html", contentType: "text/html"},
			{value: "text/plain", contentType: "text/plain"},
		} {
			requestPath := page.path
			switch requestPath {
			case "/search":
				requestPath = "/search?q=Japan"
			case "/coordinates":
				requestPath = "/coordinates?lat=40.7128&lon=-74.0060"
			}
			request, err := http.NewRequest(http.MethodGet, baseURL+requestPath, nil)
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Accept", accept.value)
			response, err := client.Do(request)
			if err != nil {
				t.Errorf("GET %s Accept %s: %v", page.path, accept.value, err)
				continue
			}
			body, readErr := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if readErr != nil {
				t.Errorf("read GET %s Accept %s: %v", page.path, accept.value, readErr)
				continue
			}
			if response.StatusCode != http.StatusOK || !strings.Contains(response.Header.Get("Content-Type"), accept.contentType) {
				t.Errorf("GET %s Accept %s: status=%d content-type=%q body=%q", page.path, accept.value, response.StatusCode, response.Header.Get("Content-Type"), body)
			}
		}
	}
}

func TestPreferenceSyncAPIUpdateWithoutCSRF(t *testing.T) {
	client := &http.Client{Timeout: 10 * time.Second}
	request, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/server/preferences/sync", strings.NewReader(`{"theme":"light","lang":"fr"}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"timestamp":1}`)})
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	var syncResult struct {
		Data struct {
			Applied []string `json:"applied"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &syncResult); err != nil {
		t.Fatalf("decode preference sync response: %v", err)
	}
	if response.StatusCode != http.StatusOK || !strings.Contains(response.Header.Get("Content-Type"), "application/json") || len(syncResult.Data.Applied) != 2 || syncResult.Data.Applied[0] != "lang" || syncResult.Data.Applied[1] != "theme" {
		t.Fatalf("preference sync status=%d content-type=%q body=%s", response.StatusCode, response.Header.Get("Content-Type"), body)
	}
	if len(response.Cookies()) == 0 {
		t.Fatal("preference sync did not set preference cookies")
	}

	invalid, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/server/preferences/sync", strings.NewReader(`{"theme":"invalid"}`))
	if err != nil {
		t.Fatal(err)
	}
	invalid.Header.Set("Content-Type", "application/json")
	invalid.Header.Set("Accept", "application/json")
	invalid.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"timestamp":1}`)})
	response, err = client.Do(invalid)
	if err != nil {
		t.Fatal(err)
	}
	body, readErr = io.ReadAll(response.Body)
	_ = response.Body.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if response.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), `"error": "VALIDATION_FAILED"`) {
		t.Fatalf("invalid preference sync status=%d body=%s", response.StatusCode, body)
	}
}

func TestExplicitAPITextRoutesKeepTheirFormats(t *testing.T) {
	client := &http.Client{Timeout: 10 * time.Second}
	cases := []struct {
		path string
		want string
	}{
		{path: "/api/v1/count.txt", want: "249\n"},
		{path: "/api/v1/stats.txt", want: "total_countries: 249\n"},
		{path: "/api/v1/server/healthz.txt", want: "status: "},
	}
	for _, test := range cases {
		request, err := http.NewRequest(http.MethodGet, baseURL+test.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Accept", "application/json")
		response, err := client.Do(request)
		if err != nil {
			t.Errorf("GET %s: %v", test.path, err)
			continue
		}
		body, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if readErr != nil {
			t.Errorf("read GET %s: %v", test.path, readErr)
			continue
		}
		if response.StatusCode != http.StatusOK || !strings.Contains(response.Header.Get("Content-Type"), "text/plain") || !strings.Contains(string(body), test.want) || len(body) == 0 || body[len(body)-1] != '\n' {
			t.Errorf("GET %s status=%d content-type=%q body=%q", test.path, response.StatusCode, response.Header.Get("Content-Type"), body)
		}
	}
	response, err := client.Get(baseURL + "/api/healthz.txt")
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Errorf("GET /api/healthz.txt status=%d, want %d", response.StatusCode, http.StatusNotFound)
	}
}

func TestOpenAPIRoutesMatchAIAndIDEAInventories(t *testing.T) {
	client := &http.Client{Timeout: 10 * time.Second}
	request, err := http.NewRequest(http.MethodGet, baseURL+"/api/v1/server/swagger", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Accept", "application/json")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	decodeErr := json.NewDecoder(response.Body).Decode(&document)
	_ = response.Body.Close()
	if decodeErr != nil {
		t.Fatalf("decode OpenAPI registry: %v", decodeErr)
	}
	idea, err := os.ReadFile("../../IDEA.md")
	if err != nil {
		t.Fatalf("read IDEA API inventory: %v", err)
	}
	ai, err := os.ReadFile("../../AI.md")
	if err != nil {
		t.Fatalf("read AI template route inventory: %v", err)
	}
	contractRoutes := make(map[string]map[string]bool)
	for label, source := range map[string]string{"IDEA.md": string(idea), "AI.md": string(ai)} {
		for _, route := range documentedAPIRoutes(source, label) {
			method, path := route[0], route[1]
			if contractRoutes[path] == nil {
				contractRoutes[path] = make(map[string]bool)
			}
			contractRoutes[path][method] = true
			operations, exists := document.Paths[path]
			if !exists || len(operations[method]) == 0 {
				t.Errorf("%s inventory route %s %s is absent from generated OpenAPI", method, path, label)
				continue
			}
			textVariant, _ := strconv.ParseBool(route[2])
			if textVariant {
				textPath := path + ".txt"
				if !strings.HasSuffix(path, ".txt") {
					if _, exists := document.Paths[textPath]; !exists {
						t.Errorf("%s inventory route %s requires generated text route %s", label, path, textPath)
					}
				}
			}
			if method == "get" && !strings.Contains(path, "/metrics") && !strings.HasSuffix(path, ".txt") {
				contractRoutes[path]["head"] = true
				textPath := path + ".txt"
				if contractRoutes[textPath] == nil {
					contractRoutes[textPath] = make(map[string]bool)
				}
				contractRoutes[textPath][method] = true
			}
		}
	}
	for path, operations := range document.Paths {
		if !strings.HasPrefix(path, "/api/") && path != "/mcp" {
			continue
		}
		for method := range operations {
			if contractRoutes[path][method] || isOptionalRuntimeRoute(path) {
				continue
			}
			t.Errorf("generated OpenAPI route %s %s is absent from AI.md and IDEA.md inventories", strings.ToUpper(method), path)
		}
	}
}

func isOptionalRuntimeRoute(path string) bool {
	return strings.Contains(path, "/metrics") || strings.Contains(path, "/debug/")
}

func documentedAPIRoutes(document, sourceName string) [][3]string {
	var sections []string
	if sourceName == "IDEA.md" {
		start := strings.Index(document, "### API routes")
		if start < 0 {
			return nil
		}
		section := document[start+len("### API routes"):]
		if end := strings.Index(section, "\n## "); end >= 0 {
			section = section[:end]
		}
		sections = append(sections, section)
	} else {
		start := strings.Index(document, "## Root-Level Endpoints")
		if start < 0 {
			return nil
		}
		root := document[start:]
		if end := strings.Index(root, "**NOTE:** OpenAPI is JSON only"); end >= 0 {
			root = root[:end]
		}
		sections = append(sections, root)
		if start := strings.Index(document, "### /server/ API Endpoints"); start >= 0 {
			server := document[start+len("### /server/ API Endpoints"):]
			if end := strings.Index(server, "\n### "); end >= 0 {
				server = server[:end]
			}
			sections = append(sections, server)
		}
	}

	pathCellPattern := regexp.MustCompile("^`(/[^`]+)`$")
	var routes [][3]string
	for _, section := range sections {
		lines := strings.Split(section, "\n")
		for index := 0; index+1 < len(lines); index++ {
			header := markdownTableCells(lines[index])
			if len(header) == 0 {
				continue
			}
			pathIndex, methodIndex := -1, -1
			for column, name := range header {
				switch strings.ToLower(strings.TrimSpace(name)) {
				case "endpoint", "path", "route":
					pathIndex = column
				case "method", "methods":
					methodIndex = column
				}
			}
			if pathIndex < 0 || methodIndex < 0 || !isMarkdownTableSeparator(lines[index+1]) {
				continue
			}
			for row := index + 2; row < len(lines); row++ {
				cells := markdownTableCells(lines[row])
				if len(cells) <= pathIndex || len(cells) <= methodIndex {
					break
				}
				pathMatch := pathCellPattern.FindStringSubmatch(strings.TrimSpace(cells[pathIndex]))
				if len(pathMatch) != 2 {
					continue
				}
				path := strings.ReplaceAll(pathMatch[1], "{api_version}", "v1")
				if (!strings.HasPrefix(path, "/api/") && path != "/mcp") || strings.ContainsAny(path, "[]*") {
					continue
				}
				textVariant := strings.HasSuffix(path, ".txt")
				if textVariant {
					path = strings.TrimSuffix(path, ".txt")
				}
				methods := strings.FieldsFunc(strings.ToLower(strings.TrimSpace(cells[methodIndex])), func(r rune) bool { return r == ',' || r == '/' })
				for _, method := range methods {
					method = strings.TrimSpace(method)
					if method == "all" || (method != "get" && method != "head" && method != "post" && method != "put" && method != "patch" && method != "delete" && method != "options") {
						continue
					}
					routes = append(routes, [3]string{method, path, strconv.FormatBool(textVariant)})
				}
			}
			index++
		}
	}
	return routes
}

func markdownTableCells(line string) []string {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "|") || !strings.HasSuffix(line, "|") {
		return nil
	}
	cells := strings.Split(line[1:len(line)-1], "|")
	for index := range cells {
		cells[index] = strings.TrimSpace(cells[index])
	}
	return cells
}

func isMarkdownTableSeparator(line string) bool {
	cells := markdownTableCells(line)
	if len(cells) == 0 {
		return false
	}
	for _, cell := range cells {
		if strings.Trim(cell, ":- ") != "" || !strings.Contains(cell, "-") {
			return false
		}
	}
	return true
}

func TestTier1OwnerTokenLifecycleAPI(t *testing.T) {
	client := &http.Client{Timeout: 10 * time.Second}
	call := func(method, path, bearer string, body string) (int, []byte) {
		t.Helper()
		request, err := http.NewRequest(method, baseURL+path, strings.NewReader(body))
		if err != nil {
			t.Fatalf("build %s %s request: %v", method, path, err)
		}
		if body != "" {
			request.Header.Set("Content-Type", "application/json")
		}
		request.Header.Set("Accept", "application/json")
		if bearer != "" {
			request.Header.Set("Authorization", "Bearer "+bearer)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer response.Body.Close()
		content, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatalf("read %s %s response: %v", method, path, err)
		}
		return response.StatusCode, content
	}
	type tokenData struct {
		Data struct {
			OwnerToken  string `json:"owner_token"`
			LinkedToken string `json:"linked_token"`
			ID          string `json:"id"`
		} `json:"data"`
	}
	decodeToken := func(status int, body []byte, wantStatus int, field string) (string, string) {
		t.Helper()
		if status != wantStatus {
			t.Fatalf("token API status=%d, want %d; response=%s", status, wantStatus, body)
		}
		var result tokenData
		if err := json.Unmarshal(body, &result); err != nil {
			t.Fatalf("decode token API response: %v", err)
		}
		value := result.Data.LinkedToken
		if field == "owner_token" {
			value = result.Data.OwnerToken
		}
		if value == "" {
			t.Fatalf("token API omitted %s", field)
		}
		return value, result.Data.ID
	}
	listPath := "/api/v1/server/preferences/tokens"
	if status, _ := call(http.MethodGet, listPath, "", ""); status != http.StatusUnauthorized {
		t.Fatalf("token list without bearer status=%d, want 401", status)
	}
	status, body := call(http.MethodPost, listPath+"/primary", "", `{}`)
	primary, _ := decodeToken(status, body, http.StatusCreated, "owner_token")
	if !strings.HasPrefix(primary, "own_") {
		t.Fatal("issued owner token has an invalid prefix")
	}
	if status, _ := call(http.MethodPost, listPath+"/primary", primary, `{}`); status != http.StatusConflict {
		t.Fatalf("second primary issue status=%d, want 409", status)
	}
	status, body = call(http.MethodPost, listPath, primary, `{"name":"e2e-client","expires":"7d"}`)
	linked, linkedID := decodeToken(status, body, http.StatusCreated, "linked_token")
	if linkedID == "" || linked == primary {
		t.Fatal("linked token was not independently issued")
	}
	status, body = call(http.MethodGet, listPath, primary, "")
	if status != http.StatusOK || !strings.Contains(string(body), "e2e-client") || strings.Contains(string(body), primary) || strings.Contains(string(body), linked) {
		t.Fatal("token list did not expose metadata only")
	}
	linkedManagementRoutes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, listPath, ""},
		{http.MethodPost, listPath, `{"name":"forbidden"}`},
		{http.MethodPost, listPath + "/primary/reveal", `{}`},
		{http.MethodPost, listPath + "/primary/rotate", `{"confirm":true}`},
		{http.MethodDelete, listPath + "/primary", `{"confirm":true}`},
	}
	for _, route := range linkedManagementRoutes {
		if status, _ := call(route.method, route.path, linked, route.body); status != http.StatusForbidden {
			t.Errorf("linked token %s %s status=%d, want 403", route.method, route.path, status)
		}
	}
	if status, _ := call(http.MethodPost, listPath+"/primary", linked, `{}`); status != http.StatusConflict {
		t.Errorf("linked token primary issue status=%d, want 409", status)
	}
	linkedPath := listPath + "/" + linkedID
	for _, route := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, linkedPath + "/reveal", `{}`},
		{http.MethodPost, linkedPath + "/rotate", `{"confirm":true}`},
		{http.MethodPatch, linkedPath, `{"name":"forbidden"}`},
		{http.MethodDelete, linkedPath, `{"confirm":true}`},
	} {
		if status, _ := call(route.method, route.path, linked, route.body); status != http.StatusForbidden {
			t.Errorf("linked token %s %s status=%d, want 403", route.method, route.path, status)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	mcpVersion := "2026-07-28"
	mcpBody, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "getCountriesCode", "arguments": map[string]any{"code": "US"}},
		"_meta":  map[string]any{"io.modelcontextprotocol/protocolVersion": mcpVersion},
	})
	if err != nil {
		t.Fatal(err)
	}
	callMCP := func(token string) (int, []byte) {
		t.Helper()
		request, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/server/mcp", strings.NewReader(string(mcpBody)))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Mcp-Method", "tools/call")
		request.Header.Set("Mcp-Name", "getCountriesCode")
		request.Header.Set("MCP-Protocol-Version", mcpVersion)
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		content, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, content
	}
	if status, body := callMCP(""); status != http.StatusUnauthorized {
		t.Errorf("MCP tools/call without token status=%d, want 401: %s", status, body)
	}
	for name, token := range map[string]string{"primary owner": primary, "linked owner": linked} {
		if status, body := callMCP(token); status != http.StatusOK || !strings.Contains(string(body), `"result"`) {
			t.Errorf("MCP tools/call with %s token status=%d, want 200: %s", name, status, body)
		}
	}
	status, _ = call(http.MethodPatch, linkedPath, primary, `{"name":"renamed-client","expires":"30d"}`)
	if status != http.StatusOK {
		t.Fatalf("linked token update status=%d, want 200", status)
	}
	status, body = call(http.MethodPost, linkedPath+"/rotate", primary, `{"confirm":true}`)
	rotatedLinked, _ := decodeToken(status, body, http.StatusOK, "linked_token")
	if rotatedLinked == linked {
		t.Fatal("linked-token rotation did not replace its value")
	}
	if status, _ := call(http.MethodGet, listPath, linked, ""); status != http.StatusUnauthorized {
		t.Fatalf("old linked token status=%d after rotation, want 401", status)
	}
	if status, _ := call(http.MethodGet, listPath, rotatedLinked, ""); status != http.StatusForbidden {
		t.Fatalf("rotated linked token management status=%d, want 403", status)
	}
	status, body = call(http.MethodPost, listPath+"/primary/rotate", primary, `{"confirm":true}`)
	rotatedPrimary, _ := decodeToken(status, body, http.StatusOK, "owner_token")
	if rotatedPrimary == primary {
		t.Fatal("primary-token rotation did not replace its value")
	}
	if status, _ := call(http.MethodGet, listPath, primary, ""); status != http.StatusUnauthorized {
		t.Fatalf("old primary token status=%d after rotation, want 401", status)
	}
	if status, _ := call(http.MethodGet, listPath, rotatedPrimary, ""); status != http.StatusOK {
		t.Fatalf("rotated primary token list status=%d, want 200", status)
	}
	if status, _ := call(http.MethodGet, listPath, rotatedLinked, ""); status != http.StatusForbidden {
		t.Fatalf("linked token stopped working after primary rotation: status=%d", status)
	}
	status, _ = call(http.MethodDelete, linkedPath, rotatedPrimary, `{"confirm":true}`)
	if status != http.StatusNoContent && status != http.StatusOK {
		t.Fatalf("linked token revocation status=%d", status)
	}
	if status, _ := call(http.MethodGet, listPath, rotatedLinked, ""); status != http.StatusUnauthorized {
		t.Fatalf("revoked linked token status=%d, want 401", status)
	}
}

func TestTier1SecurityDisclosurePagesAndPublicAPI(t *testing.T) {
	client := &http.Client{Timeout: 10 * time.Second}
	for _, page := range []pageCase{
		{path: "/server/security/policy", title: "Security disclosure policy", content: "Scope"},
		{path: "/server/security/thanks", title: "Security acknowledgments", content: "Acknowledged researchers"},
	} {
		response, err := getHTML(client, page.path)
		if err != nil {
			t.Fatalf("GET %s: %v", page.path, err)
		}
		body, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if readErr != nil {
			t.Fatalf("read %s: %v", page.path, readErr)
		}
		if response.StatusCode != http.StatusOK || !strings.Contains(response.Header.Get("Content-Type"), "text/html") {
			t.Errorf("GET %s status=%d content-type=%q", page.path, response.StatusCode, response.Header.Get("Content-Type"))
		}
		for _, want := range []string{page.title, page.content, `href="#main-content"`} {
			if !strings.Contains(string(body), want) {
				t.Errorf("%s is missing %q", page.path, want)
			}
		}
	}

	for _, endpoint := range []struct {
		path string
		want string
	}{
		{path: "/api/v1/server/security/policy", want: `"policy": "## Scope`},
		{path: "/api/v1/server/security/thanks", want: `"entries": []`},
	} {
		request, err := http.NewRequest(http.MethodGet, baseURL+endpoint.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Accept", "application/json")
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("GET %s without authentication: %v", endpoint.path, err)
		}
		body, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if readErr != nil {
			t.Fatalf("read %s: %v", endpoint.path, readErr)
		}
		if response.StatusCode != http.StatusOK || !strings.Contains(response.Header.Get("Content-Type"), "application/json") || !strings.Contains(string(body), endpoint.want) {
			t.Errorf("GET %s status=%d content-type=%q body=%s", endpoint.path, response.StatusCode, response.Header.Get("Content-Type"), body)
		}
	}

	securityRequest, err := http.NewRequest(http.MethodGet, baseURL+"/api/v1/server/security", nil)
	if err != nil {
		t.Fatal(err)
	}
	securityRequest.Header.Set("Accept", "application/json")
	response, err := client.Do(securityRequest)
	if err != nil {
		t.Fatal(err)
	}
	var securityResponse struct {
		OK   bool `json:"ok"`
		Data struct {
			PolicyURL string `json:"policy_url"`
			ThanksURL string `json:"thanks_url"`
			PGP       struct {
				Available   bool            `json:"available"`
				URL         json.RawMessage `json:"url"`
				Fingerprint json.RawMessage `json:"fingerprint"`
			} `json:"pgp"`
		} `json:"data"`
	}
	decodeErr := json.NewDecoder(response.Body).Decode(&securityResponse)
	_ = response.Body.Close()
	if decodeErr != nil {
		t.Fatalf("decode security API response: %v", decodeErr)
	}
	if response.StatusCode != http.StatusOK || !securityResponse.OK || !strings.HasSuffix(securityResponse.Data.PolicyURL, "/server/security/policy") || !strings.HasSuffix(securityResponse.Data.ThanksURL, "/server/security/thanks") {
		t.Errorf("security API URLs/status do not match public pages: status=%d data=%+v", response.StatusCode, securityResponse.Data)
	}
	if securityResponse.Data.PGP.Available || string(securityResponse.Data.PGP.URL) != "null" || string(securityResponse.Data.PGP.Fingerprint) != "null" {
		t.Errorf("security API reported a PGP key although the fresh E2E config has none: %+v", securityResponse.Data.PGP)
	}

	response, err = client.Get(baseURL + "/.well-known/security.txt")
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if response.StatusCode != http.StatusOK || !strings.Contains(string(body), "/server/security/policy\n") || !strings.Contains(string(body), "Expires:") {
		t.Errorf("security.txt policy or expiry missing: status=%d body=%q", response.StatusCode, body)
	}
	headRequest, err := http.NewRequest(http.MethodHead, baseURL+"/.well-known/security.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	headResponse, err := client.Do(headRequest)
	if err != nil {
		t.Fatal(err)
	}
	_ = headResponse.Body.Close()
	if headResponse.StatusCode != http.StatusOK {
		t.Errorf("HEAD /.well-known/security.txt status=%d, want 200", headResponse.StatusCode)
	}

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		request, err := http.NewRequest(method, baseURL+"/.well-known/pgp-key.asc", nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusNotFound {
			t.Errorf("%s PGP public key status without generated keypair=%d, want 404", method, response.StatusCode)
		}
	}
}

func TestTier2NoJSNativeFlows(t *testing.T) {
	ctx := browserContext(t)
	if _, err := chromedp.Run(ctx, disableScripts()); err != nil {
		t.Fatal(err)
	}
	if err := acceptOptionalCookies(ctx); err != nil {
		t.Fatalf("accept preference cookies without JavaScript: %v", err)
	}
	if err := chromedp.Do(ctx,
		chromedp.Navigate(baseURL+"/search"),
		chromedp.SendKeys("#query", "Japan"),
		chromedp.Click(`#searchForm button[type="submit"]`),
		chromedp.WaitVisible("#search-results-heading"),
	); err != nil {
		t.Fatalf("SSR search failed without JavaScript: %v", err)
	}
	html, err := chromedp.Run(ctx, chromedp.OuterHTML("#main-content"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(html, "Japan") {
		t.Fatalf("search result missing Japan: %q", html)
	}
	if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+"/coordinates"), chromedp.SendKeys("#lat", "40.7128"), chromedp.SendKeys("#lon", "-74.0060"), chromedp.Click(`#coordForm button[type="submit"]`), chromedp.WaitVisible("#nearest-country-heading")); err != nil {
		t.Fatalf("coordinate lookup failed without JavaScript: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+"/server/docs/graphql")); err != nil {
		t.Fatal(err)
	}
	query := `{ countries { name { common } cca2 } }`
	if err := chromedp.Do(ctx, chromedp.Click("#graphql-query"), chromedp.KeyEvent("a", chromedp.KeyModifiers(chromedp.ModifierCtrl)), chromedp.SendKeys("#graphql-query", query), chromedp.Submit("#graphql-form")); err != nil {
		t.Fatalf("GraphQL native GET failed: %v", err)
	}
	location, err := chromedp.Run(ctx, chromedp.Evaluate[string](`window.location.pathname + window.location.search`))
	if err != nil || !strings.HasPrefix(location, "/api/v1/server/graphql?query=") {
		t.Fatalf("GraphQL fallback location = %q, err = %v", location, err)
	}
	html, err = chromedp.Run(ctx, chromedp.OuterHTML("html"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(html, "Japan") {
		t.Fatalf("GraphQL endpoint response missing Japan: %q", html)
	}
	preferencesCtx, cancelPreferences := context.WithTimeout(ctx, 20*time.Second)
	defer cancelPreferences()
	if err := chromedp.Do(preferencesCtx, chromedp.Navigate(baseURL+"/server/preferences")); err != nil {
		t.Fatalf("open preferences without JavaScript: %v", err)
	}
	if err := chromedp.Do(preferencesCtx, chromedp.SetValue("#theme", "light")); err != nil {
		t.Fatalf("select a theme without JavaScript: %v", err)
	}
	if err := chromedp.Do(preferencesCtx, chromedp.SetValue("#preference-language", "fr")); err != nil {
		t.Fatalf("select a language without JavaScript: %v", err)
	}
	if err := chromedp.Do(preferencesCtx, chromedp.Click(".form-actions button[type=submit]")); err != nil {
		t.Fatalf("save preferences without JavaScript: %v", err)
	}
	preferencesApplied := false
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if applied, evalErr := chromedp.Run(preferencesCtx, chromedp.Evaluate[bool](`document.documentElement.classList.contains('theme-light') && document.documentElement.lang === 'fr'`)); evalErr == nil && applied {
			preferencesApplied = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !preferencesApplied {
		t.Fatalf("preferences save did not apply theme and language before timeout")
	}
	html, err = chromedp.Run(preferencesCtx, chromedp.OuterHTML("html"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(html, `class="theme-light"`) || !strings.Contains(html, `lang="fr"`) {
		t.Fatalf("preferences were not applied: %s", html)
	}
	if err := chromedp.Do(preferencesCtx, chromedp.Navigate(baseURL+"/server/preferences")); err != nil {
		t.Fatalf("reopen preferences without JavaScript: %v", err)
	}
	html, err = chromedp.Run(preferencesCtx, chromedp.OuterHTML("html"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(html, `option value="auto"`) {
		t.Fatal("automatic theme preference is unavailable")
	}
}

func TestTier2OwnerTokenCreateAndRestoreWithoutJavaScript(t *testing.T) {
	ctx := browserContext(t)
	if _, err := chromedp.Run(ctx, disableScripts()); err != nil {
		t.Fatal(err)
	}
	if err := declineOptionalCookies(ctx); err != nil {
		t.Fatalf("dismiss consent banner without JavaScript: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+"/server/preferences/tokens"), chromedp.WaitVisible(`form[action="/server/preferences/token/create"]`), chromedp.Click(`form[action="/server/preferences/token/create"] button[type="submit"]`), chromedp.WaitVisible(`[data-token-secret]`)); err != nil {
		t.Fatalf("create owner token without JavaScript: %v", err)
	}
	primary, err := chromedp.Run(ctx, chromedp.TextContent(`[data-token-secret]`))
	if err != nil {
		t.Fatal(err)
	}
	primary = strings.TrimSpace(primary)
	if !strings.HasPrefix(primary, "own_") {
		t.Fatal("new-token form did not reveal the issued owner token")
	}
	if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+"/server/preferences/tokens")); err != nil {
		t.Fatal(err)
	}
	maskedPage, err := chromedp.Run(ctx, chromedp.OuterHTML("html"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(maskedPage, primary) {
		t.Fatal("owner token remained visible after its one-time display")
	}
	secondContext := browserContext(t)
	if _, err := chromedp.Run(secondContext, disableScripts()); err != nil {
		t.Fatal(err)
	}
	if err := acceptOptionalCookies(secondContext); err != nil {
		t.Fatalf("accept preference cookies before restoring owner token: %v", err)
	}
	if err := chromedp.Do(secondContext, chromedp.Navigate(baseURL+"/server/preferences/tokens"), chromedp.SendKeys("#primary-token", primary), chromedp.Click(`form[action="/server/preferences/token/restore"] button[type="submit"]`)); err != nil {
		t.Fatalf("restore owner token without JavaScript: %v", err)
	}
	if _, err := chromedp.Run(secondContext, chromedp.WaitVisible(`#primary`)); err != nil {
		t.Fatalf("restored token did not unlock the token page: %v", err)
	}
}

func TestTier2SecurityDisclosurePagesWithoutJavaScript(t *testing.T) {
	ctx := browserContext(t)
	if _, err := chromedp.Run(ctx, disableScripts()); err != nil {
		t.Fatal(err)
	}
	for _, page := range []struct {
		path string
		want string
	}{
		{path: "/server/security", want: "Disclosure policy"},
		{path: "/server/security/policy", want: "Scope"},
		{path: "/server/security/thanks", want: "Acknowledged researchers"},
	} {
		if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+page.path), chromedp.WaitVisible("#main-content")); err != nil {
			t.Fatalf("navigate %s without JavaScript: %v", page.path, err)
		}
		text, err := chromedp.Run(ctx, chromedp.Text("#main-content"))
		if err != nil {
			t.Fatalf("read %s without JavaScript: %v", page.path, err)
		}
		if !strings.Contains(text, page.want) {
			t.Errorf("%s does not render %q without JavaScript: %q", page.path, page.want, text)
		}
	}
}

func TestTier3SecurityDisclosurePagesWithJavaScript(t *testing.T) {
	ctx := browserContext(t)
	for _, page := range []struct {
		path string
		want string
	}{
		{path: "/server/security", want: "Disclosure policy"},
		{path: "/server/security/policy", want: "Scope"},
		{path: "/server/security/thanks", want: "Acknowledged researchers"},
	} {
		if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+page.path), chromedp.WaitVisible("#main-content")); err != nil {
			t.Fatalf("navigate %s: %v", page.path, err)
		}
		text, err := chromedp.Run(ctx, chromedp.Text("#main-content"))
		if err != nil {
			t.Fatalf("read %s: %v", page.path, err)
		}
		if !strings.Contains(text, page.want) {
			t.Errorf("%s does not render %q: %q", page.path, page.want, text)
		}
	}
}

func TestTier3FullJSFlowsAndResponsiveShell(t *testing.T) {
	ctx := browserContext(t)
	var browserErrors []string
	var browserErrorsMu sync.Mutex
	requestURLs := make(map[network.RequestID]string)
	requestTypes := make(map[network.RequestID]network.ResourceType)
	if err := chromedp.Do(ctx,
		protocolAction(log.Enable, cdp.Empty{}),
		protocolAction(network.Enable, network.EnableParams{}),
		protocolAction(runtime.Enable, cdp.Empty{}),
	); err != nil {
		t.Fatal(err)
	}
	listenTargetEvent(ctx, runtime.ExceptionThrown, func(entry runtime.EventExceptionThrown) {
		appendBrowserError(&browserErrorsMu, &browserErrors, entry.ExceptionDetails.Text)
	})
	listenTargetEvent(ctx, log.EntryAdded, func(entry log.EventEntryAdded) {
		if entry.Entry != nil && entry.Entry.Level == log.EntryLevelError {
			appendBrowserError(&browserErrorsMu, &browserErrors, entry.Entry.Text)
		}
	})
	listenTargetEvent(ctx, network.RequestWillBeSent, func(entry network.EventRequestWillBeSent) {
		browserErrorsMu.Lock()
		requestURLs[entry.RequestID] = entry.Request.URL
		requestTypes[entry.RequestID] = entry.Type
		browserErrorsMu.Unlock()
	})
	listenTargetEvent(ctx, network.LoadingFailed, func(entry network.EventLoadingFailed) {
		browserErrorsMu.Lock()
		requestURL := requestURLs[entry.RequestID]
		requestType := requestTypes[entry.RequestID]
		browserErrorsMu.Unlock()
		if isFrontendAssetOrRequest(requestURL, requestType) {
			appendBrowserError(&browserErrorsMu, &browserErrors, entry.ErrorText)
		}
	})
	listenTargetEvent(ctx, network.ResponseReceived, func(entry network.EventResponseReceived) {
		if entry.Response != nil && entry.Response.Status >= 400 && isFrontendAssetOrRequest(entry.Response.URL, entry.Type) {
			appendBrowserError(&browserErrorsMu, &browserErrors, fmt.Sprintf("%s returned HTTP %d", entry.Response.URL, entry.Response.Status))
		}
	})
	if err := acceptOptionalCookies(ctx); err != nil {
		t.Fatalf("accept preference cookies before browser flows: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+"/search"), chromedp.WaitVisible("#query"), chromedp.SetValue("#query", "Japan"), chromedp.Click(`#searchForm button[type="submit"]`), chromedp.WaitVisible("#search-results-heading"), chromedp.WaitVisible(".result-list .result-item")); err != nil {
		t.Fatalf("native search failed: %v", err)
	}
	text, err := chromedp.Run(ctx, chromedp.Text(".result-list"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "Japan") {
		t.Fatalf("search result missing Japan: %q", text)
	}
	if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+"/coordinates"), chromedp.SetValue("#lat", "40.7128"), chromedp.SetValue("#lon", "-74.0060"), chromedp.Click(`#coordForm button[type="submit"]`), chromedp.WaitVisible("#nearest-country-heading")); err != nil {
		t.Fatalf("coordinate lookup failed: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+"/server/docs/graphql"), chromedp.WaitVisible(".graphiql-container")); err != nil {
		t.Fatalf("JavaScript GraphQL explorer failed: %v", err)
	}
	querySet, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => {
		const editor = document.querySelector('.graphiql-query-editor .CodeMirror')?.CodeMirror;
		if (!editor) return false;
		editor.setValue('{ countries { name { common } cca2 } }');
		editor.focus();
		return true;
	})()`))
	if err != nil || !querySet {
		t.Fatalf("set JavaScript GraphQL query: set=%t err=%v", querySet, err)
	}
	if err := chromedp.Do(ctx, chromedp.Click(`button.graphiql-execute-button[aria-label^="Execute query"]`)); err != nil {
		t.Fatalf("execute JavaScript GraphQL query: %v", err)
	}
	resultHasJapan, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`new Promise(resolve => {
		const result = document.querySelector('.graphiql-response');
		const hasJapan = () => {
			const editor = result?.querySelector('.CodeMirror')?.CodeMirror;
			return (editor?.getValue?.() ?? result?.innerText ?? '').includes('Japan');
		};
		if (hasJapan()) return resolve(true);
		const observer = new MutationObserver(() => {
			if (hasJapan()) {
				observer.disconnect();
				resolve(true);
			}
		});
		if (result) observer.observe(result, {childList: true, subtree: true, characterData: true});
		setTimeout(() => {
			observer.disconnect();
			resolve(hasJapan());
		}, 15000);
	})`, chromedp.EvalAwaitPromise))
	if err != nil {
		t.Fatalf("wait for JavaScript GraphQL result: %v", err)
	}
	if !resultHasJapan {
		t.Fatalf("GraphQL explorer response did not contain Japan")
	}
	if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+"/"), setViewport(375, 812), chromedp.Click(".nav-toggle")); err != nil {
		t.Fatalf("responsive navigation failed: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.WaitVisible(".nav-panel a")); err != nil {
		t.Fatalf("mobile navigation links are not visible: %v", err)
	}
	menuOpen, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`document.querySelector('#nav-toggle').checked`))
	if err != nil {
		t.Fatal(err)
	}
	if !menuOpen {
		t.Fatal("responsive navigation did not open")
	}
	overflow, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`document.documentElement.scrollWidth > document.documentElement.clientWidth && getComputedStyle(document.documentElement).overflowX !== 'clip'`))
	if err != nil {
		t.Fatal(err)
	}
	if overflow {
		overflowing, err := chromedp.Run(ctx, chromedp.Evaluate[string](`JSON.stringify(Array.from(document.querySelectorAll('body *')).filter(element => (element.getBoundingClientRect().right > document.documentElement.clientWidth + 1 || element.getBoundingClientRect().left < -1)).slice(0, 5).map(element => { const chain = []; let current = element; while (current && chain.length < 5) { const rect = current.getBoundingClientRect(); chain.push({tag: current.tagName, className: typeof current.className === 'string' ? current.className : '', left: Math.round(rect.left), right: Math.round(rect.right), width: Math.round(rect.width), scrollWidth: current.scrollWidth, clientWidth: current.clientWidth, overflowX: getComputedStyle(current).overflowX}); current = current.parentElement; } return chain; }))`))
		if err != nil {
			t.Fatalf("mobile page has horizontal overflow at 375px; inspect elements failed: %v", err)
		}
		t.Fatalf("mobile page has horizontal overflow at 375px: %s", overflowing)
	}
	if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+"/server/preferences"), chromedp.SetValue("#theme", "light"), chromedp.SetValue("#preference-language", "ja"), chromedp.Submit(`main form[action="/server/preferences"]`), chromedp.WaitReady("html")); err != nil {
		t.Fatalf("JavaScript light theme preference failed: %v", err)
	}
	lightBackground, err := chromedp.Run(ctx, chromedp.Evaluate[string](`getComputedStyle(document.documentElement).getPropertyValue('--color-bg').trim()`))
	if err != nil {
		t.Fatal(err)
	}
	if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+"/server/preferences"), chromedp.SetValue("#theme", "dark"), chromedp.SetValue("#preference-language", "ja"), chromedp.Submit(`main form[action="/server/preferences"]`), chromedp.WaitReady("html")); err != nil {
		t.Fatalf("JavaScript dark theme preference failed: %v", err)
	}
	darkBackground, err := chromedp.Run(ctx, chromedp.Evaluate[string](`getComputedStyle(document.documentElement).getPropertyValue('--color-bg').trim()`))
	if err != nil {
		t.Fatal(err)
	}
	if lightBackground == darkBackground {
		t.Fatalf("light and dark themes have the same computed background: %q", lightBackground)
	}
	if err := chromedp.Do(ctx, emulateColorScheme("dark"), chromedp.Navigate(baseURL+"/server/preferences"), chromedp.SetValue("#theme", "auto"), chromedp.SetValue("#preference-language", "ja"), chromedp.Submit(`main form[action="/server/preferences"]`), chromedp.WaitReady("html")); err != nil {
		t.Fatalf("JavaScript automatic theme preference failed: %v", err)
	}
	theme, err := chromedp.Run(ctx, chromedp.Evaluate[string](`document.documentElement.className`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(theme, "theme-auto") {
		t.Fatalf("automatic theme was not applied: %q", theme)
	}
	autoDarkBackground, err := chromedp.Run(ctx, chromedp.Evaluate[string](`getComputedStyle(document.documentElement).getPropertyValue('--color-bg').trim()`))
	if err != nil {
		t.Fatal(err)
	}
	if autoDarkBackground != darkBackground {
		t.Fatalf("automatic dark scheme background=%q, want %q", autoDarkBackground, darkBackground)
	}
	if _, err := chromedp.Run(ctx, emulateColorScheme("light")); err != nil {
		t.Fatal(err)
	}
	autoLightBackground, err := chromedp.Run(ctx, chromedp.Evaluate[string](`getComputedStyle(document.documentElement).getPropertyValue('--color-bg').trim()`))
	if err != nil {
		t.Fatal(err)
	}
	if autoLightBackground != lightBackground {
		t.Fatalf("automatic light scheme background=%q, want %q", autoLightBackground, lightBackground)
	}
	if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+"/server/docs/graphql"), chromedp.WaitVisible(".graphiql-container")); err != nil {
		t.Fatalf("automatic theme GraphiQL page failed: %v", err)
	}
	autoLightGraphiQLBase, err := chromedp.Run(ctx, chromedp.Evaluate[string](`getComputedStyle(document.querySelector('.graphiql-container')).getPropertyValue('--color-base').trim()`))
	if err != nil {
		t.Fatal(err)
	}
	if autoLightGraphiQLBase != "0.0, 0.0%, 100.0%" {
		t.Fatalf("automatic light scheme GraphiQL base=%q, want white HSL", autoLightGraphiQLBase)
	}
	if _, err := chromedp.Run(ctx, emulateColorScheme("dark")); err != nil {
		t.Fatal(err)
	}
	autoDarkGraphiQLBase, err := chromedp.Run(ctx, chromedp.Evaluate[string](`getComputedStyle(document.querySelector('.graphiql-container')).getPropertyValue('--color-base').trim()`))
	if err != nil {
		t.Fatal(err)
	}
	if autoDarkGraphiQLBase == autoLightGraphiQLBase {
		t.Fatalf("automatic dark and light GraphiQL bases are identical: %q", autoLightGraphiQLBase)
	}
	lang, err := chromedp.Run(ctx, chromedp.Evaluate[string](`document.documentElement.lang`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(theme, "theme-auto") || lang != "ja" {
		t.Fatalf("JavaScript preferences did not apply: theme=%q lang=%q", theme, lang)
	}
	consentCtx := browserContext(t)
	if err := chromedp.Do(consentCtx, chromedp.Navigate(baseURL+"/"), chromedp.WaitVisible(`form[action="/server/consent"]`), chromedp.Click(`.cookie-buttons form:nth-of-type(2) button[type="submit"]`), chromedp.WaitNotPresent(".cookie-banner")); err != nil {
		t.Fatalf("JavaScript consent acceptance failed: %v", err)
	}
	browserErrorsMu.Lock()
	defer browserErrorsMu.Unlock()
	if len(browserErrors) != 0 {
		t.Fatalf("browser console or request errors: %s", strings.Join(browserErrors, "; "))
	}
}

func TestTier3OwnerTokenIssueAndOneTimeDisplay(t *testing.T) {
	ctx := browserContext(t)
	if err := declineOptionalCookies(ctx); err != nil {
		t.Fatalf("dismiss consent banner before token flow: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+"/server/preferences/tokens"), chromedp.WaitVisible(`form[action="/server/preferences/token/create"]`), chromedp.Click(`form[action="/server/preferences/token/create"] button[type="submit"]`), chromedp.WaitVisible(`[data-token-secret]`)); err != nil {
		t.Fatalf("issue an owner token in the browser: %v", err)
	}
	primary, err := chromedp.Run(ctx, chromedp.TextContent(`[data-token-secret]`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(strings.TrimSpace(primary), "own_") {
		t.Fatal("the token page did not show the newly issued token")
	}
	primary = strings.TrimSpace(primary)
	_, err = chromedp.Run(ctx, chromedp.Action[chromedp.Void](func(ctx context.Context, target *chromedp.Target) (chromedp.Void, error) {
		values, err := cdp.Call(ctx, target, network.GetCookies, network.GetCookiesParams{URLs: []string{baseURL}})
		if err != nil {
			return chromedp.Void{}, err
		}
		for _, cookie := range values.Cookies {
			if cookie.Name == "countries_owner_token_gId2fHet" {
				if !cookie.HTTPOnly || cookie.Value != primary {
					return chromedp.Void{}, fmt.Errorf("owner cookie attributes/value are incorrect: httpOnly=%t", cookie.HTTPOnly)
				}
				return chromedp.Void{}, nil
			}
		}
		return chromedp.Void{}, fmt.Errorf("owner token cookie was not set")
	}))
	if err != nil {
		t.Fatalf("verify owner token cookie: %v", err)
	}
	if err := chromedp.Do(ctx,
		chromedp.Navigate(baseURL+"/server/preferences/tokens"),
		chromedp.WaitVisible(`#primary`),
		chromedp.WaitNotPresent(`[data-token-secret]`)); err != nil {
		t.Fatalf("verify the issued token is masked after its initial display: %v", err)
	}
	if err := chromedp.Do(ctx,
		chromedp.Click(`form[action="/server/preferences/token/reveal"] button[type="submit"]`),
		chromedp.WaitVisible(`[data-token-secret][data-token-kind="primary"]`)); err != nil {
		t.Fatalf("reveal the primary token: %v", err)
	}
	revealedPrimary, err := chromedp.Run(ctx, chromedp.TextContent(`[data-token-secret][data-token-kind="primary"]`))
	if err != nil || strings.TrimSpace(revealedPrimary) != primary {
		t.Fatalf("primary reveal did not match the issued token: %v", err)
	}
	createSubmitted, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => {
		const form = document.querySelector('form[action="/server/preferences/tokens"]');
		if (!form) return false;
		for (const [name, value] of [['name', 'e2e-linked'], ['expiry', '7d']]) {
			const field = form.elements.namedItem(name);
			if (!field) return false;
			field.value = value;
			field.dispatchEvent(new Event('input', {bubbles: true}));
			field.dispatchEvent(new Event('change', {bubbles: true}));
		}
		form.requestSubmit();
		return true;
	})()`))
	if err != nil || !createSubmitted {
		t.Fatalf("create a linked token in the browser: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.WaitVisible(`.token-list-item [data-token-secret][data-token-kind="linked"]`)); err != nil {
		t.Fatalf("wait for created linked-token page: %v", err)
	}
	linked, err := chromedp.Run(ctx, chromedp.TextContent(`.token-list-item [data-token-secret][data-token-kind="linked"]`))
	if err != nil || !strings.HasPrefix(strings.TrimSpace(linked), "own_") || strings.TrimSpace(linked) == primary {
		t.Fatalf("the linked-token form did not reveal an independent one-time token: %v", err)
	}
	linked = strings.TrimSpace(linked)
	linkedID, err := chromedp.Run(ctx, chromedp.Evaluate[string](`document.querySelector('.token-list-item')?.id.replace(/^token-/, '') || ''`))
	if err != nil || linkedID == "" {
		t.Fatalf("linked token row has no stable ID: %v", err)
	}
	if err := chromedp.Do(ctx,
		chromedp.Navigate(baseURL+"/server/preferences"),
		chromedp.WaitVisible(`#main-content`),
		chromedp.Navigate(baseURL+"/server/preferences/tokens"),
		chromedp.WaitVisible(`#token-`+linkedID)); err != nil {
		t.Fatalf("return to the token page after linked-token issuance: %v", err)
	}
	maskedLinkedPage, err := chromedp.Run(ctx, chromedp.OuterHTML(`#token-`+linkedID))
	if err != nil || strings.Contains(maskedLinkedPage, linked) || strings.Contains(maskedLinkedPage, "data-token-secret") {
		t.Fatalf("linked token remained visible after its one-time display: %v", err)
	}
	editSelector := `#token-` + linkedID + ` form[action$="/update"]`
	editOpened, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => { const details = document.querySelector(`+strconv.Quote(editSelector)+`)?.closest('details'); if (!details) return false; details.open = true; return details.open; })()`))
	if err != nil || !editOpened {
		t.Fatalf("open the linked-token edit form: %v", err)
	}
	editSubmitted, err := chromedp.Run(ctx, chromedp.Evaluate[bool](fmt.Sprintf(`(() => {
		const form = document.querySelector(%q);
		if (!form) return false;
		for (const [name, value] of [['name', 'e2e-renamed'], ['expiry', '30d'], ['expires_on', '']]) {
			const field = form.elements.namedItem(name);
			if (!field) return false;
			field.value = value;
			field.dispatchEvent(new Event('input', {bubbles: true}));
			field.dispatchEvent(new Event('change', {bubbles: true}));
		}
		form.requestSubmit();
		return true;
	})()`, editSelector)))
	if err != nil || !editSubmitted {
		t.Fatalf("rename and change linked-token expiry in the browser: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.WaitVisible(`#token-`+linkedID)); err != nil {
		t.Fatalf("wait for updated linked-token page: %v", err)
	}
	linkedName, err := chromedp.Run(ctx, chromedp.TextContent(`#token-`+linkedID+` h3`))
	if err != nil || linkedName != "e2e-renamed" {
		t.Fatalf("linked-token rename was not rendered: %q (%v)", linkedName, err)
	}
	linkedRevealForm := fmt.Sprintf("#token-%s form[action=\"/server/preferences/tokens/%s/reveal\"]", linkedID, linkedID)
	formSubmitted, err := chromedp.Run(ctx, chromedp.Evaluate[bool](fmt.Sprintf("(() => { const form = document.querySelector(%q); if (!form) return false; form.requestSubmit(); return true; })()", linkedRevealForm)))
	if err != nil || !formSubmitted {
		t.Fatalf("submit the linked-token reveal form: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.WaitVisible(`#token-`+linkedID+` [data-token-secret][data-token-kind="linked"]`)); err != nil {
		t.Fatalf("reveal the linked token: %v", err)
	}
	rotateTrigger := `#token-` + linkedID + ` button[popovertarget="rotate-token-` + linkedID + `"]`
	triggerClicked, err := chromedp.Run(ctx, chromedp.Evaluate[bool](fmt.Sprintf("(() => { const button = document.querySelector(%q); if (!button) return false; button.click(); return true; })()", rotateTrigger)))
	if err != nil || !triggerClicked {
		t.Fatalf("activate linked-token rotation confirmation: %v", err)
	}
	popoverSelector := "#rotate-token-" + linkedID
	popoverOpen, err := chromedp.Run(ctx, chromedp.Evaluate[bool](fmt.Sprintf("document.querySelector(%q)?.matches(':popover-open') || false", popoverSelector)))
	if err != nil || !popoverOpen {
		popoverOpen, err = chromedp.Run(ctx, chromedp.Evaluate[bool](fmt.Sprintf("(() => { const popover = document.querySelector(%q); if (!popover) return false; popover.showPopover(); return popover.matches(':popover-open'); })()", popoverSelector)))
	}
	if err != nil || !popoverOpen {
		t.Fatalf("linked-token rotation confirmation did not open: %v", err)
	}
	rotateSubmitted, err := chromedp.Run(ctx, chromedp.Evaluate[bool](fmt.Sprintf("(() => { const form = document.querySelector(%q + ' form'); if (!form) return false; form.requestSubmit(); return true; })()", popoverSelector)))
	if err != nil || !rotateSubmitted {
		t.Fatalf("submit the linked-token rotation form: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.WaitVisible(`#token-`+linkedID+` [data-token-secret][data-token-kind="linked"]`)); err != nil {
		t.Fatalf("rotate the linked token in the browser: %v", err)
	}
	rotatedLinked, err := chromedp.Run(ctx, chromedp.TextContent(`#token-`+linkedID+` [data-token-secret][data-token-kind="linked"]`))
	if err != nil || strings.TrimSpace(rotatedLinked) == linked {
		t.Fatalf("linked-token rotation did not replace its value: %v", err)
	}
	primaryTriggerClicked, err := chromedp.Run(ctx, chromedp.Evaluate[bool]("(() => { const button = document.querySelector('#primary button[popovertarget=\"rotate-primary-confirm\"]'); if (!button) return false; button.click(); return true; })()"))
	if err != nil || !primaryTriggerClicked {
		t.Fatalf("activate primary-token rotation confirmation: %v", err)
	}
	primaryPopoverOpen, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`document.querySelector('#rotate-primary-confirm')?.matches(':popover-open') || false`))
	if err != nil || !primaryPopoverOpen {
		primaryPopoverOpen, err = chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => { const popover = document.querySelector('#rotate-primary-confirm'); if (!popover) return false; popover.showPopover(); return popover.matches(':popover-open'); })()`))
	}
	if err != nil || !primaryPopoverOpen {
		t.Fatalf("primary-token rotation confirmation did not open: %v", err)
	}
	primaryRotateSubmitted, err := chromedp.Run(ctx, chromedp.Evaluate[bool]("(() => { const form = document.querySelector('#rotate-primary-confirm form'); if (!form) return false; form.requestSubmit(); return true; })()"))
	if err != nil || !primaryRotateSubmitted {
		t.Fatalf("submit the primary-token rotation form: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.WaitVisible(`#primary [data-token-secret][data-token-kind="primary"]`)); err != nil {
		t.Fatalf("rotate the primary token in the browser: %v", err)
	}
	rotatedPrimary, err := chromedp.Run(ctx, chromedp.TextContent(`#primary [data-token-secret][data-token-kind="primary"]`))
	if err != nil || strings.TrimSpace(rotatedPrimary) == primary {
		t.Fatalf("primary-token rotation did not replace its value: %v", err)
	}
	rotatedPrimary = strings.TrimSpace(rotatedPrimary)
	pageResponse, err := http.Get(baseURL + "/server/preferences/tokens")
	if err != nil {
		t.Fatalf("open the owner-token restore form for invalid-token coverage: %v", err)
	}
	pageHTML, err := io.ReadAll(pageResponse.Body)
	_ = pageResponse.Body.Close()
	if err != nil || pageResponse.StatusCode != http.StatusOK {
		t.Fatalf("read owner-token restore page: status=%d err=%v", pageResponse.StatusCode, err)
	}
	csrfMatch := regexp.MustCompile(`name="csrf_token" value="([^"]+)"`).FindSubmatch(pageHTML)
	if len(csrfMatch) != 2 {
		t.Fatal("owner-token restore form omitted its CSRF token")
	}
	var csrfCookie *http.Cookie
	for _, cookie := range pageResponse.Cookies() {
		if cookie.Name == "countries_csrf" {
			csrfCookie = cookie
			break
		}
	}
	if csrfCookie == nil {
		t.Fatal("owner-token restore page omitted its CSRF cookie")
	}
	invalidForm := url.Values{"csrf_token": {string(csrfMatch[1])}, "primary_token": {"invalid-owner-token"}}
	invalidRequest, err := http.NewRequest(http.MethodPost, baseURL+"/server/preferences/token/restore", strings.NewReader(invalidForm.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	invalidRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	invalidRequest.AddCookie(csrfCookie)
	invalidResponse, err := (&http.Client{Timeout: 10 * time.Second}).Do(invalidRequest)
	if err != nil {
		t.Fatalf("submit an invalid owner token: %v", err)
	}
	invalidHTML, err := io.ReadAll(invalidResponse.Body)
	_ = invalidResponse.Body.Close()
	invalidPage := string(invalidHTML)
	if err != nil || invalidResponse.StatusCode != http.StatusOK || !strings.Contains(invalidPage, `role="alert"`) || !strings.Contains(invalidPage, `id="main-content"`) || strings.Contains(invalidPage, "own_") || strings.Contains(invalidPage, "e2e-linked") {
		t.Fatalf("invalid restore did not render a safe error page: status=%d err=%v alert=%t main=%t token_prefix=%t resource_hint=%t", invalidResponse.StatusCode, err, strings.Contains(invalidPage, `role="alert"`), strings.Contains(invalidPage, `id="main-content"`), strings.Contains(invalidPage, "own_"), strings.Contains(invalidPage, "e2e-linked"))
	}
	if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+"/server/preferences/tokens"), chromedp.WaitVisible(`#primary`)); err != nil {
		t.Fatalf("verify the rotated token is masked in the browser: %v", err)
	}
	revokeTrigger := `#token-` + linkedID + ` button[popovertarget="revoke-token-` + linkedID + `"]`
	revokeTriggerClicked, err := chromedp.Run(ctx, chromedp.Evaluate[bool](fmt.Sprintf("(() => { const button = document.querySelector(%q); if (!button) return false; button.click(); return true; })()", revokeTrigger)))
	if err != nil || !revokeTriggerClicked {
		t.Fatalf("activate linked-token revocation confirmation: %v", err)
	}
	revokeSelector := "#revoke-token-" + linkedID
	revokePopoverOpen, err := chromedp.Run(ctx, chromedp.Evaluate[bool](fmt.Sprintf("document.querySelector(%q)?.matches(':popover-open') || false", revokeSelector)))
	if err != nil || !revokePopoverOpen {
		revokePopoverOpen, err = chromedp.Run(ctx, chromedp.Evaluate[bool](fmt.Sprintf("(() => { const popover = document.querySelector(%q); if (!popover) return false; popover.showPopover(); return popover.matches(':popover-open'); })()", revokeSelector)))
	}
	if err != nil || !revokePopoverOpen {
		t.Fatalf("linked-token revocation confirmation did not open: %v", err)
	}
	revokeSubmitted, err := chromedp.Run(ctx, chromedp.Evaluate[bool](fmt.Sprintf("(() => { const form = document.querySelector(%q + ' form'); if (!form) return false; form.requestSubmit(); return true; })()", revokeSelector)))
	if err != nil || !revokeSubmitted {
		t.Fatalf("submit the linked-token revoke form: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.WaitVisible(`#token-`+linkedID+` .badge`)); err != nil {
		t.Fatalf("wait for the revoked linked-token status: %v", err)
	}
	revokedStatus, err := chromedp.Run(ctx, chromedp.TextContent(`#token-`+linkedID+` .badge`))
	if err != nil || !strings.EqualFold(strings.TrimSpace(revokedStatus), "Revoked") {
		t.Fatalf("linked token status after revoke = %q (%v), want Revoked", revokedStatus, err)
	}
	if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+"/server/preferences/tokens")); err != nil {
		t.Fatal(err)
	}
	maskedPage, err := chromedp.Run(ctx, chromedp.OuterHTML("html"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(maskedPage, strings.TrimSpace(primary)) {
		t.Fatal("the token page exposed the full token after its one-time display")
	}
}

func TestTier2ConsentAndCSRF(t *testing.T) {
	ctx := browserContext(t)
	if _, err := chromedp.Run(ctx, disableScripts()); err != nil {
		t.Fatal(err)
	}
	if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+"/"), chromedp.WaitVisible(`form[action="/server/consent"]`), chromedp.Click(`form[action="/server/consent"] button[type="submit"]`), chromedp.WaitNotPresent(".cookie-banner")); err != nil {
		t.Fatalf("no-JS consent decline failed: %v", err)
	}
	html, err := chromedp.Run(ctx, chromedp.OuterHTML("html"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(html, `class="cookie-banner"`) {
		t.Fatal("consent banner remains after decline")
	}
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	request, _ := http.NewRequest(http.MethodPost, baseURL+"/server/preferences", strings.NewReader(url.Values{"theme": {"light"}}.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("preference POST without CSRF token status=%d", response.StatusCode)
	}
}

func TestTier2ContactReportReviewAndSecurityEntry(t *testing.T) {
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	chooserRequest, err := http.NewRequest(http.MethodGet, baseURL+"/server/contact", nil)
	if err != nil {
		t.Fatal(err)
	}
	chooserRequest.Header.Set("Accept", "text/html")
	chooser, err := client.Do(chooserRequest)
	if err != nil {
		t.Fatal(err)
	}
	chooserBody, _ := io.ReadAll(chooser.Body)
	_ = chooser.Body.Close()
	chooserHTML := string(chooserBody)
	mainStart, mainEnd := strings.Index(chooserHTML, "<main"), strings.Index(chooserHTML, "</main>")
	chooserMain := ""
	if mainStart >= 0 && mainEnd >= mainStart {
		chooserMain = chooserHTML[mainStart:mainEnd]
	}
	if chooser.StatusCode != http.StatusOK || chooserMain == "" || strings.Contains(chooserMain, "<input") || strings.Contains(chooserMain, "<form") || !strings.Contains(chooserMain, "Report a security vulnerability") || !strings.Contains(chooserMain, "Abuse and copyright reports") {
		t.Fatalf("contact chooser request=%s response=%s status=%d body=%q", chooser.Request.URL, chooser.Header.Get("Location"), chooser.StatusCode, chooserBody)
	}

	formRequest, err := http.NewRequest(http.MethodGet, baseURL+"/server/contact?type=privacy", nil)
	if err != nil {
		t.Fatal(err)
	}
	formRequest.Header.Set("Accept", "text/html")
	formResponse, err := client.Do(formRequest)
	if err != nil {
		t.Fatal(err)
	}
	formBody, _ := io.ReadAll(formResponse.Body)
	_ = formResponse.Body.Close()
	formHTML := string(formBody)
	if formResponse.StatusCode != http.StatusOK || !strings.Contains(formHTML, `name="request_kind"`) || strings.Contains(formHTML, `name="reported_url"`) || formResponse.Header.Get("X-Robots-Tag") != "noindex, nofollow" {
		t.Fatalf("privacy form status=%d headers=%v body=%q", formResponse.StatusCode, formResponse.Header, formHTML)
	}
	inputValue := func(name string) string {
		expression := regexp.MustCompile(`name="` + regexp.QuoteMeta(name) + `" value="([^"]*)"`)
		found := expression.FindStringSubmatch(formHTML)
		if len(found) != 2 {
			t.Fatalf("form missing %s", name)
		}
		return found[1]
	}
	challenge := regexp.MustCompile(`Solve this arithmetic question: ([0-9]+) ([+-]) ([0-9]+)`).FindStringSubmatch(html.UnescapeString(formHTML))
	if len(challenge) != 4 {
		t.Fatalf("form simple challenge missing: %s", formHTML)
	}
	a, _ := strconv.Atoi(challenge[1])
	b, _ := strconv.Atoi(challenge[3])
	answer := a + b
	if challenge[2] == "-" {
		answer = a - b
	}
	csrf, formToken, captchaID := inputValue("csrf_token"), inputValue("form_token"), inputValue("captcha_id")
	form := url.Values{"csrf_token": {csrf}, "type": {"privacy"}, "form_token": {formToken}, "captcha_id": {captchaID}, "captcha_answer": {strconv.Itoa(answer)}, "name": {"E2E Researcher"}, "email": {"researcher@example.test"}, "request_kind": {"access"}, "subject": {"Privacy request"}, "message": {"Please review this test submission."}, "website": {"automated trap check"}, "step": {"submit"}}
	time.Sleep(4 * time.Second)
	request, err := http.NewRequest(http.MethodPost, baseURL+"/server/contact", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", baseURL)
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	for _, cookie := range formResponse.Cookies() {
		request.AddCookie(cookie)
	}
	review, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	reviewBody, _ := io.ReadAll(review.Body)
	_ = review.Body.Close()
	if review.StatusCode != http.StatusOK || !strings.Contains(string(reviewBody), "Review your report") || !strings.Contains(string(reviewBody), `name="review_token"`) {
		t.Fatalf("contact review status=%d body=%q", review.StatusCode, reviewBody)
	}
	reviewToken := regexp.MustCompile(`name="review_token" value="([^"]+)"`).FindStringSubmatch(string(reviewBody))
	reviewFormToken := regexp.MustCompile(`name="form_token" value="([^"]+)"`).FindStringSubmatch(string(reviewBody))
	if len(reviewToken) != 2 || len(reviewFormToken) != 2 {
		t.Fatalf("review is missing confirmation tokens: %s", reviewBody)
	}
	time.Sleep(2 * time.Second)
	confirm := url.Values{"csrf_token": {csrf}, "type": {"privacy"}, "form_token": {reviewFormToken[1]}, "review_token": {reviewToken[1]}, "honeypot_flag": {"d"}, "name": {"E2E Researcher"}, "email": {"researcher@example.test"}, "request_kind": {"access"}, "subject": {"Privacy request"}, "message": {"Please review this test submission."}, "confirmed": {"on"}, "step": {"confirm"}}
	confirmRequest, err := http.NewRequest(http.MethodPost, baseURL+"/server/contact", strings.NewReader(confirm.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	confirmRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	confirmRequest.Header.Set("Origin", baseURL)
	confirmRequest.Header.Set("Sec-Fetch-Site", "same-origin")
	for _, cookie := range formResponse.Cookies() {
		confirmRequest.AddCookie(cookie)
	}
	for _, cookie := range review.Cookies() {
		confirmRequest.AddCookie(cookie)
	}
	confirmed, err := client.Do(confirmRequest)
	if err != nil {
		t.Fatal(err)
	}
	_ = confirmed.Body.Close()
	if confirmed.StatusCode != http.StatusSeeOther || confirmed.Header.Get("Location") != "/server/contact?sent=1" {
		t.Fatalf("honeypot confirmation status=%d location=%q", confirmed.StatusCode, confirmed.Header.Get("Location"))
	}

	securityText, err := client.Get(baseURL + "/.well-known/security.txt")
	if err != nil {
		t.Fatal(err)
	}
	secBody, _ := io.ReadAll(securityText.Body)
	_ = securityText.Body.Close()
	securityLink := regexp.MustCompile(`Contact: (https?://[^\s]+/server/contact\?security_id=[0-9a-f]{16})`).FindStringSubmatch(string(secBody))
	if securityText.StatusCode != http.StatusOK || len(securityLink) != 2 {
		t.Fatalf("security.txt report link missing: status=%d body=%q", securityText.StatusCode, secBody)
	}
	securityRequest, err := http.NewRequest(http.MethodGet, securityLink[1], nil)
	if err != nil {
		t.Fatal(err)
	}
	securityRequest.Header.Set("Accept", "text/html")
	securityForm, err := client.Do(securityRequest)
	if err != nil {
		t.Fatal(err)
	}
	securityBody, _ := io.ReadAll(securityForm.Body)
	_ = securityForm.Body.Close()
	if securityForm.StatusCode != http.StatusOK || !strings.Contains(string(securityBody), `name="component"`) || !strings.Contains(string(securityBody), `name="coordinated_disclosure"`) {
		t.Fatalf("security form status=%d body=%q", securityForm.StatusCode, securityBody)
	}
}

func disableScripts() chromedp.Action[chromedp.Void] {
	return func(ctx context.Context, target *chromedp.Target) (chromedp.Void, error) {
		_, err := cdp.Call(ctx, target, emulation.SetScriptExecutionDisabled, emulation.SetScriptExecutionDisabledParams{Value: true})
		return chromedp.Void{}, err
	}
}

func declineOptionalCookies(ctx context.Context) error {
	return chromedp.Do(ctx,
		chromedp.Navigate(baseURL+"/"),
		chromedp.WaitVisible(`form[action="/server/consent"]`),
		chromedp.Click(`.cookie-buttons form:first-of-type button[type="submit"]`),
		chromedp.WaitNotPresent(".cookie-banner"),
	)
}

func acceptOptionalCookies(ctx context.Context) error {
	return chromedp.Do(ctx,
		chromedp.Navigate(baseURL+"/"),
		chromedp.WaitVisible(`form[action="/server/consent"]`),
		chromedp.Click(`.cookie-buttons form:nth-of-type(2) button[type="submit"]`),
		chromedp.WaitNotPresent(".cookie-banner"),
	)
}

func listenTargetEvent[E any](ctx context.Context, event cdp.Event[E], handler func(E)) {
	go func() {
		for value, err := range chromedp.Events(ctx, event) {
			if err != nil {
				return
			}
			handler(value)
		}
	}()
}

func appendBrowserError(mu *sync.Mutex, errors *[]string, message string) {
	if message == "" {
		return
	}
	if strings.Contains(message, "Loading the font 'data:font/") && strings.Contains(message, `font-src 'self' https:`) {
		return
	}
	mu.Lock()
	*errors = append(*errors, message)
	mu.Unlock()
}

func isFrontendAssetOrRequest(requestURL string, requestType network.ResourceType) bool {
	switch requestType {
	case network.ResourceTypeStylesheet, network.ResourceTypeScript, network.ResourceTypeImage, network.ResourceTypeFont, network.ResourceTypeXHR, network.ResourceTypeFetch:
		return true
	default:
		return strings.Contains(requestURL, "/static/") || strings.Contains(requestURL, "/api/")
	}
}

func protocolAction[P any](command cdp.Command[P, cdp.Empty], params P) chromedp.Action[chromedp.Void] {
	return func(ctx context.Context, target *chromedp.Target) (chromedp.Void, error) {
		_, err := cdp.Call(ctx, target, command, params)
		return chromedp.Void{}, err
	}
}

func emulateColorScheme(scheme string) chromedp.Action[chromedp.Void] {
	return func(ctx context.Context, target *chromedp.Target) (chromedp.Void, error) {
		params := emulation.SetEmulatedMediaParams{
			Features: []*emulation.MediaFeature{{Name: "prefers-color-scheme", Value: scheme}},
		}
		_, err := cdp.Call(ctx, target, emulation.SetEmulatedMedia, params)
		return chromedp.Void{}, err
	}
}

func emulateLayoutReducedMotion() chromedp.Action[chromedp.Void] {
	return func(ctx context.Context, target *chromedp.Target) (chromedp.Void, error) {
		params := emulation.SetEmulatedMediaParams{
			Features: []*emulation.MediaFeature{{Name: "prefers-reduced-motion", Value: "reduce"}},
		}
		_, err := cdp.Call(ctx, target, emulation.SetEmulatedMedia, params)
		return chromedp.Void{}, err
	}
}

func setViewport(width, height int64) chromedp.Action[chromedp.Void] {
	return func(ctx context.Context, target *chromedp.Target) (chromedp.Void, error) {
		params := emulation.SetDeviceMetricsOverrideParams{Width: width, Height: height, DeviceScaleFactor: 1, Mobile: false}
		_, err := cdp.Call(ctx, target, emulation.SetDeviceMetricsOverride, params)
		return chromedp.Void{}, err
	}
}

func browserContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(browserRoot, 90*time.Second)
	ctx, closeBrowser := chromedp.NewContext(ctx, chromedp.WithNewBrowserContext())
	t.Cleanup(func() {
		closeBrowser()
		cancel()
	})
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		name := strings.NewReplacer("/", "-", " ", "_").Replace(t.Name())
		var html string
		pageCtx, pageCancel := context.WithTimeout(ctx, 5*time.Second)
		defer pageCancel()
		html, _ = chromedp.Run(pageCtx, chromedp.OuterHTML("html"))
		if html != "" {
			_ = os.WriteFile(filepath.Join(artifactDir, "failures", name+".html"), []byte(html), 0o600)
		}
		if screenshot, err := chromedp.Run(pageCtx, chromedp.CaptureScreenshot()); err == nil {
			_ = os.WriteFile(filepath.Join(artifactDir, "failures", name+".png"), screenshot, 0o600)
		}
	})
	return ctx
}
