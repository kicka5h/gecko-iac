# Scute Language Reference

Scute (`.scute`) is Gecko's declarative configuration language. It is whitespace-significant and uses indentation (2 spaces) for block nesting.

## File structure

A Scute file has these top-level sections, in any order:

```
territory   — stack identity and workspace
store       — state backend configuration
habitat     — provider configuration
mark        — input variables
camouflage  — computed locals
spawn       — resource declarations
signal      — stack outputs
```

---

## Order and files

Scute is declarative. Blocks may appear in any order, and a workspace may be
split across any number of `.scute` files in its directory: they are read as
one program, so a mark, camouflage value or resource declared in one file can
be used in another. Gecko evaluates each block after the blocks it refers to.

Two rules follow from that:

- Every `mark`, `signal`, `habitat` and resource name must be unique in the
  workspace. Resource names are unique across types, because a resource is
  referred to by name alone (`@name`).
- Blocks that refer to each other in a cycle are an error.

Names may contain `-`, so `replicas-1` is one name. For subtraction, put
spaces around the operator: `replicas - 1`.

---

## territory

Declares the stack name and active workspace.

```scute
territory "my-homelab"
  workspace: "dev"
end
```

The `workspace` value is also available as the built-in variable `workspace` throughout the file.

---

## store — state backend

Declares where Gecko stores state. See [State Backends](State-Backends) for
every field.

```scute
# Local disk (default): <project>/.gecko/state/
store "local"
end

# Local disk, somewhere else
store "local"
  path: "/srv/gecko-state/customer-a"
end

# S3-compatible object storage
store "s3"
  endpoint:   "https://minio.example.internal:9000"
  bucket:     "gecko-state"
  access_key: secret("state.s3.access")
  secret_key: secret("state.s3.secret")
end

# Any HTTP service
store "http"
  address:      "https://state.example.internal/{project}/{stack}/{workspace}"
  lock_address: "https://state.example.internal/{project}/{stack}/{workspace}/lock"
  headers:
    Authorization: secret("state.token")
  end
end

# A program you supply
store "command"
  program: "./scripts/gecko-state"
end
```

| Type | Description |
|---|---|
| `local` | JSON files in the project, or at `path` |
| `s3` | Any S3-compatible object store (MinIO, Ceph, AWS S3, ...) |
| `http` | Any HTTP service that can GET, PUT and lock a document |
| `command` | A program you supply; reaches any storage |

Naming a store type that is not implemented is an error. `GECKO_STORE_TYPE`
and `GECKO_STORE_<FIELD>` override the block from the environment.

---

## habitat

Configures a provider. The string after `habitat` is the provider name (`proxmox`, `fly`, etc.).

```scute
habitat "proxmox"
  endpoint:  "https://pve.local:8006"
  api_token: env("PROXMOX_API_TOKEN")
  node:      "pve1"
end

habitat "fly"
  api_token: env("FLY_API_TOKEN")
  region:    "ord"
end
```

---

## mark — input variables

Declares overridable input variables. Type annotation is optional.

```scute
mark replicas number: 1
mark base_domain string: "homelab.local"
mark debug bool: false
```

Override at runtime:

```bash
gecko crawl --var replicas=3
GECKO_VAR_BASE_DOMAIN=prod.example.com gecko grip
```

### Types

| Type | Example |
|---|---|
| `string` | `"hello"` |
| `number` | `42`, `3.14` |
| `bool` | `true`, `false` |
| `list` | `[1, 2, 3]` |
| `map` | `{key: "value"}` |

### Values and precedence

A mark takes its value from, in order:

1. `--var name=value` on the command line (repeat the flag for several marks);
2. the environment variable `GECKO_VAR_<NAME>`;
3. its default.

A mark with none of the three is an error. The value must match the declared
type: `mark replicas number: "three"` is rejected, and so is
`--var replicas=three`. A string that reads as a number or boolean is accepted
for those types, because `env()` returns strings. Lists and maps are passed as
JSON: `--var teams='["a","b"]'`. A `--var` that names no mark is an error.

---

## camouflage — computed locals

Locals are expressions evaluated at plan time. Not overridable.

```scute
camouflage
  is_prod:      workspace == "prod"
  app_replicas: is_prod ? 3 : replicas
  full_domain:  "app.#{base_domain}"
end
```

---

## spawn — resource declaration

Declares a managed resource. The type string is `provider:resource_type`.

```scute
spawn "fly:app" as "web-app"
  name: "my-app"
end

spawn "proxmox:vm" as "web-server"
  node:   "pve1"
  cores:  2
  memory: 2048
  disk:   "32G"
end
```

### spawn! — protected resource

`spawn!` protects a resource from being destroyed:

```scute
spawn! "proxmox:vm" as "db"
  node:   "pve"
  memory: 8192
end
```

A protected resource can still be updated in place. Gecko refuses to:

- destroy it with `gecko molt` (it is listed as kept, along with everything it
  depends on);
- destroy it because its `spawn!` block was removed from the configuration;
- replace it, when a change can only be made by destroying and recreating it.

`gecko crawl` shows such changes as refused before anything runs.

To lift protection, change `spawn!` to `spawn` and run `gecko grip`; the flag
is updated even when nothing else changed. `gecko molt --force` destroys
protected resources without that step.

### needs — dependency

`needs:` declares an explicit dependency. Gecko ensures the referenced resource exists before creating this one.

```scute
spawn "fly:machine" as "app"
  needs: @db
  app:   @db.app
end
```

Multiple dependencies:

```scute
  needs: [@db, @cache, @ns]
```

---

## Resource references

Reference another resource's outputs using `@name` or `@name.field`:

```scute
spawn "proxmox:vm" as "db-server"
  node:   @db.node
  memory: @db.memory
end
```

`@name` alone refers to the resource ID itself (useful in `needs:`).

Gecko fills references in when it plans and applies:

- A reference to a field the other resource declares (`@ns.name`) is resolved
  while planning, so the plan shows the real value.
- A reference to something only the provider knows (an assigned address, an
  ID) is resolved during apply, after the other resource exists.
- If the other resource has no such field or output, the resource that refers
  to it fails and nothing is sent to its provider.

---

## String interpolation

Embed expressions inside strings with `#{}`:

```scute
  name: "app-#{workspace}"
  url:  "https://#{base_domain}/api"
```

---

## Pipe fallback

Use `|` to fall back to a default if a value is empty:

```scute
  region: env("AWS_REGION") | "us-east-1"
```

---

## Conditional blocks

```scute
when is_prod
  replicas: 3
  resources:
    memory: "512Mi"
    cpu:    "500m"
  end
else
  replicas: 1
  resources:
    memory: "128Mi"
    cpu:    "100m"
  end
end
```

```scute
unless debug
  log_level: "warn"
end
```

---

## across — iteration

Iterate over a list to create multiple resources:

```scute
mark services list: ["web", "api", "worker"]

across services as item
  spawn "fly:machine" as "svc-#{item}"
    app:   "my-app"
    image: "myorg/#{item}:latest"
  end
end
```

### How instances are named

Each instance is named after its item, not its position:

| `across` over | Instance names |
|---|---|
| `["backend", "data"]` | `team-backend`, `team-data` |
| `1..3` | `worker-1`, `worker-2`, `worker-3` |
| a map | one per key, in sorted key order: `vm-db`, `vm-web` |
| a list of maps | the `key` or `name` field of each map |

Because the name comes from the item, adding or removing an item leaves the
other instances untouched. Items must be usable in a name (letters, digits,
`-`, `_`, `.`), and two items that produce the same name are an error.

---


## snack — reusable modules

A `.snack` file exports parameterized bundles of `spawn` blocks. A `.scute`
file instantiates one with `snack`:

```
snack "monitoring" from "./modules/monitoring.snack"
  namespace: "observability"
  replicas:  3
end

signal "prometheus_url"
  value: monitoring.endpoint
end
```

The first string is the alias. Resources the snack declares are named
`<alias>-<name>`, and its `emit` values are read as `<alias>.<emit>`.

By default the alias also selects the export of the same name (or the only
export in the file). To instantiate one export more than once, name it:

```
snack "mon-eu" from "./modules/monitoring.snack" export "monitoring"
  namespace: "eu"
end

snack "mon-us" from "./modules/monitoring.snack" export "monitoring"
  namespace: "us"
end
```

Each alias may be used once per file.

### What a snack can see

A snack is isolated from the file that imports it:

- It sees its declared `param` values and `workspace`. It cannot read the
  importer's `mark`, `camouflage` or resources. Pass what it needs as params.
- Setting a param the export does not declare is an error, and so is leaving
  out a param that has no default.
- Errors inside a snack are reported with the snack's file and line.

Reading from the machine (`env()`, `file()`, `secret()`) depends on where the
snack came from:

| Source | `env()` / `secret()` | `file()` |
|---|---|---|
| Local path | allowed | only inside the snack's own directory |
| Anything fetched over the network | denied | denied |

To let a remote snack use one of these, grant it by name in the import:

```
snack "db" from "https://example.com/postgres.snack"
  grant: ["env", "secret"]
end
```

`grant` is reserved and is not passed to the snack as a param. With
`grant: ["file"]`, a remote snack may read files inside the importing file's
directory.

### Where snacks come from

Gecko does not assume any hosting service. A snack source is one of:

| Source | Example |
|---|---|
| A local file | `./modules/web.snack` |
| Any HTTPS URL | `https://git.example.internal/infra/snacks/raw/v1.2.0/web.snack` |
| A file in any git repository | `git+https://git.example.internal/infra/snacks.git//web.snack@v1.2.0` |
| | `git+ssh://git@git.example.internal/infra/snacks.git//web.snack@v1.2.0` |
| A registry you configure | `snack:acme/web@v1.2.0` |

- Git sources use the `git` program on your machine, so whatever
  authentication git is set up with (SSH keys, credential helpers) works. The
  part after `//` is the file inside the repository and `@ref` is a branch or
  tag; without it the default branch is used.
- `snack:org/name@version` resolves against `GECKO_SNACK_REGISTRY`, which is
  an HTTPS base URL or a directory laid out as `<org>/<name>/<version>.snack`.
  There is no built-in registry, and without the variable `snack:` sources are
  an error.
- The `github://` and `gitea://` shortcuts were removed. The error message
  shows the equivalent `git+https://` source.

### Remote snacks are pinned

A remote snack is code that runs with your credentials, so Gecko pins it. The
first time a project uses a remote source, its SHA-256 is written to
`gecko.lock` in the project root. After that, only content with that hash is
accepted for the source:

```json
{
  "version": 1,
  "snacks": {
    "https://example.com/postgres.snack": {
      "url": "https://example.com/postgres.snack",
      "sha256": "9f2c...",
      "size": 1840
    }
  }
}
```

- Commit `gecko.lock`. Everyone on the project, and CI, then evaluates the
  same snack code.
- If a source later serves different content, including under the same tag,
  evaluation stops with both hashes. `gecko snack update <source>` is the only
  way to accept the new content.
- Set `GECKO_FROZEN_LOCK=1` in CI. A remote snack that is not already in the
  lock file is then an error instead of being trusted on first sight.
- Plain `http://` is refused. A snack larger than 1 MiB is rejected.
- Downloads are cached by content hash in the user cache directory
  (`~/.cache/gecko/snacks` on Linux, `%LocalAppData%\gecko\snacks` on
  Windows, or `$GECKO_SNACK_CACHE`), so a pinned project evaluates offline.
  Deleting the cache is always safe.

Local snacks are not pinned: they are files in your repository and are
versioned with it.

## secret()

Reference a secret managed by `gecko hide`:

```scute
habitat "proxmox"
  token: secret("proxmox.api.token")
end

spawn "proxmox:vm" as "db"
  password: secret("db.password")
  dsn:      "postgres://app:#{secret("db.password")}@db/app"
end
```

Secrets are looked up in the project's store for the current workspace, then
project-wide, then in the environment variable `GECKO_SECRET_<KEY>`
(uppercase; dots and dashes become underscores). A project with no store file
uses the environment only, which suits CI.

How secrets are handled:

- The value is fetched only when Gecko calls the provider. Plans and the
  state file keep a placeholder, so no secret value is written to disk.
- A secret that cannot be found stops the resource (or the habitat) before
  anything is sent to the provider.
- Because state holds a placeholder, changing a secret's value alone does not
  show up as a change in `gecko crawl`. Change another field, or replace the
  resource, to push a rotated secret.

---

## env()

Read an environment variable at plan/apply time:

```scute
  token: env("PROXMOX_TOKEN_SECRET")
  host:  env("DB_HOST") | "localhost"
```

---

## signal — stack outputs

Exports values from a stack for inspection or cross-stack reference:

```scute
signal "grafana_url"
  value:       "https://grafana.#{base_domain}"
  description: "Grafana dashboard endpoint"
end

signal "db_host"
  value: @db-svc.cluster_ip
end
```

View outputs: `gecko bask --outputs`

---

## Comments

```scute
# This is a comment
```

---

## Full example

See [`examples/fly-homelab/stacks/dev/main.scute`](https://github.com/kicka5h/gecko-iac/tree/main/examples/fly-homelab) in the repository.
