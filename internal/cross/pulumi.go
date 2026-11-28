package cross

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// pulumiState represents a Pulumi stack state file (version 3).
type pulumiState struct {
	Version    int              `json:"version"`
	Deployment pulumiDeployment `json:"deployment"`
}

type pulumiDeployment struct {
	Manifest  pulumiManifest   `json:"manifest"`
	Resources []pulumiResource `json:"resources"`
}

type pulumiManifest struct {
	Version string `json:"version"`
}

type pulumiResource struct {
	URN    string                 `json:"urn"`
	Type   string                 `json:"type"`
	ID     string                 `json:"id"`
	Custom bool                   `json:"custom"`
	Inputs map[string]interface{} `json:"inputs"`
	Parent string                 `json:"parent"`
}

// ParsePulumiState reads a Pulumi stack state file (v3) and returns a CrossResult.
func ParsePulumiState(path string) (*CrossResult, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read state file: %w", err)
	}

	var state pulumiState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("invalid Pulumi state JSON: %w", err)
	}
	if state.Version < 3 {
		return nil, fmt.Errorf("unsupported Pulumi state version %d (need >= 3)", state.Version)
	}

	result := &CrossResult{
		SourceFile:  path,
		Kind:        SourcePulumi,
		ToolVersion: state.Deployment.Manifest.Version,
		ImportedAt:  time.Now(),
	}

	for _, r := range state.Deployment.Resources {
		// Skip component resources, the stack root, and Pulumi internal types
		if !r.Custom || strings.HasPrefix(r.Type, "pulumi:") {
			continue
		}

		name := urnName(r.URN)
		inputs := cleanPulumiInputs(r.Inputs)

		res := &ImportedResource{
			SourceKind: SourcePulumi,
			SourceType: r.Type,
			GeckoType:  MapPulumiType(r.Type),
			Name:       sanitizeName(name),
			ExternalID: r.ID,
			Inputs:     inputs,
			Module:     r.Parent,
		}

		normalizePulumiInputs(r.Type, res)
		result.Resources = append(result.Resources, res)
	}

	return result, nil
}

// urnName extracts the resource name from a Pulumi URN.
// Format: urn:pulumi:<stack>::<project>::<type>::<name>
func urnName(urn string) string {
	parts := strings.Split(urn, "::")
	if len(parts) >= 4 {
		return parts[len(parts)-1]
	}
	return urn
}

// cleanPulumiInputs strips Pulumi internal bookkeeping fields and nil values.
func cleanPulumiInputs(inputs map[string]interface{}) map[string]interface{} {
	internal := map[string]bool{"__defaults": true}
	out := make(map[string]interface{}, len(inputs))
	for k, v := range inputs {
		if internal[k] || v == nil {
			continue
		}
		if m, ok := v.(map[string]interface{}); ok {
			if cleaned := cleanPulumiInputs(m); len(cleaned) > 0 {
				out[k] = cleaned
			}
		} else {
			out[k] = v
		}
	}
	return out
}

// normalizePulumiInputs maps a Pulumi resource's inputs onto the fields the
// matching Gecko resource type uses. Pulumi names inputs in camelCase; Gecko
// uses the same snake_case names as the Terraform importer, so both sources
// produce the same Scute. Types without a case pass through unchanged.
func normalizePulumiInputs(pulumiType string, res *ImportedResource) {
	inputs := res.Inputs
	var clean map[string]interface{}

	switch pulumiType {
	case "openstack:compute/instance:Instance":
		clean = pickRenamed(inputs,
			"name", "name",
			"flavorId", "flavor_id",
			"flavorName", "flavor_name",
			"imageId", "image_id",
			"imageName", "image_name",
			"keyPair", "key_pair",
			"securityGroups", "security_groups",
			"userData", "user_data",
			"availabilityZone", "availability_zone")
		// Like the Terraform importer, take the first attached network.
		if networks, ok := inputs["networks"].([]interface{}); ok && len(networks) > 0 {
			if first, ok := networks[0].(map[string]interface{}); ok {
				if uuid, ok := first["uuid"].(string); ok && uuid != "" {
					clean["network_id"] = uuid
				}
				if name, ok := first["name"].(string); ok && name != "" {
					clean["network"] = name
				}
			}
		}

	case "openstack:networking/network:Network":
		clean = pickRenamed(inputs,
			"name", "name",
			"adminStateUp", "admin_state_up",
			"shared", "shared",
			"external", "external")

	case "openstack:networking/subnet:Subnet":
		clean = pickRenamed(inputs,
			"name", "name",
			"cidr", "cidr",
			"networkId", "network_id",
			"ipVersion", "ip_version",
			"gatewayIp", "gateway_ip",
			"enableDhcp", "enable_dhcp",
			"dnsNameservers", "dns_nameservers")

	case "openstack:networking/secGroup:SecGroup":
		clean = pickRenamed(inputs,
			"name", "name",
			"description", "description")

	case "openstack:blockstorage/volumeV3:VolumeV3":
		clean = pickRenamed(inputs,
			"name", "name",
			"size", "size",
			"description", "description",
			"volumeType", "volume_type")

	default:
		return
	}

	// The resource is named after its real name when it has one; the URN
	// name is only Pulumi's logical name and often carries a random suffix.
	if name, ok := inputs["name"].(string); ok && name != "" {
		res.Name = sanitizeName(name)
	}
	res.Inputs = clean
}

// pickRenamed copies the listed inputs under new names. Arguments after the
// map are pairs: the source key, then the name to store it under.
func pickRenamed(inputs map[string]interface{}, pairs ...string) map[string]interface{} {
	clean := make(map[string]interface{})
	for i := 0; i+1 < len(pairs); i += 2 {
		if v, ok := inputs[pairs[i]]; ok {
			clean[pairs[i+1]] = v
		}
	}
	return clean
}
