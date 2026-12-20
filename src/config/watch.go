package config

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

const configWatchInterval = 5 * time.Second

// ConfigWatcher reloads the merged file configuration when a watched path changes.
type ConfigWatcher struct {
	mu         sync.Mutex
	configPath string
	paths      []string
	current    *Config
	snapshot   map[string][32]byte
	onReload   func(previous, next *Config, restartSettings []string)
	onReject   func(error)
}

// NewConfigWatcher creates a watcher for server.yml, server.d, secrets.yml and assets.
func NewConfigWatcher(configPath string, current *Config, onReload func(previous, next *Config, restartSettings []string), onReject ...func(error)) *ConfigWatcher {
	configDir := filepath.Dir(configPath)
	paths := []string{
		configPath,
		filepath.Join(configDir, "server.d"),
		filepath.Join(configDir, "secrets.yml"),
		filepath.Join(configDir, "assets"),
	}
	watcher := &ConfigWatcher{
		configPath: configPath,
		paths:      paths,
		current:    cloneConfig(current),
		snapshot:   watchedConfigSnapshot(paths),
		onReload:   onReload,
	}
	if len(onReject) > 0 {
		watcher.onReject = onReject[0]
	}
	return watcher
}

// Start polls watched paths until the context is canceled.
func (w *ConfigWatcher) Start(ctx context.Context) {
	if w == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(configWatchInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				w.Check()
			}
		}
	}()
}

// Check reloads the merged configuration if any watched file or directory changed.
func (w *ConfigWatcher) Check() {
	if err := w.check(false); err != nil {
		log.Printf("WARN: configuration reload rejected")
	}
}

func (w *ConfigWatcher) check(force bool) error {
	if w == nil {
		return fmt.Errorf("configuration watcher is nil")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	nextSnapshot := watchedConfigSnapshot(w.paths)
	if !force && reflect.DeepEqual(w.snapshot, nextSnapshot) {
		return nil
	}
	if err := validateConfigSources(w.configPath); err != nil {
		w.snapshot = nextSnapshot
		if w.onReject != nil {
			w.onReject(err)
		}
		return err
	}
	loaded, err := LoadConfigFromFile(w.configPath)
	if err != nil {
		w.snapshot = nextSnapshot
		if w.onReject != nil {
			w.onReject(err)
		}
		return err
	}
	w.snapshot = nextSnapshot
	previous := cloneConfig(w.current)
	restartSettings := restartRequiredChanges(previous, loaded)
	live := cloneConfig(loaded)
	preserveRestartRequired(live, previous)
	if len(restartSettings) > 0 {
		log.Printf("WARN: configuration changes require restart: %s", strings.Join(restartSettings, ", "))
	}
	if w.onReload != nil {
		w.onReload(previous, live, restartSettings)
	}
	w.current = cloneConfig(live)
	return nil
}

func validateConfigSources(configPath string) error {
	sources, discoveryIssues := readYAMLConfigSources(configPath)
	if len(discoveryIssues) > 0 {
		return discoveryIssues[0]
	}
	defaults := DefaultConfig()
	defaultNode, err := configYAMLNode(defaults)
	if err != nil {
		return fmt.Errorf("validate configuration defaults")
	}
	merged := cloneYAMLConfigNode(defaultNode)
	for _, source := range sources {
		if source.Err != nil {
			return fmt.Errorf("invalid YAML in %s", filepath.Base(source.Path))
		}
		if source.Node == nil {
			continue
		}
		candidate := cloneYAMLConfigNode(merged)
		issues := mergeYAMLConfigNodes(candidate, defaultNode, normalizeYAMLConfigSource(source.Node), source.Path)
		if len(issues) > 0 {
			return fmt.Errorf("invalid configuration key %s", issues[0].Key)
		}
		data, err := yaml.Marshal(candidate)
		if err != nil {
			return fmt.Errorf("validate configuration source %s", filepath.Base(source.Path))
		}
		if err := unmarshalConfigYAML(data, DefaultConfig()); err != nil {
			if key := configErrorPath(err); key != "" {
				return fmt.Errorf("invalid configuration key %s", key)
			}
			return fmt.Errorf("invalid configuration values in %s", filepath.Base(source.Path))
		}
		merged = candidate
	}
	return nil
}

func watchedConfigSnapshot(paths []string) map[string][32]byte {
	result := make(map[string][32]byte)
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil {
			result[path] = sha256.Sum256([]byte(err.Error()))
			continue
		}
		if !info.IsDir() {
			result[path] = watchedFileDigest(path)
			continue
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			result[path] = sha256.Sum256([]byte(err.Error()))
			continue
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		var names strings.Builder
		for _, entry := range entries {
			names.WriteString(entry.Name())
			names.WriteByte(0)
			child := filepath.Join(path, entry.Name())
			childInfo, err := os.Lstat(child)
			if err != nil || childInfo.IsDir() {
				continue
			}
			result[child] = watchedFileDigest(child)
		}
		result[path] = sha256.Sum256([]byte(names.String()))
	}
	return result
}

func watchedFileDigest(path string) [32]byte {
	info, err := os.Lstat(path)
	if err != nil {
		return sha256.Sum256([]byte(err.Error()))
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(path)
		if err != nil {
			return sha256.Sum256([]byte(err.Error()))
		}
		return sha256.Sum256([]byte(target))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return sha256.Sum256([]byte(err.Error()))
	}
	data = append(data, []byte(info.Mode().String())...)
	data = append(data, []byte(info.ModTime().UTC().Format(time.RFC3339Nano))...)
	return sha256.Sum256(data)
}

func cloneConfig(cfg *Config) *Config {
	if cfg == nil {
		return nil
	}
	node, err := configYAMLNode(cfg)
	if err != nil {
		copy := *cfg
		return &copy
	}
	data, err := yaml.Marshal(node)
	if err != nil {
		copy := *cfg
		return &copy
	}
	copy := DefaultConfig()
	if err := unmarshalConfigYAML(data, copy); err != nil {
		shallowCopy := *cfg
		return &shallowCopy
	}
	copy.ConfigDir = cfg.ConfigDir
	return copy
}

func restartRequiredChanges(previous, next *Config) []string {
	if previous == nil || next == nil {
		return nil
	}
	var changed []string
	add := func(path string, before, after any) {
		if !reflect.DeepEqual(before, after) {
			changed = append(changed, path)
		}
	}
	add("server.port", previous.Server.Port, next.Server.Port)
	add("server.address", previous.Server.Address, next.Server.Address)
	add("server.daemonize", previous.Server.Daemonize, next.Server.Daemonize)
	add("server.ssl", previous.Server.SSL, next.Server.SSL)
	add("server.database", previous.Server.Database, next.Server.Database)
	add("server.tor", previous.Server.Tor, next.Server.Tor)
	sort.Strings(changed)
	return changed
}

// ChangedConfigKeys returns changed YAML key paths without exposing values.
func ChangedConfigKeys(previous, next *Config) []string {
	if previous == nil || next == nil {
		return nil
	}
	var changed []string
	var walk func(reflect.Value, reflect.Value, string)
	walk = func(before, after reflect.Value, prefix string) {
		for before.IsValid() && before.Kind() == reflect.Pointer {
			if before.IsNil() || after.IsNil() {
				if !reflect.DeepEqual(valueInterface(before), valueInterface(after)) && prefix != "" {
					changed = append(changed, prefix)
				}
				return
			}
			before, after = before.Elem(), after.Elem()
		}
		if !before.IsValid() || !after.IsValid() || before.Type() != after.Type() {
			if prefix != "" && !reflect.DeepEqual(valueInterface(before), valueInterface(after)) {
				changed = append(changed, prefix)
			}
			return
		}
		if before.Kind() != reflect.Struct {
			if prefix != "" && !reflect.DeepEqual(valueInterface(before), valueInterface(after)) {
				changed = append(changed, prefix)
			}
			return
		}
		for index := 0; index < before.NumField(); index++ {
			field := before.Type().Field(index)
			if !field.IsExported() {
				continue
			}
			name := strings.Split(field.Tag.Get("yaml"), ",")[0]
			if name == "-" {
				switch field.Name {
				case "Token":
					name = "token"
				case "Branding":
					name = "branding"
				case "SEO":
					name = "seo"
				default:
					continue
				}
			}
			if name == "" {
				name = strings.ToLower(field.Name[:1]) + field.Name[1:]
			}
			path := name
			if prefix != "" {
				path = prefix + "." + name
			}
			walk(before.Field(index), after.Field(index), path)
		}
	}
	walk(reflect.ValueOf(previous), reflect.ValueOf(next), "")
	sort.Strings(changed)
	return changed
}

func valueInterface(value reflect.Value) any {
	if !value.IsValid() || !value.CanInterface() {
		return nil
	}
	return value.Interface()
}

// ReloadNow immediately reloads the merged configuration.
func (w *ConfigWatcher) ReloadNow() error {
	return w.check(true)
}

func preserveRestartRequired(destination, active *Config) {
	if destination == nil || active == nil {
		return
	}
	destination.Server.Port = active.Server.Port
	destination.Server.Address = active.Server.Address
	destination.Server.Daemonize = active.Server.Daemonize
	destination.Server.SSL = active.Server.SSL
	destination.Server.Database = active.Server.Database
	destination.Server.Tor = active.Server.Tor
}
