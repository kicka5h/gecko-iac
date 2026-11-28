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
