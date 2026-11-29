//go:build !unix && !windows

package scheduler

func processAlive(pid int) bool {
	return pid > 0
}
