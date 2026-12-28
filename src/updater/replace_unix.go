//go:build !windows

package updater

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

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

func validateManualInstallTarget(path string, expectedUID int) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect installed executable: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("installed executable is not a regular file")
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || expectedUID < 0 || int(owner.Uid) != expectedUID || os.Geteuid() != expectedUID {
		return fmt.Errorf("installed executable is not owned by the effective user")
	}
	directory, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("inspect installed executable directory: %w", err)
	}
	directoryOwner, ok := directory.Sys().(*syscall.Stat_t)
	if !ok || int(directoryOwner.Uid) != expectedUID || directory.Mode().Perm()&0o200 == 0 {
		return fmt.Errorf("installed executable directory is not owner-writable by the effective user")
	}
	return nil
}

func CanApplyStaged() bool {
	return os.Geteuid() == 0
}

func EffectiveUID() int { return os.Geteuid() }

func consumeAttemptMarker(path string) error {
	consumedPath := path + ".consumed"
	if _, err := os.Lstat(consumedPath); err == nil {
		return fmt.Errorf("consumed update attempt marker already exists")
	} else if !os.IsNotExist(err) {
		return err
	}
	return os.Rename(path, consumedPath)
}

func setWindowsServiceFileOwner(string, string) error { return nil }

func verifyWindowsServiceFileOwner(string, string) error { return nil }

func replaceBinary(currentPath, newBinaryPath string) error {
	info, err := os.Stat(currentPath)
	if err != nil {
		return fmt.Errorf("inspect current binary: %w", err)
	}
	staged, err := os.Open(newBinaryPath)
	if err != nil {
		return fmt.Errorf("open replacement binary: %w", err)
	}
	temporary, err := os.CreateTemp(filepath.Dir(currentPath), ".countries-update-*")
	if err != nil {
		_ = staged.Close()
		return fmt.Errorf("create replacement binary: %w", err)
	}
	temporaryPath := temporary.Name()
	defer func() { _ = os.Remove(temporaryPath) }()
	if err := temporary.Chmod(info.Mode().Perm()); err != nil {
		_ = staged.Close()
		_ = temporary.Close()
		return fmt.Errorf("set replacement permissions: %w", err)
	}
	if _, err := io.Copy(temporary, staged); err != nil {
		_ = staged.Close()
		_ = temporary.Close()
		return fmt.Errorf("copy replacement binary: %w", err)
	}
	if err := staged.Close(); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("close replacement source: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("sync replacement binary: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close replacement binary: %w", err)
	}
	if err := os.Rename(temporaryPath, currentPath); err != nil {
		return fmt.Errorf("replace current binary: %w", err)
	}
	return nil
}

// RestartSelf replaces the running process with the updated executable.
func RestartSelf() error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable: %w", err)
	}
	return syscall.Exec(executable, os.Args, os.Environ())
}
