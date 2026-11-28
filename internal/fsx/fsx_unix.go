//go:build !windows

package fsx

import "os"

// Restrict limits path to the current user. On Unix the mode bits given at
// creation (0600 for files, 0700 for directories) already do that.
func Restrict(path string) error { return nil }

// Replace atomically moves src over dst.
func Replace(src, dst string) error { return os.Rename(src, dst) }

// syncDir flushes a directory so a rename inside it survives a crash.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}
