package core

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// neverCreated reports whether a state entry only records a failed create:
// there is nothing at the provider to update or delete.
func neverCreated(rs *ResourceState) bool {
	return rs != nil && rs.Status == StatusFailed && rs.ExternalID == ""
}

// Plan computes the diff between desired and actual state.
func (e *Engine) Plan(ctx context.Context) (*PlanResult, error) {
	result := &PlanResult{
		StackName: e.stack.Name,
		Workspace: e.stack.Workspace,
		CreatedAt: time.Now(),
	}

	nodes, err := e.stack.Graph.TopologicalSort()
	if err != nil {
		return nil, fmt.Errorf("dependency resolution failed: %w", err)
	}

	currentState, err := e.loadState(ctx)
	if err != nil {
		return nil, err
	}

	result.StateRecorded = true
	result.StateLineage = currentState.Lineage
	result.StateSerial = currentState.Version

	var invalid []string
	refs := newRefSource(currentState)
	for _, node := range nodes {
		current := currentState.Resources[node.ID]
		if neverCreated(current) {
			current = nil // an earlier create failed; plan it as a create again
		}
		providerName := providerNameForType(node.Args.Type)
		p, ok := e.stack.GetProvider(providerName)
		if !ok {
			return nil, fmt.Errorf("no provider registered for %s", node.Args.Type)
		}

		// Fill in references to other resources. Anything still pending is
		// an output that only exists after apply.
		args := node.Args
		args.Inputs, _ = refs.resolveRefs(node.Args.Inputs)
		refs.record(node.ID, args.Inputs)

		if err := p.Validate(ctx, args); err != nil {
			invalid = append(invalid, fmt.Sprintf("%s: %s", node.ID, err))
			continue
		}

		diff, err := p.Diff(ctx, current, args)
		if err != nil {
			return nil, fmt.Errorf("diff failed for %s: %w", node.ID, err)
		}
		if diff == nil {
			diff = &Diff{Kind: ChangeNoOp}
		}
		diff.ResourceID = node.ID

		// Replacing destroys the existing resource, which protection forbids.
		if diff.Kind == ChangeReplace && current != nil && node.Args.Protected {
			diff.Protected = true
			result.Blocked++
		}

		result.Diffs = append(result.Diffs, diff)
		switch diff.Kind {
		case ChangeAdd:
			result.Adds++
		case ChangeUpdate, ChangeReplace:
			result.Updates++
		case ChangeDelete:
			result.Destroys++
		case ChangeNoOp:
			result.NoOps++
		}
	}
	if len(invalid) > 0 {
		return nil, fmt.Errorf("%d resource(s) are not valid:\n  • %s", len(invalid), strings.Join(invalid, "\n  • "))
	}

	// Resources in state that are no longer declared are orphans: destroy
	// them, dependents before the things they depend on.
	var orphans []ResourceID
	for id := range currentState.Resources {
		if _, declared := e.stack.Graph.Nodes[id]; !declared {
			orphans = append(orphans, id)
		}
	}
	for _, id := range e.destroyOrder(currentState, orphans) {
		rs := currentState.Resources[id]
		diff := &Diff{ResourceID: id, Kind: ChangeDelete}
		if rs.Protected && !neverCreated(rs) {
			diff.Protected = true
			result.Blocked++
		}
		result.Diffs = append(result.Diffs, diff)
		result.Destroys++
	}

	return result, nil
}

// PlanDestroy plans the removal of everything recorded in state, dependents
// first. It works from state rather than from what is declared, so resources
// whose declaration was already removed are destroyed too.
//
// target, when set, limits the plan to one resource ("type::name" or just the
// name). Protected resources, and everything they depend on, are kept unless
// the engine is forced; they are listed in PlanResult.Kept.
func (e *Engine) PlanDestroy(ctx context.Context, target string) (*PlanResult, error) {
	result := &PlanResult{
		StackName: e.stack.Name,
		Workspace: e.stack.Workspace,
		CreatedAt: time.Now(),
	}
	currentState, err := e.loadState(ctx)
	if err != nil {
		return nil, err
	}

	result.StateRecorded = true
	result.StateLineage = currentState.Lineage
	result.StateSerial = currentState.Version

	var ids []ResourceID
	for id := range currentState.Resources {
		if target != "" && string(id) != target && !strings.HasSuffix(string(id), "::"+target) {
			continue
		}
		ids = append(ids, id)
	}

	// Work out what must stay: protected resources and, transitively,
	// whatever they depend on.
	kept := map[ResourceID]string{}
	if !e.force {
		var keep func(id ResourceID, reason string)
		keep = func(id ResourceID, reason string) {
			if _, done := kept[id]; done {
				return
			}
			if _, inState := currentState.Resources[id]; !inState {
				return
			}
			kept[id] = reason
			for _, dep := range e.depsOf(currentState, id) {
				keep(dep, fmt.Sprintf("required by protected resource %s", id))
			}
		}
		all := make([]ResourceID, 0, len(currentState.Resources))
		for id := range currentState.Resources {
			all = append(all, id)
		}
		sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
		for _, id := range all {
			rs := currentState.Resources[id]
			protected := rs.Protected
			if node, declared := e.stack.Graph.Nodes[id]; declared {
				protected = node.Args.Protected
			}
			if protected && !neverCreated(rs) {
				keep(id, "protected")
			}
		}
	}

	for _, id := range e.destroyOrder(currentState, ids) {
		if reason, stays := kept[id]; stays {
			result.Kept = append(result.Kept, ResourceSkip{ID: id, Reason: reason})
			continue
		}
		result.Diffs = append(result.Diffs, &Diff{ResourceID: id, Kind: ChangeDelete})
		result.Destroys++
	}
	return result, nil
}

// depsOf returns what a resource depends on: its declaration if it still has
// one, otherwise what state recorded when it was applied.
func (e *Engine) depsOf(st *StackState, id ResourceID) []ResourceID {
	if node, ok := e.stack.Graph.Nodes[id]; ok {
		return node.Deps
	}
	if rs := st.Resources[id]; rs != nil {
		return rs.DependsOn
	}
	return nil
}

// destroyOrder sorts ids so that every resource comes before the resources
// it depends on. Where dependencies say nothing, newer resources go first,
// since they are more likely to depend on older ones than the reverse.
func (e *Engine) destroyOrder(st *StackState, ids []ResourceID) []ResourceID {
	inSet := make(map[ResourceID]bool, len(ids))
	for _, id := range ids {
		inSet[id] = true
	}
	sorted := append([]ResourceID(nil), ids...)
	sort.Slice(sorted, func(i, j int) bool {
		a, b := st.Resources[sorted[i]], st.Resources[sorted[j]]
		if a != nil && b != nil && !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.Before(b.CreatedAt)
		}
		return sorted[i] < sorted[j]
	})

	// Depth-first: emit dependencies before dependents, then reverse.
	var create []ResourceID
	state := map[ResourceID]int{} // 1 = visiting, 2 = done
	var visit func(id ResourceID)
	visit = func(id ResourceID) {
		if state[id] != 0 {
			return // done, or a cycle in recorded data: do not loop
		}
		state[id] = 1
		for _, dep := range e.depsOf(st, id) {
			if inSet[dep] {
				visit(dep)
			}
		}
		state[id] = 2
		create = append(create, id)
	}
	for _, id := range sorted {
		visit(id)
	}
	for i, j := 0, len(create)-1; i < j; i, j = i+1, j-1 {
		create[i], create[j] = create[j], create[i]
	}
	return create
}

// Filter narrows a plan to one resource ("type::name" or just the name) and
// recounts. It returns false when nothing in the plan matches.
func (p *PlanResult) Filter(target string) bool {
	if target == "" {
		return true
	}
	var kept []*Diff
	for _, d := range p.Diffs {
		if string(d.ResourceID) == target || strings.HasSuffix(string(d.ResourceID), "::"+target) {
			kept = append(kept, d)
		}
	}
	p.Diffs = kept
	p.Adds, p.Updates, p.Destroys, p.NoOps, p.Blocked = 0, 0, 0, 0, 0
	for _, d := range kept {
		switch d.Kind {
		case ChangeAdd:
			p.Adds++
		case ChangeUpdate, ChangeReplace:
			p.Updates++
		case ChangeDelete:
			p.Destroys++
		case ChangeNoOp:
			p.NoOps++
		}
		if d.Protected {
			p.Blocked++
		}
	}
	return len(kept) > 0
}
