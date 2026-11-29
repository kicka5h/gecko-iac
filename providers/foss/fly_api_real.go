package foss

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"time"
)

// realFlyAPI implements flyAPI against the Fly.io Machines REST API, as
// described by its OpenAPI document (docs.machines.dev).
type realFlyAPI struct {
	rest *restClient
}

func newRealFlyAPI(client *http.Client, baseURL, token string) *realFlyAPI {
	return &realFlyAPI{rest: &restClient{
		provider:  "fly",
		http:      client,
		baseURL:   baseURL,
		authorize: func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+token) },
		errorMessage: func(body []byte) string {
			var e struct {
				Error string `json:"error"`
			}
			if json.Unmarshal(body, &e) == nil {
				return e.Error
			}
			return ""
		},
	}}
}

func flyAppPath(app string, rest ...string) string {
	p := "/apps/" + url.PathEscape(app)
	for _, part := range rest {
		p += "/" + url.PathEscape(part)
	}
	return p
}

// ── App ───────────────────────────────────────────────────────────────────────

type flyApp struct {
	Name         string `json:"name"`
	Status       string `json:"status"`
	Organization struct {
		Slug string `json:"slug"`
	} `json:"organization"`
}

func (r *realFlyAPI) CreateApp(ctx context.Context, name, org string) (*AppInfo, error) {
	body := map[string]interface{}{"name": name, "org_slug": org}
	if err := r.rest.do(ctx, http.MethodPost, "/apps", nil, body, nil); err != nil {
		if apiStatus(err) == http.StatusUnprocessableEntity {
			return nil, fmt.Errorf("the app name %q is already taken on Fly.io (app names are global): %w", name, err)
		}
		return nil, err
	}
	return &AppInfo{Name: name, Org: org, Status: "pending"}, nil
}

func (r *realFlyAPI) GetApp(ctx context.Context, name string) (*AppInfo, error) {
	var app flyApp
	if err := r.rest.do(ctx, http.MethodGet, flyAppPath(name), nil, nil, &app); err != nil {
		if apiNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &AppInfo{Name: app.Name, Org: app.Organization.Slug, Status: app.Status}, nil
}

func (r *realFlyAPI) DeleteApp(ctx context.Context, name string) error {
	err := r.rest.do(ctx, http.MethodDelete, flyAppPath(name), nil, nil, nil)
	if apiNotFound(err) {
		return nil // already gone
	}
	return err
}

// ── Machine ───────────────────────────────────────────────────────────────────

type flyMachine struct {
	ID     string                 `json:"id"`
	Name   string                 `json:"name"`
	State  string                 `json:"state"`
	Region string                 `json:"region"`
	Config map[string]interface{} `json:"config"`
}

func (m *flyMachine) info() *MachineInfo {
	info := &MachineInfo{ID: m.ID, Name: m.Name, State: m.State, Region: m.Region}
	if image, ok := m.Config["image"].(string); ok {
		info.Image = image
	}
	if guest, ok := m.Config["guest"].(map[string]interface{}); ok {
		if v, ok := toInt(guest["cpus"]); ok {
			info.CPUs = v
		}
		if v, ok := toInt(guest["memory_mb"]); ok {
			info.Memory = v
		}
	}
	return info
}

// applyMachineSettings writes the settings Gecko manages into a Machine
// config, leaving every other key as it is.
func applyMachineSettings(config map[string]interface{}, settings map[string]interface{}) {
	if image, ok := settings["image"].(string); ok && image != "" {
		config["image"] = image
	}
	cpus, hasCPUs := toInt(settings["cpus"])
	memory, hasMemory := toInt(settings["memory"])
	if !hasCPUs && !hasMemory {
		return
	}
	guest, _ := config["guest"].(map[string]interface{})
	if guest == nil {
		guest = map[string]interface{}{}
	}
	if hasCPUs {
		guest["cpus"] = cpus
	}
	if hasMemory {
		guest["memory_mb"] = memory
	}
	if _, ok := guest["cpu_kind"]; !ok {
		guest["cpu_kind"] = "shared"
	}
	config["guest"] = guest
}

func (r *realFlyAPI) CreateMachine(ctx context.Context, appName string, settings map[string]interface{}) (*MachineInfo, error) {
	if image, _ := settings["image"].(string); image == "" {
		return nil, fmt.Errorf("a machine needs an image")
	}
	config := map[string]interface{}{}
	applyMachineSettings(config, settings)
	body := map[string]interface{}{"config": config}
	if name, _ := settings["name"].(string); name != "" {
		body["name"] = name
	}
	if region, _ := settings["region"].(string); region != "" {
		body["region"] = region
	}
	var m flyMachine
	if err := r.rest.do(ctx, http.MethodPost, flyAppPath(appName, "machines"), nil, body, &m); err != nil {
		return nil, err
	}
	if m.ID == "" {
		return nil, fmt.Errorf("fly API: the create response did not include a machine id")
	}
	return m.info(), nil
}

func (r *realFlyAPI) getMachine(ctx context.Context, appName, machineID string) (*flyMachine, error) {
	var m flyMachine
	if err := r.rest.do(ctx, http.MethodGet, flyAppPath(appName, "machines", machineID), nil, nil, &m); err != nil {
		if apiNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	// A destroyed Machine stays readable for a while.
	if m.State == "destroyed" || m.State == "destroying" {
		return nil, nil
	}
	return &m, nil
}

func (r *realFlyAPI) GetMachine(ctx context.Context, appName, machineID string) (*MachineInfo, error) {
	m, err := r.getMachine(ctx, appName, machineID)
	if err != nil || m == nil {
		return nil, err
	}
	return m.info(), nil
}

// UpdateMachine changes a Machine in place. The API replaces the whole
// config on update, so the current config is read first and only the
// settings Gecko manages are changed: services, environment and mounts set
// by other means are kept.
func (r *realFlyAPI) UpdateMachine(ctx context.Context, appName, machineID string, settings map[string]interface{}) (*MachineInfo, error) {
	current, err := r.getMachine(ctx, appName, machineID)
	if err != nil {
		return nil, err
	}
	if current == nil {
		return nil, fmt.Errorf("fly: machine %s in app %s no longer exists", machineID, appName)
	}
	config := current.Config
	if config == nil {
		config = map[string]interface{}{}
	}
	applyMachineSettings(config, settings)
	body := map[string]interface{}{"config": config}
	if name, _ := settings["name"].(string); name != "" {
		body["name"] = name
	}
	var m flyMachine
	if err := r.rest.do(ctx, http.MethodPost, flyAppPath(appName, "machines", machineID), nil, body, &m); err != nil {
		return nil, err
	}
	return m.info(), nil
}

func (r *realFlyAPI) DeleteMachine(ctx context.Context, appName, machineID string) error {
	// force stops a running Machine first; without it the API refuses.
	err := r.rest.do(ctx, http.MethodDelete, flyAppPath(appName, "machines", machineID), url.Values{"force": {"true"}}, nil, nil)
	if apiNotFound(err) {
		return nil
	}
	return err
}

// ── Volume ────────────────────────────────────────────────────────────────────

type flyVolume struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Region string `json:"region"`
	SizeGB int    `json:"size_gb"`
	State  string `json:"state"`
}

func (v *flyVolume) info() *FlyVolumeInfo {
	return &FlyVolumeInfo{ID: v.ID, Name: v.Name, Region: v.Region, SizeGB: v.SizeGB, State: v.State}
}

func (r *realFlyAPI) CreateVolume(ctx context.Context, appName string, settings map[string]interface{}) (*FlyVolumeInfo, error) {
	body := map[string]interface{}{}
	for _, key := range []string{"name", "region"} {
		if v, _ := settings[key].(string); v != "" {
			body[key] = v
		}
	}
	if size, ok := toInt(settings["size_gb"]); ok {
		body["size_gb"] = size
	}
	var v flyVolume
	if err := r.rest.do(ctx, http.MethodPost, flyAppPath(appName, "volumes"), nil, body, &v); err != nil {
		return nil, err
	}
	if v.ID == "" {
		return nil, fmt.Errorf("fly API: the create response did not include a volume id")
	}
	return v.info(), nil
}

func (r *realFlyAPI) GetVolume(ctx context.Context, appName, volumeID string) (*FlyVolumeInfo, error) {
	var v flyVolume
	if err := r.rest.do(ctx, http.MethodGet, flyAppPath(appName, "volumes", volumeID), nil, nil, &v); err != nil {
		if apiNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	// A deleted volume stays listed while it waits to be destroyed.
	if v.State == "destroyed" || v.State == "destroying" || v.State == "pending_destroy" {
		return nil, nil
	}
	return v.info(), nil
}

func (r *realFlyAPI) DeleteVolume(ctx context.Context, appName, volumeID string) error {
	err := r.rest.do(ctx, http.MethodDelete, flyAppPath(appName, "volumes", volumeID), nil, nil, nil)
	if apiNotFound(err) {
		return nil
	}
	return err
}

// ── Secrets ───────────────────────────────────────────────────────────────────

func (r *realFlyAPI) SetSecrets(ctx context.Context, appName string, secrets map[string]string) error {
	names := make([]string, 0, len(secrets))
	for name := range secrets {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		body := map[string]interface{}{"value": secrets[name]}
		if err := r.rest.do(ctx, http.MethodPost, flyAppPath(appName, "secrets", name), nil, body, nil); err != nil {
			return err
		}
	}
	return nil
}

func (r *realFlyAPI) UnsetSecret(ctx context.Context, appName, key string) error {
	err := r.rest.do(ctx, http.MethodDelete, flyAppPath(appName, "secrets", key), nil, nil, nil)
	if apiNotFound(err) {
		return nil
	}
	return err
}

func (r *realFlyAPI) ListSecrets(ctx context.Context, appName string) ([]SecretInfo, error) {
	var resp struct {
		Secrets []struct {
			Name      string `json:"name"`
			Digest    string `json:"digest"`
			CreatedAt string `json:"created_at"`
		} `json:"secrets"`
	}
	if err := r.rest.do(ctx, http.MethodGet, flyAppPath(appName, "secrets"), nil, nil, &resp); err != nil {
		return nil, err
	}
	out := make([]SecretInfo, 0, len(resp.Secrets))
	for _, s := range resp.Secrets {
		info := SecretInfo{Name: s.Name, Digest: s.Digest}
		if t, err := time.Parse(time.RFC3339, s.CreatedAt); err == nil {
			info.CreatedAt = t
		}
		out = append(out, info)
	}
	return out, nil
}
