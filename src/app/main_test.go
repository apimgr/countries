package app

import (
	"context"
	"errors"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/countries/src/auditlog"
	"github.com/apimgr/countries/src/common/api"
	"github.com/apimgr/countries/src/config"
	"github.com/apimgr/countries/src/database"
	"github.com/apimgr/countries/src/notifications"
	"github.com/apimgr/countries/src/paths"
	"github.com/apimgr/countries/src/privilege"
	backgroundscheduler "github.com/apimgr/countries/src/scheduler"
	"github.com/apimgr/countries/src/service"
	"github.com/apimgr/countries/src/testutil"
)

func TestMaintenanceRecoveryCauseUsesVerifiedPriorState(t *testing.T) {
	if got := maintenanceRecoveryCause(auditlog.MaintenanceAuditState{}); got != "self_healing" {
		t.Fatalf("maintenanceRecoveryCause(empty) = %q, want self_healing", got)
	}
	if got := maintenanceRecoveryCause(auditlog.MaintenanceAuditState{Active: true, Reason: "database_connection"}); got != "operator_restart" {
		t.Fatalf("maintenanceRecoveryCause(active) = %q, want operator_restart", got)
	}
}

// printHelp writes usage text directly to stdout; capture it via an
// os.Pipe to confirm the help text is produced and contains the
// documented flags and command sections.
func TestPrintHelp(t *testing.T) {
	originalArgs := os.Args
	os.Args = []string{"/tmp/renamed-server"}
	defer func() { os.Args = originalArgs }()

	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() error = %v", err)
	}
	os.Stdout = w

	printHelp()

	if err := w.Close(); err != nil {
		t.Fatalf("w.Close() error = %v", err)
	}
	os.Stdout = origStdout

	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("io.ReadAll() error = %v", err)
	}
	got := string(out)

	wantSubstrings := []string{
		"Countries API Server",
		"Usage: renamed-server [options]",
		"--port PORT",
		"--address ADDRESS",
		"--config DIR",
		"--data DIR",
		"--log DIR",
		"--help",
		"Mode Commands:",
		"Service Commands:",
		"Maintenance Commands:",
		"Exit Codes:",
		"69  Required service or runtime is unavailable",
		"74  Output or file I/O failure",
		"78  Configuration is invalid or unavailable",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(got, want) {
			t.Errorf("printHelp() output missing %q, got: %s", want, got)
		}
	}
}

func TestPrintVersionUsesExecutableNameAndBuildMetadata(t *testing.T) {
	originalArgs := os.Args
	os.Args = []string{"/tmp/renamed-server"}
	defer func() { os.Args = originalArgs }()

	originalStdout := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() error = %v", err)
	}
	os.Stdout = writer
	printVersion()
	if err := writer.Close(); err != nil {
		t.Fatalf("writer.Close() error = %v", err)
	}
	os.Stdout = originalStdout

	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("io.ReadAll() error = %v", err)
	}
	for _, expected := range []string{
		"renamed-server " + Version + " (" + CommitID + ")",
		"Built: " + BuildDate,
		"Go: " + runtime.Version(),
		"OS/Arch: " + runtime.GOOS + "/" + runtime.GOARCH,
	} {
		if !strings.Contains(string(output), expected) {
			t.Errorf("version output missing %q: %s", expected, output)
		}
	}
}

func TestRunRequiresLoadedRuntimeConfig(t *testing.T) {
	if err := Run(context.Background(), *config.DefaultConfig()); err == nil || !strings.Contains(err.Error(), "config.Load") {
		t.Fatalf("Run() error = %v, want a config.Load requirement", err)
	}
}

func TestRunServerAndGracefulShutdown(t *testing.T) {
	t.Setenv("SMTP_HOST", "127.0.0.1")
	t.Setenv("SMTP_PORT", "1")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("bind ephemeral test listener: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	root := testutil.TempDir(t)
	configDir, dataDir, cacheDir, logsDir, backupDir := filepath.Join(root, "config"), filepath.Join(root, "data"), filepath.Join(root, "cache"), filepath.Join(root, "logs"), filepath.Join(root, "backup")
	t.Setenv("DATABASE_DIR", filepath.Join(dataDir, "db"))
	cfg := config.DefaultConfig()
	cfg.Server.Port = port
	cfg.Server.Address = "127.0.0.1"
	cfg.Server.Notifications.Email.Enabled = false
	cfg.Server.I2P.Enabled = false
	cfg.Server.GeoIP.Enabled = false
	cfg.Server.Security.Blocklists.Enabled = false
	cfg.Data.Trivy.Enabled = false
	for name, task := range cfg.Server.Scheduler.Tasks {
		task.Enabled = false
		cfg.Server.Scheduler.Tasks[name] = task
	}
	configPath := filepath.Join(configDir, "server.yml")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := config.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	oldArgs, oldFlags := os.Args, flag.CommandLine
	oldEnsureAccount, oldDropPrivileges := ensureServiceAccount, dropServicePrivileges
	ensureServiceAccount = func(name, _ string) (privilege.Identity, error) {
		return privilege.Identity{Name: name, UID: os.Getuid(), GID: os.Getgid()}, nil
	}
	dropServicePrivileges = func(privilege.Identity) error { return nil }
	os.Args = []string{"countries", "--port", port, "--address", "127.0.0.1", "--config", configDir, "--data", dataDir, "--cache", cacheDir, "--log", logsDir, "--backup", backupDir}
	flag.CommandLine = flag.NewFlagSet("countries", flag.ExitOnError)
	t.Cleanup(func() {
		os.Args = oldArgs
		flag.CommandLine = oldFlags
		ensureServiceAccount = oldEnsureAccount
		dropServicePrivileges = oldDropPrivileges
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	appConfig, err := config.Load(os.Args[1:])
	if err != nil {
		t.Fatalf("config.Load(): %v", err)
	}
	appConfig.Version, appConfig.CommitID, appConfig.BuildEpoch = Version, CommitID, BuildEpoch
	appConfig.Listener = listener
	go func() { result <- Run(ctx, appConfig) }()
	client := &http.Client{Timeout: time.Second}
	endpoint := "http://127.0.0.1:" + port + "/server/about"
	deadline := time.Now().Add(30 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		response, err := client.Get(endpoint)
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		select {
		case err := <-result:
			t.Fatalf("app.Run exited before serving: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !ready {
		t.Fatal("server did not become ready within 30 seconds")
	}
	if !paths.IsContainer() {
		pidPath := filepath.Join(dataDir, "countries.pid")
		pidData, err := os.ReadFile(pidPath)
		if err != nil || strings.TrimSpace(string(pidData)) != strconv.Itoa(os.Getpid()) {
			t.Fatalf("server PID file = %q, error = %v", pidData, err)
		}
	}
	cancel()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("app.Run returned error after cancellation: %v", err)
		}
		if !paths.IsContainer() {
			if _, err := os.Stat(filepath.Join(dataDir, "countries.pid")); !os.IsNotExist(err) {
				t.Fatalf("server PID file remains after graceful shutdown: %v", err)
			}
		}
	case <-time.After(15 * time.Second):
		t.Fatal("server did not shut down gracefully")
	}
}

func TestPersistedUpdateCheckStatusFreshnessAndTaskFailure(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	state := &database.UpdateCheckState{
		Channel: "stable", CurrentVersion: "1.2.0", LatestVersion: "1.3.0",
		Available: true, CheckedAt: now.Add(-time.Hour).Unix(),
	}
	if got := formatPersistedUpdateCheckStatus(state, "1.2.0", "success", now); !strings.Contains(got, "Update check: available") {
		t.Fatalf("fresh available status = %q", got)
	}
	if got := formatPersistedUpdateCheckStatus(state, "1.2.0", "failed", now); !strings.Contains(got, "latest scheduled check failed") {
		t.Fatalf("failed latest task status = %q", got)
	}
	if got := formatPersistedUpdateCheckStatus(state, "1.1.0", "success", now); !strings.Contains(got, "Update check: unknown") {
		t.Fatalf("running-version mismatch status = %q", got)
	}
	state.CheckedAt = now.Add(-49 * time.Hour).Unix()
	if got := formatPersistedUpdateCheckStatus(state, "1.2.0", "success", now); !strings.Contains(got, "Update check: unknown") {
		t.Fatalf("stale status = %q", got)
	}
	if got := formatPersistedUpdateCheckStatus(nil, "1.2.0", "failed", now); !strings.Contains(got, "no successful check recorded") || !strings.Contains(got, "latest scheduled check failed") {
		t.Fatalf("missing persisted result status = %q", got)
	}
}

func TestUpdateCommandBranches(t *testing.T) {
	releaseServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `[]`)
	}))
	defer releaseServer.Close()
	previousReleaseURL := updaterReleaseURL
	updaterReleaseURL = releaseServer.URL
	t.Cleanup(func() { updaterReleaseURL = previousReleaseURL })
	cases := []struct {
		name  string
		cmd   string
		args  []string
		check func(*testing.T, *config.Config, string)
	}{
		{name: "check", cmd: "check", check: func(t *testing.T, _ *config.Config, output string) {
			if !strings.Contains(output, "up to date") {
				t.Errorf("check output = %q", output)
			}
		}},
		{name: "install", cmd: "yes", check: func(t *testing.T, _ *config.Config, output string) {
			if !strings.Contains(output, "up to date") {
				t.Errorf("install output = %q", output)
			}
		}},
		{name: "show branch", cmd: "branch", check: func(t *testing.T, cfg *config.Config, output string) {
			if !strings.Contains(output, cfg.Server.Update.Branch) {
				t.Errorf("branch output = %q, want branch %q", output, cfg.Server.Update.Branch)
			}
		}},
		{name: "set branch", cmd: "branch", args: []string{"beta"}, check: func(t *testing.T, cfg *config.Config, output string) {
			if cfg.Server.Update.Branch != "beta" || !strings.Contains(output, "Branch set to: beta") {
				t.Errorf("branch config/output = %q / %q", cfg.Server.Update.Branch, output)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			oldFlags := flag.CommandLine
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			if err := fs.Parse(tc.args); err != nil {
				t.Fatal(err)
			}
			flag.CommandLine = fs
			t.Cleanup(func() { flag.CommandLine = oldFlags })
			cfg := config.DefaultConfig()
			configPath := filepath.Join(testutil.TempDir(t), "server.yml")
			if err := config.Save(configPath, cfg); err != nil {
				t.Fatal(err)
			}
			output := captureOutput(t, func() { _ = handleUpdateCommand(tc.cmd, cfg, configPath) })
			tc.check(t, cfg, output)
			if tc.name == "set branch" {
				loaded, err := config.LoadConfigFromFile(configPath)
				if err != nil || loaded.Server.Update.Branch != "beta" {
					t.Fatalf("saved branch = %q, err = %v", loaded.Server.Update.Branch, err)
				}
			}
		})
	}
}

func TestResolveUpdateInvocation(t *testing.T) {
	for _, test := range []struct {
		value string
		args  []string
		cmd   string
		want  []string
	}{
		{value: "true", cmd: "yes"},
		{value: "true", args: []string{"check"}, cmd: "check"},
		{value: "true", args: []string{"branch", "beta"}, cmd: "branch", want: []string{"beta"}},
		{value: "check", cmd: "check"},
		{value: "branch", args: []string{"devel"}, cmd: "branch", want: []string{"devel"}},
	} {
		gotCommand, gotArgs := resolveUpdateInvocation(test.value, test.args)
		if gotCommand != test.cmd || strings.Join(gotArgs, " ") != strings.Join(test.want, " ") {
			t.Errorf("resolveUpdateInvocation(%q, %v) = (%q, %v), want (%q, %v)", test.value, test.args, gotCommand, gotArgs, test.cmd, test.want)
		}
	}
}

func TestRequestWindowsUpdateRestartPropagatesFailure(t *testing.T) {
	restartErr := errors.New("service did not start")
	err := requestWindowsUpdateRestart("v2.0.0", func() error { return restartErr })
	if !errors.Is(err, restartErr) || !strings.Contains(err.Error(), "v2.0.0") {
		t.Fatalf("requestWindowsUpdateRestart() error = %v, want wrapped restart failure", err)
	}
	if err := requestWindowsUpdateRestart("v2.0.0", func() error { return nil }); err != nil {
		t.Fatalf("requestWindowsUpdateRestart() success error = %v", err)
	}
}

func TestWindowsUpdateServiceMarkerUsesServiceACLForUnelevatedService(t *testing.T) {
	if got := windowsUpdateServiceName(true); got != projectName {
		t.Fatalf("windowsUpdateServiceName(service ACL required) = %q, want %q", got, projectName)
	}
	if got := windowsUpdateServiceName(false); got != "" {
		t.Fatalf("windowsUpdateServiceName(per-user install) = %q, want empty", got)
	}
}

func TestConfiguredConnectionTLSFilesUsesConfigSSLDirectory(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.Database.SSLCa = "shared-ca.pem"
	cfg.Server.Database.SSLCert = "/etc/countries/client.pem"
	cfg.Server.Cache.TLSCA = "shared-ca.pem"
	cfg.Server.Cache.TLSKey = "cache-client.key"

	got := configuredConnectionTLSFiles("/etc/countries", cfg)
	want := map[string]string{
		"connection-tls/db-ssl-ca":     filepath.Join("/etc/countries", "ssl", "shared-ca.pem"),
		"connection-tls/db-ssl-cert":   "/etc/countries/client.pem",
		"connection-tls/cache-tls-ca":  filepath.Join("/etc/countries", "ssl", "shared-ca.pem"),
		"connection-tls/cache-tls-key": filepath.Join("/etc/countries", "ssl", "cache-client.key"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("configuredConnectionTLSFiles() = %v, want %v", got, want)
	}
	destinations := configuredConnectionTLSDestinations("/etc/countries", cfg)
	if !reflect.DeepEqual(destinations, want) {
		t.Fatalf("configuredConnectionTLSDestinations() = %v", destinations)
	}
}

func TestConfiguredExternalTLSFilesUsesConfiguredValues(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.SSL.Cert = "/external/fullchain.pem"
	cfg.Server.SSL.Key = "/external/privkey.pem"
	got := configuredExternalTLSFiles(cfg)
	if got["ssl.cert"] != cfg.Server.SSL.Cert || got["ssl.key"] != cfg.Server.SSL.Key || len(got) != 2 {
		t.Fatalf("configuredExternalTLSFiles() = %v", got)
	}
	if got := configuredExternalTLSFiles(nil); got != nil {
		t.Fatalf("configuredExternalTLSFiles(nil) = %v, want nil", got)
	}
}

func TestServiceCommandExitCode(t *testing.T) {
	if got := serviceCommandExitCode(service.ErrManagerUnavailable); got != 69 {
		t.Fatalf("service manager unavailable exit code = %d, want 69", got)
	}
	if got := serviceCommandExitCode(errors.New("service operation failed")); got != 1 {
		t.Fatalf("service error exit code = %d, want 1", got)
	}
	if got := serviceCommandExitCode(nil); got != 0 {
		t.Fatalf("nil service error exit code = %d, want 0", got)
	}
}

func TestResolveRuntimeModePriority(t *testing.T) {
	for _, test := range []struct {
		cli, env, configured, want string
	}{
		{cli: "debug", env: "development", configured: "production", want: "debug"},
		{env: "development", configured: "production", want: "development"},
		{configured: "development", want: "development"},
		{want: ""},
	} {
		if got := resolveRuntimeMode(test.cli, test.env, test.configured); got != test.want {
			t.Errorf("resolveRuntimeMode(%q, %q, %q) = %q, want %q", test.cli, test.env, test.configured, got, test.want)
		}
	}
}

func TestDetectSMTPUsesBoundedProbeTimeout(t *testing.T) {
	var probes []notifications.SMTPConfig
	host, port, ok := detectSMTPWithCheck(config.SMTPConfig{TLS: "auto"}, "localhost", func(probe notifications.SMTPConfig) error {
		probes = append(probes, probe)
		if probe.Host == "127.0.0.1" && probe.Port == 587 {
			return nil
		}
		return errors.New("SMTP endpoint unavailable")
	})
	if !ok || host != "127.0.0.1" || port != 587 {
		t.Fatalf("detectSMTPWithCheck() = (%q, %d, %t), want (127.0.0.1, 587, true)", host, port, ok)
	}
	if len(probes) != 3 {
		t.Fatalf("SMTP probe count = %d, want 3", len(probes))
	}
	for index, probe := range probes {
		if probe.Timeout != smtpAutodetectTimeout {
			t.Errorf("SMTP probe %d timeout = %s, want %s", index, probe.Timeout, smtpAutodetectTimeout)
		}
	}
}

func TestUpdateSchedulerConfiguration(t *testing.T) {
	scheduler := backgroundscheduler.NewWithOptions(backgroundscheduler.Options{Timezone: "UTC", CatchUpWindow: time.Hour})
	if err := scheduler.Register(backgroundscheduler.Task{ID: "healthcheck_self", Name: "health check", Schedule: "@daily", Enabled: true, Func: func(context.Context) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig().Server.Scheduler
	cfg.Timezone = "Europe/Paris"
	cfg.CatchUpWindow = "2h"
	cfg.Tasks["healthcheck_self"] = config.SchedulerTaskConfig{Enabled: false, Schedule: "@hourly", RetryOnFail: true, RetryDelay: "3m"}
	if err := updateSchedulerConfiguration(scheduler, cfg); err != nil {
		t.Fatalf("updateSchedulerConfiguration() error = %v", err)
	}
	got := scheduler.GetTasks()[0]
	if got.Enabled || got.Schedule != "@hourly" || !got.RetryOnFail || got.RetryDelay != 3*time.Minute || got.Timeout != 30*time.Minute {
		t.Fatalf("reloaded scheduler task = %+v", got)
	}
	if err := updateSchedulerConfiguration(scheduler, config.SchedulerConfig{Timezone: "invalid", CatchUpWindow: "2h"}); err == nil {
		t.Fatal("updateSchedulerConfiguration() accepted an invalid timezone")
	}
}

func TestSelfHealthProbeUsesLoopbackBaseURLAndAcceptsMaintenance(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/prefix"+api.APIPath("server/healthz") {
			t.Errorf("health probe path = %q", r.URL.Path)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	_, port, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	if err := runSelfHealthProbe(context.Background(), "0.0.0.0", port, "", "/prefix"); err != nil {
		t.Fatalf("runSelfHealthProbe() error = %v", err)
	}
}
