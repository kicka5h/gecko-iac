package foss

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/gecko-iac/gecko/internal/core"
)

// Against a real OpenStack cloud or DevStack. Runs only when
// GECKO_TEST_OS_AUTH_URL is set, with either GECKO_TEST_OS_USERNAME,
// GECKO_TEST_OS_PASSWORD and GECKO_TEST_OS_PROJECT, or
// GECKO_TEST_OS_APP_CRED_ID and GECKO_TEST_OS_APP_CRED_SECRET. Optional:
// GECKO_TEST_OS_REGION, GECKO_TEST_OS_DOMAIN, GECKO_TEST_OS_CA_FILE,
// GECKO_TEST_OS_INSECURE=1.
//
// A network, subnet, security group and volume are always exercised. An
// instance is created only when GECKO_TEST_OS_FLAVOR and GECKO_TEST_OS_IMAGE
// name a flavor and an image.
func TestOpenStackLive(t *testing.T) {
	authURL := os.Getenv("GECKO_TEST_OS_AUTH_URL")
	if authURL == "" {
		t.Skip("GECKO_TEST_OS_AUTH_URL is not set")
	}
	config := map[string]interface{}{
		"auth_url":                      authURL,
		"username":                      os.Getenv("GECKO_TEST_OS_USERNAME"),
		"password":                      os.Getenv("GECKO_TEST_OS_PASSWORD"),
		"tenant_name":                   os.Getenv("GECKO_TEST_OS_PROJECT"),
		"domain_name":                   os.Getenv("GECKO_TEST_OS_DOMAIN"),
		"region":                        os.Getenv("GECKO_TEST_OS_REGION"),
		"application_credential_id":     os.Getenv("GECKO_TEST_OS_APP_CRED_ID"),
		"application_credential_secret": os.Getenv("GECKO_TEST_OS_APP_CRED_SECRET"),
		"ca_file":                       os.Getenv("GECKO_TEST_OS_CA_FILE"),
		"insecure":                      os.Getenv("GECKO_TEST_OS_INSECURE") == "1",
	}
	p := NewOpenStackProvider(config)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	suffix := fmt.Sprintf("%d", time.Now().Unix())

	// Cleanups run last-created first, which is the order OpenStack needs.
	create := func(rtype, name string, inputs core.Inputs) *core.ResourceState {
		t.Helper()
		st, err := p.Create(ctx, osArgs(rtype, name, inputs))
		if err != nil {
			t.Fatalf("create %s %s: %v", rtype, name, err)
		}
		t.Cleanup(func() {
			var err error
			// A server takes a moment to release its port and volume.
			for i := 0; i < 20; i++ {
				if err = p.Delete(context.Background(), st); err == nil {
					return
				}
				time.Sleep(3 * time.Second)
			}
			t.Errorf("cleanup: delete %s (%s): %v (delete it by hand)", st.ID, st.ExternalID, err)
		})
		read, err := p.Read(ctx, st.ID, st.ExternalID)
		if err != nil || read == nil {
			t.Fatalf("read %s: %+v, %v", st.ID, read, err)
		}
		return st
	}

	net := create("openstack:network", "gecko-test-net-"+suffix, nil)
	create("openstack:subnet", "gecko-test-subnet-"+suffix, core.Inputs{"network_id": net.Outputs["id"], "cidr": "10.213.7.0/24"})
	group := create("openstack:security_group", "gecko-test-sg-"+suffix, core.Inputs{"description": "gecko live test"})
	create("openstack:volume", "gecko-test-vol-"+suffix, core.Inputs{"size": 1})

	flavor, image := os.Getenv("GECKO_TEST_OS_FLAVOR"), os.Getenv("GECKO_TEST_OS_IMAGE")
	if flavor == "" || image == "" {
		t.Log("GECKO_TEST_OS_FLAVOR and GECKO_TEST_OS_IMAGE are not set; skipping the instance")
		return
	}
	instance := create("openstack:instance", "gecko-test-vm-"+suffix, core.Inputs{
		"flavor": flavor, "image": image, "network": net.Outputs["id"],
		"security_groups": []interface{}{group.Name},
	})
	if instance.Outputs["ipv4"] == "" {
		t.Errorf("instance has no address: %v", instance.Outputs)
	}
	read, _ := p.Read(ctx, instance.ID, instance.ExternalID)
	if _, err := p.Update(ctx, read, osArgs("openstack:instance", instance.Name, core.Inputs{"name": instance.Name + "-renamed"})); err != nil {
		t.Errorf("rename instance: %v", err)
	}
}
