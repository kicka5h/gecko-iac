package foss

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// openstackSettings is what the habitat block provides.
type openstackSettings struct {
	AuthURL    string
	Username   string
	Password   string
	Project    string // project (tenant) name
	UserDomain string
	Region     string
	// Application credentials are an alternative to username and password.
	AppCredID     string
	AppCredSecret string
	// Interface selects which catalog endpoint to use: public (default),
	// internal or admin.
	Interface string
	// CAFile trusts a private certificate authority. Insecure turns
	// certificate checking off and is only for a lab.
	CAFile   string
	Insecure bool
	// API holds the request timeout and retry settings.
	API apiOptions
}

// realOpenStackAPI implements openstackAPI with the OpenStack REST APIs
// directly: Keystone v3 for a token and the service catalog, then Nova,
// Neutron, Cinder and Glance at the endpoints the catalog lists. No SDK is
// involved.
type realOpenStackAPI struct {
	settings openstackSettings
	client   *http.Client

	mu        sync.Mutex
	token     string
	expires   time.Time
	endpoints map[string]string // service type -> base URL

	// pollInterval and pollTimeout govern waiting for a server or volume to
	// finish building. sleep is replaced in tests.
	pollInterval time.Duration
	pollTimeout  time.Duration
	sleep        func(ctx context.Context, d time.Duration) error
}

func newRealOpenStackAPI(settings openstackSettings) (*realOpenStackAPI, error) {
	client, err := newAPIHTTPClient("openstack", settings.CAFile, settings.Insecure)
	if err != nil {
		return nil, err
	}
	// Each call sets its own deadline through the shared REST client.
	client.Timeout = 0
	return &realOpenStackAPI{
		settings:     settings,
		client:       client,
		pollInterval: 3 * time.Second,
		pollTimeout:  10 * time.Minute,
		sleep:        sleepContext,
	}, nil
}

// ── Authentication ────────────────────────────────────────────────────────────

func (r *realOpenStackAPI) identityURL() string {
	u := strings.TrimRight(r.settings.AuthURL, "/")
	if !strings.HasSuffix(u, "/v3") {
		u += "/v3"
	}
	return u
}

// authenticate obtains a token scoped to the project and records where each
// service lives.
func (r *realOpenStackAPI) authenticate(ctx context.Context) error {
	s := r.settings
	if s.AuthURL == "" {
		return errors.New("openstack: auth_url is required in the habitat block")
	}
	domain := s.UserDomain
	if domain == "" {
		domain = "Default"
	}

	var auth map[string]interface{}
	switch {
	case s.AppCredID != "":
		// An application credential is already bound to a project.
		auth = map[string]interface{}{
			"identity": map[string]interface{}{
				"methods":                []string{"application_credential"},
				"application_credential": map[string]interface{}{"id": s.AppCredID, "secret": s.AppCredSecret},
			},
		}
	case s.Username != "" && s.Password != "":
		if s.Project == "" {
			return errors.New("openstack: tenant_name (the project) is required in the habitat block")
		}
		auth = map[string]interface{}{
			"identity": map[string]interface{}{
				"methods": []string{"password"},
				"password": map[string]interface{}{"user": map[string]interface{}{
					"name": s.Username, "password": s.Password, "domain": map[string]interface{}{"name": domain},
				}},
			},
			"scope": map[string]interface{}{"project": map[string]interface{}{
				"name": s.Project, "domain": map[string]interface{}{"name": domain},
			}},
		}
	default:
		return errors.New("openstack: credentials are required in the habitat block: " +
			"username and password, or application_credential_id and application_credential_secret")
	}

	// The token arrives in a response header, which the shared REST client
	// does not expose, so this one call is made directly. Asking for a token
	// is safe to repeat, so transient failures are retried.
	payload, _ := json.Marshal(map[string]interface{}{"auth": auth})
	client := *r.client
	client.Timeout = s.API.timeout()
	var (
		body   []byte
		header http.Header
	)
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.identityURL()+"/auth/tokens", bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		resp, err := client.Do(req)
		last := attempt+1 >= s.API.attempts()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !last {
				if serr := r.sleep(ctx, retryDelay(attempt, "")); serr != nil {
					return serr
				}
				continue
			}
			var ue *url.Error
			if errors.As(err, &ue) {
				err = ue.Err
			}
			return fmt.Errorf("openstack: cannot reach the identity service at %s: %w", r.identityURL(), err)
		}
		body, err = io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
		_ = resp.Body.Close()
		if err != nil {
			return fmt.Errorf("openstack identity: reading response: %w", err)
		}
		if resp.StatusCode == http.StatusCreated {
			header = resp.Header
			break
		}
		if !last && retryable(http.MethodGet, resp.StatusCode, false) {
			if serr := r.sleep(ctx, retryDelay(attempt, resp.Header.Get("Retry-After"))); serr != nil {
				return serr
			}
			continue
		}
		return &apiError{Provider: "openstack identity", Method: http.MethodPost, Path: "/auth/tokens",
			Status: resp.StatusCode, Message: openstackErrorMessage(body)}
	}

	var parsed struct {
		Token struct {
			ExpiresAt string `json:"expires_at"`
			Catalog   []struct {
				Type      string `json:"type"`
				Endpoints []struct {
					Interface string `json:"interface"`
					Region    string `json:"region"`
					RegionID  string `json:"region_id"`
					URL       string `json:"url"`
				} `json:"endpoints"`
			} `json:"catalog"`
		} `json:"token"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return fmt.Errorf("openstack identity: the token response is not the expected JSON: %w", err)
	}
	token := header.Get("X-Subject-Token")
	if token == "" {
		return errors.New("openstack identity: the response carried no token")
	}

	iface := s.Interface
	if iface == "" {
		iface = "public"
	}
	endpoints := map[string]string{}
	for _, service := range parsed.Token.Catalog {
		for _, ep := range service.Endpoints {
			if ep.Interface != iface {
				continue
			}
			if s.Region != "" && ep.Region != s.Region && ep.RegionID != s.Region {
				continue
			}
			if _, seen := endpoints[service.Type]; !seen {
				endpoints[service.Type] = strings.TrimRight(ep.URL, "/")
			}
		}
	}
	if len(endpoints) == 0 {
		return fmt.Errorf("openstack: the service catalog has no %s endpoints for region %q. Check region and interface in the habitat block", iface, s.Region)
	}

	r.token = token
	r.endpoints = endpoints
	r.expires = time.Time{}
	if t, err := time.Parse(time.RFC3339, parsed.Token.ExpiresAt); err == nil {
		r.expires = t
	}
	return nil
}

// session returns a valid token and the endpoint of one of the given
// service types (the first that the catalog has).
func (r *realOpenStackAPI) session(ctx context.Context, forceNew bool, serviceTypes ...string) (token, endpoint string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	expired := !r.expires.IsZero() && time.Until(r.expires) < time.Minute
	if r.token == "" || forceNew || expired {
		if err := r.authenticate(ctx); err != nil {
			return "", "", err
		}
	}
	for _, t := range serviceTypes {
		if ep, ok := r.endpoints[t]; ok {
			return r.token, ep, nil
		}
	}
	return "", "", fmt.Errorf("openstack: this cloud's catalog has no %s service in region %q", serviceTypes[0], r.settings.Region)
}

func openstackErrorMessage(body []byte) string {
	// Nova and Cinder: {"badRequest": {"message": ...}}; Neutron:
	// {"NeutronError": {"message": ...}}; Keystone: {"error": {"message": ...}}.
	var wrapped map[string]json.RawMessage
	if json.Unmarshal(body, &wrapped) != nil {
		return ""
	}
	for _, raw := range wrapped {
		var inner struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &inner) == nil && inner.Message != "" {
			return inner.Message
		}
	}
	return ""
}

// call sends one request to a service, logging in again once if the token
// was rejected.
func (r *realOpenStackAPI) call(ctx context.Context, serviceTypes []string, pathPrefix, method, path string, query url.Values, in, out interface{}) error {
	for attempt := 0; ; attempt++ {
		token, endpoint, err := r.session(ctx, attempt > 0, serviceTypes...)
		if err != nil {
			return err
		}
		base := endpoint
		if pathPrefix != "" && !strings.HasSuffix(base, pathPrefix) {
			base += pathPrefix
		}
		rest := &restClient{
			provider:     "openstack " + serviceTypes[0],
			http:         r.client,
			baseURL:      base,
			authorize:    func(req *http.Request) { req.Header.Set("X-Auth-Token", token) },
			errorMessage: openstackErrorMessage,
			sleep:        r.sleep,
		}
		rest.configure(r.settings.API)
		err = rest.do(ctx, method, path, query, in, out)
		if apiStatus(err) == http.StatusUnauthorized && attempt == 0 {
			continue // the token expired or was revoked; get a new one
		}
		return err
	}
}

var (
	osCompute = []string{"compute"}
	osNetwork = []string{"network"}
	osVolume  = []string{"volumev3", "block-storage", "block-store"}
	osImage   = []string{"image"}
)

func (r *realOpenStackAPI) compute(ctx context.Context, method, path string, query url.Values, in, out interface{}) error {
	return r.call(ctx, osCompute, "", method, path, query, in, out)
}

// Neutron's catalog entry is the service root; its API lives under /v2.0.
func (r *realOpenStackAPI) network(ctx context.Context, method, path string, in, out interface{}) error {
	return r.call(ctx, osNetwork, "/v2.0", method, path, nil, in, out)
}

func (r *realOpenStackAPI) volume(ctx context.Context, method, path string, in, out interface{}) error {
	return r.call(ctx, osVolume, "", method, path, nil, in, out)
}

func optString(opts map[string]interface{}, key string) string {
	v, _ := opts[key].(string)
	return v
}

// ── Server ────────────────────────────────────────────────────────────────────

type osServer struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Flavor struct {
		ID string `json:"id"`
	} `json:"flavor"`
	// Image is an object, or an empty string for a server booted from a volume.
	Image     json.RawMessage `json:"image"`
	Addresses map[string][]struct {
		Addr    string `json:"addr"`
		Version int    `json:"version"`
		Type    string `json:"OS-EXT-IPS:type"`
	} `json:"addresses"`
	Fault struct {
		Message string `json:"message"`
	} `json:"fault"`
}

func (s *osServer) info() *ServerInfo {
	info := &ServerInfo{ID: s.ID, Name: s.Name, Status: s.Status, FlavorID: s.Flavor.ID}
	var image struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(s.Image, &image) == nil {
		info.ImageID = image.ID
	}
	for _, addrs := range s.Addresses {
		for _, a := range addrs {
			if a.Version != 4 {
				continue
			}
			if a.Type == "floating" {
				info.FloatingIPv4 = a.Addr
			} else if info.IPv4 == "" {
				info.IPv4 = a.Addr
			}
		}
	}
	return info
}

// resolveFlavor returns the flavor ID for flavor_id, or for a flavor name.
func (r *realOpenStackAPI) resolveFlavor(ctx context.Context, opts map[string]interface{}) (string, error) {
	if id := optString(opts, "flavor_id"); id != "" {
		return id, nil
	}
	name := optString(opts, "flavor")
	if name == "" {
		return "", errors.New("an instance needs flavor (a name) or flavor_id")
	}
	var list struct {
		Flavors []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"flavors"`
	}
	if err := r.compute(ctx, http.MethodGet, "/flavors", nil, nil, &list); err != nil {
		return "", err
	}
	for _, f := range list.Flavors {
		if f.Name == name || f.ID == name {
			return f.ID, nil
		}
	}
	return "", fmt.Errorf("no flavor named %q is visible to this project", name)
}

// resolveImage returns the image ID for image_id, or for an image name.
func (r *realOpenStackAPI) resolveImage(ctx context.Context, opts map[string]interface{}) (string, error) {
	if id := optString(opts, "image_id"); id != "" {
		return id, nil
	}
	name := optString(opts, "image")
	if name == "" {
		return "", errors.New("an instance needs image (a name) or image_id")
	}
	var list struct {
		Images []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"images"`
	}
	if err := r.call(ctx, osImage, "/v2", http.MethodGet, "/images", url.Values{"name": {name}}, nil, &list); err != nil {
		return "", err
	}
	switch len(list.Images) {
	case 0:
		return "", fmt.Errorf("no image named %q is visible to this project", name)
	case 1:
		return list.Images[0].ID, nil
	default:
		return "", fmt.Errorf("%d images are named %q; use image_id to say which", len(list.Images), name)
	}
}

func (r *realOpenStackAPI) CreateServer(ctx context.Context, opts map[string]interface{}) (*ServerInfo, error) {
	flavor, err := r.resolveFlavor(ctx, opts)
	if err != nil {
		return nil, err
	}
	image, err := r.resolveImage(ctx, opts)
	if err != nil {
		return nil, err
	}
	server := map[string]interface{}{"name": optString(opts, "name"), "flavorRef": flavor, "imageRef": image}

	networkID := optString(opts, "network_id")
	if networkID == "" {
		networkID = optString(opts, "network")
	}
	if networkID != "" {
		server["networks"] = []map[string]string{{"uuid": networkID}}
	}
	if groups, ok := opts["security_groups"].([]interface{}); ok && len(groups) > 0 {
		list := make([]map[string]string, 0, len(groups))
		for _, g := range groups {
			if name, ok := g.(string); ok && name != "" {
				list = append(list, map[string]string{"name": name})
			}
		}
		server["security_groups"] = list
	}
	if v := optString(opts, "key_name"); v != "" {
		server["key_name"] = v
	}
	if v := optString(opts, "availability_zone"); v != "" {
		server["availability_zone"] = v
	}
	if v := optString(opts, "user_data"); v != "" {
		server["user_data"] = base64.StdEncoding.EncodeToString([]byte(v))
	}

	var created struct {
		Server osServer `json:"server"`
	}
	if err := r.compute(ctx, http.MethodPost, "/servers", nil, map[string]interface{}{"server": server}, &created); err != nil {
		return nil, err
	}
	if created.Server.ID == "" {
		return nil, errors.New("openstack compute: the create response did not include a server id")
	}
	return r.waitForServer(ctx, created.Server.ID)
}

// waitForServer polls until a new server is ACTIVE. A server that ends in
// ERROR is reported with the cloud's own explanation.
func (r *realOpenStackAPI) waitForServer(ctx context.Context, id string) (*ServerInfo, error) {
	deadline := time.Now().Add(r.pollTimeout)
	for {
		server, err := r.getServer(ctx, id)
		if err != nil {
			return nil, err
		}
		switch {
		case server == nil:
			return nil, fmt.Errorf("server %s disappeared while it was being built", id)
		case server.Status == "ACTIVE":
			return server.info(), nil
		case server.Status == "ERROR":
			reason := server.Fault.Message
			if reason == "" {
				reason = "the cloud gave no reason"
			}
			return nil, fmt.Errorf("server %s failed to build: %s. It still exists in state ERROR (id %s)", server.Name, reason, id)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("server %s was still %s after %s", id, server.Status, r.pollTimeout)
		}
		if err := r.sleep(ctx, r.pollInterval); err != nil {
			return nil, err
		}
	}
}

func (r *realOpenStackAPI) getServer(ctx context.Context, id string) (*osServer, error) {
	var resp struct {
		Server osServer `json:"server"`
	}
	if err := r.compute(ctx, http.MethodGet, "/servers/"+url.PathEscape(id), nil, nil, &resp); err != nil {
		if apiNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if resp.Server.Status == "DELETED" || resp.Server.Status == "SOFT_DELETED" {
		return nil, nil
	}
	return &resp.Server, nil
}

func (r *realOpenStackAPI) GetServer(ctx context.Context, id string) (*ServerInfo, error) {
	server, err := r.getServer(ctx, id)
	if err != nil || server == nil {
		return nil, err
	}
	return server.info(), nil
}

// UpdateServer renames a server. A different flavor, image or network is
// not applied in place: resizing and rebuilding are disruptive operations
// with their own confirmation steps, and Gecko does not start them as a
// side effect of an update.
func (r *realOpenStackAPI) UpdateServer(ctx context.Context, id string, opts map[string]interface{}) (*ServerInfo, error) {
	current, err := r.getServer(ctx, id)
	if err != nil {
		return nil, err
	}
	if current == nil {
		return nil, fmt.Errorf("server %s no longer exists", id)
	}
	info := current.info()
	var blocked []string
	if v := optString(opts, "flavor_id"); v != "" && v != info.FlavorID {
		blocked = append(blocked, "flavor")
	}
	if v := optString(opts, "image_id"); v != "" && v != info.ImageID {
		blocked = append(blocked, "image")
	}
	if len(blocked) > 0 {
		return nil, fmt.Errorf("the %s of a running instance cannot be changed in place. "+
			"Remove the instance and create it again, or resize or rebuild it in OpenStack first", strings.Join(blocked, " and "))
	}
	if name := optString(opts, "name"); name != "" && name != current.Name {
		var resp struct {
			Server osServer `json:"server"`
		}
		body := map[string]interface{}{"server": map[string]interface{}{"name": name}}
		if err := r.compute(ctx, http.MethodPut, "/servers/"+url.PathEscape(id), nil, body, &resp); err != nil {
			return nil, err
		}
	}
	return r.GetServer(ctx, id)
}

func (r *realOpenStackAPI) DeleteServer(ctx context.Context, id string) error {
	err := r.compute(ctx, http.MethodDelete, "/servers/"+url.PathEscape(id), nil, nil, nil)
	if apiNotFound(err) {
		return nil
	}
	return err
}

// ── Network ───────────────────────────────────────────────────────────────────

func (r *realOpenStackAPI) deleteNetworkResource(ctx context.Context, collection, id string) error {
	err := r.network(ctx, http.MethodDelete, "/"+collection+"/"+url.PathEscape(id), nil, nil)
	if apiNotFound(err) {
		return nil
	}
	return err
}

func (r *realOpenStackAPI) CreateNetwork(ctx context.Context, opts map[string]interface{}) (*OSNetworkInfo, error) {
	network := map[string]interface{}{"name": optString(opts, "name")}
	if v, ok := opts["admin_state_up"].(bool); ok {
		network["admin_state_up"] = v
	}
	var resp struct {
		Network OSNetworkInfo `json:"network"`
	}
	if err := r.network(ctx, http.MethodPost, "/networks", map[string]interface{}{"network": network}, &resp); err != nil {
		return nil, err
	}
	return &resp.Network, nil
}

func (r *realOpenStackAPI) GetNetwork(ctx context.Context, id string) (*OSNetworkInfo, error) {
	var resp struct {
		Network OSNetworkInfo `json:"network"`
	}
	if err := r.network(ctx, http.MethodGet, "/networks/"+url.PathEscape(id), nil, &resp); err != nil {
		if apiNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &resp.Network, nil
}

func (r *realOpenStackAPI) DeleteNetwork(ctx context.Context, id string) error {
	return r.deleteNetworkResource(ctx, "networks", id)
}

// ── Subnet ────────────────────────────────────────────────────────────────────

func (r *realOpenStackAPI) CreateSubnet(ctx context.Context, opts map[string]interface{}) (*SubnetInfo, error) {
	cidr := optString(opts, "cidr")
	if cidr == "" || optString(opts, "network_id") == "" {
		return nil, errors.New("a subnet needs cidr and network_id")
	}
	ipVersion := 4
	if strings.Contains(cidr, ":") {
		ipVersion = 6
	}
	subnet := map[string]interface{}{
		"name": optString(opts, "name"), "network_id": optString(opts, "network_id"), "cidr": cidr, "ip_version": ipVersion,
	}
	if v := optString(opts, "gateway_ip"); v != "" {
		subnet["gateway_ip"] = v
	}
	if v, ok := opts["enable_dhcp"].(bool); ok {
		subnet["enable_dhcp"] = v
	}
	if v, ok := opts["dns_nameservers"].([]interface{}); ok && len(v) > 0 {
		subnet["dns_nameservers"] = v
	}
	var resp struct {
		Subnet SubnetInfo `json:"subnet"`
	}
	if err := r.network(ctx, http.MethodPost, "/subnets", map[string]interface{}{"subnet": subnet}, &resp); err != nil {
		return nil, err
	}
	return &resp.Subnet, nil
}

func (r *realOpenStackAPI) GetSubnet(ctx context.Context, id string) (*SubnetInfo, error) {
	var resp struct {
		Subnet SubnetInfo `json:"subnet"`
	}
	if err := r.network(ctx, http.MethodGet, "/subnets/"+url.PathEscape(id), nil, &resp); err != nil {
		if apiNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &resp.Subnet, nil
}

func (r *realOpenStackAPI) DeleteSubnet(ctx context.Context, id string) error {
	return r.deleteNetworkResource(ctx, "subnets", id)
}

// ── Security group ────────────────────────────────────────────────────────────

func (r *realOpenStackAPI) CreateSecurityGroup(ctx context.Context, opts map[string]interface{}) (*SecurityGroupInfo, error) {
	group := map[string]interface{}{"name": optString(opts, "name")}
	if v := optString(opts, "description"); v != "" {
		group["description"] = v
	}
	var resp struct {
		Group SecurityGroupInfo `json:"security_group"`
	}
	if err := r.network(ctx, http.MethodPost, "/security-groups", map[string]interface{}{"security_group": group}, &resp); err != nil {
		return nil, err
	}
	return &resp.Group, nil
}

func (r *realOpenStackAPI) GetSecurityGroup(ctx context.Context, id string) (*SecurityGroupInfo, error) {
	var resp struct {
		Group SecurityGroupInfo `json:"security_group"`
	}
	if err := r.network(ctx, http.MethodGet, "/security-groups/"+url.PathEscape(id), nil, &resp); err != nil {
		if apiNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &resp.Group, nil
}

func (r *realOpenStackAPI) DeleteSecurityGroup(ctx context.Context, id string) error {
	return r.deleteNetworkResource(ctx, "security-groups", id)
}

// ── Volume ────────────────────────────────────────────────────────────────────

func (r *realOpenStackAPI) getVolume(ctx context.Context, id string) (*OSVolumeInfo, error) {
	var resp struct {
		Volume OSVolumeInfo `json:"volume"`
	}
	if err := r.volume(ctx, http.MethodGet, "/volumes/"+url.PathEscape(id), nil, &resp); err != nil {
		if apiNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &resp.Volume, nil
}

func (r *realOpenStackAPI) CreateVolume(ctx context.Context, opts map[string]interface{}) (*OSVolumeInfo, error) {
	size, ok := toInt(opts["size"])
	if !ok || size <= 0 {
		return nil, errors.New("a volume needs size, in GiB")
	}
	volume := map[string]interface{}{"name": optString(opts, "name"), "size": size}
	for _, key := range []string{"description", "volume_type", "availability_zone"} {
		if v := optString(opts, key); v != "" {
			volume[key] = v
		}
	}
	var resp struct {
		Volume OSVolumeInfo `json:"volume"`
	}
	if err := r.volume(ctx, http.MethodPost, "/volumes", map[string]interface{}{"volume": volume}, &resp); err != nil {
		return nil, err
	}
	id := resp.Volume.ID
	if id == "" {
		return nil, errors.New("openstack volume: the create response did not include a volume id")
	}
	deadline := time.Now().Add(r.pollTimeout)
	for {
		v, err := r.getVolume(ctx, id)
		if err != nil {
			return nil, err
		}
		switch {
		case v == nil:
			return nil, fmt.Errorf("volume %s disappeared while it was being created", id)
		case v.Status == "available":
			return v, nil
		case v.Status == "error":
			return nil, fmt.Errorf("volume %s failed to create. It still exists in state error (id %s)", v.Name, id)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("volume %s was still %s after %s", id, v.Status, r.pollTimeout)
		}
		if err := r.sleep(ctx, r.pollInterval); err != nil {
			return nil, err
		}
	}
}

func (r *realOpenStackAPI) GetVolume(ctx context.Context, id string) (*OSVolumeInfo, error) {
	v, err := r.getVolume(ctx, id)
	if err != nil || v == nil {
		return nil, err
	}
	if v.Status == "deleting" {
		return nil, nil
	}
	return v, nil
}

func (r *realOpenStackAPI) DeleteVolume(ctx context.Context, id string) error {
	err := r.volume(ctx, http.MethodDelete, "/volumes/"+url.PathEscape(id), nil, nil)
	if apiNotFound(err) {
		return nil
	}
	return err
}
