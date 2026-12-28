package app

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/apimgr/countries/src/auditlog"
	"github.com/apimgr/countries/src/backup"
	"github.com/apimgr/countries/src/common/api"
	"github.com/apimgr/countries/src/common/i18n"
	"github.com/apimgr/countries/src/common/logbuffer"
	"github.com/apimgr/countries/src/common/network"
	"github.com/apimgr/countries/src/config"
	"github.com/apimgr/countries/src/countries"
	"github.com/apimgr/countries/src/data"
	"github.com/apimgr/countries/src/database"
	"github.com/apimgr/countries/src/geoip"
	appLogging "github.com/apimgr/countries/src/logging"
	appmode "github.com/apimgr/countries/src/mode"
	"github.com/apimgr/countries/src/notifications"
	"github.com/apimgr/countries/src/overlay"
	"github.com/apimgr/countries/src/paths"
	"github.com/apimgr/countries/src/pidfile"
	"github.com/apimgr/countries/src/privilege"
	backgroundscheduler "github.com/apimgr/countries/src/scheduler"
	"github.com/apimgr/countries/src/securitydata"
	"github.com/apimgr/countries/src/server"
	"github.com/apimgr/countries/src/server/banner"
	"github.com/apimgr/countries/src/service"
	"github.com/apimgr/countries/src/ssl"
	"github.com/apimgr/countries/src/updater"
	"github.com/shirou/gopsutil/v3/disk"
	"golang.org/x/term"
	"gopkg.in/yaml.v3"
)

var (
	unresolvedFQDNWarning     sync.Once
	torAddressLogged          sync.Once
	errUpdateStaged           = errors.New("update downloaded and staged; restart with elevated privileges to apply it")
	auditMirrorDB             *sql.DB
	schedulerMaintenanceRunID string
	schedulerFailureMu        sync.Mutex
	schedulerFailureState     = make(map[string]scheduledFailureState)
)

type scheduledFailureState struct {
	count        int
	lastNotified time.Time
}

var (
	Version      = "devel"
	CommitID     = "N/A"
	BuildDate    = "N/A"
	BuildEpoch   = "0"
	OfficialSite = ""
)

func buildEpoch() int64 {
	n, err := strconv.ParseInt(BuildEpoch, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func init() {
	if epoch := buildEpoch(); epoch > 0 {
		BuildDate = time.Unix(epoch, 0).UTC().Format("2006-01-02T15:04:05Z")
	}
}

const projectName = "countries"

func selectServerLanguage(flagValue, configValue string) string {
	for _, value := range []string{flagValue, configValue} {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" || value == "auto" {
			continue
		}
		if i18n.IsSupported(value) {
			return value
		}
		return "en"
	}
	for _, name := range []string{"LC_ALL", "LANG"} {
		value := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
		value = strings.SplitN(strings.SplitN(value, ".", 2)[0], "_", 2)[0]
		if value == "" {
			continue
		}
		if i18n.IsSupported(value) {
			return value
		}
		return "en"
	}
	return "en"
}

func localDatabasePath(cfg *config.Config, dataDir string) string {
	if isRemoteDatabase(cfg.Server.Database.Driver, cfg.Server.Database.URL) {
		return filepath.Join(paths.GetDatabaseDir(dataDir), "server.db")
	}
	databasePath := strings.ReplaceAll(cfg.Server.Database.URL, "{data_dir}", dataDir)
	if cfg.Server.Database.URL == "" || cfg.Server.Database.URL == "{data_dir}/db/server.db" {
		return filepath.Join(paths.GetDatabaseDir(dataDir), "server.db")
	}
	return databasePath
}

func isRemoteDatabase(driver, connectionURL string) bool {
	driver = strings.ToLower(strings.TrimSpace(driver))
	urlScheme := strings.ToLower(strings.SplitN(connectionURL, "://", 2)[0])
	return driver == "libsql" || driver == "turso" || urlScheme == "libsql" || urlScheme == "https" || urlScheme == "http"
}

var updaterReleaseURL = "https://api.github.com/repos/apimgr/countries/releases?per_page=100"

func runWithContext(serviceContext context.Context, startupConfig config.Config) int {
	if preScanCommandHelp(os.Args[1:]) {
		return 0
	}
	logbuffer.Install()
	log.SetFlags(0)
	var logManager *appLogging.Manager
	defer func() {
		if logManager != nil {
			_ = logManager.Close()
		}
		log.SetOutput(logbuffer.Writer{Buffer: logbuffer.Default(), Output: os.Stderr})
	}()
	setLogOutput := func(manager *appLogging.Manager) {
		log.SetFlags(0)
		log.SetOutput(logbuffer.Writer{Buffer: logbuffer.Default(), Output: io.MultiWriter(os.Stderr, manager)})
	}
	startedElevated := privilege.IsElevated()
	configDir, dataDir, logsDir := paths.GetDefaultDirs(projectName)
	cacheDir := paths.GetCacheDir(projectName)
	backupDirResolved := paths.GetBackupDir(projectName)
	backupDirExplicit := false

	if !strings.EqualFold(strings.TrimSpace(*color), "auto") {
		if _, err := config.ParseBool(*color, false); err != nil {
			fmt.Fprintf(os.Stderr, "invalid --color value %q; choose auto, on, or off\n", *color)
			os.Exit(2)
		}
	}
	if *debug {
		if err := os.Setenv("DEBUG", "1"); err != nil {
			fmt.Fprintf(os.Stderr, "failed to enable debug logging: %v\n", err)
			os.Exit(1)
		}
	}

	if *help {
		printHelp()
		os.Exit(0)
	}

	if *version {
		printVersion()
		os.Exit(0)
	}
	if *shellCmd != "" {
		args := flag.Args()
		shell := ""
		if len(args) > 0 {
			shell = args[0]
		}
		if err := runServerShell(*shellCmd, shell); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		return 0
	}

	if *configDirFlag != "" {
		configDir = *configDirFlag
	}
	if *dataDirFlag != "" {
		dataDir = *dataDirFlag
	}
	if *cacheDirFlag != "" {
		cacheDir = *cacheDirFlag
	}
	if *logsDirFlag != "" {
		logsDir = *logsDirFlag
	}
	if *backupDirFlag != "" {
		backupDirResolved = *backupDirFlag
	}

	if envConfig := os.Getenv("CONFIG_DIR"); envConfig != "" && *configDirFlag == "" {
		configDir = envConfig
	}
	if envData := os.Getenv("DATA_DIR"); envData != "" && *dataDirFlag == "" {
		dataDir = envData
	}
	if envCache := os.Getenv("CACHE_DIR"); envCache != "" && *cacheDirFlag == "" {
		cacheDir = envCache
	}
	if envLogs := os.Getenv("LOG_DIR"); envLogs != "" && *logsDirFlag == "" {
		logsDir = envLogs
	}
	safeConfigDir, err := paths.SafeDirPath(configDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid configuration directory: %v\n", err)
		return 78
	}
	configDir = safeConfigDir
	startupSettings := config.PeekStartupSettings(filepath.Join(configDir, "server.yml"))
	backupDirResolved, backupDirExplicit = resolveBackupDirectory(*backupDirFlag, os.Getenv("BACKUP_DIR"), startupSettings.BackupDir, backupDirResolved)
	for _, directory := range []*string{&configDir, &dataDir, &cacheDir, &logsDir, &backupDirResolved} {
		safe, err := paths.SafeDirPath(*directory)
		if err != nil {
			fmt.Fprintf(os.Stderr, "invalid directory path: %v\n", err)
			return 78
		}
		*directory = safe
	}
	configPath := filepath.Join(configDir, "server.yml")
	backupDirResolved, err = backup.ResolvePrimaryBackupDir(dataDir, backupDirResolved, backupDirExplicit)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to resolve backup directory: %v\n", err)
		return 78
	}
	backupDirResolved, err = paths.SafeDirPath(backupDirResolved)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid resolved backup directory: %v\n", err)
		return 78
	}
	if *serviceCmd == "--install" && startedElevated && runtime.GOOS != "windows" {
		databaseDir := paths.GetDatabaseDir(dataDir)
		if err := paths.EnsureDirs(configDir, dataDir, logsDir, cacheDir, backupDirResolved, databaseDir, filepath.Join(configDir, "ssl")); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to prepare service directories: %v\n", err)
			os.Exit(1)
		}
		identity, err := ensureServiceAccount(projectName, dataDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to prepare service account: %v\n", err)
			os.Exit(1)
		}
		if identity.Created || identity.GroupCreated {
			if err := service.RecordServiceAccount(identity, projectName); err != nil {
				fmt.Fprintf(os.Stderr, "Failed to record service account: %v\n", err)
				os.Exit(1)
			}
		}
		if err := chownServicePaths(identity, configDir, dataDir, logsDir, cacheDir, backupDirResolved, databaseDir); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to secure service directories: %v\n", err)
			os.Exit(1)
		}
	}
	if *serviceCmd != "" {
		if maybeEscalateSystemService(*serviceCmd, startedElevated) {
			return 0
		}
		handleServiceCommand(*serviceCmd, configDir, startupConfig.Lang, dataDir, cacheDir, logsDir, backupDirResolved)
		return 0
	}
	if *maintenanceCmd != "" {
		maintenanceArgs := flag.Args()
		if strings.EqualFold(*maintenanceCmd, "scheduler") && len(maintenanceArgs) > 0 && strings.EqualFold(maintenanceArgs[0], "run") {
			if len(maintenanceArgs) != 2 || !validMaintenanceSchedulerID(maintenanceArgs[1]) {
				fmt.Fprintln(os.Stderr, "Usage: countries --maintenance scheduler run TASK_ID")
				return 2
			}
			if err := authorizeMaintenance(&startupConfig, privilege.IsElevated()); err != nil {
				fmt.Fprintf(os.Stderr, "Scheduler maintenance authorization failed: %v\n", err)
				return 1
			}
			taskConfig, exists := startupConfig.Server.Scheduler.Tasks[maintenanceArgs[1]]
			if !exists {
				fmt.Fprintf(os.Stderr, "Scheduler task %q is not configured\n", maintenanceArgs[1])
				return 1
			}
			if !taskConfig.Enabled {
				fmt.Fprintf(os.Stderr, "Scheduler task %q is disabled\n", maintenanceArgs[1])
				return 1
			}
			schedulerMaintenanceRunID = maintenanceArgs[1]
			defer func() { schedulerMaintenanceRunID = "" }()
		} else {
			handleMaintenanceCommand(*maintenanceCmd, configDir, dataDir, logsDir, configPath, startupConfig.Command, cacheDir, backupDirResolved, backupDirExplicit)
			return 0
		}
	}
	if args := flag.Args(); len(args) > 0 && args[0] == "email" {
		if err := runEmailCommand(args[1:], &startupConfig, configPath, configDir); err != nil {
			fmt.Fprintf(os.Stderr, "Email command failed: %v\n", err)
			os.Exit(1)
		}
		return 0
	}
	if updateCmd.set {
		cfg := &startupConfig
		if err := appmode.Initialize(resolveRuntimeMode(*modeFlag, os.Getenv("MODE"), cfg.Server.Mode)); err != nil {
			fmt.Fprintf(os.Stderr, "Invalid application mode: %v\n", err)
			os.Exit(78)
		}
		command, args := resolveUpdateInvocation(updateCmd.value, flag.Args())
		if err := handleUpdateCommandWithArgsElevation(command, cfg, args, startedElevated, dataDir, configPath); err != nil {
			log.Printf("Update command failed: %v", err)
			if errors.Is(err, errUpdateStaged) {
				return 75
			}
			os.Exit(1)
		}
		return 0
	}
	if *status {
		settings := config.PeekStartupSettings(configPath)
		checkPort := resolveServerPort(*port, os.Getenv("PORT"), settings.Port)
		updateStatus, statusErr := persistedUpdateCheckStatus(context.Background(), &startupConfig, dataDir, Version, time.Now().UTC())
		if statusErr != nil {
			updateStatus = "Update check: unknown (stored result unavailable)"
		}
		fmt.Println(updateStatus)
		var serviceErr error
		if runtime.GOOS == "windows" {
			serviceErr = service.WindowsServiceStatus()
		}
		healthErr := checkHealth(checkPort)
		if serviceErr != nil || healthErr != nil {
			if serviceErr != nil {
				fmt.Fprintf(os.Stderr, "Windows service status failed: %v\n", serviceErr)
			}
			if healthErr != nil {
				fmt.Fprintf(os.Stderr, "Health check failed: %v\n", healthErr)
			}
			os.Exit(1)
		}
		fmt.Println("OK")
		return 0
	}
	var serviceIdentity *privilege.Identity
	if startedElevated && runtime.GOOS != "windows" {
		identity, accountErr := ensureServiceAccount(projectName, dataDir)
		if accountErr != nil {
			log.Fatalf("Failed to prepare service account: %v", accountErr)
		}
		serviceIdentity = &identity
	}
	pendingUpdateAttempt := false
	pendingUpdatePreviousVersion := ""
	if runtime.GOOS != "windows" {
		recordUID := updater.EffectiveUID()
		markerUID := recordUID
		if startedElevated {
			recordUID = 0
			if serviceIdentity != nil {
				markerUID = serviceIdentity.UID
			}
		}
		if executable, executableErr := os.Executable(); executableErr != nil {
			log.Fatalf("Failed to resolve executable during update recovery: %v", executableErr)
		} else {
			recordUpdate := func(event, result string, details map[string]any) {
				severity := "warn"
				if result == "failure" {
					severity = "error"
				}
				recordUpdateAudit(logsDir, event, severity, result, details)
			}
			attempt, previousVersion, markerErr := updater.PendingUpdateAttempt(dataDir, executable, Version, recordUID)
			if markerErr != nil {
				log.Fatalf("Failed to validate update attempt: %v", markerErr)
			}
			if !attempt {
				attempt, previousVersion, markerErr = updater.ConsumeServiceAttemptAs(dataDir, executable, Version, recordUID, markerUID, "")
				if markerErr != nil {
					log.Fatalf("Failed to consume update attempt: %v", markerErr)
				}
			}
			if !attempt {
				var rolledBack bool
				attempt, rolledBack, previousVersion, markerErr = updater.RecoverPendingUpdate(dataDir, executable, Version, recordUID, markerUID, recordUpdate)
				if markerErr != nil {
					log.Fatalf("Failed to recover pending update: %v", markerErr)
				}
				if rolledBack {
					if restartErr := updater.RestartSelf(); restartErr != nil {
						log.Fatalf("Failed to restart after update rollback: %v", restartErr)
					}
				}
			}
			pendingUpdateAttempt = attempt
			pendingUpdatePreviousVersion = previousVersion
			if pendingUpdateAttempt {
				updater.StartUpdateReadinessWatchdog(serviceContext, dataDir, Version)
			}
		}
	} else {
		if executable, executableErr := os.Executable(); executableErr != nil {
			log.Fatalf("Failed to resolve executable during Windows update handoff: %v", executableErr)
		} else if attempt, _, handoffErr := updater.ConsumeServiceAttemptAs(dataDir, executable, Version, -1, -1, windowsUpdateServiceName(startedElevated || service.IsWindowsService())); handoffErr != nil {
			log.Fatalf("Failed to consume Windows update handoff: %v", handoffErr)
		} else if attempt {
			pendingUpdateAttempt = true
			updater.StartUpdateReadinessWatchdog(serviceContext, dataDir, Version)
		}
	}
	var startupUpdateErr error
	if startedElevated && runtime.GOOS != "windows" {
		if executable, executableErr := os.Executable(); executableErr != nil {
			startupUpdateErr = fmt.Errorf("resolve executable for staged update: %w", executableErr)
		} else if stagedVersion, stagedErr := updater.StagedVersionAs(dataDir, serviceIdentity.UID); stagedErr == nil {
			checksumCtx, checksumCancel := context.WithTimeout(context.Background(), 15*time.Second)
			orderingErr := updater.ValidateStagedVersionOrdering(checksumCtx, nil, updaterReleaseURL, startupConfig.Server.Update.Branch, stagedVersion, Version, buildEpoch())
			var checksum string
			checksumErr := orderingErr
			if checksumErr == nil {
				checksum, checksumErr = updater.ReleaseChecksum(checksumCtx, nil, updaterReleaseURL, stagedVersion, updater.BinaryName(projectName, ""))
			}
			checksumCancel()
			if checksumErr != nil {
				startupUpdateErr = updater.DiscardStaged(dataDir, fmt.Errorf("verify staged update against official release: %w", checksumErr))
			} else if applied, applyErr := updater.ApplyStagedVerifiedOrderedAs(dataDir, executable, Version, buildEpoch(), checksum, serviceIdentity.UID); applyErr != nil {
				startupUpdateErr = applyErr
			} else if applied {
				if restartErr := updater.RestartSelfForUpdate(stagedVersion); restartErr != nil {
					startupUpdateErr = fmt.Errorf("restart after applying staged update: %w", restartErr)
				}
			}
		} else if !errors.Is(stagedErr, os.ErrNotExist) {
			startupUpdateErr = updater.DiscardStaged(dataDir, stagedErr)
		}
	}

	databaseDir := paths.GetDatabaseDir(dataDir)
	yamlDirectory := filepath.Join(configDir, "server.d")
	sslDirectory := filepath.Join(configDir, "ssl")
	if err := service.EnforcePrivateACL(startedElevated || service.IsWindowsService(), configDir, dataDir); err != nil {
		log.Fatalf("Failed to secure private configuration and data paths: %v", err)
	}
	if err := paths.EnsureDirs(configDir, dataDir, logsDir, cacheDir, filepath.Join(cacheDir, "tmp"), backupDirResolved, databaseDir, yamlDirectory, sslDirectory); err != nil {
		log.Fatalf("Failed to create directories: %v", err)
	}
	defaultLogging := config.DefaultConfig().Server.Logging
	if manager, err := appLogging.Open(logsDir, defaultLogging, "production"); err != nil {
		log.Printf("WARN: could not initialize application log files: %v", err)
	} else {
		logManager = manager
		setLogOutput(logManager)
	}
	if startedElevated && paths.IsContainer() && filepath.Clean(configDir) == filepath.Join("/config", projectName) {
		configParent := filepath.Dir(configDir)
		if err := os.Chown(configParent, 0, 0); err != nil {
			log.Fatalf("Failed to secure container configuration directory: %v", err)
		}
		if err := os.Chmod(configParent, 0o755); err != nil {
			log.Fatalf("Failed to set container configuration directory permissions: %v", err)
		}
	}
	if serviceIdentity != nil && (serviceIdentity.Created || serviceIdentity.GroupCreated) {
		if err := service.RecordServiceAccount(*serviceIdentity, projectName); err != nil {
			log.Fatalf("Failed to record service account ownership: %v", err)
		}
	}
	if err := paths.EnsurePrivateTree(sslDirectory); err != nil {
		log.Fatalf("Failed to secure SSL directory: %v", err)
	}
	if serviceIdentity != nil {
		if err := chownServicePaths(*serviceIdentity, configDir, dataDir, logsDir, cacheDir, backupDirResolved, databaseDir); err != nil {
			log.Fatalf("Failed to set service directory ownership: %v", err)
		}
	}
	if err := config.PrepareStartupConfig(configPath); err != nil {
		log.Fatalf("Failed to prepare startup configuration permissions: %v", err)
	}
	startupSettings = config.PeekStartupSettings(configPath)
	pidFilePath := *pidFileFlag
	if pidFilePath == "" {
		pidFilePath = paths.GetPIDFilePath(projectName, dataDir, startedElevated)
	}
	if schedulerMaintenanceRunID == "" && startupSettings.PIDFile && !paths.IsContainer() && runtime.GOOS != "windows" && pidFilePath != "" && *pidFileFlag == "" {
		if err := os.MkdirAll(filepath.Dir(pidFilePath), 0o755); err != nil {
			log.Fatalf("Failed to create PID directory: %v", err)
		}
		if startedElevated {
			if err := os.Chmod(filepath.Dir(pidFilePath), 0o755); err != nil {
				log.Fatalf("Failed to set PID directory permissions: %v", err)
			}
		}
		if serviceIdentity != nil {
			if err := os.Chown(filepath.Dir(pidFilePath), serviceIdentity.UID, serviceIdentity.GID); err != nil {
				log.Fatalf("Failed to set PID directory ownership: %v", err)
			}
		}
	}
	generatedInitialPort := strings.TrimSpace(*port) == "" && strings.TrimSpace(os.Getenv("PORT")) == "" && strings.TrimSpace(startupSettings.Port) == ""
	if generatedInitialPort {
		initialPort, portErr := config.SelectInitialServerPort(os.Getenv("PORT"))
		if portErr != nil {
			log.Fatalf("Failed to select initial server port: %v", portErr)
		}
		startupSettings.Port = initialPort
	}
	serverPort := resolveServerPort(*port, os.Getenv("PORT"), startupSettings.Port)
	_, _, portErr := resolveServerListeners(serverPort, false)
	invalidConfiguredPort := portErr != nil && strings.TrimSpace(*port) == "" && strings.TrimSpace(os.Getenv("PORT")) == ""
	if portErr != nil {
		fallbackPort, fallbackErr := config.SelectInitialServerPort("")
		if fallbackErr != nil {
			log.Fatalf("Failed to select a replacement server port: %v", fallbackErr)
		}
		log.Printf("WARN: invalid server port %q; using %s", serverPort, fallbackPort)
		serverPort = fallbackPort
	}
	serverAddress := resolveServerAddress(*address, os.Getenv("LISTEN"), startupSettings.Address)
	serverAddress, addressFallback, addressErr := fallbackIPv4ListenerAddress(serverAddress)
	if addressErr != nil {
		log.Fatalf("Failed to check dual-stack listener support: %v", addressErr)
	}
	if addressFallback {
		log.Printf("IPv6 is unavailable; falling back to IPv4 listener 0.0.0.0")
	}
	if schedulerMaintenanceRunID == "" {
		if parent, daemonErr := startDaemonIfRequested(*daemon, startupSettings.Daemonize, false); daemonErr != nil {
			log.Fatalf("Failed to daemonize: %v", daemonErr)
		} else if parent {
			return 0
		}
	}

	httpPort, httpsPort, listenerErr := resolveServerListeners(serverPort, false)
	if listenerErr != nil {
		log.Fatalf("Invalid server port configuration: %v", listenerErr)
	}
	httpAddr, httpsAddr := listenerAddress(serverAddress, httpPort), listenerAddress(serverAddress, httpsPort)
	listenerAddresses := []string{httpAddr, httpsAddr}
	if serviceIdentity == nil && schedulerMaintenanceRunID == "" {
		if err := rejectUnprivilegedPortUse(listenerAddresses...); err != nil {
			log.Fatal(err)
		}
	}

	var preboundListeners map[string]net.Listener
	if serviceIdentity != nil && schedulerMaintenanceRunID == "" {
		preboundListeners, err = bindPrivilegedListeners(listenerAddresses...)
		if err != nil {
			log.Fatalf("Failed to bind privileged listeners: %v", err)
		}
		if err := dropServicePrivileges(*serviceIdentity); err != nil {
			closeListeners(preboundListeners)
			log.Fatalf("Failed to drop service privileges: %v", err)
		}
	} else if serviceIdentity == nil && schedulerMaintenanceRunID == "" {
		if err := rejectUnprivilegedPortUse(listenerAddresses...); err != nil {
			log.Fatal(err)
		}
	}
	if schedulerMaintenanceRunID == "" && startupSettings.PIDFile && !paths.IsContainer() && runtime.GOOS != "windows" {
		pidMode := os.FileMode(0o600)
		if startedElevated {
			pidMode = 0o644
		}
		if err := pidfile.Acquire(pidFilePath, pidMode); err != nil {
			log.Fatalf("Failed to acquire server PID file: %v", err)
		}
		defer func() {
			if err := pidfile.Remove(pidFilePath); err != nil {
				log.Printf("Could not remove server PID file: %v", err)
			}
		}()
	}

	cfg := &startupConfig
	cfg.Listener = startupConfig.Listener
	cfg.Lang = selectServerLanguage(*langFlag, cfg.Lang)
	if (generatedInitialPort && cfg.Server.Port != serverPort) || invalidConfiguredPort {
		cfg.Server.Port = serverPort
		if err := config.SaveNodeConfiguration(configPath, cfg); err != nil {
			log.Fatalf("Failed to save selected server port: %v", err)
		}
	}
	if err := appmode.Initialize(resolveRuntimeMode(*modeFlag, os.Getenv("MODE"), cfg.Server.Mode)); err != nil {
		fmt.Fprintf(os.Stderr, "Invalid application mode: %v\n", err)
		os.Exit(78)
	}
	if manager, err := appLogging.Open(logsDir, cfg.Server.Logging, string(appmode.Get())); err != nil {
		log.Printf("WARN: could not apply configured log files; keeping defaults: %v", err)
	} else {
		if logManager != nil {
			_ = logManager.Close()
		}
		logManager = manager
		setLogOutput(logManager)
	}
	auditConfig := cfg.Server.Logging.Audit
	auditOptions := auditlog.Options{
		Enabled: auditConfig.Enabled, SystemMode: startedElevated || service.IsWindowsService(), Group: auditConfig.Group, Filename: auditConfig.Filename, Format: auditConfig.Format,
		Rotate: auditConfig.Rotate, Keep: auditConfig.Keep, Compress: auditConfig.Compress,
		IncludeUserAgent: auditConfig.IncludeUserAgent,
		Events: auditlog.EventCategories{
			Configuration: auditConfig.Events.Configuration, Security: auditConfig.Events.Security,
			Backup: auditConfig.Events.Backup, Server: auditConfig.Events.Server,
			TokenUsage: auditConfig.TokenUsage,
		},
	}
	if err := auditlog.Configure(logsDir, auditOptions); err != nil {
		log.Printf("WARN: invalid audit logging configuration; using defaults: %v", err)
		fallbackOptions := auditlog.DefaultOptions()
		fallbackOptions.SystemMode = auditOptions.SystemMode
		auditOptions = fallbackOptions
		if fallbackErr := auditlog.Configure(logsDir, fallbackOptions); fallbackErr != nil {
			log.Printf("ERROR: could not configure audit logging: %v", fallbackErr)
		}
	}
	var previousMaintenance auditlog.MaintenanceAuditState
	if auditOptions.Enabled && auditOptions.Events.Server {
		var maintenanceStateErr error
		previousMaintenance, maintenanceStateErr = auditlog.ReadMaintenanceState(filepath.Join(logsDir, auditOptions.Filename))
		if maintenanceStateErr != nil {
			log.Printf("WARN: could not verify previous maintenance state from audit log: %v", maintenanceStateErr)
			previousMaintenance = auditlog.MaintenanceAuditState{}
		}
	}
	if debugFlagSet {
		appmode.SetDebugEnabled(*debug)
	} else if debugValue, set := os.LookupEnv("DEBUG"); set && debugValue != "" {
		appmode.SetDebugEnabled(config.ParseBoolOrDefault("DEBUG", debugValue, appmode.DebugEnabled()))
	}
	if appmode.DebugEnabled() {
		runtime.SetBlockProfileRate(cfg.Server.Debug.BlockProfileRate)
		runtime.SetMutexProfileFraction(cfg.Server.Debug.MutexProfileFraction)
	} else {
		runtime.SetBlockProfileRate(0)
		runtime.SetMutexProfileFraction(0)
	}
	database.SetDebugQueryLogging(cfg.Server.Debug.LogQueries)
	sslEnabled := cfg.Server.SSL.Enabled || cfg.Server.SSL.LetsEncrypt.Enabled
	httpPort, httpsPort, listenerErr = resolveServerListeners(serverPort, sslEnabled)
	if listenerErr != nil {
		log.Fatalf("Invalid server port configuration: %v", listenerErr)
	}
	httpAddr, httpsAddr = listenerAddress(serverAddress, httpPort), listenerAddress(serverAddress, httpsPort)
	if cfg.Listener != nil {
		if cfg.Listener.Addr().String() != httpAddr {
			_ = cfg.Listener.Close()
			log.Fatalf("provided listener address %q does not match configured HTTP address %q", cfg.Listener.Addr(), httpAddr)
		}
		if preboundListeners == nil {
			preboundListeners = make(map[string]net.Listener)
		}
		if preboundListeners[httpAddr] != nil {
			_ = cfg.Listener.Close()
			log.Fatalf("multiple listeners were provided for HTTP address %q", httpAddr)
		}
		preboundListeners[httpAddr] = cfg.Listener
	}
	challengeType := strings.ToLower(strings.TrimSpace(cfg.Server.SSL.LetsEncrypt.Challenge))
	if challengeType == "" {
		challengeType = "http-01"
	}
	challengeType = normalizeSSLChallenge(challengeType)
	if cfg.Server.SSL.LetsEncrypt.Enabled && challengeType == "http-01" && httpsPort == "80" {
		log.Fatal("HTTP-01 requires port 80 for HTTP challenges, but the configured HTTPS listener occupies it; use DNS-01 or TLS-ALPN-01")
	}
	if cfg.Server.SSL.LetsEncrypt.Enabled && challengeType == "tls-alpn-01" && httpPort == "443" {
		log.Fatal("TLS-ALPN-01 requires port 443 for HTTPS challenges, but the configured HTTP listener occupies it; use DNS-01 or HTTP-01")
	}
	sslManager := newSSLManager(cfg, configDir, httpsPort != "")
	if validationErr := sslManager.Validate(); validationErr != nil {
		log.Fatalf("Invalid SSL configuration: %v", validationErr)
	}

	data, err := data.ReadFile("countries.json")
	if err != nil {
		log.Fatalf("Failed to read embedded country data: %v", err)
	}

	countriesService, err := countries.NewService(data)
	if err != nil {
		log.Fatalf("Failed to initialize countries service: %v", err)
	}

	log.Printf("Loaded %d countries", countriesService.Count())

	server.Version = Version
	server.Commit = CommitID
	server.BuildDate = BuildDate
	startupServer := server.New(countriesService, cfg, serverAddress, serverPort, Version, BuildDate, CommitID)
	startupServer.SetStartupMaintenance(true)
	serverDone := make(chan error, 1)
	stopListener := func() {}
	startupAddress := httpAddr
	if startupAddress == "" {
		startupAddress = httpsAddr
	}
	if schedulerMaintenanceRunID == "" {
		listenerCtx, cancelListener := context.WithCancel(serviceContext)
		stopListener = cancelListener
		defer stopListener()
		go func() {
			serverDone <- startupServer.RunListenersWithPrebound(listenerCtx, httpAddr, httpsAddr, sslManager, sslDomains(cfg), preboundListeners)
		}()
		if ready, listenerErr := waitForListener(serviceContext, startupAddress, serverDone); !ready {
			if serviceContext.Err() != nil {
				return 0
			}
			if listenerErr != nil {
				log.Printf("Could not start maintenance listener: %v", listenerErr)
			}
			return 70
		}
	}
	emailManager, emailErr := prepareNotificationManager(cfg, configPath, configDir)
	if emailErr != nil {
		log.Printf("SMTP connection failed; email notifications disabled until next startup: %v", emailErr)
	}
	rollbackMarkerUID := updater.EffectiveUID()
	if serviceIdentity != nil {
		rollbackMarkerUID = serviceIdentity.UID
	}
	rollbackServiceName := ""
	if runtime.GOOS == "windows" && service.IsWindowsService() {
		rollbackServiceName = projectName
	}
	if rollbackInfo, markerPath, markerErr := updater.ReadRollbackMarker(dataDir, rollbackMarkerUID, rollbackServiceName); markerErr != nil {
		log.Printf("Could not read update rollback notification marker: %v", markerErr)
	} else if rollbackInfo != nil {
		if notifyErr := emailManager.Notify("update_failed", map[string]string{
			"version": rollbackInfo.AttemptedVersion, "new_version": rollbackInfo.AttemptedVersion,
			"previous_version": rollbackInfo.PreviousVersion, "current_version": rollbackInfo.PreviousVersion,
			"failure_stage": rollbackInfo.FailureStage, "reason": rollbackInfo.Reason, "error": rollbackInfo.Reason,
		}); notifyErr != nil {
			log.Printf("Could not send update failure notification: %v", notifyErr)
		} else if removeErr := os.Remove(markerPath); removeErr != nil {
			log.Printf("Could not remove update rollback notification marker: %v", removeErr)
		}
	}
	defer emailManager.Close()

	databasePath := localDatabasePath(cfg, dataDir)
	databaseEncryptionKey, databaseKeyErr := base64.StdEncoding.DecodeString(cfg.Server.Security.EncryptionKey)
	if databaseKeyErr != nil || len(databaseEncryptionKey) != 32 {
		log.Fatalf("Invalid database encryption key")
	}
	maxLifetime, _ := time.ParseDuration(cfg.Server.Database.Pool.MaxLifetime)
	maxIdleTime, _ := time.ParseDuration(cfg.Server.Database.Pool.MaxIdleTime)
	var mirrorAlertMu sync.Mutex
	var mirrorDegradedSince time.Time
	var mirrorLastAlert time.Time
	databaseOptions := database.DatabaseOptions{
		Driver:   cfg.Server.Database.Driver,
		URL:      cfg.Server.Database.URL,
		Host:     cfg.Server.Database.Host,
		Port:     databasePort(cfg.Server.Database.Port),
		Name:     cfg.Server.Database.Name,
		Username: cfg.Server.Database.Username,
		Password: cfg.Server.Database.Password,
		SSLMode:  cfg.Server.Database.SSLMode,
		SSLCa:    cfg.Server.Database.SSLCa,
		SSLCert:  cfg.Server.Database.SSLCert,
		SSLKey:   cfg.Server.Database.SSLKey,
		Token:    cfg.Server.Database.Token,
		DataDir:  dataDir,
		Pool:     database.PoolOptions{MaxOpen: cfg.Server.Database.Pool.MaxOpen, MaxIdle: cfg.Server.Database.Pool.MaxIdle, MaxLifetime: maxLifetime, MaxIdleTime: maxIdleTime},
		Cache: database.ReplicaOptions{
			Enabled: cfg.Server.Database.Cache.Enabled, Path: cfg.Server.Database.Cache.Path,
			SyncInterval: cfg.Server.Database.Cache.SyncInterval, OfflineMode: cfg.Server.Database.Cache.OfflineMode,
			MaxAge: cfg.Server.Database.Cache.MaxAge, EncryptionKey: databaseEncryptionKey,
			OnDegraded: func(err error) {
				message := "remote database connection unavailable"
				if err != nil {
					message = "remote database connection failed"
				}
				started := time.Now().UTC()
				mirrorAlertMu.Lock()
				if mirrorDegradedSince.IsZero() {
					mirrorDegradedSince = started
				}
				mirrorLastAlert = started
				mirrorAlertMu.Unlock()
				log.Printf("ERROR: Database degraded: the remote database is unreachable (%s); running from the local SQLite mirror. Fix the remote database now: writes are kept locally and synced when it returns.", message)
				recordDatabaseMirrorAudit(logsDir, "db.degraded", "error", map[string]any{"error": message, "since": started.Format(time.RFC3339)})
				if notifyErr := emailManager.Notify("database_error", map[string]string{"error": message, "since": started.Format(time.RFC3339)}); notifyErr != nil {
					log.Printf("Could not send database error notification: %v", notifyErr)
				}
			},
			OnRecovered: func(recovery database.ReplicaRecovery) {
				mirrorAlertMu.Lock()
				mirrorDegradedSince = time.Time{}
				mirrorLastAlert = time.Time{}
				mirrorAlertMu.Unlock()
				log.Print("INFO: Database connection recovered, mirror synced")
				details := map[string]any{
					"since":     recovery.Since.UTC().Format(time.RFC3339),
					"duration":  recovery.Duration.Round(time.Second).String(),
					"replayed":  recovery.Replayed,
					"conflicts": recovery.Conflicts,
				}
				recordDatabaseMirrorAudit(logsDir, "db.recovered", "info", details)
				values := map[string]string{
					"since":     recovery.Since.UTC().Format(time.RFC3339),
					"duration":  recovery.Duration.Round(time.Second).String(),
					"replayed":  strconv.FormatInt(recovery.Replayed, 10),
					"conflicts": strconv.FormatInt(recovery.Conflicts, 10),
				}
				if notifyErr := emailManager.Notify("database_recovered", values); notifyErr != nil {
					log.Printf("Could not send database recovery notification: %v", notifyErr)
				}
			},
		},
		AllowOfflineStartup: true,
	}
	databaseRetryInterval, retryErr := time.ParseDuration(cfg.Server.Maintenance.SelfHealing.RetryInterval)
	if retryErr != nil || databaseRetryInterval <= 0 {
		databaseRetryInterval = 30 * time.Second
	}
	var db *sql.DB
	var databaseOpenErr error
	var databaseAttempts int
	var databaseFailureSince time.Time
	databaseFailureLogged := false
	var offlineDatabase *sql.DB
	offlineDelegateReady := false
	defer func() {
		if offlineDatabase != nil {
			_ = database.Close(offlineDatabase)
		}
	}()
	for {
		db, databaseOpenErr = database.OpenConfigured(databaseOptions)
		if databaseOpenErr == nil && database.OpenedOffline(db) {
			if offlineDatabase == nil {
				offlineDatabase = db
				offlineServer := server.New(countriesService, cfg, serverAddress, serverPort, Version, BuildDate, CommitID, offlineDatabase)
				offlineServer.SetDataDir(dataDir)
				offlineServer.SetAuditLogDir(logsDir)
				offlineDelegateReady = true
				startupServer.SetStartupReadOnlyDelegate(offlineServer)
			} else {
				_ = database.Close(db)
			}
			db = nil
			databaseOpenErr = errors.New("remote database unavailable; serving synchronized cache in maintenance mode")
		}
		if databaseOpenErr == nil {
			break
		}
		databaseAttempts++
		attemptAt := time.Now().UTC()
		if databaseFailureSince.IsZero() {
			databaseFailureSince = attemptAt
		}
		maxAttempts := cfg.Server.Maintenance.SelfHealing.MaxAttempts
		exhausted := maxAttempts > 0 && databaseAttempts >= maxAttempts
		startupServer.SetSelfHealingState("database_connection", attemptAt, databaseAttempts, exhausted)
		if !databaseFailureLogged {
			if cfg.Server.Maintenance.Notify.OnEnter {
				if notifyErr := emailManager.Notify("maintenance_entered", map[string]string{
					"reason": "database_connection", "since": databaseFailureSince.Format(time.RFC3339),
				}); notifyErr != nil {
					log.Printf("Could not send database maintenance notification: %v", notifyErr)
				}
			}
			if offlineDelegateReady {
				log.Printf("Remote database unavailable; serving eligible cached reads in maintenance mode and retrying")
			} else {
				log.Printf("Database initialization failed (%s); maintenance mode is active and self-healing will retry", safeDatabaseStartupFailure(databaseOpenErr))
			}
			databaseFailureLogged = true
		} else {
			log.Printf("Database self-healing attempt %d failed", databaseAttempts)
		}
		if exhausted {
			log.Printf("Database self-healing exhausted after %d attempts; restart after resolving the database error", databaseAttempts)
			recordSelfHealingExhaustedAudit(logsDir, "database_connection", databaseAttempts)
			if notifyErr := emailManager.Notify("self_healing_exhausted", map[string]string{
				"reason": "database_connection", "attempts": strconv.Itoa(databaseAttempts),
				"since": databaseFailureSince.Format(time.RFC3339),
			}); notifyErr != nil {
				log.Printf("Could not send self-healing exhaustion notification: %v", notifyErr)
			}
			<-serviceContext.Done()
			return 0
		}
		timer := time.NewTimer(databaseRetryInterval)
		select {
		case <-serviceContext.Done():
			timer.Stop()
			return 0
		case listenerErr := <-serverDone:
			timer.Stop()
			if listenerErr != nil {
				log.Printf("Maintenance listener stopped: %v", listenerErr)
			}
			return 70
		case <-timer.C:
		}
	}
	if databaseFailureLogged || previousMaintenance.Active {
		log.Print("Issue resolved, exiting database initialization recovery")
		if cfg.Server.Maintenance.Notify.OnExit {
			status := "healthy"
			if database.IsDegraded(db) {
				status = "degraded"
			}
			cause := maintenanceRecoveryCause(previousMaintenance)
			if notifyErr := emailManager.Notify("maintenance_recovered", map[string]string{
				"cause": cause, "recovered_at": time.Now().UTC().Format(time.RFC3339), "status": status,
			}); notifyErr != nil {
				log.Printf("Could not send database recovery notification: %v", notifyErr)
			}
		}
	}
	auditMirrorDB = db
	if err := RecoverPGPRotation(context.Background(), db, filepath.Join(configDir, "security")); err != nil {
		log.Printf("FATAL: could not recover PGP key rotation: %v", err)
		_ = database.Close(db)
		os.Exit(70)
	}
	if err := config.MigrateConfigLayout(configPath); err != nil {
		log.Printf("WARN: configuration layout migration skipped: %v", err)
	}
	for legacyName, value := range config.ConsumeLegacyApplicationSecrets() {
		name := strings.TrimPrefix(legacyName, "server.security.")
		if strings.HasSuffix(legacyName, "_expires") {
			name = strings.TrimSuffix(name, "_expires") + "_until"
		}
		if _, secretErr := database.InsertAppSecretIfAbsent(context.Background(), db, name, value, time.Now().UTC()); secretErr != nil {
			fmt.Fprintf(os.Stderr, "Failed to import migrated application secret %s\n", name)
			os.Exit(70)
		}
	}
	if err := database.EnsureGeneratedSecrets(context.Background(), db); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to initialize generated server secrets: %v\n", err)
		os.Exit(70)
	}
	for _, generated := range cfg.GeneratedSecrets {
		if generated == "server.token" {
			if _, err := rotateCSRFTokenSecretIfDue(context.Background(), db, time.Now().UTC(), true); err != nil {
				fmt.Fprintf(os.Stderr, "Failed to rotate CSRF token secret after operator token generation: %v\n", err)
				os.Exit(70)
			}
			break
		}
	}
	for _, key := range cfg.GeneratedSecrets {
		recordConfigSecretAudit(logsDir, key)
	}
	if err := RecoverPendingSecretRotations(context.Background(), db, cfg, configDir, logsDir, time.Now().UTC()); err != nil {
		fmt.Fprintln(os.Stderr, "Failed to finish pending secret rotation; server startup stopped.")
		os.Exit(70)
	}
	defer func() {
		if err := database.Close(db); err != nil {
			log.Printf("Failed to close server database: %v", err)
		}
	}()
	if cfg.Server.SSL.LetsEncrypt.Enabled && normalizeSSLChallenge(challengeType) == "dns-01" {
		if err := syncDNSValidationState(db, cfg.Server.SSL.LetsEncrypt.DNSProvider, cfg.Server.SSL.LetsEncrypt.DNSCredentials); err != nil {
			log.Printf("Could not update DNS validation state: %v", err)
		}
		sslManager.SetCertificateIssuedCallback(func() {
			validatedAt := time.Now().UTC()
			if err := database.SetAppSecret(context.Background(), db, "dns_validated_at", validatedAt.Format(time.RFC3339), validatedAt); err != nil {
				log.Printf("Could not record DNS provider validation: %v", err)
			}
		})
	} else if err := syncDNSValidationState(db, cfg.Server.SSL.LetsEncrypt.DNSProvider, cfg.Server.SSL.LetsEncrypt.DNSCredentials); err != nil {
		log.Printf("Could not update DNS validation state: %v", err)
	}
	var geoIPManager *geoip.GeoIPManager
	if cfg.Server.GeoIP.Enabled {
		manager, managerErr := geoip.NewManager(dataDir)
		if managerErr != nil {
			log.Printf("GeoIP unavailable; continuing without country lookups: %v", managerErr)
		} else {
			geoIPManager = manager
			if openErr := manager.Open(); openErr != nil {
				log.Printf("GeoIP database load incomplete; country checks will fail open: %v", openErr)
			}
			missing := manager.MissingDatabases()
			stale := manager.IsStale(time.Now().UTC(), 21*24*time.Hour)
			if len(missing) > 0 || stale {
				if len(missing) > 0 {
					log.Printf("Downloading missing GeoIP databases: %s", strings.Join(missing, ", "))
				} else {
					log.Printf("Refreshing stale GeoIP databases")
				}
				updateCtx, cancelUpdate := context.WithTimeout(context.Background(), 8*time.Minute)
				if updateErr := manager.Update(updateCtx); updateErr != nil {
					log.Printf("GeoIP initial database update incomplete; country checks will fail open: %v", updateErr)
				}
				cancelUpdate()
			}
			defer func() {
				if closeErr := manager.Close(); closeErr != nil {
					log.Printf("Close GeoIP databases: %v", closeErr)
				}
			}()
		}
	}
	securityDir := filepath.Join(dataDir, "security")
	trustedRanges := []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("::1/128"),
		netip.MustParsePrefix("fc00::/7"), netip.MustParsePrefix("fe80::/10"),
	}
	for _, value := range cfg.Server.TrustedProxies.Additional {
		if addr, parseErr := netip.ParseAddr(strings.TrimSpace(value)); parseErr == nil {
			trustedRanges = append(trustedRanges, netip.PrefixFrom(addr.Unmap(), addr.Unmap().BitLen()))
		} else if prefix, parseErr := netip.ParsePrefix(strings.TrimSpace(value)); parseErr == nil {
			trustedRanges = append(trustedRanges, prefix.Masked())
		}
	}
	extraBlocklists := make([]securitydata.BlocklistSource, 0, len(cfg.Server.Security.Blocklists.ExtraSources))
	for _, source := range cfg.Server.Security.Blocklists.ExtraSources {
		extraBlocklists = append(extraBlocklists, securitydata.BlocklistSource{ID: source.ID, Type: source.Type, URL: source.URL, Enabled: source.Enabled})
	}
	securityDataManager, securityDataErr := securitydata.New(securitydata.Options{
		SecurityDir: securityDir, BlocklistsEnabled: cfg.Server.Security.Blocklists.Enabled,
		ExtraBlocklists: extraBlocklists, NVDSource: cfg.Data.CVE.Source,
		TrivyEnabled: cfg.Data.Trivy.Enabled, TrivySource: cfg.Data.Trivy.Source, TrustedRanges: trustedRanges,
	})
	if securityDataErr != nil {
		log.Printf("Security data unavailable; continuing with fail-open checks: %v", securityDataErr)
	}
	if startupUpdateErr != nil {
		log.Printf("update.failed error=%q", startupUpdateErr.Error())
		recordUpdateAudit(logsDir, "update.failed", "error", "failure", map[string]any{"failure_stage": "startup", "reason": "update installation failed"})
		if notifyErr := emailManager.Notify("update_failed", map[string]string{"version": Version, "new_version": Version, "current_version": Version, "failure_stage": "startup", "reason": "update installation failed", "error": "update installation failed"}); notifyErr != nil {
			log.Printf("Could not send update failure notification: %v", notifyErr)
		}
	}
	log.Printf("email.configured=%t", cfg.Server.Notifications.Email.Enabled)
	cacheTimeout, _ := time.ParseDuration(cfg.Server.Cache.Timeout)
	cacheClient, cacheErr := database.OpenCache(database.CacheOptions{
		Type: cfg.Server.Cache.Type, URL: cfg.Server.Cache.URL, Host: cfg.Server.Cache.Host,
		Port: cfg.Server.Cache.Port, Username: cfg.Server.Cache.Username, Password: cfg.Server.Cache.Password,
		Database: cfg.Server.Cache.Database, TLS: cfg.Server.Cache.TLS, TLSSkipVerify: cfg.Server.Cache.TLSSkipVerify,
		TLSCA: cfg.Server.Cache.TLSCA, TLSCert: cfg.Server.Cache.TLSCert, TLSKey: cfg.Server.Cache.TLSKey,
		ConfigDir: configDir, PoolSize: cfg.Server.Cache.PoolSize, MinIdle: cfg.Server.Cache.MinIdle, Timeout: cacheTimeout,
	})
	if cacheErr != nil {
		log.Printf("WARN: cache unavailable; database-backed rate limiting will remain active")
	}
	srv := server.New(countriesService, cfg, serverAddress, serverPort, Version, BuildDate, CommitID, db)
	srv.SetCacheClient(cacheClient, cacheErr)
	srv.SetDataDir(dataDir)
	srv.SetAuditLogDir(logsDir)
	srv.SetNotificationManager(emailManager)
	onDatabaseAnomaly := func(anomaly database.DatabaseAnomaly) {
		if srv.SetDatabaseAnomaly(anomaly, 0, false) {
			log.Printf("ERROR: database anomaly detected; database entered read-only maintenance (signal=%s)", anomaly.Signal)
			if notifyErr := emailManager.Notify("maintenance_entered", map[string]string{
				"reason": "database_anomaly", "since": anomaly.DetectedAt.Format(time.RFC3339),
			}); notifyErr != nil {
				log.Printf("Could not send database maintenance notification: %v", notifyErr)
			}
		}
	}
	database.SetAnomalyHandler(db, onDatabaseAnomaly)
	if anomaly, active := database.Anomaly(db); active {
		onDatabaseAnomaly(anomaly)
	}
	srv.SetMetricsDataDir(dataDir)
	if geoIPManager != nil {
		srv.SetGeoIPManager(geoIPManager)
	}
	if securityDataManager != nil {
		srv.SetSecurityDataManager(securityDataManager)
	}
	diskMonitor := newDiskLowMonitor(cfg.Server.Notifications.DiskLow.ThresholdPercent, cfg.Server.Notifications.DiskLow.Repeat)
	srv.SetDiskHealthStatus(diskMonitor.Status)
	healthStore := srv.HealthStore()
	if healthStore != nil {
		if err := healthStore.RegisterStat("notifications_total", func() int64 { return emailManager.Sent.Load() }); err != nil {
			log.Printf("Could not register notification health statistic: %v", err)
		}
		healthStore.RefreshChecks(context.Background())
	}

	ctx, cancel := context.WithCancel(serviceContext)
	defer cancel()
	go func() {
		refreshCtx, refreshCancel := context.WithTimeout(ctx, 30*time.Second)
		defer refreshCancel()
		if refreshErr := network.RefreshPublicIPs(refreshCtx); refreshErr != nil && ctx.Err() == nil {
			log.Printf("WARN: public IP refresh incomplete: %v", refreshErr)
		}
	}()
	var backgroundScheduler *backgroundscheduler.Scheduler
	configWatcher := config.NewConfigWatcher(configPath, cfg, func(previous, next *config.Config, restartSettings []string) {
		changedKeys := append(config.ChangedConfigKeys(previous, next), restartSettings...)
		sort.Strings(changedKeys)
		uniqueKeys := changedKeys[:0]
		for _, key := range changedKeys {
			if len(uniqueKeys) == 0 || uniqueKeys[len(uniqueKeys)-1] != key {
				uniqueKeys = append(uniqueKeys, key)
			}
		}
		changedKeys = uniqueKeys
		recordConfigAudit(logsDir, db, "config.file_changed", changedKeys, true)
		*cfg = *next
		if *baseURL != "" {
			cfg.Server.BaseURL = *baseURL
		}
		cfg.Lang = selectServerLanguage(*langFlag, cfg.Lang)
		database.SetDebugQueryLogging(cfg.Server.Debug.LogQueries)
		if appmode.DebugEnabled() {
			runtime.SetBlockProfileRate(cfg.Server.Debug.BlockProfileRate)
			runtime.SetMutexProfileFraction(cfg.Server.Debug.MutexProfileFraction)
		}
		srv.ApplyReloadedConfig(cfg)
		if manager, logErr := appLogging.Open(logsDir, cfg.Server.Logging, string(appmode.Get())); logErr != nil {
			log.Printf("WARN: could not apply reloaded log configuration; keeping current log files: %v", logErr)
		} else {
			if logManager != nil {
				_ = logManager.Close()
			}
			logManager = manager
			setLogOutput(logManager)
		}
		reloadedAudit := auditlog.Options{
			Enabled: cfg.Server.Logging.Audit.Enabled, SystemMode: startedElevated || service.IsWindowsService(),
			Group: cfg.Server.Logging.Audit.Group, Filename: cfg.Server.Logging.Audit.Filename,
			Format: cfg.Server.Logging.Audit.Format, Rotate: cfg.Server.Logging.Audit.Rotate,
			Keep: cfg.Server.Logging.Audit.Keep, Compress: cfg.Server.Logging.Audit.Compress,
			IncludeUserAgent: cfg.Server.Logging.Audit.IncludeUserAgent,
			Events: auditlog.EventCategories{
				Configuration: cfg.Server.Logging.Audit.Events.Configuration,
				Security:      cfg.Server.Logging.Audit.Events.Security,
				Backup:        cfg.Server.Logging.Audit.Events.Backup,
				Server:        cfg.Server.Logging.Audit.Events.Server,
				TokenUsage:    cfg.Server.Logging.Audit.TokenUsage,
			},
		}
		if logErr := auditlog.Configure(logsDir, reloadedAudit); logErr != nil {
			log.Printf("WARN: could not apply reloaded audit configuration; keeping current settings: %v", logErr)
		}
		emailManager.Config = cfg
		emailManager.Sender.Config = smtpSenderConfig(cfg.Server.Notifications.Email.SMTP)
		emailManager.FQDN = notificationFQDN(cfg)
		if backgroundScheduler != nil {
			if err := updateSchedulerConfiguration(backgroundScheduler, cfg.Server.Scheduler); err != nil {
				log.Printf("WARN: could not apply scheduler configuration: %v", err)
			}
		}
		srv.SetPendingRestart(len(restartSettings) > 0, restartSettings)
		log.Println("Configuration hot-reloaded")
	}, func(error) {
		recordConfigAudit(logsDir, db, "config.reload_rejected", nil, false)
	})
	configWatcher.Start(ctx)
	reasonChan := make(chan string, 1)
	backupDir := backupDirResolved
	backupSchedule, backupScheduleErr := backup.NewScheduler(backup.ScheduledOptions{
		ProjectName: projectName, BackupDir: backupDir, BackupDirExplicit: backupDirExplicit,
		Backup: backup.Options{
			ConfigDir: configDir, DataDir: dataDir, CacheDir: cacheDir, DatabasePath: databasePath, DatabaseDriver: cfg.Server.Database.Driver,
			CachePath:        cfg.Server.Database.Cache.Path,
			TLSFiles:         configuredConnectionTLSFiles(configDir, cfg),
			ExternalTLSFiles: configuredExternalTLSFiles(cfg),
			SecretsDB:        db,
			BackupDir:        backupDir, AppVersion: Version, CreatedBy: "scheduler",
			Password: cfg.Server.Backup.Password, Compliance: cfg.Server.Compliance.Enabled,
			Limits: backupLimits(cfg.Server.Restore),
		},
		Retention: backup.RetentionPolicy{
			MaxBackups: cfg.Server.Backup.Retention.MaxBackups, KeepWeekly: cfg.Server.Backup.Retention.KeepWeekly,
			KeepMonthly: cfg.Server.Backup.Retention.KeepMonthly, KeepYearly: cfg.Server.Backup.Retention.KeepYearly,
			MaxTotalSize: cfg.Server.Backup.Retention.MaxTotalSize,
		},
	})
	if backupScheduleErr != nil {
		log.Printf("Backup scheduler unavailable: %v", backupScheduleErr)
	} else {
		if syncErr := backupSchedule.SyncFallback(ctx); syncErr != nil {
			log.Printf("WARN: startup backup sync-back failed: %v", syncErr)
		}
		if _, retentionErr := backupSchedule.ApplyRetention(ctx); retentionErr != nil {
			log.Printf("Initial backup retention sweep failed: %v", retentionErr)
		}
	}
	if securityDataManager != nil {
		securityHealth := securityDataManager.Health()
		blocklistsNeedUpdate := false
		for key, health := range securityHealth {
			if strings.HasPrefix(key, "blocklist_") && health.Status == "error" {
				blocklistsNeedUpdate = true
				break
			}
		}
		if cfg.Server.Security.Blocklists.Enabled && blocklistsNeedUpdate {
			go func() {
				if updateErr := securityDataManager.UpdateBlocklists(ctx); updateErr != nil {
					log.Printf("Initial blocklist update incomplete; previous lists remain active: %v", updateErr)
				}
				if refreshErr := srv.RefreshHealth(ctx); refreshErr != nil && ctx.Err() == nil {
					log.Printf("Security data health refresh failed: %v", refreshErr)
				}
			}()
		}
		if securityHealth["cve_nvd"].Status == "error" || cfg.Data.Trivy.Enabled && securityHealth["trivy_db"].Status == "error" {
			go func() {
				if updateErr := securityDataManager.UpdateCVE(ctx); updateErr != nil {
					log.Printf("Initial CVE database update incomplete; continuing without fresh CVE data: %v", updateErr)
				}
				if refreshErr := srv.RefreshHealth(ctx); refreshErr != nil && ctx.Err() == nil {
					log.Printf("Security data health refresh failed: %v", refreshErr)
				}
			}()
		}
	}
	overlayManager := overlay.NewManager(overlay.Options{
		Config: *cfg, ConfigDir: configDir, DataDir: dataDir, LogsDir: logsDir, Handler: srv.OverlayHandler(),
		TorHandler:      srv.TorOverlayHandler(),
		OnTorBandwidth:  srv.SetTorBandwidthUsage,
		OnTorHTTPClient: srv.SetTorHTTPClient,
		OnStatus: func(torState overlay.TorStatus, i2pState overlay.I2PStatus) {
			srv.SetOverlayStatus(server.HealthOverlayInfo{Enabled: torState.Enabled, Running: torState.Running, Status: torState.Status, Hostname: torState.Hostname}, server.HealthI2PInfo{Enabled: i2pState.Enabled, Running: i2pState.Running, Status: i2pState.Status, State: i2pState.State, Hostname: i2pState.Hostname, Provider: i2pState.Provider})
			if torState.Running && torState.Hostname != "" {
				torAddressLogged.Do(func() { log.Printf("Tor: %s", torState.Hostname) })
			}
		},
	})
	srv.SetTorControlManager(overlayManager)
	overlayManager.Start(ctx)
	defer overlayManager.Close()
	healthRefreshDone := make(chan struct{})
	if healthStore != nil {
		go func() {
			defer close(healthRefreshDone)
			refresh := func() {
				refreshCtx, refreshCancel := context.WithTimeout(ctx, 5*time.Second)
				defer refreshCancel()
				if refreshErr := srv.RefreshHealth(refreshCtx); refreshErr != nil && ctx.Err() == nil {
					log.Printf("Health statistics refresh failed: %v", refreshErr)
				}
			}
			refresh()
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					refresh()
				}
			}
		}()
	} else {
		close(healthRefreshDone)
	}
	catchUpWindow, catchUpErr := time.ParseDuration(cfg.Server.Scheduler.CatchUpWindow)
	if catchUpErr != nil || catchUpWindow <= 0 {
		catchUpWindow = time.Hour
	}
	schedulerLogFile, err := os.OpenFile(filepath.Join(logsDir, "server.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		log.Fatalf("Failed to open scheduler log: %v", err)
	}
	defer func() {
		if err := schedulerLogFile.Close(); err != nil {
			log.Printf("Failed to close scheduler log: %v", err)
		}
	}()
	var schedulerLogMu sync.Mutex
	rotateSchedulerLog := func(now time.Time) error {
		schedulerLogMu.Lock()
		defer schedulerLogMu.Unlock()
		info, statErr := os.Stat(schedulerLogFile.Name())
		if os.IsNotExist(statErr) {
			return nil
		}
		if statErr != nil {
			return statErr
		}
		if info.Size() < 50<<20 && now.Sub(info.ModTime()) < 7*24*time.Hour {
			return nil
		}
		name := schedulerLogFile.Name()
		if err := schedulerLogFile.Close(); err != nil {
			return err
		}
		if err := os.Remove(name); err != nil && !os.IsNotExist(err) {
			return err
		}
		file, err := os.OpenFile(name, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		schedulerLogFile = file
		return nil
	}
	backgroundScheduler = backgroundscheduler.NewWithOptions(backgroundscheduler.Options{
		Store: database.NewSchedulerStore(db), Timezone: cfg.Server.Scheduler.Timezone,
		DefaultTimezone: "America/New_York", CatchUpWindow: catchUpWindow,
		OnTaskAttempt: func(task backgroundscheduler.Task, taskErr error) {
			if auditErr := writeScheduledTaskAudit(logsDir, task.ID, taskErr); auditErr != nil {
				log.Printf("Could not write scheduler task audit event for %q: %v", task.ID, auditErr)
			}
		},
		OnTaskResult: func(task backgroundscheduler.Task, taskErr error) {
			schedulerFailureMu.Lock()
			if taskErr == nil {
				delete(schedulerFailureState, task.ID)
				schedulerFailureMu.Unlock()
				return
			}
			state := schedulerFailureState[task.ID]
			state.count++
			now := time.Now().UTC()
			shouldNotify := task.ID != "geoip_update" && task.ID != "blocklist_update" && task.ID != "cve_update" || state.count >= 3
			if shouldNotify && (state.lastNotified.IsZero() || now.Sub(state.lastNotified) >= 24*time.Hour) {
				state.lastNotified = now
				schedulerFailureState[task.ID] = state
				schedulerFailureMu.Unlock()
				notifyScheduledTaskFailure(emailManager, task, taskErr)
				return
			}
			schedulerFailureState[task.ID] = state
			schedulerFailureMu.Unlock()
		},
		Logf: func(level, format string, args ...any) {
			line := time.Now().UTC().Format(time.RFC3339) + " [" + strings.ToUpper(level) + "] " + fmt.Sprintf(format, args...) + "\n"
			schedulerLogMu.Lock()
			defer schedulerLogMu.Unlock()
			if _, writeErr := (logbuffer.Writer{Buffer: logbuffer.Default(), Output: schedulerLogFile}).Write([]byte(line)); writeErr != nil {
				if _, stderrErr := fmt.Fprintf(os.Stderr, "scheduler log write failed: %v\n", writeErr); stderrErr != nil {
					log.Print("scheduler log write failed and stderr is unavailable")
				}
			}
		},
	})
	if taskConfig, ok := cfg.Server.Scheduler.Tasks["geoip_update"]; ok && taskConfig.Enabled && cfg.Server.GeoIP.Enabled {
		retryDelay, parseErr := time.ParseDuration(taskConfig.RetryDelay)
		if parseErr != nil || retryDelay <= 0 {
			retryDelay = time.Hour
		}
		err := backgroundScheduler.Register(backgroundscheduler.Task{
			ID: "geoip_update", Name: "GeoIP database update", Schedule: taskConfig.Schedule,
			Enabled: true, RetryOnFail: taskConfig.RetryOnFail, RetryDelay: retryDelay,
			Func: func(taskCtx context.Context) error {
				started := time.Now()
				srv.RecordScheduledTaskStart("geoip_update")
				if geoIPManager == nil {
					updateErr := fmt.Errorf("GeoIP manager is unavailable")
					srv.RecordScheduledTaskEnd("geoip_update", time.Since(started), updateErr, time.Now())
					return updateErr
				}
				updateErr := geoIPManager.Update(taskCtx)
				srv.RecordScheduledTaskEnd("geoip_update", time.Since(started), updateErr, time.Now())
				return updateErr
			},
		})
		if err != nil {
			log.Printf("Could not register GeoIP update task: %v", err)
		}
	}
	if taskConfig, ok := cfg.Server.Scheduler.Tasks["token_cleanup"]; ok && taskConfig.Enabled {
		if err := backgroundScheduler.Register(backgroundscheduler.Task{
			ID: "token_cleanup", Name: "Token and challenge cleanup", Schedule: taskConfig.Schedule,
			Enabled: true, RetryOnFail: taskConfig.RetryOnFail, RetryDelay: taskRetryDelay(taskConfig.RetryDelay),
			Func: func(taskCtx context.Context) error {
				started := time.Now()
				srv.RecordScheduledTaskStart("token_cleanup")
				_, _, cleanupErr := database.CleanupOwnerTokenState(taskCtx, db, time.Now(), cfg.Server.Tokens.IdlePurgeDays)
				srv.RecordScheduledTaskEnd("token_cleanup", time.Since(started), cleanupErr, time.Now())
				return cleanupErr
			},
		}); err != nil {
			log.Printf("Could not register token cleanup task: %v", err)
		}
	}
	healthcheckConfig := cfg.Server.Scheduler.Tasks["healthcheck_self"]
	healthcheckSchedule := healthcheckConfig.Schedule
	if strings.TrimSpace(healthcheckSchedule) == "" {
		healthcheckSchedule = "@every 5m"
	}
	if err := backgroundScheduler.Register(backgroundscheduler.Task{
		ID: "healthcheck_self", Name: "Self health check", Schedule: healthcheckSchedule,
		Enabled: true, RetryOnFail: healthcheckConfig.RetryOnFail, RetryDelay: taskRetryDelay(healthcheckConfig.RetryDelay),
		Func: func(taskCtx context.Context) error {
			started := time.Now()
			srv.RecordScheduledTaskStart("healthcheck_self")
			checkErr := runSelfHealthProbe(taskCtx, serverAddress, httpPort, httpsPort, cfg.Server.BaseURL)
			srv.RecordScheduledTaskEnd("healthcheck_self", time.Since(started), checkErr, time.Now())
			return checkErr
		},
	}); err != nil {
		log.Printf("Could not register self health check task: %v", err)
	}
	healthProbeConfig := cfg.Server.Scheduler.Tasks["health_probe"]
	healthProbeSchedule := healthProbeConfig.Schedule
	if strings.TrimSpace(healthProbeSchedule) == "" {
		healthProbeSchedule = "@every 30s"
	}
	healthProbeTimeout, parseErr := time.ParseDuration(healthProbeConfig.Timeout)
	if parseErr != nil || healthProbeTimeout <= 0 {
		healthProbeTimeout = time.Minute
	}
	if err := backgroundScheduler.Register(backgroundscheduler.Task{
		ID: "health_probe", Name: "Cached health probes", Schedule: healthProbeSchedule,
		Enabled: true, Timeout: healthProbeTimeout,
		Func: func(taskCtx context.Context) error {
			started := time.Now()
			srv.RecordScheduledTaskStart("health_probe")
			probeCtx, cancel := context.WithTimeout(taskCtx, 10*time.Second)
			defer cancel()
			probeErr := srv.RefreshHealth(probeCtx)
			srv.RecordScheduledTaskEnd("health_probe", time.Since(started), probeErr, time.Now())
			return probeErr
		},
	}); err != nil {
		log.Printf("Could not register health probe task: %v", err)
	}
	publicIPConfig := cfg.Server.Scheduler.Tasks["public_ip_refresh"]
	publicIPSchedule := publicIPConfig.Schedule
	if strings.TrimSpace(publicIPSchedule) == "" {
		publicIPSchedule = "@every 12h"
	}
	if publicIPConfig.Enabled {
		if err := backgroundScheduler.Register(backgroundscheduler.Task{
			ID: "public_ip_refresh", Name: "Public IP refresh", Schedule: publicIPSchedule, Enabled: true,
			RetryOnFail: true, RetryDelay: time.Hour,
			Func: func(taskCtx context.Context) error {
				started := time.Now()
				srv.RecordScheduledTaskStart("public_ip_refresh")
				refreshErr := network.RefreshPublicIPs(taskCtx)
				srv.RecordScheduledTaskEnd("public_ip_refresh", time.Since(started), refreshErr, time.Now())
				return refreshErr
			},
		}); err != nil {
			log.Printf("Could not register public IP refresh task: %v", err)
		}
	}
	if taskConfig, ok := cfg.Server.Scheduler.Tasks["database_check"]; ok && taskConfig.Enabled {
		repeat, _ := time.ParseDuration(cfg.Server.Notifications.DatabaseError.Repeat)
		retryInterval, _ := time.ParseDuration(cfg.Server.Maintenance.SelfHealing.RetryInterval)
		if retryInterval <= 0 {
			retryInterval = 30 * time.Second
		}
		monitor := &backgroundscheduler.DatabaseMonitor{
			Failures: cfg.Server.Notifications.DatabaseError.Failures,
			Repeat:   repeat,
			Probe: func(ctx context.Context) error {
				if err := probeDatabaseHandles(ctx, db); err != nil {
					return err
				}
				return database.CheckIntegrity(ctx, db)
			},
			Notify: func(since time.Time, message string) {
				if notifyErr := emailManager.Notify("database_error", map[string]string{
					"error": message, "since": since.Format(time.RFC3339),
				}); notifyErr != nil {
					log.Printf("Could not send database error notification: %v", notifyErr)
				}
			},
			Logf: func(level, format string, args ...any) { log.Printf("%s: %s", level, fmt.Sprintf(format, args...)) },
		}
		selfHealingExhausted := false
		if err := backgroundScheduler.Register(backgroundscheduler.Task{
			ID: "database_check", Name: "Database connection check", Schedule: taskConfig.Schedule,
			Enabled: true, Func: func(taskCtx context.Context) error {
				if database.IsDegraded(db) {
					now := time.Now().UTC()
					mirrorAlertMu.Lock()
					if mirrorDegradedSince.IsZero() {
						mirrorDegradedSince = now
					}
					repeatLog := mirrorLastAlert.IsZero() || now.Sub(mirrorLastAlert) >= 15*time.Minute
					if repeatLog {
						mirrorLastAlert = now
					}
					mirrorAlertMu.Unlock()
					if repeatLog {
						log.Print("ERROR: Database degraded: the remote database is unreachable (remote database connection unavailable); running from the local SQLite mirror. Fix the remote database now: writes are kept locally and synced when it returns.")
					}
				}
				if selfHealingExhausted {
					return nil
				}
				started := time.Now()
				srv.RecordScheduledTaskStart("database_check")
				var checkErr error
			retryLoop:
				for {
					checkErr = monitor.Check(taskCtx)
					if checkErr == nil {
						_, anomalyActive := database.Anomaly(db)
						if srv.IsMaintenanceMode() && !database.IsSchemaDegraded(db) && !anomalyActive {
							log.Print("Issue resolved, exiting maintenance mode")
							srv.SetMaintenanceMode(false)
							status := "healthy"
							if database.IsDegraded(db) {
								status = "degraded"
							}
							if cfg.Server.Maintenance.Notify.OnExit {
								if notifyErr := emailManager.Notify("maintenance_recovered", map[string]string{
									"cause": "self_healing", "recovered_at": time.Now().UTC().Format(time.RFC3339), "status": status,
								}); notifyErr != nil {
									log.Printf("Could not send database recovery notification: %v", notifyErr)
								}
							}
						}
						break
					}
					attempts, since := monitor.State()
					maximum := cfg.Server.Maintenance.SelfHealing.MaxAttempts
					exhausted := maximum > 0 && attempts >= maximum
					if anomaly, active := database.Anomaly(db); active {
						srv.SetDatabaseAnomaly(anomaly, attempts, exhausted)
					} else {
						entered := !srv.IsMaintenanceMode()
						srv.SetSelfHealingState("database_connection", since, attempts, exhausted)
						if entered && cfg.Server.Maintenance.Notify.OnEnter {
							if notifyErr := emailManager.Notify("maintenance_entered", map[string]string{
								"reason": "database_connection", "since": since.UTC().Format(time.RFC3339),
							}); notifyErr != nil {
								log.Printf("Could not send database maintenance notification: %v", notifyErr)
							}
						}
					}
					if exhausted {
						selfHealingExhausted = true
						recordSelfHealingExhaustedAudit(logsDir, "database_connection", attempts)
						if notifyErr := emailManager.Notify("self_healing_exhausted", map[string]string{
							"reason": "database_connection", "attempts": strconv.Itoa(attempts),
							"since": since.UTC().Format(time.RFC3339),
						}); notifyErr != nil {
							log.Printf("Could not send self-healing exhaustion notification: %v", notifyErr)
						}
						break
					}
					timer := time.NewTimer(retryInterval)
					select {
					case <-taskCtx.Done():
						timer.Stop()
						checkErr = taskCtx.Err()
						break retryLoop
					case <-timer.C:
						continue
					}
				}
				srv.RecordScheduledTaskEnd("database_check", time.Since(started), checkErr, time.Now())
				return checkErr
			},
		}); err != nil {
			log.Printf("Could not register database check task: %v", err)
		}
	}
	if overlayManager.TorBinaryFound() {
		taskConfig := cfg.Server.Scheduler.Tasks["tor_health"]
		schedule := taskConfig.Schedule
		if strings.TrimSpace(schedule) == "" {
			schedule = "@every 10m"
		}
		if err := backgroundScheduler.Register(backgroundscheduler.Task{
			ID: "tor_health", Name: "Tor hidden service health", Schedule: schedule, Enabled: true, RetryOnFail: true, RetryDelay: time.Minute,
			Func: func(taskCtx context.Context) error {
				started := time.Now()
				srv.RecordScheduledTaskStart("tor_health")
				checkErr := overlayManager.HealthCheckTor(taskCtx)
				if checkErr != nil {
					if restartErr := overlayManager.RestartTor(taskCtx); restartErr != nil {
						checkErr = restartErr
					} else {
						checkErr = overlayManager.HealthCheckTor(taskCtx)
					}
				}
				srv.RecordScheduledTaskEnd("tor_health", time.Since(started), checkErr, time.Now())
				return checkErr
			},
		}); err != nil {
			log.Printf("Could not register Tor health task: %v", err)
		}
	}
	if cfg.Server.I2P.Enabled {
		taskConfig := cfg.Server.Scheduler.Tasks["i2p_health"]
		schedule := taskConfig.Schedule
		if strings.TrimSpace(schedule) == "" {
			schedule = "@every 10m"
		}
		if err := backgroundScheduler.Register(backgroundscheduler.Task{
			ID: "i2p_health", Name: "I2P eepsite health", Schedule: schedule, Enabled: true, RetryOnFail: false,
			Func: func(taskCtx context.Context) error {
				started := time.Now()
				srv.RecordScheduledTaskStart("i2p_health")
				checkErr := overlayManager.HealthCheckI2P(taskCtx)
				if checkErr != nil {
					if restartErr := overlayManager.RestartI2P(taskCtx); restartErr != nil {
						checkErr = restartErr
					} else {
						checkErr = overlayManager.HealthCheckI2P(taskCtx)
					}
				}
				srv.RecordScheduledTaskEnd("i2p_health", time.Since(started), checkErr, time.Now())
				return checkErr
			},
		}); err != nil {
			log.Printf("Could not register I2P health task: %v", err)
		}
	}
	if taskConfig, ok := cfg.Server.Scheduler.Tasks["blocklist_update"]; ok && taskConfig.Enabled {
		if err := backgroundScheduler.Register(backgroundscheduler.Task{
			ID: "blocklist_update", Name: "IP and domain blocklist update", Schedule: taskConfig.Schedule,
			Enabled: true, RetryOnFail: taskConfig.RetryOnFail, RetryDelay: taskRetryDelay(taskConfig.RetryDelay),
			Func: func(taskCtx context.Context) error {
				started := time.Now()
				srv.RecordScheduledTaskStart("blocklist_update")
				var updateErr error
				if securityDataManager == nil {
					updateErr = fmt.Errorf("security data manager is unavailable")
				} else {
					updateErr = securityDataManager.UpdateBlocklists(taskCtx)
				}
				srv.RecordScheduledTaskEnd("blocklist_update", time.Since(started), updateErr, time.Now())
				_ = srv.RefreshHealth(taskCtx)
				return updateErr
			},
		}); err != nil {
			log.Printf("Could not register blocklist update task: %v", err)
		}
	}
	ipBlockCleanupConfig := cfg.Server.Scheduler.Tasks["ip_block_cleanup"]
	ipBlockCleanupSchedule := ipBlockCleanupConfig.Schedule
	if strings.TrimSpace(ipBlockCleanupSchedule) == "" {
		ipBlockCleanupSchedule = "@every 1m"
	}
	if err := backgroundScheduler.Register(backgroundscheduler.Task{
		ID: "ip_block_cleanup", Name: "Expired IP block cleanup", Schedule: ipBlockCleanupSchedule,
		Enabled: true,
		Func: func(taskCtx context.Context) error {
			started := time.Now()
			srv.RecordScheduledTaskStart("ip_block_cleanup")
			_, cleanupErr := database.CleanupExpiredIPBlocks(taskCtx, db, time.Now())
			srv.RecordScheduledTaskEnd("ip_block_cleanup", time.Since(started), cleanupErr, time.Now())
			return cleanupErr
		},
	}); err != nil {
		log.Printf("Could not register IP block cleanup task: %v", err)
	}
	if taskConfig, ok := cfg.Server.Scheduler.Tasks["cve_update"]; ok && taskConfig.Enabled {
		if err := backgroundScheduler.Register(backgroundscheduler.Task{
			ID: "cve_update", Name: "NVD and Trivy vulnerability database update", Schedule: taskConfig.Schedule,
			Enabled: true, RetryOnFail: taskConfig.RetryOnFail, RetryDelay: taskRetryDelay(taskConfig.RetryDelay),
			Func: func(taskCtx context.Context) error {
				started := time.Now()
				srv.RecordScheduledTaskStart("cve_update")
				var updateErr error
				if securityDataManager == nil {
					updateErr = fmt.Errorf("security data manager is unavailable")
				} else {
					updateErr = securityDataManager.UpdateCVE(taskCtx)
				}
				srv.RecordScheduledTaskEnd("cve_update", time.Since(started), updateErr, time.Now())
				_ = srv.RefreshHealth(taskCtx)
				return updateErr
			},
		}); err != nil {
			log.Printf("Could not register CVE update task: %v", err)
		}
	}
	cookieRotationConfig := cfg.Server.Scheduler.Tasks["cookie_key_rotation"]
	cookieRotationSchedule := cookieRotationConfig.Schedule
	if strings.TrimSpace(cookieRotationSchedule) == "" {
		cookieRotationSchedule = "20 3 * * *"
	}
	if err := backgroundScheduler.Register(backgroundscheduler.Task{
		ID: "cookie_key_rotation", Name: "Cookie signing key rotation", Schedule: cookieRotationSchedule,
		Enabled: true, RetryOnFail: true, RetryDelay: time.Hour,
		Func: func(taskCtx context.Context) error {
			started := time.Now()
			srv.RecordScheduledTaskStart("cookie_key_rotation")
			_, rotateErr := rotateCookieSigningKeyIfDue(taskCtx, db, logsDir, time.Now().UTC())
			if rotateErr == nil {
				_, rotateErr = rotateCSRFTokenSecretIfDue(taskCtx, db, time.Now().UTC(), false)
			}
			srv.RecordScheduledTaskEnd("cookie_key_rotation", time.Since(started), rotateErr, time.Now())
			return rotateErr
		},
	}); err != nil {
		log.Printf("Could not register cookie signing key rotation task: %v", err)
	}
	if taskConfig, ok := cfg.Server.Scheduler.Tasks["update_check"]; ok && taskConfig.Enabled {
		if err := backgroundScheduler.Register(backgroundscheduler.Task{
			ID: "update_check", Name: "Release update check", Schedule: taskConfig.Schedule,
			Enabled: true, RetryOnFail: taskConfig.RetryOnFail, RetryDelay: taskRetryDelay(taskConfig.RetryDelay),
			Func: func(taskCtx context.Context) error {
				started := time.Now()
				srv.RecordScheduledTaskStart("update_check")
				buildTime, _ := strconv.ParseInt(BuildEpoch, 10, 64)
				checkCtx, checkCancel := context.WithTimeout(taskCtx, 20*time.Second)
				release, checkErr := updater.CheckWithDefer(checkCtx, nil, updaterReleaseURL, cfg.Server.Update.Branch, Version, buildTime, cfg.Server.Update.DeferDays, time.Now().UTC())
				checkCancel()
				if checkErr == nil {
					checkErr = saveUpdateCheckResult(taskCtx, db, cfg, release, time.Now().UTC())
				}
				if checkErr == nil && release != nil {
					lastNotified, found, readErr := database.GetAppSecret(taskCtx, db, "update_notified_version")
					if readErr != nil {
						checkErr = readErr
					} else if !found || lastNotified != release.TagName {
						log.Printf("Update available: %s (current: %s)", release.TagName, Version)
						manualCommand := "countries --update yes"
						if cfg.Server.Update.AutoInstall {
							if startedElevated && runtime.GOOS != "windows" {
								stageCtx, stageCancel := context.WithTimeout(taskCtx, 2*time.Minute)
								stageErr := updater.Stage(stageCtx, nil, release, updater.BinaryName(projectName, ""), projectName, dataDir)
								stageCancel()
								if stageErr != nil {
									checkErr = stageErr
									log.Printf("update.failed version=%q error=%q", release.TagName, stageErr.Error())
									recordUpdateAudit(logsDir, "update.failed", "error", "failure", map[string]any{"version": release.TagName})
									if notifyErr := emailManager.Notify("update_failed", map[string]string{"version": release.TagName, "new_version": release.TagName, "current_version": Version, "failure_stage": "stage", "reason": "update staging failed", "error": "update staging failed"}); notifyErr != nil {
										log.Printf("Could not send update failure notification: %v", notifyErr)
									}
								} else {
									recordUpdateAudit(logsDir, "update.staged", "info", "success", map[string]any{"version": release.TagName})
									log.Printf("Update staged: %s", release.TagName)
									if notifyErr := emailManager.Notify("update_staged", map[string]string{"version": release.TagName, "new_version": release.TagName, "current_version": Version, "command": "restart to apply"}); notifyErr != nil {
										log.Printf("Could not send update staged notification: %v", notifyErr)
									}
									select {
									case reasonChan <- "update restart":
									default:
									}
									cancel()
								}
							} else {
								manualCommand = "sudo countries --update yes"
								recordUpdateAudit(logsDir, "update.install_skipped", "warn", "success", map[string]any{"reason": "not_elevated", "version": release.TagName})
								log.Printf("Automatic update install skipped: server did not start elevated")
							}
						}
						if notifyErr := emailManager.Notify("update_available", map[string]string{"version": release.TagName, "new_version": release.TagName, "current_version": Version, "channel": cfg.Server.Update.Branch, "command": manualCommand}); notifyErr != nil {
							log.Printf("Could not send update notification: %v", notifyErr)
						}
						if secretErr := database.SetAppSecret(taskCtx, db, "update_notified_version", release.TagName, time.Now().UTC()); checkErr == nil {
							checkErr = secretErr
						}
					}
				}
				srv.RecordScheduledTaskEnd("update_check", time.Since(started), checkErr, time.Now())
				return checkErr
			},
		}); err != nil {
			log.Printf("Could not register update check task: %v", err)
		}
	}
	if taskConfig, ok := cfg.Server.Scheduler.Tasks["backup_daily"]; ok && taskConfig.Enabled {
		if backupSchedule == nil {
			log.Printf("Could not register daily backup task: %v", backupScheduleErr)
		} else if err := backgroundScheduler.Register(backgroundscheduler.Task{
			ID: "backup_daily", Name: "Daily backup", Schedule: taskConfig.Schedule,
			Enabled: true, RetryOnFail: taskConfig.RetryOnFail, RetryDelay: taskRetryDelay(taskConfig.RetryDelay),
			Func: func(taskCtx context.Context) error {
				started := time.Now()
				srv.RecordScheduledTaskStart("backup_daily")
				result, runErr := backupSchedule.RunDaily(taskCtx)
				if runErr == nil && result.Skipped {
					log.Printf("Daily backup skipped: %s", result.SkipReason)
				}
				srv.RecordScheduledTaskEnd("backup_daily", time.Since(started), runErr, time.Now())
				if runErr == nil && result.Full != nil {
					if notifyErr := emailManager.Notify("backup_complete", map[string]string{"filename": filepath.Base(result.Full.Path), "size": strconv.FormatInt(result.Full.Size, 10)}); notifyErr != nil {
						log.Printf("Could not send backup completion notification: %v", notifyErr)
					}
				}
				return runErr
			},
		}); err != nil {
			log.Printf("Could not register daily backup task: %v", err)
		}
	}
	if taskConfig, ok := cfg.Server.Scheduler.Tasks["backup_hourly"]; ok && taskConfig.Enabled {
		if backupSchedule == nil {
			log.Printf("Could not register hourly backup task: %v", backupScheduleErr)
		} else if err := backgroundScheduler.Register(backgroundscheduler.Task{
			ID: "backup_hourly", Name: "Hourly backup", Schedule: taskConfig.Schedule,
			Enabled: true, RetryOnFail: taskConfig.RetryOnFail, RetryDelay: taskRetryDelay(taskConfig.RetryDelay),
			Func: func(taskCtx context.Context) error {
				started := time.Now()
				srv.RecordScheduledTaskStart("backup_hourly")
				result, runErr := backupSchedule.RunHourly(taskCtx)
				if runErr == nil && result.Skipped {
					log.Printf("Hourly backup skipped: %s", result.SkipReason)
				}
				srv.RecordScheduledTaskEnd("backup_hourly", time.Since(started), runErr, time.Now())
				return runErr
			},
		}); err != nil {
			log.Printf("Could not register hourly backup task: %v", err)
		}
	}
	if taskConfig, ok := cfg.Server.Scheduler.Tasks["security_cleanup"]; ok && taskConfig.Enabled {
		if err := backgroundScheduler.Register(backgroundscheduler.Task{
			ID: "security_cleanup", Name: "Security report and retired key cleanup", Schedule: taskConfig.Schedule,
			Enabled: true, RetryOnFail: taskConfig.RetryOnFail, RetryDelay: taskRetryDelay(taskConfig.RetryDelay),
			Func: func(taskCtx context.Context) error {
				started := time.Now()
				srv.RecordScheduledTaskStart("security_cleanup")
				cleanupErr := runSecurityCleanup(taskCtx, db, configDir, logsDir, cfg.Server.Security.Reports.RetentionDays, time.Now().UTC())
				srv.RecordScheduledTaskEnd("security_cleanup", time.Since(started), cleanupErr, time.Now())
				return cleanupErr
			},
		}); err != nil {
			log.Printf("Could not register security cleanup task: %v", err)
		}
	}
	if len(cfg.Web.Security.Keyservers) > 0 {
		if taskConfig, ok := cfg.Server.Scheduler.Tasks["keyserver_retry"]; ok && taskConfig.Enabled {
			if err := backgroundScheduler.Register(backgroundscheduler.Task{
				ID: "keyserver_retry", Name: "PGP keyserver publication retries", Schedule: taskConfig.Schedule, Enabled: true, RetryOnFail: taskConfig.RetryOnFail, RetryDelay: taskRetryDelay(taskConfig.RetryDelay),
				Func: func(taskCtx context.Context) error {
					started := time.Now()
					srv.RecordScheduledTaskStart("keyserver_retry")
					retryErr := retryPGPPublication(taskCtx, cfg, db, configDir, time.Now().UTC())
					srv.RecordScheduledTaskEnd("keyserver_retry", time.Since(started), retryErr, time.Now())
					return retryErr
				},
			}); err != nil {
				log.Printf("Could not register PGP keyserver retry task: %v", err)
			}
		}
	}
	if taskConfig, ok := cfg.Server.Scheduler.Tasks["log_rotation"]; ok && taskConfig.Enabled {
		if err := backgroundScheduler.Register(backgroundscheduler.Task{
			ID: "log_rotation", Name: "Log rotation", Schedule: taskConfig.Schedule,
			Enabled: true, RetryOnFail: taskConfig.RetryOnFail, RetryDelay: taskRetryDelay(taskConfig.RetryDelay),
			Func: func(taskCtx context.Context) error {
				started := time.Now()
				srv.RecordScheduledTaskStart("log_rotation")
				rotationErr := taskCtx.Err()
				if rotationErr == nil {
					rotationErr = rotateSchedulerLog(time.Now())
				}
				srv.RecordScheduledTaskEnd("log_rotation", time.Since(started), rotationErr, time.Now())
				return rotationErr
			},
		}); err != nil {
			log.Printf("Could not register log rotation task: %v", err)
		}
	}
	if taskConfig, ok := cfg.Server.Scheduler.Tasks["disk_check"]; ok && taskConfig.Enabled && cfg.Server.Notifications.DiskLow.Enabled {
		if err := backgroundScheduler.Register(backgroundscheduler.Task{
			ID: "disk_check", Name: "Disk space check", Schedule: taskConfig.Schedule,
			Enabled: true, RetryOnFail: taskConfig.RetryOnFail, RetryDelay: taskRetryDelay(taskConfig.RetryDelay),
			Func: func(taskCtx context.Context) error {
				started := time.Now()
				srv.RecordScheduledTaskStart("disk_check")
				var diskErr error
				if backupSchedule != nil {
					diskErr = backupSchedule.DiskCheck(taskCtx)
				}
			if diskErr == nil {
					diskErr = diskMonitor.Check(taskCtx, dataDir, logsDir, backupDirResolved, emailManager)
				}
				srv.RecordScheduledTaskEnd("disk_check", time.Since(started), diskErr, time.Now())
				return diskErr
			},
		}); err != nil {
			log.Printf("Could not register disk check task: %v", err)
		}
	}
	sslRenewalSchedule := "0 3 * * *"
	sslRenewalRetry := time.Hour
	if taskConfig, ok := cfg.Server.Scheduler.Tasks["ssl_renewal"]; ok {
		if strings.TrimSpace(taskConfig.Schedule) != "" {
			sslRenewalSchedule = taskConfig.Schedule
		}
		sslRenewalRetry = taskRetryDelay(taskConfig.RetryDelay)
	}
	if err := backgroundScheduler.Register(backgroundscheduler.Task{
		ID: "ssl_renewal", Name: "SSL certificate renewal", Schedule: sslRenewalSchedule,
		Enabled: true, RetryOnFail: true, RetryDelay: sslRenewalRetry,
		Func: func(taskCtx context.Context) error {
			started := time.Now()
			srv.RecordScheduledTaskStart("ssl_renewal")
			renewalErr := sslManager.RenewManagedCertificate(taskCtx, sslDomains(cfg))
			srv.RecordScheduledTaskEnd("ssl_renewal", time.Since(started), renewalErr, time.Now())
			if renewalErr != nil {
				log.Printf("SSL certificate renewal failed: %v", renewalErr)
			}
			return renewalErr
		},
	}); err != nil {
		log.Printf("Could not register SSL renewal task: %v", err)
	}
	if err := updateSchedulerConfiguration(backgroundScheduler, cfg.Server.Scheduler); err != nil {
		log.Printf("Could not apply initial scheduler configuration: %v", err)
		return 70
	}
	if schedulerMaintenanceRunID != "" {
		if err := backgroundScheduler.Restore(ctx); err != nil {
			log.Printf("Could not restore scheduler state for maintenance run: %v", err)
			return 1
		}
		if err := runSchedulerMaintenanceTask(backgroundScheduler, schedulerMaintenanceRunID, logsDir); err != nil {
			log.Printf("Scheduler task %q failed: %v", schedulerMaintenanceRunID, err)
			return 1
		}
		return 0
	}
	backgroundScheduler.Start()
	srv.SetScheduler(backgroundScheduler)

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	go func() {
		for sig := range sigChan {
			switch sig {
			case syscall.SIGHUP:
				log.Println("Received SIGHUP, reloading configuration...")
				if err := configWatcher.ReloadNow(); err != nil {
					log.Printf("Failed to reload configuration: %v", err)
				}
			default:
				log.Printf("Received signal %v, shutting down...", sig)
				select {
				case reasonChan <- "signal":
				default:
				}
				stopListener()
				cancel()
				return
			}
		}
	}()

	primaryAddr := httpAddr
	if primaryAddr == "" {
		primaryAddr = httpsAddr
	}
	startupURLs := make([]string, 0, 2)
	if portNumber, err := strconv.Atoi(httpPort); err == nil && portNumber > 0 {
		if displayURL := network.GetDisplayURL(projectName, portNumber, false); displayURL != "" {
			startupURLs = append(startupURLs, displayURL)
		}
	}
	if portNumber, err := strconv.Atoi(httpsPort); err == nil && portNumber > 0 {
		if displayURL := network.GetDisplayURL(projectName, portNumber, true); displayURL != "" {
			startupURLs = append(startupURLs, displayURL)
		}
	}
	if len(startupURLs) == 0 {
		unresolvedFQDNWarning.Do(func() { log.Printf("WARN: could not resolve server FQDN; display URLs are unavailable") })
	}
	var forceColor *bool
	if !strings.EqualFold(strings.TrimSpace(*color), "auto") {
		value, _ := config.ParseBool(*color, false)
		forceColor = &value
	}
	var setupToken string
	for _, key := range cfg.GeneratedSecrets {
		if key == "server.token" {
			setupToken = cfg.Server.Token
			break
		}
	}
	torStatus, i2pStatus := waitForStartupOverlayAddresses(ctx, overlayManager, overlayManager.TorBinaryFound(), cfg.Server.I2P.Enabled)
	var torOnion, i2pAddress string
	if torStatus.Enabled && torStatus.Running {
		torOnion = torStatus.Hostname
	}
	if i2pStatus.Enabled && i2pStatus.Running {
		i2pAddress = i2pStatus.Hostname
	}
	smtp := emailManager.Sender.Config
	smtpAddress := ""
	if cfg.Server.Notifications.Email.Enabled && smtp.Host != "" {
		smtpAddress = net.JoinHostPort(smtp.Host, strconv.Itoa(smtp.Port))
	}
	var outputColor, outputEmoji *bool
	if cfg.Output.ColorSet {
		outputColor = &cfg.Output.Color
	}
	if cfg.Output.EmojiSet {
		outputEmoji = &cfg.Output.Emoji
	}
	banner.PrintServerStartupBanner(banner.ServerBannerInfo{
		AppName: projectName, Version: Version, AppMode: appmode.GetAppModeString(),
		StartupDatetime: time.Now().In(serverTimezone()).Format("January 02, 2006 at 15:04:05 MST"),
		URLs:            startupURLs, OnionAddress: torOnion, I2PAddress: i2pAddress, SMTPAddress: smtpAddress,
		SetupToken: setupToken, ForceColor: forceColor, OutputColor: outputColor, OutputEmoji: outputEmoji, Lang: cfg.Lang,
	})
	startupServer.SetStartupDelegate(srv)
	if offlineDatabase != nil {
		_ = database.Close(offlineDatabase)
		offlineDatabase = nil
	}
	log.Printf("Starting countries server on %s", primaryAddr)
	ready, runErr := waitForListener(ctx, primaryAddr, serverDone)
	if ready && pendingUpdateAttempt {
		isTLS := httpAddr == ""
		if readinessErr := checkLocalUpdateReadiness(primaryAddr, isTLS); readinessErr != nil {
			log.Printf("update.readiness_failed error=%q", readinessErr.Error())
			return 70
		}
	}
	started := ready
	if ready {
		if pendingUpdateAttempt {
			if readyErr := updater.MarkUpdateReady(dataDir, Version); readyErr != nil {
				log.Fatalf("Failed to record update readiness: %v", readyErr)
			}
			if runtime.GOOS != "windows" {
				recordUpdateAudit(logsDir, "update.installed", "info", "success", map[string]any{"previous_version": pendingUpdatePreviousVersion, "attempted_version": Version})
				if notifyErr := emailManager.Notify("update_installed", map[string]string{"version": Version, "new_version": Version, "previous_version": pendingUpdatePreviousVersion}); notifyErr != nil {
					log.Printf("Could not send update installed notification: %v", notifyErr)
				}
			}
		}
		log.Printf("server.ready address=%q version=%q mode=%q", primaryAddr, Version, cfg.Server.Mode)
		if notifyErr := emailManager.Notify("startup", map[string]string{"hostname": notificationHostname(), "version": Version, "mode": cfg.Server.Mode, "timestamp": time.Now().UTC().Format(time.RFC3339)}); notifyErr != nil {
			log.Printf("Could not send startup notification: %v", notifyErr)
		}
		select {
		case runErr = <-serverDone:
		case <-ctx.Done():
			runErr = <-serverDone
		}
	}
	gracefulShutdown := ctx.Err() != nil
	backgroundScheduler.Stop()
	srv.SetSchedulerRunning(false)
	if err := srv.CloseCache(); err != nil {
		log.Printf("WARN: failed to flush rate-limit counters or close cache: %v", err)
	}
	cancel()
	overlayManager.Close()
	<-healthRefreshDone
	if err := srv.FlushHealth(context.Background()); err != nil {
		log.Printf("Could not flush health statistics: %v", err)
	}
	shutdownReason := ""
	if gracefulShutdown && started {
		shutdownReason = "signal"
		select {
		case shutdownReason = <-reasonChan:
		default:
		}
		log.Printf("server.stopped reason=%q", shutdownReason)
		emailManager.Sender.Config.Timeout = 5 * time.Second
		if notifyErr := emailManager.Notify("shutdown", map[string]string{"hostname": notificationHostname(), "version": Version, "mode": cfg.Server.Mode, "reason": shutdownReason, "timestamp": time.Now().UTC().Format(time.RFC3339)}); notifyErr != nil {
			log.Printf("Could not send shutdown notification: %v", notifyErr)
		}
	}
	if runErr != nil {
		log.Printf("Server error: %v", runErr)
		return 1
	}
	if shutdownReason == "update restart" {
		return 75
	}
	return 0
}

func maintenanceRecoveryCause(previous auditlog.MaintenanceAuditState) string {
	if previous.Active {
		return "operator_restart"
	}
	return "self_healing"
}

func preScanCommandHelp(args []string) bool {
	for index := 0; index < len(args); index++ {
		name, value, hasValue := strings.Cut(args[index], "=")
		if name != "--shell" && name != "--service" && name != "--maintenance" && name != "--update" {
			continue
		}
		if !hasValue && index+1 < len(args) {
			value = args[index+1]
		}
		if value != "--help" && value != "-h" && value != "help" {
			continue
		}
		switch name {
		case "--shell":
			_ = runServerShell("help", "")
		case "--service":
			fmt.Println("Service commands: start, stop, restart, reload, status, --install, --uninstall, --disable")
		case "--maintenance":
			fmt.Println("Maintenance commands: backup, restore, update, mode, setup, pgp, security, secret, token, data, compliance, scheduler, email, tor")
		case "--update":
			fmt.Println("Update commands: check, yes, branch {stable|beta|devel}")
		}
		return true
	}
	return false
}

func recordUpdateAudit(logDir, eventName, severity, result string, details map[string]any) {
	err := auditlog.WriteAndMirror(logDir, auditMirrorDB, auditlog.Event{
		Event: eventName, Category: "update", Severity: severity,
		Actor: auditlog.Actor{Type: "system", ID: projectName}, Result: result, Details: details,
	}, time.Now().UTC())
	if err != nil {
		log.Printf("Could not record audit event %s: %v", eventName, err)
	}
}

func recordDatabaseMirrorAudit(logDir, eventName, severity string, details map[string]any) {
	result := "success"
	if eventName == "db.degraded" {
		result = "failure"
	}
	if err := auditlog.WriteAndMirror(logDir, auditMirrorDB, auditlog.Event{
		Event: eventName, Category: "database", Severity: severity,
		Actor: auditlog.Actor{Type: "system", ID: projectName}, Result: result, Details: details,
	}, time.Now().UTC()); err != nil {
		log.Printf("Could not record database mirror event %s: %v", eventName, err)
	}
}

func recordConfigSecretAudit(logDir, key string) {
	if err := auditlog.WriteAndMirror(logDir, auditMirrorDB, auditlog.Event{
		Event: "config.secret_generated", Category: "config", Severity: "info",
		Actor: auditlog.Actor{Type: "system", ID: projectName}, Result: "success",
		Details: map[string]any{"key": key},
	}, time.Now().UTC()); err != nil {
		log.Printf("Could not record generated config secret event: %v", err)
	}
}

func recordSelfHealingExhaustedAudit(logDir, reason string, attempts int) {
	if err := auditlog.WriteAndMirror(logDir, auditMirrorDB, auditlog.Event{
		Event: "server.self_healing_exhausted", Category: "server", Severity: "critical",
		Actor: auditlog.Actor{Type: "system", ID: projectName}, Result: "failure",
		Details: map[string]any{"reason": reason, "attempts": attempts},
	}, time.Now().UTC()); err != nil {
		log.Printf("Could not record self-healing exhaustion audit event: %v", err)
	}
}

func serverTimezone() *time.Location {
	name := strings.TrimSpace(os.Getenv("TZ"))
	if name == "" {
		name = "America/New_York"
	}
	location, err := time.LoadLocation(name)
	if err != nil {
		log.Printf("WARN: invalid server timezone %q; using America/New_York", name)
		location, _ = time.LoadLocation("America/New_York")
	}
	if location == nil {
		return time.FixedZone("UTC", 0)
	}
	return location
}

func waitForStartupOverlayAddresses(ctx context.Context, manager *overlay.Manager, torEnabled, i2pEnabled bool) (overlay.TorStatus, overlay.I2PStatus) {
	if manager == nil {
		return overlay.TorStatus{}, overlay.I2PStatus{}
	}
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		torStatus, i2pStatus := manager.TorStatus(), manager.I2PStatus()
		torReady := !torEnabled || torStatus.Hostname != "" || torStatus.Status == "unavailable"
		i2pReady := !i2pEnabled || i2pStatus.Hostname != "" || i2pStatus.Status == "unavailable" || i2pStatus.State == "no_provider" || i2pStatus.State == "error"
		if torReady && i2pReady {
			return torStatus, i2pStatus
		}
		select {
		case <-ctx.Done():
			return torStatus, i2pStatus
		case <-deadline.C:
			return torStatus, i2pStatus
		case <-ticker.C:
		}
	}
}

func maybeEscalateSystemService(command string, alreadyElevated bool) bool {
	if alreadyElevated || !service.SystemServiceTarget(command) || !term.IsTerminal(int(os.Stdin.Fd())) {
		return false
	}
	if !service.CanElevate() {
		return false
	}
	fmt.Printf("Manage the system service with administrator privileges? [Y/n] ")
	var response string
	if _, err := fmt.Scanln(&response); err != nil && !errors.Is(err, io.EOF) {
		return false
	}
	if response != "" && !strings.EqualFold(response, "y") && !strings.EqualFold(response, "yes") {
		return false
	}
	if service.Elevate(os.Args) == nil {
		return true
	}
	return false
}

func taskRetryDelay(value string) time.Duration {
	delay, err := time.ParseDuration(value)
	if err != nil || delay <= 0 {
		return time.Hour
	}
	return delay
}

func probeDatabaseHandles(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return fmt.Errorf("database handle is unavailable")
	}
	for handle := 0; handle < 2; handle++ {
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		connection, err := db.Conn(probeCtx)
		if err != nil {
			cancel()
			return err
		}
		var result int
		err = connection.QueryRowContext(probeCtx, "SELECT 1").Scan(&result)
		closeErr := connection.Close()
		cancel()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}

func runSecurityCleanup(ctx context.Context, db *sql.DB, configDir, logsDir string, retentionDays int, now time.Time) error {
	if retentionDays <= 0 {
		retentionDays = 365
	}
	cutoff := now.AddDate(0, 0, -retentionDays)
	if err := database.Write(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM security_reports WHERE closed_at IS NOT NULL AND closed_at <= ?`, cutoff)
		return err
	}); err != nil {
		return fmt.Errorf("delete expired closed security reports: %w", err)
	}
	if err := CleanupExpiredSecretRotationRows(ctx, db, logsDir, now); err != nil {
		return fmt.Errorf("clean up expired secret rotation data: %w", err)
	}
	retiredKey := filepath.Join(configDir, "security", "pgp.priv.old.asc.enc")
	info, err := os.Stat(retiredKey)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect retired PGP key: %w", err)
	}
	if now.Sub(info.ModTime()) < 30*24*time.Hour {
		return nil
	}
	if err := os.Remove(retiredKey); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove expired retired PGP key: %w", err)
	}
	return nil
}

func waitForListener(ctx context.Context, address string, serverDone <-chan error) (bool, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return false, err
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	probeAddress := net.JoinHostPort(host, port)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	timeout := time.NewTimer(30 * time.Second)
	defer timeout.Stop()
	for {
		connection, dialErr := net.DialTimeout("tcp", probeAddress, 250*time.Millisecond)
		if dialErr == nil {
			_ = connection.Close()
			return true, nil
		}
		select {
		case runErr := <-serverDone:
			return false, runErr
		case <-ctx.Done():
			return false, nil
		case <-timeout.C:
			return false, fmt.Errorf("listener did not bind within 30 seconds: %w", dialErr)
		case <-ticker.C:
		}
	}
}

func checkLocalUpdateReadiness(address string, isTLS bool) error {
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	if isTLS {
		return nil
	}
	return checkHealth(port)
}

func safeDatabaseStartupFailure(err error) string {
	if err == nil {
		return "database check failed"
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "schema") || strings.Contains(message, "migrat") {
		return err.Error()
	}
	return "database connection or health check failed"
}

func prepareNotificationManager(cfg *config.Config, configPath, configDir string) (*notifications.Manager, error) {
	email := &cfg.Server.Notifications.Email
	smtp := resolveSMTPConfig(email.SMTP, func(candidate config.SMTPConfig) (string, int, bool) {
		return detectSMTP(candidate, notificationFQDN(cfg))
	})
	if email.SMTP.Host == "" && smtp.Host != "" {
		log.Printf("Detected SMTP server %s:%d", smtp.Host, smtp.Port)
	}
	if ip := privateSMTPAddress(smtp.Host); ip != "" && smtp.TLS != "none" {
		log.Printf("SMTP host %s is a private address: TLS certificate verification skipped", ip)
	}
	sender := notifications.Sender{Config: smtpSenderConfig(smtp)}
	var checkErr error
	if smtp.Host == "" {
		email.Enabled = false
		log.Printf("SMTP not configured; email notifications disabled")
	} else if checkErr = sender.Check(); checkErr != nil {
		email.Enabled = false
	} else {
		email.Enabled = true
	}
	return &notifications.Manager{
		Config: cfg, Templates: server.EmailTemplateFS(), OverrideDir: filepath.Join(configDir, "template", "email"),
		ProjectName: projectName, FQDN: notificationFQDN(cfg), Hostname: notificationHostname(), Version: Version, Mode: cfg.Server.Mode, Sender: sender,
	}, checkErr
}

func smtpSenderConfig(smtp config.SMTPConfig) notifications.SMTPConfig {
	return notifications.SMTPConfig{Host: smtp.Host, Port: smtp.Port, Username: smtp.Username, Password: smtp.Password, TLS: smtp.TLS}
}

func updateSchedulerConfiguration(scheduler *backgroundscheduler.Scheduler, cfg config.SchedulerConfig) error {
	catchUpWindow, err := time.ParseDuration(cfg.CatchUpWindow)
	if err != nil {
		return fmt.Errorf("parse scheduler catch-up window: %w", err)
	}
	tasks := make(map[string]backgroundscheduler.TaskConfiguration, len(cfg.Tasks))
	for id, task := range cfg.Tasks {
		retryDelay := time.Duration(0)
		if strings.TrimSpace(task.RetryDelay) != "" {
			retryDelay, err = time.ParseDuration(task.RetryDelay)
			if err != nil {
				return fmt.Errorf("parse scheduler task %s retry delay: %w", id, err)
			}
		}
		var timeout time.Duration
		if strings.TrimSpace(task.Timeout) != "" {
			timeout, err = time.ParseDuration(task.Timeout)
			if err != nil || timeout <= 0 {
				return fmt.Errorf("parse scheduler task %s timeout: invalid duration %q", id, task.Timeout)
			}
		}
		tasks[id] = backgroundscheduler.TaskConfiguration{
			Enabled: task.Enabled, Schedule: task.Schedule, RetryOnFail: task.RetryOnFail, RetryDelay: retryDelay, Timeout: timeout,
		}
	}
	return scheduler.UpdateConfiguration(cfg.Timezone, catchUpWindow, tasks)
}

func runSelfHealthProbe(ctx context.Context, address, httpPort, httpsPort, baseURL string) error {
	host := strings.Trim(strings.TrimSpace(address), "[]")
	parsed := net.ParseIP(host)
	if parsed == nil {
		host = "127.0.0.1"
	} else if parsed.To4() != nil {
		host = "127.0.0.1"
	} else {
		host = "::1"
	}
	port, scheme := httpPort, "http"
	if strings.TrimSpace(httpsPort) != "" {
		port, scheme = httpsPort, "https"
	}
	if strings.TrimSpace(port) == "" {
		return fmt.Errorf("health probe has no bound listener port")
	}
	path := strings.TrimRight(strings.TrimSpace(baseURL), "/") + api.APIPath("server/healthz")
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+net.JoinHostPort(host, port)+path, nil)
	if err != nil {
		return fmt.Errorf("build self health request: %w", err)
	}
	transport := &http.Transport{Proxy: nil}
	if scheme == "https" {
		// The probe targets this process's local TLS listener, not a public certificate name.
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
	defer transport.CloseIdleConnections()
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("self health request failed: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusServiceUnavailable {
		return fmt.Errorf("self health request returned HTTP %d", response.StatusCode)
	}
	return nil
}

func notificationFQDN(cfg *config.Config) string {
	if cfg != nil {
		if configured := strings.TrimSpace(cfg.Server.FQDN); configured != "" {
			return configured
		}
	}
	host := network.GetFQDN(projectName)
	if host == "" {
		unresolvedFQDNWarning.Do(func() { log.Printf("WARN: could not resolve server FQDN; URLs will be omitted") })
	}
	return host
}

func notificationHostname() string {
	host, err := os.Hostname()
	if err == nil && strings.TrimSpace(host) != "" {
		return strings.TrimSpace(host)
	}
	return "localhost"
}

const smtpAutodetectTimeout = time.Second

func detectSMTP(smtp config.SMTPConfig, fqdn string) (string, int, bool) {
	return detectSMTPWithCheck(smtp, fqdn, func(probe notifications.SMTPConfig) error {
		return (notifications.Sender{Config: probe}).Check()
	})
}

func resolveSMTPConfig(configured config.SMTPConfig, detect func(config.SMTPConfig) (string, int, bool)) config.SMTPConfig {
	resolved := configured
	if strings.TrimSpace(configured.Host) == "" && detect != nil {
		if host, port, ok := detect(configured); ok {
			resolved.Host, resolved.Port = host, port
		}
	}
	return resolved
}

func detectSMTPWithCheck(smtp config.SMTPConfig, fqdn string, check func(notifications.SMTPConfig) error) (string, int, bool) {
	hosts := []string{"127.0.0.1", "172.17.0.1", defaultGatewayIPv4(), fqdn, globalIPv4()}
	if fqdn != "localhost" {
		hosts = append(hosts, "mail."+fqdn, "smtp."+fqdn)
	}
	seen := make(map[string]bool)
	for _, host := range hosts {
		host = strings.TrimSpace(host)
		if host == "" || seen[host] {
			continue
		}
		seen[host] = true
		for _, port := range []int{25, 465, 587} {
			probe := smtp
			probe.Host, probe.Port = host, port
			sender := smtpSenderConfig(probe)
			sender.Timeout = smtpAutodetectTimeout
			if check(sender) == nil {
				return host, port, true
			}
		}
	}
	return "", 0, false
}

func defaultGatewayIPv4() string {
	data, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return ""
	}
	for index, line := range strings.Split(string(data), "\n") {
		if index == 0 {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[1] != "00000000" {
			continue
		}
		flags, parseErr := strconv.ParseUint(fields[3], 16, 32)
		if parseErr != nil || flags&2 == 0 {
			continue
		}
		gateway, parseErr := strconv.ParseUint(fields[2], 16, 32)
		if parseErr == nil {
			return fmt.Sprintf("%d.%d.%d.%d", gateway&255, (gateway>>8)&255, (gateway>>16)&255, (gateway>>24)&255)
		}
	}
	return ""
}

func globalIPv4() string {
	interfaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, networkInterface := range interfaces {
		addresses, _ := networkInterface.Addrs()
		for _, address := range addresses {
			ip, _, err := net.ParseCIDR(address.String())
			if err != nil || ip.To4() == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
				continue
			}
			return ip.String()
		}
	}
	return ""
}

func yamlMappingValue(mapping *yaml.Node, key string, create bool) *yaml.Node {
	if mapping.Kind != yaml.MappingNode {
		mapping.Kind, mapping.Tag = yaml.MappingNode, "!!map"
	}
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		if mapping.Content[index].Value == key {
			return mapping.Content[index+1]
		}
	}
	if !create {
		return nil
	}
	keyNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
	valueNode := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	mapping.Content = append(mapping.Content, keyNode, valueNode)
	return valueNode
}

func yamlSetMappingValue(mapping *yaml.Node, key string, value *yaml.Node) {
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		if mapping.Content[index].Value == key {
			mapping.Content[index+1] = value
			return
		}
	}
	mapping.Content = append(mapping.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
}

func runEmailCommand(args []string, cfg *config.Config, configPath, configDir string) error {
	if len(args) == 0 || args[0] != "test" {
		return fmt.Errorf("usage: countries email test [--to ADDRESS] [--dry-run]")
	}
	recipient := ""
	dryRun := false
	for index := 1; index < len(args); index++ {
		switch args[index] {
		case "--dry-run":
			dryRun = true
		case "--to":
			if index+1 >= len(args) {
				return fmt.Errorf("--to requires an address")
			}
			index++
			recipient = args[index]
		default:
			return fmt.Errorf("unknown email test option %q", args[index])
		}
	}
	if dryRun {
		manager := &notifications.Manager{Config: cfg, Templates: server.EmailTemplateFS(), OverrideDir: filepath.Join(configDir, "template", "email"), ProjectName: projectName, FQDN: notificationFQDN(cfg), Hostname: notificationHostname(), Version: Version, Mode: cfg.Server.Mode}
		results, err := manager.DryRun()
		if err != nil {
			return err
		}
		for _, result := range results {
			fmt.Println(result)
		}
		return nil
	}
	manager, checkErr := prepareNotificationManager(cfg, configPath, configDir)
	if checkErr != nil || !cfg.Server.Notifications.Email.Enabled {
		return fmt.Errorf("email test requires a valid SMTP configuration")
	}
	if recipient == "" {
		recipient = cfg.Server.Notifications.Email.ReplyTo
	}
	subject, err := manager.SendTest(recipient)
	if err != nil {
		return err
	}
	fmt.Printf("Sent test email to %s using template test: %s\n", recipient, subject)
	return nil
}

func privateSMTPAddress(host string) string {
	ip := net.ParseIP(strings.TrimSpace(host))
	if ip == nil {
		return ""
	}
	if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return ip.String()
	}
	if ip.To4() != nil {
		if ip[12] == 100 && ip[13]&0xc0 == 64 {
			return ip.String()
		}
	}
	return ""
}

type diskVolumeState struct {
	Low        bool
	LastNotice time.Time
}

type diskLowMonitor struct {
	mu        sync.Mutex
	threshold int
	repeat    time.Duration
	volumes   map[string]diskVolumeState
	status    string
	usage     func(string) (*disk.UsageStat, error)
}

func newDiskLowMonitor(threshold int, repeatText string) *diskLowMonitor {
	repeat, err := time.ParseDuration(repeatText)
	if err != nil || repeat <= 0 {
		repeat = 24 * time.Hour
	}
	if threshold < 1 || threshold > 100 {
		threshold = 85
	}
	return &diskLowMonitor{threshold: threshold, repeat: repeat, volumes: make(map[string]diskVolumeState), status: "ok", usage: disk.Usage}
}

func (m *diskLowMonitor) Status() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

func (m *diskLowMonitor) Check(ctx context.Context, dataDir, logsDir, backupDir string, manager *notifications.Manager) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	partitions, _ := disk.Partitions(false)
	paths := []string{dataDir, logsDir, backupDir}
	seen := make(map[string]bool)
	var pending []struct {
		volume string
		path   string
		used   float64
		free   uint64
	}
	for _, requested := range paths {
		path := existingDiskPath(requested)
		usage, err := m.usage(path)
		if err != nil {
			m.setStatus("error")
			return fmt.Errorf("read disk usage for %s: %w", requested, err)
		}
		volume := diskVolumeForPath(path, partitions)
		if seen[volume] {
			continue
		}
		seen[volume] = true
		pending = append(pending, struct {
			volume string
			path   string
			used   float64
			free   uint64
		}{volume: volume, path: requested, used: usage.UsedPercent, free: usage.Free})
	}

	now := time.Now().UTC()
	var low bool
	var notices []struct {
		path string
		used float64
		free uint64
	}
	m.mu.Lock()
	for _, current := range pending {
		state, exists := m.volumes[current.volume]
		if current.used >= float64(m.threshold) {
			low = true
			if !exists || !state.Low || now.Sub(state.LastNotice) >= m.repeat {
				state = diskVolumeState{Low: true, LastNotice: now}
				m.volumes[current.volume] = state
				notices = append(notices, struct {
					path string
					used float64
					free uint64
				}{path: current.path, used: current.used, free: current.free})
				continue
			}
			state.Low = true
			m.volumes[current.volume] = state
			continue
		}
		if exists && state.Low && current.used <= float64(m.threshold-5) {
			delete(m.volumes, current.volume)
			log.Printf("disk.space_recovered path=%q volume=%q used_percent=%.1f", current.path, current.volume, current.used)
		}
	}
	if low {
		m.status = "degraded"
	} else {
		m.status = "ok"
	}
	m.mu.Unlock()

	for _, notice := range notices {
		log.Printf("disk.space_low path=%q used_percent=%.1f threshold_percent=%d free_bytes=%d", notice.path, notice.used, m.threshold, notice.free)
		values := map[string]string{
			"path": notice.path, "used_percent": fmt.Sprintf("%.1f", notice.used), "free": humanBytes(notice.free),
			"threshold_percent": strconv.Itoa(m.threshold),
		}
		if err := manager.Notify("disk_low", values); err != nil {
			log.Printf("Could not send disk low notification: %v", err)
		}
	}
	return nil
}

func (m *diskLowMonitor) setStatus(status string) {
	m.mu.Lock()
	m.status = status
	m.mu.Unlock()
}

func existingDiskPath(path string) string {
	path = filepath.Clean(path)
	for {
		if _, err := os.Stat(path); err == nil {
			return path
		}
		parent := filepath.Dir(path)
		if parent == path {
			return path
		}
		path = parent
	}
}

func diskVolumeForPath(path string, partitions []disk.PartitionStat) string {
	best := ""
	for _, partition := range partitions {
		mount := filepath.Clean(partition.Mountpoint)
		relative, err := filepath.Rel(mount, path)
		if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && len(mount) > len(best) {
			best = mount
		}
	}
	if best != "" {
		return best
	}
	return filepath.Clean(path)
}

func humanBytes(value uint64) string {
	const unit = 1024
	if value < unit {
		return fmt.Sprintf("%d B", value)
	}
	amount, exponent := float64(value), 0
	for amount >= unit && exponent < 5 {
		amount /= unit
		exponent++
	}
	return fmt.Sprintf("%.1f %sB", amount, "KMGTPE"[exponent-1:exponent])
}

func notifySchedulerFailure(manager *notifications.Manager, task string, err error) {
	if err == nil {
		return
	}
	log.Printf("scheduler.task_failed task=%q error=%q", task, err.Error())
	if notifyErr := manager.Notify("scheduler_error", map[string]string{"task_name": task, "error": err.Error(), "next_run": "scheduled retry"}); notifyErr != nil {
		log.Printf("Could not send scheduler error notification: %v", notifyErr)
	}
}

func notifyScheduledTaskFailure(manager *notifications.Manager, task backgroundscheduler.Task, err error) {
	if err == nil {
		return
	}
	values := map[string]string{"error": err.Error(), "timestamp": time.Now().UTC().Format(time.RFC3339)}
	if task.ID == "backup_daily" || task.ID == "backup_hourly" {
		if notifyErr := manager.Notify("backup_failed", values); notifyErr != nil {
			log.Printf("Could not send backup failure notification: %v", notifyErr)
		}
		return
	}
	if task.ID == "ssl_renewal" {
		if notifyErr := manager.Notify("ssl_renewal_failed", values); notifyErr != nil {
			log.Printf("Could not send SSL renewal notification: %v", notifyErr)
		}
		return
	}
	nextRun := ""
	if !task.NextRun.IsZero() {
		nextRun = task.NextRun.UTC().Format(time.RFC3339)
	}
	if notifyErr := manager.Notify("scheduler_error", map[string]string{
		"task_name": task.Name,
		"error":     err.Error(),
		"next_run":  nextRun,
	}); notifyErr != nil {
		log.Printf("Could not send scheduler error notification: %v", notifyErr)
	}
}

func writeScheduledTaskAudit(logsDir, taskID string, taskErr error) error {
	result := "success"
	severity := "info"
	message := ""
	if taskErr != nil {
		result = "failure"
		severity = "error"
		message = taskErr.Error()
	}
	return auditlog.WriteAndMirror(logsDir, auditMirrorDB, auditlog.Event{
		Event: "scheduler.task_run", Category: "server", Severity: severity,
		Actor:   auditlog.Actor{Type: "system", ID: projectName},
		Details: map[string]any{"task_id": taskID, "error": message},
		Result:  result, Source: "scheduler",
	}, time.Now().UTC())
}

func resolveRuntimeMode(cliMode, envMode, configured string) string {
	if strings.TrimSpace(cliMode) != "" {
		return cliMode
	}
	if strings.TrimSpace(envMode) != "" {
		return envMode
	}
	return configured
}

func runServerShell(command, shell string) error {
	binary := filepath.Base(os.Args[0])
	if shell == "" {
		shell = filepath.Base(os.Getenv("SHELL"))
	}
	if shell == "" || shell == "." || shell == "/" {
		shell = "bash"
	}
	if command == "help" || command == "--help" || command == "-h" {
		_, err := fmt.Fprintf(os.Stdout, "%s shell integration:\n  --shell completions [SHELL]  Print shell completions\n  --shell init [SHELL]         Print shell init command\n  SHELL: bash, zsh, fish, sh, dash, ksh, powershell, pwsh\n", binary)
		return err
	}
	if command != "completions" && command != "init" {
		return fmt.Errorf("usage: --shell [completions|init|help] [SHELL]")
	}
	supported := map[string]bool{"bash": true, "zsh": true, "fish": true, "sh": true, "dash": true, "ksh": true, "powershell": true, "pwsh": true}
	if !supported[shell] {
		return fmt.Errorf("unsupported shell %q", shell)
	}
	quoted := "'" + strings.ReplaceAll(binary, "'", "'\\''") + "'"
	if command == "init" {
		switch shell {
		case "bash", "zsh":
			_, err := fmt.Fprintf(os.Stdout, "source <(%s --shell completions %s)\n", quoted, shell)
			return err
		case "fish":
			_, err := fmt.Fprintf(os.Stdout, "%s --shell completions fish | source\n", quoted)
			return err
		case "sh", "dash", "ksh":
			_, err := fmt.Fprintf(os.Stdout, "eval \"$(%s --shell completions %s)\"\n", quoted, shell)
			return err
		default:
			_, err := fmt.Fprintf(os.Stdout, "Invoke-Expression (& '%s' --shell completions %s)\n", strings.ReplaceAll(binary, "'", "''"), shell)
			return err
		}
	}
	commands := "--help --version --status --shell --service --maintenance --update --config --data --cache --log --backup --pid --address --port --baseurl --daemon --debug --color --lang --mode"
	function := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, binary)
	switch shell {
	case "bash":
		_, err := fmt.Fprintf(os.Stdout, "_%s_complete() {\n  local cur=\"${COMP_WORDS[COMP_CWORD]}\"\n  COMPREPLY=( $(compgen -W %q -- \"$cur\") )\n}\ncomplete -F _%s_complete %s\n", function, commands, function, quoted)
		return err
	case "zsh":
		_, err := fmt.Fprintf(os.Stdout, "#compdef %s\n_arguments '*:argument:(%s)'\n", binary, commands)
		return err
	case "fish":
		_, err := fmt.Fprintf(os.Stdout, "complete -c %s -f -a '%s'\n", binary, strings.ReplaceAll(commands, " ", " "))
		return err
	case "powershell", "pwsh":
		_, err := fmt.Fprintf(os.Stdout, "Register-ArgumentCompleter -Native -CommandName '%s' -ScriptBlock { param($wordToComplete) '%s'.Split(' ') | Where-Object { $_ -like \"$wordToComplete*\" } }\n", strings.ReplaceAll(binary, "'", "''"), commands)
		return err
	default:
		_, err := fmt.Fprintf(os.Stdout, "_%s_complete() { COMPREPLY=%q; }\n", function, commands)
		return err
	}
}

func printHelp() {
	name := filepath.Base(os.Args[0])
	fmt.Printf(`Countries API Server v%s

Usage: %s [options]

Options:
  --port PORT          Server port (default: from config or random 64xxx; container: 80)
  --baseurl PATH       URL path prefix (default: /)
  --address ADDRESS    Server address (default: from config or [::])
  --config DIR         Configuration directory
  --data DIR           Data directory
  --log DIR            Logs directory
  --pid FILE           Server PID file path
  -v, --version        Print version information
  --debug              Enable debug logging
  --daemon             Run as a background daemon
  --color auto|on|off  Color output (NO_COLOR always disables color and emojis)
  --lang CODE          Language for output (default: auto)
  --shell completions [SHELL]  Print shell completions
  --shell init [SHELL]         Print shell init command
  --status             Check service status (for healthcheck)
  -h, --help           Show this help message

Mode Commands:
  --mode production    Run in production mode
  --mode development   Run in development mode
  --mode debug         Run in debug mode

Update Commands:
  --update [check|yes|branch {stable|beta|devel}]  Check or install updates

Service Commands:
  --service start      Start the service
  --service stop       Stop the service
  --service restart    Restart the service
  --service reload     Reload configuration
  --service status     Show service status
  --service --install  Install as system or user service
  --service --uninstall Remove system service
  --service --disable  Disable the service

Maintenance Commands:
  --maintenance backup [file]   Backup configuration and data
  --maintenance backup test <file> Verify a backup archive
  --maintenance restore [file]  Restore from backup
  --maintenance update          Check for and install updates
  --maintenance mode            Show current application mode
  --maintenance setup           Run initial setup wizard
  --maintenance pgp <action>    Manage the security OpenPGP keypair
  --maintenance secret rotate <name> Rotate an allowed project secret
  --maintenance token <action>   List or revoke owner tokens
  --maintenance data <action>    Export or delete owner data
  --maintenance security <action> Manage security reports
  --maintenance compliance report Print the compliance summary
  --maintenance scheduler <command> Inspect and operate scheduled tasks
  --maintenance tor <command>       Inspect or operate the running Tor service

Exit Codes:
  0   Success
  1   Command failed or service is unhealthy
  2   Usage error
  69  Required service or runtime is unavailable
  70  Internal or startup failure
  74  Output or file I/O failure
  75  Update staged; restart is required
  78  Configuration is invalid or unavailable

`, Version, name)
}

func printVersion() {
	fmt.Printf("%s %s (%s)\nBuilt: %s\nGo: %s\nOS/Arch: %s/%s\n",
		filepath.Base(os.Args[0]), Version, CommitID, BuildDate, runtime.Version(), runtime.GOOS, runtime.GOARCH)
}

func resolveServerPort(flagPort, envPort, configPort string) string {
	for _, port := range []string{flagPort, envPort, configPort} {
		if port = strings.TrimSpace(port); port != "" {
			return port
		}
	}
	return "8080"
}

func resolveBackupDirectory(flagDir, envDir, configDir, defaultDir string) (string, bool) {
	for _, candidate := range []string{flagDir, envDir} {
		if strings.TrimSpace(candidate) != "" {
			return candidate, true
		}
	}
	if strings.TrimSpace(configDir) != "" {
		safe, err := paths.SafeDirPath(configDir)
		if err != nil {
			log.Printf("WARN: invalid backup.dir; using the platform default: %v", err)
			return defaultDir, false
		}
		return safe, true
	}
	return defaultDir, false
}

func resolveServerAddress(flagAddress, listenEnv, configAddress string) string {
	for _, address := range []string{flagAddress, listenEnv, configAddress} {
		if address = strings.TrimSpace(address); address != "" {
			return address
		}
	}
	return "::"
}

func fallbackIPv4ListenerAddress(address string) (string, bool, error) {
	trimmed := strings.TrimSpace(address)
	if trimmed == "[::]" {
		trimmed = "::"
	}
	if trimmed != "::" {
		return address, false, nil
	}
	listener, err := net.Listen("tcp", net.JoinHostPort("::", "0"))
	if err == nil {
		_ = listener.Close()
		return address, false, nil
	}
	errorText := strings.ToLower(err.Error())
	if strings.Contains(errorText, "address family not supported") || strings.Contains(errorText, "protocol not supported") {
		return "0.0.0.0", true, nil
	}
	return "", false, err
}

func resolveServerListeners(portSpec string, sslEnabled bool) (string, string, error) {
	parts := strings.Split(strings.TrimSpace(portSpec), ",")
	if len(parts) < 1 || len(parts) > 2 {
		return "", "", fmt.Errorf("expected one port or an HTTP,HTTPS pair")
	}
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
		port, err := strconv.Atoi(parts[i])
		if err != nil || port < 1 || port > 65535 {
			return "", "", fmt.Errorf("port %q must be between 1 and 65535", parts[i])
		}
	}
	if len(parts) == 2 {
		return parts[0], parts[1], nil
	}
	if parts[0] == "443" || sslEnabled {
		return "", parts[0], nil
	}
	return parts[0], "", nil
}

func listenerAddress(address, port string) string {
	if port == "" {
		return ""
	}
	address = strings.TrimSpace(address)
	if strings.HasPrefix(address, "[") && strings.HasSuffix(address, "]") {
		address = strings.TrimSuffix(strings.TrimPrefix(address, "["), "]")
	}
	return net.JoinHostPort(address, port)
}

func normalizeSSLChallenge(challenge string) string {
	switch strings.ToLower(strings.TrimSpace(challenge)) {
	case "", "http", "http01", "http-01":
		return "http-01"
	case "tls", "tlsalpn01", "tls-alpn", "tls-alpn-01":
		return "tls-alpn-01"
	case "dns", "dns01", "dns-01":
		return "dns-01"
	default:
		return strings.ToLower(strings.TrimSpace(challenge))
	}
}

func newSSLManager(cfg *config.Config, configDir string, hasHTTPSListener bool) *ssl.Manager {
	settings := cfg.Server.SSL
	return ssl.NewManager(ssl.Config{
		Enabled:  settings.Enabled || hasHTTPSListener || settings.LetsEncrypt.Enabled,
		CertPath: filepath.Join(configDir, "ssl"), Cert: settings.Cert, Key: settings.Key,
		MinVersion: settings.MinVersion,
		LetsEncrypt: ssl.LetsEncryptConfig{
			Enabled: settings.LetsEncrypt.Enabled, Email: settings.LetsEncrypt.Email,
			Challenge: settings.LetsEncrypt.Challenge, Staging: settings.LetsEncrypt.Staging,
			DNSProviderType: settings.LetsEncrypt.DNSProvider,
			DNSCredentials:  settings.LetsEncrypt.DNSCredentials,
		},
	})
}

func sslDomains(cfg *config.Config) []string {
	values := make([]string, 0)
	detectedDomains := network.GetAllDomains()
	if strings.TrimSpace(os.Getenv("DOMAIN")) == "" && cfg != nil && strings.TrimSpace(cfg.Server.FQDN) != "" {
		detectedDomains = []string{cfg.Server.FQDN}
	}
	for _, domain := range detectedDomains {
		if !isOverlayDomain(domain) {
			values = append(values, domain)
		}
	}
	if len(values) == 0 {
		if fqdn := notificationFQDN(cfg); fqdn != "" {
			values = []string{fqdn}
		}
	}
	domains := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		domain := strings.TrimSpace(value)
		if domain == "" {
			continue
		}
		if isOverlayDomain(domain) {
			continue
		}
		key := strings.ToLower(domain)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		domains = append(domains, domain)
	}
	return domains
}

func isOverlayDomain(value string) bool {
	lower := strings.ToLower(strings.TrimSpace(value))
	return strings.HasSuffix(lower, ".onion") || strings.HasSuffix(lower, ".i2p") || strings.HasSuffix(lower, ".exit")
}

func dnsCredentialsFingerprint(provider string, credentials map[string]string) string {
	keys := make([]string, 0, len(credentials))
	for key := range credentials {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var material strings.Builder
	material.WriteString(strings.ToLower(strings.TrimSpace(provider)))
	for _, key := range keys {
		material.WriteByte(0)
		material.WriteString(key)
		material.WriteByte(0)
		material.WriteString(credentials[key])
	}
	digest := sha256.Sum256([]byte(material.String()))
	return hex.EncodeToString(digest[:])
}

func syncDNSValidationState(db *sql.DB, provider string, credentials map[string]string) error {
	ctx := context.Background()
	fingerprint := dnsCredentialsFingerprint(provider, credentials)
	oldFingerprint, hasFingerprint, err := database.GetAppSecret(ctx, db, "dns_config_fingerprint")
	if err != nil {
		return err
	}
	_, hasValidation, err := database.GetAppSecret(ctx, db, "dns_validated_at")
	if err != nil {
		return err
	}
	if hasValidation && (!hasFingerprint || oldFingerprint != fingerprint) {
		if err := database.DeleteAppSecret(ctx, db, "dns_validated_at"); err != nil {
			return err
		}
	}
	return database.SetAppSecret(ctx, db, "dns_config_fingerprint", fingerprint, time.Now().UTC())
}

func checkHealth(port string) error {
	url := fmt.Sprintf("http://127.0.0.1:%s%s", port, api.APIPath("server/healthz"))
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return fmt.Errorf("health check returned status %d", resp.StatusCode)
	}
	if err := resp.Body.Close(); err != nil {
		return fmt.Errorf("close health response: %w", err)
	}
	return nil
}

func handleServiceCommand(cmd, configDir, language string, resolvedDirs ...string) {
	var err error
	switch cmd {
	case "start":
		err = service.Start()
	case "stop":
		err = service.Stop()
	case "restart":
		err = service.Restart()
	case "reload":
		err = service.Reload()
	case "status":
		err = service.Status()
	case "--install":
		fmt.Println("Installing countries service...")
		err = service.Install()
	case "--uninstall":
		fmt.Println("Uninstalling countries service...")
		if len(resolvedDirs) == 4 {
			err = service.UninstallWithPaths(service.UninstallPaths{Config: configDir, Data: resolvedDirs[0], Cache: resolvedDirs[1], Logs: resolvedDirs[2], Backup: resolvedDirs[3], PID: service.PIDDirectory()})
		} else {
			err = service.Uninstall()
		}
	case "--disable":
		err = service.Disable()
	case "--help":
		fmt.Println("Service commands: start, stop, restart, reload, status, --install, --uninstall, --disable")
	default:
		fmt.Printf("Unknown service command: %s\n", cmd)
		os.Exit(1)
	}
	if err != nil {
		if errors.Is(err, service.ErrManagerUnavailable) {
			resolvedLanguage := language
			if langFlag != nil {
				resolvedLanguage = selectServerLanguage(*langFlag, language)
			}
			fmt.Fprintln(os.Stderr, i18n.Translate(resolvedLanguage, "service.manager_unavailable"))
			os.Exit(serviceCommandExitCode(err))
		}
		fmt.Fprintf(os.Stderr, "Service command %q failed: %v\n", cmd, err)
		os.Exit(serviceCommandExitCode(err))
	}
}

func serviceCommandExitCode(err error) int {
	if err == nil {
		return 0
	}
	if errors.Is(err, service.ErrManagerUnavailable) {
		return 69
	}
	return 1
}

func handleMaintenanceCommand(cmd, configDir, dataDir, logsDir, configPath string, command config.CommandOptions, cacheDir, backupDir string, backupDirExplicit bool) {
	backupDirs := []string{backupDir, filepath.Join(dataDir, "backup")}
	if backupDirs[0] == backupDirs[1] {
		backupDirs = backupDirs[:1]
	}
	args := flag.Args()

	switch cmd {
	case "backup":
		if len(args) > 0 && args[0] == "test" {
			if len(args) > 2 {
				fmt.Fprintln(os.Stderr, "Usage: countries --maintenance backup test [backup-file]")
				os.Exit(2)
			}
			backupFiles := make([]string, 0, 3)
			if len(args) == 2 {
				backupFiles = append(backupFiles, args[1])
			} else {
				var selectErr error
				backupFiles, selectErr = backup.DefaultTestArchivesFromDirs(context.Background(), projectName, backupDirs)
				if selectErr != nil {
					fmt.Fprintf(os.Stderr, "Failed to select backups to test: %v\n", selectErr)
					os.Exit(1)
				}
				if len(backupFiles) == 0 {
					fmt.Fprintln(os.Stderr, "No full backup is available to test")
					os.Exit(1)
				}
			}
			cfg, err := config.LoadConfigFromFile(configPath)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Failed to load configuration: %v\n", err)
				os.Exit(1)
			}
			if err := verifyBackupArchives(
				context.Background(), backupFiles, backupLimits(cfg.Server.Restore),
				func(path string) (string, error) { return promptBackupPassword(path, os.Stdin, os.Stderr) },
				backup.Verify, os.Stdout, os.Stderr,
			); err != nil {
				fmt.Fprintf(os.Stderr, "%v\n", err)
				os.Exit(1)
			}
			return
		}
		cfg, err := config.LoadConfigFromFile(configPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to load configuration: %v\n", err)
			os.Exit(1)
		}
		backupFile, includeSSL, includeData, err := parseBackupArgs(args)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Invalid backup arguments: %v\n", err)
			os.Exit(2)
		}
		if backupFile == "" {
			scheduler, schedulerErr := backup.NewScheduler(backup.ScheduledOptions{
				ProjectName: projectName, BackupDir: backupDir, BackupDirExplicit: backupDirExplicit,
				Backup: backup.Options{DataDir: dataDir},
			})
			if schedulerErr != nil {
				fmt.Fprintf(os.Stderr, "Failed to select backup directory: %v\n", schedulerErr)
				os.Exit(1)
			}
			targetDir, targetErr := scheduler.SelectTarget(context.Background())
			if targetErr != nil {
				fmt.Fprintf(os.Stderr, "Failed to select backup directory: %v\n", targetErr)
				os.Exit(1)
			}
			extension := ".tar.gz"
			if cfg.Server.Backup.Password != "" {
				extension += ".enc"
			}
			backupFile = filepath.Join(targetDir, fmt.Sprintf("countries_backup_%s%s", time.Now().UTC().Format("2006-01-02_150405"), extension))
		}
		var secretsDB *sql.DB
		if isRemoteDatabase(cfg.Server.Database.Driver, cfg.Server.Database.URL) {
			secretsDB, err = openMaintenanceRemoteDatabase(cfg, dataDir)
			if err != nil {
				fmt.Fprintln(os.Stderr, "Failed to connect to configured remote database")
				os.Exit(1)
			}
			defer func() { _ = secretsDB.Close() }()
		}
		if err := backup.EnsureBackupDir(filepath.Dir(backupFile)); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to prepare backup directory: %v\n", err)
			os.Exit(1)
		}
		options, err := manualBackupOptionsWithCache(configDir, dataDir, cacheDir, cfg, includeSSL, includeData, secretsDB)
		if err == nil {
			_, err = backup.Create(context.Background(), backupFile, options)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to create backup: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Backup created: %s\n", backupFile)
	case "restore":
		if len(args) > 1 {
			fmt.Fprintln(os.Stderr, "Usage: countries --maintenance restore [backup-file]")
			os.Exit(2)
		}
		backupFile := ""
		defaultSelection := len(args) == 0
		if !defaultSelection {
			backupFile = args[0]
		}
		cfg, err := config.LoadConfigFromFile(configPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to load configuration: %v\n", err)
			os.Exit(1)
		}
		databasePath := localDatabasePath(cfg, dataDir)
		if defaultSelection {
			backupFile, err = backup.NewestFullArchiveFromDirs(context.Background(), projectName, backupDirs)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Failed to select newest full backup: %v\n", err)
				os.Exit(1)
			}
			if backupFile == "" {
				fmt.Fprintln(os.Stderr, "No full backup is available to restore")
				os.Exit(1)
			}
		}
		password, err := promptBackupPassword(backupFile, os.Stdin, os.Stderr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to read backup password: %v\n", err)
			os.Exit(1)
		}
		var remoteDatabase *sql.DB
		if isRemoteDatabase(cfg.Server.Database.Driver, cfg.Server.Database.URL) {
			remoteDatabase, err = openMaintenanceRemoteDatabase(cfg, dataDir)
			if err != nil {
				fmt.Fprintln(os.Stderr, "Failed to connect to configured remote database")
				os.Exit(1)
			}
			defer func() { _ = remoteDatabase.Close() }()
		}
		if err := authorizeRestoreWithConfirmation(cfg, databasePath, remoteDatabase, privilege.IsElevated(), os.Stdin, os.Stderr, defaultSelection); err != nil {
			fmt.Fprintf(os.Stderr, "Restore authorization failed: %v\n", err)
			os.Exit(1)
		}
		verified, verifyErr := backup.VerifyWithCacheDir(context.Background(), backupFile, password, backupLimits(cfg.Server.Restore), paths.GetCacheDir(projectName))
		if verifyErr != nil {
			fmt.Fprintf(os.Stderr, "Backup verification failed: %v\n", verifyErr)
			os.Exit(1)
		}
		scheduledBackupPassword := ""
		if encrypted, encryptionErr := backupArchiveIsEncrypted(backupFile); encryptionErr != nil {
			fmt.Fprintf(os.Stderr, "Failed to inspect backup encryption: %v\n", encryptionErr)
			os.Exit(1)
		} else if encrypted {
			scheduledBackupPassword, err = promptNewScheduledBackupPassword(os.Stdin, os.Stderr)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Failed to set scheduled-backup password: %v\n", err)
				os.Exit(1)
			}
		}
		if verified.Manifest.AppVersion != Version {
			fmt.Fprintf(os.Stderr, "Warning: backup was created by version %s; current version is %s. Schema updates may be applied during restore.\n", verified.Manifest.AppVersion, Version)
		}
		if remoteDatabase != nil {
			if err := database.EnsureSchema(context.Background(), remoteDatabase); err != nil {
				fmt.Fprintf(os.Stderr, "Failed to initialize remote database schema: %v\n", err)
				os.Exit(1)
			}
		}
		_, err = backup.Restore(context.Background(), backupFile, password, backup.RestoreOptions{
			ConfigDir: configDir, DataDir: dataDir, CacheDir: paths.GetCacheDir(projectName), LogsDir: logsDir, DatabasePath: databasePath,
			EncryptionKey: cfg.Server.Security.EncryptionKey, ScheduledBackupPassword: scheduledBackupPassword,
			RemoteDatabase: remoteDatabase, SecretsDB: remoteDatabase,
			TLSFileDestinations: configuredConnectionTLSDestinations(configDir, cfg),
			Limits:              backupLimits(cfg.Server.Restore),
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to restore backup: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("Restore completed")
	case "update":
		cfg, err := config.LoadConfigFromFile(configPath)
		if err != nil {
			log.Printf("Failed to load configuration: %v", err)
			os.Exit(1)
		}
		command := "yes"
		if len(args) > 0 {
			command = args[0]
		}
		if err := handleUpdateCommandWithArgsElevation(command, cfg, args, privilege.IsElevated(), dataDir, configPath); err != nil {
			fmt.Fprintf(os.Stderr, "Update command failed: %v\n", err)
			if errors.Is(err, errUpdateStaged) {
				os.Exit(75)
			}
			os.Exit(1)
		}
	case "mode":
		fmt.Printf("Current mode: %s\n", appmode.GetAppModeString())
	case "setup":
		fmt.Println("Countries API Initial Setup")
		fmt.Println("===========================")
		cfg, err := config.LoadConfigFromFile(configPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to load configuration: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Config: %s\n", configPath)
		fmt.Printf("Port: %s\n", cfg.Server.Port)
		fmt.Println("Setup complete.")
	case "pgp":
		if err := handlePGPMaintenance(args, configDir, dataDir, logsDir, configPath); err != nil {
			fmt.Fprintf(os.Stderr, "PGP maintenance failed: %v\n", err)
			os.Exit(1)
		}
	case "secret":
		if err := handleSecretMaintenance(args, configDir, dataDir, logsDir, configPath); err != nil {
			fmt.Fprintf(os.Stderr, "Secret maintenance failed: %v\n", err)
			os.Exit(1)
		}
	case "security", "token", "data", "compliance", "scheduler", "config", "tor":
		handled, err := runMaintenanceOps(cmd, args, configDir, dataDir, logsDir, configPath, command)
		if err != nil {
			var exitErr *maintenanceExitError
			if errors.As(err, &exitErr) {
				fmt.Fprintln(os.Stderr, exitErr.message)
				os.Exit(exitErr.code)
			}
			fmt.Fprintf(os.Stderr, "Maintenance command failed: %v\n", err)
			os.Exit(1)
		}
		if !handled {
			fmt.Printf("Unknown maintenance command: %s\n", cmd)
			os.Exit(1)
		}
	default:
		fmt.Printf("Unknown maintenance command: %s\n", cmd)
		os.Exit(1)
	}
}

func parseBackupArgs(args []string) (filename string, includeSSL, includeData bool, err error) {
	for _, arg := range args {
		switch arg {
		case "--include-ssl":
			includeSSL = true
		case "--include-data":
			includeData = true
		default:
			if strings.HasPrefix(arg, "-") {
				return "", false, false, fmt.Errorf("unknown option %q", arg)
			}
			if filename != "" {
				return "", false, false, errors.New("only one backup filename may be provided")
			}
			filename = arg
		}
	}
	return filename, includeSSL, includeData, nil
}

func manualBackupOptions(configDir, dataDir string, cfg *config.Config, includeSSL, includeData bool, secretsDB ...*sql.DB) (backup.Options, error) {
	return manualBackupOptionsWithCache(configDir, dataDir, paths.GetCacheDir(projectName), cfg, includeSSL, includeData, secretsDB...)
}

func manualBackupOptionsWithCache(configDir, dataDir, cacheDir string, cfg *config.Config, includeSSL, includeData bool, secretsDB ...*sql.DB) (backup.Options, error) {
	if cfg.Server.Compliance.Enabled && cfg.Server.Backup.Password == "" {
		return backup.Options{}, errors.New("compliance mode requires backup.encryption.password in secrets.yml")
	}
	databasePath := localDatabasePath(cfg, dataDir)
	backupDir := paths.GetBackupDir(projectName)
	var secretsDatabase *sql.DB
	if len(secretsDB) > 0 {
		secretsDatabase = secretsDB[0]
	}
	return backup.Options{
		ConfigDir: configDir, DataDir: dataDir, CacheDir: cacheDir, DatabasePath: databasePath, DatabaseDriver: cfg.Server.Database.Driver,
		CachePath:        cfg.Server.Database.Cache.Path,
		TLSFiles:         configuredConnectionTLSFiles(configDir, cfg),
		ExternalTLSFiles: configuredExternalTLSFiles(cfg),
		SecretsDB:        secretsDatabase,
		BackupDir:        backupDir, AppVersion: Version, CreatedBy: "operator",
		Password: cfg.Server.Backup.Password, Compliance: cfg.Server.Compliance.Enabled,
		IncludeSSL: includeSSL, IncludeData: includeData, Limits: backupLimits(cfg.Server.Restore),
	}, nil
}

func configuredConnectionTLSFiles(configDir string, cfg *config.Config) map[string]string {
	if cfg == nil {
		return nil
	}
	configured := []struct {
		key  string
		path string
	}{
		{"connection-tls/db-ssl-ca", cfg.Server.Database.SSLCa},
		{"connection-tls/db-ssl-cert", cfg.Server.Database.SSLCert},
		{"connection-tls/db-ssl-key", cfg.Server.Database.SSLKey},
		{"connection-tls/cache-tls-ca", cfg.Server.Cache.TLSCA},
		{"connection-tls/cache-tls-cert", cfg.Server.Cache.TLSCert},
		{"connection-tls/cache-tls-key", cfg.Server.Cache.TLSKey},
	}
	files := make(map[string]string, len(configured))
	seen := make(map[string]string, len(configured))
	for _, item := range configured {
		file := strings.TrimSpace(item.path)
		if file == "" {
			continue
		}
		if !filepath.IsAbs(file) {
			file = filepath.Join(configDir, "ssl", file)
		}
		if previous, exists := seen[file]; exists {
			files[item.key] = files[previous]
			continue
		}
		seen[file] = item.key
		files[item.key] = file
	}
	return files
}

func configuredExternalTLSFiles(cfg *config.Config) map[string]string {
	if cfg == nil {
		return nil
	}
	files := make(map[string]string, 2)
	if file := strings.TrimSpace(cfg.Server.SSL.Cert); file != "" {
		files["ssl.cert"] = file
	}
	if file := strings.TrimSpace(cfg.Server.SSL.Key); file != "" {
		files["ssl.key"] = file
	}
	if len(files) == 0 {
		return nil
	}
	return files
}

func configuredConnectionTLSDestinations(configDir string, cfg *config.Config) map[string]string {
	return configuredConnectionTLSFiles(configDir, cfg)
}

func openMaintenanceRemoteDatabase(cfg *config.Config, dataDir string) (*sql.DB, error) {
	maxLifetime, _ := time.ParseDuration(cfg.Server.Database.Pool.MaxLifetime)
	maxIdleTime, _ := time.ParseDuration(cfg.Server.Database.Pool.MaxIdleTime)
	return database.OpenConfigured(database.DatabaseOptions{
		Driver: cfg.Server.Database.Driver, URL: cfg.Server.Database.URL,
		Host: cfg.Server.Database.Host, Port: databasePort(cfg.Server.Database.Port), Name: cfg.Server.Database.Name,
		Username: cfg.Server.Database.Username, Password: cfg.Server.Database.Password,
		SSLMode: cfg.Server.Database.SSLMode, SSLCa: cfg.Server.Database.SSLCa,
		SSLCert: cfg.Server.Database.SSLCert, SSLKey: cfg.Server.Database.SSLKey, Token: cfg.Server.Database.Token,
		DataDir: dataDir, SkipSchema: true,
		Pool: database.PoolOptions{MaxOpen: cfg.Server.Database.Pool.MaxOpen, MaxIdle: cfg.Server.Database.Pool.MaxIdle, MaxLifetime: maxLifetime, MaxIdleTime: maxIdleTime},
	})
}

func databasePort(value string) int {
	port, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || port < 1 || port > 65535 {
		return 0
	}
	return port
}

func backupLimits(cfg config.RestoreConfig) backup.Limits {
	return backup.Limits{
		MaxArchiveSize: parseSizeLimit(cfg.MaxArchiveSize), MaxExpandedSize: parseSizeLimit(cfg.MaxExpandedSize),
		MaxFiles: cfg.MaxFiles, MaxFileSize: parseSizeLimit(cfg.MaxExpandedSize), MaxPathLength: cfg.MaxPathLength,
	}
}

func promptBackupPassword(path string, input *os.File, output *os.File) (string, error) {
	encrypted, err := backupArchiveIsEncrypted(path)
	if err != nil {
		return "", err
	}
	if !encrypted {
		return "", nil
	}
	passwordEnv := strings.ToUpper(strings.ReplaceAll(projectName, "-", "_")) + "_BACKUP_PASSWORD"
	if password, ok := os.LookupEnv(passwordEnv); ok && password != "" {
		return password, nil
	}
	if !term.IsTerminal(int(input.Fd())) {
		return "", errors.New("encrypted backup operation requires an interactive terminal")
	}
	if _, err := fmt.Fprint(output, "Enter backup password: "); err != nil {
		return "", err
	}
	password, err := term.ReadPassword(int(input.Fd()))
	if _, writeErr := fmt.Fprintln(output); err == nil {
		err = writeErr
	}
	return string(password), err
}

func backupArchiveIsEncrypted(path string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	var prefix [len("BKUP1")]byte
	n, readErr := io.ReadFull(file, prefix[:])
	closeErr := file.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return false, readErr
	}
	if closeErr != nil {
		return false, closeErr
	}
	return n == len(prefix) && string(prefix[:]) == "BKUP1", nil
}

func promptNewScheduledBackupPassword(input *os.File, output *os.File) (string, error) {
	envName := strings.ToUpper(strings.ReplaceAll(projectName, "-", "_")) + "_BACKUP_PASSWORD_NEW"
	if password, ok := os.LookupEnv(envName); ok {
		if password == "" {
			return "", errors.New("scheduled-backup password is empty")
		}
		return password, nil
	}
	if !term.IsTerminal(int(input.Fd())) {
		return "", errors.New("encrypted restore requires an interactive terminal or the scheduled-backup password environment variable")
	}
	if _, err := fmt.Fprint(output, "Enter new scheduled-backup password: "); err != nil {
		return "", err
	}
	password, err := term.ReadPassword(int(input.Fd()))
	if _, writeErr := fmt.Fprintln(output); err == nil {
		err = writeErr
	}
	if err != nil {
		return "", err
	}
	if len(password) == 0 {
		return "", errors.New("scheduled-backup password is empty")
	}
	if _, err := fmt.Fprint(output, "Confirm new scheduled-backup password: "); err != nil {
		return "", err
	}
	confirmation, confirmErr := term.ReadPassword(int(input.Fd()))
	if _, writeErr := fmt.Fprintln(output); confirmErr == nil {
		confirmErr = writeErr
	}
	if confirmErr != nil {
		return "", confirmErr
	}
	if subtle.ConstantTimeCompare(password, confirmation) != 1 {
		return "", errors.New("scheduled-backup password confirmation did not match")
	}
	return string(password), nil
}

func verifyBackupArchives(
	ctx context.Context,
	archives []string,
	limits backup.Limits,
	prompt func(string) (string, error),
	verify func(context.Context, string, string, backup.Limits) (backup.Result, error),
	output, errorOutput io.Writer,
) error {
	var failures int
	var backupPassword string
	passwordResolved := false
	var passwordErr error
	for _, path := range archives {
		encrypted, err := backupArchiveIsEncrypted(path)
		if err != nil {
			failures++
			if _, writeErr := fmt.Fprintf(errorOutput, "Backup verification failed for %s: %v\n", path, err); writeErr != nil {
				return fmt.Errorf("report backup verification failure: %w", writeErr)
			}
			continue
		}
		if encrypted && !passwordResolved {
			backupPassword, passwordErr = prompt(path)
			passwordResolved = true
		}
		err = passwordErr
		var result backup.Result
		if err == nil {
			result, err = verify(ctx, path, backupPassword, limits)
		}
		if err != nil {
			failures++
			if _, writeErr := fmt.Fprintf(errorOutput, "Backup verification failed for %s: %v\n", path, err); writeErr != nil {
				return fmt.Errorf("report backup verification failure: %w", writeErr)
			}
			continue
		}
		if _, err := fmt.Fprintf(output, "Backup verified: %s (version %s, %s)\n", path, result.Manifest.AppVersion, result.Manifest.Type); err != nil {
			return fmt.Errorf("report verified backup: %w", err)
		}
	}
	if failures > 0 {
		return fmt.Errorf("%d backup archive(s) failed verification", failures)
	}
	return nil
}

func authorizeRestore(cfg *config.Config, databasePath string, remoteDatabase *sql.DB, root bool, input *os.File, output *os.File) error {
	return authorizeRestoreWithConfirmation(cfg, databasePath, remoteDatabase, root, input, output, false)
}

func authorizeRestoreWithConfirmation(cfg *config.Config, databasePath string, remoteDatabase *sql.DB, root bool, input *os.File, output *os.File, forceConfirmation bool) error {
	var empty bool
	var err error
	if remoteDatabase != nil {
		empty, err = remoteRestoreDatabaseIsEmpty(context.Background(), remoteDatabase)
	} else {
		empty, err = restoreDatabaseIsEmpty(databasePath)
	}
	if err != nil {
		return err
	}
	if empty && !forceConfirmation {
		return nil
	}
	if !term.IsTerminal(int(input.Fd())) {
		return errors.New("restoring an existing installation requires an interactive terminal")
	}
	if root {
		if _, err := fmt.Fprint(output, "This will OVERWRITE all data. Type RESTORE to continue: "); err != nil {
			return err
		}
		var confirmation string
		if _, err := fmt.Fscanln(input, &confirmation); err != nil {
			return err
		}
		if confirmation != "RESTORE" {
			return errors.New("restore confirmation did not match")
		}
		return nil
	}
	if cfg.Server.Token == "" {
		return errors.New("restore requires root or the operator token")
	}
	if _, err := fmt.Fprint(output, "This will OVERWRITE all data. Enter operator token to confirm: "); err != nil {
		return err
	}
	token, err := term.ReadPassword(int(input.Fd()))
	if _, writeErr := fmt.Fprintln(output); err == nil {
		err = writeErr
	}
	if err != nil {
		return err
	}
	if len(token) != len(cfg.Server.Token) || subtle.ConstantTimeCompare(token, []byte(cfg.Server.Token)) != 1 {
		return errors.New("operator token is invalid")
	}
	return nil
}

func remoteRestoreDatabaseIsEmpty(ctx context.Context, db *sql.DB) (bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name LIKE 'srv_%'`)
	if err != nil {
		return false, fmt.Errorf("inspect remote database schema: %w", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return false, err
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	if len(tables) == 0 {
		return true, nil
	}
	for _, remoteName := range tables {
		canonical := strings.TrimPrefix(remoteName, "srv_")
		if canonical == "config" || canonical == "config_meta" {
			continue
		}
		quotedName := `"` + strings.ReplaceAll(remoteName, `"`, `""`) + `"`
		var count int64
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quotedName).Scan(&count); err != nil {
			return false, fmt.Errorf("inspect remote database table %s: %w", canonical, err)
		}
		if count == 0 {
			continue
		}
		if canonical == "health_request_stats" {
			var requests int64
			if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(requests_total), 0) FROM `+quotedName).Scan(&requests); err != nil {
				return false, err
			}
			if count == 1 && requests == 0 {
				continue
			}
		}
		return false, nil
	}
	return true, nil
}

func restoreDatabaseIsEmpty(databasePath string) (bool, error) {
	if info, err := os.Stat(databasePath); os.IsNotExist(err) {
		return true, nil
	} else if err != nil {
		return false, fmt.Errorf("inspect current database: %w", err)
	} else if info.Size() == 0 {
		return true, nil
	}
	db, err := database.Open(databasePath)
	if err != nil {
		return false, fmt.Errorf("inspect current database: %w", err)
	}
	defer func() { _ = database.Close(db) }()
	for _, table := range []string{"owners", "api_tokens", "app_secrets", "audit_log", "backups", "captcha_challenges", "health_request_hours", "health_request_stats", "pgp_keys", "rate_limits", "scheduler_history", "scheduler_tasks", "security_reports", "security_thanks", "server_state", "update_check_state"} {
		var count int64
		if err := db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil {
			return false, fmt.Errorf("inspect current database table %s: %w", table, err)
		}
		if count == 0 {
			continue
		}
		if table == "health_request_stats" {
			var requests int64
			if err := db.QueryRowContext(context.Background(), "SELECT COALESCE(MAX(requests_total),0) FROM health_request_stats").Scan(&requests); err != nil {
				return false, err
			}
			if count == 1 && requests == 0 {
				continue
			}
		}
		return false, nil
	}
	return true, nil
}

func parseSizeLimit(value string) int64 {
	value = strings.TrimSpace(strings.ToUpper(value))
	if value == "" {
		return 0
	}
	unit := int64(1)
	for _, suffix := range []struct {
		name string
		base int64
	}{{"KIB", 1024}, {"MIB", 1 << 20}, {"GIB", 1 << 30}, {"KB", 1000}, {"MB", 1000 * 1000}, {"GB", 1000 * 1000 * 1000}, {"K", 1024}, {"M", 1 << 20}, {"G", 1 << 30}, {"B", 1}} {
		if strings.HasSuffix(value, suffix.name) {
			unit = suffix.base
			value = strings.TrimSpace(strings.TrimSuffix(value, suffix.name))
			break
		}
	}
	amount, err := strconv.ParseInt(value, 10, 64)
	if err != nil || amount <= 0 || amount > int64(^uint64(0)>>1)/unit {
		return 0
	}
	return amount * unit
}

type optionalUpdateFlag struct {
	value string
	set   bool
}

func (f *optionalUpdateFlag) String() string { return f.value }

func (f *optionalUpdateFlag) Set(value string) error {
	f.value = value
	f.set = true
	return nil
}

func (f *optionalUpdateFlag) IsBoolFlag() bool { return true }

func resolveUpdateInvocation(value string, positional []string) (string, []string) {
	if value != "" && value != "true" {
		return value, positional
	}
	if len(positional) > 0 {
		switch positional[0] {
		case "check", "yes", "branch":
			return positional[0], positional[1:]
		}
	}
	return "yes", positional
}

func handleUpdateCommand(cmd string, cfg *config.Config, configPaths ...string) error {
	return handleUpdateCommandWithArgs(cmd, cfg, flag.Args(), configPaths...)
}

func handleUpdateCommandWithArgs(cmd string, cfg *config.Config, args []string, configPaths ...string) error {
	return handleUpdateCommandWithArgsElevation(cmd, cfg, args, privilege.IsElevated(), paths.GetDataDir(projectName), configPaths...)
}

func handleUpdateCommandWithArgsElevation(cmd string, cfg *config.Config, args []string, startedElevated bool, dataDir string, configPaths ...string) error {
	switch cmd {
	case "check":
		release, err := checkUpdate(cfg)
		if err != nil {
			return err
		}
		if err := saveManualUpdateCheckResult(context.Background(), cfg, dataDir, release, time.Now().UTC()); err != nil {
			return fmt.Errorf("save successful update check result: %w", err)
		}
		if release == nil {
			fmt.Printf("%s is up to date on the %s channel.\n", Version, cfg.Server.Update.Branch)
			return nil
		}
		fmt.Printf("Update available: %s (current: %s)\n", release.TagName, Version)
	case "yes":
		release, err := checkUpdate(cfg)
		if err != nil {
			return err
		}
		if release == nil {
			fmt.Printf("%s is up to date.\n", Version)
			return nil
		}
		binaryPath, err := os.Executable()
		if err != nil {
			return fmt.Errorf("resolve current binary: %w", err)
		}
		binaryName := updater.BinaryName(projectName, "")
		serviceName := ""
		if runtime.GOOS == "windows" && startedElevated {
			serviceName = projectName
		}
		if err := updater.InstallPending(context.Background(), nil, release, binaryName, projectName, serviceName, dataDir, binaryPath, Version, updater.EffectiveUID()); err != nil {
			var installErr *updater.InstallError
			if errors.As(err, &installErr) {
				recordManualUpdateInstallFailure(cfg, release.TagName, installErr, configPaths...)
			}
			if _, _, _, recoveryErr := updater.RecoverPendingUpdate(dataDir, binaryPath, Version, updater.EffectiveUID(), updater.EffectiveUID(), nil); recoveryErr != nil {
				return errors.Join(err, fmt.Errorf("recover interrupted manual update: %w", recoveryErr))
			}
			return err
		}
		if runtime.GOOS == "windows" {
			if !startedElevated {
				fmt.Printf("Update %s is installed and pending; start the binary to apply it.\n", release.TagName)
				return nil
			}
			recordUpdate := func(event, result string, details map[string]any) {
				severity := "warn"
				if result == "failure" {
					severity = "error"
				}
				recordUpdateAudit(paths.GetLogsDir(projectName), event, severity, result, details)
			}
			rollbackWindowsUpdate := func(failureStage, reason string, cause error) error {
				if stopErr := service.Stop(); stopErr != nil {
					recordErr := updater.RecordUpdateRollbackFailure(dataDir, binaryPath, -1, -1, projectName, "service_stop", "service could not be stopped before rollback", recordUpdate)
					return errors.Join(cause, fmt.Errorf("stop Windows service before update rollback: %w", stopErr), recordErr)
				}
				_, rolledBack, _, recoveryErr := updater.RecoverPendingUpdateAfterFailure(dataDir, binaryPath, release.TagName, -1, -1, projectName, failureStage, reason, recordUpdate)
				marker, _, markerErr := updater.ReadRollbackMarker(dataDir, -1, projectName)
				if markerErr != nil {
					return errors.Join(cause, recoveryErr, fmt.Errorf("inspect Windows rollback notification marker: %w", markerErr))
				}
				if marker != nil {
					if startErr := service.Start(); startErr != nil {
						return errors.Join(cause, recoveryErr, fmt.Errorf("start Windows service after update recovery: %w", startErr))
					}
				}
				if recoveryErr != nil {
					return errors.Join(cause, fmt.Errorf("finalize or roll back Windows update: %w", recoveryErr))
				}
				if !rolledBack {
					return errors.Join(cause, errors.New("windows update rollback did not complete"))
				}
				return errors.Join(cause, errors.New("updated Windows service did not become ready; previous version was restored"))
			}
			if restartErr := requestWindowsUpdateRestart(release.TagName, service.Restart); restartErr != nil {
				return rollbackWindowsUpdate("service_restart", "service restart failed", restartErr)
			}
			ready, waitErr := updater.WaitForReadiness(dataDir, release.TagName, 90*time.Second)
			if waitErr != nil {
				return rollbackWindowsUpdate("readiness_check", "readiness check failed", fmt.Errorf("wait for updated Windows service readiness: %w", waitErr))
			}
			if !ready {
				return rollbackWindowsUpdate("readiness", "candidate did not reach readiness", nil)
			}
			_, _, previousVersion, recoveryErr := updater.RecoverPendingUpdateAs(dataDir, binaryPath, release.TagName, -1, -1, projectName, recordUpdate)
			if recoveryErr != nil {
				return fmt.Errorf("finalize Windows update: %w", recoveryErr)
			}
			recordUpdateAudit(paths.GetLogsDir(projectName), "update.installed", "info", "success", map[string]any{"previous_version": previousVersion, "attempted_version": release.TagName})
			if len(configPaths) > 0 {
				manager, managerErr := prepareNotificationManager(cfg, configPaths[0], filepath.Dir(configPaths[0]))
				if managerErr != nil {
					log.Printf("Could not initialize update notification: %v", managerErr)
				} else {
					if notifyErr := manager.Notify("update_installed", map[string]string{"version": release.TagName, "new_version": release.TagName, "previous_version": previousVersion}); notifyErr != nil {
						log.Printf("Could not send update installed notification: %v", notifyErr)
					}
					manager.Close()
				}
			}
			return nil
		}
		if runtime.GOOS != "windows" {
			markerUID := updater.EffectiveUID()
			if startedElevated {
				identity, identityErr := ensureServiceAccount(projectName, dataDir)
				if identityErr != nil {
					return fmt.Errorf("resolve service account for update handoff: %w", identityErr)
				}
				markerUID = identity.UID
			}
			supervised, restartErr := restartUpdateServiceWithAttempt(dataDir, release.TagName, markerUID, !startedElevated)
			if restartErr != nil {
				return restartErr
			}
			if !supervised {
				if !startedElevated {
					fmt.Printf("Update %s is installed and pending; start the binary to apply it.\n", release.TagName)
					return nil
				}
				return errors.New("could not pass the update attempt marker to the system service manager")
			}
			recordUpdate := func(event, result string, details map[string]any) {
				severity := "warn"
				if result == "failure" {
					severity = "error"
				}
				recordUpdateAudit(paths.GetLogsDir(projectName), event, severity, result, details)
			}
			rollbackManagedUpdate := func(failureStage, reason string, cause error) error {
				if stopErr := service.Stop(); stopErr != nil {
					recordErr := updater.RecordUpdateRollbackFailure(dataDir, binaryPath, updater.EffectiveUID(), markerUID, "", "service_stop", "service could not be stopped before rollback", recordUpdate)
					return errors.Join(cause, fmt.Errorf("stop unhealthy managed update: %w", stopErr), recordErr)
				}
				_, rolledBack, _, recoveryErr := updater.RecoverPendingUpdateAfterFailure(dataDir, binaryPath, release.TagName, updater.EffectiveUID(), markerUID, "", failureStage, reason, recordUpdate)
				if recoveryErr != nil {
					marker, _, markerErr := updater.ReadRollbackMarker(dataDir, markerUID)
					if markerErr != nil {
						return errors.Join(cause, fmt.Errorf("finalize or roll back managed update: %w", recoveryErr), fmt.Errorf("inspect rollback notification marker: %w", markerErr))
					}
					if marker != nil {
						if startErr := service.Start(); startErr != nil {
							return errors.Join(cause, fmt.Errorf("finalize or roll back managed update: %w", recoveryErr), fmt.Errorf("start service after update recovery: %w", startErr))
						}
					}
					return errors.Join(cause, fmt.Errorf("finalize or roll back managed update: %w", recoveryErr))
				}
				if !rolledBack {
					return errors.Join(cause, errors.New("updated service did not become ready and rollback was not completed"))
				}
				if startErr := service.Start(); startErr != nil {
					return errors.Join(cause, fmt.Errorf("start service after managed update rollback: %w", startErr))
				}
				return errors.Join(cause, errors.New("updated service did not become ready; previous version was restored"))
			}
			ready, waitErr := updater.WaitForReadiness(dataDir, release.TagName, 90*time.Second)
			if waitErr != nil {
				return rollbackManagedUpdate("readiness_check", "readiness check failed", fmt.Errorf("wait for managed update readiness: %w", waitErr))
			}
			if !ready {
				return rollbackManagedUpdate("readiness", "candidate did not reach readiness", nil)
			}
			_, _, previousVersion, recoveryErr := updater.RecoverPendingUpdate(dataDir, binaryPath, release.TagName, updater.EffectiveUID(), markerUID, recordUpdate)
			if recoveryErr != nil {
				return fmt.Errorf("finalize or roll back managed update: %w", recoveryErr)
			}
			recordUpdateAudit(paths.GetLogsDir(projectName), "update.installed", "info", "success", map[string]any{"previous_version": previousVersion, "attempted_version": release.TagName})
			if len(configPaths) > 0 {
				manager, managerErr := prepareNotificationManager(cfg, configPaths[0], filepath.Dir(configPaths[0]))
				if managerErr != nil {
					log.Printf("Could not initialize update notification: %v", managerErr)
				} else {
					if notifyErr := manager.Notify("update_installed", map[string]string{"version": release.TagName, "new_version": release.TagName, "previous_version": previousVersion}); notifyErr != nil {
						log.Printf("Could not send update installed notification: %v", notifyErr)
					}
					manager.Close()
				}
			}
			return nil
		}
		if err := service.Restart(); err != nil {
			fmt.Printf("Update %s is installed and pending; restart the service or start the binary to apply it.\n", release.TagName)
			return nil
		}
		fmt.Printf("Installed %s; service restart requested.\n", release.TagName)
		return nil
	case "branch":
		if len(args) == 0 {
			fmt.Printf("Current branch: %s\n", cfg.Server.Update.Branch)
			return nil
		}
		branch := normalizeUpdateBranch(args[0])
		if branch != "stable" && branch != "beta" && branch != "devel" {
			return fmt.Errorf("invalid update branch %q; choose stable, beta, or devel", args[0])
		}
		cfg.Server.Update.Branch = branch
		if len(configPaths) > 0 {
			if err := config.SaveUpdateBranch(configPaths[0], branch); err != nil {
				return fmt.Errorf("save update branch: %w", err)
			}
		}
		fmt.Printf("Branch set to: %s\n", branch)
	default:
		return fmt.Errorf("unknown update command %q", cmd)
	}
	return nil
}

func restartUpdateServiceWithAttempt(dataDir, version string, markerUID int, userService bool) (bool, error) {
	switch runtime.GOOS {
	case "linux":
		if userService {
			if err := updater.WritePerUserUpdateAttempt(dataDir, version, markerUID); err != nil {
				return false, fmt.Errorf("write per-user update attempt marker: %w", err)
			}
		} else if err := updater.WritePerUserUpdateAttempt(dataDir, version, markerUID); err != nil {
			return false, fmt.Errorf("write service update attempt marker: %w", err)
		}
	case "darwin":
		if err := updater.WritePerUserUpdateAttempt(dataDir, version, markerUID); err != nil {
			return false, fmt.Errorf("write update attempt marker: %w", err)
		}
	default:
		return false, nil
	}
	if err := service.Restart(); err != nil {
		return false, nil
	}
	return true, nil
}

func recordManualUpdateInstallFailure(cfg *config.Config, version string, installErr *updater.InstallError, configPaths ...string) {
	if installErr == nil || installErr.Stage == "" {
		return
	}
	reason := "update installation failed during " + installErr.Stage
	details := map[string]any{"version": version, "current_version": Version, "failure_stage": installErr.Stage, "reason": reason}
	recordUpdateAudit(paths.GetLogsDir(projectName), "update.failed", "error", "failure", details)
	if len(configPaths) == 0 {
		return
	}
	manager, err := prepareNotificationManager(cfg, configPaths[0], filepath.Dir(configPaths[0]))
	if err != nil {
		log.Printf("Could not initialize update failure notification: %v", err)
		return
	}
	if err := manager.Notify("update_failed", map[string]string{
		"version": version, "new_version": version, "current_version": Version,
		"failure_stage": installErr.Stage, "reason": reason, "error": reason,
	}); err != nil {
		log.Printf("Could not send update failure notification: %v", err)
	}
	manager.Close()
}

func windowsUpdateServiceName(needsServiceACL bool) string {
	if needsServiceACL {
		return projectName
	}
	return ""
}

func checkUpdate(cfg *config.Config) (*updater.Release, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	buildEpoch, _ := strconv.ParseInt(BuildEpoch, 10, 64)
	return updater.Check(ctx, nil, updaterReleaseURL, cfg.Server.Update.Branch, Version, buildEpoch)
}

func saveUpdateCheckResult(ctx context.Context, db *sql.DB, cfg *config.Config, release *updater.Release, checkedAt time.Time) error {
	latestVersion := Version
	available := release != nil
	if release != nil {
		latestVersion = release.TagName
	}
	return database.SaveUpdateCheckState(ctx, db, database.UpdateCheckState{
		Channel: cfg.Server.Update.Branch, CurrentVersion: Version, LatestVersion: latestVersion,
		Available: available, CheckedAt: checkedAt.UTC().Unix(),
	})
}

func saveManualUpdateCheckResult(ctx context.Context, cfg *config.Config, dataDir string, release *updater.Release, checkedAt time.Time) error {
	db, err := openMaintenanceRemoteDatabase(cfg, dataDir)
	if err != nil {
		return err
	}
	defer func() { _ = database.Close(db) }()
	if err := database.EnsureSchema(ctx, db); err != nil {
		return fmt.Errorf("ensure update check state schema: %w", err)
	}
	return saveUpdateCheckResult(ctx, db, cfg, release, checkedAt)
}

func persistedUpdateCheckStatus(ctx context.Context, cfg *config.Config, dataDir, currentVersion string, now time.Time) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if !configuredDatabaseIsRemote(cfg.Server.Database.Driver, cfg.Server.Database.URL) {
		databasePath := localDatabasePath(cfg, dataDir)
		if _, err := os.Stat(databasePath); errors.Is(err, os.ErrNotExist) {
			return formatPersistedUpdateCheckStatus(nil, currentVersion, "", now), nil
		} else if err != nil {
			return "", fmt.Errorf("inspect local update check state database: %w", err)
		}
	}
	db, err := openMaintenanceRemoteDatabase(cfg, dataDir)
	if err != nil {
		return "", err
	}
	defer func() { _ = database.Close(db) }()
	state, err := database.LoadUpdateCheckState(ctx, db)
	if err != nil {
		return "", err
	}
	var taskStatus string
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(last_status, '') FROM scheduler_tasks WHERE id = ?`, "update_check").Scan(&taskStatus); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("read update check task status: %w", err)
	}
	return formatPersistedUpdateCheckStatus(state, currentVersion, taskStatus, now), nil
}

func configuredDatabaseIsRemote(driver, connectionURL string) bool {
	driver = strings.ToLower(strings.TrimSpace(driver))
	scheme := strings.ToLower(strings.SplitN(strings.TrimSpace(connectionURL), "://", 2)[0])
	switch driver {
	case "libsql", "turso", "postgres", "postgresql", "pgsql", "pgx", "mysql", "mariadb", "sqlserver", "mssql":
		return true
	}
	switch scheme {
	case "libsql", "https", "http", "postgres", "postgresql", "pgsql", "mysql", "mariadb", "sqlserver", "mssql":
		return true
	default:
		return false
	}
}

func formatPersistedUpdateCheckStatus(state *database.UpdateCheckState, currentVersion, taskStatus string, now time.Time) string {
	if state == nil {
		if taskStatus == "failed" {
			return "Update check: unknown (no successful check recorded; latest scheduled check failed)"
		}
		return "Update check: unknown (no successful check recorded)"
	}
	checkedAt := time.Unix(state.CheckedAt, 0).UTC()
	age := now.UTC().Sub(checkedAt)
	status := "unknown"
	if age >= 0 && age <= 48*time.Hour && state.CurrentVersion == currentVersion {
		if state.Available {
			status = "available"
		} else {
			status = "current"
		}
	}
	message := fmt.Sprintf("Update check: %s (channel %s; current %s; latest %s; last successful check %s)",
		status, state.Channel, state.CurrentVersion, state.LatestVersion, checkedAt.Format(time.RFC3339))
	if taskStatus == "failed" {
		message += "; latest scheduled check failed"
	}
	return message
}

func requestWindowsUpdateRestart(version string, restart func() error) error {
	if err := restart(); err != nil {
		return fmt.Errorf("restart Windows service to apply update %s: %w", version, err)
	}
	return nil
}

func normalizeUpdateBranch(branch string) string {
	switch strings.ToLower(strings.TrimSpace(branch)) {
	case "daily", "rolling", "dev", "development":
		return "devel"
	default:
		return strings.ToLower(strings.TrimSpace(branch))
	}
}

func runCmd(name string, args ...string) {
	cmd := exec.Command(name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		log.Printf("Command failed: %s %v: %v", name, args, err)
	}
}
