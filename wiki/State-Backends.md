# State Backends

Gecko stores state per project, stack and workspace so it can detect drift and plan incremental changes. Configure the backend with a `store` block in your `.scute` files.

## local (default)

State stored as JSON files on disk. Each project keeps its own state, so any
number of projects can live on one machine without seeing each other's
resources.

By default the files live inside the project:

```
<project>/.gecko/state/<stack>.<workspace>.json
```

`gecko hatch` adds `.gecko/state/` to the ignore file. State can contain
sensitive values, so keep it out of version control.

To put state somewhere else, set `path` in the `store` block. A relative path
is resolved against the project root:

```
store "local"
  path: "/srv/gecko-state/customer-a"
end
```

Gecko stops with an error, rather than guessing, when:

- the state file exists but cannot be read or parsed;
- the state file was written by a different project (two projects pointing at
  the same `path`);
- the `store` block names a backend this version does not implement.

### Stacks and workspaces

One project can hold any number of independent states. Each stack/workspace
pair has its own file:

```
<project>/.gecko/state/<stack>.<workspace>.json
```

- A **workspace** is a directory of `.scute` files such as `dev/` or `prod/`.
- A **stack** is a subdirectory of the project with its own workspaces, for
  example one per customer or per site. The project root itself is the stack
  named `main`.

```
msp-project/
  .gecko/                  marks the project root
  customer-a/dev/main.scute
  customer-a/prod/main.scute
  customer-b/dev/main.scute
```

```bash
gecko crawl --stack customer-a --workspace prod
gecko grip  --stack customer-a --workspace prod
```

`--stack` can also come from `$GECKO_STACK`. The workspace comes from
`--workspace`, then `$GECKO_WORKSPACE`, then `gecko clutch select`, then
`dev`. `crawl` and `grip` print the state they are about to use.

Gecko does not guess between stacks: if several contain the requested
workspace and no stack was named, the command stops and asks for `--stack`.
The project root is the nearest directory containing `.gecko/`, so the same
state is found from anywhere inside the project.

Every state file carries a **lineage** (a random ID given on first write) and
a **serial** that increases with each save. They identify a state and its
history wherever the file is copied.

### Managing state

```bash
gecko clutch list                    # every state in the project
gecko clutch show                    # location, lineage, serial, resources
gecko clutch new staging             # create a workspace directory
gecko clutch select prod             # default workspace for this project
gecko clutch remove staging          # delete an empty state
gecko clutch forget proxmox:vm::db   # stop tracking a resource; it keeps running
gecko clutch pull > backup.json      # export the current state
gecko clutch push backup.json        # replace the current state
gecko clutch adopt                   # take over state from the old shared location
```

`push` refuses a file with a different lineage or an older serial unless
`--force` is given. `remove` refuses a state that still tracks resources.

### Locking

Commands that change state (`grip`, `molt`, `burrow`, `crawl --refresh`) take
a lock first, so two runs against the same workspace cannot interleave.
`gecko grip` holds it from the plan through the apply. The lock is a file next
to the state file (`<stack>.<workspace>.json.lock`) that records the process,
host and command holding it.

If the lock is taken, the command stops and says who holds it. A lock left by
a process that no longer exists on the same machine is cleared automatically.
Anything else, for example a lock from another machine on shared storage, has
to be released by hand once you are sure that run is gone:

```bash
gecko clutch unlock --workspace dev
```

### Upgrading from the shared location

Earlier versions wrote every project's state to
`~/.gecko/state/main.<workspace>.json`. If Gecko finds a file there and the
project has no state of its own, it stops and prints the command to adopt the
file. Copy it into the project if it belongs there, or set
`GECKO_IGNORE_LEGACY_STATE=1` to start the project with empty state.

> **Status:** `local` is the only backend implemented today. The backends
> below are planned; selecting one is an error until it ships.

## s3 (+ MinIO)

S3-compatible object storage. Works with AWS S3, MinIO, Cloudflare R2, and any S3-compatible endpoint.

```json
{
  "backend": {
    "type": "s3",
    "config": {
      "endpoint":          "https://minio.local:9000",
      "bucket":            "gecko-state",
      "prefix":            "my-homelab/",
      "access_key_id":     "REPLACE_ME",
      "secret_access_key": "REPLACE_ME",
      "region":            "us-east-1",
      "force_path_style":  true
    }
  }
}
```

Set credentials via environment variables instead of hardcoding:

```bash
export GECKO_S3_ACCESS_KEY_ID=...
export GECKO_S3_SECRET_ACCESS_KEY=...
```

## etcd

Distributed key-value store. Good for teams running etcd in their infrastructure.

```json
{
  "backend": {
    "type": "etcd",
    "config": {
      "endpoints": ["https://etcd.local:2379"],
      "prefix":    "/gecko/my-homelab/",
      "ca_cert":   "/etc/ssl/etcd/ca.crt",
      "cert":      "/etc/ssl/etcd/client.crt",
      "key":       "/etc/ssl/etcd/client.key"
    }
  }
}
```

## postgres

PostgreSQL table for state. Useful if you're already running Postgres.

```json
{
  "backend": {
    "type": "postgres",
    "config": {
      "connection_string": "postgres://gecko:password@postgres.local:5432/gecko_state?sslmode=disable",
      "table":             "gecko_state"
    }
  }
}
```

Gecko creates the table automatically if it doesn't exist.

## State format

State is plain JSON — no proprietary binary format. You can read, inspect, and migrate it manually. Each state file contains:

```json
{
  "version": 1,
  "project": "my-homelab",
  "workspace": "dev",
  "resources": {
    "proxmox:vm::web-01": {
      "id":          "proxmox:vm::web-01",
      "type":        "proxmox:vm",
      "provider":    "proxmox",
      "external_id": "100",
      "inputs":      { "name": "web-01", "memory": 2048, "cores": 2 },
      "outputs":     { "vmid": "100", "status": "running" },
      "created_at":  "2026-03-01T12:00:00Z",
      "updated_at":  "2026-03-01T12:00:00Z"
    }
  }
}
```

## State resilience

Gecko writes state after **each individual resource** succeeds. If `gecko grip` is interrupted halfway through, the next run picks up from where it left off — no partial state loss.
