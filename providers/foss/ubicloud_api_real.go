package foss

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// realUbicloudAPI implements ubicloudAPI against the Ubicloud REST API, as
// described by its OpenAPI document. Every resource lives in a location and
// is addressed by name:
//
//	/project/{project_id}/location/{location}/{kind}/{name}
//
// so Gecko identifies a resource by "location/name".
type realUbicloudAPI struct {
	rest            *restClient
	projectID       string
	defaultLocation string
}

func newRealUbicloudAPI(client *http.Client, baseURL, token, projectID, defaultLocation string) *realUbicloudAPI {
	return &realUbicloudAPI{
		projectID:       projectID,
		defaultLocation: defaultLocation,
		rest: &restClient{
			provider:  "ubicloud",
			http:      client,
			baseURL:   baseURL,
			authorize: func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+token) },
			errorMessage: func(body []byte) string {
				var e struct {
					Error struct {
						Message string `json:"message"`
						Type    string `json:"type"`
					} `json:"error"`
				}
				if json.Unmarshal(body, &e) != nil || e.Error.Message == "" {
					return ""
				}
				if e.Error.Type != "" {
					return e.Error.Message + " (" + e.Error.Type + ")"
				}
				return e.Error.Message
			},
		},
	}
}

// location picks the location for a new resource: the resource's own
// location input, else the habitat's default.
func (r *realUbicloudAPI) location(opts map[string]interface{}) (string, error) {
	if v, ok := opts["location"].(string); ok && v != "" {
		return v, nil
	}
	if r.defaultLocation != "" {
		return r.defaultLocation, nil
	}
	return "", fmt.Errorf(`no location: set location on the resource or in the habitat block, for example location: "eu-central-h1"`)
}

// splitRef parses "location/name". A bare name uses the default location.
func (r *realUbicloudAPI) splitRef(ref string) (location, name string, err error) {
	if i := strings.Index(ref, "/"); i >= 0 {
		location, name = ref[:i], ref[i+1:]
	} else {
		location, name = r.defaultLocation, ref
	}
	if location == "" || name == "" {
		return "", "", fmt.Errorf("ubicloud: cannot identify %q: expected location/name", ref)
	}
	return location, name, nil
}

func (r *realUbicloudAPI) path(location, kind, name string, rest ...string) string {
	p := "/project/" + url.PathEscape(r.projectID) + "/location/" + url.PathEscape(location) +
		"/" + kind + "/" + url.PathEscape(name)
	for _, part := range rest {
		p += "/" + part
	}
	return p
}

func resourceName(fallback string, opts map[string]interface{}) string {
	if v, ok := opts["name"].(string); ok && v != "" {
		return v
	}
	return fallback
}

// ── VM ────────────────────────────────────────────────────────────────────────

type ubiVM struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	State       string `json:"state"`
	Location    string `json:"location"`
	Size        string `json:"size"`
	IP4         string `json:"ip4"`
	IP6         string `json:"ip6"`
	PrivateIPv4 string `json:"private_ipv4"`
}

func (v *ubiVM) info() *UbiVMInfo {
	return &UbiVMInfo{
		ID: v.ID, Name: v.Name, Status: v.State, Size: v.Size, Location: v.Location,
		IP4: v.IP4, IP6: v.IP6, PrivateIPv4: v.PrivateIPv4,
	}
}

func (r *realUbicloudAPI) CreateVM(ctx context.Context, name string, opts map[string]interface{}) (*UbiVMInfo, error) {
	location, err := r.location(opts)
	if err != nil {
		return nil, err
	}
	name = resourceName(name, opts)
	publicKey, _ := opts["public_key"].(string)
	if publicKey == "" {
		return nil, fmt.Errorf("a VM needs public_key: an SSH public key, or the name of one registered in the project")
	}
	// The API rejects fields it does not define, so only these are sent.
	body := map[string]interface{}{"public_key": publicKey}
	for _, key := range []string{"size", "boot_image", "unix_user", "private_subnet_id", "init_script", "gpu"} {
		if v, ok := opts[key].(string); ok && v != "" {
			body[key] = v
		}
	}
	if v, ok := toInt(opts["storage_size"]); ok {
		body["storage_size"] = v
	}
	if v, ok := opts["enable_ip4"].(bool); ok {
		body["enable_ip4"] = v
	}
	var vm ubiVM
	if err := r.rest.do(ctx, http.MethodPost, r.path(location, "vm", name), nil, body, &vm); err != nil {
		return nil, err
	}
	if vm.Name == "" {
		vm.Name = name
	}
	if vm.Location == "" {
		vm.Location = location
	}
	return vm.info(), nil
}

func (r *realUbicloudAPI) GetVM(ctx context.Context, ref string) (*UbiVMInfo, error) {
	location, name, err := r.splitRef(ref)
	if err != nil {
		return nil, err
	}
	var vm ubiVM
	if err := r.rest.do(ctx, http.MethodGet, r.path(location, "vm", name), nil, nil, &vm); err != nil {
		if apiNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if vm.State == "deleting" || vm.State == "deleted" {
		return nil, nil
	}
	return vm.info(), nil
}

// UpdateVM reports that a VM cannot be changed in place. Ubicloud has no
// call that resizes or moves a VM; a different size or location needs a new
// VM.
func (r *realUbicloudAPI) UpdateVM(ctx context.Context, ref string, opts map[string]interface{}) (*UbiVMInfo, error) {
	return nil, fmt.Errorf("a Ubicloud VM cannot be changed after it is created. " +
		"To change its size, location or image, remove it and create it again")
}

func (r *realUbicloudAPI) DeleteVM(ctx context.Context, ref string) error {
	return r.delete(ctx, "vm", ref)
}

func (r *realUbicloudAPI) delete(ctx context.Context, kind, ref string) error {
	location, name, err := r.splitRef(ref)
	if err != nil {
		return err
	}
	err = r.rest.do(ctx, http.MethodDelete, r.path(location, kind, name), nil, nil, nil)
	if apiNotFound(err) {
		return nil // already gone
	}
	return err
}

// ── Firewall ──────────────────────────────────────────────────────────────────

type ubiFirewall struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Location    string `json:"location"`
}

func (f *ubiFirewall) info() *UbiFirewallInfo {
	return &UbiFirewallInfo{ID: f.ID, Name: f.Name, Description: f.Description, Location: f.Location}
}

func (r *realUbicloudAPI) CreateFirewall(ctx context.Context, name string, opts map[string]interface{}) (*UbiFirewallInfo, error) {
	location, err := r.location(opts)
	if err != nil {
		return nil, err
	}
	name = resourceName(name, opts)
	body := map[string]interface{}{}
	if v, ok := opts["description"].(string); ok && v != "" {
		body["description"] = v
	}
	var fw ubiFirewall
	if err := r.rest.do(ctx, http.MethodPost, r.path(location, "firewall", name), nil, body, &fw); err != nil {
		return nil, err
	}
	if fw.Name == "" {
		fw.Name = name
	}
	if fw.Location == "" {
		fw.Location = location
	}
	return fw.info(), nil
}

func (r *realUbicloudAPI) GetFirewall(ctx context.Context, ref string) (*UbiFirewallInfo, error) {
	location, name, err := r.splitRef(ref)
	if err != nil {
		return nil, err
	}
	var fw ubiFirewall
	if err := r.rest.do(ctx, http.MethodGet, r.path(location, "firewall", name), nil, nil, &fw); err != nil {
		if apiNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return fw.info(), nil
}

// UpdateFirewall changes the description, the only property of a firewall
// itself that the API can change.
func (r *realUbicloudAPI) UpdateFirewall(ctx context.Context, ref string, opts map[string]interface{}) (*UbiFirewallInfo, error) {
	location, name, err := r.splitRef(ref)
	if err != nil {
		return nil, err
	}
	description, _ := opts["description"].(string)
	var fw ubiFirewall
	if err := r.rest.do(ctx, http.MethodPatch, r.path(location, "firewall", name), nil,
		map[string]interface{}{"description": description}, &fw); err != nil {
		return nil, err
	}
	return fw.info(), nil
}

func (r *realUbicloudAPI) DeleteFirewall(ctx context.Context, ref string) error {
	return r.delete(ctx, "firewall", ref)
}

// ── Private subnet ────────────────────────────────────────────────────────────

type ubiSubnet struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	State    string `json:"state"`
	Location string `json:"location"`
	Net4     string `json:"net4"`
}

func (s *ubiSubnet) info() *UbiSubnetInfo {
	return &UbiSubnetInfo{ID: s.ID, Name: s.Name, CIDR: s.Net4, Location: s.Location}
}

func (r *realUbicloudAPI) CreateSubnet(ctx context.Context, name string, opts map[string]interface{}) (*UbiSubnetInfo, error) {
	location, err := r.location(opts)
	if err != nil {
		return nil, err
	}
	name = resourceName(name, opts)
	body := map[string]interface{}{}
	if v, ok := opts["firewall_id"].(string); ok && v != "" {
		body["firewall_id"] = v
	}
	var sn ubiSubnet
	if err := r.rest.do(ctx, http.MethodPost, r.path(location, "private-subnet", name), nil, body, &sn); err != nil {
		return nil, err
	}
	if sn.Name == "" {
		sn.Name = name
	}
	if sn.Location == "" {
		sn.Location = location
	}
	return sn.info(), nil
}

func (r *realUbicloudAPI) GetSubnet(ctx context.Context, ref string) (*UbiSubnetInfo, error) {
	location, name, err := r.splitRef(ref)
	if err != nil {
		return nil, err
	}
	var sn ubiSubnet
	if err := r.rest.do(ctx, http.MethodGet, r.path(location, "private-subnet", name), nil, nil, &sn); err != nil {
		if apiNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if sn.State == "deleting" || sn.State == "deleted" {
		return nil, nil
	}
	return sn.info(), nil
}

func (r *realUbicloudAPI) DeleteSubnet(ctx context.Context, ref string) error {
	return r.delete(ctx, "private-subnet", ref)
}
