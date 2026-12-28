package updater

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type pendingUpdate struct {
	PreviousVersion  string `json:"previous_version"`
	AttemptedVersion string `json:"attempted_version"`
	Attempt          string `json:"attempt,omitempty"`
	InstallPath      string `json:"install_path"`
}

const updateAttemptEnv = "COUNTRIES_UPDATE_ATTEMPT"

// PendingUpdateAttempt validates the one-shot environment marker against the
// protected pending record before allowing a candidate to skip recovery.
func PendingUpdateAttempt(dataDir, currentPath, currentVersion string, recordUID int) (bool, string, error) {
	if os.Getenv(updateAttemptEnv) != currentVersion || currentVersion == "" {
		return false, "", nil
	}
	resolvedPath, err := resolveInstallPath(currentPath)
	if err != nil {
		return false, "", err
	}
	content, err := readRegularFile(resolvedPath+".update-pending.json", 4096, recordUID)
	if errors.Is(err, os.ErrNotExist) {
		return false, "", nil
	}
	if err != nil {
		return false, "", fmt.Errorf("read update attempt record: %w", err)
	}
	var pending pendingUpdate
	if err := json.Unmarshal(content, &pending); err != nil || pending.InstallPath != resolvedPath || pending.AttemptedVersion != currentVersion || pending.Attempt != currentVersion || pending.PreviousVersion == "" {
		return false, "", nil
	}
	return true, pending.PreviousVersion, nil
}

type UpdateAuditFunc func(event, result string, details map[string]any)

type RollbackInfo struct {
	PreviousVersion  string `json:"previous_version"`
	AttemptedVersion string `json:"attempted_version"`
	FailureStage     string `json:"failure_stage"`
	Reason           string `json:"reason"`
}

// RecoverPendingUpdate finalizes a ready update, returns true for the one
// candidate start, or restores the previous binary after a failed start.
func RecoverPendingUpdate(dataDir, currentPath, currentVersion string, recordUID, markerUID int, audit UpdateAuditFunc) (bool, bool, string, error) {
	return RecoverPendingUpdateAs(dataDir, currentPath, currentVersion, recordUID, markerUID, "", audit)
}

// RecoverPendingUpdateAs also assigns Windows service-owned rollback markers
// to serviceName so the restarted service can consume the notification once.
func RecoverPendingUpdateAs(dataDir, currentPath, currentVersion string, recordUID, markerUID int, serviceName string, audit UpdateAuditFunc) (bool, bool, string, error) {
	return RecoverPendingUpdateAfterFailure(dataDir, currentPath, currentVersion, recordUID, markerUID, serviceName, "readiness", "candidate did not reach readiness", audit)
}

// RecoverPendingUpdateAfterFailure records a specific safe failure stage and
// reason while applying the standard pending-update rollback lifecycle.
func RecoverPendingUpdateAfterFailure(dataDir, currentPath, currentVersion string, recordUID, markerUID int, serviceName, failureStage, reason string, audit UpdateAuditFunc) (bool, bool, string, error) {
	if strings.TrimSpace(failureStage) == "" || strings.TrimSpace(reason) == "" || strings.ContainsAny(failureStage+reason, "\x00\r\n") {
		return false, false, "", errors.New("update failure stage and reason are required")
	}
	currentPath, err := resolveInstallPath(currentPath)
	if err != nil {
		return false, false, "", err
	}
	pendingPath := currentPath + ".update-pending.json"
	content, err := readRegularFile(pendingPath, 4096, recordUID)
	if errors.Is(err, os.ErrNotExist) {
		return false, false, "", nil
	}
	if err != nil {
		return false, false, "", fmt.Errorf("read pending update record: %w", err)
	}
	var pending pendingUpdate
	if err := json.Unmarshal(content, &pending); err != nil || pending.InstallPath != currentPath || pending.AttemptedVersion == "" || pending.PreviousVersion == "" || pending.Attempt != "" && pending.Attempt != pending.AttemptedVersion {
		return false, false, "", errors.New("pending update record is invalid; refusing startup")
	}
	updateDir := filepath.Join(dataDir, "update")
	readyPath := filepath.Join(updateDir, pending.AttemptedVersion+".ready")
	ready, readyErr := readRegularFile(readyPath, 256, markerUID)
	if readyErr == nil && strings.TrimSpace(string(ready)) == pending.AttemptedVersion {
		if err := finalizePendingUpdate(dataDir, currentPath, pending); err != nil {
			return false, false, "", err
		}
		return false, false, pending.PreviousVersion, nil
	}
	attemptPath := filepath.Join(updateDir, pending.AttemptedVersion+".attempt")
	if currentVersion == pending.AttemptedVersion {
		attempt, err := readRegularFile(attemptPath, 256, markerUID)
		if err != nil && recordUID != markerUID {
			attempt, err = readRegularFile(attemptPath, 256, recordUID)
		}
		if err == nil && strings.TrimSpace(string(attempt)) == pending.AttemptedVersion {
			if err := consumeAttemptMarker(attemptPath); err != nil {
				return false, false, "", fmt.Errorf("consume update attempt marker: %w", err)
			}
			return true, false, pending.PreviousVersion, nil
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, false, "", fmt.Errorf("inspect update attempt marker: %w", err)
		}
	}
	if currentVersion != pending.AttemptedVersion && currentVersion != pending.PreviousVersion {
		return false, false, "", errors.New("running version does not match pending update record; refusing startup")
	}
	rollbackDetails := map[string]any{"previous_version": pending.PreviousVersion, "attempted_version": pending.AttemptedVersion, "failure_stage": failureStage, "reason": reason}
	if audit != nil {
		audit("update.rollback_started", "failure", rollbackDetails)
	}
	if err := rollbackPendingUpdate(dataDir, currentPath, pending); err != nil {
		rollbackDetails["failure_stage"] = "rollback"
		rollbackDetails["reason"] = "restore failed"
		if audit != nil {
			audit("update.rollback_failed", "failure", rollbackDetails)
		}
		if markerErr := writeRollbackMarker(dataDir, pending, markerUID, "rollback", "restore failed", serviceName); markerErr != nil {
			return false, false, pending.PreviousVersion, errors.Join(err, markerErr)
		}
		return false, false, pending.PreviousVersion, err
	}
	if audit != nil {
		audit("update.rolled_back", "success", rollbackDetails)
	}
	if err := writeRollbackMarker(dataDir, pending, markerUID, failureStage, reason, serviceName); err != nil {
		return false, false, pending.PreviousVersion, err
	}
	return false, true, pending.PreviousVersion, nil
}

// RecordUpdateRollbackFailure preserves the pending binary and records a
// failure that prevented rollback from safely reaching the binary replacement.
func RecordUpdateRollbackFailure(dataDir, currentPath string, recordUID, markerUID int, serviceName, failureStage, reason string, audit UpdateAuditFunc) error {
	if strings.TrimSpace(failureStage) == "" || strings.TrimSpace(reason) == "" || strings.ContainsAny(failureStage+reason, "\x00\r\n") {
		return errors.New("update failure stage and reason are required")
	}
	resolvedPath, err := resolveInstallPath(currentPath)
	if err != nil {
		return err
	}
	content, err := readRegularFile(resolvedPath+".update-pending.json", 4096, recordUID)
	if err != nil {
		return fmt.Errorf("read pending update record: %w", err)
	}
	var pending pendingUpdate
	if err := json.Unmarshal(content, &pending); err != nil || pending.InstallPath != resolvedPath || pending.AttemptedVersion == "" || pending.PreviousVersion == "" {
		return errors.New("pending update record is invalid; refusing rollback failure report")
	}
	details := map[string]any{"previous_version": pending.PreviousVersion, "attempted_version": pending.AttemptedVersion, "failure_stage": failureStage, "reason": reason}
	if audit != nil {
		audit("update.rollback_started", "failure", details)
		audit("update.rollback_failed", "failure", details)
	}
	if err := writeRollbackMarker(dataDir, pending, markerUID, failureStage, reason, serviceName); err != nil {
		return fmt.Errorf("write update rollback failure marker: %w", err)
	}
	return nil
}

// ConsumeWindowsAttempt consumes the service-writable one-shot handoff marker.
func ConsumeWindowsAttempt(dataDir, currentPath, currentVersion string) (bool, error) {
	return ConsumeWindowsAttemptAs(dataDir, currentPath, currentVersion, "")
}

// ConsumeWindowsAttemptAs validates and consumes the service-writable marker.
func ConsumeWindowsAttemptAs(dataDir, currentPath, currentVersion, serviceName string) (bool, error) {
	consumed, _, err := ConsumeServiceAttemptAs(dataDir, currentPath, currentVersion, -1, -1, serviceName)
	return consumed, err
}

// ConsumeServiceAttemptAs validates and atomically consumes the one-shot marker
// used when a service manager starts an update candidate.
func ConsumeServiceAttemptAs(dataDir, currentPath, currentVersion string, recordUID, markerUID int, serviceName string) (bool, string, error) {
	resolvedPath, err := resolveInstallPath(currentPath)
	if err != nil {
		return false, "", err
	}
	content, err := readRegularFile(resolvedPath+".update-pending.json", 4096, recordUID)
	if errors.Is(err, os.ErrNotExist) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	var pending pendingUpdate
	if err := json.Unmarshal(content, &pending); err != nil || pending.InstallPath != resolvedPath || pending.Attempt != currentVersion || pending.AttemptedVersion != currentVersion {
		return false, "", nil
	}
	attemptPath := filepath.Join(dataDir, "update", pending.AttemptedVersion+".attempt")
	if _, err := os.Lstat(attemptPath); errors.Is(err, os.ErrNotExist) {
		return false, "", nil
	} else if err != nil {
		return false, "", fmt.Errorf("inspect update attempt marker: %w", err)
	}
	if serviceName != "" {
		if err := verifyWindowsServiceFileOwner(attemptPath, serviceName); err != nil {
			return false, "", fmt.Errorf("verify update attempt marker owner: %w", err)
		}
	}
	attempt, err := readRegularFile(attemptPath, 256, markerUID)
	if err != nil || strings.TrimSpace(string(attempt)) != pending.AttemptedVersion {
		return false, "", nil
	}
	if err := consumeAttemptMarker(attemptPath); err != nil {
		return false, "", fmt.Errorf("consume update attempt marker: %w", err)
	}
	return true, pending.PreviousVersion, nil
}

func writeRollbackMarker(dataDir string, pending pendingUpdate, expectedUID int, failureStage, reason string, serviceNames ...string) error {
	info := RollbackInfo{PreviousVersion: pending.PreviousVersion, AttemptedVersion: pending.AttemptedVersion, FailureStage: failureStage, Reason: reason}
	content, err := json.Marshal(info)
	if err != nil {
		return err
	}
	path := filepath.Join(dataDir, "update", pending.AttemptedVersion+".rolled_back")
	if err := writePrivateAtomic(path, append(content, '\n')); err != nil {
		return fmt.Errorf("write update rollback notification marker: %w", err)
	}
	if expectedUID >= 0 {
		if err := os.Chown(path, expectedUID, -1); err != nil {
			_ = os.Remove(path)
			return fmt.Errorf("set update rollback marker owner: %w", err)
		}
	}
	if expectedUID < 0 && len(serviceNames) != 0 && serviceNames[0] != "" {
		if err := setWindowsServiceFileOwner(path, serviceNames[0]); err != nil {
			_ = os.Remove(path)
			return fmt.Errorf("set update rollback marker service owner: %w", err)
		}
	}
	return nil
}

// ReadRollbackMarker returns one unconsumed rollback notification marker.
func ReadRollbackMarker(dataDir string, expectedUID int, serviceNames ...string) (*RollbackInfo, string, error) {
	entries, err := os.ReadDir(filepath.Join(dataDir, "update"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".rolled_back") {
			continue
		}
		path := filepath.Join(dataDir, "update", entry.Name())
		if expectedUID < 0 && len(serviceNames) != 0 && serviceNames[0] != "" {
			if err := verifyWindowsServiceFileOwner(path, serviceNames[0]); err != nil {
				return nil, "", fmt.Errorf("verify Windows update rollback marker owner: %w", err)
			}
		}
		content, readErr := readRegularFile(path, 2048, expectedUID)
		if readErr != nil {
			return nil, "", readErr
		}
		var info RollbackInfo
		if err := json.Unmarshal(content, &info); err != nil || info.PreviousVersion == "" || info.AttemptedVersion == "" || info.FailureStage == "" || info.Reason == "" {
			return nil, "", errors.New("update rollback marker is invalid")
		}
		return &info, path, nil
	}
	return nil, "", nil
}

func preparePendingUpdate(currentPath, previousVersion, attemptedVersion string) (pendingUpdate, error) {
	currentPath, err := resolveInstallPath(currentPath)
	if err != nil {
		return pendingUpdate{}, err
	}
	if previousVersion == "" || attemptedVersion == "" || previousVersion == attemptedVersion && !isRollingVersion(attemptedVersion) {
		return pendingUpdate{}, errors.New("pending update versions are invalid")
	}
	pendingPath := currentPath + ".update-pending.json"
	if _, err := os.Lstat(pendingPath); err == nil {
		return pendingUpdate{}, errors.New("a previous update is still pending")
	} else if !errors.Is(err, os.ErrNotExist) {
		return pendingUpdate{}, fmt.Errorf("inspect previous pending update: %w", err)
	}
	previousPath := currentPath + ".previous"
	if _, err := os.Lstat(previousPath); err == nil {
		return pendingUpdate{}, errors.New("previous update binary already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return pendingUpdate{}, fmt.Errorf("inspect previous update binary: %w", err)
	}
	if err := copyRegularFile(currentPath, previousPath, -1); err != nil {
		return pendingUpdate{}, fmt.Errorf("preserve previous update binary: %w", err)
	}
	pending := pendingUpdate{PreviousVersion: previousVersion, AttemptedVersion: attemptedVersion, Attempt: attemptedVersion, InstallPath: currentPath}
	encoded, err := json.Marshal(pending)
	if err != nil {
		_ = os.Remove(previousPath)
		return pendingUpdate{}, err
	}
	if err := writePrivateAtomic(pendingPath, append(encoded, '\n')); err != nil {
		_ = os.Remove(previousPath)
		return pendingUpdate{}, fmt.Errorf("write pending update record: %w", err)
	}
	return pending, nil
}

func writeAttemptMarker(dataDir, version string, expectedUID int, serviceName string) error {
	if version == "" || strings.ContainsAny(version, "\\/\x00\r\n") {
		return errors.New("update attempt version is invalid")
	}
	path := filepath.Join(dataDir, "update", version+".attempt")
	directory, err := os.Lstat(filepath.Dir(path))
	if err != nil || !directory.IsDir() || directory.Mode()&os.ModeSymlink != 0 {
		return errors.New("update attempt directory is unsafe")
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.WriteString(version + "\n"); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	if expectedUID >= 0 {
		if err := os.Chown(path, expectedUID, -1); err != nil {
			_ = os.Remove(path)
			return fmt.Errorf("set update attempt marker owner: %w", err)
		}
	} else if serviceName != "" {
		if err := setWindowsServiceFileOwner(path, serviceName); err != nil {
			_ = os.Remove(path)
			return fmt.Errorf("set update attempt marker service owner: %w", err)
		}
	}
	return nil
}

// MarkUpdateReady records that the candidate bound its listener and passed the
// local readiness check before the 60-second update deadline.
func MarkUpdateReady(dataDir, version string) error {
	if version == "" || strings.ContainsAny(version, "\\/\x00\r\n") {
		return errors.New("update readiness version is invalid")
	}
	return writePrivateAtomic(filepath.Join(dataDir, "update", version+".ready"), []byte(version+"\n"))
}

// WaitForReadiness waits for the candidate's one-shot local readiness marker.
func WaitForReadiness(dataDir, version string, timeout time.Duration) (bool, error) {
	if version == "" || strings.ContainsAny(version, "\\/\x00\r\n") {
		return false, errors.New("update readiness version is invalid")
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	path := filepath.Join(dataDir, "update", version+".ready")
	for {
		marker, err := readRegularFile(path, 256, -1)
		if err == nil {
			return strings.TrimSpace(string(marker)) == version, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		select {
		case <-deadline.C:
			return false, nil
		case <-ticker.C:
		}
	}
}

// StartUpdateReadinessWatchdog exits the candidate if readiness is not marked.
func StartUpdateReadinessWatchdog(ctx context.Context, dataDir, version string) {
	if version == "" {
		return
	}
	go func() {
		timer := time.NewTimer(60 * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
			if !hasValidReadinessMarker(filepath.Join(dataDir, "update", version+".ready"), version) {
				os.Exit(1)
			}
		}
	}()
}

func hasValidReadinessMarker(path, version string) bool {
	marker, err := readRegularFile(path, 256, -1)
	return err == nil && strings.TrimSpace(string(marker)) == version
}

func finalizePendingUpdate(dataDir, currentPath string, pending pendingUpdate) error {
	if err := os.Remove(currentPath + ".previous"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove finalized previous binary: %w", err)
	}
	if err := os.Remove(currentPath + ".update-pending.json"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove finalized update record: %w", err)
	}
	for _, suffix := range []string{".ready", ".attempt", ".attempt.consumed"} {
		if err := removeUpdateMarker(filepath.Join(dataDir, "update", pending.AttemptedVersion+suffix)); err != nil {
			return err
		}
	}
	return nil
}

func rollbackPendingUpdate(dataDir, currentPath string, pending pendingUpdate) error {
	previousPath := currentPath + ".previous"
	if err := replaceBinary(currentPath, previousPath); err != nil {
		return fmt.Errorf("restore previous binary: %w", err)
	}
	if err := os.Remove(previousPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove restored previous binary: %w", err)
	}
	if err := os.Remove(currentPath + ".update-pending.json"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove rolled-back update record: %w", err)
	}
	updateDir := filepath.Join(dataDir, "update")
	for _, suffix := range []string{".attempt", ".attempt.consumed", ".ready"} {
		if err := removeUpdateMarker(filepath.Join(updateDir, pending.AttemptedVersion+suffix)); err != nil {
			return err
		}
	}
	return nil
}

func removeUpdateMarker(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove update marker: %w", err)
	}
	return nil
}

func readRegularFile(path string, maximum int64, expectedUID int) ([]byte, error) {
	file, err := openStagedFile(path, expectedUID)
	if err != nil {
		return nil, err
	}
	content, readErr := io.ReadAll(io.LimitReader(file, maximum+1))
	closeErr := file.Close()
	if readErr != nil || closeErr != nil {
		return nil, errors.Join(readErr, closeErr)
	}
	if int64(len(content)) > maximum {
		return nil, errors.New("update state file exceeds size limit")
	}
	return content, nil
}

func copyRegularFile(sourcePath, destinationPath string, expectedUID int) error {
	source, err := openStagedFile(sourcePath, expectedUID)
	if err != nil {
		return err
	}
	info, err := source.Stat()
	if err != nil {
		_ = source.Close()
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(destinationPath), ".countries-update-copy-*")
	if err != nil {
		_ = source.Close()
		return err
	}
	temporaryPath := temporary.Name()
	defer func() { _ = os.Remove(temporaryPath) }()
	if err := temporary.Chmod(info.Mode().Perm()); err != nil {
		_ = source.Close()
		_ = temporary.Close()
		return err
	}
	_, copyErr := io.Copy(temporary, source)
	sourceCloseErr := source.Close()
	syncErr := temporary.Sync()
	closeErr := temporary.Close()
	if copyErr != nil || sourceCloseErr != nil || syncErr != nil || closeErr != nil {
		return errors.Join(copyErr, sourceCloseErr, syncErr, closeErr)
	}
	if err := copyFileSecurity(sourcePath, temporaryPath); err != nil {
		return fmt.Errorf("preserve update binary ownership and access rules: %w", err)
	}
	return os.Rename(temporaryPath, destinationPath)
}
