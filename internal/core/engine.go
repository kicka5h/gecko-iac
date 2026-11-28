// Package core defines the fundamental abstractions for Gecko's resource engine.
// Resources, Providers, Stacks, and the dependency graph all live here.
package core

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// ─── Resource Types ────────────────────────────────────────────────────────────

// ResourceType is a namespaced string like "proxmox:vm" or "fly:app"
type ResourceType string

// ResourceID uniquely identifies a resource within a stack
type ResourceID string

// ResourceStatus reflects the real-world state of a resource
type ResourceStatus string

const (
	StatusUnknown   ResourceStatus = "unknown"
	StatusPending   ResourceStatus = "pending"
	StatusCreating  ResourceStatus = "creating"
	StatusRunning   ResourceStatus = "running"
	StatusUpdating  ResourceStatus = "updating"
	StatusDestroyed ResourceStatus = "destroyed"
	StatusFailed    ResourceStatus = "failed"
	StatusDrifted   ResourceStatus = "drifted"
)

// Inputs is a map of configuration values for a resource
type Inputs map[string]interface{}

// Outputs is a map of values returned after a resource is created
type Outputs map[string]interface{}

// ResourceArgs holds everything needed to declare a resource
type ResourceArgs struct {
	Type    ResourceType
	Name    string
	Inputs  Inputs
	DependsOn []ResourceID
	Tags    map[string]string
	Protected bool // prevent accidental deletion
}

// ResourceState represents the full state of a resource at a point in time
type ResourceState struct {
	ID          ResourceID     `json:"id"`
	Type        ResourceType   `json:"type"`
	Name        string         `json:"name"`
	Status      ResourceStatus `json:"status"`
	Inputs      Inputs         `json:"inputs"`
	Outputs     Outputs        `json:"outputs"`
	Tags        map[string]string `json:"tags,omitempty"`
	Protected   bool           `json:"protected,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
	UpdatedAt   time.Time      `json:"updated_at"`
	ProviderID  string         `json:"provider_id"`
	ExternalID  string         `json:"external_id,omitempty"` // ID on the provider side
	Error       string         `json:"error,omitempty"`
}

// ─── Provider Interface ────────────────────────────────────────────────────────

// Provider is the interface all Gecko infrastructure providers must implement.
// FOSS providers include Kubernetes, Proxmox, Nomad, Gitea, etc.
type Provider interface {
	// Metadata
	Name() string
	Version() string
	SupportedTypes() []ResourceType

	// Lifecycle
	Configure(ctx context.Context, config map[string]interface{}) error
	Validate(ctx context.Context, args ResourceArgs) error

	// CRUD operations
	Create(ctx context.Context, args ResourceArgs) (*ResourceState, error)
	Read(ctx context.Context, id ResourceID, externalID string) (*ResourceState, error)
	Update(ctx context.Context, current *ResourceState, desired ResourceArgs) (*ResourceState, error)
	Delete(ctx context.Context, state *ResourceState) error

	// Import existing resource by external ID
	Import(ctx context.Context, resourceType ResourceType, externalID string) (*ResourceState, error)

	// Diff computes what would change if desired args were applied to current state
	Diff(ctx context.Context, current *ResourceState, desired ResourceArgs) (*Diff, error)
}

// ProviderFactory creates a provider instance
type ProviderFactory func() Provider

// ─── Diff ─────────────────────────────────────────────────────────────────────

// ChangeKind describes how a field will change
type ChangeKind string

const (
	ChangeAdd     ChangeKind = "add"
	ChangeUpdate  ChangeKind = "update"
	ChangeDelete  ChangeKind = "delete"
	ChangeNoOp    ChangeKind = "noop"
	ChangeReplace ChangeKind = "replace" // destroy+recreate required
)

// FieldChange describes a single field change
type FieldChange struct {
	Field    string
	Kind     ChangeKind
	OldValue interface{}
	NewValue interface{}
	Computed bool // value is not known until apply
}

// Diff represents the full set of changes for a resource
type Diff struct {
	ResourceID ResourceID
	Kind       ChangeKind // overall operation
	Changes    []FieldChange
	RequiresReplace bool
}

// HasChanges returns true if there are meaningful changes
func (d *Diff) HasChanges() bool {
	if d.Kind == ChangeNoOp {
		return false
	}
	return len(d.Changes) > 0 || d.Kind == ChangeAdd || d.Kind == ChangeDelete
}

// ─── Resource Graph ───────────────────────────────────────────────────────────

// Node is a resource in the dependency graph
type Node struct {
	ID       ResourceID
	Args     ResourceArgs
	State    *ResourceState
	Deps     []ResourceID
	Visited  bool
}

// Graph is a directed acyclic graph of resource dependencies
type Graph struct {
	mu    sync.RWMutex
	Nodes map[ResourceID]*Node
}

// NewGraph creates an empty resource graph
func NewGraph() *Graph {
	return &Graph{Nodes: make(map[ResourceID]*Node)}
}

// Add adds a resource node to the graph
func (g *Graph) Add(args ResourceArgs, state *ResourceState) *Node {
	g.mu.Lock()
	defer g.mu.Unlock()

	id := ResourceID(fmt.Sprintf("%s::%s", args.Type, args.Name))
	node := &Node{
		ID:   id,
		Args: args,
		Deps: args.DependsOn,
	}
	if state != nil {
		node.State = state
	}
	g.Nodes[id] = node
	return node
}

// TopologicalSort returns nodes in dependency order (deps first)
func (g *Graph) TopologicalSort() ([]*Node, error) {
	g.mu.RLock()
	defer g.mu.RUnlock()

	var result []*Node
	visited := make(map[ResourceID]bool)
	inStack := make(map[ResourceID]bool)

	var visit func(id ResourceID) error
	visit = func(id ResourceID) error {
		if inStack[id] {
			return fmt.Errorf("circular dependency detected involving %s", id)
		}
		if visited[id] {
			return nil
		}
		inStack[id] = true
		node, ok := g.Nodes[id]
		if !ok {
			return fmt.Errorf("resource %s not found in graph", id)
		}
		for _, dep := range node.Deps {
			if err := visit(dep); err != nil {
				return err
			}
		}
		inStack[id] = false
		visited[id] = true
		result = append(result, node)
		return nil
	}

	// Sort keys for deterministic output
	ids := make([]string, 0, len(g.Nodes))
	for id := range g.Nodes {
		ids = append(ids, string(id))
	}
	sort.Strings(ids)

	for _, id := range ids {
		if err := visit(ResourceID(id)); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// ─── Stack ────────────────────────────────────────────────────────────────────

// Stack is a named, versioned collection of resources — the top-level Gecko unit
type Stack struct {
	Name      string
	Project   string
	Workspace string // e.g. "dev", "staging", "prod"
	Graph     *Graph
	providers map[string]Provider
	mu        sync.RWMutex
}

// NewStack creates a new Gecko stack
func NewStack(project, name, workspace string) *Stack {
	return &Stack{
		Name:      name,
		Project:   project,
		Workspace: workspace,
		Graph:     NewGraph(),
		providers: make(map[string]Provider),
	}
}

// RegisterProvider adds a provider to the stack
func (s *Stack) RegisterProvider(p Provider) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.providers[p.Name()] = p
}

// GetProvider returns a provider by name
func (s *Stack) GetProvider(name string) (Provider, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.providers[name]
	return p, ok
}

// Resource declares a resource within this stack and returns its ID
func (s *Stack) Resource(args ResourceArgs) ResourceID {
	node := s.Graph.Add(args, nil)
	return node.ID
}

// ─── Engine ───────────────────────────────────────────────────────────────────

// PlanResult holds all diffs computed during a plan
type PlanResult struct {
	StackName string
	Workspace string
	Diffs     []*Diff
	Adds      int
	Updates   int
	Destroys  int
	NoOps     int
	CreatedAt time.Time
}

// ApplyResult holds the result of an apply operation
type ApplyResult struct {
	StackName  string
	Workspace  string
	Succeeded  []ResourceID
	Failed     []ResourceID
	Duration   time.Duration
	FinishedAt time.Time
}

// Engine orchestrates the plan and apply lifecycle
type Engine struct {
	stack        *Stack
	stateBackend StateBackend
	secrets      SecretResolver
	lockID       string // non-empty while this engine holds the state lock
}

// SetSecretResolver tells the engine how to turn secret("key") placeholders
// into values. Secrets are resolved only for the call into a provider; state
// and plans keep the placeholder.
func (e *Engine) SetSecretResolver(r SecretResolver) { e.secrets = r }

// NewEngine creates a new execution engine for a stack
func NewEngine(stack *Stack, backend StateBackend) *Engine {
	return &Engine{stack: stack, stateBackend: backend}
}

// Lock takes the state lock for this stack and returns a function that
// releases it. Hold it across a plan and the apply that follows so nothing
// else can change state in between. Apply and Refresh take the lock
// themselves when the caller has not.
func (e *Engine) Lock(ctx context.Context) (release func(), err error) {
	if e.lockID != "" {
		return func() {}, nil // already held by this engine
	}
	id, err := e.stateBackend.Lock(ctx, e.stack.Name, e.stack.Workspace)
	if err != nil {
		return nil, err
	}
	e.lockID = id
	return func() {
		if e.lockID == "" {
			return
		}
		// Release with a fresh context: the caller's may already be canceled.
		_ = e.stateBackend.Unlock(context.Background(), e.stack.Name, e.stack.Workspace, e.lockID)
		e.lockID = ""
	}, nil
}

// providerArgs returns the arguments to hand to a provider: references must
// all be resolved by now, and secret placeholders are replaced with values.
func (e *Engine) providerArgs(args ResourceArgs, pending []string) (ResourceArgs, error) {
	if len(pending) > 0 {
		return args, fmt.Errorf("cannot resolve %s: the referenced resource has no such field or output",
			strings.Join(pending, ", "))
	}
	if !ContainsSecret(args.Inputs) {
		return args, nil
	}
	resolved, err := ResolveSecrets(args.Inputs, e.secrets)
	if err != nil {
		return args, err
	}
	args.Inputs = resolved.(Inputs)
	return args, nil
}

// loadState reads this stack's state and refuses to continue with state that
// cannot be read or that belongs to a different project. Treating either case
// as "no state" would plan every existing resource as a create.
func (e *Engine) loadState(ctx context.Context) (*StackState, error) {
	st, err := e.stateBackend.Load(ctx, e.stack.Name, e.stack.Workspace)
	if err != nil {
		return nil, fmt.Errorf("cannot load state for %s/%s: %w", e.stack.Name, e.stack.Workspace, err)
	}
	if st == nil {
		st = &StackState{StackName: e.stack.Name, Workspace: e.stack.Workspace}
	}
	if st.Resources == nil {
		st.Resources = make(map[ResourceID]*ResourceState)
	}
	if err := CheckStateOwner(st, e.stack.Project); err != nil {
		return nil, err
	}
	return st, nil
}

// saveState stamps the state with the identity of the stack that owns it and
// persists it.
func (e *Engine) saveState(ctx context.Context, st *StackState) error {
	st.Project = e.stack.Project
	st.StackName = e.stack.Name
	st.Workspace = e.stack.Workspace
	return e.stateBackend.Save(ctx, e.stack.Name, e.stack.Workspace, st)
}

// CheckStateOwner reports an error when state recorded for one project is
// about to be used by another. State written before ownership was recorded
// (empty Project) is accepted and stamped on the next save.
func CheckStateOwner(st *StackState, project string) error {
	if st == nil || st.Project == "" || project == "" || st.Project == project {
		return nil
	}
	return fmt.Errorf(
		"state belongs to project %q, but this project is %q.\n"+
			"  Two projects are pointing at the same state location. Give each its own store path.\n"+
			"  If you renamed the project, change \"Project\" in the state file to %q",
		st.Project, project, project)
}

// Plan computes the diff between desired and actual state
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

	refs := newRefSource(currentState)
	for _, node := range nodes {
		current := currentState.Resources[node.ID]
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

		diff, err := p.Diff(ctx, current, args)
		if err != nil {
			return nil, fmt.Errorf("diff failed for %s: %w", node.ID, err)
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

	// Also find resources in state that are NOT in graph (orphans → destroy)
	for id := range currentState.Resources {
		if _, exists := e.stack.Graph.Nodes[id]; !exists {
			result.Diffs = append(result.Diffs, &Diff{
				ResourceID: id,
				Kind:       ChangeDelete,
			})
			result.Destroys++
		}
	}

	return result, nil
}

// Apply executes all changes in plan order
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

	refs := newRefSource(currentState)
	for _, diff := range plan.Diffs {
		node, ok := e.stack.Graph.Nodes[diff.ResourceID]
		if !ok {
			continue
		}

		// Resolve references now, when the resources this one depends on
		// have been applied and their outputs are in state.
		args := node.Args
		var pending []string
		args.Inputs, pending = refs.resolveRefs(node.Args.Inputs)
		refs.record(node.ID, args.Inputs)

		providerName := providerNameForType(node.Args.Type)
		p, ok := e.stack.GetProvider(providerName)
		if !ok {
			result.Failed = append(result.Failed, diff.ResourceID)
			continue
		}

		if onProgress != nil {
			onProgress(diff.ResourceID, StatusPending)
		}

		var newState *ResourceState
		var applyErr error

		switch diff.Kind {
		case ChangeAdd:
			if onProgress != nil {
				onProgress(diff.ResourceID, StatusCreating)
			}
			var callArgs ResourceArgs
			if callArgs, applyErr = e.providerArgs(args, pending); applyErr == nil {
				newState, applyErr = p.Create(ctx, callArgs)
			}

		case ChangeUpdate:
			current := currentState.Resources[diff.ResourceID]
			if onProgress != nil {
				onProgress(diff.ResourceID, StatusUpdating)
			}
			var callArgs ResourceArgs
			if callArgs, applyErr = e.providerArgs(args, pending); applyErr == nil {
				newState, applyErr = p.Update(ctx, current, callArgs)
			}

		case ChangeReplace:
			current := currentState.Resources[diff.ResourceID]
			var callArgs ResourceArgs
			// Check that the replacement can be built before deleting anything.
			if callArgs, applyErr = e.providerArgs(args, pending); applyErr == nil && current != nil {
				applyErr = p.Delete(ctx, current)
			}
			if applyErr == nil {
				newState, applyErr = p.Create(ctx, callArgs)
			}

		case ChangeDelete:
			current := currentState.Resources[diff.ResourceID]
			if current != nil {
				applyErr = p.Delete(ctx, current)
			}
			delete(currentState.Resources, diff.ResourceID)
		}

		if applyErr != nil {
			result.Failed = append(result.Failed, diff.ResourceID)
			if node != nil {
				// Save partial failure state
				if currentState.Resources[diff.ResourceID] != nil {
					currentState.Resources[diff.ResourceID].Status = StatusFailed
					currentState.Resources[diff.ResourceID].Error = applyErr.Error()
				}
			}
			continue
		}

		if newState != nil {
			// Record what was declared: references filled in, secrets still
			// as placeholders, so no secret value is written to state.
			newState.Inputs = args.Inputs
			newState.UpdatedAt = time.Now()
			currentState.Resources[diff.ResourceID] = newState
		}
		result.Succeeded = append(result.Succeeded, diff.ResourceID)
		if onProgress != nil {
			onProgress(diff.ResourceID, StatusRunning)
		}

		// Save state after each resource for resilience
		_ = e.saveState(ctx, currentState)
	}

	result.Duration = time.Since(start)
	result.FinishedAt = time.Now()
	return result, nil
}

// ─── Refresh / Drift Detection ────────────────────────────────────────────────

// ResourceDrift describes how one resource diverges from recorded state.
type ResourceDrift struct {
	ResourceID ResourceID
	Missing    bool          // resource no longer exists at the provider
	Changes    []FieldChange // fields whose live values differ from state
}

// RefreshResult summarizes a read-back reconciliation pass.
type RefreshResult struct {
	StackName   string
	Workspace   string
	Checked     int
	Drifted     []ResourceDrift
	Errors      []string
	RefreshedAt time.Time
}

// Refresh reads every resource in state back from its provider, compares the
// live values against the recorded inputs, marks divergent resources with
// StatusDrifted, and persists the updated statuses.
func (e *Engine) Refresh(ctx context.Context) (*RefreshResult, error) {
	result := &RefreshResult{
		StackName:   e.stack.Name,
		Workspace:   e.stack.Workspace,
		RefreshedAt: time.Now(),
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
	if len(currentState.Resources) == 0 {
		return result, nil // nothing recorded yet — nothing can have drifted
	}

	ids := make([]string, 0, len(currentState.Resources))
	for id := range currentState.Resources {
		ids = append(ids, string(id))
	}
	sort.Strings(ids)

	for _, idStr := range ids {
		id := ResourceID(idStr)
		rs := currentState.Resources[id]

		p, ok := e.stack.GetProvider(providerNameForType(rs.Type))
		if !ok {
			result.Errors = append(result.Errors, fmt.Sprintf("%s: no provider registered", id))
			continue
		}
		result.Checked++

		actual, err := p.Read(ctx, id, rs.ExternalID)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", id, err))
			continue
		}

		if actual == nil {
			rs.Status = StatusDrifted
			rs.Error = "resource missing from provider"
			result.Drifted = append(result.Drifted, ResourceDrift{ResourceID: id, Missing: true})
			continue
		}

		changes := driftChanges(rs.Inputs, actual.Inputs)
		if len(changes) > 0 {
			rs.Status = StatusDrifted
			rs.Error = ""
			result.Drifted = append(result.Drifted, ResourceDrift{ResourceID: id, Changes: changes})
		} else if rs.Status == StatusDrifted {
			// Previously drifted but now back in line.
			rs.Status = StatusRunning
			rs.Error = ""
		}
	}

	if err := e.saveState(ctx, currentState); err != nil {
		return result, fmt.Errorf("saving refreshed state: %w", err)
	}
	return result, nil
}

// driftChanges compares recorded inputs against live values, restricted to
// the recorded keys — provider-side defaults on undeclared fields are not
// drift.
func driftChanges(stored, live Inputs) []FieldChange {
	fields := make([]string, 0, len(stored))
	for f := range stored {
		fields = append(fields, f)
	}
	sort.Strings(fields)

	var changes []FieldChange
	for _, f := range fields {
		storedVal := stored[f]
		liveVal, ok := live[f]
		if !ok {
			changes = append(changes, FieldChange{Field: f, Kind: ChangeDelete, OldValue: storedVal})
			continue
		}
		// A stored secret is a placeholder, the live value is the secret
		// itself; the two can never match and say nothing about drift.
		if ContainsSecret(storedVal) {
			continue
		}
		// String comparison tolerates int/float64 wobble from JSON state round-trips.
		if fmt.Sprintf("%v", storedVal) != fmt.Sprintf("%v", liveVal) {
			changes = append(changes, FieldChange{Field: f, Kind: ChangeUpdate, OldValue: storedVal, NewValue: liveVal})
		}
	}
	return changes
}

// providerNameForType extracts the provider name from a resource type like "proxmox:vm"
func providerNameForType(t ResourceType) string {
	s := string(t)
	for i, c := range s {
		if c == ':' {
			return s[:i]
		}
	}
	return s
}

// ─── State Backend Interface ──────────────────────────────────────────────────

// StackState holds the full serialized state for a stack+workspace
type StackState struct {
	Project   string // project that owns this state; guards against cross-project reuse
	StackName string
	Workspace string
	Version   int
	Resources map[ResourceID]*ResourceState
	UpdatedAt time.Time
	Metadata  map[string]string
}

// StateBackend persists and retrieves stack state
type StateBackend interface {
	Load(ctx context.Context, stackName, workspace string) (*StackState, error)
	Save(ctx context.Context, stackName, workspace string, state *StackState) error
	Delete(ctx context.Context, stackName, workspace string) error
	List(ctx context.Context) ([]string, error) // list all stack+workspace pairs
	Lock(ctx context.Context, stackName, workspace string) (string, error)
	Unlock(ctx context.Context, stackName, workspace, lockID string) error
}
