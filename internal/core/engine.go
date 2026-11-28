// Package core defines the fundamental abstractions for Gecko's resource engine.
// Resources, Providers, Stacks, and the dependency graph all live here.
package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
	Type      ResourceType
	Name      string
	Inputs    Inputs
	DependsOn []ResourceID
	Tags      map[string]string
	Protected bool // prevent accidental deletion
}

// ResourceState represents the full state of a resource at a point in time
type ResourceState struct {
	ID        ResourceID        `json:"id"`
	Type      ResourceType      `json:"type"`
	Name      string            `json:"name"`
	Status    ResourceStatus    `json:"status"`
	Inputs    Inputs            `json:"inputs"`
	Outputs   Outputs           `json:"outputs"`
	Tags      map[string]string `json:"tags,omitempty"`
	Protected bool              `json:"protected,omitempty"`
	// DependsOn is recorded so resources can be destroyed in a safe order
	// after their declaration has been removed.
	DependsOn  []ResourceID `json:"depends_on,omitempty"`
	CreatedAt  time.Time    `json:"created_at"`
	UpdatedAt  time.Time    `json:"updated_at"`
	ProviderID string       `json:"provider_id"`
	ExternalID string       `json:"external_id,omitempty"` // ID on the provider side
	Error      string       `json:"error,omitempty"`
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
	ResourceID      ResourceID
	Kind            ChangeKind // overall operation
	Changes         []FieldChange
	RequiresReplace bool
	// Protected is set when this change would delete or replace a protected
	// resource. Apply refuses such a change unless forced.
	Protected bool `json:",omitempty"`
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
	ID      ResourceID
	Args    ResourceArgs
	State   *ResourceState
	Deps    []ResourceID
	Visited bool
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
	// Blocked counts changes that would delete or replace a protected
	// resource and will therefore be refused.
	Blocked int
	// StateLineage and StateSerial identify the state this plan was computed
	// from. Apply refuses a plan when state has moved on since.
	// StateRecorded is set by Plan and PlanDestroy; a plan built by hand
	// carries no state identity and is not checked.
	StateRecorded bool   `json:",omitempty"`
	StateLineage  string `json:",omitempty"`
	StateSerial   int    `json:",omitempty"`
	// Kept lists resources a destroy plan leaves alone, with the reason.
	Kept      []ResourceSkip `json:",omitempty"`
	CreatedAt time.Time
}

// ApplyResult holds the result of an apply operation
type ApplyResult struct {
	StackName string
	Workspace string
	// Succeeded lists resources that were created, updated, replaced or
	// deleted. Resources that needed no change are in Unchanged.
	Succeeded []ResourceID
	Unchanged []ResourceID
	// Failed lists the IDs in Failures, kept for callers that only need IDs.
	Failed   []ResourceID
	Failures []ResourceFailure
	// Skipped lists resources that were not attempted, with the reason.
	Skipped []ResourceSkip
	// StateError is set when state could not be saved. Changes already made
	// at the provider may then be missing from state.
	StateError string
	// Canceled is true when the run stopped because its context ended.
	Canceled   bool
	Duration   time.Duration
	FinishedAt time.Time
}

// ResourceFailure records why one resource could not be changed.
type ResourceFailure struct {
	ID  ResourceID
	Op  ChangeKind
	Err string
}

// ResourceSkip records why one resource was left alone.
type ResourceSkip struct {
	ID     ResourceID
	Reason string
}

// Engine orchestrates the plan and apply lifecycle
type Engine struct {
	stack        *Stack
	stateBackend StateBackend
	secrets      SecretResolver
	lockID       string // non-empty while this engine holds the state lock
	force        bool   // allow deleting and replacing protected resources
}

// SetForce allows this engine to delete and replace protected resources.
func (e *Engine) SetForce(force bool) { e.force = force }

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
	if st.FormatVersion > StateFormatVersion {
		return nil, fmt.Errorf("state for %s/%s was written by a newer Gecko (format %d; this version reads up to %d). Upgrade Gecko",
			e.stack.Name, e.stack.Workspace, st.FormatVersion, StateFormatVersion)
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
	StampState(st)
	return e.stateBackend.Save(ctx, e.stack.Name, e.stack.Workspace, st)
}

// StateFormatVersion is the state file layout this version writes.
const StateFormatVersion = 1

// StampState prepares a state for saving: it sets the format version, gives
// the state a lineage on first write, and advances the serial. Every code
// path that saves state calls it, so the serial means the same thing for
// every backend.
func StampState(st *StackState) {
	st.FormatVersion = StateFormatVersion
	st.Version++
	st.UpdatedAt = time.Now().UTC()
	if st.Lineage == "" {
		buf := make([]byte, 16)
		if _, err := rand.Read(buf); err == nil {
			st.Lineage = hex.EncodeToString(buf)
		}
	}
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
	// FormatVersion is the layout of this file. Lineage is a random ID given
	// to a state when it is first written; together with Version (a serial
	// that increases on every save) it identifies one state and its history
	// wherever the file is moved or copied.
	FormatVersion int
	Lineage       string
	Project       string // project that owns this state; guards against cross-project reuse
	StackName     string
	Workspace     string
	Version       int
	Resources     map[ResourceID]*ResourceState
	UpdatedAt     time.Time
	Metadata      map[string]string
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
