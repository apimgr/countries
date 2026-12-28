package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"io"
	"log"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/countries/src/paths"
	"github.com/apimgr/countries/src/privilege"
	"github.com/shirou/gopsutil/v3/disk"
)

const defaultDiskThreshold = 90

var backupDatePattern = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})(?:_(\d{6}))?$`)

type DiskUsage struct {
	FreeBytes  uint64
	TotalBytes uint64
}

type (
	DiskUsageFunc func(path string) (DiskUsage, error)
	CreateFunc    func(context.Context, string, Options) (Result, error)
)

type RetentionPolicy struct {
	MaxBackups   int
	KeepWeekly   int
	KeepMonthly  int
	KeepYearly   int
	MaxTotalSize string
}

type ScheduledOptions struct {
	ProjectName      string
	BackupDir        string
	BackupDirExplicit bool
	ResolveBackupDir func() (string, error)
	Backup           Options
	Retention        RetentionPolicy
	DiskThreshold    int
	DiskUsage        DiskUsageFunc
	DirectoryProbe   func(string) error
	Create           CreateFunc
	Now              func() time.Time
}

type ScheduleResult struct {
	Skipped     bool
	SkipReason  string
	Incremental *Result
	Full        *Result
	Deleted     []string
}

type Scheduler struct {
	options    ScheduledOptions
	primaryDir string
	fallbackDir string
	statePath  string
	state      backupDirectoryState
	backupDir  string
	mu         sync.Mutex
}

type backupDirectoryState struct {
	Primary     string   `json:"primary"`
	Directories []string `json:"directories"`
}

// NewScheduler resolves the backup directory once and retains that path for
// scheduled writes and retention sweeps.
func NewScheduler(options ScheduledOptions) (*Scheduler, error) {
	if options.ProjectName == "" {
		return nil, errors.New("backup scheduler requires a project name")
	}
	if options.ResolveBackupDir != nil {
		resolved, err := options.ResolveBackupDir()
		if err != nil {
			return nil, fmt.Errorf("resolve backup directory: %w", err)
		}
		options.BackupDir = resolved
	}
	if strings.TrimSpace(options.BackupDir) == "" {
		return nil, errors.New("backup scheduler requires a backup directory")
	}
	absolute, err := filepath.Abs(options.BackupDir)
	if err != nil {
		return nil, fmt.Errorf("resolve backup directory: %w", err)
	}
	options.BackupDir = absolute
	if options.DiskThreshold <= 0 {
		options.DiskThreshold = defaultDiskThreshold
	}
	if options.DiskThreshold > 100 {
		return nil, errors.New("disk threshold must be at most 100 percent")
	}
	if options.Retention.MaxBackups <= 0 {
		options.Retention.MaxBackups = 1
	}
	if options.Retention.KeepWeekly < 0 || options.Retention.KeepMonthly < 0 || options.Retention.KeepYearly < 0 {
		return nil, errors.New("backup retention counts cannot be negative")
	}
	if options.DiskUsage == nil {
		options.DiskUsage = platformDiskUsage
	}
	if options.Create == nil {
		options.Create = Create
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	primaryDir := absolute
	fallbackDir := absolute
	statePath := ""
	if strings.TrimSpace(options.Backup.DataDir) != "" {
		dataDir, dataErr := filepath.Abs(options.Backup.DataDir)
		if dataErr != nil {
			return nil, fmt.Errorf("resolve backup data directory: %w", dataErr)
		}
		options.Backup.DataDir = dataDir
		fallbackDir = filepath.Join(dataDir, "backup")
		statePath = filepath.Join(dataDir, "backup.state")
	}
	primaryDir, err = ResolvePrimaryBackupDir(options.Backup.DataDir, absolute, options.BackupDirExplicit)
	if err != nil {
		return nil, err
	}
	scheduler := &Scheduler{
		options: options, primaryDir: primaryDir, fallbackDir: fallbackDir,
		statePath: statePath, backupDir: primaryDir,
	}
	if err := scheduler.loadState(); err != nil {
		return nil, err
	}
	if !options.BackupDirExplicit && scheduler.state.Primary != "" {
		scheduler.primaryDir = scheduler.state.Primary
		scheduler.backupDir = scheduler.primaryDir
		scheduler.options.BackupDir = scheduler.primaryDir
	}
	if scheduler.primaryDir == scheduler.fallbackDir {
		scheduler.fallbackDir = scheduler.primaryDir
	}
	if _, err := scheduler.selectTargetLocked(context.Background()); err != nil {
		return nil, err
	}
	return scheduler, nil
}

// ResolvePrimaryBackupDir returns the persisted primary when the configured
// directory came from the platform default. Explicit overrides always win.
func ResolvePrimaryBackupDir(dataDir, defaultDir string, explicit bool) (string, error) {
	if strings.TrimSpace(defaultDir) == "" {
		return "", errors.New("backup directory is required")
	}
	resolved, err := filepath.Abs(defaultDir)
	if err != nil {
		return "", fmt.Errorf("resolve backup directory: %w", err)
	}
	if explicit || strings.TrimSpace(dataDir) == "" {
		return resolved, nil
	}
	dataPath, err := filepath.Abs(dataDir)
	if err != nil {
		return "", fmt.Errorf("resolve backup data directory: %w", err)
	}
	reader := &Scheduler{statePath: filepath.Join(dataPath, "backup.state")}
	if err := reader.loadState(); err != nil {
		return "", err
	}
	if reader.state.Primary != "" {
		return reader.state.Primary, nil
	}
	return resolved, nil
}

func (s *Scheduler) loadState() error {
	if s.statePath == "" {
		return nil
	}
	info, err := os.Lstat(s.statePath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect backup state %q: %w", s.statePath, err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("backup state %q is not a regular file", s.statePath)
	}
	contents, err := os.ReadFile(s.statePath)
	if err != nil {
		return fmt.Errorf("read backup state %q: %w", s.statePath, err)
	}
	if err := json.Unmarshal(contents, &s.state); err != nil {
		return fmt.Errorf("parse backup state %q: %w", s.statePath, err)
	}
	if s.state.Primary != "" {
		primary, err := filepath.Abs(s.state.Primary)
		if err != nil {
			return fmt.Errorf("resolve primary directory from backup state: %w", err)
		}
		s.state.Primary = primary
	}
	for i, directory := range s.state.Directories {
		absolute, err := filepath.Abs(directory)
		if err != nil {
			return fmt.Errorf("resolve backup directory from backup state: %w", err)
		}
		s.state.Directories[i] = absolute
	}
	return nil
}

// BackupDirs returns the primary and fallback locations used for backup lookup.
func (s *Scheduler) BackupDirs() []string {
	if s.fallbackDir == s.primaryDir {
		return []string{s.primaryDir}
	}
	return []string{s.primaryDir, s.fallbackDir}
}

// SelectTarget resolves the writable backup location for a manual backup.
func (s *Scheduler) SelectTarget(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.selectTargetLocked(ctx)
}

// SyncFallback copies fallback archives into the primary when it is available.
func (s *Scheduler) SyncFallback(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fallbackDir == s.primaryDir || !s.directoryHasBackups(s.fallbackDir) {
		return nil
	}
	fallbackAvailable, _ := s.directoryAvailable(s.fallbackDir)
	if !fallbackAvailable {
		return nil
	}
	available, err := s.directoryAvailable(s.primaryDir)
	if err != nil || !available {
		return nil
	}
	didSync, err := s.syncFallbackLocked(ctx)
	if err != nil {
		return err
	}
	if didSync {
		s.backupDir = s.primaryDir
		_, err = s.applyRetentionLocked(ctx)
	}
	return err
}

// DiskCheck retries fallback synchronization when backups are waiting locally.
func (s *Scheduler) DiskCheck(ctx context.Context) error {
	return s.SyncFallback(ctx)
}

func (s *Scheduler) selectTargetLocked(ctx context.Context) (string, error) {
	primaryAvailable, primaryErr := s.directoryAvailable(s.primaryDir)
	if primaryAvailable {
		s.backupDir = s.primaryDir
		if s.fallbackDir != s.primaryDir && s.directoryHasBackups(s.fallbackDir) {
			fallbackAvailable, fallbackErr := s.directoryAvailable(s.fallbackDir)
			if fallbackAvailable {
				didSync, syncErr := s.syncFallbackLocked(ctx)
				if syncErr != nil {
					log.Printf("WARN: backup fallback sync failed; keeping fallback archives for the next attempt: %v", syncErr)
				} else if didSync {
					if _, retentionErr := s.applyRetentionLocked(ctx); retentionErr != nil {
						log.Printf("WARN: backup retention after fallback sync failed: %v", retentionErr)
					}
				}
			} else {
				log.Printf("WARN: backup fallback sync skipped because fallback directory %q is unavailable: %v", s.fallbackDir, fallbackErr)
			}
		}
		return s.backupDir, nil
	}
	fallbackAvailable, fallbackErr := s.directoryAvailable(s.fallbackDir)
	if fallbackAvailable {
		s.backupDir = s.fallbackDir
		log.Printf("WARN: backup.directory_fallback primary=%q fallback=%q", s.primaryDir, s.fallbackDir)
		return s.backupDir, nil
	}
	return "", fmt.Errorf("backup.failed: primary directory %q is unavailable (%v); fallback directory %q is unavailable (%v); running user %s", s.primaryDir, primaryErr, s.fallbackDir, fallbackErr, runningUser())
}

func runningUser() string {
	account, err := user.Current()
	if err != nil || account.Username == "" {
		return "unknown"
	}
	return account.Username
}

func (s *Scheduler) directoryAvailable(directory string) (bool, error) {
	if s.stateContainsDirectory(directory) {
		marker := filepath.Join(directory, "."+s.options.ProjectName+"-backup")
		info, err := os.Lstat(marker)
		if err != nil {
			return false, fmt.Errorf("backup marker %q is unavailable: %w", marker, err)
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return false, fmt.Errorf("backup marker %q is not a regular file", marker)
		}
	}
	probe := s.options.DirectoryProbe
	if probe == nil {
		probe = EnsureBackupDir
	}
	result := make(chan error, 1)
	go func() { result <- probe(directory) }()
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	select {
	case err := <-result:
		return err == nil, err
	case <-timer.C:
		return false, fmt.Errorf("backup directory probe exceeded 30 seconds")
	}
}

func (s *Scheduler) stateContainsDirectory(directory string) bool {
	for _, stored := range s.state.Directories {
		if stored == directory {
			return true
		}
	}
	return false
}

func (s *Scheduler) directoryHasBackups(directory string) bool {
	if s.stateContainsDirectory(directory) {
		return true
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.Type().IsRegular() {
			if _, _, ok := s.classifyBackupName(entry.Name()); ok {
				return true
			}
		}
	}
	return false
}

func (s *Scheduler) recordSuccessfulBackup(directory string) error {
	marker := filepath.Join(directory, "."+s.options.ProjectName+"-backup")
	file, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("write backup marker %q: %w", marker, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close backup marker %q: %w", marker, err)
	}
	s.state.Primary = s.primaryDir
	if !s.stateContainsDirectory(directory) {
		s.state.Directories = append(s.state.Directories, directory)
		sort.Strings(s.state.Directories)
	}
	return s.writeState()
}

func (s *Scheduler) writeState() error {
	if s.statePath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.statePath), 0o700); err != nil {
		return fmt.Errorf("create backup state directory: %w", err)
	}
	contents, err := json.Marshal(s.state)
	if err != nil {
		return fmt.Errorf("encode backup state: %w", err)
	}
	file, err := os.CreateTemp(filepath.Dir(s.statePath), ".countries-backup-state-*" )
	if err != nil {
		return fmt.Errorf("stage backup state: %w", err)
	}
	temporary := file.Name()
	defer func() { _ = os.Remove(temporary) }()
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return fmt.Errorf("secure staged backup state: %w", err)
	}
	if _, err := file.Write(contents); err != nil {
		_ = file.Close()
		return fmt.Errorf("write staged backup state: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync staged backup state: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close staged backup state: %w", err)
	}
	if err := installBackupReplacement(temporary, s.statePath); err != nil {
		return fmt.Errorf("install backup state: %w", err)
	}
	return nil
}

func (s *Scheduler) syncFallbackLocked(ctx context.Context) (bool, error) {
	if s.fallbackDir == s.primaryDir || !s.directoryHasBackups(s.fallbackDir) {
		return false, nil
	}
	fallbackAvailable, fallbackErr := s.directoryAvailable(s.fallbackDir)
	if !fallbackAvailable {
		return false, fmt.Errorf("backup fallback directory %q is unavailable: %v", s.fallbackDir, fallbackErr)
	}
	entries, err := os.ReadDir(s.fallbackDir)
	if err != nil {
		return false, fmt.Errorf("read backup fallback directory: %w", err)
	}
	type archiveEntry struct {
		name string
		kind string
	}
	archives := make([]archiveEntry, 0, len(entries))
	for _, entry := range entries {
		if err := contextErr(ctx); err != nil {
			return false, err
		}
		if !entry.Type().IsRegular() {
			continue
		}
		kind, _, ok := s.classifyBackupName(entry.Name())
		if ok {
			archives = append(archives, archiveEntry{name: entry.Name(), kind: kind})
		}
	}
	sort.SliceStable(archives, func(i, j int) bool {
		order := map[string]int{"full": 0, "daily": 1, "hourly": 2}
		if order[archives[i].kind] == order[archives[j].kind] {
			return archives[i].name < archives[j].name
		}
		return order[archives[i].kind] < order[archives[j].kind]
	})
	for _, archive := range archives {
		if err := contextErr(ctx); err != nil {
			return false, err
		}
		source := filepath.Join(s.fallbackDir, archive.name)
		destination := filepath.Join(s.primaryDir, archive.name)
		if err := s.syncBackupFile(source, destination); err != nil {
			return false, fmt.Errorf("sync backup %q: %w", archive.name, err)
		}
	}
	remaining, err := os.ReadDir(s.fallbackDir)
	if err != nil {
		return false, fmt.Errorf("inspect backup fallback after sync: %w", err)
	}
	stillHasBackups := false
	for _, entry := range remaining {
		if entry.Type().IsRegular() {
			if _, _, ok := s.classifyBackupName(entry.Name()); ok {
				stillHasBackups = true
				break
			}
		}
	}
	if !stillHasBackups {
		directories := s.state.Directories[:0]
		for _, directory := range s.state.Directories {
			if directory != s.fallbackDir {
				directories = append(directories, directory)
			}
		}
		s.state.Directories = directories
	}
	if err := s.writeState(); err != nil {
		return false, err
	}
	return len(archives) > 0, nil
}

func (s *Scheduler) syncBackupFile(source, destination string) error {
	sourceInfo, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !sourceInfo.Mode().IsRegular() || sourceInfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("fallback archive is not a regular file")
	}
	sourceHash, err := fileSHA256(source)
	if err != nil {
		return fmt.Errorf("hash fallback archive: %w", err)
	}
	destinationInfo, err := os.Lstat(destination)
	if err == nil {
		if !destinationInfo.Mode().IsRegular() || destinationInfo.Mode()&os.ModeSymlink != 0 {
			return errors.New("primary archive destination is not a regular file")
		}
		if !sourceInfo.ModTime().After(destinationInfo.ModTime()) {
			if err := os.Remove(source); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("remove older fallback archive: %w", err)
			}
			return nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	staged, err := os.CreateTemp(filepath.Dir(destination), "."+s.options.ProjectName+"-backup-partial-*")
	if err != nil {
		return fmt.Errorf("create primary temporary archive: %w", err)
	}
	stagedPath := staged.Name()
	defer func() { _ = os.Remove(stagedPath) }()
	if err := staged.Chmod(0o600); err != nil {
		_ = staged.Close()
		return err
	}
	input, err := os.Open(source)
	if err != nil {
		_ = staged.Close()
		return err
	}
	hasher := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(staged, hasher), input)
	closeInputErr := input.Close()
	if copyErr != nil {
		_ = staged.Close()
		return fmt.Errorf("copy fallback archive: %w", copyErr)
	}
	if closeInputErr != nil {
		_ = staged.Close()
		return fmt.Errorf("close fallback archive: %w", closeInputErr)
	}
	if err := staged.Sync(); err != nil {
		_ = staged.Close()
		return fmt.Errorf("sync primary temporary archive: %w", err)
	}
	if err := staged.Close(); err != nil {
		return fmt.Errorf("close primary temporary archive: %w", err)
	}
	if hex.EncodeToString(hasher.Sum(nil)) != sourceHash {
		return errors.New("fallback archive checksum changed during copy")
	}
	if err := installBackupReplacement(stagedPath, destination); err != nil {
		return err
	}
	if err := os.Remove(source); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove synced fallback archive: %w", err)
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	hasher := sha256.New()
	_, copyErr := io.Copy(hasher, file)
	closeErr := file.Close()
	if copyErr != nil {
		return "", copyErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func installBackupReplacement(stagedPath, destination string) error {
	if _, err := os.Lstat(destination); errors.Is(err, fs.ErrNotExist) {
		if err := os.Rename(stagedPath, destination); err != nil {
			return fmt.Errorf("install synced backup: %w", err)
		}
		return nil
	} else if err != nil {
		return err
	}
	old, err := os.CreateTemp(filepath.Dir(destination), ".countries-backup-replaced-*")
	if err != nil {
		return fmt.Errorf("reserve old backup name: %w", err)
	}
	oldPath := old.Name()
	if err := old.Close(); err != nil {
		_ = os.Remove(oldPath)
		return err
	}
	if err := os.Remove(oldPath); err != nil {
		return err
	}
	if err := os.Rename(stagedPath, destination); err == nil {
		_ = os.Remove(oldPath)
		return nil
	}
	if err := os.Rename(destination, oldPath); err != nil {
		return fmt.Errorf("stage previous backup: %w", err)
	}
	if err := os.Rename(stagedPath, destination); err != nil {
		rollbackErr := os.Rename(oldPath, destination)
		if rollbackErr != nil {
			return fmt.Errorf("install synced backup: %v; restore previous backup: %w", err, rollbackErr)
		}
		return fmt.Errorf("install synced backup: %w", err)
	}
	if err := os.Remove(oldPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove replaced backup: %w", err)
	}
	return nil
}

// RunDaily creates the cumulative incremental against the latest full before
// creating the new full, both from the same snapshot instant.
func (s *Scheduler) RunDaily(ctx context.Context) (ScheduleResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.selectTargetLocked(ctx); err != nil {
		return ScheduleResult{}, err
	}
	if err := sweepBackupTemporaryFiles(s.backupDir); err != nil {
		return ScheduleResult{}, fmt.Errorf("backup temporary-file sweep: %w", err)
	}
	candidatePath, err := s.newestFullCandidate(ctx)
	if err != nil {
		return ScheduleResult{}, err
	}
	var latest *Result
	forceTimestampedFull := false
	if candidatePath != "" {
		matches, headerErr := backupPasswordMatches(candidatePath, s.options.Backup.Password)
		if headerErr != nil {
			log.Printf("WARN: latest backup base is corrupt; skipping daily incremental: %v", headerErr)
			forceTimestampedFull = true
		} else if !matches {
			log.Printf("INFO: backup encryption password changed; skipping daily incremental")
			forceTimestampedFull = true
		} else {
			verified, verifyErr := VerifyWithCacheDir(ctx, candidatePath, s.options.Backup.Password, s.options.Backup.Limits, s.options.Backup.CacheDir)
			if verifyErr != nil {
				log.Printf("WARN: latest backup base failed verification; skipping daily incremental: %v", verifyErr)
				forceTimestampedFull = true
			} else if verified.Manifest.Type == "full" {
				latest = &verified
			}
		}
	}
	if skip, reason, err := s.diskPressure(); err != nil {
		return ScheduleResult{}, err
	} else if skip {
		return ScheduleResult{Skipped: true, SkipReason: reason}, nil
	}
	snapshotAt := s.options.Now().UTC()
	fullPath := s.fullPath(snapshotAt)
	if forceTimestampedFull {
		fullPath = s.timestampedFullPath(snapshotAt)
	}
	if _, err := os.Lstat(fullPath); err == nil && !forceTimestampedFull {
		if existing, verifyErr := VerifyWithCacheDir(ctx, fullPath, s.options.Backup.Password, s.options.Backup.Limits, s.options.Backup.CacheDir); verifyErr == nil && existing.Manifest.Type == "full" {
			return ScheduleResult{Skipped: true, SkipReason: "daily full backup already exists for this date"}, nil
		}
		fullPath = s.timestampedFullPath(snapshotAt)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return ScheduleResult{}, err
	}
	if _, err := os.Lstat(fullPath); err == nil {
		return ScheduleResult{}, fmt.Errorf("full backup filename already exists: %s", fullPath)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return ScheduleResult{}, err
	}
	snapshot, err := CaptureSnapshot(ctx, s.options.Backup)
	if err != nil {
		return ScheduleResult{}, fmt.Errorf("capture daily backup snapshot: %w", err)
	}
	result := ScheduleResult{}
	if latest != nil {
		incrementalPath := s.archivePath("daily")
		backupOptions := s.options.Backup
		backupOptions.BackupDir = s.backupDir
		backupOptions.Type = "incremental"
		backupOptions.SnapshotAt = snapshotAt
		backupOptions.BaseBackup = filepath.Base(latest.Path)
		backupOptions.BaseArchivePath = latest.Path
		backupOptions.BaseSHA256 = latest.Manifest.SHA256
		backupOptions.Snapshot = snapshot
		incremental, err := s.options.Create(ctx, incrementalPath, backupOptions)
		if err != nil {
			return result, fmt.Errorf("create daily incremental: %w", err)
		}
		if err := removeAlternateIncremental(incrementalPath); err != nil {
			return result, fmt.Errorf("replace old daily incremental: %w", err)
		}
		if err := s.recordSuccessfulBackup(s.backupDir); err != nil {
			return result, fmt.Errorf("record daily incremental backup location: %w", err)
		}
		result.Incremental = &incremental
	}
	backupOptions := s.options.Backup
	backupOptions.BackupDir = s.backupDir
	backupOptions.Type = "full"
	backupOptions.SnapshotAt = snapshotAt
	backupOptions.BaseBackup = ""
	backupOptions.BaseArchivePath = ""
	backupOptions.BaseSHA256 = ""
	backupOptions.Deleted = nil
	backupOptions.Snapshot = snapshot
	full, err := s.options.Create(ctx, fullPath, backupOptions)
	if err != nil {
		return result, fmt.Errorf("create daily full backup: %w", err)
	}
	if err := s.recordSuccessfulBackup(s.backupDir); err != nil {
		return result, fmt.Errorf("record daily full backup location: %w", err)
	}
	result.Full = &full
	deleted, err := s.applyRetentionLocked(ctx)
	if err != nil {
		return result, fmt.Errorf("apply backup retention: %w", err)
	}
	result.Deleted = deleted
	return result, nil
}

// EnsureBackupDir creates and secures the configured backup directory and verifies it is writable.
func EnsureBackupDir(path string) error {
	mode := os.FileMode(0o700)
	if privilege.IsElevated() {
		mode = 0o755
	}
	if err := paths.EnsureDir(path); err != nil {
		return backupDirectoryError(path, mode, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		return backupDirectoryError(path, mode, err)
	}
	probe, err := os.CreateTemp(path, ".countries-backup-probe-*")
	if err != nil {
		return backupDirectoryError(path, mode, err)
	}
	probePath := probe.Name()
	if err := probe.Close(); err != nil {
		_ = os.Remove(probePath)
		return backupDirectoryError(path, mode, err)
	}
	if err := os.Remove(probePath); err != nil {
		return backupDirectoryError(path, mode, err)
	}
	return nil
}

func backupDirectoryError(path string, expectedMode os.FileMode, cause error) error {
	owner := "unknown"
	mode := expectedMode.String()
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm().String()
		value := reflect.ValueOf(info.Sys())
		indirect := reflect.Indirect(value)
		if indirect.IsValid() && indirect.Kind() == reflect.Struct {
			uid := indirect.FieldByName("Uid")
			if uid.IsValid() && uid.CanUint() {
				if account, err := user.LookupId(strconv.FormatUint(uid.Uint(), 10)); err == nil {
					owner = account.Username
				}
			}
		}
	}
	running := "unknown"
	if account, err := user.Current(); err == nil {
		running = account.Username
	}
	return fmt.Errorf("backup directory %q (owner %s, mode %s; running user %s) is unavailable: %w", path, owner, mode, running, cause)
}

func sweepBackupTemporaryFiles(directory string) error {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".backup-verify-") || strings.HasPrefix(name, ".countries-backup-probe-") || strings.HasPrefix(name, ".countries-backup-partial-") {
			if err := os.Remove(filepath.Join(directory, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// RunHourly creates a cumulative incremental against the newest full archive.
func (s *Scheduler) RunHourly(ctx context.Context) (ScheduleResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.selectTargetLocked(ctx); err != nil {
		return ScheduleResult{}, err
	}
	if err := sweepBackupTemporaryFiles(s.backupDir); err != nil {
		return ScheduleResult{}, fmt.Errorf("backup temporary-file sweep: %w", err)
	}
	latest, err := s.latestFull(ctx)
	if err != nil {
		return ScheduleResult{}, err
	}
	if latest == nil {
		return ScheduleResult{Skipped: true, SkipReason: "no full backup exists"}, nil
	}
	if skip, reason, err := s.diskPressure(); err != nil {
		return ScheduleResult{}, err
	} else if skip {
		return ScheduleResult{Skipped: true, SkipReason: reason}, nil
	}
	backupOptions := s.options.Backup
	backupOptions.BackupDir = s.backupDir
	backupOptions.Type = "incremental"
	backupOptions.SnapshotAt = s.options.Now().UTC()
	backupOptions.BaseBackup = filepath.Base(latest.Path)
	backupOptions.BaseArchivePath = latest.Path
	backupOptions.BaseSHA256 = latest.Manifest.SHA256
	result, err := s.options.Create(ctx, s.archivePath("hourly"), backupOptions)
	if err != nil {
		return ScheduleResult{}, fmt.Errorf("create hourly incremental: %w", err)
	}
	if err := removeAlternateIncremental(s.archivePath("hourly")); err != nil {
		return ScheduleResult{Incremental: &result}, fmt.Errorf("replace old hourly incremental: %w", err)
	}
	if err := s.recordSuccessfulBackup(s.backupDir); err != nil {
		return ScheduleResult{Incremental: &result}, fmt.Errorf("record hourly incremental backup location: %w", err)
	}
	deleted, err := s.applyRetentionLocked(ctx)
	if err != nil {
		return ScheduleResult{Incremental: &result}, fmt.Errorf("apply backup retention: %w", err)
	}
	return ScheduleResult{Incremental: &result, Deleted: deleted}, nil
}

func removeAlternateIncremental(path string) error {
	var alternate string
	switch {
	case strings.HasSuffix(path, ".tar.gz.enc"):
		alternate = strings.TrimSuffix(path, ".enc")
	case strings.HasSuffix(path, ".tar.gz"):
		alternate = path + ".enc"
	default:
		return fmt.Errorf("incremental archive has an unsupported extension: %s", filepath.Base(path))
	}
	if err := os.Remove(alternate); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// ApplyRetention prunes only recognized project backup paths and returns the
// deleted paths. Daily/hourly incrementals are kept, along with their full bases.
func (s *Scheduler) ApplyRetention(ctx context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applyRetentionLocked(ctx)
}

func (s *Scheduler) applyRetentionLocked(ctx context.Context) ([]string, error) {
	entries, err := os.ReadDir(s.backupDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	backups := make([]backupCandidate, 0)
	for _, entry := range entries {
		if err := contextErr(ctx); err != nil {
			return nil, err
		}
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		kind, timestamp, ok := s.classifyBackupName(name)
		if !ok {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		if timestamp.IsZero() {
			timestamp = info.ModTime()
		}
		candidate := backupCandidate{path: filepath.Join(s.backupDir, name), name: name, kind: kind, timestamp: timestamp, size: info.Size()}
		backups = append(backups, candidate)
	}
	sort.Slice(backups, func(i, j int) bool {
		if backups[i].timestamp.Equal(backups[j].timestamp) {
			return backups[i].name < backups[j].name
		}
		return backups[i].timestamp.Before(backups[j].timestamp)
	})
	keep := make(map[string]bool)
	markNewestMatching(backups, keep, s.options.Retention.KeepYearly, func(item backupCandidate) bool {
		return item.kind == "full" && item.timestamp.Month() == time.January && item.timestamp.Day() == 1
	})
	markNewestMatching(backups, keep, s.options.Retention.KeepMonthly, func(item backupCandidate) bool {
		return item.kind == "full" && item.timestamp.Day() == 1
	})
	markNewestMatching(backups, keep, s.options.Retention.KeepWeekly, func(item backupCandidate) bool {
		return item.kind == "full" && item.timestamp.Weekday() == time.Sunday
	})
	markNewestMatching(backups, keep, s.options.Retention.MaxBackups, func(item backupCandidate) bool {
		return item.kind == "full"
	})
	for _, item := range backups {
		if item.kind == "daily" || item.kind == "hourly" {
			keep[item.name] = true
		}
	}
	protectedBases := make(map[string]bool)
	incrementalBases := make(map[string]string)
	baseReferences := make(map[string]int)
	for _, item := range backups {
		if item.kind != "daily" && item.kind != "hourly" {
			continue
		}
		baseName, isIncremental, err := incrementalBaseReference(ctx, item.path, s.options.Backup.Limits, s.options.Backup.CacheDir)
		if err != nil {
			return nil, fmt.Errorf("inspect retained incremental %s: %w", item.name, err)
		}
		if isIncremental && baseName != "" {
			protectedBases[baseName] = true
			incrementalBases[item.name] = baseName
			baseReferences[baseName]++
			keep[baseName] = true
		}
	}
	deleted := make([]string, 0)
	for _, item := range backups {
		if item.kind == "daily" || item.kind == "hourly" || keep[item.name] {
			continue
		}
		if err := os.Remove(item.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return deleted, err
		}
		deleted = append(deleted, item.path)
	}
	capBytes, err := parseSizeCap(s.options.Retention.MaxTotalSize, s.backupDir, s.options.DiskUsage)
	if err != nil {
		return deleted, err
	}
	if capBytes > 0 {
		remaining := make([]backupCandidate, 0, len(backups)-len(deleted))
		var total int64
		for _, item := range backups {
			if containsPath(deleted, item.path) {
				continue
			}
			remaining = append(remaining, item)
			total += item.size
		}
		for total > capBytes {
			progress := false
			for _, item := range remaining {
				if total <= capBytes {
					break
				}
				if containsPath(deleted, item.path) || protectedBases[item.name] {
					continue
				}
				if err := os.Remove(item.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return deleted, err
				}
				total -= item.size
				deleted = append(deleted, item.path)
				progress = true
				if base := incrementalBases[item.name]; base != "" {
					baseReferences[base]--
					if baseReferences[base] <= 0 {
						delete(protectedBases, base)
					}
				}
			}
			if !progress {
				log.Printf("WARN: backup.cap_exceeded_protected_restore_set total=%d cap=%d", total, capBytes)
				break
			}
		}
	}
	return deleted, nil
}

type backupCandidate struct {
	path      string
	name      string
	kind      string
	timestamp time.Time
	size      int64
}

func (s *Scheduler) latestFull(ctx context.Context) (*Result, error) {
	path, err := s.newestFullCandidate(ctx)
	if err != nil || path == "" {
		return nil, err
	}
	verified, err := VerifyWithCacheDir(ctx, path, s.options.Backup.Password, s.options.Backup.Limits, s.options.Backup.CacheDir)
	if err != nil {
		return nil, err
	}
	if verified.Manifest.Type != "full" {
		return nil, errors.New("newest backup candidate is not a full backup")
	}
	return &verified, nil
}

func (s *Scheduler) newestFullCandidate(ctx context.Context) (string, error) {
	entries, err := os.ReadDir(s.backupDir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var latestPath string
	var latestTime time.Time
	for _, entry := range entries {
		if err := contextErr(ctx); err != nil {
			return "", err
		}
		if !entry.Type().IsRegular() {
			continue
		}
		kind, _, ok := s.classifyBackupName(entry.Name())
		if !ok || kind != "full" {
			continue
		}
		path := filepath.Join(s.backupDir, entry.Name())
		info, err := entry.Info()
		if err != nil {
			return "", err
		}
		candidateTime := info.ModTime()
		if _, parsed, ok := s.classifyBackupName(entry.Name()); ok && !parsed.IsZero() {
			candidateTime = parsed
		}
		if latestPath == "" || candidateTime.After(latestTime) {
			latestPath, latestTime = path, candidateTime
		}
	}
	return latestPath, nil
}

// NewestFullArchive selects a named full backup by filename date, then by
// modification time for files from the same date. It never opens archives.
func NewestFullArchive(ctx context.Context, projectName, backupDir string) (string, error) {
	if strings.TrimSpace(projectName) == "" || strings.TrimSpace(backupDir) == "" {
		return "", errors.New("newest full backup requires a project name and directory")
	}
	entries, err := os.ReadDir(backupDir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	prefix := projectName + "_backup_"
	var latestPath string
	var latestDate, latestModTime time.Time
	for _, entry := range entries {
		if err := contextErr(ctx); err != nil {
			return "", err
		}
		if entry.Type()&os.ModeSymlink != 0 || entry.IsDir() {
			continue
		}
		name := entry.Name()
		stem := strings.TrimSuffix(strings.TrimSuffix(name, ".enc"), ".tar.gz")
		if !strings.HasPrefix(stem, prefix) {
			continue
		}
		parts := backupDatePattern.FindStringSubmatch(strings.TrimPrefix(stem, prefix))
		if parts == nil {
			continue
		}
		date, err := time.Parse("2006-01-02", parts[1])
		if err != nil {
			continue
		}
		info, err := os.Lstat(filepath.Join(backupDir, name))
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if latestPath == "" || date.After(latestDate) || date.Equal(latestDate) && info.ModTime().After(latestModTime) {
			latestPath, latestDate, latestModTime = filepath.Join(backupDir, name), date, info.ModTime()
		}
	}
	return latestPath, nil
}

// NewestFullArchiveFromDirs selects the newest full archive across all supplied
// directories. An unavailable directory does not hide a backup in another one.
func NewestFullArchiveFromDirs(ctx context.Context, projectName string, backupDirs []string) (string, error) {
	if strings.TrimSpace(projectName) == "" {
		return "", errors.New("newest full backup requires a project name")
	}
	var latestPath string
	var latestDate, latestModTime time.Time
	var firstErr error
	seen := make(map[string]bool, len(backupDirs))
	for _, backupDir := range backupDirs {
		if strings.TrimSpace(backupDir) == "" || seen[backupDir] {
			continue
		}
		seen[backupDir] = true
		path, err := NewestFullArchive(ctx, projectName, backupDir)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if path == "" {
			continue
		}
		stem := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(path), ".enc"), ".tar.gz")
		parts := backupDatePattern.FindStringSubmatch(strings.TrimPrefix(stem, projectName+"_backup_"))
		if parts == nil {
			continue
		}
		date, err := time.Parse("2006-01-02", parts[1])
		if err != nil {
			continue
		}
		info, err := os.Lstat(path)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if latestPath == "" || date.After(latestDate) || date.Equal(latestDate) && info.ModTime().After(latestModTime) {
			latestPath, latestDate, latestModTime = path, date, info.ModTime()
		}
	}
	if latestPath != "" {
		return latestPath, nil
	}
	return "", firstErr
}

// DefaultTestArchives returns the newest full backup and every present daily or
// hourly incremental archive, in the order the maintenance command verifies them.
func DefaultTestArchives(ctx context.Context, projectName, backupDir string) ([]string, error) {
	full, err := NewestFullArchive(ctx, projectName, backupDir)
	if err != nil {
		return nil, err
	}
	if full == "" {
		return nil, nil
	}
	archives := []string{full}
	for _, kind := range []string{"daily", "hourly"} {
		for _, extension := range []string{".tar.gz", ".tar.gz.enc"} {
			path := filepath.Join(backupDir, projectName+"-"+kind+extension)
			info, err := os.Lstat(path)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("inspect %s incremental backup: %w", kind, err)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("%s incremental backup is a symbolic link: %s", kind, path)
			}
			if info.Mode().IsRegular() {
				archives = append(archives, path)
			}
		}
	}
	return archives, nil
}

// DefaultTestArchivesFromDirs selects the newest full and all present
// incrementals from primary and fallback storage locations.
func DefaultTestArchivesFromDirs(ctx context.Context, projectName string, backupDirs []string) ([]string, error) {
	full, err := NewestFullArchiveFromDirs(ctx, projectName, backupDirs)
	if err != nil || full == "" {
		return nil, err
	}
	archives := []string{full}
	seenDirs := make(map[string]bool, len(backupDirs))
	for _, directory := range backupDirs {
		if strings.TrimSpace(directory) == "" || seenDirs[directory] {
			continue
		}
		seenDirs[directory] = true
	}
	for _, kind := range []string{"daily", "hourly"} {
		for _, extension := range []string{".tar.gz", ".tar.gz.enc"} {
			name := projectName + "-" + kind + extension
			var selected string
			var selectedTime time.Time
			var firstErr error
			for _, directory := range backupDirs {
				if strings.TrimSpace(directory) == "" {
					continue
				}
				path := filepath.Join(directory, name)
				info, err := os.Lstat(path)
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				if err != nil {
					if firstErr == nil {
						firstErr = err
					}
					continue
				}
				if info.Mode()&os.ModeSymlink != 0 {
					return nil, fmt.Errorf("%s incremental backup is a symbolic link: %s", kind, path)
				}
				if info.Mode().IsRegular() && (selected == "" || info.ModTime().After(selectedTime)) {
					selected, selectedTime = path, info.ModTime()
				}
			}
			if selected != "" {
				archives = append(archives, selected)
			} else if firstErr != nil {
				return nil, fmt.Errorf("inspect %s incremental backup: %w", kind, firstErr)
			}
		}
	}
	return archives, nil
}

func (s *Scheduler) diskPressure() (bool, string, error) {
	usage, err := s.options.DiskUsage(s.backupDir)
	if err != nil {
		return false, "", fmt.Errorf("inspect backup disk usage: %w", err)
	}
	usedPercent := float64(0)
	if usage.TotalBytes > 0 && usage.FreeBytes <= usage.TotalBytes {
		usedPercent = float64(usage.TotalBytes-usage.FreeBytes) * 100 / float64(usage.TotalBytes)
	}
	if usedPercent > float64(s.options.DiskThreshold) {
		return true, fmt.Sprintf("disk usage %.2f%% exceeds threshold %d%%", usedPercent, s.options.DiskThreshold), nil
	}
	latestSize, err := s.latestBackupSize()
	if err != nil {
		return false, "", err
	}
	if latestSize > 0 && usage.FreeBytes < uint64(latestSize)*2 {
		return true, fmt.Sprintf("free space %d bytes is below twice the latest backup size %d bytes", usage.FreeBytes, latestSize), nil
	}
	return false, "", nil
}

func (s *Scheduler) latestBackupSize() (int64, error) {
	entries, err := os.ReadDir(s.backupDir)
	if err != nil {
		return 0, err
	}
	var newest time.Time
	var size int64
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		if _, _, ok := s.classifyBackupName(entry.Name()); !ok {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return 0, err
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
			size = info.Size()
		}
	}
	return size, nil
}

func (s *Scheduler) classifyBackupName(name string) (string, time.Time, bool) {
	if name == s.options.ProjectName+"-daily.tar.gz" || name == s.options.ProjectName+"-daily.tar.gz.enc" {
		return "daily", time.Time{}, true
	}
	if name == s.options.ProjectName+"-hourly.tar.gz" || name == s.options.ProjectName+"-hourly.tar.gz.enc" {
		return "hourly", time.Time{}, true
	}
	prefix := s.options.ProjectName + "_backup_"
	if !strings.HasPrefix(name, prefix) {
		return "", time.Time{}, false
	}
	stem := strings.TrimPrefix(name, prefix)
	if strings.HasSuffix(stem, ".tar.gz.enc") {
		stem = strings.TrimSuffix(stem, ".tar.gz.enc")
	} else if strings.HasSuffix(stem, ".tar.gz") {
		stem = strings.TrimSuffix(stem, ".tar.gz")
	}
	parts := backupDatePattern.FindStringSubmatch(stem)
	if parts == nil {
		return "full", time.Time{}, true
	}
	layout, value := "2006-01-02", parts[1]
	if parts[2] != "" {
		layout = "2006-01-02_150405"
		value += "_" + parts[2]
	}
	parsed, err := time.Parse(layout, value)
	if err != nil {
		return "full", time.Time{}, true
	}
	return "full", parsed, true
}

func (s *Scheduler) archivePath(kind string) string {
	extension := ".tar.gz"
	if s.options.Backup.Password != "" {
		extension += ".enc"
	}
	return filepath.Join(s.backupDir, s.options.ProjectName+"-"+kind+extension)
}

func (s *Scheduler) fullPath(snapshotAt time.Time) string {
	extension := ".tar.gz"
	if s.options.Backup.Password != "" {
		extension += ".enc"
	}
	return filepath.Join(s.backupDir, s.options.ProjectName+"_backup_"+snapshotAt.Format("2006-01-02")+extension)
}

func (s *Scheduler) timestampedFullPath(snapshotAt time.Time) string {
	extension := ".tar.gz"
	if s.options.Backup.Password != "" {
		extension += ".enc"
	}
	return filepath.Join(s.backupDir, s.options.ProjectName+"_backup_"+snapshotAt.Format("2006-01-02_150405")+extension)
}

func markNewestMatching(backups []backupCandidate, keep map[string]bool, count int, predicate func(backupCandidate) bool) {
	marked := 0
	for index := len(backups) - 1; index >= 0 && marked < count; index-- {
		if !keep[backups[index].name] && predicate(backups[index]) {
			keep[backups[index].name] = true
			marked++
		}
	}
}

func readManifest(ctx context.Context, path, password string, limits Limits, cacheDir string) (Manifest, error) {
	verified, err := VerifyWithCacheDir(ctx, path, password, limits, cacheDir)
	if err != nil {
		return Manifest{}, err
	}
	return verified.Manifest, nil
}

func incrementalBaseReference(ctx context.Context, path string, limits Limits, cacheDir string) (string, bool, error) {
	header, encrypted, err := readEncryptedBackupHeader(path)
	if err != nil {
		return "", false, err
	}
	if encrypted {
		if header.baseBackup == "" {
			return "", false, errors.New("encrypted incremental header has no base reference")
		}
		return header.baseBackup, true, nil
	}
	manifest, err := readManifest(ctx, path, "", limits, cacheDir)
	if err != nil {
		return "", false, err
	}
	if manifest.Type != "incremental" || manifest.BaseBackup == "" {
		return "", false, errors.New("incremental archive has no valid base reference")
	}
	return manifest.BaseBackup, true, nil
}

func parseSizeCap(value, volume string, usage DiskUsageFunc) (int64, error) {
	value = strings.TrimSpace(strings.ToLower(value))
	if value == "" || value == "0" || value == "false" || value == "no" || value == "none" || value == "disable" || value == "disabled" || value == "off" {
		return 0, nil
	}
	if strings.HasSuffix(value, "%") {
		percent, err := strconv.ParseUint(strings.TrimSuffix(value, "%"), 10, 64)
		if err != nil || percent > 100 {
			return 0, fmt.Errorf("invalid backup size cap %q", value)
		}
		capacity, err := usage(volume)
		if err != nil {
			return 0, err
		}
		return int64(capacity.TotalBytes/100*percent + capacity.TotalBytes%100*percent/100), nil
	}
	units := map[byte]uint64{'k': 1 << 10, 'm': 1 << 20, 'g': 1 << 30, 't': 1 << 40}
	if value == "" {
		return 0, errors.New("backup size cap is empty")
	}
	value = strings.TrimSuffix(value, "b")
	last := value[len(value)-1]
	multiplier := uint64(1)
	if unit, ok := units[last]; ok {
		multiplier = unit
		value = value[:len(value)-1]
	}
	amount, err := strconv.ParseUint(value, 10, 64)
	if err != nil || amount > uint64(^uint64(0))/multiplier || amount*multiplier > uint64(^uint64(0)>>1) {
		return 0, fmt.Errorf("invalid backup size cap %q", value)
	}
	return int64(amount * multiplier), nil
}

func containsPath(paths []string, value string) bool {
	for _, path := range paths {
		if path == value {
			return true
		}
	}
	return false
}

func platformDiskUsage(path string) (DiskUsage, error) {
	usage, err := disk.Usage(path)
	if err != nil {
		return DiskUsage{}, err
	}
	return DiskUsage{FreeBytes: usage.Free, TotalBytes: usage.Total}, nil
}
