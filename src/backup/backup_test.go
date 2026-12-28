package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/countries/src/paths"
	"gopkg.in/yaml.v3"
	_ "modernc.org/sqlite"
)

func TestCreateSnapshotTempDirUsesCacheTmp(t *testing.T) {
	cacheDir := t.TempDir()
	tempRoot := filepath.Join(cacheDir, "tmp")
	if err := os.Mkdir(tempRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	path, err := createSnapshotTempDir(cacheDir)
	if err != nil {
		t.Fatalf("create snapshot temp directory: %v", err)
	}
	defer os.RemoveAll(path)
	if filepath.Dir(path) != tempRoot {
		t.Fatalf("snapshot temp directory parent = %q, want %q", filepath.Dir(path), tempRoot)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat snapshot temp directory: %v", err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("snapshot temp directory mode = %v, want 0700", info.Mode().Perm())
	}
}

func TestCreateSnapshotTempDirRequiresCacheDirectory(t *testing.T) {
	if path, err := createSnapshotTempDir(""); err == nil || path != "" {
		t.Fatalf("createSnapshotTempDir(empty) = (%q, %v), want an error without a path", path, err)
	}
}

func TestCreateRequiresStartupCacheTmpForArchiveStaging(t *testing.T) {
	root := createBackupTestRoot(t)
	source := makeBackupFixture(t, root, "staging\n")
	snapshot, err := CaptureSnapshot(context.Background(), source.options)
	if err != nil {
		t.Fatalf("CaptureSnapshot() error = %v", err)
	}
	cacheTemp := filepath.Join(source.options.CacheDir, "tmp")
	if err := os.Remove(cacheTemp); err != nil {
		t.Fatalf("remove cache temp directory: %v", err)
	}
	options := source.options
	options.Snapshot = snapshot
	destination := filepath.Join(root, "must-not-exist.tar.gz")
	if _, err := Create(context.Background(), destination, options); err == nil || !strings.Contains(err.Error(), cacheTemp) {
		t.Fatalf("Create() error = %v, want missing cache staging path %q", err, cacheTemp)
	}
	if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("destination exists after staging failure: %v", err)
	}
}

func TestInstallFullBackupWithoutOverwrite(t *testing.T) {
	directory := t.TempDir()
	candidate := filepath.Join(directory, "candidate.tar.gz")
	destination := filepath.Join(directory, "backup.tar.gz")
	if err := os.WriteFile(candidate, []byte("verified backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := installFullWithoutOverwrite(candidate, destination); err != nil {
		t.Fatalf("install full backup: %v", err)
	}
	if _, err := os.Stat(candidate); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("candidate remains after install: %v", err)
	}
	content, err := os.ReadFile(destination)
	if err != nil || string(content) != "verified backup" {
		t.Fatalf("installed backup = %q, error = %v", content, err)
	}
	if err := os.WriteFile(candidate, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := installFullWithoutOverwrite(candidate, destination); err == nil {
		t.Fatal("install replaced an existing full backup")
	}
	content, err = os.ReadFile(destination)
	if err != nil || string(content) != "verified backup" {
		t.Fatalf("existing backup after collision = %q, error = %v", content, err)
	}
}

func TestManifestUsesCanonicalSHA256Index(t *testing.T) {
	files := map[string]fileData{
		"z/file": {content: []byte("z")},
		"a/file": {content: []byte("a")},
	}
	manifest := buildManifest(files, Options{SnapshotAt: time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), Type: "full"})
	index := "" + hashHex([]byte("a")) + "  a/file\n" + hashHex([]byte("z")) + "  z/file\n"
	digest := sha256.Sum256([]byte(index))
	want := hex.EncodeToString(digest[:])
	if manifest.SHA256 != want {
		t.Fatalf("manifest sha256 = %q, want %q", manifest.SHA256, want)
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte(`"checksum"`)) || !bytes.Contains(encoded, []byte(`"sha256":"`+want+`"`)) {
		t.Fatalf("manifest checksum fields are not canonical: %s", encoded)
	}
}

func TestOperatorBackupVerificationDoesNotApplyImportCompressionRatio(t *testing.T) {
	files := map[string]fileData{"config/server.yml": {content: bytes.Repeat([]byte("x"), 2<<20)}}
	options := Options{SnapshotAt: time.Now().UTC(), Type: "full", AppVersion: "test"}
	manifest := buildManifest(files, options)
	payload, err := marshalArchive(files, manifest)
	if err != nil {
		t.Fatalf("marshal archive: %v", err)
	}
	path := filepath.Join(t.TempDir(), "high-ratio.tar.gz")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatalf("write archive: %v", err)
	}
	if _, err := Verify(context.Background(), path, "", Limits{MaxRatio: 1}); err != nil {
		t.Fatalf("Verify() rejected operator backup based on import compression ratio: %v", err)
	}
}

func TestOperatorBackupRestoreEnforcesConfiguredPathLength(t *testing.T) {
	name := "config/" + strings.Repeat("a", 40)
	files := map[string]fileData{name: {content: []byte("value")}}
	manifest := buildManifest(files, Options{SnapshotAt: time.Now().UTC(), Type: "full", AppVersion: "test"})
	payload, err := marshalArchive(files, manifest)
	if err != nil {
		t.Fatalf("marshal archive: %v", err)
	}
	path := filepath.Join(t.TempDir(), "long-path.tar.gz")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatalf("write archive: %v", err)
	}
	if _, err := Verify(context.Background(), path, "", Limits{MaxPathLength: 32}); err == nil || !strings.Contains(err.Error(), "maximum path length") {
		t.Fatalf("Verify() error = %v, want configured path-length failure", err)
	}
}

func TestNewestFullArchiveUsesFilenameDateAndMtimeTieBreak(t *testing.T) {
	dir := t.TempDir()
	older := filepath.Join(dir, "countries_backup_2026-11-24.tar.gz")
	first := filepath.Join(dir, "countries_backup_2026-11-25.tar.gz.enc")
	newer := filepath.Join(dir, "countries_backup_2026-11-25_020000.tar.gz")
	for _, path := range []string{older, first, newer, filepath.Join(dir, "countries-daily.tar.gz")} {
		if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	base := time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(first, base, base); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newer, base.Add(time.Second), base.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	got, err := NewestFullArchive(context.Background(), "countries", dir)
	if err != nil {
		t.Fatalf("NewestFullArchive() error = %v", err)
	}
	if got != newer {
		t.Fatalf("NewestFullArchive() = %q, want %q", got, newer)
	}
}

func TestNewestFullArchiveIgnoresSymlinks(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "countries_backup_2026-11-25.tar.gz")
	if err := os.WriteFile(target, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	got, err := NewestFullArchive(context.Background(), "countries", dir)
	if err != nil {
		t.Fatalf("NewestFullArchive() error = %v", err)
	}
	if got != "" {
		t.Fatalf("NewestFullArchive() = %q, want no archive", got)
	}
}

func TestNewestFullArchiveHandlesMissingDirectoryAndCancellation(t *testing.T) {
	if _, err := NewestFullArchive(context.Background(), "", t.TempDir()); err == nil {
		t.Fatal("NewestFullArchive() accepted an empty project name")
	}
	missing := filepath.Join(t.TempDir(), "missing")
	if got, err := NewestFullArchive(context.Background(), "countries", missing); err != nil || got != "" {
		t.Fatalf("NewestFullArchive(missing directory) = %q, %v; want empty result", got, err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "countries_backup_2026-11-25.tar.gz"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewestFullArchive(ctx, "countries", dir); err == nil {
		t.Fatal("NewestFullArchive() ignored canceled context")
	}
}

func TestDefaultTestArchivesSelectsNewestFullAndPresentIncrementals(t *testing.T) {
	dir := t.TempDir()
	paths := []string{
		filepath.Join(dir, "countries_backup_2026-11-24.tar.gz"),
		filepath.Join(dir, "countries_backup_2026-11-25.tar.gz.enc"),
		filepath.Join(dir, "countries-daily.tar.gz.enc"),
		filepath.Join(dir, "countries-hourly.tar.gz"),
		filepath.Join(dir, "countries-unrelated.tar.gz"),
	}
	for _, path := range paths {
		if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{paths[1], paths[2], paths[3]}
	got, err := DefaultTestArchives(context.Background(), "countries", dir)
	if err != nil {
		t.Fatalf("DefaultTestArchives() error = %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("DefaultTestArchives() = %q, want %q", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("DefaultTestArchives() = %q, want %q", got, want)
		}
	}
}

func TestDefaultTestArchivesRequiresNewestFullAndRejectsIncrementalSymlinks(t *testing.T) {
	dir := t.TempDir()
	if got, err := DefaultTestArchives(context.Background(), "countries", dir); err != nil || len(got) != 0 {
		t.Fatalf("DefaultTestArchives(without full) = %q, %v; want empty result", got, err)
	}
	full := filepath.Join(dir, "countries_backup_2026-11-25.tar.gz")
	if err := os.WriteFile(full, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "countries-daily.tar.gz")
	if err := os.Symlink(full, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := DefaultTestArchives(context.Background(), "countries", dir); err == nil {
		t.Fatal("DefaultTestArchives() accepted an incremental symlink")
	}
}

func TestBackupExportsAndRestoresAllApplicationSecrets(t *testing.T) {
	root := createBackupTestRoot(t)
	source := makeBackupFixture(t, root, "source\n")
	archive := filepath.Join(root, "secrets.tar.gz")
	if _, err := Create(context.Background(), archive, source.options); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	verified, err := Verify(context.Background(), archive, "", Limits{})
	if err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
	payload, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := readArchive(context.Background(), payload, int64(len(payload)), normalizedLimits(Limits{}))
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	var exported []appSecretRecord
	if err := json.Unmarshal(entries["app_secrets.json"], &exported); err != nil {
		t.Fatalf("decode exported secrets: %v", err)
	}
	if len(exported) != 3 || exported[1].Name != "encryption_key_previous_until" || exported[2].Name != "installation_secret_previous_until" {
		t.Fatalf("exported secret rows = %+v", exported)
	}
	if verified.Manifest.Type != "full" {
		t.Fatalf("manifest type = %q, want full", verified.Manifest.Type)
	}
	destination := filepath.Join(root, "restored")
	databasePath := filepath.Join(destination, "data", "db", "server.db")
	secretDB, err := sql.Open("sqlite", filepath.Join(root, "remote-secrets.db"))
	if err != nil {
		t.Fatal(err)
	}
	secretDB.SetMaxOpenConns(1)
	defer func() { _ = secretDB.Close() }()
	if _, err := secretDB.Exec(`CREATE TABLE app_secrets(name TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := secretDB.Exec(`INSERT INTO app_secrets VALUES('obsolete','old','2020-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(context.Background(), archive, "", RestoreOptions{ConfigDir: filepath.Join(destination, "config"), DataDir: filepath.Join(destination, "data"), DatabasePath: databasePath, SecretsDB: secretDB}); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	var value string
	if err := secretDB.QueryRow(`SELECT value FROM app_secrets WHERE name='encryption_key_previous_until'`).Scan(&value); err != nil || value != "2030-01-01T00:00:00Z" {
		t.Fatalf("restored grace-period secret = %q, err = %v", value, err)
	}
	var obsolete int
	if err := secretDB.QueryRow(`SELECT COUNT(*) FROM app_secrets WHERE name='obsolete'`).Scan(&obsolete); err != nil || obsolete != 0 {
		t.Fatalf("obsolete secret count = %d, err=%v", obsolete, err)
	}
}

func TestRemoteBackupDoesNotRequireOrIncludeLocalServerDatabase(t *testing.T) {
	root := createBackupTestRoot(t)
	source := makeBackupFixture(t, root, "source\n")
	source.options.DatabaseDriver = "libsql"
	source.options.IncludeData = true
	source.options.CachePath = "{data_dir}/db/cache.db"
	if err := os.WriteFile(filepath.Join(source.options.DataDir, "db", "cache.db"), []byte("derived cache"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source.options.DataDir, "important.dat"), []byte("included data"), 0o600); err != nil {
		t.Fatal(err)
	}
	secretsDB, err := sql.Open("sqlite", source.options.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = secretsDB.Close() }()
	source.options.SecretsDB = secretsDB
	archive := filepath.Join(root, "remote.tar.gz")
	if _, err := Create(context.Background(), archive, source.options); err != nil {
		t.Fatalf("Create() remote backup error = %v", err)
	}
	payload, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := readArchive(context.Background(), payload, int64(len(payload)), normalizedLimits(Limits{}))
	if err != nil {
		t.Fatalf("read remote archive: %v", err)
	}
	for _, excluded := range []string{"data/server.db", "data/db/server.db", "data/db/cache.db"} {
		if _, exists := entries[excluded]; exists {
			t.Fatalf("remote backup included derived or local database file %q", excluded)
		}
	}
	if _, exists := entries["data/important.dat"]; !exists {
		t.Fatal("remote backup omitted requested data files")
	}
	if _, exists := entries["app_secrets.json"]; !exists {
		t.Fatal("remote backup omitted app_secrets.json")
	}
}

func TestManifestRecordsEveryConfiguredRemoteDriver(t *testing.T) {
	for _, driver := range []string{"libsql", "postgres", "mysql", "mssql"} {
		manifest := buildManifest(map[string]fileData{"config/server.yml": {content: []byte("server: {}\n")}}, Options{DatabaseDriver: driver, SnapshotAt: time.Now().UTC(), Type: "full"})
		if !isRemoteDatabaseDriver(driver) || manifest.SourceDriver != driver {
			t.Errorf("driver %q remote=%t manifest source_driver=%q", driver, isRemoteDatabaseDriver(driver), manifest.SourceDriver)
		}
	}
	if isRemoteDatabaseDriver("sqlite") || buildManifest(nil, Options{}).SourceDriver != "sqlite" {
		t.Fatal("SQLite source driver normalization is incorrect")
	}
}

func TestRestoreRemoteApplicationSecretsOnlyWhenTableIsEmpty(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(createBackupTestRoot(t), "remote.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`CREATE TABLE app_secrets(name TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	secrets := []appSecretRecord{{Name: "installation_secret", Value: "archived", UpdatedAt: "2026-01-01T00:00:00Z"}}
	if err := restoreAppSecretsIfAbsent(context.Background(), db, secrets); err != nil {
		t.Fatalf("restore into empty remote secret table: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO app_secrets(name,value,updated_at) VALUES('cookie_signing_key','current','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if err := restoreAppSecretsIfAbsent(context.Background(), db, []appSecretRecord{{Name: "installation_secret", Value: "replacement", UpdatedAt: "2026-01-01T00:00:00Z"}}); err != nil {
		t.Fatalf("restore into existing remote secret table: %v", err)
	}
	var value string
	if err := db.QueryRow(`SELECT value FROM app_secrets WHERE name='installation_secret'`).Scan(&value); err != nil || value != "archived" {
		t.Fatalf("existing archived secret = %q, %v", value, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM app_secrets`).Scan(new(int)); err != nil {
		t.Fatalf("existing secret table query: %v", err)
	}
}

func TestRemoteRestoreDetectsInstallationSecretMismatch(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(createBackupTestRoot(t), "remote-key-material.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`CREATE TABLE app_secrets(name TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO app_secrets(name,value,updated_at) VALUES('installation_secret','live-key','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	mismatch, reason, err := remoteRestoreKeyMaterialMismatch(context.Background(), db, "", map[string][]byte{}, []appSecretRecord{{Name: "installation_secret", Value: "archived-key"}})
	if err != nil {
		t.Fatalf("remoteRestoreKeyMaterialMismatch() error = %v", err)
	}
	if !mismatch || reason != "installation_secret" {
		t.Fatalf("mismatch = %t, reason = %q; want true, installation_secret", mismatch, reason)
	}
}

func TestRemoteRestoreDetectsMissingArchivedPGPKeyAgainstLiveKey(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(createBackupTestRoot(t), "remote-pgp-key.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`CREATE TABLE app_secrets(name TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE pgp_keys(fingerprint TEXT NOT NULL, created_at TEXT NOT NULL, revoked BOOLEAN NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO pgp_keys(fingerprint,created_at,revoked) VALUES('live-fingerprint','2026-01-01T00:00:00Z',FALSE)`); err != nil {
		t.Fatal(err)
	}
	mismatch, reason, err := remoteRestoreKeyMaterialMismatch(context.Background(), db, "", map[string][]byte{}, nil)
	if err != nil {
		t.Fatalf("remoteRestoreKeyMaterialMismatch() error = %v", err)
	}
	if !mismatch || reason != "pgp_fingerprint" {
		t.Fatalf("mismatch = %t, reason = %q; want true, pgp_fingerprint", mismatch, reason)
	}
}

func TestRemoteRestoreKeepsDeletedKeyMaterial(t *testing.T) {
	got := filterRemoteKeyMaterialDeletes([]string{
		"config/secrets.yml", "config/security/pgp.pub.asc", "config/security/keyservers.state", "config/server.yml",
	})
	if len(got) != 2 || got[0] != "config/security/keyservers.state" || got[1] != "config/server.yml" {
		t.Fatalf("filtered remote restore deletions = %#v", got)
	}
}

func TestDecodeAppSecretsRejectsUnsafeDocuments(t *testing.T) {
	for _, data := range []string{
		`null`,
		`{}`,
		`[{"name":"secret","value":"one","updated_at":"2029-12-02T00:00:00Z"},{"name":"secret","value":"two","updated_at":"2029-12-02T00:00:00Z"}]`,
		`[{"name":"secret","value":"one","updated_at":"invalid"}]`,
		`[{"name":"secret","value":"one","updated_at":"2029-12-02T00:00:00Z","unexpected":true}]`,
		`[] []`,
	} {
		if _, err := decodeAppSecrets([]byte(data)); err == nil {
			t.Errorf("decodeAppSecrets(%s) succeeded", data)
		}
	}
	secrets, err := decodeAppSecrets([]byte(`[{"name":"secret","value":"value","updated_at":"2029-12-02T00:00:00Z"}]`))
	if err != nil || len(secrets) != 1 || secrets[0].Value != "value" {
		t.Fatalf("decodeAppSecrets(valid) = %+v, %v", secrets, err)
	}
}

func TestCreateVerifyAndRestoreEncryptedFullBackup(t *testing.T) {
	root := createBackupTestRoot(t)
	source := makeBackupFixture(t, root, "original config\n")
	securityDir := filepath.Join(source.options.ConfigDir, "security")
	if err := os.MkdirAll(securityDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"pgp.pub.asc":          "public-key\n",
		"pgp.priv.asc.enc":     "encrypted-private-key\n",
		"keyservers.state":     "published-state\n",
		"pgp.priv.old.asc.enc": "retired-encrypted-private-key\n",
	} {
		if err := os.WriteFile(filepath.Join(securityDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	basePath := filepath.Join(root, "backups", "countries_backup_2026-11-22_010203.tar.gz.enc")
	options := source.options
	options.Password = "correct horse battery staple"
	result, err := Create(context.Background(), basePath, options)
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if !result.Manifest.Encrypted || result.Manifest.EncryptionMethod != "AES-256-GCM" {
		t.Fatalf("encrypted manifest = %+v", result.Manifest)
	}
	if _, err := Verify(context.Background(), basePath, "wrong password", Limits{}); err == nil {
		t.Fatal("Verify() accepted an incorrect password")
	}
	if _, err := Verify(context.Background(), basePath, options.Password, Limits{}); err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
	configDir := filepath.Join(root, "restored-config")
	dataDir := filepath.Join(root, "restored-data")
	databasePath := filepath.Join(dataDir, "db", "server.db")
	if _, err := Restore(context.Background(), basePath, options.Password, RestoreOptions{
		ConfigDir: configDir, DataDir: dataDir, DatabasePath: databasePath,
	}); err == nil || !strings.Contains(err.Error(), "new scheduled-backup password") {
		t.Fatalf("Restore() without scheduled password error = %v", err)
	}
	if _, err := os.Stat(configDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed restore changed the config directory: %v", err)
	}
	encryptionKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{5}, 32))
	if _, err := Restore(context.Background(), basePath, options.Password, RestoreOptions{
		ConfigDir: configDir, DataDir: dataDir, DatabasePath: databasePath,
		EncryptionKey: encryptionKey, ScheduledBackupPassword: "next scheduled password",
	}); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	contents, err := os.ReadFile(filepath.Join(configDir, "server.yml"))
	if err != nil || string(contents) != "original config\n" {
		t.Fatalf("restored server.yml = %q, err = %v", contents, err)
	}
	if _, err := os.Stat(databasePath); err != nil {
		t.Fatalf("restored database is missing: %v", err)
	}
	for name, want := range map[string]string{
		"pgp.pub.asc":      "public-key\n",
		"pgp.priv.asc.enc": "encrypted-private-key\n",
		"keyservers.state": "published-state\n",
	} {
		contents, err := os.ReadFile(filepath.Join(configDir, "security", name))
		if err != nil || string(contents) != want {
			t.Errorf("restored security file %s = %q, err = %v", name, contents, err)
		}
	}
	if _, err := os.Stat(filepath.Join(configDir, "security", "pgp.priv.old.asc.enc")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unlisted retired PGP key was restored: %v", err)
	}
}

func TestCreateIncrementalAndRestoreMergedSnapshot(t *testing.T) {
	root := createBackupTestRoot(t)
	source := makeBackupFixture(t, root, "first config\n")
	removedFile := filepath.Join(source.options.DataDir, "assets", "old.png")
	if err := os.MkdirAll(filepath.Dir(removedFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(removedFile, []byte("old asset"), 0o600); err != nil {
		t.Fatal(err)
	}
	basePath := filepath.Join(root, "backups", "countries_backup_2026-11-21.tar.gz")
	base, err := Create(context.Background(), basePath, source.options)
	if err != nil {
		t.Fatalf("Create(full) error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(source.options.ConfigDir, "server.yml"), []byte("second config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(removedFile); err != nil {
		t.Fatal(err)
	}
	incrementalPath := filepath.Join(root, "backups", "countries-daily.tar.gz")
	incrementalOptions := source.options
	incrementalOptions.Type = "incremental"
	incrementalOptions.BaseBackup = filepath.Base(basePath)
	incrementalOptions.BaseArchivePath = basePath
	incrementalOptions.BaseSHA256 = base.Manifest.SHA256
	incremental, err := Create(context.Background(), incrementalPath, incrementalOptions)
	if err != nil {
		t.Fatalf("Create(incremental) error = %v", err)
	}
	if incremental.Manifest.Type != "incremental" || len(incremental.Manifest.Deleted) != 1 || incremental.Manifest.Deleted[0] != "data/assets/old.png" {
		t.Fatalf("incremental manifest = %+v", incremental.Manifest)
	}
	if incremental.Manifest.BaseSHA256 != base.Manifest.SHA256 {
		t.Fatalf("incremental base_sha256 = %q, want base manifest sha256 %q", incremental.Manifest.BaseSHA256, base.Manifest.SHA256)
	}
	configDir := filepath.Join(root, "incremental-config")
	dataDir := filepath.Join(root, "incremental-data")
	if _, err := Restore(context.Background(), basePath, "", RestoreOptions{ConfigDir: configDir, DataDir: dataDir}); err != nil {
		t.Fatalf("Restore(full) error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "assets", "old.png")); err != nil {
		t.Fatalf("base asset is missing before incremental restore: %v", err)
	}
	if _, err := Restore(context.Background(), incrementalPath, "", RestoreOptions{ConfigDir: configDir, DataDir: dataDir}); err != nil {
		t.Fatalf("Restore(incremental) error = %v", err)
	}
	contents, err := os.ReadFile(filepath.Join(configDir, "server.yml"))
	if err != nil || string(contents) != "second config\n" {
		t.Fatalf("restored incremental server.yml = %q, err = %v", contents, err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "assets", "old.png")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted asset remains after incremental restore, stat error = %v", err)
	}
}

func TestValidateRestoreExpansionCountsBaseAndIncrementalBeforeMerge(t *testing.T) {
	tests := []struct {
		name   string
		base   map[string][]byte
		delta  map[string][]byte
		limits Limits
	}{
		{
			name:   "file count includes overwritten entries",
			base:   map[string][]byte{manifestName: {}, "config/server.yml": []byte("old")},
			delta:  map[string][]byte{manifestName: {}, "config/server.yml": []byte("new")},
			limits: Limits{MaxFiles: 1, MaxExpandedSize: 16, MaxFileSize: 16},
		},
		{
			name:   "expanded size includes overwritten entries",
			base:   map[string][]byte{manifestName: {}, "config/server.yml": []byte("12345")},
			delta:  map[string][]byte{manifestName: {}, "config/server.yml": []byte("67890")},
			limits: Limits{MaxFiles: 4, MaxExpandedSize: 8, MaxFileSize: 8},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := validateRestoreExpansion(test.base, test.delta, test.limits); !errors.Is(err, ErrRestoreLimit) {
				t.Fatalf("validateRestoreExpansion() error = %v, want ERR_RESTORE_LIMIT", err)
			}
		})
	}
}

func TestReadArchiveRejectsUnsafePathsAndLinks(t *testing.T) {
	for _, name := range []string{"../escape", "/absolute", "config\\..\\escape", "C:/absolute"} {
		if safeArchivePath(name) {
			t.Errorf("safeArchivePath(%q) = true", name)
		}
	}
	if safeArchivePath("config/server.yml") == false {
		t.Fatal("safeArchivePath rejected a relative application path")
	}
	archiveBytes, err := makeTarArchive(t, []tarFixture{{name: "../escape", content: []byte("unsafe")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readArchive(context.Background(), archiveBytes, int64(len(archiveBytes)), Limits{}); err == nil {
		t.Fatal("readArchive accepted a path traversal entry")
	}
	linkBytes, err := makeTarArchive(t, []tarFixture{{name: "config/link", typeFlag: tar.TypeSymlink, linkName: "../secret"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readArchive(context.Background(), linkBytes, int64(len(linkBytes)), Limits{}); err == nil {
		t.Fatal("readArchive accepted a symbolic link")
	}
}

func TestVerifyRejectsOversizedArchiveBeforeReading(t *testing.T) {
	root := createBackupTestRoot(t)
	path := filepath.Join(root, "too-large.tar.gz")
	if err := os.WriteFile(path, []byte("123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Verify(context.Background(), path, "", Limits{MaxArchiveSize: 4})
	if !errors.Is(err, ErrRestoreLimit) {
		t.Fatalf("Verify() error = %v, want ERR_RESTORE_LIMIT", err)
	}
}

func TestSchedulerDailyThenHourlyUsesCumulativeBases(t *testing.T) {
	root := createBackupTestRoot(t)
	source := makeBackupFixture(t, root, "first config\n")
	backupDir := filepath.Join(root, "backups")
	now := time.Date(2026, time.November, 20, 2, 0, 0, 0, time.UTC)
	createCalls := 0
	scheduler, err := NewScheduler(ScheduledOptions{
		ProjectName: "countries",
		BackupDir:   backupDir,
		Backup:      source.options,
		Retention:   RetentionPolicy{MaxBackups: 1},
		DiskUsage: func(string) (DiskUsage, error) {
			return DiskUsage{FreeBytes: 1 << 40, TotalBytes: 2 << 40}, nil
		},
		Create: func(ctx context.Context, path string, options Options) (Result, error) {
			result, err := Create(ctx, path, options)
			createCalls++
			if createCalls == 2 {
				if writeErr := os.WriteFile(filepath.Join(source.options.ConfigDir, "server.yml"), []byte("changed after snapshot\n"), 0o600); writeErr != nil {
					return Result{}, writeErr
				}
			}
			return result, err
		},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	first, err := scheduler.RunDaily(context.Background())
	if err != nil {
		t.Fatalf("RunDaily(first) error = %v", err)
	}
	if first.Incremental != nil || first.Full == nil {
		t.Fatalf("first daily run = %+v, want full only", first)
	}

	now = now.Add(24 * time.Hour)
	if err := os.WriteFile(filepath.Join(source.options.ConfigDir, "server.yml"), []byte("second config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := scheduler.RunDaily(context.Background())
	if err != nil {
		t.Fatalf("RunDaily(second) error = %v", err)
	}
	if second.Incremental == nil || second.Full == nil {
		t.Fatalf("second daily run = %+v, want incremental followed by full", second)
	}
	if second.Incremental.Manifest.BaseBackup != filepath.Base(first.Full.Path) {
		t.Fatalf("daily incremental base = %q, want prior full %q", second.Incremental.Manifest.BaseBackup, filepath.Base(first.Full.Path))
	}
	if second.Incremental.Manifest.SnapshotAt != second.Full.Manifest.SnapshotAt {
		t.Fatalf("daily snapshot times differ: incremental %q, full %q", second.Incremental.Manifest.SnapshotAt, second.Full.Manifest.SnapshotAt)
	}
	var incrementalConfigHash, fullConfigHash string
	for _, record := range second.Incremental.Manifest.Files {
		if record.Path == "config/server.yml" {
			incrementalConfigHash = record.SHA256
		}
	}
	for _, record := range second.Full.Manifest.Files {
		if record.Path == "config/server.yml" {
			fullConfigHash = record.SHA256
		}
	}
	if incrementalConfigHash == "" || incrementalConfigHash != fullConfigHash {
		t.Fatalf("incremental/full config hashes = %q/%q, want identical captured state", incrementalConfigHash, fullConfigHash)
	}

	hourly, err := scheduler.RunHourly(context.Background())
	if err != nil {
		t.Fatalf("RunHourly() error = %v", err)
	}
	if hourly.Incremental == nil || hourly.Incremental.Manifest.BaseBackup != filepath.Base(second.Full.Path) {
		t.Fatalf("hourly run = %+v, want newest full as base", hourly)
	}
}

func TestSchedulerPersistsPrimaryAndFallsBackWhenUnavailable(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	primary := filepath.Join(root, "remote")
	fallback := filepath.Join(dataDir, "backup")
	if err := os.MkdirAll(fallback, 0o700); err != nil {
		t.Fatal(err)
	}
	probe := func(path string) error {
		if path == primary {
			return errors.New("remote mount unavailable")
		}
		return os.MkdirAll(path, 0o700)
	}
	scheduler, err := NewScheduler(ScheduledOptions{
		ProjectName:       "countries",
		BackupDir:         primary,
		BackupDirExplicit: true,
		Backup:            Options{DataDir: dataDir},
		DirectoryProbe:    probe,
	})
	if err != nil {
		t.Fatalf("NewScheduler() error = %v", err)
	}
	if got := scheduler.BackupDirs(); len(got) != 2 || got[0] != primary || got[1] != fallback {
		t.Fatalf("BackupDirs() = %q, want primary and fallback", got)
	}
	if target, err := scheduler.SelectTarget(context.Background()); err != nil || target != fallback {
		t.Fatalf("SelectTarget() = %q, %v; want fallback", target, err)
	}
	archive := filepath.Join(fallback, "countries_backup_2026-12-28.tar.gz")
	if err := os.WriteFile(archive, []byte("backup data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := scheduler.recordSuccessfulBackup(fallback); err != nil {
		t.Fatalf("recordSuccessfulBackup() error = %v", err)
	}
	resolved, err := ResolvePrimaryBackupDir(dataDir, filepath.Join(root, "new-default"), false)
	if err != nil {
		t.Fatalf("ResolvePrimaryBackupDir() error = %v", err)
	}
	if resolved != primary {
		t.Fatalf("resolved primary = %q, want persisted %q", resolved, primary)
	}
	if _, err := os.Stat(filepath.Join(fallback, ".countries-backup")); err != nil {
		t.Fatalf("fallback marker missing: %v", err)
	}
}

func TestSchedulerSyncsFallbackArchiveAndRetainsSourceOnProbeFailure(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	primary := filepath.Join(root, "remote")
	fallback := filepath.Join(dataDir, "backup")
	if err := os.MkdirAll(fallback, 0o700); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(fallback, "countries_backup_2026-12-28.tar.gz")
	content := []byte("verified local archive")
	if err := os.WriteFile(archive, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fallback, ".countries-backup"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	state := backupDirectoryState{Primary: primary, Directories: []string{fallback}}
	encoded, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "backup.state"), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	primaryAvailable := false
	probe := func(path string) error {
		if path == primary && !primaryAvailable {
			return errors.New("remote mount unavailable")
		}
		return os.MkdirAll(path, 0o700)
	}
	options := ScheduledOptions{ProjectName: "countries", BackupDir: primary, BackupDirExplicit: true, Backup: Options{DataDir: dataDir}, DirectoryProbe: probe}
	scheduler, err := NewScheduler(options)
	if err != nil {
		t.Fatalf("NewScheduler() error = %v", err)
	}
	if _, err := scheduler.SelectTarget(context.Background()); err != nil {
		t.Fatalf("SelectTarget() with unavailable primary: %v", err)
	}
	if _, err := os.Stat(archive); err != nil {
		t.Fatalf("fallback archive missing before sync attempt: %v", err)
	}
	primaryAvailable = true
	if err := scheduler.SyncFallback(context.Background()); err != nil {
		t.Fatalf("SyncFallback() error = %v", err)
	}
	copyPath := filepath.Join(primary, filepath.Base(archive))
	copied, err := os.ReadFile(copyPath)
	if err != nil || string(copied) != string(content) {
		t.Fatalf("synced archive = %q, error = %v", copied, err)
	}
	if _, err := os.Stat(archive); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fallback source remains after verified sync: %v", err)
	}

	retainedPath := filepath.Join(fallback, "countries_backup_2026-12-29.tar.gz")
	if err := os.WriteFile(retainedPath, []byte("must remain"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fallback, ".countries-backup"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	state.Directories = []string{fallback}
	encoded, err = json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "backup.state"), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	primaryAvailable = false
	failedScheduler, err := NewScheduler(options)
	if err != nil {
		t.Fatalf("NewScheduler() for failed sync: %v", err)
	}
	primaryAvailable = true
	probe = func(path string) error {
		if path == primary {
			return errors.New("simulated probe failure")
		}
		return os.MkdirAll(path, 0o700)
	}
	failedScheduler.options.DirectoryProbe = probe
	if err := failedScheduler.SyncFallback(context.Background()); err != nil {
		t.Fatalf("SyncFallback() with failed primary probe: %v", err)
	}
	if _, err := os.Stat(retainedPath); err != nil {
		t.Fatalf("fallback source was removed after primary probe failure: %v", err)
	}
}

func TestBackupArchiveLookupsSearchPrimaryAndFallback(t *testing.T) {
	primary := t.TempDir()
	fallback := t.TempDir()
	primaryFull := filepath.Join(primary, "countries_backup_2026-12-27.tar.gz")
	fallbackFull := filepath.Join(fallback, "countries_backup_2026-12-28.tar.gz")
	daily := filepath.Join(fallback, "countries-daily.tar.gz")
	for _, path := range []string{primaryFull, fallbackFull, daily} {
		if err := os.WriteFile(path, []byte("archive"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	newest, err := NewestFullArchiveFromDirs(context.Background(), "countries", []string{primary, fallback})
	if err != nil || newest != fallbackFull {
		t.Fatalf("NewestFullArchiveFromDirs() = %q, %v; want %q", newest, err, fallbackFull)
	}
	archives, err := DefaultTestArchivesFromDirs(context.Background(), "countries", []string{primary, fallback})
	if err != nil {
		t.Fatalf("DefaultTestArchivesFromDirs() error = %v", err)
	}
	if len(archives) != 2 || archives[0] != fallbackFull || archives[1] != daily {
		t.Fatalf("DefaultTestArchivesFromDirs() = %q, want newest full and fallback daily", archives)
	}
}

func TestSchedulerSkipsWhenDiskUsageExceedsThreshold(t *testing.T) {
	root := createBackupTestRoot(t)
	source := makeBackupFixture(t, root, "config\n")
	createCalls := 0
	scheduler, err := NewScheduler(ScheduledOptions{
		ProjectName: "countries",
		BackupDir:   filepath.Join(root, "backups"),
		Backup:      source.options,
		DiskUsage: func(string) (DiskUsage, error) {
			return DiskUsage{FreeBytes: 9, TotalBytes: 100}, nil
		},
		Create: func(context.Context, string, Options) (Result, error) {
			createCalls++
			return Result{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := scheduler.RunDaily(context.Background())
	if err != nil {
		t.Fatalf("RunDaily() error = %v", err)
	}
	if !result.Skipped || createCalls != 0 {
		t.Fatalf("RunDaily() = %+v, create calls = %d, want disk-pressure skip", result, createCalls)
	}
}

func TestScheduledBackupRecreatesMissingBackupDirectory(t *testing.T) {
	for _, run := range []struct {
		name string
		call func(*Scheduler) (ScheduleResult, error)
	}{
		{name: "daily", call: func(s *Scheduler) (ScheduleResult, error) { return s.RunDaily(context.Background()) }},
		{name: "hourly", call: func(s *Scheduler) (ScheduleResult, error) { return s.RunHourly(context.Background()) }},
	} {
		t.Run(run.name, func(t *testing.T) {
			backupDir := filepath.Join(t.TempDir(), "backups")
			scheduler, err := NewScheduler(ScheduledOptions{
				ProjectName: "countries",
				BackupDir:   backupDir,
				DiskUsage: func(string) (DiskUsage, error) {
					return DiskUsage{FreeBytes: 0, TotalBytes: 100}, nil
				},
			})
			if err != nil {
				t.Fatalf("NewScheduler() error = %v", err)
			}
			if err := os.RemoveAll(backupDir); err != nil {
				t.Fatalf("remove startup backup directory: %v", err)
			}
			if _, err := run.call(scheduler); err != nil {
				t.Fatalf("scheduled backup after directory removal: %v", err)
			}
			info, err := os.Stat(backupDir)
			if err != nil || !info.IsDir() {
				t.Fatalf("scheduled backup directory = %v, stat error = %v", info, err)
			}
		})
	}
}

func TestSchedulerSkipsWhenFreeSpaceIsBelowTwiceLatestBackup(t *testing.T) {
	root := createBackupTestRoot(t)
	source := makeBackupFixture(t, root, "config\n")
	backupDir := filepath.Join(root, "backups")
	latestPath := filepath.Join(backupDir, "countries_backup_2030-01-01.tar.gz")
	latest, err := Create(context.Background(), latestPath, source.options)
	if err != nil {
		t.Fatalf("Create(latest full backup) error = %v", err)
	}
	createCalls := 0
	scheduler, err := NewScheduler(ScheduledOptions{
		ProjectName: "countries",
		BackupDir:   backupDir,
		Backup:      source.options,
		DiskUsage: func(string) (DiskUsage, error) {
			return DiskUsage{FreeBytes: uint64(latest.Size*2 - 1), TotalBytes: uint64(latest.Size * 10)}, nil
		},
		Create: func(context.Context, string, Options) (Result, error) {
			createCalls++
			return Result{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := scheduler.RunDaily(context.Background())
	if err != nil {
		t.Fatalf("RunDaily() error = %v", err)
	}
	if !result.Skipped || !strings.Contains(result.SkipReason, "twice the latest backup") || createCalls != 0 {
		t.Fatalf("RunDaily() = %+v, create calls = %d, want free-space skip", result, createCalls)
	}
}

func TestRemoveAlternateIncrementalLeavesOneRollingSlot(t *testing.T) {
	root := t.TempDir()
	plain := filepath.Join(root, "countries-daily.tar.gz")
	encrypted := plain + ".enc"
	for _, path := range []string{plain, encrypted} {
		if err := os.WriteFile(path, []byte("archive placeholder"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := removeAlternateIncremental(plain); err != nil {
		t.Fatalf("removeAlternateIncremental(plain) error = %v", err)
	}
	if _, err := os.Stat(plain); err != nil {
		t.Fatalf("new plain incremental is missing: %v", err)
	}
	if _, err := os.Stat(encrypted); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old encrypted incremental still exists: %v", err)
	}
	if err := os.WriteFile(encrypted, []byte("new encrypted archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removeAlternateIncremental(encrypted); err != nil {
		t.Fatalf("removeAlternateIncremental(encrypted) error = %v", err)
	}
	if _, err := os.Stat(plain); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old plain incremental still exists: %v", err)
	}
	if _, err := os.Stat(encrypted); err != nil {
		t.Fatalf("new encrypted incremental is missing: %v", err)
	}
}

func TestScheduledBackupPasswordIsEncryptedInRestoredSecrets(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	encodedKey := base64.StdEncoding.EncodeToString(key)
	entries := map[string][]byte{
		"config/secrets.yml": []byte("server:\n  security:\n    encryption_key: " + encodedKey + "\n"),
	}
	if err := setScheduledBackupPassword(entries, "future-backup-password", "", ""); err != nil {
		t.Fatalf("setScheduledBackupPassword() error = %v", err)
	}
	if bytes.Contains(entries["config/secrets.yml"], []byte("future-backup-password")) {
		t.Fatal("restored secrets file contains the plaintext scheduled-backup password")
	}
	var document yaml.Node
	if err := yaml.Unmarshal(entries["config/secrets.yml"], &document); err != nil {
		t.Fatalf("parse restored secrets: %v", err)
	}
	stored := yamlNodeAtPath(document.Content[0], "server", "backup", "encryption_password")
	if stored == nil || stored.Kind != yaml.ScalarNode || !strings.HasPrefix(stored.Value, "enc:v1:") {
		t.Fatalf("stored scheduled-backup password = %#v, want enc:v1 ciphertext", stored)
	}
}

func TestRetentionDatePriorityAndSizeCap(t *testing.T) {
	root := createBackupTestRoot(t)
	backupDir := filepath.Join(root, "backups")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	scheduler, err := NewScheduler(ScheduledOptions{
		ProjectName: "countries",
		BackupDir:   backupDir,
		Retention: RetentionPolicy{
			MaxBackups: 1, KeepWeekly: 1, KeepMonthly: 1, KeepYearly: 1,
		},
		DiskUsage: func(string) (DiskUsage, error) {
			return DiskUsage{FreeBytes: 1 << 30, TotalBytes: 1 << 30}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, date := range []string{"2024-01-01", "2024-01-07", "2024-01-15", "2024-01-16"} {
		path := filepath.Join(backupDir, "countries_backup_"+date+".tar.gz")
		if err := os.WriteFile(path, []byte(date), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	deleted, err := scheduler.ApplyRetention(context.Background())
	if err != nil {
		t.Fatalf("ApplyRetention() error = %v", err)
	}
	if len(deleted) != 1 || filepath.Base(deleted[0]) != "countries_backup_2024-01-15.tar.gz" {
		t.Fatalf("retention deleted = %v, want only unmarked January 15 backup", deleted)
	}

	for index, date := range []string{"2025-02-01", "2025-02-02", "2025-02-03"} {
		path := filepath.Join(backupDir, "countries_backup_"+date+".tar.gz")
		if err := os.WriteFile(path, bytes.Repeat([]byte{byte('a' + index)}, 8), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	scheduler.options.Retention.MaxBackups = 10
	scheduler.options.Retention.KeepWeekly = 0
	scheduler.options.Retention.KeepMonthly = 0
	scheduler.options.Retention.KeepYearly = 0
	scheduler.options.Retention.MaxTotalSize = "16B"
	deleted, err = scheduler.ApplyRetention(context.Background())
	if err != nil {
		t.Fatalf("ApplyRetention(size cap) error = %v", err)
	}
	if !containsPath(deleted, filepath.Join(backupDir, "countries_backup_2025-02-01.tar.gz")) {
		t.Fatalf("size cap deleted = %v, want oldest February backup removed", deleted)
	}
}

func TestRetentionIgnoresUnrecognizedProjectArchives(t *testing.T) {
	root := createBackupTestRoot(t)
	backupDir := filepath.Join(root, "backups")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	scheduler, err := NewScheduler(ScheduledOptions{
		ProjectName: "countries",
		BackupDir:   backupDir,
		Retention:   RetentionPolicy{MaxBackups: 1},
		DiskUsage: func(string) (DiskUsage, error) {
			return DiskUsage{FreeBytes: 1 << 30, TotalBytes: 1 << 30}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	oldFull := filepath.Join(backupDir, "countries_backup_2024-01-01.tar.gz")
	newFull := filepath.Join(backupDir, "countries_backup_2024-01-02.tar.gz")
	unrecognized := filepath.Join(backupDir, "countries-export.tar.gz")
	for _, path := range []string{oldFull, newFull, unrecognized} {
		if err := os.WriteFile(path, []byte(filepath.Base(path)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	deleted, err := scheduler.ApplyRetention(context.Background())
	if err != nil {
		t.Fatalf("ApplyRetention() error = %v", err)
	}
	if !containsPath(deleted, oldFull) {
		t.Fatalf("retention deleted = %v, want oldest full backup removed", deleted)
	}
	if _, err := os.Stat(unrecognized); err != nil {
		t.Fatalf("unrecognized project archive was removed: %v", err)
	}
}

type tarFixture struct {
	name     string
	content  []byte
	typeFlag byte
	linkName string
}

func makeTarArchive(t *testing.T, fixtures []tarFixture) ([]byte, error) {
	t.Helper()
	var raw bytes.Buffer
	gz := gzip.NewWriter(&raw)
	tarWriter := tar.NewWriter(gz)
	for _, fixture := range fixtures {
		header := &tar.Header{Name: fixture.name, Mode: 0o600, Typeflag: tar.TypeReg, Size: int64(len(fixture.content))}
		if fixture.typeFlag != 0 {
			header.Typeflag = fixture.typeFlag
			header.Linkname = fixture.linkName
			header.Size = 0
		}
		if err := tarWriter.WriteHeader(header); err != nil {
			return nil, err
		}
		if fixture.typeFlag == 0 {
			if _, err := tarWriter.Write(fixture.content); err != nil {
				return nil, err
			}
		}
	}
	if err := tarWriter.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return raw.Bytes(), nil
}

type backupFixture struct {
	options Options
}

func makeBackupFixture(t *testing.T, root, serverConfig string) backupFixture {
	t.Helper()
	configDir := filepath.Join(root, "config")
	dataDir := filepath.Join(root, "data")
	cacheDir := filepath.Join(root, "cache")
	databasePath := filepath.Join(dataDir, "db", "server.db")
	if err := os.MkdirAll(filepath.Join(cacheDir, "tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(databasePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "server.yml"), []byte(serverConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", databasePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE fixture (value TEXT NOT NULL)"); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO fixture(value) VALUES ('ok')"); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE app_secrets(name TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TEXT NOT NULL)`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO app_secrets(name,value,updated_at) VALUES ('encryption_key_previous','ciphertext','2029-12-02T00:00:00Z'),('encryption_key_previous_until','2030-01-01T00:00:00Z','2029-12-02T00:00:00Z'),('installation_secret_previous_until','2030-01-01T00:00:00Z','2029-12-02T00:00:00Z')`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return backupFixture{options: Options{
		ConfigDir: configDir, DataDir: dataDir, CacheDir: cacheDir, DatabasePath: databasePath,
		AppVersion: "1.2.3", CreatedBy: "test operator",
	}}
}

func createBackupTestRoot(t *testing.T) string {
	t.Helper()
	root, err := paths.CreateTempDir("countries")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("remove test workspace: %v", err)
		}
	})
	return root
}

func TestPlatformDiskUsage(t *testing.T) {
	usage, err := platformDiskUsage(t.TempDir())
	if err != nil {
		t.Fatalf("platformDiskUsage(temp dir) error = %v", err)
	}
	if usage.TotalBytes == 0 || usage.FreeBytes > usage.TotalBytes {
		t.Fatalf("platformDiskUsage(temp dir) = %+v", usage)
	}
	if _, err := platformDiskUsage(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("platformDiskUsage(missing path) returned nil error")
	}
}

func TestCollectFilesEnforcesLimitsDuringCollection(t *testing.T) {
	root := createBackupTestRoot(t)
	filesDir := filepath.Join(root, "files")
	if err := os.MkdirAll(filesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"one.txt": "abc", "two.txt": "def"} {
		if err := os.WriteFile(filepath.Join(filesDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	roots := []inputRoot{{source: filesDir, archive: "data"}}
	if _, err := collectFiles(context.Background(), roots, Limits{MaxFiles: 10, MaxFileSize: 16, MaxExpandedSize: 4}); err == nil || !strings.Contains(err.Error(), "maximum expanded size") {
		t.Fatalf("collectFiles() aggregate size error = %v", err)
	}
	if _, err := collectFiles(context.Background(), roots, Limits{MaxFiles: 1, MaxFileSize: 16, MaxExpandedSize: 16}); err == nil || !strings.Contains(err.Error(), "maximum file count") {
		t.Fatalf("collectFiles() file count error = %v", err)
	}
}

func TestBackupAlwaysIncludesDataAssetsWithoutIncludeData(t *testing.T) {
	root := createBackupTestRoot(t)
	source := makeBackupFixture(t, root, "server: {}\n")
	assetDir := filepath.Join(source.options.DataDir, "assets")
	if err := os.MkdirAll(assetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assetDir, "brand.svg"), []byte("<svg/>\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(root, "backups", "assets.tar.gz")
	if _, err := Create(context.Background(), archive, source.options); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	payload, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := readArchive(context.Background(), payload, int64(len(payload)), normalizedLimits(Limits{}))
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	if got := string(entries["data/assets/brand.svg"]); got != "<svg/>\n" {
		t.Fatalf("archived data asset = %q", got)
	}
	source.options.IncludeData = true
	includeDataArchive := filepath.Join(root, "backups", "assets-with-data.tar.gz")
	if _, err := Create(context.Background(), includeDataArchive, source.options); err != nil {
		t.Fatalf("Create() with --include-data error = %v", err)
	}
}

func TestBackupIncludesOnlyNamedSecurityKeyFiles(t *testing.T) {
	root := createBackupTestRoot(t)
	source := makeBackupFixture(t, root, "server: {}\n")
	securityDir := filepath.Join(source.options.ConfigDir, "security")
	if err := os.MkdirAll(securityDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"pgp.pub.asc":      "public key\n",
		"pgp.priv.asc.enc": "encrypted private key\n",
		"keyservers.state": "published state\n",
		"unlisted.txt":     "must stay out\n",
	} {
		if err := os.WriteFile(filepath.Join(securityDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	archive := filepath.Join(root, "backups", "security.tar.gz")
	if _, err := Create(context.Background(), archive, source.options); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	payload, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := readArchive(context.Background(), payload, int64(len(payload)), normalizedLimits(Limits{}))
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	for _, name := range []string{"pgp.pub.asc", "pgp.priv.asc.enc", "keyservers.state"} {
		if _, ok := entries["config/security/"+name]; !ok {
			t.Errorf("archive is missing config/security/%s", name)
		}
	}
	if _, ok := entries["config/security/unlisted.txt"]; ok {
		t.Fatal("archive includes an unlisted file from config/security")
	}
}

func TestScrubOperatorAndScheduledBackupPasswords(t *testing.T) {
	input := []byte("server:\n  token: adm_this-is-not-a-real-token\nbackup:\n  encryption:\n    password: scheduled-secret\n")
	scrubbed, err := scrubOperatorToken(input)
	if err != nil {
		t.Fatalf("scrubOperatorToken() error = %v", err)
	}
	if bytes.Contains(scrubbed, []byte("adm_this-is-not-a-real-token")) || bytes.Contains(scrubbed, []byte("scheduled-secret")) {
		t.Fatalf("backup secrets remain in sanitized config: %s", scrubbed)
	}
	var values map[string]any
	if err := yaml.Unmarshal(scrubbed, &values); err != nil {
		t.Fatalf("decode sanitized config: %v", err)
	}
	server := values["server"].(map[string]any)
	backup := values["backup"].(map[string]any)
	encryption := backup["encryption"].(map[string]any)
	if server["token"] != "" || encryption["password"] != "" {
		t.Fatalf("sanitized config values = server token %v, backup password %v", server["token"], encryption["password"])
	}
}

func TestEncryptedBackupHeaderEnforcesArgon2idLimits(t *testing.T) {
	for _, test := range []struct {
		name    string
		memory  uint32
		passes  uint32
		workers uint32
		wantErr bool
	}{
		{name: "minimum", memory: 8 * 1024, passes: 1, workers: 1},
		{name: "writer maximum", memory: 64 * 1024, passes: 3, workers: 4},
		{name: "memory below minimum", memory: 8*1024 - 1, passes: 1, workers: 1, wantErr: true},
		{name: "memory above maximum", memory: 64*1024 + 1, passes: 1, workers: 1, wantErr: true},
		{name: "iterations above maximum", memory: 8 * 1024, passes: 4, workers: 1, wantErr: true},
		{name: "parallelism above maximum", memory: 8 * 1024, passes: 1, workers: 5, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			payload := make([]byte, backupHeaderFixedSize)
			copy(payload, []byte(encryptedMagic))
			binary.BigEndian.PutUint32(payload[21:25], test.memory)
			binary.BigEndian.PutUint32(payload[25:29], test.passes)
			binary.BigEndian.PutUint32(payload[29:33], test.workers)
			copy(payload[45:53], []byte("0123abcd"))
			_, err := parseEncryptedBackupHeader(payload)
			if (err != nil) != test.wantErr {
				t.Fatalf("parseEncryptedBackupHeader() error = %v, wantErr %t", err, test.wantErr)
			}
		})
	}
}

func TestBackupManifestMTimeUsesUnixSeconds(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "file.txt")
	if err := os.WriteFile(path, []byte("value"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantTime := time.Date(2026, 12, 24, 1, 2, 3, 456789000, time.UTC)
	if err := os.Chtimes(path, wantTime, wantTime); err != nil {
		t.Fatal(err)
	}
	files, err := collectFiles(context.Background(), []inputRoot{{source: path, archive: "config/file.txt"}}, Limits{})
	if err != nil {
		t.Fatalf("collectFiles() error = %v", err)
	}
	manifest := buildManifest(files, Options{SnapshotAt: wantTime, Type: "full"})
	if got := manifest.Files[0].MTime; got != wantTime.Unix() {
		t.Fatalf("manifest mtime = %d, want Unix seconds %d", got, wantTime.Unix())
	}
}

func TestBackupConnectionTLSFilesWithSameBasenameStayDistinct(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "server.yml"), []byte("server: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(root, "first", "ca.pem")
	second := filepath.Join(root, "second", "ca.pem")
	for path, content := range map[string]string{first: "first CA", second: "second CA"} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	inputs, err := backupInputs(Options{
		ConfigDir: configDir, DataDir: dataDir,
		TLSFiles: map[string]string{"connection-tls/db-ssl-ca": first, "connection-tls/cache-tls-ca": second},
	})
	if err != nil {
		t.Fatalf("backupInputs() error = %v", err)
	}
	files, err := collectFiles(context.Background(), inputs, Limits{})
	if err != nil {
		t.Fatalf("collectFiles() error = %v", err)
	}
	if string(files["connection-tls/db-ssl-ca"].content) != "first CA" || string(files["connection-tls/cache-tls-ca"].content) != "second CA" {
		t.Fatalf("archived TLS files = %#v", files)
	}
}

func TestRemoteRestoreSeedsOnlySQLiteSourceArchives(t *testing.T) {
	databaseEntry := map[string][]byte{"data/server.db": []byte("database")}
	for _, test := range []struct {
		name     string
		manifest Manifest
		want     bool
	}{
		{name: "sqlite source", manifest: Manifest{SourceDriver: "sqlite"}, want: true},
		{name: "normalized sqlite alias", manifest: Manifest{SourceDriver: "sqlite3"}, want: true},
		{name: "remote source", manifest: Manifest{SourceDriver: "postgres"}, want: false},
		{name: "legacy source with database content", manifest: Manifest{Contents: []string{"data/server.db"}}, want: true},
		{name: "legacy source without database content", manifest: Manifest{}, want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := shouldSeedRemoteDatabase(test.manifest, databaseEntry); got != test.want {
				t.Fatalf("shouldSeedRemoteDatabase() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestRestoreRemapsExternalTLSFilesAndConfiguration(t *testing.T) {
	configDir := filepath.Join(t.TempDir(), "config")
	entries := map[string][]byte{
		"config/server.yml": []byte("ssl:\n  cert: /original/cert.pem\n  key: /original/key.pem\n"),
		externalCertPath:    []byte("certificate"),
		externalKeyPath:     []byte("private key"),
	}
	deleted := []string{externalCertPath, "data/old.db"}
	external := map[string]string{"ssl.cert": "/original/cert.pem", "ssl.key": "/original/key.pem"}
	if err := remapExternalTLS(entries, &deleted, external, configDir); err != nil {
		t.Fatalf("remapExternalTLS() error = %v", err)
	}
	config := string(entries["config/server.yml"])
	for _, destination := range []string{
		filepath.Join(configDir, "ssl", "external-cert.pem"),
		filepath.Join(configDir, "ssl", "external-key.pem"),
	} {
		if !strings.Contains(config, destination) {
			t.Errorf("restored configuration does not reference %q: %s", destination, config)
		}
	}
	if string(entries["config/ssl/external-cert.pem"]) != "certificate" || string(entries["config/ssl/external-key.pem"]) != "private key" {
		t.Fatalf("remapped TLS file contents = %#v", entries)
	}
	if _, exists := entries[externalCertPath]; exists {
		t.Fatal("external certificate archive entry remains after remapping")
	}
	if len(deleted) != 2 || deleted[0] != "config/ssl/external-cert.pem" || deleted[1] != "data/old.db" {
		t.Fatalf("remapped deletion list = %#v", deleted)
	}
}

func TestBackupAndRestoreExternalTLSFiles(t *testing.T) {
	root := createBackupTestRoot(t)
	source := makeBackupFixture(t, root, "ssl:\n  cert: /outside/cert.pem\n  key: /outside/key.pem\n")
	certPath := filepath.Join(root, "external-cert.pem")
	keyPath := filepath.Join(root, "external-key.pem")
	if err := os.WriteFile(certPath, []byte("certificate"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, []byte("private key"), 0o600); err != nil {
		t.Fatal(err)
	}
	source.options.ExternalTLSFiles = map[string]string{"ssl.cert": certPath, "ssl.key": keyPath}
	archive := filepath.Join(root, "backups", "external-tls.tar.gz")
	if _, err := Create(context.Background(), archive, source.options); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	verified, err := Verify(context.Background(), archive, "", Limits{})
	if err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
	if verified.Manifest.ExternalTLSFiles["ssl.cert"] != certPath || verified.Manifest.ExternalTLSFiles["ssl.key"] != keyPath {
		t.Fatalf("manifest external TLS metadata = %#v", verified.Manifest.ExternalTLSFiles)
	}
	destination := filepath.Join(root, "restored")
	configDir := filepath.Join(destination, "config")
	dataDir := filepath.Join(destination, "data")
	if _, err := Restore(context.Background(), archive, "", RestoreOptions{ConfigDir: configDir, DataDir: dataDir}); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	for name, want := range map[string]string{"external-cert.pem": "certificate", "external-key.pem": "private key"} {
		content, err := os.ReadFile(filepath.Join(configDir, "ssl", name))
		if err != nil || string(content) != want {
			t.Errorf("restored external TLS file %s = %q, error = %v", name, content, err)
		}
	}
	config, err := os.ReadFile(filepath.Join(configDir, "server.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(config), filepath.Join(configDir, "ssl", "external-cert.pem")) || !strings.Contains(string(config), filepath.Join(configDir, "ssl", "external-key.pem")) {
		t.Fatalf("restored config does not reference restored external TLS files: %s", config)
	}
}
