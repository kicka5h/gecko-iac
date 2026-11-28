package core

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
)

// recProvider records what the engine asks it to create and update, and can
// return outputs or fail per resource name.
type recProvider struct {
	name    string
	created map[string]Inputs
	updated map[string]Inputs
	deleted []string
	outputs map[string]Outputs
	fail    map[string]error
	invalid map[string]error
}

func newRecProvider() *recProvider {
	return &recProvider{name: "proxmox", created: map[string]Inputs{}, updated: map[string]Inputs{},
		outputs: map[string]Outputs{}, fail: map[string]error{}}
}

func (p *recProvider) Name() string                                            { return p.name }
func (p *recProvider) Version() string                                         { return "test" }
func (p *recProvider) SupportedTypes() []ResourceType                          { return nil }
func (p *recProvider) Configure(context.Context, map[string]interface{}) error { return nil }
func (p *recProvider) Validate(_ context.Context, a ResourceArgs) error        { return p.invalid[a.Name] }
func (p *recProvider) Create(_ context.Context, a ResourceArgs) (*ResourceState, error) {
	if err := p.fail[a.Name]; err != nil {
		return nil, err
	}
	p.created[a.Name] = a.Inputs
	return &ResourceState{
		ID: ResourceID(fmt.Sprintf("%s::%s", a.Type, a.Name)), Type: a.Type, Name: a.Name,
		Status: StatusRunning, Inputs: a.Inputs, Outputs: p.outputs[a.Name], ProviderID: p.name, ExternalID: a.Name,
	}, nil
}
func (p *recProvider) Read(context.Context, ResourceID, string) (*ResourceState, error) {
	return nil, nil
}
func (p *recProvider) Update(_ context.Context, cur *ResourceState, a ResourceArgs) (*ResourceState, error) {
	if err := p.fail[a.Name]; err != nil {
		return nil, err
	}
	p.updated[a.Name] = a.Inputs
	next := *cur
	next.Inputs = a.Inputs
	return &next, nil
}
func (p *recProvider) Delete(_ context.Context, s *ResourceState) error {
	if err := p.fail[s.Name]; err != nil {
		return err
	}
	p.deleted = append(p.deleted, s.Name)
	return nil
}
func (p *recProvider) Import(context.Context, ResourceType, string) (*ResourceState, error) {
	return nil, nil
}
func (p *recProvider) Diff(_ context.Context, cur *ResourceState, a ResourceArgs) (*Diff, error) {
	id := ResourceID(fmt.Sprintf("%s::%s", a.Type, a.Name))
	if cur == nil {
		return &Diff{ResourceID: id, Kind: ChangeAdd}, nil
	}
	if fmt.Sprint(cur.Inputs) == fmt.Sprint(a.Inputs) {
		return &Diff{ResourceID: id, Kind: ChangeNoOp}, nil
	}
	kind := ChangeUpdate
	if a.Inputs["replace"] == true {
		kind = ChangeReplace
	}
	return &Diff{ResourceID: id, Kind: kind, Changes: []FieldChange{{Field: "inputs", Kind: ChangeUpdate}}}, nil
}

// fixture builds a stack with the given resources and returns the engine,
// provider and backend.
func fixture(t *testing.T, resources ...ResourceArgs) (*Engine, *recProvider, *memBackend) {
	t.Helper()
	stack := NewStack("proj", "main", "dev")
	p := newRecProvider()
	stack.RegisterProvider(p)
	for _, r := range resources {
		stack.Resource(r)
	}
	backend := &memBackend{}
	return NewEngine(stack, backend), p, backend
}

func planAndApply(t *testing.T, e *Engine) *ApplyResult {
	t.Helper()
	ctx := context.Background()
	plan, err := e.Plan(ctx)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	res, err := e.Apply(ctx, plan, nil)
	if res == nil {
		t.Fatalf("Apply: %v", err)
	}
	return res
}

func res(typ, name string, inputs Inputs, deps ...ResourceID) ResourceArgs {
	return ResourceArgs{Type: ResourceType(typ), Name: name, Inputs: inputs, DependsOn: deps}
}

func TestReferenceToDeclaredInputIsResolved(t *testing.T) {
	e, p, backend := fixture(t,
		res("proxmox:pool", "ns", Inputs{"name": "prod", "size": 3}),
		res("proxmox:vm", "api", Inputs{
			"pool":  "${proxmox:pool::ns.name}",
			"count": "${proxmox:pool::ns.size}",
			"label": "pool-${proxmox:pool::ns.name}-vm",
		}, "proxmox:pool::ns"),
	)
	planAndApply(t, e)

	got := p.created["api"]
	want := Inputs{"pool": "prod", "count": 3, "label": "pool-prod-vm"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("provider received %#v, want %#v", got, want)
	}
	if stored := backend.state.Resources["proxmox:vm::api"].Inputs["pool"]; stored != "prod" {
		t.Errorf("state stores %v for the reference, want the resolved value", stored)
	}
}

func TestReferenceToProviderOutputIsResolvedAtApply(t *testing.T) {
	e, p, _ := fixture(t,
		res("proxmox:vm", "db", Inputs{"name": "db"}),
		res("proxmox:vm", "api", Inputs{"db_url": "postgres://${proxmox:vm::db.ip}:5432"}, "proxmox:vm::db"),
	)
	p.outputs["db"] = Outputs{"ip": "10.0.0.5"}
	planAndApply(t, e)

	if got := p.created["api"]["db_url"]; got != "postgres://10.0.0.5:5432" {
		t.Errorf("db_url = %v", got)
	}
}

func TestUnresolvableReferenceFailsThatResourceWithoutCallingProvider(t *testing.T) {
	e, p, _ := fixture(t,
		res("proxmox:vm", "db", Inputs{"name": "db"}),
		res("proxmox:vm", "api", Inputs{"addr": "${proxmox:vm::db.no_such_output}"}, "proxmox:vm::db"),
	)
	result := planAndApply(t, e)

	if _, called := p.created["api"]; called {
		t.Error("provider was called with an unresolved reference")
	}
	if len(result.Failed) != 1 || result.Failed[0] != "proxmox:vm::api" {
		t.Errorf("Failed = %v, want [proxmox:vm::api]", result.Failed)
	}
}

func TestSecretsReachTheProviderButNotState(t *testing.T) {
	e, p, backend := fixture(t,
		res("proxmox:vm", "db", Inputs{
			"password": "${secret:db.password}",
			"dsn":      "postgres://app:${secret:db.password}@db/app",
			"nested":   map[string]interface{}{"token": "${secret:api.token}"},
		}),
	)
	e.SetSecretResolver(func(key string) (string, error) {
		return map[string]string{"db.password": "hunter2", "api.token": "tok"}[key], nil
	})
	planAndApply(t, e)

	got := p.created["db"]
	if got["password"] != "hunter2" || got["dsn"] != "postgres://app:hunter2@db/app" ||
		got["nested"].(map[string]interface{})["token"] != "tok" {
		t.Errorf("provider received %#v", got)
	}
	stored := backend.state.Resources["proxmox:vm::db"].Inputs
	if stored["password"] != "${secret:db.password}" || ContainsSecret(stored) == false {
		t.Errorf("state should keep placeholders, got %#v", stored)
	}
	if fmt.Sprint(stored) != fmt.Sprint(Inputs{
		"password": "${secret:db.password}",
		"dsn":      "postgres://app:${secret:db.password}@db/app",
		"nested":   map[string]interface{}{"token": "${secret:api.token}"},
	}) {
		t.Errorf("state inputs changed: %#v", stored)
	}

	// A second plan sees no change: placeholder compares to placeholder.
	plan, err := e.Plan(context.Background())
	if err != nil || plan.NoOps != 1 {
		t.Errorf("second plan: %+v, %v", plan, err)
	}
}

func TestMissingSecretFailsBeforeTheProviderIsCalled(t *testing.T) {
	for name, resolver := range map[string]SecretResolver{
		"no resolver": nil,
		"not found":   func(string) (string, error) { return "", errors.New("secret not found") },
	} {
		e, p, _ := fixture(t, res("proxmox:vm", "db", Inputs{"password": "${secret:db.password}"}))
		e.SetSecretResolver(resolver)
		result := planAndApply(t, e)
		if len(p.created) != 0 || len(result.Failed) != 1 {
			t.Errorf("%s: created=%v failed=%v", name, p.created, result.Failed)
		}
	}
}

func TestReplaceDoesNotDeleteWhenTheReplacementCannotBeBuilt(t *testing.T) {
	e, p, backend := fixture(t, res("proxmox:vm", "db", Inputs{"replace": true, "password": "${secret:db.password}"}))
	backend.state = &StackState{Resources: map[ResourceID]*ResourceState{
		"proxmox:vm::db": {ID: "proxmox:vm::db", Type: "proxmox:vm", Name: "db", Inputs: Inputs{"old": true}},
	}}
	planAndApply(t, e) // no resolver: the secret cannot be resolved

	if len(p.deleted) != 0 {
		t.Errorf("resource was deleted although its replacement could not be created: %v", p.deleted)
	}
}

func TestDriftIgnoresSecretFields(t *testing.T) {
	changes := driftChanges(
		Inputs{"password": "${secret:db.password}", "cores": 2},
		Inputs{"password": "hunter2", "cores": 2},
	)
	if len(changes) != 0 {
		t.Errorf("secret field reported as drift: %+v", changes)
	}
}

func TestSecretKeys(t *testing.T) {
	keys := SecretKeys(map[string]interface{}{
		"a": "${secret:x}", "b": []interface{}{"${secret:y} and ${secret:x}"}, "c": 3,
	})
	if !reflect.DeepEqual(keys, []string{"x", "y"}) {
		t.Errorf("SecretKeys = %v", keys)
	}
}
