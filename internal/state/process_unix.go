//go:build !windows

package state

import (
	"errors"
	"os"
	"syscall"
)

// processAlive reports whether a process with this PID exists on this host.
func processAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = proc.Signal(syscall.Signal(0))
	// EPERM means the process exists but belongs to another user.
	return err == nil || errors.Is(err, syscall.EPERM)
}
