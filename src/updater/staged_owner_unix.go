//go:build !windows

package updater

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func verifyStagedOwner(info os.FileInfo, expectedUID int) error {
	if expectedUID < 0 {
		return nil
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != expectedUID {
		return fmt.Errorf("staged update file owner does not match service UID %d: %w", expectedUID, errors.New("owner mismatch"))
	}
	return nil
}
