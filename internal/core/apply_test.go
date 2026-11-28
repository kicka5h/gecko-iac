package core

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func seed(backend *memBackend, resources ...*ResourceState) {
	st := &StackState{Resources: map[ResourceID]*ResourceState{}}
	for i, r := range resources {
		if r.CreatedAt.IsZero() {
			r.CreatedAt = time.Unix(int64(1000+i), 0)
		}
		if r.ExternalID == "" && r.Status != StatusFailed {
			r.ExternalID = r.Name
		}
		st.Resources[r.ID] = r
	}
	backend.state = st
}

func stateOf(typ, name string, inputs Inputs, deps ...ResourceID) *ResourceState {
	return &ResourceState{ID: ResourceID(typ + "::" + name), Type: ResourceType(typ), Name: name,
		Status: StatusRunning, Inputs: inputs, DependsOn: deps}
}

func TestOrphansAreDeletedDependentsFirst(t *testing.T) {
	// Only the pool is still declared. The VM and its disk were removed from
	// the configuration; the disk depends on the VM.
	e, p, backend := fixture(t, res("proxmox:pool", "ns", Inputs{"name": "prod"}))
	seed(backend,
		stateOf("proxmox:pool", "ns", Inputs{"name": "prod"}),
		stateOf("proxmox:vm", "api", Inputs{"x": 1}, "proxmox:pool::ns"),
		stateOf("proxmox:disk", "data", Inputs{"x": 1}, "proxmox:vm::api"),
	)
	ctx := context.Background()
	plan, err := e.Plan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Destroys != 2 {
		t.Fatalf("plan destroys %d, want 2", plan.Destroys)
	}
	result, err := e.Apply(ctx, plan, nil)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !reflect.DeepEqual(p.deleted, []string{"data", "api"}) {
		t.Errorf("deleted %v, want [data api]", p.deleted)
	}
	if len(backend.state.Resources) != 1 || backend.state.Resources["proxmox:pool::ns"] == nil {
		t.Errorf("state after apply: %v", backend.state.Resources)
	}
	if len(result.Succeeded) != 2 || len(result.Unchanged) != 1 {
		t.Errorf("succeeded=%v unchanged=%v", result.Succeeded, result.Unchanged)
	}

	// Nothing is left to destroy on the next plan.
	again, _ := e.Plan(ctx)
	if again.Destroys != 0 {
		t.Errorf("orphans planned again: %+v", again)
	}
}

func TestProtectedResourcesAreNotDestroyed(t *testing.T) {
	ctx := context.Background()

	// An orphan that was protected when it was applied.
	e, p, backend := fixture(t)
	db := stateOf("proxmox:vm", "db", Inputs{"x": 1})
	db.Protected = true
	seed(backend, db)
	plan, _ := e.Plan(ctx)
	if plan.Blocked != 1 || !plan.Diffs[0].Protected {
		t.Fatalf("plan does not flag the protected destroy: %+v", plan)
	}
	result, err := e.Apply(ctx, plan, nil)
	if err == nil || len(p.deleted) != 0 || backend.state.Resources["proxmox:vm::db"] == nil {
		t.Fatalf("protected orphan was destroyed (err=%v deleted=%v)", err, p.deleted)
	}
	if !strings.Contains(result.Failures[0].Err, "protected") {
		t.Errorf("failure does not explain protection: %s", result.Failures[0].Err)
	}

	// Forcing overrides protection.
	e.SetForce(true)
	plan, _ = e.Plan(ctx)
	if _, err := e.Apply(ctx, plan, nil); err != nil || len(p.deleted) != 1 {
		t.Fatalf("forced destroy: err=%v deleted=%v", err, p.deleted)
	}
}

func TestProtectedResourceIsNotReplacedUntilProtectionIsLifted(t *testing.T) {
	ctx := context.Background()
	protected := res("proxmox:vm", "db", Inputs{"replace": true, "size": 2})
	protected.Protected = true
	e, p, backend := fixture(t, protected)
	old := stateOf("proxmox:vm", "db", Inputs{"size": 1})
	old.Protected = true
	seed(backend, old)

	plan, _ := e.Plan(ctx)
	if plan.Blocked != 1 {
		t.Fatalf("replace of a protected resource not flagged: %+v", plan)
	}
	if _, err := e.Apply(ctx, plan, nil); err == nil || len(p.deleted) != 0 {
		t.Fatalf("protected resource replaced: err=%v deleted=%v", err, p.deleted)
	}

	// Same change, declared without protection: allowed.
	e2, p2, backend2 := fixture(t, res("proxmox:vm", "db", Inputs{"replace": true, "size": 2}))
	seed(backend2, old)
	plan, _ = e2.Plan(ctx)
	if _, err := e2.Apply(ctx, plan, nil); err != nil || len(p2.deleted) != 1 || p2.created["db"] == nil {
		t.Fatalf("unprotected replace: err=%v deleted=%v created=%v", err, p2.deleted, p2.created)
	}
	if backend2.state.Resources["proxmox:vm::db"].Protected {
		t.Error("protection flag not cleared in state")
	}
}

func TestProtectionFlagFollowsTheDeclarationWithoutOtherChanges(t *testing.T) {
	ctx := context.Background()
	declared := res("proxmox:vm", "db", Inputs{"size": 1})
	declared.Protected = true
	e, _, backend := fixture(t, declared)
	seed(backend, stateOf("proxmox:vm", "db", Inputs{"size": 1}))

	plan, _ := e.Plan(ctx)
	if plan.NoOps != 1 {
		t.Fatalf("expected a no-op plan, got %+v", plan)
	}
	if _, err := e.Apply(ctx, plan, nil); err != nil {
		t.Fatal(err)
	}
	if !backend.state.Resources["proxmox:vm::db"].Protected || backend.saved == 0 {
		t.Error("adding `!` did not reach state")
	}
}

func TestFailureIsReportedAndDependentsAreSkipped(t *testing.T) {
	ctx := context.Background()
	e, p, backend := fixture(t,
		res("proxmox:pool", "ns", Inputs{"name": "prod"}),
		res("proxmox:vm", "api", Inputs{"x": 1}, "proxmox:pool::ns"),
		res("proxmox:disk", "data", Inputs{"x": 1}, "proxmox:vm::api"),
		res("proxmox:vm", "other", Inputs{"x": 1}),
	)
	p.fail["ns"] = errors.New("quota exceeded")

	plan, _ := e.Plan(ctx)
	result, err := e.Apply(ctx, plan, nil)
	if err == nil {
		t.Fatal("Apply returned no error although a resource failed")
	}
	if len(result.Failures) != 1 || result.Failures[0].ID != "proxmox:pool::ns" || result.Failures[0].Err != "quota exceeded" {
		t.Errorf("Failures = %+v", result.Failures)
	}
	if len(result.Skipped) != 2 {
		t.Errorf("Skipped = %+v, want api and data", result.Skipped)
	}
	if p.created["api"] != nil || p.created["data"] != nil {
		t.Error("dependents of a failed resource were created")
	}
	if p.created["other"] == nil || len(result.Succeeded) != 1 {
		t.Errorf("unrelated resource should still be applied: succeeded=%v", result.Succeeded)
	}

	// The failed create is visible in state, and is planned as a create again.
	marker := backend.state.Resources["proxmox:pool::ns"]
	if marker == nil || marker.Status != StatusFailed || marker.Error != "quota exceeded" {
		t.Fatalf("failed create not recorded: %+v", marker)
	}
	delete(p.fail, "ns")
	plan, _ = e.Plan(ctx)
	if plan.Adds != 3 {
		t.Fatalf("after a failed create the next plan has %d adds, want 3 (%+v)", plan.Adds, plan)
	}
	if _, err := e.Apply(ctx, plan, nil); err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if got := backend.state.Resources["proxmox:pool::ns"]; got.Status != StatusRunning || got.Error != "" {
		t.Errorf("state after recovery: %+v", got)
	}
}

func TestUnchangedResourcesAreNotCountedAsApplied(t *testing.T) {
	ctx := context.Background()
	e, _, _ := fixture(t, res("proxmox:vm", "a", Inputs{"x": 1}))
	planAndApply(t, e)
	plan, _ := e.Plan(ctx)
	result, err := e.Apply(ctx, plan, nil)
	if err != nil || len(result.Succeeded) != 0 || len(result.Unchanged) != 1 {
		t.Errorf("second apply: succeeded=%v unchanged=%v err=%v", result.Succeeded, result.Unchanged, err)
	}
}

func TestReplaceThatFailsToCreateLeavesAnHonestState(t *testing.T) {
	ctx := context.Background()
	e, p, backend := fixture(t, res("proxmox:vm", "db", Inputs{"replace": true, "size": 2}))
	seed(backend, stateOf("proxmox:vm", "db", Inputs{"size": 1}))
	plan, _ := e.Plan(ctx)

	// Delete works, create fails.
	p.fail["db"] = nil
	failCreate := &failOnCreate{recProvider: p}
	e.stack.RegisterProvider(failCreate)

	result, err := e.Apply(ctx, plan, nil)
	if err == nil || len(result.Failures) != 1 {
		t.Fatalf("want one failure, got err=%v failures=%+v", err, result.Failures)
	}
	if !strings.Contains(result.Failures[0].Err, "old resource was deleted") {
		t.Errorf("failure does not say the old resource is gone: %s", result.Failures[0].Err)
	}
	got := backend.state.Resources["proxmox:vm::db"]
	if got == nil || got.Status != StatusFailed || got.ExternalID != "" {
		t.Errorf("state still claims the old resource exists: %+v", got)
	}
}

type failOnCreate struct{ *recProvider }

func (f *failOnCreate) Create(context.Context, ResourceArgs) (*ResourceState, error) {
	return nil, errors.New("no capacity")
}

// flakyBackend fails every Save after the first okSaves.
type flakyBackend struct {
	memBackend
	okSaves int
}

func (f *flakyBackend) Save(ctx context.Context, a, b string, st *StackState) error {
	if f.saved >= f.okSaves {
		return errors.New("disk full")
	}
	return f.memBackend.Save(ctx, a, b, st)
}

func TestApplyStopsWhenStateCannotBeSaved(t *testing.T) {
	stack := NewStack("proj", "main", "dev")
	p := newRecProvider()
	stack.RegisterProvider(p)
	for _, name := range []string{"a", "b", "c"} {
		stack.Resource(res("proxmox:vm", name, Inputs{"x": 1}))
	}
	backend := &flakyBackend{okSaves: 1}
	e := NewEngine(stack, backend)
	ctx := context.Background()

	plan, _ := e.Plan(ctx)
	result, err := e.Apply(ctx, plan, nil)
	if err == nil || result.StateError == "" {
		t.Fatalf("save failure not reported: err=%v result=%+v", err, result)
	}
	if !strings.Contains(err.Error(), "disk full") {
		t.Errorf("error hides the cause: %v", err)
	}
	// a saved, b applied but not saved, c never attempted.
	if len(p.created) != 2 {
		t.Errorf("created %d resources, want 2 (stop after the failed save)", len(p.created))
	}
	if len(result.Skipped) != 1 || result.Skipped[0].ID != "proxmox:vm::c" {
		t.Errorf("Skipped = %+v", result.Skipped)
	}
}

func TestCanceledApplyDoesNothingMore(t *testing.T) {
	e, p, _ := fixture(t, res("proxmox:vm", "a", Inputs{"x": 1}), res("proxmox:vm", "b", Inputs{"x": 1}))
	plan, _ := e.Plan(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result, err := e.Apply(ctx, plan, nil)
	if err == nil || !result.Canceled || len(p.created) != 0 || len(result.Skipped) != 2 {
		t.Errorf("canceled apply: err=%v canceled=%v created=%v skipped=%v", err, result.Canceled, p.created, result.Skipped)
	}
}

func TestPlanReportsEveryInvalidResource(t *testing.T) {
	e, p, _ := fixture(t,
		res("proxmox:vm", "a", Inputs{"x": 1}),
		res("proxmox:vm", "b", Inputs{"x": 1}),
		res("proxmox:vm", "c", Inputs{"x": 1}),
	)
	p.invalid = map[string]error{"a": errors.New("cores must be positive"), "c": errors.New("node is required")}
	_, err := e.Plan(context.Background())
	if err == nil || !strings.Contains(err.Error(), "cores must be positive") || !strings.Contains(err.Error(), "node is required") {
		t.Errorf("Plan error = %v", err)
	}
}

func TestPlanDestroyWorksFromState(t *testing.T) {
	ctx := context.Background()
	// The pool and the VM are declared; the disk's declaration was removed.
	e, _, backend := fixture(t,
		res("proxmox:pool", "ns", Inputs{}),
		res("proxmox:vm", "api", Inputs{}, "proxmox:pool::ns"),
		res("proxmox:vm", "never-applied", Inputs{}),
	)
	seed(backend,
		stateOf("proxmox:pool", "ns", Inputs{}),
		stateOf("proxmox:vm", "api", Inputs{}, "proxmox:pool::ns"),
		stateOf("proxmox:disk", "data", Inputs{}, "proxmox:vm::api"),
	)

	plan, err := e.PlanDestroy(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	var order []ResourceID
	for _, d := range plan.Diffs {
		order = append(order, d.ResourceID)
	}
	want := []ResourceID{"proxmox:disk::data", "proxmox:vm::api", "proxmox:pool::ns"}
	if !reflect.DeepEqual(order, want) {
		t.Errorf("destroy order %v, want %v", order, want)
	}

	// A target limits the plan.
	plan, _ = e.PlanDestroy(ctx, "data")
	if len(plan.Diffs) != 1 || plan.Diffs[0].ResourceID != "proxmox:disk::data" {
		t.Errorf("targeted destroy plan: %+v", plan.Diffs)
	}
}

func TestPlanDestroyKeepsProtectedResourcesAndWhatTheyNeed(t *testing.T) {
	ctx := context.Background()
	e, p, backend := fixture(t)
	db := stateOf("proxmox:vm", "db", Inputs{}, "proxmox:pool::ns")
	db.Protected = true
	seed(backend,
		stateOf("proxmox:pool", "ns", Inputs{}),
		db,
		stateOf("proxmox:vm", "web", Inputs{}, "proxmox:pool::ns"),
	)

	plan, _ := e.PlanDestroy(ctx, "")
	if len(plan.Diffs) != 1 || plan.Diffs[0].ResourceID != "proxmox:vm::web" {
		t.Fatalf("destroy plan should contain only web: %+v", plan.Diffs)
	}
	if len(plan.Kept) != 2 {
		t.Fatalf("Kept = %+v, want the protected VM and the pool it needs", plan.Kept)
	}
	if _, err := e.Apply(ctx, plan, nil); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !reflect.DeepEqual(p.deleted, []string{"web"}) || len(backend.state.Resources) != 2 {
		t.Errorf("deleted=%v remaining=%d", p.deleted, len(backend.state.Resources))
	}

	e.SetForce(true)
	plan, _ = e.PlanDestroy(ctx, "")
	if len(plan.Diffs) != 2 || len(plan.Kept) != 0 {
		t.Fatalf("forced destroy plan: %+v kept=%+v", plan.Diffs, plan.Kept)
	}
	if _, err := e.Apply(ctx, plan, nil); err != nil || len(backend.state.Resources) != 0 {
		t.Errorf("forced destroy: err=%v remaining=%v", err, backend.state.Resources)
	}
}

func TestFailedDeleteKeepsWhatItDependsOn(t *testing.T) {
	ctx := context.Background()
	e, p, backend := fixture(t)
	seed(backend,
		stateOf("proxmox:pool", "ns", Inputs{}),
		stateOf("proxmox:vm", "api", Inputs{}, "proxmox:pool::ns"),
	)
	p.fail["api"] = errors.New("vm is locked")

	plan, _ := e.PlanDestroy(ctx, "")
	result, err := e.Apply(ctx, plan, nil)
	if err == nil || len(result.Failures) != 1 || len(result.Skipped) != 1 {
		t.Fatalf("err=%v failures=%+v skipped=%+v", err, result.Failures, result.Skipped)
	}
	if len(p.deleted) != 0 {
		t.Errorf("the pool was deleted although the VM in it could not be: %v", p.deleted)
	}
}

func TestStalePlanIsRefused(t *testing.T) {
	ctx := context.Background()
	e, p, _ := fixture(t, res("proxmox:vm", "a", Inputs{"x": 1}))
	planAndApply(t, e) // state now has a lineage and a serial

	stale, _ := e.Plan(ctx)
	// Something else changes state after the plan was made.
	e.stack.Resource(res("proxmox:vm", "b", Inputs{"x": 1}))
	planAndApply(t, e)

	created := len(p.created)
	if _, err := e.Apply(ctx, stale, nil); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("stale plan applied: %v", err)
	}
	if len(p.created) != created {
		t.Error("provider was called for a stale plan")
	}
}

func TestPlanFilter(t *testing.T) {
	e, _, _ := fixture(t,
		res("proxmox:vm", "a", Inputs{"x": 1}),
		res("proxmox:vm", "b", Inputs{"x": 1}),
		res("proxmox:pool", "a-pool", Inputs{"x": 1}),
	)
	plan, _ := e.Plan(context.Background())
	if !plan.Filter("a") || len(plan.Diffs) != 1 || plan.Diffs[0].ResourceID != "proxmox:vm::a" || plan.Adds != 1 {
		t.Errorf("filter by name: %+v", plan)
	}
	plan, _ = e.Plan(context.Background())
	if !plan.Filter("proxmox:pool::a-pool") || len(plan.Diffs) != 1 {
		t.Errorf("filter by full ID: %+v", plan)
	}
	plan, _ = e.Plan(context.Background())
	if plan.Filter("nope") {
		t.Error("filter matched nothing but reported a match")
	}
}

func TestPlanMadeAgainstEmptyStateGoesStaleToo(t *testing.T) {
	ctx := context.Background()
	e, p, _ := fixture(t, res("proxmox:vm", "a", Inputs{"x": 1}))
	first, _ := e.Plan(ctx) // nothing in state yet
	planAndApply(t, e)

	if _, err := e.Apply(ctx, first, nil); err == nil {
		t.Fatal("a plan made before the first apply was accepted afterwards")
	}
	if len(p.created) != 1 {
		t.Errorf("resource created twice: %v", p.created)
	}
}
