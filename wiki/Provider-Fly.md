# Provider: Fly.io

> **Status: alpha.** The API client is implemented against the published
> Machines API specification and tested against a simulated API. It has not
> yet been run against a live Fly.io account.

The `fly` provider manages Fly.io applications, machines, volumes, and secrets via the Fly Machines API.

## Resource types

| Type | Description |
|---|---|
| `fly:app` | Fly application |
| `fly:machine` | Fly Machine (microVM) |
| `fly:volume` | Persistent volume |
| `fly:secret` | Application secret |

## Habitat config

```scute
habitat "fly"
  api_token: env("FLY_API_TOKEN")
  org:       "personal"
  region:    "sjc"
end
```

## Example

```scute
spawn "fly:app" as "my-api"
  name: "my-api"
  org:  "personal"
end

spawn "fly:machine" as "web"
  needs: @my-api
  app:    @my-api.name
  image:  "registry.fly.io/my-api:latest"
  region: "sjc"
  cpus:   1
  memory: 256
end
```

### Things to know

- App names are global on Fly.io. A name someone else already uses is refused.
- `fly:machine` manages the image, CPU count and memory. An update keeps any
  other Machine settings (services, environment, mounts) as they are.
- A Machine's region and a volume's region and size cannot be changed in
  place.
- Machines pick up a new or changed `fly:secret` the next time they are
  updated or restarted.
- Calls that the API rate-limits, and reads and deletes that hit a temporary
  server error, are retried with backoff. A create that fails with a server
  error is not retried, because it may have taken effect.

## Building

See the [Building a Provider](Building-a-Provider) guide.
