package main

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"

	"github.com/apimgr/countries/src/app"
	"github.com/apimgr/countries/src/config"
	"github.com/apimgr/countries/src/paths"
	"github.com/apimgr/countries/src/pidfile"
	"github.com/apimgr/countries/src/privilege"
	"github.com/apimgr/countries/src/service"
)

func main() {
	options, parseErr := config.ParseCLIFlags(os.Args[1:])
	if parseErr == nil && !options.Help && !options.Version && options.Shell == "" && options.Service == "" && options.Maintenance == "" && options.Update == "" && !options.Status {
		pidPath := options.PIDFile
		if pidPath == "" {
			dataDir := options.DataDir
			if dataDir == "" {
				dataDir = paths.GetDataDir("countries")
			}
			pidPath = paths.GetPIDFilePath("countries", dataDir, privilege.IsElevated())
		}
		if err := pidfile.CheckRunning(pidPath); err != nil {
			log.Printf("Failed to start server: %v", err)
			os.Exit(1)
		}
		configDir := options.ConfigDir
		if configDir == "" {
			configDir = paths.GetConfigDir("countries")
		}
		configDir, err := paths.SafeDirPath(configDir)
		if err != nil {
			log.Printf("Invalid configuration directory: %v", err)
			os.Exit(78)
		}
		if err := config.PrepareStartupConfig(filepath.Join(configDir, "server.yml")); err != nil {
			log.Printf("Failed to enforce private configuration paths: %v", err)
			os.Exit(78)
		}
		if err := app.ResetOutdatedInstallation(options.ConfigDir, options.DataDir, options.CacheDir, options.LogsDir, options.BackupDir); err != nil {
			log.Printf("Failed to apply the installation reset cutoff: %v", err)
			os.Exit(1)
		}
	}
	cfg, err := config.Load(os.Args[1:])
	if err != nil {
		log.Printf("Failed to load configuration: %v", err)
		var parseError *config.CLIFlagParseError
		if errors.As(err, &parseError) {
			os.Exit(2)
		}
		os.Exit(1)
	}
	cfg.Version = Version
	cfg.CommitID = CommitID
	cfg.BuildEpoch = BuildEpoch
	cfg.OfficialSite = OfficialSite
	if service.IsWindowsService() {
		if err := service.RunWindowsService(func(ctx context.Context) error { return app.Run(ctx, cfg) }); err != nil {
			log.Printf("Windows service stopped with error: %v", err)
			os.Exit(1)
		}
		return
	}
	if err := app.Run(context.Background(), cfg); err != nil {
		log.Printf("Server stopped with error: %v", err)
		os.Exit(1)
	}
}
