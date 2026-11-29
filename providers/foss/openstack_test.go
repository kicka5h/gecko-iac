package foss

import (
	"context"
	"encoding/base64"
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

// fakeOpenStack imitates the pieces of an OpenStack cloud the provider
// uses: Keystone v3 (password and application-credential login, the service
// catalog), Nova, Neutron, Cinder and Glance, each under its own path as a
// catalog would list them, with the wrapped request and response bodies and
// the status codes the real services use.
type fakeOpenStack struct {
	mu       sync.Mutex
	url      string
	tokens   map[string]bool
	logins   int
	nextID   int
	servers  map[string]map[string]interface{}
	polls    map[string]int
	network  map[string]map[string]map[string]interface{} // collection -> id -> object
	volumes  map[string]map[string]interface{}
	requests []string
	// failBuild makes the next server end in ERROR.
	failBuild bool
	// lastServerBody is the "server" object of the last create request.
	lastServerBody map[string]interface{}
}

func newFakeOpenStack(t *testing.T) *fakeOpenStack {
	f := &fakeOpenStack{
		tokens:  map[string]bool{},
		servers: map[string]map[string]interface{}{},
		polls:   map[string]int{},
		network: map[string]map[string]map[string]interface{}{"networks": {}, "subnets": {}, "security-groups": {}},
		volumes: map[string]map[string]interface{}{},
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

func (f *fakeOpenStack) id(prefix string) string {
	f.nextID++
	return fmt.Sprintf("%s-%04d", prefix, f.nextID)
}

func (f *fakeOpenStack) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
	var body map[string]interface{}
	if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
		_ = json.Unmarshal(raw, &body)
	}
	path := r.URL.Path

	// ── Keystone ──
	if path == "/identity/v3/auth/tokens" && r.Method == http.MethodPost {
		auth, _ := body["auth"].(map[string]interface{})
		identity, _ := auth["identity"].(map[string]interface{})
		ok := false
		if pw, isPW := identity["password"].(map[string]interface{}); isPW {
			user, _ := pw["user"].(map[string]interface{})
			domain, _ := user["domain"].(map[string]interface{})
			scope, _ := auth["scope"].(map[string]interface{})
			project, _ := scope["project"].(map[string]interface{})
			ok = user["name"] == "gecko" && user["password"] == "pw" && domain["name"] == "Default" && project["name"] == "lab"
		}
		if ac, isAC := identity["application_credential"].(map[string]interface{}); isAC {
			ok = ac["id"] == "ac-id" && ac["secret"] == "ac-secret"
		}
		if !ok {
			reply(http.StatusUnauthorized, map[string]interface{}{"error": map[string]interface{}{
				"code": 401, "title": "Unauthorized", "message": "The request you have made requires authentication.",
			}})
			return
		}
		f.logins++
		token := fmt.Sprintf("token-%d", f.logins)
		f.tokens[token] = true
		endpoint := func(serviceType, sub string) map[string]interface{} {
			return map[string]interface{}{"type": serviceType, "endpoints": []map[string]interface{}{
				{"interface": "public", "region": "RegionOne", "region_id": "RegionOne", "url": f.url + sub},
				{"interface": "public", "region": "RegionTwo", "region_id": "RegionTwo", "url": "http://other-region.invalid" + sub},
				{"interface": "internal", "region": "RegionOne", "region_id": "RegionOne", "url": "http://internal.invalid" + sub},
			}}
		}
		w.Header().Set("X-Subject-Token", token)
		reply(http.StatusCreated, map[string]interface{}{"token": map[string]interface{}{
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"catalog": []map[string]interface{}{
				endpoint("compute", "/compute/v2.1"),
				endpoint("network", "/network"),
				endpoint("volumev3", "/volume/v3/project-1"),
				endpoint("image", "/image"),
			},
		}})
		return
	}

	if !f.tokens[r.Header.Get("X-Auth-Token")] {
		reply(http.StatusUnauthorized, map[string]interface{}{"error": map[string]interface{}{"message": "The request you have made requires authentication."}})
		return
	}
	notFound := func(kind string) {
		reply(http.StatusNotFound, map[string]interface{}{"itemNotFound": map[string]interface{}{"code": 404, "message": kind + " could not be found."}})
	}

	switch {
	// ── Nova ──
	case path == "/compute/v2.1/flavors" && r.Method == http.MethodGet:
		reply(http.StatusOK, map[string]interface{}{"flavors": []map[string]string{
			{"id": "flv-small", "name": "m1.small"}, {"id": "flv-medium", "name": "m1.medium"},
		}})

	case path == "/compute/v2.1/servers" && r.Method == http.MethodPost:
		server, _ := body["server"].(map[string]interface{})
		f.lastServerBody = server
		if server["flavorRef"] == nil || server["imageRef"] == nil || server["name"] == nil {
			reply(http.StatusBadRequest, map[string]interface{}{"badRequest": map[string]interface{}{"code": 400, "message": "Invalid input for field/attribute server."}})
			return
		}
		id := f.id("srv")
		obj := map[string]interface{}{
			"id": id, "name": server["name"], "status": "BUILD",
			"flavor": map[string]interface{}{"id": server["flavorRef"]},
			"image":  map[string]interface{}{"id": server["imageRef"]},
		}
		if f.failBuild {
			obj["status"] = "ERROR"
			obj["fault"] = map[string]interface{}{"code": 500, "message": "No valid host was found."}
			f.failBuild = false
		}
		f.servers[id] = obj
		reply(http.StatusAccepted, map[string]interface{}{"server": map[string]interface{}{"id": id}})

	case strings.HasPrefix(path, "/compute/v2.1/servers/"):
		id := strings.TrimPrefix(path, "/compute/v2.1/servers/")
		obj, ok := f.servers[id]
		if !ok {
			notFound("Instance " + id)
			return
		}
		switch r.Method {
		case http.MethodGet:
			// A server takes a couple of polls to finish building.
			if obj["status"] == "BUILD" {
				f.polls[id]++
				if f.polls[id] >= 2 {
					obj["status"] = "ACTIVE"
					obj["addresses"] = map[string]interface{}{"app-network": []map[string]interface{}{
						{"addr": "fd00::5", "version": 6, "OS-EXT-IPS:type": "fixed"},
						{"addr": "10.0.1.5", "version": 4, "OS-EXT-IPS:type": "fixed"},
						{"addr": "203.0.113.20", "version": 4, "OS-EXT-IPS:type": "floating"},
					}}
				}
			}
			reply(http.StatusOK, map[string]interface{}{"server": obj})
		case http.MethodPut:
			server, _ := body["server"].(map[string]interface{})
			obj["name"] = server["name"]
			reply(http.StatusOK, map[string]interface{}{"server": obj})
		case http.MethodDelete:
			delete(f.servers, id)
			w.WriteHeader(http.StatusNoContent)
		}

	// ── Glance ──
	case path == "/image/v2/images" && r.Method == http.MethodGet:
		images := []map[string]string{}
		switch r.URL.Query().Get("name") {
		case "ubuntu-22.04":
			images = append(images, map[string]string{"id": "img-ubuntu", "name": "ubuntu-22.04"})
		case "duplicate":
			images = append(images, map[string]string{"id": "img-a", "name": "duplicate"}, map[string]string{"id": "img-b", "name": "duplicate"})
		}
		reply(http.StatusOK, map[string]interface{}{"images": images})

	// ── Neutron ──
	case strings.HasPrefix(path, "/network/v2.0/"):
		parts := strings.Split(strings.TrimPrefix(path, "/network/v2.0/"), "/")
		collection := parts[0]
		store, ok := f.network[collection]
		if !ok {
			notFound(collection)
			return
		}
		wrapper := map[string]string{"networks": "network", "subnets": "subnet", "security-groups": "security_group"}[collection]
		if len(parts) == 1 && r.Method == http.MethodPost {
			in, _ := body[wrapper].(map[string]interface{})
			if in == nil {
				reply(http.StatusBadRequest, map[string]interface{}{"NeutronError": map[string]interface{}{"type": "HTTPBadRequest", "message": "Body must be wrapped in " + wrapper}})
				return
			}
			if collection == "subnets" {
				if _, exists := f.network["networks"][fmt.Sprint(in["network_id"])]; !exists {
					reply(http.StatusNotFound, map[string]interface{}{"NeutronError": map[string]interface{}{"type": "NetworkNotFound", "message": fmt.Sprintf("Network %v could not be found.", in["network_id"])}})
					return
				}
				if in["ip_version"] == nil || in["cidr"] == nil {
					reply(http.StatusBadRequest, map[string]interface{}{"NeutronError": map[string]interface{}{"type": "HTTPBadRequest", "message": "ip_version and cidr are required"}})
					return
				}
			}
			in["id"] = f.id(wrapper)
			if collection == "networks" {
				in["status"] = "ACTIVE"
			}
			store[in["id"].(string)] = in
			reply(http.StatusCreated, map[string]interface{}{wrapper: in})
			return
		}
		if len(parts) == 2 {
			obj, exists := store[parts[1]]
			if !exists {
				reply(http.StatusNotFound, map[string]interface{}{"NeutronError": map[string]interface{}{"type": "NotFound", "message": parts[1] + " could not be found."}})
				return
			}
			switch r.Method {
			case http.MethodGet:
				reply(http.StatusOK, map[string]interface{}{wrapper: obj})
			case http.MethodDelete:
				if collection == "networks" {
					for _, sn := range f.network["subnets"] {
						if sn["network_id"] == parts[1] {
							reply(http.StatusConflict, map[string]interface{}{"NeutronError": map[string]interface{}{"type": "NetworkInUse", "message": "Unable to complete operation on network. There are one or more ports still in use on the network."}})
							return
						}
					}
				}
				delete(store, parts[1])
				w.WriteHeader(http.StatusNoContent)
			}
			return
		}
		notFound(path)

	// ── Cinder ──
	case path == "/volume/v3/project-1/volumes" && r.Method == http.MethodPost:
		in, _ := body["volume"].(map[string]interface{})
		if in == nil || in["size"] == nil {
			reply(http.StatusBadRequest, map[string]interface{}{"badRequest": map[string]interface{}{"message": "Invalid input for field/attribute volume."}})
			return
		}
		in["id"] = f.id("vol")
		in["status"] = "creating"
		f.volumes[in["id"].(string)] = in
		reply(http.StatusAccepted, map[string]interface{}{"volume": in})

	case strings.HasPrefix(path, "/volume/v3/project-1/volumes/"):
		id := strings.TrimPrefix(path, "/volume/v3/project-1/volumes/")
		obj, ok := f.volumes[id]
		if !ok {
			notFound("Volume " + id)
			return
		}
		switch r.Method {
		case http.MethodGet:
			reply(http.StatusOK, map[string]interface{}{"volume": obj})
			if obj["status"] == "creating" {
				obj["status"] = "available"
			}
		case http.MethodDelete:
			delete(f.volumes, id)
			w.WriteHeader(http.StatusAccepted)
		}

	default:
		notFound(path)
	}
}

func openstackProviderFor(t *testing.T, f *fakeOpenStack, extra map[string]interface{}) *OpenStackProvider {
	t.Helper()
	config := map[string]interface{}{
		"auth_url": f.url + "/identity", "username": "gecko", "password": "pw",
		"tenant_name": "lab", "region": "RegionOne", "domain_name": "Default",
	}
	for k, v := range extra {
		if v == nil {
			delete(config, k)
		} else {
			config[k] = v
		}
	}
	p := NewOpenStackProvider(config)
	api, err := newRealOpenStackAPI(p.settings)
	if err != nil {
		t.Fatal(err)
	}
	api.sleep = func(context.Context, time.Duration) error { return nil }
	p.api = api
	return p
}

func osArgs(rtype, name string, inputs core.Inputs) core.ResourceArgs {
	return core.ResourceArgs{Type: core.ResourceType(rtype), Name: name, Inputs: inputs}
}

func TestOpenStackLifecycleThroughTheRealClient(t *testing.T) {
	fake := newFakeOpenStack(t)
	p := openstackProviderFor(t, fake, nil)
	ctx := context.Background()
	mustCreate := func(rtype, name string, inputs core.Inputs) *core.ResourceState {
		t.Helper()
		st, err := p.Create(ctx, osArgs(rtype, name, inputs))
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		read, err := p.Read(ctx, st.ID, st.ExternalID)
		if err != nil || read == nil {
			t.Fatalf("read %s: %+v, %v", name, read, err)
		}
		return st
	}

	net := mustCreate("openstack:network", "app-net", core.Inputs{"name": "app-network"})
	subnet := mustCreate("openstack:subnet", "app-subnet", core.Inputs{"network_id": net.Outputs["id"], "cidr": "10.0.1.0/24"})
	if got := fake.network["subnets"][subnet.ExternalID]; fmt.Sprint(got["ip_version"]) != "4" {
		t.Errorf("subnet was sent as %v; ip_version should follow the CIDR", got)
	}
	group := mustCreate("openstack:security_group", "web-sg", core.Inputs{"name": "web", "description": "http and ssh"})
	volume := mustCreate("openstack:volume", "data", core.Inputs{"size": 50})

	// The instance names its flavor and image; Gecko resolves them to IDs
	// and waits for the build to finish.
	instance := mustCreate("openstack:instance", "web-01", core.Inputs{
		"flavor": "m1.medium", "image": "ubuntu-22.04", "network": net.Outputs["id"],
		"security_groups": []interface{}{"web"}, "key_name": "deploy", "user_data": "#cloud-config\n",
	})
	sent := fake.lastServerBody
	if sent["flavorRef"] != "flv-medium" || sent["imageRef"] != "img-ubuntu" {
		t.Errorf("flavor and image names were not resolved: %v", sent)
	}
	if nets, _ := sent["networks"].([]interface{}); len(nets) != 1 || nets[0].(map[string]interface{})["uuid"] != net.Outputs["id"] {
		t.Errorf("network was sent as %v", sent["networks"])
	}
	if decoded, _ := base64.StdEncoding.DecodeString(fmt.Sprint(sent["user_data"])); string(decoded) != "#cloud-config\n" {
		t.Errorf("user_data must be sent base64-encoded, got %v", sent["user_data"])
	}
	if instance.Outputs["ipv4"] != "10.0.1.5" || instance.Outputs["floating_ipv4"] != "203.0.113.20" {
		t.Errorf("instance outputs = %v", instance.Outputs)
	}

	// A rename is applied; a different flavor is refused with a reason.
	read, _ := p.Read(ctx, instance.ID, instance.ExternalID)
	if _, err := p.Update(ctx, read, osArgs("openstack:instance", "web-01", core.Inputs{"name": "web-01b", "flavor_id": "flv-medium"})); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if fake.servers[instance.ExternalID]["name"] != "web-01b" {
		t.Errorf("rename did not reach the cloud: %v", fake.servers[instance.ExternalID])
	}
	if _, err := p.Update(ctx, read, osArgs("openstack:instance", "web-01", core.Inputs{"flavor_id": "flv-small"})); err == nil || !strings.Contains(err.Error(), "cannot be changed in place") {
		t.Errorf("a flavor change must be refused with an explanation, got %v", err)
	}

	// Reading back must not make an unchanged instance look changed.
	diff, err := p.Diff(ctx, read, osArgs("openstack:instance", "web-01", core.Inputs{"flavor": "m1.medium", "image": "ubuntu-22.04"}))
	if err != nil || diff.Kind != core.ChangeNoOp {
		t.Errorf("an unchanged instance plans as %v with %+v (%v)", diff.Kind, diff.Changes, err)
	}

	// A network that still has a subnet cannot be removed; the cloud's
	// reason reaches the user.
	if err := p.Delete(ctx, net); err == nil || !strings.Contains(err.Error(), "still in use") {
		t.Errorf("deleting a network in use should carry the cloud's reason, got %v", err)
	}

	for _, st := range []*core.ResourceState{instance, volume, group, subnet, net} {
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
	if fake.logins != 1 {
		t.Errorf("logged in %d times; one token should serve the whole run", fake.logins)
	}
}

func TestOpenStackLogsInAgainWhenTheTokenIsRejected(t *testing.T) {
	fake := newFakeOpenStack(t)
	p := openstackProviderFor(t, fake, nil)
	ctx := context.Background()
	net, err := p.Create(ctx, osArgs("openstack:network", "n", nil))
	if err != nil {
		t.Fatal(err)
	}
	// The cloud revokes the token (it expired, or an operator rotated it).
	fake.mu.Lock()
	fake.tokens = map[string]bool{}
	fake.mu.Unlock()
	if read, err := p.Read(ctx, net.ID, net.ExternalID); err != nil || read == nil {
		t.Fatalf("read after the token was revoked: %+v, %v", read, err)
	}
	if fake.logins != 2 {
		t.Errorf("logins = %d, want a second login after the rejection", fake.logins)
	}
}

func TestOpenStackApplicationCredentials(t *testing.T) {
	fake := newFakeOpenStack(t)
	p := openstackProviderFor(t, fake, map[string]interface{}{
		"username": nil, "password": nil, "tenant_name": nil,
		"application_credential_id": "ac-id", "application_credential_secret": "ac-secret",
	})
	if _, err := p.Create(context.Background(), osArgs("openstack:network", "n", nil)); err != nil {
		t.Fatalf("create with an application credential: %v", err)
	}
}

func TestOpenStackBuildFailuresAndBadInputAreExplained(t *testing.T) {
	fake := newFakeOpenStack(t)
	p := openstackProviderFor(t, fake, nil)
	ctx := context.Background()

	fake.failBuild = true
	_, err := p.Create(ctx, osArgs("openstack:instance", "web", core.Inputs{"flavor": "m1.small", "image": "ubuntu-22.04"}))
	if err == nil || !strings.Contains(err.Error(), "No valid host was found") {
		t.Errorf("a failed build must carry the cloud's reason, got %v", err)
	}

	for want, inputs := range map[string]core.Inputs{
		`no flavor named "m1.huge"`: {"flavor": "m1.huge", "image": "ubuntu-22.04"},
		`no image named "missing"`:  {"flavor": "m1.small", "image": "missing"},
		`2 images are named`:        {"flavor": "m1.small", "image": "duplicate"},
		`needs flavor`:              {"image": "ubuntu-22.04"},
	} {
		_, err := p.Create(ctx, osArgs("openstack:instance", "web", inputs))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("inputs %v: want error containing %q, got %v", inputs, want, err)
		}
	}

	_, err = p.Create(ctx, osArgs("openstack:subnet", "s", core.Inputs{"network_id": "no-such-net", "cidr": "10.9.0.0/24"}))
	if err == nil || !strings.Contains(err.Error(), "could not be found") {
		t.Errorf("the network service's reason should reach the user, got %v", err)
	}
	if _, err := p.Create(ctx, osArgs("openstack:volume", "v", nil)); err == nil || !strings.Contains(err.Error(), "size") {
		t.Errorf("a volume without a size should be refused, got %v", err)
	}
}

func TestOpenStackLoginProblemsAreExplained(t *testing.T) {
	fake := newFakeOpenStack(t)
	ctx := context.Background()

	bad := openstackProviderFor(t, fake, map[string]interface{}{"password": "wrong"})
	_, err := bad.Create(ctx, osArgs("openstack:network", "n", nil))
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") || !strings.Contains(err.Error(), "requires authentication") {
		t.Errorf("a refused login must be explained, got %v", err)
	}
	if err != nil && strings.Contains(err.Error(), "wrong") {
		t.Errorf("error leaks the password: %v", err)
	}

	elsewhere := openstackProviderFor(t, fake, map[string]interface{}{"region": "RegionNine"})
	_, err = elsewhere.Create(ctx, osArgs("openstack:network", "n", nil))
	if err == nil || !strings.Contains(err.Error(), "RegionNine") {
		t.Errorf("an unknown region should be named, got %v", err)
	}

	for _, missing := range []string{"auth_url", "password", "tenant_name"} {
		p := openstackProviderFor(t, fake, map[string]interface{}{missing: nil})
		if _, err := p.Create(ctx, osArgs("openstack:network", "n", nil)); err == nil {
			t.Errorf("a habitat without %s must be refused", missing)
		}
	}
}
