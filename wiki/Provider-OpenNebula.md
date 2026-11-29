# Provider: OpenNebula

> **Status: alpha.** The client is implemented against the OpenNebula XML-RPC
> API reference and tested against a simulated front-end. It has not yet been
> run against a live OpenNebula deployment.

The `opennebula` provider manages virtual machines, virtual networks, images and VM templates through OpenNebula's XML-RPC API. It uses no SDK.

## Resource types

| Type | Description |
|---|---|
| `opennebula:vm` | Virtual machine |
| `opennebula:vnet` | Virtual network |
| `opennebula:image` | Image |
| `opennebula:template` | VM template |

## Habitat config

```scute
habitat "opennebula"
  endpoint: "https://one.example.internal:2633/RPC2"
  username: env("ONE_USERNAME")
  password: secret("opennebula.password")
  # ca_file: "/etc/ssl/private-ca.pem"   # trust a private certificate authority
end
```

`endpoint` defaults to `http://localhost:2633/RPC2`. `insecure: true` turns
certificate checking off and is for a lab only.

## Example

```scute
spawn "opennebula:vnet" as "private-net"
  name:     "private-network"
  bridge:   "br0"
  ip_start: "10.0.0.10"
  ip_size:  50
end

spawn "opennebula:image" as "ubuntu"
  name: "ubuntu-22.04"
  type: "OS"
  path: "/var/lib/one/images/ubuntu-22.04.qcow2"
end

spawn "opennebula:template" as "web-tmpl"
  needs:       @ubuntu
  name:        "web-template"
  description: "Web servers"
  cpu:         2
  memory:      2048
end

spawn "opennebula:vm" as "web-01"
  needs:       @web-tmpl
  name:        "web-01"
  template_id: @web-tmpl.id
  memory:      4096          # overrides the template
end
```

## Fields

| Resource | Inputs | Outputs |
|---|---|---|
| `opennebula:vm` | `template_id`, or `cpu` and `memory`; `name`, `vcpu`, `template` | `id`, `ip` |
| `opennebula:vnet` | `bridge`; `name`, `vn_mad` (default `bridge`), `phydev`, `vlan_id`, `ip_start` with `ip_size`, `template` | `id` |
| `opennebula:image` | `type`, `path` or `size` (MB); `name`, `datastore_id` (default `1`), `description`, `persistent`, `format`, `template` | `id` |
| `opennebula:template` | `name`, `description`, `cpu`, `vcpu`, `memory`, `template` | `id` |

`template` is raw OpenNebula template text, added after the fields above. Use
it for anything Gecko has no field for, such as `DISK`, `NIC` or `CONTEXT`.

### Things to know

- A VM is either an instance of a registered template (`template_id`), with
  `cpu`, `memory` and `template` overriding it, or defined entirely by its own
  fields.
- Gecko does not wait for a new VM to be scheduled and booted. A VM with no
  host able to run it stays pending in OpenNebula.
- A VM can be renamed in place. OpenNebula resizes a VM only while it is
  powered off or undeployed; otherwise the resize is refused with that reason.
- A terminated VM stays in OpenNebula's database in state DONE. Gecko treats it
  as gone.
- Images go to datastore `1`, the image datastore of a default installation.
  Set `datastore_id` if yours differs.
- Virtual networks, images and templates are not updated in place.

## Building

See the [Building a Provider](Building-a-Provider) guide.
