package cross

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

const pulumiOpenStackState = `{
  "version": 3,
  "deployment": {
    "resources": [
      {"urn": "urn:pulumi:prod::site::pulumi:pulumi:Stack::site-prod", "type": "pulumi:pulumi:Stack"},
      {"urn": "urn:pulumi:prod::site::pulumi:providers:openstack::default", "type": "pulumi:providers:openstack", "id": "p1"},
      {
        "urn": "urn:pulumi:prod::site::openstack:compute/instance:Instance::app-3f2a1c9",
        "type": "openstack:compute/instance:Instance", "id": "srv-1", "custom": true,
        "inputs": {
          "__defaults": [], "name": "app-server", "flavorName": "m1.small", "imageName": "ubuntu-22.04",
          "keyPair": "deploy", "securityGroups": ["web"], "userData": "#cloud-config",
          "networks": [{"name": "private", "uuid": "net-123"}, {"name": "public"}],
          "stopBeforeDestroy": false
        }
      },
      {
        "urn": "urn:pulumi:prod::site::openstack:networking/network:Network::net",
        "type": "openstack:networking/network:Network", "id": "net-123", "custom": true,
        "inputs": {"name": "private", "adminStateUp": true}
      },
      {
        "urn": "urn:pulumi:prod::site::openstack:networking/subnet:Subnet::sub",
        "type": "openstack:networking/subnet:Subnet", "id": "sub-1", "custom": true,
        "inputs": {"name": "private-v4", "cidr": "10.0.0.0/24", "networkId": "net-123", "ipVersion": 4, "dnsNameservers": ["10.0.0.2"]}
      },
      {
        "urn": "urn:pulumi:prod::site::openstack:networking/secGroup:SecGroup::sg",
        "type": "openstack:networking/secGroup:SecGroup", "id": "sg-1", "custom": true,
        "inputs": {"name": "web", "description": "http and https"}
      },
      {
        "urn": "urn:pulumi:prod::site::openstack:blockstorage/volumeV3:VolumeV3::vol",
        "type": "openstack:blockstorage/volumeV3:VolumeV3", "id": "vol-1", "custom": true,
        "inputs": {"name": "data", "size": 50, "volumeType": "ssd"}
      },
      {
        "urn": "urn:pulumi:prod::site::random:index/randomPet:RandomPet::pet",
        "type": "random:index/randomPet:RandomPet", "id": "x", "custom": true,
        "inputs": {"length": 2}
      }
    ]
  }
}`

func parsePulumiFixture(t *testing.T) map[string]*ImportedResource {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stack.json")
	if err := os.WriteFile(path, []byte(pulumiOpenStackState), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := ParsePulumiState(path)
	if err != nil {
		t.Fatal(err)
	}
	byType := map[string]*ImportedResource{}
	for _, r := range result.Resources {
		byType[r.SourceType] = r
	}
	return byType
}

func TestPulumiOpenStackInputsAreNormalized(t *testing.T) {
	byType := parsePulumiFixture(t)

	cases := []struct {
		pulumiType, geckoType, name string
		inputs                      map[string]interface{}
	}{
		{
			"openstack:compute/instance:Instance", "openstack:instance", "app-server",
			map[string]interface{}{
				"name": "app-server", "flavor_name": "m1.small", "image_name": "ubuntu-22.04",
				"key_pair": "deploy", "security_groups": []interface{}{"web"}, "user_data": "#cloud-config",
				"network_id": "net-123", "network": "private",
			},
		},
		{
			"openstack:networking/network:Network", "openstack:network", "private",
			map[string]interface{}{"name": "private", "admin_state_up": true},
		},
		{
			"openstack:networking/subnet:Subnet", "openstack:subnet", "private-v4",
			map[string]interface{}{
				"name": "private-v4", "cidr": "10.0.0.0/24", "network_id": "net-123",
				"ip_version": float64(4), "dns_nameservers": []interface{}{"10.0.0.2"},
			},
		},
		{
			"openstack:networking/secGroup:SecGroup", "openstack:security_group", "web",
			map[string]interface{}{"name": "web", "description": "http and https"},
		},
		{
			"openstack:blockstorage/volumeV3:VolumeV3", "openstack:volume", "data",
			map[string]interface{}{"name": "data", "size": float64(50), "volume_type": "ssd"},
		},
	}
	for _, c := range cases {
		res := byType[c.pulumiType]
		if res == nil {
			t.Errorf("%s: not imported", c.pulumiType)
			continue
		}
		if res.GeckoType != c.geckoType {
			t.Errorf("%s: gecko type %q, want %q", c.pulumiType, res.GeckoType, c.geckoType)
		}
		if res.Name != c.name {
			t.Errorf("%s: name %q, want %q (the real name, not Pulumi's logical name)", c.pulumiType, res.Name, c.name)
		}
		if !reflect.DeepEqual(res.Inputs, c.inputs) {
			t.Errorf("%s: inputs\n got %#v\nwant %#v", c.pulumiType, res.Inputs, c.inputs)
		}
	}
}

// Pulumi and Terraform descriptions of the same instance must import to the
// same Gecko inputs, so the generated Scute does not depend on the source.
func TestPulumiAndTerraformAgreeOnAnInstance(t *testing.T) {
	fromPulumi := parsePulumiFixture(t)["openstack:compute/instance:Instance"]
	fromTF := normalize("openstack_compute_instance_v2", map[string]interface{}{
		"name": "app-server", "flavor_name": "m1.small", "image_name": "ubuntu-22.04",
		"key_pair": "deploy", "security_groups": []interface{}{"web"}, "user_data": "#cloud-config",
		"network": []interface{}{
			map[string]interface{}{"name": "private", "uuid": "net-123"},
			map[string]interface{}{"name": "public"},
		},
	})
	if !reflect.DeepEqual(fromPulumi.Inputs, fromTF.Inputs) {
		t.Errorf("sources disagree:\n pulumi    %#v\n terraform %#v", fromPulumi.Inputs, fromTF.Inputs)
	}
}

func TestPulumiUnmappedTypesPassThrough(t *testing.T) {
	res := parsePulumiFixture(t)["random:index/randomPet:RandomPet"]
	if res == nil {
		t.Fatal("unmapped resource was dropped; it should be kept so the user sees it")
	}
	if !res.Unmapped() {
		t.Errorf("gecko type = %q, want unmapped", res.GeckoType)
	}
	if res.Inputs["length"] != float64(2) {
		t.Errorf("inputs of an unmapped type must be untouched: %#v", res.Inputs)
	}
}
