# Provider: Ubicloud

> **Status: alpha.** The API client is implemented against the published
> Ubicloud API specification and tested against a simulated API. It has not
> yet been run against a live Ubicloud project.

The `ubicloud` provider manages virtual machines, firewalls, and private subnets via the Ubicloud API. Ubicloud is open source; point `api_url` at your own installation to manage that instead of the hosted service.

## Resource types

| Type | Description |
|---|---|
| `ubicloud:vm` | Virtual machine |
| `ubicloud:firewall` | Firewall |
| `ubicloud:subnet` | Private subnet |

## Habitat config

```scute
habitat "ubicloud"
  api_token:  env("UBICLOUD_API_TOKEN")
  project_id: env("UBICLOUD_PROJECT_ID")   # looks like pj...
  location:   "eu-central-h1"              # default for resources that do not set one
  # api_url:  "https://ubicloud.example.internal"   # self-hosted Ubicloud
end
```

## Example

```scute
spawn "ubicloud:firewall" as "web-fw"
  name:        "web-firewall"
  description: "Web traffic"
end

spawn "ubicloud:subnet" as "app-net"
  name:        "app-subnet"
  firewall_id: @web-fw.id
end

spawn "ubicloud:vm" as "web-node"
  needs:             @app-net
  name:              "web-node"
  size:              "standard-2"
  boot_image:        "ubuntu-noble"
  public_key:        file("~/.ssh/id_ed25519.pub")
  private_subnet_id: @app-net.id
end
```

## Fields

| Resource | Inputs | Outputs |
|---|---|---|
| `ubicloud:vm` | `public_key` (required), `name`, `location`, `size`, `boot_image`, `unix_user`, `storage_size` (GiB), `enable_ip4`, `private_subnet_id`, `init_script` | `id`, `ip` / `ip4`, `ip6`, `private_ipv4` |
| `ubicloud:firewall` | `name`, `location`, `description` | `id` |
| `ubicloud:subnet` | `name`, `location`, `firewall_id` | `id`, `cidr` |

### Things to know

- Every resource lives in a location and is identified by its name there.
- `public_key` is an SSH public key, or the name of a key registered in the
  project.
- A VM cannot be changed after it is created. Changing its size, location or
  image needs a new VM, and Gecko says so instead of pretending to update it.
- A subnet's address range is assigned by Ubicloud and reported as the `cidr`
  output. It cannot be set.
- Firewall rules are not managed yet; only the firewall itself is.

## Building

See the [Building a Provider](Building-a-Provider) guide.
