//go:build unix

package scheduler

import (
	"errors"
	"os"
	"syscall"
)

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	if err := process.Signal(syscall.Signal(0)); err != nil {
		return !errors.Is(err, syscall.ESRCH) && !errors.Is(err, os.ErrProcessDone)
	}
	return true
}
