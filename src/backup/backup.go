// Package backup creates, verifies, and safely restores application archives.
package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/apimgr/countries/src/auditlog"
	"github.com/apimgr/countries/src/database"
	"github.com/apimgr/countries/src/paths"
	"github.com/apimgr/countries/src/securitykey"
	"golang.org/x/crypto/argon2"
	"gopkg.in/yaml.v3"
	_ "modernc.org/sqlite"
)

const (
	manifestName     = "manifest.json"
	encryptedMagic   = "BKUP1"
	defaultFileCap   = int64(512 << 20)
	defaultArchive   = int64(1 << 30)
	defaultExpanded  = int64(4 << 30)
	defaultFileCount = 10000
	externalCertPath = "ssl-external/cert"
	externalKeyPath  = "ssl-external/key"
)

// Manifest describes the archive payload and the files represented in it.
type Manifest struct {
	Version          string            `json:"version"`
	CreatedAt        string            `json:"created_at"`
	CreatedBy        string            `json:"created_by"`
	AppVersion       string            `json:"app_version"`
	SourceDriver     string            `json:"source_driver,omitempty"`
	ExternalTLSFiles map[string]string `json:"external_tls_files,omitempty"`
	Contents         []string          `json:"contents"`
	Encrypted        bool              `json:"encrypted"`
	EncryptionMethod string            `json:"encryption_method,omitempty"`
	Checksum         string            `json:"-"`
	SHA256           string            `json:"sha256"`
	Type             string            `json:"type"`
	SnapshotAt       string            `json:"snapshot_at"`
	BaseBackup       string            `json:"base_backup,omitempty"`
	BaseSHA256       string            `json:"base_sha256,omitempty"`
	Deleted          []string          `json:"deleted,omitempty"`
	Files            []FileRecord      `json:"files"`
}

// FileRecord carries the full archive's content index used by verification and incrementals.
type FileRecord struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	MTime  int64  `json:"mtime"`
}

// Limits bound untrusted restore input. Zero fields use the PART 21 defaults.
type Limits struct {
	MaxArchiveSize  int64
	MaxExpandedSize int64
	MaxFiles        int
	MaxFileSize     int64
	MaxRatio        int64
	MaxPathLength   int
}

var ErrRestoreLimit = errors.New("ERR_RESTORE_LIMIT")

func restoreLimitError(message string) error {
	return fmt.Errorf("%w: %s", ErrRestoreLimit, message)
}

// Options specifies the source roots and backup policy.
type Options struct {
	ConfigDir          string
	DataDir            string
	DatabasePath       string
	DatabaseDriver     string
	CachePath          string
	SecretsDB          *sql.DB
	SourceDatabasePath string
	BackupDir          string
	CacheDir           string
	AppVersion         string
	CreatedBy          string
	Password           string
	Compliance         bool
	IncludeSSL         bool
	IncludeData        bool
	TLSFiles           map[string]string
	ExternalTLSFiles   map[string]string
	Type               string
	SnapshotAt         time.Time
	BaseBackup         string
	BaseArchivePath    string
	BaseSHA256         string
	Deleted            []string
	ExcludedDataPaths  []string
	Limits             Limits
	Snapshot           *Snapshot
}

// Snapshot holds one captured source state for creating multiple archives
// with identical contents, such as a daily incremental and its full backup.
type Snapshot struct {
	files map[string]fileData
}

// Result reports the verified archive and its manifest.
type Result struct {
	Path     string
	Size     int64
	SHA256   string
	Manifest Manifest
}

// RestoreOptions identifies the installation roots and the active database path.
type RestoreOptions struct {
	ConfigDir               string
	DataDir                 string
	CacheDir                string
	LogsDir                 string
	DatabasePath            string
	EncryptionKey           string
	ScheduledBackupPassword string
	RemoteDatabase          *sql.DB
	SecretsDB               *sql.DB
	TLSFileDestinations     map[string]string
	Limits                  Limits
}

// Create writes a single verified archive. The compressed tar stream is held
// in memory so plaintext never reaches disk when encryption is enabled.
func Create(ctx context.Context, destination string, options Options) (Result, error) {
	if options.Compliance && strings.TrimSpace(options.Password) == "" {
		return Result{}, errors.New("compliance mode requires an encrypted backup password")
	}
	if options.Type == "" {
		options.Type = "full"
	}
	if options.Type != "full" && options.Type != "incremental" {
		return Result{}, fmt.Errorf("unsupported backup type %q", options.Type)
	}
	if options.Type == "incremental" && (options.BaseBackup == "" || options.BaseSHA256 == "") {
		return Result{}, errors.New("incremental backup requires its base filename and checksum")
	}
	if options.Type == "incremental" && (filepath.Base(options.BaseBackup) != options.BaseBackup || options.BaseArchivePath == "" || filepath.Base(options.BaseArchivePath) != options.BaseBackup) {
		return Result{}, errors.New("incremental base filename must match its archive path")
	}
	if options.SnapshotAt.IsZero() {
		options.SnapshotAt = time.Now().UTC()
	} else {
		options.SnapshotAt = options.SnapshotAt.UTC()
	}
	if options.CreatedBy == "" {
		options.CreatedBy = "operator"
	}
	var files map[string]fileData
	var err error
	if options.Snapshot != nil {
		files = cloneFiles(options.Snapshot.files)
	} else {
		files, err = captureSnapshotFiles(ctx, options)
		if err != nil {
			return Result{}, err
		}
	}
	if len(files) > normalizedLimits(options.Limits).MaxFiles {
		return Result{}, errors.New("backup exceeds maximum file count")
	}
	var expandedSize int64
	for _, file := range files {
		if int64(len(file.content)) > normalizedLimits(options.Limits).MaxExpandedSize-expandedSize {
			return Result{}, errors.New("backup exceeds maximum expanded size")
		}
		expandedSize += int64(len(file.content))
	}
	if options.Type == "full" {
		remoteDatabase := isRemoteDatabaseDriver(options.DatabaseDriver)
		if _, ok := files["data/server.db"]; !ok && !remoteDatabase {
			return Result{}, errors.New("main database is missing from backup input")
		}
	}
	if options.Type == "incremental" {
		basePath := options.BaseArchivePath
		if basePath == "" {
			return Result{}, errors.New("incremental backup requires the base archive path")
		}
		base, err := VerifyWithCacheDir(ctx, basePath, options.Password, options.Limits, options.CacheDir)
		if err != nil {
			return Result{}, fmt.Errorf("verify incremental base: %w", err)
		}
		if base.Manifest.Type != "full" || filepath.Base(options.BaseBackup) != options.BaseBackup || filepath.Base(basePath) != options.BaseBackup || !strings.EqualFold(base.Manifest.SHA256, options.BaseSHA256) {
			return Result{}, errors.New("incremental base must name a valid full backup and match its checksum")
		}
		baseFiles := make(map[string]FileRecord, len(base.Manifest.Files))
		for _, file := range base.Manifest.Files {
			baseFiles[file.Path] = file
		}
		deleted := make([]string, 0)
		present := make(map[string]struct{}, len(files))
		for name := range files {
			present[name] = struct{}{}
		}
		for name, current := range files {
			digest := sha256.Sum256(current.content)
			old, exists := baseFiles[name]
			if !exists || old.Size != int64(len(current.content)) || old.MTime != current.mtime || old.SHA256 != hex.EncodeToString(digest[:]) {
				continue
			}
			delete(files, name)
		}
		for name := range baseFiles {
			if _, exists := present[name]; !exists {
				deleted = append(deleted, name)
			}
		}
		sort.Strings(deleted)
		options.Deleted = deleted
	}
	manifest := buildManifest(files, options)
	payload, err := marshalArchive(files, manifest)
	if err != nil {
		return Result{}, err
	}
	if options.Password != "" {
		baseName := ""
		if options.Type == "incremental" {
			baseName = options.BaseBackup
		}
		payload, err = encrypt(payload, options.Password, baseName)
		if err != nil {
			return Result{}, err
		}
	}
	limits := normalizedLimits(options.Limits)
	if int64(len(payload)) > limits.MaxArchiveSize {
		return Result{}, fmt.Errorf("backup archive exceeds maximum size of %d bytes", limits.MaxArchiveSize)
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return Result{}, fmt.Errorf("create backup directory: %w", err)
	}
	archiveStageDir, err := createCacheTempDir(options.CacheDir, "countries-backup-archive-")
	if err != nil {
		return Result{}, fmt.Errorf("create archive staging workspace: %w", err)
	}
	defer func() { _ = os.RemoveAll(archiveStageDir) }()
	archiveStagePath := filepath.Join(archiveStageDir, "archive.tmp")
	archiveStage, err := os.OpenFile(archiveStagePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return Result{}, fmt.Errorf("create staged backup archive: %w", err)
	}
	if _, err := archiveStage.Write(payload); err != nil {
		_ = archiveStage.Close()
		return Result{}, fmt.Errorf("write staged backup archive: %w", err)
	}
	if err := archiveStage.Sync(); err != nil {
		_ = archiveStage.Close()
		return Result{}, fmt.Errorf("sync staged backup archive: %w", err)
	}
	if err := archiveStage.Close(); err != nil {
		return Result{}, fmt.Errorf("close staged backup archive: %w", err)
	}
	temporary, err := os.CreateTemp(filepath.Dir(destination), ".backup-verify-*.tmp")
	if err != nil {
		return Result{}, fmt.Errorf("create backup candidate: %w", err)
	}
	candidatePath := temporary.Name()
	defer func() { _ = os.Remove(candidatePath) }()
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return Result{}, err
	}
	stagedArchive, err := os.Open(archiveStagePath)
	if err != nil {
		_ = temporary.Close()
		return Result{}, fmt.Errorf("open staged backup archive: %w", err)
	}
	copied, copyErr := io.Copy(temporary, stagedArchive)
	closeErr := stagedArchive.Close()
	if copyErr != nil {
		_ = temporary.Close()
		return Result{}, errors.Join(fmt.Errorf("copy staged backup archive: %w", copyErr), closeErr)
	}
	if closeErr != nil {
		_ = temporary.Close()
		return Result{}, fmt.Errorf("close staged backup archive: %w", closeErr)
	}
	if copied != int64(len(payload)) {
		_ = temporary.Close()
		return Result{}, fmt.Errorf("copy staged backup archive: copied %d of %d bytes", copied, len(payload))
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return Result{}, err
	}
	if err := temporary.Close(); err != nil {
		return Result{}, err
	}
	verified, err := VerifyWithCacheDir(ctx, candidatePath, options.Password, options.Limits, options.CacheDir)
	if err != nil {
		return Result{}, fmt.Errorf("verify newly created backup: %w", err)
	}
	if options.Type == "full" {
		if err := installFullWithoutOverwrite(candidatePath, destination); err != nil {
			return Result{}, fmt.Errorf("install verified backup: %w", err)
		}
	} else if err := os.Rename(candidatePath, destination); err != nil {
		return Result{}, fmt.Errorf("install verified backup: %w", err)
	}
	return Result{Path: destination, Size: int64(len(payload)), SHA256: verified.SHA256, Manifest: verified.Manifest}, nil
}

func installFullWithoutOverwrite(candidate, destination string) error {
	// The verified candidate is created beside the destination, so a hard link
	// installs it atomically without replacing an existing full backup on any
	// supported local filesystem, including Windows.
	if err := os.Link(candidate, destination); err != nil {
		return err
	}
	if err := os.Remove(candidate); err != nil {
		_ = os.Remove(destination)
		return fmt.Errorf("remove installed backup candidate: %w", err)
	}
	return nil
}

// CaptureSnapshot takes a SQLite online snapshot and copies the configured
// backup sources once so multiple archives can share the same point-in-time set.
func CaptureSnapshot(ctx context.Context, options Options) (*Snapshot, error) {
	files, err := captureSnapshotFiles(ctx, options)
	if err != nil {
		return nil, err
	}
	return &Snapshot{files: files}, nil
}

func captureSnapshotFiles(ctx context.Context, options Options) (map[string]fileData, error) {
	remoteDatabase := isRemoteDatabaseDriver(options.DatabaseDriver)
	if options.DatabasePath == "" {
		options.DatabasePath = filepath.Join(options.DataDir, "db", "server.db")
	}
	if !filepath.IsAbs(options.DatabasePath) {
		options.DatabasePath = filepath.Join(options.DataDir, options.DatabasePath)
	}
	originalDatabasePath := options.DatabasePath
	if originalDatabasePath == "" {
		originalDatabasePath = filepath.Join(options.DataDir, "db", "server.db")
	}
	options.SourceDatabasePath = originalDatabasePath
	var snapshotDatabase *sql.DB
	if remoteDatabase {
		log.Printf("INFO: remote database backup is handled by the provider (driver=%s)", options.DatabaseDriver)
		cachePath := strings.ReplaceAll(options.CachePath, "{data_dir}", options.DataDir)
		if strings.TrimSpace(cachePath) == "" {
			cachePath = filepath.Join(options.DataDir, "db", "cache.db")
		}
		if !filepath.IsAbs(cachePath) {
			cachePath = filepath.Join(options.DataDir, cachePath)
		}
		if absoluteCachePath, err := filepath.Abs(cachePath); err == nil {
			options.ExcludedDataPaths = append(options.ExcludedDataPaths, absoluteCachePath)
		}
		if absoluteDatabasePath, err := filepath.Abs(filepath.Join(options.DataDir, "db", "server.db")); err == nil {
			options.ExcludedDataPaths = append(options.ExcludedDataPaths, absoluteDatabasePath)
		}
		options.DatabasePath = ""
		options.SourceDatabasePath = ""
	} else {
		snapshotDir, err := createSnapshotTempDir(options.CacheDir)
		if err != nil {
			return nil, fmt.Errorf("create database snapshot workspace: %w", err)
		}
		defer func() { _ = os.RemoveAll(snapshotDir) }()
		if err := os.Chmod(snapshotDir, 0o700); err != nil {
			return nil, fmt.Errorf("secure database snapshot workspace: %w", err)
		}
		databaseSnapshot := filepath.Join(snapshotDir, "server.db")
		if err := snapshotSQLite(ctx, originalDatabasePath, databaseSnapshot); err != nil {
			return nil, fmt.Errorf("snapshot main database: %w", err)
		}
		snapshotDatabase, err = database.Open(databaseSnapshot)
		if err != nil {
			return nil, fmt.Errorf("open main database snapshot: %w", err)
		}
		defer func() { _ = database.Close(snapshotDatabase) }()
		options.SecretsDB = snapshotDatabase
		options.DatabasePath = databaseSnapshot
	}
	inputs, err := backupInputs(options)
	if err != nil {
		return nil, err
	}
	files, err := collectFiles(ctx, inputs, options.Limits)
	if err != nil {
		return nil, err
	}
	secrets, err := exportAppSecrets(ctx, options)
	if err != nil {
		return nil, fmt.Errorf("export application secrets: %w", err)
	}
	files["app_secrets.json"] = fileData{content: secrets, mtime: time.Now().Unix()}
	if secretFile, exists := files["config/secrets.yml"]; exists {
		secretFile.content, err = scrubOperatorToken(secretFile.content)
		if err != nil {
			return nil, fmt.Errorf("sanitize archived secrets: %w", err)
		}
		files["config/secrets.yml"] = secretFile
	}
	return files, nil
}

func createSnapshotTempDir(cacheDir string) (string, error) {
	return createCacheTempDir(cacheDir, "countries-backup-")
}

func createCacheTempDir(cacheDir, prefix string) (string, error) {
	if strings.TrimSpace(cacheDir) == "" {
		return "", errors.New("backup cache directory is required for temporary staging")
	}
	tempRoot := filepath.Join(cacheDir, "tmp")
	info, err := os.Lstat(tempRoot)
	if err != nil {
		return "", fmt.Errorf("inspect backup temporary directory %s: %w", tempRoot, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("backup temporary path is not a safe directory: %s", tempRoot)
	}
	return os.MkdirTemp(tempRoot, prefix)
}

type appSecretRecord struct {
	Name      string `json:"name"`
	Value     string `json:"value"`
	UpdatedAt string `json:"updated_at"`
}

func decodeAppSecrets(data []byte) ([]appSecretRecord, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errors.New("application secrets must be a JSON array")
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	var secrets []appSecretRecord
	if err := decoder.Decode(&secrets); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("application secrets contain trailing JSON data")
		}
		return nil, err
	}
	seen := make(map[string]struct{}, len(secrets))
	for _, item := range secrets {
		if strings.TrimSpace(item.Name) == "" || item.UpdatedAt == "" {
			return nil, errors.New("archived application secret has an empty name or timestamp")
		}
		if _, duplicate := seen[item.Name]; duplicate {
			return nil, fmt.Errorf("archived application secret %q is duplicated", item.Name)
		}
		seen[item.Name] = struct{}{}
		if _, err := time.Parse(time.RFC3339Nano, item.UpdatedAt); err != nil {
			return nil, fmt.Errorf("archived application secret %q has an invalid timestamp", item.Name)
		}
	}
	return secrets, nil
}

func remoteRestoreKeyMaterialMismatch(ctx context.Context, db *sql.DB, configDir string, entries map[string][]byte, archived []appSecretRecord) (bool, string, error) {
	archivedSecrets := make(map[string]string, len(archived))
	for _, item := range archived {
		archivedSecrets[item.Name] = item.Value
	}
	liveSecret, found, err := database.GetAppSecret(ctx, db, "installation_secret")
	if err != nil {
		return false, "", err
	}
	if found && archivedSecrets["installation_secret"] != liveSecret {
		return true, "installation_secret", nil
	}
	archivedPublic := entries["config/security/pgp.pub.asc"]
	archivedFingerprint := ""
	if len(archivedPublic) > 0 {
		archivedFingerprint, err = securitykey.Fingerprint(archivedPublic)
		if err != nil {
			return false, "", fmt.Errorf("read archived OpenPGP fingerprint: %w", err)
		}
	}
	var liveFingerprint string
	err = db.QueryRowContext(ctx, `SELECT fingerprint FROM pgp_keys WHERE revoked = FALSE ORDER BY created_at DESC LIMIT 1`).Scan(&liveFingerprint)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, "", fmt.Errorf("read live OpenPGP fingerprint: %w", err)
	}
	if liveFingerprint == "" && configDir != "" {
		livePublic, readErr := os.ReadFile(filepath.Join(configDir, "security", "pgp.pub.asc"))
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			return false, "", fmt.Errorf("read live OpenPGP public key: %w", readErr)
		}
		if len(livePublic) > 0 {
			liveFingerprint, err = securitykey.Fingerprint(livePublic)
			if err != nil {
				return false, "", fmt.Errorf("read live OpenPGP fingerprint: %w", err)
			}
		}
	}
	if !strings.EqualFold(archivedFingerprint, liveFingerprint) && (archivedFingerprint != "" || liveFingerprint != "") {
		return true, "pgp_fingerprint", nil
	}
	return false, "", nil
}

func exportAppSecrets(ctx context.Context, options Options) ([]byte, error) {
	remoteDatabase := isRemoteDatabaseDriver(options.DatabaseDriver)
	db := options.SecretsDB
	closeDB := false
	if db == nil {
		if remoteDatabase {
			return nil, errors.New("remote database backup requires an application secrets database connection")
		}
		path := options.DatabasePath
		if path == "" {
			path = filepath.Join(options.DataDir, "db", "server.db")
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(options.DataDir, path)
		}
		var err error
		db, err = database.Open(path)
		if err != nil {
			return nil, err
		}
		closeDB = true
	}
	if closeDB {
		defer func() { _ = database.Close(db) }()
	}
	rows, err := db.QueryContext(ctx, `SELECT name, value, updated_at FROM app_secrets ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	secrets := make([]appSecretRecord, 0)
	for rows.Next() {
		var item appSecretRecord
		if err := rows.Scan(&item.Name, &item.Value, &item.UpdatedAt); err != nil {
			return nil, err
		}
		secrets = append(secrets, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return json.Marshal(secrets)
}

func cloneFiles(files map[string]fileData) map[string]fileData {
	clone := make(map[string]fileData, len(files))
	for name, file := range files {
		clone[name] = file
	}
	return clone
}

func scrubOperatorToken(contents []byte) ([]byte, error) {
	values := make(map[string]any)
	if err := yaml.Unmarshal(contents, &values); err != nil {
		return nil, err
	}
	changed := false
	if server, ok := values["server"].(map[string]any); ok {
		if _, exists := server["token"]; exists {
			server["token"] = ""
			changed = true
		}
	}
	if backup, ok := values["backup"].(map[string]any); ok {
		if encryption, ok := backup["encryption"].(map[string]any); ok {
			if _, exists := encryption["password"]; exists {
				encryption["password"] = ""
				changed = true
			}
		}
	}
	if !changed {
		return contents, nil
	}
	return yaml.Marshal(values)
}

func verifyArchiveExtraction(ctx context.Context, entries map[string][]byte, limits Limits, cacheDir string) error {
	tempDir, err := createCacheTempDir(cacheDir, "countries-backup-verify-")
	if strings.TrimSpace(cacheDir) == "" {
		tempDir, err = paths.CreateTempDir("countries")
	}
	if err != nil {
		return fmt.Errorf("create backup verification extraction directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(tempDir) }()
	if err := os.Chmod(tempDir, 0o700); err != nil {
		return fmt.Errorf("secure backup verification extraction directory: %w", err)
	}
	for name, content := range entries {
		if name == manifestName {
			continue
		}
		if err := contextErr(ctx); err != nil {
			return err
		}
		if !safeArchivePath(name) || !supportedArchiveRoot(name) {
			return fmt.Errorf("unsafe path during backup verification: %q", name)
		}
		if int64(len(content)) > limits.MaxFileSize {
			return fmt.Errorf("backup verification file %q exceeds size limit", name)
		}
		destination := filepath.Join(tempDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
			return fmt.Errorf("extract backup verification file %q: %w", name, err)
		}
		if err := os.WriteFile(destination, content, 0o600); err != nil {
			return fmt.Errorf("extract backup verification file %q: %w", name, err)
		}
	}
	return nil
}

// Verify authenticates, decompresses, checks the manifest and checksums, and
// validates any included SQLite database without extracting files to disk.
func Verify(ctx context.Context, path, password string, limits Limits) (Result, error) {
	return verify(ctx, path, password, limits, "")
}

// VerifyWithCacheDir verifies an archive while keeping extraction and database
// integrity work under the application's startup-created cache temporary dir.
func VerifyWithCacheDir(ctx context.Context, path, password string, limits Limits, cacheDir string) (Result, error) {
	return verify(ctx, path, password, limits, cacheDir)
}

func verify(ctx context.Context, path, password string, limits Limits, cacheDir string) (Result, error) {
	info, err := os.Stat(path)
	if err != nil {
		return Result{}, fmt.Errorf("open backup: %w", err)
	}
	limits = normalizedLimits(limits)
	if info.Size() <= 0 {
		return Result{}, fmt.Errorf("backup archive has invalid size %d", info.Size())
	}
	if info.Size() > limits.MaxArchiveSize {
		return Result{}, restoreLimitError(fmt.Sprintf("backup archive exceeds maximum size of %d bytes", limits.MaxArchiveSize))
	}
	file, err := os.Open(path)
	if err != nil {
		return Result{}, fmt.Errorf("open backup: %w", err)
	}
	payload, readErr := io.ReadAll(io.LimitReader(file, limits.MaxArchiveSize+1))
	closeErr := file.Close()
	if readErr != nil {
		return Result{}, fmt.Errorf("read backup: %w", readErr)
	}
	if closeErr != nil {
		return Result{}, fmt.Errorf("close backup: %w", closeErr)
	}
	if int64(len(payload)) > limits.MaxArchiveSize {
		return Result{}, restoreLimitError("backup archive exceeds configured size limit")
	}
	archiveBytes, encrypted, err := maybeDecrypt(payload, password)
	if err != nil {
		return Result{}, err
	}
	entries, err := readArchive(ctx, archiveBytes, int64(len(payload)), limits)
	if err != nil {
		return Result{}, err
	}
	manifestBytes, ok := entries[manifestName]
	if !ok {
		return Result{}, errors.New("backup manifest is missing")
	}
	var manifest Manifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return Result{}, fmt.Errorf("decode backup manifest: %w", err)
	}
	if manifest.Version == "" || manifest.CreatedAt == "" || manifest.AppVersion == "" || manifest.SnapshotAt == "" || (manifest.Type != "full" && manifest.Type != "incremental") {
		return Result{}, errors.New("backup manifest is incomplete or invalid")
	}
	if manifest.Encrypted != encrypted {
		return Result{}, errors.New("backup encryption metadata does not match file format")
	}
	if encrypted {
		header, err := parseEncryptedBackupHeader(payload)
		if err != nil {
			return Result{}, err
		}
		baseName := ""
		if manifest.Type == "incremental" {
			baseName = manifest.BaseBackup
		}
		if header.baseBackup != baseName {
			return Result{}, errors.New("backup header base reference does not match manifest")
		}
	}
	if encrypted && manifest.EncryptionMethod != "AES-256-GCM" {
		return Result{}, errors.New("backup manifest has an unsupported encryption method")
	}
	if manifest.SHA256 != fileIndexSHA256(manifest.Files) {
		return Result{}, errors.New("backup manifest SHA-256 mismatch")
	}
	if err := verifyFileIndex(entries, manifest); err != nil {
		return Result{}, err
	}
	if err := verifyContentsList(manifest); err != nil {
		return Result{}, err
	}
	if err := verifyExternalTLSManifest(manifest, entries); err != nil {
		return Result{}, err
	}
	if err := verifyArchiveExtraction(ctx, entries, limits, cacheDir); err != nil {
		return Result{}, err
	}
	if dbBytes, ok := entries["data/server.db"]; ok {
		if err := verifySQLite(ctx, dbBytes, cacheDir); err != nil {
			return Result{}, err
		}
	}
	digest := sha256.Sum256(payload)
	archiveHash := hex.EncodeToString(digest[:])
	if manifest.Type == "incremental" {
		if !safeArchivePath(manifest.BaseBackup) || filepath.Base(manifest.BaseBackup) != manifest.BaseBackup || len(manifest.BaseSHA256) != sha256.Size*2 {
			return Result{}, errors.New("incremental manifest has an invalid base reference")
		}
		base, err := verify(ctx, filepath.Join(filepath.Dir(path), manifest.BaseBackup), password, limits, cacheDir)
		if err != nil {
			return Result{}, fmt.Errorf("ERR_BASE_MISSING: verify incremental base: %w", err)
		}
		if base.Manifest.Type != "full" || !strings.EqualFold(base.Manifest.SHA256, manifest.BaseSHA256) {
			return Result{}, errors.New("ERR_BASE_CORRUPT: incremental base checksum or type is invalid")
		}
		for _, deleted := range manifest.Deleted {
			if !safeArchivePath(deleted) || deleted == manifestName {
				return Result{}, fmt.Errorf("incremental manifest contains unsafe deleted path %q", deleted)
			}
		}
	}
	return Result{Path: path, Size: info.Size(), SHA256: archiveHash, Manifest: manifest}, nil
}

// Restore verifies the complete archive before writing anything, stages all
// extracted content under a private project-scoped temporary directory, then
// atomically replaces only paths rooted under ConfigDir or DataDir.
func Restore(ctx context.Context, path, password string, options RestoreOptions) (Manifest, error) {
	options.Limits = normalizedRestoreLimits(options.Limits)
	verified, err := VerifyWithCacheDir(ctx, path, password, options.Limits, options.CacheDir)
	if err != nil {
		return Manifest{}, err
	}
	if verified.Manifest.Encrypted && options.ScheduledBackupPassword == "" {
		return Manifest{}, errors.New("encrypted restore requires a new scheduled-backup password")
	}
	restoreDeleted := append([]string(nil), verified.Manifest.Deleted...)
	payload, err := os.ReadFile(path)
	if err != nil {
		return Manifest{}, fmt.Errorf("read backup: %w", err)
	}
	archiveBytes, _, err := maybeDecrypt(payload, password)
	if err != nil {
		return Manifest{}, err
	}
	if int64(len(payload)) != verified.Size || hashHex(payload) != verified.SHA256 {
		return Manifest{}, errors.New("backup changed after verification")
	}
	entries, err := readArchive(ctx, archiveBytes, int64(len(payload)), normalizedLimits(options.Limits))
	if err != nil {
		return Manifest{}, err
	}
	limits := normalizedLimits(options.Limits)
	var baseEntries map[string][]byte
	if verified.Manifest.Type == "incremental" {
		basePath := filepath.Join(filepath.Dir(path), verified.Manifest.BaseBackup)
		basePayload, err := os.ReadFile(basePath)
		if err != nil {
			return Manifest{}, fmt.Errorf("ERR_BASE_MISSING: read incremental base: %w", err)
		}
		baseVerified, err := VerifyWithCacheDir(ctx, basePath, password, options.Limits, options.CacheDir)
		if err != nil {
			return Manifest{}, fmt.Errorf("ERR_BASE_CORRUPT: verify incremental base: %w", err)
		}
		if hashHex(basePayload) != baseVerified.SHA256 {
			return Manifest{}, errors.New("ERR_BASE_CORRUPT: incremental base changed after verification")
		}
		baseArchive, _, err := maybeDecrypt(basePayload, password)
		if err != nil {
			return Manifest{}, err
		}
		baseEntries, err = readArchive(ctx, baseArchive, int64(len(basePayload)), normalizedLimits(options.Limits))
		if err != nil {
			return Manifest{}, err
		}
		if err := validateRestoreExpansion(baseEntries, entries, limits); err != nil {
			return Manifest{}, err
		}
		for name, content := range entries {
			if name != manifestName {
				baseEntries[name] = content
			}
		}
		for _, name := range verified.Manifest.Deleted {
			if !safeArchivePath(name) || name == manifestName {
				return Manifest{}, fmt.Errorf("incremental manifest contains unsafe deleted path %q", name)
			}
			delete(baseEntries, name)
		}
		entries = baseEntries
	} else if err := validateRestoreExpansion(nil, entries, limits); err != nil {
		return Manifest{}, err
	}
	if err := remapExternalTLS(entries, &restoreDeleted, verified.Manifest.ExternalTLSFiles, options.ConfigDir); err != nil {
		return Manifest{}, err
	}
	var appSecrets []appSecretRecord
	_, hasAppSecrets := entries["app_secrets.json"]
	if hasAppSecrets {
		appSecrets, err = decodeAppSecrets(entries["app_secrets.json"])
		if err != nil {
			return Manifest{}, fmt.Errorf("decode archived application secrets: %w", err)
		}
	}
	if options.RemoteDatabase != nil {
		mismatch, reason, err := remoteRestoreKeyMaterialMismatch(ctx, options.RemoteDatabase, options.ConfigDir, entries, appSecrets)
		if err != nil {
			return Manifest{}, fmt.Errorf("compare remote restore key material: %w", err)
		}
		if mismatch {
			delete(entries, "app_secrets.json")
			delete(entries, "config/secrets.yml")
			for name := range entries {
				if strings.HasPrefix(name, "config/security/pgp.") {
					delete(entries, name)
				}
			}
			restoreDeleted = filterRemoteKeyMaterialDeletes(restoreDeleted)
			log.Printf("WARN: restore.key_material_kept mismatch=%s", reason)
			if err := auditlog.WriteAndMirror(options.LogsDir, options.RemoteDatabase, auditlog.Event{
				Event: "restore.key_material_kept", Category: "backup", Severity: "warn",
				Actor: auditlog.Actor{Type: "system"}, Result: "success", Details: map[string]any{"mismatch": reason},
			}, time.Now().UTC()); err != nil {
				log.Printf("WARN: could not record restore key-material audit event")
			}
			hasAppSecrets = false
		}
	}
	if options.ScheduledBackupPassword != "" {
		if err := setScheduledBackupPassword(entries, options.ScheduledBackupPassword, options.EncryptionKey, filepath.Join(options.ConfigDir, "secrets.yml")); err != nil {
			return Manifest{}, fmt.Errorf("prepare scheduled-backup password: %w", err)
		}
	}
	tempDir, err := createCacheTempDir(options.CacheDir, "countries-restore-")
	if strings.TrimSpace(options.CacheDir) == "" {
		tempDir, err = paths.CreateTempDir("countries")
	}
	if err != nil {
		return Manifest{}, err
	}
	defer func() { _ = os.RemoveAll(tempDir) }()
	if err := os.Chmod(tempDir, 0o700); err != nil {
		return Manifest{}, fmt.Errorf("secure restore workspace: %w", err)
	}
	staged := filepath.Join(tempDir, "staged")
	for name, content := range entries {
		if name == manifestName {
			continue
		}
		if err := contextErr(ctx); err != nil {
			return Manifest{}, err
		}
		if !safeArchivePath(name) || !supportedArchiveRoot(name) {
			return Manifest{}, fmt.Errorf("unsafe path in backup: %q", name)
		}
		if strings.HasPrefix(name, "connection-tls/") && options.TLSFileDestinations[name] == "" {
			return Manifest{}, fmt.Errorf("restore requires a destination for connection TLS file %q", name)
		}
		target := filepath.Join(staged, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return Manifest{}, fmt.Errorf("stage restore file %s: %w", name, err)
		}
		if err := os.WriteFile(target, content, 0o600); err != nil {
			return Manifest{}, fmt.Errorf("stage restore file %s: %w", name, err)
		}
	}
	var afterInstall func() error
	if options.RemoteDatabase != nil || hasAppSecrets {
		afterInstall = func() error {
			if options.RemoteDatabase != nil && shouldSeedRemoteDatabase(verified.Manifest, entries) {
				databasePath := options.DatabasePath
				if databasePath == "" {
					databasePath = filepath.Join(options.DataDir, "db", "server.db")
				}
				if _, err := database.SeedRemoteIfEmpty(ctx, options.RemoteDatabase, databasePath); err != nil {
					return fmt.Errorf("seed empty remote database from restored server.db: %w", err)
				}
			}
			if hasAppSecrets {
				db := options.SecretsDB
				closeDB := false
				if db == nil {
					db = options.RemoteDatabase
				}
				if db == nil {
					databasePath := options.DatabasePath
					if databasePath == "" {
						databasePath = filepath.Join(options.DataDir, "db", "server.db")
					}
					var err error
					db, err = sql.Open("sqlite", databasePath)
					if err != nil {
						return fmt.Errorf("open restored database for application secrets: %w", err)
					}
					closeDB = true
				}
				if closeDB {
					defer func() { _ = db.Close() }()
				}
				if options.RemoteDatabase != nil {
					if err := restoreAppSecretsIfAbsent(ctx, db, appSecrets); err != nil {
						return err
					}
				} else if err := replaceAppSecrets(ctx, db, appSecrets); err != nil {
					return err
				}
			}
			return nil
		}
	}
	if err := installStaged(ctx, staged, options.ConfigDir, options.DataDir, options.DatabasePath, options.TLSFileDestinations, restoreDeleted, afterInstall); err != nil {
		return Manifest{}, err
	}
	return verified.Manifest, nil
}

func normalizedRestoreLimits(limits Limits) Limits {
	limits = normalizedLimits(limits)
	if limits.MaxFileSize < limits.MaxExpandedSize {
		limits.MaxFileSize = limits.MaxExpandedSize
	}
	return limits
}

func shouldSeedRemoteDatabase(manifest Manifest, entries map[string][]byte) bool {
	if _, exists := entries["data/server.db"]; !exists {
		return false
	}
	driver := strings.ToLower(strings.TrimSpace(manifest.SourceDriver))
	if driver != "" {
		return normalizedSourceDriver(driver) == "sqlite"
	}
	for _, name := range manifest.Contents {
		if name == "data/server.db" {
			return true
		}
	}
	return false
}

func remapExternalTLS(entries map[string][]byte, deleted *[]string, external map[string]string, configDir string) error {
	paths := map[string]string{"ssl.cert": externalCertPath, "ssl.key": externalKeyPath}
	destinations := map[string]string{"ssl.cert": "external-cert.pem", "ssl.key": "external-key.pem"}
	for key, source := range external {
		archivePath, ok := paths[key]
		filename := destinations[key]
		if !ok || strings.TrimSpace(source) == "" {
			return errors.New("backup manifest has invalid external TLS metadata")
		}
		if strings.TrimSpace(configDir) == "" {
			return errors.New("restore config directory is required for external TLS files")
		}
		content, exists := entries[archivePath]
		if !exists {
			return fmt.Errorf("backup is missing referenced external TLS file %q", archivePath)
		}
		configPath := "config/ssl/" + filename
		if existing, exists := entries[configPath]; exists && !bytes.Equal(existing, content) {
			return fmt.Errorf("external TLS restore path %q collides with archived content", configPath)
		}
		entries[configPath] = content
		delete(entries, archivePath)
		destination, err := filepath.Abs(filepath.Join(configDir, "ssl", filename))
		if err != nil {
			return err
		}
		if err := rewriteExternalTLSSetting(entries, key, destination); err != nil {
			return err
		}
	}
	if deleted != nil {
		for index, name := range *deleted {
			switch name {
			case externalCertPath:
				(*deleted)[index] = "config/ssl/external-cert.pem"
			case externalKeyPath:
				(*deleted)[index] = "config/ssl/external-key.pem"
			}
		}
	}
	return nil
}

func rewriteExternalTLSSetting(entries map[string][]byte, setting, destination string) error {
	parts := strings.Split(setting, ".")
	if len(parts) != 2 || parts[0] != "ssl" {
		return errors.New("invalid external TLS setting")
	}
	updated := false
	for name, content := range entries {
		if !strings.HasPrefix(name, "config/") {
			continue
		}
		switch {
		case strings.HasSuffix(name, ".yml"), strings.HasSuffix(name, ".yaml"):
		default:
			continue
		}
		var document yaml.Node
		if err := yaml.Unmarshal(content, &document); err != nil {
			return fmt.Errorf("parse restored configuration %q: %w", name, err)
		}
		if len(document.Content) == 0 {
			continue
		}
		value := yamlNodeAtPath(document.Content[0], parts...)
		if value == nil {
			continue
		}
		if value.Kind != yaml.ScalarNode {
			return fmt.Errorf("restored configuration %q has a non-scalar %s setting", name, setting)
		}
		value.Value = destination
		encoded, err := yaml.Marshal(&document)
		if err != nil {
			return fmt.Errorf("encode restored configuration %q: %w", name, err)
		}
		entries[name] = encoded
		updated = true
	}
	if updated {
		return nil
	}
	content, exists := entries["config/server.yml"]
	if !exists {
		return errors.New("backup is missing config/server.yml for external TLS settings")
	}
	var document yaml.Node
	if err := yaml.Unmarshal(content, &document); err != nil {
		return fmt.Errorf("parse restored server configuration: %w", err)
	}
	if len(document.Content) == 0 {
		document = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	if document.Content[0].Kind != yaml.MappingNode {
		return errors.New("restored server configuration root is not a mapping")
	}
	setYAMLNodePath(document.Content[0], parts, destination)
	encoded, err := yaml.Marshal(&document)
	if err != nil {
		return fmt.Errorf("encode restored server configuration: %w", err)
	}
	entries["config/server.yml"] = encoded
	return nil
}

func yamlNodeAtPath(node *yaml.Node, parts ...string) *yaml.Node {
	for _, part := range parts {
		if node == nil || node.Kind != yaml.MappingNode {
			return nil
		}
		var next *yaml.Node
		for index := 0; index+1 < len(node.Content); index += 2 {
			if node.Content[index].Value == part {
				next = node.Content[index+1]
				break
			}
		}
		node = next
	}
	return node
}

func setYAMLNodePath(root *yaml.Node, parts []string, value string) {
	node := root
	for _, part := range parts[:len(parts)-1] {
		child := yamlNodeAtPath(node, part)
		if child == nil {
			key := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: part}
			child = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			node.Content = append(node.Content, key, child)
		}
		node = child
	}
	key := parts[len(parts)-1]
	for index := 0; index+1 < len(node.Content); index += 2 {
		if node.Content[index].Value == key {
			node.Content[index+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
			return
		}
	}
	node.Content = append(node.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value},
	)
}

func setScheduledBackupPassword(entries map[string][]byte, password, fallbackEncryptionKey, existingSecretsPath string) error {
	const secretsPath = "config/secrets.yml"
	var document yaml.Node
	content, exists := entries[secretsPath]
	if !exists && existingSecretsPath != "" {
		var err error
		content, err = os.ReadFile(existingSecretsPath)
		if err == nil {
			entries[secretsPath] = content
			exists = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read current secrets file: %w", err)
		}
	}
	if exists {
		if err := yaml.Unmarshal(content, &document); err != nil {
			return fmt.Errorf("parse restored secrets file: %w", err)
		}
	}
	if len(document.Content) == 0 {
		document = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	root := document.Content[0]
	if root.Kind != yaml.MappingNode {
		return errors.New("restored secrets root is not a mapping")
	}
	key := ""
	if keyNode := yamlNodeAtPath(root, "server", "security", "encryption_key"); keyNode != nil && keyNode.Kind == yaml.ScalarNode {
		key = strings.TrimSpace(keyNode.Value)
	}
	if key == "" {
		key = strings.TrimSpace(fallbackEncryptionKey)
		if key != "" {
			setYAMLNodePath(root, []string{"server", "security", "encryption_key"}, key)
		}
	}
	decodedKey, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(decodedKey) != 32 {
		return errors.New("restored encryption key is unavailable or invalid")
	}
	block, err := aes.NewCipher(decodedKey)
	if err != nil {
		return fmt.Errorf("initialize restored secret encryption: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return fmt.Errorf("initialize restored secret encryption: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return fmt.Errorf("generate restored secret nonce: %w", err)
	}
	sealed := gcm.Seal(nonce, nonce, []byte(password), nil)
	stored := "enc:v1:" + base64.StdEncoding.EncodeToString(sealed)
	setYAMLNodePath(root, []string{"server", "backup", "encryption_password"}, stored)
	encoded, err := yaml.Marshal(&document)
	if err != nil {
		return fmt.Errorf("encode restored secrets file: %w", err)
	}
	entries[secretsPath] = encoded
	return nil
}

func filterRemoteKeyMaterialDeletes(deleted []string) []string {
	filtered := make([]string, 0, len(deleted))
	for _, name := range deleted {
		if name == "app_secrets.json" || name == "config/secrets.yml" || strings.HasPrefix(name, "config/security/pgp.") {
			continue
		}
		filtered = append(filtered, name)
	}
	return filtered
}

func restoreAppSecretsIfAbsent(ctx context.Context, db *sql.DB, secrets []appSecretRecord) error {
	if err := database.Write(ctx, db, func(tx *sql.Tx) error {
		var existing int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM app_secrets`).Scan(&existing); err != nil {
			return fmt.Errorf("inspect remote application secrets: %w", err)
		}
		if existing != 0 {
			return nil
		}
		for _, item := range secrets {
			updatedAt, err := time.Parse(time.RFC3339Nano, item.UpdatedAt)
			if err != nil {
				return fmt.Errorf("parse application secret timestamp: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO app_secrets(name,value,updated_at) VALUES(?,?,?)`, item.Name, item.Value, updatedAt.UTC().Format(time.RFC3339Nano)); err != nil {
				return fmt.Errorf("restore application secrets: %w", err)
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("restore remote application secrets: %w", err)
	}
	return nil
}

func replaceAppSecrets(ctx context.Context, db *sql.DB, secrets []appSecretRecord) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin application secret restore: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM app_secrets`); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("restore application secrets: %w", err)
	}
	for _, item := range secrets {
		if _, err := tx.ExecContext(ctx, `INSERT INTO app_secrets(name,value,updated_at) VALUES(?,?,?)`, item.Name, item.Value, item.UpdatedAt); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("restore application secrets: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit application secret restore: %w", err)
	}
	return nil
}

func backupInputs(options Options) ([]inputRoot, error) {
	if strings.TrimSpace(options.ConfigDir) == "" || strings.TrimSpace(options.DataDir) == "" {
		return nil, errors.New("backup requires config and data directories")
	}
	configRoot, err := filepath.Abs(options.ConfigDir)
	if err != nil {
		return nil, err
	}
	dataRoot, err := filepath.Abs(options.DataDir)
	if err != nil {
		return nil, err
	}
	inputs := []inputRoot{{source: filepath.Join(configRoot, "server.yml"), archive: "config/server.yml"}}
	for _, name := range []string{"server.d", "secrets.yml", "template"} {
		inputs = append(inputs, inputRoot{source: filepath.Join(configRoot, name), archive: "config/" + name, optional: true})
	}
	for _, name := range []string{"pgp.pub.asc", "pgp.priv.asc.enc", "keyservers.state"} {
		inputs = append(inputs, inputRoot{
			source:   filepath.Join(configRoot, "security", name),
			archive:  "config/security/" + name,
			optional: true,
		})
	}
	dataAssets := filepath.Join(dataRoot, "assets")
	inputs = append(inputs, inputRoot{source: dataAssets, archive: "data/assets", optional: true})
	if options.IncludeSSL {
		inputs = append(inputs, inputRoot{source: filepath.Join(configRoot, "ssl"), archive: "config/ssl", optional: true})
	}
	if options.IncludeData {
		excludes := append([]string(nil), options.ExcludedDataPaths...)
		excludes = append(excludes, dataAssets)
		inputs = append(inputs, inputRoot{source: dataRoot, archive: "data", optional: true, excludes: excludes})
	}
	if databasePath := options.DatabasePath; databasePath != "" {
		if !filepath.IsAbs(databasePath) {
			databasePath = filepath.Join(dataRoot, databasePath)
		}
		databasePath, err = filepath.Abs(databasePath)
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, inputRoot{source: databasePath, archive: "data/server.db"})
		if options.SourceDatabasePath != "" {
			excludedDatabase, err := filepath.Abs(options.SourceDatabasePath)
			if err != nil {
				return nil, err
			}
			for index := range inputs {
				if inputs[index].archive == "data" {
					inputs[index].excludes = append(inputs[index].excludes, excludedDatabase)
				}
			}
		}
	}
	for archivePath, file := range options.TLSFiles {
		if strings.TrimSpace(file) != "" {
			if !safeArchivePath(archivePath) || !strings.HasPrefix(archivePath, "connection-tls/") {
				return nil, fmt.Errorf("invalid connection TLS archive path %q", archivePath)
			}
			abs, err := filepath.Abs(file)
			if err != nil {
				return nil, err
			}
			inputs = append(inputs, inputRoot{source: abs, archive: archivePath})
		}
	}
	externalTLSFiles, err := externalTLSArchiveSources(options)
	if err != nil {
		return nil, err
	}
	for archivePath, sourcePath := range externalTLSFiles {
		inputs = append(inputs, inputRoot{source: sourcePath, archive: archivePath})
	}
	return inputs, nil
}

func externalTLSArchiveSources(options Options) (map[string]string, error) {
	configSSL, err := filepath.Abs(filepath.Join(options.ConfigDir, "ssl"))
	if err != nil {
		return nil, err
	}
	files := make(map[string]string)
	for key, source := range options.ExternalTLSFiles {
		source = strings.TrimSpace(source)
		if source == "" {
			continue
		}
		var archivePath string
		switch key {
		case "ssl.cert":
			archivePath = externalCertPath
		case "ssl.key":
			archivePath = externalKeyPath
		default:
			return nil, fmt.Errorf("unsupported external TLS setting %q", key)
		}
		absoluteSource, err := filepath.Abs(source)
		if err != nil {
			return nil, fmt.Errorf("resolve %s path: %w", key, err)
		}
		relative, err := filepath.Rel(configSSL, absoluteSource)
		if err != nil {
			return nil, err
		}
		if relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))) {
			continue
		}
		files[archivePath] = absoluteSource
	}
	return files, nil
}

type inputRoot struct {
	source   string
	archive  string
	optional bool
	excludes []string
}

type fileData struct {
	content []byte
	mtime   int64
}

func collectFiles(ctx context.Context, roots []inputRoot, limits Limits) (map[string]fileData, error) {
	limits = normalizedLimits(limits)
	files := make(map[string]fileData)
	var expandedSize int64
	for _, root := range roots {
		info, err := os.Lstat(root.source)
		if errors.Is(err, os.ErrNotExist) && root.optional {
			continue
		}
		if err != nil {
			return nil, backupSourceError(root.source, "inspect", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("backup source may not be a symlink: %s", root.source)
		}
		if info.IsDir() {
			err = filepath.WalkDir(root.source, func(current string, entry os.DirEntry, walkErr error) error {
				if walkErr != nil {
					return backupSourceError(current, "read", walkErr)
				}
				if err := contextErr(ctx); err != nil {
					return err
				}
				currentInfo, err := os.Lstat(current)
				if err != nil {
					return backupSourceError(current, "inspect", err)
				}
				if currentInfo.Mode()&os.ModeSymlink != 0 || !currentInfo.IsDir() && !currentInfo.Mode().IsRegular() {
					return fmt.Errorf("unsupported backup source type: %s", current)
				}
				if currentInfo.IsDir() {
					return nil
				}
				if len(root.excludes) > 0 {
					currentAbs, err := filepath.Abs(current)
					if err != nil {
						return err
					}
					for _, excluded := range root.excludes {
						excludedAbs, err := filepath.Abs(excluded)
						if err != nil {
							return err
						}
						relativeToExcluded, err := filepath.Rel(excludedAbs, currentAbs)
						if err != nil {
							return err
						}
						if relativeToExcluded == "." || (relativeToExcluded != ".." && !strings.HasPrefix(relativeToExcluded, ".."+string(filepath.Separator))) {
							return nil
						}
					}
				}
				relative, err := filepath.Rel(root.source, current)
				if err != nil {
					return err
				}
				name := pathJoin(root.archive, filepath.ToSlash(relative))
				return addFile(files, name, current, limits, &expandedSize)
			})
		} else if info.Mode().IsRegular() {
			err = addFile(files, root.archive, root.source, limits, &expandedSize)
		} else {
			return nil, fmt.Errorf("unsupported backup source type: %s", root.source)
		}
		if err != nil {
			return nil, fmt.Errorf("collect backup source %s: %w", root.source, err)
		}
	}
	return files, nil
}

func addFile(files map[string]fileData, name, source string, limits Limits, expandedSize *int64) error {
	if !safeArchivePath(name) {
		return fmt.Errorf("unsafe backup path %q", name)
	}
	if _, exists := files[name]; exists {
		return fmt.Errorf("duplicate backup path %q", name)
	}
	if len(files) >= limits.MaxFiles {
		return errors.New("backup exceeds maximum file count")
	}
	info, err := os.Lstat(source)
	if err != nil {
		return backupSourceError(source, "inspect", err)
	}
	if !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > limits.MaxFileSize {
		return fmt.Errorf("invalid backup file %s (size %d)", source, info.Size())
	}
	remaining := limits.MaxExpandedSize - *expandedSize
	if info.Size() > remaining {
		return errors.New("backup exceeds maximum expanded size")
	}
	file, err := os.Open(source)
	if err != nil {
		return backupSourceError(source, "open", err)
	}
	openedInfo, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return backupSourceError(source, "inspect", err)
	}
	if !openedInfo.Mode().IsRegular() || openedInfo.Size() < 0 || openedInfo.Size() > limits.MaxFileSize || openedInfo.Size() > remaining {
		_ = file.Close()
		return fmt.Errorf("invalid backup file %s (size %d)", source, openedInfo.Size())
	}
	readLimit := limits.MaxFileSize
	if remaining < readLimit {
		readLimit = remaining
	}
	reader := io.Reader(file)
	if readLimit < math.MaxInt64 {
		reader = io.LimitReader(file, readLimit+1)
	}
	content, err := io.ReadAll(reader)
	closeErr := file.Close()
	if err != nil {
		return backupSourceError(source, "read", err)
	}
	if closeErr != nil {
		return backupSourceError(source, "close", closeErr)
	}
	if int64(len(content)) > limits.MaxFileSize {
		return fmt.Errorf("backup file %s exceeds configured size limit", source)
	}
	if int64(len(content)) > remaining {
		return errors.New("backup exceeds maximum expanded size")
	}
	*expandedSize += int64(len(content))
	files[name] = fileData{content: content, mtime: openedInfo.ModTime().Unix()}
	return nil
}

func backupSourceError(path, operation string, cause error) error {
	if !errors.Is(cause, os.ErrPermission) {
		return fmt.Errorf("%s backup source %s: %w", operation, path, cause)
	}
	owner := "unknown"
	mode := "unknown"
	if info, err := os.Lstat(path); err == nil {
		mode = info.Mode().Perm().String()
		value := reflect.Indirect(reflect.ValueOf(info.Sys()))
		if value.IsValid() && value.Kind() == reflect.Struct {
			uid := value.FieldByName("Uid")
			if uid.IsValid() && uid.CanUint() {
				owner = strconv.FormatUint(uid.Uint(), 10)
			}
		}
	}
	running := "unknown"
	if account, err := user.Current(); err == nil {
		running = account.Uid
	}
	return fmt.Errorf("%s %s: permission denied (owner %s, mode %s, running as %s): %w", operation, path, owner, mode, running, cause)
}

func buildManifest(files map[string]fileData, options Options) Manifest {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	records := make([]FileRecord, 0, len(names))
	for _, name := range names {
		file := files[name]
		digest := sha256.Sum256(file.content)
		records = append(records, FileRecord{Path: name, Size: int64(len(file.content)), SHA256: hex.EncodeToString(digest[:]), MTime: file.mtime})
	}
	contents := append([]string(nil), names...)
	externalSources, _ := externalTLSArchiveSources(options)
	externalTLS := make(map[string]string)
	for key, archivePath := range map[string]string{"ssl.cert": externalCertPath, "ssl.key": externalKeyPath} {
		if _, external := externalSources[archivePath]; external {
			if _, external := files[archivePath]; external || options.Type == "incremental" {
				externalTLS[key] = options.ExternalTLSFiles[key]
			}
		}
	}
	if len(externalTLS) == 0 {
		externalTLS = nil
	}
	return Manifest{
		Version: "1.0.0", CreatedAt: options.SnapshotAt.Format(time.RFC3339), CreatedBy: options.CreatedBy,
		AppVersion: options.AppVersion, SourceDriver: normalizedSourceDriver(options.DatabaseDriver), ExternalTLSFiles: externalTLS, Contents: contents, Encrypted: options.Password != "",
		EncryptionMethod: encryptionMethod(options.Password), SHA256: fileIndexSHA256(records), Type: options.Type,
		SnapshotAt: options.SnapshotAt.Format(time.RFC3339), BaseBackup: options.BaseBackup,
		BaseSHA256: options.BaseSHA256, Deleted: append([]string(nil), options.Deleted...), Files: records,
	}
}

func normalizedSourceDriver(driver string) string {
	driver = strings.ToLower(strings.TrimSpace(driver))
	if driver == "" || driver == "sqlite3" || driver == "sqlite2" {
		return "sqlite"
	}
	if driver == "turso" {
		return "libsql"
	}
	return driver
}

func isRemoteDatabaseDriver(driver string) bool {
	return normalizedSourceDriver(driver) != "sqlite"
}

func fileIndexSHA256(records []FileRecord) string {
	copyRecords := append([]FileRecord(nil), records...)
	sort.Slice(copyRecords, func(i, j int) bool { return copyRecords[i].Path < copyRecords[j].Path })
	hash := sha256.New()
	for _, record := range copyRecords {
		_, _ = fmt.Fprintf(hash, "%s  %s\n", record.SHA256, record.Path)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func hashHex(content []byte) string {
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:])
}

func verifyContentsList(manifest Manifest) error {
	if len(manifest.Contents) != len(manifest.Files) {
		return errors.New("backup contents list does not match manifest file index")
	}
	contents := append([]string(nil), manifest.Contents...)
	sort.Strings(contents)
	for index, record := range manifest.Files {
		if contents[index] != record.Path {
			return errors.New("backup contents list does not match manifest file index")
		}
	}
	return nil
}

func verifyExternalTLSManifest(manifest Manifest, entries map[string][]byte) error {
	paths := map[string]string{"ssl.cert": externalCertPath, "ssl.key": externalKeyPath}
	referenced := make(map[string]struct{}, len(manifest.ExternalTLSFiles))
	for key, source := range manifest.ExternalTLSFiles {
		archivePath, ok := paths[key]
		if !ok || strings.TrimSpace(source) == "" || strings.ContainsRune(source, '\x00') {
			return errors.New("backup manifest has invalid external TLS metadata")
		}
		if manifest.Type == "full" {
			if _, exists := entries[archivePath]; !exists {
				return fmt.Errorf("backup manifest references missing external TLS file %q", archivePath)
			}
		}
		referenced[archivePath] = struct{}{}
	}
	for name := range entries {
		if strings.HasPrefix(name, "ssl-external/") {
			if _, ok := referenced[name]; !ok {
				return fmt.Errorf("backup contains unreferenced external TLS file %q", name)
			}
		}
	}
	return nil
}

func marshalArchive(files map[string]fileData, manifest Manifest) ([]byte, error) {
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return nil, fmt.Errorf("encode backup manifest: %w", err)
	}
	files[manifestName] = fileData{content: manifestBytes}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	var raw bytes.Buffer
	gzipWriter := gzip.NewWriter(&raw)
	gzipWriter.ModTime = time.Unix(0, 0)
	tarWriter := tar.NewWriter(gzipWriter)
	for _, name := range names {
		content := files[name].content
		header := &tar.Header{Name: name, Mode: 0o600, Size: int64(len(content)), ModTime: time.Unix(0, 0), Typeflag: tar.TypeReg, Format: tar.FormatPAX}
		if err := tarWriter.WriteHeader(header); err != nil {
			return nil, err
		}
		if _, err := tarWriter.Write(content); err != nil {
			return nil, err
		}
	}
	if err := tarWriter.Close(); err != nil {
		return nil, err
	}
	if err := gzipWriter.Close(); err != nil {
		return nil, err
	}
	return raw.Bytes(), nil
}

const (
	backupArgonMemory      = uint32(64 * 1024)
	backupArgonIterations  = uint32(3)
	backupArgonParallelism = uint32(4)
	backupHeaderFixedSize  = 55
)

type encryptedBackupHeader struct {
	bytes       []byte
	salt        []byte
	memory      uint32
	iterations  uint32
	parallelism uint32
	nonce       []byte
	keyID       string
	baseBackup  string
}

func encrypt(plaintext []byte, password, baseBackup string) ([]byte, error) {
	if len(baseBackup) > 255 || strings.ContainsAny(baseBackup, "/\\\x00") || !utf8.ValidString(baseBackup) {
		return nil, errors.New("backup base filename is invalid")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("generate backup salt: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, backupArgonIterations, backupArgonMemory, uint8(backupArgonParallelism), 32)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("generate backup nonce: %w", err)
	}
	header := make([]byte, 0, backupHeaderFixedSize+len(baseBackup))
	header = append(header, encryptedMagic...)
	header = append(header, salt...)
	var encoded [4]byte
	for _, value := range []uint32{backupArgonMemory, backupArgonIterations, backupArgonParallelism} {
		binary.BigEndian.PutUint32(encoded[:], value)
		header = append(header, encoded[:]...)
	}
	header = append(header, nonce...)
	header = append(header, backupKeyID(key)...)
	var baseLen [2]byte
	binary.BigEndian.PutUint16(baseLen[:], uint16(len(baseBackup)))
	header = append(header, baseLen[:]...)
	header = append(header, baseBackup...)
	aad := append([]byte(nil), header...)
	return aead.Seal(header, nonce, plaintext, aad), nil
}

func maybeDecrypt(payload []byte, password string) ([]byte, bool, error) {
	if !bytes.HasPrefix(payload, []byte(encryptedMagic)) {
		return payload, false, nil
	}
	if password == "" {
		return nil, true, errors.New("encrypted backup requires a password")
	}
	header, err := parseEncryptedBackupHeader(payload)
	if err != nil {
		return nil, true, err
	}
	if len(payload) < len(header.bytes)+16 {
		return nil, true, errors.New("encrypted backup ciphertext is truncated")
	}
	key := argon2.IDKey([]byte(password), header.salt, header.iterations, header.memory, uint8(header.parallelism), 32)
	if subtle.ConstantTimeCompare([]byte(header.keyID), []byte(backupKeyID(key))) != 1 {
		return nil, true, errors.New("invalid backup password or corrupted encrypted archive")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, true, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, true, err
	}
	plaintext, err := aead.Open(nil, header.nonce, payload[len(header.bytes):], header.bytes)
	if err != nil {
		return nil, true, errors.New("invalid backup password or corrupted encrypted archive")
	}
	return plaintext, true, nil
}

func backupKeyID(key []byte) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte("key-id"))
	return hex.EncodeToString(mac.Sum(nil))[:8]
}

func parseEncryptedBackupHeader(payload []byte) (encryptedBackupHeader, error) {
	if len(payload) < backupHeaderFixedSize || !bytes.HasPrefix(payload, []byte(encryptedMagic)) {
		return encryptedBackupHeader{}, errors.New("encrypted backup header is truncated or invalid")
	}
	position := len(encryptedMagic)
	header := encryptedBackupHeader{salt: append([]byte(nil), payload[position:position+16]...)}
	position += 16
	header.memory = binary.BigEndian.Uint32(payload[position : position+4])
	position += 4
	header.iterations = binary.BigEndian.Uint32(payload[position : position+4])
	position += 4
	header.parallelism = binary.BigEndian.Uint32(payload[position : position+4])
	position += 4
	if header.memory < 8*1024 || header.memory > 64*1024 || header.iterations < 1 || header.iterations > 3 || header.parallelism < 1 || header.parallelism > 4 || header.memory < 8*header.parallelism {
		return encryptedBackupHeader{}, errors.New("encrypted backup Argon2id parameters are outside safe bounds")
	}
	header.nonce = append([]byte(nil), payload[position:position+12]...)
	position += 12
	header.keyID = string(payload[position : position+8])
	position += 8
	if _, err := hex.DecodeString(header.keyID); err != nil || strings.ToLower(header.keyID) != header.keyID {
		return encryptedBackupHeader{}, errors.New("encrypted backup key_id is invalid")
	}
	baseLen := int(binary.BigEndian.Uint16(payload[position : position+2]))
	position += 2
	if baseLen > 255 || position+baseLen > len(payload) {
		return encryptedBackupHeader{}, errors.New("encrypted backup base filename is invalid")
	}
	header.baseBackup = string(payload[position : position+baseLen])
	position += baseLen
	if !utf8.ValidString(header.baseBackup) || strings.ContainsAny(header.baseBackup, "/\\\x00") || (header.baseBackup != "" && header.baseBackup != filepath.Base(header.baseBackup)) {
		return encryptedBackupHeader{}, errors.New("encrypted backup base filename is unsafe")
	}
	if len(payload) < position {
		return encryptedBackupHeader{}, errors.New("encrypted backup header is truncated")
	}
	header.bytes = append([]byte(nil), payload[:position]...)
	return header, nil
}

func readEncryptedBackupHeader(path string) (encryptedBackupHeader, bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return encryptedBackupHeader{}, false, err
	}
	defer func() { _ = file.Close() }()
	fixed := make([]byte, backupHeaderFixedSize)
	if _, err := io.ReadFull(file, fixed); err != nil {
		if len(fixed) > 0 && !bytes.HasPrefix(fixed, []byte(encryptedMagic)) {
			return encryptedBackupHeader{}, false, nil
		}
		return encryptedBackupHeader{}, true, errors.New("encrypted backup header is truncated")
	}
	if !bytes.HasPrefix(fixed, []byte(encryptedMagic)) {
		return encryptedBackupHeader{}, false, nil
	}
	baseLen := int(binary.BigEndian.Uint16(fixed[53:55]))
	if baseLen > 255 {
		return encryptedBackupHeader{}, true, errors.New("encrypted backup base filename is invalid")
	}
	full := append([]byte(nil), fixed...)
	if baseLen > 0 {
		base := make([]byte, baseLen)
		if _, err := io.ReadFull(file, base); err != nil {
			return encryptedBackupHeader{}, true, errors.New("encrypted backup header is truncated")
		}
		full = append(full, base...)
	}
	header, err := parseEncryptedBackupHeader(full)
	return header, true, err
}

func backupPasswordMatches(path, password string) (bool, error) {
	header, encrypted, err := readEncryptedBackupHeader(path)
	if err != nil {
		return false, err
	}
	if !encrypted {
		return password == "", nil
	}
	key := argon2.IDKey([]byte(password), header.salt, header.iterations, header.memory, uint8(header.parallelism), 32)
	return subtle.ConstantTimeCompare([]byte(header.keyID), []byte(backupKeyID(key))) == 1, nil
}

func readArchive(ctx context.Context, archiveBytes []byte, compressedSize int64, limits Limits) (map[string][]byte, error) {
	limits = normalizedLimits(limits)
	gzipReader, err := gzip.NewReader(bytes.NewReader(archiveBytes))
	if err != nil {
		return nil, fmt.Errorf("invalid backup archive format: %w", err)
	}
	defer func() { _ = gzipReader.Close() }()
	tarReader := tar.NewReader(gzipReader)
	entries := make(map[string][]byte)
	var expanded int64
	for {
		if err := contextErr(ctx); err != nil {
			return nil, err
		}
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read backup tar: %w", err)
		}
		name := strings.TrimSuffix(header.Name, "/")
		if !safeArchivePath(name) || header.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("backup contains an unsupported or unsafe entry %q", header.Name)
		}
		if len(name) > limits.MaxPathLength {
			return nil, restoreLimitError("backup entry path exceeds maximum path length")
		}
		if _, exists := entries[name]; exists {
			return nil, fmt.Errorf("backup contains duplicate path %q", name)
		}
		if len(entries) >= limits.MaxFiles+1 {
			return nil, restoreLimitError("backup exceeds maximum file count")
		}
		if header.Size < 0 || header.Size > limits.MaxFileSize {
			return nil, restoreLimitError(fmt.Sprintf("backup file %s exceeds maximum file size", name))
		}
		if header.Size > limits.MaxExpandedSize-expanded {
			return nil, restoreLimitError("backup exceeds maximum expanded size")
		}
		expanded += header.Size
		content, err := io.ReadAll(io.LimitReader(tarReader, header.Size+1))
		if err != nil {
			return nil, fmt.Errorf("read backup file %s: %w", name, err)
		}
		if int64(len(content)) != header.Size {
			return nil, fmt.Errorf("backup file %s is truncated", name)
		}
		entries[name] = content
	}
	return entries, nil
}

func validateRestoreExpansion(baseEntries, incrementalEntries map[string][]byte, limits Limits) error {
	fileCount := 0
	var expanded int64
	for _, archiveEntries := range []map[string][]byte{baseEntries, incrementalEntries} {
		for name, content := range archiveEntries {
			if name == manifestName {
				continue
			}
			fileCount++
			if fileCount > limits.MaxFiles {
				return restoreLimitError("combined backup exceeds maximum file count")
			}
			if int64(len(content)) > limits.MaxFileSize {
				return restoreLimitError(fmt.Sprintf("backup file %s exceeds maximum file size", name))
			}
			if int64(len(content)) > limits.MaxExpandedSize-expanded {
				return restoreLimitError("combined backup exceeds maximum expanded size")
			}
			expanded += int64(len(content))
		}
	}
	return nil
}

func verifyFileIndex(entries map[string][]byte, manifest Manifest) error {
	indexed := make(map[string]FileRecord, len(manifest.Files))
	for _, record := range manifest.Files {
		if !safeArchivePath(record.Path) || record.Path == manifestName {
			return fmt.Errorf("manifest contains unsafe file path %q", record.Path)
		}
		if _, exists := indexed[record.Path]; exists {
			return fmt.Errorf("manifest contains duplicate file path %q", record.Path)
		}
		indexed[record.Path] = record
	}
	if len(entries)-1 != len(indexed) {
		return errors.New("backup content does not match manifest file list")
	}
	for name, content := range entries {
		if name == manifestName {
			continue
		}
		record, ok := indexed[name]
		if !ok || record.Size != int64(len(content)) {
			return fmt.Errorf("backup file %s does not match manifest", name)
		}
		digest := sha256.Sum256(content)
		if !strings.EqualFold(record.SHA256, hex.EncodeToString(digest[:])) {
			return fmt.Errorf("backup checksum mismatch for %s", name)
		}
	}
	return nil
}

func verifySQLite(ctx context.Context, content []byte, cacheDir string) error {
	tempDir, err := createCacheTempDir(cacheDir, "countries-backup-sqlite-")
	if strings.TrimSpace(cacheDir) == "" {
		tempDir, err = paths.CreateTempDir("countries")
	}
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tempDir) }()
	if err := os.Chmod(tempDir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(tempDir, "server.db")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return fmt.Errorf("open SQLite backup: %w", err)
	}
	defer func() { _ = db.Close() }()
	queryCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var result string
	if err := db.QueryRowContext(queryCtx, "PRAGMA integrity_check").Scan(&result); err != nil {
		return fmt.Errorf("check SQLite backup integrity: %w", err)
	}
	if result != "ok" {
		return fmt.Errorf("SQLite backup integrity check failed: %s", result)
	}
	return nil
}

func snapshotSQLite(ctx context.Context, source, destination string) error {
	info, err := os.Lstat(source)
	if err != nil {
		return fmt.Errorf("inspect SQLite source %s: %w", source, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("SQLite source is not a regular file: %s", source)
	}
	db, err := sql.Open("sqlite", source)
	if err != nil {
		return fmt.Errorf("open SQLite source: %w", err)
	}
	defer func() { _ = db.Close() }()
	queryCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := db.ExecContext(queryCtx, "PRAGMA busy_timeout=5000"); err != nil {
		return fmt.Errorf("set SQLite snapshot busy timeout: %w", err)
	}
	quoted := strings.ReplaceAll(destination, "'", "''")
	if _, err := db.ExecContext(queryCtx, "VACUUM INTO '"+quoted+"'"); err != nil {
		return fmt.Errorf("create SQLite online snapshot: %w", err)
	}
	return os.Chmod(destination, 0o600)
}

type restoreOriginal struct {
	content []byte
	mode    os.FileMode
	exists  bool
}

func installStaged(ctx context.Context, staged, configDir, dataDir, databasePath string, tlsDestinations map[string]string, deleted []string, afterInstall func() error) error {
	targets := make(map[string]struct{})
	for _, root := range []string{"config", "data", "connection-tls"} {
		base := filepath.Join(staged, root)
		walkErr := filepath.WalkDir(base, func(current string, entry os.DirEntry, walkErr error) error {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			relative, err := filepath.Rel(staged, current)
			if err != nil {
				return err
			}
			archivePath := filepath.ToSlash(relative)
			destination, err := archiveDestination(archivePath, configDir, dataDir, databasePath, tlsDestinations)
			if err != nil {
				return err
			}
			if destination == "" {
				return fmt.Errorf("restore path %q has no destination", archivePath)
			}
			targets[destination] = struct{}{}
			return nil
		})
		if walkErr != nil && !errors.Is(walkErr, os.ErrNotExist) {
			return walkErr
		}
	}
	for _, name := range deleted {
		destination, err := archiveDestination(name, configDir, dataDir, databasePath, tlsDestinations)
		if err != nil {
			return err
		}
		if destination == "" {
			return fmt.Errorf("deleted path %q has no restore destination", name)
		}
		targets[destination] = struct{}{}
	}
	originals := make(map[string]restoreOriginal, len(targets))
	for target := range targets {
		if err := ensureNoSymlinkAncestors(target); err != nil {
			return err
		}
		info, err := os.Lstat(target)
		if errors.Is(err, os.ErrNotExist) {
			originals[target] = restoreOriginal{}
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("restore destination is not a regular file: %s", target)
		}
		content, err := os.ReadFile(target)
		if err != nil {
			return err
		}
		originals[target] = restoreOriginal{content: content, mode: info.Mode().Perm(), exists: true}
	}
	installErr := installStagedUnchecked(ctx, staged, configDir, dataDir, databasePath, tlsDestinations, deleted)
	if installErr == nil && afterInstall != nil {
		installErr = afterInstall()
	}
	if installErr != nil {
		var rollbackErrors []string
		for target, original := range originals {
			if original.exists {
				if restoreErr := writeAtomic(target, original.content); restoreErr != nil {
					rollbackErrors = append(rollbackErrors, restoreErr.Error())
					continue
				}
				if restoreErr := os.Chmod(target, original.mode); restoreErr != nil {
					rollbackErrors = append(rollbackErrors, restoreErr.Error())
				}
			} else if removeErr := os.Remove(target); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				rollbackErrors = append(rollbackErrors, removeErr.Error())
			}
		}
		if len(rollbackErrors) > 0 {
			return fmt.Errorf("restore failed: %w; rollback errors: %s", installErr, strings.Join(rollbackErrors, "; "))
		}
		return installErr
	}
	return nil
}

func installStagedUnchecked(ctx context.Context, staged, configDir, dataDir, databasePath string, tlsDestinations map[string]string, deleted []string) error {
	for _, root := range []struct {
		prefix string
		target string
	}{{"config", configDir}, {"data", dataDir}} {
		if root.target == "" {
			continue
		}
		base := filepath.Join(staged, root.prefix)
		if _, err := os.Stat(base); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := filepath.WalkDir(base, func(current string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := contextErr(ctx); err != nil {
				return err
			}
			info, err := os.Lstat(current)
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() && !info.Mode().IsRegular() {
				return fmt.Errorf("restore contains unsupported path %s", current)
			}
			if info.IsDir() {
				return nil
			}
			relative, err := filepath.Rel(base, current)
			if err != nil {
				return err
			}
			destination := filepath.Join(root.target, relative)
			if root.prefix == "data" && filepath.ToSlash(relative) == "server.db" {
				if databasePath == "" {
					databasePath = filepath.Join(dataDir, "db", "server.db")
				}
				destination = databasePath
			}
			if err := ensureNoSymlinkAncestors(destination); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
				return err
			}
			content, err := os.ReadFile(current)
			if err != nil {
				return err
			}
			return writeAtomic(destination, content)
		}); err != nil {
			return fmt.Errorf("install restored %s files: %w", root.prefix, err)
		}
	}
	tlsRoot := filepath.Join(staged, "connection-tls")
	if _, err := os.Stat(tlsRoot); err == nil {
		err = filepath.WalkDir(tlsRoot, func(current string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := contextErr(ctx); err != nil {
				return err
			}
			info, err := os.Lstat(current)
			if err != nil {
				return err
			}
			if info.IsDir() {
				return nil
			}
			if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("restore contains unsupported TLS path %s", current)
			}
			relative, err := filepath.Rel(staged, current)
			if err != nil {
				return err
			}
			archivePath := filepath.ToSlash(relative)
			destination := tlsDestinations[archivePath]
			if destination == "" {
				return fmt.Errorf("restore requires a destination for connection TLS file %q", archivePath)
			}
			if err := ensureNoSymlinkAncestors(destination); err != nil {
				return err
			}
			content, err := os.ReadFile(current)
			if err != nil {
				return err
			}
			return writeAtomic(destination, content)
		})
		if err != nil {
			return fmt.Errorf("install restored connection TLS files: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, name := range deleted {
		destination, err := archiveDestination(name, configDir, dataDir, databasePath, tlsDestinations)
		if err != nil {
			return err
		}
		if destination == "" {
			return fmt.Errorf("deleted path %q has no restore destination", name)
		}
		if err := ensureNoSymlinkAncestors(destination); err != nil {
			return err
		}
		if err := removeRegularFile(destination); err != nil {
			return fmt.Errorf("remove deleted restore path %s: %w", name, err)
		}
	}
	return nil
}

func archiveDestination(name, configDir, dataDir, databasePath string, tlsDestinations map[string]string) (string, error) {
	if !safeArchivePath(name) || !supportedArchiveRoot(name) {
		return "", fmt.Errorf("unsafe archive path %q", name)
	}
	parts := strings.SplitN(name, "/", 2)
	if len(parts) != 2 {
		return "", fmt.Errorf("invalid archive path %q", name)
	}
	switch parts[0] {
	case "config":
		if configDir == "" {
			return "", errors.New("restore config directory is required")
		}
		return filepath.Join(configDir, filepath.FromSlash(parts[1])), nil
	case "data":
		if parts[1] == "server.db" {
			if databasePath != "" {
				return databasePath, nil
			}
			if dataDir == "" {
				return "", errors.New("restore data directory is required")
			}
			return filepath.Join(dataDir, "db", "server.db"), nil
		}
		if dataDir == "" {
			return "", errors.New("restore data directory is required")
		}
		return filepath.Join(dataDir, filepath.FromSlash(parts[1])), nil
	case "connection-tls":
		return tlsDestinations[name], nil
	default:
		return "", fmt.Errorf("unsupported archive root in %q", name)
	}
}

func removeRegularFile(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to remove non-regular destination %s", path)
	}
	return os.Remove(path)
}

func ensureNoSymlinkAncestors(path string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	volume := filepath.VolumeName(absolute)
	current := volume + string(os.PathSeparator)
	relative := strings.TrimPrefix(absolute, current)
	for _, part := range strings.Split(relative, string(os.PathSeparator)) {
		if part == "" {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("restore destination traverses symbolic link %s", current)
		}
	}
	return nil
}

func supportedArchiveRoot(name string) bool {
	return name == "app_secrets.json" || strings.HasPrefix(name, "config/") || strings.HasPrefix(name, "data/") || strings.HasPrefix(name, "connection-tls/") || strings.HasPrefix(name, "ssl-external/")
}

func writeAtomic(path string, content []byte) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("create destination directory: %w", err)
	}
	file, err := os.CreateTemp(directory, ".backup-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary backup file: %w", err)
	}
	temp := file.Name()
	defer func() { _ = os.Remove(temp) }()
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(content); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		return fmt.Errorf("install backup file: %w", err)
	}
	return nil
}

func safeArchivePath(name string) bool {
	if name == "" || strings.ContainsRune(name, '\x00') || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") {
		return false
	}
	platformPath := filepath.FromSlash(name)
	if filepath.IsAbs(platformPath) || filepath.VolumeName(platformPath) != "" {
		return false
	}
	if len(name) >= 2 && ((name[0] >= 'A' && name[0] <= 'Z') || (name[0] >= 'a' && name[0] <= 'z')) && name[1] == ':' {
		return false
	}
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(name)))
	return clean == name && clean != "." && clean != ".." && !strings.HasPrefix(clean, "../")
}

func pathJoin(base, name string) string {
	if name == "." || name == "" {
		return base
	}
	return strings.TrimSuffix(base, "/") + "/" + strings.TrimPrefix(name, "/")
}

func normalizedLimits(limits Limits) Limits {
	if limits.MaxArchiveSize <= 0 {
		limits.MaxArchiveSize = defaultArchive
	}
	if limits.MaxExpandedSize <= 0 {
		limits.MaxExpandedSize = defaultExpanded
	}
	if limits.MaxFiles <= 0 {
		limits.MaxFiles = defaultFileCount
	}
	if limits.MaxPathLength <= 0 {
		limits.MaxPathLength = 4096
	}
	if limits.MaxFileSize <= 0 {
		limits.MaxFileSize = defaultFileCap
	}
	if limits.MaxRatio <= 0 {
		limits.MaxRatio = 100
	}
	return limits
}

func encryptionMethod(password string) string {
	if password == "" {
		return ""
	}
	return "AES-256-GCM"
}

func contextErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}
