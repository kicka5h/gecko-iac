package core

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Apply executes the changes in a plan, in plan order.
//
// It returns a result even when it also returns an error, so callers can
// report what did and did not happen. The error is non-nil when any resource
// failed, when state could not be saved, or when the run was canceled.
func (e *Engine) Apply(ctx context.Context, plan *PlanResult, onProgress func(ResourceID, ResourceStatus)) (*ApplyResult, error) {
	start := time.Now()
	result := &ApplyResult{
		StackName: e.stack.Name,
		Workspace: e.stack.Workspace,
	}

	release, err := e.Lock(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	currentState, err := e.loadState(ctx)
	if err != nil {
		return nil, err
	}

	// A plan describes changes relative to one version of state. If state
	// has changed since (another apply, a saved plan from yesterday), the
	// plan may no longer be what the user reviewed.
	if plan.StateRecorded &&
		(plan.StateLineage != currentState.Lineage || plan.StateSerial != currentState.Version) {
		return nil, fmt.Errorf(
			"this plan is stale: it was made from state serial %d, and state is now at serial %d. Plan again",
			plan.StateSerial, currentState.Version)
	}

	run := &applyRun{
		e:       e,
		ctx:     ctx,
		state:   currentState,
		result:  result,
		refs:    newRefSource(currentState),
		blocked: map[ResourceID]string{},
		notify: func(id ResourceID, s ResourceStatus) {
			if onProgress != nil {
				onProgress(id, s)
			}
		},
	}

	for i, diff := range plan.Diffs {
		if ctx.Err() != nil {
			result.Canceled = true
			for _, rest := range plan.Diffs[i:] {
				if rest.Kind != ChangeNoOp {
					run.skip(rest.ResourceID, "the run was canceled")
				}
			}
			break
		}
		changed := run.apply(diff)
		if !changed {
			continue
		}
		// Save after every change so an interruption loses as little as
		// possible. If state cannot be saved, stop: every further change
		// would widen the gap between state and reality.
		if err := run.persist(); err != nil {
			result.StateError = err.Error()
			for _, rest := range plan.Diffs[i+1:] {
				if rest.Kind != ChangeNoOp {
					run.skip(rest.ResourceID, "state could not be saved")
				}
			}
			break
		}
	}

	// Flag changes (protection, recorded dependencies) are saved once here.
	if run.dirty && result.StateError == "" {
		if err := run.persist(); err != nil {
			result.StateError = err.Error()
		}
	}

	result.Duration = time.Since(start)
	result.FinishedAt = time.Now()
	return result, result.err()
}

// err summarizes a result as an error, or nil when everything succeeded.
func (r *ApplyResult) err() error {
	var parts []string
	if n := len(r.Failures); n > 0 {
		parts = append(parts, fmt.Sprintf("%d resource(s) failed", n))
	}
	if n := len(r.Skipped); n > 0 {
		parts = append(parts, fmt.Sprintf("%d skipped", n))
	}
	if r.StateError != "" {
		parts = append(parts, "state could not be saved ("+r.StateError+"); "+
			"changes already applied may be missing from state")
	}
	if r.Canceled {
		parts = append(parts, "the run was canceled")
	}
	if len(r.Failures) == 0 && r.StateError == "" && !r.Canceled {
		return nil
	}
	return fmt.Errorf("apply did not complete: %s", strings.Join(parts, ", "))
}

// applyRun carries the moving parts of one Apply call.
type applyRun struct {
	e      *Engine
	ctx    context.Context
	state  *StackState
	result *ApplyResult
	refs   *refSource
	notify func(ResourceID, ResourceStatus)
	// blocked maps every resource that failed or was skipped to a reason, so
	// resources that depend on it are not attempted.
	blocked map[ResourceID]string
	// dirty is set when state changed in a way that needs saving but did not
	// touch a provider.
	dirty bool
}

func (r *applyRun) fail(id ResourceID, op ChangeKind, err error) {
	r.result.Failed = append(r.result.Failed, id)
	r.result.Failures = append(r.result.Failures, ResourceFailure{ID: id, Op: op, Err: err.Error()})
	r.blocked[id] = "it failed"
	r.notify(id, StatusFailed)
}

func (r *applyRun) skip(id ResourceID, reason string) {
	r.result.Skipped = append(r.result.Skipped, ResourceSkip{ID: id, Reason: reason})
	r.blocked[id] = "it was skipped"
}

func (r *applyRun) succeed(id ResourceID, status ResourceStatus) {
	r.result.Succeeded = append(r.result.Succeeded, id)
	r.notify(id, status)
}

// persist saves state, retrying once in case the failure was transient.
func (r *applyRun) persist() error {
	// Save with a context that survives cancellation: recording what was
	// already done matters most exactly when a run is being interrupted.
	ctx := context.WithoutCancel(r.ctx)
	err := r.e.saveState(ctx, r.state)
	if err != nil {
		err = r.e.saveState(ctx, r.state)
	}
	if err == nil {
		r.dirty = false
	}
	return err
}

// apply carries out one diff and reports whether state changed and needs
// saving now.
func (r *applyRun) apply(diff *Diff) bool {
	id := diff.ResourceID
	node, declared := r.e.stack.Graph.Nodes[id]
	if !declared {
		if diff.Kind != ChangeDelete {
			return false
		}
		return r.deleteResource(id, r.state.Resources[id], nil)
	}

	// Resolve references now, when the resources this one depends on have
	// been applied and their outputs are in state.
	args := node.Args
	var pending []string
	args.Inputs, pending = r.refs.resolveRefs(node.Args.Inputs)
	r.refs.record(id, args.Inputs)

	current := r.state.Resources[id]

	if diff.Kind == ChangeNoOp {
		r.result.Unchanged = append(r.result.Unchanged, id)
		// Keep the bookkeeping the engine owns in step with the declaration
		// even when the provider has nothing to do.
		if current != nil && (current.Protected != node.Args.Protected || !sameIDs(current.DependsOn, node.Deps)) {
			current.Protected = node.Args.Protected
			current.DependsOn = append([]ResourceID(nil), node.Deps...)
			r.dirty = true
		}
		return false
	}

	if diff.Kind == ChangeDelete {
		return r.deleteResource(id, current, node)
	}

	// A resource cannot be built on top of one that failed or was skipped.
	for _, dep := range node.Deps {
		if why, bad := r.blocked[dep]; bad {
			r.skip(id, fmt.Sprintf("it depends on %s and %s", dep, why))
			return false
		}
	}

	p, ok := r.e.stack.GetProvider(providerNameForType(node.Args.Type))
	if !ok {
		r.fail(id, diff.Kind, fmt.Errorf("no provider registered for %s", node.Args.Type))
		return false
	}

	r.notify(id, StatusPending)

	if neverCreated(current) {
		current = nil
	}

	switch diff.Kind {
	case ChangeAdd:
		r.notify(id, StatusCreating)
		callArgs, err := r.e.providerArgs(args, pending)
		if err != nil {
			r.fail(id, diff.Kind, err)
			return false
		}
		newState, err := p.Create(r.ctx, callArgs)
		if err != nil {
			r.recordFailedCreate(node, args, p.Name(), err)
			r.fail(id, diff.Kind, err)
			return true
		}
		r.record(node, args, p.Name(), nil, newState)
		r.succeed(id, StatusRunning)
		return true

	case ChangeUpdate:
		r.notify(id, StatusUpdating)
		if current == nil {
			r.fail(id, diff.Kind, fmt.Errorf("the plan updates %s but it is not in state; plan again", id))
			return false
		}
		callArgs, err := r.e.providerArgs(args, pending)
		if err != nil {
			r.fail(id, diff.Kind, err)
			return false
		}
		newState, err := p.Update(r.ctx, current, callArgs)
		if err != nil {
			current.Status = StatusFailed
			current.Error = err.Error()
			r.fail(id, diff.Kind, err)
			return true
		}
		r.record(node, args, p.Name(), current, newState)
		r.succeed(id, StatusRunning)
		return true

	case ChangeReplace:
		r.notify(id, StatusUpdating)
		if current != nil && node.Args.Protected && !r.e.force {
			r.fail(id, diff.Kind, fmt.Errorf(
				"%s is protected and this change would destroy and recreate it. "+
					"Declare it with `spawn` instead of `spawn!` and apply to lift the protection first", id))
			return false
		}
		// Check that the replacement can be built before deleting anything.
		callArgs, err := r.e.providerArgs(args, pending)
		if err != nil {
			r.fail(id, diff.Kind, err)
			return false
		}
		if current != nil {
			if err := p.Delete(r.ctx, current); err != nil {
				current.Status = StatusFailed
				current.Error = err.Error()
				r.fail(id, diff.Kind, fmt.Errorf("deleting the old resource: %w", err))
				return true
			}
			// The old resource is gone whatever happens next.
			delete(r.state.Resources, id)
		}
		newState, err := p.Create(r.ctx, callArgs)
		if err != nil {
			r.recordFailedCreate(node, args, p.Name(), err)
			r.fail(id, diff.Kind, fmt.Errorf("the old resource was deleted, but creating the new one failed: %w", err))
			return true
		}
		r.record(node, args, p.Name(), nil, newState)
		r.succeed(id, StatusRunning)
		return true
	}
	return false
}

// deleteResource removes a resource at its provider and from state. node is
// nil for an orphan, whose declaration no longer exists.
func (r *applyRun) deleteResource(id ResourceID, current *ResourceState, node *Node) bool {
	if current == nil {
		return false // nothing recorded, nothing to delete
	}
	if neverCreated(current) {
		// A failed create left only this record. There is nothing at the
		// provider; forget it.
		delete(r.state.Resources, id)
		r.succeed(id, StatusDestroyed)
		return true
	}

	protected := current.Protected
	if node != nil {
		protected = node.Args.Protected
	}
	if protected && !r.e.force {
		how := "Declare it again without `!` and apply to lift the protection"
		if node != nil {
			how = "Declare it with `spawn` instead of `spawn!` and apply to lift the protection"
		}
		r.fail(id, ChangeDelete, fmt.Errorf("%s is protected and will not be destroyed. %s, or force the destroy", id, how))
		return false
	}

	// Anything that depends on this resource must already be gone.
	for other, why := range r.blocked {
		for _, dep := range r.e.depsOf(r.state, other) {
			if dep == id {
				r.skip(id, fmt.Sprintf("%s depends on it and %s", other, why))
				return false
			}
		}
	}

	p, ok := r.e.stack.GetProvider(providerNameForType(current.Type))
	if !ok {
		r.fail(id, ChangeDelete, fmt.Errorf(
			"no provider registered for %s; keep its habitat block until the resource is destroyed", current.Type))
		return false
	}

	r.notify(id, StatusPending)
	if err := p.Delete(r.ctx, current); err != nil {
		current.Status = StatusFailed
		current.Error = err.Error()
		r.fail(id, ChangeDelete, err)
		return true
	}
	delete(r.state.Resources, id)
	r.succeed(id, StatusDestroyed)
	return true
}

// record stores the outcome of a successful create or update.
func (r *applyRun) record(node *Node, args ResourceArgs, provider string, previous, newState *ResourceState) {
	now := time.Now()
	if newState == nil {
		newState = &ResourceState{}
		if previous != nil {
			copied := *previous
			newState = &copied
		}
	}
	newState.ID = node.ID
	newState.Type = node.Args.Type
	newState.Name = node.Args.Name
	// Record what was declared: references filled in, secrets still as
	// placeholders, so no secret value is written to state.
	newState.Inputs = args.Inputs
	newState.Tags = node.Args.Tags
	newState.Protected = node.Args.Protected
	newState.DependsOn = append([]ResourceID(nil), node.Deps...)
	newState.Error = ""
	if newState.Status == "" || newState.Status == StatusFailed {
		newState.Status = StatusRunning
	}
	if newState.ProviderID == "" {
		newState.ProviderID = provider
	}
	if previous != nil && !previous.CreatedAt.IsZero() {
		newState.CreatedAt = previous.CreatedAt
	}
	if newState.CreatedAt.IsZero() {
		newState.CreatedAt = now
	}
	newState.UpdatedAt = now
	r.state.Resources[node.ID] = newState
}

// recordFailedCreate leaves a marker in state so a failed create is visible
// in status output. It has no external ID, which is how the next plan knows
// to create the resource rather than update it.
func (r *applyRun) recordFailedCreate(node *Node, args ResourceArgs, provider string, cause error) {
	now := time.Now()
	r.state.Resources[node.ID] = &ResourceState{
		ID:         node.ID,
		Type:       node.Args.Type,
		Name:       node.Args.Name,
		Status:     StatusFailed,
		Inputs:     args.Inputs,
		Protected:  node.Args.Protected,
		DependsOn:  append([]ResourceID(nil), node.Deps...),
		ProviderID: provider,
		Error:      cause.Error(),
		CreatedAt:  now,
		UpdatedAt:  now,
	}
}

func sameIDs(a, b []ResourceID) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
