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

// fakeFly imitates the Fly.io Machines API as its OpenAPI document
// describes it: the same paths, verbs, status codes and field names. It
// rejects requests the real API would reject, so a client that drifts from
// the documented shapes fails here.
type fakeFly struct {
	t        *testing.T
	mu       sync.Mutex
	apps     map[string]string // name -> org slug
	machines map[string]map[string]map[string]interface{}
	volumes  map[string]map[string]map[string]interface{}
	secrets  map[string]map[string]string
	nextID   int
	requests []string
}

func newFakeFly(t *testing.T) (*fakeFly, *httptest.Server) {
	f := &fakeFly{
		t:        t,
		apps:     map[string]string{},
		machines: map[string]map[string]map[string]interface{}{},
		volumes:  map[string]map[string]map[string]interface{}{},
		secrets:  map[string]map[string]string{},
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeFly) id(prefix string) string {
	f.nextID++
	return fmt.Sprintf("%s%04d", prefix, f.nextID)
}

func (f *fakeFly) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.RequestURI())

	reply := func(status int, v interface{}) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	fail := func(status int, msg string) { reply(status, map[string]string{"error": msg}) }

	if r.Header.Get("Authorization") != "Bearer fly-token" {
		fail(http.StatusUnauthorized, "unauthorized")
		return
	}
	var body map[string]interface{}
	if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			fail(http.StatusBadRequest, "invalid JSON")
			return
		}
	}
	// allowed fails the request when the body has a field the documented
	// request schema does not.
	allowed := func(fields ...string) bool {
		for key := range body {
			known := false
			for _, f := range fields {
				known = known || f == key
			}
			if !known {
				fail(http.StatusBadRequest, "unknown field "+key)
				return false
			}
		}
		return true
	}

	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if parts[0] != "apps" {
		fail(http.StatusNotFound, "not found")
		return
	}

	// /apps
	if len(parts) == 1 {
		if r.Method != http.MethodPost || !allowed("name", "org_slug", "network", "enable_subdomains", "idempotency_key") {
			return
		}
		name, _ := body["name"].(string)
		org, _ := body["org_slug"].(string)
		if name == "" || org == "" {
			fail(http.StatusBadRequest, "name and org_slug are required")
			return
		}
		if _, taken := f.apps[name]; taken {
			fail(http.StatusUnprocessableEntity, "name_taken")
			return
		}
		f.apps[name] = org
		reply(http.StatusCreated, map[string]interface{}{"id": name, "created_at": 1})
		return
	}

	app := parts[1]
	org, exists := f.apps[app]
	if !exists {
		fail(http.StatusNotFound, "app not found")
		return
	}

	// /apps/{app}
	if len(parts) == 2 {
		switch r.Method {
		case http.MethodGet:
			reply(http.StatusOK, map[string]interface{}{
				"id": app, "name": app, "status": "deployed",
				"organization": map[string]string{"name": "Org", "slug": org},
			})
		case http.MethodDelete:
			delete(f.apps, app)
			reply(http.StatusAccepted, nil)
		default:
			fail(http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}

	kind, id := parts[2], ""
	if len(parts) > 3 {
		id = parts[3]
	}
	switch kind {
	case "machines":
		store := f.machines[app]
		if store == nil {
			store = map[string]map[string]interface{}{}
			f.machines[app] = store
		}
		switch {
		case id == "" && r.Method == http.MethodPost:
			if !allowed("config", "name", "region", "lease_ttl", "skip_launch", "skip_secrets", "skip_service_registration", "min_secrets_version") {
				return
			}
			config, _ := body["config"].(map[string]interface{})
			if image, _ := config["image"].(string); image == "" {
				fail(http.StatusBadRequest, "config.image is required")
				return
			}
			m := map[string]interface{}{
				"id": f.id("m"), "name": body["name"], "region": body["region"], "state": "started", "config": config,
			}
			store[m["id"].(string)] = m
			reply(http.StatusOK, m)
		case id != "" && store[id] == nil:
			fail(http.StatusNotFound, "machine not found")
		case r.Method == http.MethodGet:
			reply(http.StatusOK, store[id])
		case r.Method == http.MethodPost:
			if !allowed("config", "name", "region", "current_version", "lease_ttl", "skip_launch", "skip_secrets", "skip_service_registration", "min_secrets_version") {
				return
			}
			// The real API replaces the whole config.
			store[id]["config"] = body["config"]
			if name, ok := body["name"].(string); ok {
				store[id]["name"] = name
			}
			reply(http.StatusOK, store[id])
		case r.Method == http.MethodDelete:
			if store[id]["state"] == "started" && r.URL.Query().Get("force") != "true" {
				fail(http.StatusPreconditionFailed, "machine is running; stop it or use force")
				return
			}
			delete(store, id)
			reply(http.StatusOK, map[string]bool{"ok": true})
		default:
			fail(http.StatusMethodNotAllowed, "method not allowed")
		}

	case "volumes":
		store := f.volumes[app]
		if store == nil {
			store = map[string]map[string]interface{}{}
			f.volumes[app] = store
		}
		switch {
		case id == "" && r.Method == http.MethodPost:
			if !allowed("name", "region", "size_gb", "encrypted", "fstype", "snapshot_id", "source_volume_id",
				"snapshot_retention", "require_unique_zone", "unique_zone_app_wide", "auto_backup_enabled", "compute", "compute_image") {
				return
			}
			if name, _ := body["name"].(string); name == "" {
				fail(http.StatusBadRequest, "name is required")
				return
			}
			v := map[string]interface{}{
				"id": f.id("vol_"), "name": body["name"], "region": body["region"], "size_gb": body["size_gb"], "state": "created",
			}
			store[v["id"].(string)] = v
			reply(http.StatusOK, v)
		case id != "" && store[id] == nil:
			fail(http.StatusNotFound, "volume not found")
		case r.Method == http.MethodGet:
			reply(http.StatusOK, store[id])
		case r.Method == http.MethodDelete:
			// A deleted volume stays visible while it waits to be destroyed.
			store[id]["state"] = "pending_destroy"
			reply(http.StatusOK, store[id])
		default:
			fail(http.StatusMethodNotAllowed, "method not allowed")
		}

	case "secrets":
		store := f.secrets[app]
		if store == nil {
			store = map[string]string{}
			f.secrets[app] = store
		}
		switch {
		case id == "" && r.Method == http.MethodGet:
			list := []map[string]string{}
			for name, value := range store {
				list = append(list, map[string]string{
					"name": name, "digest": fmt.Sprintf("d%d", len(value)), "created_at": "2026-01-02T03:04:05Z",
				})
			}
			reply(http.StatusOK, map[string]interface{}{"secrets": list})
		case id != "" && r.Method == http.MethodPost:
			if !allowed("value") {
				return
			}
			value, ok := body["value"].(string)
			if !ok {
				fail(http.StatusBadRequest, "value is required")
				return
			}
			store[id] = value
			reply(http.StatusCreated, map[string]interface{}{"name": id, "version": 1})
		case id != "" && r.Method == http.MethodDelete:
			if _, ok := store[id]; !ok {
				fail(http.StatusNotFound, "secret not found")
				return
			}
			delete(store, id)
			reply(http.StatusOK, map[string]int{"version": 2})
		default:
			fail(http.StatusMethodNotAllowed, "method not allowed")
		}

	default:
		fail(http.StatusNotFound, "not found")
	}
}

func flyProviderFor(srv *httptest.Server, token string) *FlyProvider {
	p := NewFlyProvider(map[string]interface{}{"api_token": token, "org": "acme", "region": "sea"})
	api := newRealFlyAPI(srv.Client(), srv.URL, token)
	api.rest.sleep = func(context.Context, time.Duration) error { return nil }
	p.api = api
	return p
}

func flyArgs(rtype, name string, inputs core.Inputs) core.ResourceArgs {
	return core.ResourceArgs{Type: core.ResourceType(rtype), Name: name, Inputs: inputs}
}

// The whole life of every Fly resource type, through the provider and the
// real client: create, read back, update, delete, and read after delete.
func TestFlyLifecycleThroughTheRealClient(t *testing.T) {
	fake, srv := newFakeFly(t)
	p := flyProviderFor(srv, "fly-token")
	ctx := context.Background()

	// App
	app, err := p.Create(ctx, flyArgs("fly:app", "web", core.Inputs{"name": "acme-web"}))
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	if fake.apps["acme-web"] != "acme" {
		t.Errorf("app should be created in the configured org; server has %v", fake.apps)
	}
	read, err := p.Read(ctx, app.ID, app.ExternalID)
	if err != nil || read == nil || read.Inputs["org"] != "acme" {
		t.Fatalf("read app: %+v, %v", read, err)
	}

	// Machine
	machine, err := p.Create(ctx, flyArgs("fly:machine", "worker", core.Inputs{
		"app": "acme-web", "image": "registry.example/worker:1", "cpus": 2, "memory": 512,
	}))
	if err != nil {
		t.Fatalf("create machine: %v", err)
	}
	if !strings.HasPrefix(machine.ExternalID, "acme-web/") {
		t.Fatalf("machine external ID %q must include the app, or it cannot be read back", machine.ExternalID)
	}
	read, err = p.Read(ctx, machine.ID, machine.ExternalID)
	if err != nil || read == nil {
		t.Fatalf("read machine: %+v, %v", read, err)
	}
	if read.Inputs["image"] != "registry.example/worker:1" || read.Inputs["cpus"] != 2 || read.Inputs["memory"] != 512 || read.Inputs["region"] != "sea" {
		t.Errorf("machine read back as %+v", read.Inputs)
	}

	// Someone configured the Machine outside Gecko. An update must keep that.
	machineID := strings.TrimPrefix(machine.ExternalID, "acme-web/")
	fake.machines["acme-web"][machineID]["config"].(map[string]interface{})["env"] = map[string]interface{}{"MODE": "prod"}
	updated, err := p.Update(ctx, read, flyArgs("fly:machine", "worker", core.Inputs{
		"app": "acme-web", "image": "registry.example/worker:2", "cpus": 2, "memory": 1024,
	}))
	if err != nil {
		t.Fatalf("update machine: %v", err)
	}
	if updated.Inputs["image"] != "registry.example/worker:2" || updated.Inputs["memory"] != 1024 {
		t.Errorf("machine after update: %+v", updated.Inputs)
	}
	config := fake.machines["acme-web"][machineID]["config"].(map[string]interface{})
	if env, _ := config["env"].(map[string]interface{}); env["MODE"] != "prod" {
		t.Errorf("update wiped settings Gecko does not manage: config is now %v", config)
	}

	// Volume
	volume, err := p.Create(ctx, flyArgs("fly:volume", "data", core.Inputs{"app": "acme-web", "size_gb": 10}))
	if err != nil {
		t.Fatalf("create volume: %v", err)
	}
	read, err = p.Read(ctx, volume.ID, volume.ExternalID)
	if err != nil || read == nil || read.Inputs["size_gb"] != 10 || read.Inputs["name"] != "data" {
		t.Fatalf("read volume: %+v, %v", read, err)
	}

	// Secret
	secret, err := p.Create(ctx, flyArgs("fly:secret", "db-url", core.Inputs{"app": "acme-web", "key": "DATABASE_URL", "value": "postgres://x"}))
	if err != nil {
		t.Fatalf("create secret: %v", err)
	}
	if fake.secrets["acme-web"]["DATABASE_URL"] != "postgres://x" {
		t.Errorf("secret was not stored: %v", fake.secrets)
	}
	read, err = p.Read(ctx, secret.ID, secret.ExternalID)
	if err != nil || read == nil {
		t.Fatalf("read secret: %+v, %v", read, err)
	}
	if _, leaked := read.Inputs["value"]; leaked {
		t.Error("a secret read back from the API must not carry a value")
	}
	if _, err := p.Update(ctx, read, flyArgs("fly:secret", "db-url", core.Inputs{"app": "acme-web", "key": "DATABASE_URL", "value": "postgres://y"})); err != nil {
		t.Fatalf("update secret: %v", err)
	}
	if fake.secrets["acme-web"]["DATABASE_URL"] != "postgres://y" {
		t.Errorf("secret was not updated: %v", fake.secrets)
	}

	// Delete everything; afterwards each reads as gone, and deleting again
	// is not an error.
	for _, st := range []*core.ResourceState{secret, volume, machine} {
		if err := p.Delete(ctx, st); err != nil {
			t.Fatalf("delete %s: %v", st.ID, err)
		}
		gone, err := p.Read(ctx, st.ID, st.ExternalID)
		if err != nil || gone != nil {
			t.Errorf("%s after delete: %+v, %v (want nil, nil)", st.ID, gone, err)
		}
	}
	if err := p.Delete(ctx, machine); err != nil {
		t.Errorf("deleting a machine that is already gone must succeed: %v", err)
	}
	if err := p.Delete(ctx, app); err != nil {
		t.Fatalf("delete app: %v", err)
	}
	if gone, err := p.Read(ctx, app.ID, app.ExternalID); err != nil || gone != nil {
		t.Errorf("app after delete: %+v, %v", gone, err)
	}
	if err := p.Delete(ctx, app); err != nil {
		t.Errorf("deleting an app that is already gone must succeed: %v", err)
	}
}

func TestFlyErrorsAreExplained(t *testing.T) {
	fake, srv := newFakeFly(t)
	ctx := context.Background()
	p := flyProviderFor(srv, "fly-token")

	if _, err := p.Create(ctx, flyArgs("fly:app", "web", core.Inputs{"name": "taken"})); err != nil {
		t.Fatal(err)
	}
	_, err := p.Create(ctx, flyArgs("fly:app", "web2", core.Inputs{"name": "taken"}))
	if err == nil || !strings.Contains(err.Error(), "already taken") {
		t.Errorf("a taken app name should be explained, got %v", err)
	}

	_, err = p.Create(ctx, flyArgs("fly:machine", "m", core.Inputs{"app": "taken"}))
	if err == nil || !strings.Contains(err.Error(), "image") {
		t.Errorf("a machine without an image should be refused before calling the API, got %v", err)
	}
	for _, req := range fake.requests {
		if strings.Contains(req, "/machines") {
			t.Errorf("no machine request should have been sent, saw %s", req)
		}
	}

	_, err = p.Create(ctx, flyArgs("fly:machine", "m", core.Inputs{"app": "no-such-app", "image": "x"}))
	if err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Errorf("creating in a missing app must be an error, got %v", err)
	}

	bad := flyProviderFor(srv, "wrong-token")
	_, err = bad.Read(ctx, "fly:app::web", "taken")
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Errorf("a refused token must be an error, never 'not found'; got %v", err)
	}
	if err != nil && strings.Contains(err.Error(), "wrong-token") {
		t.Errorf("error leaks the token: %v", err)
	}
}

func TestFlyAcceptsEitherCredentialFieldName(t *testing.T) {
	for _, key := range []string{"api_token", "token"} {
		p := NewFlyProvider(nil)
		if err := p.Configure(context.Background(), map[string]interface{}{key: "abc"}); err != nil {
			t.Fatal(err)
		}
		if p.apiToken != "abc" {
			t.Errorf("habitat field %q was not read as the credential", key)
		}
	}
}

func TestFlyProviderRequiresAToken(t *testing.T) {
	p := NewFlyProvider(nil)
	_, err := p.Create(context.Background(), flyArgs("fly:app", "web", nil))
	if err == nil || !strings.Contains(err.Error(), "api_token") {
		t.Errorf("want an error naming api_token, got %v", err)
	}
}
