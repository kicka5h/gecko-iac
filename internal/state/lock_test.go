package state

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gecko-iac/gecko/internal/core"
)

func TestLockExcludesASecondBackendOnTheSameDirectory(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	// Two backends model two gecko processes: they share nothing in memory.
	a, _ := NewLocalBackend(dir)
	b, _ := NewLocalBackend(dir)

	id, err := a.Lock(ctx, "main", "dev")
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}
	_, err = b.Lock(ctx, "main", "dev")
	var locked *ErrLocked
	if !errors.As(err, &locked) {
		t.Fatalf("second lock: want ErrLocked, got %v", err)
	}
	if locked.Info.PID != os.Getpid() || !strings.Contains(err.Error(), "gecko clutch unlock") {
		t.Errorf("error does not identify the holder or the way out: %v", err)
	}

	// Another workspace is a different lock.
	other, err := b.Lock(ctx, "main", "prod")
	if err != nil {
		t.Fatalf("lock on another workspace: %v", err)
	}
	_ = b.Unlock(ctx, "main", "prod", other)

	// Only the holder can release.
	if err := b.Unlock(ctx, "main", "dev", "gecko-not-mine"); err == nil {
		t.Error("lock released with the wrong ID")
	}
	if err := a.Unlock(ctx, "main", "dev", id); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if _, err := b.Lock(ctx, "main", "dev"); err != nil {
		t.Errorf("lock after release: %v", err)
	}
}

func TestOnlyOneOfManyConcurrentLockersWins(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b, _ := NewLocalBackend(dir)
			if _, err := b.Lock(ctx, "main", "dev"); err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d lockers won, want exactly 1", wins)
	}
}

func TestStaleLockFromDeadProcessIsRetaken(t *testing.T) {
	dir := t.TempDir()
	b, _ := NewLocalBackend(dir)
	host, _ := os.Hostname()

	// A PID far above any real limit stands in for a process that has exited.
	stale, _ := json.Marshal(LockInfo{ID: "gecko-dead", PID: 2147483600, Host: host, Acquired: time.Now().Add(-time.Hour)})
	if err := os.WriteFile(filepath.Join(dir, "main.dev.json.lock"), stale, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Lock(context.Background(), "main", "dev"); err != nil {
		t.Fatalf("stale lock was not retaken: %v", err)
	}

	// A lock from another host cannot be judged, so it holds.
	foreign, _ := json.Marshal(LockInfo{ID: "gecko-far", PID: 2147483600, Host: host + "-other", Acquired: time.Now()})
	if err := os.WriteFile(filepath.Join(dir, "main.prod.json.lock"), foreign, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Lock(context.Background(), "main", "prod"); err == nil {
		t.Error("lock held from another host was taken")
	}
}

func TestForceUnlock(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	a, _ := NewLocalBackend(dir)
	b, _ := NewLocalBackend(dir)

	if holder, err := b.ForceUnlock("main", "dev"); holder != nil || err != nil {
		t.Errorf("force-unlock with no lock: %v, %v", holder, err)
	}
	if _, err := a.Lock(ctx, "main", "dev"); err != nil {
		t.Fatal(err)
	}
	holder, err := b.ForceUnlock("main", "dev")
	if err != nil || holder == nil || holder.PID != os.Getpid() {
		t.Fatalf("ForceUnlock = %+v, %v", holder, err)
	}
	if _, err := b.Lock(ctx, "main", "dev"); err != nil {
		t.Errorf("lock after force-unlock: %v", err)
	}
}

func TestSaveLeavesNoTempFilesAndListIgnoresLocks(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	b, _ := NewLocalBackend(dir)
	if _, err := b.Lock(ctx, "main", "dev"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := b.Save(ctx, "main", "dev", &core.StackState{}); err != nil {
			t.Fatal(err)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.tmp*")); len(left) != 0 {
		t.Errorf("temp files left behind: %v", left)
	}
	names, err := b.List(ctx)
	if err != nil || len(names) != 1 || names[0] != "main.dev" {
		t.Errorf("List = %v, %v", names, err)
	}
	if _, err := b.Load(ctx, "main", "dev"); err != nil {
		t.Errorf("Load after saves: %v", err)
	}
}
