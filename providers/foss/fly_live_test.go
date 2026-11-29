package foss

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gecko-iac/gecko/internal/core"
)

// Against the real Fly.io API. Runs only when GECKO_TEST_FLY_TOKEN is set
// (and GECKO_TEST_FLY_ORG, default "personal"). It creates an app with a
// unique name, a volume, a small Machine and a secret, reads each back, and
// deletes everything, including when a step fails.
func TestFlyLive(t *testing.T) {
	token := os.Getenv("GECKO_TEST_FLY_TOKEN")
	if token == "" {
		t.Skip("GECKO_TEST_FLY_TOKEN is not set")
	}
	org := os.Getenv("GECKO_TEST_FLY_ORG")
	if org == "" {
		org = "personal"
	}
	region := os.Getenv("GECKO_TEST_FLY_REGION")
	if region == "" {
		region = "iad"
	}
	p := NewFlyProvider(map[string]interface{}{"api_token": token, "org": org, "region": region})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	appName := fmt.Sprintf("gecko-test-%d", time.Now().UnixNano())
	app, err := p.Create(ctx, flyArgs("fly:app", "app", core.Inputs{"name": appName}))
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	// Deleting the app removes everything in it, whatever happens below.
	t.Cleanup(func() {
		if err := p.Delete(context.Background(), app); err != nil {
			t.Errorf("cleanup: delete app %s: %v (delete it by hand)", appName, err)
		}
	})

	mustRead := func(st *core.ResourceState) *core.ResourceState {
		t.Helper()
		read, err := p.Read(ctx, st.ID, st.ExternalID)
		if err != nil || read == nil {
			t.Fatalf("read %s: %+v, %v", st.ID, read, err)
		}
		return read
	}
	if got := mustRead(app); got.Inputs["org"] != org {
		t.Errorf("app org = %v, want %s", got.Inputs["org"], org)
	}

	secret, err := p.Create(ctx, flyArgs("fly:secret", "s", core.Inputs{"app": appName, "key": "GECKO_TEST", "value": "one"}))
	if err != nil {
		t.Fatalf("create secret: %v", err)
	}
	mustRead(secret)

	volume, err := p.Create(ctx, flyArgs("fly:volume", "gecko_test", core.Inputs{"app": appName, "size_gb": 1}))
	if err != nil {
		t.Fatalf("create volume: %v", err)
	}
	if got := mustRead(volume); got.Inputs["size_gb"] != 1 {
		t.Errorf("volume size = %v", got.Inputs["size_gb"])
	}

	machine, err := p.Create(ctx, flyArgs("fly:machine", "gecko-test", core.Inputs{
		"app": appName, "image": "registry.fly.io/flyio/hellofly:latest", "cpus": 1, "memory": 256,
	}))
	if err != nil {
		t.Fatalf("create machine: %v", err)
	}
	read := mustRead(machine)
	if read.Inputs["cpus"] != 1 || read.Inputs["memory"] != 256 {
		t.Errorf("machine read back as %+v", read.Inputs)
	}
	if _, err := p.Update(ctx, read, flyArgs("fly:machine", "gecko-test", core.Inputs{
		"app": appName, "image": "registry.fly.io/flyio/hellofly:latest", "cpus": 1, "memory": 512,
	})); err != nil {
		t.Fatalf("update machine: %v", err)
	}
	if got := mustRead(machine); got.Inputs["memory"] != 512 {
		t.Errorf("machine memory after update = %v", got.Inputs["memory"])
	}

	for _, st := range []*core.ResourceState{machine, volume, secret} {
		if err := p.Delete(ctx, st); err != nil {
			t.Errorf("delete %s: %v", st.ID, err)
			continue
		}
		// Deletion may take a moment to show.
		var gone *core.ResourceState
		for i := 0; i < 20; i++ {
			if gone, err = p.Read(ctx, st.ID, st.ExternalID); err != nil || gone == nil {
				break
			}
			time.Sleep(3 * time.Second)
		}
		if err != nil || gone != nil {
			t.Errorf("%s after delete: %+v, %v", st.ID, gone, err)
		}
	}
	if !strings.HasPrefix(machine.ExternalID, appName+"/") {
		t.Errorf("machine external ID = %q", machine.ExternalID)
	}
}
