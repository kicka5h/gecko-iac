//go:build geckotest

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gecko-iac/gecko/internal/core"
)

// This file is compiled only with `-tags geckotest`. It adds a provider
// named "fake" that keeps each resource as a JSON file under GECKO_FAKE_DIR,
// so the real binary can be driven through a whole lifecycle on any
// operating system without touching real infrastructure. Release builds do
// not contain it.

func init() {
	providerFactories["fake"] = func(map[string]interface{}) core.Provider { return &fileProvider{} }
}

type fileProvider struct{}

func fakeDir() (string, error) {
	dir := os.Getenv("GECKO_FAKE_DIR")
	if dir == "" {
		return "", fmt.Errorf("the fake provider needs GECKO_FAKE_DIR")
	}
	return dir, os.MkdirAll(dir, 0o755)
}

func fakeFile(externalID string) (string, error) {
	dir, err := fakeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, externalID+".json"), nil
}

func fakeExternalID(t core.ResourceType, name string) string {
	return strings.NewReplacer(":", "_", "/", "_", "\\", "_").Replace(string(t) + "__" + name)
}

func (p *fileProvider) Name() string                        { return "fake" }
func (p *fileProvider) Version() string                     { return "test" }
func (p *fileProvider) SupportedTypes() []core.ResourceType { return []core.ResourceType{"fake:thing"} }
func (p *fileProvider) Configure(context.Context, map[string]interface{}) error {
	return nil
}
func (p *fileProvider) Validate(context.Context, core.ResourceArgs) error { return nil }

func (p *fileProvider) write(externalID string, inputs core.Inputs) error {
	path, err := fakeFile(externalID)
	if err != nil {
		return err
	}
	data, err := json.Marshal(inputs)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func (p *fileProvider) Create(_ context.Context, a core.ResourceArgs) (*core.ResourceState, error) {
	if fmt.Sprint(a.Inputs["fail"]) == "true" {
		return nil, fmt.Errorf("fake provider: create of %s refused", a.Name)
	}
	ext := fakeExternalID(a.Type, a.Name)
	if err := p.write(ext, a.Inputs); err != nil {
		return nil, err
	}
	return &core.ResourceState{
		ID: core.ResourceID(fmt.Sprintf("%s::%s", a.Type, a.Name)), Type: a.Type, Name: a.Name,
		Status: core.StatusRunning, Inputs: a.Inputs, Outputs: core.Outputs{"id": ext},
		CreatedAt: time.Now(), UpdatedAt: time.Now(), ProviderID: "fake", ExternalID: ext,
	}, nil
}

func (p *fileProvider) Read(_ context.Context, id core.ResourceID, externalID string) (*core.ResourceState, error) {
	path, err := fakeFile(externalID)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	inputs := core.Inputs{}
	if err := json.Unmarshal(data, &inputs); err != nil {
		return nil, err
	}
	return &core.ResourceState{ID: id, Inputs: inputs, ExternalID: externalID, Status: core.StatusRunning, ProviderID: "fake"}, nil
}

func (p *fileProvider) Update(_ context.Context, cur *core.ResourceState, a core.ResourceArgs) (*core.ResourceState, error) {
	if fmt.Sprint(a.Inputs["fail"]) == "true" {
		return nil, fmt.Errorf("fake provider: update of %s refused", a.Name)
	}
	if err := p.write(cur.ExternalID, a.Inputs); err != nil {
		return nil, err
	}
	updated := *cur
	updated.Inputs = a.Inputs
	updated.UpdatedAt = time.Now()
	updated.Status = core.StatusRunning
	return &updated, nil
}

func (p *fileProvider) Delete(_ context.Context, s *core.ResourceState) error {
	path, err := fakeFile(s.ExternalID)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (p *fileProvider) Import(ctx context.Context, _ core.ResourceType, externalID string) (*core.ResourceState, error) {
	return p.Read(ctx, "", externalID)
}

func (p *fileProvider) Diff(_ context.Context, cur *core.ResourceState, a core.ResourceArgs) (*core.Diff, error) {
	id := core.ResourceID(fmt.Sprintf("%s::%s", a.Type, a.Name))
	if cur == nil {
		return &core.Diff{ResourceID: id, Kind: core.ChangeAdd}, nil
	}
	var changes []core.FieldChange
	for k, v := range a.Inputs {
		if old, ok := cur.Inputs[k]; !ok || fmt.Sprint(old) != fmt.Sprint(v) {
			changes = append(changes, core.FieldChange{Field: k, Kind: core.ChangeUpdate, OldValue: old, NewValue: v})
		}
	}
	for k, old := range cur.Inputs {
		if _, ok := a.Inputs[k]; !ok {
			changes = append(changes, core.FieldChange{Field: k, Kind: core.ChangeDelete, OldValue: old})
		}
	}
	kind := core.ChangeNoOp
	if len(changes) > 0 {
		kind = core.ChangeUpdate
	}
	return &core.Diff{ResourceID: id, Kind: kind, Changes: changes}, nil
}
