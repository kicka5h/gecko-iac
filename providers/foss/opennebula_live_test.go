package foss

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/gecko-iac/gecko/internal/core"
)

// Against a real OpenNebula front-end. Runs only when
// GECKO_TEST_ONE_ENDPOINT, GECKO_TEST_ONE_USERNAME and
// GECKO_TEST_ONE_PASSWORD are set. A VM template is always exercised. A
// virtual network is created only when GECKO_TEST_ONE_BRIDGE names a bridge
// on the hosts, and a VM only when GECKO_TEST_ONE_TEMPLATE_ID names a
// template that can be instantiated.
func TestOpenNebulaLive(t *testing.T) {
	endpoint := os.Getenv("GECKO_TEST_ONE_ENDPOINT")
	if endpoint == "" {
		t.Skip("GECKO_TEST_ONE_ENDPOINT is not set")
	}
	p := NewOpenNebulaProvider(map[string]interface{}{
		"endpoint": endpoint,
		"username": os.Getenv("GECKO_TEST_ONE_USERNAME"),
		"password": os.Getenv("GECKO_TEST_ONE_PASSWORD"),
		"ca_file":  os.Getenv("GECKO_TEST_ONE_CA_FILE"),
		"insecure": os.Getenv("GECKO_TEST_ONE_INSECURE") == "1",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	suffix := fmt.Sprintf("%d", time.Now().Unix())

	create := func(rtype, name string, inputs core.Inputs) *core.ResourceState {
		t.Helper()
		st, err := p.Create(ctx, oneArgs(rtype, name, inputs))
		if err != nil {
			t.Fatalf("create %s %s: %v", rtype, name, err)
		}
		t.Cleanup(func() {
			if err := p.Delete(context.Background(), st); err != nil {
				t.Errorf("cleanup: delete %s (%s): %v (delete it by hand)", st.ID, st.ExternalID, err)
			}
		})
		read, err := p.Read(ctx, st.ID, st.ExternalID)
		if err != nil || read == nil {
			t.Fatalf("read %s: %+v, %v", st.ID, read, err)
		}
		return st
	}

	tmpl := create("opennebula:template", "gecko-test-tmpl-"+suffix, core.Inputs{"description": "gecko live test", "cpu": 1, "memory": 128})
	if read, _ := p.Read(ctx, tmpl.ID, tmpl.ExternalID); read.Inputs["description"] != "gecko live test" {
		t.Errorf("template read back as %+v", read.Inputs)
	}

	if bridge := os.Getenv("GECKO_TEST_ONE_BRIDGE"); bridge != "" {
		vnet := create("opennebula:vnet", "gecko-test-net-"+suffix, core.Inputs{"bridge": bridge, "ip_start": "10.213.9.10", "ip_size": 4})
		if read, _ := p.Read(ctx, vnet.ID, vnet.ExternalID); read.Inputs["bridge"] != bridge {
			t.Errorf("vnet read back as %+v", read.Inputs)
		}
	}

	if raw := os.Getenv("GECKO_TEST_ONE_TEMPLATE_ID"); raw != "" {
		var templateID int
		if _, err := fmt.Sscanf(raw, "%d", &templateID); err != nil {
			t.Fatalf("GECKO_TEST_ONE_TEMPLATE_ID=%q is not a number", raw)
		}
		vm := create("opennebula:vm", "gecko-test-vm-"+suffix, core.Inputs{"template_id": templateID})
		read, _ := p.Read(ctx, vm.ID, vm.ExternalID)
		if _, err := p.Update(ctx, read, oneArgs("opennebula:vm", vm.Name, core.Inputs{"name": vm.Name + "-renamed", "template_id": templateID})); err != nil {
			t.Errorf("rename vm: %v", err)
		}
	}
}
