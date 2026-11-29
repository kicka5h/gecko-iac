package foss

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gecko-iac/gecko/internal/core"
)

// fakeUbicloud imitates the Ubicloud API as its OpenAPI document describes
// it: location-scoped paths addressed by name, the documented request
// fields (anything else is rejected, as the real API does), a 204 on
// delete, and the nested error object.
type fakeUbicloud struct {
	mu       sync.Mutex
	objects  map[string]map[string]interface{} // "location/kind/name" -> object
	nextID   int
	requests []string
	lingerVM bool // a deleted VM stays visible in state "deleting"
}

const ubiProject = "pj0123456789abcdefghjkmnpq"

var ubiAllowedFields = map[string][]string{
	"vm":             {"public_key", "size", "boot_image", "unix_user", "private_subnet_id", "init_script", "gpu", "storage_size", "enable_ip4"},
	"firewall":       {"description"},
	"private-subnet": {"firewall_id"},
}

func newFakeUbicloud(t *testing.T) (*fakeUbicloud, *httptest.Server) {
	f := &fakeUbicloud{objects: map[string]map[string]interface{}{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeUbicloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)

	reply := func(status int, v interface{}) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	fail := func(status int, kind, msg string) {
		reply(status, map[string]interface{}{"error": map[string]interface{}{"code": status, "type": kind, "message": msg, "details": nil}})
	}

	if r.Header.Get("Authorization") != "Bearer ubi-token" {
		fail(http.StatusUnauthorized, "InvalidCredentials", "There was an error logging in")
		return
	}
	// /project/{id}/location/{location}/{kind}/{name}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 6 || parts[0] != "project" || parts[1] != ubiProject || parts[2] != "location" {
		fail(http.StatusNotFound, "ResourceNotFound", "Sorry, we couldn’t find the resource you’re looking for.")
		return
	}
	location, kind, name := parts[3], parts[4], parts[5]
	allowed, known := ubiAllowedFields[kind]
	if !known {
		fail(http.StatusNotFound, "ResourceNotFound", "no such resource kind")
		return
	}
	key := location + "/" + kind + "/" + name

	var body map[string]interface{}
	if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			fail(http.StatusBadRequest, "InvalidRequest", "invalid JSON")
			return
		}
	}
	for field := range body {
		ok := false
		for _, a := range allowed {
			ok = ok || a == field
		}
		if !ok {
			fail(http.StatusBadRequest, "InvalidRequest", "unknown field "+field)
			return
		}
	}

	obj, exists := f.objects[key]
	switch r.Method {
	case http.MethodPost:
		if exists {
			fail(http.StatusConflict, "InvalidRequest", name+" already exists")
			return
		}
		f.nextID++
		obj = map[string]interface{}{"name": name, "location": location}
		switch kind {
		case "vm":
			if key, _ := body["public_key"].(string); key == "" {
				fail(http.StatusBadRequest, "InvalidRequest", "public_key is required")
				return
			}
			size, _ := body["size"].(string)
			if size == "" {
				size = "standard-2"
			}
			obj["id"] = fmt.Sprintf("vm%024d", f.nextID)
			obj["state"] = "running"
			obj["size"] = size
			obj["ip4"] = "203.0.113.7"
			obj["ip6"] = "2001:db8::7"
			obj["private_ipv4"] = "10.0.0.7"
		case "firewall":
			obj["id"] = fmt.Sprintf("fw%024d", f.nextID)
			obj["description"] = body["description"]
		case "private-subnet":
			obj["id"] = fmt.Sprintf("ps%024d", f.nextID)
			obj["state"] = "available"
			obj["net4"] = "10.42.0.0/26"
			obj["net6"] = "fd00::/64"
		}
		f.objects[key] = obj
		reply(http.StatusOK, obj)
	case http.MethodGet:
		if !exists {
			fail(http.StatusNotFound, "ResourceNotFound", "Sorry, we couldn’t find the resource you’re looking for.")
			return
		}
		reply(http.StatusOK, obj)
	case http.MethodPatch:
		if !exists || kind != "firewall" {
			fail(http.StatusNotFound, "ResourceNotFound", "not found")
			return
		}
		desc, ok := body["description"].(string)
		if !ok {
			fail(http.StatusBadRequest, "InvalidRequest", "description is required")
			return
		}
		obj["description"] = desc
		reply(http.StatusOK, obj)
	case http.MethodDelete:
		if exists && kind == "vm" && f.lingerVM {
			obj["state"] = "deleting"
		} else {
			delete(f.objects, key)
		}
		// The real API answers 204 whether or not the resource existed.
		w.WriteHeader(http.StatusNoContent)
	default:
		fail(http.StatusMethodNotAllowed, "InvalidRequest", "method not allowed")
	}
}

func ubicloudProviderFor(srv *httptest.Server, token string, extra map[string]interface{}) *UbicloudProvider {
	config := map[string]interface{}{"api_token": token, "project_id": ubiProject, "location": "eu-central-h1"}
	for k, v := range extra {
		config[k] = v
	}
	p := NewUbicloudProvider(config)
	api := newRealUbicloudAPI(srv.Client(), srv.URL, p.apiToken, p.projectID, p.location)
	api.rest.sleep = func(context.Context, time.Duration) error { return nil }
	p.api = api
	return p
}

func ubiArgs(rtype, name string, inputs core.Inputs) core.ResourceArgs {
	return core.ResourceArgs{Type: core.ResourceType(rtype), Name: name, Inputs: inputs}
}

func TestUbicloudLifecycleThroughTheRealClient(t *testing.T) {
	fake, srv := newFakeUbicloud(t)
	p := ubicloudProviderFor(srv, "ubi-token", nil)
	ctx := context.Background()

	// Firewall, in the habitat's default location.
	fw, err := p.Create(ctx, ubiArgs("ubicloud:firewall", "web-fw", core.Inputs{"name": "web-firewall", "description": "http and https"}))
	if err != nil {
		t.Fatalf("create firewall: %v", err)
	}
	if fw.ExternalID != "eu-central-h1/web-firewall" {
		t.Errorf("firewall external ID = %q, want location/name", fw.ExternalID)
	}
	read, err := p.Read(ctx, fw.ID, fw.ExternalID)
	if err != nil || read == nil || read.Inputs["description"] != "http and https" {
		t.Fatalf("read firewall: %+v, %v", read, err)
	}
	updated, err := p.Update(ctx, read, ubiArgs("ubicloud:firewall", "web-fw", core.Inputs{"name": "web-firewall", "description": "web traffic"}))
	if err != nil || updated.Inputs["description"] != "web traffic" {
		t.Fatalf("update firewall: %+v, %v", updated, err)
	}

	// Subnet, in a location named on the resource. Ubicloud assigns the range.
	subnet, err := p.Create(ctx, ubiArgs("ubicloud:subnet", "app-net", core.Inputs{"location": "us-east-a2"}))
	if err != nil {
		t.Fatalf("create subnet: %v", err)
	}
	if subnet.ExternalID != "us-east-a2/app-net" {
		t.Errorf("subnet external ID = %q", subnet.ExternalID)
	}
	if subnet.Outputs["cidr"] != "10.42.0.0/26" {
		t.Errorf("the assigned range should be an output, got %v", subnet.Outputs)
	}

	// VM. Inputs that are not API fields (name, location) must not be sent.
	vm, err := p.Create(ctx, ubiArgs("ubicloud:vm", "web-01", core.Inputs{
		"size": "standard-4", "public_key": "ssh-ed25519 AAAA test", "private_subnet_id": subnet.Outputs["id"], "storage_size": 80,
	}))
	if err != nil {
		t.Fatalf("create vm: %v", err)
	}
	if vm.Outputs["ip"] != "203.0.113.7" || vm.Outputs["private_ipv4"] != "10.0.0.7" {
		t.Errorf("vm outputs = %v", vm.Outputs)
	}
	read, err = p.Read(ctx, vm.ID, vm.ExternalID)
	if err != nil || read == nil || read.Inputs["size"] != "standard-4" || read.Inputs["location"] != "eu-central-h1" {
		t.Fatalf("read vm: %+v, %v", read, err)
	}

	// Reading the VM back fills in fields the configuration did not declare.
	// That must not be planned as a change.
	diff, err := p.Diff(ctx, read, ubiArgs("ubicloud:vm", "web-01", core.Inputs{"size": "standard-4", "public_key": "ssh-ed25519 AAAA test"}))
	if err != nil || diff.Kind != core.ChangeNoOp {
		t.Errorf("an unchanged VM plans as %v with %+v", diff.Kind, diff.Changes)
	}
	diff, _ = p.Diff(ctx, read, ubiArgs("ubicloud:vm", "web-01", core.Inputs{"size": "standard-8"}))
	if diff.Kind != core.ChangeUpdate {
		t.Errorf("a different size should plan as a change, got %v", diff.Kind)
	}
	// Ubicloud cannot resize a VM; saying so beats a silent no-op.
	if _, err := p.Update(ctx, read, ubiArgs("ubicloud:vm", "web-01", core.Inputs{"size": "standard-8"})); err == nil || !strings.Contains(err.Error(), "cannot be changed") {
		t.Errorf("resizing must be refused with an explanation, got %v", err)
	}

	// Delete in dependency order; each then reads as gone and deletes again
	// without error.
	for _, st := range []*core.ResourceState{vm, subnet, fw} {
		if err := p.Delete(ctx, st); err != nil {
			t.Fatalf("delete %s: %v", st.ID, err)
		}
		if gone, err := p.Read(ctx, st.ID, st.ExternalID); err != nil || gone != nil {
			t.Errorf("%s after delete: %+v, %v", st.ID, gone, err)
		}
		if err := p.Delete(ctx, st); err != nil {
			t.Errorf("deleting %s twice: %v", st.ID, err)
		}
	}
	if len(fake.objects) != 0 {
		t.Errorf("objects left on the server: %v", fake.objects)
	}
}

func TestUbicloudADeletingVMReadsAsGone(t *testing.T) {
	fake, srv := newFakeUbicloud(t)
	fake.lingerVM = true
	p := ubicloudProviderFor(srv, "ubi-token", nil)
	ctx := context.Background()
	vm, err := p.Create(ctx, ubiArgs("ubicloud:vm", "web-01", core.Inputs{"public_key": "ssh-ed25519 AAAA test"}))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(ctx, vm); err != nil {
		t.Fatal(err)
	}
	if gone, err := p.Read(ctx, vm.ID, vm.ExternalID); err != nil || gone != nil {
		t.Errorf("a VM in state deleting should read as gone, got %+v, %v", gone, err)
	}
}

func TestUbicloudProblemsAreExplained(t *testing.T) {
	fake, srv := newFakeUbicloud(t)
	ctx := context.Background()

	p := ubicloudProviderFor(srv, "ubi-token", nil)
	_, err := p.Create(ctx, ubiArgs("ubicloud:vm", "web-01", core.Inputs{"size": "standard-2"}))
	if err == nil || !strings.Contains(err.Error(), "public_key") {
		t.Errorf("a VM without a key should be refused before calling the API, got %v", err)
	}
	if len(fake.requests) != 0 {
		t.Errorf("no request should have been sent, saw %v", fake.requests)
	}

	noLocation := ubicloudProviderFor(srv, "ubi-token", map[string]interface{}{"location": ""})
	noLocation.location = ""
	noLocation.api = newRealUbicloudAPI(srv.Client(), srv.URL, "ubi-token", ubiProject, "")
	_, err = noLocation.Create(ctx, ubiArgs("ubicloud:firewall", "fw", nil))
	if err == nil || !strings.Contains(err.Error(), "location") {
		t.Errorf("a missing location should be explained, got %v", err)
	}

	bad := ubicloudProviderFor(srv, "wrong", nil)
	_, err = bad.Read(ctx, "ubicloud:vm::web-01", "eu-central-h1/web-01")
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") || !strings.Contains(err.Error(), "InvalidCredentials") {
		t.Errorf("refused credentials must be an error carrying the API's reason, got %v", err)
	}

	for _, config := range []map[string]interface{}{{"project_id": ubiProject}, {"api_token": "x"}} {
		_, err := NewUbicloudProvider(config).Create(ctx, ubiArgs("ubicloud:firewall", "fw", nil))
		if err == nil || !strings.Contains(err.Error(), "required") {
			t.Errorf("config %v: want an error naming the missing field, got %v", config, err)
		}
	}
}

func TestUbicloudAPIAddressIsConfigurable(t *testing.T) {
	p := NewUbicloudProvider(map[string]interface{}{"api_url": "https://ubicloud.example.internal"})
	if p.apiURL != "https://ubicloud.example.internal" {
		t.Errorf("api_url was not applied: %s", p.apiURL)
	}
	if NewUbicloudProvider(nil).apiURL != ubicloudDefaultAPI {
		t.Error("the hosted API should be the default")
	}
}
