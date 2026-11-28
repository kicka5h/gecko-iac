//go:build windows

package state

import "os"

// processAlive reports whether a process with this PID exists on this host.
// On Windows FindProcess opens the process and fails when it does not exist.
func processAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	_ = proc.Release()
	return true
}
