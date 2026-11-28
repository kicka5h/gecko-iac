package core

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// failingBackend returns an error from Load, as a corrupt or unreachable
// state store would.
type failingBackend struct{ *memBackend }

func (failingBackend) Load(context.Context, string, string) (*StackState, error) {
	return nil, errors.New("state file is not valid JSON")
}

func TestEngineStopsWhenStateCannotBeRead(t *testing.T) {
	stack := NewStack("proj", "main", "dev")
	e := NewEngine(stack, failingBackend{&memBackend{}})
	ctx := context.Background()

	if _, err := e.Plan(ctx); err == nil {
		t.Error("Plan continued with unreadable state")
	}
	if _, err := e.Apply(ctx, &PlanResult{}, nil); err == nil {
		t.Error("Apply continued with unreadable state")
	}
	if _, err := e.Refresh(ctx); err == nil {
		t.Error("Refresh continued with unreadable state")
	}
}

func TestEngineRejectsStateOwnedByAnotherProject(t *testing.T) {
	backend := &memBackend{state: &StackState{
		Project:   "customer-a",
		Resources: map[ResourceID]*ResourceState{"proxmox:vm::db": {ID: "proxmox:vm::db", Type: "proxmox:vm"}},
	}}
	e := NewEngine(NewStack("customer-b", "main", "dev"), backend)

	_, err := e.Plan(context.Background())
	if err == nil || !strings.Contains(err.Error(), "customer-a") {
		t.Fatalf("want ownership error naming customer-a, got %v", err)
	}
}

func TestEngineAcceptsUnstampedStateAndStampsOnSave(t *testing.T) {
	backend := &memBackend{state: &StackState{Resources: map[ResourceID]*ResourceState{}}}
	e := NewEngine(NewStack("proj", "main", "dev"), backend)
	ctx := context.Background()

	if _, err := e.Plan(ctx); err != nil {
		t.Fatalf("Plan on unstamped state: %v", err)
	}
	if err := e.saveState(ctx, backend.state); err != nil {
		t.Fatal(err)
	}
	if backend.state.Project != "proj" || backend.state.StackName != "main" || backend.state.Workspace != "dev" {
		t.Fatalf("state not stamped: %+v", backend.state)
	}
}

func TestStateGetsALineageOnceAndRejectsNewerFormats(t *testing.T) {
	backend := &memBackend{}
	e := NewEngine(NewStack("proj", "main", "dev"), backend)
	ctx := context.Background()

	st, err := e.loadState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.saveState(ctx, st); err != nil {
		t.Fatal(err)
	}
	first := backend.state.Lineage
	if first == "" || backend.state.FormatVersion != StateFormatVersion {
		t.Fatalf("state not stamped: %+v", backend.state)
	}
	if err := e.saveState(ctx, backend.state); err != nil {
		t.Fatal(err)
	}
	if backend.state.Lineage != first {
		t.Error("lineage changed on a later save")
	}

	backend.state.FormatVersion = StateFormatVersion + 1
	if _, err := e.Plan(ctx); err == nil || !strings.Contains(err.Error(), "newer Gecko") {
		t.Errorf("newer state format accepted: %v", err)
	}
}
