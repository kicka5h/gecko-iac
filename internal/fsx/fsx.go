// Package fsx holds the few file operations whose correct form differs
// between operating systems: replacing a file atomically and restricting a
// file to the current user.
package fsx

import (
	"os"
	"path/filepath"
)

// WriteFileAtomic writes data to path so that a reader sees either the old
// content or the new, never a partial file, and restricts the result to the
// current user. The data is flushed to disk before it replaces the old file.
func WriteFileAtomic(path string, data []byte) (err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if err = tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err = tmp.Write(data); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = Restrict(tmpName); err != nil {
		return err
	}
	if err = Replace(tmpName, path); err != nil {
		return err
	}
	syncDir(dir)
	return nil
}

// MkdirPrivate creates dir (and parents) and restricts dir itself to the
// current user. Parents that already exist are left as they are.
func MkdirPrivate(dir string) error {
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return Restrict(dir)
}
