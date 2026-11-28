// Package state provides state backend implementations for Gecko.
// The local backend stores state as JSON files in a directory chosen per
// project (see Open). Other backends satisfy core.StateBackend.
package state

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/gecko-iac/gecko/internal/core"
	"github.com/gecko-iac/gecko/internal/fsx"
)

// LocalBackend persists state to the local filesystem
type LocalBackend struct {
	baseDir string
}

// NewLocalBackend creates a state backend rooted at baseDir. The directory is
// created on first write, so read-only commands leave no trace on disk.
func NewLocalBackend(baseDir string) (*LocalBackend, error) {
	if baseDir == "" {
		return nil, fmt.Errorf("state directory is empty")
	}
	return &LocalBackend{baseDir: baseDir}, nil
}

func (b *LocalBackend) stateFile(stackName, workspace string) string {
	return filepath.Join(b.baseDir, fileName(stackName, workspace))
}

// checkNames validates both parts of a state key before they reach the
// filesystem.
func checkNames(stackName, workspace string) error {
	if err := ValidateName("stack", stackName); err != nil {
		return err
	}
	return ValidateName("workspace", workspace)
}

// Load reads state from disk
func (b *LocalBackend) Load(_ context.Context, stackName, workspace string) (*core.StackState, error) {
	if err := checkNames(stackName, workspace); err != nil {
		return nil, err
	}
	path := b.stateFile(stackName, workspace)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return &core.StackState{
			StackName: stackName,
			Workspace: workspace,
			Resources: make(map[core.ResourceID]*core.ResourceState),
		}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read state file %s: %w", path, err)
	}
	var state core.StackState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("state file %s is not valid JSON (%w).\n"+
			"  Restore it from a backup or repair it by hand; Gecko will not continue with state it cannot read", path, err)
	}
	if state.Resources == nil {
		state.Resources = make(map[core.ResourceID]*core.ResourceState)
	}
	return &state, nil
}

// Save writes state atomically to disk
func (b *LocalBackend) Save(_ context.Context, stackName, workspace string, state *core.StackState) error {
	if err := checkNames(stackName, workspace); err != nil {
		return err
	}
	state.UpdatedAt = time.Now()

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal state: %w", err)
	}

	if err := fsx.MkdirPrivate(b.baseDir); err != nil {
		return fmt.Errorf("failed to create state dir %s: %w", b.baseDir, err)
	}
	return writeAtomic(b.stateFile(stackName, workspace), data)
}

// writeAtomic replaces path with data so that a crash leaves either the old
// file or the new one, never a partial write, readable only by its owner.
func writeAtomic(path string, data []byte) error {
	if err := fsx.WriteFileAtomic(path, data); err != nil {
		return fmt.Errorf("failed to write state file %s: %w", path, err)
	}
	return nil
}

// Delete removes all state for a stack+workspace
func (b *LocalBackend) Delete(_ context.Context, stackName, workspace string) error {
	if err := checkNames(stackName, workspace); err != nil {
		return err
	}
	path := b.stateFile(stackName, workspace)
	err := os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// List returns all known stack+workspace pairs
func (b *LocalBackend) List(_ context.Context) ([]string, error) {
	entries, err := os.ReadDir(b.baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var result []string
	for _, e := range entries {
		if !e.IsDir() && filepath.Ext(e.Name()) == ".json" && filepath.Ext(e.Name()) != ".tmp" {
			result = append(result, e.Name()[:len(e.Name())-5]) // strip .json
		}
	}
	return result, nil
}

// GetResourceCount returns the number of managed resources
func (b *LocalBackend) GetResourceCount(ctx context.Context, stackName, workspace string) (int, error) {
	state, err := b.Load(ctx, stackName, workspace)
	if err != nil {
		return 0, err
	}
	return len(state.Resources), nil
}
