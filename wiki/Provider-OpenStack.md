# Provider: OpenStack

> **Status: alpha.** The client is implemented against the OpenStack REST
> APIs and tested against a simulated cloud. It has not yet been run against
> DevStack or a live cloud.

The `openstack` provider manages instances, networks, subnets, security groups, and volumes. It talks to Keystone, Nova, Neutron, Cinder and Glance directly over REST; there is no SDK dependency. Service addresses come from your cloud's own catalog.

## Resource types

| Type | Description |
|---|---|
| `openstack:instance` | Compute instance (Nova) |
| `openstack:network` | Virtual network (Neutron) |
| `openstack:subnet` | Subnet within a network |
| `openstack:security_group` | Security group |
| `openstack:volume` | Block storage volume (Cinder) |

## Habitat config

```scute
habitat "openstack"
  auth_url:    "https://cloud.example.internal:5000/v3"
  username:    env("OS_USERNAME")
  password:    secret("openstack.password")
  tenant_name: "my-project"
  domain_name: "Default"
  region:      "RegionOne"
end
```

An application credential can replace the user name, password and project:

```scute
habitat "openstack"
  auth_url:                      "https://cloud.example.internal:5000/v3"
  application_credential_id:     env("OS_APPLICATION_CREDENTIAL_ID")
  application_credential_secret: secret("openstack.app_credential")
  region:                        "RegionOne"
end
```

| Field | Default | |
|---|---|---|
| `auth_url` | required | Keystone address; `/v3` is added if missing |
| `username`, `password`, `tenant_name` | | Password login. `project_name` is accepted for `tenant_name` |
| `application_credential_id`, `application_credential_secret` | | Alternative to password login |
| `domain_name` | `Default` | Domain of the user and the project |
| `region` | any | Which region's endpoints to use |
| `interface` | `public` | `public`, `internal` or `admin` endpoints from the catalog |
| `ca_file` | system trust | PEM file with a private certificate authority |
| `insecure` | `false` | Turns certificate checking off. For a lab only |

## Example

```scute
spawn "openstack:network" as "app-net"
  name: "app-network"
end

spawn "openstack:subnet" as "app-subnet"
  needs:      @app-net
  name:       "app-subnet"
  network_id: @app-net.id
  cidr:       "10.0.1.0/24"
end

spawn "openstack:security_group" as "web-sg"
  name:        "web"
  description: "HTTP and SSH"
end

spawn "openstack:volume" as "data"
  name: "data"
  size: 50
end

spawn "openstack:instance" as "web-server"
  needs:           @app-subnet, @web-sg
  name:            "web-server"
  flavor:          "m1.small"
  image:           "ubuntu-22.04"
  network:         @app-net.id
  security_groups: ["web"]
  key_name:        "deploy-key"
end
```

## Fields

| Resource | Inputs | Outputs |
|---|---|---|
| `openstack:instance` | `flavor` or `flavor_id`, `image` or `image_id` (required); `name`, `network` or `network_id`, `security_groups`, `key_name`, `availability_zone`, `user_data` | `id`, `ipv4`, `floating_ipv4` |
| `openstack:network` | `name` | `id` |
| `openstack:subnet` | `network_id`, `cidr` (required); `name` | `id` |
| `openstack:security_group` | `name`, `description` | `id` |
| `openstack:volume` | `size` in GiB (required); `name` | `id` |

### Things to know

- `flavor` and `image` are names, resolved to IDs when the instance is
  created. If two images share a name, use `image_id`.
- Creating an instance or a volume waits until it is ready. If the cloud
  fails to build it, Gecko reports the cloud's own reason.
- An instance can be renamed in place. Its flavor and image cannot: Gecko
  refuses rather than start a resize or rebuild as a side effect. To have a
  flavor change detected in a plan, declare `flavor_id` rather than `flavor`.
- `user_data` is plain text; Gecko encodes it for the API.
- Security group rules, routers, floating IPs and ports are not managed yet.
- If a token is rejected mid-run, Gecko logs in again once and continues.

## Building

See the [Building a Provider](Building-a-Provider) guide.
