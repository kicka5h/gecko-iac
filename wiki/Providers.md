# Providers

Gecko ships with providers for the best open-source infrastructure tools. Every provider implements the `core.Provider` interface and uses a lazy connection pattern — no network calls happen until `gecko grip` runs.

## Provider table

| Provider | Resource Types | Status | Notes |
|---|---|---|---|
| [proxmox](Provider-Proxmox) | vm, lxc, storage, network | stable | Full Proxmox VE 8.x support |
| [fly](Provider-Fly) | app, machine, volume, secret | alpha | Fly.io Machines API |
| [openstack](Provider-OpenStack) | instance, network, subnet, security_group, volume | alpha | OpenStack IaaS |
| [hostinger](Provider-Hostinger) | vps, domain | alpha | Hostinger VPS hosting |
| [ubicloud](Provider-Ubicloud) | vm, firewall, subnet | alpha | Open-source cloud platform |
| [opennebula](Provider-OpenNebula) | vm, vnet, image, template | alpha | Cloud and edge computing |

## Configuring providers

Providers are declared and configured in your `.scute` files with `habitat` blocks. There is no separate project config file.

### .scute habitat blocks

```scute
habitat "proxmox"
  endpoint:     "https://pve.local:8006"
  token_id:     "gecko@pam!iac"
  token_secret: env("PROXMOX_TOKEN")
end

habitat "fly"
  org:   "personal"
  api_token: env("FLY_API_TOKEN")
end
```

### Timeouts and retries

Every provider's `habitat` block accepts two optional settings:

```scute
habitat "openstack"
  # ...
  timeout_seconds: 120   # how long one API request may take (default 60)
  max_retries:     5     # retries after a retryable failure (default 3; 0 turns retries off)
end
```

What is retried:

| Failure | Retried for |
|---|---|
| The API says it is rate limiting (HTTP 429) | every request, waiting as long as the API asks |
| A network error, or HTTP 502, 503 or 504 | requests that are safe to repeat: reads, updates and deletes |
| The same, on a request that creates something | **not retried** |

A create is not repeated after a network or server error because the first
attempt may have worked, and a second one could make a duplicate. Gecko
reports the error; run `gecko crawl` to see whether the resource exists.

Retries wait longer each time, with some randomness, and stop at once when
you interrupt Gecko.

If a provider cannot change something in place, its update fails with that
explanation. Gecko never records a change it did not make.

## The lazy connect pattern

Every provider follows the same pattern:

- `Configure()` — stores config only, makes no network calls
- `connect()` — called internally on first Create/Read/Update/Delete; builds the actual client

This means `gecko crawl` can show a full plan even when the infrastructure doesn't exist yet (e.g. before `gecko grip` provisions a Proxmox VM).

## Building a provider

See [Building a Provider](Building-a-Provider) for a full walkthrough of implementing `core.Provider`.
