package core

import (
	"context"
	"errors"
	"testing"
)

// lockingBackend refuses a second lock, like a real backend, and counts
// lock traffic.
type lockingBackend struct {
	memBackend
	held    bool
	locks   int
	unlocks int
}

func (l *lockingBackend) Lock(context.Context, string, string) (string, error) {
	if l.held {
		return "", errors.New("state is locked")
	}
	l.held = true
	l.locks++
	return "id", nil
}

func (l *lockingBackend) Unlock(context.Context, string, string, string) error {
	l.held = false
	l.unlocks++
	return nil
}

func TestApplyAndRefreshTakeAndReleaseTheLock(t *testing.T) {
	stack := NewStack("proj", "main", "dev")
	stack.RegisterProvider(newRecProvider())
	stack.Resource(res("proxmox:vm", "a", Inputs{"x": 1}))
	backend := &lockingBackend{}
	e := NewEngine(stack, backend)
	ctx := context.Background()

	plan, err := e.Plan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if backend.locks != 0 {
		t.Error("Plan took the lock; planning must stay read-only")
	}
	if _, err := e.Apply(ctx, plan, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if backend.locks != 2 || backend.unlocks != 2 || backend.held {
		t.Errorf("locks=%d unlocks=%d held=%v, want 2/2/false", backend.locks, backend.unlocks, backend.held)
	}
}

func TestApplyFailsWhenStateIsLockedElsewhere(t *testing.T) {
	stack := NewStack("proj", "main", "dev")
	p := newRecProvider()
	stack.RegisterProvider(p)
	stack.Resource(res("proxmox:vm", "a", Inputs{"x": 1}))
	backend := &lockingBackend{held: true}
	e := NewEngine(stack, backend)

	plan, _ := e.Plan(context.Background())
	if _, err := e.Apply(context.Background(), plan, nil); err == nil {
		t.Fatal("Apply ran while another holder had the lock")
	}
	if len(p.created) != 0 {
		t.Error("provider was called without the lock")
	}
}

func TestCallerHeldLockSpansPlanAndApply(t *testing.T) {
	stack := NewStack("proj", "main", "dev")
	stack.RegisterProvider(newRecProvider())
	stack.Resource(res("proxmox:vm", "a", Inputs{"x": 1}))
	backend := &lockingBackend{}
	e := NewEngine(stack, backend)
	ctx := context.Background()

	release, err := e.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	plan, _ := e.Plan(ctx)
	if _, err := e.Apply(ctx, plan, nil); err != nil {
		t.Fatal(err)
	}
	if !backend.held || backend.locks != 1 {
		t.Errorf("lock dropped or retaken inside Apply: held=%v locks=%d", backend.held, backend.locks)
	}
	release()
	release() // releasing twice is harmless
	if backend.held || backend.unlocks != 1 {
		t.Errorf("after release: held=%v unlocks=%d", backend.held, backend.unlocks)
	}
}
