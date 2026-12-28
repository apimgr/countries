//go:build windows

package updater

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

func CanApplyStaged() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

func EffectiveUID() int { return -1 }

func consumeAttemptMarker(path string) error {
	consumedPath := path + ".consumed"
	if _, err := os.Lstat(consumedPath); err == nil {
		return fmt.Errorf("consumed update attempt marker already exists")
	} else if !os.IsNotExist(err) {
		return err
	}
	source, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	destination, err := windows.UTF16PtrFromString(consumedPath)
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(source, destination, windows.MOVEFILE_WRITE_THROUGH); err != nil {
		return fmt.Errorf("atomically consume update attempt marker: %w", err)
	}
	return nil
}

func setWindowsServiceFileOwner(path, serviceName string) error {
	owner, _, _, err := windows.LookupSID("", `NT SERVICE\`+serviceName)
	if err != nil {
		return fmt.Errorf("resolve Windows service account: %w", err)
	}
	descriptor, err := windows.SecurityDescriptorFromString(fmt.Sprintf("D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;%s)", owner.String()))
	if err != nil {
		return fmt.Errorf("build Windows service marker ACL: %w", err)
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		return fmt.Errorf("read Windows service marker ACL: %w", err)
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		owner, nil, dacl, nil)
}

func verifyWindowsServiceFileOwner(path, serviceName string) (result error) {
	if serviceName == "" {
		return fmt.Errorf("Windows service name is required")
	}
	expectedOwner, _, _, err := windows.LookupSID("", `NT SERVICE\`+serviceName)
	if err != nil {
		return fmt.Errorf("resolve Windows service account: %w", err)
	}
	pathPointer, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return fmt.Errorf("encode Windows service marker path: %w", err)
	}
	handle, err := windows.CreateFile(pathPointer, windows.GENERIC_READ|windows.READ_CONTROL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return fmt.Errorf("open Windows service marker without following reparse points: %w", err)
	}
	defer func() {
		if closeErr := windows.CloseHandle(handle); closeErr != nil {
			result = errors.Join(result, fmt.Errorf("close Windows service marker: %w", closeErr))
		}
	}()
	var fileInfo windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &fileInfo); err != nil {
		return fmt.Errorf("inspect Windows service marker: %w", err)
	}
	if fileInfo.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || fileInfo.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return fmt.Errorf("Windows service marker is not a regular file")
	}
	security, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("inspect Windows service marker owner: %w", err)
	}
	owner, _, err := security.Owner()
	if err != nil {
		return fmt.Errorf("read Windows service marker owner: %w", err)
	}
	if owner == nil || !owner.Equals(expectedOwner) {
		return fmt.Errorf("Windows service marker owner does not match service account")
	}
	return nil
}

func resolveInstallPath(path string) (string, error) {
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolvedPath, err := filepath.EvalSymlinks(absolutePath)
	if err != nil {
		return "", fmt.Errorf("resolve installed executable: %w", err)
	}
	return resolvedPath, nil
}

func validateManualInstallTarget(path string, _ int) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect installed executable: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("installed executable is not a regular file")
	}
	tokenUser, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("inspect effective Windows account: %w", err)
	}
	for _, target := range []string{path, filepath.Dir(path)} {
		security, err := windows.GetNamedSecurityInfo(target, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
		if err != nil {
			return fmt.Errorf("inspect installed path ownership: %w", err)
		}
		owner, _, err := security.Owner()
		if err != nil || owner == nil || !owner.Equals(tokenUser.User.Sid) {
			return fmt.Errorf("installed path is not owned by the effective Windows account")
		}
	}
	probe, err := os.CreateTemp(filepath.Dir(path), ".countries-update-permission-*")
	if err != nil {
		return fmt.Errorf("installed executable directory is not writable by the effective Windows account: %w", err)
	}
	probePath := probe.Name()
	if err := probe.Close(); err != nil {
		_ = os.Remove(probePath)
		return fmt.Errorf("close installed directory permission check: %w", err)
	}
	if err := os.Remove(probePath); err != nil {
		return fmt.Errorf("remove installed directory permission check: %w", err)
	}
	return nil
}

func replaceBinary(currentPath, newBinaryPath string) error {
	backupFile, err := os.CreateTemp(filepath.Dir(currentPath), ".countries-replaced-*")
	if err != nil {
		return fmt.Errorf("reserve temporary path for previous executable: %w", err)
	}
	backupPath := backupFile.Name()
	if err := backupFile.Close(); err != nil {
		_ = os.Remove(backupPath)
		return fmt.Errorf("close temporary previous executable path: %w", err)
	}
	if err := os.Remove(backupPath); err != nil {
		return fmt.Errorf("release temporary previous executable path: %w", err)
	}
	if err := os.Rename(currentPath, backupPath); err != nil {
		return fmt.Errorf("move running binary aside: %w", err)
	}
	if err := os.Rename(newBinaryPath, currentPath); err != nil {
		_ = os.Rename(backupPath, currentPath)
		return fmt.Errorf("install updated binary: %w", err)
	}
	oldPath, err := windows.UTF16PtrFromString(backupPath)
	if err != nil {
		return fmt.Errorf("encode previous binary path: %w", err)
	}
	if err := windows.MoveFileEx(oldPath, nil, windows.MOVEFILE_DELAY_UNTIL_REBOOT); err != nil {
		failedFile, reserveErr := os.CreateTemp(filepath.Dir(currentPath), ".countries-update-failed-*")
		if reserveErr != nil {
			return fmt.Errorf("schedule previous binary cleanup: %w; reserve rollback path: %v", err, reserveErr)
		}
		failedPath := failedFile.Name()
		if closeErr := failedFile.Close(); closeErr != nil {
			_ = os.Remove(failedPath)
			return fmt.Errorf("schedule previous binary cleanup: %w; close rollback path: %v", err, closeErr)
		}
		if removeErr := os.Remove(failedPath); removeErr != nil {
			return fmt.Errorf("schedule previous binary cleanup: %w; release rollback path: %v", err, removeErr)
		}
		if moveErr := os.Rename(currentPath, failedPath); moveErr != nil {
			return fmt.Errorf("schedule previous binary cleanup: %w; move candidate aside: %v", err, moveErr)
		}
		if restoreErr := os.Rename(backupPath, currentPath); restoreErr != nil {
			_ = os.Rename(failedPath, currentPath)
			return fmt.Errorf("schedule previous binary cleanup: %w; restore original binary: %v", err, restoreErr)
		}
		if removeErr := os.Remove(failedPath); removeErr != nil {
			return fmt.Errorf("schedule previous binary cleanup: %w; remove failed candidate: %v", err, removeErr)
		}
		return fmt.Errorf("schedule previous binary cleanup: %w", err)
	}
	return nil
}

// RestartSelf starts the new executable and exits this process on Windows.
func RestartSelf() error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable: %w", err)
	}
	command := exec.Command(executable, os.Args[1:]...)
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	command.Stdin = os.Stdin
	if err := command.Start(); err != nil {
		return fmt.Errorf("start updated executable: %w", err)
	}
	time.Sleep(100 * time.Millisecond)
	os.Exit(0)
	return nil
}
