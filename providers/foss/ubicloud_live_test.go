package foss

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/gecko-iac/gecko/internal/core"
)

// Against a real Ubicloud project. Runs only when GECKO_TEST_UBICLOUD_TOKEN
// and GECKO_TEST_UBICLOUD_PROJECT are set. GECKO_TEST_UBICLOUD_LOCATION
// defaults to eu-central-h1, and GECKO_TEST_UBICLOUD_API_URL points at a
// self-hosted installation. A firewall and a private subnet are always
// exercised; a VM, which costs money while it runs, only when
// GECKO_TEST_UBICLOUD_PUBLIC_KEY is set.
func TestUbicloudLive(t *testing.T) {
	token, project := os.Getenv("GECKO_TEST_UBICLOUD_TOKEN"), os.Getenv("GECKO_TEST_UBICLOUD_PROJECT")
	if token == "" || project == "" {
		t.Skip("GECKO_TEST_UBICLOUD_TOKEN and GECKO_TEST_UBICLOUD_PROJECT are not set")
	}
	location := os.Getenv("GECKO_TEST_UBICLOUD_LOCATION")
	if location == "" {
		location = "eu-central-h1"
	}
	config := map[string]interface{}{"api_token": token, "project_id": project, "location": location}
	if u := os.Getenv("GECKO_TEST_UBICLOUD_API_URL"); u != "" {
		config["api_url"] = u
	}
	p := NewUbicloudProvider(config)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	suffix := fmt.Sprintf("%d", time.Now().Unix())

	create := func(rtype, name string, inputs core.Inputs) *core.ResourceState {
		t.Helper()
		st, err := p.Create(ctx, ubiArgs(rtype, name, inputs))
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

	fw := create("ubicloud:firewall", "gecko-test-fw-"+suffix, core.Inputs{"description": "gecko live test"})
	read, _ := p.Read(ctx, fw.ID, fw.ExternalID)
	if _, err := p.Update(ctx, read, ubiArgs("ubicloud:firewall", fw.Name, core.Inputs{"description": "gecko live test, updated"})); err != nil {
		t.Errorf("update firewall: %v", err)
	}
	if read, _ = p.Read(ctx, fw.ID, fw.ExternalID); read == nil || read.Inputs["description"] != "gecko live test, updated" {
		t.Errorf("firewall after update: %+v", read)
	}

	subnet := create("ubicloud:subnet", "gecko-test-ps-"+suffix, nil)
	if subnet.Outputs["cidr"] == "" {
		t.Errorf("subnet has no assigned range: %v", subnet.Outputs)
	}

	if key := os.Getenv("GECKO_TEST_UBICLOUD_PUBLIC_KEY"); key != "" {
		vm := create("ubicloud:vm", "gecko-test-vm-"+suffix, core.Inputs{
			"public_key": key, "size": "standard-2", "private_subnet_id": subnet.Outputs["id"],
		})
		if vm.Outputs["id"] == "" {
			t.Errorf("vm outputs = %v", vm.Outputs)
		}
		// Remove the VM now so the subnet can be removed in cleanup.
		if err := p.Delete(ctx, vm); err != nil {
			t.Errorf("delete vm: %v", err)
		}
		for i := 0; i < 60; i++ {
			if gone, err := p.Read(ctx, vm.ID, vm.ExternalID); err != nil || gone == nil {
				break
			}
			time.Sleep(5 * time.Second)
		}
	}
}
