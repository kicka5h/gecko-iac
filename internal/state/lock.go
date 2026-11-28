package state

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gecko-iac/gecko/internal/fsx"
)

// LockInfo is what a lock file records about its holder.
type LockInfo struct {
	ID       string    `json:"id"`
	PID      int       `json:"pid"`
	Host     string    `json:"host"`
	Command  string    `json:"command"`
	Acquired time.Time `json:"acquired"`
}

// ErrLocked is returned when another process holds the state lock.
type ErrLocked struct {
	// Path says where the lock is: a lock file, or a description of a
	// remote store.
	Path string
	Info LockInfo
	// Detail is anything further the store said about the holder.
	Detail string
}

// ErrHolderUnknown is returned by stores that can lock but cannot report
// who holds the lock.
var ErrHolderUnknown = errors.New("this state store does not report who holds the lock")

// newLockInfo describes this process as a lock holder.
func newLockInfo() (LockInfo, error) {
	idBytes := make([]byte, 8)
	if _, err := rand.Read(idBytes); err != nil {
		return LockInfo{}, err
	}
	host, _ := os.Hostname()
	return LockInfo{
		ID:       "gecko-" + hex.EncodeToString(idBytes),
		PID:      os.Getpid(),
		Host:     host,
		Command:  strings.Join(os.Args[1:], " "),
		Acquired: time.Now().UTC(),
	}, nil
}

func (e *ErrLocked) Error() string {
	who := "another gecko process"
	if e.Info.PID != 0 {
		who = fmt.Sprintf("process %d on %s", e.Info.PID, e.Info.Host)
	}
	what := ""
	if e.Info.Command != "" {
		what = fmt.Sprintf(" (%s)", e.Info.Command)
	}
	age := ""
	if !e.Info.Acquired.IsZero() {
		age = fmt.Sprintf(", held for %s", time.Since(e.Info.Acquired).Round(time.Second))
	}
	detail := ""
	if e.Detail != "" {
		detail = "\n  " + e.Detail
	}
	return fmt.Sprintf(
		"state is locked by %s%s%s.\n"+
			"  Wait for it to finish. If that process is gone, release the lock with: gecko clutch unlock\n"+
			"  Lock: %s%s",
		who, what, age, e.Path, detail)
}

func (b *LocalBackend) lockFile(stackName, workspace string) string {
	return b.stateFile(stackName, workspace) + ".lock"
}

// Lock takes the state lock for a stack and workspace and returns its ID.
//
// The lock is a file created with O_EXCL, so it holds across processes: only
// one creator can win. A lock left behind by a process that no longer exists
// on this host is removed and retaken.
func (b *LocalBackend) Lock(_ context.Context, stackName, workspace string) (string, error) {
	if err := checkNames(stackName, workspace); err != nil {
		return "", err
	}
	if err := fsx.MkdirPrivate(b.baseDir); err != nil {
		return "", fmt.Errorf("failed to create state dir %s: %w", b.baseDir, err)
	}
	path := b.lockFile(stackName, workspace)

	info, err := newLockInfo()
	if err != nil {
		return "", err
	}
	host := info.Host
	data, err := json.Marshal(info)
	if err != nil {
		return "", err
	}

	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err == nil {
			_, werr := f.Write(data)
			cerr := f.Close()
			if werr == nil && cerr == nil {
				werr = fsx.Restrict(path)
			}
			if werr != nil || cerr != nil {
				_ = os.Remove(path)
				return "", fmt.Errorf("failed to write lock file %s: %w", path, errors.Join(werr, cerr))
			}
			return info.ID, nil
		}
		if !os.IsExist(err) {
			return "", fmt.Errorf("failed to create lock file %s: %w", path, err)
		}
		holder, readErr := readLock(path)
		if readErr == nil && holder.Host == host && holder.PID != 0 && !processAlive(holder.PID) {
			// The holder died without unlocking. Remove its lock and try once more.
			if rmErr := os.Remove(path); rmErr != nil && !os.IsNotExist(rmErr) {
				return "", fmt.Errorf("failed to remove stale lock %s: %w", path, rmErr)
			}
			continue
		}
		return "", &ErrLocked{Path: path, Info: holder}
	}
	holder, _ := readLock(path)
	return "", &ErrLocked{Path: path, Info: holder}
}

// Unlock releases a lock taken with Lock. It refuses to remove a lock that
// belongs to someone else.
func (b *LocalBackend) Unlock(_ context.Context, stackName, workspace, lockID string) error {
	if err := checkNames(stackName, workspace); err != nil {
		return err
	}
	path := b.lockFile(stackName, workspace)
	holder, err := readLock(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot read lock file %s: %w", path, err)
	}
	if holder.ID != lockID {
		return fmt.Errorf("cannot unlock: the lock at %s is held by %s, not by this process", path, holder.ID)
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// LockHolder returns who holds the lock, or nil when the state is unlocked.
func (b *LocalBackend) LockHolder(stackName, workspace string) (*LockInfo, error) {
	if err := checkNames(stackName, workspace); err != nil {
		return nil, err
	}
	info, err := readLock(b.lockFile(stackName, workspace))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &info, nil
}

// ForceUnlock removes the lock no matter who holds it and returns the holder
// it removed, or nil when there was no lock. Use it only when the holding
// process is known to be gone.
func (b *LocalBackend) ForceUnlock(stackName, workspace string) (*LockInfo, error) {
	holder, err := b.LockHolder(stackName, workspace)
	if err != nil {
		// An unreadable lock file still has to be removable.
		holder = &LockInfo{}
	} else if holder == nil {
		return nil, nil
	}
	if err := os.Remove(b.lockFile(stackName, workspace)); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return holder, nil
}

func readLock(path string) (LockInfo, error) {
	var info LockInfo
	data, err := os.ReadFile(path)
	if err != nil {
		return info, err
	}
	if err := json.Unmarshal(data, &info); err != nil {
		return info, fmt.Errorf("lock file %s is not valid: %w", filepath.Base(path), err)
	}
	return info, nil
}
