package overlay

import (
	"context"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base32"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"filippo.io/edwards25519"
	"github.com/apimgr/countries/src/paths"
	"golang.org/x/crypto/sha3"
)

type ControlError struct {
	Status  int
	Code    string
	Message string
	Details any
}

func (e *ControlError) Error() string { return e.Message }

type torMutationRequest struct {
	ctx   context.Context
	apply func() error
	done  chan error
}

type VanityProgress struct {
	State          string   `json:"state"`
	Prefix         string   `json:"prefix,omitempty"`
	Workers        int      `json:"workers,omitempty"`
	Attempts       uint64   `json:"attempts,omitempty"`
	Rate           float64  `json:"rate,omitempty"`
	ElapsedSeconds float64  `json:"elapsed_seconds,omitempty"`
	Candidates     []string `json:"candidates,omitempty"`
}

type vanitySearch struct {
	prefix   string
	workers  int
	started  time.Time
	cancel   context.CancelFunc
	done     chan struct{}
	wg       sync.WaitGroup
	attempts atomic.Uint64
}

func (m *Manager) ControlStatus() map[string]any {
	status := m.TorStatus()
	result := map[string]any{
		"running":             status.Running,
		"bootstrap_percent":   status.BootstrapPercent,
		"circuit_established": status.CircuitEstablished,
		"vanity":              m.VanityStatus(),
	}
	if status.Running {
		m.mu.RLock()
		if m.cmd != nil && m.cmd.Process != nil {
			result["pid"] = m.cmd.Process.Pid
		}
		m.mu.RUnlock()
	}
	if status.Running && status.Hostname != "" {
		result["onion_address"] = status.Hostname
	}
	return result
}

func (m *Manager) ValidateTor(ctx context.Context) (bool, []map[string]string, error) {
	if !m.opts.Config.Server.Tor.Enabled {
		return false, []map[string]string{{"field": "server.tor.enabled", "message": "Tor is disabled"}}, nil
	}
	path := resolveBinary(m.opts.Config.Server.Tor.Binary, "tor", []string{"/usr/bin/tor", "/usr/sbin/tor", "/usr/local/bin/tor", "/opt/homebrew/bin/tor"})
	if path == "" {
		return false, []map[string]string{{"field": "server.tor.binary", "message": "Tor executable was not found"}}, nil
	}
	torrc := filepath.Join(m.opts.ConfigDir, "tor", "torrc")
	if _, err := os.Stat(torrc); err != nil {
		return false, []map[string]string{{"field": "server.tor", "message": "Generated Tor configuration is unavailable"}}, nil
	}
	checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	output, err := exec.CommandContext(checkCtx, path, "--verify-config", "-f", torrc).CombinedOutput()
	if err == nil {
		return true, []map[string]string{}, nil
	}
	if checkCtx.Err() != nil {
		return false, nil, checkCtx.Err()
	}
	message := strings.TrimSpace(string(output))
	if message == "" {
		message = "Tor rejected the generated configuration"
	}
	return false, []map[string]string{{"field": "server.tor", "message": message}}, nil
}

func (m *Manager) RestartAndWait(ctx context.Context) (string, error) {
	previous := m.TorStatus()
	if !previous.Running {
		return "", errors.New("tor is not running")
	}
	previousPID := m.torPID()
	if err := m.RestartTor(ctx); err != nil {
		return "", err
	}
	address, err := m.waitRestarted(ctx, previousPID, "")
	if err != nil {
		return "", fmt.Errorf("tor did not return healthy; previous process state was %s: %w", previous.Status, err)
	}
	return address, nil
}

func (m *Manager) RegenerateTor(ctx context.Context) (string, string, error) {
	previous := m.TorStatus().Hostname
	if !m.TorStatus().Running {
		return "", "", errors.New("tor is not running")
	}
	previousPID := m.torPID()
	secret, public, address, err := newTorKey()
	if err != nil {
		return "", "", err
	}
	if err := m.mutateTor(ctx, func() error { return replaceSiteKeys(m.siteDir(), secret, public, address) }); err != nil {
		return "", "", err
	}
	actual, err := m.waitRestarted(ctx, previousPID, address)
	if err != nil {
		if restoreErr := m.rollbackPreviousKeys(); restoreErr != nil {
			return "", "", fmt.Errorf("tor address verification failed (%v), and prior keys could not be restored: %w", err, restoreErr)
		}
		return "", "", err
	}
	if err := m.removePreviousKeys(); err != nil {
		return "", "", err
	}
	return previous, actual, nil
}

func (m *Manager) mutateTor(ctx context.Context, apply func() error) error {
	request := torMutationRequest{ctx: ctx, apply: apply, done: make(chan error, 1)}
	select {
	case m.torMutations <- request:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-request.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) waitRestarted(ctx context.Context, previousPID int, expected string) (string, error) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		status := m.TorStatus()
		pid := m.torPID()
		if status.Running && status.Status == "healthy" && status.Hostname != "" && (previousPID == 0 || pid != previousPID) {
			if expected != "" && status.Hostname != expected {
				log.Printf("Tor hostname verification failed: published=%s expected=%s", status.Hostname, expected)
				return "", fmt.Errorf("tor published %s; expected %s", status.Hostname, expected)
			}
			return status.Hostname, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
		}
	}
}

func (m *Manager) torPID() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.cmd == nil || m.cmd.Process == nil {
		return 0
	}
	return m.cmd.Process.Pid
}

func (m *Manager) siteDir() string   { return filepath.Join(m.opts.DataDir, "tor", "site") }
func (m *Manager) vanityDir() string { return filepath.Join(m.opts.DataDir, "tor", "vanity") }

func (m *Manager) StartVanity(ctx context.Context, prefix string, workers int) (map[string]any, error) {
	if !m.TorStatus().Running {
		return nil, &ControlError{Status: 500, Code: "SERVER_ERROR", Message: "Tor is not running"}
	}
	if !validVanityPrefix(prefix) {
		return nil, &ControlError{Status: 400, Code: "VALIDATION_FAILED", Message: "prefix must contain 1 to 6 lowercase base32 characters"}
	}
	if workers == 0 {
		workers = runtime.NumCPU() - 1
		if workers < 1 {
			workers = 1
		}
	}
	if workers < 1 || workers > runtime.NumCPU() {
		return nil, &ControlError{Status: 400, Code: "VALIDATION_FAILED", Message: "workers is outside the supported range"}
	}
	m.mu.Lock()
	if m.vanity != nil {
		old := m.vanity.prefix
		m.mu.Unlock()
		return nil, &ControlError{Status: 409, Code: "CONFLICT", Message: "a vanity search is already running", Details: map[string]any{"prefix": old}}
	}
	jobCtx, cancel := context.WithCancel(context.Background())
	job := &vanitySearch{prefix: prefix, workers: workers, started: time.Now(), cancel: cancel, done: make(chan struct{})}
	m.vanity = job
	m.mu.Unlock()
	job.wg.Add(workers)
	for range workers {
		go m.runVanityWorker(jobCtx, job)
	}
	go func() { job.wg.Wait(); close(job.done) }()
	return map[string]any{"state": "running", "prefix": prefix, "workers": workers}, nil
}

func (m *Manager) runVanityWorker(ctx context.Context, job *vanitySearch) {
	defer job.wg.Done()
	for ctx.Err() == nil {
		secret, public, address, err := newTorKey()
		if err != nil {
			log.Printf("Tor vanity key generation failed: %v", err)
			m.finishVanity(job, "")
			return
		}
		job.attempts.Add(1)
		if strings.HasPrefix(address, job.prefix) {
			if err := m.writeCandidate(secret, public, address); err != nil {
				log.Printf("Tor vanity candidate write failed: %v", err)
				m.finishVanity(job, "")
				return
			}
			m.finishVanity(job, address)
			return
		}
	}
}

func (m *Manager) finishVanity(job *vanitySearch, candidate string) {
	job.cancel()
	m.mu.Lock()
	if m.vanity == job {
		if candidate != "" {
			elapsed := time.Since(job.started).Seconds()
			attempts := job.attempts.Load()
			m.vanityLast = &VanityProgress{State: "found", Prefix: job.prefix, Workers: job.workers, Attempts: attempts, Rate: float64(attempts) / elapsed, ElapsedSeconds: elapsed}
		}
		m.vanity = nil
	}
	m.mu.Unlock()
}

func (m *Manager) VanityStatus() VanityProgress {
	items := m.Candidates()
	m.mu.RLock()
	job, last := m.vanity, m.vanityLast
	m.mu.RUnlock()
	if job == nil {
		if last != nil {
			result := *last
			result.Candidates = items
			return result
		}
		if len(items) > 0 {
			return VanityProgress{State: "found", Candidates: items}
		}
		return VanityProgress{State: "idle"}
	}
	elapsed := time.Since(job.started).Seconds()
	attempts := job.attempts.Load()
	return VanityProgress{State: "running", Prefix: job.prefix, Workers: job.workers, Attempts: attempts, Rate: float64(attempts) / elapsed, ElapsedSeconds: elapsed, Candidates: items}
}

func (m *Manager) StopVanity(ctx context.Context) (map[string]any, error) {
	m.mu.Lock()
	job := m.vanity
	if job != nil {
		m.vanity = nil
		job.cancel()
	}
	m.mu.Unlock()
	if job != nil {
		select {
		case <-job.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return map[string]any{"stopped": job != nil, "candidates": m.Candidates()}, nil
}

func (m *Manager) Candidates() []string {
	entries, err := os.ReadDir(m.vanityDir())
	if err != nil {
		return []string{}
	}
	addresses := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() && validOnion(entry.Name()) {
			addresses = append(addresses, entry.Name())
		}
	}
	sort.Strings(addresses)
	return addresses
}

func (m *Manager) ApplyVanity(ctx context.Context, prefix string) (string, error) {
	candidates := m.Candidates()
	matches := make([]string, 0, len(candidates))
	for _, address := range candidates {
		if prefix == "" || strings.HasPrefix(address, prefix) {
			matches = append(matches, address)
		}
	}
	if len(matches) == 0 {
		return "", &ControlError{Status: 400, Code: "VALIDATION_FAILED", Message: "no vanity candidate matches the address", Details: map[string]any{"field": "address"}}
	}
	if len(matches) > 1 {
		return "", &ControlError{Status: 409, Code: "CONFLICT", Message: "address prefix matches multiple candidates", Details: map[string]any{"candidates": matches}}
	}
	address := matches[0]
	if !m.TorStatus().Running {
		return "", errors.New("tor is not running")
	}
	previousPID := m.torPID()
	if err := m.mutateTor(ctx, func() error { return m.installCandidate(filepath.Join(m.vanityDir(), address), address) }); err != nil {
		return "", err
	}
	actual, err := m.waitRestarted(ctx, previousPID, address)
	if err != nil {
		if restoreErr := m.rollbackPreviousKeys(); restoreErr != nil {
			return "", fmt.Errorf("tor address verification failed (%v), and prior keys could not be restored: %w", err, restoreErr)
		}
		return "", err
	}
	if err := m.removePreviousKeys(); err != nil {
		return "", err
	}
	if err := os.RemoveAll(filepath.Join(m.vanityDir(), address)); err != nil {
		return "", err
	}
	if len(m.Candidates()) == 0 {
		m.mu.Lock()
		m.vanityLast = nil
		m.mu.Unlock()
	}
	return actual, nil
}

func (m *Manager) ImportTorKeys(ctx context.Context, source string) (string, error) {
	secret, public, address, err := readTorKeyDirectory(source)
	if err != nil {
		return "", &ControlError{Status: 400, Code: "VALIDATION_FAILED", Message: "key directory is missing valid Tor v3 keys"}
	}
	if !m.TorStatus().Running {
		return "", errors.New("tor is not running")
	}
	previousPID := m.torPID()
	if err := m.mutateTor(ctx, func() error { return m.replaceSiteKeys(secret, public, address) }); err != nil {
		return "", err
	}
	actual, err := m.waitRestarted(ctx, previousPID, address)
	if err != nil {
		if restoreErr := m.rollbackPreviousKeys(); restoreErr != nil {
			return "", fmt.Errorf("tor address verification failed (%v), and prior keys could not be restored: %w", err, restoreErr)
		}
		return "", err
	}
	if err := m.removePreviousKeys(); err != nil {
		return "", err
	}
	return actual, nil
}

func (m *Manager) installCandidate(source, address string) error {
	secret, public, parsedAddress, err := readTorKeyDirectory(source)
	if err != nil || parsedAddress != address {
		return errors.New("vanity candidate keys are invalid")
	}
	return m.replaceSiteKeys(secret, public, address)
}

func (m *Manager) replaceSiteKeys(secret, public []byte, address string) error {
	return replaceSiteKeys(m.siteDir(), secret, public, address)
}

func (m *Manager) writeCandidate(secret, public []byte, address string) error {
	root := m.vanityDir()
	if err := paths.EnsurePrivateTree(root); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(root, ".candidate-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := writeTorKeyFiles(tmp, secret, public, address); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(root, address)); err != nil {
		return err
	}
	return nil
}

func validVanityPrefix(prefix string) bool {
	if len(prefix) < 1 || len(prefix) > 6 {
		return false
	}
	for _, c := range prefix {
		if !(c >= 'a' && c <= 'z' || c >= '2' && c <= '7') {
			return false
		}
	}
	return true
}

func newTorKey() ([]byte, []byte, string, error) {
	seed := make([]byte, 32)
	if _, err := rand.Read(seed); err != nil {
		return nil, nil, "", err
	}
	expanded := sha512.Sum512(seed)
	scalar, err := new(edwards25519.Scalar).SetBytesWithClamping(expanded[:32])
	if err != nil {
		return nil, nil, "", err
	}
	public := new(edwards25519.Point).ScalarBaseMult(scalar).Bytes()
	secret := append([]byte(nil), expanded[:]...)
	address := onionAddress(public)
	return secret, public, address, nil
}

func onionAddress(public []byte) string {
	version := byte(3)
	checksumInput := append([]byte(".onion checksum"), public...)
	checksumInput = append(checksumInput, version)
	hash := sha3.Sum256(checksumInput)
	encoded := append(append(append([]byte(nil), public...), hash[:2]...), version)
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(encoded)) + ".onion"
}

func writeTorKeyFiles(dir string, secret, public []byte, address string) error {
	files := map[string][]byte{
		"hs_ed25519_secret_key": append([]byte("== ed25519v1-secret: type0 ==\x00\x00\x00"), secret...),
		"hs_ed25519_public_key": append([]byte("== ed25519v1-public: type0 ==\x00\x00\x00"), public...),
		"hostname":              []byte(address + "\n"),
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			return err
		}
		if err := os.Chmod(filepath.Join(dir, name), 0o600); err != nil {
			return err
		}
	}
	return os.Chmod(dir, 0o700)
}

func readTorKeyDirectory(dir string) ([]byte, []byte, string, error) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, nil, "", errors.New("invalid key directory")
	}
	secretFile, err := readPrivateKeyFile(filepath.Join(dir, "hs_ed25519_secret_key"))
	if err != nil {
		return nil, nil, "", err
	}
	publicFile, err := readPrivateKeyFile(filepath.Join(dir, "hs_ed25519_public_key"))
	if err != nil {
		return nil, nil, "", err
	}
	secretHeader := []byte("== ed25519v1-secret: type0 ==\x00\x00\x00")
	publicHeader := []byte("== ed25519v1-public: type0 ==\x00\x00\x00")
	if len(secretFile) != len(secretHeader)+64 || string(secretFile[:len(secretHeader)]) != string(secretHeader) || len(publicFile) != len(publicHeader)+32 || string(publicFile[:len(publicHeader)]) != string(publicHeader) {
		return nil, nil, "", errors.New("malformed key files")
	}
	secret := secretFile[len(secretHeader):]
	public := publicFile[len(publicHeader):]
	scalar, err := new(edwards25519.Scalar).SetBytesWithClamping(secret[:32])
	if err != nil {
		return nil, nil, "", err
	}
	derived := new(edwards25519.Point).ScalarBaseMult(scalar).Bytes()
	if string(derived) != string(public) {
		return nil, nil, "", errors.New("key pair does not match")
	}
	hostname, err := os.ReadFile(filepath.Join(dir, "hostname"))
	if err != nil {
		return nil, nil, "", err
	}
	address := strings.TrimSpace(string(hostname))
	if !validOnion(address) || onionAddress(public) != address {
		return nil, nil, "", errors.New("hostname does not match key pair")
	}
	return append([]byte(nil), secret...), append([]byte(nil), public...), address, nil
}

func readPrivateKeyFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("invalid key file")
	}
	return os.ReadFile(path)
}

func replaceSiteKeys(site string, secret, public []byte, address string) error {
	parent := filepath.Dir(site)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".site-keys-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := writeTorKeyFiles(tmp, secret, public, address); err != nil {
		return err
	}
	backup := site + ".previous"
	if _, err := os.Lstat(backup); err == nil {
		return errors.New("previous Tor key backup already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(site, backup); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(tmp, site); err != nil {
		_ = os.Rename(backup, site)
		return err
	}
	return nil
}

func (m *Manager) removePreviousKeys() error {
	return os.RemoveAll(m.siteDir() + ".previous")
}

func (m *Manager) restorePreviousKeys(ctx context.Context) error {
	site := m.siteDir()
	backup := site + ".previous"
	if _, err := os.Lstat(backup); err != nil {
		return err
	}
	if err := os.RemoveAll(site); err != nil {
		return err
	}
	if err := os.Rename(backup, site); err != nil {
		return err
	}
	previousPID := m.torPID()
	if err := m.RestartTor(ctx); err != nil {
		return err
	}
	_, err := m.waitRestarted(ctx, previousPID, "")
	return err
}

func (m *Manager) rollbackPreviousKeys() error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	return m.restorePreviousKeys(ctx)
}
