package foss

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/gecko-iac/gecko/internal/core"
)

// These tests exercise each provider's own logic against a mock of its API
// interface, in the pattern of proxmox_test.go: what the provider records,
// how it maps "not found", what it plans, and that API errors reach the
// caller. The real clients are tested separately against simulated servers.

var errMockAPI = errors.New("mock API failure")

// mockStore is the in-memory backing shared by the provider mocks.
type mockStore struct {
	err    error // when set, every call fails with it
	nextID int
	items  map[string]map[string]interface{} // "kind/id" -> fields
}

func newMockStore() *mockStore { return &mockStore{items: map[string]map[string]interface{}{}} }

func (m *mockStore) put(kind, id string, fields map[string]interface{}) {
	m.items[kind+"/"+id] = fields
}
func (m *mockStore) get(kind, id string) map[string]interface{} { return m.items[kind+"/"+id] }
func (m *mockStore) del(kind, id string)                        { delete(m.items, kind+"/"+id) }
func (m *mockStore) newID() int                                 { m.nextID++; return m.nextID }
func str(v interface{}) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

// ── Fly ───────────────────────────────────────────────────────────────────────

type mockFlyAPI struct{ *mockStore }

func (m mockFlyAPI) CreateApp(_ context.Context, name, org string) (*AppInfo, error) {
	if m.err != nil {
		return nil, m.err
	}
	m.put("app", name, map[string]interface{}{"org": org})
	return &AppInfo{Name: name, Org: org}, nil
}
func (m mockFlyAPI) GetApp(_ context.Context, name string) (*AppInfo, error) {
	if m.err != nil {
		return nil, m.err
	}
	if f := m.get("app", name); f != nil {
		return &AppInfo{Name: name, Org: str(f["org"])}, nil
	}
	return nil, nil
}
func (m mockFlyAPI) DeleteApp(_ context.Context, name string) error {
	m.del("app", name)
	return m.err
}
func (m mockFlyAPI) machine(id string) *MachineInfo {
	f := m.get("machine", id)
	if f == nil {
		return nil
	}
	cpus, _ := toInt(f["cpus"])
	memory, _ := toInt(f["memory"])
	return &MachineInfo{ID: id, Name: str(f["name"]), Region: str(f["region"]), Image: str(f["image"]), CPUs: cpus, Memory: memory, State: "started"}
}
func (m mockFlyAPI) CreateMachine(_ context.Context, _ string, config map[string]interface{}) (*MachineInfo, error) {
	if m.err != nil {
		return nil, m.err
	}
	id := fmt.Sprintf("m%d", m.newID())
	m.put("machine", id, config)
	return m.machine(id), nil
}
func (m mockFlyAPI) GetMachine(_ context.Context, _, id string) (*MachineInfo, error) {
	return m.machine(id), m.err
}
func (m mockFlyAPI) UpdateMachine(_ context.Context, _, id string, config map[string]interface{}) (*MachineInfo, error) {
	if m.err != nil {
		return nil, m.err
	}
	m.put("machine", id, config)
	return m.machine(id), nil
}
func (m mockFlyAPI) DeleteMachine(_ context.Context, _, id string) error {
	m.del("machine", id)
	return m.err
}
func (m mockFlyAPI) volume(id string) *FlyVolumeInfo {
	f := m.get("volume", id)
	if f == nil {
		return nil
	}
	size, _ := toInt(f["size_gb"])
	return &FlyVolumeInfo{ID: id, Name: str(f["name"]), Region: str(f["region"]), SizeGB: size}
}
func (m mockFlyAPI) CreateVolume(_ context.Context, _ string, config map[string]interface{}) (*FlyVolumeInfo, error) {
	if m.err != nil {
		return nil, m.err
	}
	id := fmt.Sprintf("vol%d", m.newID())
	m.put("volume", id, config)
	return m.volume(id), nil
}
func (m mockFlyAPI) GetVolume(_ context.Context, _, id string) (*FlyVolumeInfo, error) {
	return m.volume(id), m.err
}
func (m mockFlyAPI) DeleteVolume(_ context.Context, _, id string) error {
	m.del("volume", id)
	return m.err
}
func (m mockFlyAPI) SetSecrets(_ context.Context, app string, secrets map[string]string) error {
	if m.err != nil {
		return m.err
	}
	for k, v := range secrets {
		m.put("secret", app+"/"+k, map[string]interface{}{"value": v})
	}
	return nil
}
func (m mockFlyAPI) UnsetSecret(_ context.Context, app, key string) error {
	m.del("secret", app+"/"+key)
	return m.err
}
func (m mockFlyAPI) ListSecrets(_ context.Context, app string) ([]SecretInfo, error) {
	if m.err != nil {
		return nil, m.err
	}
	var out []SecretInfo
	for key := range m.items {
		if rest, ok := strings.CutPrefix(key, "secret/"+app+"/"); ok {
			out = append(out, SecretInfo{Name: rest})
		}
	}
	return out, nil
}

// ── Ubicloud ──────────────────────────────────────────────────────────────────

type mockUbicloudAPI struct{ *mockStore }

func (m mockUbicloudAPI) name(fallback string, opts map[string]interface{}) string {
	if v := str(opts["name"]); v != "" {
		return v
	}
	return fallback
}
func (m mockUbicloudAPI) CreateVM(_ context.Context, name string, opts map[string]interface{}) (*UbiVMInfo, error) {
	if m.err != nil {
		return nil, m.err
	}
	name = m.name(name, opts)
	m.put("vm", "loc/"+name, opts)
	return &UbiVMInfo{ID: "vm1", Name: name, Location: "loc", Size: str(opts["size"]), Status: "running"}, nil
}
func (m mockUbicloudAPI) GetVM(_ context.Context, ref string) (*UbiVMInfo, error) {
	if f := m.get("vm", ref); f != nil && m.err == nil {
		return &UbiVMInfo{ID: "vm1", Name: strings.TrimPrefix(ref, "loc/"), Location: "loc", Size: str(f["size"]), Status: "running"}, nil
	}
	return nil, m.err
}
func (m mockUbicloudAPI) UpdateVM(_ context.Context, ref string, opts map[string]interface{}) (*UbiVMInfo, error) {
	if m.err != nil {
		return nil, m.err
	}
	m.put("vm", ref, opts)
	return &UbiVMInfo{}, nil
}
func (m mockUbicloudAPI) DeleteVM(_ context.Context, ref string) error {
	m.del("vm", ref)
	return m.err
}
func (m mockUbicloudAPI) CreateFirewall(_ context.Context, name string, opts map[string]interface{}) (*UbiFirewallInfo, error) {
	if m.err != nil {
		return nil, m.err
	}
	name = m.name(name, opts)
	m.put("fw", "loc/"+name, opts)
	return &UbiFirewallInfo{ID: "fw1", Name: name, Location: "loc", Description: str(opts["description"])}, nil
}
func (m mockUbicloudAPI) GetFirewall(_ context.Context, ref string) (*UbiFirewallInfo, error) {
	if f := m.get("fw", ref); f != nil && m.err == nil {
		return &UbiFirewallInfo{ID: "fw1", Name: strings.TrimPrefix(ref, "loc/"), Location: "loc", Description: str(f["description"])}, nil
	}
	return nil, m.err
}
func (m mockUbicloudAPI) UpdateFirewall(_ context.Context, ref string, opts map[string]interface{}) (*UbiFirewallInfo, error) {
	if m.err != nil {
		return nil, m.err
	}
	m.put("fw", ref, opts)
	return &UbiFirewallInfo{}, nil
}
func (m mockUbicloudAPI) DeleteFirewall(_ context.Context, ref string) error {
	m.del("fw", ref)
	return m.err
}
func (m mockUbicloudAPI) CreateSubnet(_ context.Context, name string, opts map[string]interface{}) (*UbiSubnetInfo, error) {
	if m.err != nil {
		return nil, m.err
	}
	name = m.name(name, opts)
	m.put("subnet", "loc/"+name, opts)
	return &UbiSubnetInfo{ID: "ps1", Name: name, Location: "loc", CIDR: "10.0.0.0/26"}, nil
}
func (m mockUbicloudAPI) GetSubnet(_ context.Context, ref string) (*UbiSubnetInfo, error) {
	if m.get("subnet", ref) != nil && m.err == nil {
		return &UbiSubnetInfo{ID: "ps1", Name: strings.TrimPrefix(ref, "loc/"), Location: "loc", CIDR: "10.0.0.0/26"}, nil
	}
	return nil, m.err
}
func (m mockUbicloudAPI) DeleteSubnet(_ context.Context, ref string) error {
	m.del("subnet", ref)
	return m.err
}

// ── OpenStack ─────────────────────────────────────────────────────────────────

type mockOpenStackAPI struct{ *mockStore }

func (m mockOpenStackAPI) create(kind string, opts map[string]interface{}) (string, error) {
	if m.err != nil {
		return "", m.err
	}
	id := fmt.Sprintf("%s-%d", kind, m.newID())
	m.put(kind, id, opts)
	return id, nil
}
func (m mockOpenStackAPI) CreateServer(_ context.Context, opts map[string]interface{}) (*ServerInfo, error) {
	id, err := m.create("server", opts)
	if err != nil {
		return nil, err
	}
	return &ServerInfo{ID: id, Name: str(opts["name"]), Status: "ACTIVE", IPv4: "10.0.0.5"}, nil
}
func (m mockOpenStackAPI) GetServer(_ context.Context, id string) (*ServerInfo, error) {
	if f := m.get("server", id); f != nil && m.err == nil {
		return &ServerInfo{ID: id, Name: str(f["name"]), Status: "ACTIVE", FlavorID: str(f["flavor_id"]), ImageID: str(f["image_id"])}, nil
	}
	return nil, m.err
}
func (m mockOpenStackAPI) UpdateServer(_ context.Context, id string, opts map[string]interface{}) (*ServerInfo, error) {
	if m.err != nil {
		return nil, m.err
	}
	m.put("server", id, opts)
	return &ServerInfo{ID: id}, nil
}
func (m mockOpenStackAPI) DeleteServer(_ context.Context, id string) error {
	m.del("server", id)
	return m.err
}
func (m mockOpenStackAPI) CreateNetwork(_ context.Context, opts map[string]interface{}) (*OSNetworkInfo, error) {
	id, err := m.create("network", opts)
	if err != nil {
		return nil, err
	}
	return &OSNetworkInfo{ID: id, Name: str(opts["name"])}, nil
}
func (m mockOpenStackAPI) GetNetwork(_ context.Context, id string) (*OSNetworkInfo, error) {
	if f := m.get("network", id); f != nil && m.err == nil {
		return &OSNetworkInfo{ID: id, Name: str(f["name"])}, nil
	}
	return nil, m.err
}
func (m mockOpenStackAPI) DeleteNetwork(_ context.Context, id string) error {
	m.del("network", id)
	return m.err
}
func (m mockOpenStackAPI) CreateSubnet(_ context.Context, opts map[string]interface{}) (*SubnetInfo, error) {
	id, err := m.create("subnet", opts)
	if err != nil {
		return nil, err
	}
	return &SubnetInfo{ID: id, Name: str(opts["name"]), CIDR: str(opts["cidr"])}, nil
}
func (m mockOpenStackAPI) GetSubnet(_ context.Context, id string) (*SubnetInfo, error) {
	if f := m.get("subnet", id); f != nil && m.err == nil {
		return &SubnetInfo{ID: id, Name: str(f["name"]), CIDR: str(f["cidr"]), NetworkID: str(f["network_id"])}, nil
	}
	return nil, m.err
}
func (m mockOpenStackAPI) DeleteSubnet(_ context.Context, id string) error {
	m.del("subnet", id)
	return m.err
}
func (m mockOpenStackAPI) CreateSecurityGroup(_ context.Context, opts map[string]interface{}) (*SecurityGroupInfo, error) {
	id, err := m.create("sg", opts)
	if err != nil {
		return nil, err
	}
	return &SecurityGroupInfo{ID: id, Name: str(opts["name"])}, nil
}
func (m mockOpenStackAPI) GetSecurityGroup(_ context.Context, id string) (*SecurityGroupInfo, error) {
	if f := m.get("sg", id); f != nil && m.err == nil {
		return &SecurityGroupInfo{ID: id, Name: str(f["name"]), Description: str(f["description"])}, nil
	}
	return nil, m.err
}
func (m mockOpenStackAPI) DeleteSecurityGroup(_ context.Context, id string) error {
	m.del("sg", id)
	return m.err
}
func (m mockOpenStackAPI) CreateVolume(_ context.Context, opts map[string]interface{}) (*OSVolumeInfo, error) {
	id, err := m.create("volume", opts)
	if err != nil {
		return nil, err
	}
	size, _ := toInt(opts["size"])
	return &OSVolumeInfo{ID: id, Name: str(opts["name"]), Size: size}, nil
}
func (m mockOpenStackAPI) GetVolume(_ context.Context, id string) (*OSVolumeInfo, error) {
	if f := m.get("volume", id); f != nil && m.err == nil {
		size, _ := toInt(f["size"])
		return &OSVolumeInfo{ID: id, Name: str(f["name"]), Size: size}, nil
	}
	return nil, m.err
}
func (m mockOpenStackAPI) DeleteVolume(_ context.Context, id string) error {
	m.del("volume", id)
	return m.err
}

// ── Hostinger ─────────────────────────────────────────────────────────────────

type mockHostingerAPI struct{ *mockStore }

func (m mockHostingerAPI) vps(id string) *VPSInfo {
	f := m.get("vps", id)
	if f == nil {
		return nil
	}
	return &VPSInfo{ID: id, Hostname: str(f["hostname"]), Plan: str(f["plan"]), Region: str(f["region"]), Status: "running", IPv4: "203.0.113.9"}
}
func (m mockHostingerAPI) CreateVPS(_ context.Context, hostname, plan, region string) (*VPSInfo, error) {
	if m.err != nil {
		return nil, m.err
	}
	id := fmt.Sprintf("vps%d", m.newID())
	m.put("vps", id, map[string]interface{}{"hostname": hostname, "plan": plan, "region": region})
	return m.vps(id), nil
}
func (m mockHostingerAPI) GetVPS(_ context.Context, id string) (*VPSInfo, error) {
	return m.vps(id), m.err
}
func (m mockHostingerAPI) UpdateVPS(_ context.Context, id, hostname, plan, region string) (*VPSInfo, error) {
	if m.err != nil {
		return nil, m.err
	}
	m.put("vps", id, map[string]interface{}{"hostname": hostname, "plan": plan, "region": region})
	return m.vps(id), nil
}
func (m mockHostingerAPI) DeleteVPS(_ context.Context, id string) error {
	m.del("vps", id)
	return m.err
}
func (m mockHostingerAPI) CreateDomain(_ context.Context, name string) (*DomainInfo, error) {
	if m.err != nil {
		return nil, m.err
	}
	id := fmt.Sprintf("dom%d", m.newID())
	m.put("domain", id, map[string]interface{}{"name": name})
	return &DomainInfo{ID: id, Name: name}, nil
}
func (m mockHostingerAPI) GetDomain(_ context.Context, id string) (*DomainInfo, error) {
	if f := m.get("domain", id); f != nil && m.err == nil {
		return &DomainInfo{ID: id, Name: str(f["name"])}, nil
	}
	return nil, m.err
}
func (m mockHostingerAPI) DeleteDomain(_ context.Context, id string) error {
	m.del("domain", id)
	return m.err
}

// ── OpenNebula ────────────────────────────────────────────────────────────────

type mockOpenNebulaAPI struct{ *mockStore }

func (m mockOpenNebulaAPI) alloc(kind, template string) (int, error) {
	if m.err != nil {
		return 0, m.err
	}
	id := m.newID()
	m.put(kind, fmt.Sprint(id), map[string]interface{}{"template": template})
	return id, nil
}
func (m mockOpenNebulaAPI) has(kind string, id int) bool { return m.get(kind, fmt.Sprint(id)) != nil }
func (m mockOpenNebulaAPI) CreateVM(_ context.Context, spec OneVMSpec) (int, error) {
	id, err := m.alloc("vm", spec.Template)
	if err == nil {
		m.get("vm", fmt.Sprint(id))["name"] = spec.Name
	}
	return id, err
}
func (m mockOpenNebulaAPI) GetVM(_ context.Context, id int) (*OneVMInfo, error) {
	if m.has("vm", id) && m.err == nil {
		return &OneVMInfo{ID: id, Name: str(m.get("vm", fmt.Sprint(id))["name"]), Status: "running", CPU: 1, Memory: 1024}, nil
	}
	return nil, m.err
}
func (m mockOpenNebulaAPI) UpdateVM(_ context.Context, id int, change OneVMChange) error {
	if m.err == nil && change.Name != "" {
		m.get("vm", fmt.Sprint(id))["name"] = change.Name
	}
	return m.err
}
func (m mockOpenNebulaAPI) DeleteVM(_ context.Context, id int) error {
	m.del("vm", fmt.Sprint(id))
	return m.err
}
func (m mockOpenNebulaAPI) CreateVNet(_ context.Context, template string) (int, error) {
	return m.alloc("vnet", template)
}
func (m mockOpenNebulaAPI) GetVNet(_ context.Context, id int) (*OneVNetInfo, error) {
	if m.has("vnet", id) && m.err == nil {
		return &OneVNetInfo{ID: id, Name: "n", Bridge: "br0"}, nil
	}
	return nil, m.err
}
func (m mockOpenNebulaAPI) DeleteVNet(_ context.Context, id int) error {
	m.del("vnet", fmt.Sprint(id))
	return m.err
}
func (m mockOpenNebulaAPI) CreateImage(_ context.Context, template string, _ int) (int, error) {
	return m.alloc("image", template)
}
func (m mockOpenNebulaAPI) GetImage(_ context.Context, id int) (*OneImageInfo, error) {
	if m.has("image", id) && m.err == nil {
		return &OneImageInfo{ID: id, Name: "i", Type: "OS", Size: 10}, nil
	}
	return nil, m.err
}
func (m mockOpenNebulaAPI) DeleteImage(_ context.Context, id int) error {
	m.del("image", fmt.Sprint(id))
	return m.err
}
func (m mockOpenNebulaAPI) CreateTemplate(_ context.Context, template string) (int, error) {
	return m.alloc("template", template)
}
func (m mockOpenNebulaAPI) GetTemplate(_ context.Context, id int) (*OneTemplateInfo, error) {
	if m.has("template", id) && m.err == nil {
		return &OneTemplateInfo{ID: id, Name: "t", Description: "d"}, nil
	}
	return nil, m.err
}
func (m mockOpenNebulaAPI) DeleteTemplate(_ context.Context, id int) error {
	m.del("template", fmt.Sprint(id))
	return m.err
}

// ── The contract ──────────────────────────────────────────────────────────────

type contractCase struct {
	rtype   string
	inputs  core.Inputs // inputs to create with
	changed core.Inputs // the same resource with one compared field changed
	// update says what Update must do with `changed`: "ok", or "refuse" for
	// a type that cannot be changed in place.
	update string
}

type contractProvider struct {
	name     string
	provider core.Provider
	store    *mockStore
	cases    []contractCase
}

func contractProviders() []contractProvider {
	var out []contractProvider

	fly := NewFlyProvider(map[string]interface{}{"api_token": "t"})
	flyStore := newMockStore()
	fly.api = mockFlyAPI{flyStore}
	out = append(out, contractProvider{"fly", fly, flyStore, []contractCase{
		{"fly:app", core.Inputs{"name": "a", "org": "o"}, core.Inputs{"name": "a", "org": "other"}, "refuse"},
		{"fly:machine", core.Inputs{"app": "a", "image": "i:1", "cpus": 1, "memory": 256}, core.Inputs{"app": "a", "image": "i:2", "cpus": 1, "memory": 256}, "ok"},
		{"fly:volume", core.Inputs{"app": "a", "size_gb": 1}, core.Inputs{"app": "a", "size_gb": 2}, "refuse"},
		{"fly:secret", core.Inputs{"app": "a", "key": "K", "value": "1"}, core.Inputs{"app": "a", "key": "K", "value": "2"}, "ok"},
	}})

	ubi := NewUbicloudProvider(map[string]interface{}{"api_token": "t", "project_id": "p", "location": "loc"})
	ubiStore := newMockStore()
	ubi.api = mockUbicloudAPI{ubiStore}
	out = append(out, contractProvider{"ubicloud", ubi, ubiStore, []contractCase{
		{"ubicloud:vm", core.Inputs{"size": "standard-2", "public_key": "k"}, core.Inputs{"size": "standard-4", "public_key": "k"}, "ok"},
		{"ubicloud:firewall", core.Inputs{"description": "one"}, core.Inputs{"description": "two"}, "ok"},
		{"ubicloud:subnet", core.Inputs{"location": "loc"}, core.Inputs{"location": "elsewhere"}, "refuse"},
	}})

	osp := NewOpenStackProvider(nil)
	osStore := newMockStore()
	osp.api = mockOpenStackAPI{osStore}
	out = append(out, contractProvider{"openstack", osp, osStore, []contractCase{
		{"openstack:instance", core.Inputs{"name": "a", "flavor_id": "f1", "image_id": "i1"}, core.Inputs{"name": "b", "flavor_id": "f1", "image_id": "i1"}, "ok"},
		{"openstack:network", core.Inputs{"name": "a"}, core.Inputs{"name": "b"}, "refuse"},
		{"openstack:subnet", core.Inputs{"name": "a", "cidr": "10.0.0.0/24", "network_id": "n"}, core.Inputs{"name": "a", "cidr": "10.0.1.0/24", "network_id": "n"}, "refuse"},
		{"openstack:security_group", core.Inputs{"name": "a", "description": "one"}, core.Inputs{"name": "a", "description": "two"}, "refuse"},
		{"openstack:volume", core.Inputs{"name": "a", "size": 1}, core.Inputs{"name": "a", "size": 2}, "refuse"},
	}})

	host := NewHostingerProvider(map[string]interface{}{"api_token": "t"})
	hostStore := newMockStore()
	host.api = mockHostingerAPI{hostStore}
	out = append(out, contractProvider{"hostinger", host, hostStore, []contractCase{
		{"hostinger:vps", core.Inputs{"hostname": "h", "plan": "kvm1", "region": "eu"}, core.Inputs{"hostname": "h", "plan": "kvm2", "region": "eu"}, "ok"},
		{"hostinger:domain", core.Inputs{"name": "example.com"}, core.Inputs{"name": "example.org"}, "refuse"},
	}})

	one := NewOpenNebulaProvider(map[string]interface{}{"username": "u", "password": "p"})
	oneStore := newMockStore()
	one.api = mockOpenNebulaAPI{oneStore}
	out = append(out, contractProvider{"opennebula", one, oneStore, []contractCase{
		{"opennebula:vm", core.Inputs{"name": "a", "cpu": 1, "memory": 1024}, core.Inputs{"name": "b", "cpu": 1, "memory": 1024}, "ok"},
		{"opennebula:vnet", core.Inputs{"name": "a", "bridge": "br0"}, core.Inputs{"name": "a", "bridge": "br1"}, "refuse"},
		{"opennebula:image", core.Inputs{"name": "a", "type": "OS", "size": 10}, core.Inputs{"name": "a", "type": "OS", "size": 20}, "refuse"},
		{"opennebula:template", core.Inputs{"name": "a", "description": "one"}, core.Inputs{"name": "a", "description": "two"}, "refuse"},
	}})
	return out
}

func TestProviderContract(t *testing.T) {
	ctx := context.Background()
	for _, cp := range contractProviders() {
		p := cp.provider
		for _, c := range cp.cases {
			t.Run(c.rtype, func(t *testing.T) {
				cp.store.err = nil
				args := core.ResourceArgs{Type: core.ResourceType(c.rtype), Name: "thing", Inputs: c.inputs}
				changed := core.ResourceArgs{Type: args.Type, Name: "thing", Inputs: c.changed}

				// The provider must claim the type.
				claimed := false
				for _, rt := range p.SupportedTypes() {
					claimed = claimed || rt == args.Type
				}
				if !claimed {
					t.Fatalf("%s does not list %s in SupportedTypes", cp.name, c.rtype)
				}

				// Plan for something that does not exist yet.
				diff, err := p.Diff(ctx, nil, args)
				if err != nil || diff.Kind != core.ChangeAdd {
					t.Fatalf("diff with no current state: %+v, %v (want an add)", diff, err)
				}

				// Create records what is needed to find the resource again.
				created, err := p.Create(ctx, args)
				if err != nil {
					t.Fatalf("create: %v", err)
				}
				wantID := core.ResourceID(c.rtype + "::thing")
				if created.ID != wantID || created.Type != args.Type || created.Name != "thing" {
					t.Errorf("created state is %s / %s / %s", created.ID, created.Type, created.Name)
				}
				if created.ExternalID == "" || created.ProviderID != cp.name {
					t.Errorf("created state lacks its external ID or provider: %q / %q", created.ExternalID, created.ProviderID)
				}

				// Read finds it, and Import is the same lookup.
				read, err := p.Read(ctx, created.ID, created.ExternalID)
				if err != nil || read == nil {
					t.Fatalf("read after create: %+v, %v", read, err)
				}
				if read.ExternalID != created.ExternalID || read.ProviderID != cp.name {
					t.Errorf("read state is %q / %q", read.ExternalID, read.ProviderID)
				}
				imported, err := p.Import(ctx, args.Type, created.ExternalID)
				if err != nil || imported == nil || imported.ExternalID != created.ExternalID {
					t.Errorf("import: %+v, %v", imported, err)
				}

				// Unchanged configuration plans nothing; a changed field plans an update.
				if diff, err := p.Diff(ctx, created, args); err != nil || diff.Kind != core.ChangeNoOp {
					t.Errorf("diff of unchanged configuration: %v %+v (%v)", diff.Kind, diff.Changes, err)
				}
				if diff, err := p.Diff(ctx, created, changed); err != nil || diff.Kind != core.ChangeUpdate || len(diff.Changes) == 0 {
					t.Errorf("diff of changed configuration: %v %+v (%v)", diff.Kind, diff.Changes, err)
				}

				switch c.update {
				case "ok":
					updated, err := p.Update(ctx, created, changed)
					if err != nil || updated == nil {
						t.Errorf("update: %+v, %v", updated, err)
					}
				case "refuse":
					if _, err := p.Update(ctx, created, changed); err == nil {
						t.Error("a type that cannot change in place must refuse the update, not report success")
					}
				default:
					t.Fatalf("case for %s does not say what Update should do", c.rtype)
				}

				// An API failure reaches the caller on every operation.
				cp.store.err = errMockAPI
				if _, err := p.Create(ctx, core.ResourceArgs{Type: args.Type, Name: "other", Inputs: c.inputs}); !errors.Is(err, errMockAPI) {
					t.Errorf("create should pass on the API failure, got %v", err)
				}
				if got, err := p.Read(ctx, created.ID, created.ExternalID); !errors.Is(err, errMockAPI) {
					t.Errorf("read should pass on the API failure rather than report %+v, %v", got, err)
				}
				if err := p.Delete(ctx, created); !errors.Is(err, errMockAPI) {
					t.Errorf("delete should pass on the API failure, got %v", err)
				}
				cp.store.err = nil

				// The failed delete may or may not have removed it; create a
				// fresh one to check the normal path.
				fresh, err := p.Create(ctx, core.ResourceArgs{Type: args.Type, Name: "thing", Inputs: c.inputs})
				if err != nil {
					t.Fatalf("create again: %v", err)
				}
				if err := p.Delete(ctx, fresh); err != nil {
					t.Fatalf("delete: %v", err)
				}
				if gone, err := p.Read(ctx, fresh.ID, fresh.ExternalID); err != nil || gone != nil {
					t.Errorf("read after delete: %+v, %v (want nil, nil)", gone, err)
				}
				if err := p.Delete(ctx, fresh); err != nil {
					t.Errorf("deleting what is already gone: %v", err)
				}
			})
		}

		t.Run(cp.name+" rejects types it does not own", func(t *testing.T) {
			cp.store.err = nil
			foreign := core.ResourceArgs{Type: core.ResourceType(cp.name + ":nonsense"), Name: "x"}
			if _, err := p.Create(ctx, foreign); err == nil {
				t.Error("create of an unknown type must be an error")
			}
			if _, err := p.Read(ctx, core.ResourceID(cp.name+":nonsense::x"), "1"); err == nil {
				t.Error("read of an unknown type must be an error")
			}
			if _, err := p.Update(ctx, &core.ResourceState{Type: foreign.Type}, foreign); err == nil {
				t.Error("update of an unknown type must be an error")
			}
			if err := p.Delete(ctx, &core.ResourceState{Type: foreign.Type, ExternalID: "1"}); err == nil {
				t.Error("delete of an unknown type must be an error")
			}
			if _, err := p.Read(ctx, "not-a-resource-id", "1"); err == nil {
				t.Error("a malformed resource ID must be an error")
			}
		})
	}
}
