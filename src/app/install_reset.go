package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/apimgr/countries/src/config"
	"github.com/apimgr/countries/src/database"
	"github.com/apimgr/countries/src/paths"
	"gopkg.in/yaml.v3"
)

const AppResetCutoff = config.CurrentResetCutoff

// AppReset is generated from the project SPEC.md opt-in.
const AppReset = true

// ResetOutdatedInstallation applies the reset cutoff as startup step zero.
func ResetOutdatedInstallation(configDir, dataDir, cacheDir, logDir, backupDir string) error {
	dataDirExplicit := strings.TrimSpace(dataDir) != "" || strings.TrimSpace(os.Getenv("DATA_DIR")) != ""
	if strings.TrimSpace(configDir) == "" {
		configDir = paths.GetConfigDir(projectName)
	}
	if strings.TrimSpace(dataDir) == "" {
		dataDir = paths.GetDataDir(projectName)
	}
	var err error
	if configDir, err = paths.SafeDirPath(configDir); err != nil {
		return fmt.Errorf("resolve configuration directory for reset: %w", err)
	}
	if dataDir, err = paths.SafeDirPath(dataDir); err != nil {
		return fmt.Errorf("resolve data directory for reset: %w", err)
	}
	configDir, err = filepath.Abs(configDir)
	if err != nil {
		return fmt.Errorf("resolve absolute configuration directory: %w", err)
	}
	dataDir, err = filepath.Abs(dataDir)
	if err != nil {
		return fmt.Errorf("resolve absolute data directory: %w", err)
	}
	settings := resetSettings{database: make(map[string]any), cache: make(map[string]any)}
	configInfo, configStatErr := os.Lstat(configDir)
	if configStatErr == nil && configInfo.Mode()&os.ModeSymlink == 0 {
		settings, err = readResetSettings(configDir)
		if err != nil {
			return fmt.Errorf("read reset settings: %w", err)
		}
	} else if configStatErr != nil && !os.IsNotExist(configStatErr) {
		return fmt.Errorf("inspect configuration directory for reset: %w", configStatErr)
	}
	if !dataDirExplicit && settings.dataDir != "" {
		dataDir, err = paths.SafeDirPath(strings.ReplaceAll(settings.dataDir, "{data_dir}", dataDir))
		if err != nil {
			return fmt.Errorf("resolve configured data directory for reset: %w", err)
		}
		dataDir, err = filepath.Abs(dataDir)
		if err != nil {
			return fmt.Errorf("resolve absolute configured data directory: %w", err)
		}
	}
	applyResetEnvironment(&settings)
	remoteOptions, remoteConfigured := resetDatabaseOptions(settings.database)
	cacheOptions, cachePrefix := resetCacheOptions(settings.cache, configDir)
	logDir = resetPath(firstResetPath(logDir, os.Getenv("LOG_DIR"), settings.logDir), paths.GetLogsDir(projectName), dataDir)
	backupDir = resetPath(firstResetPath(backupDir, os.Getenv("BACKUP_DIR"), settings.backupDir), paths.GetBackupDir(projectName), dataDir)
	cacheDir = resetPath(firstResetPath(cacheDir, os.Getenv("CACHE_DIR"), settings.cacheDir), paths.GetCacheDir(projectName), dataDir)

	databaseDir := paths.GetDatabaseDir(dataDir)
	databasePath := filepath.Join(databaseDir, "server.db")
	var remoteDB *sql.DB
	var databaseVersion string
	var databaseRecorded bool
	databaseExists := false
	if remoteConfigured {
		remoteOptions.DataDir = dataDir
		remoteOptions.SkipSchema = true
		remoteDB, err = database.OpenConfigured(remoteOptions)
		if err != nil {
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		databaseVersion, databaseRecorded, err = database.ReadSpecVersion(ctx, remoteDB)
		cancel()
		if errors.Is(err, database.ErrInvalidSpecVersion) {
			databaseVersion, databaseRecorded, err = "", false, nil
		}
		if err != nil {
			_ = database.Close(remoteDB)
			return nil
		}
		databaseExists = databaseRecorded
		if AppReset {
			tableCtx, tableCancel := context.WithTimeout(context.Background(), 30*time.Second)
			hasApplicationTables, tableErr := database.HasApplicationTables(tableCtx, remoteDB)
			tableCancel()
			if tableErr != nil {
				_ = database.Close(remoteDB)
				return nil
			}
			databaseExists = databaseExists || hasApplicationTables
		}
	} else {
		dataInfo, dataStatErr := os.Lstat(dataDir)
		databaseDirInfo, databaseDirStatErr := os.Lstat(databaseDir)
		databaseInfo, databaseStatErr := os.Lstat(databasePath)
		if dataStatErr != nil && !os.IsNotExist(dataStatErr) {
			return fmt.Errorf("inspect data directory for reset: %w", dataStatErr)
		}
		if databaseDirStatErr != nil && !os.IsNotExist(databaseDirStatErr) {
			return fmt.Errorf("inspect database directory for reset: %w", databaseDirStatErr)
		}
		if databaseStatErr != nil && !os.IsNotExist(databaseStatErr) {
			return fmt.Errorf("inspect database for reset: %w", databaseStatErr)
		}
		dataSafe := dataStatErr != nil || dataInfo.Mode()&os.ModeSymlink == 0
		databaseDirSafe := databaseDirStatErr != nil || databaseDirInfo.Mode()&os.ModeSymlink == 0
		databaseExists = databaseStatErr == nil || (dataStatErr == nil && !dataSafe) || (databaseDirStatErr == nil && !databaseDirSafe)
		if databaseStatErr == nil && databaseInfo.Mode()&os.ModeSymlink == 0 && dataSafe && databaseDirSafe {
			databaseVersion, databaseRecorded, err = database.ReadSQLiteSpecVersion(databasePath)
			if errors.Is(err, database.ErrInvalidSpecVersion) {
				databaseVersion, databaseRecorded, err = "", false, nil
			}
			if err != nil {
				return fmt.Errorf("read database spec version: %w", err)
			}
		}
	}

	configPath := filepath.Join(configDir, "server.yml")
	nodeVersion, nodeRecorded, err := readConfigSpecVersionNoFollow(configPath)
	if err != nil {
		if remoteDB != nil {
			_ = database.Close(remoteDB)
		}
		return err
	}
	configExists := resetConfigExists(configDir)
	databaseResetRequested := databaseExists && (!databaseRecorded || databaseVersion < AppResetCutoff)
	databaseReset := databaseResetRequested
	if !remoteConfigured && databaseReset && !isAppOwnedResetPath(databaseDir) {
		databaseReset = false
	}
	nodeReset := configExists && ((nodeRecorded && nodeVersion < AppResetCutoff) || (databaseExists && !nodeRecorded))
	if !AppReset {
		if databaseReset || nodeReset {
			log.Printf("WARN: installation spec version database=%s node=%s is older than required %s; app_reset is not set", resetVersion(databaseVersion, databaseRecorded), resetVersion(nodeVersion, nodeRecorded), AppResetCutoff)
		}
		if remoteDB != nil {
			if err := database.Close(remoteDB); err != nil {
				return fmt.Errorf("close database after installation reset check: %w", err)
			}
		}
		return nil
	}
	if !databaseReset && !nodeReset {
		if databaseResetRequested && !remoteConfigured && !isAppOwnedResetPath(databaseDir) {
			log.Printf("WARN: installation reset left configured paths outside the app-owned tree untouched: %s", databaseDir)
		}
		if remoteDB != nil {
			_ = database.Close(remoteDB)
		}
		return nil
	}

	if databaseReset {
		if err := database.ClearCacheKeyPrefix(context.Background(), cacheOptions, cachePrefix); err != nil {
			log.Printf("WARN: could not clear application cache during installation reset: %v", err)
		}
		if remoteDB == nil {
			localInfo, statErr := os.Lstat(databasePath)
			if statErr == nil && localInfo.Mode()&os.ModeSymlink == 0 {
				remoteDB, err = database.Open(databasePath)
				if err != nil {
					return fmt.Errorf("open local database for installation reset: %w", err)
				}
			}
		}
		if remoteDB != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			err = database.DropApplicationTables(ctx, remoteDB)
			cancel()
			if err != nil {
				_ = database.Close(remoteDB)
				return fmt.Errorf("drop application tables during installation reset: %w", err)
			}
		}
	}
	if remoteDB != nil {
		if err := database.Close(remoteDB); err != nil {
			return fmt.Errorf("close database after installation reset: %w", err)
		}
	}
	if databaseReset {
		if info, err := os.Lstat(databasePath); err == nil && info.Mode()&os.ModeSymlink != 0 {
			if err := os.Remove(databasePath); err != nil {
				return fmt.Errorf("remove database symlink during installation reset: %w", err)
			}
		}
	}
	if !nodeReset {
		log.Printf("WARN: installation spec version database=%s node=%s is older than required %s; app_reset is enabled", resetVersion(databaseVersion, databaseRecorded), resetVersion(nodeVersion, nodeRecorded), AppResetCutoff)
		return nil
	}

	if err := writeResetConnectionFiles(configDir, settings.database); err != nil {
		return fmt.Errorf("preserve database connection settings during installation reset: %w", err)
	}
	protected := []string{
		filepath.Join(configDir, "server.yml"), filepath.Join(configDir, "secrets.yml"),
		filepath.Join(configDir, "ssl"), filepath.Join(configDir, "tor"), filepath.Join(configDir, "i2p"),
		filepath.Join(dataDir, "tor"), filepath.Join(dataDir, "i2p"),
		filepath.Join(logDir, "audit.log"), filepath.Join(logDir, "audit.log.anchor"), filepath.Join(logDir, "audit"),
	}
	if !remoteConfigured {
		if databaseInfo, err := os.Lstat(databasePath); err == nil && databaseInfo.Mode().IsRegular() {
			protected = append(protected, databasePath)
		}
	}
	directories := []string{configDir}
	var untouched []string
	seenUntouched := make(map[string]struct{})
	for _, directory := range []string{dataDir, databaseDir, cacheDir, logDir, backupDir} {
		if !isAppOwnedResetPath(directory) {
			if _, exists := seenUntouched[directory]; !exists {
				untouched = append(untouched, directory)
				seenUntouched[directory] = struct{}{}
			}
			continue
		}
		directories = append(directories, directory)
	}
	if databaseResetRequested && !remoteConfigured && !isAppOwnedResetPath(databaseDir) {
		if _, exists := seenUntouched[databaseDir]; !exists {
			untouched = append(untouched, databaseDir)
		}
	}
	if len(untouched) > 0 {
		log.Printf("WARN: installation reset left configured paths outside the app-owned tree untouched: %s", strings.Join(untouched, ", "))
	}
	for _, directory := range directories {
		if err := clearResetDirectory(directory, protected); err != nil {
			return fmt.Errorf("clear reset directory %s: %w", directory, err)
		}
	}
	if err := os.Remove(filepath.Join(configDir, "server.d")); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove reset drop-in directory: %w", err)
	}
	if err := removeConfigSpecVersion(configPath); err != nil {
		return fmt.Errorf("remove temporary reset version marker: %w", err)
	}
	if err := config.RecordSpecVersion(configPath); err != nil {
		return fmt.Errorf("record specification version after reset: %w", err)
	}
	log.Printf("WARN: installation spec version database=%s node=%s is older than required %s; reset completed and application setup is required", resetVersion(databaseVersion, databaseRecorded), resetVersion(nodeVersion, nodeRecorded), AppResetCutoff)
	return nil
}

func isAppOwnedResetPath(path string) bool {
	absolute, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return false
	}
	tempRoots := projectTempRoots()
	for current := absolute; ; current = filepath.Dir(current) {
		if filepath.Base(current) == projectName && filepath.Base(filepath.Dir(current)) == "apimgr" {
			if _, temporary := tempRoots[current]; temporary {
				return false
			}
			return true
		}
		if current == filepath.Join("/config", projectName) || current == filepath.Join("/data", projectName) {
			return true
		}
		parent := filepath.Dir(current)
		if parent == current {
			return false
		}
	}
}

func projectTempRoots() map[string]struct{} {
	roots := make(map[string]struct{})
	addRoot := func(path string) {
		if absolute, err := filepath.Abs(filepath.Clean(path)); err == nil {
			roots[absolute] = struct{}{}
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		addRoot(filepath.Join(home, ".local", "tmp", "apimgr", projectName))
	}
	for _, base := range []string{os.Getenv("TMPDIR"), os.TempDir()} {
		if strings.TrimSpace(base) == "" {
			continue
		}
		addRoot(filepath.Join(base, "apimgr", projectName))
		absolute, err := filepath.Abs(filepath.Clean(base))
		if err != nil {
			continue
		}
		for current := absolute; ; current = filepath.Dir(current) {
			if filepath.Base(current) == projectName && filepath.Base(filepath.Dir(current)) == "apimgr" {
				addRoot(current)
			}
			parent := filepath.Dir(current)
			if parent == current {
				break
			}
		}
	}
	return roots
}

func firstResetPath(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func resetVersion(version string, recorded bool) string {
	if !recorded || version == "" {
		return "missing"
	}
	return version
}

func readConfigSpecVersionNoFollow(path string) (string, bool, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) || err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("inspect configuration version for reset: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", false, nil
	}
	return readConfigSpecVersion(path)
}

func applyResetEnvironment(settings *resetSettings) {
	if settings == nil {
		return
	}
	database := settings.database
	if database == nil {
		database = make(map[string]any)
	}
	hasDatabaseSetting := false
	for key := range database {
		if key != "cache" {
			hasDatabaseSetting = true
			break
		}
	}
	if !hasDatabaseSetting {
		for key, env := range map[string]string{"url": "DATABASE_URL", "driver": "DB_TYPE", "host": "DB_HOST", "port": "DB_PORT", "name": "DB_NAME", "user": "DB_USER", "password": "DB_PASSWORD", "token": "DB_TOKEN"} {
			if value, exists := os.LookupEnv(env); exists && value != "" {
				database[key] = value
			}
		}
	}
	cache, _ := database["cache"].(map[string]any)
	if cache == nil {
		cache = make(map[string]any)
	}
	if len(cache) == 0 {
		for key, env := range map[string]string{"url": "CACHE_URL", "type": "CACHE_TYPE", "host": "CACHE_HOST", "port": "CACHE_PORT", "db": "CACHE_DB", "user": "CACHE_USER", "password": "CACHE_PASSWORD"} {
			if value, exists := os.LookupEnv(env); exists && value != "" {
				cache[key] = value
			}
		}
	}
	if len(cache) > 0 {
		database["cache"] = cache
	}
	settings.database = database
	settings.cache = cache
}

func expandResetValue(value string) string {
	return os.Expand(value, func(name string) string {
		if key, fallback, found := strings.Cut(name, ":-"); found {
			if current := os.Getenv(key); current != "" {
				return current
			}
			return fallback
		}
		return os.Getenv(name)
	})
}

func writeResetConnectionFiles(configDir string, rawDatabase map[string]any) error {
	databaseSettings := filterResetDatabaseSettings(rawDatabase)
	cacheSettings, _ := databaseSettings["cache"].(map[string]any)
	delete(databaseSettings, "cache")
	secrets := map[string]any{}
	secretDatabase := map[string]any{}
	secretCache := map[string]any{}
	for _, key := range []string{"password", "token"} {
		if value, exists := databaseSettings[key]; exists {
			secretDatabase[key] = value
			delete(databaseSettings, key)
		}
	}
	if value, ok := databaseSettings["url"].(string); ok && urlHasResetCredential(value) {
		secretDatabase["url"] = value
		delete(databaseSettings, "url")
	}
	for _, key := range []string{"password"} {
		if value, exists := cacheSettings[key]; exists {
			secretCache[key] = value
			delete(cacheSettings, key)
		}
	}
	if value, ok := cacheSettings["url"].(string); ok && urlHasResetCredential(value) {
		secretCache["url"] = value
		delete(cacheSettings, "url")
	}
	if len(secretDatabase) > 0 {
		secrets["db"] = secretDatabase
	}
	if len(secretCache) > 0 {
		secretDB, _ := secrets["db"].(map[string]any)
		if secretDB == nil {
			secretDB = map[string]any{}
			secrets["db"] = secretDB
		}
		secretDB["cache"] = secretCache
	}
	main := map[string]any{}
	if len(databaseSettings) > 0 {
		main["db"] = databaseSettings
	}
	main["server"] = map[string]any{"spec_version": "0"}
	if err := writeResetYAML(filepath.Join(configDir, "secrets.yml"), secrets); err != nil {
		return err
	}
	return writeResetYAML(filepath.Join(configDir, "server.yml"), main)
}

func filterResetDatabaseSettings(raw map[string]any) map[string]any {
	result := make(map[string]any)
	for _, key := range []string{"driver", "url", "host", "port", "name", "user", "password", "token"} {
		if value, exists := raw[key]; exists {
			result[key] = value
		}
	}
	for _, section := range []string{"tls", "pool"} {
		values, _ := raw[section].(map[string]any)
		if len(values) == 0 {
			continue
		}
		filtered := make(map[string]any)
		allowed := []string{"mode", "ca", "cert", "key"}
		if section == "pool" {
			allowed = []string{"max_open", "max_idle", "max_lifetime", "max_idle_time"}
		}
		for _, key := range allowed {
			if value, exists := values[key]; exists {
				filtered[key] = value
			}
		}
		if len(filtered) > 0 {
			result[section] = filtered
		}
	}
	if cache, ok := raw["cache"].(map[string]any); ok {
		filtered := make(map[string]any)
		for _, key := range []string{"type", "url", "host", "port", "user", "password", "db", "pool_size", "timeout", "key_prefix"} {
			if value, exists := cache[key]; exists {
				filtered[key] = value
			}
		}
		if tls, ok := cache["tls"].(map[string]any); ok {
			filteredTLS := make(map[string]any)
			for _, key := range []string{"mode", "ca", "cert", "key"} {
				if value, exists := tls[key]; exists {
					filteredTLS[key] = value
				}
			}
			if len(filteredTLS) > 0 {
				filtered["tls"] = filteredTLS
			}
		}
		if len(filtered) > 0 {
			result["cache"] = filtered
		}
	}
	return result
}

func urlHasResetCredential(value string) bool {
	parsed, err := url.Parse(value)
	if err != nil {
		return false
	}
	if parsed.User != nil {
		_, hasPassword := parsed.User.Password()
		if hasPassword {
			return true
		}
	}
	for key, values := range parsed.Query() {
		switch strings.ToLower(key) {
		case "password", "pwd", "token", "authtoken", "auth_token", "jwt":
			for _, item := range values {
				if item != "" {
					return true
				}
			}
		}
	}
	return false
}

func writeResetYAML(path string, value map[string]any) error {
	data, err := yaml.Marshal(value)
	if err != nil {
		return err
	}
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(directory, ".reset-*.tmp")
	if err != nil {
		return err
	}
	temporaryPath := file.Name()
	defer os.Remove(temporaryPath)
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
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
	if err := os.Rename(temporaryPath, path); err != nil {
		return err
	}
	dir, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func removeConfigSpecVersion(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return errors.New("server.yml is not a regular file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil || len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return errors.New("server.yml is not a valid YAML mapping")
	}
	server := mappingConfigNode(document.Content[0], "server")
	if server != nil {
		for index := 0; index+1 < len(server.Content); index += 2 {
			if server.Content[index].Value == "spec_version" {
				server.Content = append(server.Content[:index], server.Content[index+2:]...)
				break
			}
		}
	}
	encoded, err := yaml.Marshal(&document)
	if err != nil {
		return err
	}
	return writeResetBytes(path, encoded)
}

func writeResetBytes(path string, data []byte) error {
	return writeResetYAMLBytes(path, data)
}

func writeResetYAMLBytes(path string, data []byte) error {
	directory := filepath.Dir(path)
	file, err := os.CreateTemp(directory, ".reset-*.tmp")
	if err != nil {
		return err
	}
	temporaryPath := file.Name()
	defer os.Remove(temporaryPath)
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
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
	if err := os.Rename(temporaryPath, path); err != nil {
		return err
	}
	dir, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func readConfigSpecVersion(path string) (string, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false, fmt.Errorf("read configuration spec version: %w", err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil || len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return "", false, nil
	}
	server := mappingConfigNode(document.Content[0], "server")
	version := mappingConfigNode(server, "spec_version")
	if version == nil || version.Kind != yaml.ScalarNode || version.Tag == "!!null" {
		return "", false, nil
	}
	value := strings.TrimSpace(version.Value)
	parsed, err := time.Parse("200601021504", value)
	if err != nil || parsed.Format("200601021504") != value {
		return "", false, nil
	}
	return value, true, nil
}

func mappingConfigNode(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for index := 0; index+1 < len(node.Content); index += 2 {
		if node.Content[index].Value == key {
			return node.Content[index+1]
		}
	}
	return nil
}

type resetSettings struct {
	database  map[string]any
	cache     map[string]any
	dataDir   string
	cacheDir  string
	logDir    string
	backupDir string
}

func readResetSettings(configDir string) (resetSettings, error) {
	settings := resetSettings{database: make(map[string]any), cache: make(map[string]any)}
	pathsToRead := []string{filepath.Join(configDir, "server.yml")}
	dropIns := filepath.Join(configDir, "server.d")
	if info, err := os.Lstat(dropIns); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
		entries, err := os.ReadDir(dropIns)
		if err != nil {
			return settings, err
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".yml") && !entry.IsDir() {
				pathsToRead = append(pathsToRead, filepath.Join(dropIns, entry.Name()))
			}
		}
	} else if err != nil && !os.IsNotExist(err) {
		return settings, err
	}
	pathsToRead = append(pathsToRead, filepath.Join(configDir, "secrets.yml"))
	merged := make(map[string]any)
	for _, path := range pathsToRead {
		info, err := os.Lstat(path)
		if os.IsNotExist(err) || (err == nil && info.Mode()&os.ModeSymlink != 0) {
			continue
		}
		if err != nil {
			return settings, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return settings, err
		}
		var values map[string]any
		if err := yaml.Unmarshal(data, &values); err != nil {
			return settings, fmt.Errorf("parse %s: %w", path, err)
		}
		mergeResetMap(merged, values)
	}
	if db, ok := merged["db"].(map[string]any); ok {
		settings.database = db
		if cache, ok := db["cache"].(map[string]any); ok {
			settings.cache = cache
		}
	}
	settings.dataDir = resetString(merged, "data", "dir")
	settings.cacheDir = resetString(merged, "cache", "dir")
	settings.logDir = resetString(merged, "logging", "dir")
	settings.backupDir = resetString(merged, "backup", "dir")
	return settings, nil
}

func mergeResetMap(destination, override map[string]any) {
	for key, value := range override {
		if nested, ok := value.(map[string]any); ok {
			current, exists := destination[key].(map[string]any)
			if !exists {
				current = make(map[string]any)
				destination[key] = current
			}
			mergeResetMap(current, nested)
			continue
		}
		destination[key] = value
	}
}

func resetString(root map[string]any, section, key string) string {
	values, _ := root[section].(map[string]any)
	value, _ := values[key].(string)
	return strings.TrimSpace(expandResetValue(value))
}

func resetDatabaseOptions(values map[string]any) (database.DatabaseOptions, bool) {
	readString := func(key string) string {
		value, _ := values[key].(string)
		return strings.TrimSpace(expandResetValue(value))
	}
	urlValue := readString("url")
	driver := readString("driver")
	host := readString("host")
	user := readString("user")
	password := readString("password")
	token := readString("token")
	name := readString("name")
	port, _ := strconv.Atoi(readString("port"))
	tls, _ := values["tls"].(map[string]any)
	readTLS := func(key string) string {
		value, _ := tls[key].(string)
		return strings.TrimSpace(expandResetValue(value))
	}
	hasSaved := urlValue != "" || driver != "" || host != "" || name != "" || user != "" || port != 0
	if !hasSaved {
		urlValue = strings.TrimSpace(os.Getenv("DATABASE_URL"))
		driver = strings.TrimSpace(os.Getenv("DB_TYPE"))
		host = strings.TrimSpace(os.Getenv("DB_HOST"))
		user = strings.TrimSpace(os.Getenv("DB_USER"))
		password = os.Getenv("DB_PASSWORD")
		token = os.Getenv("DB_TOKEN")
		name = strings.TrimSpace(os.Getenv("DB_NAME"))
		port, _ = strconv.Atoi(strings.TrimSpace(os.Getenv("DB_PORT")))
	}
	if urlValue == "" && driver == "" && host == "" {
		return database.DatabaseOptions{}, false
	}
	if driver == "" {
		driver = "sqlite"
	}
	remote := !strings.EqualFold(driver, "sqlite") || strings.HasPrefix(strings.ToLower(urlValue), "libsql://") || strings.HasPrefix(strings.ToLower(urlValue), "http://") || strings.HasPrefix(strings.ToLower(urlValue), "https://") || strings.HasPrefix(strings.ToLower(urlValue), "postgres://") || strings.HasPrefix(strings.ToLower(urlValue), "postgresql://") || strings.HasPrefix(strings.ToLower(urlValue), "mysql://") || strings.HasPrefix(strings.ToLower(urlValue), "mariadb://") || strings.HasPrefix(strings.ToLower(urlValue), "sqlserver://") || strings.HasPrefix(strings.ToLower(urlValue), "mssql://")
	if !remote {
		return database.DatabaseOptions{}, false
	}
	return database.DatabaseOptions{
		Driver: driver, URL: urlValue, Host: host, Port: port, Name: name,
		Username: user, Password: password, Token: token, SSLMode: readTLS("mode"),
		SSLCa: readTLS("ca"), SSLCert: readTLS("cert"), SSLKey: readTLS("key"),
	}, true
}

func resetCacheOptions(values map[string]any, configDir string) (database.CacheOptions, string) {
	readString := func(key string) string {
		value, _ := values[key].(string)
		return os.Expand(strings.TrimSpace(value), os.Getenv)
	}
	cacheType := readString("type")
	urlValue := readString("url")
	host := readString("host")
	user := readString("user")
	password := readString("password")
	port, _ := strconv.Atoi(readString("port"))
	cacheDB, _ := strconv.Atoi(readString("db"))
	tls, _ := values["tls"].(map[string]any)
	readTLS := func(key string) string {
		value, _ := tls[key].(string)
		return os.Expand(strings.TrimSpace(value), os.Getenv)
	}
	tlsMode := strings.ToLower(readTLS("mode"))
	tlsEnabled := tlsMode != "" && tlsMode != "off"
	tlsSkipVerify := tlsMode == "require"
	if cacheType == "" && urlValue == "" && host == "" {
		cacheType = strings.TrimSpace(os.Getenv("CACHE_TYPE"))
		urlValue = strings.TrimSpace(os.Getenv("CACHE_URL"))
		host = strings.TrimSpace(os.Getenv("CACHE_HOST"))
		user = strings.TrimSpace(os.Getenv("CACHE_USER"))
		password = os.Getenv("CACHE_PASSWORD")
		port, _ = strconv.Atoi(strings.TrimSpace(os.Getenv("CACHE_PORT")))
		cacheDB, _ = strconv.Atoi(strings.TrimSpace(os.Getenv("CACHE_DB")))
	}
	if cacheType == "" {
		cacheType = "memory"
	}
	if port == 0 {
		port = 6379
	}
	if prefix := readString("key_prefix"); prefix != "" {
		return database.CacheOptions{Type: cacheType, URL: urlValue, Host: host, Port: port, Username: user, Password: password, Database: cacheDB, TLS: tlsEnabled, TLSSkipVerify: tlsSkipVerify, TLSCA: readTLS("ca"), TLSCert: readTLS("cert"), TLSKey: readTLS("key"), ConfigDir: configDir, PoolSize: 10}, prefix
	}
	return database.CacheOptions{Type: cacheType, URL: urlValue, Host: host, Port: port, Username: user, Password: password, Database: cacheDB, TLS: tlsEnabled, TLSSkipVerify: tlsSkipVerify, TLSCA: readTLS("ca"), TLSCert: readTLS("cert"), TLSKey: readTLS("key"), ConfigDir: configDir, PoolSize: 10}, projectName + ":"
}

func resetConfigExists(configDir string) bool {
	for _, path := range []string{filepath.Join(configDir, "server.yml"), filepath.Join(configDir, "secrets.yml")} {
		if _, err := os.Lstat(path); err == nil {
			return true
		}
	}
	directory := filepath.Join(configDir, "server.d")
	info, err := os.Lstat(directory)
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir()
}

func resetPath(configured, fallback, dataDir string) string {
	value := configured
	if value == "" {
		value = fallback
	}
	value = strings.ReplaceAll(value, "{data_dir}", dataDir)
	if !filepath.IsAbs(value) {
		value = filepath.Join(dataDir, value)
	}
	absolute, err := filepath.Abs(filepath.Clean(value))
	if err != nil {
		return filepath.Clean(value)
	}
	return absolute
}

func clearResetDirectory(directory string, protected []string) error {
	if strings.TrimSpace(directory) == "" {
		return errors.New("reset directory is empty")
	}
	absolute, err := filepath.Abs(filepath.Clean(directory))
	if err != nil {
		return err
	}
	info, err := os.Lstat(absolute)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return os.Remove(absolute)
	}
	if !info.IsDir() {
		return fmt.Errorf("expected a directory, found %s", info.Mode().Type())
	}
	return clearResetChildren(absolute, protected)
}

func clearResetChildren(directory string, protected []string) error {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(directory, entry.Name())
		info, err := os.Lstat(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if err := os.Remove(path); err != nil {
				return err
			}
			continue
		}
		if isProtectedResetPath(path, protected) {
			continue
		}
		if info.IsDir() {
			if err := clearResetChildren(path, protected); err != nil {
				return err
			}
			continue
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}

func isProtectedResetPath(path string, protected []string) bool {
	path, _ = filepath.Abs(filepath.Clean(path))
	for _, candidate := range protected {
		candidate, _ = filepath.Abs(filepath.Clean(candidate))
		if path == candidate || pathWithin(candidate, path) {
			return true
		}
	}
	return false
}

func pathWithin(base, candidate string) bool {
	relative, err := filepath.Rel(base, candidate)
	return err == nil && relative != "." && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}
